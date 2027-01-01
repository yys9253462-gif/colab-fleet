<script setup lang="ts">
import { modelFetch } from "./modelFetch";
import ModelMark from "../recipes/ModelMark.vue";
import PreviewMark from "./PreviewMark.vue";
import "./playgroundMedia.css";
// 语音识别转写试验场面板（支持拖拽上传、本地音频试听条、JSON/SRT/VTT/详细时间戳格式切换、一键复制与字幕下载）
import { computed, onDeactivated, onBeforeUnmount, ref, watch } from "vue";
import { Download, FileAudio2, KeyRound, Mic, RefreshCw, Rocket, Square, UploadCloud, X } from "lucide-vue-next";
import { resolveApiUrl } from "@/shared/api/client";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatBytes } from "@/shared/utils/format";
import { translateHttpError, translateNetworkError } from "@/shared/utils/friendlyErrors";
import CopyButton from "@/shared/components/CopyButton.vue";
import {
  classifyPlaygroundError,
  isSafeMediaMime,
  sanitizeMediaMime,
  type PlaygroundErrorGuide
} from "./errorGuidance";
import { archiveNodeId, type PlaygroundArchiveResult } from "./archiveResult";

const props = defineProps<{
  model: string;
  apiKey: string;
  deploymentId?: string;
  issuingKey?: boolean;
  prefillLanguage?: { id: number; language: string } | null;
}>();
const emit = defineEmits<{
  (e: "archive", value: PlaygroundArchiveResult): void;
  (e: "request-quick-key"): void;
  (e: "open-key-editor"): void;
  (e: "go-deploy"): void;
}>();

type TranscriptionResponseFormat = "json" | "srt" | "vtt" | "verbose_json";

const RESPONSE_FORMAT_OPTIONS: ReadonlyArray<{
  value: TranscriptionResponseFormat;
  label: string;
  ext: string;
  mime: string;
}> = [
  { value: "json", label: "JSON（默认）", ext: "txt", mime: "text/plain;charset=utf-8" },
  { value: "srt", label: "SRT 字幕", ext: "srt", mime: "text/plain;charset=utf-8" },
  { value: "vtt", label: "VTT 字幕", ext: "vtt", mime: "text/vtt;charset=utf-8" },
  { value: "verbose_json", label: "详细时间戳（verbose_json）", ext: "json", mime: "application/json;charset=utf-8" }
];

const ui = useUiStore();
const file = ref<File | null>(null);
const previewUrl = ref("");
const dragging = ref(false);
const language = ref("");
const responseFormat = ref<TranscriptionResponseFormat>("json");
const resultFormat = ref<TranscriptionResponseFormat>("json");
const rawResultPayload = ref("");
const lastSourceName = ref("");
const loading = ref(false);
const elapsedSec = ref(0);
const text = ref<string | null>(null);
const error = ref("");
const errorGuide = ref<PlaygroundErrorGuide | null>(null);
const simulated = ref(false);
const fileInputRef = ref<HTMLInputElement | null>(null);

// 详细时间戳（verbose_json）在无语音时展示文本合法为空，只要已完成转写且保留了有效原始结构即可下载 .json
const canDownloadSubtitle = computed(() => {
  if (text.value === null) return false;
  if (resultFormat.value === "verbose_json") {
    return rawResultPayload.value.trim().length > 0;
  }
  return Boolean(text.value) && (resultFormat.value === "srt" || resultFormat.value === "vtt");
});
const downloadButtonLabel = computed(() => {
  if (resultFormat.value === "srt") return "下载 .srt 字幕";
  if (resultFormat.value === "vtt") return "下载 .vtt 字幕";
  return "下载 .json 时间戳";
});
const copyButtonLabel = computed(() => {
  if (resultFormat.value === "srt" || resultFormat.value === "vtt") return "复制字幕";
  return "复制文稿";
});

let ticker: number | null = null;
let abortCtrl: AbortController | null = null;

watch(
  () => props.prefillLanguage?.id,
  () => {
    if (props.prefillLanguage && typeof props.prefillLanguage.language === "string") {
      language.value = props.prefillLanguage.language;
    }
  },
  { immediate: true }
);

watch(
  () => props.model,
  (next, prev) => {
    // 切换顶部转写模型时立即中止在途转写请求并复位计时，防止旧模型延迟返回覆盖新模型视图
    if (next !== prev) {
      cancelTranscribe(false);
      elapsedSec.value = 0;
    }
    errorGuide.value = null;
    error.value = "";
  }
);

watch(
  () => props.apiKey,
  () => {
    errorGuide.value = null;
    error.value = "";
  }
);

function handleErrorAction(): void {
  const act = errorGuide.value?.action;
  if (act === "issue_key") emit("request-quick-key");
  else if (act === "change_key") emit("open-key-editor");
  else if (act === "deploy_model") emit("go-deploy");
  else if (act === "retry") void transcribe();
}

function revokePreview(): void {
  if (previewUrl.value) {
    URL.revokeObjectURL(previewUrl.value);
    previewUrl.value = "";
  }
}

function startTimer(): void {
  elapsedSec.value = 0;
  stopTimer();
  ticker = window.setInterval(() => {
    elapsedSec.value += 1;
  }, 1000);
}

function stopTimer(): void {
  if (ticker !== null) {
    window.clearInterval(ticker);
    ticker = null;
  }
}

function cancelTranscribe(notify = true): void {
  if (abortCtrl) {
    abortCtrl.abort();
    abortCtrl = null;
    if (notify) ui.notify("info", "已取消本次语音转写");
  }
  stopTimer();
  loading.value = false;
}

const ALLOWED_AUDIO_EXT_RE = /\.(?:wav|mp3|m4a|mp4|webm|ogg|oga|opus|flac|aac|wma|amr)$/i;
const ALLOWED_AUDIO_CONTAINER_MIMES = new Set(["video/mp4", "video/webm", "application/ogg"]);

function isAllowedAudioFile(selection: File): boolean {
  const mime = (selection.type || "").split(";", 1)[0].trim().toLowerCase();
  const name = (selection.name || "").trim();
  const extOk = ALLOWED_AUDIO_EXT_RE.test(name);
  if (mime) {
    const mimeOk = isSafeMediaMime(mime, "audio") || ALLOWED_AUDIO_CONTAINER_MIMES.has(mime);
    if (!mimeOk) return false;
    const hasExt = /\.[a-z0-9]{1,10}$/i.test(name);
    return !hasExt || extOk;
  }
  return extOk;
}

function previewMime(selection: File): string {
  const type = selection.type.split(";", 1)[0].trim().toLowerCase();
  if (ALLOWED_AUDIO_CONTAINER_MIMES.has(type)) return type;
  if (type) return sanitizeMediaMime(type, "audio/mpeg", "audio");
  const ext = selection.name.split(".").pop()?.toLowerCase() ?? "";
  const aliases: Record<string, string> = { mp3: "mpeg", m4a: "mp4", oga: "ogg", wma: "x-ms-wma" };
  return "audio/" + (aliases[ext] || ext);
}

function formatSegmentTime(sec: unknown): string {
  const num = Number(sec);
  if (!Number.isFinite(num) || num < 0) return "00:00.00";
  // 先统一四舍五入为整数厘秒再按 6000 厘秒拆分分/秒，杜绝 59.999 显示成 00:60.00 等跨分钟未进位错误
  const totalCentis = Math.round(num * 100);
  const mins = Math.floor(totalCentis / 6000);
  const remCentis = totalCentis % 6000;
  const secs = Math.floor(remCentis / 100);
  const centis = remCentis % 100;
  return `${String(mins).padStart(2, "0")}:${String(secs).padStart(2, "0")}.${String(centis).padStart(2, "0")}`;
}

function downloadTranscript(): void {
  const payload =
    resultFormat.value === "verbose_json"
      ? rawResultPayload.value || text.value || ""
      : text.value || "";
  if (!payload) return;
  const opt = RESPONSE_FORMAT_OPTIONS.find((item) => item.value === resultFormat.value) || RESPONSE_FORMAT_OPTIONS[0];
  const baseName = (lastSourceName.value || "星穹转写字幕")
    .replace(/\.[^.]+$/, "")
    .replace(/[\\/:*?"<>|]+/g, "_")
    .trim() || "星穹转写字幕";
  const filename = `${baseName}.${opt.ext}`;
  const blob = new Blob([payload], { type: opt.mime });
  const url = URL.createObjectURL(blob);
  const link = document.createElement("a");
  link.href = url;
  link.download = filename;
  document.body.appendChild(link);
  link.click();
  document.body.removeChild(link);
  URL.revokeObjectURL(url);
  ui.notify("success", `已下载 ${filename}`);
}

function applyFile(selection?: File | null): void {
  cancelTranscribe(false);
  error.value = "";
  errorGuide.value = null;
  text.value = null;
  rawResultPayload.value = "";
  revokePreview();
  file.value = null;
  if (!selection) return;
  if (!isAllowedAudioFile(selection)) {
    error.value = "仅支持 WAV / MP3 / M4A / FLAC / OGG / WebM / MP4 等音频格式，已拦截不受支持的文件类型。";
    if (fileInputRef.value) fileInputRef.value.value = "";
    return;
  }
  if (!selection.size || selection.size > 32 * 1024 * 1024) {
    error.value = selection.size ? "文件超过 32 MiB，请选择更小的录音文件。" : "录音文件为空，请重新选择。";
    if (fileInputRef.value) fileInputRef.value.value = "";
    return;
  }
  file.value = selection;
  const safePreviewMime = previewMime(selection);
  previewUrl.value = URL.createObjectURL(new Blob([selection], { type: safePreviewMime }));
}

function chooseFile(event: Event): void {
  const input = event.target as HTMLInputElement;
  applyFile(input.files?.[0]);
}

function clearFile(): void {
  applyFile(null);
  if (fileInputRef.value) fileInputRef.value.value = "";
}

function handleDrop(ev: DragEvent): void {
  dragging.value = false;
  const dropped = ev.dataTransfer?.files?.[0];
  if (dropped) applyFile(dropped);
}

async function transcribe(): Promise<void> {
  if (!file.value || loading.value) return;
  errorGuide.value = null;
  const model = props.model.trim();
  if (!model) {
    error.value = "请先在顶部选定或手动输入兼容语音转写的模型标识（如 whisper）。";
    errorGuide.value = {
      kind: "no_model",
      hint: "模型广场已内置 Fun-ASR-Nano、faster-whisper、Qwen3-ASR、Whisper-Large-v3-Turbo 与 SenseVoice 语音识别配方，点击右侧直达部署。",
      action: "deploy_model",
      actionLabel: "去广场部署模型"
    };
    return;
  }
  if (!props.apiKey.trim()) {
    error.value = "当前尚未配置统一网关接口密钥，点击右侧即可一键签发会话密钥。";
    errorGuide.value = {
      kind: "missing_key",
      hint: "签发后自动保存在当前标签页会话内，切页或刷新无需重复签发。",
      action: "issue_key",
      actionLabel: "一键签发临时密钥"
    };
    return;
  }
  const requestedFormat = responseFormat.value;
  const form = new FormData();
  form.append("file", file.value);
  form.append("model", model);
  form.append("response_format", requestedFormat);
  const requestedLanguage = language.value.trim();
  if (requestedLanguage) form.append("language", requestedLanguage);
  const filename = file.value.name;

  loading.value = true;
  error.value = "";
  text.value = null;
  rawResultPayload.value = "";
  startTimer();
  const controller = new AbortController();
  abortCtrl = controller;
  let lastHttpStatus = 0;

  try {
    const pinnedDeploymentId = (props.deploymentId || "").trim();
    const requestHeaders: Record<string, string> = {
      Authorization: "Bearer " + props.apiKey.trim()
    };
    if (pinnedDeploymentId) {
      requestHeaders["X-Nexus-Deployment-ID"] = pinnedDeploymentId;
    }
    const res = await modelFetch(resolveApiUrl("/v1/audio/transcriptions"), {
      method: "POST",
      headers: requestHeaders,
      body: form,
      signal: controller.signal
    }, 10 * 60_000);
    if (abortCtrl !== controller) return;
    lastHttpStatus = res.status;
    const raw = await res.text();
    if (abortCtrl !== controller) return;
    let parsed: {
      text?: unknown;
      segments?: Array<{ start?: number; end?: number; text?: string }>;
    } | null = null;
    try {
      parsed = JSON.parse(raw) as {
        text?: unknown;
        segments?: Array<{ start?: number; end?: number; text?: string }>;
      };
    } catch {
      /* 非 JSON 响应（如 SRT / VTT 字幕纯文本或非 JSON 错误）保留原文处理 */
    }
    if (!res.ok) throw new Error(translateHttpError(res.status, parsed, raw));

    let displayText = "";
    if (requestedFormat === "srt" || requestedFormat === "vtt") {
      displayText = typeof parsed?.text === "string" ? parsed.text : raw;
      rawResultPayload.value = displayText;
    } else if (requestedFormat === "verbose_json") {
      if (!parsed || (typeof parsed.text !== "string" && !Array.isArray(parsed.segments))) {
        throw new Error("详细时间戳响应缺少有效结构字段。");
      }
      rawResultPayload.value = JSON.stringify(parsed, null, 2);
      if (Array.isArray(parsed.segments) && parsed.segments.length > 0) {
        displayText = parsed.segments
          .map((seg) => `[${formatSegmentTime(seg.start)} → ${formatSegmentTime(seg.end)}] ${(seg.text || "").trim()}`)
          .join("\n");
      } else {
        displayText = typeof parsed.text === "string" ? parsed.text : rawResultPayload.value;
      }
    } else {
      if (typeof parsed?.text !== "string") throw new Error("转写响应缺少文本字段。");
      displayText = parsed.text;
      rawResultPayload.value = displayText;
    }

    resultFormat.value = requestedFormat;
    lastSourceName.value = filename;
    text.value = displayText;
    simulated.value = res.headers.get("X-Nexus-Mode") === "simulation";
    ui.notify("success", simulated.value ? "已完成演练转写" : "语音转写完成", `耗时 ${elapsedSec.value} 秒`);
    emit("archive", {
      model,
      nodeId: archiveNodeId(res),
      prompt: filename,
      outputText: simulated.value ? "演练转写（未调用真实模型）" + displayText : displayText,
      params: {
        operation: "transcription",
        response_format: requestedFormat,
        ...(requestedLanguage ? { language: requestedLanguage } : {}),
        ...(simulated.value ? { mode: "simulation" } : {})
      }
    });
  } catch (exc) {
    if (abortCtrl !== controller) return;
    if (exc instanceof DOMException && exc.name === "AbortError") {
      ui.notify("info", "已取消本次语音转写");
    } else {
      const msg = translateNetworkError(exc);
      error.value = msg;
      errorGuide.value = classifyPlaygroundError(lastHttpStatus, msg);
    }
  } finally {
    if (abortCtrl === controller) {
      stopTimer();
      abortCtrl = null;
      loading.value = false;
    }
  }
}

onBeforeUnmount(() => {
  cancelTranscribe(false);
  revokePreview();
});
const mediaElements = ref<HTMLMediaElement | null>(null);
onDeactivated(() => {
  mediaElements.value?.pause();
});
</script>

<template>
  <div class="media-workspace" data-mode="transcription">
    <!-- 左：音频文件拖拽投放与语言参数 -->
    <div class="media-settings nexus-card">
      <div class="media-head">
        <span class="media-title"><ModelMark kind="transcription" />上传录音文件（最大 32 MiB）</span>
        <span class="rounded-full bg-emerald-500/12 px-2 py-0.5 text-[10px] font-medium text-emerald-700 dark:text-emerald-300">
          自动语种检测
        </span>
      </div>

      <!-- 拖拽投放区 -->
      <div
        class="recording-drop" tabindex="0" role="button" aria-label="点击选择或将音频拖拽至此"
        @keydown.enter.prevent="fileInputRef?.click()"
        @keydown.space.prevent="fileInputRef?.click()"
        :class="
          dragging
            ? 'border-sky-500 bg-sky-500/10'
            : 'border-nexus-border bg-nexus-elevated/60 hover:border-sky-500/45'
        "
        @dragover.prevent="dragging = true"
        @dragleave.prevent="dragging = false"
        @drop.prevent="handleDrop"
        @click="fileInputRef?.click()"
      >
        <input
          ref="fileInputRef"
          type="file"
          accept="audio/*,.m4a,.webm,.mp4,.wav,.mp3,.ogg,.flac"
          class="hidden"
          @click.stop
          @change="chooseFile"
        />
        <UploadCloud class="h-7 w-7 text-sky-500" />
        <p class="mt-2 font-medium text-nexus-text">点击选择或将音频拖拽至此</p>
        <p class="mt-0.5 text-[11px] text-nexus-muted">支持 WAV / MP3 / M4A / FLAC / WebM 等常见格式</p>
      </div>

      <!-- 已选文件详情与本地试听条 -->
      <div
        v-if="file"
        class="space-y-2 rounded-xl border border-nexus-border bg-nexus-elevated p-3"
      >
        <div class="flex items-center justify-between gap-2">
          <div class="flex min-w-0 items-center gap-2">
            <FileAudio2 class="h-4 w-4 shrink-0 text-emerald-500" />
            <span class="truncate font-mono font-medium text-nexus-text" :title="file.name">{{ file.name }}</span>
          </div>
          <div class="flex shrink-0 items-center gap-2">
            <span class="font-mono text-[10px] text-nexus-muted">{{ formatBytes(file.size) }}</span>
            <button
              type="button"
              title="移除已选音频"
              class="rounded p-0.5 text-nexus-muted hover:text-rose-500"
              @click="clearFile"
            >
              <X class="h-3.5 w-3.5" />
            </button>
          </div>
        </div>
        <audio ref="mediaElements" v-if="previewUrl" :src="previewUrl" controls class="w-full" />
      </div>

      <div class="grid grid-cols-1 gap-2.5 sm:grid-cols-2">
        <label class="block space-y-1">
          <span class="text-nexus-muted">录音语言代码（选填）</span>
          <input
            v-model="language"
            class="nexus-input bg-nexus-bg font-mono"
            placeholder="例如 zh 或 en，留空自动识别语种"
          />
        </label>
        <label class="block space-y-1">
          <span class="text-nexus-muted">输出格式（response_format）</span>
          <select
            v-model="responseFormat"
            data-testid="transcription-format-select"
            class="nexus-select bg-nexus-bg"
          >
            <option v-for="opt in RESPONSE_FORMAT_OPTIONS" :key="opt.value" :value="opt.value">
              {{ opt.label }}
            </option>
          </select>
        </label>
      </div>

      <div
        v-if="error"
        role="alert"
        class="space-y-2 rounded-xl border border-rose-500/35 bg-rose-500/10 p-3 text-rose-700 dark:text-rose-300"
      >
        <div class="flex flex-wrap items-center justify-between gap-2">
          <span class="font-medium">{{ error }}</span>
          <button
            v-if="errorGuide && errorGuide.action !== 'none'"
            type="button"
            :disabled="errorGuide.action === 'issue_key' && issuingKey"
            class="inline-flex shrink-0 items-center gap-1 rounded-lg bg-sky-600 px-2.5 py-1 text-[11px] font-semibold text-white hover:bg-sky-500 disabled:opacity-50"
            @click="handleErrorAction"
          >
            <KeyRound v-if="errorGuide.action === 'issue_key' || errorGuide.action === 'change_key'" class="h-3 w-3" />
            <Rocket v-else-if="errorGuide.action === 'deploy_model'" class="h-3 w-3" />
            <RefreshCw v-else class="h-3 w-3" />
            {{ errorGuide.action === "issue_key" && issuingKey ? "正在签发..." : errorGuide.actionLabel }}
          </button>
        </div>
        <p v-if="errorGuide?.hint" class="text-[11px] opacity-90">{{ errorGuide.hint }}</p>
      </div>

      <div class="media-submit">
        <button
          type="button"
          class="nexus-btn-primary flex-1 py-2.5"
          :disabled="!file || loading"
          @click="void transcribe()"
        >
          <Mic class="h-4 w-4" />
          {{ loading ? `正在转写（已耗时 ${elapsedSec} 秒）...` : "立即开始语音转写" }}
        </button>
        <button
          v-if="loading"
          type="button"
          class="inline-flex shrink-0 items-center gap-1 rounded-xl border border-rose-500/40 bg-rose-500/15 px-3 py-2.5 text-xs font-semibold text-rose-600 transition hover:bg-rose-500/25 dark:text-rose-300"
          @click="cancelTranscribe()"
        >
          <Square class="h-3.5 w-3.5" />
          取消
        </button>
      </div>
    </div>

    <!-- 右：双主题自适应转写文稿舞台（云瓷柔和青翠画布 + 黑曜石暗幕，彻底告别亮色黑洞与结果跳闪） -->
    <div class="media-stage nexus-card">
      <div
        v-if="text === null"
        class="media-wait" role="status"
      >
        <PreviewMark kind="transcription" :busy="loading" />
        <p class="mt-3 text-base font-semibold text-nexus-text">
          {{ loading ? "正在转写音频" : "等待语音转写文稿" }}
        </p>
        <p class="mt-1.5 max-w-xs leading-relaxed text-nexus-muted">
          {{
            loading
              ? "转写完成后会自动显示全文。"
              : "上传录音并开始转写后，可在这里查看和复制全文。"
          }}
        </p>
        <div
          v-if="loading"
          class="mt-3 inline-flex items-center gap-2 rounded-full border border-teal-500/30 bg-teal-500/10 px-3 py-1 font-mono text-[11px] font-medium tabular-nums text-teal-700 dark:text-teal-300"
        >
          <span class="h-2 w-2 animate-ping rounded-full bg-teal-500" />
          已耗时 {{ elapsedSec }} 秒
        </div>
      </div>
      <div v-else class="flex h-full flex-col space-y-3" aria-live="polite">
        <div class="flex flex-wrap items-center justify-between gap-2 border-b border-nexus-border pb-2.5">
          <div class="flex items-center gap-2">
            <span class="font-semibold text-nexus-text">{{ simulated ? "演练转写（未调用真实模型）" : "语音转写文稿" }}</span>
            <span class="rounded bg-nexus-elevated px-1.5 py-0.5 font-mono text-[10px] uppercase text-nexus-muted">{{ resultFormat }}</span>
            <span class="font-mono text-[11px] tabular-nums text-nexus-muted">{{ text.length }} 字</span>
          </div>
          <div class="flex items-center gap-1.5">
            <CopyButton v-if="text" :text="text" :label="copyButtonLabel" toast-target="转写结果" size="xs" />
            <button
              v-if="canDownloadSubtitle"
              type="button"
              data-testid="download-subtitle-btn"
              class="inline-flex items-center gap-1 rounded-lg border border-nexus-border bg-nexus-elevated px-2 py-1 text-[11px] font-medium text-nexus-text hover:border-sky-500/50"
              @click="downloadTranscript"
            >
              <Download class="h-3 w-3" />
              {{ downloadButtonLabel }}
            </button>
          </div>
        </div>
        <div class="transcription-result whitespace-pre-wrap" :class="resultFormat !== 'json' ? 'font-mono text-xs' : ''">
          {{ text || "未识别到有效语音内容。" }}
        </div>
      </div>
    </div>
  </div>
</template>
