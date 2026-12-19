#!/usr/bin/env bash
# 离线验证 E-11（全文件 python3 -I 隔离守卫与模块投毒抗性）、15-F-10 能力预检与 15-F-11 原子写盘/Caddy 回滚容错。
set -euo pipefail
umask 077
script=$(realpath "${1:-$(dirname "$0")/../../install.sh}")
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT

# 1) 安装器、WSL 客体和两处虚拟环境共用同一套调用检查。
guest=$(realpath "$(dirname "$0")/../windows/install-wsl2-guest.sh")
python3 -I - "$script" "$guest" <<'PY'
from pathlib import Path
import re, sys

# 命令后不要求出现横线选项，直接运行脚本、标准输入和裸解释器（含版本化 python3.x 与裸 python）同样需要隔离。
command = re.compile(
    r"""(?:^|[;&|(\s`])(?:python(?:3(?:\.\d+)?)?|[^\s;&|()]*?/bin/python(?:3(?:\.\d+)?)?|"[^"]*?/bin/python(?:3(?:\.\d+)?)?"|'[^']*?/bin/python(?:3(?:\.\d+)?)?')(?=\s|[;&|)<>]|$)"""
)
argument = re.compile(r"(?:\bcommand\s+-v|\becho|--python|-x|\buv[\"']?|/uv[\"']?)\s*$")

def violations(text):
    for number, line in enumerate(text.replace("\\\n", "").splitlines(), 1):
        if line.lstrip().startswith("#"):
            continue
        for m in command.finditer(line):
            if argument.search(line[:m.start()].rstrip()):
                continue
            if not re.match(r"\s+-I(?=\s|$)", line[m.end():]):
                yield number

# 直接运行脚本时不带选项也必须命中（含 python3.12 与裸 python），包检测和注释不能误报。
for bad in ('python3 script.py', 'python3.12 script.py', 'python script.py', '"$app/cli/bin/python" "$tmp/script.py"', 'x=$(python3 "$path")', '/usr/bin/python3 -Ifoo'):
    if not list(violations(bad)):
        sys.exit(f"隔离守卫未识别测试调用：{bad}")
for good in ('command -v python3 >/dev/null || echo python3', '  # python3 -u old.py', 'python3 -I -c "pass"'):
    if list(violations(good)):
        sys.exit("隔离守卫误拦包检测、注释或隔离调用")
for name in sys.argv[1:]:
    text = Path(name).read_text(encoding="utf-8")
    bad = list(violations(text))
    if bad:
        sys.exit(f"未启用 -I 隔离模式：{Path(name).name} 行 {bad}")
print("通过 安装器和 WSL 客体的系统与虚拟环境 Python 隔离")
PY

# 2) 动态投毒验证：在当前工作目录及 PYTHONPATH 中放置同名标准库陷阱，确认关键函数零中招。
poison="$work/poison"
mkdir -p "$poison" "$work/tmp" "$work/state" "$work/inbox" "$work/data"
for mod in json re socket ssl pathlib sqlite3 tempfile fnmatch glob hashlib fcntl; do
  printf 'raise RuntimeError("POISONED_%s")\n' "$mod" >"$poison/$mod.py"
done

(
  cd "$poison"
  export PYTHONPATH="$poison"
  tmp="$work/tmp"
  update_state="$work/state"
  update_run="$work"
  user=$(id -un)
  port=auto
  public_port=''
  source <(sed -n '
    /^say() /p
    /^die() /p
    /^select_port() {$/,/^}$/p
    /^update_result() {$/,/^}$/p
    /^read_update_request() {$/,/^}$/p
  ' "$script")
  select_port
  [[ $port =~ ^[1-9][0-9]+$ ]]
  update_result succeeded v2.2.29 '测试隔离写盘'
  grep -q '测试隔离写盘' "$update_state/status.json"
  printf 'v2.2.29\n' >"$update_run/inbox/request"
  [[ $(read_update_request) == v2.2.29 ]]
)
echo '通过 动态投毒验证：工作目录与 PYTHONPATH 标准库阴影均无法劫持 install.sh'

# 3) 15-F-10 能力预检：旧版二进制缺 caddy/relay 支持时须在写入任何配置前拦截。
(
  app="$work/old-app"
  ip_renew_unit="$work/renew"
  mkdir -p "$app"
  printf '#!/usr/bin/env bash\n# auto|http|alpn|reuse\n' >"$app/install.sh"
  cat >"$app/colab-nexus" <<'STUB'
#!/usr/bin/env bash
echo '验证方式：auto、http、alpn、reuse、webroot'
STUB
  chmod 700 "$app/install.sh" "$app/colab-nexus"
  systemctl() { echo ''; }
  source <(sed -n '/^die() /p; /^ip_require_support() {$/,/^}$/p' "$script")
  ip_validation=reuse
  ip_require_support
  for mode in caddy relay; do
    if (ip_validation=$mode; ip_require_support) >"$work/support.log" 2>&1; then
      echo "错误：旧版不支持 $mode 时未前置拦截" >&2
      exit 1
    fi
    grep -Fq "尚不支持 $mode" "$work/support.log"
  done
  printf '#!/usr/bin/env bash\n# auto|http|alpn|reuse|caddy\n' >"$app/install.sh"
  cat >"$app/colab-nexus" <<'STUB'
#!/usr/bin/env bash
echo '验证方式：auto、http、alpn、reuse、caddy、webroot 或 relay'
echo '  -relay-listen string'
STUB
  chmod 700 "$app/install.sh" "$app/colab-nexus"
  for mode in caddy relay; do
    ip_validation=$mode
    ip_require_support
  done
)
echo '通过 ip_require_support 根据当前策略前置核验 caddy 与 relay 能力'

# 4) 15-F-11：cleanup 中 Caddy 回滚失败须容错并保留现场备份，不中断清理与恢复提示。
(
  tmp="$work/caddy-tmp"
  mkdir -p "$tmp" "$work/ro-dir"
  printf '# before\n' >"$tmp/Caddyfile.before"
  printf '# site\n' >"$tmp/site.before"
  caddyfile="$work/ro-dir/Caddyfile"
  site="$work/ro-dir/site.caddy"
  printf '# changed\n' >"$caddyfile"
  chmod 500 "$work/ro-dir"
  chmod 400 "$caddyfile"
  rc=0
  (
    set -euo pipefail
    ip_rollback=0 ip_nginx_challenge='' rollback_nginx=0 rollback_proxy=1
    had_site=1 previously_active=1 preserve_tmp=0
    systemctl() { return 0; }
    source <(sed -n '/^say() /p; /^cleanup() {$/,/^}$/p' "$script")
    trap cleanup EXIT
    exit 1
  ) >"$work/caddy-cleanup.log" 2>&1 || rc=$?
  chmod 700 "$work/ro-dir" "$caddyfile"
  [[ $rc == 1 ]]
  [[ -d $tmp && -f $tmp/Caddyfile.before ]]
  grep -Fq '自动还原 Caddy 配置失败' "$work/caddy-cleanup.log"
)
echo '通过 cleanup 中 Caddy 回滚容错：cp 失败不中断并保留原配置副本与手工指引'

# 5) 15-F-11 静态核对：activate_ip_certificate 使用 mktemp + mv -fT 原子写入 auto-renew。
python3 -I - "$script" <<'PY'
import pathlib, sys
installer = pathlib.Path(sys.argv[1]).read_text(encoding="utf-8")
unit = installer.split('cat > "$tmp/update-service" <<UNIT\n', 1)[1].split('\nUNIT', 1)[0]
hooks = [line for line in unit.splitlines() if line.startswith("ExecStopPost=")]
assert hooks == ["ExecStopPost=-$menu_cmd --finish-panel-update", "ExecStopPost=-/bin/sleep 3"]
assert "StartLimitIntervalSec=10s" in unit and "StartLimitBurst=5" in unit
print("通过 自更新服务收尾失败仍执行节流")
body = installer.split("\nactivate_ip_certificate() {\n", 1)[1].split("\n}\n", 1)[0]
assert 'mktemp "$ip_dir/.auto-renew-XXXXXXXX"' in body, "auto-renew 未使用临时文件"
assert 'mv -fT -- "$renewfile" "$ip_dir/auto-renew"' in body, "auto-renew 未使用原子重命名"
assert '> "$ip_dir/auto-renew"' not in body, "auto-renew 仍存在非原子截断重定向"
print("通过 activate_ip_certificate 使用临时文件与 mv -fT 原子落盘 auto-renew")
PY

# 6) Caddy 首次启用失败回滚撤销开机自启（previously_enabled=0 -> disable --now；previously_enabled=1 -> stop）。
for prev_en in 0 1; do
  caddy_log="$work/caddy-en-$prev_en.calls"
  : >"$caddy_log"
  rc=0
  (
    set -euo pipefail
    tmp="$work/caddy-en-$prev_en"
    mkdir -p "$tmp"
    printf '# before\n' >"$tmp/Caddyfile.before"
    caddyfile="$work/caddy-en-$prev_en-Caddyfile"
    site="$work/caddy-en-$prev_en-site.caddy"
    printf '# after\n' >"$caddyfile"
    ip_rollback=0 ip_nginx_challenge='' rollback_nginx=0 rollback_proxy=1
    had_site=0 previously_active=0 previously_enabled=$prev_en preserve_tmp=0
    systemctl() { printf '%s\n' "$*" >>"$caddy_log"; return 0; }
    source <(sed -n '/^say() /p; /^cleanup() {$/,/^}$/p' "$script")
    trap cleanup EXIT
    exit 1
  ) >/dev/null 2>&1 || rc=$?
  [[ $rc == 1 ]]
  if [[ $prev_en == 0 ]]; then
    grep -Fxq 'disable --now caddy' "$caddy_log"
  else
    grep -Fxq 'stop caddy' "$caddy_log"
    ! grep -Fq 'disable' "$caddy_log"
  fi
done
echo '通过 Caddy 首次启用失败回滚按原开机自启状态精准撤销 enable'

# 7) enable_ip 子壳在信号中断（SIGTERM）时必须触发 ip_nginx_cleanup 清理宿主机 Nginx 临时配置与目录（直接提取并运行真实 enable_ip）。
(
  flag="$work/subshell-cleaned"
  ready_file="$work/subshell-entered"
  rm -f "$flag" "$ready_file"
  mkdir -p "$work/eip/app" "$work/eip/conf" "$work/eip/tmp" "$work/eip/unit.d"
  printf 'enable_ip() { :; }\n' >"$work/eip/app/install.sh"
  (
    set -euo pipefail
    app="$work/eip/app" conf="$work/eip/conf" tmp="$work/eip/tmp"
    unit="$work/eip/panel.service" ip_unit="$work/eip/unit.d/60-ip.conf" ip_dir="$work/eip/ip-https"
    service=panel.service user=$(id -un) action=ip-enable port=8765 public_port=8443 public_ip=198.51.100.10 ip_agree=1
    ip_rollback=0
    source <(sed -n '/^say() /p; /^die() /p; /^enable_ip() {$/,/^}$/p' "$script")
    require_managed() { :; }
    base_tools() { :; }
    saved() { case "$1" in domain) echo '';; port) echo "$port";; tag) echo v2.2.61;; esac; }
    save() { printf '%s\n' "$2" >"$conf/$1"; }
    health() { return 0; }
    occupied() { return 1; }
    check_database() { :; }
    ensure_admin() { return 0; }
    openssl() { printf 'cert\n' >"$tmp/cert.pem"; printf 'key\n' >"$tmp/key.pem"; }
    install() {
      local args=()
      while (($#)); do
        if [[ $1 == -g ]]; then shift 2; continue; fi
        args+=("$1"); shift
      done
      command install "${args[@]}"
    }
    ip_settings() { echo '[Service]'; }
    systemctl() { return 0; }
    wait_health() { return 0; }
    ip_ready() { return 0; }
    ip_nginx_cleanup() { printf 'cleaned\n' >"$flag"; }
    activate_ip_certificate() { touch "$ready_file"; sleep 20; }
    enable_ip
  ) &
  sub_pid=$!
  for _ in $(seq 1 80); do [[ -f $ready_file ]] && break; sleep 0.05; done
  [[ -f $ready_file ]] || { kill "$sub_pid" 2>/dev/null || true; echo '失败：真实 enable_ip 未进入 activate_ip_certificate' >&2; exit 1; }
  # 向子进程组内正在运行 activate_ip_certificate 的子壳发送 SIGTERM
  child_pid=$(pgrep -P "$sub_pid" | head -n 1 || true)
  kill -TERM "${child_pid:-$sub_pid}" 2>/dev/null || true
  wait "$sub_pid" || true
  [[ -f $flag ]] || { echo '失败：真实 enable_ip 子壳收到 SIGTERM 未触发 ip_nginx_cleanup' >&2; exit 1; }
)
echo '通过 enable_ip 真实子壳注册退出与信号陷阱，中断时触发宿主机 Nginx 临时校验清理'

# 8) sync_panel_updates 委托已落盘新版 $app/install.sh --sync-panel-updates 执行单元同步。
(
  app="$work/delegated-app"
  mkdir -p "$app"
  marker_out="$work/delegated.out"
  cat >"$app/install.sh" <<STUB
#!/usr/bin/env bash
# --sync-panel-updates
printf '%s|%s|%s\n' "\$*" "\${COLAB_FLEET_HOLDING_LOCK:-0}" "\${COLAB_FLEET_SYNC_DELEGATED:-0}" >"$marker_out"
STUB
  chmod 700 "$app/install.sh"
  action=upgrade
  source <(sed -n '/^sync_panel_updates() {$/,/^}$/p' "$script")
  exec 9>"$work/fake.lock"
  sync_panel_updates
  exec 9>&-
  [[ $(cat "$marker_out") == '--sync-panel-updates|1|1' ]] || { echo "委托同步参数异常：$(cat "$marker_out")" >&2; exit 1; }
)
echo '通过 sync_panel_updates 委托新版已安装脚本立即落地单元模板同步'
