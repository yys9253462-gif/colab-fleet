def hf_fetch(operation):
    """首次匿名，仅在官方端点明确拒绝授权或限流时，用本次启动配置重试一次。"""
    import os
    from urllib.parse import urlsplit

    try:
        return operation(token=False)
    except Exception as exc:
        # SDK 可能将 HTTP 错误包装为本地未命中。仅查看显式异常链，不解析错误文案。
        cause = exc
        for _ in range(4):
            response = getattr(cause, "response", None)
            if response is not None or cause.__cause__ is None:
                break
            cause = cause.__cause__
        if getattr(response, "status_code", None) not in (401, 403, 429):
            raise
        if os.environ.get("NEXUS_HF_AUTH") != "1":
            raise
        from huggingface_hub import constants
        official = "https://huggingface.co"
        for endpoint in (os.environ.get("HF_ENDPOINT") or official, constants.ENDPOINT or official):
            if endpoint.rstrip("/").lower() != official:
                raise
        url = getattr(response, "url", None)
        if url:
            origin = urlsplit(str(url))
            if origin.scheme != "https" or origin.netloc.lower() != "huggingface.co":
                raise
        token = os.environ.get("HF_TOKEN", "").strip()
        if not token:
            raise
    return operation(token=token, endpoint=official)
