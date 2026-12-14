"""浏览器回归共用的隔离服务与独立登录会话。"""

import os
import secrets
import socket
import sqlite3
import subprocess
import tempfile
import time
from contextlib import closing, contextmanager
from pathlib import Path

from playwright.sync_api import Error, sync_playwright


@contextmanager
def empty_service(binary, mode):
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    origin = f"http://127.0.0.1:{port}"
    binary = str(Path(binary).resolve(strict=True))
    with tempfile.TemporaryDirectory(prefix="nexus-browser-") as data, sync_playwright() as pw:
        env = {k: v for k, v in os.environ.items() if not k.upper().startswith("COLAB_NEXUS_")}
        env.update(COLAB_NEXUS_HOST="127.0.0.1", COLAB_NEXUS_MODE=mode,
                   COLAB_NEXUS_PORT=str(port), COLAB_NEXUS_DATA_DIR=data)
        stderr_path = Path(data) / "service-stderr.log"
        stderr_file = stderr_path.open("wb")
        service = subprocess.Popen([binary, "serve"], cwd=data, env=env,
                                   stdout=subprocess.DEVNULL, stderr=stderr_file)

        def stderr_tail():
            try:
                stderr_file.flush()
                text = stderr_path.read_text(encoding="utf-8", errors="replace").strip()
                lines = text.splitlines()[-20:]
                return "\n" + "\n".join(lines) if lines else ""
            except OSError:
                return ""

        try:
            api = pw.request.new_context(base_url=origin)
            for _ in range(100):
                if service.poll() is not None:
                    raise RuntimeError(f"本地测试服务提前退出（退出码 {service.returncode}）{stderr_tail()}")
                try:
                    health = api.get("/api/health", timeout=1000)
                    if health.ok and health.json().get("mode") == mode:
                        break
                except Error:
                    pass
                time.sleep(.1)
            else:
                raise RuntimeError(f"本地测试服务未就绪{stderr_tail()}")

            with pw.chromium.launch() as browser:
                yield origin, browser, api, data
            api.dispose()
        finally:
            service.terminate()
            service.wait(timeout=10)
            stderr_file.close()


@contextmanager
def simulation(binary):
    with empty_service(binary, "simulation") as (origin, browser, api, data):
        password = secrets.token_urlsafe(24)
        setup = api.post("/api/auth/setup", data={"password": password})
        assert setup.ok, "无法初始化本地演练口令"
        headers = {"Authorization": "Bearer " + setup.json()["access_token"]}
        yield origin, password, browser, api, headers, data


@contextmanager
def isolated_training(binary):
    """只让临时空库中的合成历史任务可读，保留真实的详情、状态与本地文件下载接口。"""
    with simulation(binary) as fixtures:
        # 演练模式对所有训练记录返回空列表，即使节点存在。保持服务以演练配置启动，
        # 仅切换空库的业务模式。没有任何账号、节点或远端连接可供调用。
        db_path = Path(fixtures[-1]) / "nexus_v2.db"
        with closing(sqlite3.connect(db_path)) as db, db:
            assert db.execute("SELECT count(*) FROM accounts").fetchone() == (0,)
            assert db.execute("SELECT count(*) FROM pool_nodes").fetchone() == (0,)
            db.execute("""INSERT INTO system_settings(key,value_json,updated_at)
                          VALUES('runtime_mode','"live"',CURRENT_TIMESTAMP)
                          ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json""")
        yield fixtures


def login(browser, width, origin, password):
    context = browser.new_context(viewport={"width": width, "height": 900})
    page = context.new_page()
    page.goto(origin + "/#/accounts")
    page.locator('input[autocomplete="current-password"]').fill(password)
    page.get_by_role("button", name="进入控制台", exact=True).click()
    page.wait_for_url("**/#/accounts")
    page.close()
    return context
