#!/usr/bin/env bash
# 非 root、只绑定回环。使用临时面板和真实安装器函数，模拟 systemd，不触碰宿主服务。
set -euo pipefail
umask 077
[[ $EUID != 0 ]] || { echo '请以普通用户运行此测试'; exit 1; }
src=$(realpath "$1")
binary=$(realpath "$2")
work=$(mktemp -d)
pid=''
stop_fixture() {
  if [[ -n $pid ]]; then kill "$pid" 2>/dev/null || true; wait "$pid" || true; pid=''; fi
}
finish() { stop_fixture; rm -rf -- "$work"; }
trap finish EXIT
cd "$work"
export HOME="$work"
app=$work/app conf=$work/config data=$work/data tmp=$work/tmp
user=$(id -gn)
unit=$work/test.service service=test.service action=ip-enable
ip_dir=$app/ip-https ip_unit=$unit.d/60-colab-fleet-ip.conf
ip_ca_bundle=/etc/ssl/certs/ca-certificates.crt
ip_rollback=0 rollback_nginx=0 rollback_proxy=0 preserve_tmp=1
mkdir "$app" "$conf" "$data" "$tmp"
cp "$src" "$app/install.sh"
cp "$binary" "$app/colab-nexus"
chmod 700 "$app/colab-nexus"
marker='测试安装'
echo "$marker" >"$conf/managed"
echo fixture.test >"$conf/domain"
read -r port public_port < <(python3 -I - <<'PY'
import socket
a,b=socket.socket(),socket.socket()
for s in a,b:
    s.bind(("127.0.0.1",0))
print(a.getsockname()[1],b.getsockname()[1])
PY
)
echo "$port" >"$conf/port"
public_ip=8.8.8.8
source <(sed -n '/^ip_settings() {$/,/^# 读取 Nginx/{p;}; /^public_ipv4() {$/,/^}$/p; /^read_ip_settings() {$/,/^}$/p; /^check_database() {$/,/^}$/p; /^cleanup() {$/,/^}$/p; /^ensure_admin() {$/,/^}$/p; /^\(valid_port\|die\|say\|occupied\|save\|saved\|require_managed\|managed\)() /p' "$src")
base_tools() { :; }
access_hint() { :; }
health() { curl -q -fs --noproxy '*' --max-time 2 "http://127.0.0.1:$port/api/ready" >/dev/null; }
wait_health() {
  for _ in {1..100}; do if health; then return; fi; sleep .1; done
  return 1
}
systemctl() {
  case $1 in
    daemon-reload) return 0;;
    restart) stop_fixture;;
    *) return 1;;
  esac
  local options=()
  if [[ -f $ip_unit ]]; then
    mapfile -t options < <(sed -n 's/^Environment=//p' "$ip_unit")
    [[ ${options[*]} == "COLAB_NEXUS_IP_HTTPS_PORT=$public_port COLAB_NEXUS_IP_TLS_DIR=$ip_dir" ]] || return 1
  fi
  env -i PATH=/usr/bin:/bin HOME="$work" COLAB_NEXUS_MODE=live COLAB_NEXUS_DATA_DIR="$data" \
    COLAB_NEXUS_IP_HTTPS_BIND=127.0.0.1 "${options[@]}" "$app/colab-nexus" serve --role control \
    --host 127.0.0.1 --port "$port" >panel.log 2>&1 &
  pid=$!
}
systemctl restart
wait_health
# 暂不允许建立管理员时不能开放端口，冲突端口也不能触发口令设置。
if (ensure_admin(){ return 1; }; enable_ip) >/dev/null 2>&1; then exit 1; fi
[[ ! -e $ip_unit && ! -e $ip_dir ]]
if (public_port=$port; ensure_admin(){ touch mistaken; }; enable_ip) >/dev/null 2>&1; then exit 1; fi
[[ ! -e mistaken && ! -e $ip_unit ]]
echo '通过 未初始化与端口冲突均保持关闭'
python3 -I - "$port" <<'PY'
import secrets, pathlib, json, sys, urllib.request
opener=urllib.request.build_opener(urllib.request.ProxyHandler({}))
payload=json.dumps({"password":secrets.token_urlsafe(24)}).encode()
pathlib.Path("fixture.json").write_bytes(payload)
req=urllib.request.Request("http://127.0.0.1:"+sys.argv[1]+"/api/auth/setup", data=payload, headers={"Content-Type":"application/json"})
with opener.open(req, timeout=5) as response:
    assert response.status==200
PY
enable_ip
ip_hint >check
grep -q 'SHA-256' check
[[ $(stat -c %a "$ip_dir/key.pem") == 640 ]]
request() {
  curl -q --connect-to "$public_ip:$public_port:127.0.0.1:$public_port" --cacert "$ip_dir/cert.pem" \
    --noproxy '*' -sS --max-time 5 -o /dev/null -w '%{http_code}' "https://$public_ip:$public_port$1" \
    -H "Origin: https://$public_ip:$public_port" "${@:2}"
}
[[ $(request /) == 200 ]]
[[ $(request /api/auth/login -H 'Content-Type: application/json' --data-binary @fixture.json) == 200 ]]
[[ $(request /api/auth/setup -X POST) == 403 ]]
echo '通过 自签证书校验、首页、登录、拒绝公网初始化'
systemctl restart
wait_health
ip_ready
echo '通过 保持证书和端口重启'
echo '# changed' >>"$ip_unit"
if (disable_ip) >/dev/null 2>&1; then exit 1; fi
ip_ready
ip_settings >"$ip_unit"
disable_ip >/dev/null
health
[[ ! -e $ip_unit && ! -e $ip_dir && ! -e $conf/ip-https && $(saved domain) == fixture.test ]]
! occupied "$public_port" || exit 1
echo '通过 保护外部配置、关闭后仅保留原来入口'
# 失败分支只模拟重启，避免子 shell 操作实际进程。
rc=0
(trap cleanup EXIT; systemctl(){ :; }; ip_ready(){ return 1; }; enable_ip) >rollback.log 2>&1 || rc=$?
[[ $rc != 0 && ! -e $ip_unit && ! -e $conf/ip-https && ! -e $ip_dir ]]
grep -q '已恢复原监听配置' rollback.log
echo '通过 TLS 验证失败自动回退'
