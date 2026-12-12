"""在新建的本地演练面板上连续请求主要列表，退出即清理。仅接受可信的本地程序路径。"""
import argparse
import collections
from concurrent.futures import ThreadPoolExecutor
from contextlib import closing
import http.client
import json
import math
import os
from pathlib import Path
import secrets
import socket
import sqlite3
import subprocess
import tempfile
import time

try:
    import psutil
except ImportError:
    psutil = None


PATHS = (
    "/api/accounts", "/api/pool/nodes", "/api/recipes/deployments?limit=100",
    "/api/racer/tasks?limit=40", "/api/ledger/summary?days=30", "/api/proxies/overview",
)
EXTRA_PATHS = (
    "/api/recipes", "/api/workbench/templates", "/api/training/jobs",
    "/api/gateway/stats?hours=24", "/api/settings/onboarding", "/api/system/preflight",
)


def request(port, path, session=None, body=None):
    headers = {"Content-Type": "application/json"}
    if session:
        headers["Authorization"] = "Bearer " + session
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=6)
    try:
        conn.request("POST" if body else "GET", path, json.dumps(body) if body else None, headers)
        response = conn.getresponse()
        if response.status != 200 and not (body and response.status == 201):
            raise RuntimeError(f"{path} HTTP {response.status}")
        return json.loads(response.read())
    finally:
        conn.close()


def initialize(proc, port, count, paths):
    for _ in range(150):
        if proc.poll() is not None:
            raise RuntimeError("演练实例提前退出")
        try:
            health = request(port, "/api/health")
        except OSError:
            time.sleep(.1)
            continue
        if health.get("mode") != "simulation" or health.get("status") != "ok":
            raise RuntimeError("无法确认隔离演练模式")
        break
    else:
        raise RuntimeError("演练实例启动超时")
    session = request(port, "/api/auth/setup", body={"password": secrets.token_urlsafe(24)})["access_token"]
    for i in range(count):
        request(port, "/api/accounts", session, {"email": f"soak{i}@example.invalid",
                "alias": f"演练{i}", "cu_balance": 25, "role": "compute", "tier": "free"})
    for path in paths:
        request(port, path, session)
    return session


def exercise(port, session, opts, start, worker):
    # 按 0.01 毫秒归并耗时，长时间运行无需保留每次请求的对象。
    readings = collections.defaultdict(collections.Counter)
    failures = collections.Counter()
    index = worker
    paths = opts.paths
    interval = opts.interval_ms / 1000
    end = start + opts.seconds
    while time.monotonic() < end:
        path = paths[index % len(paths)]
        index += 1
        tick = time.monotonic()
        try:
            value = request(port, path, session)
            if path == "/api/accounts" and (value["total"] != opts.accounts or
                                              value["total_cu_balance"] != opts.accounts * 25):
                failures["账号总数或余额漂移"] += 1
        except (OSError, RuntimeError, ValueError, KeyError, http.client.HTTPException) as error:
            # 只保留本地接口路径和错误类型，不记录请求头、响应正文或用户内容。
            failures[path + " " + type(error).__name__] += 1
        elapsed = time.monotonic() - tick
        readings[path][round(100_000 * elapsed)] += 1
        time.sleep(max(0, interval - elapsed))
    return readings, failures


def percentiles(histogram):
    count = histogram.total()
    thresholds = [math.ceil(count * p) for p in (.5, .95, .99)]
    seen, values = 0, []
    for duration, occurrences in sorted(histogram.items()):
        seen += occurrences
        while len(values) < len(thresholds) and seen >= thresholds[len(values)]:
            values.append(duration / 100)
    return values


def sample(proc, start):
    item = {"秒": round(time.monotonic() - start, 1)}
    if psutil:
        p = psutil.Process(proc.pid)
        item.update(内存MiB=round(p.memory_info().rss / 2**20, 1), 线程=p.num_threads())
        item["句柄或文件描述符"] = p.num_handles() if os.name == "nt" else p.num_fds()
    print(json.dumps(item, ensure_ascii=False), flush=True)


def benchmark(proc, port, opts):
    session = initialize(proc, port, opts.accounts, opts.paths)
    start = time.monotonic()
    latency = collections.defaultdict(collections.Counter)
    errors = collections.Counter()
    print("本地演练", len(opts.paths), "个接口", opts.accounts, "个账号", opts.workers, "个并发", opts.seconds, "秒", flush=True)
    with ThreadPoolExecutor(max_workers=opts.workers) as pool:
        tasks = [pool.submit(exercise, port, session, opts, start, i) for i in range(opts.workers)]
        sample(proc, start)
        while time.monotonic() < start + opts.seconds:
            time.sleep(min(30, max(0, start + opts.seconds - time.monotonic())))
            if proc.poll() is not None:
                raise RuntimeError("演练进程异常退出")
            sample(proc, start)
        for task in tasks:
            entries, failed = task.result()
            errors.update(failed)
            for path, times in entries.items():
                latency[path].update(times)
                latency["合计"].update(times)
    for path, times in sorted(latency.items()):
        print(path, times.total(), "次", "P50/P95/P99 毫秒", *percentiles(times))
    if not request(port, "/api/ready").get("ready") or errors or not latency:
        raise RuntimeError(f"演练验收失败，失败分类 {dict(errors)}")
    print("失败 0，最终就绪正常", flush=True)


def run(opts):
    binary = opts.binary.resolve(strict=True)
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    with tempfile.TemporaryDirectory(prefix="nexus-soak-") as directory:
        data = Path(directory) / "data"
        env = {k: v for k, v in os.environ.items() if not k.upper().startswith("COLAB_NEXUS_")}
        env.update(COLAB_NEXUS_MODE="simulation", COLAB_NEXUS_DATA_DIR=str(data),
                   COLAB_NEXUS_HOST="127.0.0.1", COLAB_NEXUS_PORT=str(port))
        proc = subprocess.Popen([str(binary), "serve", "--role", "control"], cwd=directory, env=env,
                                stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                                creationflags=getattr(subprocess, "CREATE_NO_WINDOW", 0))
        try:
            benchmark(proc, port, opts)
        finally:
            proc.terminate()
            try:
                proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait(timeout=5)
        with closing(sqlite3.connect((data / "nexus_v2.db").resolve().as_uri() + "?mode=ro", uri=True)) as db:
            ok = db.execute("PRAGMA integrity_check").fetchall() == [("ok",)]
        if not ok:
            raise RuntimeError("演练库完整性检查失败")
    print("完整性 ok，临时目录已清理")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path)
    parser.add_argument("--seconds", type=int, default=60)
    parser.add_argument("--workers", type=int, default=6)
    parser.add_argument("--interval-ms", type=int, default=300)
    parser.add_argument("--accounts", type=int, default=20)
    parser.add_argument("--all-pages", action="store_true", help="同时请求配方、工作台、训练、网关、上手引导和体检接口")
    options = parser.parse_args()
    options.paths = PATHS + EXTRA_PATHS if options.all_pages else PATHS
    if not (1 <= options.seconds <= 86400 and 1 <= options.workers <= 32 and
            50 <= options.interval_ms <= 10000 and 1 <= options.accounts <= 500):
        parser.error("请使用 1–86400 秒、1–32 个并发、50–10000 毫秒间隔及 1–500 个合成账号")
    run(options)
