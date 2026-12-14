_nh="${HOME:-}"; while [ "$_nh" != "/" ] && [ "${_nh%/}" != "$_nh" ]; do _nh="${_nh%/}"; done
_nexus_safe_path() {
  local p="$1"
  case "$p" in /*) ;; *) return 1 ;; esac
  case "$p/" in /|//|/tmp/|*//*|*/../*|*/./*) return 1 ;; esac
  while [ -n "$p" ]; do
    [ ! -L "$p" ] || return 1
    p="${p%/*}"
  done
}
if ! _nexus_safe_path "$_nh"; then _nh=""; fi
if [ -n "${NEXUS_RUN_DIR:-}" ]; then
  while [ "$NEXUS_RUN_DIR" != "/" ] && [ "${NEXUS_RUN_DIR%/}" != "$NEXUS_RUN_DIR" ]; do NEXUS_RUN_DIR="${NEXUS_RUN_DIR%/}"; done
fi
