#!/usr/bin/env bash
# 通过伪终端运行真实菜单，隔离目录替代系统路径。命令行入口只接触本地脚本。
set -euo pipefail
root=$(cd "$(dirname "$0")/../.." && pwd)
src=$(realpath "${1:-$root/install.sh}")
doc=$(realpath "${2:-$root/README.md}")
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
sed -e "s|^conf=.*|conf=$work/config|" -e "s|^data=.*|data=$work/data|" -e "s|^app=.*|app=$work/app|" \
    -e "s|^retained_marker=.*|retained_marker=$work/retained|" \
    -e "s|^retained_mode=.*|retained_mode=$work/old-mode|" "$src" > "$work/menu.sh"
cd "$work"
failures=0
check() {
  if "$@"; then echo "通过 $1"; else echo "失败 $1" >&2; failures=$((failures+1)); fi
}
plan() {
  local answers=$1
  shift
  printf '%s' "$answers" | timeout 8 script -qec "bash ./menu.sh --dry-run $*" /dev/null >output
}
entry=$(awk '/^## 安装到 VPS/{vps=1;next} vps && /^```bash$/{getline;print;exit}' "$doc")
readme_entry() {
  [[ $entry == 'curl -fsSL https://github.com/yys9253462-gif/colab-fleet/raw/main/i | bash' && -s $root/i ]] &&
    grep -Fq 'https://github.com/yys9253462-gif/colab-fleet/releases' "$root/i" &&
    grep -Fq 'SHA256SUMS.txt' "$root/i" &&
    grep -Fq 'sha256sum --check' "$root/i" &&
    ! grep -Fq 'releases/latest/download/install.sh' "$root/i"
}
short_entry() (
  # 只执行经过上面固定字符串校验的命令，模拟标签锁定、摘要校验与 sudo 启动，不修改系统。
  readme_entry || exit 1
  export root work
  mkdir bin
  cat >bin/curl <<'FAKE'
#!/bin/bash
set -eu
if [[ $* == '-fsSL https://github.com/yys9253462-gif/colab-fleet/raw/main/i' ]]; then
  if [[ -f cutoff ]]; then head -n -1 "$root/i"; exit 18; fi
  cat "$root/i"
  exit
fi
if [[ $* == *'--head'* && $* == *'https://github.com/yys9253462-gif/colab-fleet/releases/latest'* ]]; then
  printf '302 https://github.com/yys9253462-gif/colab-fleet/releases/tag/v2.2.74'
  exit
fi
url=''
out=''
while [[ $# -gt 0 ]]; do
  if [[ $1 == -o ]]; then
    out=$2
    shift 2
    continue
  fi
  if [[ $1 == https://* ]]; then url=$1; fi
  shift
done
[[ -n $out && $out == /tmp/colab-fleet.*/* ]]
tmp_dir=$(dirname "$out")
printf '%s\n' "$tmp_dir" >target_dir
payload=$'[[ -t 0 ]] || exit 9\necho entered >>calls\nexec bash "$work/menu.sh" --dry-run\n'
if [[ $url == 'https://github.com/yys9253462-gif/colab-fleet/releases/download/v2.2.74/SHA256SUMS.txt' ]]; then
  sum=$(printf '%s' "$payload" | sha256sum | awk '{print $1}')
  if [[ -f tamper ]]; then
    sum='0000000000000000000000000000000000000000000000000000000000000000'
  fi
  printf '%s  install.sh\n' "$sum" >"$out"
  exit
fi
[[ $url == 'https://github.com/yys9253462-gif/colab-fleet/releases/download/v2.2.74/install.sh' ]]
printf '%s' "$payload" >"$out"
[[ ! -f interrupt ]] || exit 18
FAKE
  cat >bin/sudo <<'FAKE'
#!/bin/bash
dir=$(<target_dir)
[[ $# == 6 && $1 == bash && $2 == "$dir/install.sh" && $3 == --repo && $4 == yys9253462-gif/colab-fleet && $5 == --tag && $6 == v2.2.74 ]] || exit 8
exec bash "$2"
FAKE
  chmod 700 bin/curl bin/sudo
  export PATH="$work/bin:/usr/bin:/bin"
  printf '1\ny\npanel.example.test\n\n\n' | timeout 8 script -qec "$entry" /dev/null >output || exit 1
  grep -q '操作 install.*域名 panel.example.test' output && [[ ! -e $(<target_dir) ]] || exit 1
  touch tamper
  if timeout 8 script -qec "$entry" /dev/null </dev/null >output; then exit 1; fi
  [[ ! -e $(<target_dir) ]] || exit 1
  rm -f tamper
  touch interrupt
  if timeout 8 script -qec "$entry" /dev/null </dev/null >output; then exit 1; fi
  [[ ! -e $(<target_dir) ]] || exit 1
  touch cutoff
  if timeout 8 script -qec "$entry" /dev/null </dev/null >output; then exit 1; fi
  [[ $(wc -l <calls) == 1 ]]
)
fresh_https() {
  plan $'1\ny\nPanel.Example.test\n\n\n' &&
    grep -q '是否.*绑定域名.*HTTPS' output && grep -q '80.*443' output &&
    grep -q '操作 install.*回环端口 auto.*模式 live.*域名 panel.example.test' output &&
    grep -q '安装官方 Colab CLI' output
}
fresh_private() {
  plan $'1\nn\nn\n18080\nn\n' &&
    grep -q '操作 install.*回环端口 18080.*域名 无' output && grep -q '跳过官方 Colab CLI' output
}
fresh_ip_defaults() {
  plan $'\n\n\n8.8.8.8\n\n\n\n\n' && grep -q '是否.*绑定域名' output &&
    grep -q '计划申请.*Let.s Encrypt.*自动续期' output && grep -q '验证方式：自动' output &&
    grep -Fq 'https://8.8.8.8:8443' output &&
    grep -q '操作 install.*域名 无' output && grep -q '安装官方 Colab CLI' output
}
multiple_interfaces() (
  unset SSH_CONNECTION
  mkdir -p "$work/interfaces"
  printf '#!/bin/bash\necho "1: eth0 inet 10.2.3.4/24"\necho "2: eth1 inet 8.8.8.8/24"\n' > "$work/interfaces/ip"
  chmod 700 "$work/interfaces/ip"
  export PATH="$work/interfaces:/usr/bin:/bin"
  plan $'1\nn\ny\n\n\n\n\n\n' && grep -Fq 'https://8.8.8.8:8443' output
)
retry_ip_inputs() {
  plan $'1\nn\ny\nbad/name\n127.0.0.1\n192.168.1.2\n8.8.8.8\n65536\n9443\nn\n18080\nn\n' &&
    grep -q '计划使用自签名证书' output &&
    grep -Fq 'https://8.8.8.8:9443' output &&
    grep -q '操作 install.*回环端口 18080.*域名 无' output && grep -q '跳过官方 Colab CLI' output
}
retry_inputs() {
  plan $'1\nmaybe\n是\nbad/name\nhttps://Panel.Example.test/\n0\n8766\n错\n否\n' &&
    grep -q '操作 install.*回环端口 8766.*域名 panel.example.test' output &&
    grep -q '跳过官方 Colab CLI' output
}
preset() {
  plan $'1\nn\n' --domain panel.example.test --port auto &&
    ! grep -q '是否.*绑定域名' output && grep -q '跳过官方 Colab CLI' output
}
unattended() {
  bash ./menu.sh --dry-run --install --without-cli --port 18080 </dev/null >output &&
    grep -q '操作 install.*回环端口 18080.*域名 无' output && ! grep -q '请选择' output &&
    ! grep -q 'https://.*:8443' output &&
    ! bash ./menu.sh --dry-run --bind-domain 'bad/name' </dev/null >output 2>&1
}
existing() {
  mkdir -p config
  echo '星穹算力台 VPS 安装器 1' >config/managed
  echo 18880 >config/port
  echo live >config/mode
  echo existing.example.test >config/domain
  plan $'2\nbad/path\nNext.Example.test\n' &&
    grep -q '操作 bind.*回环端口 18880.*域名 next.example.test' output &&
    plan $'2\n\n' && grep -q '操作 bind.*域名 existing.example.test' output &&
    plan $'\n' && grep -q '操作 status' output
}
existing_ip() {
  plan $'8\n\n' && ! grep -q '操作 ip-enable' output &&
    plan $'8\ny\n8.8.8.8\n\ny\n' && grep -q '操作 ip-enable' output &&
    grep -q '计划申请.*自动续期' output && grep -q '验证方式：自动' output &&
    grep -Fq 'https://8.8.8.8:8443' output &&
    echo '8.8.8.8 8443' >config/ip-https &&
    plan $'9\nn\n' && grep -q '已取消' output && ! grep -q '操作 ip-certificate' output &&
    plan $'9\ny\n\n' && grep -q '操作 ip-certificate' output && grep -q '验证方式：自动' output &&
    ! bash ./menu.sh --dry-run --ip-certificate </dev/null >output 2>&1 &&
    bash ./menu.sh --dry-run --ip-certificate --agree-tos </dev/null >output &&
    grep -q '操作 ip-certificate' output &&
    plan $'8\n\n' && ! grep -q '操作 ip-disable' output &&
    plan $'8\ny\n' && grep -q '操作 ip-disable' output &&
    plan $'1\n' && grep -q '操作 install.*回环端口 18880' output &&
    plan $'4\n' && grep -q '操作 upgrade.*回环端口 18880' output
}
ip_validation_menu() {
  plan $'9\ny\n2\n' && grep -q '验证方式：HTTP-01' output &&
    plan $'9\ny\n3\n' && grep -q '验证方式：TLS-ALPN-01' output &&
    plan $'9\ny\n4\n/var/www/example\n' && grep -q '验证方式：网站目录' output &&
    plan $'9\ny\n4\n0\n' && ! grep -q '操作 ip-certificate' output &&
    plan $'9\ny\n0\n' && ! grep -q '操作 ip-certificate' output
}
ip_auto_busy_http() (
  mkdir "$work/ports"
  cat >"$work/ports/ss" <<'FAKE'
#!/bin/bash
if [[ $* == *"sport = :80" ]]; then echo 'LISTEN 0 128 127.0.0.1:80'; fi
FAKE
  chmod 700 "$work/ports/ss"
  export PATH="$work/ports:/usr/bin:/bin"
  plan $'9\ny\n\n' && grep -q 'TCP 80 已有监听' output &&
    grep -q 'TCP 443 本机未发现监听' output &&
    grep -q '验证方式：自动.*80.*443' output
)
ip_auto_both_busy() (
  mkdir -p "$work/busy"
  printf '#!/bin/bash\necho LISTEN\n' >"$work/busy/ss"
  chmod 700 "$work/busy/ss"
  export PATH="$work/busy:/usr/bin:/bin"
  plan $'9\ny\n\n' &&
    grep -q 'TCP 80 已有监听' output && grep -q 'TCP 443 已有监听' output &&
    grep -q '验证方式：自动.*自动识别.*网站' output &&
    ! grep -q '网站根目录（例如' output &&
    plan $'9\ny\n5\n' && grep -q '验证方式：自动复用' output &&
    ! grep -q '网站根目录（例如' output
)
ip_validation_cli() {
  local cmd=(bash ./menu.sh --dry-run --ip-certificate --agree-tos)
  "${cmd[@]}" --ip-validation auto </dev/null >output && grep -q '验证方式：自动' output &&
    "${cmd[@]}" --ip-validation reuse </dev/null >output && grep -q '验证方式：自动复用' output &&
    "${cmd[@]}" --ip-validation caddy </dev/null >output && grep -q '验证方式：Caddy' output &&
    "${cmd[@]}" --ip-validation http </dev/null >output && grep -q '验证方式：HTTP-01' output &&
    "${cmd[@]}" --ip-validation alpn </dev/null >output && grep -q '验证方式：TLS-ALPN-01' output &&
    "${cmd[@]}" --ip-validation webroot --ip-webroot /var/www/example </dev/null >output &&
    grep -q '验证方式：网站目录' output &&
    "${cmd[@]}" --ip-validation relay --ip-relay-listen 127.0.0.1:18080 </dev/null >output &&
    grep -q '验证方式：反代转发协作' output &&
    "${cmd[@]}" --ip-validation relay --ip-relay-listen 172.18.0.1:18080 </dev/null >output &&
    grep -q '172.18.0.1:18080' output
}
ip_validation_invalid() {
  local cmd=(bash ./menu.sh --dry-run --ip-certificate --agree-tos)
  ! "${cmd[@]}" --ip-validation other </dev/null >output 2>&1 &&
    ! "${cmd[@]}" --ip-validation webroot </dev/null >output 2>&1 &&
    ! "${cmd[@]}" --ip-validation webroot --ip-webroot relative </dev/null >output 2>&1 &&
    ! "${cmd[@]}" --ip-validation alpn --ip-webroot /var/www/example </dev/null >output 2>&1 &&
    ! "${cmd[@]}" --ip-validation webroot --ip-webroot /tmp/example </dev/null >output 2>&1 &&
    ! "${cmd[@]}" --ip-validation webroot --ip-webroot /var/www/../etc </dev/null >output 2>&1 &&
    ! "${cmd[@]}" --ip-validation webroot --ip-webroot $'/var/www/example\nother' </dev/null >output 2>&1 &&
    ! "${cmd[@]}" --ip-validation relay </dev/null >output 2>&1 &&
    ! "${cmd[@]}" --ip-validation relay --ip-relay-listen 0.0.0.0:18080 </dev/null >output 2>&1 &&
    ! "${cmd[@]}" --ip-validation relay --ip-relay-listen 8.8.8.8:18080 </dev/null >output 2>&1 &&
    ! "${cmd[@]}" --ip-validation relay --ip-relay-listen 127.0.0.1:80 </dev/null >output 2>&1 &&
    ! "${cmd[@]}" --ip-validation relay --ip-relay-listen 127.0.0.08:18080 </dev/null >output 2>&1 &&
    ! "${cmd[@]}" --ip-validation relay --ip-relay-listen 127.0.0.010:18080 </dev/null >output 2>&1 &&
    ! "${cmd[@]}" --ip-validation caddy --ip-relay-listen 127.0.0.1:18080 </dev/null >output 2>&1 &&
    ! bash ./menu.sh --dry-run --install --ip-validation auto </dev/null >output 2>&1
}
ip_validation_existing() (
  mkdir -p "$work/app/ip-https"
  trap 'rm -f config/ip-validation "$work/app/ip-https/auto-renew"' EXIT
  echo '8.8.8.8' >"$work/app/ip-https/auto-renew"
  echo alpn >config/ip-validation
  plan $'9\n\n' && grep -q '操作 ip-certificate' output &&
    grep -q '验证方式：TLS-ALPN-01' output || exit 1
  echo caddy >config/ip-validation
  plan $'9\n\n' && grep -q '操作 ip-certificate' output &&
    grep -q '验证方式：Caddy' output || exit 1
  plan $'9\n7\n' && grep -q '操作 ip-certificate' output &&
    grep -q '验证方式：Caddy' output || exit 1
  printf 'webroot\n/var/www/example\n' >config/ip-validation
  plan $'9\n\n\n' && grep -q '验证方式：网站目录 /var/www/example' output || exit 1
  bash ./menu.sh --dry-run --renew-ip-certificate </dev/null >output &&
    grep -q '验证方式：网站目录 /var/www/example' output || exit 1
  printf 'relay\n172.18.0.1:18080\n' >config/ip-validation
  plan $'9\n\n\n\n' && grep -q '验证方式：反代转发协作（临时监听 172.18.0.1:18080' output &&
    grep -Fq 'http://8.8.8.8 {' output && grep -Fq 'server_name 8.8.8.8;' output &&
    ! grep -Fq '你的公网IP' output && grep -Fq '配置完宿主机/容器反代后按回车开始预检' output || exit 1
  bash ./menu.sh --dry-run --renew-ip-certificate </dev/null >output &&
    grep -q '验证方式：反代转发协作（临时监听 172.18.0.1:18080' output || exit 1
  echo 'invalid' >config/ip-validation
  if bash ./menu.sh --dry-run --renew-ip-certificate </dev/null >output 2>&1; then exit 1; fi
  plan $'9\n1\n' && grep -q '验证方式：自动' output || exit 1
  rm -f config/ip-validation
  plan $'9\n\n' && grep -q '验证方式：自动' output
)
ip_relay_menu_guide_and_pause() {
  # 菜单 9 选 [6] 须先加载已保存公网 IP（不退化为占位符），打印配置指引后暂停等待确认，输 0 取消。
  plan $'9\ny\n6\n127.0.0.1:18080\n0\n' &&
    grep -Fq 'http://8.8.8.8 {' output && grep -Fq 'server_name 8.8.8.8;' output &&
    ! grep -Fq '你的公网IP' output &&
    grep -Fq '配置完宿主机/容器反代后按回车开始预检' output &&
    grep -Fq '已取消，原设置不变' output &&
    ! grep -q '操作 ip-certificate' output &&
    plan $'9\ny\n6\n172.18.0.1:18080\n\n' &&
    grep -Fq 'http://8.8.8.8 {' output && grep -Fq 'server_name 8.8.8.8;' output &&
    grep -Fq '配置完宿主机/容器反代后按回车开始预检' output &&
    grep -q '操作 ip-certificate' output &&
    grep -q '验证方式：反代转发协作（临时监听 172.18.0.1:18080' output
}
ip_relay_suggest_exact_public_ip() (
  # 使用真实 Unix 套接字与离线假 docker，验证精确公网 IP 映射容器命中网桥网关且点号/边界不误匹配。
  mkdir -p "$work/docker-bin"
  python3 - "$work/docker.sock" <<'PY'
import os, socket, sys
p = sys.argv[1]
if os.path.exists(p):
    os.unlink(p)
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
s.bind(p)
PY
  cat >"$work/docker-bin/docker" <<'FAKE'
#!/bin/bash
# 核验 suggest_relay_listen 隔离了继承的远程 DOCKER_HOST/DOCKER_CONTEXT 并锁定本机套接字。
[[ ${DOCKER_HOST:-} == "unix://$docker_sock" && -z ${DOCKER_CONTEXT:-} && ${DOCKER_CONFIG:-} == /proc/self ]] || exit 91
if [[ $1 == ps ]]; then
  cat "$work/docker-ps.out"
elif [[ $1 == inspect ]]; then
  cid=${@: -1}
  case "$cid" in
    cid_wrong_prefix) echo '172.19.0.1';;
    cid_wrong_dot) echo '172.20.0.1';;
    cid_udp_only) echo '172.21.0.1';;
    cid_exact) echo '172.22.0.1';;
    cid_comma) echo '172.23.0.1';;
  esac
fi
FAKE
  chmod 700 "$work/docker-bin/docker"
  export work
  export PATH="$work/docker-bin:/usr/bin:/bin"
  export docker_sock="$work/docker.sock"
  export DOCKER_HOST='tcp://203.0.113.99:2375'
  export DOCKER_CONTEXT='remote-untrusted'
  cat >"$work/docker-ps.out" <<'EOF'
cid_wrong_prefix 18.8.8.8:80->80/tcp
cid_wrong_dot 8x8x8x8:80->80/tcp
cid_udp_only 0.0.0.0:80->80/udp, 8.8.8.8:80->80/udp
cid_exact 8.8.8.8:80->80/tcp
EOF
  plan $'9\ny\n6\n\n\n' &&
    grep -q '验证方式：反代转发协作（临时监听 172.22.0.1:18080' output &&
    grep -Fq 'http://8.8.8.8 {' output || exit 1
  cat >"$work/docker-ps.out" <<'EOF'
cid_wrong_prefix 18.8.8.8:80->80/tcp
cid_wrong_dot 8x8x8x8:80->80/tcp
cid_udp_only 0.0.0.0:80->80/udp, 8.8.8.8:80->80/udp
EOF
  plan $'9\ny\n6\n\n\n' &&
    grep -q '验证方式：反代转发协作（临时监听 127.0.0.1:18080' output || exit 1
  cat >"$work/docker-ps.out" <<'EOF'
cid_wrong_prefix 18.8.8.8:80->80/tcp
cid_wrong_dot 8x8x8x8:80->80/tcp
cid_comma 0.0.0.0:443->443/tcp, 8.8.8.8:80->80/tcp
EOF
  plan $'9\ny\n6\n\n\n' &&
    grep -q '验证方式：反代转发协作（临时监听 172.23.0.1:18080' output || exit 1
  cat >"$work/docker-ps.out" <<'EOF'
cid_wrong_prefix 18.8.8.8:80->80/tcp
cid_wrong_dot 8x8x8x8:80->80/tcp
EOF
  plan $'9\ny\n6\n\n\n' &&
    grep -q '验证方式：反代转发协作（临时监听 127.0.0.1:18080' output
)
ip_settings_no_trailing_newline() (
  # 兼容手工编辑后缺少尾换行的单行 ip-https 配置，并拒绝多行配置。
  source <(sed -n '/^public_ipv4() {$/,/^}$/p; /^read_ip_settings() {$/,/^}$/p; /^valid_port() /p' "$src")
  conf="$work/ip-https-test"
  mkdir -p "$conf"
  printf '8.8.8.8 8443' >"$conf/ip-https"
  read_ip_settings && [[ $public_ip == 8.8.8.8 && $public_port == 8443 ]] || exit 1
  printf '8.8.8.8 8443\nextra-line\n' >"$conf/ip-https"
  ! read_ip_settings || exit 1
  : >"$conf/ip-https"
  ! read_ip_settings
)
check readme_entry
require_root_before_config() {
  if ((EUID==0));then return; fi
  ! bash ./menu.sh --renew-ip-certificate </dev/null >output 2>&1 && grep -q 'sudo' output
}
check require_root_before_config
ip_manual_rejects_unsafe_roots() (
  source <(sed -n '/^# IP_METHOD_BEGIN$/,/^# IP_METHOD_END$/p' "$src")
  for root in /var/log/nginx /var/lib/site /srv/site/.well-known /srv/test/.git /bin /home /var/tmp/test; do
    if ip_webroot_allowed "$root"; then echo "误接受 $root";exit 1;fi
  done
  ip_webroot_allowed /srv/web/public
)
check ip_manual_rejects_unsafe_roots
check short_entry
check fresh_https
check fresh_private
check fresh_ip_defaults
check multiple_interfaces
check retry_ip_inputs
check retry_inputs
check preset
check unattended
check existing
check existing_ip
echo '8.8.8.8 8443' >config/ip-https
check ip_validation_menu
check ip_auto_busy_http
check ip_auto_both_busy
check ip_validation_cli
check ip_validation_invalid
check ip_validation_existing
check ip_relay_menu_guide_and_pause
check ip_relay_suggest_exact_public_ip
check ip_settings_no_trailing_newline

# 使用原菜单、操作分派、域名绑定函数，隔离 systemd、证书服务及管理员设置。
mkdir -p test
{
  sed -e 's|^conf=.*|conf=$PWD/config|' -e '/^if ((!dry && EUID != 0)); then$/,/^fi$/d' -e '/^\[\[ \$EUID == 0 \]\]/,$d' menu.sh
  sed -n '/^access_hint() {$/,/^}$/p; /^bind_domain() {$/,/^}$/p' menu.sh
  cat <<'MOCK'
tmp=$PWD
fresh_install() { echo install >>events; port=19687; tag=v9.9.9; }
sync_panel_updates() { :; }
install_cli() { echo cli >>events; echo 'CLI 日志的最后一行'; if [[ $scenario == broken-cli ]]; then die '测试安装中断'; fi; }
base_tools() { :; }
health() { return 0; }
require_managed() { :; }
ensure_admin() { echo admin >>events; [[ $scenario != no-admin ]]; }
enable_ip() { echo "ip $public_ip $public_port" >>events; }
ip_hint() { if [[ $scenario == bad-hint ]]; then die "验证不可用"; fi; echo "https://$public_ip:$public_port"; }
proxy_transaction() { echo "proxy $1 $domain" >>events; }
curl() {
  [[ $* == *"https://$domain/api/ready"* && $scenario != pending ]] || return 1
  echo '{"ready":true}' > "$tmp/public.json"
}
MOCK
  sed -n '/^case "\$action" in$/,$p' menu.sh
} >test/dispatch.sh
grep -q '^case "\$action" in$' test/dispatch.sh
! grep -q 'systemctl enable' test/dispatch.sh || exit 1
run_install() {
  local answers=$1
  export scenario=$2
  : >events
  printf '%s' "$answers" | timeout 8 script -qec 'bash ./dispatch.sh' /dev/null >output
}
summary_https() {
  run_install $'1\ny\npanel.example.test\n\n\n' ok &&
    grep -qx 'proxy add panel.example.test' events &&
    grep -qx cli events && grep -B1 '^proxy ' events |grep -q admin &&
    sed -n '/CLI 日志的最后一行/,$p' output |grep -q 'https://panel.example.test' &&
    tail -n 6 output|grep -q 'colab-fleet'
}
summary_private() {
  run_install $'1\n\nn\n\n\n' ok &&
    ! grep -Eq '^(proxy|ip) ' events && tail -n 8 output|grep -q '127.0.0.1:19687' &&
    tail -n 8 output|grep -q 'colab-fleet'
}
summary_ip() {
  run_install $'1\n\n\n8.8.8.8\n\n\n\n\n' ok &&
    grep -qx 'ip 8.8.8.8 8443' events && ! grep -q '^proxy ' events &&
    grep -qx cli events &&
    sed -n '/CLI 日志的最后一行/,$p' output |grep -Fq 'https://8.8.8.8:8443'
}
summary_unready() {
  run_install $'1\nn\ny\n8.8.8.8\n\nn\n\n\n' bad-hint && grep -Fq '管理菜单：colab-fleet' output && grep -q '选 9' output
}
pending_certificate() {
  run_install $'1\ny\npanel.example.test\n\n\n' pending &&
    grep -q '尚未验证 HTTPS' output && ! grep -q '面板访问地址.*https' output &&
    tail -n 8 output|grep -q '127.0.0.1:19687'
}
cli_interrupted() {
  ! run_install $'1\ny\npanel.example.test\n\n\n' broken-cli &&
    grep -qx 'proxy add panel.example.test' events &&
    tail -n 6 output |grep -q 'https://panel.example.test' &&
    tail -n 6 output |grep -q '菜单.*5'
}
admin_required() {
  ! run_install $'1\ny\npanel.example.test\n\n\n' no-admin &&
    grep -qx admin events && ! grep -q '^proxy ' events && grep -q '公网入口尚未启用' output
}
cd test
check summary_https
check summary_private
check summary_ip
check summary_unready
check pending_certificate
check cli_interrupted
check admin_required
(( failures == 0 ))
