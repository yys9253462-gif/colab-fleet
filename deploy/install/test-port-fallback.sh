#!/usr/bin/env bash
# 仅在一次性 Podman / systemd 测试机中运行。参数：安装脚本、发行目录、版本、场景（可省）。
set -euo pipefail
[[ ${NEXUS_INSTALLER_DISPOSABLE:-} == 1 && -f /run/.containerenv && $EUID == 0 ]] || {
  echo '请在一次性 Podman 容器内运行本测试。' >&2; exit 1;
}
script=$(realpath "$1"); assets=$(realpath "$2"); version=$3
tmp=$(mktemp -d); holder=''
trap 'if [[ -n $holder ]]; then kill "$holder" 2>/dev/null || true; wait "$holder" 2>/dev/null || true; fi; systemctl stop fleet-port-competitor.service 2>/dev/null || true; rm -rf "$tmp"' EXIT
cat > "$tmp/listen.py" <<'PY'
import selectors, socket, sys
from pathlib import Path
ready = Path(sys.argv[1])
ports = range(int(sys.argv[2]), int(sys.argv[3]) + 1)
with selectors.DefaultSelector() as poll:
    for port in ports:
        sock = socket.socket()
        sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        sock.bind(("127.0.0.1", port))
        sock.listen()
        poll.register(sock, selectors.EVENT_READ)
    ready.touch()
    while True:
        for key, _ in poll.select():
            conn, _ = key.fileobj.accept()
            with conn:
                conn.settimeout(2)
                try:
                    conn.recv(4096)
                    conn.sendall(b"HTTP/1.0 200 OK\r\nContent-Length: 8\r\n\r\noriginal")
                except OSError:
                    pass
PY
hold() {
  rm -f "$tmp/ready"
  python3 "$tmp/listen.py" "$tmp/ready" "$1" "$2" & holder=$!
  for ((i=0;i<50;i++)); do [[ ! -f $tmp/ready ]] || return 0; sleep .1; done
  echo '占端口的测试进程未就绪' >&2; exit 1
}
fresh() { bash "$script" --install --mode simulation --tag "$version" --assets-dir "$assets" --port "$1"; }
verify() {
  actual=$(cat /etc/colab-nexus-v2/port)
  [[ $(curl --noproxy '*' -fsS "http://127.0.0.1:$1/") == original ]]
  [[ $actual != "$1" ]]
  curl --noproxy '*' -fsS "http://127.0.0.1:$actual/api/ready" |
    python3 -c 'import json,sys; assert json.load(sys.stdin)["ready"] is True'
  colab-fleet --status
}
one_case() {
  local name=$1 requested pid
  case "$name" in
    explicit)
      requested=18765; hold "$requested" "$requested"
      fresh "$requested"; verify "$requested"
      pid=$(systemctl show colab-nexus-v2 -p MainPID --value)
      fresh "$requested"
      [[ $(systemctl show colab-nexus-v2 -p MainPID --value) == "$pid" ]]
      ;;
    auto)
      hold 8765 8865
      fresh auto; verify 8765
      ((actual < 8765 || actual > 8865))
      [[ $(curl --noproxy '*' -fsS http://127.0.0.1:8865/) == original ]]
      ;;
    race)
      # 在首次 select_port 后、systemd 真正启动服务前抢占选中的端口。
      requested=18769
      mkdir -p "$tmp/shim"
      cat > "$tmp/shim/systemctl" <<'SH'
#!/usr/bin/env bash
set -eu
if [[ $* == 'enable --now colab-nexus-v2.service' && ! -e $FLEET_PORT_TMP/race-ready ]]; then
  systemd-run --quiet --unit fleet-port-competitor /usr/bin/python3 "$FLEET_PORT_TMP/listen.py" "$FLEET_PORT_TMP/race-ready" "$FLEET_TEST_PORT" "$FLEET_TEST_PORT"
  for ((i=0;i<50;i++)); do [[ ! -f $FLEET_PORT_TMP/race-ready ]] || break; sleep .1; done
  [[ -f $FLEET_PORT_TMP/race-ready ]]
fi
exec /usr/bin/systemctl "$@"
SH
      chmod 0755 "$tmp/shim/systemctl"
      PATH="$tmp/shim:$PATH" FLEET_PORT_TMP="$tmp" FLEET_TEST_PORT="$requested" fresh "$requested"
      verify "$requested"
      systemctl stop fleet-port-competitor
      ;;
    restart)
      requested=18771
      fresh "$requested"
      systemctl stop colab-nexus-v2
      hold "$requested" "$requested"
      systemctl start colab-nexus-v2
      if bash "$script" --status > "$tmp/status" 2>&1; then
        echo '端口上的其他服务被误判为面板' >&2; exit 1
      fi
      grep -F "ss -lntp" "$tmp/status"
      grep -F "journalctl -u colab-nexus-v2" "$tmp/status"
      [[ $(cat /etc/colab-nexus-v2/port) == "$requested" ]]
      [[ $(curl --noproxy '*' -fsS "http://127.0.0.1:$requested/") == original ]]
      kill "$holder"; wait "$holder" || true; holder=''
      for ((i=0;i<15;i++)); do
        if bash "$script" --status > "$tmp/status" 2>&1; then break; fi
        sleep 1
      done
      grep -F '本地服务就绪' "$tmp/status"
      actual=$requested
      ;;
    *) echo "未知测试场景 $name" >&2; exit 1;;
  esac
  printf '通过：%s，面板端口 %s，原服务仍响应。\n' "$name" "$actual"
  bash "$script" --remove
  if [[ -n $holder ]]; then kill "$holder"; wait "$holder" || true; holder=''; fi
}
if [[ $# -ge 4 ]]; then one_case "$4"; else for name in explicit auto race restart; do one_case "$name"; done; fi
