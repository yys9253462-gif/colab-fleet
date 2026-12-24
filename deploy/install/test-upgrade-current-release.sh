#!/usr/bin/env bash
# 只在临时目录复现真实 upgrade/fetch_binary，网络、数据库门禁和 systemd 都是本地夹具。
set -euo pipefail
script=$(realpath "${1:-install.sh}")
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
repo=yys9253462-gif/colab-fleet official_repo=$repo
case $(uname -m) in
  x86_64) asset=colab-nexus-v2-linux-amd64;;
  aarch64|arm64) asset=colab-nexus-v2-linux-arm64;;
  *) exit 77;;
esac
size=${TEST_RELEASE_BYTES:-262144}
[[ $size =~ ^[0-9]+$ ]] && ((size>=1024 && size<=67108864)) || exit 2
mkdir -p "$work/releases"
for ver in v1.0.0 v1.0.1; do
  dir="$work/releases/$ver"
  mkdir "$dir"
  printf '%s\n' "$ver" > "$dir/$asset"
  truncate -s "$size" "$dir/$asset"
  printf '#!/bin/bash\n# %s\n# --process-panel-update\nprintf "%%s\\n" --reload-certificate\n' "$ver" > "$dir/install.sh"
  (cd "$dir"; sha256sum "$asset" install.sh > SHA256SUMS.txt)
done
source <(sed -n '/^valid_tag()/p; /^https_get()/,/^install_cli()/ { /^install_cli()/!p; }' "$script")
# 临时备份也留在本夹具；不调用真实服务、读取机器配置或写系统目录。
source <(sed -n '/^rollback_switched_upgrade() {$/,/^}$/p; /^upgrade() {$/,/^}$/p; /^ip_upgrade_ready() {$/,/^}$/p' "$script" | sed "s|/var/backups/colab-nexus-v2|$work/backups|g")
source <(sed -n '/^saved()/p; /^save()/p' "$script")
say(){ printf '%s\n' "$*"; }
die(){ printf '测试安装器：%s\n' "$*" >&2; exit 1; }
require_managed(){ [[ -f $conf/managed ]] || die '夹具未初始化'; }
guard_managed_database(){ :; } # 专用 Python 测试覆盖真实配置门禁。
base_tools(){ :; }
health(){ [[ $health_ok == 1 && $(cat "$state/running") == "$1" ]]; }
wait_health(){ health "$1"; }
check_database(){
  printf 'gate\n' >> "$state/gates"
  [[ -z ${1:-} ]] || printf 'fixture backup\n' > "$1"
}
rollback_database(){ printf '迁移版本一致，保留当前数据库\n'; }
systemctl(){
  if [[ $1 == stop && $2 == "$service" ]]; then return 0; fi
  [[ ( $1 == restart || $1 == start ) && $2 == "$service" ]] || die '意外的 systemd 操作'
  printf 'restart\n' >> "$state/restarts"
  head -n 1 "$app/colab-nexus" > "$state/running"
  health_ok=1
}
nginx_migrate_renew_hook(){ printf '%s\n' "$1" >> "$state/renew"; }
ip_ready(){ return 1; }
ip_listener_owned(){ [[ $label == expired-ip ]]; }
read_ip_settings(){ public_ip=8.8.8.8; public_port=8443; }

# 标准 curl 参数在这里解码，只有本地 release 目录可读；按实际返回体长度计数。
curl(){
  local method=GET url='' out='' headers='' fmt='' name='' file='' code=200 bytes=0
  while (($#)); do
    case "$1" in
      --head|-I) method=HEAD;;
      -D|--dump-header) headers=$2; shift;;
      -o|--output) out=$2; shift;;
      -w|--write-out) fmt=$2; shift;;
      https://*) url=$1;;
    esac
    shift
  done
  case "$url" in
    "https://api.github.com/repos/$repo/releases/latest")
      name=latest
      printf '{"tag_name":"%s","prerelease":false,"draft":false}' "$published" > "$state/metadata"
      file=$state/metadata;;
    "https://github.com/$repo/releases/download/$published/"*)
      name=${url##*/}
      case "$name" in "$asset"|install.sh|SHA256SUMS.txt) file="$release/$name";; *) return 22;; esac;;
    *) die "测试不允许此 URL";;
  esac
  if [[ $name == "$unavailable" ]]; then
    printf '%s %s 0 unavailable\n' "$method" "$name" >> "$state/requests"
    return 22
  fi
  if [[ $method == GET ]]; then
    bytes=$(wc -c < "$file")
    [[ -n $out ]] || die '测试下载缺少目标文件'
    cp -- "$file" "$out"
  elif [[ -n $out ]]; then
    : > "$out"
  fi
  [[ -z $headers ]] || printf 'HTTP/1.1 200 Fixture\r\n\r\n' > "$headers"
  printf '%s %s %s\n' "$method" "$name" "$bytes" >> "$state/requests"
  printf '%s' "${fmt//'%{http_code}'/$code}"
}

verify_round(){
  local label=$1
  state="$work/$label"; tmp="$state/tmp"; app="$state/app"; conf="$state/conf"
  mkdir -p "$tmp" "$app" "$conf"
  service=演练.service port=8765 mode=live action=upgrade offline='' health_ok=1 unavailable=''
  tag=v1.0.0 published=$tag
  printf '%s\n' "$repo" > "$conf/repo"
  printf '%s\n' "$port" > "$conf/port"
  printf '%s\n' "$mode" > "$conf/mode"
  printf '%s\n' "$tag" > "$conf/tag"; printf '%s\n' "$tag" > "$state/running"
  touch "$conf/managed" "$state/requests" "$state/restarts" "$state/gates"
  cp -- "$work/releases/$tag/$asset" "$app/colab-nexus"
  cp -- "$work/releases/$tag/install.sh" "$app/install.sh"; chmod +x "$app/colab-nexus" "$app/install.sh"
  case "$label" in
    same-latest) tag='';;
    damaged-binary) printf 'wrong local file\n' > "$app/colab-nexus";;
    damaged-menu) printf '#!/bin/bash\n# wrong\n' > "$app/install.sh";;
    new-version) published=v1.0.1; tag='';;
    offline|offline-corrupt) offline="$state/release";;
    manifest-unavailable) unavailable=SHA256SUMS.txt;;
    program-unavailable) printf 'wrong local file\n' > "$app/colab-nexus"; unavailable="$asset";;
    health-needs-repair) health_ok=0;;
    same-nginx|incompatible-nginx)
      touch "$conf/nginx-site"; printf '%s\n' 'fixture.example.invalid' > "$conf/domain";;
    incompatible-panel) action=process-panel-update;;
    incompatible-ip) mkdir "$app/ip-https";touch "$app/ip-https/auto-renew";;
    incompatible-validation) echo alpn >"$conf/ip-validation";;
    expired-ip|other-listener|valid-broken)
      ip_dir=$app/ip-https
      mkdir "$ip_dir"
      echo '8.8.8.8 8443' >"$conf/ip-https"
      echo '8.8.8.8' >"$ip_dir/auto-renew"
      local days=-1
      if [[ $label == valid-broken ]]; then days=1; fi
      openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -subj /CN=fixture \
        -keyout "$state/test.key" -out "$state/test.csr" 2>/dev/null
      echo subjectAltName=IP:8.8.8.8 >"$state/san"
      openssl x509 -req -in "$state/test.csr" -signkey "$state/test.key" -days "$days" -extfile "$state/san" -out "$ip_dir/cert.pem" 2>/dev/null
      published=v1.0.1; tag='';;
    missing-check|duplicate-check|same-pinned|fresh) :;;
    *) die '未知测试场景';;
  esac
  release="$state/release"; cp -a -- "$work/releases/$published" "$release"
  case "$label" in
    expired-ip|other-listener|valid-broken)
      printf '\nenable_ip() { :; }\nrenew_ip_certificate() { :; }\n' >>"$release/install.sh"
      (cd "$release"; sha256sum "$asset" install.sh > SHA256SUMS.txt);;
    missing-check) awk '$2!="install.sh"' "$work/releases/$published/SHA256SUMS.txt" > "$release/SHA256SUMS.txt";;
    duplicate-check) cat "$work/releases/$published/SHA256SUMS.txt" >> "$release/SHA256SUMS.txt";;
    offline-corrupt) printf 'corrupt fixture\n' >> "$release/$asset";;
    incompatible-nginx|incompatible-panel)
      # 即使摘要匹配，已启用的现有维护功能仍需和目标菜单兼容。
      printf '#!/bin/bash\nexit 0\n' > "$release/install.sh"
      cp -- "$release/install.sh" "$app/install.sh"
      (cd "$release"; sha256sum "$asset" install.sh > SHA256SUMS.txt);;
  esac
  local rc=0
  if [[ $label == fresh ]]; then
    (set -e; fetch_binary) >"$state/result" 2>&1 || rc=$?
  else
    (set -e; upgrade) >"$state/result" 2>&1 || rc=$?
  fi
  local heads gets payload_bytes manifests menus restarts
  read -r heads gets payload_bytes manifests menus < <(awk -v a="$asset" '
    $2==a && $1=="HEAD"{h++} $2==a && $1=="GET"{g++; b+=$3}
    $2=="SHA256SUMS.txt" && $1=="GET"{m++} $2=="install.sh"{s++}
    END{print h+0,g+0,b+0,m+0,s+0}' "$state/requests")
  restarts=$(wc -l < "$state/restarts")
  printf '%s code=%s binary_HEAD=%s binary_GET=%s binary_bytes=%s manifest_GET=%s menu_requests=%s restarts=%s\n' \
    "$label" "$rc" "$heads" "$gets" "$payload_bytes" "$manifests" "$menus" "$restarts"
  case "$label" in
    other-listener|valid-broken)
      [[ $rc != 0 && $restarts == 2 && $(saved tag) == v1.0.0 ]] || return 1;;
    expired-ip)
      [[ $rc == 0 && $restarts == 1 && $(saved tag) == v1.0.1 ]] && grep -q '证书已过期' "$state/result" || return 1;;
    same-latest|same-pinned|same-nginx)
      [[ $rc == 0 && $heads == 0 && $gets == 0 && $payload_bytes == 0 && $manifests == 1 && $menus == 0 && $restarts == 0 ]] || return 1
      grep -Fq '当前已是' "$state/result" || return 1
      if [[ $label == same-latest ]]; then grep -q '^GET latest ' "$state/requests" || return 1; fi
      if [[ $label == same-nginx ]]; then grep -Fxq 'fixture.example.invalid' "$state/renew" || return 1; fi;;
    manifest-unavailable|missing-check|duplicate-check|program-unavailable|offline-corrupt|incompatible-nginx|incompatible-panel|incompatible-ip|incompatible-validation)
      [[ $rc != 0 && $restarts == 0 ]] && ! grep -q '当前已是' "$state/result" || return 1
      if [[ $label == offline-corrupt ]]; then [[ ! -s $state/requests ]] || return 1; fi
      if [[ $label == incompatible-nginx ]]; then grep -q 'Nginx 续签' "$state/result" || return 1; fi
      if [[ $label == incompatible-ip ]]; then grep -q '不支持公网 IP 证书续期' "$state/result" || return 1; fi
      if [[ $label == incompatible-validation ]]; then grep -q '不支持当前证书验证方式' "$state/result" || return 1; fi
      if [[ $label == incompatible-panel ]]; then grep -q '不支持面板更新' "$state/result" || return 1; fi;;
    fresh)
      [[ $rc == 0 && $gets == 1 && $payload_bytes == "$size" ]] && cmp -s "$tmp/binary" "$release/$asset" && cmp -s "$tmp/install.sh" "$release/install.sh";;
    offline)
      [[ $rc == 0 && ! -s $state/requests && $restarts == 0 ]] || return 1;;
    *)
      [[ $rc == 0 && $restarts == 1 && -s $state/gates ]] || return 1
      cmp -s "$app/colab-nexus" "$release/$asset" && cmp -s "$app/install.sh" "$release/install.sh" || return 1
      [[ $(saved tag) == "$published" ]] || return 1
      if [[ $label == damaged-binary || $label == new-version ]]; then [[ $gets -ge 1 && $payload_bytes -ge $size ]] || return 1; fi;;
  esac
}
failures=0
for label in expired-ip other-listener valid-broken same-latest same-pinned same-nginx damaged-binary damaged-menu new-version manifest-unavailable missing-check duplicate-check program-unavailable offline offline-corrupt health-needs-repair incompatible-nginx incompatible-panel incompatible-ip incompatible-validation fresh; do
  if ! verify_round "$label"; then printf '未通过 %s\n' "$label" >&2; failures=$((failures+1)); fi
done
((failures==0))

# 使用真实 SQLite 单独验证失败回滚，不能只看模拟服务重启次数。
bash "$(dirname "$0")/test-upgrade-rollback.sh" "$script"
