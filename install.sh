#!/usr/bin/env bash
# colab-fleet-upgrade-protocol: final-snapshot-v1
# 星穹算力台 VPS 安装与维护。支持 Debian / Ubuntu、systemd 和 GitHub Releases。
set -euo pipefail
umask 077

app=/opt/colab-nexus-v2
data=/var/lib/colab-nexus-v2
backup_dir=/var/backups/colab-nexus-v2
conf=/etc/colab-nexus-v2
service=colab-nexus-v2.service
unit=/etc/systemd/system/$service
menu_cmd=/usr/local/bin/colab-fleet
user=colab-nexus-svc
caddyfile=/etc/caddy/Caddyfile
site=/etc/caddy/colab-nexus-v2.caddy
include="import $site"
marker="星穹算力台 VPS 安装器 1"
action=menu repo='' tag='' port='' mode='' domain='' with_cli='' offline='' dry=0
interactive=0 https_verified=0
public_ip='' public_port='' ip_rollback=0
ip_unit="$unit.d/60-colab-fleet-ip.conf"
ip_dir="$app/ip-https"
ip_acme_dir="$conf/ip-acme"
ip_renew_unit=/etc/systemd/system/colab-fleet-ip-renew
ip_ca_bundle=/etc/ssl/certs/ca-certificates.crt
ip_agree=0
ip_validation=auto ip_webroot='' ip_relay_listen='' ip_method_given=0
ip_nginx_challenge='' ip_nginx_expected_layout='' ip_nginx_reloaded=0 ip_nginx_webroot='' ip_nginx_probe=''
ip_nginx_recovery_pending=0 ip_nginx_webroot_id=''
ip_nginx_marker="# $marker · IP 证书临时校验"
ip_nginx_stale_dirs=(/etc/nginx/sites-enabled /etc/nginx/conf.d)
tmp='' rollback_proxy=0 previously_active=0 previously_enabled=0 had_site=0
caddy_stage='' site_stage='' caddy_validate_tmp=''
upgrade_phase=none upgrade_dest='' upgrade_unit_refreshed=0 upgrade_validation_fd='' pause_lease=''
nginx_site='' nginx_challenge='' nginx_new_renewal='' rollback_nginx=0 preserve_tmp=0
nginx_cert_hook='/usr/local/bin/colab-fleet --reload-certificate'
official_repo=yys9253462-gif/colab-fleet
update_run=/run/colab-fleet-update
update_state=/var/lib/colab-fleet-updater
update_unit=/etc/systemd/system/colab-fleet-update
install_lock_dir=/run/colab-nexus-v2
install_lock_file=$install_lock_dir/install.lock
update_tmpfiles=/etc/tmpfiles.d/colab-fleet-update.conf

say() { printf '%s\n' "$*"; }
die() { printf '安装器：%s\n' "$*" >&2; exit 1; }
help_text() {
  cat <<'HELP'
星穹算力台 VPS 安装菜单（Debian / Ubuntu，systemd，x86_64 或 ARM64）
  bash install.sh                 打开交互菜单，可选域名证书、公网 IP 或 SSH 转发
  colab-fleet                     已安装后重新打开菜单
  菜单 8                          开启或关闭公网 IP 的 HTTPS 入口，独立于域名
  菜单 9                          为现有公网 IPv4 申请 Let's Encrypt 证书并自动续期
  以下为自动化参数，不显示选择菜单。
  bash install.sh --install [--repo 所有者/仓库] [--tag v版本] [--port 8765]
                  [--without-cli] [--domain panel.example.com]
  bash install.sh --upgrade [--tag v版本]
  bash install.sh --bind-domain panel.example.com
  bash install.sh --ip-certificate --agree-tos  确认同意 Let's Encrypt 条款并为已有 IP 入口启用自动签发
    [--ip-validation auto|http|alpn|reuse|caddy|webroot|relay] [--ip-webroot 网站根目录] [--ip-relay-listen 127.0.0.1:18080]
  bash install.sh --renew-ip-certificate       检查已启用的 IP 证书，仅需续期时申请
  bash install.sh --reload-certificate   核对其他 Nginx 站点配置，并加载已签发的面板证书
  bash install.sh --install-cli | --status | --remove
  bash install.sh --enable-panel-updates   为已有官方安装启用面板内一键更新
  全新安装使用真实模式。联网首装默认安装官方 Colab CLI，自有主机可传 --without-cli。
  离线附件默认只安装面板。可在联网后运行 sudo colab-fleet --install-cli，或首装时显式传 --with-cli。
  --dry-run  检查参数和计划。--assets-dir 目录  从本地发行包及其 SHA256SUMS.txt 安装，须指定 --tag。
  --remove  移除本安装器的程序、服务及公网入口，保留业务数据、服务用户及升级备份。
  --purge   彻底卸载，包括数据库、账号、升级备份及专用服务用户。只能在终端确认。
  --purge --dry-run  仅预览清理范围，不删除文件。
首次公网访问前需在安装终端设置管理员口令，或通过 SSH 转发在浏览器中完成初始化。
HELP
}
value() { [[ $# -ge 2 && -n $2 && $2 != --* ]] || die "$1 需要参数"; }
choose_action() { [[ $action == menu ]] || die '每次只能选择一个操作'; action=$1; }
while (($#)); do
  case "$1" in
    --install|--upgrade|--status|--install-cli|--remove|--purge|--reload-certificate|--enable-panel-updates|--sync-panel-updates|--process-panel-update|--finish-panel-update) choose_action "${1#--}";;
    --bind-domain) value "$@"; choose_action bind; domain=$2; shift;;
    --ip-certificate|--renew-ip-certificate) choose_action "${1#--}";;
    --agree-tos) ip_agree=1;;
    --ip-validation) value "$@"; ip_validation=$2; ip_method_given=1; shift;;
    --ip-webroot) value "$@"; ip_webroot=$2; ip_method_given=1; shift;;
    --ip-relay-listen) value "$@"; ip_relay_listen=$2; ip_method_given=1; shift;;
    --repo|--tag|--port|--mode|--domain|--assets-dir)
      value "$@"; case "$1" in
        --repo) repo=$2;; --tag) tag=$2;; --port) port=$2;; --mode) mode=$2;;
        --domain) domain=$2;; --assets-dir) offline=$2;;
      esac; shift;;
    --with-cli|--without-cli)
      cli_value=1; [[ $1 != --without-cli ]] || cli_value=0
      [[ -z $with_cli || $with_cli == "$cli_value" ]] || die '--with-cli 与 --without-cli 只能选择一个'
      with_cli=$cli_value;;
    --dry-run) dry=1;; -h|--help) help_text; exit 0;;
    *) die "未知参数 $1，请使用 --help";;
  esac; shift
done

if ((!dry && EUID != 0)); then
  if [[ $action == purge && ! -t 0 ]]; then die '彻底卸载需要在交互终端预览并确认。'; fi
  die '请用 root 身份运行，例如 sudo colab-fleet 或 sudo bash install.sh'
fi
managed() { [[ -f $conf/managed && -r $conf/managed && $(cat "$conf/managed") == "$marker" ]]; }
require_managed() { managed || die '没有找到由本安装器管理的实例'; }
saved() { if [[ -f $conf/"$1" && -r $conf/"$1" ]]; then cat "$conf/$1"; fi; }
save() { printf '%s\n' "$2" > "$conf/$1.new" && mv -fT "$conf/$1.new" "$conf/$1" || { rm -f -- "$conf/$1.new" 2>/dev/null || true; return 1; }; }
ask() { local answer; printf '%s [%s]：' "$1" "$2" >&2; IFS= read -r answer || die '已取消输入'; printf '%s\n' "${answer:-$2}"; }

ask_yes_no() {
  local answer
  while :; do
    answer=$(ask "$1（y/n）" "$2") || return 1
    case ${answer,,} in
      y|yes|是|1) echo y; return;;
      n|no|否|0) echo n; return;;
      *) echo '请输入 y（是）或 n（否），直接回车使用括号中的默认值。' >&2;;
    esac
  done
}
valid_domain() {
  [[ ${#1} -le 253 && $1 =~ ^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]([a-z0-9-]{0,61}[a-z0-9])?$ ]]
}
valid_port() { [[ $1 == auto || ( $1 =~ ^[1-9][0-9]{0,4}$ && $1 -ge 1024 && $1 -le 65535 ) ]]; }
ask_domain() {
  local value
  echo '请先将域名解析到本机。若有 AAAA 记录，也要指向本机。请在防火墙和安全组放行 TCP 80、443。' >&2
  while :; do
    value=$(ask '面板域名（例如 panel.example.com，输入 0 取消）' "$1") || return 1
    [[ $value != 0 ]] || return 0
    value=${value,,}
    value=${value#https://}; value=${value#http://}; value=${value%/}
    if valid_domain "$value"; then printf '%s\n' "$value"; return; fi
    echo '域名格式有误，请输入完整域名，不要带端口或路径。' >&2
  done
}
ask_port() {
  local value
  while :; do
    value=$(ask '面板本地端口，直接回车自动选择' auto) || return 1
    if [[ -n $public_ip && $value == "$public_port" ]]; then
      echo '本地端口不能与公网 HTTPS 端口相同，请换一个端口或按回车自动选择。' >&2
      continue
    fi
    if valid_port "$value"; then printf '%s\n' "$value"; return; fi
    echo '请输入 auto 或 1024 至 65535 之间的端口。' >&2
  done
}

# 交互发生在依赖安装之前。只用本机网络信息建议地址，不向第三方网站查询 IP。
public_ipv4() {
  [[ $1 =~ ^(0|[1-9][0-9]{0,2})\.(0|[1-9][0-9]{0,2})\.(0|[1-9][0-9]{0,2})\.(0|[1-9][0-9]{0,2})$ ]] || return 1
  local a=${BASH_REMATCH[1]} b=${BASH_REMATCH[2]} c=${BASH_REMATCH[3]} d=${BASH_REMATCH[4]}
  ((a>0 && a<224 && b<256 && c<256 && d<256 &&
    a!=10 && a!=127 && !(a==100 && b>=64 && b<=127) && !(a==169 && b==254) &&
    !(a==172 && b>=16 && b<=31) && !(a==192 && (b==168 || (b==0 && (c==0 || c==2)) || (b==88 && c==99))) &&
    !(a==198 && (b==18 || b==19 || (b==51 && c==100))) && !(a==203 && b==0 && c==113)))
}
read_ip_settings() {
  local extra=''
  local -a lines=()
  [[ -f $conf/ip-https && ! -L $conf/ip-https ]] || return 1
  mapfile -t lines < "$conf/ip-https" || return 1
  ((${#lines[@]} == 1)) || return 1
  IFS=' ' read -r public_ip public_port extra <<<"${lines[0]}" || return 1
  [[ -z $extra && $public_port != auto ]] && public_ipv4 "$public_ip" && valid_port "$public_port"
}
# IP_METHOD_BEGIN
ip_webroot_allowed() {
  # 定时器使用 PrivateTmp。临时目录不适合保存网站配置，也不能填容器内的路径。
  local path=$1
  [[ $path == /* && $path != / && $path != *[[:cntrl:]]* && $path != *//* &&
     $path/ != */../* && $path/ != */./* ]] || return 1
  case "$path/" in
    /tmp/*|/var/tmp/*|/run/*|/var/run/*|/etc/*|/root/*|/dev/*|/proc/*|/sys/*|/boot/*|/var/lib/*|/var/log/*|/var/backups/*|/var/cache/*|/var/spool/*) return 1;;
    /bin/*|/sbin/*|/lib/*|/lib64/*|/opt/colab-nexus-v2/*|/usr/bin/*|/usr/lib/*|/usr/sbin/*|/usr/local/bin/*|/usr/local/sbin/*) return 1;;
    */.ssh/*|*/.gnupg/*|*/.git/*|*/.well-known/*|*\\*) return 1;;
  esac
  case ${path%/} in /home|/usr|/var|/opt) return 1;; esac
}
ip_relay_listen_allowed() {
  local raw=$1 host port a b c d
  [[ $raw =~ ^(0|[1-9][0-9]{0,2})\.(0|[1-9][0-9]{0,2})\.(0|[1-9][0-9]{0,2})\.(0|[1-9][0-9]{0,2}):([1-9][0-9]{0,4})$ ]] || return 1
  a=${BASH_REMATCH[1]} b=${BASH_REMATCH[2]} c=${BASH_REMATCH[3]} d=${BASH_REMATCH[4]} port=${BASH_REMATCH[5]}
  host="$a.$b.$c.$d"
  ((10#$a<256 && 10#$b<256 && 10#$c<256 && 10#$d<256 && 10#$port>=1024 && 10#$port<=65535)) || return 1
  [[ $host != 0.0.0.0 ]] || return 1
  ((10#$a==127 || 10#$a==10 || (10#$a==172 && 10#$b>=16 && 10#$b<=31) || (10#$a==192 && 10#$b==168) || (10#$a==169 && 10#$b==254)))
}
validate_ip_method() {
  local relay=${ip_relay_listen:-}
  case $ip_validation in
    auto|http|alpn|reuse|caddy)
      [[ -z $ip_webroot ]] || die '仅网站目录验证可以指定 --ip-webroot。'
      [[ -z $relay ]] || die '仅反代转发协作可以指定 --ip-relay-listen。';;
    webroot)
      [[ -z $relay ]] || die '网站目录验证不能同时指定 --ip-relay-listen。'
      ip_webroot_allowed "$ip_webroot" || die '请提供网站根目录的绝对路径，不能使用系统目录、临时目录或路径跳转。';;
    relay)
      [[ -z $ip_webroot ]] || die '反代转发协作不能同时指定 --ip-webroot。'
      ip_relay_listen_allowed "$relay" || die '请提供合法的本机回环或私网/容器网桥监听地址（格式 IP:端口，端口 1024 至 65535，例如 127.0.0.1:18080）。';;
    *) die '验证方式仅支持 auto、http、alpn、reuse、caddy、webroot、relay。';;
  esac
}
read_ip_validation() {
  local file=$conf/ip-validation
  local -a lines=()
  ip_validation=auto ip_webroot='' ip_relay_listen=''
  if [[ -e $file || -L $file ]]; then
    [[ -f $file && ! -L $file && $(stat -c %s "$file") -le 4096 ]] || die '证书验证配置异常，拒绝读取。'
    mapfile -t lines < "$file"
    ((${#lines[@]}==1 || ${#lines[@]}==2)) || die 'IP 验证配置格式错误。'
    ip_validation=${lines[0]}
    if [[ $ip_validation == relay ]]; then
      ip_relay_listen=${lines[1]:-}
    else
      ip_webroot=${lines[1]:-}
    fi
    validate_ip_method
  fi
}
ip_method_hint() {
  case $ip_validation in
    auto) say '验证方式：自动。优先使用 TCP 80 / 443，均被占用时自动识别并复用网站、Caddy 零停机内存协作或宿主机 Nginx 临时校验。';;
    reuse) say '验证方式：自动复用公网 TCP 80 的已有网站，无需填写目录。';;
    caddy) say '验证方式：Caddy 零停机内存协作（不改磁盘配置、不重启容器）。';;
    http) say '验证方式：HTTP-01，公网 TCP 80 需要空闲且放行。';;
    alpn) say '验证方式：TLS-ALPN-01，公网 TCP 443 需要空闲且直达本机。';;
    webroot) say "验证方式：网站目录 $ip_webroot，复用公网 TCP 80 的现有网站。";;
    relay) say "验证方式：反代转发协作（临时监听 ${ip_relay_listen:-}，由现有反代转发公网 80 的验证路径）。";;
  esac
}
# IP_METHOD_END

show_ip_ports() {
  local p rows
  command -v ss >/dev/null || return 0
  for p in 80 443; do
    if rows=$(ss -H -lnt "sport = :$p" 2>/dev/null); then
      if [[ -n $rows ]]; then say "  TCP $p 已有监听"
      else say "  TCP $p 本机未发现监听，请核对公网入站规则"; fi
    fi
  done
}
suggest_relay_listen() {
  local gw='' cid='' sock=${docker_sock:-/run/docker.sock}
  if command -v docker >/dev/null 2>&1 && [[ -S $sock ]]; then
    # 隔离继承的远程 Docker 上下文并固定本机宿主套接字，仅匹配 TCP 80 端口映射。
    cid=$(env -u DOCKER_CONTEXT -u DOCKER_TLS_VERIFY -u DOCKER_CERT_PATH \
      DOCKER_HOST="unix://$sock" DOCKER_CONFIG=/proc/self \
      docker ps --format '{{.ID}} {{.Ports}}' 2>/dev/null |
      awk -v ip="${public_ip:-}" '
        {
          id = $1
          sub(/^[^[:space:]]+[[:space:]]*/, "")
          n = split($0, items, /[[:space:],]+/)
          for (i = 1; i <= n; i++) {
            if (items[i] ~ /\/tcp$/ && (index(items[i], "0.0.0.0:80->") == 1 || index(items[i], "[::]:80->") == 1 || index(items[i], ":::80->") == 1 || (ip != "" && index(items[i], ip ":80->") == 1))) {
              print id
              exit
            }
          }
        }
      ' || true)
    if [[ -n $cid ]]; then
      gw=$(env -u DOCKER_CONTEXT -u DOCKER_TLS_VERIFY -u DOCKER_CERT_PATH \
        DOCKER_HOST="unix://$sock" DOCKER_CONFIG=/proc/self \
        docker inspect --format '{{range .NetworkSettings.Networks}}{{if .Gateway}}{{.Gateway}}{{"\n"}}{{end}}{{end}}' -- "$cid" 2>/dev/null |
        awk '/^(10\.|172\.(1[6-9]|2[0-9]|3[01])\.|192\.168\.)/{print; exit}' || true)
    fi
  fi
  if [[ -n $gw ]]; then printf '%s:18080\n' "$gw"; else printf '127.0.0.1:18080\n'; fi
}
show_ip_relay_guide() {
  local target=$1 ip=${public_ip:-你的公网IP}
  say ''
  say '  请将以下任一 5 行配置加入现有反代并重载（不影响既有域名，无需挂载目录或重建容器）：'
  say "  ── Caddy 示例 ──"
  say "  http://$ip {"
  say "      handle /.well-known/acme-challenge/* { reverse_proxy $target }"
  say '      respond 404'
  say '  }'
  say "  ── Nginx 示例 ──"
  say "  server { listen 80; server_name $ip;"
  say "      location ^~ /.well-known/acme-challenge/ { proxy_pass http://$target; }"
  say '      location / { return 404; }'
  say '  }'
  say ''
}
ask_ip_method() {
  local choice default path listen_addr suggested ready
  # 只允许管理员在菜单里显式修复损坏的策略，定时续期仍须严格拒绝异常配置。
  if (read_ip_validation) 2>/dev/null; then read_ip_validation
  else
    say '原验证方式无法读取，请重新选择。取消会保留原设置。'
    ip_validation=auto ip_webroot='' ip_relay_listen=''
  fi
  case $ip_validation in auto) default=1;; http) default=2;; alpn) default=3;; webroot) default=4;; reuse) default=5;; relay) default=6;; caddy) default=7;; esac
  show_ip_ports
  say '  [1] 自动（推荐：空闲 80/443 → 复用网站 → Caddy/Nginx 零停机协作）'
  say '  [2] 只用 80（HTTP-01）    [3] 只用 443（TLS-ALPN-01）'
  say '  [4] 手动指定网站目录      [5] 只自动复用网站（不监听端口）'
  say '  [6] 反代转发协作（免挂载目录，适用于 Docker/NPM/Traefik/自定义反代）'
  say '  [7] 仅用 Caddy 零停机内存协作（不改磁盘配置、不重启容器）'
  say '  [0] 取消，原设置不变'
  while :; do
    choice=$(ask '选择验证方式，后续续期也会使用' "$default")
    case $choice in
      1) ip_validation=auto ip_webroot='' ip_relay_listen=''; break;;
      2) ip_validation=http ip_webroot='' ip_relay_listen=''; break;;
      3) ip_validation=alpn ip_webroot='' ip_relay_listen=''; break;;
      5) ip_validation=reuse ip_webroot='' ip_relay_listen=''; break;;
      7) ip_validation=caddy ip_webroot='' ip_relay_listen=''; break;;
      4) say '请填公网 IP 默认网站在宿主机上的实际根目录，不要包含 .well-known/acme-challenge。'
         say '需要能从公网 http://该IP/.well-known/acme-challenge/ 读取该目录下的验证文件。'
         path=$(ask '网站根目录（例如 /var/www/html，输入 0 取消）' "$ip_webroot")
         [[ $path != 0 ]] || { say '已取消，原设置不变。'; exit 0; }
         if ip_webroot_allowed "$path"; then ip_validation=webroot ip_webroot=$path ip_relay_listen=''; break; fi
         say '请提供可供网站访问的绝对目录，不能使用系统或临时目录。';;
      6) suggested=${ip_relay_listen:-$(suggest_relay_listen)}
         say '本机在验证期间临时监听该端口（仅 5～10 秒，签完立即关闭），请让现有反代转发公网 80 的验证路径到此地址。'
         listen_addr=$(ask '本机校验监听地址（宿主机反代用 127.0.0.1:18080，Docker 反代用网桥网关如 172.18.0.1:18080，输入 0 取消）' "$suggested")
         [[ $listen_addr != 0 ]] || { say '已取消，原设置不变。'; exit 0; }
         if ip_relay_listen_allowed "$listen_addr"; then
           ip_validation=relay ip_webroot='' ip_relay_listen=$listen_addr
           show_ip_relay_guide "$ip_relay_listen"
           ready=$(ask '配置完宿主机/容器反代后按回车开始预检（输入 0 暂缓取消）' '回车开始预检')
           [[ $ready != 0 ]] || { say '已取消，原设置不变。'; exit 0; }
           break
         fi
         say '请输入合法的本机回环或私网 IPv4:端口（端口 1024 至 65535），不要填 0.0.0.0 或公网 IP。';;
      0) say '已取消，原设置不变。'; exit 0;;
      *) say '请输入 0 至 7 之间的选项。';;
    esac
  done
}
ask_ip() {
  local address='' value
  read -r _ _ address _ <<<"${SSH_CONNECTION:-}"
  if ! public_ipv4 "$address"; then
    address=''
    local candidate
    while IFS= read -r candidate; do
      public_ipv4 "$candidate" || continue
      if [[ -n $address && $address != "$candidate" ]]; then
        say '检测到多个公网 IPv4，请填写本次要绑定的地址。'
        address=''
        break
      fi
      address=$candidate
    done < <(ip -4 -o addr show scope global 2>/dev/null | awk '{split($4,p,"/"); print p[1]}' || true)
  fi
  say '请核对云厂商控制台的公网 IPv4，支持直接为 IP 申请 HTTPS 证书。'
  while :; do
    value=$(ask 'VPS 公网 IPv4（输入 0 取消公网访问）' "$address")
    [[ $value != 0 ]] || return 0
    if public_ipv4 "$value"; then public_ip=$value; break; fi
    say '请输入有效的公网 IPv4，不要填内网 IP、协议或端口。'
  done
  while :; do
    value=$(ask '公网 HTTPS 端口（需在云安全组及防火墙放行）' 8443)
    if [[ $value != auto && $value != "$port" ]] && valid_port "$value"; then public_port=$value; break; fi
    say '请输入 1024 至 65535 之间的端口，不能与面板本地端口相同。'
  done
  ask_ip_certificate
}
ask_ip_certificate() {
  local agree
  if [[ -n $offline ]]; then
    say '离线安装先使用自签名证书，联网后选 9 申请正式证书。'
    return
  fi
  say "  Let's Encrypt 免费 IP 证书 · 自动续期 · 无需域名"
  say '  验证优先使用 TCP 80，被占用时自动尝试 TCP 443。请放行可用的验证端口。'
  say '  两个端口均被占用时自动识别网站或 Docker 挂载目录，用临时文件验证，不停站、不重启容器。'
  say '  公网 IP 将列入公开证书日志。订户协议见 https://letsencrypt.org/repository/'
  agree=$(ask_yes_no "同意订户协议并开启自动签发？回车同意，选 n 保留自签或原证书" y)
  if [[ $agree == y ]]; then ip_agree=1; else ip_agree=0; fi
}

retained_marker=/var/lib/colab-nexus-v2-retained
retained_mode=/var/lib/colab-nexus-v2-retained-mode
purge_state=$retained_marker.purging
retained=0
if ! managed && [[ -d $data && -f $retained_marker && -r $retained_marker && $(cat "$retained_marker") == "$marker" ]]; then retained=1; fi

accent='' good='' muted='' warning='' danger='' reset=''
if [[ -t 1 && ${TERM:-dumb} != dumb && ! ${NO_COLOR+x} && ( $action == menu || $action == purge ) ]]; then
  accent=$'\033[1;96m' good=$'\033[1;92m' muted=$'\033[90m'
  warning=$'\033[1;93m' danger=$'\033[1;91m' reset=$'\033[0m'
fi
menu_item() { printf '  %s[%s]%s  %s\n' "$1" "$2" "$reset" "$3"; }
show_menu() {
  local version current_port current_domain state color
  printf '\n  %s◆  星穹算力台%s  %sVPS 安装与管理%s\n' "$accent" "$reset" "$muted" "$reset"
  say "  ${muted}────────────────────────────────────────${reset}"
  if managed; then
    version=$(saved tag)
    current_port=$(saved port)
    current_domain=$(saved domain)
    state=已安装 color=$good
    if ((!dry)) && command -v systemctl >/dev/null; then
      if systemctl is-active --quiet "$service" 2>/dev/null; then state=运行中
      else state=未运行 color=$warning; fi
    fi
    say "  ${color}● $state${reset}    ${version:-版本未知}    端口 ${current_port:-未知}"
    if [[ -n $current_domain ]]; then
      say "  域名  https://$current_domain"
    else
      say '  域名  未绑定，可选 2 配置 HTTPS'
    fi
    if [[ -s $conf/ip-https ]]; then
      if [[ -f $ip_dir/auto-renew ]]; then say '  公网 IP  已配置自动续期，选 3 查看证书状态'
      else say '  公网 IP  自签名证书，选 9 升级为正式证书'; fi
    fi
    default_choice=3
  elif [[ -f $purge_state ]]; then
    say "  ${warning}● 上次清理未完成，请选 7 继续${reset}"
    default_choice=0
  elif ((retained)); then
    say "  ${warning}● 已卸载 · 数据已保留${reset}"
    say '  选 1 恢复原面板，选 7 清除保留数据。'
    default_choice=0
  else
    say "  ${accent}● 未安装${reset}    首次使用请选 1"
    default_choice=1
  fi
  printf '\n  %s安装与访问%s\n' "$accent" "$reset"
  if managed; then menu_item "$accent" 1 '检查已有安装'
  elif [[ -f $purge_state ]]; then menu_item "$muted" 1 '清理完成后可重新安装'
  elif ((retained)); then menu_item "$accent" 1 '重新安装并恢复数据'
  else menu_item "$accent" 1 '安装面板（可选域名和 HTTPS）'; fi
  menu_item "$accent" 2 '绑定或更换域名，申请 HTTPS 证书'
  menu_item "$accent" 3 '查看状态和访问地址'
  menu_item "$accent" 8 '管理公网 IP 访问（无域名 HTTPS）'
  menu_item "$accent" 9 "申请或检查 Let's Encrypt 公网 IP 证书（自动续期）"
  printf '\n  %s维护%s\n' "$accent" "$reset"
  menu_item "$accent" 4 '升级到最新正式版'
  menu_item "$accent" 5 '安装或修复官方 Colab CLI'
  printf '\n  %s危险操作%s\n' "$warning" "$reset"
  menu_item "$warning" 6 '卸载程序，保留数据和备份'
  menu_item "$danger" 7 "${danger}彻底卸载，删除数据和备份${reset}"
  say "  ${muted}────────────────────────────────────────${reset}"
  menu_item "$muted" 0 '退出'
  echo
}

purge_preview() {
  say "${danger}彻底卸载 · 无法撤销${reset}"
  say "  程序与配置  $app、$conf"
  say "  数据库、管理员口令、账号授权与本地记录  $data"
  say "  全部升级备份  $backup_dir"
  say "  专用服务用户及同名组  $user"
  say '共享反向代理、证书和自行导出的外部备份不会删除。'
  say '不会释放 Google 云卡，仍在线的卡可能继续计费。'
}
confirm_purge() {
  local answer
  printf '确认清除以上内容，请输入大写 DELETE，回车取消：' >&2
  if ! IFS= read -r answer || [[ $answer != DELETE ]]; then
    say '已取消，未删除数据。'
    exit 0
  fi
}

if [[ $action == menu ]]; then
  [[ -t 0 ]] || die '交互菜单需要终端。请先下载脚本再执行，自动安装可传 --install'
  interactive=1
  show_menu
  while :; do
    choice=$(ask '请选择' "$default_choice")
    [[ $choice =~ ^[0-9]$ ]] && break
    say '请输入 0 至 9 之间的菜单编号。'
  done
  case "$choice" in
    1) action=install
       if ! managed; then
         if (( ! retained )); then say '本次首装使用真实模式。接入 Google 账号或自有主机后即可使用显卡。'; fi
         if [[ -z $domain ]]; then
           answer=$(ask_yes_no '是否现在绑定域名并自动申请 HTTPS 证书？' n)
           if [[ $answer == y ]]; then domain=$(ask_domain ''); fi
         fi
         if [[ -z $domain && $retained == 0 ]]; then
           answer=$(ask_yes_no '是否设置管理员口令后开启公网 IP 访问？所有 IPv4 网卡将监听 HTTPS，选 n 仅用 SSH' y)
           if [[ $answer == y ]]; then ask_ip; fi
         fi
         if [[ -z $domain && -z $public_ip ]]; then say '本次不开放公网访问。安装结束后会显示 SSH 转发方法。'; fi
         if [[ -z $port ]]; then port=$(ask_port); fi
         if [[ -z $with_cli && -z $offline && $retained == 0 ]]; then
           answer=$(ask_yes_no '是否一起安装官方 Colab CLI？使用 Google 云卡请选 y' y)
           if [[ $answer == y ]]; then with_cli=1; else with_cli=0; fi
         fi
       fi;;
    2) action=bind
       managed || die '尚未安装面板，请重新打开菜单选择 1，安装时即可绑定域名。'
       if [[ -z $domain ]]; then domain=$(ask_domain "$(saved domain)"); fi
       [[ -n $domain ]] || { say '已取消绑定，原设置不变。'; exit 0; };;
    3) action=status;; 4) action=upgrade;; 5) action=install-cli;;
    6) [[ $(ask '确认卸载程序并保留数据？输入 yes' no) == yes ]] || exit 0; action=remove;;
    7) action=purge;;
    8) require_managed
       say '切换入口会短暂重启面板，已绑定的域名不受影响。'
       if [[ -e $conf/ip-https ]]; then
         answer=$(ask_yes_no '是否关闭公网 IP 访问并移除该入口的证书和专用续期配置？' n)
         [[ $answer == y ]] || exit 0
         action=ip-disable
       else
         answer=$(ask_yes_no '是否开启公网 IP 访问？所有 IPv4 网卡将监听 HTTPS' n)
         [[ $answer == y ]] || exit 0
         port=$(saved port)
         ask_ip
         [[ -n $public_ip ]] || exit 0
         action=ip-enable
       fi;;
    9) require_managed
       [[ -s $conf/ip-https ]] || die '请先选 8 开启公网 IP 访问。'
       read_ip_settings || die '公网 IP 配置异常，请先核对安装记录。'
       if [[ -f $ip_dir/auto-renew ]]; then
         say '已同意自动签发，将检查定时器和证书有效期。'
         ip_agree=1
       else
         ask_ip_certificate
         ((ip_agree)) || { say '已取消申请，原证书不变。'; exit 0; }
       fi
       ask_ip_method
       ip_method_given=1
       action=ip-certificate;;
    0) exit 0;;
  esac
fi

saved_mode=''
if managed; then
  repo=${repo:-$(saved repo)}; port=${port:-$(saved port)}; saved_mode=$(saved mode)
elif [[ $action == install && $retained == 1 ]]; then
  if [[ -f $retained_mode ]]; then
    saved_mode=$(cat "$retained_mode")
  elif [[ -z $mode ]]; then
    die '发现旧版卸载保留的数据，但未记录初装模式。请核对旧实例，用 --install --mode live 恢复真实实例，或用 --install --mode simulation 恢复原演练实例。'
  fi
fi
if [[ -n $saved_mode ]]; then
  [[ $saved_mode == live || $saved_mode == simulation ]] || die '已有实例的模式记录无效，请核对安装记录'
  if [[ $action == install || $action == upgrade ]]; then
    [[ -z $mode || $mode == "$saved_mode" ]] || die "已有实例使用 $saved_mode，安装和升级将沿用该模式。请移除 --mode 参数重试。"
  fi
fi
mode=${mode:-${saved_mode:-live}}
repo=${repo:-yys9253462-gif/colab-fleet}
port=${port:-auto}
valid_port "$port" || die '端口应为 auto 或 1024 至 65535'
[[ $mode == live || $mode == simulation ]] || die '请移除 --mode 参数。全新安装使用真实模式（live）。'
if [[ $action == install && $mode == simulation && $retained == 0 ]] && ! managed; then
  die '全新安装使用真实模式（live）。请移除 --mode simulation 后重新安装。'
fi
if [[ -z $with_cli ]]; then
  with_cli=0
  if [[ $action == install && $mode == live && -z $offline ]] && ! managed; then with_cli=1; fi
fi
valid_tag() { [[ $1 =~ ^[vV]?[0-9][A-Za-z0-9.+_-]{0,79}$ ]]; }
[[ -z $tag ]] || valid_tag "$tag" || die '发行标签格式不正确'
[[ -z $repo || $repo =~ ^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9][A-Za-z0-9._-]*$ ]] || die '仓库应填写 GitHub 的所有者/仓库名'
[[ -z $offline || ( -d $offline && -n $tag ) ]] || die '离线安装需要可读发行目录和 --tag'
if [[ -n $domain || $action == bind ]]; then
  domain=${domain,,}
  valid_domain "$domain" || die '请输入完整公网域名，例如 panel.example.com'
fi
if [[ $action == install || $action == upgrade ]]; then [[ -n $repo ]] || die '请通过 --repo 所有者/仓库名指定发行来源'; fi
if ((ip_method_given)) && [[ $action != ip-certificate ]]; then die '验证方式参数仅可与 --ip-certificate 一起使用。'; fi
if [[ $action == ip-certificate || $action == renew-ip-certificate ]]; then
  require_managed
  [[ -s $conf/ip-https ]] || die '没有已启用的公网 IP 入口，请先在菜单选 8。'
  [[ $action != ip-certificate || $ip_agree == 1 ]] || die "请先阅读 https://letsencrypt.org/repository/ 的订户协议，同意后添加 --agree-tos。"
  if ((ip_method_given)); then validate_ip_method; else read_ip_validation; fi
fi
if ((ip_agree && !interactive)) && [[ $action != ip-certificate ]]; then die '--agree-tos 仅适用于 --ip-certificate'; fi
if [[ $action == purge ]]; then
  if ((!dry)) && [[ ! -t 0 || ! -t 1 ]]; then die '彻底卸载需要在交互终端预览并确认。'; fi
  if ((dry)); then
    purge_preview
    if ((interactive)); then confirm_purge; fi
  fi
fi
if ((dry)); then
  say "操作 $action，发行源 $repo，版本 ${tag:-最新稳定版}，回环端口 $port，模式 $mode，域名 ${domain:-无}"
  if [[ -n $public_ip && ( $action == install || $action == ip-enable ) ]]; then say "计划启用 https://$public_ip:$public_port （先验证管理员初始化）"; fi
  if ((ip_agree)); then say "计划申请 Let's Encrypt 公网 IP 证书并自动续期"; ip_method_hint
  elif [[ $action == renew-ip-certificate ]]; then ip_method_hint
  elif [[ -n $public_ip ]]; then say '计划使用自签名证书'; fi
  if [[ $action == install ]]; then
    if ((with_cli)); then say '安装官方 Colab CLI（需要联网）'; else say '跳过官方 Colab CLI 安装'; fi
  fi
  exit 0
fi
[[ $EUID == 0 ]] || die '请用 root 身份运行，例如 sudo bash install.sh'
[[ -f /etc/debian_version && -d /run/systemd/system ]] || die '本安装器支持使用 systemd 启动的 Debian 和 Ubuntu'
# 绑定流程已经持有安装锁，会在站点验证完成后统一平滑重载。
if [[ $action == reload-certificate && ${COLAB_FLEET_NGINX_TRANSACTION:-} == 1 && -n ${RENEWED_LINEAGE:-} ]]; then exit 0; fi
lock_installer() {
  local lock_file=${install_lock_file:-/run/colab-nexus-v2/install.lock}
  local lock_dir
  lock_dir=$(dirname "$lock_file")
  [[ ! -L $lock_dir ]] || die "安装锁目录 $lock_dir 为符号链接，已停止操作。"
  if ((EUID == 0)); then
    install -d -m 0700 -o 0 -g 0 "$lock_dir"
  else
    install -d -m 0700 "$lock_dir"
  fi
  [[ ! -L $lock_file ]] || die "安装锁文件 $lock_file 为符号链接，已停止操作。"
  exec 9>"$lock_file"
  if ! flock -n 9; then
    [[ $action != reload-certificate ]] || die '证书在磁盘上，安装菜单正在运行。待其退出后执行 sudo colab-fleet --reload-certificate 加载证书。'
    die '已有安装菜单正在更改此服务，请在操作结束后重试。'
  fi
}
if [[ $action != process-panel-update && $action != finish-panel-update && ! ( $action == sync-panel-updates && ${COLAB_FLEET_HOLDING_LOCK:-0} == 1 ) ]]; then lock_installer; fi
tmp=$(mktemp -d)
rollback_switched_upgrade() {
  local rb_mode=${1:-explicit} saved_tag_val=${2:-}
  upgrade_rb_fail_msg=''
  if ((${upgrade_rollback_active:-0})); then
    if [[ $rb_mode == signal ]]; then
      say "升级显式回滚执行期间收到中断信号（已停服=${upgrade_rb_stopped:-0}，已回滚库=${upgrade_rb_db_done:-0}，已还旧程序=${upgrade_rb_bin_done:-0}），已阻止重入二次回滚；请核对备份 ${upgrade_dest:-无} 与 systemctl status ${service:-colab-nexus-v2.service}。" >&2
    fi
    return 1
  fi
  upgrade_rollback_active=1
  upgrade_phase=rolling_back
  local rb_dest=${upgrade_dest:-}
  if [[ -z ${service:-} ]]; then
    if [[ -n ${upgrade_validation_fd:-} ]]; then
      exec {upgrade_validation_fd}<&- || true
      upgrade_validation_fd=''
    fi
    upgrade_rollback_active=0
    upgrade_phase=none
    return 1
  fi
  if ! ((${upgrade_rb_stopped:-0})); then
    if ! systemctl stop "$service" 2>/dev/null; then
      if [[ -n ${upgrade_validation_fd:-} ]]; then
        exec {upgrade_validation_fd}<&- || true
        upgrade_validation_fd=''
      fi
      upgrade_rollback_active=0
      upgrade_phase=none
      upgrade_rb_fail_msg="升级失败，无法停止新版服务，未恢复数据库，未启动旧程序。备份 ${rb_dest:-无}"
      return 1
    fi
    upgrade_rb_stopped=1
  fi
  if ! ((${upgrade_rb_db_done:-0})); then
    if [[ $rb_mode == explicit ]]; then
      if ! upgrade_rb_db_msg=$(rollback_database "$rb_dest"); then
        if [[ -n ${upgrade_validation_fd:-} ]]; then
          exec {upgrade_validation_fd}<&- || true
          upgrade_validation_fd=''
        fi
        upgrade_rollback_active=0
        upgrade_phase=none
        upgrade_rb_fail_msg="升级失败，数据库恢复未完成，服务保持停止，未启动旧程序。请核对备份 ${rb_dest:-无}"
        return 1
      fi
      upgrade_rb_db_done=1
    elif [[ -n $rb_dest && -f $rb_dest/nexus_v2.db ]] && declare -F rollback_database >/dev/null 2>&1; then
      if ! rollback_database "$rb_dest" >/dev/null 2>&1; then
        if [[ -n ${upgrade_validation_fd:-} ]]; then
          exec {upgrade_validation_fd}<&- || true
          upgrade_validation_fd=''
        fi
        upgrade_rollback_active=0
        upgrade_phase=none
        return 1
      fi
      upgrade_rb_db_done=1
    fi
  fi
  if ((${upgrade_unit_refreshed:-0})) && ! ((${upgrade_rb_unit_done:-0})) && [[ -n $rb_dest && -f $rb_dest/colab-nexus-v2.service && -n ${unit:-} ]]; then
    if ! { install -m 0644 "$rb_dest/colab-nexus-v2.service" "$unit.recovery" && mv -fT -- "$unit.recovery" "$unit" && systemctl daemon-reload 2>/dev/null; }; then
      if [[ -n ${upgrade_validation_fd:-} ]]; then
        exec {upgrade_validation_fd}<&- || true
        upgrade_validation_fd=''
      fi
      upgrade_rollback_active=0
      upgrade_phase=none
      upgrade_rb_fail_msg="升级失败，${upgrade_rb_db_msg}。主服务单元还原失败，服务保持停止。备份 ${rb_dest:-无}"
      return 1
    fi
    upgrade_rb_unit_done=1
  fi
  if ! ((${upgrade_rb_bin_done:-0})) && [[ -n $rb_dest && -f $rb_dest/colab-nexus && -n ${app:-} ]]; then
    if ! install -m 0755 "$rb_dest/colab-nexus" "$app/colab-nexus.recovery"; then
      if [[ -n ${upgrade_validation_fd:-} ]]; then
        exec {upgrade_validation_fd}<&- || true
        upgrade_validation_fd=''
      fi
      upgrade_rollback_active=0
      upgrade_phase=none
      upgrade_rb_fail_msg="升级失败，${upgrade_rb_db_msg}。旧程序还原失败，服务保持停止。备份 ${rb_dest:-无}"
      return 1
    fi
    local recovery_fd=''
    if ! exec {recovery_fd}<"$app/colab-nexus.recovery" || ! flock -xn "$recovery_fd"; then
      if [[ -n $recovery_fd ]]; then exec {recovery_fd}<&- || true; fi
      rm -f -- "$app/colab-nexus.recovery" 2>/dev/null || true
      if [[ -n ${upgrade_validation_fd:-} ]]; then
        exec {upgrade_validation_fd}<&- || true
        upgrade_validation_fd=''
      fi
      upgrade_rollback_active=0
      upgrade_phase=none
      upgrade_rb_fail_msg="升级失败，${upgrade_rb_db_msg}。无法锁定旧程序恢复验证窗口，服务保持停止。备份 ${rb_dest:-无}"
      return 1
    fi
    if [[ -n ${upgrade_validation_fd:-} ]]; then
      exec {upgrade_validation_fd}<&- || true
    fi
    upgrade_validation_fd=$recovery_fd
    recovery_fd=''
    if ! mv -fT -- "$app/colab-nexus.recovery" "$app/colab-nexus"; then
      exec {upgrade_validation_fd}<&- || true
      upgrade_validation_fd=''
      rm -f -- "$app/colab-nexus.recovery" 2>/dev/null || true
      upgrade_rollback_active=0
      upgrade_phase=none
      upgrade_rb_fail_msg="升级失败，${upgrade_rb_db_msg}。旧程序还原失败，服务保持停止。备份 ${rb_dest:-无}"
      return 1
    fi
    upgrade_rb_bin_done=1
  fi
  if systemctl start "$service" 2>/dev/null && declare -F wait_health >/dev/null 2>&1 && wait_health "$saved_tag_val"; then
    if [[ -n ${upgrade_validation_fd:-} ]]; then
      exec {upgrade_validation_fd}<&- || true
      upgrade_validation_fd=''
    fi
    if [[ -n ${pause_lease:-} || $rb_mode == explicit ]] && declare -F check_database >/dev/null 2>&1; then
      if [[ $rb_mode == explicit ]]; then
        pause_races=release check_database || say '旧程序已恢复，抢卡将在原租约到期后自动恢复。'
      else
        pause_races=release check_database >/dev/null 2>&1 || true
      fi
    fi
    upgrade_rollback_active=0
    upgrade_phase=none
    upgrade_rb_fail_msg="升级失败，旧程序已恢复并通过健康检查。${upgrade_rb_db_msg}。备份 ${rb_dest:-无}"
    return 0
  fi
  if [[ -n ${upgrade_validation_fd:-} ]]; then
    exec {upgrade_validation_fd}<&- || true
    upgrade_validation_fd=''
  fi
  upgrade_rollback_active=0
  upgrade_phase=none
  upgrade_rb_fail_msg="升级失败，旧程序已还原但健康检查仍异常。${upgrade_rb_db_msg}。备份 ${rb_dest:-无}"
  return 1
}
cleanup() {
  local code=$?
  trap - EXIT INT TERM
  if [[ ${upgrade_phase:-none} != none ]]; then
    local saved_tag_val=''
    if declare -F saved >/dev/null 2>&1; then saved_tag_val=$(saved tag 2>/dev/null || true); fi
    # 新版已健康但首次安全菜单尚未落盘时，中断仍按切换验证失败处理。
    # 持锁回滚原版本，避免新版失去启动凭据后在下次重启失败。
    if [[ ${upgrade_phase} == post-health && -n ${tmp:-} ]] &&
       grep -Fxq '# colab-fleet-upgrade-protocol: final-snapshot-v1' "$tmp/install.sh" 2>/dev/null &&
       ! grep -Fxq '# colab-fleet-upgrade-protocol: final-snapshot-v1' "$app/install.sh" 2>/dev/null; then
      upgrade_phase=switched
    fi
    if [[ ${upgrade_phase} != switched && ${upgrade_phase} != rolling_back && -n ${upgrade_validation_fd:-} ]]; then
      exec {upgrade_validation_fd}<&- 2>/dev/null || true
      upgrade_validation_fd=''
    fi
    rm -f -- "${app:-}/colab-nexus.new" "${app:-}/install.sh.new" "${unit:-}.new" "${unit:-}.recovery" 2>/dev/null || true
    case "${upgrade_phase}" in
      requesting|leased)
        if ((${upgrade_unit_refreshed:-0})) && [[ -n ${upgrade_dest:-} && -f $upgrade_dest/colab-nexus-v2.service && -n ${unit:-} ]]; then
          install -m 0644 "$upgrade_dest/colab-nexus-v2.service" "$unit.recovery" && mv -fT -- "$unit.recovery" "$unit" || true
          systemctl daemon-reload 2>/dev/null || true
        fi
        if [[ -n ${pause_lease:-} ]] && declare -F check_database >/dev/null 2>&1; then
          pause_races=release check_database >/dev/null 2>&1 || say '升级已中断，抢卡任务将在原租约到期后自动恢复。' >&2
        fi
        ;;
      stopping|stopped)
        if ((${upgrade_unit_refreshed:-0})) && [[ -n ${upgrade_dest:-} && -f $upgrade_dest/colab-nexus-v2.service && -n ${unit:-} ]]; then
          install -m 0644 "$upgrade_dest/colab-nexus-v2.service" "$unit.recovery" && mv -fT -- "$unit.recovery" "$unit" || true
          systemctl daemon-reload 2>/dev/null || true
        fi
        if [[ -n ${service:-} ]] && systemctl start "$service" 2>/dev/null &&
           declare -F wait_health >/dev/null 2>&1 && wait_health "$saved_tag_val"; then
          if [[ -n ${pause_lease:-} ]] && declare -F check_database >/dev/null 2>&1; then
            pause_races=release check_database >/dev/null 2>&1 || true
          fi
          say '升级在停服阶段被中断，已拉回原服务并解除抢卡挂起租约。' >&2
        else
          say "升级在停服阶段被中断，自动拉回原服务未通过（抢卡租约保持挂起），请检查 systemctl status ${service:-colab-nexus-v2.service}。" >&2
        fi
        ;;
      switching)
        # 替换二进制期间（新版尚未启动，数据库未被新版触碰）被中断：安全还原旧程序与单元，拉回旧服并释放租约。
        if [[ -n ${service:-} ]]; then
          local sw_ok=1
          if ((${upgrade_unit_refreshed:-0})) && [[ -n ${upgrade_dest:-} && -f $upgrade_dest/colab-nexus-v2.service && -n ${unit:-} ]]; then
            install -m 0644 "$upgrade_dest/colab-nexus-v2.service" "$unit.recovery" && mv -fT -- "$unit.recovery" "$unit" && systemctl daemon-reload 2>/dev/null || sw_ok=0
          fi
          if ((sw_ok)) && [[ -n ${upgrade_dest:-} && -f $upgrade_dest/colab-nexus && -n ${app:-} ]] && ! cmp -s -- "$upgrade_dest/colab-nexus" "$app/colab-nexus" 2>/dev/null; then
            install -m 0755 "$upgrade_dest/colab-nexus" "$app/colab-nexus.recovery" && mv -fT -- "$app/colab-nexus.recovery" "$app/colab-nexus" || sw_ok=0
          fi
          if ((sw_ok)) && systemctl start "$service" 2>/dev/null && declare -F wait_health >/dev/null 2>&1 && wait_health "$saved_tag_val"; then
            if [[ -n ${pause_lease:-} ]] && declare -F check_database >/dev/null 2>&1; then
              pause_races=release check_database >/dev/null 2>&1 || true
            fi
            say '升级在替换程序阶段被中断，已拉回原服务并解除抢卡挂起租约。' >&2
          else
            say "升级在替换程序阶段被中断，自动拉回原服务未通过（抢卡租约保持挂起），请核对备份 ${upgrade_dest:-无} 与 systemctl status ${service:-colab-nexus-v2.service}。" >&2
          fi
        fi
        ;;
      rolling_back)
        # 显式回滚正在进行时被信号打断：绝不重入二次执行停服/回滚库/覆写锁，仅清理半残暂存文件并保留抢卡挂起租约。
        rm -f -- "${app:-}/colab-nexus.recovery" 2>/dev/null || true
        if [[ -n ${upgrade_validation_fd:-} ]]; then
          exec {upgrade_validation_fd}<&- || true
          upgrade_validation_fd=''
        fi
        say "升级显式回滚阶段收到中断信号，已跳过重入回滚（抢卡租约保持挂起），请核对备份 ${upgrade_dest:-无} 与 systemctl status ${service:-colab-nexus-v2.service}。" >&2
        ;;
      switched)
        # 新版已启动但尚未通过健康验收即被中断：经由统一幂等函数 rollback_switched_upgrade 守住双锁与防重入不变量。
        if declare -F rollback_switched_upgrade >/dev/null 2>&1; then
          if rollback_switched_upgrade signal "$saved_tag_val"; then
            say '升级在切换验证阶段被中断，已回滚恢复原服务并解除抢卡挂起租约。' >&2
          else
            say "升级在切换验证阶段被中断，请核对备份 ${upgrade_dest:-无} 与 systemctl status ${service:-colab-nexus-v2.service}。" >&2
          fi
        elif [[ -n ${upgrade_validation_fd:-} ]]; then
          exec {upgrade_validation_fd}<&- || true
          upgrade_validation_fd=''
        fi
        ;;
      post-health)
        if declare -F check_database >/dev/null 2>&1; then
          pause_races=approved check_database >/dev/null 2>&1 || true
        fi
        say "新版已通过健康检查，但升级收尾被中断，请检查 ${app:-/opt/colab-nexus-v2}/install.sh 与 ${conf:-/etc/colab-nexus-v2}/tag 状态。" >&2
        ;;
    esac
    if [[ -n ${app:-} ]]; then rm -f -- "$app/.upgrade-final-snapshot" "$app/.upgrade-final-snapshot.new" 2>/dev/null || true; fi
    upgrade_phase=none
  fi
  rm -f -- "${caddy_validate_tmp:-}" "${caddy_stage:-}" "${site_stage:-}" 2>/dev/null || true
  if ((ip_rollback)); then
    say '公网 IP 入口未通过验证，正在恢复原监听配置。'
    if ! (set -e; remove_ip_files && systemctl daemon-reload && systemctl restart "$service" && wait_health "$(saved tag)"); then
      say "恢复未通过，请立即检查 systemctl status $service 和防火墙。"
    else
      say '已恢复原监听配置。重新打开菜单选 8 可重试。'
    fi
  fi
  if [[ -n ${ip_nginx_challenge:-} ]]; then
    if ! ip_nginx_cleanup; then ((code)) || code=1; fi
  fi
  if ((rollback_nginx)); then nginx_restore; fi
  if ((rollback_proxy)); then
    local caddy_restored=1 restore_tmp=''
    if restore_tmp=$(mktemp "$(dirname "$caddyfile")/.Caddyfile.restore-XXXXXXXX" 2>/dev/null); then
      if cp -p -- "$tmp/Caddyfile.before" "$restore_tmp" && mv -fT -- "$restore_tmp" "$caddyfile"; then
        restore_tmp=''
      else
        rm -f -- "$restore_tmp" 2>/dev/null || true
        caddy_restored=0
      fi
    else
      caddy_restored=0
    fi
    if ((had_site)); then
      if restore_tmp=$(mktemp "$(dirname "$site")/.site.restore-XXXXXXXX" 2>/dev/null); then
        if cp -p -- "$tmp/site.before" "$restore_tmp" && mv -fT -- "$restore_tmp" "$site"; then
          restore_tmp=''
        else
          rm -f -- "$restore_tmp" 2>/dev/null || true
          caddy_restored=0
        fi
      else
        caddy_restored=0
      fi
    else
      rm -f -- "$site" || caddy_restored=0
    fi
    if ((caddy_restored)); then
      if ((previously_active)); then
        if systemctl reload caddy; then
          say '已还原本次操作之前的反代配置。'
        else
          preserve_tmp=1
          say "已还原反代文件，但重载 Caddy 失败。原配置副本保留在 $tmp，请手工核对 $caddyfile 并执行 sudo systemctl reload caddy。" >&2
        fi
      else
        if ((${previously_enabled:-0})); then
          systemctl stop caddy || true
        else
          systemctl disable --now caddy || true
        fi
        say '已还原本次操作之前的反代配置。'
      fi
    else
      preserve_tmp=1
      say "自动还原 Caddy 配置失败。安装器已保留 $tmp 中的原配置副本，请手工恢复 $caddyfile 与 $site 后执行 sudo caddy validate --config $caddyfile && sudo systemctl reload caddy。" >&2
    fi
  fi
  if ((!preserve_tmp)); then rm -rf -- "$tmp"; fi
  exit "$code"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

apt_install() {
  local options=(-o Acquire::Retries=2 -o DPkg::Lock::Timeout=60)
  apt-get "${options[@]}" update -qq ||
    die '软件源更新失败。请检查 DNS 和 Debian/Ubuntu 软件源，并等待其他 apt 任务完成，再重试本次菜单操作。'
  DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=l apt-get "${options[@]}" install -y --no-install-recommends "$@" ||
    die "安装依赖失败。请检查上方 apt 输出、磁盘空间和软件源，修复后重试安装 $*。"
}
base_tools() {
  local pkgs=() pair
  for pair in curl:curl python3:python3 ss:iproute2; do command -v "${pair%:*}" >/dev/null || pkgs+=("${pair#*:}"); done
  [[ -f /etc/ssl/certs/ca-certificates.crt ]] || pkgs+=(ca-certificates)
  if ((${#pkgs[@]})); then apt_install "${pkgs[@]}"; fi
}
occupied() { [[ -n $(ss -H -lnt "sport = :$1") ]]; }
select_port() {
  local preferred=$port
  port=$(python3 -I - "$preferred" "${public_port:-}" <<'PY'
import errno, socket, subprocess, sys
start = 8765 if sys.argv[1] == "auto" else int(sys.argv[1])
time_wait = None
# 检查内核能否为面板真实绑定回环地址。连续候选都忙时，由内核分配空闲端口。
for candidate in [*range(start, min(start + 101, 65536)), 0]:
    if candidate and str(candidate) == sys.argv[2]:
        continue
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        try:
            address = ("127.0.0.1", candidate)
            try:
                sock.bind(address)
            except OSError as exc:
                if exc.errno != errno.EADDRINUSE or not candidate:
                    raise
                if time_wait is None:
                    rows = subprocess.check_output(["ss", "-Hnt4", "state", "time-wait", "src", "127.0.0.1"], text=True)
                    time_wait = {row.split()[-2] for row in rows.splitlines()}
                if f"127.0.0.1:{candidate}" not in time_wait:
                    continue
                # 只在旧连接退出时像 Go 监听器一样重用地址，避开其他服务已经预留的端口。
                sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
                sock.bind(address)
            sock.listen()
        except OSError as exc:
            if exc.errno == errno.EADDRINUSE and candidate:
                continue
            sys.exit("无法绑定回环地址：" + str(exc))
        print(sock.getsockname()[1])
        break
PY
  ) || die '未找到可绑定的端口。请用 ss -lnt 检查监听，确认本机回环网卡可用，再用 --port 端口 重试。'
  if [[ $preferred != "$port" && ( $preferred != auto || $port != 8765 ) ]]; then
    say "首选端口 ${preferred/auto/8765} 已被占用或预留，已自动选择 127.0.0.1:$port。"
  fi
}
https_get() { curl -q --proto '=https' --proto-redir '=https' -fsSL --connect-timeout 10 --max-time 300 --retry 2 --retry-connrefused "$@"; }

latest_release_tag() {
  local source=$1 status redirect location path slug value
  status=$(https_get --no-location --no-fail --retry-max-time 15 --max-time 15 \
    -D "$tmp/latest.headers" -o "$tmp/latest.json" -w '%{http_code}' "https://api.github.com/repos/$source/releases/latest") ||
    die '读取 GitHub 发行版失败。请检查网络连接，或在终端用 --tag 指定发行版本。'
  case "$status" in
    200)
      value=$(python3 -I - "$tmp/latest.json" <<'PY'
import json, sys
try:
    with open(sys.argv[1], encoding="utf-8") as file:
        release = json.load(file)
    if release["draft"] is not False or release["prerelease"] is not False:
        raise ValueError()
    tag = release["tag_name"]
    if not isinstance(tag, str) or not tag.isascii() or not tag.isprintable():
        raise ValueError()
    print(tag)
except (ValueError, TypeError, KeyError, OSError):
    sys.exit(1)
PY
      ) || die '官方最新正式版已变化或发行信息无效，请重新检查版本。'
      if [[ ${source,,} != "${official_repo,,}" ]]; then
        valid_tag "$value" || die '发行源返回了无效的版本标签。'
        printf '%s\n' "$value"
        return
      fi;;
    403|429)
      if [[ $status == 403 ]]; then
        python3 -I - "$tmp/latest.headers" "$tmp/latest.json" <<'PY' || die 'GitHub 拒绝读取发行信息，请检查仓库和访问权限。'
import json, re, sys
from pathlib import Path

# 代理 CONNECT 回执与 curl 重试可留下多组响应头，只使用最终响应。
headers = Path(sys.argv[1]).read_bytes().replace(b"\r\n", b"\n").rstrip(b"\n").rsplit(b"\n\n", 1)[-1]
if re.search(rb"^(?:x-ratelimit-remaining:[ \t]*0|retry-after:[ \t]*[0-9]+)[ \t]*$", headers, re.I | re.M):
    sys.exit(0)
try:
    message = json.loads(Path(sys.argv[2]).read_bytes())["message"].lower()
except (ValueError, TypeError, KeyError, AttributeError):
    sys.exit(1)
sys.exit(not (message.startswith(("api rate limit exceeded", "secondary rate limit exceeded")) or "exceeded a secondary rate limit" in message))
PY
      fi
      # 只取 GitHub 同一仓库 latest 的第一跳；下载始终使用解析后的具体标签。
      redirect=$(https_get --no-location --no-fail --retry-max-time 15 --max-time 15 --head -o /dev/null \
        -w '%{http_code} %{redirect_url}' "https://github.com/$source/releases/latest") ||
        die 'GitHub API 已限流，查询官方发行页失败，请稍后重试。'
      case ${redirect%% *} in 301|302|303|307|308) ;; *) die 'GitHub 发行页未返回最新正式版标签。';; esac
      location=${redirect#* }
      [[ $location == https://github.com/* ]] || die 'GitHub 发行页未指向同一仓库的正式版标签。'
      path=${location#https://github.com/}
      slug=${path%%/releases/tag/*}
      [[ ${slug,,} == "${source,,}" && $path == "$slug/releases/tag/"* ]] || die 'GitHub 发行页未指向同一仓库的正式版标签。'
      value=${path#"$slug/releases/tag/"};;
    *) die "读取 GitHub 发行版失败（HTTP $status），请检查仓库或稍后重试。";;
  esac
  [[ ${#value} -le 48 && $value =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]] ||
    die 'GitHub 返回了无效的正式版标签。'
  printf '%s\n' "$value"
}

fetch_release_file() {
  local base=$1 name=$2
  if [[ -n $offline ]]; then
    cp -- "$offline/$name" "$tmp/$name" || die "读取离线文件 $name 失败。请从同一发行版本补齐附件。"
  else
    https_get "$base/$name" -o "$tmp/$name" || die "下载 $name 失败。请确认版本 $tag、GitHub 连通性及临时目录的剩余空间。"
  fi
}

fetch_binary() {
  local arch asset base name attempt
  case "$(uname -m)" in x86_64) arch=amd64;; aarch64|arm64) arch=arm64;; *) die '当前发行包仅支持 amd64 和 arm64';; esac
  asset=colab-nexus-v2-linux-$arch
  if [[ -z $tag ]]; then
    tag=$(latest_release_tag "$repo") || exit 1
  fi
  base="https://github.com/$repo/releases/download/$tag"
  for attempt in 1 2; do
    fetch_release_file "$base" SHA256SUMS.txt
    : > "$tmp/check"
    for name in "$asset" install.sh; do
      awk -v name="$name" -v bom="$(printf '\357\273\277')" '
        NR==1 && index($0, bom)==1 { $0 = substr($0, length(bom)+1) }
        { sub(/\r$/, "") }
        $2==name || $2=="*"name {
          n++
          if (NF!=2 || length($1)!=64 || $1!~/^[[:xdigit:]]+$/) invalid=1
          hash=tolower($1)
        }
        END { if (n!=1 || invalid) exit 1; print hash"  "name }
      ' "$tmp/SHA256SUMS.txt" >> "$tmp/check" ||
        die "发行版校验清单缺少唯一有效的 $name 条目。请核对同版本 SHA256SUMS.txt。"
    done
    # 同版在线升级先用固定标签的两条摘要检查已安装文件，连同正在运行的版本一起确认。
    if [[ ${1:-} == check-installed && -z $offline && $tag == "$(saved tag)" &&
          -x $app/colab-nexus && -x $app/install.sh ]] && (
      cd "$app" && awk -v asset="$asset" '{print $1 "  " ($2 == asset ? "colab-nexus" : $2)}' "$tmp/check" | sha256sum --status -c -
    ) && health "$tag"; then
      bash -n "$app/install.sh" || die '菜单脚本不完整'
      verified_installed=1
      return
    fi
    fetch_release_file "$base" "$asset"
    fetch_release_file "$base" install.sh
    if (cd "$tmp"; sha256sum --status -c check); then break; fi
    if [[ -n $offline || $attempt == 2 ]]; then
      die "发行文件 SHA-256 不匹配，已停止安装。请重新获取 $tag 的官方附件和校验清单。"
    fi
    say '下载内容校验失败，正在从同一发行标签重新下载一次。'
  done
  bash -n "$tmp/install.sh" || die '菜单脚本不完整'
  mv "$tmp/$asset" "$tmp/binary"
}

install_cli() {
  require_managed
  unset PIP_USER PIP_TARGET PIP_PREFIX PYTHONUSERBASE PYTHONPATH PYTHONHOME
  command -v ssh >/dev/null || apt_install openssh-client
  if cli_available; then say '官方 Colab CLI 可用。'; return; fi
  local env_dir=$app/cli pip_options=() uv_options=()
  # 解包中断可能留下同版本的安装记录，普通 install 会跳过已损坏的入口和依赖。
  if [[ -d $app/cli ]]; then
    pip_options+=(--force-reinstall)
    uv_options+=(--reinstall)
  fi
  # 只有系统 Python 低于 3.12 时才额外创建引导环境；重建 venv 前清理断链目录防止 CPython venv 抛 FileExistsError（S64-A33-06）。
  if ! python3 -I -c 'import sys; sys.exit(sys.version_info < (3,12))'; then env_dir=$app/cli-bootstrap; fi
  if [[ -d $env_dir && ! -L $env_dir && ! -x $env_dir/bin/python ]]; then
    rm -rf --one-file-system -- "$env_dir"
  fi
  if ! python3 -I -m venv "$env_dir"; then
    apt_install python3-venv
    python3 -I -m venv "$env_dir" || die '无法创建 Python 虚拟环境，请检查 python3-venv 是否与系统 Python 版本匹配。'
  fi
  if [[ $env_dir == "$app/cli" ]]; then
    "$env_dir/bin/python" -I -u -m pip --disable-pip-version-check install "${pip_options[@]}" 'google-colab-cli==0.8.1' 'keyrings.alt==5.0.2'
  else
    if [[ ! -x $env_dir/bin/uv ]] || ! "$env_dir/bin/uv" --version 2>/dev/null | grep -Eq '^uv 0\.12\.3( |$)'; then
      "$env_dir/bin/python" -I -u -m pip --disable-pip-version-check install --force-reinstall 'uv==0.12.3'
    fi
    local uv_cache="$tmp/uv-cache" uv_fallback_cache=0 tmp_avail_kb=0
    tmp_avail_kb=$(df -Pk "$tmp" 2>/dev/null | awk 'NR==2 { print $4 }') || tmp_avail_kb=0
    if [[ $tmp_avail_kb =~ ^[0-9]+$ ]] && ((tmp_avail_kb > 0 && tmp_avail_kb < 512000)); then
      uv_cache=/var/cache/colab-nexus-v2/uv
      install -d -m 0700 "$uv_cache"
      uv_fallback_cache=1
    fi
    if [[ -d $app/cli && ! -L $app/cli && ! -x $app/cli/bin/python ]]; then
      rm -rf --one-file-system -- "$app/cli"
    fi
    export UV_PYTHON_INSTALL_DIR="$app/python" UV_CACHE_DIR="$uv_cache"
    "$env_dir/bin/uv" python install --no-bin 3.12
    "$env_dir/bin/uv" venv --allow-existing --python 3.12 "$app/cli"
    "$env_dir/bin/uv" pip install --python "$app/cli/bin/python" "${uv_options[@]}" 'google-colab-cli==0.8.1' 'keyrings.alt==5.0.2'
    if ((uv_fallback_cache)); then rm -rf -- "$uv_cache" || true; fi
  fi
  chmod -R a+rX "$app/cli"
  if [[ -d $app/python ]]; then chmod -R a+rX "$app/python"; fi
  cli_available || die '官方 Colab CLI 或凭据组件未通过服务用户检查，请检查 Python 软件源后重试。'
  say '官方 Colab CLI 已就绪。登录面板后，在「账号」中选择「原生命令行授权」添加 Google 账号。'
}

cli_available() {
  unset PIP_USER PIP_TARGET PIP_PREFIX PYTHONUSERBASE PYTHONPATH PYTHONHOME
  [[ -x $app/cli/bin/colab && -x $app/cli/bin/python ]] &&
    timeout -k 5 30 runuser -u "$user" -- env HOME="$data" "$app/cli/bin/python" -I -c 'import keyrings.alt.file' &&
    timeout -k 5 30 runuser -u "$user" -- env HOME="$data" "$app/cli/bin/colab" version
}

health() {
  local pid
  pid=$(systemctl show -p MainPID --value "$service") || return 1
  [[ $pid =~ ^[1-9][0-9]*$ ]] || return 1
  # 别的服务可能恰好也提供 /api/health。先按本单元的实际进程核对监听归属。
  # 使用服务用户查询，兼容没有跨 UID 进程检查权限的容器。
  runuser -u "$user" -- ss -H -lntp "sport = :$port" |
    awk -v addr="127.0.0.1:$port" -v owner="pid=$pid," '$4==addr && index($0,owner){ok=1} END{exit !ok}' || return 1
  curl -q --noproxy '*' -fsS --max-time 2 "http://127.0.0.1:$port/api/health" |
    python3 -I -c 'import json,sys; h=json.load(sys.stdin); norm=lambda v: v[1:] if v.startswith("v") else v; sys.exit(h["status"]!="ok" or (sys.argv[1]!="" and norm(h["version"])!=norm(sys.argv[1])))' "$1" &&
    curl -q --noproxy '*' -fsS --max-time 2 "http://127.0.0.1:$port/api/ready" |
    python3 -I -c 'import json,sys; sys.exit(json.load(sys.stdin).get("ready") is not True)'
}
wait_health() {
  local attempt; for attempt in {1..30}; do
    if systemctl is-active --quiet "$service" && health "$1" 2>/dev/null; then return 0; fi
    if [[ ${2:-} == first && $(systemctl show -p SubState --value "$service") == auto-restart ]] && occupied "$port"; then return 1; fi
    sleep 1
  done; return 1
}
service_not_ready() {
  die "面板在 127.0.0.1:$port 未就绪。先用 sudo ss -lntp 'sport = :$port' 查看端口归属，再用 sudo journalctl -u $service -n 50 查看日志。若原端口被占用，请协调占用者释放端口；排除故障后运行 sudo systemctl restart $service 和 sudo colab-fleet --status。"
}
access_hint() {
  printf '服务仅监听 http://127.0.0.1:%s 。在自己的电脑运行：\n' "$port"
  printf '  ssh -o ExitOnForwardFailure=yes -N -L %s:127.0.0.1:%s 用户@VPS地址\n' "$port" "$port"
  printf '保持 SSH 连接，在本机浏览器打开 http://127.0.0.1:%s 。首次打开时设置管理员口令。\n' "$port"
  printf '若电脑提示本地端口已占用，可将 -L 后第一个 %s 换成其他空闲端口，浏览器也打开新端口。\n' "$port"
}
ensure_admin() {
  python3 -I - "$port" "$data/nexus_v2.db" "${user:-}" <<'PY'
import getpass, json, os, pathlib, sqlite3, stat, sys, urllib.request
from contextlib import closing
opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
base = "http://127.0.0.1:" + sys.argv[1] + "/api/auth/"
svc_user = sys.argv[3] if len(sys.argv) > 3 else ""
def inspect_safe_db(path):
    parent = path.parent
    if parent.is_symlink() or not parent.is_dir() or parent.resolve() != parent.absolute():
        sys.exit("无法核实本机管理员初始化状态（数据目录路径异常或为符号链接），已停止开放公网。")
    try:
        dir_fd = os.open(parent, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    except OSError:
        sys.exit("无法核实本机管理员初始化状态（数据目录异常或为符号链接），已停止开放公网。")
    try:
        dir_stat = os.fstat(dir_fd)
        parent_lstat = os.lstat(parent)
        if (dir_stat.st_dev, dir_stat.st_ino) != (parent_lstat.st_dev, parent_lstat.st_ino):
            sys.exit("无法核实本机管理员初始化状态（数据目录在检查期间发生变化），已停止开放公网。")
        try:
            main_info = os.lstat(path.name, dir_fd=dir_fd)
        except OSError:
            sys.exit("无法核实本机管理员初始化状态，已停止开放公网。")
        if stat.S_ISLNK(main_info.st_mode) or not stat.S_ISREG(main_info.st_mode) or main_info.st_nlink != 1:
            sys.exit("无法核实本机管理员初始化状态（数据库文件异常或为符号链接），已停止开放公网。")
        def scan_sidecars():
            wal_or_shm = False
            for suffix in ("-wal", "-shm", "-journal"):
                try:
                    side_info = os.lstat(path.name + suffix, dir_fd=dir_fd)
                except FileNotFoundError:
                    continue
                except OSError:
                    sys.exit("无法核实本机管理员初始化状态（数据库伴生文件异常），已停止开放公网。")
                if stat.S_ISLNK(side_info.st_mode) or not stat.S_ISREG(side_info.st_mode) or side_info.st_nlink != 1:
                    sys.exit("无法核实本机管理员初始化状态（数据库伴生文件为符号链接或硬链接），已停止开放公网。")
                if suffix in ("-wal", "-shm"):
                    wal_or_shm = True
            return wal_or_shm
        has_wal_or_shm = scan_sidecars()
        def query_uri(uri):
            with closing(sqlite3.connect(uri, uri=True, timeout=3)) as db:
                return db.execute("SELECT using_default_password FROM admin_auth WHERE id=1").fetchone()
        def read_admin_state(uri):
            if os.geteuid() == 0 and bool(svc_user):
                import pwd
                try:
                    pw = pwd.getpwnam(svc_user)
                except KeyError:
                    sys.exit("无法核实本机管理员初始化状态（服务账号不存在），已停止开放公网。")
                if pw.pw_uid != main_info.st_uid or not pw.pw_uid:
                    sys.exit("无法核实本机管理员初始化状态（数据库属主与服务账号不一致），已停止开放公网。")
                r_fd, w_fd = os.pipe()
                sys.stdout.flush()
                sys.stderr.flush()
                pid = os.fork()
                if pid == 0:
                    try:
                        os.close(r_fd)
                        os.close(dir_fd)
                        os.setgroups([])
                        os.setgid(pw.pw_gid)
                        os.setuid(pw.pw_uid)
                        row = query_uri(uri)
                        payload = json.dumps({"row": list(row) if row is not None else None}).encode("utf-8")
                        with os.fdopen(w_fd, "wb") as pipe_out:
                            pipe_out.write(payload)
                        os._exit(0)
                    except BaseException:
                        try:
                            os.close(w_fd)
                        except OSError:
                            pass
                        os._exit(1)
                os.close(w_fd)
                chunks = []
                with os.fdopen(r_fd, "rb") as pipe_in:
                    while True:
                        buf = pipe_in.read(4096)
                        if not buf:
                            break
                        chunks.append(buf)
                _, wait_status = os.waitpid(pid, 0)
                if not os.WIFEXITED(wait_status) or os.WEXITSTATUS(wait_status) != 0:
                    sys.exit("无法读取本机管理员初始化状态，已停止开放公网。")
                parsed = json.loads(b"".join(chunks).decode("utf-8"))
                return tuple(parsed["row"]) if parsed["row"] is not None else None
            try:
                return query_uri(uri)
            except sqlite3.Error:
                sys.exit("无法读取本机管理员初始化状态，已停止开放公网。")
        base_uri = path.absolute().as_uri()
        if not has_wal_or_shm:
            # 缺失 -wal/-shm 窗口下先用 immutable=1 只读打开，严防 SQLite 在数据目录创建遗留 -shm/-wal。
            state = read_admin_state(base_uri + "?mode=ro&immutable=1")
            if scan_sidecars():
                state = read_admin_state(base_uri + "?mode=ro")
        else:
            state = read_admin_state(base_uri + "?mode=ro")
        after_info = os.lstat(path.name, dir_fd=dir_fd)
        if (after_info.st_dev, after_info.st_ino) != (main_info.st_dev, main_info.st_ino) or after_info.st_nlink != 1:
            sys.exit("无法核实本机管理员初始化状态（数据库文件在读取期间发生变化），已停止开放公网。")
        return state
    finally:
        os.close(dir_fd)
def initialized():
    with opener.open(base + "status", timeout=5) as response:
        status = json.load(response)
        if status.get("initialized") is not True:
            return False
        # 匿名状态不会披露默认口令标志，只读核对安装器管理的本机库及其父目录、WAL/SHM 伴生文件。
        state = inspect_safe_db(pathlib.Path(sys.argv[2]))
        if state != (0,) or status.get("using_default_password"):
            sys.exit("请通过 SSH 转发登录并更改默认口令，再开放公网入口。")
        return True
if initialized():
    sys.exit(0)
try:
    with open("/dev/tty", "w") as tty:
        print("首次开放公网需要先设置本机管理员口令，输入时不会显示。", file=tty, flush=True)
        password = getpass.getpass("初始管理员口令（12 至 128 位）：", stream=tty)
        repeated = getpass.getpass("再次输入：", stream=tty)
except (OSError, EOFError, KeyboardInterrupt):
    sys.exit("请先通过 SSH 本地转发在面板设置管理员口令，再开启公网访问。")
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

# 独立的 TLS 入口保留本机 HTTP、域名反代和升级探活的原端口。
ip_settings() {
  printf '[Service]\nEnvironment=COLAB_NEXUS_IP_HTTPS_PORT=%s\nEnvironment=COLAB_NEXUS_IP_TLS_DIR=%s\n' "$public_port" "$ip_dir"
}
has_ip_renewal_files() {
  local path
  for path in "$ip_dir/auto-renew" "${ip_acme_dir:-}" "$conf/ip-validation" \
              "${ip_renew_unit:+$ip_renew_unit.service}" "${ip_renew_unit:+$ip_renew_unit.timer}"; do
    [[ -n $path ]] || continue
    if [[ -e $path || -L $path ]]; then return 0; fi
  done
  return 1
}
check_ip_files() {
  read_ip_settings || die '公网 IP 配置异常，请先核对安装记录。'
  [[ ! -L $ip_dir && ! -L $unit.d && ! -L $ip_unit ]] || die '公网入口路径被重定向，已停止操作。'
  if [[ -e $ip_unit ]]; then
    [[ -f $ip_unit ]] && cmp -s "$ip_unit" <(ip_settings) || die '公网入口的 systemd 配置已被修改，已停止操作。'
  fi
  if has_ip_renewal_files; then ip_renew_layout; fi
}
remove_ip_files() {
  check_ip_files
  if has_ip_renewal_files; then remove_ip_renewal || return 1; fi
  rm -f -- "$ip_unit" || return 1
  if ((ip_rollback)); then rm -f -- "$ip_unit.new" || return 1; fi
  rmdir -- "$unit.d" 2>/dev/null || true
  rm -f -- "$ip_dir/cert.pem" "$ip_dir/key.pem" || return 1
  if [[ -d $ip_dir ]]; then rmdir -- "$ip_dir" || say '证书目录含其他文件，已保留。'; fi
  rm -f -- "$conf/ip-https"
}
# ACME 独立于面板启动和域名反代。定时器只调用本机已校验的安装器，不联网下载脚本。
ip_renew_service() {
  cat <<UNIT
[Unit]
Description=星穹算力台公网 IP 证书续期
After=network-online.target
Wants=network-online.target
ConditionPathExists=$ip_dir/auto-renew
[Service]
Type=oneshot
ExecStart=$app/install.sh --renew-ip-certificate
TimeoutStartSec=6min
UMask=0077
PrivateTmp=true
NoNewPrivileges=true
UNIT
}
ip_renew_timer() {
  cat <<UNIT
[Unit]
Description=定期检查星穹算力台公网 IP 证书
[Timer]
OnActiveSec=10min
OnCalendar=*-*-* 00,06,12,18:00:00
RandomizedDelaySec=15min
Persistent=true
[Install]
WantedBy=timers.target
UNIT
}
ip_require_support() {
  local help_out=''
  [[ -x $app/install.sh && -x $app/colab-nexus ]] &&
    help_out=$("$app/colab-nexus" ip-certificate --help 2>&1) ||
    die '当前面板尚不支持自动复用网站。请先选 4 升级，再选 9。'
  grep -Fq -- 'auto|http|alpn|reuse' "$app/install.sh" &&
    grep -Fq -- 'reuse' <<<"$help_out" ||
    die '当前面板尚不支持自动复用网站。请先选 4 升级，再选 9。'
  if [[ ${ip_validation:-auto} == caddy || ${ip_validation:-auto} == relay ]]; then
    grep -Fq -- 'auto|http|alpn|reuse|caddy' "$app/install.sh" &&
      grep -Fq -- "$ip_validation" <<<"$help_out" &&
      { [[ $ip_validation != relay ]] || grep -Fq -- 'relay-listen' <<<"$help_out"; } ||
      die "当前面板尚不支持 $ip_validation 反代协作验证。请先选 4 升级，再选 9。"
  fi
  local ext path overrides
  for ext in timer service; do
    path=$(systemctl show -p FragmentPath --value "colab-fleet-ip-renew.$ext") || die '无法检查续期服务归属。'
    [[ -z $path || $path == "$ip_renew_unit.$ext" ]] || die '同名续期服务已被其他程序使用，拒绝接管。'
    overrides=$(systemctl show -p DropInPaths --value "colab-fleet-ip-renew.$ext") || die '无法核对续期服务的覆盖配置。'
    [[ -z $overrides ]] || die '发现额外的续期服务覆盖配置，拒绝接管。'
  done
}
ip_renew_layout() {
  local file ext
  for file in "$ip_dir/auto-renew" "$conf/ip-validation" "$ip_acme_dir" "$ip_acme_dir/account.pem" "$ip_acme_dir/.ipcert.lock" "$ip_dir/cert.pem" "$ip_dir/key.pem" "$ip_renew_unit.service" "$ip_renew_unit.timer"; do
    [[ ! -L $file ]] || die 'IP 证书或续期服务路径被重定向，已停止操作。'
    if [[ -e $file ]]; then
      [[ $(stat -c %u "$file") == 0 ]] || die '无法确认 IP 证书或续期服务文件的归属。'
      if [[ $file == "$ip_acme_dir" ]]; then
        [[ -d $file && $(stat -c %a "$file") == 700 ]] || die 'IP 证书账号目录类型或权限异常。'
      else
        [[ -f $file && $(stat -c %h "$file") == 1 ]] || die 'IP 证书管理文件类型或链接数有误。'
      fi
    fi
  done
  if [[ -e $ip_dir/auto-renew ]]; then
    [[ $(cat "$ip_dir/auto-renew") == "$public_ip" ]] || die '公网 IP 与自动签发记录不一致，已停止操作。'
  elif [[ -e $ip_acme_dir/account.pem ]]; then
    die '已有账号文件缺少对应的自动签发记录，拒绝接管。'
  fi
  for ext in service timer; do
    if [[ -e $ip_renew_unit.$ext ]]; then
      cmp -s "$ip_renew_unit.$ext" <("ip_renew_$ext") || die '续期服务已被其他程序修改，已停止操作。'
    fi
  done
}
remove_ip_renewal() {
  ip_renew_layout
  if [[ -f $ip_renew_unit.timer ]]; then
    systemctl disable --now colab-fleet-ip-renew.timer || return 1
  fi
  rm -f -- "$ip_renew_unit.timer" "$ip_renew_unit.service" || return 1
  if [[ -d $ip_acme_dir ]]; then
    rm -f -- "$ip_acme_dir/account.pem" "$ip_acme_dir/.ipcert.lock" || return 1
    rmdir "$ip_acme_dir" || say '证书账号目录含其他文件，已保留。'
  fi
  rm -f -- "$ip_dir/auto-renew" "$conf/ip-validation" || return 1
  systemctl daemon-reload
}
ip_cert_trusted() {
  [[ $(grep -c '^-----BEGIN CERTIFICATE-----' "$1") -ge 2 ]] || return 1
  openssl verify -purpose sslserver -verify_ip "$public_ip" -CAfile "$ip_ca_bundle" -untrusted "$1" "$1" >/dev/null 2>&1
}
ip_listener_owned() {
  local owner_pid rows
  owner_pid=$(systemctl show -p MainPID --value "$service") || return 1
  [[ $owner_pid =~ ^[1-9][0-9]*$ ]] || return 1
  rows=$(ss -4H -lntp "sport = :$public_port") || return 1
  [[ $rows == *"pid=$owner_pid,"* ]]
}
ip_cert_loaded() {
  # 比较握手叶证书，避免同一个 CA 下旧证书也能通过信任链检查而误报已更新。
  python3 -I - "$public_port" "$public_ip" "$ip_dir/cert.pem" "$ip_ca_bundle" <<'PY'
import pathlib,socket,ssl,sys
port,ip,cert,ca=sys.argv[1:]
try:
    leaf=pathlib.Path(cert).read_text().split("-----END CERTIFICATE-----",1)[0]+"-----END CERTIFICATE-----"
    expected=ssl.PEM_cert_to_DER_cert(leaf)
    ctx=ssl.create_default_context(cafile=ca)
    with socket.create_connection(("127.0.0.1",int(port)),timeout=4) as raw:
        with ctx.wrap_socket(raw,server_hostname=ip) as conn:
            sys.exit(conn.getpeercert(binary_form=True)!=expected)
except (OSError,ValueError):
    sys.exit(1)
PY
}
ip_nginx_remove_webroot() {
  local dir=${1:-} id=${ip_nginx_webroot_id:-}
  ip_nginx_webroot_id=''
  [[ -n $dir && -n $id && ! -L $dir && -d $dir && $(stat -c '%d:%i' "$dir") == "$id" ]] || return 0
  [[ ! -L $dir/.well-known && ! -L $dir/.well-known/acme-challenge ]] || return 0
  rmdir -- "$dir/.well-known/acme-challenge" "$dir/.well-known" "$dir" 2>/dev/null || true
}
# 确保重载时刻越过目录与文件 st_ctime 所在的内核 SC_CLK_TCK 滴答，避免新工作进程启动时刻向下取整后撞上布局时间门禁。
ip_nginx_wait_clock_tick() {
  python3 -I - "$@" <<'PY'
import os, sys, time
from pathlib import Path
times = []
for raw in sys.argv[1:]:
    if not raw:
        continue
    p = Path(raw)
    try:
        times.append(max(p.stat().st_ctime, p.lstat().st_ctime))
    except OSError:
        continue
if not times:
    sys.exit(0)
step = 1.0 / max(1, os.sysconf("SC_CLK_TCK"))
target = max(times) + 2.5 * step
wait = target - time.time()
if 0 < wait <= 0.5:
    time.sleep(wait)
PY
}
# 宿主机 nginx -s reload 为异步发信号；重载后轮询确认新工作进程已接管且启动时刻严格晚于目录 st_ctime。
ip_nginx_wait_reload_settled() {
  local pid=''
  pid=$(systemctl show -p MainPID --value nginx 2>/dev/null) || pid=''
  [[ $pid =~ ^[1-9][0-9]*$ && -r /proc/$pid/task/$pid/children ]] || return 0
  python3 -I - "$pid" "$@" <<'PY'
import os, sys, time
from pathlib import Path
pid = sys.argv[1]
master = Path("/proc") / pid
targets = [Path(raw) for raw in sys.argv[2:] if raw]
max_ctime = 0.0
for p in targets:
    try:
        max_ctime = max(max_ctime, p.stat().st_ctime, p.lstat().st_ctime)
    except OSError:
        continue
if max_ctime <= 0.0:
    sys.exit(0)
clk = os.sysconf("SC_CLK_TCK")
deadline = time.monotonic() + 5.0
while True:
    boot = time.time() - time.clock_gettime(time.CLOCK_BOOTTIME)
    started = []
    try:
        children = (master / "task" / pid / "children").read_text().split()
    except OSError:
        sys.exit(1)
    for child in children:
        try:
            proc = Path("/proc") / child
            if (proc / "cmdline").read_bytes().rstrip(b"\0") == b"nginx: worker process":
                ticks = int((proc / "stat").read_text().rsplit(")", 1)[1].split()[19])
                started.append(boot + ticks / clk)
        except (FileNotFoundError, ProcessLookupError, OSError, ValueError, IndexError):
            continue
    if started and min(started) > max_ctime:
        sys.exit(0)
    if time.monotonic() >= deadline:
        sys.exit("等待宿主机 Nginx 新工作进程接管超时（启动时刻未越过目录修改时间）。")
    time.sleep(0.05)
PY
}
ip_nginx_clean_stale() {
  local stale=$1 expected_marker="${ip_nginx_marker:-# $marker · IP 证书临时校验}" first_line=''
  [[ -e $stale || -L $stale ]] || return 0
  if [[ -L $stale || ! -f $stale || $(stat -c %u "$stale") != 0 || $(stat -c %h "$stale") != 1 ]]; then
    say "检测到宿主机 Nginx 临时校验文件 $stale 属性或归属异常，拒绝自动清理。请人工核对后重试。" >&2
    return 1
  fi
  IFS= read -r first_line < "$stale" || first_line=''
  if [[ $first_line != "$expected_marker" ]]; then
    say "检测到宿主机 Nginx 临时校验文件 $stale 缺少本安装器归属标记，拒绝自动清理。请人工核对后重试。" >&2
    return 1
  fi
  rm -f -- "$stale" || { say "清理残留的宿主机 Nginx 临时校验文件 $stale 失败。" >&2; return 1; }
  say "检测到上次异常中断残留的宿主机 Nginx 临时校验文件 $stale，已核验归属标记并清理。" >&2
  return 0
}
ip_nginx_cleanup() {
  [[ -n ${ip_nginx_challenge:-} ]] || return 0
  local file=$ip_nginx_challenge expected=${ip_nginx_expected_layout:-} reloaded=${ip_nginx_reloaded:-0} webroot=${ip_nginx_webroot:-} probe=${ip_nginx_probe:-}
  local rc=0 current layout_err="$tmp/ip-nginx-cleanup-layout.err" test_log="$tmp/ip-nginx-cleanup-test.log" settle_err="$tmp/ip-nginx-cleanup-settle.err"
  ip_nginx_challenge='' ip_nginx_expected_layout='' ip_nginx_reloaded=0 ip_nginx_webroot='' ip_nginx_probe=''
  if [[ -n $probe && ! -L $probe && -f $probe ]]; then
    rm -f -- "$probe" || true
  fi
  if [[ -L $file || ! -f $file ]] || ! cmp -s -- "$tmp/ip-nginx-challenge.conf" "$file" || ! rm -- "$file"; then
    say "警告：临时校验文件 $file 已变化或无法删除，未自动重载。请核对后手工清理。" >&2
    rc=1
  fi
  ip_nginx_remove_webroot "$webroot"
  if ((reloaded && !rc)); then
    if [[ -n $expected ]] && declare -F nginx_layout >/dev/null; then
      if ! current=$(nginx_layout ip-snapshot 2>"$layout_err"); then
        say "警告：清理宿主机 Nginx 临时校验文件后核对配置布局失败，内存可能仍保留已删除的临时站点。原因：$(cat "$layout_err" 2>/dev/null)" >&2
        say '请人工核对配置并执行 sudo nginx -t && sudo systemctl reload nginx。' >&2
        rc=1
      elif [[ $current != "$expected" ]]; then
        say '警告：清理宿主机 Nginx 临时校验文件时检测到其他配置发生变化，未自动重载，内存可能仍保留已删除的临时站点。请核对后执行 sudo nginx -t && sudo systemctl reload nginx。' >&2
        rc=1
      elif ! nginx -t >"$test_log" 2>&1; then
        say '警告：清理宿主机 Nginx 临时校验文件后配置检测失败，内存可能仍保留已删除的临时站点：' >&2
        cat -- "$test_log" >&2 || true
        say '请修复后执行 sudo nginx -t && sudo systemctl reload nginx。' >&2
        rc=1
      else
        ip_nginx_wait_clock_tick "${file%/*}" || true
        if ! systemctl reload nginx; then
          say '警告：清理宿主机 Nginx 临时校验文件后重载宿主机 Nginx 失败，内存可能仍保留已删除的临时站点。请执行 sudo nginx -t && sudo systemctl reload nginx 排查。' >&2
          rc=1
        elif ! ip_nginx_wait_reload_settled "${file%/*}" 2>"$settle_err"; then
          say "警告：清理宿主机 Nginx 临时校验文件后等待新工作进程接管失败：$(cat "$settle_err" 2>/dev/null)" >&2
          say '请执行 sudo nginx -t && sudo systemctl reload nginx 确认已加载最新配置。' >&2
          rc=1
        fi
      fi
    else
      say '警告：清理宿主机 Nginx 临时校验文件后缺少布局快照，无法自动重载。请执行 sudo nginx -t && sudo systemctl reload nginx。' >&2
      rc=1
    fi
  fi
  return "$rc"
}
issue_ip_via_host_nginx() {
  # 本函数在 if 条件上下文中执行，Bash 会禁用 set -e，所有关键步骤必须显式判断返回码。
  local out=$1 layout nginx_site_path nginx_v6_http ip_webroot_tmp challenge='' receipt='' attempt rc=1
  local expected_marker="${ip_nginx_marker:-# $marker · IP 证书临时校验}"
  local layout_err="$tmp/ip-nginx-layout.err" snap_err="$tmp/ip-nginx-snapshot.err" settle_err="$tmp/ip-nginx-mount-settle.err" dir stale
  local -a settings stale_dirs
  ip_nginx_recovery_pending=0
  ip_nginx_probe=''
  command -v nginx >/dev/null 2>&1 && command -v ss >/dev/null 2>&1 || return 1
  ss -Hlntp '( sport = :80 )' 2>/dev/null | grep -F '"nginx"' >/dev/null || return 1
  declare -F nginx_layout >/dev/null || return 1
  if declare -p ip_nginx_stale_dirs >/dev/null 2>&1 && ((${#ip_nginx_stale_dirs[@]})); then
    stale_dirs=("${ip_nginx_stale_dirs[@]}")
  else
    stale_dirs=(/etc/nginx/sites-enabled /etc/nginx/conf.d)
  fi
  # 删除前先经布局与时间门禁核查，拦截未发布草稿配置；残留清理与本次挂载共用一次受控重载。
  if ! layout=$(domain=$public_ip nginx_layout ip-add 2>"$layout_err"); then
    if [[ -s $layout_err ]]; then
      say "宿主机 Nginx 临时校验未通过布局检查：$(cat "$layout_err")" >&2
    else
      say '宿主机 Nginx 临时校验未通过布局检查。' >&2
    fi
    return 1
  fi
  mapfile -t settings <<<"$layout"
  [[ ${#settings[@]} == 4 && -n ${settings[0]} && -n ${settings[3]} ]] || return 1
  nginx_site_path=${settings[0]} nginx_v6_http=${settings[1]} ip_nginx_expected_layout=${settings[3]}
  local challenge_conf=${nginx_site_path%/*}/zzzz-colab-fleet-ip-challenge.conf
  for dir in "${stale_dirs[@]}"; do
    stale=$dir/zzzz-colab-fleet-ip-challenge.conf
    if [[ $stale != "$challenge_conf" && ( -e $stale || -L $stale ) ]]; then
      say "残留的临时校验文件 $stale 不在当前托管站点目录，未自动清理，请人工核对。" >&2
      return 1
    fi
  done
  if [[ -e $challenge_conf || -L $challenge_conf ]]; then
    ip_nginx_clean_stale "$challenge_conf" || return 1
    [[ ! -e $challenge_conf && ! -L $challenge_conf ]] || return 1
  fi
  # 每次使用独立目录，绝不修改或删除原网站已有的目录和权限；逐级校验父目录与子目录非符号链接。
  local base=${ip_nginx_webroot_base:-/var/www/colab-fleet-ip-acme}
  local base_parent=${base%/*}
  [[ -n $base_parent && ! -L $base_parent && ! -L $base ]] || return 1
  mkdir -p -m 0755 -- "$base_parent" || return 1
  [[ ! -L $base_parent && -d $base_parent ]] || return 1
  ip_webroot_tmp=$(mktemp -d -- "$base-XXXXXXXX") || return 1
  if ! ip_nginx_webroot_id=$(stat -c '%d:%i' "$ip_webroot_tmp") || [[ -z $ip_nginx_webroot_id ]]; then
    rmdir -- "$ip_webroot_tmp" 2>/dev/null || true
    ip_nginx_webroot_id=''
    return 1
  fi
  if ! chmod 0755 "$ip_webroot_tmp" ||
      ! install -d -m 0755 "$ip_webroot_tmp/.well-known" "$ip_webroot_tmp/.well-known/acme-challenge" ||
      [[ -L $ip_webroot_tmp || -L $ip_webroot_tmp/.well-known || -L $ip_webroot_tmp/.well-known/acme-challenge || ! -d $ip_webroot_tmp/.well-known/acme-challenge ]]; then
    ip_nginx_remove_webroot "$ip_webroot_tmp"
    return 1
  fi
  {
    printf '%s\n' "$expected_marker"
    printf 'server {\n    listen 80;\n'
    if [[ $nginx_v6_http == yes ]]; then printf '    listen [::]:80;\n'; fi
    cat <<NGINX
    server_name $public_ip;
    if (\$host != $public_ip) { return 404; }
    location ^~ /.well-known/acme-challenge/ { root $ip_webroot_tmp; }
    location / { return 404; }
}
NGINX
  } > "$tmp/ip-nginx-challenge.conf" || { ip_nginx_remove_webroot "$ip_webroot_tmp"; return 1; }
  if ! (
    set -C
    umask 022
    exec 3>"$challenge_conf"
    if ! cat "$tmp/ip-nginx-challenge.conf" >&3; then
      rm -f -- "$challenge_conf"
      exit 1
    fi
  ); then
    ip_nginx_remove_webroot "$ip_webroot_tmp"
    return 1
  fi
  ip_nginx_challenge=$challenge_conf
  ip_nginx_webroot=$ip_webroot_tmp
  ip_nginx_reloaded=0
  local current
  if ! current=$(nginx_layout ip-snapshot 2>"$snap_err"); then
    say "宿主机 Nginx 临时校验快照核验失败：$(cat "$snap_err" 2>/dev/null)" >&2
  elif [[ $current != "$ip_nginx_expected_layout" || -L $challenge_conf || ! -f $challenge_conf ]] ||
      ! cmp -s -- "$tmp/ip-nginx-challenge.conf" "$challenge_conf"; then
    say '宿主机 Nginx 配置在挂载临时校验期间发生变化，已取消并回滚临时文件。' >&2
  elif ! nginx -t >"$tmp/ip-nginx-test.log" 2>&1; then
    say '宿主机 Nginx 临时校验配置未通过 nginx -t，已回滚临时文件：' >&2
    cat -- "$tmp/ip-nginx-test.log" >&2 || true
  else
    ip_nginx_wait_clock_tick "$challenge_conf" "${challenge_conf%/*}" || true
    if ! systemctl reload nginx; then
      say '宿主机 Nginx 重载临时校验配置失败，已回滚临时文件。请检查 sudo nginx -t 与 sudo journalctl -u nginx -n 30。' >&2
    else
      ip_nginx_reloaded=1
      if ! ip_nginx_wait_reload_settled "$challenge_conf" "${challenge_conf%/*}" 2>"$settle_err"; then
        say "宿主机 Nginx 挂载临时校验后等待新工作进程接管失败：$(cat "$settle_err" 2>/dev/null)" >&2
      else
        challenge=$(mktemp "$ip_webroot_tmp/.well-known/acme-challenge/fleet-ip-XXXXXXXX") || challenge=''
        if [[ -z $challenge || -z ${challenge##*/} || -L $challenge || ! -f $challenge ]]; then
          say '创建宿主机 Nginx 临时自检探针失败，已取消下单并还原配置。' >&2
        else
          ip_nginx_probe=$challenge
          if ! printf '%s' "${challenge##*/}" > "$challenge" || ! chmod 0644 "$challenge"; then
            say '写入宿主机 Nginx 临时自检探针失败，已取消下单并还原配置。' >&2
            rm -f -- "$challenge" || true
            ip_nginx_probe=''
          else
            receipt=''
            for attempt in {1..15}; do
              receipt=$(curl -q --noproxy '*' -fsS --max-time 2 -H "Host: $public_ip" "http://127.0.0.1/.well-known/acme-challenge/${challenge##*/}" 2>/dev/null) || receipt=''
              if [[ -n "${challenge##*/}" && "$receipt" == "${challenge##*/}" ]]; then break; fi
              sleep .2
            done
            rm -f -- "$challenge" || true
            ip_nginx_probe=''
            if [[ -n "${challenge##*/}" && "$receipt" == "${challenge##*/}" ]]; then
              say '检测到宿主机 Nginx 占用 80 端口，已挂载独立临时公网 IP 验证配置（零停机，签完即自动还原）。'
              if "$app/colab-nexus" ip-certificate --ip "$public_ip" --account-dir "$ip_acme_dir" \
                  --tls-dir "$ip_dir" --agree-tos --validation webroot --webroot "$ip_webroot_tmp" >"$out"; then
                rc=0
              fi
            else
              say '宿主机 Nginx 临时校验自检未命中本机验证文件，已取消下单并还原配置。' >&2
            fi
          fi
        fi
      fi
    fi
  fi
  if ! ip_nginx_cleanup; then
    ip_nginx_recovery_pending=1
    say '警告：宿主机 Nginx 站点待恢复，请核对配置并手动执行 sudo nginx -t && sudo systemctl reload nginx。' >&2
  fi
  return "$rc"
}
wait_ip_certificate() {
  local delay
  for delay in 0 0.3 0.7 2 3; do
    if [[ $delay != 0 ]]; then sleep "$delay"; fi
    if ip_cert_loaded; then return 0; fi
  done
  return 1
}
issue_ip_certificate() {
  local args=(--validation "$ip_validation")
  if [[ $ip_validation == webroot ]]; then args+=(--webroot "$ip_webroot"); fi
  if [[ $ip_validation == relay ]]; then args+=(--relay-listen "${ip_relay_listen:-}"); fi
  if "$app/colab-nexus" ip-certificate --ip "$public_ip" --account-dir "$ip_acme_dir" \
      --tls-dir "$ip_dir" --agree-tos "${args[@]}" >"$1"; then
    return 0
  fi
  if [[ $ip_validation == auto ]] && declare -F issue_ip_via_host_nginx >/dev/null && issue_ip_via_host_nginx "$1"; then
    return 0
  fi
  return 1
}
replace_ip_certificate() {
  local stage
  stage=$(mktemp "$ip_dir/.cert-XXXXXXXX") || return 1
  if ! install -m 0640 -g "$user" "$1" "$stage" || ! mv -fT -- "$stage" "$ip_dir/cert.pem"; then
    rm -f -- "$stage"
    return 1
  fi
}
renew_ip_certificate() {
  local ip_nginx_recovery_pending=0
  require_managed
  check_ip_files
  [[ -f $ip_dir/auto-renew && -f $ip_unit ]] || die '尚未启用公网 IP 自动签发。请在菜单选 9。'
  read_ip_validation
  ip_require_support
  ip_method_hint
  if ip_cert_trusted "$ip_dir/cert.pem" && openssl x509 -in "$ip_dir/cert.pem" -noout -checkend 216000 >/dev/null; then
    ip_cert_loaded || die '证书有效但面板未加载，请检查面板服务和证书权限。'
    say '公网 IP 正式证书剩余有效期超过 60 小时，无需续期。'
    return 0
  fi
  # 下单前先核验面板主服务在线且监听公网端口，避免异常停服时定时续期每 6 小时白耗 Let's Encrypt 额度。
  systemctl is-active --quiet "$service" || die "面板服务 $service 未运行，已取消本次证书申请以保护上游额度。"
  ip_listener_owned || die "面板进程未监听公网 HTTPS 端口 $public_port，未提交证书申请。请检查面板服务和端口归属。"
  say "正在为 $public_ip 申请 Let's Encrypt 正式证书，现有服务不会被停止。"
  if ! issue_ip_certificate "$tmp/issued.pem"; then
    case $ip_validation in
      auto|reuse|caddy)
        say '请检查验证端口的公网入站规则。若 80/443 被非 Caddy 纯反代容器（如 Docker Nginx/NPM/Traefik）占用，可在菜单 9 选 [6] 反代转发协作。';;
      http) say '检查 TCP 80 入站，或选 9 → 3 使用空闲的 TCP 443。';;
      alpn) say '检查 TCP 443 是否直达本机，不要经过终止 TLS 的反代。';;
      webroot) say '请确认公网 IP 的默认网站可在 80 端口直接提供 /.well-known/acme-challenge/ 中的静态文件。';;
      relay) say "请确认现有反代已将 http://$public_ip/.well-known/acme-challenge/ 转发至 ${ip_relay_listen:-} 并完成配置重载。";;
    esac
    die '签发失败，保留原证书。选 9 可重新选择验证方式。'
  fi
  ip_cert_trusted "$tmp/issued.pem" || die '新证书未通过系统信任链或 IP 校验，保留原证书。'
  cp -- "$ip_dir/cert.pem" "$tmp/previous.pem"
  replace_ip_certificate "$tmp/issued.pem" || die '无法写入新证书，保留原证书。'
  if ! wait_ip_certificate; then
    replace_ip_certificate "$tmp/previous.pem" || die '新证书未生效，自动恢复失败，请检查证书目录和磁盘空间。'
    die '新证书未通过面板握手验证，已恢复原证书。'
  fi
  say "已验证 Let's Encrypt 公网 IP 证书，面板已加载新证书，无需重启。"
  if ((ip_nginx_recovery_pending)); then
    say '证书已生效，宿主机 Nginx 站点仍待恢复。请核对配置后手动重载，无需重新申请证书。' >&2
  fi
  openssl x509 -in "$ip_dir/cert.pem" -noout -enddate
}
restore_ip_validation() {
  local backup=$1 stage=''
  [[ -f $backup ]] || return 1
  stage=$(mktemp "$conf/.ip-validation-restore-XXXXXXXX") || return 1
  if ! cp -p -- "$backup" "$stage" || ! mv -fT -- "$stage" "$conf/ip-validation"; then
    rm -f -- "$stage" || true
    return 1
  fi
}
preflight_caddy_admin_http() {
  python3 -I - "${1:-127.0.0.1:2019}" <<'PY' || return 1
import http.client, json, sys
host_port = sys.argv[1]
host, port_str = host_port.rsplit(":", 1)
conn = None
try:
    conn = http.client.HTTPConnection(host, int(port_str), timeout=2)
    conn.request("GET", "/config/apps/http/servers", headers={"Connection": "close"})
    resp = conn.getresponse()
    raw = resp.read((2 << 20) + 1)
    if resp.status != 200 or len(raw) > (2 << 20):
        sys.exit(1)
    data = json.loads(raw.decode("utf-8"))
    if not isinstance(data, dict) or len(data) == 0:
        sys.exit(1)
    sys.exit(0)
except (OSError, ValueError, http.client.HTTPException):
    sys.exit(1)
finally:
    if conn is not None:
        conn.close()
PY
}
# 在独立子进程中切入容器网络命名空间并只读探测容器内 127.0.0.1:2019/config/apps/http/servers，绝不影响主进程命名空间。
preflight_caddy_admin_in_netns() {
  local pid=${1:-}
  [[ $pid =~ ^[1-9][0-9]*$ && $pid -gt 1 ]] || return 1
  python3 -I - "$pid" <<'PY' || return 1
import ctypes, http.client, json, os, sys

pid = sys.argv[1]
ns_path = f"/proc/{pid}/ns/net"
try:
    target_st = os.stat(ns_path)
    self_st = os.stat("/proc/self/ns/net")
except OSError:
    sys.exit(1)
# 与宿主机共享网络命名空间的容器已由宿主机 127.0.0.1:2019 探针覆盖，无需重复切入。
if (target_st.st_dev, target_st.st_ino) == (self_st.st_dev, self_st.st_ino):
    sys.exit(1)

child = os.fork()
if child == 0:
    ns_fd = -1
    try:
        ns_fd = os.open(ns_path, os.O_RDONLY)
        cur_st = os.fstat(ns_fd)
        if (cur_st.st_dev, cur_st.st_ino) != (target_st.st_dev, target_st.st_ino):
            os._exit(1)
        clone_newnet = getattr(os, "CLONE_NEWNET", 0x40000000)
        if hasattr(os, "setns"):
            os.setns(ns_fd, clone_newnet)
        else:
            libc = ctypes.CDLL(None, use_errno=True)
            if libc.setns(ns_fd, clone_newnet) != 0:
                os._exit(1)
        os.close(ns_fd)
        ns_fd = -1
        conn = http.client.HTTPConnection("127.0.0.1", 2019, timeout=2)
        try:
            conn.request("GET", "/config/apps/http/servers", headers={"Connection": "close"})
            resp = conn.getresponse()
            raw = resp.read((2 << 20) + 1)
        finally:
            conn.close()
        if resp.status != 200 or len(raw) > (2 << 20):
            os._exit(1)
        data = json.loads(raw.decode("utf-8"))
        os._exit(0 if isinstance(data, dict) and len(data) > 0 else 1)
    except BaseException:
        if ns_fd >= 0:
            try:
                os.close(ns_fd)
            except OSError:
                pass
        os._exit(1)
_, status = os.waitpid(child, 0)
sys.exit(0 if os.WIFEXITED(status) and os.WEXITSTATUS(status) == 0 else 1)
PY
}
preflight_caddy_docker_containers() {
  local sock=${docker_sock:-/run/docker.sock} cid='' pid=''
  local -a cids=()
  command -v docker >/dev/null 2>&1 && [[ -S $sock && ! -L $sock ]] || return 1
  if [[ $sock == /run/docker.sock && $(stat -c %u "$sock" 2>/dev/null || echo -1) != 0 ]]; then
    return 1
  fi
  mapfile -t cids < <(
    env -u DOCKER_CONTEXT -u DOCKER_TLS_VERIFY -u DOCKER_CERT_PATH \
      DOCKER_HOST="unix://$sock" DOCKER_CONFIG=/proc/self \
      docker ps --no-trunc --format '{{.ID}} {{.Ports}}' 2>/dev/null |
    awk -v ip="${public_ip:-}" '
      {
        id = $1
        sub(/^[^[:space:]]+[[:space:]]*/, "")
        n = split($0, items, /[[:space:],]+/)
        for (i = 1; i <= n; i++) {
          if (items[i] ~ /\/tcp$/ && (index(items[i], "0.0.0.0:80->") == 1 || index(items[i], "[::]:80->") == 1 || index(items[i], ":::80->") == 1 || (ip != "" && index(items[i], ip ":80->") == 1))) {
            if (!seen[id]++ && count < 8) {
              print id
              count++
            }
            break
          }
        }
      }
    ' || true
  )
  ((${#cids[@]})) || return 1
  for cid in "${cids[@]}"; do
    [[ -n $cid ]] || continue
    pid=$(env -u DOCKER_CONTEXT -u DOCKER_TLS_VERIFY -u DOCKER_CERT_PATH \
      DOCKER_HOST="unix://$sock" DOCKER_CONFIG=/proc/self \
      docker inspect --format '{{.State.Pid}}' -- "$cid" 2>/dev/null || true)
    [[ $pid =~ ^[1-9][0-9]*$ && $pid -gt 1 ]] || continue
    if preflight_caddy_admin_in_netns "$pid"; then
      return 0
    fi
  done
  return 1
}
preflight_ip_validation() {
  # 证书剩余有效期超 60 小时切换验证方式时，执行不耗上游额度的本地通道预检，避免无效配置潜伏至续期窗口爆发。
  case $ip_validation in
    http)
      if occupied 80; then
        die '预检未通过：本机 TCP 80 端口已被占用，无法切换为仅使用 HTTP-01 验证，原验证策略未更改。'
      fi;;
    alpn)
      if occupied 443; then
        die '预检未通过：本机 TCP 443 端口已被占用，无法切换为仅使用 TLS-ALPN-01 验证，原验证策略未更改。'
      fi;;
    reuse)
      if ! occupied 80; then
        die '预检未通过：本机 TCP 80 未发现运行中的网站监听，无法切换为自动复用网站验证，原验证策略未更改。'
      fi;;
    caddy)
      if ! preflight_caddy_admin_http "${COLAB_FLEET_PREFLIGHT_CADDY_ADMIN:-127.0.0.1:2019}" &&
         ! preflight_caddy_docker_containers; then
        die '预检未通过：未检测到可达且已启用 HTTP 服务的宿主机或 Docker 容器 Caddy 管理接口（127.0.0.1:2019/config/apps/http/servers），请确认 Caddy 已启用本地管理接口，原验证策略未更改。'
      fi;;
    relay)
      python3 -I - "$public_ip" "${ip_relay_listen:-}" "${COLAB_FLEET_PREFLIGHT_HTTP_ADDR:-}" <<'PY' || exit 1
import http.client, http.server, secrets, socket, sys, threading

public_ip, listen_addr, probe_override = sys.argv[1:4]
host, port_str = listen_addr.rsplit(":", 1)
port = int(port_str)
token = secrets.token_urlsafe(24)
proof = secrets.token_urlsafe(24).encode("ascii")
expected_path = "/.well-known/acme-challenge/" + token

class RelayPreflightHandler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == expected_path:
            self.send_response(200)
            self.send_header("Content-Type", "application/octet-stream")
            self.send_header("Content-Length", str(len(proof)))
            self.end_headers()
            self.wfile.write(proof)
            return
        self.send_response(404)
        self.end_headers()
    def log_message(self, *_):
        pass

class ReusableThreadingServer(http.server.ThreadingHTTPServer):
    allow_reuse_address = True

try:
    srv = ReusableThreadingServer((host, port), RelayPreflightHandler)
except OSError as exc:
    sys.exit(f"安装器：反代协作监听地址 {listen_addr} 无法在本机绑定（{exc}），请检查网卡地址与端口占用，原验证策略未更改。")

thread = threading.Thread(target=srv.serve_forever, daemon=True)
thread.start()

targets = []
if probe_override:
    for item in probe_override.split(","):
        item = item.strip()
        if item:
            ph, pp = item.rsplit(":", 1)
            targets.append((ph, int(pp)))
else:
    targets.append(("127.0.0.1", 80))
    # 仅在公网 IP 实际绑定于本机网卡时补充本机探针，绝不发起外网请求。
    try:
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as probe_sock:
            probe_sock.bind((public_ip, 0))
        targets.append((public_ip, 80))
    except OSError:
        pass

ok = False
try:
    for probe_host, probe_port in targets:
        conn = None
        try:
            conn = http.client.HTTPConnection(probe_host, probe_port, timeout=2.5)
            conn.request("GET", expected_path, headers={"Host": public_ip, "Connection": "close"})
            resp = conn.getresponse()
            body = resp.read(len(proof) + 64)
            if resp.status == 200 and body == proof:
                ok = True
                break
        except (OSError, http.client.HTTPException):
            continue
        finally:
            if conn is not None:
                conn.close()
finally:
    srv.shutdown()
    srv.server_close()

if not ok:
    sys.exit(
        f"安装器：反代转发预检未通过：访问本机 80 端口（Host: {public_ip}）未能到达 {listen_addr}。"
        "请确认现有反代已配置 /.well-known/acme-challenge/ 转发并完成重载，原验证策略未更改。"
    )
PY
      ;;
    webroot)
      python3 -I - "$public_ip" "$ip_webroot" "${COLAB_FLEET_PREFLIGHT_HTTP_ADDR:-}" <<'PY' || exit 1
import http.client, os, secrets, socket, stat, sys

public_ip, root_path, probe_override = sys.argv[1:4]
token = "fleet-preflight-" + secrets.token_urlsafe(18)
proof = secrets.token_urlsafe(24).encode("ascii")
expected_path = "/.well-known/acme-challenge/" + token

def open_dir_nofollow(parent_fd, name, *, create=False):
    created = False
    flags = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
    if create:
        try:
            os.mkdir(name, 0o755, dir_fd=parent_fd)
            created = True
        except FileExistsError:
            pass
    fd = os.open(name, flags, dir_fd=parent_fd)
    try:
        st = os.fstat(fd)
        if not stat.S_ISDIR(st.st_mode):
            raise OSError("非目录对象")
        if created:
            # 全局 umask 077 会将 mkdir 权限掩成 0700，仅对本次新建验证目录显式放开 0755 供非 root 网站服务穿越读取。
            os.fchmod(fd, 0o755)
    except BaseException:
        os.close(fd)
        raise
    return fd, created

root_fd = wk_fd = acme_fd = -1
wk_created = acme_created = False
probe_created = False
try:
    try:
        root_fd = os.open(root_path, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
        wk_fd, wk_created = open_dir_nofollow(root_fd, ".well-known", create=True)
        acme_fd, acme_created = open_dir_nofollow(wk_fd, "acme-challenge", create=True)
        file_fd = os.open(token, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o644, dir_fd=acme_fd)
        try:
            os.write(file_fd, proof)
            os.fchmod(file_fd, 0o644)
            os.fsync(file_fd)
            probe_created = True
        finally:
            os.close(file_fd)
    except OSError as exc:
        sys.exit(f"安装器：网站目录预检失败，无法在 {root_path} 下安全写入验证探针（{exc}），原验证策略未更改。")

    targets = []
    if probe_override:
        for item in probe_override.split(","):
            item = item.strip()
            if item:
                ph, pp = item.rsplit(":", 1)
                targets.append((ph, int(pp)))
    else:
        targets.append(("127.0.0.1", 80))
        try:
            with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as probe_sock:
                probe_sock.bind((public_ip, 0))
            targets.append((public_ip, 80))
        except OSError:
            pass

    ok = False
    for probe_host, probe_port in targets:
        conn = None
        try:
            conn = http.client.HTTPConnection(probe_host, probe_port, timeout=2.5)
            conn.request("GET", expected_path, headers={"Host": public_ip, "Connection": "close"})
            resp = conn.getresponse()
            body = resp.read(len(proof) + 64)
            if resp.status == 200 and body == proof:
                ok = True
                break
        except (OSError, http.client.HTTPException):
            continue
        finally:
            if conn is not None:
                conn.close()
    if not ok:
        sys.exit(
            f"安装器：网站目录预检未通过：访问本机 80 端口（Host: {public_ip}）未能读回 {root_path} 下的临时探针。"
            "请确认公网 IP 默认站点指向该目录，原验证策略未更改。"
        )
finally:
    if probe_created and acme_fd >= 0:
        try:
            os.unlink(token, dir_fd=acme_fd)
        except OSError:
            pass
    if acme_fd >= 0:
        os.close(acme_fd)
    if acme_created and wk_fd >= 0:
        try:
            os.rmdir("acme-challenge", dir_fd=wk_fd)
        except OSError:
            pass
    if wk_fd >= 0:
        os.close(wk_fd)
    if wk_created and root_fd >= 0:
        try:
            os.rmdir(".well-known", dir_fd=root_fd)
        except OSError:
            pass
    if root_fd >= 0:
        os.close(root_fd)
PY
      ;;
    auto) :;;
  esac
}
activate_ip_certificate() {
  require_managed
  check_ip_files
  ip_require_support
  ip_renew_layout
  [[ -f $ip_unit && -f $ip_dir/cert.pem && -f $ip_dir/key.pem ]] || die '公网入口配置不完整，请先检查菜单 8。'
  validate_ip_method
  if [[ $ip_validation == webroot ]]; then
    [[ -d $ip_webroot && ! -L $ip_webroot && $(realpath -e -- "$ip_webroot") == "${ip_webroot%/}" ]] ||
      die '网站目录必须存在，且不能经过符号链接。请填写宿主机上的实际目录。'
  fi
  local had_auto_renew=0 had_validation=0 had_missing_validation=0 validation_backup='' old_validation='' old_target=''
  if [[ -e $ip_dir/auto-renew ]]; then had_auto_renew=1; fi
  if [[ ! -e $conf/ip-validation && ! -L $conf/ip-validation ]]; then
    # 旧版已启自动续期但尚未创建 ip-validation 时等价于合法隐式 auto，失败回滚须清除新写入的失效配置。
    had_missing_validation=1
  elif [[ -f $conf/ip-validation && ! -L $conf/ip-validation ]] && (read_ip_validation) 2>/dev/null; then
    had_validation=1
    validation_backup="$tmp/ip-validation.before"
    cp -p -- "$conf/ip-validation" "$validation_backup"
    old_validation=$(sed -n '1p' "$validation_backup")
    old_target=$(sed -n '2p' "$validation_backup")
  fi
  local setup_ok=1 renewfile='' choicefile='' target_value=$ip_webroot
  if [[ $ip_validation == relay ]]; then target_value=${ip_relay_listen:-}; fi
  local method_changed=0 cert_fresh=0
  if ((!had_validation)) || [[ $ip_validation != "$old_validation" || $target_value != "$old_target" ]]; then
    method_changed=1
  fi
  if ip_cert_trusted "$ip_dir/cert.pem" && openssl x509 -in "$ip_dir/cert.pem" -noout -checkend 216000 >/dev/null 2>&1; then
    cert_fresh=1
  fi
  # 证书剩余超 60 小时时不会联机向 Let's Encrypt 下单，落盘新验证方式前先完成本地通道预检，失败不改动既有配置。
  if ((cert_fresh)) && ((method_changed || ${ip_method_given:-0})); then
    preflight_ip_validation
  fi
  if ! install -d -m 0700 "$ip_acme_dir" ||
     ! ip_renew_service > "$tmp/ip.service" ||
     ! ip_renew_timer > "$tmp/ip.timer" ||
     ! install -m 0644 "$tmp/ip.service" "$ip_renew_unit.service" ||
     ! install -m 0644 "$tmp/ip.timer" "$ip_renew_unit.timer"; then
    setup_ok=0
  fi
  if ((setup_ok)); then
    renewfile=$(mktemp "$ip_dir/.auto-renew-XXXXXXXX") || setup_ok=0
    if ((setup_ok)); then
      if ! printf '%s\n' "$public_ip" > "$renewfile" || ! chmod 0644 "$renewfile" || ! mv -fT -- "$renewfile" "$ip_dir/auto-renew"; then
        rm -f -- "$renewfile" || true
        setup_ok=0
      fi
    fi
  fi
  if ((setup_ok)); then
    # 只保存数据，不执行配置文件。续期任务与首次申请使用同一验证方式。
    choicefile=$(mktemp "$conf/.ip-validation-XXXXXXXX") || setup_ok=0
    if ((setup_ok)); then
      if ! printf '%s\n%s\n' "$ip_validation" "$target_value" > "$choicefile" || ! mv -fT -- "$choicefile" "$conf/ip-validation"; then
        rm -f -- "$choicefile" || true
        setup_ok=0
      fi
    fi
  fi
  if ((setup_ok)); then
    if ! systemctl daemon-reload || ! systemctl enable --now colab-fleet-ip-renew.timer ||
       ! systemctl is-active --quiet colab-fleet-ip-renew.timer ||
       ! systemctl is-enabled --quiet colab-fleet-ip-renew.timer; then
      setup_ok=0
    fi
  fi
  if ((!setup_ok)); then
    if ((!had_auto_renew)); then
      if [[ -f $ip_renew_unit.timer ]]; then systemctl disable --now colab-fleet-ip-renew.timer || true; fi
      rm -f -- "$ip_renew_unit.timer" "$ip_renew_unit.service" "$ip_dir/auto-renew" "$conf/ip-validation" || true
      if [[ -d $ip_acme_dir && ! -e $ip_acme_dir/account.pem ]]; then rmdir -- "$ip_acme_dir" 2>/dev/null || true; fi
      systemctl daemon-reload || true
    elif ((had_validation)) && [[ -f $validation_backup ]]; then
      restore_ip_validation "$validation_backup" || true
    elif ((had_missing_validation)); then
      rm -f -- "$conf/ip-validation" || true
    fi
    die '写入自动续期配置或启动定时器失败，已回滚本次半截变更。请检查磁盘空间与 systemd 后重试。'
  fi
  say '已开启自动续期，每 6 小时检查一次，剩余有效期不超过 60 小时时自动申请。'
  if ((cert_fresh)); then
    read_ip_validation
    ip_method_hint
    if ! ip_cert_loaded; then
      if ((had_auto_renew && had_validation)) && [[ -f $validation_backup ]]; then
        restore_ip_validation "$validation_backup" || true
      elif ((had_auto_renew && had_missing_validation)); then
        rm -f -- "$conf/ip-validation" || true
      fi
      die '证书有效但面板未加载，请检查面板服务和证书权限。'
    fi
    if ((method_changed || ${ip_method_given:-0})); then
      say "新验证方式已通过本地通道预检并保存；现有公网 IP 正式证书剩余有效期超过 60 小时，本次未向 Let's Encrypt 发起联机续期，将在剩余不超过 60 小时时按新策略自动续期。"
    else
      say '公网 IP 正式证书剩余有效期超过 60 小时，无需续期。'
    fi
    return 0
  fi
  # 将首次新策略签发纳入回滚保护：若原本已启用自动续期且存在合法旧策略，新策略签发失败时恢复原策略。
  local renew_rc=0
  set +e
  (
    set -e
    trap 'if declare -F ip_nginx_cleanup >/dev/null; then ip_nginx_cleanup || true; fi' EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM
    renew_ip_certificate
  )
  renew_rc=$?
  set -e
  if ((renew_rc != 0)); then
    if ((had_auto_renew && had_validation)) && [[ -f $validation_backup ]]; then
      restore_ip_validation "$validation_backup" || true
      say '新验证方式签发失败，已自动回滚保留原有的自动续期验证策略。' >&2
    elif ((had_auto_renew && had_missing_validation)); then
      rm -f -- "$conf/ip-validation" || true
      say '新验证方式签发失败，已自动回滚恢复原有的默认自动验证策略。' >&2
    fi
    exit "$renew_rc"
  fi
}
ip_ready() {
  read_ip_settings || return 1
  local ca="$ip_dir/cert.pem"
  if ip_cert_trusted "$ip_dir/cert.pem"; then ca=$ip_ca_bundle; fi
  # 本地验证服务端证书、IP 和就绪响应，不经外网，也不假定安全组已经放行。
  curl -q --noproxy '*' -fsS --max-time 4 --cacert "$ca" \
    --connect-to "$public_ip:$public_port:127.0.0.1:$public_port" "https://$public_ip:$public_port/api/ready" |
    python3 -I -c 'import json,sys; sys.exit(json.load(sys.stdin).get("ready") is not True)'
}
ip_upgrade_ready() {
  # 只豁免已经过期且已有自动续期记录的证书。主进程必须在本机就绪并持有原端口。
  # 证书损坏、登记的 IP 不符、未到生效期或有效证书握手失败仍回滚。
  read_ip_settings || return 1
  if [[ -f $ip_dir/auto-renew && ! -L $ip_dir/auto-renew && $(<"$ip_dir/auto-renew") == "$public_ip" &&
        -f $ip_dir/cert.pem && ! -L $ip_dir/cert.pem ]] &&
     openssl x509 -in "$ip_dir/cert.pem" -noout -ext subjectAltName 2>/dev/null | grep -Fxq "    IP Address:$public_ip" &&
     ! openssl x509 -in "$ip_dir/cert.pem" -noout -checkend 0 >/dev/null 2>&1; then
    ip_listener_owned || return 1
    say '公网 IP 证书已过期，面板仍在监听。请立即选 9 重新签发，成功前请用 SSH 转发访问。'
    return 0
  fi
  ip_ready
}
ip_hint() {
  read_ip_settings || die '无法读取公网 IP 设置。'
  if [[ -f $ip_dir/auto-renew ]]; then
    read_ip_validation
    ip_method_hint
    if systemctl is-active --quiet colab-fleet-ip-renew.timer && systemctl is-enabled --quiet colab-fleet-ip-renew.timer; then
      say 'IP 证书自动续期已启用，检查周期 6 小时。选 9 可立即检查。'
    else
      say '警告：续期定时器未正常启用，请在菜单选 9 修复。'
    fi
  fi
  if ! ip_ready 2>/dev/null; then
    say '公网 IP 入口未通过本机 HTTPS 验证。请检查端口、证书有效期和服务日志，选 9 检查签发。'
    return 1
  fi
  say "面板访问地址：https://$public_ip:$public_port"
  say "请在云安全组和系统防火墙放行 TCP $public_port，建议仅允许自己的来源 IP。无需开放回环端口 $port。"
  if ip_cert_trusted "$ip_dir/cert.pem"; then
    ip_cert_loaded || { say '磁盘上的正式证书与当前面板握手不一致，请核对服务状态。'; return 1; }
    say '公网 IP 正式证书已生效，系统信任链及 IP 校验通过。请保持所选验证通道可用。'
  else
    say '当前使用自签名证书。登录前请逐位核对 SHA-256 指纹，不一致请立即退出。选 9 可申请正式证书。'
  fi
  openssl x509 -in "$ip_dir/cert.pem" -noout -fingerprint -sha256 -enddate
  say '如公网 IP 变化，请在菜单选 8 关闭后重新开启。'
}
enable_ip() {
  require_managed
  base_tools
  grep -q '^enable_ip() {' "$app/install.sh" || die '请先在菜单选 4 升级面板，再选 8 开启公网 IP。'
  [[ -z $(saved domain) || $action == ip-enable ]] || die '已有域名，打开菜单选 8 可单独启用 IP 入口。'
  [[ $(saved port) == "$port" ]] && health "$(saved tag)" || service_not_ready
  local target
  for target in "$ip_dir" "$conf/ip-https" "$ip_unit" "$ip_unit.new"; do
    [[ ! -e $target && ! -L $target ]] || die "公网配置已存在，拒绝覆盖 $target"
  done
  [[ ! -L $unit.d ]] || die 'systemd 配置目录被重定向，已停止操作。'
  if [[ $public_port == "$port" ]] || occupied "$public_port"; then
    die "端口 $public_port 已被占用，原访问范围未变。请在菜单选 8 更换公网端口。"
  fi
  check_database
  if ! command -v openssl >/dev/null; then apt_install openssl; fi
  ensure_admin || { access_hint; die '公网 IP 尚未启用。请在菜单选 8 重试。'; }
  # 私钥只在安装器私有目录生成，服务用户只有读取权限。
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -sha256 -days 365 \
    -subj "/CN=$public_ip" -addext "subjectAltName=IP:$public_ip" -addext 'basicConstraints=critical,CA:FALSE' \
    -addext 'extendedKeyUsage=serverAuth' -keyout "$tmp/key.pem" -out "$tmp/cert.pem" ||
    die '生成 IP 证书失败，请检查 OpenSSL 版本。原访问范围未变。'
  check_database
  save ip-https "$public_ip $public_port"
  ip_rollback=1
  install -d -m 0750 -g "$user" "$ip_dir"
  install -m 0640 -g "$user" "$tmp/cert.pem" "$tmp/key.pem" "$ip_dir/"
  mkdir -p "$unit.d"
  ip_settings > "$ip_unit.new"
  mv -T "$ip_unit.new" "$ip_unit"
  systemctl daemon-reload
  systemctl restart "$service"
  wait_health "$(saved tag)" && ip_ready || die '未能确认公网 IP 的 HTTPS 服务已就绪。'
  ip_rollback=0
  if ((${ip_agree:-0})); then
    # 签发失败不影响既有入口，继续完成 CLI 安装并向用户报告真实证书状态。
    # 子壳必须显式注册退出与信号陷阱，确保中断时清理宿主机 Nginx 临时校验文件并重载还原。
    local issue_rc=0
    set +e
    (
      set -e
      trap 'if declare -F ip_nginx_cleanup >/dev/null; then ip_nginx_cleanup || true; fi' EXIT
      trap 'exit 130' INT
      trap 'exit 143' TERM
      activate_ip_certificate
    )
    issue_rc=$?
    set -e
    if ((issue_rc)); then say '正式证书暂未生效，已保留原入口。请选 3 查看续期状态，选 9 重试。'; fi
  fi
}
disable_ip() {
  require_managed
  check_database
  remove_ip_files
  systemctl daemon-reload
  systemctl restart "$service"
  wait_health "$(saved tag)" || service_not_ready
  say '已关闭公网 IP 入口。云安全组如有单独放行的端口，请一并收回。'
  if [[ -n $(saved domain) ]]; then say "域名仍可使用：https://$(saved domain)"; else access_hint; fi
}

# 读取 Nginx 自己解析出的文件列表。只输出安装片段路径和监听族，不输出站点配置。
nginx_layout() {
  python3 -I - "$1" "$domain" "$(systemctl show -p MainPID --value nginx)" "$(saved nginx-site)" "$(saved nginx-layout-sha)" "$(saved nginx-sha)" <<'PY'
import fnmatch, glob, hashlib, os, re, subprocess, sys, time
from pathlib import Path

action, domain, pid, recorded_site, verified_layout, site_sha = sys.argv[1:]
snapshot = action in ("snapshot", "ip-snapshot")
def refuse(message):
    sys.exit(message + "。请先核对 sudo nginx -t、sudo ss -lntp，或在现有站点中手工配置反向代理。")

master = Path("/proc") / pid
binary = Path("/usr/sbin/nginx")
if not binary.is_file() or not master.exists() or not (master/"exe").samefile(binary):
    refuse("80/443 的服务不属于系统 nginx.service")
title = (master/"cmdline").read_bytes().rstrip(b"\0").replace(b"\0", b" ").decode()
if not re.fullmatch(r"nginx: master process (?:/usr/sbin/)?nginx(?: -g daemon on;\s*master_process on;)?\s*", title):
    refuse("Nginx 的启动参数不是标准 Debian/Ubuntu 配置")

v6 = set()
has_v4 = False
listeners = subprocess.check_output(["ss", "-Hlntp", "( sport = :80 or sport = :443 )"], text=True)
for row in listeners.splitlines():
    address = row.split()[3]
    host, port = address.rsplit(":", 1)
    if set(re.findall(r'\("([^"]+)",pid=', row)) != {"nginx"} or not re.search(r'pid='+pid+r',', row):
        refuse("检测到 Nginx 和其他进程分别持有公网监听端口")
    if host == "0.0.0.0":
        has_v4 = True
    elif host in ("[::]", "*"):
        v6.add(port)
    else:
        refuse("Nginx 使用专用 IP 监听")
if not has_v4:
    refuse("未找到 Nginx 的 IPv4 通配监听")

check = subprocess.run([str(binary), "-T"], stdout=subprocess.PIPE, stderr=subprocess.PIPE)
if check.returncode or b"conflicting server name" in check.stderr:
    refuse("当前 Nginx 配置检查失败或已有重复域名")
files = {}
for line in check.stdout.decode(errors="surrogateescape").splitlines(keepends=True):
    heading = re.fullmatch(r"# configuration file (/.+):\n?", line)
    if heading:
        current = Path(heading[1])
        files[current] = []
    elif files:
        files[current].append(line)
root = Path("/etc/nginx/nginx.conf")
if not files or next(iter(files)) != root:
    refuse("活动 Nginx 配置入口不是 /etc/nginx/nginx.conf")

# 开放源码版 Nginx 无运行配置导出接口，拒绝加载时间晚于现有 worker 的配置改动。
boot = time.time() - time.clock_gettime(time.CLOCK_BOOTTIME)
started = []
for child in (master/"task"/pid/"children").read_text().split():
    try:
        proc = Path("/proc")/child
        if (proc/"cmdline").read_bytes().rstrip(b"\0") == b"nginx: worker process":
            ticks = int((proc/"stat").read_text().rsplit(")", 1)[1].split()[19])
            started.append(boot + ticks/os.sysconf("SC_CLK_TCK"))
    except FileNotFoundError:
        continue
if not started:
    refuse("无法确认 Nginx 运行配置的加载时间")

tokenizer = re.compile(r"""(?:\\.|\$\{[^}]*\}|"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|[^\s;{}#'"\\])+|\#[^\n]*|[;{}]""")
last = None
check_times = set(files)
managed_names = {"zzzz-colab-fleet.conf", "zzzz-colab-fleet-challenge.conf", "zzzz-colab-fleet-ip-challenge.conf"}
for path, lines in files.items():
    stack, args = [], []
    for match in tokenizer.finditer("".join(lines)):
        token = match[0]
        if token.startswith("#"):
            continue
        if token not in (";", "{", "}"):
            args.append(token.strip("'\""))
            continue
        if token == "}":
            if stack:
                stack.pop()
        elif args:
            name = args[0]
            if not snapshot and str(path) != recorded_site and "$colab_fleet_connection" in args:
                refuse("已有站点定义或引用同名的 WebSocket 连接变量")
            if path == root and stack == ["http"] and name in ("server", "include"):
                last = args[1] if name == "include" and len(args) == 2 else None
            if name == "include" and len(args) == 2 and glob.has_magic(args[1]):
                parent = Path(args[1]).parent
                if not parent.is_absolute():
                    parent = root.parent/parent
                if parent.is_dir():
                    check_times.add(parent)
            # IP 验证仅跳过待替换片段自身的名称冲突。归属、全局布局和时间检查仍然生效。
            replacing = action == "ip-add" and path.name == "zzzz-colab-fleet-ip-challenge.conf" and path.parent in (Path("/etc/nginx/sites-enabled"), Path("/etc/nginx/conf.d"))
            if action in ("add", "ip-add") and name == "server_name" and str(path) != recorded_site and not replacing:
                for value in args[1:]:
                    value = value.lower().rstrip(".")
                    if value.startswith("~") or "$" in value or "\\" in value:
                        refuse("站点含动态或正则 server_name，无法排除域名冲突")
                    if fnmatch.fnmatchcase(domain, value) or (value.startswith(".") and (domain==value[1:] or domain.endswith(value))):
                        refuse("域名已由已有 Nginx 站点管理")
            if token == "{":
                stack.append(name)
        args = []
if last not in ("/etc/nginx/sites-enabled/*", "/etc/nginx/conf.d/*.conf"):
    refuse("http 块末尾没有可独立添加站点的标准 include")
folder = Path(last).parent
if folder.is_symlink() or not folder.is_dir() or any(s.name > min(managed_names) and s.name not in managed_names for s in map(Path,glob.glob(last))):
    refuse("无法在既有虚拟主机之后安全添加托管站点")
# 域名绑定需自行更换站点，通用布局摘要因而排除了托管文件。IP 续期不应发布任何域名改动，
# 必须在清理残留前、挂载及还原重载前分别验证摘要之外的文件。
if action in ("ip-add", "ip-snapshot"):
    site = folder / "zzzz-colab-fleet.conf"
    if folder / "zzzz-colab-fleet-challenge.conf" in files:
        refuse("检测到托管域名的临时校验配置，无法随 IP 验证一起重载")
    if recorded_site or site in files:
        if (str(site) != recorded_site or site not in files or site.is_symlink() or not site.is_file()
                or hashlib.sha256(site.read_bytes()).hexdigest() != site_sha):
            refuse("托管域名站点与保存记录不同，已取消 IP 验证配置重载")
digest = hashlib.sha256()
for path, lines in sorted(files.items()):
    if path.parent == folder and path.name in managed_names:
        continue
    digest.update(os.fsencode(path) + b"\0")
    digest.update("".join(lines).encode(errors="surrogateescape") + b"\0")
layout = digest.hexdigest()
if snapshot:
    print(layout)
    sys.exit()
if not recorded_site or layout != verified_layout:
    for entry in check_times:
        if max(entry.stat().st_ctime, entry.lstat().st_ctime) > min(started):
            refuse("Nginx 配置或包含目录已有尚未确认加载的修改，请先审阅并自行重载")
print(folder/"zzzz-colab-fleet.conf")
print("yes" if "80" in v6 or ("443" in v6 and not re.search(r":80\s", listeners)) else "no")
print("yes" if "443" in v6 or ("80" in v6 and not re.search(r":443\s", listeners)) else "no")
print(layout)
PY
}

nginx_reload() {
  local current
  current=$(nginx_layout snapshot) && [[ $current == "$nginx_expected_layout" ]] || {
    say '其他 Nginx 配置在操作期间发生变化，平滑重载已取消。请审阅现有配置，运行 sudo nginx -t 后自行重载。' >&2
    return 1
  }
  nginx -t >"$tmp/nginx-test.log" 2>&1 || return 1
  if [[ -n ${nginx_site:-} ]]; then ip_nginx_wait_clock_tick "${nginx_site%/*}" "$nginx_site" || true; fi
  systemctl reload nginx || return 1
  if [[ -n ${nginx_site:-} ]]; then ip_nginx_wait_reload_settled "${nginx_site%/*}" || true; fi
}

nginx_restore() {
  local restored=1 key stage_file=''
  if [[ -f $tmp/nginx.before ]]; then
    if stage_file=$(mktemp "$(dirname "$nginx_site")/.nginx.restore-XXXXXXXX" 2>/dev/null); then
      if install -m 0644 "$tmp/nginx.before" "$stage_file" && mv -fT -- "$stage_file" "$nginx_site"; then
        stage_file=''
      else
        rm -f -- "$stage_file" 2>/dev/null || true
        restored=0
      fi
    else
      restored=0
    fi
  else
    rm -f -- "$nginx_site" || restored=0
  fi
  rm -f -- "$nginx_challenge" || restored=0
  if [[ -n $nginx_new_renewal && -f $nginx_new_renewal && ! -e $nginx_new_renewal.paused ]]; then
    mv -- "$nginx_new_renewal" "$nginx_new_renewal.paused" || restored=0
  fi
  for key in domain nginx-site nginx-sha nginx-layout-sha; do
    if [[ -f $tmp/nginx-records/$key ]]; then
      if stage_file=$(mktemp "$conf/.$key.restore-XXXXXXXX" 2>/dev/null); then
        if cp -p -- "$tmp/nginx-records/$key" "$stage_file" && mv -fT -- "$stage_file" "$conf/$key"; then
          stage_file=''
        else
          rm -f -- "$stage_file" 2>/dev/null || true
          restored=0
        fi
      else
        restored=0
      fi
    else
      rm -f -- "$conf/$key" || restored=0
    fi
  done
  if ((restored)) && nginx_reload; then
    say '已还原原有 Nginx 站点并平滑重载。'
  else
    preserve_tmp=1
    say "原站点未能自动恢复。安装器保留了 $tmp 中的现场及原配置副本。请核对 $nginx_site，运行 sudo nginx -t 并修正报错，再运行 sudo systemctl reload nginx。"
  fi
}

nginx_http_site() {
  printf 'server {\n    listen 80;\n'
  if [[ $nginx_v6_http == yes ]]; then printf '    listen [::]:80;\n'; fi
  cat <<NGINX
    server_name $domain;
    if (\$host != $domain) { return 404; }
    if (\$http_host = "") { return 404; }
    location ^~ /.well-known/acme-challenge/ { root $webroot; }
NGINX
  if [[ $1 == verify ]]; then
    printf '    location / { return 404; }\n}\n'
  else
    printf '    location / { return 308 https://%s$request_uri; }\n}\n' "$domain"
  fi
}

nginx_tls_site() {
  printf 'server {\n    listen 443 ssl;\n'
  if [[ $nginx_v6_https == yes ]]; then printf '    listen [::]:443 ssl;\n'; fi
  cat <<NGINX
    server_name $domain;
    ssl_certificate /etc/letsencrypt/live/$lineage/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/$lineage/privkey.pem;
    if (\$host != $domain) { return 404; }
    if (\$http_host = "") { return 404; }
    client_max_body_size 0;
    location / {
        proxy_pass http://127.0.0.1:$port;
        proxy_http_version 1.1;
        proxy_set_header Host \$host;
        proxy_set_header X-Forwarded-Host \$host;
        proxy_set_header X-Forwarded-Proto \$scheme;
        proxy_set_header X-Forwarded-For \$remote_addr;
        proxy_set_header X-Real-IP \$remote_addr;
        proxy_set_header Upgrade \$http_upgrade;
        proxy_set_header Connection \$colab_fleet_connection;
        proxy_request_buffering off;
        proxy_buffering off;
        proxy_read_timeout 24h;
        proxy_send_timeout 24h;
    }
}
NGINX
}

nginx_lineage() {
  printf 'colab-fleet-%s' "$(printf '%s' "$1" | sha256sum | cut -c1-24)"
}

nginx_certificate_loaded() {
  python3 -I - "$1" "/etc/letsencrypt/live/$(nginx_lineage "$1")/cert.pem" <<'PY'
import socket, ssl, sys
from pathlib import Path
domain, cert = sys.argv[1:]
try:
    expected = ssl.PEM_cert_to_DER_cert(Path(cert).read_text(encoding="ascii"))
    with socket.create_connection(("127.0.0.1", 443), timeout=3) as sock:
        with ssl.create_default_context().wrap_socket(sock, server_hostname=domain) as tls:
            sys.exit(0 if tls.getpeercert(binary_form=True) == expected else 1)
except (OSError, ValueError):
    sys.exit(1)
PY
}

nginx_migrate_renew_hook() {
  local name=$1 lineage
  lineage=$(nginx_lineage "$name")
  local renewal=/etc/letsencrypt/renewal/$lineage.conf
  [[ -e $renewal ]] || return 0
  [[ ! -L $renewal && $(cat "/var/www/$lineage/.colab-fleet-owner" 2>/dev/null) == "$name" ]] ||
    die "请先核对 $renewal 的归属，未更改续签钩子"
  python3 -I - "$renewal" "$nginx_cert_hook" <<'PY'
import fcntl, os, re, stat, sys, tempfile
from pathlib import Path
path, hook = Path(sys.argv[1]), sys.argv[2].encode()
previous = (b'nginx -t && systemctl reload nginx',
            b'test "${COLAB_FLEET_NGINX_TRANSACTION:-}" = 1 || { nginx -t && systemctl reload nginx; }')
rule = re.compile(rb'^(renew_hook|deploy_hook)([ \t]*=[ \t]*)([^\r\n]*)$', re.M)
def replacement(data):
    matches = list(rule.finditer(data))
    if len(matches) == 1 and matches[0][3] == hook:
        return None
    if len(matches) != 1 or matches[0][3] not in previous:
        sys.exit(f"请核对 {path} 中自定义的续签钩子，并将面板证书的 renew_hook 设为 " + hook.decode())
    start, end = matches[0].span(3)
    return data[:start] + hook + data[end:]
if replacement(path.read_bytes()) is None:
    sys.exit()
# Debian 12 的 Certbot 尚无 reconfigure 命令。沿用其配置锁，仅迁移本安装器的旧钩子。
with (path.parent.parent / ".certbot.lock").open("a") as lock:
    try:
        fcntl.lockf(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except BlockingIOError:
        sys.exit("Certbot 正在运行。请等待续签结束后重新绑定面板域名。")
    updated = replacement(path.read_bytes())
    if updated is not None:
        metadata = path.stat()
        with tempfile.NamedTemporaryFile(dir=path.parent, prefix=".colab-fleet-", delete=False) as new:
            try:
                os.fchmod(new.fileno(), stat.S_IMODE(metadata.st_mode))
                os.fchown(new.fileno(), metadata.st_uid, metadata.st_gid)
                new.write(updated)
                new.flush()
                os.fsync(new.fileno())
                os.replace(new.name, path)
            finally:
                Path(new.name).unlink(missing_ok=True)
PY
}

reload_certificate() {
  require_managed
  domain=$(saved domain)
  nginx_site=$(saved nginx-site); nginx_expected_layout=$(saved nginx-layout-sha)
  [[ -n $domain && -n $nginx_site && -n $nginx_expected_layout ]] || die '请先用安装菜单绑定 Nginx 面板域名。'
  if [[ -n ${RENEWED_LINEAGE:-} && $RENEWED_LINEAGE != "/etc/letsencrypt/live/$(nginx_lineage "$domain")" ]]; then
    die '本次 Certbot 续签谱系与当前面板域名不同，请核对 Certbot 钩子归属。'
  fi
  nginx_migrate_renew_hook "$domain"
  if nginx_certificate_loaded "$domain"; then say 'Nginx 已提供磁盘上的面板证书。'; return; fi
  local challenge=${nginx_site%/*}/zzzz-colab-fleet-challenge.conf attempt
  if [[ ! -f $nginx_site || -L $nginx_site || -e $challenge || -L $challenge ]] ||
      [[ $(sha256sum "$nginx_site" | cut -d' ' -f1) != "$(saved nginx-sha)" ]] || ! nginx_reload; then
    die "新证书已在磁盘，Nginx 继续使用已加载的配置。请核对 $nginx_site 和其他站点。撤回待发布改动后执行 sudo colab-fleet --reload-certificate；若要发布这些改动，请审阅并运行 sudo nginx -t && sudo systemctl reload nginx，再执行 sudo colab-fleet --bind-domain $domain 更新记录。"
  fi
  for attempt in {1..15}; do
    if nginx_certificate_loaded "$domain"; then say "已核对 $domain 的在线证书与磁盘证书一致。"; return; fi
    sleep .2
  done
  die 'Nginx 已接受重载，在线证书仍未通过核对。请检查 sudo journalctl -u nginx，再执行 sudo colab-fleet --reload-certificate。'
}

nginx_transaction() {
  local operation=$1 old_domain layout nginx_v6_http nginx_v6_https webroot lineage challenge certfile key attempt
  local -a settings
  old_domain=$(saved domain)
  layout=$(nginx_layout "$operation") || die "请在既有反代中将域名转发到 http://127.0.0.1:$port，面板仍可通过 SSH 转发访问"
  mapfile -t settings <<<"$layout"
  nginx_site=${settings[0]}; nginx_v6_http=${settings[1]}; nginx_v6_https=${settings[2]}; nginx_expected_layout=${settings[3]}
  nginx_challenge=${nginx_site%/*}/zzzz-colab-fleet-challenge.conf
  if [[ -e $nginx_challenge || -L $nginx_challenge ]]; then die "发现同名文件 $nginx_challenge，请先检查来源再重试"; fi
  if [[ -n $old_domain ]]; then
    [[ $(saved nginx-site) == "$nginx_site" && -f $nginx_site && ! -L $nginx_site ]] &&
      [[ $(sha256sum "$nginx_site" | cut -d' ' -f1) == "$(saved nginx-sha)" ]] || die "托管站点 $nginx_site 与保存记录不同，请先核对并保留手工改动"
    cp -p "$nginx_site" "$tmp/nginx.before"
  elif [[ -e $nginx_site || -L $nginx_site ]]; then die "已有其他站点使用 $nginx_site，请手工配置此域名"; fi

  if [[ $operation == add ]]; then
    "$menu_cmd" --help | grep -F -- '--reload-certificate' >/dev/null ||
      die '本机维护脚本尚未支持安全续签，请先使用新版安装脚本执行 --upgrade，再绑定域名。'
    command -v certbot >/dev/null || apt_install certbot || die '未能安装 Certbot，请检查 apt 源后运行 sudo apt-get install certbot，再重试绑定'
    lineage=$(nginx_lineage "$domain")
    webroot=/var/www/$lineage
    certfile=/etc/letsencrypt/renewal/$lineage.conf
    if [[ ! -d $webroot ]]; then
      [[ ! -e $webroot && ! -L $webroot && ! -e $certfile && ! -e $certfile.paused && ! -e /etc/letsencrypt/live/$lineage ]] ||
        die "证书或验证目录已存在，请先核对 $lineage 的归属"
      install -d -m 0755 "$webroot"
      printf '%s\n' "$domain" > "$webroot/.colab-fleet-owner"
    fi
    [[ ! -L $webroot && $(cat "$webroot/.colab-fleet-owner" 2>/dev/null) == "$domain" ]] || die "验证目录 $webroot 已由其他站点管理"
    install -d -m 0755 "$webroot/.well-known" "$webroot/.well-known/acme-challenge"
  fi
  mkdir "$tmp/nginx-records"
  for key in domain nginx-site nginx-sha nginx-layout-sha; do
    if [[ -f $conf/$key ]]; then cp -p -- "$conf/$key" "$tmp/nginx-records/$key"; fi
  done
  rollback_nginx=1
  if [[ $operation == remove ]]; then
    rm -- "$nginx_site"
    nginx_reload || die '移除 Nginx 站点时重载失败，正在恢复原配置'
  else
    if [[ $domain != "$old_domain" ]]; then
      nginx_http_site verify > "$tmp/challenge.conf"
      install -m 0644 "$tmp/challenge.conf" "$nginx_challenge"
      nginx_reload || die '验证站点未通过 Nginx 检查或重载，请检查 sudo nginx -t 与 sudo journalctl -u nginx'
    fi
    # 仅向确实转发到本验证目录的虚拟主机申请证书，避免错误站点消耗 CA 配额。
    challenge=$(mktemp "$webroot/.well-known/acme-challenge/fleet-XXXXXXXX")
    printf '%s' "${challenge##*/}" > "$challenge"; chmod 0644 "$challenge"
    local receipt
    for attempt in {1..20}; do
      receipt=$(curl -q --noproxy '*' -fsS --max-time 2 -H "Host: $domain" "http://127.0.0.1/.well-known/acme-challenge/${challenge##*/}" 2>/dev/null) || receipt=''
      if [[ -n "${challenge##*/}" && "$receipt" == "${challenge##*/}" ]]; then break; fi
      sleep .2
    done
    rm -f -- "$challenge"
    [[ -n "${challenge##*/}" && "$receipt" == "${challenge##*/}" ]] || die 'Nginx 未提供本站的 HTTP 验证文件。请检查 80 的监听、server_name 和 include 后重试'
    if [[ $domain != "$old_domain" ]]; then nginx_new_renewal=$certfile; fi
    if [[ -f $certfile.paused && ! -e $certfile ]]; then mv -- "$certfile.paused" "$certfile"; fi
    nginx_migrate_renew_hook "$domain"
    COLAB_FLEET_NGINX_TRANSACTION=1 certbot certonly --non-interactive --agree-tos --register-unsafely-without-email --webroot --webroot-path "$webroot" \
      --cert-name "$lineage" -d "$domain" --keep-until-expiring --no-directory-hooks \
      --deploy-hook "$nginx_cert_hook" >"$tmp/certbot.log" 2>&1 ||
      die "签发失败。请核对 $domain 的 A/AAAA、安全组 TCP 80 和 /var/log/letsencrypt/letsencrypt.log，然后运行 sudo colab-fleet --bind-domain $domain"
    {
      printf '# %s\nmap $http_upgrade $colab_fleet_connection { default upgrade; "" ""; }\n' "$marker"
      nginx_http_site redirect; nginx_tls_site
    } > "$tmp/nginx.next"
    rm -f -- "$nginx_challenge"
    local nginx_stage=''
    nginx_stage=$(mktemp "$(dirname "$nginx_site")/.nginx.next-XXXXXXXX") || die '无法在 Nginx 目录创建站点暂存文件'
    if ! install -m 0644 "$tmp/nginx.next" "$nginx_stage" || ! mv -fT -- "$nginx_stage" "$nginx_site"; then
      rm -f -- "$nginx_stage" 2>/dev/null || true
      die '原子写入 Nginx 站点配置失败'
    fi
    nginx_reload || die 'HTTPS 站点重载失败。请核对 sudo nginx -t 与 sudo journalctl -u nginx 后重试'
    curl -q --noproxy '*' -fsS --retry 4 --retry-all-errors --max-time 4 --resolve "$domain:443:127.0.0.1" "https://$domain/api/ready" -o "$tmp/public.json" 2>/dev/null &&
      python3 -I -c 'import json,sys; sys.exit(json.load(open(sys.argv[1])).get("ready") is not True)' "$tmp/public.json" ||
      die 'HTTPS 证书或面板就绪检查失败。请核对证书链、面板监听端口及 sudo journalctl -u nginx，正在恢复原站点'
    save nginx-site "$nginx_site"; save nginx-sha "$(sha256sum "$nginx_site" | cut -d' ' -f1)"
    save nginx-layout-sha "$nginx_expected_layout"; save domain "$domain"
  fi
  if [[ $operation == remove ]]; then save domain ''; rm -f "$conf/nginx-site" "$conf/nginx-sha" "$conf/nginx-layout-sha"; fi
  rollback_nginx=0
  if [[ -n $old_domain && ( $operation == remove || $domain != "$old_domain" ) ]]; then
    certfile=/etc/letsencrypt/renewal/$(nginx_lineage "$old_domain").conf
    if [[ -f $certfile && ! -e $certfile.paused ]]; then mv -- "$certfile" "$certfile.paused"; fi
  fi
  if [[ $operation == add ]]; then
    say "Nginx 已平滑加载本站，HTTPS 证书和面板就绪验证通过：https://$domain"
    systemctl is-active --quiet certbot.timer || say '请确认已有 certbot renew 定时任务，或运行 sudo systemctl enable --now certbot.timer 开启续期。'
  fi
}

proxy_transaction() {
  local existing
  existing=$(saved domain)
  if [[ -f $conf/nginx-site ]] || { [[ -z $existing ]] && ss -Hlntp '( sport = :80 or sport = :443 )' | grep -F '"nginx"' >/dev/null; }; then
    nginx_transaction "$1"
  else
    caddy_transaction "$1"
  fi
}

caddy_transaction() {
  # 只接管由该安装器创建的单独文件。共享 Caddyfile 仅增删一行明确的 import。
  local operation=$1 old_domain current_pid
  old_domain=$(saved domain)
  if ! command -v caddy >/dev/null; then
    if occupied 80 || occupied 443; then die '80/443 已被其他服务占用。请在现有反代配置域名并转发至本机服务端口。'; fi
    apt_install caddy
  fi
  [[ -f $caddyfile && ! -L $caddyfile ]] || die "只支持常规的 $caddyfile，可为自定义反代手工添加站点"
  previously_active=0
  previously_enabled=0
  had_site=0
  if systemctl is-enabled --quiet caddy 2>/dev/null; then
    previously_enabled=1
  fi
  if systemctl is-active --quiet caddy; then
    previously_active=1
    current_pid=$(systemctl show caddy --property=MainPID --value)
    python3 -I - "$current_pid" "$caddyfile" <<'PY'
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
    curl -q --noproxy '*' -fsS --max-time 3 http://127.0.0.1:2019/config/ -o "$tmp/running.json" ||
      die '不能核对 Caddy 当前配置，请在现有反代手工添加站点'
    python3 -I - "$tmp/base.json" "$tmp/running.json" <<'PY'
import json,sys
if json.load(open(sys.argv[1])) != json.load(open(sys.argv[2])):
    sys.exit("Caddy 运行配置与磁盘不一致，已停止自动修改。")
PY
  fi
  if [[ $operation == add && $domain != "$old_domain" ]]; then
    python3 -I - "$tmp/base.json" "$domain" <<'PY'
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
  local caddy_dir site_dir
  caddy_dir=$(dirname "$caddyfile")
  site_dir=$(dirname "$site")
  caddy_stage=$(mktemp "$caddy_dir/.Caddyfile.fleet-XXXXXXXX")
  cp -p -- "$caddyfile" "$caddy_stage"
  if [[ $operation == remove ]]; then
    awk -v line="$include" '$0!=line' "$caddyfile" > "$caddy_stage"
    if ! caddy validate --config "$caddy_stage" --adapter caddyfile > "$tmp/validation.log" 2>&1; then
      rm -f -- "$caddy_stage"; caddy_stage=''
      die '移除站点后未通过 Caddy 配置验证'
    fi
    rollback_proxy=1
    mv -fT -- "$caddy_stage" "$caddyfile"; caddy_stage=''
    rm -f -- "$site"
  else
    site_stage=$(mktemp "$site_dir/.colab-nexus-v2.caddy.fleet-XXXXXXXX")
    printf '# %s\n%s {\n\theader {\n\t\t-Server\n\t\t-Via\n\t\t?Strict-Transport-Security "max-age=31536000; includeSubDomains"\n\t}\n\treverse_proxy 127.0.0.1:%s {\n\t\theader_up -X-Real-IP\n\t\tflush_interval -1\n\t}\n}\n' "$marker" "$domain" "$port" > "$site_stage"
    chmod 0644 "$site_stage"
    if ! grep -Fxq "$include" "$caddy_stage"; then printf '\n%s\n' "$include" >> "$caddy_stage"; fi
    # 在不触碰线上 Caddyfile 和站点文件的前提下，用指向临时站点副本的验证配置先跑 caddy validate。
    caddy_validate_tmp=$(mktemp "$caddy_dir/.Caddyfile.validate-XXXXXXXX")
    awk -v old="$include" -v rep="import $site_stage" '$0==old { print rep; next } { print }' "$caddy_stage" > "$caddy_validate_tmp"
    if ! caddy validate --config "$caddy_validate_tmp" --adapter caddyfile > "$tmp/validation.log" 2>&1; then
      rm -f -- "$caddy_validate_tmp" "$caddy_stage" "$site_stage"
      caddy_validate_tmp=''; caddy_stage=''; site_stage=''
      die '新站点未通过 Caddy 配置验证'
    fi
    rm -f -- "$caddy_validate_tmp"; caddy_validate_tmp=''
    rollback_proxy=1
    mv -fT -- "$site_stage" "$site"; site_stage=''
    mv -fT -- "$caddy_stage" "$caddyfile"; caddy_stage=''
  fi
  if ((previously_active)); then
    systemctl reload caddy
  elif [[ $operation == add ]]; then
    systemctl enable --now caddy
  fi
  if [[ $operation == add ]]; then save domain "$domain"; else save domain ''; fi
  rollback_proxy=0
}

bind_domain() {
  require_managed; base_tools
  health '' || die '本地应用尚未就绪，暂时不能绑定域名'
  ensure_admin || { access_hint; die '公网入口尚未启用'; }
  proxy_transaction add
  if [[ -f $conf/nginx-site ]]; then https_verified=1; return; fi
  if curl -q --noproxy '*' -fsS --resolve "$domain:443:127.0.0.1" --retry 3 --retry-all-errors --max-time 5 \
      "https://$domain/api/ready" -o "$tmp/public.json" 2>/dev/null &&
      python3 -I -c 'import json,sys; sys.exit(json.load(open(sys.argv[1])).get("ready") is not True)' "$tmp/public.json"; then
    https_verified=1
    say "HTTPS 证书和反代已通过本机 TLS 校验：https://$domain"
  else
    say "Caddy 仍在尝试签发，尚未验证 HTTPS。请核对 $domain 的 A/AAAA、云安全组入站 TCP 80/443 及 sudo journalctl -u caddy，然后运行 sudo colab-fleet --bind-domain $domain 复核。"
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
TimeoutStopSec=15
LimitNOFILE=65536
MemoryHigh=1536M
MemoryMax=2048M
ProtectSystem=full
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true
UMask=0077
NoNewPrivileges=true
PrivateTmp=true
[Install]
WantedBy=multi-user.target
UNIT
  install -m 0644 "$tmp/unit" "$unit.new"
  mv -fT -- "$unit.new" "$unit"
  systemctl daemon-reload
}
fresh_install() {
  [[ ! -e $purge_state && ! -L $purge_state ]] || die '上次彻底卸载未完成，请在菜单选 7 核对并完成清理。'
  if managed; then
    [[ $mode == "$(saved mode)" && $repo == "$(saved repo)" ]] || die '已安装。升级请使用 --upgrade，运行模式可在面板修改'
    if [[ -n $tag && $tag != "$(saved tag)" ]]; then die '更换版本请使用 --upgrade --tag'; fi
    port=$(saved port)
    health "$(saved tag)" || service_not_ready
    say "已安装且运行正常，沿用原端口 $port。"; return
  fi
  local target
  for target in "$unit" "$conf" "$menu_cmd"; do [[ ! -e $target && ! -L $target ]] || die "检测到原有 $target，请沿用其维护方式"; done
  if [[ -e $app || -L $app ]]; then
    if ((!retained)) || ! purge_retained_app check; then
      die "检测到原有 $app，请沿用其维护方式"
    fi
  fi
  [[ "$(systemctl show -p LoadState --value "$service")" == not-found ]] || die '检测到同名 systemd 服务，拒绝接管'
  if [[ -e $data || -L $data ]] || id "$user" >/dev/null 2>&1; then
    [[ $retained == 1 && ! -L $data ]] &&
      [[ $(stat -c %U "$data") == "$user" && $(id -gn "$user") == "$user" ]] || die '已有同名数据目录或系统用户，拒绝接管'
  fi
  base_tools; select_port; fetch_binary
  local fresh_created_user=0
  if ((!retained)); then
    useradd --system --user-group --home-dir "$data" --no-create-home --shell /usr/sbin/nologin "$user"
    fresh_created_user=1
  fi
  if ! install -d -m 0700 -o "$user" -g "$user" "$data" ||
     ! install -d -m 0755 "$app" || ! install -d -m 0700 "$conf" ||
     ! printf '%s\n' "$marker" > "$retained_marker" ||
     ! install -m 0755 "$tmp/binary" "$app/colab-nexus" ||
     ! install -m 0755 "$tmp/install.sh" "$app/install.sh" ||
     ! install -d -m 0755 /usr/local/bin || ! ln -s "$app/install.sh" "$menu_cmd" ||
     ! save mode "$mode" || ! save repo "$repo" || ! save tag "$tag" || ! save managed "$marker"; then
    # 在 managed 落盘前失败时自动撤回本次半装残留，防止后续 --install/--remove/--purge 全部拒绝。
    if [[ -L $menu_cmd && $(readlink "$menu_cmd" 2>/dev/null || true) == "$app/install.sh" ]]; then rm -f -- "$menu_cmd" || true; fi
    rm -f -- "$app/colab-nexus" "$app/install.sh" || true
    rmdir -- "$app" 2>/dev/null || true
    rm -rf --one-file-system -- "$conf" 2>/dev/null || true
    if ((!retained)); then
      rm -f -- "$retained_marker" || true
      rmdir -- "$data" 2>/dev/null || true
    fi
    if ((fresh_created_user)); then userdel "$user" 2>/dev/null || true; fi
    die '首次安装写入程序或配置失败，已自动撤回半装残留。请检查磁盘空间与文件系统权限后重试。'
  fi
  local attempt previous
  for attempt in 1 2 3; do
    save port "$port"; write_unit
    if systemctl enable --now "$service" && wait_health "$tag" first; then
      say "星穹算力台 $tag 已安装。下次可运行 sudo colab-fleet 打开菜单。"
      if ((!interactive)); then access_hint; fi
      return
    fi
    systemctl stop "$service" || die "无法停止本次启动的服务，请检查 systemctl status $service 后重试。"
    if ((attempt == 3)); then break; fi
    previous=$port; select_port
    [[ $port != "$previous" ]] || break
    systemctl reset-failed "$service"
  done
  systemctl disable "$service"
  die "首次启动失败。请用 journalctl -u $service -n 50 查日志、ss -lnt 检查端口。处理后执行 sudo systemctl enable --now $service，或用 --remove 后重装以重新选端口，原数据会保留。"
}

guard_managed_database() {
  # 自动维护仅支持官方默认 SQLite。禁止误用残留默认库检查、备份或回滚。
  # 只比对必要键，不输出环境变量值或连接串。无法确定生效配置时按失败关闭。
  python3 -I - "$app" "$data" "$service" <<'PY'
import os, pathlib, re, shlex, subprocess, sys

app, data, service = sys.argv[1:]
expected = {
    "COLAB_NEXUS_DATA_DIR": data,
    "COLAB_NEXUS_DB_PATH": str(pathlib.Path(data) / "nexus_v2.db"),
    "COLAB_NEXUS_DATABASE_URL": "",
}

def reject():
    sys.exit("安装器：无法确认服务使用官方默认 SQLite 数据库（可能存在自定义数据库、环境文件或启动方式）。本次未切换程序；请按实际配置备份并手工升级。")

def prop(name):
    return subprocess.check_output(
        ["systemctl", "show", "-p", name, "--value", service],
        stderr=subprocess.DEVNULL, text=True, timeout=10,
    ).strip()

def inspect(values, *, required_data=False):
    for key, expected_value in expected.items():
        if key in values and values[key] != expected_value:
            reject()
    if required_data and values.get("COLAB_NEXUS_DATA_DIR") != data:
        reject()

def env_pairs(items):
    result = {}
    for part in items:
        if "=" in part:
            key, value = part.split("=", 1)
            if key in expected:
                if key in result and result[key] != value:
                    reject()
                result[key] = value
    return result

def dotenv_pairs(path):
    if not path.exists() and not path.is_symlink():
        return {}
    if path.is_symlink() or not path.is_file() or path.stat().st_size > 1024 * 1024:
        reject()
    result = {}
    with path.open(encoding="utf-8-sig") as stream:
        for raw in stream:
            line = raw.strip()
            if line.startswith("export ") or line.startswith("export\t"):
                line = line[len("export"):].strip()
            key, sep, value = line.partition("=")
            key = key.strip()
            if not sep or key not in expected:
                continue
            # 只接受可判定的默认值；不执行 shell 或展开变量。
            value = value.strip()
            if value.startswith(('"', "'")):
                m = re.fullmatch(r"""(['"])(.*?)\1\s*(?:#.*)?""", value)
                if not m:
                    reject()
                value = m.group(2)
            elif value.startswith("#"):
                value = ""
            else:
                value = re.split(r"\s+#", value, maxsplit=1)[0].strip()
            if key in result and result[key] != value:
                reject()
            result[key] = value
    return result

def parse_env_files(raw):
    files = []
    for line in raw.splitlines():
        entry = line.strip()
        if not entry:
            continue
        m = re.fullmatch(r"(.+?)\s*\(ignore_errors=(yes|no)\)", entry)
        if m:
            path_str, ignore = m.group(1).strip(), m.group(2) == "yes"
        else:
            path_str, ignore = entry, False
        if not path_str or not pathlib.Path(path_str).is_absolute() or any(ch in path_str for ch in ("*", "?", "[")):
            reject()
        files.append((pathlib.Path(path_str), ignore))
    return files

try:
    if prop("WorkingDirectory") != app or prop("PassEnvironment"):
        reject()
    for ef_path, ef_ignore in parse_env_files(prop("EnvironmentFiles")):
        if ef_path.is_symlink():
            reject()
        if not ef_path.exists():
            if ef_ignore:
                continue
            reject()
        inspect(dotenv_pairs(ef_path))
    unset = shlex.split(prop("UnsetEnvironment"))
    if any(v.split("=", 1)[0] in expected for v in unset):
        reject()
    start = prop("ExecStart")
    if start.count("path=") != 1 or not re.search(
        r"(?:^|[ {;])path=" + re.escape(app + "/colab-nexus") + r"\s*;", start
    ) or not re.search(r"argv\[\]=" + re.escape(app + "/colab-nexus serve") + r"\s*;", start):
        reject()
    inspect(env_pairs(shlex.split(prop("Environment"))), required_data=True)
    # .env 可能在服务进程内载入，不一定反映在 /proc 初始环境中。
    inspect(dotenv_pairs(pathlib.Path(app) / ".env"))
    pid = prop("MainPID")
    if not re.fullmatch(r"0|[1-9][0-9]*", pid):
        reject()
    if pid != "0":
        proc = pathlib.Path("/proc") / pid
        if os.readlink(proc / "cwd") != app or os.readlink(proc / "exe") != app + "/colab-nexus":
            reject()
        with (proc / "environ").open("rb") as stream:
            raw = stream.read(1024 * 1024 + 1)
        if len(raw) > 1024 * 1024:
            reject()
        inspect(env_pairs(os.fsdecode(raw).split("\0")), required_data=True)
except (OSError, ValueError, subprocess.SubprocessError):
    reject()
PY
}

check_database() {
  local fallback_mode=''
  if declare -F saved >/dev/null 2>&1 && [[ -n ${conf:-} ]]; then
    fallback_mode=$(saved mode 2>/dev/null || true)
  fi
  if [[ -z $fallback_mode ]]; then
    fallback_mode=${mode:-}
  fi
  python3 -I - "$data/nexus_v2.db" "${1:-}" "${pause_races:-}" "${user:-}" "${pause_lease:-}" "$fallback_mode" "${check_all_modes:-0}" <<'PY'
from contextlib import closing
import json, os, pathlib, shutil, sqlite3, stat, sys, tempfile, time

def check_db_and_sidecars(path, *, allow_missing_main=False, label="数据库路径"):
    parent = path.parent
    if parent.is_symlink() or not parent.is_dir() or parent.resolve() != parent.absolute():
        sys.exit(f"{label}父目录异常或为符号链接，本次操作已停止。")
    try:
        dir_fd = os.open(parent, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    except OSError:
        sys.exit(f"{label}父目录异常或为符号链接，本次操作已停止。")
    try:
        dir_stat = os.fstat(dir_fd)
        parent_lstat = os.lstat(parent)
        if (dir_stat.st_dev, dir_stat.st_ino) != (parent_lstat.st_dev, parent_lstat.st_ino):
            sys.exit(f"{label}父目录在检查期间发生变化，本次操作已停止。")
        main_info = None
        try:
            main_info = os.lstat(path.name, dir_fd=dir_fd)
        except FileNotFoundError:
            if not allow_missing_main:
                sys.exit(f"{label}异常或为符号链接，本次操作已停止。")
        except OSError:
            sys.exit(f"{label}异常或为符号链接，本次操作已停止。")
        if main_info is not None:
            if stat.S_ISLNK(main_info.st_mode) or not stat.S_ISREG(main_info.st_mode) or main_info.st_nlink != 1:
                sys.exit(f"{label}异常或为符号链接，本次操作已停止。")
        for suffix in ("-wal", "-shm", "-journal"):
            try:
                side_info = os.lstat(path.name + suffix, dir_fd=dir_fd)
            except FileNotFoundError:
                continue
            except OSError:
                sys.exit(f"{label}伴生文件异常或为符号链接，本次操作已停止。")
            if stat.S_ISLNK(side_info.st_mode) or not stat.S_ISREG(side_info.st_mode) or side_info.st_nlink != 1:
                sys.exit(f"{label}伴生文件异常或为符号链接，本次操作已停止。")
        return dir_fd, main_info
    except BaseException:
        os.close(dir_fd)
        raise

src = pathlib.Path(sys.argv[1])
dst_raw = sys.argv[2]
phase = sys.argv[3]
svc_user = sys.argv[4]
lease_arg = int(sys.argv[5]) if len(sys.argv) > 5 and sys.argv[5].isdigit() else 0
fallback_mode_arg = sys.argv[6] if len(sys.argv) > 6 else ""
check_all_modes = (sys.argv[7] == "1") if len(sys.argv) > 7 else False

def parse_runtime_mode_json(raw):
    if raw is None:
        return None
    trimmed = str(raw).strip()
    if not trimmed:
        return None
    for candidate in (trimmed,):
        try:
            decoded = json.loads(candidate)
            if isinstance(decoded, str):
                norm = decoded.strip().lower()
                if norm in ("live", "simulation"):
                    return norm
            elif isinstance(decoded, dict) and isinstance(decoded.get("mode"), str):
                norm = decoded["mode"].strip().lower()
                if norm in ("live", "simulation"):
                    return norm
        except ValueError:
            pass
    norm = trimmed.lower()
    return norm if norm in ("live", "simulation") else None

def resolve_runtime_mode(conn, fallback):
    if conn.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='system_settings'").fetchone():
        row = conn.execute(
            "SELECT (SELECT value_json FROM system_settings WHERE key='runtime_mode'),"
            " (SELECT value_json FROM system_settings WHERE key='mode')"
        ).fetchone()
        if row:
            for item in row:
                parsed = parse_runtime_mode_json(item)
                if parsed:
                    return parsed
    return "simulation" if str(fallback or "").strip().lower() == "simulation" else "live"

def inspect_review_json(raw):
    if raw is None:
        return False, False, False
    text = str(raw).strip()
    if not text:
        return False, False, False
    try:
        data = json.loads(text)
    except ValueError:
        return False, False, True
    if not isinstance(data, dict):
        return False, False, True
    owned = data.get("Owned")
    has_owned = owned is not None and (isinstance(owned, dict) or bool(owned))

    def record_has_open(rec):
        if rec is None:
            return False, False
        if not isinstance(rec, dict):
            return False, True
        manual = rec.get("ManualEndpoint")
        if manual is not None:
            if not isinstance(manual, str):
                return False, True
            if manual.strip():
                return True, False
        claims = rec.get("Claims")
        if claims is not None:
            if not isinstance(claims, list):
                return False, True
            for cl in claims:
                if not isinstance(cl, dict):
                    return False, True
                if cl.get("Resolved") is not True:
                    return True, False
        return False, False

    has_open, malformed = record_has_open(data)
    if malformed:
        return has_owned, has_open, True
    accounts = data.get("Accounts")
    if accounts is not None:
        if not isinstance(accounts, dict):
            return has_owned, has_open, True
        for rec in accounts.values():
            rec_open, rec_bad = record_has_open(rec)
            if rec_bad:
                return has_owned, has_open, True
            if rec_open:
                has_open = True
    return has_owned, has_open, False

def fsync_dir(path):
    dir_fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(dir_fd)
    finally:
        os.close(dir_fd)

def _review_blocks_eligible(raw):
    has_owned, _, malformed = inspect_review_json(raw)
    return 1 if (has_owned or malformed) else 0

def register_sql_helpers(conn):
    conn.create_function("nexus_review_has_owned", 1, _review_blocks_eligible)

def run_db_operations(backup_target):
    src_uri = src.absolute().as_uri()
    active = "status IN ('pending','queued','running')"
    eligible_base = active + " AND max_attempts=0 AND zero_cu_t4=0 AND finished_at IS NULL"
    paused = "status='queued' AND owner_id='' AND suspend_requested>?"

    def eligible_sql(fields):
        # 存在 review_json 列时，通过与 inspect_review_json 同源的 SQLite UDF 精确排除待补登记胜卡与畸形存档（兼容含空格 JSON）。
        if "review_json" in fields:
            return eligible_base + " AND nexus_review_has_owned(review_json)=0"
        return eligible_base

    def check_blockers(conn, fields, modern):
        busy = conn.execute("SELECT 1 FROM training_jobs WHERE status IN ('preparing','training','saving') LIMIT 1").fetchone()
        elig = eligible_sql(fields)
        guard = active if not modern or phase not in ("preflight", "request", "verify", "renew", "stopped") else active + " AND NOT (" + elig + ")"
        if not busy:
            busy = conn.execute("SELECT 1 FROM racer_tasks WHERE " + guard + " LIMIT 1").fetchone()
        if not busy and {"owner_heartbeat_at", "finished_at"} <= fields:
            # 同步拦截取消后退卡收尾与首胜入池后延迟补查收尾中的任务，防止在终态落盘前切换程序。
            busy = conn.execute(
                "SELECT 1 FROM racer_tasks WHERE status IN ('cancelled','succeeded') AND finished_at IS NULL AND COALESCE(owner_heartbeat_at,'')<>'' LIMIT 1"
            ).fetchone()
        if not busy and {"review_json", "finished_at"} <= fields:
            # 与应用层升级门禁对齐：精确解析 review_json，跨全模式拦截待补登记胜卡与畸形存档，
            # 并拦截当前运行模式下（降级路径或未交权时跨全模式）含未闭合 Claims 或非空 ManualEndpoint 的留置任务。
            has_mode_col = "mode" in fields
            has_owner_col = "owner_id" in fields
            mode_expr = "COALESCE(mode,'')" if has_mode_col else "''"
            owner_expr = "COALESCE(owner_id,'')" if has_owner_col else "''"
            active_mode = resolve_runtime_mode(conn, fallback_mode_arg)
            rows = conn.execute(
                f"SELECT COALESCE(status,''), review_json, {mode_expr}, {owner_expr} FROM racer_tasks WHERE finished_at IS NULL"
            ).fetchall()
            for row_status, review_raw, row_mode_raw, row_owner in rows:
                has_owned, has_open, malformed = inspect_review_json(review_raw)
                if has_owned or malformed:
                    busy = (1,)
                    break
                if has_open and row_status in ("cancelled", "succeeded"):
                    if check_all_modes or (has_owner_col and str(row_owner).strip() != "") or not has_mode_col:
                        busy = (1,)
                        break
                    row_mode = str(row_mode_raw).strip().lower() or "live"
                    if row_mode == active_mode:
                        busy = (1,)
                        break
        if busy:
            sys.exit("存在进行中的抢卡或训练任务，本次操作已停止。")
        if conn.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='recipe_deployments'").fetchone() and conn.execute(
            "SELECT 1 FROM recipe_deployments WHERE status IN ('deploying','starting','loading','downloading','pending','queued','stopping','reloading','reconfiguring') LIMIT 1"
        ).fetchone():
            sys.exit("存在进行中的模型部署或停止任务，本次操作已停止。")

    def release_lease(target_lease):
        if target_lease <= 0:
            return False
        try:
            with closing(sqlite3.connect(src_uri + "?mode=rw", uri=True, timeout=5, isolation_level=None)) as writer:
                writer.execute("BEGIN IMMEDIATE")
                try:
                    writer.execute(
                        "UPDATE racer_tasks SET suspend_requested=CASE WHEN status='queued' AND owner_id='' THEN -1 ELSE 0 END WHERE suspend_requested=?",
                        (target_lease,),
                    )
                    writer.execute("COMMIT")
                except BaseException:
                    if writer.in_transaction:
                        writer.execute("ROLLBACK")
                    raise
            return True
        except BaseException as exc:
            print(f"释放抢卡挂起租约失败（{type(exc).__name__}）。", file=sys.stderr, flush=True)
            return False

    def write_backup(conn, target):
        tmp_fd, tmp_name = tempfile.mkstemp(prefix=".backup-", dir=target.parent)
        os.close(tmp_fd)
        tmp_target = pathlib.Path(tmp_name)
        try:
            with closing(sqlite3.connect(str(tmp_target))) as dest:
                conn.backup(dest)
                if dest.execute("PRAGMA integrity_check").fetchall() != [("ok",)]:
                    sys.exit("SQLite 备份未通过完整性校验。")
            os.chmod(tmp_target, 0o600)
            sync_fd = os.open(tmp_target, os.O_RDONLY | os.O_NOFOLLOW)
            try:
                os.fsync(sync_fd)
            finally:
                os.close(sync_fd)
            os.replace(tmp_target, target)
            fsync_dir(target.parent)
        except BaseException:
            tmp_target.unlink(missing_ok=True)
            raise

    with closing(sqlite3.connect(src_uri + "?mode=ro", uri=True, timeout=5)) as db:
        register_sql_helpers(db)
        fields = {row[1] for row in db.execute("PRAGMA table_info(racer_tasks)")}
        modern = {"owner_id", "owner_heartbeat_at", "finished_at", "suspend_requested", "zero_cu_t4", "max_attempts"} <= fields
        eligible = eligible_sql(fields)
        if phase == "release":
            need_release = modern and lease_arg > 0
            need_write = False
        else:
            need_release = False
            if phase != "approved":
                check_blockers(db, fields, modern)
            need_write = modern and phase in ("request", "approved", "renew", "stopped") and bool(
                db.execute("SELECT 1 FROM racer_tasks WHERE " + eligible + " LIMIT 1").fetchone()
            )
            if not modern or phase not in ("request", "verify", "approved", "renew", "stopped"):
                if backup_target is not None:
                    write_backup(db, backup_target)
                return

    if phase == "release":
        if need_release and not release_lease(lease_arg):
            sys.exit("安装器：未能提前解除挂起，任务将在租约到期后恢复。")
        return

    lease_until = 0
    if need_write and phase in ("renew", "stopped") and lease_arg <= 0:
        sys.exit("安装器：缺少抢卡挂起租约，未切换程序。")
    if phase == "renew" and lease_arg <= int(time.time()):
        sys.exit("安装器：抢卡挂起续期租约无效，未切换程序。")
    if need_write:
        if phase == "request":
            print("正在挂起不限轮数抢卡，等待在途申请与退卡完成。", flush=True)
            lease_until = lease_arg if lease_arg > 0 else int(time.time()) + 300
        try:
            with closing(sqlite3.connect(src_uri + "?mode=rw", uri=True, timeout=5, isolation_level=None)) as writer:
                register_sql_helpers(writer)
                writer.execute("BEGIN IMMEDIATE")
                try:
                    if phase == "approved":
                        writer.execute("UPDATE racer_tasks SET suspend_requested=-1 WHERE " + eligible + " AND " + paused, (0,))
                    elif phase == "renew":
                        # 对齐桌面端续租条件：在 BEGIN IMMEDIATE 写锁内仅续期已交权的正租约（含刚跨过当前秒的租约），
                        # 提交前在同一写事务内复检挂起态与阻塞项，不通过则原子回滚避免弄脏原租约。
                        writer.execute(
                            "UPDATE racer_tasks SET suspend_requested=? WHERE " + eligible + " AND status='queued' AND owner_id='' AND suspend_requested>0",
                            (lease_arg,),
                        )
                        if writer.execute("SELECT 1 FROM racer_tasks WHERE " + eligible + " AND NOT (" + paused + ") LIMIT 1", (int(time.time()),)).fetchone():
                            sys.exit("安装器：抢卡尚未完成收尾，未切换程序。")
                        check_blockers(writer, fields, modern)
                        lease_until = lease_arg
                    elif phase == "stopped":
                        # 旧服务已停妥：在同一写事务内原子完成改挂当前租约、未交权复核与阻塞复核，
                        # 任一不通过即原子回滚，绝不把 -1 泄漏成悬空正租约。
                        writer.execute("UPDATE racer_tasks SET suspend_requested=? WHERE " + eligible + " AND status='queued' AND owner_id='' AND suspend_requested<>0", (lease_arg,))
                        if writer.execute("SELECT 1 FROM racer_tasks WHERE " + eligible + " AND NOT (status='queued' AND owner_id='') LIMIT 1").fetchone():
                            sys.exit("安装器：抢卡尚未完成收尾，未切换程序，挂起任务将在租约到期后自动恢复。")
                        check_blockers(writer, fields, modern)
                        lease_until = lease_arg
                    else:
                        writer.execute("UPDATE racer_tasks SET suspend_requested=? WHERE " + eligible, (lease_until,))
                    writer.execute("COMMIT")
                except BaseException:
                    if writer.in_transaction:
                        writer.execute("ROLLBACK")
                    raise
        except (sqlite3.Error, OSError):
            if phase == "approved":
                sys.exit("安装器：未能提前解除挂起，任务将在租约到期后恢复。")
            sys.exit("安装器：无法通知抢卡任务挂起，未切换程序。")

    if phase == "approved" or (phase == "renew" and need_write and backup_target is None):
        return

    until = time.monotonic() + (240 if phase == "request" else 0)
    timed_out = False
    blocked_exc = None
    with closing(sqlite3.connect(src_uri + "?mode=ro", uri=True, timeout=5)) as db:
        register_sql_helpers(db)
        # 停服后只要求任务已交权；运行期仍按租约判断，避免旧服务在租约到期后抢跑。
        handed, args = ("status='queued' AND owner_id=''", ()) if phase == "stopped" else (paused, (int(time.time()),))
        while db.execute("SELECT 1 FROM racer_tasks WHERE " + eligible + " AND NOT (" + handed + ") LIMIT 1", args).fetchone():
            if time.monotonic() >= until:
                timed_out = True
                break
            time.sleep(.25)
        if not timed_out:
            try:
                check_blockers(db, fields, modern)
            except SystemExit as exc:
                blocked_exc = exc
            else:
                if backup_target is not None:
                    write_backup(db, backup_target)
    if timed_out:
        if lease_until and release_lease(lease_until):
            sys.exit("安装器：抢卡尚未完成收尾，未切换程序，已解除本次挂起请求。")
        sys.exit("安装器：抢卡尚未完成收尾，未切换程序，挂起任务将在租约到期后自动恢复。")
    if blocked_exc is not None:
        if lease_until:
            release_lease(lease_until)
        raise blocked_exc

src_fd, main_info = check_db_and_sidecars(src, allow_missing_main=False, label="数据库路径")
dst_fd = None
stage_dir = None
try:
    dst = None
    if dst_raw:
        dst = pathlib.Path(dst_raw)
        dst_fd, _ = check_db_and_sidecars(dst, allow_missing_main=True, label="数据库备份路径")
    need_drop = os.geteuid() == 0 and bool(svc_user)
    if need_drop:
        import pwd
        pw = pwd.getpwnam(svc_user)
        if pw.pw_uid != main_info.st_uid or not pw.pw_uid:
            sys.exit("数据库路径属主与服务账号不一致，本次操作已停止。")
        stage_file = None
        if dst is not None:
            stage_dir = pathlib.Path(tempfile.mkdtemp(prefix=".upgrade-backup-", dir=src.parent))
            os.chown(stage_dir, pw.pw_uid, pw.pw_gid)
            os.chmod(stage_dir, 0o700)
            stage_file = stage_dir / src.name
        # 严格在打开任何 SQLite 连接前派生并降权至服务账号，禁止跨 fork 持有连接或以 root 触碰 WAL/-shm。
        sys.stdout.flush()
        sys.stderr.flush()
        pid = os.fork()
        if pid == 0:
            try:
                os.close(src_fd)
                if dst_fd is not None:
                    os.close(dst_fd)
                os.setgroups([])
                os.setgid(pw.pw_gid)
                os.setuid(pw.pw_uid)
                run_db_operations(stage_file)
                sys.stdout.flush()
                sys.stderr.flush()
                os._exit(0)
            except SystemExit as exc:
                if isinstance(exc.code, str):
                    print(exc.code, file=sys.stderr, flush=True)
                    os._exit(1)
                sys.stdout.flush()
                sys.stderr.flush()
                os._exit(exc.code if isinstance(exc.code, int) else 1)
            except BaseException as exc:
                print(str(exc), file=sys.stderr, flush=True)
                os._exit(1)
        _, status = os.waitpid(pid, 0)
        if not os.WIFEXITED(status) or os.WEXITSTATUS(status) != 0:
            sys.exit(os.WEXITSTATUS(status) if os.WIFEXITED(status) else 1)
        if dst is not None:
            in_fd = os.open(stage_file, os.O_RDONLY | os.O_NOFOLLOW)
            try:
                in_info = os.fstat(in_fd)
                if not stat.S_ISREG(in_info.st_mode) or in_info.st_nlink != 1 or in_info.st_uid != pw.pw_uid:
                    sys.exit("SQLite 备份暂存文件属性异常。")
                with os.fdopen(in_fd, "rb") as src_f:
                    in_fd = -1
                    with tempfile.NamedTemporaryFile(dir=dst.parent, delete=False) as out_f:
                        tmp_dst = pathlib.Path(out_f.name)
                        try:
                            shutil.copyfileobj(src_f, out_f)
                            out_f.flush()
                            os.fchmod(out_f.fileno(), 0o600)
                            os.fsync(out_f.fileno())
                            os.replace(tmp_dst, dst)
                            fsync_dir(dst.parent)
                        except BaseException:
                            tmp_dst.unlink(missing_ok=True)
                            raise
            finally:
                if in_fd >= 0:
                    os.close(in_fd)
    else:
        run_db_operations(dst)
    after_info = os.lstat(src.name, dir_fd=src_fd)
    if (after_info.st_dev, after_info.st_ino) != (main_info.st_dev, main_info.st_ino) or after_info.st_nlink != 1:
        print("数据库路径在检查期间发生变化或为符号链接，本次操作已停止。", file=sys.stderr, flush=True)
        # 若写事务已提交新租约，返回专用退出码 42 告知 renew_pause_lease 切勿回退旧租约号造成释放脱钩。
        if phase in ("request", "renew", "stopped") and lease_arg > 0:
            sys.exit(42)
        sys.exit(1)
finally:
    if stage_dir is not None:
        shutil.rmtree(stage_dir, ignore_errors=True)
    if dst_fd is not None:
        os.close(dst_fd)
    os.close(src_fd)
PY
}
# 仅在新版已停止后调用。检查副本而非在服务目录中以 root 打开 WAL，避免改写现场和文件归属。
rollback_database() {
  python3 -I - "$data/nexus_v2.db" "$1" <<'PY'
from contextlib import closing
from pathlib import Path
import os, shutil, sqlite3, stat, sys, tempfile

live, backup = map(Path, sys.argv[1:])
snapshot = backup / live.name
failed = backup / "failed-database"

def checked(path):
    info = path.lstat()
    if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1:
        sys.exit("数据库或伴生文件类型异常，拒绝恢复。")
    return info

def schema(path, *, immutable=True):
    # 备份及待恢复文件均来自已完成的在线快照，不应附带事务日志。
    uri = path.as_uri() + ("?mode=ro&immutable=1" if immutable else "?mode=rw")
    with closing(sqlite3.connect(uri, uri=True)) as db:
        if db.execute("PRAGMA quick_check").fetchall() != [("ok",)]:
            sys.exit("数据库完整性校验未通过。")
        return db.execute("SELECT version_id FROM goose_db_version WHERE is_applied=1 ORDER BY version_id").fetchall()

def probe_live(path, *, immutable=True):
    # 探测失败新版留下的运行库；若完整性校验失败或迁移表受损，应允许恢复已校验完好的快照。
    uri = path.as_uri() + ("?mode=ro&immutable=1" if immutable else "?mode=rw")
    try:
        with closing(sqlite3.connect(uri, uri=True)) as db:
            if db.execute("PRAGMA quick_check").fetchall() != [("ok",)]:
                return False, None
            return True, db.execute("SELECT version_id FROM goose_db_version WHERE is_applied=1 ORDER BY version_id").fetchall()
    except sqlite3.Error:
        return False, None

def copy_fsync(src_path, dst_path):
    with src_path.open("rb") as src_f, dst_path.open("wb") as dst_f:
        shutil.copyfileobj(src_f, dst_f)
        dst_f.flush()
        os.fchmod(dst_f.fileno(), 0o600)
        os.fsync(dst_f.fileno())

def fsync_dir(path):
    dir_fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(dir_fd)
    finally:
        os.close(dir_fd)

def restore():
    global failed
    if live.parent.resolve(strict=True) != live.parent or backup.resolve(strict=True) != backup:
        sys.exit("数据库或备份父目录异常。")
    checked(snapshot)
    old = schema(snapshot)
    info = checked(live)
    sidecars = []
    for suffix in ("-wal", "-shm", "-journal"):
        side = live.with_name(live.name + suffix)
        try:
            checked(side)
        except FileNotFoundError:
            continue
        sidecars.append(side)
    if sidecars:
        # 崩溃前已提交的迁移可能只存在于 WAL。由 SQLite 在副本上重建共享索引并恢复事务。
        with tempfile.TemporaryDirectory(dir=backup) as scratch:
            for path in [live, *sidecars]:
                if path.name != live.name + "-shm":
                    shutil.copyfile(path, Path(scratch) / path.name)
            live_ok, current = probe_live(Path(scratch) / live.name, immutable=False)
    else:
        live_ok, current = probe_live(live)
    if live_ok and current == old:
        print("迁移版本一致，保留当前数据库")
        return

    with tempfile.NamedTemporaryFile(dir=live.parent, delete=False) as stage:
        staged = Path(stage.name)
        try:
            with snapshot.open("rb") as source:
                shutil.copyfileobj(source, stage)
            stage.flush()
            os.fchown(stage.fileno(), info.st_uid, info.st_gid)
            os.fchmod(stage.fileno(), stat.S_IMODE(info.st_mode))
            os.fsync(stage.fileno())
            if schema(staged) != old:
                sys.exit("恢复文件的迁移版本校验失败。")
            # 先完整复制失败现场落盘至 failed-database（重入已存在时另建带随机后缀目录），并 fsync 落盘目录。
            try:
                failed.mkdir(mode=0o700)
            except FileExistsError:
                failed = Path(tempfile.mkdtemp(prefix="failed-database-", dir=backup))
                os.chmod(failed, 0o700)
            try:
                for path in [live, *sidecars]:
                    copy_fsync(path, failed / path.name)
                fsync_dir(failed)
                fsync_dir(backup)
            except BaseException:
                shutil.rmtree(failed, ignore_errors=True)
                raise
            # 严格先清理所有 -wal/-shm/-journal 伴生文件并 fsync 父目录，再原子替换主库并再次 fsync，杜绝热日志错配损库。
            for side in sidecars:
                side.unlink(missing_ok=True)
            fsync_dir(live.parent)
            os.replace(staged, live)
            fsync_dir(live.parent)
        finally:
            staged.unlink(missing_ok=True)
    if not live_ok:
        print("运行库校验失败，数据库已恢复到升级前快照，失败现场在 " + str(failed))
    else:
        print("迁移版本已变更，数据库已恢复到升级前快照，失败现场在 " + str(failed))

try:
    restore()
except (OSError, sqlite3.Error):
    sys.exit("无法安全核对或恢复数据库，请检查原库、快照和磁盘空间。")
PY
}
upgrade() {
  require_managed; base_tools
  guard_managed_database || exit 1
  [[ $repo == "$(saved repo)" && $port == "$(saved port)" && $mode == "$(saved mode)" ]] || die '升级应沿用已安装来源、端口与模式'
  local verified_installed=0 target_menu="$tmp/install.sh"
  fetch_binary check-installed
  if ((verified_installed)); then target_menu="$app/install.sh"; fi
  if [[ -f $conf/ip-https ]] && ! grep -q '^enable_ip() {' "$target_menu"; then
    die "目标版本 $tag 不支持公网 IP 入口，请先在菜单选 8 关闭入口再降级。"
  fi
  if [[ -f $app/ip-https/auto-renew ]] && ! grep -q '^renew_ip_certificate() {' "$target_menu"; then
    die "目标版本 $tag 不支持公网 IP 证书续期，保留当前版本。需要降级时请先在菜单选 8 关闭 IP 入口。"
  fi
  if [[ -f $conf/ip-validation ]] && ! grep -q '^read_ip_validation() {' "$target_menu"; then
    die "目标版本 $tag 不支持当前证书验证方式，请先选 8 关闭公网 IP 入口再降级。"
  fi
  if [[ -f $conf/ip-validation ]] && grep -qx 'reuse' "$conf/ip-validation" && ! grep -Fq -- 'auto|http|alpn|reuse' "$target_menu"; then
    die "目标版本 $tag 不支持自动复用网站。请保留当前版本，或先选 9 切换验证方式。"
  fi
  if [[ -f $conf/ip-validation ]] && grep -qEx '(caddy|relay)' "$conf/ip-validation" && ! grep -Fq -- 'auto|http|alpn|reuse|caddy' "$target_menu"; then
    die "目标版本 $tag 不支持当前反代协作验证方式。请保留当前版本，或先选 9 切换验证方式。"
  fi
  if [[ $action == process-panel-update ]] && ! grep -Fq -- '--process-panel-update' "$target_menu"; then
    die '目标版本的维护菜单不支持面板更新，请通过终端升级。'
  fi
  if [[ -f $conf/nginx-site ]] && ! grep -Fq -- '--reload-certificate' "$target_menu"; then
    die "目标版本 $tag 的维护菜单无法处理现有 Nginx 续签钩子。请保留当前版本，或选择支持 --reload-certificate 的发行版。"
  fi
  if ((verified_installed)) || { cmp -s "$tmp/binary" "$app/colab-nexus" && cmp -s "$tmp/install.sh" "$app/install.sh" && health "$tag"; }; then
    if [[ -f $conf/nginx-site ]]; then nginx_migrate_renew_hook "$(saved domain)"; fi
    say "当前已是 $tag"; return
  fi
  local check_all_modes=0 current_tag=''
  current_tag=$(saved tag)
  if [[ -n $current_tag && -n $tag && $current_tag != "$tag" ]]; then
    if python3 -I - "$current_tag" "$tag" <<'PY'
import re, sys
def version(raw):
    parts = (raw[1:] if raw.startswith("v") else raw).split(".")
    if len(parts) != 3 or not all(re.fullmatch(r"0|[1-9][0-9]*", part) for part in parts):
        raise SystemExit(1)
    return tuple(map(int, parts))
sys.exit(0 if version(sys.argv[2]) < version(sys.argv[1]) else 1)
PY
    then
      # 版本降级路径必须跨全模式拦截无心跳留置任务，防止旧版漏补查并长期阻断删号。
      check_all_modes=1
    fi
  fi
  upgrade_phase=none
  upgrade_dest=''
  upgrade_unit_refreshed=0
  upgrade_validation_fd=''
  pause_lease=''
  local pause_races=request
  # 续期挂起租约：成功时 pause_lease 改为新租约；若返回 42 表示写事务已提交新租约后遇路径校验失败，保留新租约号防释放脱钩；其余失败回退原值。
  renew_pause_lease() {
    local prior=$pause_lease next_lease rc=0
    next_lease=$(python3 -I -c 'import time; print(int(time.time()) + 300)') || return 1
    pause_lease=$next_lease
    if pause_races=renew check_database; then
      return 0
    else
      rc=$?
    fi
    if ((rc != 42)); then
      pause_lease=$prior
    fi
    return 1
  }
  pause_lease=$(python3 -I -c 'import time; print(int(time.time()) + 300)')
  upgrade_phase=requesting
  if ! check_database; then
    upgrade_phase=none
    exit 1
  fi
  upgrade_phase=leased
  # 收尾等待可能耗去大半租约，按当前时间续期，避免后续预检与停服期间旧服务抢跑恢复。
  if ! renew_pause_lease; then
    pause_races=release check_database || true
    upgrade_phase=none
    exit 1
  fi
  pause_races=verify
  local dest='' unit_refreshed=0
  if ! install -d -m 0700 /var/backups/colab-nexus-v2; then
    pause_races=release check_database || true
    upgrade_phase=none
    exit 1
  fi
  # 升级备份前先核对备份分区剩余空间，避免小盘主机在拷贝二进制与数据库快照时写满磁盘导致收尾元信息损坏（SE-OPS-01）。
  if ! python3 -I - /var/backups/colab-nexus-v2 "$app/colab-nexus" "${data:+${data}/nexus_v2.db}" "${COLAB_FLEET_MIN_UPGRADE_FREE_MB:-128}" <<'PY'
import os, pathlib, sys
backup_root, bin_path, db_path, min_mb_raw = sys.argv[1:5]
try:
    min_mb = max(0, int(min_mb_raw))
except ValueError:
    min_mb = 128
bin_bytes = os.path.getsize(bin_path) if bin_path and os.path.isfile(bin_path) else 0
db_bytes = 0
if db_path:
    for p in (db_path, db_path + "-wal", db_path + "-shm"):
        if os.path.isfile(p):
            db_bytes += os.path.getsize(p)
need_bytes = bin_bytes + db_bytes * 2 + min_mb * 1024 * 1024
st = os.statvfs(backup_root)
avail_bytes = st.f_bavail * st.f_frsize
if avail_bytes < need_bytes:
    avail_mb = avail_bytes // (1024 * 1024)
    need_mb = (need_bytes + 1024 * 1024 - 1) // (1024 * 1024)
    sys.exit(f"安装器：备份目录 {backup_root} 所在分区剩余空间不足（可用 {avail_mb} MiB，本次升级至少需要 {need_mb} MiB），请清理旧备份或释放磁盘后重试。")
PY
  then
    pause_races=release check_database || true
    upgrade_phase=none
    exit 1
  fi
  if ! dest=$(mktemp -d "/var/backups/colab-nexus-v2/upgrade-$(date -u +%Y%m%dT%H%M%SZ)-XXXXXX") ||
     ! { upgrade_dest=$dest; cp -- "$app/colab-nexus" "$dest/colab-nexus"; } ||
     ! cp -a -- "$conf" "$dest/config" ||
     ! check_database "$dest/nexus_v2.db" ||
     ! install -m 0755 "$tmp/binary" "$app/colab-nexus.new" ||
     ! check_database; then
    rm -f -- "$app/colab-nexus.new" || true
    # 切换前校验失败时原服务未停服、程序未替换，自动清除本次创建的半残备份目录防磁盘泄漏（S64-A34-06）。
    if [[ -n $dest && $dest == /var/backups/colab-nexus-v2/upgrade-* && ! -L $dest ]]; then
      rm -rf --one-file-system -- "$dest" || true
      upgrade_dest=''
    fi
    pause_races=release check_database || true
    upgrade_phase=none
    exit 1
  fi
  # 若历史部署留下属主漂移的常规单链接 .env（如旧用户 colab-nexus），自动修正为服务运行用户 0600，绝不读取内容（SE-OPS-03）。
  if ((EUID == 0)) && [[ -n ${user:-} && -f $app/.env && ! -L $app/.env && $(stat -c %h "$app/.env" 2>/dev/null || echo 0) == 1 ]]; then
    if [[ $(stat -c %U "$app/.env" 2>/dev/null || true) != "$user" ]]; then
      chown "$user:$user" "$app/.env" && chmod 0600 "$app/.env" ||
        say "提示：无法自动修正 $app/.env 属主为 $user，请手工执行 chown $user:$user $app/.env && chmod 0600 $app/.env。" >&2
    fi
  fi
  # 若现有主服务单元匹配官方任意历史模板（含初代、v2.2.x 已加固无内存封顶版及 CLI 路径历史漂移版）且无手工自定义项，随升级原子刷新加固配置与内存封顶（SE-OPS-02）。
  if [[ -n ${unit:-} && -f $unit && ! -L $unit ]]; then
    local target_cli_bin="$app/cli/bin/colab" existing_cli_bin=''
    # 当标准目录 $app/cli/bin/colab 尚未就位（不存在或不可执行）时，若现网单元指向一个真实存在且可执行的历史 CLI 路径，则予以保留，避免升级后 CLI 失效。
    if [[ ! -f $target_cli_bin || ! -x $target_cli_bin ]]; then
      existing_cli_bin=$(python3 -I - "$unit" <<'PY'
import os, pathlib, stat, sys
lines = [ln.strip() for ln in pathlib.Path(sys.argv[1]).read_text(encoding="utf-8", errors="replace").splitlines()]
vals = [ln[len("Environment=COLAB_NEXUS_CLI_BIN="):] for ln in lines if ln.startswith("Environment=COLAB_NEXUS_CLI_BIN=")]
if len(vals) != 1:
    sys.exit(0)
raw = vals[0].strip()
if not raw or not raw.startswith("/") or any(ch in raw for ch in ("\r", "\n", "\x00")):
    sys.exit(0)
try:
    real = os.path.realpath(raw)
    st = os.stat(real)
except OSError:
    sys.exit(0)
if not stat.S_ISREG(st.st_mode) or not os.access(real, os.X_OK):
    sys.exit(0)
# 若旧路径为符号链接，要求解析后的真实可执行文件不可被同组或其他用户写入，防链接劫持。
if os.path.islink(raw) and (st.st_mode & 0o022):
    sys.exit(0)
print(raw)
PY
      ) || existing_cli_bin=''
      if [[ -n $existing_cli_bin ]]; then
        target_cli_bin=$existing_cli_bin
      fi
    fi
    local target_unit="$tmp/unit.target"
    cat > "$target_unit" <<UNIT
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
Environment=COLAB_NEXUS_CLI_BIN=$target_cli_bin
Environment=COLAB_NEXUS_TRUST_PROXY_HEADERS=true
Environment=COLAB_NEXUS_TRUSTED_PROXIES=127.0.0.1,::1
ExecStart=$app/colab-nexus serve
Restart=on-failure
RestartSec=3
TimeoutStopSec=15
LimitNOFILE=65536
MemoryHigh=1536M
MemoryMax=2048M
ProtectSystem=full
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true
UMask=0077
NoNewPrivileges=true
PrivateTmp=true
[Install]
WantedBy=multi-user.target
UNIT
    if ! cmp -s -- "$unit" "$target_unit" && python3 -I - "$unit" "$user" "$app" "$data" "$port" "$mode" "$existing_cli_bin" <<'PY'
import pathlib, sys
unit_path, user, app, data, port, mode, existing_cli_bin = sys.argv[1:8]
raw_lines = [ln.strip() for ln in pathlib.Path(unit_path).read_text(encoding="utf-8", errors="replace").splitlines() if ln.strip()]
base_required = [
    "[Unit]",
    "Description=星穹算力台",
    "After=network-online.target",
    "Wants=network-online.target",
    "[Service]",
    f"User={user}",
    f"Group={user}",
    f"WorkingDirectory={app}",
    f"Environment=HOME={data}",
    "Environment=COLAB_NEXUS_HOST=127.0.0.1",
    f"Environment=COLAB_NEXUS_PORT={port}",
    f"Environment=COLAB_NEXUS_MODE={mode}",
    f"Environment=COLAB_NEXUS_DATA_DIR={data}",
    "Environment=COLAB_NEXUS_TRUST_PROXY_HEADERS=true",
    "Environment=COLAB_NEXUS_TRUSTED_PROXIES=127.0.0.1,::1",
    f"ExecStart={app}/colab-nexus serve",
    "Restart=on-failure",
    "RestartSec=3",
    "UMask=0077",
    "NoNewPrivileges=true",
    "PrivateTmp=true",
    "[Install]",
    "WantedBy=multi-user.target",
]
# 仅放行官方历史迭代中出现过的字段与已知旧 CLI 路径；若存在用户自定义项（如自定义 MemoryMax、环境变量或 ExecStart）一律拒刷以保护手工配置。
known_optional = set([
    f"Environment=COLAB_NEXUS_CLI_BIN={app}/cli/bin/colab",
    "Environment=COLAB_NEXUS_CLI_BIN=/opt/colab-nexus/.venv/bin/colab",
    "Environment=COLAB_NEXUS_CLI_BIN=/opt/colab-nexus/cli/bin/colab",
    "Environment=COLAB_NEXUS_CLI_BIN=/opt/colab-nexus-v2/cli/bin/colab",
    "TimeoutStopSec=15",
    "LimitNOFILE=65536",
    "MemoryHigh=1536M",
    "MemoryMax=2048M",
    "ProtectSystem=full",
    "ProtectKernelTunables=true",
    "ProtectKernelModules=true",
    "ProtectControlGroups=true",
])
# 当新 CLI 未就位且目标单元已原样保留现网可用的历史 CLI 路径时，放行该行以便补齐官方内存封顶且二次升级完全幂等。
if existing_cli_bin:
    known_optional.add(f"Environment=COLAB_NEXUS_CLI_BIN={existing_cli_bin}")
allowed = set(base_required) | known_optional
# 必须包含全部基础官方行，且不出现任何官方模板之外的手工改写行（例如自定义 MemoryMax/MemoryHigh）。
ok = set(base_required).issubset(set(raw_lines)) and set(raw_lines).issubset(allowed) and len(raw_lines) == len(set(raw_lines))
sys.exit(0 if ok else 1)
PY
    then
      if ! cp -p -- "$unit" "$dest/colab-nexus-v2.service" ||
         ! install -m 0644 "$target_unit" "$unit.new" ||
         ! mv -fT -- "$unit.new" "$unit" ||
         ! systemctl daemon-reload; then
        rm -f -- "$unit.new" "$app/colab-nexus.new" || true
        if [[ -f $dest/colab-nexus-v2.service ]]; then
          install -m 0644 "$dest/colab-nexus-v2.service" "$unit.recovery" && mv -fT -- "$unit.recovery" "$unit" || true
          systemctl daemon-reload || true
        fi
        pause_races=release check_database || true
        upgrade_phase=none
        die '无法刷新主服务单元配置，保留原程序。'
      fi
      unit_refreshed=1
      upgrade_unit_refreshed=1
    fi
  fi
  # 验证期间阻止候选程序续跑和新派发，即使旧租约在慢探针期间到期。
  local validation_fd=''
  if ! exec {validation_fd}<"$app/colab-nexus.new" || ! flock -xn "$validation_fd"; then
    if [[ -n $validation_fd ]]; then exec {validation_fd}<&-; fi
    rm -f -- "$app/colab-nexus.new" || true
    if ((unit_refreshed)) && [[ -f $dest/colab-nexus-v2.service ]]; then
      install -m 0644 "$dest/colab-nexus-v2.service" "$unit.recovery" && mv -fT -- "$unit.recovery" "$unit" || true
      systemctl daemon-reload || true
    fi
    pause_races=release check_database || true
    upgrade_phase=none
    die '无法锁定升级验证窗口，保留原程序。'
  fi
  upgrade_validation_fd=$validation_fd
  # 前置快照只作完整性预检：旧服务那时仍可写。停止旧服务后再生成最终快照覆盖同一路径，回滚只用最终快照。
  # 停服务、最终快照或替换程序任一步失败时，原程序文件未被替换，重新启动旧服务并解除挂起。
  local switch_error=''
  if ! renew_pause_lease; then
    switch_error='无法续期抢卡挂起租约'
  elif ! { upgrade_phase=stopped; systemctl stop "$service"; }; then
    switch_error='无法停止旧服务'
  elif ! pause_races=stopped check_database "$dest/nexus_v2.db"; then
    switch_error='停止旧服务后的最终数据库快照未通过检查'
  elif ! { [[ ! -L $app/.upgrade-final-snapshot.new && ! -L $app/.upgrade-final-snapshot ]] &&
           stat -c '%d:%i' "$app/colab-nexus.new" > "$tmp/upgrade-final-snapshot" &&
           install -m 0644 "$tmp/upgrade-final-snapshot" "$app/.upgrade-final-snapshot.new" &&
           mv -fT "$app/.upgrade-final-snapshot.new" "$app/.upgrade-final-snapshot"; }; then
    switch_error='无法写入最终快照升级验证凭据'
  elif ! { upgrade_phase=switching; mv -fT "$app/colab-nexus.new" "$app/colab-nexus"; }; then
    switch_error='无法替换程序文件'
  fi
  if [[ -n $switch_error ]]; then
    rm -f -- "$app/.upgrade-final-snapshot" "$app/.upgrade-final-snapshot.new" || true
    exec {validation_fd}<&-
    upgrade_validation_fd=''
    rm -f -- "$app/colab-nexus.new" || true
    if ((unit_refreshed)) && [[ -f $dest/colab-nexus-v2.service ]]; then
      install -m 0644 "$dest/colab-nexus-v2.service" "$unit.recovery" && mv -fT -- "$unit.recovery" "$unit" || true
      systemctl daemon-reload || true
    fi
    if systemctl start "$service" && wait_health "$(saved tag)"; then
      pause_races=release check_database || say '原程序已恢复，抢卡将在原租约到期后自动恢复。'
      upgrade_phase=none
      die "${switch_error}，未切换程序，原程序已重新启动并通过健康检查。备份 $dest"
    fi
    upgrade_phase=none
    die "${switch_error}，未切换程序，原程序重新启动后健康检查异常（抢卡租约保持挂起），请检查 systemctl status $service。备份 $dest"
  fi
  upgrade_phase=switched
  if ! systemctl restart "$service" || ! wait_health "$tag" || { [[ -f $conf/ip-https ]] && ! { if declare -F ip_upgrade_ready >/dev/null; then ip_upgrade_ready; else ip_ready; fi; }; }; then
    # 进入显式回滚前第一时间切换阶段为 rolling_back 并重置步骤位，经由单一幂等函数防信号重入二次回滚（CL64-B10-P1-3）。
    upgrade_phase=rolling_back
    upgrade_rollback_active=0
    upgrade_rb_stopped=0
    upgrade_rb_db_done=0
    upgrade_rb_db_msg=''
    upgrade_rb_unit_done=0
    upgrade_rb_bin_done=0
    upgrade_rb_fail_msg=''
    upgrade_dest=$dest
    upgrade_unit_refreshed=$unit_refreshed
    rollback_switched_upgrade explicit "$(saved tag)" || true
    rm -f -- "$app/.upgrade-final-snapshot" "$app/.upgrade-final-snapshot.new" || true
    validation_fd=${upgrade_validation_fd:-}
    die "${upgrade_rb_fail_msg:-升级失败，请核对备份 $dest}"
  fi
  upgrade_phase=post-health
  local finalize_failed=0
  if ! install -m 0755 "$tmp/install.sh" "$app/install.sh.new" || ! mv -fT "$app/install.sh.new" "$app/install.sh"; then
    rm -f -- "$app/install.sh.new" || true
    finalize_failed=1
    # 首次跨越安全协议时，候选程序下次正常启动依赖新版菜单标记。
    # 若菜单仍是旧版，不能在释放锁后宣告新版可用；先按现有快照原样回滚。
    if grep -Fxq '# colab-fleet-upgrade-protocol: final-snapshot-v1' "$tmp/install.sh" &&
       ! grep -Fxq '# colab-fleet-upgrade-protocol: final-snapshot-v1' "$app/install.sh"; then
      upgrade_phase=rolling_back
      upgrade_rollback_active=0 upgrade_rb_stopped=0 upgrade_rb_db_done=0 upgrade_rb_db_msg=''
      upgrade_rb_unit_done=0 upgrade_rb_bin_done=0 upgrade_rb_fail_msg=''
      upgrade_dest=$dest upgrade_unit_refreshed=$unit_refreshed
      rollback_switched_upgrade explicit "$(saved tag)" || true
      rm -f -- "$app/.upgrade-final-snapshot" "$app/.upgrade-final-snapshot.new" || true
      die "安全升级菜单未落盘，${upgrade_rb_fail_msg:-已停止升级，请核对备份 $dest}"
    fi
  fi
  if ! save tag "$tag"; then
    finalize_failed=1
  fi
  rm -f -- "$app/.upgrade-final-snapshot" "$app/.upgrade-final-snapshot.new" || true
  exec {validation_fd}<&-
  upgrade_validation_fd=''
  pause_races=approved check_database || say '已通过升级验证，抢卡将按原租约恢复。'
  upgrade_phase=none
  if ((finalize_failed)); then
    die "新版 $tag 已启动并通过健康检查且抢卡已放行，但落盘 $app/install.sh 或 $conf/tag 失败，请检查磁盘空间后核对版本号与维护脚本。备份 $dest"
  fi
  say "已升级到 $tag，原程序及通过完整性检查的数据库备份在 $dest"
  # 升级成功收尾后按保留份数（默认保留最近 5 份且始终保底本次 $dest）自动裁剪旧升级备份，杜绝磁盘无限膨胀（SE-OPS-01 / S64-A34-06）。
  local pruned_count=0
  pruned_count=$(python3 -I - /var/backups/colab-nexus-v2 "$dest" "${COLAB_FLEET_BACKUP_KEEP:-5}" <<'PY' 2>/dev/null || echo 0
import os, pathlib, re, shutil, sys
root = pathlib.Path(sys.argv[1])
current = os.path.realpath(sys.argv[2]) if sys.argv[2] else ""
try:
    keep = max(1, int(sys.argv[3]))
except ValueError:
    keep = 5
if not root.is_dir() or root.is_symlink():
    print(0)
    sys.exit(0)
pat = re.compile(r"^upgrade-[0-9]{8}T[0-9]{6}Z-[A-Za-z0-9]+$")
entries = []
for ent in os.scandir(root):
    if not pat.fullmatch(ent.name):
        continue
    if ent.is_symlink() or not ent.is_dir(follow_symlinks=False):
        continue
    try:
        st = ent.stat(follow_symlinks=False)
    except OSError:
        continue
    entries.append((ent.name, st.st_mtime_ns, ent.path))
# 按目录时间戳名与修改时间倒序排列，优先保留最新 N 份与本次升级备份。
entries.sort(key=lambda x: (x[0], x[1]), reverse=True)
pruned = 0
kept = 0
for _, _, p in entries:
    if os.path.realpath(p) == current:
        kept += 1
        continue
    if kept < keep:
        kept += 1
        continue
    try:
        shutil.rmtree(p)
        pruned += 1
    except OSError:
        pass
print(pruned)
PY
  )
  if [[ $pruned_count =~ ^[1-9][0-9]*$ ]]; then
    say "已自动清理 $pruned_count 份历史升级备份（默认保留最近 ${COLAB_FLEET_BACKUP_KEEP:-5} 份）。"
  fi
  if [[ -f $conf/nginx-site ]]; then nginx_migrate_renew_hook "$(saved domain)"; fi
}
# 更新请求只能包含稳定版本号。下载地址、维护程序、锁、状态和 systemd 单元均由 root 管理。
enable_panel_updates() {
  require_managed
  [[ $(saved repo) == "$official_repo" ]] || die '面板内更新仅支持官方发行源，请使用原安装方式升级。'
  grep -Fq -- '--process-panel-update' "$app/install.sh" ||
    die '请先用终端将维护菜单升级到支持面板更新的版本。'
  local file
  if [[ $(saved panel-updates) != 1 ]]; then
    for file in "$update_unit.path" "$update_unit.service" "$update_tmpfiles" "$update_state" "$update_run"; do
      [[ ! -e $file && ! -L $file ]] || die "检测到已有 $file，请检查归属后再启用面板更新。"
    done
    for file in colab-fleet-update.path colab-fleet-update.service; do
      [[ $(systemctl show -p LoadState --value "$file") == not-found ]] || die "已有同名 systemd 单元 $file，无法启用面板更新。"
    done
    save panel-updates 1
  fi
  install -d -m 0755 "$update_state"
  cat > "$tmp/update-dirs" <<DIRS
d $update_run 0755 root root -
d $update_run/inbox 0770 root $user -
f $update_run/enabled 0444 root root -
DIRS
  cat > "$tmp/update-path" <<UNIT
[Unit]
Description=监听星穹算力台管理员提交的升级请求
After=systemd-tmpfiles-setup.service
[Path]
PathExists=$update_run/inbox/request
[Install]
WantedBy=multi-user.target
UNIT
  cat > "$tmp/update-service" <<UNIT
[Unit]
Description=升级星穹算力台并核对新版本
After=network-online.target
Wants=network-online.target
StartLimitIntervalSec=10s
StartLimitBurst=5
[Service]
Type=oneshot
ExecStart=$menu_cmd --process-panel-update
ExecStopPost=-$menu_cmd --finish-panel-update
# 收尾记录失败仍需限速。每次至少间隔 3 秒，为 10 秒内 5 次启动限制留出余量。
ExecStopPost=-/bin/sleep 3
TimeoutStartSec=30min
UMask=0077
PrivateTmp=true
UNIT
  install -m 0644 "$tmp/update-dirs" "$update_tmpfiles"
  install -m 0644 "$tmp/update-path" "$update_unit.path"
  install -m 0644 "$tmp/update-service" "$update_unit.service"
  systemd-tmpfiles --create "$update_tmpfiles"
  systemctl daemon-reload
  systemctl enable --now colab-fleet-update.path || { rm -f -- "$update_run/enabled"; die '请运行 systemctl status colab-fleet-update.path 检查更新服务后重试。'; }
}

disable_panel_updates() {
  [[ $(saved panel-updates) == 1 ]] || return 0
  local path rejected name quarantine=''
  for path in "$update_run" "$update_run/inbox" "$update_state"; do
    [[ ! -L $path && $(realpath -m -- "$path") == "$path" &&
       ( ! -e $path || ( -d $path && $(stat -c %u "$path") == 0 ) ) ]] || die "更新目录归属异常，已保留 $path"
  done
  systemctl disable --now colab-fleet-update.path
  # 自身执行升级时不能等待自身退出。卸载须等一次性服务和 ExecStopPost 一并收尾。
  if [[ $action != process-panel-update && ${COLAB_FLEET_IN_PANEL_UPDATE:-0} != 1 && -f $update_unit.service ]]; then
    systemctl stop colab-fleet-update.service
  fi
  rm -f -- "$update_run/enabled" "$update_run/inbox/request"
  for rejected in "$update_run"/inbox/rejected-*; do
    [[ -e $rejected || -L $rejected ]] || continue
    name=$(basename -- "$rejected")
    [[ $name =~ ^rejected-[0-9]+$ && -d $rejected && ! -L $rejected ]] ||
      die '有未知的更新队列条目，请核对后再继续。'
    if ! rmdir -- "$rejected" 2>/dev/null; then
      # 服务账号可在队列中创建任意内容。原子移出，不递归删除、不跟随子链接、不跨挂载复制。
      if [[ -z $quarantine ]]; then
        quarantine=$(mktemp -d "$update_run.rejected-XXXXXXXX")
        say "非空拒收目录将隔离在 $quarantine，请在重启前核对。"
      fi
      python3 -I - "$rejected" "$quarantine/$name" <<'PY'
import os, sys
os.rename(sys.argv[1], sys.argv[2])
PY
    fi
  done
  rm -f -- "$update_state/status.json"
  for path in "$update_run/inbox" "$update_run" "$update_state"; do
    if [[ -d $path ]]; then rmdir -- "$path" || die "目录 $path 仍有未知文件，已保留更新配置。"; fi
  done
  rm -f -- "$update_unit.path" "$update_unit.service" "$update_tmpfiles" "$conf/panel-updates"
  systemctl daemon-reload
}

sync_panel_updates() {
  # 升级落盘新版脚本后委托已安装脚本执行单元同步，避免旧版进程内存模板滞后一个版本生效。
  if [[ ${COLAB_FLEET_SYNC_DELEGATED:-0} != 1 && $action != sync-panel-updates && -x ${app:-}/install.sh ]] &&
     grep -Fq -- '--sync-panel-updates' "$app/install.sh"; then
    local in_panel_update=0
    if [[ $action == process-panel-update ]]; then in_panel_update=1; fi
    COLAB_FLEET_SYNC_DELEGATED=1 COLAB_FLEET_HOLDING_LOCK=1 COLAB_FLEET_IN_PANEL_UPDATE=$in_panel_update \
      bash "$app/install.sh" --sync-panel-updates 9>&-
    return
  fi
  if [[ $(saved repo) == "$official_repo" ]] && grep -Fq -- '--process-panel-update' "$app/install.sh"; then
    enable_panel_updates
  else
    disable_panel_updates
  fi
}

update_result() {
  python3 -I - "$update_state" "$1" "$2" "$3" <<'PY'
from datetime import datetime, timezone
import json, os, sys, tempfile
from pathlib import Path
def clean(text):
    return text.encode("utf-8", errors="replace").decode("utf-8")
directory, status, tag, message = sys.argv[1:]
record = dict(status=clean(status), tag=clean(tag), message=clean(message),
              updated_at=datetime.now(timezone.utc).isoformat(timespec="seconds"),
              boot_id=Path("/proc/sys/kernel/random/boot_id").read_text().strip())
tmp_path = None
try:
    with tempfile.NamedTemporaryFile(mode="w", encoding="utf-8", dir=directory, delete=False) as file:
        tmp_path = file.name
        json.dump(record, file, ensure_ascii=False)
        file.flush()
        os.fchmod(file.fileno(), 0o644)
        os.fsync(file.fileno())
    os.replace(tmp_path, Path(directory)/"status.json")
    tmp_path = None
finally:
    if tmp_path:
        try:
            os.unlink(tmp_path)
        except OSError:
            pass
PY
}

read_update_request() {
  python3 -I - "$update_run/inbox/request" "$user" <<'PY'
import os, pwd, re, stat, sys
try:
    fd = os.open(sys.argv[1], os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, "rb") as request:
        info = os.fstat(fd)
        if not stat.S_ISREG(info.st_mode) or info.st_uid != pwd.getpwnam(sys.argv[2]).pw_uid:
            sys.exit(1)
        value = request.read(82)
except OSError:
    sys.exit(1)
if len(value) > 81 or not re.fullmatch(rb"v(?:0|[1-9][0-9]*)(?:\.(?:0|[1-9][0-9]*)){2}\n?", value):
    sys.exit(1)
print(value.decode("ascii").rstrip("\n"))
PY
}

consume_update_request() {
  if [[ -d $update_run/inbox/request && ! -L $update_run/inbox/request ]]; then
    mv -T -- "$update_run/inbox/request" "$update_run/inbox/rejected-$(date +%s%N)"
  else
    rm -f -- "$update_run/inbox/request"
  fi
}

process_panel_update() {
  require_managed
  [[ $(saved panel-updates) == 1 ]] || die '面板更新服务尚未启用。'
  [[ -e $update_run/inbox/request || -L $update_run/inbox/request ]] || return 0
  local requested result detail
  if ! requested=$(read_update_request); then
    update_result failed '' '升级请求无效。请刷新版本信息后重新操作。'
    consume_update_request; return
  fi
  local lock_file=${install_lock_file:-/run/colab-nexus-v2/install.lock}
  local lock_dir
  lock_dir=$(dirname "$lock_file")
  if [[ -L $lock_dir || -L $lock_file ]]; then
    update_result failed "$requested" '安装锁路径异常，已拒绝执行更新。'
    consume_update_request; return
  fi
  if ((EUID == 0)); then
    install -d -m 0700 -o 0 -g 0 "$lock_dir"
  else
    install -d -m 0700 "$lock_dir"
  fi
  exec 9>"$lock_file"
  if ! flock -n 9; then
    update_result failed "$requested" '其他维护操作正在进行。请等它结束后重新检查更新。'
    consume_update_request; return
  fi
  update_result running "$requested" '正在核对发行版本、备份数据并安装，服务稍后将重启。'
  # 独立子进程保留升级过程的 errexit 语义，并显式重设中断/退出陷阱以确保 5 阶段自愈回滚在面板更新路径同样生效（S64-A33-04 / S64-A34-01）。
  set +e
  (
    set -e
    preserve_tmp=1
    upgrade_phase=none upgrade_dest='' upgrade_unit_refreshed=0 upgrade_validation_fd='' pause_lease=''
    ip_rollback=0 ip_nginx_challenge='' rollback_nginx=0 rollback_proxy=0
    trap 'if declare -F cleanup >/dev/null 2>&1; then cleanup; fi' EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM
    require_managed
    [[ $(saved repo) == "$official_repo" ]] || die '此实例应通过原安装方式更新。'
    repo=$official_repo; tag=$requested; port=$(saved port); mode=$(saved mode); offline=''
    python3 -I - "$(saved tag)" "$tag" <<'PY' || die '请重新检查更新，面板只接受比已安装版本更高的正式版。'
import re, sys
def version(tag):
    parts = (tag[1:] if tag.startswith("v") else tag).split(".")
    if len(parts) != 3 or not all(re.fullmatch(r"0|[1-9][0-9]*", part) for part in parts):
        raise SystemExit(1)
    return tuple(map(int, parts))
sys.exit(not version(sys.argv[2]) > version(sys.argv[1]))
PY
    local latest
    latest=$(latest_release_tag "$official_repo") || exit 1
    [[ $latest == "$tag" ]] || die '官方最新正式版已变化，请重新检查更新。'
    guard_managed_database || exit 1
    pause_races=preflight check_database
    upgrade
    sync_panel_updates
  ) > "$tmp/progress" 2>&1
  result=$?
  set -e
  cat -- "$tmp/progress"
  if ((result == 0)); then
    # 先消费请求再发布 succeeded，避免两者之间遇进程终止触发 finish-panel-update 误覆写为 failed。
    consume_update_request
    update_result succeeded "$requested" "已更新至 $requested，服务健康检查通过。"
    return
  else
    detail=$(python3 -I - "$tmp/progress" <<'PY'
import re, sys
from pathlib import Path
# 优先保留真实任务阻塞与数据库/证书校验根因，防止回滚阶段泛化尾行覆盖前文根因。
root_pat = re.compile(
    r"^(?:存在进行中的抢卡或训练任务|存在进行中的模型部署或停止任务|安装器：抢卡尚未完成收尾|SQLite 备份未通过完整性校验|数据库(?:备份)?路径|请核对 .*中自定义的续签钩子|Certbot 正在运行)"
)
pat = re.compile(
    r"^(?:安装器：|存在进行中的抢卡或训练任务|存在进行中的模型部署或停止任务|SQLite 备份未通过完整性校验|数据库(?:备份)?路径|请核对 .*中自定义的续签钩子|Certbot 正在运行)"
)
primary = ""
last = ""
try:
    text = Path(sys.argv[1]).read_text(encoding="utf-8", errors="replace")
except OSError:
    text = ""
for line in text.splitlines():
    if not primary and root_pat.search(line):
        primary = line
    if pat.search(line):
        last = line
if primary:
    summary = primary if (not last or last == primary) else f"{primary}（{last}）"
    print(summary[:350])
elif last:
    print(last[:350])
PY
    ) || detail=''
    update_result failed "$requested" "${detail:-更新未完成。请运行 sudo journalctl -u colab-fleet-update.service -n 40 查看原因。}"
  fi
  consume_update_request
}

# 仅允许卸载保留态的工作目录为空，或只含常规单链接非符号链接的 .env 与历史回滚程序 colab-nexus.bak-*。
purge_retained_app() {
  local op=${1:-check}
  [[ ! -L $app && -d $app && $(stat -c %u "$app") == 0 ]] || return 1
  python3 -I - "$app" "$op" <<'PY' || return 1
import os, re, stat, sys
app_dir, op = sys.argv[1:3]
try:
    dir_fd = os.open(app_dir, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
except OSError:
    sys.exit(1)
try:
    names = os.listdir(dir_fd)
    for name in names:
        if name != ".env" and not re.fullmatch(r"colab-nexus\.bak-[A-Za-z0-9._-]+", name):
            sys.exit(1)
        st = os.lstat(name, dir_fd=dir_fd)
        if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode) or st.st_nlink != 1:
            sys.exit(1)
    if op == "clean":
        for name in names:
            os.unlink(name, dir_fd=dir_fd)
except OSError:
    sys.exit(1)
finally:
    os.close(dir_fd)
PY
  if [[ $op == clean ]]; then
    rmdir -- "$app" || return 1
  fi
}

# 彻底卸载只识别本安装器创建的目录和账号。普通卸载后也能从短命令再次进入。
purge_layout() {
  local path
  [[ $data == /var/lib/colab-nexus-v2 && $backup_dir == /var/backups/colab-nexus-v2 &&
     $app == /opt/colab-nexus-v2 && $conf == /etc/colab-nexus-v2 && $user == colab-nexus-svc ]] ||
    die '目录或服务用户不是安装器的固定值。'
  for path in "$app" "$conf" "$data" "$backup_dir" "$retained_marker" "$retained_mode" "$purge_state" \
              "$conf/managed" "$data/nexus_v2.db" "$update_run" "$update_state" "$update_run/inbox"; do
    [[ ! -L $path && $(realpath -m -- "$path") == "$path" ]] || die "路径被重定向，拒绝清理 $path"
  done
  [[ ( -d $data || -f $purge_state ) && -f $retained_marker && $(stat -c %u "$retained_marker") == 0 &&
     $(cat "$retained_marker") == "$marker" ]] || die '无法确认数据目录归属，已停止清理。'
  for path in "$app" "$conf" "$backup_dir" "$update_run" "$update_state"; do
    [[ ! -e $path || ( -d $path && $(stat -c %u "$path") == 0 ) ]] || die "无法确认目录归属 $path"
  done
  # --one-file-system 无法单独防止同一文件系统内的绑定挂载，先核对整棵目录。
  python3 -I - "$data" "$backup_dir" "$app" "$conf" "$update_run" "$update_state" <<'PY'
import os,re,stat,sys
data, backups, app, conf, run, updater = sys.argv[1:]
for folder, known in [
    (app, {"colab-nexus", "colab-nexus.new", "colab-nexus.recovery", "install.sh", "install.sh.new", "cli", "cli-bootstrap", "python", "ip-https"}),
    (conf, {"managed", "port", "mode", "repo", "tag", "domain", "nginx-site", "nginx-sha", "nginx-layout-sha", "panel-updates", "ip-https", "ip-acme", "ip-validation"}),
    (os.path.join(conf, "ip-acme"), {"account.pem", ".ipcert.lock"}),
    (os.path.join(app, "ip-https"), {"cert.pem", "key.pem", "auto-renew"}),
    (run, {"inbox", "enabled"}), (os.path.join(run, "inbox"), set()), (updater, {"status.json"}),
]:
    if folder == app and os.path.isdir(folder):
        for entry in os.scandir(folder):
            if (
                entry.name in {".env", ".upgrade-final-snapshot", ".upgrade-final-snapshot.new"}
                or re.fullmatch(r"colab-nexus\.bak-[A-Za-z0-9._-]+", entry.name)
            ):
                st = os.lstat(entry.path)
                if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode) or st.st_nlink != 1:
                    sys.exit(f"{folder} 中的保留文件 {entry.name} 类型异常或为符号链接，请先核对并移出。")
                known.add(entry.name)
    if folder == os.path.join(run, "inbox") and os.path.isdir(folder):
        for entry in os.scandir(folder):
            if not re.fullmatch(r"rejected-[0-9]+", entry.name) or not entry.is_dir(follow_symlinks=False):
                sys.exit("更新队列中仍有请求或遗留文件，请先核对后再卸载。")
            known.add(entry.name)
    if os.path.isdir(folder) and set(os.listdir(folder)) - known:
        sys.exit(f"{folder} 含有来源不明的文件，请先核对并移出。")
if os.path.isdir(backups):
    for entry in os.scandir(backups):
        if not entry.name.startswith("upgrade-") or not entry.is_dir(follow_symlinks=False):
            sys.exit(f"{backups} 含非安装器升级备份，请先核对并移出。")
with open("/proc/self/mountinfo", encoding="utf8", errors="replace") as mounts:
    for line in mounts:
        path = line.split()[4]
        if any(path == d or path.startswith(d + "/") for d in sys.argv[1:]):
            sys.exit("清理目录含挂载点，已中止。请先核对挂载位置。")
PY
}

purge_identity() {
  local name home shell group_id members old_data old_backup
  if [[ -f $purge_state ]]; then
    [[ $(stat -c %u "$purge_state") == 0 && ! -e $unit && ! -e $app && ! -e $conf ]] ||
      die '安装状态有变化，不能继续上次清理。'
    read -r uid gid old_data old_backup < "$purge_state" || die '无法读取清理进度。'
    [[ $uid =~ ^[1-9][0-9]*$ && $gid =~ ^[1-9][0-9]*$ &&
       ( ! -e $data || $(stat -c '%d:%i' "$data") == "$old_data" ) &&
       ( ! -e $backup_dir || $(stat -c '%d:%i' "$backup_dir") == "$old_backup" ) ]] ||
      die '数据或备份目录已被替换，拒绝继续删除。'
    if getent passwd "$user" >/dev/null; then die '同名用户仍存在，请核对专用服务账号。'; fi
  else
    IFS=: read -r name _ uid gid _ home shell < <(getent passwd "$user") || die '找不到专用服务用户。'
    [[ $name == "$user" && $uid =~ ^[1-9][0-9]*$ && $gid =~ ^[1-9][0-9]*$ &&
       $home == "$data" && $shell == /usr/sbin/nologin && $(stat -c %u "$data") == "$uid" ]] ||
      die '服务用户的家目录、登录方式或数据归属不符，已停止清理。'
    getent passwd | awk -F: -v name="$user" -v uid="$uid" -v gid="$gid" \
      '$1 == name {found++} $1 != name && ($3 == uid || $4 == gid) {shared=1} END {exit (found != 1 || shared)}' ||
      die '账号编号或主组被其他用户共用，已停止清理。'
  fi
  if IFS=: read -r name _ group_id members < <(getent group "$user"); then
    [[ $name == "$user" && $group_id == "$gid" && ( -z $members || $members == "$user" ) ]] ||
      die '服务用户组不是独立的专用组，已停止清理。'
  elif [[ ! -f $purge_state ]]; then die '无法核对服务用户组。'; fi
  command -v userdel >/dev/null && command -v groupdel >/dev/null || die '缺少系统账号管理工具。'
}

purge_check_tasks() {
  [[ -e $data/nexus_v2.db || -L $data/nexus_v2.db ]] || return 0
  python3 -I - "$data/nexus_v2.db" <<'PY'
from contextlib import closing
import json, os, shutil, sqlite3, stat, sys, tempfile
from pathlib import Path

def inspect_review_json(raw):
    if raw is None:
        return False, False, False
    text = str(raw).strip()
    if not text:
        return False, False, False
    try:
        data = json.loads(text)
    except ValueError:
        return False, False, True
    if not isinstance(data, dict):
        return False, False, True
    owned = data.get("Owned")
    has_owned = owned is not None and (isinstance(owned, dict) or bool(owned))

    def record_has_open(rec):
        if rec is None:
            return False, False
        if not isinstance(rec, dict):
            return False, True
        manual = rec.get("ManualEndpoint")
        if manual is not None:
            if not isinstance(manual, str):
                return False, True
            if manual.strip():
                return True, False
        claims = rec.get("Claims")
        if claims is not None:
            if not isinstance(claims, list):
                return False, True
            for cl in claims:
                if not isinstance(cl, dict):
                    return False, True
                if cl.get("Resolved") is not True:
                    return True, False
        return False, False

    has_open, malformed = record_has_open(data)
    if malformed:
        return has_owned, has_open, True
    accounts = data.get("Accounts")
    if accounts is not None:
        if not isinstance(accounts, dict):
            return has_owned, has_open, True
        for rec in accounts.values():
            rec_open, rec_bad = record_has_open(rec)
            if rec_bad:
                return has_owned, has_open, True
            if rec_open:
                has_open = True
    return has_owned, has_open, False

src = Path(sys.argv[1])
parent = src.parent
if parent.is_symlink() or not parent.is_dir() or parent.resolve() != parent.absolute():
    sys.exit("数据目录路径异常或为符号链接，未清除数据。")
try:
    dir_fd = os.open(parent, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
except OSError:
    sys.exit("数据目录路径异常或为符号链接，未清除数据。")

def copy_checked_file(name, dest_path):
    fd = os.open(name, os.O_RDONLY | os.O_NOFOLLOW, dir_fd=dir_fd)
    try:
        info = os.fstat(fd)
        if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1:
            sys.exit("数据库文件或伴生文件异常，未清除数据。")
        with os.fdopen(fd, "rb") as src_file:
            fd = -1
            with open(dest_path, "wb") as dst_file:
                shutil.copyfileobj(src_file, dst_file)
        return info
    finally:
        if fd >= 0:
            os.close(fd)

try:
    main_info = os.lstat(src.name, dir_fd=dir_fd)
    if stat.S_ISLNK(main_info.st_mode) or not stat.S_ISREG(main_info.st_mode) or main_info.st_nlink != 1:
        sys.exit("数据库文件异常或为符号链接，未清除数据。")
    side_names = []
    for suffix in ("-wal", "-shm", "-journal"):
        side_name = src.name + suffix
        try:
            side_info = os.lstat(side_name, dir_fd=dir_fd)
        except FileNotFoundError:
            continue
        if stat.S_ISLNK(side_info.st_mode) or not stat.S_ISREG(side_info.st_mode) or side_info.st_nlink != 1:
            sys.exit("数据库伴生文件异常或为符号链接，未清除数据。")
        if suffix != "-shm":
            side_names.append(side_name)
    # 在私有临时副本上读取核查，避免停服后 root 以 umask 077 直开 WAL 库在数据目录留下 root:root 0600 的 -shm。
    with tempfile.TemporaryDirectory() as scratch:
        scratch_dir = Path(scratch)
        copied_main = scratch_dir / src.name
        copied_info = copy_checked_file(src.name, copied_main)
        if (copied_info.st_dev, copied_info.st_ino) != (main_info.st_dev, main_info.st_ino):
            sys.exit("数据库文件在核查期间发生变化，未清除数据。")
        for side_name in side_names:
            try:
                copy_checked_file(side_name, scratch_dir / side_name)
            except FileNotFoundError:
                continue
        after_info = os.lstat(src.name, dir_fd=dir_fd)
        if (after_info.st_dev, after_info.st_ino) != (main_info.st_dev, main_info.st_ino) or after_info.st_nlink != 1:
            sys.exit("数据库文件在核查期间发生变化，未清除数据。")
        try:
            with closing(sqlite3.connect(copied_main.resolve().as_uri() + "?mode=rw", uri=True, timeout=5)) as db:
                for table, states in [
                    ("racer_tasks", ("pending", "queued", "starting", "running")),
                    ("training_jobs", ("pending", "queued", "starting", "running", "preparing", "training", "saving")),
                    ("recipe_deployments", ("pending", "queued", "deploying", "starting", "loading", "downloading", "reloading", "reconfiguring", "stopping")),
                ]:
                    slots = ",".join("?" for _ in states)
                    if db.execute(f"SELECT 1 FROM {table} WHERE status IN ({slots}) LIMIT 1", states).fetchone():
                        sys.exit("存在进行中的抢卡、训练或模型部署任务，未清除数据。")
                racer_fields = {row[1] for row in db.execute("PRAGMA table_info(racer_tasks)")}
                if {"owner_heartbeat_at", "finished_at"} <= racer_fields:
                    if db.execute(
                        "SELECT 1 FROM racer_tasks WHERE status IN ('cancelled','succeeded') AND finished_at IS NULL AND COALESCE(owner_heartbeat_at,'')<>'' LIMIT 1"
                    ).fetchone():
                        sys.exit("存在正在退卡收尾或延迟补查的抢卡任务，未清除数据。")
                if {"review_json", "finished_at"} <= racer_fields:
                    for (review_raw,) in db.execute(
                        "SELECT review_json FROM racer_tasks WHERE finished_at IS NULL"
                    ).fetchall():
                        has_owned, has_open, malformed = inspect_review_json(review_raw)
                        if has_owned:
                            sys.exit("存在待补登记胜卡的抢卡任务，清除账号后可能无法管理计费云卡，未清除数据。")
                        if has_open or malformed:
                            sys.exit("存在含未闭合云端线索或待人工核对端点的抢卡任务，清除账号后可能无法管理计费云卡，未清除数据。")
                if db.execute("""SELECT 1 FROM pool_nodes WHERE mode='live' AND source_type='colab'
                    AND (status IN ('running','warm','orphan') OR (status='stopped' AND COALESCE(verified_stopped,0)=0)) LIMIT 1""").fetchone():
                    sys.exit("仍有在线或待核对的云卡，清除账号后可能无法管理计费。请先在显卡池核对。若已卸载，请选 1 恢复面板。")
        except sqlite3.Error:
            sys.exit("无法安全核对数据库状态，未清除数据。")
finally:
    os.close(dir_fd)
PY
}

purge_preflight() {
  purge_layout
  purge_identity
  if managed; then
    if [[ -e $conf/ip-https ]]; then check_ip_files; fi
    [[ -f $unit && ! -L $unit && $(systemctl show -p FragmentPath --value "$service") == "$unit" &&
       $(systemctl show -p User --value "$service") == "$user" &&
       $(systemctl show -p ExecStart --value "$service") == *"path=$app/colab-nexus ;"* &&
       -L $menu_cmd && $(readlink "$menu_cmd") == "$app/install.sh" ]] &&
      grep -Fxq "User=$user" "$unit" && grep -Fxq "ExecStart=$app/colab-nexus serve" "$unit" ||
      die '无法确认服务归属，拒绝卸载。'
  else
    [[ ! -e $conf && ! -e $unit && ! -L $unit && ! -e $menu_cmd && ! -L $menu_cmd &&
       $(systemctl show -p LoadState --value "$service") == not-found ]] &&
      { [[ ! -e $app && ! -L $app ]] || purge_retained_app check; } ||
      die '发现非本安装器管理的程序、配置或服务，拒绝清理。'
  fi
  purge_check_tasks
}

purge_install() {
  local uid gid backup_id=none
  purge_preview
  purge_preflight
  confirm_purge
  # 等待用户确认期间任务或目录可能变化，在停服前、清理前分别复查。
  purge_preflight
  if managed; then remove_install; fi
  purge_preflight
  if [[ -d $app ]]; then
    purge_retained_app clean || die "目录 $app 仍有未知文件，已保留数据。"
  fi
  [[ ! -e $update_run && ! -e $update_state && ! -e $update_unit.service &&
     ! -e $update_unit.path && ! -e $update_tmpfiles ]] || die '更新服务仍有遗留文件，请先核对，数据未清除。'
  # 不用 userdel -r，避免跟随用户家目录或一并删除其它位置的文件。
  if [[ ! -f $purge_state ]]; then
    if [[ -d $backup_dir ]]; then backup_id=$(stat -c '%d:%i' "$backup_dir"); fi
    (set -C; printf '%s %s %s %s\n' "$uid" "$gid" "$(stat -c '%d:%i' "$data")" "$backup_id" > "$purge_state")
    if ! userdel "$user"; then
      if getent passwd "$user" >/dev/null; then rm -f -- "$purge_state"; fi
      die '移除专用服务用户失败，已保留数据及备份。请检查仍在运行的进程。'
    fi
  fi
  purge_identity
  if getent group "$user" >/dev/null; then groupdel "$user" || die '专用组清理失败，请核对后重新打开菜单选 7。'; fi
  rm -rf --one-file-system -- "$data" "$backup_dir"
  rm -f -- "$purge_state" "$retained_mode" "$retained_marker"
  say '彻底卸载完成。数据库、账号数据及本机升级备份已清除。'
  say '重新安装时请运行项目首页的短命令。'
}

remove_install() {
  require_managed
  if [[ -e $conf/ip-https ]]; then check_ip_files; fi
  if [[ -f $data/nexus_v2.db ]]; then check_database; fi
  local dir
  # 卸载前核验子目录无符号链接且不含绑定挂载点，避免 rm -rf 误删外部目录。
  python3 -I - "$app" <<'PY' || die '检测到应用子目录为符号链接或包含挂载点，已中止卸载。'
import os, pathlib, sys
app_root = pathlib.Path(sys.argv[1])
targets = [app_root / name for name in ("cli", "cli-bootstrap", "python")]
mounts = set()
try:
    with open("/proc/self/mountinfo", encoding="utf-8", errors="replace") as f:
        for line in f:
            parts = line.split()
            if len(parts) >= 5:
                mounts.add(parts[4].replace("\\040", " "))
except OSError:
    pass
for target in targets:
    if os.path.islink(target):
        sys.exit(1)
    if target.exists():
        real = os.path.realpath(target)
        for m in mounts:
            if m == real or m.startswith(real.rstrip("/") + "/"):
                sys.exit(1)
PY
  systemctl disable --now "$service"
  disable_panel_updates
  if [[ $action == purge ]]; then
    [[ $(systemctl show -p ActiveState --value "$service") == inactive ]] || die '服务没有完全停止，已保留数据。'
    purge_check_tasks
  fi
  if [[ -n $(saved domain) ]]; then proxy_transaction remove; fi
  printf '%s\n' "$(saved mode)" > "$retained_mode"
  if [[ -e $conf/ip-https ]]; then remove_ip_files; fi
  rm -f "$unit"; systemctl daemon-reload
  if [[ -L $menu_cmd && $(readlink "$menu_cmd") == "$app/install.sh" ]]; then rm -f "$menu_cmd"; fi
  for dir in "$app/cli" "$app/cli-bootstrap" "$app/python"; do rm -rf --one-file-system -- "$dir"; done
  rm -f "$app/colab-nexus" "$app/colab-nexus.new" "$app/colab-nexus.recovery" "$app/install.sh" "$app/install.sh.new" "$app/.upgrade-final-snapshot" "$app/.upgrade-final-snapshot.new"
  if [[ $action == purge && -d $app ]]; then
    purge_retained_app clean || say "目录 $app 含其他文件，已保留。"
  else
    rmdir "$app" 2>/dev/null || say "目录 $app 含其他文件，已保留。"
  fi
  rm -f "$conf"/{managed,port,mode,repo,tag,domain}
  rmdir "$conf" || say "目录 $conf 含其他文件，已保留。"
  if [[ $action != purge ]]; then
    say "服务已卸载。原数据保留在 $data，同机重装会重新使用。"
    say '如需彻底清理，请用首页短命令重新打开菜单，选择 7。'
  fi
}
case "$action" in
  install)
    if [[ -n $public_ip ]] && managed; then die '检测到已安装的面板，原访问范围不变。请重新打开菜单选 8。'; fi
    fresh_install
    sync_panel_updates
    if [[ -n $domain ]]; then
      if ((interactive)); then
        say "正在为 $domain 配置 HTTPS。若未能签发，检查 DNS 和 TCP 80、443 后，在 colab-fleet 菜单选 2 重试。"
        if ((with_cli)); then say '如绑定中断，可在菜单选 5 单独安装官方 CLI。'; fi
      fi
      bind_domain
    elif [[ -n $public_ip ]]; then
      say '正在配置公网 IP 入口。若中断，请在菜单选 8 重试，选 5 补装官方 CLI。'
      enable_ip
    fi
    cli_result=0
    if ((with_cli)); then
      say '面板已可用。官方 CLI 可独立重试：sudo colab-fleet --install-cli'
      if ((interactive)); then
        # 让 CLI 独立失败后仍能显示面板地址，同时保留其内部的 errexit 和最终退出码。
        set +e
        (set -e; install_cli)
        cli_result=$?
        set -e
      else
        install_cli
      fi
    elif [[ $mode == live && ! -x $app/cli/bin/colab ]]; then
      say '使用自有主机可直接进入「显卡池」。要添加 Google 账号，请先联网运行 sudo colab-fleet --install-cli。'
    fi
    if ((interactive)); then
      say ''
      say '星穹算力台 · 面板已安装'
      if ((https_verified)); then
        say "面板访问地址：https://$domain"
      elif [[ -n $public_ip || -f $conf/ip-https ]]; then
        (ip_hint) || say '公网入口尚未通过核对，请选 9 检查证书。'
      elif [[ -z $domain && -n $(saved domain) ]]; then
        say "已配置域名：https://$(saved domain)"
      else
        if [[ -n $domain ]]; then say "域名 $domain 尚未验证 HTTPS，暂时请用 SSH 转发。"; fi
        access_hint
      fi
      say '管理菜单：colab-fleet（普通用户运行 sudo colab-fleet）。选 2 绑定域名，选 3 查看状态，选 8 管理公网 IP，选 9 申请正式证书。'
      if ((cli_result)); then
        say '官方 CLI 未安装完成，面板仍可访问。恢复网络后请在菜单选 5 重试。'
        exit "$cli_result"
      fi
    fi;;
  bind) bind_domain;; upgrade) upgrade; sync_panel_updates;; install-cli) base_tools; install_cli;; remove) remove_install;;
  purge) purge_install;;
  ip-enable) enable_ip; ip_hint;;
  ip-disable) disable_ip;;
  ip-certificate) activate_ip_certificate; ip_hint;;
  renew-ip-certificate) renew_ip_certificate;;
  enable-panel-updates) enable_panel_updates; say '面板更新服务已启用。';;
  sync-panel-updates) require_managed; sync_panel_updates;;
  process-panel-update) process_panel_update;;
  finish-panel-update)
    if [[ ${SERVICE_RESULT:-success} != success && -d $update_state && ( -e $update_run/inbox/request || -L $update_run/inbox/request ) ]]; then
      finish_req=$(read_update_request || true)
      if ! python3 -I - "$update_state/status.json" "$finish_req" <<'PY'
import json, pathlib, sys
status_file, req_tag = pathlib.Path(sys.argv[1]), sys.argv[2]
try:
    rec = json.loads(status_file.read_text(encoding="utf-8"))
except (OSError, ValueError):
    sys.exit(1)
sys.exit(0 if rec.get("status") == "succeeded" and (not req_tag or rec.get("tag") == req_tag) else 1)
PY
      then
        update_result failed "$finish_req" '更新进程已中断。请检查服务状态及更新日志后重试。'
      fi
      consume_update_request
    fi;;
  reload-certificate) reload_certificate;;
  status) require_managed; say "版本 $(saved tag)，回环端口 $port，初装模式 $mode，域名 $(saved domain)"
          systemctl is-active "$service" && health "$(saved tag)" || service_not_ready; say '本地服务就绪。'
          if [[ -f $conf/ip-https ]]; then (ip_hint) || say '公网入口尚未通过核对，请选 9 检查证书。'; fi
          if ((interactive)); then
            if [[ -n $(saved domain) ]]; then say "已配置域名：https://$(saved domain)"
            elif [[ ! -f $conf/ip-https ]]; then access_hint; fi
          fi
          if [[ -f $conf/nginx-site ]] && ! nginx_certificate_loaded "$(saved domain)"; then
            say '在线证书与磁盘证书未通过核对。可运行 sudo colab-fleet --reload-certificate 诊断并加载新证。'
          fi;;
esac
