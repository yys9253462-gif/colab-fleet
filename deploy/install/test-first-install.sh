#!/usr/bin/env bash
# 在本机临时目录检查安装计划，保持已有服务、数据和 CLI 原样。
set -euo pipefail
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
original=$(realpath "${1:-install.sh}")
script=$work/install.sh
sed -e "s|^conf=/etc/colab-nexus-v2$|conf=$work/config|" \
    -e "s|^data=/var/lib/colab-nexus-v2$|data=$work/data|" \
    -e "s|^retained_marker=.*|retained_marker=$work/retained|" \
    -e "s|^retained_mode=.*|retained_mode=$work/old-mode|" "$original" > "$script"
fails=0
check() { if "$@"; then printf '通过 %s\n' "$1"; else printf '失败 %s\n' "$1" >&2; fails=$((fails+1)); fi; }
plan() { bash "$script" --dry-run "$@" > "$work/output" 2>&1; }
mode_arg() {
  ! plan --install --mode simulation && grep -q '真实模式' "$work/output"
}
automatic() {
  plan --install && grep -q '模式 live' "$work/output" && grep -q '安装官方 Colab CLI' "$work/output"
}
cli_optional() {
  plan --install --mode live --without-cli && grep -q '跳过官方 Colab CLI' "$work/output" &&
    plan --install --tag v1.0.0 --assets-dir "$work" && grep -q '跳过官方 Colab CLI' "$work/output" &&
    plan --install --assets-dir "$work" --tag v1.0.0 --with-cli && grep -q '安装官方 Colab CLI' "$work/output"
}
interactive() {
  # 端口和域名已给定，只需选择安装并回答 CLI 提示。菜单走真正的伪终端。
  printf '1\nn\n' | timeout 8 script -qec "bash '$script' --dry-run --port auto --domain panel.example.test" /dev/null > "$work/menu" &&
    ! grep -q 'simulation' "$work/menu" && grep -q '真实模式' "$work/menu" && grep -q '模式 live' "$work/menu" && grep -q '跳过官方 Colab CLI' "$work/menu"
}
distinct_local_port() {
  # 本地端口第一次与已选公网端口相同，应重问并采用下一次输入。
  (
    public_ip=8.8.8.8 public_port=8443
    source <(sed -n '/^valid_port() /p; /^ask_port() {$/,/^}$/p' "$script")
    ask() { local reply; read -r reply || return 1; printf '%s\n' "$reply"; }
    [[ $(ask_port <<< $'8443\n8766') == 8766 ]]
  )
}
legacy() {
  mkdir "$work/config"
  printf '%s\n' '星穹算力台 VPS 安装器 1' > "$work/config/managed"
  printf 'simulation\n' > "$work/config/mode"
  printf '8767\n' > "$work/config/port"
  plan --upgrade && grep -q '模式 simulation' "$work/output" &&
    plan --install && grep -q '模式 simulation' "$work/output" &&
    ! plan --upgrade --mode live && grep -q '已有实例' "$work/output"
}
retained_install() {
  mv "$work/config" "$work/previous-config"
  mkdir "$work/data"
  cp "$work/previous-config/managed" "$work/retained"
  ! plan --install && grep -q '旧版卸载保留的数据' "$work/output" &&
    plan --install --mode simulation && grep -q '模式 simulation' "$work/output" &&
    printf 'simulation\n' > "$work/old-mode" &&
    plan --install && grep -q '模式 simulation' "$work/output" &&
    ! plan --install --mode live
}
check mode_arg
check automatic
check cli_optional
check interactive
check distinct_local_port
check legacy
check retained_install
((fails == 0))
