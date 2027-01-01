<script setup lang="ts">
import { powerShellRequest } from "../deployments/powerShellRequest";
import {
  audioCapabilities,
  CLONE_VOICE_PLACEHOLDER,
  CLONE_VOICE_PRECONDITION_HINT
} from "./audioCapabilities";
import "./gatewayDialogs.css";
// 六模态三语言统一网关代码调试与一键连通测试弹窗（含语音转写 multipart 模板、零依赖语法着色、严格防注入转义且零明文令牌泄漏）
import { computed, getCurrentInstance, onBeforeUnmount, ref, watch } from "vue";
import {
  Activity,
  AlertTriangle,
  Code2,
  Film,
  Image as ImageIcon,
  Layers,
  MessageSquare,
  Mic,
  RotateCcw,
  ShieldCheck,
  Terminal,
  Volume2,
  WrapText
} from "lucide-vue-next";
import { apiFetch, resolveApiUrl } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import { formatLatencyMs } from "@/shared/utils/format";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import CopyButton from "@/shared/components/CopyButton.vue";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import HighlightedCodeBlock from "./HighlightedCodeBlock.vue";

type GatewayPingResult = components["schemas"]["GatewayPingResult"];

export type TesterModality = "chat" | "embeddings" | "image" | "video" | "audio" | "transcription";
export type TesterLanguage = "curl" | "python" | "powershell" | "javascript";

const SAFE_API_KEY_PLACEHOLDER = "YOUR_NEXUS_API_KEY";

interface ModalityMeta {
  key: TesterModality;
  label: string;
  shortLabel: string;
  endpointSuffix: string;
  gatewayProtocol: string;
  requiredScope: string;
  defaultModel: string;
  promptLabel: string;
  defaultPrompt: string;
  responseHint: string;
}

const MODALITY_LIST: readonly ModalityMeta[] = [
  {
    key: "chat",
    label: "大语言对话",
    shortLabel: "对话",
    endpointSuffix: "/chat/completions",
    gatewayProtocol: "openai-chat",
    requiredScope: "chat",
    defaultModel: "Qwen/Qwen3.6-27B",
    promptLabel: "对话提问内容",
    defaultPrompt: "请用三句话介绍星穹算力台如何高效利用多账号云端显卡。",
    responseHint: "返回标准 OpenAI 对话补全 JSON（开启流式时返回实时事件流（SSE））"
  },
  {
    key: "embeddings",
    label: "向量嵌入",
    shortLabel: "向量",
    endpointSuffix: "/embeddings",
    gatewayProtocol: "openai-embeddings",
    requiredScope: "embeddings 或 chat",
    defaultModel: "BAAI/bge-m3",
    promptLabel: "待向量化文本（每行一段，自动拆分为文本数组）",
    defaultPrompt: "星穹算力台支持多账号并发抢卡\n多账号排队竞速获取云端显卡",
    responseHint: "返回 OpenAI 标准浮点向量列表，可直接接入知识库检索增强"
  },
  {
    key: "image",
    label: "视觉绘图",
    shortLabel: "绘图",
    endpointSuffix: "/images/generations",
    gatewayProtocol: "openai-image",
    requiredScope: "images",
    defaultModel: "black-forest-labs/FLUX.2-dev",
    promptLabel: "画面描述提示词",
    defaultPrompt: "赛博霓虹风格的星际算力控制室，电影级光影，超清细节",
    responseHint: "返回图片链接或内联编码（Base64）数据"
  },
  {
    key: "video",
    label: "视频生成",
    shortLabel: "视频",
    endpointSuffix: "/videos/generations",
    gatewayProtocol: "openai-video",
    requiredScope: "videos",
    defaultModel: "Wan-AI/Wan2.2-T2V-A14B",
    promptLabel: "视频分镜描述提示词",
    defaultPrompt: "清晨金光照耀海面的航拍延时镜头，海浪轻柔翻涌，电影质感",
    responseHint: "返回生成的视频流或任务状态"
  },
  {
    key: "audio",
    label: "语音合成",
    shortLabel: "语音",
    endpointSuffix: "/audio/speech",
    gatewayProtocol: "openai-audio",
    requiredScope: "audio",
    defaultModel: "Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice",
    promptLabel: "需要朗读的文本内容",
    defaultPrompt: "你好，欢迎使用星穹算力台统一多模态网关。",
    responseHint: "返回二进制音频流，示例代码会自动保存为本地音频文件"
  },
  {
    key: "transcription",
    label: "语音转写",
    shortLabel: "转写",
    endpointSuffix: "/audio/transcriptions",
    gatewayProtocol: "audio-transcriptions",
    requiredScope: "audio",
    defaultModel: "openai/whisper-large-v3-turbo",
    promptLabel: "本地录音文件名（用于生成 multipart 上传表单代码）",
    defaultPrompt: "sample.wav",
    responseHint: "以 multipart/form-data 上传录音文件，返回标准 JSON（含 text 字段）或纯文本字幕"
  }
] as const;

const LANGUAGE_TABS: ReadonlyArray<{ key: TesterLanguage; label: string }> = [
  { key: "curl", label: "cURL 命令" },
  { key: "powershell", label: "PowerShell 7" },
  { key: "python", label: "Python" },
  { key: "javascript", label: "JavaScript" }
];

const props = withDefaults(
  defineProps<{
    open: boolean;
    initialModality?: TesterModality;
    initialModel?: string;
    initialBaseUrl?: string;
  }>(),
  { initialModality: "chat", initialModel: "" }
);

const emit = defineEmits<{
  (e: "update:open", value: boolean): void;
}>();

function resolveDefaultBaseUrl(): string {
  if (props.initialBaseUrl) {
    try {
      const target = new URL(props.initialBaseUrl);
      if (["https:", "http:"].includes(target.protocol) && !target.username && !target.password && !target.search && !target.hash) {
        return target.href.replace(/\/+$/, "");
      }
    } catch { /* 地址无效时使用当前面板 */ }
  }
  if (typeof window !== "undefined") {
    return new URL(resolveApiUrl("/v1"), window.location.href).toString().replace(/\/+$/, "");
  }
  return "http://127.0.0.1:8765/v1";
}

const modality = ref<TesterModality>("chat");
const language = ref<TesterLanguage>("curl");
const baseUrlInput = ref(resolveDefaultBaseUrl());
const modelInput = ref("");
const promptInput = ref("");
const streamEnabled = ref(true);
const imageSize = ref<"1024x1024" | "1024x576" | "768x1024">("1024x1024");
const audioFormat = ref<"wav" | "mp3">("wav");
const asrResponseFormat = ref<"json" | "text">("json");
const wrapLines = ref(true);
interface PingTargetSnapshot {
  modality: TesterModality;
  modalityLabel: string;
  protocol: string;
  model: string;
  endpoint: string;
}

const testingPing = ref(false);
const pingResult = ref<GatewayPingResult | null>(null);
const pingError = ref("");
const pingTarget = ref<PingTargetSnapshot | null>(null);
let pingGeneration = 0;
let pingAbortCtrl: AbortController | null = null;

const currentMeta = computed(() => MODALITY_LIST.find((m) => m.key === modality.value) || MODALITY_LIST[0]);

function invalidateConnectivityPing(): void {
  pingGeneration += 1;
  if (pingAbortCtrl) {
    pingAbortCtrl.abort();
    pingAbortCtrl = null;
  }
  testingPing.value = false;
  pingResult.value = null;
  pingError.value = "";
  pingTarget.value = null;
}

watch(
  () => [props.open, props.initialModality, props.initialModel, props.initialBaseUrl] as const,
  ([isOpen, initMod, initModel]) => {
    invalidateConnectivityPing();
    if (!isOpen) return;
    modality.value = initMod || "chat";
    modelInput.value = initModel || "";
    promptInput.value = "";
    baseUrlInput.value = resolveDefaultBaseUrl();
  },
  { immediate: true }
);

function sanitizeBaseUrl(raw: string): { baseUrl: string; warning: string } {
  const fallback = resolveDefaultBaseUrl();
  const trimmed = raw.trim();
  if (!trimmed) return { baseUrl: fallback, warning: "" };
  if (/[\u0000-\u001f\u007f\s]/.test(trimmed)) {
    return { baseUrl: fallback, warning: "网关地址不能包含空格或控制字符，已自动回退默认安全地址。" };
  }
  try {
    const parsed = new URL(trimmed);
    if (parsed.protocol !== "http:" && parsed.protocol !== "https:") {
      return { baseUrl: fallback, warning: "仅支持 http:// 或 https:// 协议，已回退默认地址。" };
    }
    if (parsed.username || parsed.password || parsed.search || parsed.hash) {
      return { baseUrl: fallback, warning: "网关基址不允许携带账密、查询串或锚点，已回退默认地址。" };
    }
    const cleanPath = parsed.pathname.replace(/\/+$/, "");
    const normalizedPath = cleanPath.endsWith("/v1") ? cleanPath : `${cleanPath}/v1`;
    return { baseUrl: `${parsed.origin}${normalizedPath}`, warning: "" };
  } catch {
    return { baseUrl: fallback, warning: "网关地址格式无效，已自动回退当前站点默认网关基址。" };
  }
}

function escapeShellSingleQuoted(raw: string): string {
  return `'${String(raw).replace(/\0/g, "").replace(/'/g, "'\\''")}'`;
}

function toPythonString(raw: string): string {
  let out = '"';
  for (let i = 0; i < raw.length; i += 1) {
    const ch = raw[i];
    const code = raw.charCodeAt(i);
    if (ch === "\\") out += "\\\\";
    else if (ch === '"') out += '\\"';
    else if (ch === "\n") out += "\\n";
    else if (ch === "\r") out += "\\r";
    else if (ch === "\t") out += "\\t";
    else if (code < 0x20 || code === 0x7f) out += `\\x${code.toString(16).padStart(2, "0")}`;
    else out += ch;
  }
  return `${out}"`;
}

function toJsSafeJson(value: unknown, indent = 2): string {
  return (JSON.stringify(value, null, indent) || "null")
    .replace(/\u2028/g, "\\u2028")
    .replace(/\u2029/g, "\\u2029")
    .replace(/</g, "\\u003c");
}

const UNSUPPORTED_ASR_FILENAME_RE = /[\u0000-\u001f\u007f"'\\;$`@<,]/g;

/** 校验转写示例本地录音文件名：保留全部安全规则，发现不受支持字符时明确提示，绝不静默改写为另一文件名 */
function validateTranscriptionFileName(raw: string): {
  fileName: string;
  unsupported: boolean;
  warning: string;
  invalidChars: string[];
} {
  const trimmed = raw.trim();
  if (!trimmed) {
    return { fileName: "sample.wav", unsupported: false, warning: "", invalidChars: [] };
  }
  const matches = trimmed.match(UNSUPPORTED_ASR_FILENAME_RE);
  if (!matches) {
    return { fileName: trimmed, unsupported: false, warning: "", invalidChars: [] };
  }
  const uniqueChars = Array.from(
    new Set(
      matches.map((ch) => {
        const code = ch.charCodeAt(0);
        if (code < 0x20 || code === 0x7f) return `控制字符(0x${code.toString(16).padStart(2, "0")})`;
        return ch;
      })
    )
  );
  return {
    fileName: "",
    unsupported: true,
    invalidChars: uniqueChars,
    warning: `当前本地录音文件名包含示例模板不支持的特殊字符（${uniqueChars.join("、")}），未静默改写文件名；请重命名本地录音文件或调整输入，避免包含单双引号、反斜杠、逗号（,）、控制字符或命令特殊符号（; $ \` @ <）。`
  };
}

const sanitizedUrlInfo = computed(() => sanitizeBaseUrl(baseUrlInput.value));
const transcriptionFileInfo = computed(() =>
  modality.value === "transcription"
    ? validateTranscriptionFileName(promptInput.value)
    : { fileName: "sample.wav", unsupported: false, warning: "", invalidChars: [] as string[] }
);

const effectiveModel = computed(() => {
  const clean = modelInput.value.replace(/[\u0000-\u001f\u007f]/g, "").trim();
  return clean || currentMeta.value.defaultModel;
});

const effectivePrompt = computed(() => promptInput.value.trim() || currentMeta.value.defaultPrompt);

const audioCaps = computed(() =>
  modality.value === "audio"
    ? audioCapabilities(effectiveModel.value, currentMeta.value.gatewayProtocol)
    : null
);
const requiresCloneVoice = computed(() => Boolean(audioCaps.value?.requiresClone));

const payloadObj = computed<Record<string, unknown>>(() => {
  const mod = modality.value;
  const model = effectiveModel.value;
  const prompt = effectivePrompt.value;
  if (mod === "embeddings") {
    const lines = prompt.split(/\r?\n/).map((l) => l.trim()).filter(Boolean);
    return { model, input: lines.length > 0 ? lines : [currentMeta.value.defaultPrompt], encoding_format: "float" };
  }
  if (mod === "image") {
    return { model, prompt, size: imageSize.value, n: 1, response_format: "b64_json" };
  }
  if (mod === "video") {
    return { model, prompt };
  }
  if (mod === "audio") {
    return {
      model,
      input: prompt,
      ...(requiresCloneVoice.value ? { voice: CLONE_VOICE_PLACEHOLDER } : {}),
      response_format: audioFormat.value
    };
  }
  return {
    model,
    messages: [{ role: "user", content: prompt }],
    stream: streamEnabled.value
  };
});

const endpointUrl = computed(() => `${sanitizedUrlInfo.value.baseUrl}${currentMeta.value.endpointSuffix}`);

const currentPingTarget = computed<PingTargetSnapshot>(() => ({
  modality: modality.value,
  modalityLabel: currentMeta.value.label,
  protocol: currentMeta.value.gatewayProtocol,
  model: effectiveModel.value,
  endpoint: endpointUrl.value
}));

function isSamePingTarget(a: PingTargetSnapshot | null, b: PingTargetSnapshot): boolean {
  return Boolean(
    a &&
      a.modality === b.modality &&
      a.protocol === b.protocol &&
      a.model === b.model &&
      a.endpoint === b.endpoint
  );
}

watch(
  () => [modality.value, currentMeta.value.gatewayProtocol, effectiveModel.value, endpointUrl.value] as const,
  () => {
    invalidateConnectivityPing();
  },
  { flush: "sync" }
);

if (getCurrentInstance()) {
  onBeforeUnmount(() => invalidateConnectivityPing());
}

const generatedCode = computed(() => {
  const mod = modality.value;
  const lang = language.value;
  const baseUrl = sanitizedUrlInfo.value.baseUrl;
  const url = endpointUrl.value;
  const payload = payloadObj.value;

  // 语音转写（ASR）专用 multipart/form-data 三语言模板（发现不支持的文件名字符时明确提示，绝不静默改写为错误文件名）
  if (mod === "transcription") {
    const fileInfo = transcriptionFileInfo.value;
    if (fileInfo.unsupported) {
      const commentPrefix = lang === "javascript" ? "//" : "#";
      return [
        `${commentPrefix} 提示：当前填写的本地录音文件名包含示例模板不支持的安全敏感字符（${fileInfo.invalidChars.join("、")}）。`,
        `${commentPrefix} 为避免静默改写导致本地读取不到文件，此处暂不生成改写后的上传示例。`,
        `${commentPrefix} 请将本地录音重命名（移除单双引号、反斜杠、逗号与 ; $ \` @ < 及控制字符）并修改上方文件名后，再复制运行。`
      ].join("\n");
    }
    const safeFileName = fileInfo.fileName.replace(/[\u0000-\u001f\u007f"'\\;$`@<,]/g, "").trim() || "sample.wav";
    const model = effectiveModel.value;
    if (lang === "powershell") return powerShellRequest(url, SAFE_API_KEY_PLACEHOLDER,
      { model, response_format: asrResponseFormat.value }, undefined, safeFileName);
    if (lang === "curl") {
      return [
        `# 星穹算力台 · 语音转写（请将 ${SAFE_API_KEY_PLACEHOLDER} 替换为统一网关专属密钥）`,
        `curl -sS --fail-with-body --max-time 600 -X POST ${escapeShellSingleQuoted(url)} \\`,
        `  -H ${escapeShellSingleQuoted(`Authorization: Bearer ${SAFE_API_KEY_PLACEHOLDER}`)} \\`,
        `  --form-string ${escapeShellSingleQuoted(`model=${model}`)} \\`,
        `  --form-string ${escapeShellSingleQuoted(`response_format=${asrResponseFormat.value}`)} \\`,
        `  --form ${escapeShellSingleQuoted(`file=@${safeFileName}`)}`
      ].join("\n");
    }
    if (lang === "python") {
      return [
        "# 依赖安装：pip install httpx",
        "import httpx",
        "",
        `endpoint = ${toPythonString(url)}`,
        `api_key = ${toPythonString(SAFE_API_KEY_PLACEHOLDER)}`,
        `audio_path = ${toPythonString(safeFileName)}`,
        "",
        'with open(audio_path, "rb") as audio_file:',
        "    resp = httpx.post(",
        "        endpoint,",
        '        headers={"Authorization": "Bearer " + api_key},',
        `        data={"model": ${toPythonString(model)}, "response_format": ${toPythonString(asrResponseFormat.value)}},`,
        '        files={"file": (audio_path, audio_file, "audio/wav")},',
        "        timeout=600.0,",
        "    )",
        "resp.raise_for_status()",
        asrResponseFormat.value === "text" ? "print(resp.text)" : 'print(resp.json()["text"])'
      ].join("\n");
    }
    return [
      "// 适用于 Node.js 18+ 原生 fetch 与 FormData",
      'import { readFile } from "node:fs/promises";',
      "",
      `const endpoint = ${toJsSafeJson(url, 0)};`,
      `const apiKey = ${toJsSafeJson(SAFE_API_KEY_PLACEHOLDER, 0)};`,
      `const fileName = ${toJsSafeJson(safeFileName, 0)};`,
      "",
      "const audioBytes = await readFile(fileName);",
      "const form = new FormData();",
      `form.append("model", ${toJsSafeJson(model, 0)});`,
      `form.append("response_format", ${toJsSafeJson(asrResponseFormat.value, 0)});`,
      'form.append("file", new Blob([audioBytes], { type: "audio/wav" }), fileName);',
      "",
      "const res = await fetch(endpoint, {",
      '  method: "POST",',
      '  headers: { Authorization: "Bearer " + apiKey },',
      "  body: form",
      "});",
      'if (!res.ok) throw new Error("转写请求失败：" + res.status);',
      asrResponseFormat.value === "text"
        ? 'process.stdout.write((await res.text()) + "\\n");'
        : 'process.stdout.write(JSON.stringify(await res.json(), null, 2) + "\\n");'
    ].join("\n");
  }

  if (lang === "powershell") {
    return powerShellRequest(
      url,
      SAFE_API_KEY_PLACEHOLDER,
      payload,
      mod === "audio" ? "output." + audioFormat.value : undefined,
      undefined,
      mod === "audio" && requiresCloneVoice.value
        ? { notes: [CLONE_VOICE_PRECONDITION_HINT] }
        : mod === "video"
          ? { videoAutoSave: true }
          : undefined
    );
  }

  if (lang === "curl") {
    const bodyStr = JSON.stringify(payload);
    if (mod === "video") {
      return [
        `# 星穹算力台 · ${currentMeta.value.label}（请将 ${SAFE_API_KEY_PLACEHOLDER} 替换为统一网关专属密钥）`,
        "# 根据响应 Content-Type 自动保存原始视频流（MP4/WebM/Ogg）或打印 JSON 结果",
        `if ctype=$(curl -sS --fail-with-body --max-time 600 -X POST ${escapeShellSingleQuoted(url)} \\`,
        `  -H 'Content-Type: application/json' \\`,
        `  -H ${escapeShellSingleQuoted(`Authorization: Bearer ${SAFE_API_KEY_PLACEHOLDER}`)} \\`,
        `  --data-raw ${escapeShellSingleQuoted(bodyStr)} \\`,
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
      ].join("\n");
    }
    const lines = [
      `# 星穹算力台 · ${currentMeta.value.label}（请将 ${SAFE_API_KEY_PLACEHOLDER} 替换为统一网关专属密钥）`,
      ...(mod === "audio" && requiresCloneVoice.value ? [`# ${CLONE_VOICE_PRECONDITION_HINT}`] : []),
      `curl -sS${mod === "chat" && streamEnabled.value ? " -N" : ""} --fail-with-body -X POST ${escapeShellSingleQuoted(url)} \\`,
      `  -H 'Content-Type: application/json' \\`,
      `  -H ${escapeShellSingleQuoted(`Authorization: Bearer ${SAFE_API_KEY_PLACEHOLDER}`)} \\`,
      `  --data-raw ${escapeShellSingleQuoted(bodyStr)}${mod === "audio" ? " \\" : ""}`
    ];
    if (mod === "audio") {
      lines.push(`  --output ${escapeShellSingleQuoted(`output.${audioFormat.value}`)}`);
    }
    return lines.join("\n");
  }

  if (lang === "python") {
    if (mod === "chat") {
      const lines = [
        "# 依赖安装：pip install openai",
        "from openai import OpenAI",
        "",
        `client = OpenAI(base_url=${toPythonString(baseUrl)}, api_key=${toPythonString(SAFE_API_KEY_PLACEHOLDER)})`,
        ""
      ];
      if (streamEnabled.value) {
        lines.push(
          "stream = client.chat.completions.create(",
          `    model=${toPythonString(effectiveModel.value)},`,
          `    messages=[{"role": "user", "content": ${toPythonString(effectivePrompt.value)}}],`,
          "    stream=True,",
          ")",
          "for chunk in stream:",
          "    delta = chunk.choices[0].delta.content if chunk.choices else None",
          "    if delta:",
          '        print(delta, end="", flush=True)',
          "print()"
        );
      } else {
        lines.push(
          "resp = client.chat.completions.create(",
          `    model=${toPythonString(effectiveModel.value)},`,
          `    messages=[{"role": "user", "content": ${toPythonString(effectivePrompt.value)}}],`,
          ")",
          "print(resp.choices[0].message.content)"
        );
      }
      return lines.join("\n");
    }
    if (mod === "video") {
      return [
        "# 依赖安装：pip install httpx",
        "import base64",
        "import json",
        "from pathlib import Path",
        "import httpx",
        "",
        `endpoint = ${toPythonString(url)}`,
        `api_key = ${toPythonString(SAFE_API_KEY_PLACEHOLDER)}`,
        `payload = json.loads(${toPythonString(JSON.stringify(payload))})`,
        "",
        "resp = httpx.post(",
        "    endpoint,",
        '    headers={"Authorization": "Bearer " + api_key},',
        "    json=payload,",
        "    timeout=600.0,",
        ")",
        "resp.raise_for_status()",
        'content_type = (resp.headers.get("content-type") or "").split(";", 1)[0].strip().lower()',
        'ext_map = {"video/mp4": "mp4", "video/webm": "webm", "video/ogg": "ogg"}',
        "raw_bytes = resp.content",
        "def sniff_video_ext(raw):",
        '    if raw[:4] == b"\\x1a\\x45\\xdf\\xa3":',
        '        return "webm"',
        '    if raw[:4] == b"OggS":',
        '        return "ogg"',
        '    if len(raw) >= 8 and raw[4:8] == b"ftyp":',
        '        return "mp4"',
        '    return ""',
        'sniffed_raw = sniff_video_ext(raw_bytes) if not content_type else ""',
        'if content_type in ext_map or content_type.startswith("video/") or content_type == "application/octet-stream" or sniffed_raw:',
        '    ext = ext_map.get(content_type) or sniff_video_ext(raw_bytes) or "bin"',
        '    out = f"output.{ext}"',
        "    Path(out).write_bytes(raw_bytes)",
        '    print(f"已保存 {out}（{content_type or ext}）")',
        'elif not content_type or content_type == "application/json" or content_type.endswith("+json"):',
        "    body = resp.json()",
        '    items = body.get("data") if isinstance(body, dict) else None',
        "    item = items[0] if isinstance(items, list) and items else (body if isinstance(body, dict) else {})",
        '    if isinstance(item, dict) and item.get("b64_json"):',
        '        raw_b64 = item["b64_json"]',
        '        mime = (item.get("mime_type") or "").split(";", 1)[0].strip().lower()',
        '        if raw_b64.startswith("data:") and "," in raw_b64:',
        '            header, raw_b64 = raw_b64.split(",", 1)',
        "            if not mime:",
        '                mime = header[5:].split(";", 1)[0].strip().lower()',
        "        video_bytes = base64.b64decode(raw_b64)",
        '        ext = ext_map.get(mime) or sniff_video_ext(video_bytes) or "mp4"',
        '        out = f"output.{ext}"',
        "        Path(out).write_bytes(video_bytes)",
        '        print(f"已保存 {out}")',
        "    else:",
        "        print(body)",
        "else:",
        '    raise RuntimeError(f"收到不受支持的视频响应类型：{content_type}")'
      ].join("\n");
    }
    return [
      "# 依赖安装：pip install httpx",
      ...(mod === "audio" && requiresCloneVoice.value ? [`# ${CLONE_VOICE_PRECONDITION_HINT}`] : []),
      "import httpx",
      ...(mod === "audio" ? ["from pathlib import Path"] : []),
      "",
      `endpoint = ${toPythonString(url)}`,
      `api_key = ${toPythonString(SAFE_API_KEY_PLACEHOLDER)}`,
      "import json",
      `payload = json.loads(${toPythonString(JSON.stringify(payload))})`,
      "",
      "resp = httpx.post(",
      "    endpoint,",
      '    headers={"Authorization": "Bearer " + api_key},',
      "    json=payload,",
      "    timeout=300.0,",
      ")",
      "resp.raise_for_status()",
      mod === "audio"
        ? `Path(${toPythonString(`output.${audioFormat.value}`)}).write_bytes(resp.content)\nprint("音频已保存")`
        : "print(resp.json())"
    ].join("\n");
  }

  // JavaScript / Node.js 18+ 原生 fetch
  if (mod === "video") {
    return [
      "// 适用于 Node.js 18+ 原生 fetch（自动兼容 JSON 与原始视频流 MP4/WebM/Ogg）",
      'import { writeFile } from "node:fs/promises";',
      "",
      `const endpoint = ${toJsSafeJson(url, 0)};`,
      `const apiKey = ${toJsSafeJson(SAFE_API_KEY_PLACEHOLDER, 0)};`,
      `const payload = ${toJsSafeJson(payload, 2)};`,
      "",
      "const res = await fetch(endpoint, {",
      '  method: "POST",',
      "  headers: {",
      '    "Content-Type": "application/json",',
      '    Authorization: "Bearer " + apiKey',
      "  },",
      "  body: JSON.stringify(payload)",
      "});",
      'if (!res.ok) throw new Error("请求失败：" + res.status);',
      'const contentType = (res.headers?.get("content-type") || "").split(";")[0].trim().toLowerCase();',
      'const extMap = { "video/mp4": "mp4", "video/webm": "webm", "video/ogg": "ogg" };',
      "const sniffVideoExt = (bytes) => {",
      '  if (bytes.length >= 4 && bytes[0] === 0x1a && bytes[1] === 0x45 && bytes[2] === 0xdf && bytes[3] === 0xa3) return "webm";',
      '  if (bytes.length >= 4 && bytes[0] === 0x4f && bytes[1] === 0x67 && bytes[2] === 0x67 && bytes[3] === 0x53) return "ogg";',
      '  if (bytes.length >= 8 && bytes[4] === 0x66 && bytes[5] === 0x74 && bytes[6] === 0x79 && bytes[7] === 0x70) return "mp4";',
      '  return "";',
      "};",
      'if (extMap[contentType] || contentType.startsWith("video/") || contentType === "application/octet-stream") {',
      "  const bytes = new Uint8Array(await res.arrayBuffer());",
      '  const ext = extMap[contentType] || sniffVideoExt(bytes) || "bin";',
      '  const outFile = "output." + ext;',
      "  await writeFile(outFile, bytes);",
      '  process.stdout.write(`已保存 ${outFile}（${contentType || ext}）\\n`);',
      '} else if (!contentType || contentType === "application/json" || contentType.endsWith("+json")) {',
      "  const body = await res.json();",
      "  const item = Array.isArray(body?.data) && body.data.length > 0 ? body.data[0] : body;",
      "  if (item?.b64_json) {",
      "    let rawB64 = String(item.b64_json);",
      '    let mime = String(item.mime_type || "").split(";")[0].trim().toLowerCase();',
      '    if (rawB64.startsWith("data:") && rawB64.includes(",")) {',
      '      const idx = rawB64.indexOf(",");',
      '      if (!mime) mime = rawB64.slice(5, idx).split(";")[0].trim().toLowerCase();',
      "      rawB64 = rawB64.slice(idx + 1);",
      "    }",
      '    const bytes = Uint8Array.from(Buffer.from(rawB64, "base64"));',
      '    const ext = extMap[mime] || sniffVideoExt(bytes) || "mp4";',
      '    const outFile = "output." + ext;',
      "    await writeFile(outFile, bytes);",
      '    process.stdout.write(`已保存 ${outFile}\\n`);',
      "  } else {",
      '    process.stdout.write(JSON.stringify(body, null, 2) + "\\n");',
      "  }",
      "} else {",
      '  throw new Error("收到不受支持的视频响应类型：" + contentType);',
      "}"
    ].join("\n");
  }

  return [
    "// 适用于 Node.js 18+ 原生 fetch",
    ...(mod === "audio" && requiresCloneVoice.value ? [`// ${CLONE_VOICE_PRECONDITION_HINT}`] : []),
    ...(mod === "audio" ? ['import { writeFile } from "node:fs/promises";'] : []),
    "",
    `const endpoint = ${toJsSafeJson(url, 0)};`,
    `const apiKey = ${toJsSafeJson(SAFE_API_KEY_PLACEHOLDER, 0)};`,
    `const payload = ${toJsSafeJson(payload, 2)};`,
    "",
    "const res = await fetch(endpoint, {",
    '  method: "POST",',
    "  headers: {",
    '    "Content-Type": "application/json",',
    '    Authorization: "Bearer " + apiKey',
    "  },",
    "  body: JSON.stringify(payload)",
    "});",
    'if (!res.ok) throw new Error("请求失败：" + res.status);',
    mod === "audio"
      ? `await writeFile(${toJsSafeJson(`output.${audioFormat.value}`, 0)}, new Uint8Array(await res.arrayBuffer()));\nprocess.stdout.write("音频文件已保存\\n");`
      : mod === "chat" && streamEnabled.value
      ? [
          'const decoder = new TextDecoder("utf-8");',
          "for await (const chunk of res.body) {",
          "  process.stdout.write(decoder.decode(chunk, { stream: true }));",
          "}",
          "const tail = decoder.decode();",
          "if (tail) process.stdout.write(tail);"
        ].join("\n")
      : 'process.stdout.write(JSON.stringify(await res.json(), null, 2) + "\\n");'
  ].join("\n");
});

async function runConnectivityPing(): Promise<void> {
  const snapshot: PingTargetSnapshot = { ...currentPingTarget.value };
  if (testingPing.value && isSamePingTarget(pingTarget.value, snapshot)) return;
  const gen = ++pingGeneration;
  if (pingAbortCtrl) {
    pingAbortCtrl.abort();
  }
  const ctrl = new AbortController();
  pingAbortCtrl = ctrl;
  testingPing.value = true;
  pingError.value = "";
  pingResult.value = null;
  pingTarget.value = snapshot;
  try {
    const res = await apiFetch<GatewayPingResult>("/api/gateway/ping", {
      method: "POST",
      body: {
        model: snapshot.model,
        protocol: snapshot.protocol
      },
      signal: ctrl.signal
    });
    if (gen !== pingGeneration || !isSamePingTarget(snapshot, currentPingTarget.value)) return;
    pingTarget.value = snapshot;
    pingResult.value = res;
  } catch (err) {
    if (gen !== pingGeneration || !isSamePingTarget(snapshot, currentPingTarget.value)) return;
    pingTarget.value = snapshot;
    pingError.value = err instanceof Error ? err.message : "网关连通探测失败";
  } finally {
    if (gen === pingGeneration) {
      if (pingAbortCtrl === ctrl) pingAbortCtrl = null;
      testingPing.value = false;
    }
  }
}

function selectModality(next: TesterModality): void {
  if (next === modality.value) return;
  invalidateConnectivityPing();
  modality.value = next;
  const initMod = props.initialModality || "chat";
  modelInput.value = next === initMod ? (props.initialModel || "") : "";
}

function resetDefaults(): void {
  invalidateConnectivityPing();
  baseUrlInput.value = resolveDefaultBaseUrl();
  const initMod = props.initialModality || "chat";
  modelInput.value = modality.value === initMod ? (props.initialModel || "") : "";
  promptInput.value = "";
  streamEnabled.value = true;
  imageSize.value = "1024x1024";
  audioFormat.value = "wav";
  asrResponseFormat.value = "json";
}

const highlightLang = computed(() =>
  language.value === "curl" ? "bash" : language.value
);
</script>

<template>
  <ModalDialog
    :open="open"
    title="六模态三语言接口代码调试器"
    subtitle="覆盖对话、向量、生图、视频、语音合成与语音转写，生成严格防注入转义的 cURL / Python / JavaScript 代码并支持一键测通"
    size="xl"
    @update:open="emit('update:open', $event)"
  >
    <template #icon>
      <span class="playground-dialog-mark"><Code2 aria-hidden="true" /></span>
    </template>

    <div class="gateway-tester space-y-4 text-xs">
      <!-- 六模态选择栏 -->
      <div class="flex flex-wrap items-center justify-between gap-2">
        <div class="gateway-dialog-tabs" role="group" aria-label="示例接口类型">
          <button
            v-for="item in MODALITY_LIST"
            :key="item.key"
            type="button"
            :aria-pressed="modality === item.key"
            @click="selectModality(item.key)"
          >
            <MessageSquare v-if="item.key === 'chat'" class="h-3.5 w-3.5" />
            <Layers v-else-if="item.key === 'embeddings'" class="h-3.5 w-3.5" />
            <ImageIcon v-else-if="item.key === 'image'" class="h-3.5 w-3.5" />
            <Film v-else-if="item.key === 'video'" class="h-3.5 w-3.5" />
            <Mic v-else-if="item.key === 'transcription'" class="h-3.5 w-3.5" />
            <Volume2 v-else class="h-3.5 w-3.5" />
            {{ item.shortLabel }}
          </button>
        </div>

        <div class="flex items-center gap-2">
          <button
            type="button"
            :disabled="testingPing"
            class="nexus-btn-secondary py-1.5"
            @click="void runConnectivityPing()"
          >
            <Activity class="h-3.5 w-3.5 text-emerald-500" />
            {{ testingPing ? "测通中..." : "一键测通此模态" }}
          </button>
          <button type="button" class="nexus-btn-secondary py-1.5" @click="resetDefaults">
            <RotateCcw class="h-3.5 w-3.5" />
            重置
          </button>
        </div>
      </div>

      <!-- 连通探测结果条 -->
      <div
        v-if="pingResult || pingError"
        data-testid="gateway-ping-banner"
        class="flex flex-wrap items-center justify-between gap-2 rounded-xl border px-3 py-2 text-[11px]"
        :class="
          pingError || !pingResult?.ok
            ? 'border-rose-500/35 bg-rose-500/10 text-rose-700 dark:text-rose-300'
            : 'border-emerald-500/35 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300'
        "
      >
        <div class="flex flex-wrap items-center gap-2">
          <StatusBadge
            :tone="pingError || !pingResult?.ok ? 'danger' : 'success'"
            :label="pingError || !pingResult?.ok ? '未就绪' : '网关畅通'"
            size="xs"
          />
          <span
            v-if="pingTarget"
            data-testid="gateway-ping-target"
            class="rounded-md border border-current/20 bg-current/5 px-1.5 py-0.5 font-mono text-[10px]"
          >
            {{ pingTarget.modalityLabel }} · {{ pingTarget.model }}（{{ pingTarget.protocol }}）
          </span>
          <span>{{ pingError || pingResult?.diagnostic }}</span>
        </div>
        <span v-if="pingResult" class="font-mono">{{ formatLatencyMs(pingResult.latency_ms) }}</span>
      </div>

      <!-- 参数配置区 -->
      <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
        <label class="space-y-1">
          <span class="text-nexus-muted">统一网关基础地址（自动规范至 /v1）</span>
          <input v-model="baseUrlInput" type="text" class="nexus-input font-mono" />
        </label>
        <label class="space-y-1">
          <span class="text-nexus-muted">目标模型标识（所需作用域：{{ currentMeta.requiredScope }}）</span>
          <input
            v-model="modelInput"
            type="text"
            :placeholder="currentMeta.defaultModel"
            class="nexus-input font-mono"
          />
        </label>
      </div>

      <div
        v-if="sanitizedUrlInfo.warning"
        class="flex items-center gap-1.5 rounded-xl border border-amber-500/35 bg-amber-500/10 px-3 py-2 text-amber-800 dark:text-amber-200"
      >
        <AlertTriangle class="h-3.5 w-3.5 shrink-0" />
        <span>{{ sanitizedUrlInfo.warning }}</span>
      </div>

      <div class="grid grid-cols-1 gap-3 sm:grid-cols-12">
        <label class="space-y-1 sm:col-span-8">
          <span class="text-nexus-muted">{{ currentMeta.promptLabel }}</span>
          <textarea
            v-model="promptInput"
            rows="2"
            :placeholder="currentMeta.defaultPrompt"
            class="nexus-input resize-none"
          />
        </label>
        <div class="flex flex-col justify-end space-y-1.5 sm:col-span-4">
          <label v-if="modality === 'chat'" class="flex cursor-pointer items-center justify-between rounded-xl border border-nexus-border bg-nexus-elevated px-3 py-2.5">
            <span class="text-nexus-text">启用流式输出（实时事件流 SSE）</span>
            <input v-model="streamEnabled" type="checkbox" class="h-4 w-4 accent-sky-600" />
          </label>
          <label v-else-if="modality === 'image'" class="space-y-1">
            <span class="text-nexus-muted">示例尺寸</span>
            <select v-model="imageSize" class="nexus-select font-mono">
              <option value="1024x1024">1024×1024 方图</option>
              <option value="1024x576">1024×576 横屏</option>
              <option value="768x1024">768×1024 竖屏</option>
            </select>
          </label>
          <label v-else-if="modality === 'audio'" class="space-y-1">
            <span class="text-nexus-muted">输出音频格式</span>
            <select v-model="audioFormat" class="nexus-select font-mono">
              <option value="wav">WAV 无损波形</option>
              <option value="mp3">MP3 压缩格式</option>
            </select>
          </label>
          <label v-else-if="modality === 'transcription'" class="space-y-1">
            <span class="text-nexus-muted">转写响应格式</span>
            <select v-model="asrResponseFormat" class="nexus-select font-mono">
              <option value="json">JSON（含 text 字段）</option>
              <option value="text">纯文本（Plain Text）</option>
            </select>
          </label>
          <div v-else class="rounded-xl border border-nexus-border bg-nexus-elevated px-3 py-2 text-[11px] text-nexus-muted">
            {{ currentMeta.responseHint }}
          </div>
        </div>
      </div>

      <div
        v-if="modality === 'audio' && requiresCloneVoice"
        role="note"
        data-testid="tester-clone-voice-warning"
        class="flex items-center gap-1.5 rounded-xl border border-amber-500/35 bg-amber-500/10 px-3 py-2 text-amber-800 dark:text-amber-200"
      >
        <AlertTriangle class="h-3.5 w-3.5 shrink-0" />
        <span>{{ CLONE_VOICE_PRECONDITION_HINT }}</span>
      </div>

      <div
        v-if="modality === 'transcription' && transcriptionFileInfo.warning"
        role="alert"
        data-testid="asr-filename-warning"
        class="flex items-center gap-1.5 rounded-xl border border-amber-500/35 bg-amber-500/10 px-3 py-2 text-amber-800 dark:text-amber-200"
      >
        <AlertTriangle class="h-3.5 w-3.5 shrink-0" />
        <span>{{ transcriptionFileInfo.warning }}</span>
      </div>

      <!-- 三语言代码预览终端（亮色柔化外框，深色画布护对比度） -->
      <div class="gateway-example-code">
        <div class="flex flex-wrap items-center justify-between gap-2 border-b border-slate-800 bg-slate-900/90 px-3 py-2">
          <div class="inline-flex items-center gap-1 rounded-lg bg-slate-950/70 p-0.5">
            <button
              v-for="lt in LANGUAGE_TABS"
              :key="lt.key"
              type="button"
              class="inline-flex items-center gap-1 rounded-md px-2.5 py-1 text-[11px] font-medium transition"
              :class="
                language === lt.key
                  ? 'bg-sky-500/20 text-sky-300'
                  : 'text-slate-400 hover:text-slate-200'
              "
              @click="language = lt.key"
            >
              <Terminal v-if="lt.key === 'curl'" class="h-3 w-3" />
              <Code2 v-else class="h-3 w-3" />
              {{ lt.label }}
            </button>
          </div>

          <div class="flex items-center gap-1.5">
            <button
              type="button"
              class="inline-flex items-center gap-1 rounded-lg border border-slate-700 bg-slate-800/90 px-2 py-1 text-[11px] text-slate-300 hover:text-white"
              @click="wrapLines = !wrapLines"
            >
              <WrapText class="h-3 w-3" />
              {{ wrapLines ? "取消折行" : "自动折行" }}
            </button>
            <CopyButton
              v-if="!(modality === 'transcription' && transcriptionFileInfo.unsupported)"
              :text="generatedCode"
              label="复制完整代码"
              toast-target="调试代码"
              variant="dark"
              size="xs"
            />
            <span
              v-else
              class="rounded-md border border-amber-500/40 bg-amber-500/15 px-2 py-1 text-[10px] font-medium text-amber-300"
            >
              请先修正文件名
            </span>
          </div>
        </div>
        <div class="max-h-72 w-full overflow-x-auto overflow-y-auto p-3.5">
          <HighlightedCodeBlock
            :code="generatedCode"
            :lang="highlightLang"
            :wrap-lines="wrapLines"
            show-line-numbers
          />
        </div>
      </div>

      <div class="flex items-center gap-1.5 text-[11px] text-nexus-muted">
        <ShieldCheck class="h-3.5 w-3.5 shrink-0 text-emerald-500" />
        <span>安全约定：示例永不硬编码管理员会话令牌，已自动应用占位符 <code>{{ SAFE_API_KEY_PLACEHOLDER }}</code> 与严格转义。</span>
      </div>
    </div>

    <template #footer>
      <button type="button" class="nexus-btn-secondary" @click="emit('update:open', false)">关闭</button>
    </template>
  </ModalDialog>
</template>
