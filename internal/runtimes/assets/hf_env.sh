# 未显式指定端点时允许沿用宿主机预配镜像，但非官方地址一律剥离官方令牌并禁用隐式令牌防外泄。
NEXUS_HF_ENDPOINT="{{HF_ENDPOINT}}"
NEXUS_HF_TOKEN="{{HF_TOKEN}}"
[ -n "${NEXUS_HF_ENDPOINT:-}" ] && export HF_ENDPOINT="$NEXUS_HF_ENDPOINT"
export NEXUS_HF_AUTH=0
unset HF_TOKEN HUGGING_FACE_HUB_TOKEN HUGGINGFACE_HUB_TOKEN
_hf_endpoint="${HF_ENDPOINT:-}"
while [ "${_hf_endpoint%/}" != "$_hf_endpoint" ]; do _hf_endpoint="${_hf_endpoint%/}"; done
case "$(printf '%s' "$_hf_endpoint" | LC_ALL=C tr '[:upper:]' '[:lower:]')" in
  https://huggingface.co) export HF_ENDPOINT=https://huggingface.co ;;
  "") [ -z "${HF_ENDPOINT:-}" ] || _hf_endpoint=invalid ;;
  *) _hf_endpoint=invalid ;;
esac
case "$_hf_endpoint" in
  invalid) export HF_HUB_DISABLE_IMPLICIT_TOKEN=1 ;;
  *)
    unset HF_HUB_DISABLE_IMPLICIT_TOKEN
    if [ -n "$NEXUS_HF_TOKEN" ]; then export HF_TOKEN="$NEXUS_HF_TOKEN" HUGGING_FACE_HUB_TOKEN="$NEXUS_HF_TOKEN" NEXUS_HF_AUTH=1; fi ;;
esac
unset NEXUS_HF_TOKEN
