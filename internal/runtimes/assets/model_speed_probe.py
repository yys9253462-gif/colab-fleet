"""从本次探活的模型清单和同端口 Prometheus 样本读取分阶段累计速度。"""
import base64
import json
import math
import os
import re
import subprocess


LIMIT = 1024 * 1024
LLAMA = {
    "tokens_predicted_total", "tokens_predicted_seconds_total",
    "prompt_tokens_total", "prompt_seconds_total",
}
VLLM = {
    "request_generation_tokens_sum", "request_generation_tokens_count",
    "request_generation_tokens_bucket", "request_success_total",
    "request_decode_time_seconds_sum", "request_decode_time_seconds_count",
    "request_prefill_kv_computed_tokens_sum", "request_prefill_kv_computed_tokens_count",
    "request_prefill_time_seconds_sum", "request_prefill_time_seconds_count",
}
LABEL = re.compile(r'([a-zA-Z_]\w*)=("(?:[^"\\]|\\["\\n])*")')
SAMPLE = re.compile(r'(\w+:\w+)(?:\{(.*)\})?\s+(\S+)(?:\s+\d+)?')


def served_models(data):
    if not isinstance(data, dict):
        return []
    if isinstance(data.get("data"), list):
        ids = [item.get("id") for item in data["data"][:10] if isinstance(item, dict)]
    else:
        ids = [data.get("model")]
    # 模型清单与探针共用逐行协议，控制字符和字段分隔符不能进入标记行。
    return [v for v in ids if isinstance(v, str) and 0 < len(v) <= 512
            and v.isprintable() and v.strip() == v and "," not in v]


def parse_labels(raw):
    labels = {}
    pos = 0
    while pos < len(raw):
        match = LABEL.match(raw, pos)
        if match is None or match[1] in labels:
            return None
        try:
            labels[match[1]] = json.loads(match[2])
        except json.JSONDecodeError:
            return None
        pos = match.end()
        if pos < len(raw):
            if raw[pos] != ",":
                return None
            pos += 1
    return labels


def metric_groups(body, engine, model):
    groups = {}
    is_llama = engine == "llama-server"
    prefix = "llamacpp:" if is_llama else "vllm:"
    wanted = LLAMA if is_llama else VLLM
    for line in body.splitlines():
        if len(line) > 4096 or not line.startswith(prefix):
            continue
        match = SAMPLE.fullmatch(line)
        if match is None:
            continue
        key = match[1][len(prefix):]
        if key not in wanted:
            continue
        labels = parse_labels(match[2] or "")
        if labels is None:
            continue
        if is_llama:
            if labels:
                continue
        elif labels.pop("model_name", None) != model:
            continue
        group = labels.pop("engine", "")
        if key == "request_generation_tokens_bucket":
            # 零 token 请求没有首 token 可扣。老版没有零桶时，一桶为空同样能证明没有零输出。
            boundary = labels.pop("le", "")
            if boundary not in ("0", "0.0", "1", "1.0"):
                continue
            key = "at_most_" + boundary[0]
        elif key == "request_success_total":
            reason = labels.pop("finished_reason", "")
            if reason not in ("stop", "length"):
                continue
            key = "finished_" + reason
        if labels:
            continue
        try:
            value = float(match[3])
        except ValueError:
            value = None
        values = groups.setdefault(group, {})
        if key in values or value is None or not math.isfinite(value) or value < 0:
            values[key] = None
        else:
            values[key] = value
    return list(groups.values())


def vllm_totals(values, stage):
    tokens = "request_generation_tokens" if stage == "decode" else "request_prefill_kv_computed_tokens"
    seconds = "request_" + stage + "_time_seconds"
    count = values.get(tokens + "_count")
    total = values.get(tokens + "_sum")
    elapsed = values.get(seconds + "_sum")
    if (count is None or not count.is_integer() or count != values.get(seconds + "_count")
            or total is None or not total.is_integer() or elapsed is None):
        return None
    if stage == "decode":
        if "at_most_0" in values and values["at_most_0"] is None:
            return None
        empty = values.get("at_most_0")
        if empty is None:
            # 普通 stop / length 结束的文本生成会产出首 token。存在无法判断的取消或异常时留空。
            normal = (values.get("finished_stop") or 0) + (values.get("finished_length") or 0)
            if count != normal and values.get("at_most_1") != 0 and not (count == 1 and total > 0):
                return None
            empty = 0.0
        if not empty.is_integer():
            return None
        if empty > count:
            return None
        total -= count - empty
    if total < 0 or (count == 0 and (total or elapsed)):
        return None
    return total, elapsed


def rate(groups, engine, stage):
    total = elapsed = 0.0
    for values in groups:
        if engine == "llama-server":
            keys = (("tokens_predicted_total", "tokens_predicted_seconds_total") if stage == "decode"
                    else ("prompt_tokens_total", "prompt_seconds_total"))
            pair = (values.get(keys[0]), values.get(keys[1]))
        else:
            pair = vllm_totals(values, stage)
        if not pair or None in pair:
            return ""
        total += pair[0]
        elapsed += pair[1]
    speed = total / elapsed if elapsed > 0 else 0.0
    return format(speed, ".10g") if speed > 0 and math.isfinite(speed) else ""


def read_metrics(port):
    # curl 的总超时覆盖慢速响应；从管道限量读取，不缓存任意长度的指标正文。
    with subprocess.Popen(["curl", "--noproxy", "*", "-fsS", "--max-time", "2",
                           "--write-out", r"\n%{http_code} %{content_type}", f"http://127.0.0.1:{port}/metrics"],
                          stdout=subprocess.PIPE, stderr=subprocess.DEVNULL) as proc:
        body = proc.stdout.read(LIMIT + 1)
        if len(body) > LIMIT:
            proc.kill()
            try:
                proc.wait(timeout=2)
            except subprocess.TimeoutExpired:
                pass
            return ""
        if proc.wait() != 0:
            return ""
    data, _, status = body.rpartition(b"\n")
    if status.split(b";", 1)[0].strip().lower() not in (b"200 text/plain", b"200 application/openmetrics-text"):
        return ""
    return data.decode("utf-8")


def main():
    with open(os.environ["NEXUS_RESP_FILE"], encoding="utf-8") as f:
        ids = served_models(json.loads(f.read(65536)))
    if ids:
        print("__NEXUS_SERVED_MODELS__:" + ",".join(ids), flush=True)
    engine = os.environ["NEXUS_SPEED_ENGINE"]
    if engine not in ("llama-server", "vllm"):
        return
    model = base64.b64decode(os.environ["NEXUS_SPEED_MODEL"]).decode("utf-8")
    if model not in ids or (engine == "llama-server" and ids != [model]):
        return
    body = read_metrics(int(os.environ["NEXUS_SPEED_PORT"]))
    groups = metric_groups(body, engine, model)
    generation, prompt = rate(groups, engine, "decode"), rate(groups, engine, "prefill")
    if generation or prompt:
        source = "llamacpp_metrics" if engine == "llama-server" else "vllm_metrics"
        print(f"__NEXUS_SPEED__:{source},{generation},{prompt}")


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, RecursionError, KeyError):
        pass
