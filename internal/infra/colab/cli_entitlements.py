"""使用官方 Colab SDK 同步账号。子进程仅向 Go 回传约定字段。"""
import contextlib
import json
import logging
import math
import os
import re
import sys


_QUOTA_PROJECT_RE = re.compile(r"^[a-z][a-z0-9-]{4,28}[a-z0-9]$")


def _read_bounded(raw, limit):
    chunks = []
    total = 0
    while total <= limit:
        part = raw.read(min(8192, limit + 1 - total), decode_content=True)
        if not part:
            break
        chunks.append(part)
        total += len(part)
    return b"".join(chunks)


def subscription(session):
    try:
        kwargs = {
            "timeout": 2,
            "max_allowed_time": 3,
            "allow_redirects": False,
            "stream": True,
        }
        quota_project = os.getenv("COLAB_NEXUS_QUOTA_PROJECT", "")
        if quota_project and _QUOTA_PROJECT_RE.fullmatch(quota_project):
            kwargs["headers"] = {"X-Goog-User-Project": quota_project}
        with session.get("https://colaboratory.googleapis.com/v1beta/subscription", **kwargs) as response:
            if response.status_code not in (200, 401, 403):
                return "unavailable"
            raw = _read_bounded(response.raw, 32768)
            if len(raw) > 32768:
                return "unavailable"
            doc = json.loads(raw)
            if response.status_code != 200:
                if any(x.get("reason") == "SERVICE_DISABLED" for x in doc.get("error", {}).get("details", [])):
                    return "api_disabled"
                return "permission_denied"
            tier = doc.get("tier")
            if tier in ("SUBSCRIPTION_TIER_FREE", "SUBSCRIPTION_TIER_PRO", "SUBSCRIPTION_TIER_PRO_PLUS"):
                return tier
            return "unknown"
    except Exception:
        return "unavailable"


def usage(client):
    raw = client._issue_request("https://colab.research.google.com/tun/m/ccu-info",
                                schema=dict, allow_redirects=False)
    result = {}
    # 全链路保留 4 位小数精度，避免过早截断为两位小数导致账本与燃速校准失真。
    for key in ("currentBalance", "consumptionRateHourly"):
        number = raw[key]
        if type(number) not in (int, float) or not math.isfinite(number) or number < 0:
            raise ValueError()
        result[key] = round(number, 4)
    count = raw["assignmentsCount"]
    if type(count) is not int or count < 0:
        raise ValueError()
    result["assignmentsCount"] = count
    for key in ("eligibleGpus", "ineligibleGpus", "eligibleTpus", "ineligibleTpus"):
        items = raw.get(key)
        if isinstance(items, list) and len(items) <= 64 and all(
            isinstance(x, str) and re.fullmatch("[A-Z]{1,3}[0-9]{1,4}[A-Z]?[0-9]{0,2}", x.strip().upper())
            for x in items
        ):
            result[key] = [x.strip().upper() for x in items]
    return result


def collect(adc, probe, emit):
    # 缺少 SDK 或私有调用不兼容时由 Go 退回 colab usage。真实 HTTP 错误不得被重试掩盖。
    try:
        from colab_cli.auth import AuthProvider, get_credentials
        from colab_cli.client import Client, Prod
    except ImportError:
        raise SystemExit(78)
    if not adc and not hasattr(Client, "_issue_request"):
        raise SystemExit(78)
    if adc != bool(os.getenv("GOOGLE_APPLICATION_CREDENTIALS")):
        raise ValueError()
    session = get_credentials(provider=AuthProvider.ADC if adc else AuthProvider.OAUTH2)
    if not adc:
        try:
            info = usage(Client(Prod(), session))
        except (TypeError, AttributeError) as exc:
            if getattr(exc, "response", None) is not None:
                raise
            raise SystemExit(78) from None
        emit(info)
    if probe:
        emit(subscription(session))


if __name__ == "__main__":
    logging.disable(logging.CRITICAL)
    output = sys.stdout
    def send(value):
        print(json.dumps(value, allow_nan=False), file=output, flush=True)
    # 屏蔽官方库的交互提示、HTTP 诊断和异常原文，避免私有账号数据出现在同步日志；
    # 重定向至 os.devnull 真实黑洞流而非 None，防止依赖库直接调用 .write()/.flush()/.isatty() 抛 AttributeError。
    with open(os.devnull, "w", encoding="utf-8") as devnull, contextlib.redirect_stdout(devnull), contextlib.redirect_stderr(devnull):
        try:
            collect(sys.argv[1] == "adc", sys.argv[2] == "probe", send)
        except Exception as exc:
            code = getattr(getattr(exc, "response", None), "status_code", 0)
            if code in (400, 401, 403, 412, 429, 502, 503, 504):
                send({"http": code})
            raise SystemExit(1)
