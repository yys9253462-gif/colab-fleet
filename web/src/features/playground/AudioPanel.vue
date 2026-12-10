<script setup lang="ts">
// 语音合成与 AI 音乐生成面板（Blob 上限 12 段淘汰回收、卸载防漏、分级排障补救、深色声学试听舞台与可读命名下载）
import { computed, onBeforeUnmount, ref, watch } from "vue";
import {
  Download,
  KeyRound,
  Music,
  RefreshCw,
  Rocket,
  RotateCcw,
  Sparkles,
  Square,
  Trash2,
  X
} from "lucide-vue-next";
import { resolveApiUrl } from "@/shared/api/client";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatBytes } from "@/shared/utils/format";
import { translateHttpError, translateNetworkError } from "@/shared/utils/friendlyErrors";
import { audioCapabilities, musicSample, musicStyle, speakerOptions, speechSample, validSpeaker } from "./audioCapabilities";
import TranscriptionPanel from "./TranscriptionPanel.vue";
import VoiceLibraryModal from "./VoiceLibraryModal.vue";
import { apiFetch } from "@/shared/api/client";
import { buildReadableDownloadName } from "./downloadName";
import { classifyPlaygroundError, type PlaygroundErrorGuide } from "./errorGuidance";

interface AudioOutputItem {
  id: string;
  url: string;
  text: string;
  ext: string;
  meta: string;
}

const MAX_AUDIOS = 12;

const props = defineProps<{
  model: string;
  apiKey: string;
  issuingKey?: boolean;
  protocol: string;
  recipeId?: string;
  prefillPrompt?: { id: number; text: string; params?: Record<string, unknown> } | null;
}>();

const emit = defineEmits<{
  (e: "archive", payload: { prompt: string; outputText: string; params: Record<string, unknown> }): void;
  (e: "request-quick-key"): void;
  (e: "open-key-editor"): void;
  (e: "go-deploy"): void;
}>();

const ui = useUiStore();
const capabilities = computed(() => audioCapabilities(props.model, props.protocol, props.recipeId));
const operation = ref<"speech" | "transcription">("speech");
const inputText = ref("");
const voiceDesc = ref("");
// 「我的音色」：选中后请求里的 voice 填音色名，由网关下发参考录音给支持克隆的模型
const cloneVoice = ref("");
const myVoices = ref<{ id: string; name: string; kind: string; train_model: string }[]>([]);
const usableVoices = computed(() =>
  myVoices.value.filter((v) => (v.kind === "lora" ? v.train_model === capabilities.value.trainFamily : capabilities.value.clone))
);
const voicesEnabled = computed(() => capabilities.value.clone || Boolean(capabilities.value.trainFamily));
const voiceLibraryOpen = ref(false);
async function loadMyVoices(): Promise<void> {
  try {
    const res = await apiFetch<{ items: { id: string; name: string; kind: string; train_model: string }[] | null }>("/api/gateway/voices");
    myVoices.value = res.items ?? [];
    if (cloneVoice.value && !usableVoices.value.some((v) => v.name === cloneVoice.value)) cloneVoice.value = "";
  } catch {
    myVoices.value = [];
  }
}
watch(
  voicesEnabled,
  (c) => {
    if (c) void loadMyVoices();
    else cloneVoice.value = "";
  },
  { immediate: true }
);
// 默认中性留空，不覆盖在线模型热调设置的默认语速和音频格式
const speedInput = ref("");
const responseFormat = ref<"" | "wav" | "mp3">("");
const loading = ref(false);
const elapsedSec = ref(0);
const errorText = ref("");
const errorGuide = ref<PlaygroundErrorGuide | null>(null);
const audios = ref<AudioOutputItem[]>([]);

let ticker: number | null = null;
let abortCtrl: AbortController | null = null;
let isUnmounted = false;

const hasOverride = computed(() => Boolean(speedInput.value.trim() || responseFormat.value));

watch(
  () => [props.model, props.protocol],
  () => {
    operation.value = capabilities.value.speech ? "speech" : "transcription";
    voiceDesc.value = "";
    inputText.value = "";
    speedInput.value = "";
    responseFormat.value = "";
    errorText.value = "";
    errorGuide.value = null;
  },
  { immediate: true }
);

watch(
  () => props.prefillPrompt?.id,
  () => {
    const p = props.prefillPrompt;
    if (!p || operation.value !== "speech") return;
    if (p.text) {
      inputText.value = p.text;
    }
    if (p.params) {
      if (typeof p.params.voice === "string") voiceDesc.value = p.params.voice;
      const spd = Number(p.params.speed);
      speedInput.value = Number.isFinite(spd) && spd >= 0.25 && spd <= 4 ? String(spd) : "";
      const fmt = typeof p.params.response_format === "string" ? p.params.response_format.toLowerCase() : "";
      responseFormat.value = fmt === "wav" || fmt === "mp3" ? fmt : "";
    }
  },
  { immediate: true }
);

watch(
  () => props.apiKey,
  (val) => {
    if (val.trim() && (errorGuide.value?.kind === "missing_key" || errorGuide.value?.kind === "auth_invalid")) {
      errorGuide.value = null;
      errorText.value = "";
    }
  }
);

function removeAudio(id: string): void {
  const target = audios.value.find((a) => a.id === id);
  if (target?.url) URL.revokeObjectURL(target.url);
  audios.value = audios.value.filter((a) => a.id !== id);
}

function clearAudios(): void {
  for (const a of audios.value) {
    if (a.url) URL.revokeObjectURL(a.url);
  }
  audios.value = [];
  ui.notify("info", "已清空试听列表并释放浏览器内存");
}

function pushAudioWithCap(item: AudioOutputItem): void {
  if (isUnmounted) {
    if (item.url) URL.revokeObjectURL(item.url);
    return;
  }
  const combined = [item, ...audios.value];
  const kept = combined.slice(0, MAX_AUDIOS);
  const evicted = combined.slice(MAX_AUDIOS);
  for (const old of evicted) {
    if (old.url) URL.revokeObjectURL(old.url);
  }
  audios.value = kept;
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

function cancelGenerate(): void {
  if (abortCtrl) {
    abortCtrl.abort();
    abortCtrl = null;
  }
  stopTimer();
  loading.value = false;
}

function resetNeutral(): void {
  speedInput.value = "";
  responseFormat.value = "";
}

function reuseText(text: string): void {
  inputText.value = text;
  ui.notify("info", "已回填音频文本，可微调参数后再合成");
}

function fillSample(): void {
  inputText.value = capabilities.value.music ? musicSample : speechSample;
  voiceDesc.value = capabilities.value.music ? musicStyle : "";
}

function handleErrorAction(): void {
  const act = errorGuide.value?.action;
  if (act === "issue_key") emit("request-quick-key");
  else if (act === "change_key") emit("open-key-editor");
  else if (act === "deploy_model") emit("go-deploy");
  else if (act === "retry") void generateAudio();
}

async function verifyAudio(blob: Blob): Promise<void> {
  if (blob.size === 0) throw new Error("模型返回了空音频。请重新生成。");
  try {
    const context = new OfflineAudioContext(1, 1, 24000);
    const decoded = await context.decodeAudioData(await blob.arrayBuffer());
    if (decoded.length > 0 && decoded.numberOfChannels > 0) return;
  } catch {
    // 浏览器无法解码或音频截断时给出统一中文提示
  }
  throw new Error("返回的音频没有可播放的采样，或当前浏览器无法解码该格式。请检查模型输出后重试。");
}

async function generateAudio(): Promise<void> {
  const input = inputText.value.trim();
  if (!input || loading.value) return;
  errorGuide.value = null;
  if (!props.model.trim()) {
    errorText.value = "请先在上方选择或输入在线语音或音乐模型标识";
    errorGuide.value = {
      kind: "no_model",
      hint: "当前未选定在线语音或音乐模型，可从顶部切换或前往模型广场部署音频模型。",
      action: "deploy_model",
      actionLabel: "去广场部署模型"
    };
    return;
  }
  if (!props.apiKey.trim()) {
    errorText.value = "当前尚未配置统一网关接口密钥，点击右侧即可一键签发会话密钥。";
    errorGuide.value = {
      kind: "missing_key",
      hint: "签发后自动保存在当前标签页会话内，切页或刷新无需重复签发。",
      action: "issue_key",
      actionLabel: "一键签发临时密钥"
    };
    return;
  }
  if (!cloneVoice.value && !validSpeaker(capabilities.value.voice, voiceDesc.value)) {
    errorText.value = "请填写该模型的说话人音色标识，或留空使用默认音色。";
    return;
  }

  const parsedSpeed = speedInput.value.trim() === "" ? undefined : Number(speedInput.value);
  if (parsedSpeed !== undefined && (!Number.isFinite(parsedSpeed) || parsedSpeed < 0.25 || parsedSpeed > 4.0)) {
    errorText.value = "语速倍率须在 0.25 ~ 4.0 之间，留空将跟随在线热调默认。";
    return;
  }

  loading.value = true;
  errorText.value = "";
  startTimer();
  abortCtrl = new AbortController();
  const started = performance.now();
  let lastHttpStatus = 0;

  try {
    const body: Record<string, unknown> = {
      model: props.model.trim(),
      input
    };
    if (responseFormat.value) body.response_format = responseFormat.value;
    if (capabilities.value.speed && parsedSpeed !== undefined) body.speed = parsedSpeed;
    if (voicesEnabled.value && cloneVoice.value) {
      body.voice = cloneVoice.value;
    } else if (capabilities.value.voice !== "none" && voiceDesc.value.trim()) {
      body.voice = voiceDesc.value.trim().slice(0, 512);
    }

    const res = await fetch(resolveApiUrl("/v1/audio/speech"), {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        Authorization: `Bearer ${props.apiKey.trim()}`
      },
      body: JSON.stringify(body),
      signal: abortCtrl.signal
    });

    lastHttpStatus = res.status;
    if (!res.ok) {
      const raw = await res.text();
      if (isUnmounted) return;
      let parsedErr: Record<string, unknown> | null = null;
      try {
        parsedErr = JSON.parse(raw) as Record<string, unknown>;
      } catch {
        parsedErr = null;
      }
      throw new Error(translateHttpError(res.status, parsedErr, raw));
    }

    const blob = await res.blob();
    if (isUnmounted) return;
    await verifyAudio(blob);
    if (isUnmounted) return;
    const ct = (res.headers.get("content-type") || blob.type).toLowerCase();
    const isMP3 = ct.includes("mpeg") || ct.includes("mp3") || (!ct.includes("wav") && body.response_format === "mp3");
    const ext = isMP3 ? "mp3" : "wav";
    const url = URL.createObjectURL(blob);
    const elapsed = ((performance.now() - started) / 1000).toFixed(2);
    const simulated = res.headers.get("X-Nexus-Mode") === "simulation";
    const resultLabel = simulated ? "示例音频（未调用真实模型）" : "音频合成完成";
    const meta = `${simulated ? resultLabel + " · " : ""}${ext.toUpperCase()} · ${formatBytes(blob.size)} · 耗时 ${elapsed} 秒`;

    pushAudioWithCap({ id: `aud-${Date.now()}`, url, text: input, ext, meta });
    ui.notify("success", simulated ? "已取得示例音频" : resultLabel, meta);
    emit("archive", {
      prompt: input.slice(0, 500),
      outputText: simulated ? meta : `${resultLabel}（${meta}）`,
      params: {
        ...(body.voice ? { voice: body.voice } : {}),
        ...(parsedSpeed !== undefined ? { speed: parsedSpeed } : {}),
        response_format: ext,
        ...(simulated ? { mode: "simulation" } : {})
      }
    });
  } catch (err) {
    if (isUnmounted) return;
    if (err instanceof DOMException && err.name === "AbortError") {
      ui.notify("info", "已取消本次音频合成");
    } else {
      const msg = translateNetworkError(err);
      errorText.value = msg;
      errorGuide.value = classifyPlaygroundError(lastHttpStatus, msg);
    }
  } finally {
    stopTimer();
    abortCtrl = null;
    loading.value = false;
  }
}

onBeforeUnmount(() => {
  isUnmounted = true;
  cancelGenerate();
  for (const a of audios.value) {
    if (a.url) URL.revokeObjectURL(a.url);
  }
  audios.value = [];
});
</script>

<template>
  <div>
    <div v-if="capabilities.speech && capabilities.transcription" class="mb-3 flex gap-2 text-xs">
    <button
      type="button"
      class="rounded-xl border px-3 py-1.5 font-medium transition"
      :class="operation === 'speech' ? 'border-sky-500 bg-sky-500/15 text-sky-600 dark:text-sky-300' : 'border-nexus-border bg-nexus-surface text-nexus-muted'"
      @click="operation = 'speech'"
    >
      合成音频
    </button>
    <button
      type="button"
      class="rounded-xl border px-3 py-1.5 font-medium transition"
      :class="operation === 'transcription' ? 'border-sky-500 bg-sky-500/15 text-sky-600 dark:text-sky-300' : 'border-nexus-border bg-nexus-surface text-nexus-muted'"
      @click="operation = 'transcription'"
    >
      转写音频
    </button>
  </div>
  <TranscriptionPanel
    v-if="operation === 'transcription'"
    :key="model"
    :model="model"
    :api-key="apiKey"
    :issuing-key="issuingKey"
    @request-quick-key="emit('request-quick-key')"
    @open-key-editor="emit('open-key-editor')"
    @go-deploy="emit('go-deploy')"
    @archive="(p) => emit('archive', p)"
  />
  <div v-else class="grid grid-cols-1 gap-4 lg:grid-cols-12">
    <div class="nexus-card space-y-4 rounded-2xl p-4 text-xs lg:col-span-5">
      <div class="flex items-center justify-between gap-2">
        <span class="font-semibold text-nexus-text">{{ capabilities.music ? "歌词与曲风参数" : "语音合成参数" }}</span>
        <button
          v-if="hasOverride"
          type="button"
          class="inline-flex items-center gap-1 rounded-md border border-nexus-border bg-nexus-elevated px-2 py-0.5 text-[10px] text-nexus-muted hover:text-nexus-text"
          @click="resetNeutral"
        >
          <RotateCcw class="h-2.5 w-2.5" />
          恢复默认中性
        </button>
        <span v-else class="rounded-full bg-emerald-500/12 px-2 py-0.5 text-[10px] font-medium text-emerald-700 dark:text-emerald-300">
          跟随在线热调默认
        </span>
      </div>

      <div class="space-y-1.5">
        <div class="flex items-center justify-between">
          <span class="font-medium text-nexus-text">{{ capabilities.music ? "歌曲歌词" : "朗读台词" }}</span>
          <button
            type="button"
            class="rounded-md border border-nexus-border bg-nexus-elevated px-2 py-0.5 text-[10px] text-nexus-muted hover:text-sky-500"
            @click="fillSample"
          >
            {{ capabilities.music ? "民谣歌曲示例" : "中文配音示例" }}
          </button>
        </div>
        <textarea
          v-model="inputText"
          rows="4"
          :placeholder="capabilities.music ? '输入歌词，使用 [verse] 和 [chorus] 标记段落（Ctrl+Enter 快捷生成）' : '输入需要朗读的台词（Ctrl+Enter 快捷合成）'"
          class="nexus-input resize-none bg-nexus-bg"
          @keydown.ctrl.enter.prevent="void generateAudio()"
          @keydown.meta.enter.prevent="void generateAudio()"
        />
      </div>

      <div v-if="voicesEnabled" class="space-y-1">
        <div class="flex items-center justify-between text-nexus-muted">
          <span>我的音色（用自己的声音）</span>
          <button type="button" class="text-blue-600 hover:underline dark:text-blue-400" @click="voiceLibraryOpen = true">管理音色</button>
        </div>
        <select v-model="cloneVoice" class="nexus-select">
          <option value="">不使用（模型默认音色）</option>
          <option v-for="v in usableVoices" :key="v.id" :value="v.name">{{ v.name }}{{ v.kind === "lora" ? "（训练音色）" : "" }}</option>
        </select>
        <p v-if="usableVoices.length === 0" class="text-[11px] text-nexus-muted">
          {{ capabilities.clone ? "还没有音色，点「管理音色」上传一段 10～30 秒的录音即可克隆，或到「模型训练」训练专属音色。" : "这个模型不支持录音克隆，可以到「模型训练」用几分钟录音训练专属音色。" }}
        </p>
      </div>
      <VoiceLibraryModal v-model:open="voiceLibraryOpen" @changed="loadMyVoices" />

      <label v-if="capabilities.voice !== 'none' && !cloneVoice" class="block space-y-1">
        <div class="flex justify-between text-nexus-muted">
          <span>{{
            capabilities.music
              ? "曲风、乐器与人声"
              : ["kokoro", "qwen"].includes(capabilities.voice)
              ? "说话人音色"
              : "音色指令"
          }}</span>
          <span v-if="!['kokoro', 'qwen'].includes(capabilities.voice)" class="font-mono">{{ voiceDesc.length }} / 512</span>
        </div>
        <template v-if="capabilities.voice === 'kokoro'">
          <input
            v-model="voiceDesc"
            list="playground-kokoro-speakers"
            maxlength="512"
            class="nexus-input"
            placeholder="留空自动选择中英文音色，或填音色标识"
          />
          <datalist id="playground-kokoro-speakers">
            <option v-for="voice in speakerOptions.kokoro" :key="voice" :value="voice" />
          </datalist>
        </template>
        <select v-else-if="capabilities.voice === 'qwen'" v-model="voiceDesc" class="nexus-select">
          <option value="">模型默认音色</option>
          <option v-for="voice in speakerOptions.qwen" :key="voice" :value="voice">{{ voice }}</option>
        </select>
        <textarea
          v-else
          v-model="voiceDesc"
          rows="2"
          maxlength="512"
          :placeholder="capabilities.music ? '例如：木吉他、温暖女声、96 BPM' : '选填：描述音色、语气或填入上游支持的音色标识'"
          class="nexus-input resize-none bg-nexus-bg"
        />
      </label>

      <div class="grid grid-cols-2 gap-3">
        <label v-if="capabilities.speed" class="space-y-1">
          <span class="text-nexus-muted">语速倍率（0.25~4.0）</span>
          <input
            v-model="speedInput"
            type="number"
            step="0.05"
            min="0.25"
            max="4"
            placeholder="留空跟热调"
            class="nexus-input py-1.5 font-mono"
          />
        </label>
        <label class="space-y-1">
          <span class="text-nexus-muted">音频格式</span>
          <span v-if="capabilities.builtin" class="block py-1.5 font-mono text-nexus-text">默认 WAV 无损</span>
          <select v-else v-model="responseFormat" class="nexus-select py-1.5">
            <option value="">跟随热调默认</option>
            <option value="wav">WAV（无损波形推荐）</option>
            <option value="mp3">MP3</option>
          </select>
        </label>
      </div>

      <div v-if="loading" class="rounded-xl border border-sky-500/30 bg-sky-500/10 p-3 text-sky-700 dark:text-sky-300">
        推理显卡正在合成高清音频，已耗时 <strong class="font-mono">{{ elapsedSec }}</strong> 秒...
      </div>

      <div
        v-if="errorText"
        class="space-y-2 rounded-xl border border-rose-500/35 bg-rose-500/10 p-3 text-rose-700 dark:text-rose-300"
      >
        <div class="flex flex-wrap items-center justify-between gap-2">
          <span class="font-medium">{{ errorText }}</span>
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
          :disabled="loading || !inputText.trim()"
          class="nexus-btn-primary flex-1 py-2.5"
          @click="void generateAudio()"
        >
          <Sparkles class="h-4 w-4" />
          {{ loading ? `合成中（已耗时 ${elapsedSec} 秒）...` : "立即合成并试听音频" }}
        </button>
        <button
          v-if="loading"
          type="button"
          class="inline-flex shrink-0 items-center gap-1 rounded-xl border border-rose-500/40 bg-rose-500/15 px-3 py-2.5 text-xs font-semibold text-rose-600 transition hover:bg-rose-500/25 dark:text-rose-300"
          @click="cancelGenerate"
        >
          <Square class="h-3.5 w-3.5" />
          取消
        </button>
      </div>
    </div>

    <!-- 右侧双主题自适应声学试听舞台（云瓷柔和画布 + 黑曜石声学暗幕 + 加载脉冲码表，上限 12 段自动回收内存） -->
    <div class="nexus-card space-y-3 rounded-2xl p-4 text-xs lg:col-span-7">
      <div v-if="audios.length > 0" class="flex items-center justify-between gap-2 text-[11px] text-nexus-muted">
        <span class="font-mono tabular-nums">本会话声学试听（{{ audios.length }} / {{ MAX_AUDIOS }} 段，超限自动回收内存）</span>
        <button
          type="button"
          class="inline-flex min-h-[34px] items-center gap-1 rounded-lg border border-nexus-border bg-nexus-elevated px-2.5 py-1 text-nexus-muted hover:border-rose-500/40 hover:text-rose-500 sm:min-h-0 sm:px-2 sm:py-0.5"
          @click="clearAudios"
        >
          <Trash2 class="h-3 w-3" />
          清空释放
        </button>
      </div>

      <div
        v-if="audios.length === 0"
        class="flex h-full min-h-[360px] flex-col items-center justify-center rounded-xl border border-slate-200/90 bg-gradient-to-b from-slate-50 via-white to-emerald-50/45 px-6 text-center text-slate-600 shadow-inner dark:border-slate-800/80 dark:from-slate-950 dark:via-slate-900/95 dark:to-slate-950 dark:text-slate-400"
      >
        <div
          class="flex h-12 w-12 items-center justify-center rounded-2xl border border-emerald-500/30 bg-emerald-500/12 shadow-sm"
          :class="loading ? 'animate-pulse ring-4 ring-emerald-500/20' : ''"
        >
          <Music class="h-6 w-6 text-emerald-600 dark:text-emerald-400" />
        </div>
        <p class="mt-3 text-sm font-semibold text-slate-800 dark:text-slate-100">
          {{
            loading
              ? capabilities.music
                ? "正在编曲并渲染人声歌曲"
                : "正在合成高清语音波形"
              : capabilities.music
              ? "等待歌曲生成"
              : "等待语音合成"
          }}
        </p>
        <p class="mt-1 max-w-xs text-slate-500 dark:text-slate-400">
          {{
            loading
              ? "音频推理引擎正在生成无损声学波形，完成后即可在线试听与下载"
              : "生成后可在此声学舞台直接在线试听波形与一键下载无损 WAV 音频"
          }}
        </p>
        <div
          v-if="loading"
          class="mt-3 inline-flex items-center gap-2 rounded-full border border-emerald-500/30 bg-emerald-500/10 px-3 py-1 font-mono text-[11px] font-medium tabular-nums text-emerald-700 dark:text-emerald-300"
        >
          <span class="h-2 w-2 animate-ping rounded-full bg-emerald-500" />
          已耗时 {{ elapsedSec }} 秒
        </div>
      </div>
      <div v-else class="space-y-3">
        <div
          v-for="a in audios"
          :key="a.id"
          class="space-y-2.5 rounded-xl border border-nexus-border bg-nexus-elevated/65 p-3.5 text-nexus-text shadow-sm dark:border-slate-800/80 dark:bg-slate-950/95 dark:text-slate-200 dark:shadow-lg"
        >
          <div class="flex items-center justify-between gap-2 text-[11px] text-nexus-muted dark:text-slate-400">
            <span class="truncate font-mono tabular-nums">{{ a.meta }}</span>
            <button
              type="button"
              title="移除该音频并释放内存"
              class="inline-flex min-h-[36px] min-w-[36px] items-center justify-center rounded-md p-2 text-nexus-muted hover:bg-nexus-surface hover:text-rose-500 dark:text-slate-400 dark:hover:bg-slate-800 dark:hover:text-rose-400 sm:min-h-0 sm:min-w-0 sm:p-1"
              @click="removeAudio(a.id)"
            >
              <X class="h-3.5 w-3.5" />
            </button>
          </div>
          <audio :src="a.url" controls class="w-full" />
          <p class="line-clamp-2 text-[11px] text-nexus-muted dark:text-slate-400">{{ a.text }}</p>
          <div class="flex flex-wrap items-center justify-end gap-1.5 text-[11px] text-nexus-muted dark:text-slate-400">
            <button
              type="button"
              class="inline-flex min-h-[34px] items-center gap-1 rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 text-[11px] text-nexus-text hover:border-sky-500/50 dark:border-slate-700 dark:bg-slate-900 dark:text-slate-300 dark:hover:text-white sm:min-h-0 sm:px-2"
              @click="reuseText(a.text)"
            >
              <RotateCcw class="h-3 w-3" />
              复用
            </button>
            <a
              :href="a.url"
              :download="buildReadableDownloadName(capabilities.music ? '星穹音乐' : '星穹语音', model, a.text, a.ext)"
              class="inline-flex items-center gap-1 rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 font-medium text-nexus-text hover:border-sky-500/50 dark:border-slate-700 dark:bg-slate-800/90 dark:text-slate-200 dark:hover:text-white"
            >
              <Download class="h-3 w-3" />
              下载 {{ a.ext.toUpperCase() }}
            </a>
          </div>
        </div>
      </div>
    </div>
  </div>
  </div>
</template>
