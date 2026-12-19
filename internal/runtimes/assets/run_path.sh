_nh="${HOME:-}"; while [ "$_nh" != "/" ] && [ "${_nh%/}" != "$_nh" ]; do _nh="${_nh%/}"; done
_nexus_safe_path() {
  local p="$1" _nl="" _cr=""
  _nl=$(printf '\n_'); _nl="${_nl%_}"
  _cr=$(printf '\r')
  case "$p" in /*) ;; *) return 1 ;; esac
  case "$p" in *"$_nl"*|*"$_cr"*) return 1 ;; esac
  [ "$(printf '%s' "$p" | LC_ALL=C tr -d '\001-\037\177')" = "$p" ] || return 1
  case "$p/" in /|//|/tmp/|/var/tmp/|/dev/shm/|/opt/|/usr/|/var/|/etc/|/run/|*//*|*/../*|*/./*) return 1 ;; esac
  while [ -n "$p" ]; do
    [ ! -L "$p" ] || return 1
    p="${p%/*}"
  done
}
if ! _nexus_safe_path "$_nh"; then _nh=""; fi
if [ -n "${NEXUS_RUN_DIR:-}" ]; then
  while [ "$NEXUS_RUN_DIR" != "/" ] && [ "${NEXUS_RUN_DIR%/}" != "$NEXUS_RUN_DIR" ]; do NEXUS_RUN_DIR="${NEXUS_RUN_DIR%/}"; done
fi
