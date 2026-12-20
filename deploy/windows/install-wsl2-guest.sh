#!/usr/bin/env bash
# 由 Windows 启动器送入所选 WSL 发行版的 bash。
set -euo pipefail
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
cd /
umask 077
unset PIP_USER PIP_TARGET PIP_PREFIX PYTHONUSERBASE PYTHONPATH PYTHONHOME

repo=yys9253462-gif/colab-fleet
app=/opt/colab-nexus-v2
conf=/etc/colab-nexus-v2
data=/var/lib/colab-nexus-v2
service=colab-nexus-v2.service
user=colab-nexus-svc

die() { printf 'NEXUS_WSL_ERROR=%s\n' "$*"; exit 1; }
# 只传递包名和已知提示，下载地址及软件源配置留在子进程内。
installer_progress() {
  local err_flag=${1:-}
  local line file info previous='' action name size
  local collecting='^[[:space:]]*Collecting[[:space:]]+([A-Za-z0-9][A-Za-z0-9._-]{0,100})([[:space:];([]|[<>=!~]|$)'
  local transfer='^[[:space:]]*(Downloading|Using cached)[[:space:]]+([^[:space:]]+)'
  local wheel='^([A-Za-z0-9][A-Za-z0-9._]{0,100})-[A-Za-z0-9][A-Za-z0-9.%_+!-]*-[A-Za-z0-9._-]+\.whl(\.metadata)?$'
  local bytes='\(([0-9]+(\.[0-9]+)? (bytes|kB|MB|GB|KiB|MiB|GiB))\)[[:space:]]*$'
  local last=$SECONDS rc
  while :; do
    # 只传存活信号。总时限仍由宿主和 CLI 的 timeout 控制。
    if IFS= read -r -t 45 line; then
      if ((SECONDS - last >= 45)); then echo NEXUS_WSL_HEARTBEAT; last=$SECONDS; fi
    else
      rc=$?
      ((rc > 128)) || break
      echo NEXUS_WSL_HEARTBEAT
      last=$SECONDS
      continue
    fi
    info=''
    if [[ $line =~ $collecting ]]; then
      info="NEXUS_WSL_PACKAGE=${BASH_REMATCH[1]}"
    elif [[ $line == 'Downloading cpython-'* || $line == 'Using CPython '* ]]; then
      info='NEXUS_WSL_ACTION=uv-python'
    elif [[ $line == 'Resolved '* ]]; then
      info='NEXUS_WSL_ACTION=uv-resolve'
    elif [[ $line == 'Prepared '* || ( $line == 'Downloading '*\(*MiB\) && $line != *'.whl'* ) ]]; then
      info='NEXUS_WSL_ACTION=uv-prepare'
    elif [[ $line == 'Installed '* ]]; then
      info='NEXUS_WSL_ACTION=cli-unpack'
    elif [[ $line =~ $transfer ]]; then
      action=download; [[ ${BASH_REMATCH[1]} != 'Using cached' ]] || action=cache
      file=${BASH_REMATCH[2]%%[?#]*}; file=${file##*/}
      [[ $file =~ $wheel ]] || continue
      name=${BASH_REMATCH[1]}
      size=''; if [[ $line =~ $bytes ]]; then size=${BASH_REMATCH[1]}; fi
      info="NEXUS_WSL_FILE=$action|$name|$size"
    elif [[ $line == 'Installing collected packages:'* ]]; then
      info='NEXUS_WSL_ACTION=cli-unpack'
    elif [[ $line == *'No space left on device'* ]]; then
      info='NEXUS_WSL_HINT=space'
    elif [[ $line == *'已有安装菜单正在更改此服务'* ]]; then
      info='NEXUS_WSL_HINT=lock'
    elif [[ $line == '安装器：'* ]]; then
      # 透出脱敏后的安装器中文错误摘要（严禁带出 URL 或凭据类字段），方便 Windows 启动器展示真实失败原因。
      if [[ $line != *'://'* && ! ${line,,} =~ (token|password|secret|cookie|api_key|apikey|bearer|sk-|hf_|ghp_) ]]; then
        info="NEXUS_WSL_ERROR=${line:0:240}"
        if [[ -n $err_flag ]]; then printf '%s\n' "${line:0:240}" > "$err_flag"; fi
      fi
    fi
    if [[ -n $info && $previous != "$info" ]]; then printf '%s\n' "$info"; previous=$info; fi
  done
  return 0
}
valid_port() { [[ $1 =~ ^[1-9][0-9]{0,4}$ && $1 -ge 1024 && $1 -le 65535 ]]; }
release_api_limited() {
  [[ $1 != 429 ]] || return 0
  [[ $1 == 403 ]] || return 1
  python3 -I - "$2" "$3" <<'PY'
import json
import re
import sys

# curl -D 可能先写入代理 CONNECT 或中间响应。只看最后一组响应头。
status = ""
headers = {}
with open(sys.argv[1], encoding="iso-8859-1") as stream:
    for line in stream:
        if line.startswith("HTTP/"):
            parts = line.split()
            status = parts[1] if len(parts) > 1 else ""
            headers.clear()
        elif ":" in line:
            name, value = line.split(":", 1)
            headers[name.lower()] = value.strip()
if status == "403" and (headers.get("x-ratelimit-remaining") == "0" or re.fullmatch(r"[0-9]+", headers.get("retry-after", ""))):
    sys.exit(0)
try:
    with open(sys.argv[2], encoding="utf-8") as stream:
        message = json.load(stream)["message"].lower()
except (ValueError, KeyError, TypeError, AttributeError):
    sys.exit(1)
limited = message.startswith(("api rate limit exceeded", "secondary rate limit exceeded")) or "exceeded a secondary rate limit" in message
sys.exit(0 if limited else 1)
PY
}
[[ $# == 1 ]] && valid_port "$1" || die '需要 1024 至 65535 之间的建议端口。'
[[ -d /run/systemd/system && $(< /proc/1/comm) == systemd ]] ||
  die "请在「${WSL_DISTRO_NAME:-当前发行版}」的 /etc/wsl.conf 中将 [boot] 下的 systemd 设为 true。保存工作并重启该发行版后，再次打开云卡启动器。"

check_owner() {
  [[ -f $conf/managed && -f $conf/repo && $(< "$conf/managed") == '星穹算力台 VPS 安装器 1' && $(< "$conf/repo") == "$repo" ]] ||
    die '找到其他来源的面板，请使用原安装方式维护。'
}

missing_tools() {
  command -v curl >/dev/null || echo curl
  command -v python3 >/dev/null || echo python3
  command -v ss >/dev/null || echo iproute2
  command -v ssh >/dev/null || echo openssh-client
  command -v runuser >/dev/null && command -v flock >/dev/null || echo util-linux
  command -v awk >/dev/null || echo mawk
  command -v timeout >/dev/null && command -v sha256sum >/dev/null && command -v mktemp >/dev/null || echo coreutils
  [[ -f $conf/managed ]] || command -v useradd >/dev/null || echo passwd
  [[ -s /etc/ssl/certs/ca-certificates.crt ]] || echo ca-certificates
}

ensure_tools() {
  local -a packages=()
  mapfile -t packages < <(missing_tools)
  ((${#packages[@]})) || return 0
  echo 'NEXUS_WSL_ACTION=system-tools'
  # PowerShell 通过 bash -s 发送本文件，不能把余下的脚本传给包管理器或安装钩子。
  apt-get -o Acquire::Retries=2 -o DPkg::Lock::Timeout=60 update -qq </dev/null 2>&1 | installer_progress &&
    DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=l apt-get -o Acquire::Retries=2 -o DPkg::Lock::Timeout=60 install -y --no-install-recommends --reinstall "${packages[@]}" </dev/null 2>&1 | installer_progress ||
    die '无法安装系统工具，请检查软件源和网络后重试。'
  [[ -z $(missing_tools) ]] || die '系统工具安装后仍不完整，请检查软件源和磁盘空间后重试。'
}

release_status() {
  local attempt status code
  # WSL 首次启动时 DNS 可能晚于 systemd 就绪。只重试短暂故障，限流仍立即走受校验的备用路径。
  for attempt in 1 2 3; do
    if status=$("${request[@]}" --max-time 25 --max-filesize 2097152 --dump-header "$tmp/api.headers" --write-out '%{http_code}' \
        "https://api.github.com/repos/$repo/releases/latest" -o "$tmp/release.json"); then
      case "$status" in
        502|503|504) ;;
        *) printf '%s' "$status"; return 0;;
      esac
    else
      code=$?
      case "$code" in
        6|7|18|28|52|55|56|92) ;;
        *) return 1;;
      esac
    fi
    ((attempt == 3)) || sleep "$attempt"
  done
  return 1
}

if [[ -e $conf/managed || -L $conf/managed ]]; then
  # 已有面板也需要这些依赖来核验端口与使用 SSH，不重新下载面板或执行升级。
  check_owner
  ensure_tools
else
  # 原安装器要求自行确认没有模式标记的保留数据，避免无人值守时替旧数据猜测运行模式。
  if [[ -e /var/lib/colab-nexus-v2-retained && ! -f /var/lib/colab-nexus-v2-retained-mode ]]; then
    die '发现旧安装保留的数据。请先在当前发行版中核对其原运行模式，并按原安装说明恢复。'
  fi
  ensure_tools
  tmp=$(mktemp -d) || die '无法创建临时安装目录，请检查 Linux 临时目录权限和可用空间。'
  trap 'rm -rf -- "$tmp"' EXIT
  echo 'NEXUS_WSL_ACTION=panel-download'
  request=(curl -q --proto '=https' --proto-redir '=https' -sS --connect-timeout 10 --max-time 150)
  fetch=("${request[@]}" --fail --location --retry 2 --max-filesize 2097152)
  api_status=$(release_status) || die '无法从 GitHub 查询最新正式版，请检查网络和 DNS 后重试。'
  release_root="https://github.com/$repo/releases"
  if [[ $api_status == 200 ]]; then
    # 标签和安装器摘要必须来自同一份正式发行回执。
    release_info=$(python3 -I - "$tmp/release.json" 2>/dev/null <<'PY'
import json
import re
import sys

with open(sys.argv[1], encoding="utf-8") as file:
    release = json.load(file)
tag = release["tag_name"]
number = r"(?:0|[1-9][0-9]*)"
if (release["draft"] is not False or release["prerelease"] is not False
        or len(tag) > 48 or not re.fullmatch(rf"v{number}\.{number}\.{number}", tag)):
    sys.exit(1)
assets = [asset for asset in release["assets"] if asset["name"] == "install.sh"]
if len(assets) != 1 or assets[0]["state"] != "uploaded":
    sys.exit(1)
digest = assets[0]["digest"]
if not re.fullmatch(r"sha256:[0-9a-fA-F]{64}", digest):
    sys.exit(1)
print(tag, digest[7:].lower())
PY
    ) || die 'GitHub 正式版信息无效或缺少唯一可校验的安装器 SHA-256，已取消安装。'
    read -r release installer_sha <<< "$release_info"
  elif release_api_limited "$api_status" "$tmp/api.headers" "$tmp/release.json"; then
    redirect=$("${request[@]}" --head -o /dev/null --write-out '%{http_code} %{redirect_url}' "$release_root/latest") ||
      die 'GitHub API 已限流，无法读取该仓库正式发行页，请稍后重试。'
    case "${redirect%% *}" in
      301|302|303|307|308) ;;
      *) die 'GitHub 正式发行页没有返回版本重定向，已取消安装。';;
    esac
    location=${redirect#* }
    release=${location#"$release_root/tag/"}
    number='(0|[1-9][0-9]*)'
    if [[ $location == "$release" || ${#release} -gt 48 || ! $release =~ ^v$number\.$number\.$number$ ]]; then
      die 'GitHub 正式发行页未指向同一仓库的正式版本，已取消安装。'
    fi
    "${fetch[@]}" "$release_root/download/$release/SHA256SUMS.txt" -o "$tmp/SHA256SUMS.txt" 2>&1 | installer_progress ||
      die '无法下载该正式版本的 SHA-256 清单，请稍后重试。'
    installer_sha=$(awk -v bom="$(printf '\357\273\277')" '
      NR == 1 && index($0, bom) == 1 { $0 = substr($0, length(bom) + 1) }
      { sub(/\r$/, "") }
      $2 == "install.sh" || $2 == "*install.sh" {
        n++; if (NF != 2 || length($1) != 64 || $1 !~ /^[[:xdigit:]]+$/) bad=1
        digest=tolower($1)
      }
      END { if (n != 1 || bad) exit 1; print digest }
    ' "$tmp/SHA256SUMS.txt") || die '正式版清单缺少唯一有效的安装器 SHA-256，已取消安装。'
  else
    die "GitHub 正式版查询返回 HTTP $api_status，请稍后重试。"
  fi
  "${fetch[@]}" "$release_root/download/$release/install.sh" -o "$tmp/install.sh" 2>&1 | installer_progress ||
    die '从 GitHub 下载安装器失败，请检查网络，然后重新打开云卡安装器。'
  printf '%s  %s\n' "$installer_sha" "$tmp/install.sh" | sha256sum --check --status ||
    die '安装器文件的 SHA-256 与正式发行不符，请重新下载。'
  rm -f -- "$tmp/install-err"
  bash "$tmp/install.sh" --install --tag "$release" --mode live --without-cli --port "$1" </dev/null 2>&1 | installer_progress "$tmp/install-err" || {
    if [[ -s $tmp/install-err ]]; then exit 1; fi
    die '安装未完成，处理上面的错误后再次打开云卡安装器即可重试。'
  }
  check_owner
fi
echo 'NEXUS_WSL_ACTION=panel-check'
[[ -f $conf/port && -r $conf/port ]] || die '面板端口记录缺失或不可读，请在所选发行版中运行 sudo colab-fleet --status 核对安装状态。'
port=$(< "$conf/port")
valid_port "$port" || die '已有面板的端口记录无效，请在所选发行版中用 sudo colab-fleet --status 核对。'
if ! systemctl is-active --quiet "$service"; then
  systemctl start "$service" || die '无法启动原面板，请在所选发行版中查看 systemctl status colab-nexus-v2。'
fi
# 启动单元后进程可能尚未监听。在同一命名空间核对实际监听者，避免把占用旧端口的其他面板当成目标。
owner_ready() {
  local pid
  pid=$(systemctl show -p MainPID --value "$service") && [[ $pid =~ ^[1-9][0-9]*$ ]] &&
    runuser -u "$user" -- ss -H -lntp "sport = :$port" |
      awk -v owner="pid=$pid," -v addr="127.0.0.1:$port" '$4==addr && index($0,owner){ok=1} END{exit !ok}'
}
base="http://127.0.0.1:$port"
probe() { curl --noproxy '*' -fsS --connect-timeout 1 --max-time 2 "$base$1"; }
for ((i=0; i<30; i++)); do
  if owner_ready && probe /api/ready 2>/dev/null | python3 -I -c 'import sys,json; sys.exit(json.load(sys.stdin).get("ready") is not True)' 2>/dev/null; then
    break
  fi
  sleep 1
done
((i<30)) || die '面板尚未就绪或端口被其他程序占用。请在所选发行版中运行 sudo colab-fleet --status 核对服务。'
probe /api/health | python3 -I -c 'import sys,json; h=json.load(sys.stdin); sys.exit(h.get("mode") != "live" or h.get("status") != "ok")' ||
  die '现有面板未处于健康的真实模式，请先核对其设置和运行状态。'

printf 'NEXUS_WSL_PANEL=%s\n' "$port"
echo 'NEXUS_WSL_ACTION=cli-check'
cli_ready() {
  [[ -x $app/cli/bin/colab ]] &&
    timeout -k 5 30 runuser -u "$user" -- env HOME="$data" "$app/cli/bin/python" -I -c 'import keyrings.alt.file' </dev/null >/dev/null &&
    timeout -k 5 30 runuser -u "$user" -- env HOME="$data" "$app/cli/bin/colab" version </dev/null >/dev/null
}
if ! cli_ready; then
  echo 'NEXUS_WSL_ACTION=cli-install'
  cli_err=''
  if [[ -n ${tmp:-} && -d ${tmp:-} ]]; then
    cli_err="$tmp/cli-err"
    rm -f -- "$cli_err"
  else
    cli_err=$(mktemp 2>/dev/null || true)
  fi
  if ! { PYTHONUNBUFFERED=1 PIP_PROGRESS_BAR=off PIP_NO_INPUT=1 timeout -k 15 "${NEXUS_WSL_CLI_TIMEOUT:-600}" bash "$app/install.sh" --install-cli </dev/null 2>&1 | installer_progress "$cli_err" && cli_ready; }; then
    if [[ -n $cli_err && -s $cli_err ]]; then
      [[ -n ${tmp:-} ]] || rm -f -- "$cli_err"
      exit 1
    fi
    [[ -n ${tmp:-} || -z $cli_err ]] || rm -f -- "$cli_err"
    die '官方 Colab CLI 未就绪，请检查网络和 Python 软件源后重试。'
  fi
  [[ -n ${tmp:-} || -z $cli_err ]] || rm -f -- "$cli_err"
fi
printf 'NEXUS_WSL_READY=%s\n' "$port"
