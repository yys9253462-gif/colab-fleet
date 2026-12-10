#!/usr/bin/env bash
# 校验损坏的下载能受控重试，持续损坏或离线文件错误时停止。
set -euo pipefail
script=$(realpath "${1:-install.sh}")
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
mkdir "$work/source"
case $(uname -m) in x86_64) asset=colab-nexus-v2-linux-amd64;; aarch64|arm64) asset=colab-nexus-v2-linux-arm64;; *) exit 77;; esac
printf 'fixture binary\n' > "$work/source/$asset"
cp "$script" "$work/source/install.sh"
(cd "$work/source"; sha256sum "$asset" install.sh > SHA256SUMS.txt)
source <(sed -n '/^https_get()/,/^install_cli()/ { /^install_cli()/!p; }' "$script")
say() { printf '%s\n' "$*"; }
die() { printf '%s\n' "$*" >&2; exit 1; }
repo=example/project tag=v1.0.0 offline=''
# 替身只改变网络传输的内容，不绕过发行清单及真实 sha256sum。
https_get() {
  local name=${1##*/}
  [[ $2 == -o ]]
  if [[ $name == "$asset" ]]; then
    printf 'request\n' >> "$tmp/downloads"
    if [[ $broken == always || $(wc -l < "$tmp/downloads") == 1 ]]; then
      printf 'incomplete\n' > "$3"; return
    fi
  fi
  cp "$work/source/$name" "$3"
}
tmp="$work/once"; mkdir "$tmp"; broken=once
(fetch_binary)
cmp "$tmp/binary" "$work/source/$asset"
[[ $(wc -l < "$tmp/downloads") == 2 ]]
tmp="$work/always"; mkdir "$tmp"; broken=always
if (set -e; fetch_binary); then exit 1; fi
[[ ! -e $tmp/binary && $(wc -l < "$tmp/downloads") == 2 ]]
offline="$work/source"; printf 'offline corruption\n' >> "$offline/$asset"
tmp="$work/offline"; mkdir "$tmp"
if (set -e; fetch_binary); then exit 1; fi
[[ ! -e $tmp/binary && ! -e $tmp/downloads ]]
echo '在线重试、持续损坏中止、离线损坏保护均通过'
