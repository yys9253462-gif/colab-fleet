#!/usr/bin/env bash
# 首页短命令通过管道传入本文件。先锁定官方正式标签并校验完整安装器，再进入菜单。
(
  set -eu
  if ! { exec </dev/tty; } 2>/dev/null; then
    echo '请在 SSH 交互终端中运行此命令。' >&2
    exit 1
  fi
  elevate=()
  if (( EUID )); then
    command -v sudo >/dev/null || { echo '请用 root 登录，或使用有 sudo 权限的账号。' >&2; exit 1; }
    elevate=(sudo)
  fi
  for tool in curl awk sha256sum mktemp; do
    command -v "$tool" >/dev/null || { echo "缺少验证工具 $tool，请安装后重试。" >&2; exit 1; }
  done
  root=https://github.com/yys9253462-gif/colab-fleet/releases
  d=$(mktemp -d /tmp/colab-fleet.XXXXXXXX)
  trap 'rm -rf -- "$d"' EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  request=(curl -q -sS --retry 3 --connect-timeout 10 --max-time 120 --proto '=https' --proto-redir '=https')
  redirect=$("${request[@]}" --head -o /dev/null --write-out '%{http_code} %{redirect_url}' "$root/latest")
  case "${redirect%% *}" in
    301|302|303|307|308) ;;
    *) echo '无法确定官方最新正式版，已取消。' >&2; exit 1;;
  esac
  location=${redirect#* }
  tag=${location#"$root/tag/"}
  number='(0|[1-9][0-9]*)'
  if [[ $tag == "$location" || ${#tag} -gt 48 || ! $tag =~ ^v$number\.$number\.$number$ ]]; then
    echo '发行页未指向同一仓库的正式标签，已取消。' >&2
    exit 1
  fi
  fetch=("${request[@]}" --fail --location --max-filesize 2097152)
  "${fetch[@]}" "$root/download/$tag/SHA256SUMS.txt" -o "$d/SHA256SUMS.txt"
  hash=$(awk -v bom="$(printf '\357\273\277')" '
    NR==1 && index($0,bom)==1 { $0=substr($0,length(bom)+1) }
    { sub(/\r$/, "") }
    $2=="install.sh" || $2=="*install.sh" {
      n++; if (NF!=2 || length($1)!=64 || $1!~/^[[:xdigit:]]+$/) bad=1
      hash=tolower($1)
    }
    END { if (n!=1 || bad) exit 1; print hash }
  ' "$d/SHA256SUMS.txt") || { echo '安装器校验清单无效，已取消。' >&2; exit 1; }
  "${fetch[@]}" "$root/download/$tag/install.sh" -o "$d/install.sh"
  (cd "$d"; printf '%s  install.sh\n' "$hash" | sha256sum --check --status) ||
    { echo '安装器 SHA-256 不匹配，未执行任何安装操作。' >&2; exit 1; }
  bash -n "$d/install.sh"
  "${elevate[@]}" bash "$d/install.sh" --repo yys9253462-gif/colab-fleet --tag "$tag"
)
