#!/usr/bin/env bash
# 只在临时目录运行旧自签面板。ACME 由测试 CA 替代，systemd 由文件状态模拟。
set -euo pipefail
umask 077
[[ $EUID != 0 ]] || { echo '请以普通用户运行此测试'; exit 1; }
src=$(realpath "$1")
binary=$(realpath "$2")
for fn in activate_ip_certificate renew_ip_certificate remove_ip_renewal; do
  grep -q "^$fn() {" "$src" || { echo "缺少 IP 证书管理函数 $fn"; exit 1; }
done
work=$(mktemp -d)
pid=''
finish() {
  if [[ -n $pid ]]; then kill "$pid" 2>/dev/null || true; wait "$pid" || true; fi
  rm -rf -- "$work"
}
trap finish EXIT
cd "$work"
export HOME="$work"
app=$work/app conf=$work/conf data=$work/data tmp=$work/tmp
user=$(id -gn)
unit=$work/panel.service service=panel.service action=ip-certificate
menu_cmd=$work/colab-fleet ip_agree=1
ip_unit=$unit.d/60-colab-fleet-ip.conf ip_dir=$app/ip-https
ip_acme_dir=$conf/ip-acme ip_renew_unit=$work/colab-fleet-ip-renew ip_ca_bundle=$work/root.pem
ip_rollback=0
mkdir -p "$app" "$conf" "$tmp" "$data" "$unit.d" "$ip_dir"
cp "$binary" "$work/panel"
chmod 700 "$work/panel"
cp "$src" "$app/install.sh"
chmod 700 "$app/install.sh"
ln -s "$app/install.sh" "$menu_cmd"
# 即使实现路径改变，也不执行正式签发子命令。
printf '#!/bin/sh\nexit 99\n' >"$app/colab-nexus"
chmod 700 "$app/colab-nexus"
marker='测试安装'
echo "$marker" >"$conf/managed"
read -r port public_port < <(python3 -I - <<'PY'
import socket
a,b=socket.socket(),socket.socket()
for s in a,b:
    s.bind(("127.0.0.1",0))
print(a.getsockname()[1],b.getsockname()[1])
PY
)
public_ip=8.8.8.8
echo "$port" >"$conf/port"
echo "$public_ip $public_port" >"$conf/ip-https"
source <(sed -n '/^ip_settings() {$/,/^# 读取 Nginx/{p;}; /^public_ipv4() {$/,/^}$/p; /^check_database() {$/,/^}$/p; /^\(valid_port\|die\|say\|occupied\|save\|saved\|require_managed\|managed\)() /p' "$src")
ip_settings >"$ip_unit"
base_tools() { :; }
ip_require_support() { :; }
access_hint() { :; }
occupied() { [[ $1 != 80 ]] && [[ -n $(ss -H -lnt "sport = :$1") ]]; }
stat() {
  if [[ $1 == -c && $2 == %u ]]; then echo 0; else command stat "$@"; fi
}
systemctl() {
  echo "$*" >>"$work/events"
  case $1 in
    daemon-reload) :;;
    enable) [[ $* == *colab-fleet-ip-renew.timer* ]] || return 1
            touch "$work/enabled"
            if [[ $* == *--now* ]]; then touch "$work/active"; fi;;
    start) [[ $* == *colab-fleet-ip-renew.timer* ]] && touch "$work/active";;
    is-active)
      if [[ $* == *panel.service* ]]; then kill -0 "$pid"; else [[ -f $work/active ]]; fi;;
    is-enabled) [[ -f $work/enabled ]];;
    stop) [[ $* == *colab-fleet-ip-renew* ]] && rm -f "$work/active";;
    disable) [[ $* == *colab-fleet-ip-renew* ]] || return 1
             rm -f "$work/enabled"
             if [[ $* == *--now* ]]; then rm -f "$work/active"; fi;;
    restart) [[ $* == *panel.service* && ! -e $ip_unit ]] && start_panel;;
    *) return 1;;
  esac
}
health() { curl -q --noproxy '*' -fs --max-time 2 "http://127.0.0.1:$port/api/ready" >/dev/null; }
wait_health() {
  for _ in {1..100}; do if health; then return; fi; sleep .1; done
  return 1
}
start_panel() {
  if [[ -n $pid ]]; then kill "$pid"; wait "$pid"; fi
  local options=()
  if [[ -f $ip_unit ]]; then
    mapfile -t options < <(sed -n 's/^Environment=//p' "$ip_unit")
    [[ ${options[*]} == "COLAB_NEXUS_IP_HTTPS_PORT=$public_port COLAB_NEXUS_IP_TLS_DIR=$ip_dir" ]] || return 1
  fi
  env -i PATH=/usr/bin:/bin HOME="$work" COLAB_NEXUS_MODE=simulation COLAB_NEXUS_DATA_DIR="$data" \
    COLAB_NEXUS_IP_HTTPS_BIND=127.0.0.1 "${options[@]}" "$work/panel" serve --role control \
    --host 127.0.0.1 --port "$port" >"$work/panel.log" 2>&1 &
  pid=$!
  wait_health
}
# 测试签发只读取新建的临时私钥，不联网。
issue_ip_certificate() {
  local dest=$1 ip=$public_ip days=1 key="$ip_dir/key.pem"
  echo "$scenario" >>"$work/issues"
  case $scenario in
    failure) return 1;;
    wrong-ip) ip=8.8.4.4;;
    wrong-key) key=$work/other.key;;
    long) days=6;;
  esac
  printf 'subjectAltName=IP:%s\nbasicConstraints=critical,CA:FALSE\nextendedKeyUsage=serverAuth\n' "$ip" >"$work/ext"
  openssl req -new -key "$key" -subj "/CN=$ip" -out "$work/req.csr" || return 1
  openssl x509 -req -in "$work/req.csr" -CA "$work/issuer.pem" -CAkey "$work/issuer.key" \
    -set_serial "$(wc -l <"$work/issues")" -days "$days" -extfile "$work/ext" -out "$dest" 2>"$work/cert.log" || return 1
  cat "$work/issuer.pem" >>"$dest"
}
# 同时核对磁盘与握手返回的叶证书，确保不靠面板重启生效。
assert_served() {
  [[ $pid == "$original_pid" ]]
  kill -0 "$original_pid"
  if [[ -f $work/events ]] && grep -q 'restart .*panel.service' "$work/events"; then
    echo '证书签发不应重启面板' >&2
    exit 1
  fi
  cmp "$ip_dir/cert.pem" "$1"
  python3 -I - "$public_port" "$public_ip" "$1" "$2" <<'PY'
import pathlib,socket,ssl,sys,time
port,ip,cert,ca=sys.argv[1:]
leaf=pathlib.Path(cert).read_text().split("-----END CERTIFICATE-----",1)[0]+"-----END CERTIFICATE-----"
expected=ssl.PEM_cert_to_DER_cert(leaf)
ctx=ssl.create_default_context(cafile=ca)
for _ in range(50):
    try:
        with socket.create_connection(("127.0.0.1",int(port)),timeout=2) as conn:
            with ctx.wrap_socket(conn,server_hostname=ip) as tls:
                if tls.getpeercert(binary_form=True)==expected:break
    except OSError:
        pass
    time.sleep(.1)
else:sys.exit("未加载期望的证书")
PY
}
failure_case() {
  local rc
  set +e
  (set -e; "$1") >"$work/failure.log" 2>&1
  rc=$?
  set -e
  if [[ $rc == 0 || ! -f $work/enabled || ! -f $work/active ]]; then
    echo "场景 $scenario 未正确报告签发失败或未保留续期定时器" >&2
    exit 1
  fi
}
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 30 -subj /CN=FixtureRoot \
  -addext basicConstraints=critical,CA:TRUE -keyout root.key -out "$ip_ca_bundle" 2>cert.log
openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -subj /CN=FixtureIssuer \
  -keyout issuer.key -out issuer.csr 2>cert.log
printf 'basicConstraints=critical,CA:TRUE,pathlen:0\nkeyUsage=critical,keyCertSign,cRLSign\n' >issuer.ext
openssl x509 -req -in issuer.csr -CA "$ip_ca_bundle" -CAkey root.key -set_serial 20 -days 20 \
  -extfile issuer.ext -out issuer.pem 2>cert.log
openssl ecparam -name prime256v1 -genkey -noout -out other.key
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 365 -subj "/CN=$public_ip" \
  -addext 'basicConstraints=critical,CA:FALSE' -addext 'extendedKeyUsage=serverAuth' \
  -addext "subjectAltName=IP:$public_ip" -keyout "$ip_dir/key.pem" -out "$ip_dir/cert.pem" 2>cert.log
cp "$ip_dir/cert.pem" self.pem
start_panel
python3 -I - "$port" <<'PY'
import secrets,json,sys,urllib.request
payload=json.dumps({"password":secrets.token_urlsafe(24)}).encode()
req=urllib.request.Request("http://127.0.0.1:"+sys.argv[1]+"/api/auth/setup",data=payload,headers={"Content-Type":"application/json"})
with urllib.request.build_opener(urllib.request.ProxyHandler({})).open(req,timeout=5) as r:
    assert r.status==200
PY
start_panel
original_pid=$pid
assert_served self.pem self.pem
scenario=failure
failure_case activate_ip_certificate
[[ -e $ip_dir/auto-renew && -f $ip_renew_unit.timer && -f $ip_renew_unit.service ]]
grep -q '^OnCalendar=' "$ip_renew_unit.timer"
grep -q '^Persistent=true$' "$ip_renew_unit.timer"
grep -Fxq "ExecStart=$app/install.sh --renew-ip-certificate" "$ip_renew_unit.service"
assert_served self.pem self.pem
echo '通过 首签失败保留自签入口和重试定时器'
scenario=short
renew_ip_certificate
cp "$ip_dir/cert.pem" short.pem
assert_served short.pem "$ip_ca_bundle"
echo '通过 自签切换为受测试根信任的证书，无需重启'
for scenario in failure wrong-ip wrong-key; do
  failure_case renew_ip_certificate
  assert_served short.pem "$ip_ca_bundle"
done
echo '通过 续期失败、证书 IP 不符或密钥不匹配时保留原有效证书'
scenario=long
renew_ip_certificate
cp "$ip_dir/cert.pem" long.pem
! cmp -s short.pem long.pem || exit 1
assert_served long.pem "$ip_ca_bundle"
renew_ip_certificate
[[ $(wc -l <issues) == 6 ]]
assert_served long.pem "$ip_ca_bundle"
echo '通过 到期前自动续期并在线换证，未到期不重复申请'
echo '# foreign' >>"$ip_renew_unit.timer"
failure_case remove_ip_renewal
ip_renew_timer >"$ip_renew_unit.timer"
assert_served long.pem "$ip_ca_bundle"
echo '通过 配置被改动时拒绝接管或移除定时器'
disable_ip >/dev/null
[[ ! -e enabled && ! -e active && ! -e $ip_renew_unit.timer && ! -e $ip_renew_unit.service && ! -e $ip_dir/auto-renew ]]
health
echo '通过 关闭 IP 入口同时撤销定时续期，保留回环面板'
