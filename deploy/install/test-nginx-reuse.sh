#!/usr/bin/env bash
# 全新、无外网的一次性 Debian/systemd 容器，预装 Nginx、Certbot、OpenSSL。
# 参数：安装脚本、发行目录、版本、Pebble 可执行文件（已验证 v2.10.3）。
set -euo pipefail
[[ ${NEXUS_INSTALLER_DISPOSABLE:-} == 1 && $EUID == 0 && -f /run/.containerenv ]] || {
  echo '本回归需要显式指定的一次性 Podman 容器。' >&2; exit 1;
}
script=$(realpath "$1"); assets=$(realpath "$2"); version=$3
pebble=$(realpath "$4")
tmp=$(mktemp -d); pebble_pid=''
cleanup() {
  if [[ -n $pebble_pid ]]; then kill "$pebble_pid" 2>/dev/null || true; wait "$pebble_pid" 2>/dev/null || true; fi
  rm -rf "$tmp"
}
trap cleanup EXIT
port=18768
panel=panel.fleet.example.test
replacement=next.fleet.example.test
denied=denied.fleet.example.test
previous=previous.example.test
run() { bash "$script" "$@"; }
refuse() {
  local expected=$1
  shift
  if run "$@" > "$tmp/refusal.log" 2>&1; then
    echo "应当拒绝的操作却成功了：$*" >&2; return 1
  fi
  if ! grep -F -- "$expected" "$tmp/refusal.log"; then
    cat "$tmp/refusal.log" >&2
    echo "未收到预期提示：$expected" >&2; return 1
  fi
}
wait_for() {
  local attempt
  for attempt in {1..50}; do if "$@"; then return 0; fi; sleep .2; done
  echo "等待失败：$*" >&2; return 1
}
panel_ready() {
  local host=$1
  curl -fsS --resolve "$host:443:127.0.0.1" "https://$host/api/ready" |
    python3 -c 'import json,sys; assert json.load(sys.stdin)["ready"] is True'
}
fingerprint() {
  openssl s_client -connect 127.0.0.1:443 -servername "$1" </dev/null 2>/dev/null |
    openssl x509 -noout -fingerprint -sha256
}
old_site=/etc/nginx/sites-available/existing
[[ ! -e $old_site && ! -e /etc/colab-nexus-v2 ]]
[[ -x $pebble ]]
# Pebble 自己连接 Nginx 80 端口校验 HTTP-01；真实 Certbot 只向本地目录注册和申请。
printf '127.0.0.1 %s %s %s\n' "$panel" "$replacement" "$denied" >> /etc/hosts
openssl req -x509 -nodes -newkey rsa:2048 -days 3 -subj '/CN=fleet-test-acme' \
  -addext 'subjectAltName=DNS:localhost,IP:127.0.0.1' -keyout "$tmp/pebble.key" -out "$tmp/pebble.crt" 2>/dev/null
cat > "$tmp/pebble.json" <<JSON
{"pebble":{"listenAddress":"127.0.0.1:14000","managementListenAddress":"127.0.0.1:15000",
 "certificate":"$tmp/pebble.crt","privateKey":"$tmp/pebble.key","httpPort":80,"tlsPort":443,
 "domainBlocklist":["$denied"],"retryAfter":{"authz":1,"order":1}}}
JSON
PEBBLE_VA_NOSLEEP=1 PEBBLE_WFE_NONCEREJECT=0 "$pebble" -config "$tmp/pebble.json" > "$tmp/pebble.log" 2>&1 &
pebble_pid=$!
wait_for curl --cacert "$tmp/pebble.crt" -fs -o "$tmp/authority.pem" https://127.0.0.1:15000/roots/0
install -m 0644 "$tmp/authority.pem" /usr/local/share/ca-certificates/fleet-qa-issuer.crt
install -m 0644 "$tmp/pebble.crt" /usr/local/share/ca-certificates/fleet-qa-directory.crt
update-ca-certificates >/dev/null 2>&1
mkdir -p /etc/letsencrypt
printf '%s\n' 'server = https://127.0.0.1:14000/dir' > /etc/letsencrypt/cli.ini
export REQUESTS_CA_BUNDLE=/etc/ssl/certs/ca-certificates.crt
site_tls=/etc/nginx/fleet-qa-original-site
install -d -m 0700 "$site_tls"
openssl req -x509 -nodes -newkey rsa:2048 -days 3 -subj "/CN=$previous" \
  -addext "subjectAltName=DNS:$previous" -keyout "$site_tls/previous.key" -out "$site_tls/previous.crt" 2>/dev/null
cat > "$old_site" <<NGINX
server {
    listen 80;
    listen 443 ssl;
    server_name $previous *.tenant.example.test;
    ssl_certificate $site_tls/previous.crt;
    ssl_certificate_key $site_tls/previous.key;
    location / { return 200 "existing-site"; }
}
NGINX
ln -s "$old_site" /etc/nginx/sites-enabled/existing
nginx -t
systemctl enable --now nginx
systemctl reload nginx
pid=$(systemctl show nginx -p MainPID --value)
existing_hash=$(sha256sum "$old_site")
existing_sites() {
  [[ "$(systemctl show nginx -p MainPID --value)" == "$pid" && "$(sha256sum "$old_site")" == "$existing_hash" ]]
  [[ "$(curl -fsS -H "Host: $previous" http://127.0.0.1/)" == existing-site ]]
  [[ "$(curl -fsS --cacert "$site_tls/previous.crt" --resolve "$previous:443:127.0.0.1" "https://$previous/")" == existing-site ]]
}
for attempt in {1..30}; do
  if [[ "$(curl -fsS -H "Host: $previous" http://127.0.0.1/)" == existing-site ]]; then break; fi
  sleep .1
done
existing_sites
unknown=unmatched.example.test
unknown_http=$(curl -s -H "Host: $unknown" http://127.0.0.1/api/ready)
# 未知名称必定与原站证书不匹配，仅在这一个负面用例中检查应用层默认站点。
unknown_https=$(curl -ksS --resolve "$unknown:443:127.0.0.1" "https://$unknown/api/ready")
run --install --mode simulation --port "$port" --tag "$version" --assets-dir "$assets"
python3 - "$port" <<'PY'
import json, secrets, sys, urllib.request
url = f"http://127.0.0.1:{sys.argv[1]}/api/auth/setup"
body = json.dumps({"password": secrets.token_urlsafe(32)}).encode()
with urllib.request.urlopen(urllib.request.Request(url, body, {"Content-Type": "application/json"})):
    pass
PY
run --bind-domain "$panel"
existing_sites
wait_for panel_ready "$panel"
[[ "$(curl -s -o /dev/null -w '%{http_code}' --resolve "$panel:80:127.0.0.1" "http://$panel/")" =~ ^30[178]$ ]]
[[ "$(curl -s -H "Host: $unknown" http://127.0.0.1/api/ready)" == "$unknown_http" ]]
[[ "$(curl -ksS --resolve "$unknown:443:127.0.0.1" "https://$unknown/api/ready")" == "$unknown_https" ]]
echo '首次接入通过，原 HTTPS/HTTP 站点与未知 Host 保持隔离。'
prior_fingerprint=$(fingerprint "$panel")
run --bind-domain "$panel"
[[ "$(fingerprint "$panel")" == "$prior_fingerprint" ]]
prior_config=$(nginx -T 2>/dev/null | sha256sum)
refuse '域名已由已有 Nginx 站点管理' --bind-domain "$previous"
refuse '域名已由已有 Nginx 站点管理' --bind-domain any.tenant.example.test
refuse '签发失败' --bind-domain "$denied"
[[ "$(cat /etc/colab-nexus-v2/domain)" == "$panel" ]]
[[ "$(nginx -T 2>/dev/null | sha256sum)" == "$prior_config" ]]
panel_ready "$panel"
existing_sites
echo '重复绑定、域名冲突、签发失败回滚通过。'

# 真正强制续签一次；检查在线 Nginx 已切换新证书，而不仅是磁盘上的文件变化。
cert_name=$(certbot certificates -d "$panel" | sed -n 's/^ *Certificate Name: //p')
[[ -n $cert_name && $cert_name != *$'\n'* ]]
renewal_file=/etc/letsencrypt/renewal/$cert_name.conf
new_hook='renew_hook = /usr/local/bin/colab-fleet --reload-certificate'
grep -Fxq "$new_hook" "$renewal_file"
sed -i '/^renew_hook = /c\renew_hook = test "${COLAB_FLEET_NGINX_TRANSACTION:-}" = 1 || { nginx -t && systemctl reload nginx; }' "$renewal_file"
run --bind-domain "$panel"
grep -Fxq "$new_hook" "$renewal_file"
[[ "$(fingerprint "$panel")" == "$prior_fingerprint" ]]
echo '已迁移旧续签钩子，沿用当前证书。'
renew() { certbot renew --non-interactive --force-renewal --no-random-sleep-on-renew --cert-name "$cert_name"; }
renew
changed_certificate() { [[ "$(fingerprint "$panel")" != "$prior_fingerprint" ]]; }
wait_for changed_certificate
panel_ready "$panel"; existing_sites
echo 'Certbot 已续签并自动平滑加载新证书。'

# 续期可能与运维准备站点配置同时发生，证书应落盘，外站的未发布变更仍需人工决定。
prior_fingerprint=$(fingerprint "$panel")
cp "$old_site" "$tmp/existing.loaded"
sed -i 's/return 200 "existing-site"/return 200 "operator-draft"/' "$old_site"
[[ "$(curl -fsS -H "Host: $previous" http://127.0.0.1/)" == existing-site ]]
renew > "$tmp/renew-pending.log" 2>&1 || true
issued_fingerprint=$(openssl x509 -in "/etc/letsencrypt/live/$cert_name/fullchain.pem" -noout -fingerprint -sha256)
[[ $issued_fingerprint != "$prior_fingerprint" ]]
for attempt in {1..10}; do
  [[ "$(curl -fsS -H "Host: $previous" http://127.0.0.1/)" == existing-site ]]
  [[ "$(fingerprint "$panel")" == "$prior_fingerprint" ]]
  sleep .1
done
grep -F 'colab-fleet --reload-certificate' "$tmp/renew-pending.log" >/dev/null
colab-fleet --status | grep -F 'colab-fleet --reload-certificate' >/dev/null
cp "$tmp/existing.loaded" "$old_site"
colab-fleet --reload-certificate
serves_issued_certificate() { [[ "$(fingerprint "$panel")" == "$issued_fingerprint" ]]; }
wait_for serves_issued_certificate
panel_ready "$panel"; existing_sites
echo '续签遇到原站待确认的修改时保留新证，管理员复核并重载后新证生效。'
run --bind-domain "$replacement"
panel_ready "$replacement"; existing_sites
[[ "$(curl -ksS --resolve "$panel:443:127.0.0.1" "https://$panel/api/ready")" == "$unknown_https" ]]
run --remove
[[ ! -e /etc/colab-nexus-v2 && -f /var/lib/colab-nexus-v2/nexus_v2.db ]]
existing_sites
[[ "$(curl -s -H "Host: $unknown" http://127.0.0.1/api/ready)" == "$unknown_http" ]]
[[ "$(curl -ksS --resolve "$replacement:443:127.0.0.1" "https://$replacement/api/ready")" == "$unknown_https" ]]
echo '更换域名、卸载后原站可用，Nginx 主进程始终未重启。'

# 第二种布局只有原 HTTP 站点。新面板会拥有首个 TLS 监听，未知 Host 仍应拒绝。
sed -i '/listen 443 ssl;/d; /ssl_certificate/d' "$old_site"
systemctl reload nginx
no_https() { [[ -z $(ss -Hln 'sport = :443') ]]; }
wait_for no_https
run --install --mode simulation --port "$port" --tag "$version" --assets-dir "$assets"
run --bind-domain "$panel"
panel_ready "$panel"
[[ "$(curl -fsS -H "Host: $previous" http://127.0.0.1/)" == existing-site ]]
[[ "$(curl -ksS -o /dev/null -w '%{http_code}' --resolve "$unknown:443:127.0.0.1" "https://$unknown/api/ready")" == 404 ]]
cp "$old_site" "$tmp/existing.loaded"
sed -i 's/return 200 "existing-site"/return 200 "not-yet-loaded"/' "$old_site"
refuse '尚未' --bind-domain "$replacement"
[[ "$(curl -fsS -H "Host: $previous" http://127.0.0.1/)" == existing-site ]]
panel_ready "$panel"
cp "$tmp/existing.loaded" "$old_site"
systemctl reload nginx
run --remove
wait_for no_https
[[ "$(systemctl show nginx -p MainPID --value)" == "$pid" ]]
echo '仅有原 HTTP 站点时，新建 HTTPS 监听拒绝未知域名，卸载后关闭该监听。'
