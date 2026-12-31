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
    if (data.get("loaded") is False or data.get("reloading") is True
            or data.get("ready") is False or data.get("engine_alive") is False
            or str(data.get("status") or "").strip().lower() in ("loading", "reloading", "restarting", "starting", "error", "unhealthy")):
        return []
    if isinstance(data.get("data"), list):
        ids = [item.get("id") for item in data["data"][:10] if isinstance(item, dict)]
    else:
        ids = [data.get("model")]
    # 模型清单与探针共用逐行协议，控制字符和字段分隔符不能进入标记行。
    return [v for v in ids if isinstance(v, str) and 0 < len(v) <= 512
            and v.isprintable() and v.strip() == v and "," not in v]


def _fmt_pos_rate(val):
    if isinstance(val, (int, float)) and not isinstance(val, bool) and math.isfinite(val) and val > 0:
        return format(float(val), ".10g")
    return ""


def extract_strata_timings(data):
    """兼容识别 Strata 响应体中与 llama.cpp 对齐的 timings 速度统计字段。"""
    if not isinstance(data, dict):
        return "", ""
    t = data.get("timings")
    if not isinstance(t, dict):
        return "", ""
    gen = _fmt_pos_rate(t.get("predicted_per_second"))
    if not gen:
        pn, pms = t.get("predicted_n"), t.get("predicted_ms")
        if isinstance(pn, (int, float)) and isinstance(pms, (int, float)) and pn > 0 and pms > 0:
            gen = _fmt_pos_rate(float(pn) / (float(pms) / 1000.0))
    pre = _fmt_pos_rate(t.get("prompt_per_second"))
    if not pre:
        rn, rms = t.get("prompt_n"), t.get("prompt_ms")
        if isinstance(rn, (int, float)) and isinstance(rms, (int, float)) and rn > 0 and rms > 0:
            pre = _fmt_pos_rate(float(rn) / (float(rms) / 1000.0))
    return gen, pre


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


def _clean_diag(text):
    clean = re.sub(r"[\r\n\t,]+", " ", str(text or "")).strip()
    clean = "".join(ch for ch in clean if ch.isprintable())
    return clean[:160]


def _metrics_busy_state(metrics_body):
    # 基于 /metrics 的 llamacpp:requests_processing 与 requests_deferred 兜底判忙：
    # 返回 True（明确在忙）、False（明确空闲）、None（缺少在途指标无法确认空闲，须保守跳过）。
    if not metrics_body:
        return None
    proc_val = None
    defer_val = 0.0
    for line in metrics_body.splitlines():
        if len(line) > 4096 or not line.startswith("llamacpp:requests_"):
            continue
        match = SAMPLE.fullmatch(line.strip())
        if match is None:
            continue
        key = match[1]
        if key not in ("llamacpp:requests_processing", "llamacpp:requests_deferred"):
            continue
        try:
            val = float(match[3])
        except ValueError:
            return None
        if not math.isfinite(val) or val < 0:
            return None
        if key == "llamacpp:requests_processing":
            proc_val = (proc_val or 0.0) + val
        else:
            defer_val += val
    if proc_val is None:
        return None
    return (proc_val > 0.0) or (defer_val > 0.0)


def _slots_all_busy(port, metrics_body=""):
    with subprocess.Popen(["curl", "--noproxy", "*", "-sS", "--max-time", "1",
                           "--write-out", r"\n%{http_code}", f"http://127.0.0.1:{port}/slots"],
                          stdout=subprocess.PIPE, stderr=subprocess.DEVNULL) as proc:
        raw = proc.stdout.read(65536)
        rc = proc.wait()
    if rc == 0:
        body, _, code = raw.rpartition(b"\n")
        if code.strip() == b"200":
            try:
                slots = json.loads(body.decode("utf-8", errors="replace"))
            except ValueError:
                slots = None
            if isinstance(slots, list) and slots and all(isinstance(s, dict) for s in slots):
                return all(bool(s.get("is_processing")) for s in slots)
    # /slots 非 200（如未启 --slots 返回 501）或结构异常时，走 /metrics 兜底判忙；
    # 若连 /metrics 也无法证实 0 在途请求，必须保守礼让跳过，绝不盲撞忙槽。
    if not metrics_body:
        metrics_body = read_metrics(port)
    busy = _metrics_busy_state(metrics_body)
    return True if busy is None else busy


def _post_semantic_chat(port, payload, timeout_s=6):
    data = json.dumps(payload, ensure_ascii=False).encode("utf-8")
    with subprocess.Popen(["curl", "--noproxy", "*", "-sS", "--max-time", str(int(timeout_s)),
                           "-X", "POST", "-H", "Content-Type: application/json",
                           "--data-binary", "@-", "--write-out", r"\n%{http_code}",
                           f"http://127.0.0.1:{port}/v1/chat/completions"],
                          stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL) as proc:
        try:
            proc.stdin.write(data)
            proc.stdin.close()
        except OSError:
            pass
        raw = proc.stdout.read(65536)
        rc = proc.wait()
    if rc != 0:
        return "000", ""
    body, _, code = raw.rpartition(b"\n")
    return code.strip().decode("ascii", errors="ignore") or "000", body.decode("utf-8", errors="replace")


def _extract_error_message(body):
    try:
        obj = json.loads(body)
        if isinstance(obj, dict):
            err = obj.get("error")
            if isinstance(err, dict):
                return _clean_diag(err.get("message") or err.get("type") or body)
            if isinstance(err, str):
                return _clean_diag(err)
    except ValueError:
        pass
    return _clean_diag(body)


def _has_nan_logprobs(choice):
    lp = choice.get("logprobs")
    if not isinstance(lp, dict):
        return False
    items = lp.get("content")
    if not isinstance(items, list) or not items:
        return False
    finite_seen = False
    first_bad = False
    for idx, item in enumerate(items):
        if not isinstance(item, dict):
            continue
        val = item.get("logprob")
        bad = (val is None) or (not isinstance(val, (int, float))) or (not math.isfinite(float(val)))
        if idx == 0 and bad:
            first_bad = True
        if not bad:
            finite_seen = True
    return first_bad or (not finite_seen)


def _is_degenerate_punctuation_repeat(text):
    stripped = text.strip()
    if len(stripped) < 6:
        return False
    chars = set(stripped)
    if len(chars) != 1:
        return False
    ch = next(iter(chars))
    return (not ch.isalnum()) or ch == "\ufffd"


def _strata_health_gate(health_doc):
    if not isinstance(health_doc, dict):
        return ""
    if (health_doc.get("loaded") is False or health_doc.get("reloading") is True
            or str(health_doc.get("status") or "").strip().lower() in ("loading", "reloading", "restarting", "starting")):
        return "reloading"
    for k in ("active_requests", "in_flight", "running_requests"):
        v = health_doc.get(k)
        if isinstance(v, (int, float)) and not isinstance(v, bool) and v > 0:
            return "busy"
    if health_doc.get("busy") is True:
        return "busy"
    return ""


def run_semantic_probe(port, model, metrics_body="", engine="llama-server", health_doc=None):
    is_strata = engine in ("strata", "strata-q4-lite")
    if is_strata:
        st = _strata_health_gate(health_doc)
        if st:
            print(f"__NEXUS_SEMANTIC__:skip,{st}", flush=True)
            return
    elif _slots_all_busy(port, metrics_body):
        print("__NEXUS_SEMANTIC__:skip,busy", flush=True)
        return
    base_payload = {
        "model": model,
        "messages": [{"role": "user", "content": "Reply with OK."}],
        "max_tokens": 16,
        "temperature": 0,
        "stream": False,
    }
    if is_strata:
        code, body = _post_semantic_chat(port, base_payload, timeout_s=12)
    else:
        rich_payload = dict(base_payload, logprobs=True, top_logprobs=1, cache_prompt=False)
        code, body = _post_semantic_chat(port, rich_payload, timeout_s=6)
        if code in ("400", "422"):
            code, body = _post_semantic_chat(port, base_payload, timeout_s=6)
    if code == "000":
        print("__NEXUS_SEMANTIC__:skip,timeout", flush=True)
        return
    if code == "429":
        print("__NEXUS_SEMANTIC__:skip,busy", flush=True)
        return
    if code == "503":
        msg = _extract_error_message(body)
        low = msg.lower()
        if any(k in low for k in ("restart", "reload", "stopped", "not loaded", "not ready", "loading", "engine-death", "engine died")):
            print(f"__NEXUS_SEMANTIC__:skip,reloading,{msg}", flush=True)
        else:
            print("__NEXUS_SEMANTIC__:skip,busy", flush=True)
        return
    if code == "400":
        msg = _extract_error_message(body)
        low = msg.lower()
        if "not a resident bf16 tensor" in low or "hc_attn_up" in low:
            print(f"__NEXUS_SEMANTIC__:fail,resident_bf16_error,{msg}", flush=True)
            return
        if is_strata or any(k in low for k in ("prefill:", "engine stopped", "invalid_request_error")):
            print(f"__NEXUS_SEMANTIC__:fail,prefill_400,{msg or 'HTTP 400'}", flush=True)
            return
        print(f"__NEXUS_SEMANTIC__:skip,http_{code}", flush=True)
        return
    if code == "500":
        msg = _extract_error_message(body)
        low = msg.lower()
        if "not a resident bf16 tensor" in low or "hc_attn_up" in low:
            print(f"__NEXUS_SEMANTIC__:fail,resident_bf16_error,{msg}", flush=True)
        elif "peg-native" in low:
            print(f"__NEXUS_SEMANTIC__:fail,peg_native_500,{msg}", flush=True)
        elif "nan logits" in low or "logits nan" in low or re.search(r"(?<![a-z0-9])nan(?![a-z0-9])", low):
            print(f"__NEXUS_SEMANTIC__:fail,nan_collapse,{msg}", flush=True)
        else:
            print(f"__NEXUS_SEMANTIC__:fail,http_500,{msg or 'HTTP 500'}", flush=True)
        return
    if code != "200":
        print(f"__NEXUS_SEMANTIC__:skip,http_{code}", flush=True)
        return
    try:
        doc = json.loads(body)
    except ValueError:
        print("__NEXUS_SEMANTIC__:fail,invalid_json,响应体非合法JSON", flush=True)
        return
    if isinstance(doc, dict) and doc.get("error"):
        msg = _extract_error_message(body)
        low = msg.lower()
        if "not a resident bf16 tensor" in low or "hc_attn_up" in low:
            reason = "resident_bf16_error"
        elif "peg-native" in low:
            reason = "peg_native_500"
        elif "nan logits" in low or "logits nan" in low or re.search(r"(?<![a-z0-9])nan(?![a-z0-9])", low):
            reason = "nan_collapse"
        else:
            reason = "embedded_error"
        print(f"__NEXUS_SEMANTIC__:fail,{reason},{msg}", flush=True)
        return
    choices = doc.get("choices") if isinstance(doc, dict) else None
    if not isinstance(choices, list) or not choices or not isinstance(choices[0], dict):
        print("__NEXUS_SEMANTIC__:fail,empty_output,推理返回空choices", flush=True)
        return
    choice = choices[0]
    if _has_nan_logprobs(choice):
        print("__NEXUS_SEMANTIC__:fail,nan_logits,检测到全NaN对数概率崩塌", flush=True)
        return
    msg_obj = choice.get("message") if isinstance(choice.get("message"), dict) else {}
    content = str(msg_obj.get("content") or "")
    reasoning = str(msg_obj.get("reasoning_content") or msg_obj.get("reasoning") or "")
    tool_calls = msg_obj.get("tool_calls")
    # 同时认可有效正文（content）、思考链（reasoning_content / reasoning）或工具调用，
    # 避免思考模型前若干词元尚在思考段时被误判为空输出。
    has_content = bool(content.strip())
    has_reasoning = bool(reasoning.strip())
    if not has_content and not has_reasoning and not tool_calls:
        print("__NEXUS_SEMANTIC__:fail,empty_output,推理返回空输出", flush=True)
        return
    if not has_reasoning and not tool_calls and _is_degenerate_punctuation_repeat(content):
        print("__NEXUS_SEMANTIC__:fail,degenerate_repeat,检测到单字符垃圾重复输出崩塌", flush=True)
        return
    print("__NEXUS_SEMANTIC__:ok,200", flush=True)


def main():
    with open(os.environ["NEXUS_RESP_FILE"], encoding="utf-8") as f:
        doc = json.loads(f.read(65536))
    ids = served_models(doc)
    if ids:
        print("__NEXUS_SERVED_MODELS__:" + ",".join(ids), flush=True)
    engine = os.environ["NEXUS_SPEED_ENGINE"]
    if engine not in ("llama-server", "vllm", "strata", "strata-q4-lite", "basalt"):
        return
    model = base64.b64decode(os.environ["NEXUS_SPEED_MODEL"]).decode("utf-8")
    if model not in ids or (engine == "llama-server" and ids != [model]):
        return
    port = int(os.environ["NEXUS_SPEED_PORT"])
    if engine in ("strata", "strata-q4-lite", "basalt"):
        src_prefix = "basalt" if engine == "basalt" else "strata"
        gen, pre = extract_strata_timings(doc)
        body = ""
        if gen or pre:
            print(f"__NEXUS_SPEED__:{src_prefix}_timings,{gen},{pre}")
        else:
            body = read_metrics(port)
            # 兼容 basalt:* / vllm:* / llamacpp:* 三类 Prometheus 速度指标前缀
            norm_body = re.sub(r"(?m)^basalt:", "llamacpp:", body) if engine == "basalt" else body
            for cand_eng, src_body in (("vllm", body), ("llama-server", body), ("llama-server", norm_body)):
                groups = metric_groups(src_body, cand_eng, model)
                gen, pre = rate(groups, cand_eng, "decode"), rate(groups, cand_eng, "prefill")
                if gen or pre:
                    print(f"__NEXUS_SPEED__:{src_prefix}_metrics,{gen},{pre}")
                    break
        if engine in ("strata", "strata-q4-lite") and os.environ.get("NEXUS_SEMANTIC_PROBE") == "1":
            run_semantic_probe(port, model, body, engine=engine, health_doc=doc)
        return
    body = read_metrics(port)
    groups = metric_groups(body, engine, model)
    generation, prompt = rate(groups, engine, "decode"), rate(groups, engine, "prefill")
    if generation or prompt:
        source = "llamacpp_metrics" if engine == "llama-server" else "vllm_metrics"
        print(f"__NEXUS_SPEED__:{source},{generation},{prompt}")
    if engine == "llama-server" and os.environ.get("NEXUS_SEMANTIC_PROBE") == "1":
        run_semantic_probe(port, model, body, engine=engine, health_doc=doc)


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, RecursionError, KeyError):
        pass
