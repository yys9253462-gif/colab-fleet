"""使用同一账号的官方 CLI 查询运行时文件。仅 GET，不创建内核、会话或远端进程。"""
import contextlib
import datetime
import json
import logging
import os
import re
import sys
from urllib.parse import urlsplit


def _read_bounded(raw, limit):
    chunks = []
    total = 0
    while total <= limit:
        part = raw.read(min(65536, limit + 1 - total), decode_content=True)
        if not part:
            break
        chunks.append(part)
        total += len(part)
    return b"".join(chunks)


def observe(endpoint):
    from colab_cli.common import state
    import requests
    state.config_path = os.path.join(os.environ["HOME"], "sessions.json")
    if os.getenv("GOOGLE_APPLICATION_CREDENTIALS"):
        from colab_cli.common import AuthProvider
        state.auth_provider = AuthProvider.ADC
        state.use_public_api = True
    assigned = [a for a in state.client.list_assignments() if a.endpoint == endpoint]
    if len(assigned) != 1:
        raise ValueError()
    proxy = assigned[0].runtime_proxy_info
    base = proxy.url.rstrip("/")
    url = urlsplit(base)
    if (url.scheme != "https" or url.port not in (None, 443) or not url.hostname or "\\" in base or
            not url.hostname.endswith((".colab.dev", ".googleusercontent.com")) or
            url.username is not None or url.query or url.fragment):
        raise ValueError()

    with requests.Session() as client:
        def get(path, limit=65536):
            params = {"authuser": "0", "colab-runtime-proxy-token": proxy.token}
            if path.startswith("/api/contents/") and path != "/api/contents/tmp":
                params["format"] = "text"
            with client.get(base+path, params=params, timeout=(4, 4), stream=True, allow_redirects=False) as r:
                if r.status_code == 404:
                    return None
                if r.status_code != 200:
                    raise ValueError()
                body = _read_bounded(r.raw, limit)
                if len(body) > limit:
                    raise ValueError()
                data = json.loads(body)
                return data if path == "/api/status" else data.get("content")
        return discover(get)


def safe_name(value):
    return (isinstance(value, str) and len(value) <= 256 and
            re.fullmatch(r"[a-zA-Z0-9_][a-zA-Z0-9._-]*(?:/[a-zA-Z0-9_][a-zA-Z0-9._-]*)?", value) and
            not any(p.startswith(("sk-", "hf_", "ghp_", "github_pat_")) for p in value.lower().split("/")))


def discover(get):
    status = get("/api/status")
    result = {"models": [], "slugs": [], "estimated": (status or {}).get("started")}
    entries = get("/api/contents/tmp", 2 << 20)
    if not isinstance(entries, list):
        raise ValueError()
    files = {f["name"] for f in entries if f.get("type") != "directory"}
    ports = set()
    for name in files:
        match = re.fullmatch(r"nexus_(?:model_|(?:mm|gguf|strata)_path_|basalt_path_)([1-9][0-9]{3,4})\.(?:json|txt)", name)
        if match and 1024 <= int(match[1]) <= 65535:
            ports.add(int(match[1]))
    if not ports:
        return result
    active = set()
    for proto in ("tcp", "tcp6"):
        table = get("/api/contents/proc/net/"+proto, 2 << 20)
        for line in (table or "").splitlines()[1:]:
            fields = line.split()
            if len(fields) >= 4 and fields[3] == "0A":
                active.add(int(fields[1].rsplit(":", 1)[1], 16))
        if ports <= active:
            break
    starts = set()
    for port in sorted(active & ports)[:16]:
        filename = f"nexus_model_{port}.json"
        if filename in files:
            try:
                doc = json.loads(get("/api/contents/tmp/"+filename, 8192) or "{}")
            except (TypeError, ValueError, RecursionError):
                continue
            name = doc.get("model") if isinstance(doc, dict) else None
            if safe_name(name):
                result["models"].append(name)
                stamp = doc.get("runtime_started_at")
                if isinstance(stamp, str) and re.fullmatch(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ", stamp):
                    starts.add(stamp)
            continue
        for kind in (*("mm", "gguf", "strata"), "basalt"):
            filename = f"nexus_{kind}_path_{port}.txt"
            if filename not in files or f"nexus_{kind}_runner_{port}.sh" not in files:
                continue
            try:
                path = get("/api/contents/tmp/"+filename, 8192)
            except (ValueError, RecursionError):
                continue
            if not isinstance(path, str):
                continue
            match = re.fullmatch(r"/tmp/nexus_"+kind+r"_models/([a-zA-Z0-9_.-]{1,100})(?:/[^\r\n]+)?", path.strip())
            if match and safe_name(match[1]):
                result["slugs"].append(match[1])
                break
    if len(starts) == 1:
        result["started"] = starts.pop()
    return result


if __name__ == "__main__":
    logging.disable(logging.CRITICAL)
    output = sys.stdout
    with open(os.devnull, "w", encoding="utf-8") as devnull, contextlib.redirect_stdout(devnull), contextlib.redirect_stderr(devnull):
        try:
            payload = json.dumps(observe(sys.argv[1]), allow_nan=False)
        except Exception:
            sys.exit(1)
    print(payload, file=output, flush=True)
