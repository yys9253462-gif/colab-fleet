import { powerShellRequest } from "./powerShellRequest";
import {
  audioCapabilities,
  CLONE_VOICE_PLACEHOLDER,
  CLONE_VOICE_PRECONDITION_HINT,
  musicSample,
  musicStyle,
  speechSample
} from "../playground/audioCapabilities";

const quoteSh = (value: string) => "'" + value.replaceAll("'", "'\\''") + "'";

// 老版本部署记录可能没有服务端生成的示例。用同一份请求体生成三端客户端示例。
export function makeGatewayExample(protocol: string, baseUrl: string, model: string, key: string, transcription = false, recipeId?: string) {
  let path: string;
  let payload: Record<string, unknown>;
  let readResult: string;
  const audio = ["audio", "openai-audio", "audio-speech", "openai-audio-speech", "audio-transcriptions", "openai-audio-transcriptions"].includes(protocol);
  const video = protocol === "openai-video";
  const caps = audioCapabilities(model, protocol, recipeId);
  if (audio && (!caps.speech || (transcription && caps.transcription))) {
    const endpoint = baseUrl.replace(/\/$/, "") + "/audio/transcriptions";
    return {
      powershell: powerShellRequest(endpoint, key, { model, response_format: "json" }, undefined, "sample.wav"),
      curl: ["curl --fail-with-body --max-time 600", quoteSh(endpoint), "-H", quoteSh("Authorization: Bearer " + key),
        "--form-string", quoteSh("model=" + model), "--form-string 'response_format=json'", "--form 'file=@sample.wav'"].join(" "),
      python: ["import httpx", "", 'with open("sample.wav", "rb") as audio:', "    response = httpx.post(",
        "        " + JSON.stringify(endpoint) + ",", "        headers={\"Authorization\": " + JSON.stringify("Bearer " + key) + "},",
        "        data={\"model\": " + JSON.stringify(model) + ', "response_format": "json"},',
        '        files={"file": ("sample.wav", audio, "audio/wav")}, timeout=600,', "    )",
        "response.raise_for_status()", 'print(response.json()["text"])'].join("\n")
    };
  }
  const requiresCloneVoice = audio && caps.requiresClone;
  switch (protocol) {
    case "openai-image":
      path = "images/generations";
      payload = { model, prompt: "夕阳下的海崖灯塔", size: "1024x1024", response_format: "b64_json" };
      readResult = mediaResult("output.png");
      break;
    case "openai-video":
      path = "videos/generations";
      payload = { model, prompt: "日落海浪拍打沙滩", frames: model.toLowerCase().includes("minimax-h3") ? 124 : 49, fps: 24 };
      readResult = videoMediaResult();
      break;
    case "audio":
    case "openai-audio":
    case "audio-speech":
    case "openai-audio-speech":
      path = "audio/speech";
      payload = {
        model,
        input: caps.music ? musicSample : speechSample,
        ...(requiresCloneVoice
          ? { voice: CLONE_VOICE_PLACEHOLDER }
          : caps.voice !== "none"
            ? { voice: caps.music ? musicStyle : "alloy" }
            : {}),
        response_format: "wav"
      };
      readResult = 'Path("output.wav").write_bytes(data)\nprint("已保存 output.wav")';
      break;
    default:
      path = "chat/completions";
      payload = { model, messages: [{ role: "user", content: "你好，请简短自我介绍" }] };
      readResult = 'print(json.loads(data)["choices"][0]["message"]["content"])';
  }
  const url = baseUrl.replace(/\/$/, "") + "/" + path;
  const auth = "Bearer " + key;
  const curlBase = [
    "curl --fail-with-body --max-time 600", quoteSh(url),
    "-H", quoteSh("Authorization: " + auth), "-H 'Content-Type: application/json'",
    "--data", quoteSh(JSON.stringify(payload)), ...(audio ? ["--output output.wav"] : [])
  ].join(" ");
  const curl = video
    ? [
        "# 根据响应 Content-Type 自动保存原始视频流（MP4/WebM/Ogg）或打印 JSON 结果",
        `if ctype=$(curl -sS --fail-with-body --max-time 600 -X POST ${quoteSh(url)} \\`,
        `  -H ${quoteSh("Authorization: " + auth)} \\`,
        "  -H 'Content-Type: application/json' \\",
        `  --data ${quoteSh(JSON.stringify(payload))} \\`,
        "  --output video_response.tmp -w '%{content_type}'); then",
        '  case "${ctype%%;*}" in',
        '    video/mp4) mv video_response.tmp output.mp4 && echo "已保存 output.mp4（video/mp4）" ;;',
        '    video/webm) mv video_response.tmp output.webm && echo "已保存 output.webm（video/webm）" ;;',
        '    video/ogg) mv video_response.tmp output.ogg && echo "已保存 output.ogg（video/ogg）" ;;',
        '    application/octet-stream) mv video_response.tmp output.bin && echo "已保存原始视频流 output.bin" ;;',
        '    *) cat video_response.tmp && echo "" && rm -f video_response.tmp ;;',
        "  esac",
        "else",
        "  cat video_response.tmp >&2; rm -f video_response.tmp; exit 1",
        "fi"
      ].join("\n")
    : requiresCloneVoice
      ? `# ${CLONE_VOICE_PRECONDITION_HINT}\n${curlBase}`
      : curlBase;

  const pythonLines = [
    ...(requiresCloneVoice ? [`# ${CLONE_VOICE_PRECONDITION_HINT}`] : []),
    "import json", "from urllib.request import Request, urlopen",
    ...(audio || protocol === "openai-image" || video ? ["from pathlib import Path"] : []),
    ...(protocol === "openai-image" || video ? ["import base64"] : []),
    "", "payload = " + JSON.stringify(payload, null, 4), "request = Request(",
    "    " + JSON.stringify(url) + ",",
    '    data=json.dumps(payload).encode("utf-8"),',
    '    headers={"Content-Type": "application/json", "Authorization": ' + JSON.stringify(auth) + "},",
    ")",
    "with urlopen(request, timeout=600) as response:",
    ...(video
      ? [
          '    status = getattr(response, "status", 200)',
          '    if status >= 400:',
          '        raise RuntimeError(f"视频请求失败：HTTP {status}")',
          '    content_type = (response.headers.get("Content-Type") or "").split(";", 1)[0].strip().lower()',
          "    data = response.read()"
        ]
      : ["    data = response.read()"]),
    readResult
  ];
  const python = pythonLines.join("\n");
  const powershell = powerShellRequest(
    url,
    key,
    payload,
    audio ? "output.wav" : undefined,
    undefined,
    requiresCloneVoice
      ? { notes: [CLONE_VOICE_PRECONDITION_HINT] }
      : video
        ? { videoAutoSave: true }
        : undefined
  );
  return { curl, python, powershell };
}

function mediaResult(filename: string) {
  return [
    'item = json.loads(data)["data"][0]', 'if item.get("b64_json"):',
    '    Path("' + filename + '").write_bytes(base64.b64decode(item["b64_json"]))',
    '    print("已保存 ' + filename + '")', "else:", '    print(item["url"])'
  ].join("\n");
}

function videoMediaResult() {
  return [
    'ext_map = {"video/mp4": "mp4", "video/webm": "webm", "video/ogg": "ogg"}',
    "def sniff_video_ext(raw):",
    '    if raw[:4] == b"\\x1a\\x45\\xdf\\xa3":',
    '        return "webm"',
    '    if raw[:4] == b"OggS":',
    '        return "ogg"',
    '    if len(raw) >= 8 and raw[4:8] == b"ftyp":',
    '        return "mp4"',
    '    return ""',
    'sniffed_raw = sniff_video_ext(data) if not content_type else ""',
    'if content_type in ext_map or content_type.startswith("video/") or content_type == "application/octet-stream" or sniffed_raw:',
    '    ext = ext_map.get(content_type) or sniff_video_ext(data) or "bin"',
    '    out = f"output.{ext}"',
    "    Path(out).write_bytes(data)",
    '    print(f"已保存 {out}（{content_type or ext}）")',
    'elif not content_type or content_type == "application/json" or content_type.endswith("+json"):',
    '    body = json.loads(data.decode("utf-8"))',
    '    items = body.get("data") if isinstance(body, dict) else None',
    '    item = items[0] if isinstance(items, list) and items else (body if isinstance(body, dict) else {})',
    '    if isinstance(item, dict) and item.get("b64_json"):',
    '        raw_b64 = item["b64_json"]',
    '        mime = (item.get("mime_type") or "").split(";", 1)[0].strip().lower()',
    '        if raw_b64.startswith("data:") and "," in raw_b64:',
    '            header, raw_b64 = raw_b64.split(",", 1)',
    '            if not mime:',
    '                mime = header[5:].split(";", 1)[0].strip().lower()',
    "        video_bytes = base64.b64decode(raw_b64)",
    '        ext = ext_map.get(mime) or sniff_video_ext(video_bytes) or "mp4"',
    '        out = f"output.{ext}"',
    "        Path(out).write_bytes(video_bytes)",
    '        print(f"已保存 {out}")',
    '    elif isinstance(item, dict) and (item.get("url") or body.get("video_url")):',
    '        print(item.get("url") or body.get("video_url"))',
    "    else:",
    "        print(json.dumps(body, ensure_ascii=False))",
    "else:",
    '    raise RuntimeError(f"收到不受支持的视频响应类型：{content_type}")'
  ].join("\n");
}
