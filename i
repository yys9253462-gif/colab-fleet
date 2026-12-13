#!/usr/bin/env bash
# 首页短命令通过管道传入本文件。整块解析成功后再下载，菜单从 SSH 终端读取输入。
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
  f=$(mktemp /tmp/colab-fleet.XXXXXXXX)
  trap 'rm -f -- "$f"' EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  curl -qfsSL --retry 3 --connect-timeout 10 --max-time 120 --proto '=https' --proto-redir '=https' \
    https://github.com/yys9253462-gif/colab-fleet/releases/latest/download/install.sh -o "$f"
  bash -n "$f"
  "${elevate[@]}" bash "$f"
)
