#!/bin/sh
# 在一次性容器中执行：podman run --rm -i --entrypoint sh <镜像> -s < deploy/test-container-live.sh
set -eu
command -v colab >/dev/null || { echo '镜像内缺少官方 Colab CLI' >&2; exit 1; }
ssh -V
[ -s /etc/ssl/certs/ca-certificates.crt ]
[ -s /usr/share/zoneinfo/UTC ]
python -I -c 'import keyrings.alt.file'
colab version
[ "$(id -u)" = 10001 ]
[ -w "$COLAB_NEXUS_DATA_DIR" ]
unset COLAB_NEXUS_MODE COLAB_NEXUS_PORT COLAB_NEXUS_HOST COLAB_NEXUS_ROLE
tmp_data="$(mktemp -d)"
export COLAB_NEXUS_DATA_DIR="$tmp_data"
colab-nexus serve >/dev/null 2>&1 &
panel_pid=$!
trap 'kill "$panel_pid" 2>/dev/null || true; wait "$panel_pid" 2>/dev/null || true; rm -rf -- "$tmp_data"' EXIT
python -I - <<'PY'
import json
import time
from http.client import HTTPException
from urllib.request import ProxyHandler, build_opener

opener = build_opener(ProxyHandler({}))

def get(path):
    with opener.open("http://127.0.0.1:8765" + path, timeout=2) as response:
        return json.load(response)

for _ in range(80):
    try:
        if get("/api/ready")["ready"]:
            break
    except (OSError, HTTPException):
        pass
    time.sleep(0.25)
else:
    raise SystemExit("容器服务未就绪")
assert get("/api/health")["mode"] == "live"
assert not get("/api/auth/status")["initialized"]
print("非 root 首装通过：真实模式、待初始化、官方 CLI 和 SSH 可用")
PY
