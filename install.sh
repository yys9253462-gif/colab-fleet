#!/usr/bin/env bash
# 星穹算力台 VPS 安装与维护。支持 Debian / Ubuntu、systemd 和 GitHub Releases。
set -euo pipefail
umask 077

app=/opt/colab-nexus-v2
data=/var/lib/colab-nexus-v2
conf=/etc/colab-nexus-v2
service=colab-nexus-v2.service
unit=/etc/systemd/system/$service
menu_cmd=/usr/local/bin/colab-fleet
user=colab-nexus-svc
caddyfile=/etc/caddy/Caddyfile
site=/etc/caddy/colab-nexus-v2.caddy
include="import $site"
marker="星穹算力台 VPS 安装器 1"
action=menu repo='' tag='' port='' mode='' domain='' with_cli=0 offline='' dry=0
tmp='' rollback_proxy=0 previously_active=0 had_site=0

say() { printf '%s\n' "$*"; }
die() { printf '安装器：%s\n' "$*" >&2; exit 1; }
help_text() {
  cat <<'HELP'
星穹算力台 VPS 安装菜单（Debian / Ubuntu，systemd，x86_64 或 ARM64）
  bash install.sh
  bash install.sh --install [--repo 所有者/仓库] [--tag v版本] [--port 8765]
                  [--mode live|simulation] [--with-cli] [--domain panel.example.com]
  bash install.sh --upgrade [--tag v版本]
  bash install.sh --bind-domain panel.example.com
  bash install.sh --install-cli | --status | --remove
  --dry-run  检查参数和计划。--assets-dir 目录  从本地发行包及其 SHA256SUMS.txt 安装，须指定 --tag。
  --remove  移除本安装器的程序、服务和域名入口，保留业务数据、服务用户及升级备份。
首次公网访问前需在安装终端设置管理员口令，或通过 SSH 转发在浏览器中完成初始化。
HELP
}
value() { [[ $# -ge 2 && -n $2 && $2 != --* ]] || die "$1 需要参数"; }
choose_action() { [[ $action == menu ]] || die '每次只能选择一个操作'; action=$1; }
while (($#)); do
  case "$1" in
    --install|--upgrade|--status|--install-cli|--remove) choose_action "${1#--}";;
    --bind-domain) value "$@"; choose_action bind; domain=$2; shift;;
    --repo|--tag|--port|--mode|--domain|--assets-dir)
      value "$@"; case "$1" in
        --repo) repo=$2;; --tag) tag=$2;; --port) port=$2;; --mode) mode=$2;;
        --domain) domain=$2;; --assets-dir) offline=$2;;
      esac; shift;;
    --with-cli) with_cli=1;; --dry-run) dry=1;; -h|--help) help_text; exit 0;;
    *) die "未知参数 $1，请使用 --help";;
  esac; shift
done

managed() { [[ -f $conf/managed && $(cat "$conf/managed") == "$marker" ]]; }
require_managed() { managed || die '没有找到由本安装器管理的实例'; }
saved() { if [[ -f $conf/"$1" ]]; then cat "$conf/$1"; fi; }
save() { printf '%s\n' "$2" > "$conf/$1.new"; mv -fT "$conf/$1.new" "$conf/$1"; }
ask() { local answer; printf '%s [%s]：' "$1" "$2" >&2; IFS= read -r answer || die '已取消输入'; printf '%s\n' "${answer:-$2}"; }

if [[ $action == menu ]]; then
  [[ -t 0 ]] || die '交互菜单需要终端。请先下载脚本再执行，自动安装可传 --install'
  cat <<'MENU'
星穹算力台
  1  安装服务            2  绑定或更换域名，申请 HTTPS
  3  查看状态            4  升级程序
  5  安装官方 Colab CLI  6  卸载程序并保留数据
  0  退出
MENU
  choice=$(ask '请选择' "$(if managed; then echo 3; else echo 1; fi)")
  case "$choice" in
    1) action=install
       if ! managed; then
         domain=${domain:-$(ask '访问域名，直接回车使用 SSH 本地转发' '')}
         mode=${mode:-$(ask '运行模式，live 连接云端，simulation 用于演练' live)}
         port=${port:-$(ask '本地监听端口，auto 自动避开占用' auto)}
         if [[ $mode == live && $with_cli == 0 && $(ask '同时安装官方 Colab CLI？y/n' y) == y ]]; then with_cli=1; fi
       fi;;
    2) action=bind; domain=${domain:-$(ask '访问域名' "$(saved domain)")};;
    3) action=status;; 4) action=upgrade;; 5) action=install-cli;;
    6) [[ $(ask '确认卸载程序并保留数据？输入 yes' no) == yes ]] || exit 0; action=remove;;
    0) exit 0;; *) die '请选择 0 至 6';;
  esac
fi

if managed; then repo=${repo:-$(saved repo)}; port=${port:-$(saved port)}; mode=${mode:-$(saved mode)}; fi
repo=${repo:-yys9253462-gif/colab-fleet}
port=${port:-auto}; mode=${mode:-live}
[[ $port == auto || ( $port =~ ^[1-9][0-9]{0,4}$ && $port -ge 1024 && $port -le 65535 ) ]] || die '端口应为 auto 或 1024 至 65535'
[[ $mode == live || $mode == simulation ]] || die '运行模式应为 live 或 simulation'
valid_tag() { [[ $1 =~ ^[vV]?[0-9][A-Za-z0-9.+_-]{0,79}$ ]]; }
[[ -z $tag ]] || valid_tag "$tag" || die '发行标签格式不正确'
[[ -z $repo || $repo =~ ^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9][A-Za-z0-9._-]*$ ]] || die '仓库应填写 GitHub 的所有者/仓库名'
[[ -z $offline || ( -d $offline && -n $tag ) ]] || die '离线安装需要可读发行目录和 --tag'
if [[ -n $domain || $action == bind ]]; then
  domain=${domain,,}
  [[ ${#domain} -le 253 && $domain =~ ^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]([a-z0-9-]{0,61}[a-z0-9])?$ ]] || die '请输入完整公网域名，例如 panel.example.com'
fi
if [[ $action == install || $action == upgrade ]]; then [[ -n $repo ]] || die '请通过 --repo 所有者/仓库名指定发行来源'; fi
if ((dry)); then say "操作 $action，发行源 $repo，版本 ${tag:-最新稳定版}，回环端口 $port，模式 $mode，域名 ${domain:-无}"; exit 0; fi
[[ $EUID == 0 ]] || die '请用 root 身份运行，例如 sudo bash install.sh'
[[ -f /etc/debian_version && -d /run/systemd/system ]] || die '本安装器支持使用 systemd 启动的 Debian 和 Ubuntu'
exec 9>/run/lock/colab-nexus-v2.install.lock
flock -n 9 || die '已有安装菜单正在更改此服务'
tmp=$(mktemp -d)
cleanup() {
  local code=$?
  trap - EXIT INT TERM
  if ((rollback_proxy)); then
    cp -p -- "$tmp/Caddyfile.before" "$caddyfile"
    if ((had_site)); then cp -p -- "$tmp/site.before" "$site"; else rm -f -- "$site"; fi
    if ((previously_active)); then systemctl reload caddy || say '需要手工检查 Caddy 重载'; else systemctl stop caddy || true; fi
    say '已还原本次操作之前的反代配置。'
  fi
  rm -rf -- "$tmp"
  exit "$code"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

apt_install() { apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends "$@"; }
base_tools() {
  local pkgs=() pair
  for pair in curl:curl python3:python3 ss:iproute2; do command -v "${pair%:*}" >/dev/null || pkgs+=("${pair#*:}"); done
  [[ -f /etc/ssl/certs/ca-certificates.crt ]] || pkgs+=(ca-certificates)
  if ((${#pkgs[@]})); then apt_install "${pkgs[@]}"; fi
}
occupied() { [[ -n $(ss -H -lnt "sport = :$1") ]]; }
select_port() {
  if [[ $port == auto ]]; then
    for ((port=8765; port<=8865; port++)); do if ! occupied "$port"; then return; fi; done
    die '未找到空闲端口，请使用 --port 手工指定'
  else
    if occupied "$port"; then die "端口 $port 已占用"; fi
  fi
}
https_get() { curl --proto '=https' --proto-redir '=https' -fsSL --connect-timeout 10 --max-time 300 --retry 2 "$@"; }
fetch_binary() {
  local arch asset base name
  case "$(uname -m)" in x86_64) arch=amd64;; aarch64|arm64) arch=arm64;; *) die '当前发行包仅支持 amd64 和 arm64';; esac
  asset=colab-nexus-v2-linux-$arch
  if [[ -z $tag ]]; then
    tag=$(https_get "https://api.github.com/repos/$repo/releases/latest" | python3 -c 'import json,sys; print(json.load(sys.stdin)["tag_name"])')
    valid_tag "$tag" || die '发行源返回了无效的版本标签'
  fi
  base="https://github.com/$repo/releases/download/$tag"
  for name in "$asset" install.sh SHA256SUMS.txt; do
    if [[ -n $offline ]]; then cp -- "$offline/$name" "$tmp/$name"
    else https_get "$base/$name" -o "$tmp/$name"; fi
  done
  for name in "$asset" install.sh; do
    awk -v name="$name" '$2==name && NF==2 && length($1)==64 && $1~/^[[:xdigit:]]+$/ {print tolower($1)"  "name;n++} END {if(n!=1)exit 1}' "$tmp/SHA256SUMS.txt" >> "$tmp/check" || die '校验清单缺失或重复'
  done
  (cd "$tmp"; sha256sum --status -c check) || die '发行文件 SHA-256 不匹配'
  bash -n "$tmp/install.sh" || die '菜单脚本不完整'
  mv "$tmp/$asset" "$tmp/binary"
}

install_cli() {
  require_managed
  if [[ -x $app/cli/bin/colab ]] && runuser -u "$user" -- env HOME="$data" "$app/cli/bin/python" -c 'import keyrings.alt.file' &&
      runuser -u "$user" -- env HOME="$data" "$app/cli/bin/colab" version; then say '官方 Colab CLI 可用。'; return; fi
  command -v ssh >/dev/null || apt_install openssh-client
  # Python 低于 3.12 的 Debian / Ubuntu 使用独立解释器，系统 Python 保持原样。
  if ! python3 -m venv "$app/cli-bootstrap"; then apt_install python3-venv; python3 -m venv "$app/cli-bootstrap"; fi
  if python3 -c 'import sys; sys.exit(sys.version_info < (3,12))'; then
    python3 -m venv "$app/cli"
    "$app/cli/bin/pip" --disable-pip-version-check install 'google-colab-cli==0.8.1' keyrings.alt
  else
    "$app/cli-bootstrap/bin/pip" --disable-pip-version-check install uv
    export UV_PYTHON_INSTALL_DIR="$app/python" UV_CACHE_DIR="$tmp/uv-cache"
    "$app/cli-bootstrap/bin/uv" python install --no-bin 3.12
    "$app/cli-bootstrap/bin/uv" venv --allow-existing --python 3.12 "$app/cli"
    "$app/cli-bootstrap/bin/uv" pip install --python "$app/cli/bin/python" 'google-colab-cli==0.8.1' keyrings.alt
  fi
  chmod -R a+rX "$app/cli"
  if [[ -d $app/python ]]; then chmod -R a+rX "$app/python"; fi
  runuser -u "$user" -- env HOME="$data" "$app/cli/bin/colab" version
}

health() {
  curl --noproxy '*' -fsS --max-time 2 "http://127.0.0.1:$port/api/health" |
    python3 -c 'import json,sys; h=json.load(sys.stdin); norm=lambda v: v[1:] if v.startswith("v") else v; sys.exit(h["status"]!="ok" or (sys.argv[1]!="" and norm(h["version"])!=norm(sys.argv[1])))' "$1" &&
    curl --noproxy '*' -fsS --max-time 2 "http://127.0.0.1:$port/api/ready" >/dev/null
}
wait_health() {
  local attempt; for attempt in {1..30}; do
    if systemctl is-active --quiet "$service" && health "$1" 2>/dev/null; then return 0; fi
    sleep 1
  done; return 1
}
access_hint() {
  printf '服务仅监听 http://127.0.0.1:%s 。在自己的电脑运行：\n' "$port"
  printf '  ssh -N -L %s:127.0.0.1:%s 用户@VPS地址\n' "$port" "$port"
  printf '保持 SSH 连接，在本机浏览器打开 http://127.0.0.1:%s 。\n' "$port"
}
ensure_admin() {
  python3 - "$port" <<'PY'
import getpass, json, sys, urllib.request
opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
base = "http://127.0.0.1:" + sys.argv[1] + "/api/auth/"
def initialized():
    with opener.open(base + "status", timeout=5) as response:
        return json.load(response)["initialized"] is True
if initialized():
    sys.exit(0)
try:
    with open("/dev/tty", "w") as tty:
        print("首次绑定域名需要先设置本机管理员口令，输入时不会显示。", file=tty, flush=True)
        password = getpass.getpass("初始管理员口令（12 至 128 位）：", stream=tty)
        repeated = getpass.getpass("再次输入：", stream=tty)
except (OSError, EOFError, KeyboardInterrupt):
    sys.exit("请先通过 SSH 本地转发在面板设置管理员口令，再绑定域名。")
if not 12 <= len(password) <= 128 or password != repeated:
    sys.exit("两次口令需要一致且长 12 至 128 位。")
req = urllib.request.Request(base + "setup", data=json.dumps({"password":password}).encode(),
                             headers={"Content-Type":"application/json"})
with opener.open(req, timeout=30):
    pass
if not initialized():
    sys.exit("未确认管理员初始化成功。")
PY
}

proxy_transaction() {
  # 只接管由该安装器创建的单独文件。共享 Caddyfile 仅增删一行明确的 import。
  local operation=$1 old_domain current_pid
  old_domain=$(saved domain)
  if ! command -v caddy >/dev/null; then
    if occupied 80 || occupied 443; then die '80/443 已被其他服务占用。请在现有反代配置域名并转发至本机服务端口。'; fi
    apt_install caddy
  fi
  [[ -f $caddyfile && ! -L $caddyfile ]] || die "只支持常规的 $caddyfile，可为自定义反代手工添加站点"
  if systemctl is-active --quiet caddy; then
    previously_active=1
    current_pid=$(systemctl show caddy --property=MainPID --value)
    python3 - "$current_pid" "$caddyfile" <<'PY'
import sys
args = open("/proc/" + str(int(sys.argv[1])) + "/cmdline","rb").read().decode().split("\0")
if "--resume" in args or not any(pair == ("--config", sys.argv[2]) for pair in zip(args,args[1:])):
    sys.exit("检测到 Caddy 使用其他配置，已停止自动修改。")
PY
  elif occupied 80 || occupied 443; then die '其他程序正在使用 80/443，请配置现有反代'; fi
  if [[ -e $site || -L $site ]]; then
    [[ -n $old_domain && -f $site && ! -L $site && $(head -1 "$site") == "# $marker" ]] || die "已有其他站点文件 $site"
    cp -p "$site" "$tmp/site.before"; had_site=1
  elif [[ -n $old_domain ]]; then die "之前绑定的站点文件 $site 已被移走，请先核对"; fi
  if [[ -z $old_domain ]] && grep -Fxq "$include" "$caddyfile"; then die '现有配置已引用同名站点文件'; fi
  # 检查磁盘配置和正在运行的配置一致；API 管理、未保存的配置留给管理员处理。
  caddy adapt --config "$caddyfile" --adapter caddyfile > "$tmp/base.json"
  if ((previously_active)); then
    curl --noproxy '*' -fsS --max-time 3 http://127.0.0.1:2019/config/ -o "$tmp/running.json" ||
      die '不能核对 Caddy 当前配置，请在现有反代手工添加站点'
    python3 - "$tmp/base.json" "$tmp/running.json" <<'PY'
import json,sys
if json.load(open(sys.argv[1])) != json.load(open(sys.argv[2])):
    sys.exit("Caddy 运行配置与磁盘不一致，已停止自动修改。")
PY
  fi
  if [[ $operation == add && $domain != "$old_domain" ]]; then
    python3 - "$tmp/base.json" "$domain" <<'PY'
import fnmatch,json,sys
def hosts(obj):
    if isinstance(obj,dict):
        for k,v in obj.items():
            if k=="host" and isinstance(v,list):
                yield from (s for s in v if isinstance(s,str))
            yield from hosts(v)
    elif isinstance(obj,list):
        for v in obj:
            yield from hosts(v)
if any(fnmatch.fnmatchcase(sys.argv[2], pat.lower()) for pat in hosts(json.load(open(sys.argv[1])))):
    sys.exit("此域名已由其他 Caddy 站点管理。")
PY
  fi
  cp -p "$caddyfile" "$tmp/Caddyfile.before"
  rollback_proxy=1
  if [[ $operation == remove ]]; then
    awk -v line="$include" '$0!=line' "$caddyfile" > "$tmp/Caddyfile.next"
    cat "$tmp/Caddyfile.next" > "$caddyfile"; rm -f "$site"
  else
    printf '# %s\n%s {\n\treverse_proxy 127.0.0.1:%s\n}\n' "$marker" "$domain" "$port" > "$tmp/site.next"
    install -m 0644 "$tmp/site.next" "$site"
    if ! grep -Fxq "$include" "$caddyfile"; then printf '\n%s\n' "$include" >> "$caddyfile"; fi
  fi
  caddy validate --config "$caddyfile" --adapter caddyfile > "$tmp/validation.log" 2>&1 || die '新站点未通过 Caddy 配置验证'
  if ((previously_active)); then systemctl reload caddy; else systemctl enable --now caddy; fi
  if [[ $operation == add ]]; then save domain "$domain"; else save domain ''; fi
  rollback_proxy=0
}

bind_domain() {
  require_managed; base_tools
  health '' || die '本地应用尚未就绪，暂时不能绑定域名'
  ensure_admin || { access_hint; die '公网入口尚未启用'; }
  proxy_transaction add
  if curl --noproxy '*' -fsS --resolve "$domain:443:127.0.0.1" --retry 3 --retry-all-errors --max-time 5 \
      "https://$domain/api/ready" -o "$tmp/public.json" 2>/dev/null &&
      python3 -c 'import json,sys; sys.exit(json.load(open(sys.argv[1])).get("ready") is not True)' "$tmp/public.json"; then
    say "HTTPS 证书和反代已通过本机 TLS 校验：https://$domain"
  else
    say "域名已交给 Caddy 自动申请和续期，暂未验证证书。请核对 $domain 的 A/AAAA、入站 80/443 和 journalctl -u caddy。"
  fi
}

write_unit() {
  cat > "$tmp/unit" <<UNIT
[Unit]
Description=星穹算力台
After=network-online.target
Wants=network-online.target
[Service]
User=$user
Group=$user
WorkingDirectory=$app
Environment=HOME=$data
Environment=COLAB_NEXUS_HOST=127.0.0.1
Environment=COLAB_NEXUS_PORT=$port
Environment=COLAB_NEXUS_MODE=$mode
Environment=COLAB_NEXUS_DATA_DIR=$data
Environment=COLAB_NEXUS_CLI_BIN=$app/cli/bin/colab
Environment=COLAB_NEXUS_TRUST_PROXY_HEADERS=true
Environment=COLAB_NEXUS_TRUSTED_PROXIES=127.0.0.1,::1
ExecStart=$app/colab-nexus serve
Restart=on-failure
RestartSec=3
UMask=0077
NoNewPrivileges=true
PrivateTmp=true
[Install]
WantedBy=multi-user.target
UNIT
  install -m 0644 "$tmp/unit" "$unit"
  systemctl daemon-reload
}
fresh_install() {
  if managed; then
    [[ $port == "$(saved port)" && $mode == "$(saved mode)" && $repo == "$(saved repo)" ]] || die '已安装。升级请使用 --upgrade，运行模式可在面板修改'
    if [[ -n $tag && $tag != "$(saved tag)" ]]; then die '更换版本请使用 --upgrade --tag'; fi
    health "$(saved tag)" || die '服务未就绪，请检查 systemctl status colab-nexus-v2'
    say '已安装且运行正常。'; return
  fi
  local target retained=0
  for target in "$app" "$unit" "$conf" "$menu_cmd"; do [[ ! -e $target && ! -L $target ]] || die "检测到原有 $target，请沿用其维护方式"; done
  [[ "$(systemctl show -p LoadState --value "$service")" == not-found ]] || die '检测到同名 systemd 服务，拒绝接管'
  if [[ -e $data || -L $data ]] || id "$user" >/dev/null 2>&1; then
    [[ -f /var/lib/colab-nexus-v2-retained && $(cat /var/lib/colab-nexus-v2-retained) == "$marker" && ! -L $data && -d $data ]] &&
      [[ $(stat -c %U "$data") == "$user" && $(id -gn "$user") == "$user" ]] || die '已有同名数据目录或系统用户，拒绝接管'
    retained=1
  fi
  base_tools; select_port; fetch_binary
  if ((!retained)); then
    useradd --system --user-group --home-dir "$data" --no-create-home --shell /usr/sbin/nologin "$user"
  fi
  install -d -m 0700 -o "$user" -g "$user" "$data"
  install -d -m 0755 "$app"; install -d -m 0700 "$conf"
  printf '%s\n' "$marker" > /var/lib/colab-nexus-v2-retained
  install -m 0755 "$tmp/binary" "$app/colab-nexus"
  install -m 0755 "$tmp/install.sh" "$app/install.sh"
  install -d -m 0755 /usr/local/bin; ln -s "$app/install.sh" "$menu_cmd"
  save port "$port"; save mode "$mode"; save repo "$repo"; save tag "$tag"; save managed "$marker"
  write_unit
  if ! systemctl enable --now "$service" || ! wait_health "$tag"; then
    systemctl disable --now "$service" || true
    die "首次启动失败，日志见 journalctl -u $service。可运行 --remove 后重装，已有数据会保留"
  fi
  say "星穹算力台 $tag 已安装。下次可运行 sudo colab-fleet 打开菜单。"; access_hint
}

check_database() {
  python3 - "$data/nexus_v2.db" "${1:-}" <<'PY'
import sqlite3,sys
db=sqlite3.connect("file:"+sys.argv[1]+"?mode=ro",uri=True,timeout=5)
busy=db.execute("SELECT (SELECT count(*) FROM racer_tasks WHERE status IN ('pending','running')) + (SELECT count(*) FROM training_jobs WHERE status IN ('preparing','training','saving'))").fetchone()[0]
if busy:
    sys.exit("存在进行中的抢卡或训练任务，本次操作已停止。")
if sys.argv[2]:
    with sqlite3.connect(sys.argv[2]) as dest:
        db.backup(dest)
        if dest.execute("PRAGMA integrity_check").fetchall() != [("ok",)]:
            sys.exit("SQLite 备份未通过完整性校验。")
PY
}
upgrade() {
  require_managed; base_tools
  [[ $repo == "$(saved repo)" && $port == "$(saved port)" && $mode == "$(saved mode)" ]] || die '升级应沿用已安装来源、端口与模式'
  fetch_binary
  if cmp -s "$tmp/binary" "$app/colab-nexus" && cmp -s "$tmp/install.sh" "$app/install.sh" && health "$tag"; then say "当前已是 $tag"; return; fi
  check_database
  local dest
  install -d -m 0700 /var/backups/colab-nexus-v2
  dest=$(mktemp -d "/var/backups/colab-nexus-v2/upgrade-$(date -u +%Y%m%dT%H%M%SZ)-XXXXXX")
  cp -- "$app/colab-nexus" "$dest/colab-nexus"; cp -a -- "$conf" "$dest/config"
  check_database "$dest/nexus_v2.db"
  install -m 0755 "$tmp/binary" "$app/colab-nexus.new"; check_database
  mv -fT "$app/colab-nexus.new" "$app/colab-nexus"
  if ! systemctl restart "$service" || ! wait_health "$tag"; then
    install -m 0755 "$dest/colab-nexus" "$app/colab-nexus.recovery"; mv -fT "$app/colab-nexus.recovery" "$app/colab-nexus"
    if systemctl restart "$service" && wait_health "$(saved tag)"; then die "升级失败，上一版已恢复。备份 $dest"; fi
    die "升级失败，旧程序已还原但健康检查仍异常。数据库备份 $dest/nexus_v2.db"
  fi
  install -m 0755 "$tmp/install.sh" "$app/install.sh.new"; mv -fT "$app/install.sh.new" "$app/install.sh"
  save tag "$tag"; say "已升级到 $tag，原程序及通过完整性检查的数据库备份在 $dest"
}
remove_install() {
  require_managed
  if [[ -f $data/nexus_v2.db ]]; then check_database; fi
  if [[ -n $(saved domain) ]]; then proxy_transaction remove; fi
  systemctl disable --now "$service"; rm -f "$unit"; systemctl daemon-reload
  if [[ -L $menu_cmd && $(readlink "$menu_cmd") == "$app/install.sh" ]]; then rm -f "$menu_cmd"; fi
  local dir
  for dir in "$app/cli" "$app/cli-bootstrap" "$app/python"; do rm -rf -- "$dir"; done
  rm -f "$app/colab-nexus" "$app/colab-nexus.new" "$app/colab-nexus.recovery" "$app/install.sh" "$app/install.sh.new"
  rmdir "$app" || say "目录 $app 含其他文件，已保留。"
  rm -f "$conf"/{managed,port,mode,repo,tag,domain}
  rmdir "$conf" || say "目录 $conf 含其他文件，已保留。"
  say "服务已卸载。原数据保留在 $data，同机重装会重新使用。"
}
case "$action" in
  install) fresh_install
           if [[ -n $domain ]]; then bind_domain; fi
           if ((with_cli)); then
             say '面板已可用。官方 CLI 可独立重试：sudo colab-fleet --install-cli'
             install_cli
           fi;;
  bind) bind_domain;; upgrade) upgrade;; install-cli) base_tools; install_cli;; remove) remove_install;;
  status) require_managed; say "版本 $(saved tag)，回环端口 $port，初装模式 $mode，域名 $(saved domain)"
          systemctl is-active "$service"; health "$(saved tag)" || die '健康检查未通过'; say '本地服务就绪。';;
esac
