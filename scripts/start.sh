#!/usr/bin/env bash
# 星穹算力台二代（colab-nexus-v2）Linux / macOS 一键构建与启动脚本（纯 LF）。

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
WEB_DIR="${REPO_ROOT}/web"
BIN_DIR="${REPO_ROOT}/bin"
BIN_PATH="${BIN_DIR}/colab-nexus"
BUILD_TAGS="with_quic,with_utls"

BIND_HOST="${COLAB_NEXUS_HOST:-127.0.0.1}"
BIND_PORT="${COLAB_NEXUS_PORT:-8765}"
PROC_ROLE="${COLAB_NEXUS_ROLE:-all}"
RUN_MODE="${COLAB_NEXUS_MODE:-}"
REBUILD=0
SKIP_WEB=0
DRY_RUN=0

usage() {
  cat <<'EOF'
星穹算力台二代（colab-nexus-v2）一键启动脚本

用法：
  ./scripts/start.sh [选项]

选项：
  --host <地址>       监听主机地址（默认 127.0.0.1，可由 COLAB_NEXUS_HOST 指定）
  --port <端口>       监听端口（默认 8765，可由 COLAB_NEXUS_PORT 指定）
  --role <角色>       进程角色：all | control | gateway | worker（默认 all）
  --mode <模式>       运行模式：live | simulation（留空沿用环境变量或 .env）
  --rebuild           强制重新构建前端资源与静态单二进制
  --skip-web          跳过前端构建，直接复用现有 web/dist
  --dry-run           演练模式：仅打印将执行的命令，不实际构建或启动
  -h, --help          显示本帮助信息
EOF
}

log_info() {
  printf '[星穹启动] %s\n' "$1"
}

log_err() {
  printf '[星穹启动][错误] %s\n' "$1" >&2
}

require_cmd() {
  local cmd="$1"
  local hint="$2"
  if ! command -v "$cmd" >/dev/null 2>&1; then
    log_err "未检测到必需工具「${cmd}」（${hint}）"
    exit 1
  fi
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --host|--port|--role|--mode)
      if [[ $# -lt 2 || -z ${2:-} || ${2:-} == --* ]]; then
        log_err "$1 缺少参数"
        exit 2
      fi;;
  esac
  case "$1" in
    --host)
      BIND_HOST="${2:-}"
      shift 2
      ;;
    --port)
      BIND_PORT="${2:-}"
      shift 2
      ;;
    --role)
      PROC_ROLE="${2:-}"
      shift 2
      ;;
    --mode)
      RUN_MODE="${2:-}"
      shift 2
      ;;
    --rebuild)
      REBUILD=1
      shift
      ;;
    --skip-web)
      SKIP_WEB=1
      shift
      ;;
    --dry-run)
      DRY_RUN=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      log_err "无法识别的参数：$1"
      usage
      exit 2
      ;;
  esac
done

case "${PROC_ROLE}" in
  all|control|gateway|worker) ;;
  *)
    log_err "不支持的进程角色「${PROC_ROLE}」，仅允许 all / control / gateway / worker"
    exit 2
    ;;
esac

if [[ -n "${RUN_MODE}" ]]; then
  case "${RUN_MODE}" in
    live|simulation)
      export COLAB_NEXUS_MODE="${RUN_MODE}"
      ;;
    *)
      log_err "不支持的运行模式「${RUN_MODE}」，仅允许 live / simulation"
      exit 2
      ;;
  esac
fi

if [[ -z "${BIND_HOST}" || "${BIND_HOST}" =~ [[:space:]/\\[:cntrl:]] ]]; then
  log_err "监听主机地址不合法：${BIND_HOST}"
  exit 2
fi

if ! [[ "${BIND_PORT}" =~ ^[1-9][0-9]{0,4}$ ]] || (( BIND_PORT > 65535 )); then
  log_err "监听端口不合法：${BIND_PORT}（范围须为 1~65535）"
  exit 2
fi

build_binary() {
  require_cmd go "请先安装 Go 1.26+"

  if (( SKIP_WEB == 0 )); then
    if (( REBUILD == 1 )) || [[ ! -f "${WEB_DIR}/dist/index.html" ]]; then
      require_cmd pnpm "请先安装 pnpm（或追加 --skip-web 复用已有 web/dist）"
      log_info "正在构建 Vue 3 前端静态资源..."
      if (( DRY_RUN == 1 )); then
        if [[ ! -d "${WEB_DIR}/node_modules" ]]; then
          log_info "[演练模式] (cd ${WEB_DIR} && pnpm install --frozen-lockfile --ignore-scripts --prefer-offline)"
        fi
        log_info "[演练模式] (cd ${WEB_DIR} && pnpm run build)"
      else
        (
          cd "${WEB_DIR}"
          if [[ ! -d "node_modules" ]]; then
            pnpm install --frozen-lockfile --ignore-scripts --prefer-offline
          fi
          pnpm run build
        )
      fi
    fi
  fi

  log_info "正在编译静态单二进制（标签：${BUILD_TAGS}）-> ${BIN_PATH}"
  if (( DRY_RUN == 1 )); then
    log_info "[演练模式] (cd ${REPO_ROOT} && CGO_ENABLED=0 go build -trimpath -tags ${BUILD_TAGS} -ldflags '-s -w' -o ${BIN_PATH} ./cmd/colab-nexus)"
    return
  fi

  mkdir -p "${BIN_DIR}"
  local tmp_bin="${BIN_PATH}.tmp.$$"
  (
    cd "${REPO_ROOT}"
    CGO_ENABLED=0 go build -trimpath -tags "${BUILD_TAGS}" -ldflags "-s -w" -o "${tmp_bin}" ./cmd/colab-nexus
  )
  chmod 0755 "${tmp_bin}"
  mv -f "${tmp_bin}" "${BIN_PATH}"
}

if [[ -d "${BIN_PATH}" ]]; then
  log_err "检测到同名目录占用了二进制路径，请先清理目录：${BIN_PATH}"
  exit 2
fi

if (( REBUILD == 1 )) || [[ ! -f "${BIN_PATH}" || ! -x "${BIN_PATH}" ]]; then
  build_binary
else
  log_info "复用现有单二进制：${BIN_PATH}（如需重编请追加 --rebuild）"
fi

DISPLAY_HOST="${BIND_HOST}"
if [[ "${DISPLAY_HOST}" == "0.0.0.0" || "${DISPLAY_HOST}" == "::" ]]; then
  DISPLAY_HOST="127.0.0.1"
elif [[ $DISPLAY_HOST == *:* && ! ( $DISPLAY_HOST == \[*\] ) ]]; then
  DISPLAY_HOST="[$DISPLAY_HOST]"
fi

log_info "即将启动星穹算力台二代（角色=${PROC_ROLE}，监听=${BIND_HOST}:${BIND_PORT}）"
log_info "控制台地址：http://${DISPLAY_HOST}:${BIND_PORT}"
log_info "健康探针：  http://${DISPLAY_HOST}:${BIND_PORT}/api/health"

if (( DRY_RUN == 1 )); then
  log_info "[演练模式] exec ${BIN_PATH} serve --host ${BIND_HOST} --port ${BIND_PORT} --role ${PROC_ROLE}"
  exit 0
fi

cd "${REPO_ROOT}"
exec "${BIN_PATH}" serve --host "${BIND_HOST}" --port "${BIND_PORT}" --role "${PROC_ROLE}"
