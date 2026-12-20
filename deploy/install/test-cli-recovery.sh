#!/usr/bin/env bash
# 只加载 CLI 安装函数。系统包、虚拟环境、Python 软件源及服务用户全部使用临时替身。
set -euo pipefail
script=$(realpath "${1:-install.sh}")
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
source <(sed -n '/^install_cli() {$/,/^health() {$/ { /^health() {$/!p; }' "$script")
mkdir "$work/bin"
export PATH="$work/bin:/usr/bin:/bin"
say() { printf '%s\n' "$*"; }
die() { printf '%s\n' "$*" >&2; exit 1; }
require_managed() { [[ $app == "$work/"*/app ]] || die '测试范围异常'; }
apt_install() {
  printf 'apt %s\n' "$*" >> "$fixture/events"
  [[ $1 == python3-venv ]] || die '意外的系统包'
  touch "$fixture/venv-ready"
}
ssh() { exit 1; }
runuser() {
  [[ $1 == -u && $2 == "$user" && $3 == -- && $4 == env && $5 == "HOME=$data" && $6 == "$app/cli/bin/"* ]] || die '用户或环境不正确'
  shift 5
  "$@"
}
timeout() {
  [[ $1 == -k && $2 == 5 && $3 == 30 && $4 == runuser ]] || die '限时调用错误'
  echo bounded >> "$fixture/events"
  shift 4
  runuser "$@"
}
python3() {
  # 系统解释器探测和两次 venv 尝试都必须隔离；虚拟环境内的 pip 另由 tool 替身核对。
  [[ $1 == -I ]] || die '系统 Python 缺少 -I 隔离参数'
  shift
  printf 'isolated %s\n' "$1" >> "$fixture/events"
  case "$1" in
    -c)
      [[ $# == 2 && $2 == *'sys.version_info < (3,12)'* ]] || die '意外的 Python 版本探测'
      [[ $branch == current ]];;
    -m)
      [[ $# == 3 && $2 == venv && ( $3 == "$app/cli" || $3 == "$app/cli-bootstrap" ) ]] || die '意外的解释器调用'
      [[ -f $fixture/venv-ready ]] || return 1
      printf 'create %s\n' "$(basename "$3")" >> "$fixture/events"
      mkdir -p "$3/bin"
      cp "$work/bin/tool" "$3/bin/python"
      # ensurepip 已记录 pip 版本但启动脚本丢失时，重建 venv 不会修好入口。
      if [[ ! -f $fixture/no-pip-wrapper ]]; then cp "$work/bin/tool" "$3/bin/pip"; fi;;
    *) die '意外的解释器调用';;
  esac
}
cat > "$work/bin/tool" <<'SCRIPT'
#!/usr/bin/env bash
set -euo pipefail
tool=$(basename "$0")
if [[ $tool == python ]]; then
  [[ $1 == -I ]] || exit 34
  shift
fi
[[ ! -v PIP_USER && ! -v PIP_TARGET && ! -v PYTHONUSERBASE ]] || exit 35
if [[ $tool == python && $1 == -c ]]; then
  [[ $2 == *keyrings.alt.file* && -f $fixture/keyring ]]
  exit
fi
if [[ $tool == colab ]]; then
  [[ $1 == version ]]
  exit
fi
if [[ $tool == uv && $1 == --version ]]; then echo "uv 0.12.3"; exit 0; fi
if [[ $tool == uv && $1 == python ]]; then exit 0; fi
if [[ $tool == uv && $1 == venv ]]; then
  mkdir -p "$fixture/app/cli/bin"
  cp "$0" "$fixture/app/cli/bin/python"
  exit
fi
printf '%s %s\n' "$tool" "$*" >> "$fixture/events"
if [[ " $* " == *' install '* && " $* " == *' uv==0.12.3 '* ]]; then
  if [[ -f $fixture/uv-installed && " $* " != *' --force-reinstall '* ]]; then exit; fi
  touch "$fixture/uv-installed"
  cp "$0" "$fixture/app/cli-bootstrap/bin/uv"
  exit
fi
[[ " $* " == *' google-colab-cli==0.8.1 '* && " $* " == *' keyrings.alt==5.0.2 '* ]] || exit 31
if [[ -f $fixture/offline ]]; then exit 32; fi
# 包管理器已记录相同版本时不重复解包，除非要求重新安装。
if [[ -f $fixture/installed && " $* " != *' --force-reinstall '* && " $* " != *' --reinstall '* ]]; then exit; fi
touch "$fixture/installed"
cp "$0" "$fixture/app/cli/bin/colab"
if [[ ! -f $fixture/broken ]]; then touch "$fixture/keyring"; fi
SCRIPT
chmod +x "$work/bin/tool"

init() {
  branch=$1; fixture=$work/$2
  export fixture
  app=$fixture/app; tmp=$fixture/tmp; data=$fixture/home; user=test-service
  mkdir -p "$app" "$tmp" "$data"
  : > "$fixture/events"
}
run() {
  # 独立子进程保留安装器 set -e 行为。
  set +e
  (set -e; export PIP_USER=1 PIP_TARGET="$work/not-allowed" PYTHONUSERBASE="$work/not-allowed"; install_cli) > "$fixture/out" 2>&1
  result=$?
  set -e
}
failed=0
check() {
  local label=$1; shift
  if "$@"; then printf '通过 %s\n' "$label"; else printf '失败 %s\n' "$label"; failed=$((failed+1)); fi
}
for branch in current legacy; do
  init "$branch" "$branch-interrupted"
  run
  check "$branch 缺 venv 自动补装" test "$result" == 0
  check "$branch 系统 Python 版本探测使用 -I" test "$(grep -c '^isolated -c$' "$fixture/events")" == 1
  check "$branch venv 首建与重试均使用 -I" test "$(grep -c '^isolated -m$' "$fixture/events")" == 2
  check "$branch 只补装一次 venv" test "$(grep -c '^apt python3-venv$' "$fixture/events")" == 1
  if [[ $branch == current ]]; then
    check '当前解释器只建一个 CLI 环境' test "$(grep -c '^create ' "$fixture/events")" == 1
  fi
  mv "$app/cli/bin/colab" "$fixture/interrupted"
  run
  check "$branch 同版本入口丢失可恢复" test "$result" == 0
  cp "$work/bin/tool" "$app/cli/bin/colab"
  mv "$fixture/keyring" "$fixture/lost-keyring"
  run
  check "$branch 同版本凭据组件丢失可恢复" test -f "$fixture/keyring"
  touch "$fixture/keyring"
  : > "$fixture/events"
  touch "$fixture/offline"
  run
  check "$branch 已安装离线复用" test "$result" == 0
  check "$branch 复用时不下载" test "$(grep -c 'install ' "$fixture/events")" == 0
  check "$branch 复用探针有超时" test "$(grep -c '^bounded' "$fixture/events")" == 2
done
init legacy interrupted-uv
touch "$fixture/uv-installed"
run
check '旧 Python 引导器只剩版本记录时补回 uv' test "$result" == 0
init current missing-pip
touch "$fixture/no-pip-wrapper"
run
check '没有 pip 命令入口时用解释器安装' test "$result" == 0
init current broken
touch "$fixture/broken"
run
check '版本正常但依赖无法导入时不报成功' test "$result" != 0
init current offline
touch "$fixture/offline"
run
check '首次断网不能误报就绪' test "$result" != 0
mv "$fixture/offline" "$fixture/reconnected"
run
check '恢复联网后可重试' test "$result" == 0
# S65（S64-A33-06）：系统 Python >=3.12 下若 $app/cli/bin/python 为悬空断链，install_cli 须在调 venv 前清理损坏目录。
init current s65-dangling-venv
touch "$fixture/venv-ready"
mkdir -p "$app/cli/bin"
ln -s /nonexistent/python3.11 "$app/cli/bin/python"
touch "$app/cli/stale-marker"
run
check 'S65 断链虚拟环境重建前自动清理并恢复' test "$result" == 0 -a ! -e "$app/cli/stale-marker"
(( failed == 0 ))
