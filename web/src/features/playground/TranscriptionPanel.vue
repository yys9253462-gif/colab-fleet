<script setup lang="ts">
// 语音识别转写试验场面板（统一紧凑字号、支持拖拽上传、本地音频试听条、实时耗时取消与一键复制转写文本）
import { onBeforeUnmount, ref, watch } from "vue";
import { FileAudio2, KeyRound, Mic, RefreshCw, Rocket, Square, UploadCloud, X } from "lucide-vue-next";
import { resolveApiUrl } from "@/shared/api/client";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatBytes } from "@/shared/utils/format";
import { translateHttpError, translateNetworkError } from "@/shared/utils/friendlyErrors";
import CopyButton from "@/shared/components/CopyButton.vue";
import { classifyPlaygroundError, type PlaygroundErrorGuide } from "./errorGuidance";
import { archiveNodeId, type PlaygroundArchiveResult } from "./archiveResult";

const props = defineProps<{
  model: string;
  apiKey: string;
  issuingKey?: boolean;
  prefillLanguage?: { id: number; language: string } | null;
}>();
const emit = defineEmits<{
  (e: "archive", value: PlaygroundArchiveResult): void;
  (e: "request-quick-key"): void;
  (e: "open-key-editor"): void;
  (e: "go-deploy"): void;
}>();

const ui = useUiStore();
const file = ref<File | null>(null);
const previewUrl = ref("");
const dragging = ref(false);
const language = ref("");
const loading = ref(false);
const elapsedSec = ref(0);
const text = ref<string | null>(null);
const error = ref("");
const errorGuide = ref<PlaygroundErrorGuide | null>(null);
const simulated = ref(false);
const fileInputRef = ref<HTMLInputElement | null>(null);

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
  () => props.apiKey,
  (val) => {
    if (val.trim() && (errorGuide.value?.kind === "missing_key" || errorGuide.value?.kind === "auth_invalid")) {
      errorGuide.value = null;
      error.value = "";
    }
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

function applyFile(selection?: File | null): void {
  cancelTranscribe(false);
  error.value = "";
  errorGuide.value = null;
  text.value = null;
  revokePreview();
  file.value = null;
  if (!selection) return;
  if (!selection.size || selection.size > 32 * 1024 * 1024) {
    error.value = selection.size ? "文件超过 32 MiB，请选择更小的录音文件。" : "录音文件为空，请重新选择。";
    if (fileInputRef.value) fileInputRef.value.value = "";
    return;
  }
  file.value = selection;
  previewUrl.value = URL.createObjectURL(selection);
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
      hint: "模型广场已内置 Whisper-Large-v3-Turbo 与 SenseVoice 语音识别配方，点击右侧直达部署。",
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
  const form = new FormData();
  form.append("file", file.value);
  form.append("model", model);
  form.append("response_format", "json");
  const requestedLanguage = language.value.trim();
  if (requestedLanguage) form.append("language", requestedLanguage);
  const filename = file.value.name;

  loading.value = true;
  error.value = "";
  text.value = null;
  startTimer();
  const controller = new AbortController();
  abortCtrl = controller;
  let lastHttpStatus = 0;

  try {
    const res = await fetch(resolveApiUrl("/v1/audio/transcriptions"), {
      method: "POST",
      headers: { Authorization: "Bearer " + props.apiKey.trim() },
      body: form,
      signal: controller.signal
    });
    if (abortCtrl !== controller) return;
    lastHttpStatus = res.status;
    const raw = await res.text();
    if (abortCtrl !== controller) return;
    let parsed: { text?: unknown } | null = null;
    try {
      parsed = JSON.parse(raw) as { text?: unknown };
    } catch {
      /* 非 JSON 错误保留原文交由翻译 */
    }
    if (!res.ok) throw new Error(translateHttpError(res.status, parsed, raw));
    if (typeof parsed?.text !== "string") throw new Error("转写响应缺少文本字段。");
    text.value = parsed.text;
    simulated.value = res.headers.get("X-Nexus-Mode") === "simulation";
    ui.notify("success", simulated.value ? "已完成演练转写" : "语音转写完成", `耗时 ${elapsedSec.value} 秒`);
    emit("archive", {
      model,
      nodeId: archiveNodeId(res),
      prompt: filename,
      outputText: simulated.value ? "演练转写（未调用真实模型）" + parsed.text : parsed.text,
      params: {
        operation: "transcription",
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
</script>

<template>
  <div class="grid grid-cols-1 gap-4 lg:grid-cols-12">
    <!-- 左：音频文件拖拽投放与语言参数 -->
    <div class="nexus-card space-y-4 rounded-2xl p-4 text-xs lg:col-span-5">
      <div class="flex items-center justify-between gap-2">
        <span class="font-semibold text-nexus-text">上传录音文件（最大 32 MiB）</span>
        <span class="rounded-full bg-emerald-500/12 px-2 py-0.5 text-[10px] font-medium text-emerald-700 dark:text-emerald-300">
          自动语种检测
        </span>
      </div>

      <!-- 拖拽投放区 -->
      <div
        class="relative flex cursor-pointer flex-col items-center justify-center rounded-xl border-2 border-dashed p-5 text-center transition"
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
        <audio v-if="previewUrl" :src="previewUrl" controls class="w-full" />
      </div>

      <label class="block space-y-1">
        <span class="text-nexus-muted">录音语言代码（选填）</span>
        <input
          v-model="language"
          class="nexus-input bg-nexus-bg font-mono"
          placeholder="例如 zh 或 en，留空自动识别语种"
        />
      </label>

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

      <div class="flex items-center gap-2">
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
    <div class="nexus-card flex flex-col rounded-2xl p-4 text-xs lg:col-span-7">
      <div
        v-if="text === null"
        class="flex h-full min-h-[300px] flex-col items-center justify-center rounded-xl border border-slate-200/90 bg-gradient-to-b from-slate-50 via-white to-teal-50/45 px-6 text-center text-slate-600 shadow-inner dark:border-slate-800/80 dark:from-slate-950 dark:via-slate-900/95 dark:to-slate-950 dark:text-slate-400"
      >
        <div
          class="flex h-12 w-12 items-center justify-center rounded-2xl border border-teal-500/30 bg-teal-500/12 shadow-sm"
          :class="loading ? 'animate-pulse ring-4 ring-teal-500/20' : ''"
        >
          <Mic class="h-6 w-6 text-teal-600 dark:text-teal-400" />
        </div>
        <p class="mt-3 text-sm font-semibold text-slate-800 dark:text-slate-100">
          {{ loading ? "声学识别引擎正在转写音频" : "等待语音转写文稿" }}
        </p>
        <p class="mt-1 max-w-xs text-slate-500 dark:text-slate-400">
          {{
            loading
              ? "正在上传并解析音频波形与语义断句，识别完成后将完整呈现于此"
              : "上传录音并点击开始转写，识别结果将完整呈现于此并支持一键复制"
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
        <div class="flex items-center justify-between gap-2 border-b border-nexus-border pb-2.5">
          <div class="flex items-center gap-2">
            <span class="font-semibold text-nexus-text">{{ simulated ? "演练转写（未调用真实模型）" : "语音转写文稿" }}</span>
            <span class="font-mono text-[11px] tabular-nums text-nexus-muted">{{ text.length }} 字</span>
          </div>
          <CopyButton v-if="text" :text="text" label="复制文稿" toast-target="转写文稿" size="xs" />
        </div>
        <div class="flex-1 whitespace-pre-wrap rounded-xl border border-nexus-border bg-nexus-elevated p-3.5 leading-relaxed text-nexus-text">
          {{ text || "未识别到有效语音内容。" }}
        </div>
      </div>
    </div>
  </div>
</template>
