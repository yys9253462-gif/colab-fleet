<script setup lang="ts">
import { modelFetch } from "./modelFetch";
import ModelMark from "../recipes/ModelMark.vue";
import PreviewMark from "./PreviewMark.vue";
import "./playgroundMedia.css";
// 语音合成与 AI 音乐生成面板（Blob 上限 12 段淘汰回收、卸载防漏、分级排障补救、深色声学试听舞台与可读命名下载）
import { computed, onDeactivated, onBeforeUnmount, ref, watch } from "vue";
import {
  Download,
  KeyRound,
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
import { audioCapabilities, musicSample, speechSample, validSpeaker } from "./audioCapabilities";
import TranscriptionPanel from "./TranscriptionPanel.vue";
import VoiceLibraryModal from "./VoiceLibraryModal.vue";
import OmniVoiceAttributes from "./OmniVoiceAttributes.vue";
import { useSpeechVoice } from "./useSpeechVoice";
import { archiveNodeId, type PlaygroundArchiveResult } from "./archiveResult";
import { buildReadableDownloadName } from "./downloadName";
import { classifyPlaygroundError, sanitizeMediaMime, type PlaygroundErrorGuide } from "./errorGuidance";

interface AudioOutputItem {
  id: string;
  url: string;
  text: string;
  ext: string;
  meta: string;
  model: string;
  isMusic: boolean;
  ttfbMs?: number;
}

const MAX_AUDIOS = 12;
const MAX_SEED_INT32 = 2147483647;

const props = defineProps<{
  model: string;
  apiKey: string;
  deploymentId?: string;
  issuingKey?: boolean;
  protocol: string;
  recipeId?: string | null;
  deploymentPending?: boolean;
  prefillPrompt?: { id: number; text: string; params?: Record<string, unknown> } | null;
  prefillLanguage?: { id: number; language: string } | null;
}>();

const emit = defineEmits<{
  (e: "archive", payload: PlaygroundArchiveResult): void;
  (e: "request-quick-key"): void;
  (e: "open-key-editor"): void;
  (e: "go-deploy"): void;
}>();

const ui = useUiStore();
const capabilities = computed(() => audioCapabilities(props.model, props.protocol, props.recipeId));
const operation = ref<"speech" | "transcription">("speech");
const inputText = ref("");
const voiceLibraryOpen = ref(false);
const { selection, editorText, speakerGroups, designs, customAllowed, customLabel, compatible,
  libraryEnabled, libraryState, savedVoice, select, loadVoices, updateVoices, resolve, restore } = useSpeechVoice(capabilities);
// 默认中性留空，不覆盖在线模型热调设置的默认语速、步数、随机种子与音频格式
const speedInput = ref<number | "">("");
const stepsInput = ref<number | "">("");
const seedInput = ref<string | number>("");
const durationInput = ref<number | "">("");
const responseFormat = ref<"" | "wav" | "mp3">("");
const instructionsInput = ref("");
// 语音合成默认开启实时流式边收边播（音乐生成固定整曲无损渲染，不受该开关影响）
const streamEnabled = ref(true);
const liveTtfbMs = ref<number | null>(null);
const streamingReceiving = ref(false);
const DIALECT_PRESETS = [
  { label: "四川话", text: "请用四川话自然流畅地朗读" },
  { label: "粤语", text: "请用粤语自然亲切地朗读" },
  { label: "东北话", text: "请用东北话风趣幽默地朗读" },
  { label: "温柔舒缓", text: "请用温柔舒缓的语气轻声朗读" },
  { label: "情绪饱满", text: "请用开心欢快、富有感染力的语气朗读" }
] as const;
const loading = ref(false);
const elapsedSec = ref(0);
const errorText = ref("");
const errorGuide = ref<PlaygroundErrorGuide | null>(null);
const audios = ref<AudioOutputItem[]>([]);

let ticker: number | null = null;
let abortCtrl: AbortController | null = null;
let liveAudioCtx: AudioContext | null = null;
let activeLiveStreamer: { feed: (chunk: Uint8Array) => void; finish: () => void; stop: () => void } | null = null;
let activeStreamReader: ReadableStreamDefaultReader<Uint8Array> | null = null;
let isUnmounted = false;
let applyingPrefill = false;
let pendingHydrationPrefill: { id: number; text: string; params?: Record<string, unknown> } | null = null;

const hasOverride = computed(() =>
  Boolean(
    selection.value ||
    (capabilities.value.instructions === "dialect" && instructionsInput.value.trim()) ||
    (capabilities.value.speed && speedInput.value !== "") ||
    (capabilities.value.steps && stepsInput.value !== "") ||
    (capabilities.value.duration && durationInput.value !== "") ||
    (capabilities.value.seed && String(seedInput.value ?? "").trim() !== "") ||
    (!capabilities.value.builtin && responseFormat.value)
  )
);

function formatTtfbLabel(ms: number): string {
  const safe = Math.max(1, Math.round(ms));
  return safe >= 1000 ? `${(safe / 1000).toFixed(2)} 秒` : `${safe} 毫秒`;
}

function stopLiveStreamAudio(): void {
  const streamer = activeLiveStreamer;
  activeLiveStreamer = null;
  if (streamer) {
    try {
      streamer.stop();
    } catch {
      /* 忽略流式调度器停止异常 */
    }
  }
  if (liveAudioCtx) {
    const ctx = liveAudioCtx;
    liveAudioCtx = null;
    try {
      void ctx.close();
    } catch {
      /* 忽略已关闭上下文异常 */
    }
  }
}

function cancelActiveStreamReader(): void {
  const reader = activeStreamReader;
  activeStreamReader = null;
  if (!reader) return;
  try {
    void reader.cancel().catch(() => {
      /* 忽略取消流读取异常 */
    });
  } catch {
    /* 忽略取消流读取异常 */
  }
}

/** 修正流式 WAV 占位头（0xFFFFFFFF 或 0）的 RIFF/data 字节长度：独立判定两者，严禁覆写已合法的有限 data 长度 */
function fixStreamingWavHeader(raw: Uint8Array): Uint8Array {
  if (raw.byteLength < 44) return raw;
  const view = new DataView(raw.buffer, raw.byteOffset, raw.byteLength);
  if (
    view.getUint32(0, false) !== 0x52494646 ||
    view.getUint32(8, false) !== 0x57415645
  ) {
    return raw;
  }
  const riffSize = view.getUint32(4, true);
  let offset = 12;
  let fmtFound = false;
  let audioFormat = 0;
  let channels = 0;
  let blockAlign = 0;
  let bitsPerSample = 0;
  let dataSizeOffset = -1;
  let dataPayloadOffset = -1;
  let dataChunkSize = 0;

  while (offset + 8 <= raw.byteLength) {
    const chunkId = view.getUint32(offset, false);
    const chunkSize = view.getUint32(offset + 4, true);
    if (chunkId === 0x666d7420) {
      if (chunkSize < 16 || chunkSize === 0xffffffff || offset + 8 + chunkSize > raw.byteLength) {
        return raw;
      }
      fmtFound = true;
      audioFormat = view.getUint16(offset + 8, true);
      channels = view.getUint16(offset + 10, true);
      blockAlign = view.getUint16(offset + 20, true);
      bitsPerSample = view.getUint16(offset + 22, true);
      offset += 8 + chunkSize + (chunkSize % 2);
      continue;
    }
    if (chunkId === 0x64617461) {
      dataSizeOffset = offset + 4;
      dataPayloadOffset = offset + 8;
      dataChunkSize = chunkSize;
      break;
    }
    if (chunkSize === 0xffffffff || offset + 8 + chunkSize > raw.byteLength) {
      return raw;
    }
    offset += 8 + chunkSize + (chunkSize % 2);
  }

  if (!fmtFound || dataSizeOffset < 0 || dataPayloadOffset < 0) return raw;

  const needFixRiff = riffSize === 0xffffffff || riffSize === 0;
  const needFixData = dataChunkSize === 0xffffffff || dataChunkSize === 0;
  if (!needFixRiff && !needFixData) return raw;

  const frameAlign =
    blockAlign > 0
      ? blockAlign
      : channels > 0 && bitsPerSample > 0 && bitsPerSample % 8 === 0
      ? channels * (bitsPerSample / 8)
      : 0;
  const remainingAfterDataHeader = raw.byteLength - dataPayloadOffset;

  if (!needFixData) {
    // 已有有限 data 长度：严格校验长度边界、PCM 帧对齐与后续合法元数据子块，确认合法后仅修复 RIFF 长度，绝不破坏 data 长度
    if (dataChunkSize > remainingAfterDataHeader) return raw;
    if (audioFormat === 1 && frameAlign > 0 && dataChunkSize % frameAlign !== 0) return raw;
    let trail = dataPayloadOffset + dataChunkSize;
    if (dataChunkSize % 2 === 1 && trail < raw.byteLength) {
      trail += 1;
    }
    while (trail < raw.byteLength) {
      if (trail + 8 > raw.byteLength) return raw;
      const trailSize = view.getUint32(trail + 4, true);
      if (trailSize === 0xffffffff || trail + 8 + trailSize > raw.byteLength) return raw;
      trail += 8 + trailSize;
      if (trailSize % 2 === 1 && trail < raw.byteLength) {
        trail += 1;
      }
    }
  } else {
    // data 为流式占位值：校验剩余音频体字节非空且符合采样帧边界，避免把损坏或残帧静默拼入
    if (remainingAfterDataHeader <= 0) return raw;
    if (audioFormat === 1 && frameAlign > 0 && remainingAfterDataHeader % frameAlign !== 0) return raw;
  }

  const fixed = new Uint8Array(raw);
  const outView = new DataView(fixed.buffer, fixed.byteOffset, fixed.byteLength);
  if (needFixRiff) {
    outView.setUint32(4, Math.max(0, fixed.byteLength - 8), true);
  }
  if (needFixData) {
    outView.setUint32(dataSizeOffset, Math.max(0, fixed.byteLength - dataPayloadOffset), true);
  }
  return fixed;
}

/** 轻量级 PCM16 增量 WAV 流式边收边播调度器（严格等待 fmt 与 data 块头收齐后启播，跳过扩展元数据块并按有限 data 边界止播） */
function createLiveWavStreamer() {
  type WavParsePhase = "riff" | "chunks" | "data" | "done" | "invalid";
  let phase: WavParsePhase = "riff";
  let fmtParsed = false;
  let audioFormat = 0;
  let channels = 1;
  let sampleRate = 24000;
  let bitsPerSample = 16;
  let skipBytesRemaining = 0;
  let dataBytesRemaining: number | null = null;
  let pending = new Uint8Array(0);
  let leftover = new Uint8Array(0);
  let nextPlayTime = 0;
  let stopped = false;
  let streamFinished = false;
  let ownedCtx: AudioContext | null = null;
  const activeSources = new Set<AudioBufferSourceNode>();

  function closeOwnedContext(): void {
    if (!ownedCtx) return;
    const ctxToClose = ownedCtx;
    ownedCtx = null;
    if (liveAudioCtx === ctxToClose) {
      liveAudioCtx = null;
    }
    try {
      void ctxToClose.close();
    } catch {
      /* 忽略已关闭上下文异常 */
    }
  }

  function ensureContext(): AudioContext | null {
    if (stopped) return null;
    if (ownedCtx) return ownedCtx;
    if (liveAudioCtx) {
      ownedCtx = liveAudioCtx;
      return ownedCtx;
    }
    const AudioCtxCtor =
      typeof AudioContext !== "undefined"
        ? AudioContext
        : typeof window !== "undefined"
        ? (window as unknown as { webkitAudioContext?: typeof AudioContext }).webkitAudioContext
        : undefined;
    if (!AudioCtxCtor) return null;
    try {
      const ctx = new AudioCtxCtor({ sampleRate });
      liveAudioCtx = ctx;
      ownedCtx = ctx;
      nextPlayTime = ctx.currentTime + 0.04;
      return ctx;
    } catch {
      return null;
    }
  }

  function schedulePcm16(pcmBytes: Uint8Array): void {
    if (stopped || !pcmBytes.byteLength) return;
    if (audioFormat !== 1 || bitsPerSample !== 16 || channels < 1 || sampleRate <= 0) return;
    const frameBytes = channels * 2;
    const combined = new Uint8Array(leftover.byteLength + pcmBytes.byteLength);
    combined.set(leftover, 0);
    combined.set(pcmBytes, leftover.byteLength);
    const usableBytes = Math.floor(combined.byteLength / frameBytes) * frameBytes;
    leftover = combined.slice(usableBytes);
    if (usableBytes <= 0) return;

    const ctx = ensureContext();
    if (!ctx || stopped) return;
    const frameCount = usableBytes / frameBytes;
    try {
      const audioBuf = ctx.createBuffer(channels, frameCount, sampleRate);
      const view = new DataView(combined.buffer, combined.byteOffset, usableBytes);
      for (let ch = 0; ch < channels; ch += 1) {
        const chData = audioBuf.getChannelData(ch);
        for (let i = 0; i < frameCount; i += 1) {
          const sample = view.getInt16((i * channels + ch) * 2, true);
          chData[i] = sample / 32768;
        }
      }
      const src = ctx.createBufferSource();
      src.buffer = audioBuf;
      src.connect(ctx.destination);
      activeSources.add(src);
      src.onended = () => {
        activeSources.delete(src);
        if (streamFinished && activeSources.size === 0) {
          closeOwnedContext();
        }
      };
      const startAt = Math.max(ctx.currentTime + 0.01, nextPlayTime);
      src.start(startAt);
      nextPlayTime = startAt + audioBuf.duration;
    } catch {
      /* 忽略流式排播异常，收完后由完整音频控件兜底播放 */
    }
  }

  function feed(chunk: Uint8Array): void {
    if (stopped || !chunk.byteLength || phase === "done" || phase === "invalid") return;
    if (phase === "data" && pending.byteLength === 0) {
      if (dataBytesRemaining === null) {
        schedulePcm16(chunk);
        return;
      }
      const usable = Math.min(chunk.byteLength, dataBytesRemaining);
      if (usable > 0) {
        schedulePcm16(chunk.subarray(0, usable));
        dataBytesRemaining -= usable;
      }
      if (dataBytesRemaining === 0) {
        phase = "done";
        leftover = new Uint8Array(0);
      }
      return;
    }

    const merged = new Uint8Array(pending.byteLength + chunk.byteLength);
    merged.set(pending, 0);
    merged.set(chunk, pending.byteLength);
    pending = merged;

    if (phase === "riff") {
      if (pending.byteLength < 12) return;
      const view = new DataView(pending.buffer, pending.byteOffset, pending.byteLength);
      if (view.getUint32(0, false) !== 0x52494646 || view.getUint32(8, false) !== 0x57415645) {
        phase = "invalid";
        pending = new Uint8Array(0);
        return;
      }
      pending = pending.slice(12);
      phase = "chunks";
    }

    while (phase === "chunks") {
      if (skipBytesRemaining > 0) {
        const toSkip = Math.min(skipBytesRemaining, pending.byteLength);
        if (toSkip > 0) {
          pending = pending.slice(toSkip);
          skipBytesRemaining -= toSkip;
        }
        if (skipBytesRemaining > 0) return;
      }
      if (pending.byteLength < 8) return;
      const view = new DataView(pending.buffer, pending.byteOffset, pending.byteLength);
      const chunkId = view.getUint32(0, false);
      const chunkSize = view.getUint32(4, true);

      if (chunkId === 0x666d7420) {
        if (chunkSize < 16 || chunkSize === 0xffffffff) {
          phase = "invalid";
          pending = new Uint8Array(0);
          return;
        }
        if (pending.byteLength < 8 + chunkSize) return;
        audioFormat = view.getUint16(8, true);
        channels = view.getUint16(10, true);
        sampleRate = view.getUint32(12, true);
        bitsPerSample = view.getUint16(22, true);
        fmtParsed = true;
        pending = pending.slice(8 + chunkSize);
        if (chunkSize % 2 === 1) {
          skipBytesRemaining = 1;
        }
        continue;
      }

      if (chunkId === 0x64617461) {
        if (!fmtParsed) {
          phase = "invalid";
          pending = new Uint8Array(0);
          return;
        }
        pending = pending.slice(8);
        dataBytesRemaining = chunkSize === 0xffffffff || chunkSize === 0 ? null : chunkSize;
        phase = "data";
        break;
      }

      if (chunkSize === 0xffffffff) {
        phase = "invalid";
        pending = new Uint8Array(0);
        return;
      }
      pending = pending.slice(8);
      skipBytesRemaining = chunkSize + (chunkSize % 2);
    }

    if (phase === "data" && pending.byteLength > 0) {
      const pcm = pending;
      pending = new Uint8Array(0);
      if (dataBytesRemaining === null) {
        schedulePcm16(pcm);
      } else {
        const usable = Math.min(pcm.byteLength, dataBytesRemaining);
        if (usable > 0) {
          schedulePcm16(pcm.subarray(0, usable));
          dataBytesRemaining -= usable;
        }
        if (dataBytesRemaining === 0) {
          phase = "done";
          leftover = new Uint8Array(0);
        }
      }
    }
  }

  function finish(): void {
    streamFinished = true;
    pending = new Uint8Array(0);
    leftover = new Uint8Array(0);
    if (activeSources.size === 0) {
      closeOwnedContext();
    }
  }

  function stop(): void {
    stopped = true;
    streamFinished = true;
    pending = new Uint8Array(0);
    leftover = new Uint8Array(0);
    for (const src of activeSources) {
      try {
        src.onended = null;
        if (typeof src.stop === "function") src.stop();
        if (typeof src.disconnect === "function") src.disconnect();
      } catch {
        /* 忽略已停止音源节点的异常 */
      }
    }
    activeSources.clear();
    closeOwnedContext();
  }

  return { feed, finish, stop };
}

function applyPrefill(p: { id: number; text: string; params?: Record<string, unknown> }): void {
  if (!capabilities.value.speech) return;
  // 双能力音频模型当前处于「转写音频」子视图时，复用语音合成归档需先切回「语音合成」再完整回填
  if (operation.value !== "speech") {
    operation.value = "speech";
  }
  applyingPrefill = true;
  try {
    if (p.text) {
      inputText.value = p.text;
    }
    restore(p.params);
    if (p.params) {
      const spd = Number(p.params.speed);
      speedInput.value = Number.isFinite(spd) && spd >= 0.25 && spd <= 4 ? spd : "";
      const st = Number(p.params.steps);
      stepsInput.value =
        capabilities.value.steps && Number.isInteger(st) && st >= 1 && st <= 200 ? st : "";
      const dur = Number(p.params.audio_duration ?? p.params.duration);
      durationInput.value =
        capabilities.value.duration && Number.isFinite(dur) && dur >= 5 && dur <= 240 ? Math.round(dur) : "";
      const sd = Number(p.params.seed);
      seedInput.value =
        capabilities.value.seed && Number.isInteger(sd) && sd >= 0 && sd <= MAX_SEED_INT32
          ? String(sd)
          : "";
      const fmt =
        !capabilities.value.builtin && typeof p.params.response_format === "string"
          ? p.params.response_format.toLowerCase()
          : "";
      responseFormat.value = fmt === "wav" || fmt === "mp3" ? fmt : "";
      instructionsInput.value =
        capabilities.value.instructions === "dialect" && typeof p.params.instructions === "string"
          ? p.params.instructions
          : "";
    }
  } finally {
    applyingPrefill = false;
  }
}

// 用户一旦主动编辑台词、音色或音频参数，立刻放弃尚未消费的异步水合预填，避免后台刷新覆写草稿
watch(
  [inputText, selection, editorText, instructionsInput, speedInput, stepsInput, durationInput, seedInput, responseFormat],
  () => {
    if (!applyingPrefill && pendingHydrationPrefill) {
      pendingHydrationPrefill = null;
    }
  },
  { flush: "sync" }
);

watch(
  [() => props.model, () => props.protocol, () => props.recipeId],
  ([nextModel, _nextProtocol, nextRecipeId], prev) => {
    operation.value = capabilities.value.speech ? "speech" : "transcription";
    errorText.value = "";
    errorGuide.value = null;

    const isInitialMount = prev === undefined;
    const prevModel = prev?.[0] ?? "";
    const prevRecipeId = prev?.[2];
    const sameModelHydrating = !isInitialMount && prevModel === nextModel && prevRecipeId === undefined;
    const initialModelHydrating = !isInitialMount && !prevModel.trim() && Boolean(nextModel.trim());

    if (sameModelHydrating || initialModelHydrating) {
      // 异步部署元数据首次水合：保留预填或已选音色与参数，并在需要时按完整能力重新校准预填。
      if (pendingHydrationPrefill && pendingHydrationPrefill.id === props.prefillPrompt?.id) {
        applyPrefill(pendingHydrationPrefill);
        if (!props.deploymentPending && (nextRecipeId !== undefined || nextModel.trim())) {
          pendingHydrationPrefill = null;
        }
      }
      if (capabilities.value.builtin) {
        responseFormat.value = "";
      }
      return;
    }

    // 真实切换至其他音频模型时中止旧模型在途合成，防止旧结果回写并错配新模型视图
    if (!isInitialMount && prevModel.trim() && prevModel !== nextModel && abortCtrl) {
      cancelActiveStreamReader();
      stopLiveStreamAudio();
      abortCtrl.abort();
      abortCtrl = null;
      stopTimer();
      loading.value = false;
      liveTtfbMs.value = null;
      streamingReceiving.value = false;
    }

    pendingHydrationPrefill = null;
    select("");
    instructionsInput.value = "";
    speedInput.value = "";
    stepsInput.value = "";
    durationInput.value = "";
    seedInput.value = "";
    responseFormat.value = "";
  },
  { immediate: true }
);

watch(
  () => props.deploymentPending,
  (pending) => {
    // 部署列表首屏查询结束后若模型仍未匹配到在线部署（已下线或手输模型），立即清空待水合预填防延后覆写
    if (!pending && props.recipeId === undefined) {
      pendingHydrationPrefill = null;
    }
  }
);

watch(
  () => props.prefillPrompt?.id,
  () => {
    const p = props.prefillPrompt;
    if (!p) {
      pendingHydrationPrefill = null;
      return;
    }
    applyPrefill(p);
    const awaitingHydration =
      props.deploymentPending === true ||
      !props.model.trim() ||
      (props.deploymentPending === undefined && props.recipeId === undefined);
    pendingHydrationPrefill = awaitingHydration ? p : null;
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
  cancelActiveStreamReader();
  stopLiveStreamAudio();
  if (abortCtrl) {
    abortCtrl.abort();
    if (!isUnmounted) ui.notify("info", "已取消本次音频合成");
    abortCtrl = null;
  }
  liveTtfbMs.value = null;
  streamingReceiving.value = false;
  stopTimer();
  loading.value = false;
}

function resetNeutral(): void {
  select("");
  instructionsInput.value = "";
  speedInput.value = "";
  stepsInput.value = "";
  durationInput.value = "";
  seedInput.value = "";
  responseFormat.value = "";
}

function reuseText(text: string): void {
  inputText.value = text;
  ui.notify("info", "已回填音频文本，可微调参数后再合成");
}

function fillSample(): void {
  inputText.value = capabilities.value.music ? musicSample : speechSample;
  if (capabilities.value.music && !selection.value) select("design:folk");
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
  const model = props.model.trim();
  if (!input || loading.value) return;
  errorGuide.value = null;
  if (!model) {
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
  if (selection.value.startsWith("saved:") && !savedVoice.value) {
    errorText.value = "所选个人音色暂不可用，请重新读取或选择其他音色。";
    return;
  }
  if (capabilities.value.requiresClone && !savedVoice.value) {
    errorText.value = "该语音克隆旗舰必须先选择一段参考录音音色，请点击「管理音色」上传或选用个人音色后再合成。";
    return;
  }
  if (selection.value === "custom" && !editorText.value.trim()) {
    errorText.value = "请填写音色，或选择模型默认选项。";
    return;
  }
  const speech = resolve(input);
  if (!savedVoice.value && !validSpeaker(capabilities.value.voice, speech.voice)) {
    errorText.value = "请填写该模型的说话人音色标识，或留空使用默认音色。";
    return;
  }

  const parsedSpeed = capabilities.value.speed && String(speedInput.value ?? "").trim() !== "" ? Number(speedInput.value) : undefined;
  const requestedFormat = !capabilities.value.builtin ? responseFormat.value : "";
  if (parsedSpeed !== undefined && (!Number.isFinite(parsedSpeed) || parsedSpeed < 0.25 || parsedSpeed > 4.0)) {
    errorText.value = "语速倍率须在 0.25 ~ 4.0 之间，留空将跟随在线热调默认。";
    return;
  }
  const parsedSteps = capabilities.value.steps && String(stepsInput.value ?? "").trim() !== "" ? Number(stepsInput.value) : undefined;
  if (parsedSteps !== undefined && (!Number.isInteger(parsedSteps) || parsedSteps < 1 || parsedSteps > 200)) {
    errorText.value = "采样步数须为 1 ~ 200 之间的整数，留空将跟随模型默认。";
    return;
  }
  const parsedDuration =
    capabilities.value.duration && String(durationInput.value ?? "").trim() !== "" ? Number(durationInput.value) : undefined;
  if (parsedDuration !== undefined && (!Number.isFinite(parsedDuration) || parsedDuration < 5 || parsedDuration > 240)) {
    errorText.value = "歌曲时长须在 5 ~ 240 秒之间，留空将遵循模型默认时长。";
    return;
  }
  const cleanSeed = capabilities.value.seed ? String(seedInput.value ?? "").trim() : "";
  let parsedSeed: number | undefined;
  if (cleanSeed) {
    if (!/^\d+$/.test(cleanSeed)) {
      errorText.value = `随机种子须为 0 ~ ${MAX_SEED_INT32} 之间的整数，留空则每次随机。`;
      return;
    }
    const seedNum = Number(cleanSeed);
    if (!Number.isSafeInteger(seedNum) || seedNum < 0 || seedNum > MAX_SEED_INT32) {
      errorText.value = `随机种子须为 0 ~ ${MAX_SEED_INT32} 之间的整数，留空则每次随机。`;
      return;
    }
    parsedSeed = seedNum;
  }

  const isMusic = capabilities.value.music;
  const useStream = !isMusic && streamEnabled.value;

  stopLiveStreamAudio();
  loading.value = true;
  errorText.value = "";
  liveTtfbMs.value = null;
  streamingReceiving.value = false;
  startTimer();
  const controller = new AbortController();
  abortCtrl = controller;
  const started = performance.now();
  let lastHttpStatus = 0;

  try {
    const body: Record<string, unknown> = {
      model,
      input: speech.input
    };
    const resolvedInstructions =
      capabilities.value.instructions === "dialect"
        ? instructionsInput.value.trim()
        : String((speech as { instructions?: string }).instructions || "").trim();
    if (requestedFormat) body.response_format = requestedFormat;
    if (parsedSpeed !== undefined) body.speed = parsedSpeed;
    if (parsedSteps !== undefined) body.steps = parsedSteps;
    if (parsedDuration !== undefined) body.audio_duration = parsedDuration;
    if (parsedSeed !== undefined) body.seed = parsedSeed;
    if (speech.voice) body.voice = speech.voice;
    if (resolvedInstructions) body.instructions = resolvedInstructions;
    if (useStream) body.stream = true;

    const pinnedDeploymentId = (props.deploymentId || "").trim();
    const requestHeaders: Record<string, string> = {
      "Content-Type": "application/json",
      Authorization: `Bearer ${props.apiKey.trim()}`
    };
    if (pinnedDeploymentId) {
      requestHeaders["X-Nexus-Deployment-ID"] = pinnedDeploymentId;
    }

    const res = await modelFetch(resolveApiUrl("/v1/audio/speech"), {
      method: "POST",
      headers: requestHeaders,
      body: JSON.stringify(body),
      signal: controller.signal
    });

    lastHttpStatus = res.status;
    if (!res.ok) {
      const raw = await res.text();
      if (isUnmounted || abortCtrl !== controller) return;
      let parsedErr: Record<string, unknown> | null = null;
      try {
        parsedErr = JSON.parse(raw) as Record<string, unknown>;
      } catch {
        parsedErr = null;
      }
      throw new Error(translateHttpError(res.status, parsedErr, raw, "/v1/audio/speech"));
    }

    const headerContentType = (res.headers.get("content-type") || "").toLowerCase();
    let rawBlob: Blob;
    let ttfbMs: number | undefined;
    let usedStreamingBody = false;

    if (useStream && res.body && typeof res.body.getReader === "function") {
      usedStreamingBody = true;
      streamingReceiving.value = true;
      const reader = res.body.getReader();
      activeStreamReader = reader;
      const chunks: Uint8Array[] = [];
      let totalBytes = 0;
      const isWavStream = !headerContentType.includes("mpeg") && !headerContentType.includes("mp3");
      const livePlayer = isWavStream ? createLiveWavStreamer() : null;
      if (livePlayer) {
        activeLiveStreamer = livePlayer;
      }
      let streamCompleted = false;

      try {
        while (true) {
          const { value, done } = await reader.read();
          if (done) {
            streamCompleted = true;
            break;
          }
          if (isUnmounted || abortCtrl !== controller || controller.signal.aborted) {
            livePlayer?.stop();
            stopLiveStreamAudio();
            try {
              await reader.cancel();
            } catch {
              /* 忽略中止关闭异常 */
            }
            return;
          }
          if (value && value.byteLength > 0) {
            if (ttfbMs === undefined) {
              ttfbMs = Math.max(1, Math.round(performance.now() - started));
              liveTtfbMs.value = ttfbMs;
            }
            chunks.push(value);
            totalBytes += value.byteLength;
            livePlayer?.feed(value);
          }
        }
      } finally {
        if (activeStreamReader === reader) {
          activeStreamReader = null;
        }
        if (!streamCompleted || isUnmounted || abortCtrl !== controller || controller.signal.aborted) {
          livePlayer?.stop();
          if (activeLiveStreamer === livePlayer) {
            activeLiveStreamer = null;
          }
          try {
            await reader.cancel();
          } catch {
            /* 忽略提前取消时的读取器关闭异常 */
          }
        } else {
          livePlayer?.finish();
        }
        try {
          reader.releaseLock();
        } catch {
          /* 忽略已释放锁异常 */
        }
      }
      if (isUnmounted || abortCtrl !== controller) {
        stopLiveStreamAudio();
        return;
      }
      const merged = new Uint8Array(totalBytes);
      let cursor = 0;
      for (const c of chunks) {
        merged.set(c, cursor);
        cursor += c.byteLength;
      }
      const finalizedBytes = isWavStream ? fixStreamingWavHeader(merged) : merged;
      rawBlob = new Blob([finalizedBytes.buffer as ArrayBuffer], {
        type: headerContentType || "audio/wav"
      });
    } else {
      rawBlob = await res.blob();
      if (useStream) {
        ttfbMs = Math.max(1, Math.round(performance.now() - started));
        liveTtfbMs.value = ttfbMs;
      }
    }

    if (isUnmounted || abortCtrl !== controller) return;
    await verifyAudio(rawBlob);
    if (isUnmounted || abortCtrl !== controller) return;
    const contentType = (headerContentType || rawBlob.type || "").toLowerCase();
    const isMP3 =
      contentType.includes("mpeg") ||
      contentType.includes("mp3") ||
      (!contentType.includes("wav") && (requestedFormat === "mp3" || responseFormat.value === "mp3"));
    const ext = isMP3 ? "mp3" : "wav";
    const fallbackMime = isMP3 ? "audio/mpeg" : "audio/wav";
    const safeType = sanitizeMediaMime(contentType, fallbackMime, "audio");
    const blob = new Blob([rawBlob], { type: safeType });
    const url = URL.createObjectURL(blob);
    const elapsed = ((performance.now() - started) / 1000).toFixed(2);
    const simulated = res.headers.get("X-Nexus-Mode") === "simulation";
    const resultLabel = simulated ? "示例音频（未调用真实模型）" : "音频合成完成";
    const streamBadge = useStream
      ? `${usedStreamingBody ? "流式" : "整包回退"} · 首包 TTFB ${formatTtfbLabel(ttfbMs ?? 1)} · `
      : "";
    const meta = `${simulated ? resultLabel + " · " : ""}${streamBadge}${ext.toUpperCase()} · ${formatBytes(blob.size)} · 总耗时 ${elapsed} 秒`;

    pushAudioWithCap({ id: `aud-${Date.now()}`, url, text: input, ext, meta, model, isMusic, ttfbMs });
    ui.notify("success", simulated ? "已取得示例音频" : resultLabel, meta);
    emit("archive", {
      model,
      nodeId: archiveNodeId(res),
      prompt: input,
      outputText: simulated ? meta : `${resultLabel}（${meta}）`,
      params: {
        ...speech.params,
        ...(resolvedInstructions ? { instructions: resolvedInstructions } : {}),
        ...(parsedSpeed !== undefined ? { speed: parsedSpeed } : {}),
        ...(parsedSteps !== undefined ? { steps: parsedSteps } : {}),
        ...(parsedDuration !== undefined ? { audio_duration: parsedDuration } : {}),
        ...(parsedSeed !== undefined ? { seed: parsedSeed } : {}),
        ...(requestedFormat ? { response_format: requestedFormat } : {}),
        ...(useStream ? { stream: true, ttfb_ms: ttfbMs } : {}),
        ...(simulated ? { mode: "simulation" } : {})
      }
    });
  } catch (err) {
    if (isUnmounted || abortCtrl !== controller) return;
    stopLiveStreamAudio();
    if (err instanceof DOMException && err.name === "AbortError") {
      ui.notify("info", "已取消本次音频合成");
    } else {
      const msg = translateNetworkError(err);
      errorText.value = msg;
      errorGuide.value = classifyPlaygroundError(lastHttpStatus, msg);
    }
  } finally {
    if (abortCtrl === controller) {
      streamingReceiving.value = false;
      stopTimer();
      abortCtrl = null;
      loading.value = false;
    }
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
const mediaElements = ref<HTMLMediaElement[]>([]);
onDeactivated(() => {
  voiceLibraryOpen.value = false;
  stopLiveStreamAudio();
  for (const media of mediaElements.value) media.pause();
});
</script>

<template>
  <div>
    <div v-if="capabilities.speech && capabilities.transcription" class="audio-modes" role="group" aria-label="音频任务">
    <button
      type="button"
      :aria-pressed="operation === 'speech'"
      @click="operation = 'speech'"
    >
      合成音频
    </button>
    <button
      type="button"
      :aria-pressed="operation === 'transcription'"
      @click="operation = 'transcription'"
    >
      转写音频
    </button>
  </div>
  <TranscriptionPanel
    v-if="operation === 'transcription'"
    :model="model"
    :api-key="apiKey"
    :deployment-id="deploymentId"
    :issuing-key="issuingKey"
    :prefill-language="prefillLanguage"
    @request-quick-key="emit('request-quick-key')"
    @open-key-editor="emit('open-key-editor')"
    @go-deploy="emit('go-deploy')"
    @archive="(p) => emit('archive', p)"
  />
  <div v-else class="media-workspace" data-mode="audio">
    <div class="media-settings nexus-card">
      <div class="media-head">
        <span class="media-title"><ModelMark kind="audio" />{{ capabilities.music ? "歌词与曲风参数" : "语音合成参数" }}</span>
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
        <div class="prompt-title">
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
          class="nexus-input studio-prompt"
          @keydown.ctrl.enter.prevent="void generateAudio()"
          @keydown.meta.enter.prevent="void generateAudio()"
        />
      </div>

      <div class="speaker-options">
        <div class="speaker-header">
          <label for="playground-speaker">{{ capabilities.music ? "人声与曲风" : "说话人音色" }}</label>
          <button v-if="libraryEnabled" type="button" class="manage-voices" @click="voiceLibraryOpen = true">管理音色</button>
        </div>
        <select id="playground-speaker" :value="selection" class="nexus-select" @change="select(($event.target as HTMLSelectElement).value)">
          <option value="">{{ capabilities.music ? "模型默认曲风" : "模型默认音色" }}</option>
          <optgroup v-for="group in speakerGroups" :key="group.label" :label="group.label">
            <option v-for="s in group.speakers" :key="s.value" :value="s.value">{{ s.label }}{{ capabilities.voice === "kokoro" ? " · " + s.value : "" }}</option>
          </optgroup>
          <optgroup v-if="designs.length" :label="capabilities.music ? '曲风示例' : '音色设计示例'">
            <option v-for="d in designs" :key="d.key" :value="'design:' + d.key">{{ d.label }}</option>
          </optgroup>
          <optgroup v-if="libraryEnabled && compatible.length" label="我的音色">
            <option v-for="v in compatible" :key="v.id" :value="'saved:' + v.id">{{ v.name }}{{ v.kind === "lora" ? "（训练音色）" : "" }}</option>
          </optgroup>
          <option v-if="selection.startsWith('saved:') && !savedVoice" :value="selection" disabled>所选个人音色暂不可用</option>
          <option v-if="capabilities.trainFamily === 'omnivoice'" value="attributes">组合声音属性</option>
          <option v-if="customAllowed" value="custom">{{ customLabel }}</option>
        </select>
        <OmniVoiceAttributes v-if="selection === 'attributes'" v-model="editorText" />
        <textarea v-if="selection === 'custom' || selection.startsWith('design:')" v-model="editorText" :aria-label="capabilities.voice === 'kokoro' ? '自定义或混合音色' : capabilities.music ? '人声与曲风描述' : '音色设计'"
          rows="2" maxlength="512" class="nexus-input resize-none bg-nexus-bg"
          :placeholder="capabilities.voice === 'kokoro' ? '输入音色标识，用英文逗号混合，例如 zf_xiaoni,zm_yunxi' : customLabel" />
        <div
          v-if="capabilities.requiresClone && !savedVoice"
          role="status"
          class="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-amber-500/35 bg-amber-500/10 px-2.5 py-2 text-[11px] text-amber-800 dark:text-amber-200"
        >
          <span>该语音克隆旗舰必须提供参考录音音色，请先在「我的音色」里上传或选择一段参考录音。</span>
          <button
            type="button"
            class="inline-flex shrink-0 items-center rounded-md border border-amber-500/45 bg-amber-500/15 px-2 py-1 font-semibold text-amber-900 hover:bg-amber-500/25 dark:text-amber-100"
            @click="voiceLibraryOpen = true"
          >
            打开音色库上传/选择参考录音
          </button>
        </div>
        <p v-if="libraryEnabled && libraryState === 'error'" role="status" class="flex items-center gap-2 text-xs text-amber-700 dark:text-amber-300">
          <span>读取我的音色失败</span>
          <button type="button" class="underline" @click="loadVoices">重试</button>
        </p>
        <p v-else-if="libraryEnabled && libraryState === 'ready' && !compatible.length" class="text-[11px] text-nexus-muted">
          {{ capabilities.clone ? "点「管理音色」上传参考录音，即可选用自己的声音。" : "训练完成的兼容音色会出现在这里。" }}
        </p>
        <p v-if="capabilities.sglangOmni" class="text-[11px] text-sky-700 dark:text-sky-300">
          当前为 SGLang Omni 高并发真流式档，支持参考录音克隆与亚秒级首包，暂不支持专属训练音色（LoRA）。
        </p>
      </div>

      <div v-if="capabilities.instructions === 'dialect'" class="space-y-1.5">
        <div class="prompt-title">
          <label for="playground-audio-instructions" class="font-medium text-nexus-text">方言 / 风格指令（可选，随参考录音一起生效）</label>
          <div class="flex flex-wrap gap-1">
            <button
              v-for="preset in DIALECT_PRESETS"
              :key="preset.label"
              type="button"
              class="rounded-md border border-nexus-border bg-nexus-elevated px-2 py-0.5 text-[10px] text-nexus-muted hover:text-sky-500"
              @click="instructionsInput = preset.text"
            >
              {{ preset.label }}
            </button>
          </div>
        </div>
        <textarea
          id="playground-audio-instructions"
          v-model="instructionsInput"
          aria-label="方言与风格指令"
          rows="2"
          maxlength="512"
          placeholder="例如：请用四川话自然流畅地朗读，或填写情绪、语调、方言控制指令（透传至 instructions 字段）"
          class="nexus-input resize-none bg-nexus-bg"
        />
      </div>
      <VoiceLibraryModal v-if="voiceLibraryOpen" v-model:open="voiceLibraryOpen" @changed="updateVoices" />

      <div class="media-fields">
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
        <label v-if="capabilities.steps" class="space-y-1">
          <span class="text-nexus-muted">采样步数（1~200，选填）</span>
          <input
            v-model="stepsInput"
            type="number"
            step="1"
            min="1"
            max="200"
            placeholder="留空跟默认"
            class="nexus-input py-1.5 font-mono"
          />
        </label>
        <label v-if="capabilities.duration" class="space-y-1">
          <span class="text-nexus-muted">歌曲时长（5~240 秒，选填）</span>
          <input
            v-model="durationInput"
            type="number"
            step="1"
            min="5"
            max="240"
            placeholder="留空跟默认"
            class="nexus-input py-1.5 font-mono"
          />
        </label>
        <label v-if="capabilities.seed" class="space-y-1">
          <span class="text-nexus-muted">随机种子 Seed（选填）</span>
          <input
            v-model="seedInput"
            type="number"
            step="1"
            min="0"
            max="2147483647"
            placeholder="留空随机"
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

      <label
        v-if="!capabilities.music"
        class="flex cursor-pointer items-center justify-between gap-2 rounded-xl border border-emerald-500/30 bg-emerald-500/8 px-3 py-2 text-[11px] text-nexus-text dark:border-emerald-400/30 dark:bg-emerald-950/30"
      >
        <div class="space-y-0.5">
          <span class="font-semibold">实时流式边收边播（stream）</span>
          <p class="text-[10px] text-nexus-muted">默认开启并记录首包响应耗时（TTFB），兼容流式 WAV 与整包自动回退</p>
        </div>
        <input
          v-model="streamEnabled"
          type="checkbox"
          data-testid="audio-stream-toggle"
          class="h-4 w-4 shrink-0 rounded accent-emerald-600"
        />
      </label>

      <div v-if="loading" class="rounded-xl border border-sky-500/30 bg-sky-500/10 p-3 text-sky-800 dark:text-sky-200">
        <template v-if="liveTtfbMs !== null">
          已收到首包（首包响应耗时 TTFB <strong class="font-mono">{{ formatTtfbLabel(liveTtfbMs) }}</strong>），{{ streamingReceiving ? "正在实时边收边播剩余音频流" : "正在整理可下载音频" }}，已耗时 <strong class="font-mono">{{ elapsedSec }}</strong> 秒...
        </template>
        <template v-else>
          推理显卡正在{{ capabilities.music ? "编曲并渲染整首歌曲" : streamEnabled ? "流式合成高清语音" : "合成高清音频" }}，已耗时 <strong class="font-mono">{{ elapsedSec }}</strong> 秒...
        </template>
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

      <div class="media-submit">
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
    <div class="media-stage nexus-card">
      <div v-if="audios.length > 0" class="media-result-head">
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
        class="media-wait" role="status"
      >
        <PreviewMark kind="audio" :busy="loading" />
        <p class="mt-3 text-base font-semibold text-nexus-text">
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
        <p class="mt-1.5 max-w-xs leading-relaxed text-nexus-muted">
          {{
            loading
              ? "音频推理引擎正在生成无损声学波形，完成后即可在线试听与下载"
              : "生成后可在这里试听或下载音频。"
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
          class="media-result space-y-2.5"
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
          <audio ref="mediaElements" :src="a.url" controls class="w-full" />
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
              :download="buildReadableDownloadName(a.isMusic ? '星穹音乐' : '星穹语音', a.model, a.text, a.ext)"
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
