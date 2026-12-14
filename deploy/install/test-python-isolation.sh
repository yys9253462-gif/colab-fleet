#!/usr/bin/env bash
# 离线验证 E-11（全文件 python3 -I 隔离守卫与模块投毒抗性）、15-F-10 能力预检与 15-F-11 原子写盘/Caddy 回滚容错。
set -euo pipefail
umask 077
script=$(realpath "${1:-$(dirname "$0")/../../install.sh}")
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT

# 1) 静态守卫：扫描 install.sh 中所有 python3 命令调用，严禁遗漏 -I 隔离标志。
python3 -I - "$script" <<'PY'
import pathlib, re, sys

text = pathlib.Path(sys.argv[1]).read_text(encoding="utf-8")
violations = []
cmd_pattern = re.compile(r"(?:^|[;&|(\s`$])python3(?=\s)")
for lineno, line in enumerate(text.splitlines(), 1):
    stripped = line.lstrip()
    if stripped.startswith("#"):
        continue
    for m in cmd_pattern.finditer(line):
        rest = line[m.end():].lstrip()
        # 跳过纯包名/提示文案（如 python3-venv、python3:python3）
        if not rest or rest.startswith((":", "-", ")")):
            if rest.startswith("-I"):
                continue
            if rest.startswith("-") and not rest.startswith("-venv"):
                violations.append((lineno, line.strip()))
            continue
        violations.append((lineno, line.strip()))
if violations:
    for lineno, snippet in violations:
        print(f"未启用 -I 隔离模式：install.sh:{lineno}: {snippet}", file=sys.stderr)
    sys.exit(1)
print("通过 静态守卫：install.sh 全部 python3 调用均已启用 -I 隔离模式")
PY

# WSL 客体包含包检测命令，只检查实际解释器调用。
guest=$(realpath "$(dirname "$0")/../windows/install-wsl2-guest.sh")
python3 -I - "$script" "$guest" <<'PY'
from pathlib import Path
import re, sys
for name in sys.argv[1:]:
    invocations = re.findall(r'(?:\bpython3|/bin/python")\s+(-[a-zA-Z-]*)', Path(name).read_text(encoding="utf-8"))
    assert invocations and all(opt == "-I" for opt in invocations), (name, invocations)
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
body = pathlib.Path(sys.argv[1]).read_text(encoding="utf-8").split("\nactivate_ip_certificate() {\n", 1)[1].split("\n}\n", 1)[0]
assert 'mktemp "$ip_dir/.auto-renew-XXXXXXXX"' in body, "auto-renew 未使用临时文件"
assert 'mv -fT -- "$renewfile" "$ip_dir/auto-renew"' in body, "auto-renew 未使用原子重命名"
assert '> "$ip_dir/auto-renew"' not in body, "auto-renew 仍存在非原子截断重定向"
print("通过 activate_ip_certificate 使用临时文件与 mv -fT 原子落盘 auto-renew")
PY
