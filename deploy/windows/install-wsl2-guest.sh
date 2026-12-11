#!/usr/bin/env bash
# 由 Windows 启动器送入所选 WSL 发行版的 bash。
set -euo pipefail
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
cd /
umask 077

repo=yys9253462-gif/colab-fleet
app=/opt/colab-nexus-v2
conf=/etc/colab-nexus-v2
data=/var/lib/colab-nexus-v2
service=colab-nexus-v2.service
user=colab-nexus-svc

die() { printf 'NEXUS_WSL_ERROR=%s\n' "$*"; exit 1; }
# 只传递包名和已知提示，下载地址及软件源配置留在子进程内。
installer_progress() {
  local line file info previous='' action name size
  local collecting='^[[:space:]]*Collecting[[:space:]]+([A-Za-z0-9][A-Za-z0-9._-]{0,100})([[:space:];([]|[<>=!~]|$)'
  local transfer='^[[:space:]]*(Downloading|Using cached)[[:space:]]+([^[:space:]]+)'
  local wheel='^([A-Za-z0-9][A-Za-z0-9._]{0,100})-[A-Za-z0-9][A-Za-z0-9.%_+!-]*-[A-Za-z0-9._-]+\.whl(\.metadata)?$'
  local bytes='\(([0-9]+(\.[0-9]+)? (bytes|kB|MB|GB|KiB|MiB|GiB))\)[[:space:]]*$'
  while IFS= read -r line; do
    info=''
    if [[ $line =~ $collecting ]]; then
      info="NEXUS_WSL_PACKAGE=${BASH_REMATCH[1]}"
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
    fi
    if [[ -n $info && $previous != "$info" ]]; then printf '%s\n' "$info"; previous=$info; fi
  done
  return 0
}
valid_port() { [[ $1 =~ ^[1-9][0-9]{0,4}$ && $1 -ge 1024 && $1 -le 65535 ]]; }
[[ $# == 1 ]] && valid_port "$1" || die '需要 1024 至 65535 之间的建议端口。'
[[ -d /run/systemd/system && $(< /proc/1/comm) == systemd ]] ||
  die "请在「${WSL_DISTRO_NAME:-当前发行版}」的 /etc/wsl.conf 中将 [boot] 下的 systemd 设为 true。保存工作并重启该发行版后，再次打开云卡启动器。"

if [[ ! -e $conf/managed ]]; then
  # 原安装器要求自行确认没有模式标记的保留数据，避免无人值守时替旧数据猜测运行模式。
  if [[ -e /var/lib/colab-nexus-v2-retained && ! -f /var/lib/colab-nexus-v2-retained-mode ]]; then
    die '发现旧安装保留的数据。请先在当前发行版中核对其原运行模式，并按原安装说明恢复。'
  fi
  tmp=$(mktemp -d)
  trap 'rm -rf -- "$tmp"' EXIT
  # 首次缺下载工具时把面板必需的软件包一次装齐，避免反复刷新同一套 apt 索引。
  base_pkgs=()
  command -v curl >/dev/null || base_pkgs+=(curl)
  command -v python3 >/dev/null || base_pkgs+=(python3)
  command -v ss >/dev/null || base_pkgs+=(iproute2)
  [[ -f /etc/ssl/certs/ca-certificates.crt ]] || base_pkgs+=(ca-certificates)
  if ((${#base_pkgs[@]})); then
    echo 'NEXUS_WSL_ACTION=system-tools'
    apt-get -o Acquire::Retries=2 -o DPkg::Lock::Timeout=60 update -qq >/dev/null 2>&1 &&
      DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=60 install -y --no-install-recommends "${base_pkgs[@]}" 2>&1 | installer_progress ||
      die '无法安装系统工具，请检查软件源和网络后重试。'
  fi
  echo 'NEXUS_WSL_ACTION=panel-download'
  fetch=(curl --proto '=https' --proto-redir '=https' -fsSL --connect-timeout 10 --max-time 150 --retry 2)
  "${fetch[@]}" --max-filesize 2097152 "https://api.github.com/repos/$repo/releases/latest" -o "$tmp/release.json" ||
    die '无法从 GitHub 查询最新正式版，请检查网络或稍后重试。'
  # 标签和安装器摘要必须来自同一份正式发行回执。后续下载始终使用这个标签。
  release_info=$(python3 - "$tmp/release.json" 2>/dev/null <<'PY'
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
  "${fetch[@]}" "https://github.com/$repo/releases/download/$release/install.sh" -o "$tmp/install.sh" ||
    die '从 GitHub 下载安装器失败，请检查网络，然后重新打开云卡安装器。'
  printf '%s  %s\n' "$installer_sha" "$tmp/install.sh" | sha256sum --check --status ||
    die '安装器文件的 SHA-256 与正式发行不符，请重新下载。'
  bash "$tmp/install.sh" --install --tag "$release" --mode live --without-cli --port "$1" </dev/null 2>&1 | installer_progress ||
    die '安装未完成，处理上面的错误后再次打开云卡安装器即可重试。'
fi

[[ $(< "$conf/managed") == '星穹算力台 VPS 安装器 1' && $(< "$conf/repo") == "$repo" ]] ||
  die '找到其他来源的面板，请使用原安装方式维护。'
echo 'NEXUS_WSL_ACTION=panel-check'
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
  if owner_ready && probe /api/ready 2>/dev/null | python3 -c 'import sys,json; sys.exit(json.load(sys.stdin).get("ready") is not True)' 2>/dev/null; then
    break
  fi
  sleep 1
done
((i<30)) || die '面板尚未就绪或端口被其他程序占用。请在所选发行版中运行 sudo colab-fleet --status 核对服务。'
probe /api/health | python3 -c 'import sys,json; h=json.load(sys.stdin); sys.exit(h.get("mode") != "live" or h.get("status") != "ok")' ||
  die '现有面板未处于健康的真实模式，请先核对其设置和运行状态。'

printf 'NEXUS_WSL_PANEL=%s\n' "$port"
echo 'NEXUS_WSL_ACTION=cli-check'
cli_ready() {
  [[ -x $app/cli/bin/colab ]] &&
    runuser -u "$user" -- env HOME="$data" "$app/cli/bin/python" -c 'import keyrings.alt.file' >/dev/null &&
    runuser -u "$user" -- env HOME="$data" "$app/cli/bin/colab" version >/dev/null
}
if ! cli_ready; then
  echo 'NEXUS_WSL_ACTION=cli-install'
  PYTHONUNBUFFERED=1 PIP_PROGRESS_BAR=off PIP_NO_INPUT=1 bash "$app/install.sh" --install-cli </dev/null 2>&1 | installer_progress && cli_ready ||
    die '官方 Colab CLI 未就绪，请检查网络和 Python 软件源后重试。'
fi
printf 'NEXUS_WSL_READY=%s\n' "$port"
