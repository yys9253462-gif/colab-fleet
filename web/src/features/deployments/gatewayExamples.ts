import { powerShellRequest } from "./powerShellRequest";
import { audioCapabilities, musicSample, musicStyle, speechSample } from "../playground/audioCapabilities";

const quoteSh = (value: string) => "'" + value.replaceAll("'", "'\\''") + "'";

// 老版本部署记录可能没有服务端生成的示例。用同一份请求体生成两个客户端示例。
export function makeGatewayExample(protocol: string, baseUrl: string, model: string, key: string, transcription = false, recipeId?: string) {
  let path: string;
  let payload: Record<string, unknown>;
  let readResult: string;
  const audio = ["audio", "openai-audio", "audio-speech", "openai-audio-speech", "audio-transcriptions", "openai-audio-transcriptions"].includes(protocol);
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
  switch (protocol) {
    case "openai-image":
      path = "images/generations";
      payload = { model, prompt: "夕阳下的海崖灯塔", size: "1024x1024", response_format: "b64_json" };
      readResult = mediaResult("output.png");
      break;
    case "openai-video":
      path = "videos/generations";
      payload = { model, prompt: "日落海浪拍打沙滩", frames: model.toLowerCase().includes("minimax-h3") ? 124 : 49, fps: 24 };
      readResult = mediaResult("output.mp4");
      break;
    case "audio":
    case "openai-audio":
    case "audio-speech":
    case "openai-audio-speech":
      path = "audio/speech";
      payload = { model, input: caps.music ? musicSample : speechSample, ...(caps.voice !== "none" ? { voice: caps.music ? musicStyle : "alloy" } : {}), response_format: "wav" };
      readResult = 'Path("output.wav").write_bytes(data)\nprint("已保存 output.wav")';
      break;
    default:
      path = "chat/completions";
      payload = { model, messages: [{ role: "user", content: "你好，请简短自我介绍" }] };
      readResult = 'print(json.loads(data)["choices"][0]["message"]["content"])';
  }
  const url = baseUrl.replace(/\/$/, "") + "/" + path;
  const auth = "Bearer " + key;
  const curl = [
    "curl --fail-with-body --max-time 600", quoteSh(url),
    "-H", quoteSh("Authorization: " + auth), "-H 'Content-Type: application/json'",
    "--data", quoteSh(JSON.stringify(payload)), ...(audio ? ["--output output.wav"] : [])
  ].join(" ");
  const python = [
    "import json", "from urllib.request import Request, urlopen",
    ...(audio || protocol === "openai-image" || protocol === "openai-video" ? ["from pathlib import Path"] : []),
    ...(protocol === "openai-image" || protocol === "openai-video" ? ["import base64"] : []),
    "", "payload = " + JSON.stringify(payload, null, 4), "request = Request(",
    "    " + JSON.stringify(url) + ",",
    '    data=json.dumps(payload).encode("utf-8"),',
    '    headers={"Content-Type": "application/json", "Authorization": ' + JSON.stringify(auth) + "},",
    ")", "with urlopen(request, timeout=600) as response:", "    data = response.read()", readResult
  ].join("\n");
  return { curl, python, powershell: powerShellRequest(url, key, payload, audio ? "output.wav" : undefined) };
}

function mediaResult(filename: string) {
  return [
    'item = json.loads(data)["data"][0]', 'if item.get("b64_json"):',
    '    Path("' + filename + '").write_bytes(base64.b64decode(item["b64_json"]))',
    '    print("已保存 ' + filename + '")', "else:", '    print(item["url"])'
  ].join("\n");
}
