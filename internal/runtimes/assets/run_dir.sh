{{RUN_PATH}}
if [ -n "${NEXUS_RUN_DIR:-}" ]; then
  _nexus_safe_path "$NEXUS_RUN_DIR" || { echo "[安全拦截] 私有运行目录路径非法" >&2; exit 1; }
  [ ! -L "$NEXUS_RUN_DIR" ] || { echo "[安全拦截] 私有运行目录存在符号链接" >&2; exit 1; }
  mkdir -p "$NEXUS_RUN_DIR" && [ -d "$NEXUS_RUN_DIR" ] && [ ! -L "$NEXUS_RUN_DIR" ] && [ -O "$NEXUS_RUN_DIR" ] && chmod 700 "$NEXUS_RUN_DIR" || { echo "[安全拦截] 私有运行目录属主异常" >&2; exit 1; }
elif [ -n "$_nh" ] && [ "$_nh" != "/" ] && [ "$_nh" != "/tmp" ] && [ ! -L "$_nh" ] && [ -d "$_nh" ] && [ -O "$_nh" ]; then
  NEXUS_RUN_DIR="$_nh/.cache/colab-nexus/run"
  for _nd in "$_nh/.cache" "$_nh/.cache/colab-nexus" "$NEXUS_RUN_DIR"; do
    [ ! -L "$_nd" ] || { echo "[安全拦截] 私有运行目录存在符号链接" >&2; exit 1; }
    [ -e "$_nd" ] || mkdir -m 700 "$_nd" 2>/dev/null || true
    [ -d "$_nd" ] && [ ! -L "$_nd" ] && [ -O "$_nd" ] || { echo "[安全拦截] 私有运行目录属主异常" >&2; exit 1; }
  done
  chmod 700 "$_nh/.cache/colab-nexus" "$NEXUS_RUN_DIR"
else
  NEXUS_RUN_DIR="/tmp/colab-nexus-run-$(id -u)"
  [ ! -L "$NEXUS_RUN_DIR" ] || { echo "[安全拦截] 私有运行目录存在符号链接" >&2; exit 1; }
  [ -e "$NEXUS_RUN_DIR" ] || mkdir -m 700 "$NEXUS_RUN_DIR" 2>/dev/null || true
  [ -d "$NEXUS_RUN_DIR" ] && [ ! -L "$NEXUS_RUN_DIR" ] && [ -O "$NEXUS_RUN_DIR" ] && chmod 700 "$NEXUS_RUN_DIR" || { echo "[安全拦截] 私有运行目录属主异常" >&2; exit 1; }
fi
export NEXUS_RUN_DIR
