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
test_s54_p1_45_ip_validation_preflight_and_rollback() (
  # S54 P1-45 离线回归：证书剩余 >60 小时切验证方式须执行本地预检，签发失败须回滚既有有效策略。
  local lab
  lab=$(mktemp -d)
  trap 'rm -rf -- "$lab"' EXIT
  local app="$lab/app" conf="$lab/conf" tmp="$lab/tmp"
  local ip_dir="$app/ip-https" ip_acme_dir="$conf/ip-acme"
  local ip_unit="$lab/ip.conf" ip_renew_unit="$lab/colab-fleet-ip-renew"
  local ip_ca_bundle="$lab/root.pem"
  local service=fixture.service public_ip=8.8.8.8 public_port=8443
  local ip_validation=auto ip_webroot='' ip_relay_listen='' ip_method_given=1
  local marker='星穹算力台 VPS 安装器 1'
  local user
  user=$(id -gn)
  mkdir -p "$app" "$conf" "$tmp" "$ip_dir"
  touch "$ip_unit"
  printf '%s\n' "$marker" >"$conf/managed"
  printf '%s %s\n' "$public_ip" "$public_port" >"$conf/ip-https"
  printf '%s\n' "$public_ip" >"$ip_dir/auto-renew"
  printf 'auto\n\n' >"$conf/ip-validation"

  # 构造本地离线测试 CA 与两张受信任正式证书：long（6天 >60h）与 short（1天 <=60h）。
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 30 -subj /CN=S54Root \
    -addext basicConstraints=critical,CA:TRUE -keyout "$lab/root.key" -out "$ip_ca_bundle" 2>/dev/null
  openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -subj /CN=S54Issuer \
    -keyout "$lab/issuer.key" -out "$lab/issuer.csr" 2>/dev/null
  printf 'basicConstraints=critical,CA:TRUE,pathlen:0\nkeyUsage=critical,keyCertSign,cRLSign\n' >"$lab/issuer.ext"
  openssl x509 -req -in "$lab/issuer.csr" -CA "$ip_ca_bundle" -CAkey "$lab/root.key" -set_serial 10 -days 20 \
    -extfile "$lab/issuer.ext" -out "$lab/issuer.pem" 2>/dev/null
  openssl ecparam -name prime256v1 -genkey -noout -out "$ip_dir/key.pem" 2>/dev/null
  openssl req -new -key "$ip_dir/key.pem" -subj "/CN=$public_ip" -out "$lab/leaf.csr" 2>/dev/null
  printf 'subjectAltName=IP:%s\nbasicConstraints=critical,CA:FALSE\nextendedKeyUsage=serverAuth\n' "$public_ip" >"$lab/leaf.ext"
  openssl x509 -req -in "$lab/leaf.csr" -CA "$lab/issuer.pem" -CAkey "$lab/issuer.key" -set_serial 11 -days 6 \
    -extfile "$lab/leaf.ext" -out "$lab/long.pem" 2>/dev/null
  cat "$lab/issuer.pem" >>"$lab/long.pem"
  openssl x509 -req -in "$lab/leaf.csr" -CA "$lab/issuer.pem" -CAkey "$lab/issuer.key" -set_serial 12 -days 1 \
    -extfile "$lab/leaf.ext" -out "$lab/short.pem" 2>/dev/null
  cat "$lab/issuer.pem" >>"$lab/short.pem"
  cp "$lab/long.pem" "$ip_dir/cert.pem"

  source <(sed -n '
    /^say() /p
    /^die() /p
    /^# IP_METHOD_BEGIN$/,/^# IP_METHOD_END$/p
    /^ip_renew_service() {$/,/^}$/p
    /^ip_renew_timer() {$/,/^}$/p
    /^ip_cert_trusted() {$/,/^}$/p
    /^renew_ip_certificate() {$/,/^ip_ready() {$/ { /^ip_ready() {/!p; }
  ' "$src")
  require_managed() { :; }
  check_ip_files() { :; }
  ip_require_support() { :; }
  ip_renew_layout() { :; }
  ip_cert_loaded() { return 0; }
  ip_listener_owned() { return 0; }
  occupied() {
    case $1 in
      80) [[ ${mock_busy_80:-0} == 1 ]];;
      443) [[ ${mock_busy_443:-0} == 1 ]];;
      *) return 1;;
    esac
  }
  stat() {
    if [[ $1 == -c && $2 == %u ]]; then echo 0; else command stat "$@"; fi
  }
  systemctl() { return 0; }
  issue_ip_certificate() {
    echo "called:$ip_validation:$ip_webroot:${ip_relay_listen:-}" >>"$lab/issues"
    return 1
  }
  : >"$lab/issues"

  # 分配两个本地空闲端口用于离线反代预检与空端口探针。
  read -r dead_http_port relay_port proxy_port web_port < <(python3 -I - <<'PY'
import socket
socks = []
ports = []
for _ in range(4):
    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    s.bind(("127.0.0.1", 0))
    ports.append(s.getsockname()[1])
    socks.append(s)
for s in socks:
    s.close()
print(*ports)
PY
  )

  # 场景甲-1：现有正式证书剩余 >60h，切换至不可达 relay 必须预检失败并保留原 auto 策略，不得静默落盘。
  local rc=0
  set +e
  (
    set -e
    export COLAB_FLEET_PREFLIGHT_HTTP_ADDR="127.0.0.1:$dead_http_port"
    ip_validation=relay ip_webroot='' ip_relay_listen="127.0.0.1:$relay_port"
    activate_ip_certificate
  ) >"$lab/case_a1.log" 2>&1
  rc=$?
  set -e
  if [[ $rc == 0 ]]; then
    echo "S54 P1-45 场景甲-1 失败：证书 >60h 时切不可达 relay 跳过预检并返回 0" >&2
    cat "$lab/case_a1.log" >&2
    exit 1
  fi
  if [[ $(head -n 1 "$conf/ip-validation") != auto ]]; then
    echo "S54 P1-45 场景甲-1 失败：不可达 relay 预检失败后原 auto 策略已被覆写为 $(head -n 1 "$conf/ip-validation")" >&2
    exit 1
  fi
  [[ ! -s $lab/issues ]] || { echo 'S54 P1-45 场景甲-1 失败：预检不应消耗上游签发额度' >&2; exit 1; }

  # 场景甲-2：现有正式证书剩余 >60h，启动本地测试反代正确转发至 relay 端口时预检通过、保存新策略且不耗上游额度。
  rm -f "$lab/proxy.ready"
  python3 -I - "$proxy_port" "$relay_port" "$public_ip" "$lab/proxy.ready" <<'PY' &
import http.server, pathlib, sys, urllib.request
proxy_port, relay_port, expect_host, ready_file = int(sys.argv[1]), int(sys.argv[2]), sys.argv[3], sys.argv[4]
opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
class Proxy(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if self.headers.get("Host", "").split(":", 1)[0] == expect_host and self.path.startswith("/.well-known/acme-challenge/"):
            with opener.open(f"http://127.0.0.1:{relay_port}{self.path}", timeout=2) as r:
                body = r.read()
                self.send_response(r.status)
                self.end_headers()
                self.wfile.write(body)
                return
        self.send_response(404)
        self.end_headers()
    def log_message(self, *_):
        pass
srv = http.server.HTTPServer(("127.0.0.1", proxy_port), Proxy)
pathlib.Path(ready_file).write_text("ok", encoding="utf-8")
srv.timeout = 10
srv.handle_request()
srv.server_close()
PY
  local proxy_pid=$!
  for _ in $(seq 1 50); do [[ -f $lab/proxy.ready ]] && break; sleep 0.05; done
  (
    set -e
    export COLAB_FLEET_PREFLIGHT_HTTP_ADDR="127.0.0.1:$proxy_port"
    ip_validation=relay ip_webroot='' ip_relay_listen="127.0.0.1:$relay_port"
    activate_ip_certificate
  ) >"$lab/case_a2.log" 2>&1 || { cat "$lab/case_a2.log" >&2; kill "$proxy_pid" 2>/dev/null || true; exit 1; }
  wait "$proxy_pid" || true
  [[ $(head -n 1 "$conf/ip-validation") == relay && $(sed -n '2p' "$conf/ip-validation") == "127.0.0.1:$relay_port" ]] ||
    { echo 'S54 P1-45 场景甲-2 失败：通过预检的 relay 策略未落盘' >&2; exit 1; }
  [[ ! -s $lab/issues ]] || { echo 'S54 P1-45 场景甲-2 失败：>60h 预检不应触发真实下单' >&2; exit 1; }
  grep -Fq '本地通道预检' "$lab/case_a2.log" || { echo 'S54 P1-45 场景甲-2 失败：缺少预检且未联机续期的清晰提示' >&2; exit 1; }

  # 场景甲-3：证书 >60h 切 http 但 80 被占、切 alpn 但 443 被占、切 reuse 但 80 无监听，均须拦截并保留原 relay 策略。
  for bad_case in 'http|1|0' 'alpn|0|1' 'reuse|0|0'; do
    IFS='|' read -r m b80 b443 <<<"$bad_case"
    set +e
    (
      set -e
      mock_busy_80=$b80 mock_busy_443=$b443
      ip_validation=$m ip_webroot='' ip_relay_listen=''
      activate_ip_certificate
    ) >"$lab/case_a3_$m.log" 2>&1
    rc=$?
    set -e
    if [[ $rc == 0 ]]; then
      echo "S54 P1-45 场景甲-3 失败：不满足本地条件的 $m 策略未被拦截" >&2
      exit 1
    fi
    [[ $(head -n 1 "$conf/ip-validation") == relay ]] ||
      { echo "S54 P1-45 场景甲-3 失败：$m 预检失败破坏了原 relay 策略" >&2; exit 1; }
  done

  # 场景甲-4：证书 >60h 切 webroot（静态目录预检通过且清理探针，不可达时拦截）。
  local site_dir="$lab/site"
  mkdir -p "$site_dir"
  printf 'keep-home\n' >"$site_dir/index.html"
  set +e
  (
    set -e
    ip_webroot_allowed() { return 0; }
    export COLAB_FLEET_PREFLIGHT_HTTP_ADDR="127.0.0.1:$dead_http_port"
    ip_validation=webroot ip_webroot="$site_dir" ip_relay_listen=''
    activate_ip_certificate
  ) >"$lab/case_a4_fail.log" 2>&1
  rc=$?
  set -e
  [[ $rc != 0 && $(head -n 1 "$conf/ip-validation") == relay ]] ||
    { echo 'S54 P1-45 场景甲-4 失败：不可达 webroot 未拦截或破坏原策略' >&2; exit 1; }
  [[ ! -e $site_dir/.well-known && $(cat "$site_dir/index.html") == keep-home ]] ||
    { echo 'S54 P1-45 场景甲-4 失败：webroot 预检残留临时目录或改坏原有文件' >&2; exit 1; }
  rm -f "$lab/web.ready"
  python3 -I - "$web_port" "$site_dir" "$public_ip" "$lab/web.ready" <<'PY' &
import http.server, pathlib, sys
web_port, root, expect_host, ready_file = int(sys.argv[1]), pathlib.Path(sys.argv[2]), sys.argv[3], sys.argv[4]
class Static(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if self.headers.get("Host", "").split(":", 1)[0] == expect_host and self.path.startswith("/.well-known/acme-challenge/"):
            target = root / self.path.lstrip("/")
            if target.is_file():
                self.send_response(200)
                self.end_headers()
                self.wfile.write(target.read_bytes())
                return
        self.send_response(404)
        self.end_headers()
    def log_message(self, *_):
        pass
srv = http.server.HTTPServer(("127.0.0.1", web_port), Static)
pathlib.Path(ready_file).write_text("ok", encoding="utf-8")
srv.timeout = 10
srv.handle_request()
srv.server_close()
PY
  local web_pid=$!
  for _ in $(seq 1 50); do [[ -f $lab/web.ready ]] && break; sleep 0.05; done
  (
    set -e
    ip_webroot_allowed() { return 0; }
    export COLAB_FLEET_PREFLIGHT_HTTP_ADDR="127.0.0.1:$web_port"
    ip_validation=webroot ip_webroot="$site_dir" ip_relay_listen=''
    activate_ip_certificate
  ) >"$lab/case_a4_ok.log" 2>&1 || { cat "$lab/case_a4_ok.log" >&2; kill "$web_pid" 2>/dev/null || true; exit 1; }
  wait "$web_pid" || true
  [[ $(head -n 1 "$conf/ip-validation") == webroot && $(sed -n '2p' "$conf/ip-validation") == "$site_dir" ]] ||
    { echo 'S54 P1-45 场景甲-4 失败：通过预检的 webroot 策略未保存' >&2; exit 1; }
  [[ ! -e $site_dir/.well-known && $(cat "$site_dir/index.html") == keep-home ]] ||
    { echo 'S54 P1-45 场景甲-4 失败：通过预检后未清理临时探针目录' >&2; exit 1; }

  # 场景甲-5（REV4-04）：caddy 预检必须拒绝 admin off 宿主机 Caddy，并通过宿主机/Docker 桥接容器命名空间 127.0.0.1:2019/config/ 探测。
  printf 'auto\n\n' >"$conf/ip-validation"
  # 5a) 宿主机 Caddy 监听 80 但关闭 2019 管理接口（admin off）：严禁仅凭 ss 进程名误放行。
  set +e
  (
    set -e
    ss() { printf 'LISTEN 0 128 0.0.0.0:80 0.0.0.0:* users:(("caddy",pid=456,fd=6))\n'; }
    export COLAB_FLEET_PREFLIGHT_CADDY_ADMIN="127.0.0.1:$dead_http_port"
    docker_sock="$lab/no-docker.sock"
    ip_validation=caddy ip_webroot='' ip_relay_listen=''
    activate_ip_certificate
  ) >"$lab/case_a5_admin_off.log" 2>&1
  rc=$?
  set -e
  if [[ $rc == 0 ]]; then
    echo 'S54 REV4-04 场景 5a 失败：关闭 2019 管理接口的宿主机 Caddy 仍被 ss 进程名误放行' >&2
    cat "$lab/case_a5_admin_off.log" >&2
    exit 1
  fi
  [[ $(head -n 1 "$conf/ip-validation") == auto ]] ||
    { echo 'S54 REV4-04 场景 5a 失败：admin off 拦截后破坏了原 auto 策略' >&2; exit 1; }

  # 5b) 宿主机 2019 返回非 JSON HTML 假服务须拦截，返回合法 Caddy JSON 配置则通过。
  read -r caddy_bad_port caddy_ok_port < <(python3 -I - <<'PY'
import socket
s1, s2 = socket.socket(), socket.socket()
s1.bind(("127.0.0.1", 0)); s2.bind(("127.0.0.1", 0))
p1, p2 = s1.getsockname()[1], s2.getsockname()[1]
s1.close(); s2.close()
print(p1, p2)
PY
  )
  rm -f "$lab/caddy-bad.ready" "$lab/caddy-ok.ready"
  python3 -I - "$caddy_bad_port" "$lab/caddy-bad.ready" <<'PY' &
import http.server, pathlib, sys
port, ready = int(sys.argv[1]), sys.argv[2]
class BadCaddy(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b"<html>not caddy json</html>")
    def log_message(self, *_): pass
srv = http.server.HTTPServer(("127.0.0.1", port), BadCaddy)
pathlib.Path(ready).write_text("ok", encoding="utf-8")
srv.timeout = 10
srv.handle_request()
srv.server_close()
PY
  local caddy_bad_pid=$!
  for _ in $(seq 1 50); do [[ -f $lab/caddy-bad.ready ]] && break; sleep 0.05; done
  set +e
  (
    set -e
    export COLAB_FLEET_PREFLIGHT_CADDY_ADMIN="127.0.0.1:$caddy_bad_port"
    docker_sock="$lab/no-docker.sock"
    ip_validation=caddy ip_webroot='' ip_relay_listen=''
    activate_ip_certificate
  ) >"$lab/case_a5_bad_json.log" 2>&1
  rc=$?
  set -e
  wait "$caddy_bad_pid" || true
  [[ $rc != 0 && $(head -n 1 "$conf/ip-validation") == auto ]] ||
    { echo 'S54 REV4-04 场景 5b 失败：2019 返回非 JSON 内容未被拦截' >&2; exit 1; }

  python3 -I - "$caddy_ok_port" "$lab/caddy-ok.ready" <<'PY' &
import http.server, pathlib, sys
port, ready = int(sys.argv[1]), sys.argv[2]
class OkCaddy(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/config/apps/http/servers":
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(b'{"srv0":{"listen":[":80"]}}')
            return
        self.send_response(404)
        self.end_headers()
    def log_message(self, *_): pass
srv = http.server.HTTPServer(("127.0.0.1", port), OkCaddy)
pathlib.Path(ready).write_text("ok", encoding="utf-8")
srv.timeout = 10
srv.handle_request()
srv.server_close()
PY
  local caddy_ok_pid=$!
  for _ in $(seq 1 50); do [[ -f $lab/caddy-ok.ready ]] && break; sleep 0.05; done
  (
    set -e
    export COLAB_FLEET_PREFLIGHT_CADDY_ADMIN="127.0.0.1:$caddy_ok_port"
    docker_sock="$lab/no-docker.sock"
    ip_validation=caddy ip_webroot='' ip_relay_listen=''
    activate_ip_certificate
  ) >"$lab/case_a5_host_ok.log" 2>&1 || { cat "$lab/case_a5_host_ok.log" >&2; kill "$caddy_ok_pid" 2>/dev/null || true; exit 1; }
  wait "$caddy_ok_pid" || true
  [[ $(head -n 1 "$conf/ip-validation") == caddy ]] ||
    { echo 'S54 REV4-04 场景 5b 失败：宿主机有效 Caddy 2019 管理接口未通过预检' >&2; exit 1; }

  # 5c) Docker 桥接容器内 Caddy：宿主机 127.0.0.1:2019 不可达时，隔离读取本地 Docker 套接字、精确过滤 80/tcp 容器并进入容器 netns 探测。
  printf 'auto\n\n' >"$conf/ip-validation"
  mkdir -p "$lab/docker-bin"
  python3 -I - "$lab/docker.sock" <<'PY'
import os, socket, sys
p = sys.argv[1]
if os.path.exists(p):
    os.unlink(p)
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
s.bind(p)
PY
  cat >"$lab/docker-bin/docker" <<'FAKE'
#!/usr/bin/env bash
set -eu
[[ ${DOCKER_HOST:-} == "unix://$docker_sock" && -z ${DOCKER_CONTEXT:-} && ${DOCKER_CONFIG:-} == /proc/self ]] || exit 91
if [[ $1 == ps ]]; then
  cat "$lab/docker-ps.out"
elif [[ $1 == inspect ]]; then
  for arg in "$@"; do
    case "$arg" in
      cid_wrong_prefix) echo 41001;;
      cid_wrong_dot) echo 41002;;
      cid_udp) echo 41003;;
      cid_nginx) echo 41004;;
      cid_caddy) echo 41005;;
    esac
  done
fi
FAKE
  chmod 700 "$lab/docker-bin/docker"
  cat >"$lab/docker-ps.out" <<'EOF'
cid_wrong_prefix 18.8.8.8:80->80/tcp
cid_wrong_dot 8x8x8x8:80->80/tcp
cid_udp 0.0.0.0:80->80/udp, 8.8.8.8:80->80/udp
cid_nginx 0.0.0.0:80->80/tcp
cid_caddy 0.0.0.0:443->443/tcp, 8.8.8.8:80->8080/tcp
EOF
  # 先测容器内无 2019 管理接口（如纯 Nginx 容器）：必须失败拦截并保留原 auto 策略。
  : >"$lab/netns-probed"
  set +e
  (
    set -e
    export lab docker_sock="$lab/docker.sock"
    export PATH="$lab/docker-bin:/usr/bin:/bin"
    export DOCKER_HOST='tcp://203.0.113.99:2375' DOCKER_CONTEXT='untrusted'
    export COLAB_FLEET_PREFLIGHT_CADDY_ADMIN="127.0.0.1:$dead_http_port"
    preflight_caddy_admin_in_netns() { echo "$1" >>"$lab/netns-probed"; return 1; }
    ip_validation=caddy ip_webroot='' ip_relay_listen=''
    activate_ip_certificate
  ) >"$lab/case_a5_docker_fail.log" 2>&1
  rc=$?
  set -e
  if [[ $rc == 0 ]]; then
    echo 'S54 REV4-04 场景 5c 失败：无 2019 管理接口的 Docker 容器未被拦截' >&2
    exit 1
  fi
  [[ $(head -n 1 "$conf/ip-validation") == auto ]] ||
    { echo 'S54 REV4-04 场景 5c 失败：Docker 预检失败破坏原 auto 策略' >&2; exit 1; }
  [[ $(tr '\n' ',' <"$lab/netns-probed") == '41004,41005,' ]] ||
    { echo "S54 REV4-04 场景 5c 失败：Docker 80/tcp 容器过滤不准确，实际探测 PID=$(tr '\n' ',' <"$lab/netns-probed")" >&2; exit 1; }

  # 再测容器内 Caddy（PID 41005）2019 管理接口可达：宿主机 2019 不可达时仍应预检通过并落盘 caddy 策略。
  : >"$lab/netns-probed"
  (
    set -e
    export lab docker_sock="$lab/docker.sock"
    export PATH="$lab/docker-bin:/usr/bin:/bin"
    export DOCKER_HOST='tcp://203.0.113.99:2375' DOCKER_CONTEXT='untrusted'
    export COLAB_FLEET_PREFLIGHT_CADDY_ADMIN="127.0.0.1:$dead_http_port"
    preflight_caddy_admin_in_netns() { echo "$1" >>"$lab/netns-probed"; [[ $1 == 41005 ]]; }
    ip_validation=caddy ip_webroot='' ip_relay_listen=''
    activate_ip_certificate
  ) >"$lab/case_a5_docker_ok.log" 2>&1 || { echo 'S54 REV4-04 场景 5c 失败：桥接容器内 Caddy 未通过预检' >&2; cat "$lab/case_a5_docker_ok.log" >&2; exit 1; }
  [[ $(head -n 1 "$conf/ip-validation") == caddy ]] ||
    { echo 'S54 REV4-04 场景 5c 失败：桥接容器 Caddy 通过预检后未保存策略' >&2; exit 1; }

  # 5d) 真 Linux 内核网络命名空间跨 netns 实测（unshare -Ur + unshare -n）：无需宿主 root 实跑真实 preflight_caddy_admin_in_netns。
  if command -v unshare >/dev/null 2>&1 && unshare -Urn -- true 2>/dev/null; then
    unshare -Ur -- bash -euo pipefail -s "$src" "$lab" <<'NS_TEST'
src=$1 lab=$2
source <(sed -n '/^renew_ip_certificate() {$/,/^ip_ready() {$/ { /^ip_ready() {/!p; }' "$src")
rm -f "$lab/ns-caddy.ready" "$lab/ns-empty.ready"
# 在独立 netns 中拉起回环网卡并监听 127.0.0.1:2019/config/，外层宿主机 netns 不可达。
unshare -n -- python3 -I - "$lab/ns-caddy.ready" <<'PY' &
import fcntl, http.server, pathlib, socket, struct, sys
ready = sys.argv[1]
# 通过 SIOCSIFFLAGS 启用隔离命名空间的 lo 环回接口（不依赖 ip 命令）。
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
ifreq = struct.pack("16sH14s", b"lo\0", 0x1 | 0x8 | 0x40, b"\0" * 14)
fcntl.ioctl(s.fileno(), 0x8914, ifreq)
s.close()
class ContainerCaddy(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/config/apps/http/servers":
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(b'{"srv0":{"listen":[":80"]}}')
            return
        self.send_response(404)
        self.end_headers()
    def log_message(self, *_): pass
srv = http.server.HTTPServer(("127.0.0.1", 2019), ContainerCaddy)
pathlib.Path(ready).write_text("ok", encoding="utf-8")
srv.timeout = 10
srv.handle_request()
srv.server_close()
PY
caddy_ns_pid=$!
unshare -n -- python3 -I - "$lab/ns-empty.ready" <<'PY' &
import pathlib, sys, time
pathlib.Path(sys.argv[1]).write_text("ok", encoding="utf-8")
time.sleep(10)
PY
empty_ns_pid=$!
trap 'kill "$caddy_ns_pid" "$empty_ns_pid" 2>/dev/null || true; wait "$caddy_ns_pid" "$empty_ns_pid" 2>/dev/null || true' EXIT
for _ in $(seq 1 50); do [[ -f $lab/ns-caddy.ready && -f $lab/ns-empty.ready ]] && break; sleep 0.05; done
[[ -f $lab/ns-caddy.ready && -f $lab/ns-empty.ready ]]
if preflight_caddy_admin_in_netns "$empty_ns_pid"; then
  echo 'S54 REV4-04 场景 5d 失败：空 netns 不应通过 Caddy 2019 探测' >&2
  exit 1
fi
preflight_caddy_admin_in_netns "$caddy_ns_pid" || { echo 'S54 REV4-04 场景 5d 失败：真实跨 netns 探测容器 Caddy 2019 失败' >&2; exit 1; }
NS_TEST
  else
    echo '[跳过] S54 REV4-04 场景 5d：当前环境限制非特权 unshare -Urn，跳过真跨 netns Caddy 管理接口探测'
  fi
  echo '通过 S54 REV4-04 宿主机 admin off 拦截与 Docker 桥接容器命名空间 Caddy 管理接口探测'

  # 场景乙-1：现有正式证书剩余 <=60h，从既有有效 auto 切换为签发失败的 relay 时，必须回滚恢复原 auto 策略。
  cp "$lab/short.pem" "$ip_dir/cert.pem"
  printf 'auto\n\n' >"$conf/ip-validation"
  : >"$lab/issues"
  set +e
  (
    set -e
    ip_validation=relay ip_webroot='' ip_relay_listen="127.0.0.1:$relay_port"
    activate_ip_certificate
  ) >"$lab/case_b1.log" 2>&1
  rc=$?
  set -e
  if [[ $rc == 0 ]]; then
    echo 'S54 P1-45 场景乙-1 失败：签发失败应返回非零' >&2
    exit 1
  fi
  if [[ $(head -n 1 "$conf/ip-validation") != auto ]]; then
    echo "S54 P1-45 场景乙-1 失败：签发失败未回滚原 auto 策略，当前文件=$(tr '\n' '|' <"$conf/ip-validation")" >&2
    exit 1
  fi
  grep -Fq 'called:relay::' "$lab/issues" || { echo 'S54 P1-45 场景乙-1 失败：未尝试以新策略签发' >&2; exit 1; }

  # 场景乙-2：原 ip-validation 损坏时，菜单修复切新策略即便签发失败也不得把损坏配置拷回。
  printf 'invalid\n' >"$conf/ip-validation"
  set +e
  (
    set -e
    ip_validation=alpn ip_webroot='' ip_relay_listen=''
    activate_ip_certificate
  ) >"$lab/case_b2.log" 2>&1
  rc=$?
  set -e
  [[ $rc != 0 && $(head -n 1 "$conf/ip-validation") == alpn ]] ||
    { echo 'S54 P1-45 场景乙-2 失败：原损坏配置不应被回滚恢复' >&2; exit 1; }

  # 场景乙-3：首次开启自动续期（had_auto_renew=0）签发失败时仍保留首签配置与定时器便于后续重试。
  rm -f "$ip_dir/auto-renew" "$conf/ip-validation"
  set +e
  (
    set -e
    ip_validation=http ip_webroot='' ip_relay_listen=''
    activate_ip_certificate
  ) >"$lab/case_b3.log" 2>&1
  rc=$?
  set -e
  [[ $rc != 0 && -f $ip_dir/auto-renew && $(head -n 1 "$conf/ip-validation") == http ]] ||
    { echo 'S54 P1-45 场景乙-3 失败：首签失败未保留首次配置与自动续期标记' >&2; exit 1; }

  echo '通过 S54 P1-45 证书 >60h 切换策略本地预检及签发失败回滚既有有效策略'
)
test_s55_m27_01_webroot_dir_mode_under_umask_077() (
  # S55-P1-39（M27-01）：全局 umask 077 下，webroot 预检新建的 .well-known / acme-challenge 目录必须为 0755，既有目录权限不得改动。
  umask 077
  local lab
  lab=$(mktemp -d)
  trap 'rm -rf -- "$lab"' EXIT
  local site_dir="$lab/site"
  local public_ip=8.8.8.8 ip_validation=webroot ip_webroot="$site_dir" ip_relay_listen=''
  mkdir -p "$site_dir"
  chmod 0755 "$site_dir"
  source <(sed -n '
    /^say() /p
    /^die() /p
    /^preflight_ip_validation() {$/,/^activate_ip_certificate() {$/ { /^activate_ip_certificate() {/!p; }
  ' "$src")
  local web_port
  web_port=$(python3 -I - <<'PY'
import socket
s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
s.bind(("127.0.0.1", 0))
p = s.getsockname()[1]
s.close()
print(p)
PY
  )
  run_webroot_mode_probe() {
    local out_file=$1
    rm -f "$lab/web.ready" "$out_file"
    python3 -I - "$web_port" "$site_dir" "$public_ip" "$lab/web.ready" "$out_file" <<'PY' &
import http.server, json, os, pathlib, stat, sys
web_port, root, expect_host, ready_file, out_file = int(sys.argv[1]), pathlib.Path(sys.argv[2]), sys.argv[3], sys.argv[4], sys.argv[5]
class Static(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if self.headers.get("Host", "").split(":", 1)[0] == expect_host and self.path.startswith("/.well-known/acme-challenge/"):
            target = root / self.path.lstrip("/")
            if target.is_file():
                info = {
                    "wk": stat.S_IMODE(os.stat(root / ".well-known").st_mode),
                    "acme": stat.S_IMODE(os.stat(root / ".well-known/acme-challenge").st_mode),
                    "file": stat.S_IMODE(os.stat(target).st_mode),
                }
                pathlib.Path(out_file).write_text(json.dumps(info), encoding="utf-8")
                self.send_response(200)
                self.end_headers()
                self.wfile.write(target.read_bytes())
                return
        self.send_response(404)
        self.end_headers()
    def log_message(self, *_): pass
srv = http.server.HTTPServer(("127.0.0.1", web_port), Static)
pathlib.Path(ready_file).write_text("ok", encoding="utf-8")
srv.timeout = 10
srv.handle_request()
srv.server_close()
PY
    local web_pid=$!
    for _ in $(seq 1 50); do [[ -f $lab/web.ready ]] && break; sleep 0.05; done
    COLAB_FLEET_PREFLIGHT_HTTP_ADDR="127.0.0.1:$web_port" preflight_ip_validation || {
      kill "$web_pid" 2>/dev/null || true
      wait "$web_pid" || true
      return 1
    }
    wait "$web_pid" || true
  }

  # 场景 A：全新新建 .well-known 与 acme-challenge，均须为 0755，探针文件为 0644，完成后彻底清理。
  run_webroot_mode_probe "$lab/modes_a.json"
  python3 -I - "$lab/modes_a.json" <<'PY'
import json, pathlib, sys
m = json.loads(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"))
assert m["wk"] == 0o755, f"S55 M27-01 失败：新建 .well-known 权限应为 0o755，实际 {oct(m['wk'])}"
assert m["acme"] == 0o755, f"S55 M27-01 失败：新建 acme-challenge 权限应为 0o755，实际 {oct(m['acme'])}"
assert m["file"] == 0o644, f"S55 M27-01 失败：新建探针文件权限应为 0o644，实际 {oct(m['file'])}"
PY
  [[ ! -e $site_dir/.well-known ]] || { echo 'S55 M27-01 失败：全新新建的 .well-known 未清理' >&2; exit 1; }

  # 场景 B：既有 .well-known 权限为 0750 时不得改写其权限，仅新建的 acme-challenge 设为 0755。
  mkdir -m 0750 "$site_dir/.well-known"
  chmod 0750 "$site_dir/.well-known"
  run_webroot_mode_probe "$lab/modes_b.json"
  python3 -I - "$lab/modes_b.json" "$site_dir/.well-known" <<'PY'
import json, os, pathlib, stat, sys
m = json.loads(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"))
assert m["wk"] == 0o750, f"S55 M27-01 失败：既有 .well-known 权限被误改，期望 0o750，实际 {oct(m['wk'])}"
assert m["acme"] == 0o755, f"S55 M27-01 失败：新建 acme-challenge 权限应为 0o755，实际 {oct(m['acme'])}"
after = stat.S_IMODE(os.stat(sys.argv[2]).st_mode)
assert after == 0o750, f"S55 M27-01 失败：清理后既有 .well-known 权限改变，实际 {oct(after)}"
PY
  [[ -d $site_dir/.well-known && ! -e $site_dir/.well-known/acme-challenge ]] ||
    { echo 'S55 M27-01 失败：清理后未保留既有 .well-known 或残留 acme-challenge' >&2; exit 1; }
  echo '通过 S55 M27-01 全局 umask 077 下 webroot 预检新建目录权限为 0755 且保留既有目录权限'
)
test_s55_m27_04_preflight_catches_http_exception() (
  # S55-P2-65（M27-04）：Caddy/relay/webroot 预检遇到非 HTTP 横幅（BadStatusLine）或截断响应（IncompleteRead）时，
  # 必须捕获 http.client.HTTPException，不抛出 Python 堆栈，并在多目标探测时继续探测次目标。
  local lab
  lab=$(mktemp -d)
  trap 'rm -rf -- "$lab"' EXIT
  local site_dir="$lab/site"
  local public_ip=8.8.8.8 ip_validation='' ip_webroot="$site_dir" ip_relay_listen=''
  mkdir -p "$site_dir"
  chmod 0755 "$site_dir"
  source <(sed -n '
    /^say() /p
    /^die() /p
    /^preflight_caddy_admin_http() {$/,/^activate_ip_certificate() {$/ { /^activate_ip_certificate() {/!p; }
  ' "$src")
  read -r ssh_port trunc_port relay_port proxy_port web_port < <(python3 -I - <<'PY'
import socket
socks, ports = [], []
for _ in range(5):
    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    s.bind(("127.0.0.1", 0))
    ports.append(s.getsockname()[1])
    socks.append(s)
for s in socks:
    s.close()
print(*ports)
PY
  )
  # 启动两个原始 TCP 假服务端：一个返回 SSH 横幅（触发 BadStatusLine），一个返回截断正文（触发 IncompleteRead）。
  python3 -I - "$ssh_port" "$trunc_port" "$lab/raw.ready" <<'PY' &
import pathlib, socket, sys, threading
ssh_port, trunc_port, ready = int(sys.argv[1]), int(sys.argv[2]), sys.argv[3]
def serve_raw(port, payload, max_conn):
    srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    srv.bind(("127.0.0.1", port))
    srv.listen(8)
    srv.settimeout(12)
    try:
        for _ in range(max_conn):
            try:
                conn, _ = srv.accept()
            except socket.timeout:
                break
            try:
                conn.settimeout(2)
                try:
                    conn.recv(1024)
                except OSError:
                    pass
                conn.sendall(payload)
            finally:
                conn.close()
    finally:
        srv.close()
t1 = threading.Thread(target=serve_raw, args=(ssh_port, b"SSH-2.0-OpenSSH_9.6\r\n", 8), daemon=True)
t2 = threading.Thread(target=serve_raw, args=(trunc_port, b"HTTP/1.1 200 OK\r\nContent-Length: 200\r\n\r\nhi", 8), daemon=True)
t1.start(); t2.start()
pathlib.Path(ready).write_text("ok", encoding="utf-8")
t1.join(12); t2.join(12)
PY
  local raw_pid=$!
  trap 'kill "$raw_pid" 2>/dev/null || true; wait "$raw_pid" 2>/dev/null || true; rm -rf -- "$lab"' EXIT
  for _ in $(seq 1 50); do [[ -f $lab/raw.ready ]] && break; sleep 0.05; done

  # 1) Caddy 预检探测 SSH 横幅与截断响应均应返回非零且不得打印 Python 堆栈。
  local rc=0
  for p in "$ssh_port" "$trunc_port"; do
    set +e
    preflight_caddy_admin_http "127.0.0.1:$p" >"$lab/caddy_$p.log" 2>&1
    rc=$?
    set -e
    if [[ $rc == 0 ]]; then
      echo "S55 M27-04 失败：Caddy 预检误放行非 HTTP/截断端口 $p" >&2; exit 1
    fi
    if grep -Eq 'Traceback|BadStatusLine|IncompleteRead|HTTPException' "$lab/caddy_$p.log"; then
      echo "S55 M27-04 失败：Caddy 预检漏捕 HTTPException 抛出堆栈（端口 $p）：" >&2
      cat "$lab/caddy_$p.log" >&2
      exit 1
    fi
  done

  # 2) relay 与 webroot 单目标探测 SSH 横幅与截断响应均须干净报中文错且无堆栈。
  for p in "$ssh_port" "$trunc_port"; do
    set +e
    (
      set -e
      export COLAB_FLEET_PREFLIGHT_HTTP_ADDR="127.0.0.1:$p"
      ip_validation=relay ip_relay_listen="127.0.0.1:$relay_port"
      preflight_ip_validation
    ) >"$lab/relay_$p.log" 2>&1
    rc=$?
    set -e
    if [[ $rc == 0 ]] || grep -Eq 'Traceback|BadStatusLine|IncompleteRead' "$lab/relay_$p.log" || ! grep -Fq '反代转发预检未通过' "$lab/relay_$p.log"; then
      echo "S55 M27-04 失败：relay 预检遇非 HTTP/截断响应未优雅处理（端口 $p）：" >&2
      cat "$lab/relay_$p.log" >&2
      exit 1
    fi

    set +e
    (
      set -e
      export COLAB_FLEET_PREFLIGHT_HTTP_ADDR="127.0.0.1:$p"
      ip_validation=webroot ip_webroot="$site_dir"
      preflight_ip_validation
    ) >"$lab/webroot_$p.log" 2>&1
    rc=$?
    set -e
    if [[ $rc == 0 ]] || grep -Eq 'Traceback|BadStatusLine|IncompleteRead' "$lab/webroot_$p.log" || ! grep -Fq '网站目录预检未通过' "$lab/webroot_$p.log"; then
      echo "S55 M27-04 失败：webroot 预检遇非 HTTP/截断响应未优雅处理（端口 $p）：" >&2
      cat "$lab/webroot_$p.log" >&2
      exit 1
    fi
    [[ ! -e $site_dir/.well-known ]] || { echo 'S55 M27-04 失败：webroot 预检异常后残留临时目录' >&2; exit 1; }
  done

  # 3) 双目标探测：首目标返回 SSH 横幅（BadStatusLine），次目标为有效反代/站点 -> 不中断循环并成功通过预检。
  python3 -I - "$proxy_port" "$relay_port" "$public_ip" "$lab/proxy2.ready" <<'PY' &
import http.server, pathlib, sys, urllib.request
proxy_port, relay_port, expect_host, ready = int(sys.argv[1]), int(sys.argv[2]), sys.argv[3], sys.argv[4]
opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
class Proxy(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if self.headers.get("Host", "").split(":", 1)[0] == expect_host and self.path.startswith("/.well-known/acme-challenge/"):
            with opener.open(f"http://127.0.0.1:{relay_port}{self.path}", timeout=2) as r:
                body = r.read()
                self.send_response(r.status); self.end_headers(); self.wfile.write(body); return
        self.send_response(404); self.end_headers()
    def log_message(self, *_): pass
srv = http.server.HTTPServer(("127.0.0.1", proxy_port), Proxy)
pathlib.Path(ready).write_text("ok", encoding="utf-8")
srv.timeout = 10; srv.handle_request(); srv.server_close()
PY
  local proxy2_pid=$!
  for _ in $(seq 1 50); do [[ -f $lab/proxy2.ready ]] && break; sleep 0.05; done
  (
    set -e
    export COLAB_FLEET_PREFLIGHT_HTTP_ADDR="127.0.0.1:$ssh_port,127.0.0.1:$proxy_port"
    ip_validation=relay ip_relay_listen="127.0.0.1:$relay_port"
    preflight_ip_validation
  ) >"$lab/relay_fallback.log" 2>&1 || {
    echo 'S55 M27-04 失败：relay 首目标非 HTTP 响应中断了次目标探测' >&2
    cat "$lab/relay_fallback.log" >&2
    kill "$proxy2_pid" 2>/dev/null || true
    exit 1
  }
  wait "$proxy2_pid" || true

  python3 -I - "$web_port" "$site_dir" "$public_ip" "$lab/web2.ready" <<'PY' &
import http.server, pathlib, sys
web_port, root, expect_host, ready = int(sys.argv[1]), pathlib.Path(sys.argv[2]), sys.argv[3], sys.argv[4]
class Static(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if self.headers.get("Host", "").split(":", 1)[0] == expect_host and self.path.startswith("/.well-known/acme-challenge/"):
            target = root / self.path.lstrip("/")
            if target.is_file():
                self.send_response(200); self.end_headers(); self.wfile.write(target.read_bytes()); return
        self.send_response(404); self.end_headers()
    def log_message(self, *_): pass
srv = http.server.HTTPServer(("127.0.0.1", web_port), Static)
pathlib.Path(ready).write_text("ok", encoding="utf-8")
srv.timeout = 10; srv.handle_request(); srv.server_close()
PY
  local web2_pid=$!
  for _ in $(seq 1 50); do [[ -f $lab/web2.ready ]] && break; sleep 0.05; done
  (
    set -e
    export COLAB_FLEET_PREFLIGHT_HTTP_ADDR="127.0.0.1:$trunc_port,127.0.0.1:$web_port"
    ip_validation=webroot ip_webroot="$site_dir"
    preflight_ip_validation
  ) >"$lab/webroot_fallback.log" 2>&1 || {
    echo 'S55 M27-04 失败：webroot 首目标截断响应中断了次目标探测' >&2
    cat "$lab/webroot_fallback.log" >&2
    kill "$web2_pid" 2>/dev/null || true
    exit 1
  }
  wait "$web2_pid" || true
  echo '通过 S55 M27-04 Caddy/relay/webroot 预检捕获 HTTPException 且不中断次目标探测'
)
test_s55_m27_05_caddy_preflight_requires_nonempty_http_servers() (
  # S55-P2-66（M27-05）：Caddy 预检必须请求 /config/apps/http/servers 且要求 200 非空 JSON 对象，拒绝 {} / null / 无 HTTP 服务。
  local lab
  lab=$(mktemp -d)
  trap 'rm -rf -- "$lab"' EXIT
  source <(sed -n '
    /^say() /p
    /^die() /p
    /^preflight_caddy_admin_http() {$/,/^preflight_caddy_docker_containers() {$/ { /^preflight_caddy_docker_containers() {/!p; }
  ' "$src")
  read -r p_empty p_null p_no_http p_ok < <(python3 -I - <<'PY'
import socket
socks, ports = [], []
for _ in range(4):
    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    s.bind(("127.0.0.1", 0))
    ports.append(s.getsockname()[1])
    socks.append(s)
for s in socks:
    s.close()
print(*ports)
PY
  )
  python3 -I - "$p_empty" "$p_null" "$p_no_http" "$p_ok" "$lab/servers.ready" <<'PY' &
import http.server, pathlib, sys, threading
p_empty, p_null, p_no_http, p_ok = map(int, sys.argv[1:5])
ready = sys.argv[5]
def run_one(port, handler_cls):
    srv = http.server.HTTPServer(("127.0.0.1", port), handler_cls)
    srv.timeout = 10
    srv.handle_request()
    srv.server_close()
class EmptyObj(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200); self.send_header("Content-Type", "application/json"); self.end_headers()
        self.wfile.write(b"{}")
    def log_message(self, *_): pass
class NullBody(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200); self.send_header("Content-Type", "application/json"); self.end_headers()
        if self.path == "/config/":
            self.wfile.write(b'{"admin":{"listen":"127.0.0.1:2019"}}')
        else:
            self.wfile.write(b"null")
    def log_message(self, *_): pass
class NonHttpCaddy(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/config/":
            self.send_response(200); self.end_headers(); self.wfile.write(b'{"apps":{}}')
        else:
            self.send_response(404); self.end_headers()
    def log_message(self, *_): pass
class ValidServers(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/config/apps/http/servers":
            self.send_response(200); self.send_header("Content-Type", "application/json"); self.end_headers()
            self.wfile.write(b'{"srv0":{"listen":[":80"]}}')
        else:
            self.send_response(404); self.end_headers()
    def log_message(self, *_): pass
threads = [
    threading.Thread(target=run_one, args=(p_empty, EmptyObj), daemon=True),
    threading.Thread(target=run_one, args=(p_null, NullBody), daemon=True),
    threading.Thread(target=run_one, args=(p_no_http, NonHttpCaddy), daemon=True),
    threading.Thread(target=run_one, args=(p_ok, ValidServers), daemon=True),
]
for t in threads: t.start()
pathlib.Path(ready).write_text("ok", encoding="utf-8")
for t in threads: t.join(12)
PY
  local srv_pid=$!
  trap 'kill "$srv_pid" 2>/dev/null || true; wait "$srv_pid" 2>/dev/null || true; rm -rf -- "$lab"' EXIT
  for _ in $(seq 1 50); do [[ -f $lab/servers.ready ]] && break; sleep 0.05; done

  if preflight_caddy_admin_http "127.0.0.1:$p_empty"; then
    echo 'S55 M27-05 失败：Caddy 预检误放行空对象 {}' >&2; exit 1
  fi
  if preflight_caddy_admin_http "127.0.0.1:$p_null"; then
    echo 'S55 M27-05 失败：Caddy 预检误放行 /config/apps/http/servers 为 null 的实例' >&2; exit 1
  fi
  if preflight_caddy_admin_http "127.0.0.1:$p_no_http"; then
    echo 'S55 M27-05 失败：Caddy 预检误放行无 HTTP 服务列表（404）的实例' >&2; exit 1
  fi
  preflight_caddy_admin_http "127.0.0.1:$p_ok" ||
    { echo 'S55 M27-05 失败：有效非空 /config/apps/http/servers 未通过预检' >&2; exit 1; }

  # 若内核支持无 root unshare，则同时验证跨 netns 探针拒绝空 {}。
  if command -v unshare >/dev/null 2>&1 && unshare -Urn -- true 2>/dev/null; then
    unshare -Ur -- bash -euo pipefail -s "$src" "$lab" <<'NS_TEST'
src=$1 lab=$2
source <(sed -n '/^preflight_caddy_admin_in_netns() {$/,/^preflight_caddy_docker_containers() {$/ { /^preflight_caddy_docker_containers() {/!p; }' "$src")
rm -f "$lab/ns-empty-obj.ready"
unshare -n -- python3 -I - "$lab/ns-empty-obj.ready" <<'PY' &
import fcntl, http.server, pathlib, socket, struct, sys
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
fcntl.ioctl(s.fileno(), 0x8914, struct.pack("16sH14s", b"lo\0", 0x1 | 0x8 | 0x40, b"\0" * 14))
s.close()
class EmptyCaddy(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200); self.send_header("Content-Type", "application/json"); self.end_headers()
        self.wfile.write(b"{}")
    def log_message(self, *_): pass
srv = http.server.HTTPServer(("127.0.0.1", 2019), EmptyCaddy)
pathlib.Path(sys.argv[1]).write_text("ok", encoding="utf-8")
srv.timeout = 10; srv.handle_request(); srv.server_close()
PY
empty_pid=$!
trap 'kill "$empty_pid" 2>/dev/null || true; wait "$empty_pid" 2>/dev/null || true' EXIT
for _ in $(seq 1 50); do [[ -f $lab/ns-empty-obj.ready ]] && break; sleep 0.05; done
if preflight_caddy_admin_in_netns "$empty_pid"; then
  echo 'S55 M27-05 失败：跨 netns Caddy 预检误放行空对象 {}' >&2
  exit 1
fi
NS_TEST
  else
    echo '[跳过] S55 M27-05 跨 netns 子项：当前环境限制非特权 unshare -Urn，跳过跨 netns 空对象探测'
  fi
  echo '通过 S55 M27-05 Caddy 预检强制校验 /config/apps/http/servers 非空对象并拒绝空配置与无 HTTP 服务实例'
)
test_s55_m27_06_implicit_auto_rollback_on_failure() (
  # S55-P2-67（M27-06）：旧版已启自动续期但缺失 ip-validation（隐式 auto）的实例，
  # 在三处失败回滚分支（setup_ok 失败 / cert_fresh 未加载 / 签发失败）均须删除新写入的坏配置恢复隐式 auto，
  # 同时保留“原文件损坏不拷回”与“首签失败保留首次配置”的既有语义。
  local lab
  lab=$(mktemp -d)
  trap 'rm -rf -- "$lab"' EXIT
  local app="$lab/app" conf="$lab/conf" tmp="$lab/tmp"
  local ip_dir="$app/ip-https" ip_acme_dir="$conf/ip-acme"
  local ip_unit="$lab/ip.conf" ip_renew_unit="$lab/colab-fleet-ip-renew"
  local ip_ca_bundle="$lab/root.pem"
  local service=fixture.service public_ip=8.8.8.8 public_port=8443
  local ip_validation=auto ip_webroot='' ip_relay_listen='' ip_method_given=1
  local marker='星穹算力台 VPS 安装器 1'
  local user
  user=$(id -gn)
  mkdir -p "$app" "$conf" "$tmp" "$ip_dir"
  touch "$ip_unit"
  printf '%s\n' "$marker" >"$conf/managed"
  printf '%s %s\n' "$public_ip" "$public_port" >"$conf/ip-https"
  printf '%s\n' "$public_ip" >"$ip_dir/auto-renew"

  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 30 -subj /CN=S55Root \
    -addext basicConstraints=critical,CA:TRUE -keyout "$lab/root.key" -out "$ip_ca_bundle" 2>/dev/null
  openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -subj /CN=S55Issuer \
    -keyout "$lab/issuer.key" -out "$lab/issuer.csr" 2>/dev/null
  printf 'basicConstraints=critical,CA:TRUE,pathlen:0\nkeyUsage=critical,keyCertSign,cRLSign\n' >"$lab/issuer.ext"
  openssl x509 -req -in "$lab/issuer.csr" -CA "$ip_ca_bundle" -CAkey "$lab/root.key" -set_serial 21 -days 20 \
    -extfile "$lab/issuer.ext" -out "$lab/issuer.pem" 2>/dev/null
  openssl ecparam -name prime256v1 -genkey -noout -out "$ip_dir/key.pem" 2>/dev/null
  openssl req -new -key "$ip_dir/key.pem" -subj "/CN=$public_ip" -out "$lab/leaf.csr" 2>/dev/null
  printf 'subjectAltName=IP:%s\nbasicConstraints=critical,CA:FALSE\nextendedKeyUsage=serverAuth\n' "$public_ip" >"$lab/leaf.ext"
  openssl x509 -req -in "$lab/leaf.csr" -CA "$lab/issuer.pem" -CAkey "$lab/issuer.key" -set_serial 22 -days 6 \
    -extfile "$lab/leaf.ext" -out "$lab/long.pem" 2>/dev/null
  cat "$lab/issuer.pem" >>"$lab/long.pem"
  openssl x509 -req -in "$lab/leaf.csr" -CA "$lab/issuer.pem" -CAkey "$lab/issuer.key" -set_serial 23 -days 1 \
    -extfile "$lab/leaf.ext" -out "$lab/short.pem" 2>/dev/null
  cat "$lab/issuer.pem" >>"$lab/short.pem"

  source <(sed -n '
    /^say() /p
    /^die() /p
    /^# IP_METHOD_BEGIN$/,/^# IP_METHOD_END$/p
    /^ip_renew_service() {$/,/^}$/p
    /^ip_renew_timer() {$/,/^}$/p
    /^ip_cert_trusted() {$/,/^}$/p
    /^renew_ip_certificate() {$/,/^ip_ready() {$/ { /^ip_ready() {/!p; }
  ' "$src")
  require_managed() { :; }
  check_ip_files() { :; }
  ip_require_support() { :; }
  ip_renew_layout() { :; }
  ip_listener_owned() { return 0; }
  occupied() { return 1; }
  stat() { if [[ $1 == -c && $2 == %u ]]; then echo 0; else command stat "$@"; fi; }
  issue_ip_certificate() { return 1; }
  local rc=0

  # 路径 1（renew_rc != 0）：隐式 auto + 证书 <=60h，切换 relay 签发失败必须删除失效 ip-validation。
  cp "$lab/short.pem" "$ip_dir/cert.pem"
  rm -f "$conf/ip-validation"
  set +e
  (
    set -e
    ip_cert_loaded() { return 0; }
    systemctl() { return 0; }
    ip_validation=relay ip_webroot='' ip_relay_listen=127.0.0.1:18088
    activate_ip_certificate
  ) >"$lab/p1.log" 2>&1
  rc=$?
  set -e
  if [[ $rc == 0 || -e $conf/ip-validation ]]; then
    echo 'S55 M27-06 路径 1 失败：隐式 auto 签发失败后残留了坏策略 ip-validation' >&2; exit 1
  fi

  # 路径 2（!setup_ok）：隐式 auto + systemctl enable 失败，必须删除刚写入的 ip-validation。
  rm -f "$conf/ip-validation"
  set +e
  (
    set -e
    ip_cert_loaded() { return 0; }
    systemctl() { [[ $1 != enable ]]; }
    ip_validation=alpn ip_webroot='' ip_relay_listen=''
    activate_ip_certificate
  ) >"$lab/p2.log" 2>&1
  rc=$?
  set -e
  if [[ $rc == 0 || -e $conf/ip-validation ]]; then
    echo 'S55 M27-06 路径 2 失败：隐式 auto 启用定时器失败后残留了坏策略 ip-validation' >&2; exit 1
  fi

  # 路径 3（cert_fresh 但 ! ip_cert_loaded）：隐式 auto + 证书 >60h 但面板未加载证书，必须删除刚写入的 ip-validation。
  cp "$lab/long.pem" "$ip_dir/cert.pem"
  rm -f "$conf/ip-validation"
  set +e
  (
    set -e
    ip_cert_loaded() { return 1; }
    systemctl() { return 0; }
    ip_validation=http ip_webroot='' ip_relay_listen=''
    activate_ip_certificate
  ) >"$lab/p3.log" 2>&1
  rc=$?
  set -e
  if [[ $rc == 0 || -e $conf/ip-validation ]]; then
    echo 'S55 M27-06 路径 3 失败：隐式 auto 证书未加载报错后残留了坏策略 ip-validation' >&2; exit 1
  fi

  # 反向保护 1：原文件损坏时（非缺失），签发失败不得删除也不得拷回损坏原文件。
  cp "$lab/short.pem" "$ip_dir/cert.pem"
  printf 'corrupted\n' >"$conf/ip-validation"
  set +e
  (
    set -e
    ip_cert_loaded() { return 0; }
    systemctl() { return 0; }
    ip_validation=alpn ip_webroot='' ip_relay_listen=''
    activate_ip_certificate
  ) >"$lab/p4.log" 2>&1
  rc=$?
  set -e
  [[ $rc != 0 && -f $conf/ip-validation && $(head -n 1 "$conf/ip-validation") == alpn ]] ||
    { echo 'S55 M27-06 反向保护 1 失败：损坏原文件场景不应删除新配置或拷回损坏原文件' >&2; exit 1; }

  # 反向保护 2：首次开启自动续期（had_auto_renew=0）签发失败时，仍须保留首次配置以便重试。
  rm -f "$ip_dir/auto-renew" "$conf/ip-validation"
  set +e
  (
    set -e
    ip_cert_loaded() { return 0; }
    systemctl() { return 0; }
    ip_validation=http ip_webroot='' ip_relay_listen=''
    activate_ip_certificate
  ) >"$lab/p5.log" 2>&1
  rc=$?
  set -e
  [[ $rc != 0 && -f $ip_dir/auto-renew && -f $conf/ip-validation && $(head -n 1 "$conf/ip-validation") == http ]] ||
    { echo 'S55 M27-06 反向保护 2 失败：首次开启自动续期失败时未保留首次配置' >&2; exit 1; }
  echo '通过 S55 M27-06 旧版隐式 auto 切换失败三处回滚分支均清理坏策略，且保留损坏原文件与首签语义'
)
test_s84_bug05_docker_dualstack_ipv6_port80_detection() (
  # S84 BUG-05：验证 suggest_relay_listen 与 preflight_caddy_docker_containers 均能识别双栈 [::]:80-> 与 :::80-> 容器端口映射，
  # 同时拒绝 UDP 80、非 80 端口（如 [::]:8080->）与仅回环绑定。
  local lab
  lab=$(mktemp -d)
  trap 'rm -rf -- "$lab"' EXIT
  local bin_dir="$lab/bin"
  local sock="$lab/docker.sock"
  mkdir -p "$bin_dir"
  # 创建真实 Unix 域套接字满足 [[ -S $sock && ! -L $sock ]] 检查。
  python3 -I - "$sock" <<'PY'
import socket, sys
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
s.bind(sys.argv[1])
s.close()
PY
  cat >"$bin_dir/docker" <<'STUB'
#!/usr/bin/env bash
set -eu
if [[ $1 == ps ]]; then
  printf '%s\n' "${FAKE_DOCKER_PS:-}"
elif [[ $1 == inspect ]]; then
  if [[ $* == *'.NetworkSettings.Networks'* ]]; then
    printf '172.28.0.1\n'
  elif [[ $* == *'.State.Pid'* ]]; then
    printf '4242\n'
  fi
fi
STUB
  chmod 0755 "$bin_dir/docker"

  source <(sed -n '
    /^suggest_relay_listen() {$/,/^}$/p
    /^preflight_caddy_docker_containers() {$/,/^}$/p
  ' "$src")
  local docker_sock="$sock" public_ip=198.51.100.10
  local PATH="$bin_dir:$PATH"
  local probed_pid=''
  preflight_caddy_admin_in_netns() { probed_pid=$1; return 0; }

  local mapping got
  for mapping in '[::]:80->80/tcp' ':::80->80/tcp' '0.0.0.0:80->80/tcp'; do
    FAKE_DOCKER_PS="deadbeef1234 ${mapping}"
    export FAKE_DOCKER_PS
    got=$(suggest_relay_listen)
    [[ $got == '172.28.0.1:18080' ]] ||
      { echo "S84 BUG-05 失败：suggest_relay_listen 未识别 ${mapping}，实际=${got}" >&2; exit 1; }
    probed_pid=''
    preflight_caddy_docker_containers ||
      { echo "S84 BUG-05 失败：preflight_caddy_docker_containers 未识别 ${mapping}" >&2; exit 1; }
    [[ $probed_pid == '4242' ]] ||
      { echo "S84 BUG-05 失败：未探测预期容器 PID=4242，实际=${probed_pid}" >&2; exit 1; }
  done

  for mapping in '[::]:8080->80/tcp' '[::]:80->80/udp' '127.0.0.1:80->80/tcp'; do
    FAKE_DOCKER_PS="deadbeef1234 ${mapping}"
    export FAKE_DOCKER_PS
    got=$(suggest_relay_listen)
    [[ $got == '127.0.0.1:18080' ]] ||
      { echo "S84 BUG-05 失败：suggest_relay_listen 误匹配了 ${mapping}，实际=${got}" >&2; exit 1; }
    if preflight_caddy_docker_containers; then
      echo "S84 BUG-05 失败：preflight_caddy_docker_containers 误匹配了 ${mapping}" >&2; exit 1
    fi
  done
  echo '通过 S84 BUG-05 Docker 80 端口容器探测支持双栈 [::]:80-> 与 :::80-> 并拒绝非 80/UDP 映射'
)
if [[ ${2:-} == --nginx-only ]]; then
  test_host_nginx_challenge
  test_s54_p1_45_ip_validation_preflight_and_rollback
  test_s55_m27_01_webroot_dir_mode_under_umask_077
  test_s55_m27_04_preflight_catches_http_exception
  test_s55_m27_05_caddy_preflight_requires_nonempty_http_servers
  test_s55_m27_06_implicit_auto_rollback_on_failure
  test_s84_bug05_docker_dualstack_ipv6_port80_detection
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
    # P1-45：已有自动续期且存在合法旧策略时，新策略签发失败必须回滚原策略而不覆写破坏。
    [[ $(<request-options) == "$expected" ]]
    [[ $(head -n 1 "$conf/ip-validation") == auto ]]
    # 模拟该策略已通过签发落盘，再验证定时器新进程从磁盘重读策略而不依赖内存变量。
    printf '%s\n%s\n' "$method" "$expected_line2" >"$conf/ip-validation"
    ip_validation=auto ip_webroot='' ip_relay_listen=''
    : >request-options
    failure_case renew_ip_certificate
    [[ $(<request-options) == "$expected" ]]
    printf 'auto\n\n' >"$conf/ip-validation"
    assert_served short.pem "$ip_ca_bundle"
  done
  [[ $(<"$work/site/index.html") == 保留内容 ]]
  echo '通过 自动、Caddy 协作及反代转发策略均传给签发器，签发失败回滚原策略且定时续期重读磁盘策略'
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
test_s54_p1_45_ip_validation_preflight_and_rollback
test_s55_m27_01_webroot_dir_mode_under_umask_077
test_s55_m27_04_preflight_catches_http_exception
test_s55_m27_05_caddy_preflight_requires_nonempty_http_servers
test_s55_m27_06_implicit_auto_rollback_on_failure
test_s84_bug05_docker_dualstack_ipv6_port80_detection
