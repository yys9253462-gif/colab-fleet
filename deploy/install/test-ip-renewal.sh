#!/usr/bin/env bash
# 只在临时目录运行旧自签面板。ACME 由测试 CA 替代，systemd 由文件状态模拟。
set -euo pipefail
umask 077
[[ $EUID != 0 ]] || { echo '请以普通用户运行此测试'; exit 1; }
src=$(realpath "$1")
python3 -I -X utf8 "$(dirname "$0")/test-ip-nginx-layout.py" "$src"
test_host_nginx_challenge() (
  # 离线验证宿主机 Nginx 临时校验：强杀残留归属验证清理、拒因透出、挂载/清理重载失败回滚报错。
  local lab
  lab=$(mktemp -d)
  trap 'rm -rf -- "$lab"' EXIT
  mkdir -p "$lab/nginx" "$lab/webroot" "$lab/tmp" "$lab/app" "$lab/bin"
  local marker='星穹算力台 VPS 安装器 1'
  local ip_nginx_marker="# $marker · IP 证书临时校验"
  local ip_nginx_stale_dirs=("$lab/nginx")
  local ip_nginx_webroot_base="$lab/webroot/colab-fleet-ip-acme"
  local ip_nginx_challenge='' ip_nginx_expected_layout='' ip_nginx_reloaded=0 ip_nginx_webroot=''
  local tmp="$lab/tmp" app="$lab/app" ip_acme_dir="$lab/acme" ip_dir="$lab/ip-dir" public_ip=8.8.8.8
  source <(sed -n '
    /^say() /p
    /^die() /p
    /^ip_nginx_remove_webroot() {$/,/^activate_ip_certificate() {$/ { /^activate_ip_certificate() {/!p; }
  ' "$src")
  cat >"$app/colab-nexus" <<'STUB'
#!/usr/bin/env bash
[[ " $* " != *" --validation auto "* ]] || exit 1
printf 'CERT-ISSUED-OK\n'
STUB
  chmod 700 "$app/colab-nexus"
  ss() { printf 'LISTEN 0 128 0.0.0.0:80 0.0.0.0:* users:(("nginx",pid=123,fd=6))\n'; }
  stat() {
    if [[ $1 == -c && $2 == %u ]]; then echo 0
    elif [[ $1 == -c && $2 == %h ]]; then echo 1
    else command stat "$@"; fi
  }
  nginx() {
    echo "nginx $*" >>"$lab/calls"
    [[ ${nginx_test_fail:-0} == 0 ]] || { echo 'nginx: [emerg] invalid directive' >&2; return 1; }
  }
  systemctl() {
    echo "systemctl $*" >>"$lab/calls"
    local count
    count=$(grep -c '^systemctl reload nginx$' "$lab/calls" || true)
    if [[ $* == 'reload nginx' && ${fail_reload_on:-0} == "$count" ]]; then return 1; fi
    return 0
  }
  curl() {
    local url=${@: -1}
    printf '%s' "${url##*/}"
  }
  nginx_layout() {
    if [[ $1 == add || $1 == ip-add ]]; then
      if [[ ${layout_fail:-0} == 1 ]]; then
        echo '站点含动态或正则 server_name，无法排除域名冲突。' >&2
        return 1
      fi
      # 模拟真实 nginx_layout：残留同名文件存在时 add 阶段会因 server_name 冲突报错。
      if [[ $1 == add && -e $lab/nginx/zzzz-colab-fleet-ip-challenge.conf ]]; then
        echo '域名已由已有 Nginx 站点管理。' >&2
        return 1
      fi
      printf '%s\nno\nno\n%s\n' "$lab/nginx/zzzz-colab-fleet.conf" 'snap-ok'
    elif [[ $1 == ip-snapshot ]]; then
      if [[ ${site_changed:-} == before || ( ${site_changed:-} == after && ! -e $stale ) ]]; then
        echo '托管域名站点与保存记录不同' >&2
        return 1
      fi
      printf '%s\n' "${snapshot_val:-snap-ok}"
    fi
  }
  local failed=0 stale="$lab/nginx/zzzz-colab-fleet-ip-challenge.conf"
  : >"$lab/calls"
  printf '%s\nserver { listen 80; server_name 8.8.8.8; }\n' "$ip_nginx_marker" >"$stale"
  if layout_fail=1 issue_ip_via_host_nginx "$lab/rejected.pem" >"$lab/log" 2>&1 ||
      grep -q '^systemctl reload nginx$' "$lab/calls" || [[ ! -f $stale || -s $lab/rejected.pem ]]; then
    echo '错误：未经布局许可就删除残留文件或重载 Nginx' >&2
    failed=1
  fi
  rm -f -- "$stale"
  mkdir -p "$ip_nginx_webroot_base/.well-known/acme-challenge"
  : >"$lab/calls"
  if ! issue_ip_via_host_nginx "$lab/existing.pem" >"$lab/log" 2>&1 ||
      [[ ! -d $ip_nginx_webroot_base/.well-known/acme-challenge ]]; then
    echo '错误：安装器移除了原有空目录' >&2
    failed=1
  fi
  # 用纯文本模拟签发和加载，站点还原失败时仍须校验并应用证书。
  local ip_unit="$lab/ip.conf" ip_validation=auto service=fixture public_port=8443
  mkdir -p "$ip_dir"
  touch "$ip_unit" "$ip_dir/auto-renew"
  echo ORIGINAL >"$ip_dir/cert.pem"
  require_managed() { :; }
  check_ip_files() { :; }
  ip_require_support() { :; }
  read_ip_validation() { :; }
  ip_method_hint() { :; }
  ip_listener_owned() { :; }
  ip_cert_trusted() { grep -qx 'CERT-ISSUED-OK' "$1"; }
  ip_cert_loaded() { ip_cert_trusted "$ip_dir/cert.pem"; }
  replace_ip_certificate() { cp "$1" "$ip_dir/cert.pem"; }
  openssl() { :; }
  : >"$lab/calls"
  if ! (fail_reload_on=2 renew_ip_certificate) >"$lab/log" 2>&1 ||
      ! ip_cert_loaded || ! grep -q '已加载新证书' "$lab/log" || ! grep -q '待恢复' "$lab/log"; then
    echo '错误：已签证书未生效或未提示站点待恢复' >&2
    cat "$lab/log" >&2
    failed=1
  fi
  [[ $failed == 0 ]] || exit 1
  echo '通过 残留清理前检查布局、保留原有空目录、还原失败仍验证并加载已签证书'
  : >"$lab/calls"
  if site_changed=before issue_ip_via_host_nginx "$lab/changed.pem" >"$lab/log" 2>&1 ||
      grep -q '^systemctl reload nginx$' "$lab/calls" || [[ -e $stale || -s $lab/changed.pem ]]; then
    echo '错误：挂载过程中主站已变化，仍发布配置或申请证书' >&2
    exit 1
  fi
  grep -q '托管域名站点与保存记录不同' "$lab/log"
  echo ORIGINAL >"$ip_dir/cert.pem"
  : >"$lab/calls"
  if ! (site_changed=after renew_ip_certificate) >"$lab/log" 2>&1 || ! ip_cert_loaded ||
      [[ -e $stale || $(grep -c '^systemctl reload nginx$' "$lab/calls") != 1 ]] ||
      ! grep -q '托管域名站点与保存记录不同' "$lab/log" || ! grep -q '证书已生效.*待恢复' "$lab/log"; then
    echo '错误：签发期间主站变化，仍执行还原重载或遗漏已签证书' >&2
    cat "$lab/log" >&2
    exit 1
  fi
  echo '通过 挂载、还原前复核域名配置，主站变化时停止重载并保留已签证书'
  # 1) 强杀残留带归属标记：通过布局许可后清理，只为挂载和还原各重载一次。
  : >"$lab/calls"
  printf '%s\nserver { listen 80; server_name 8.8.8.8; }\n' "$ip_nginx_marker" >"$lab/nginx/zzzz-colab-fleet-ip-challenge.conf"
  issue_ip_via_host_nginx "$lab/out.pem" >"$lab/log" 2>&1
  [[ $(cat "$lab/out.pem") == CERT-ISSUED-OK && ! -e $lab/nginx/zzzz-colab-fleet-ip-challenge.conf ]]
  grep -Fq '已核验归属标记并清理' "$lab/log"
  [[ $(grep -c '^nginx -t$' "$lab/calls") == 2 && $(grep -c '^systemctl reload nginx$' "$lab/calls") == 2 ]]
  echo '通过 宿主机 Nginx 强杀残留带归属标记自清理并恢复续期'
  # 2) 残留无归属标记文件：拒绝清理并保留文件。
  printf '# foreign file\nserver {}\n' >"$lab/nginx/zzzz-colab-fleet-ip-challenge.conf"
  if issue_ip_via_host_nginx "$lab/out2.pem" >"$lab/log" 2>&1; then
    echo '错误：缺少归属标记的文件不应被自动清理' >&2; exit 1
  fi
  [[ -f $lab/nginx/zzzz-colab-fleet-ip-challenge.conf ]]
  grep -Fq '缺少本安装器归属标记' "$lab/log"
  rm -f "$lab/nginx/zzzz-colab-fleet-ip-challenge.conf"
  echo '通过 宿主机 Nginx 拒绝清理缺少归属标记的同名文件'
  # 3) 布局校验拒绝：真实拒因必须透出给运维人员，不能被静默吞掉。
  if layout_fail=1 issue_ip_via_host_nginx "$lab/out3.pem" >"$lab/log" 2>&1; then
    echo '错误：布局校验失败时应返回非零' >&2; exit 1
  fi
  grep -Fq '站点含动态或正则 server_name' "$lab/log"
  echo '通过 宿主机 Nginx 布局校验拒因完整输出不静默吞错'
  # 4) 挂载阶段 reload 失败：明确返回错误并回滚临时文件。
  : >"$lab/calls"
  if fail_reload_on=1 issue_ip_via_host_nginx "$lab/out4.pem" >"$lab/log" 2>&1; then
    echo '错误：挂载重载失败时应返回非零' >&2; exit 1
  fi
  [[ ! -e $lab/nginx/zzzz-colab-fleet-ip-challenge.conf ]]
  grep -Fq '重载临时校验配置失败，已回滚临时文件' "$lab/log"
  echo '通过 宿主机 Nginx 挂载重载失败明确报错并回滚临时文件'
  # 5) 清理阶段 reload 失败：签发成功和还原状态独立，必须明确告警。
  : >"$lab/calls"
  fail_reload_on=2 issue_ip_via_host_nginx "$lab/out5.pem" >"$lab/log" 2>&1
  [[ ${ip_nginx_recovery_pending:-0} == 1 && $(cat "$lab/out5.pem") == CERT-ISSUED-OK ]]
  [[ ! -e $lab/nginx/zzzz-colab-fleet-ip-challenge.conf ]]
  grep -Fq '重载宿主机 Nginx 失败，内存可能仍保留已删除的临时站点' "$lab/log"
  echo '通过 宿主机 Nginx 清理重载失败保留签发结果并告警'
  # 6) E-10 回归：在 if 条件（禁用 set -e）下调用时，mktemp 失败或返回空文件名严禁空串恒等误判下单。
  : >"$lab/calls"
  rm -f -- "$lab/out6.pem" "$lab/out6b.pem"
  if (
    mktemp() {
      if [[ $* == *acme-challenge/fleet-ip-* ]]; then return 1; fi
      command mktemp "$@"
    }
    curl() { return 22; }
    issue_ip_via_host_nginx "$lab/out6.pem"
  ) >"$lab/log" 2>&1; then
    echo '错误：if 条件下 mktemp 失败不应误判自检通过' >&2; exit 1
  fi
  [[ ! -s $lab/out6.pem && ! -e $lab/nginx/zzzz-colab-fleet-ip-challenge.conf ]]
  grep -Fq '创建宿主机 Nginx 临时自检探针失败' "$lab/log"
  if (
    mktemp() {
      if [[ $* == *acme-challenge/fleet-ip-* ]]; then printf '%s/\n' "$lab/webroot"; return 0; fi
      command mktemp "$@"
    }
    curl() { return 22; }
    issue_ip_via_host_nginx "$lab/out6b.pem"
  ) >"$lab/log" 2>&1; then
    echo '错误：mktemp 返回空文件名时不应放行下单' >&2; exit 1
  fi
  [[ ! -s $lab/out6b.pem && ! -e $lab/nginx/zzzz-colab-fleet-ip-challenge.conf ]]
  grep -Fq '创建宿主机 Nginx 临时自检探针失败' "$lab/log"
  echo '通过 if 条件禁用 set -e 时 mktemp 失败与空文件名均阻断下单并清理现场'
  # 7) E-10 中断清理回归：探针文件残留时 ip_nginx_cleanup 须先删探针再安全删除空验证目录。
  (
    local abort_dir abort_probe
    abort_dir=$(mktemp -d "$lab/webroot/abort-XXXXXXXX")
    mkdir -p "$abort_dir/.well-known/acme-challenge"
    abort_probe="$abort_dir/.well-known/acme-challenge/fleet-ip-leftover"
    printf 'token' >"$abort_probe"
    printf '%s\n' "$ip_nginx_marker" >"$tmp/ip-nginx-challenge.conf"
    cp "$tmp/ip-nginx-challenge.conf" "$lab/nginx/zzzz-colab-fleet-ip-challenge.conf"
    ip_nginx_challenge="$lab/nginx/zzzz-colab-fleet-ip-challenge.conf"
    ip_nginx_webroot="$abort_dir"
    ip_nginx_webroot_id=$(command stat -c '%d:%i' "$abort_dir")
    ip_nginx_probe="$abort_probe"
    ip_nginx_reloaded=0
    ip_nginx_cleanup
    [[ ! -e $abort_probe && ! -e $abort_dir ]]
  )
  echo '通过 异常中断清理同步删除自检探针并回收临时目录'
)
if [[ ${2:-} == --nginx-only ]]; then
  test_host_nginx_challenge
  exit 0
fi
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
ip_validation=auto ip_webroot='' ip_method_given=1 dry=0 interactive=0
ip_unit=$unit.d/60-colab-fleet-ip.conf ip_dir=$app/ip-https
ip_acme_dir=$conf/ip-acme ip_renew_unit=$work/colab-fleet-ip-renew ip_ca_bundle=$work/root.pem
ip_rollback=0
mkdir -p "$app" "$conf" "$tmp" "$data" "$unit.d" "$ip_dir"
cp "$binary" "$work/panel"
chmod 700 "$work/panel"
cp "$src" "$app/install.sh"
chmod 700 "$app/install.sh"
ln -s "$app/install.sh" "$menu_cmd"
# 临时目录里的签发子命令只记录验证方式及网站目录，始终返回失败，绝不联系外部 CA。
cat >"$app/colab-nexus" <<'STUB'
#!/usr/bin/env bash
set -eu
[[ $1 == ip-certificate ]] || exit 99
mode='' site='' relay=''
while (($#)); do
  case $1 in
    --validation) mode=$2; shift;;
    --webroot) site=$2; shift;;
    --relay-listen) relay=$2; shift;;
  esac
  shift
done
printf '%s|%s|%s\n' "$mode" "$site" "$relay" >>"$HOME/request-options"
exit 1
STUB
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
source <(sed -n '
  /^# IP_METHOD_BEGIN$/,/^# IP_METHOD_END$/p
  /^ip_settings() {$/,/^# 读取 Nginx/p
  /^public_ipv4() {$/,/^}$/p
  /^read_ip_settings() {$/,/^}$/p
  /^check_database() {$/,/^}$/p
  /^\(valid_port\|die\|say\|occupied\|save\|saved\|require_managed\|managed\)() /p
' "$src")
ip_settings >"$ip_unit"
base_tools() { :; }
ip_require_support() { :; }
issue_ip_via_host_nginx() { return 1; }
ip_webroot_allowed() { :; }
access_hint() { :; }
occupied() {
  case $1 in
    80) [[ ${busy_http:-0} == 1 ]];;
    443) return 1;;
    *) [[ -n $(ss -H -lnt "sport = :$1") ]];;
  esac
}
stat() {
  if [[ $1 == -c && $2 == %u ]]; then echo 0; else command stat "$@"; fi
}
systemctl() {
  echo "$*" >>"$work/events"
  case $1 in
    show) [[ $* == *MainPID* ]] && echo "$pid";;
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
[[ -f $conf/ip-validation && $(head -n 1 "$conf/ip-validation") == auto ]] || { echo '首次失败后未保存自动验证策略'; exit 1; }
[[ -e $ip_dir/auto-renew && -f $ip_renew_unit.timer && -f $ip_renew_unit.service ]]
grep -q '^OnCalendar=' "$ip_renew_unit.timer"
grep -q '^Persistent=true$' "$ip_renew_unit.timer"
grep -Fxq "ExecStart=$app/install.sh --renew-ip-certificate" "$ip_renew_unit.service"
assert_served self.pem self.pem
echo '通过 首签失败保留自签入口和重试定时器'
(
  ip_listener_owned() { return 1; }
  failure_case renew_ip_certificate
  [[ $(wc -l <issues) == 1 ]] || { echo '未监听时仍然下单'; exit 1; }
)
echo '通过 端口不归面板时不消耗签发次数'
scenario=short
(
  eval "$(declare -f ip_cert_loaded | sed '1s/ip_cert_loaded/real_ip_cert_loaded/')"
  ip_cert_loaded() {
    if [[ ! -f transient ]]; then touch transient; return 1; fi
    real_ip_cert_loaded
  }
  renew_ip_certificate
  [[ -f transient ]]
)
cp "$ip_dir/cert.pem" short.pem
assert_served short.pem "$ip_ca_bundle"
echo '通过 自签切换为受测试根信任的证书，无需重启'
for scenario in failure wrong-ip wrong-key; do
  failure_case renew_ip_certificate
  assert_served short.pem "$ip_ca_bundle"
done
echo '通过 续期失败、证书 IP 不符或密钥不匹配时保留原有效证书'
# 恢复真实签发参数拼装，后端仍是本测试生成的离线替身。实际端口回退由 Go 用例验证。
(
  source <(sed -n '/^issue_ip_certificate() {$/,/^}$/p' "$src")
  mkdir "$work/site"
  printf '保留内容\n' >"$work/site/index.html"
  scenario=policy
  for method in webroot reuse caddy relay alpn http auto; do
    ip_validation=$method ip_webroot='' ip_relay_listen='' busy_http=0
    if [[ $method == webroot ]]; then ip_webroot=$work/site; fi
    if [[ $method == relay ]]; then ip_relay_listen=127.0.0.1:18080; fi
    if [[ $method == auto ]]; then busy_http=1; fi
    expected="$method|$ip_webroot|$ip_relay_listen"
    expected_line2=$ip_webroot
    if [[ $method == relay ]]; then expected_line2=$ip_relay_listen; fi
    : >request-options
    failure_case activate_ip_certificate
    [[ $(head -n 1 "$conf/ip-validation") == "$method" ]]
    [[ $(sed -n '2p' "$conf/ip-validation") == "$expected_line2" ]]
    [[ $(<request-options) == "$expected" ]]
    # 定时器启动新进程时，必须重新读取配置，不能依赖上一次的内存参数。
    ip_validation=auto ip_webroot='' ip_relay_listen=''
    : >request-options
    failure_case renew_ip_certificate
    [[ $(<request-options) == "$expected" ]]
    assert_served short.pem "$ip_ca_bundle"
  done
  [[ $(<"$work/site/index.html") == 保留内容 ]]
  echo '通过 自动、Caddy 协作及反代转发策略均传给签发器，80 被占用时自动模式仍可交由签发器选择'
  rm -- "$conf/ip-validation"
  : >request-options
  ip_validation=http ip_webroot='' ip_relay_listen=''
  failure_case renew_ip_certificate
  [[ $(<request-options) == 'auto||' ]]
  echo '通过 旧版缺少策略文件时使用自动验证'
  ip_validation=alpn
  failure_case activate_ip_certificate
)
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
[[ ! -e enabled && ! -e active && ! -e $ip_renew_unit.timer && ! -e $ip_renew_unit.service && ! -e $ip_dir/auto-renew && ! -e $conf/ip-validation ]]
health
echo '通过 关闭 IP 入口同时撤销定时续期，保留回环面板'
test_host_nginx_challenge
