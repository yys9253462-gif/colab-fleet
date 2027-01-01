<script setup lang="ts">
import { modelFetch } from "./modelFetch";
import ModelMark from "../recipes/ModelMark.vue";
import PreviewMark from "./PreviewMark.vue";
import "./playgroundMedia.css";
// 视频生成试验场面板（首尾帧参考图安全压缩、内置中文自动改写、改写对比折叠区、Blob 上限 8 段自动淘汰与可读命名下载）
import { computed, onDeactivated, onBeforeUnmount, ref, watch } from "vue";
import { archiveNodeId, type PlaygroundArchiveResult } from "./archiveResult";
import {
  ArrowLeftRight,
  Clock,
  Download,
  ImagePlus,
  KeyRound,
  RefreshCw,
  Rocket,
  RotateCcw,
  Sparkles,
  Square,
  Trash2,
  UploadCloud,
  X
} from "lucide-vue-next";
import { resolveApiUrl } from "@/shared/api/client";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatBytes } from "@/shared/utils/format";
import { isSafeHttpUrl } from "@/shared/utils/safeUrl";
import { translateHttpError, translateNetworkError } from "@/shared/utils/friendlyErrors";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import CopyButton from "@/shared/components/CopyButton.vue";
import { buildReadableDownloadName } from "./downloadName";
import {
  classifyPlaygroundError,
  decodeBase64ToBlobUrl,
  isSafeMediaMime,
  looksLikeMarkupBytes,
  resolveSafeVideoFormat,
  type PlaygroundErrorGuide,
  type SafeVideoFormatInfo
} from "./errorGuidance";
import {
  buildVideoFrameOptions,
  formatVideoRewriteModeLabel,
  hasChinesePrompt,
  shouldShowVideoRewriteDetails,
  videoCapabilities,
  videoRewriteModeTone
} from "./videoCapabilities";

interface FrameReferenceImage {
  /** 标准 data:image/(png|jpeg|webp);base64,... 数据地址（直用于预览与发包，零 Blob 泄漏） */
  dataUrl: string;
  /** 原始文件名 */
  name: string;
  /** 缩放后像素宽度（无图形上下文时为 0） */
  width: number;
  /** 缩放后像素高度（无图形上下文时为 0） */
  height: number;
  /** 解码后近似字节体积 */
  bytes: number;
  /** 是否在客户端触发过缩放或压缩 */
  compressed: boolean;
}

interface VideoOutputItem {
  id: string;
  url: string;
  isBlob: boolean;
  ext?: string;
  mimeType?: string;
  formatLabel?: string;
  model: string;
  prompt: string;
  originalPrompt?: string;
  enhancedPrompt?: string;
  promptRewriteMode?: string;
  hasFirstFrame?: boolean;
  hasLastFrame?: boolean;
  meta: string;
  asyncStatus?: string;
  taskId?: string;
}

interface RecoverableVideoJob {
  jobId: string;
  statusPath: string;
  eventsPath: string;
  model: string;
  prompt: string;
  simulated: boolean;
  hasFirstFrame: boolean;
  hasLastFrame: boolean;
  archiveParams: Record<string, unknown>;
  nodeId?: string;
  lastStatus: string;
  lastStage: string;
  lastProgress: number | null;
  lastQueuePos: number | null;
  elapsedBaseSec: number;
}

interface VideoResultEntry {
  b64_json?: string;
  url?: string;
  frames?: number;
  fps?: number;
  mime_type?: string;
  original_prompt?: string;
  enhanced_prompt?: string;
  prompt_rewrite_mode?: string;
}

interface VideoJobSnapshot {
  job_id?: string;
  id?: string;
  status?: string;
  stage?: string;
  progress?: number;
  queue_position?: number;
  node_id?: string;
  error?: string;
  message?: string;
  video_url?: string;
  url?: string;
  status_url?: string;
  events_url?: string;
  cancel_url?: string;
  original_prompt?: string;
  enhanced_prompt?: string;
  prompt_rewrite_mode?: string;
  data?: VideoResultEntry[];
  result?: {
    video_url?: string;
    url?: string;
    original_prompt?: string;
    enhanced_prompt?: string;
    prompt_rewrite_mode?: string;
    data?: VideoResultEntry[];
  } | null;
}

const MAX_VIDEOS = 8;
const MAX_VIDEO_POLL_ROUNDS = 600;
const SAFE_VIDEO_FILE_PATH_RE = /^\/v1\/videos\/files\/[A-Za-z0-9._-]+$/;
const VIDEO_JOB_TERMINAL_STATES = new Set(["completed", "failed", "cancelled", "uncertain"]);

const ALLOWED_IMAGE_MIMES = new Set(["image/png", "image/jpeg", "image/jpg", "image/webp"]);
const ALLOWED_IMAGE_EXT_RE = /\.(?:png|jpe?g|webp)$/i;
const SAFE_IMAGE_DATA_URL_RE = /^data:image\/(png|jpeg|webp);base64,([A-Za-z0-9+/=\s]+)$/i;
const MAX_FRAME_EDGE_PX = 1920;
const SOFT_COMPRESS_BYTES = 8 * 1024 * 1024;
const MAX_FRAME_BYTES = 10 * 1024 * 1024;
const MAX_RAW_IMAGE_BYTES = 32 * 1024 * 1024;
const BASE64_ALPHABET = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";

const BASE_FPS_OPTIONS: ReadonlyArray<{ value: number; label: string }> = [
  { value: 16, label: "16 帧/秒" },
  { value: 24, label: "24 帧/秒" }
];

const BASE_RESOLUTION_OPTIONS: ReadonlyArray<{ value: string; label: string }> = [
  { value: "960x544", label: "960×544 横屏" },
  { value: "832x480", label: "832×480 轻快" },
  { value: "1280x720", label: "1280×720 高清" }
];

const RESOLUTION_PATTERN = /^\d{2,4}x\d{2,4}$/i;

const SAMPLE_PROMPTS = [
  { label: "金色海浪日落", text: "电影级航拍海面日落，金色海浪轻柔拍打礁石，几只海鸥顺风滑翔，伴有真实海浪声" },
  { label: "霓虹雨夜街景", text: "东京赛博雨夜街头，霓虹光影在积水中倒映闪烁，镜头缓慢推进，细腻雨滴声" }
];

const props = defineProps<{
  model: string;
  apiKey: string;
  deploymentId?: string;
  recipeId?: string | null;
  pipelineKind?: string | null;
  issuingKey?: boolean;
  prefillPrompt?: { id: number; text: string; params?: Record<string, unknown> } | null;
}>();

const emit = defineEmits<{
  (e: "archive", payload: PlaygroundArchiveResult): void;
  (e: "request-quick-key"): void;
  (e: "open-key-editor"): void;
  (e: "go-deploy"): void;
}>();

const ui = useUiStore();
const promptText = ref("");
// 默认全量中性留空：不覆盖 LTX-2.5 等蒸馏 8 步最优配置，也不拦截在线模型热调参数
const frames = ref<number | null>(null);
const fps = ref<number | null>(null);
const steps = ref<number | "">("");
const resolution = ref("");
// 内置中文改写开关（仅在 builtinPromptRewrite=true 时显示，默认开启）
const enhancePromptEnabled = ref(true);
// 首尾帧参考图状态
const firstFrameImage = ref<FrameReferenceImage | null>(null);
const lastFrameImage = ref<FrameReferenceImage | null>(null);
const activeDropSlot = ref<"first" | "last" | null>(null);
const imageError = ref("");
const firstFrameInputRef = ref<HTMLInputElement | null>(null);
const lastFrameInputRef = ref<HTMLInputElement | null>(null);

const loading = ref(false);
const elapsedSec = ref(0);
const activeJobId = ref("");
const jobStatusText = ref("");
const jobProgress = ref<number | null>(null);
const jobQueuePos = ref<number | null>(null);
const recoverableJob = ref<RecoverableVideoJob | null>(null);
const pollExhaustedNotice = ref("");
const errorText = ref("");
const errorGuide = ref<PlaygroundErrorGuide | null>(null);
const videos = ref<VideoOutputItem[]>([]);

let ticker: number | null = null;
let abortCtrl: AbortController | null = null;
let isUnmounted = false;
const frameLoadSeq = { first: 0, last: 0 };

const videoCaps = computed(() => videoCapabilities(props.model, props.recipeId, props.pipelineKind));
const isMiniMaxH3 = computed(() => videoCaps.value.minFrames >= 124);
const minSteps = computed(() => (isMiniMaxH3.value ? 2 : 1));
const hasOverride = computed(() =>
  Boolean(
    frames.value !== null ||
      fps.value !== null ||
      steps.value !== "" ||
      resolution.value ||
      (videoCaps.value.builtinPromptRewrite && !enhancePromptEnabled.value)
  )
);

const frameOptions = computed(() => buildVideoFrameOptions(videoCaps.value, frames.value));
const frameGridHint = computed(() => videoCaps.value.frameGridHint);

const promptHasChinese = computed(() => hasChinesePrompt(promptText.value));
const languageBadge = computed(() => {
  if (videoCaps.value.builtinPromptRewrite) {
    return {
      tone: "rewrite" as const,
      label: "内置中文自动改写（零额外显卡）"
    };
  }
  if (videoCaps.value.nativeChinese) {
    return {
      tone: "native" as const,
      label: "原生支持中英文"
    };
  }
  return {
    tone: "english" as const,
    label: "推荐英文提示词"
  };
});

const showEnglishPromptNotice = computed(
  () => !videoCaps.value.builtinPromptRewrite && !videoCaps.value.nativeChinese && promptHasChinese.value
);

const videoGenerationMode = computed(() => {
  if (!videoCaps.value.supportsFirstFrame) return "纯文生";
  const hasFirst = Boolean(firstFrameImage.value);
  const hasLast = Boolean(videoCaps.value.supportsLastFrame && lastFrameImage.value);
  if (hasFirst && hasLast) return "首尾帧过渡";
  if (hasFirst) return "首帧图生";
  if (hasLast) return "尾帧图生";
  return "纯文生";
});

const fpsOptions = computed(() => {
  const list = [...BASE_FPS_OPTIONS];
  if (fps.value !== null && !list.some((o) => o.value === fps.value)) {
    list.push({ value: fps.value, label: `${fps.value} 帧/秒（复用）` });
    list.sort((a, b) => a.value - b.value);
  }
  return list;
});

const resolutionOptions = computed(() => {
  const list = [...BASE_RESOLUTION_OPTIONS];
  if (resolution.value && !list.some((o) => o.value === resolution.value)) {
    list.push({ value: resolution.value, label: `${resolution.value}（复用）` });
  }
  return list;
});

function bytesToBase64(bytes: Uint8Array): string {
  let out = "";
  for (let i = 0; i < bytes.length; i += 3) {
    const b0 = bytes[i];
    const hasB1 = i + 1 < bytes.length;
    const hasB2 = i + 2 < bytes.length;
    const b1 = hasB1 ? bytes[i + 1] : 0;
    const b2 = hasB2 ? bytes[i + 2] : 0;
    const triplet = (b0 << 16) | (b1 << 8) | b2;
    out += BASE64_ALPHABET[(triplet >> 18) & 63];
    out += BASE64_ALPHABET[(triplet >> 12) & 63];
    out += hasB1 ? BASE64_ALPHABET[(triplet >> 6) & 63] : "=";
    out += hasB2 ? BASE64_ALPHABET[triplet & 63] : "=";
  }
  return out;
}

function resolveCanonicalImageMime(file: File): string {
  const rawMime = (file.type || "").split(";", 1)[0].trim().toLowerCase();
  if (rawMime === "image/jpg") return "image/jpeg";
  if (ALLOWED_IMAGE_MIMES.has(rawMime)) return rawMime;
  const ext = (file.name || "").split(".").pop()?.toLowerCase() ?? "";
  if (ext === "png") return "image/png";
  if (ext === "jpg" || ext === "jpeg") return "image/jpeg";
  if (ext === "webp") return "image/webp";
  return "";
}

function isAllowedFrameImageFile(file: File): boolean {
  const rawMime = (file.type || "").split(";", 1)[0].trim().toLowerCase();
  const name = (file.name || "").trim();
  const extOk = ALLOWED_IMAGE_EXT_RE.test(name);
  if (rawMime) {
    if (!ALLOWED_IMAGE_MIMES.has(rawMime)) return false;
    const hasExt = /\.[a-z0-9]{1,10}$/i.test(name);
    return !hasExt || extOk;
  }
  return extOk;
}

function estimateBase64DataUrlBytes(dataUrl: string): number {
  const comma = dataUrl.indexOf(",");
  if (comma < 0) return 0;
  const b64 = dataUrl.slice(comma + 1).replace(/\s+/g, "");
  if (!b64) return 0;
  let padding = 0;
  if (b64.endsWith("==")) padding = 2;
  else if (b64.endsWith("=")) padding = 1;
  return Math.max(0, Math.floor((b64.length * 3) / 4) - padding);
}

async function readFileAsDataUrl(file: File, canonicalMime: string): Promise<string> {
  if (typeof FileReader !== "undefined") {
    const rawUrl = await new Promise<string>((resolve, reject) => {
      const reader = new FileReader();
      reader.onload = () => resolve(typeof reader.result === "string" ? reader.result : "");
      reader.onerror = () => reject(new Error("读取参考图失败，请重新选择图片"));
      reader.readAsDataURL(file);
    });
    const normalized = rawUrl
      .replace(/^data:image\/jpg;base64,/i, "data:image/jpeg;base64,")
      .replace(/^data:(?:application\/octet-stream)?;base64,/i, `data:${canonicalMime};base64,`);
    if (SAFE_IMAGE_DATA_URL_RE.test(normalized)) {
      return normalized;
    }
    throw new Error("参考图编码格式不受支持，仅允许 PNG / JPEG / WebP 图片");
  }
  if (typeof file.arrayBuffer === "function") {
    const buf = await file.arrayBuffer();
    const b64 = bytesToBase64(new Uint8Array(buf));
    return `data:${canonicalMime};base64,${b64}`;
  }
  throw new Error("当前环境不支持读取本地参考图");
}

function loadHtmlImage(dataUrl: string): Promise<HTMLImageElement | null> {
  if (typeof Image === "undefined" || typeof document === "undefined") {
    return Promise.resolve(null);
  }
  return new Promise((resolve) => {
    const img = new Image();
    img.onload = () => resolve(img);
    img.onerror = () => resolve(null);
    img.src = dataUrl;
  });
}

function renderCompressedDataUrl(
  img: HTMLImageElement,
  targetW: number,
  targetH: number,
  preferredMime: string
): { dataUrl: string; width: number; height: number; bytes: number } | null {
  if (typeof document === "undefined") return null;
  const canvas = document.createElement("canvas");
  if (!canvas || typeof canvas.getContext !== "function") return null;
  const tryDraw = (w: number, h: number, mime: string, quality?: number) => {
    canvas.width = w;
    canvas.height = h;
    const ctx = canvas.getContext("2d");
    if (!ctx) return null;
    ctx.clearRect(0, 0, w, h);
    ctx.drawImage(img, 0, 0, w, h);
    const out = quality !== undefined ? canvas.toDataURL(mime, quality) : canvas.toDataURL(mime);
    if (!SAFE_IMAGE_DATA_URL_RE.test(out)) return null;
    return { dataUrl: out, width: w, height: h, bytes: estimateBase64DataUrlBytes(out) };
  };

  const candidates: Array<{ scale: number; mime: string; quality?: number }> = [];
  if (preferredMime === "image/png") {
    candidates.push({ scale: 1, mime: "image/png" });
  }
  candidates.push(
    { scale: 1, mime: "image/webp", quality: 0.9 },
    { scale: 1, mime: "image/jpeg", quality: 0.9 },
    { scale: 1, mime: "image/jpeg", quality: 0.82 },
    { scale: 1, mime: "image/jpeg", quality: 0.72 },
    { scale: 0.75, mime: "image/jpeg", quality: 0.78 },
    { scale: 0.55, mime: "image/jpeg", quality: 0.72 }
  );

  let smallest: { dataUrl: string; width: number; height: number; bytes: number } | null = null;
  for (const cand of candidates) {
    const w = Math.max(1, Math.round(targetW * cand.scale));
    const h = Math.max(1, Math.round(targetH * cand.scale));
    const attempt = tryDraw(w, h, cand.mime, cand.quality);
    if (!attempt) continue;
    if (!smallest || attempt.bytes < smallest.bytes) {
      smallest = attempt;
    }
    if (attempt.bytes <= SOFT_COMPRESS_BYTES) {
      return attempt;
    }
  }
  return smallest;
}

async function processFrameImageFile(file: File): Promise<FrameReferenceImage> {
  if (!isAllowedFrameImageFile(file)) {
    throw new Error("仅支持 PNG / JPEG / WebP 参考图，已拦截不受支持的文件类型");
  }
  if (!file.size) {
    throw new Error("参考图文件为空，请重新选择图片");
  }
  if (file.size > MAX_RAW_IMAGE_BYTES) {
    throw new Error("原始参考图超过 32 MiB，请先压缩或裁剪后再上传");
  }
  const canonicalMime = resolveCanonicalImageMime(file);
  if (!canonicalMime) {
    throw new Error("无法识别参考图格式，请使用 PNG / JPEG / WebP 图片");
  }

  const rawDataUrl = await readFileAsDataUrl(file, canonicalMime);
  const rawBytes = estimateBase64DataUrlBytes(rawDataUrl);
  const img = await loadHtmlImage(rawDataUrl);

  if (img && img.naturalWidth > 0 && img.naturalHeight > 0) {
    const maxEdge = Math.max(img.naturalWidth, img.naturalHeight);
    const needsResize = maxEdge > MAX_FRAME_EDGE_PX;
    const needsCompress = rawBytes > SOFT_COMPRESS_BYTES;
    if (needsResize || needsCompress) {
      const ratio = needsResize ? MAX_FRAME_EDGE_PX / maxEdge : 1;
      const targetW = Math.max(1, Math.round(img.naturalWidth * ratio));
      const targetH = Math.max(1, Math.round(img.naturalHeight * ratio));
      const compressed = renderCompressedDataUrl(img, targetW, targetH, canonicalMime);
      if (compressed && compressed.bytes <= MAX_FRAME_BYTES) {
        return {
          dataUrl: compressed.dataUrl,
          name: file.name || "参考图",
          width: compressed.width,
          height: compressed.height,
          bytes: compressed.bytes,
          compressed: true
        };
      }
      throw new Error("参考图压缩后仍超过 10 MiB 安全上限，请换用更小分辨率图片");
    }
    if (rawBytes > MAX_FRAME_BYTES) {
      throw new Error("参考图体积超过 10 MiB 安全上限，请压缩后再上传");
    }
    return {
      dataUrl: rawDataUrl,
      name: file.name || "参考图",
      width: img.naturalWidth,
      height: img.naturalHeight,
      bytes: rawBytes,
      compressed: false
    };
  }

  if (rawBytes > MAX_FRAME_BYTES) {
    throw new Error("参考图体积超过 10 MiB 安全上限，请压缩后再上传");
  }
  return {
    dataUrl: rawDataUrl,
    name: file.name || "参考图",
    width: 0,
    height: 0,
    bytes: rawBytes,
    compressed: false
  };
}

async function applyFrameImage(slot: "first" | "last", file?: File | null): Promise<void> {
  imageError.value = "";
  if (!file) return;
  if (slot === "first" && !videoCaps.value.supportsFirstFrame) {
    imageError.value = "当前模型为纯文生视频，不支持首帧参考图输入";
    return;
  }
  if (slot === "last" && !videoCaps.value.supportsLastFrame) {
    imageError.value = "当前模型不支持尾帧参考图输入";
    return;
  }
  const token = ++frameLoadSeq[slot];
  try {
    const processed = await processFrameImageFile(file);
    if (isUnmounted || frameLoadSeq[slot] !== token) return;
    if (slot === "first" && !videoCaps.value.supportsFirstFrame) return;
    if (slot === "last" && !videoCaps.value.supportsLastFrame) return;
    if (slot === "first") {
      firstFrameImage.value = processed;
    } else {
      lastFrameImage.value = processed;
    }
    if (processed.compressed) {
      ui.notify(
        "info",
        `已自动缩放并压缩${slot === "first" ? "首帧" : "尾帧"}参考图`,
        `${processed.width}×${processed.height} · ${formatBytes(processed.bytes)}`
      );
    }
  } catch (err) {
    if (isUnmounted || frameLoadSeq[slot] !== token) return;
    imageError.value = err instanceof Error ? err.message : "参考图处理失败，请重试";
    if (slot === "first" && firstFrameInputRef.value) firstFrameInputRef.value.value = "";
    if (slot === "last" && lastFrameInputRef.value) lastFrameInputRef.value.value = "";
  }
}

function chooseFrameFile(slot: "first" | "last", ev: Event): void {
  const input = ev.target as HTMLInputElement;
  const selected = input.files?.[0];
  input.value = "";
  if (selected) void applyFrameImage(slot, selected);
}

function clearFrameImage(slot: "first" | "last"): void {
  frameLoadSeq[slot] += 1;
  imageError.value = "";
  if (slot === "first") {
    firstFrameImage.value = null;
    if (firstFrameInputRef.value) firstFrameInputRef.value.value = "";
  } else {
    lastFrameImage.value = null;
    if (lastFrameInputRef.value) lastFrameInputRef.value.value = "";
  }
}

function swapFrameImages(): void {
  if (!videoCaps.value.supportsLastFrame) return;
  if (!firstFrameImage.value && !lastFrameImage.value) return;
  frameLoadSeq.first += 1;
  frameLoadSeq.last += 1;
  imageError.value = "";
  const prevFirst = firstFrameImage.value;
  firstFrameImage.value = lastFrameImage.value;
  lastFrameImage.value = prevFirst;
  ui.notify("info", "已互换首帧与尾帧参考图");
}

function handleFrameDrop(slot: "first" | "last", ev: DragEvent): void {
  activeDropSlot.value = null;
  const dropped = ev.dataTransfer?.files?.[0];
  if (dropped) void applyFrameImage(slot, dropped);
}

function handleFrameDragLeave(slot: "first" | "last"): void {
  if (activeDropSlot.value === slot) activeDropSlot.value = null;
}

function handlePasteImage(ev: ClipboardEvent): void {
  if (!videoCaps.value.supportsFirstFrame) return;
  const dt = ev.clipboardData;
  if (!dt) return;
  let pastedFile: File | null = null;
  if (dt.files && dt.files.length > 0) {
    for (const f of Array.from(dt.files)) {
      if ((f.type || "").toLowerCase().startsWith("image/") || ALLOWED_IMAGE_EXT_RE.test(f.name || "")) {
        pastedFile = f;
        break;
      }
    }
  }
  if (!pastedFile && dt.items) {
    for (const item of Array.from(dt.items)) {
      if (item.kind === "file" && (item.type || "").toLowerCase().startsWith("image/")) {
        pastedFile = item.getAsFile();
        if (pastedFile) break;
      }
    }
  }
  if (!pastedFile) return;
  ev.preventDefault();
  const targetSlot: "first" | "last" =
    firstFrameImage.value && videoCaps.value.supportsLastFrame && !lastFrameImage.value ? "last" : "first";
  void applyFrameImage(targetSlot, pastedFile);
}

watch(
  () => props.prefillPrompt?.id,
  () => {
    const p = props.prefillPrompt;
    if (!p) return;
    if (p.text) {
      promptText.value = p.text;
    }
    if (p.params) {
      const fr = Number(p.params.frames);
      const roundedFrames = Number.isFinite(fr) && fr > 0 ? Math.round(fr) : null;
      frames.value = roundedFrames !== null && isMiniMaxH3.value ? Math.max(124, roundedFrames) : roundedFrames;
      const f = Number(p.params.fps);
      fps.value = Number.isFinite(f) && f >= 1 && f <= 120 ? Math.round(f) : null;
      const st = Number(p.params.steps);
      const roundedSteps = Number.isFinite(st) ? Math.round(st) : NaN;
      steps.value = Number.isFinite(roundedSteps) && roundedSteps >= minSteps.value && roundedSteps <= 200 ? roundedSteps : "";
      const rawRes = typeof p.params.resolution === "string" ? p.params.resolution.trim().toLowerCase() : "";
      resolution.value =
        BASE_RESOLUTION_OPTIONS.some((o) => o.value === rawRes) || RESOLUTION_PATTERN.test(rawRes) ? rawRes : "";
      if (videoCaps.value.builtinPromptRewrite) {
        enhancePromptEnabled.value = p.params.enhance_prompt !== false;
      }
    }
  },
  { immediate: true }
);

watch(
  () => [props.apiKey, props.model] as const,
  () => {
    errorGuide.value = null;
    errorText.value = "";
    imageError.value = "";
  }
);

watch(
  () => props.model,
  (next, prev) => {
    if (prev && prev.trim() && next !== prev && (abortCtrl || (loading.value && activeJobId.value))) {
      cancelGenerate();
    }
  }
);

watch(
  () => [videoCaps.value.supportsFirstFrame, videoCaps.value.supportsLastFrame] as const,
  ([canFirst, canLast]) => {
    if (!canFirst && (firstFrameImage.value || lastFrameImage.value)) {
      frameLoadSeq.first += 1;
      frameLoadSeq.last += 1;
      firstFrameImage.value = null;
      lastFrameImage.value = null;
      if (firstFrameInputRef.value) firstFrameInputRef.value.value = "";
      if (lastFrameInputRef.value) lastFrameInputRef.value.value = "";
      imageError.value = "";
      ui.notify("info", "当前模型为纯文生视频，已自动清空不兼容的参考图");
    } else if (!canLast && lastFrameImage.value) {
      frameLoadSeq.last += 1;
      lastFrameImage.value = null;
      if (lastFrameInputRef.value) lastFrameInputRef.value.value = "";
      imageError.value = "";
      ui.notify("info", "当前模型不支持尾帧参考图，已自动清空尾帧图片");
    }
  }
);

watch(isMiniMaxH3, (isH3) => {
  if (isH3 && frames.value !== null && frames.value < 124) {
    frames.value = 124;
  }
});

function revokeVideo(v: VideoOutputItem): void {
  if (v.isBlob && v.url) URL.revokeObjectURL(v.url);
}

function pushVideoWithCap(item: VideoOutputItem): void {
  if (isUnmounted) {
    revokeVideo(item);
    return;
  }
  const combined = [item, ...videos.value];
  const kept = combined.slice(0, MAX_VIDEOS);
  const evicted = combined.slice(MAX_VIDEOS);
  for (const old of evicted) revokeVideo(old);
  videos.value = kept;
}

function removeVideo(id: string): void {
  const target = videos.value.find((v) => v.id === id);
  if (target) revokeVideo(target);
  videos.value = videos.value.filter((v) => v.id !== id);
}

function clearVideos(): void {
  for (const v of videos.value) revokeVideo(v);
  videos.value = [];
  ui.notify("info", "已清空视频舞台并释放浏览器内存");
}

function resetNeutral(): void {
  frames.value = null;
  fps.value = null;
  steps.value = "";
  resolution.value = "";
  enhancePromptEnabled.value = true;
}

function reusePrompt(text: string): void {
  promptText.value = text;
  ui.notify("info", "已回填该视频提示词，可调整参数后再生成");
}

function handleErrorAction(): void {
  const act = errorGuide.value?.action;
  if (act === "issue_key") emit("request-quick-key");
  else if (act === "change_key") emit("open-key-editor");
  else if (act === "deploy_model") emit("go-deploy");
  else if (act === "retry") void generateVideo();
}

function startTimer(baseSec = 0): void {
  elapsedSec.value = Math.max(0, Math.round(baseSec));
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

function resetJobProgress(): void {
  activeJobId.value = "";
  jobStatusText.value = "";
  jobProgress.value = null;
  jobQueuePos.value = null;
}

function clearRecoverableJob(): void {
  recoverableJob.value = null;
  pollExhaustedNotice.value = "";
}

function applyJobSnapshot(snap: VideoJobSnapshot): void {
  const st = (snap.status || "").trim().toLowerCase();
  const stage = (snap.stage || "").trim();
  const prog = typeof snap.progress === "number" && Number.isFinite(snap.progress)
    ? Math.max(0, Math.min(100, Math.round(snap.progress)))
    : null;
  const qpos = typeof snap.queue_position === "number" && Number.isFinite(snap.queue_position) && snap.queue_position > 0
    ? Math.round(snap.queue_position)
    : null;
  jobProgress.value = prog;
  jobQueuePos.value = qpos;
  if (st === "queued" || st === "pending") {
    jobStatusText.value = qpos ? `队列排队中（第 ${qpos} 位）` : "队列排队等待显卡调度";
  } else if (st === "cancelling") {
    jobStatusText.value = "正在通知远端显卡中止推理...";
  } else if (st === "running" || st === "processing" || st === "in_progress") {
    const stageDesc = stage || "显卡逐帧渲染中";
    jobStatusText.value = prog !== null ? `${stageDesc} · ${prog}%` : stageDesc;
  } else if (st === "completed") {
    jobStatusText.value = "渲染完成，正在加载视频流";
  } else if (stage) {
    jobStatusText.value = stage;
  }
}

function resolvePlayableVideoUrl(rawUrl: string): string {
  const clean = rawUrl.trim();
  if (!clean) return "";
  if (SAFE_VIDEO_FILE_PATH_RE.test(clean)) {
    return resolveApiUrl(clean);
  }
  if (isSafeHttpUrl(clean)) {
    return clean;
  }
  return "";
}

function extractPromptRewriteInfo(
  source: {
    original_prompt?: string;
    enhanced_prompt?: string;
    prompt_rewrite_mode?: string;
    data?: VideoResultEntry[];
    result?: {
      original_prompt?: string;
      enhanced_prompt?: string;
      prompt_rewrite_mode?: string;
      data?: VideoResultEntry[];
    } | null;
  },
  fallbackPrompt: string
): {
  originalPrompt?: string;
  enhancedPrompt?: string;
  promptRewriteMode?: string;
} {
  const firstEntry = source.result?.data?.[0] || source.data?.[0];
  const rawOriginal = (
    source.original_prompt ||
    source.result?.original_prompt ||
    firstEntry?.original_prompt ||
    ""
  ).trim();
  const rawEnhanced = (
    source.enhanced_prompt ||
    source.result?.enhanced_prompt ||
    firstEntry?.enhanced_prompt ||
    ""
  ).trim();
  const rawMode = (
    source.prompt_rewrite_mode ||
    source.result?.prompt_rewrite_mode ||
    firstEntry?.prompt_rewrite_mode ||
    ""
  ).trim();
  if (!rawEnhanced && !rawMode) return {};
  return {
    originalPrompt: rawOriginal || fallbackPrompt,
    enhancedPrompt: rawEnhanced || undefined,
    promptRewriteMode: rawMode || undefined
  };
}

function extractVideoOutputFromSnapshot(snap: VideoJobSnapshot): {
  videoUrl: string;
  isBlob: boolean;
  entry?: VideoResultEntry;
  format: SafeVideoFormatInfo | null;
} | null {
  const firstEntry = snap.result?.data?.[0] || snap.data?.[0];
  const declaredMime = firstEntry?.mime_type?.trim();
  if (declaredMime && !isSafeMediaMime(declaredMime, "video")) {
    throw new Error("服务端返回的视频媒体类型不受支持，已安全拦截");
  }
  const rawDirect =
    snap.video_url ||
    snap.result?.video_url ||
    firstEntry?.url ||
    snap.result?.url ||
    snap.url ||
    "";
  if (rawDirect.trim()) {
    if (/^data:/i.test(rawDirect.trim())) {
      const format = resolveSafeVideoFormat({ mimeType: declaredMime, b64: rawDirect, url: rawDirect });
      if (!format) {
        throw new Error("无法识别服务端返回的视频容器格式（仅支持 MP4 / WebM / Ogg），已安全拦截");
      }
      return {
        videoUrl: decodeBase64ToBlobUrl(rawDirect, format.mime, "video"),
        isBlob: true,
        entry: firstEntry,
        format
      };
    }
    const safeUrl = resolvePlayableVideoUrl(rawDirect);
    if (!safeUrl) {
      throw new Error("服务端返回的视频地址协议不受支持，已安全拦截");
    }
    const format = resolveSafeVideoFormat({ mimeType: declaredMime, url: rawDirect });
    return { videoUrl: safeUrl, isBlob: false, entry: firstEntry, format };
  }
  if (firstEntry?.b64_json) {
    const format = resolveSafeVideoFormat({ mimeType: declaredMime, b64: firstEntry.b64_json });
    if (!format) {
      throw new Error("无法识别服务端返回的视频容器格式（仅支持 MP4 / WebM / Ogg），已安全拦截");
    }
    return {
      videoUrl: decodeBase64ToBlobUrl(firstEntry.b64_json, format.mime, "video"),
      isBlob: true,
      entry: firstEntry,
      format
    };
  }
  return null;
}

async function cancelRemoteVideoJob(jobId: string): Promise<void> {
  const key = props.apiKey.trim();
  if (!jobId || !key) return;
  try {
    await modelFetch(
      resolveApiUrl(`/v1/videos/jobs/${encodeURIComponent(jobId)}/cancel`),
      {
        method: "POST",
        headers: { Authorization: `Bearer ${key}` }
      },
      15_000
    );
  } catch {
    // 远端取消兜底静默，避免网络波动阻塞界面恢复
  }
}

function cancelGenerate(): void {
  const jobId = activeJobId.value || recoverableJob.value?.jobId || "";
  clearRecoverableJob();
  resetJobProgress();
  if (jobId) {
    void cancelRemoteVideoJob(jobId);
  }
  if (abortCtrl) {
    abortCtrl.abort();
    abortCtrl = null;
    if (!isUnmounted) {
      ui.notify("info", jobId ? "已通知远端显卡中止视频渲染任务" : "已中止视频生成等待");
    }
  } else if (jobId && !isUnmounted) {
    ui.notify("info", "已通知远端显卡中止视频渲染任务");
  }
  stopTimer();
  loading.value = false;
}

async function subscribeVideoJobEvents(
  eventsPath: string,
  authHeader: string,
  signal: AbortSignal
): Promise<VideoJobSnapshot | null> {
  try {
    const sseRes = await modelFetch(
      resolveApiUrl(eventsPath),
      {
        method: "GET",
        headers: {
          Accept: "text/event-stream",
          Authorization: authHeader
        },
        signal
      },
      20 * 60_000
    );
    if (!sseRes.ok || !sseRes.body || typeof sseRes.body.getReader !== "function") {
      return null;
    }
    const reader = sseRes.body.getReader();
    const decoder = new TextDecoder("utf-8");
    let buffer = "";
    let latest: VideoJobSnapshot | null = null;
    const consumeLines = (lines: string[]): VideoJobSnapshot | null => {
      for (const rawLine of lines) {
        const line = rawLine.trim();
        if (!line.startsWith("data:")) continue;
        const payload = line.slice(5).trim();
        if (!payload || payload === "[DONE]") continue;
        try {
          const snap = JSON.parse(payload) as VideoJobSnapshot;
          latest = snap;
          applyJobSnapshot(snap);
          if (VIDEO_JOB_TERMINAL_STATES.has((snap.status || "").trim().toLowerCase())) {
            return snap;
          }
        } catch {
          /* 忽略非 JSON 心跳数据帧 */
        }
      }
      return null;
    };
    while (true) {
      const { value, done } = await reader.read();
      if (done) break;
      if (signal.aborted || isUnmounted) return latest;
      buffer += decoder.decode(value, { stream: true });
      const lines = buffer.split(/\r?\n/);
      buffer = lines.pop() ?? "";
      const terminalSnap = consumeLines(lines);
      if (terminalSnap) {
        try {
          await reader.cancel();
        } catch {
          /* 忽略流关闭异常 */
        }
        return terminalSnap;
      }
    }
    buffer += decoder.decode();
    if (buffer.trim()) {
      const terminalSnap = consumeLines(buffer.split(/\r?\n/));
      if (terminalSnap) return terminalSnap;
    }
    return latest;
  } catch (err) {
    if (signal.aborted) throw err;
    return null;
  }
}

async function pollVideoJobUntilTerminal(
  statusPath: string,
  authHeader: string,
  signal: AbortSignal
): Promise<VideoJobSnapshot> {
  let lastSnap: VideoJobSnapshot | null = null;
  for (let round = 0; round < MAX_VIDEO_POLL_ROUNDS; round += 1) {
    if (signal.aborted || isUnmounted) {
      throw new DOMException("已中止轮询", "AbortError");
    }
    const res = await modelFetch(
      resolveApiUrl(statusPath),
      {
        method: "GET",
        headers: { Authorization: authHeader },
        signal
      },
      30_000
    );
    if (!res.ok) {
      const rawErr = await res.text();
      let parsedErr: Record<string, unknown> | null = null;
      try {
        parsedErr = JSON.parse(rawErr) as Record<string, unknown>;
      } catch {
        parsedErr = null;
      }
      throw new Error(translateHttpError(res.status, parsedErr, rawErr, statusPath));
    }
    const snap = (await res.json()) as VideoJobSnapshot;
    lastSnap = snap;
    applyJobSnapshot(snap);
    if (VIDEO_JOB_TERMINAL_STATES.has((snap.status || "").trim().toLowerCase())) {
      return snap;
    }
    await new Promise<void>((resolve, reject) => {
      const timer = setTimeout(() => {
        signal.removeEventListener("abort", onAbort);
        resolve();
      }, 1500);
      const onAbort = () => {
        clearTimeout(timer);
        reject(new DOMException("已中止轮询", "AbortError"));
      };
      signal.addEventListener("abort", onAbort, { once: true });
    });
  }
  // 轮询上限到达但远端未进入终态时，原样保留最新非终态快照，绝不伪造 completed 或 failed
  return lastSnap || { status: "running", stage: "远端任务仍在处理中" };
}

function finalizeAsyncVideoJob(
  snap: VideoJobSnapshot,
  ctx: {
    jobId: string;
    statusPath: string;
    eventsPath: string;
    model: string;
    prompt: string;
    simulated: boolean;
    hasFirstFrame: boolean;
    hasLastFrame: boolean;
    archiveParams: Record<string, unknown>;
    nodeId?: string;
  }
): { keepPending: boolean } {
  const finalState = (snap.status || "").trim().toLowerCase();
  if (finalState === "cancelled") {
    clearRecoverableJob();
    ui.notify("info", "远端视频渲染任务已取消");
    return { keepPending: false };
  }
  if (finalState === "failed" || finalState === "uncertain") {
    clearRecoverableJob();
    throw new Error(snap.error || snap.message || "远端视频渲染失败，请稍后重试");
  }
  if (finalState !== "completed") {
    if (ctx.jobId) activeJobId.value = ctx.jobId;
    const progSuffix = jobProgress.value !== null ? `（当前进度 ${jobProgress.value}%）` : "";
    const statusLabel = finalState === "queued" || finalState === "pending" ? "排队中" : "处理中";
    recoverableJob.value = {
      ...ctx,
      nodeId: snap.node_id || ctx.nodeId,
      lastStatus: finalState || "running",
      lastStage: (snap.stage || "").trim(),
      lastProgress: jobProgress.value,
      lastQueuePos: jobQueuePos.value,
      elapsedBaseSec: elapsedSec.value
    };
    jobStatusText.value = `本地轮询已达上限，远端任务仍在${statusLabel}${progSuffix}`;
    pollExhaustedNotice.value = `本地轮询已达上限，远端视频任务仍在${statusLabel}（未中断）${progSuffix}，已保留任务编号，可继续轮询或刷新进度，无需重新提交。`;
    ui.notify(
      "info",
      "本地轮询已达上限，远端视频任务仍在处理中（未中断）",
      ctx.jobId ? `任务编号：${ctx.jobId}，可点击「继续轮询 / 刷新进度」恢复查询` : "可稍后继续查询进度"
    );
    return { keepPending: true };
  }

  clearRecoverableJob();
  const media = extractVideoOutputFromSnapshot(snap);
  if (!media) {
    throw new Error("异步视频任务已完成，但未返回有效的视频文件链接或视频数据");
  }
  const rewriteInfo = extractPromptRewriteInfo(snap, ctx.prompt);
  const formatLabel = media.format?.label || "视频";
  const resultLabel = ctx.simulated
    ? "演练样片（未调用真实模型）"
    : media.isBlob
      ? `生成 ${formatLabel} 异步成片`
      : `直链 ${formatLabel} 异步成片`;
  const meta = ctx.simulated
    ? `${resultLabel} · 耗时 ${elapsedSec.value} 秒`
    : `${media.entry?.frames ? `${media.entry.frames} 帧 · ` : ""}${media.entry?.fps ? `${media.entry.fps} 帧/秒 · ` : ""}${media.isBlob ? formatLabel : `直链 ${formatLabel}`} · 耗时 ${elapsedSec.value} 秒`;
  pushVideoWithCap({
    id: `vid-${Date.now()}`,
    url: media.videoUrl,
    isBlob: media.isBlob,
    ext: media.format?.ext,
    mimeType: media.format?.mime,
    formatLabel: media.format?.label,
    model: ctx.model,
    prompt: ctx.prompt,
    ...rewriteInfo,
    hasFirstFrame: ctx.hasFirstFrame,
    hasLastFrame: ctx.hasLastFrame,
    meta,
    taskId: ctx.jobId || undefined
  });
  ui.notify("success", ctx.simulated ? "已取得演练样片" : "视频渲染完成", meta);
  emit("archive", {
    model: ctx.model,
    nodeId: snap.node_id || ctx.nodeId,
    prompt: ctx.prompt,
    outputText: ctx.simulated ? meta : `${resultLabel}（${meta}）`,
    params: {
      ...ctx.archiveParams,
      ...(ctx.simulated ? { mode: "simulation" } : {})
    }
  });
  return { keepPending: false };
}

async function resumePendingVideoJob(): Promise<void> {
  const pending = recoverableJob.value;
  if (!pending || loading.value) return;
  errorGuide.value = null;
  if (!props.apiKey.trim()) {
    errorText.value = "当前尚未配置统一网关接口密钥，点击右侧即可一键签发会话密钥。";
    errorGuide.value = {
      kind: "missing_key",
      hint: "签发后自动保存在当前标签页会话内，随后可继续查询原异步视频任务，无需重新提交。",
      action: "issue_key",
      actionLabel: "一键签发临时密钥"
    };
    return;
  }

  loading.value = true;
  errorText.value = "";
  pollExhaustedNotice.value = "";
  activeJobId.value = pending.jobId;
  jobStatusText.value = "正在恢复查询远端视频任务进度...";
  jobProgress.value = pending.lastProgress;
  jobQueuePos.value = pending.lastQueuePos;
  startTimer(pending.elapsedBaseSec);
  const controller = new AbortController();
  abortCtrl = controller;
  let keepPending = true;
  let lastHttpStatus = 0;

  try {
    const authHeader = `Bearer ${props.apiKey.trim()}`;
    let snap: VideoJobSnapshot | null = pending.eventsPath
      ? await subscribeVideoJobEvents(pending.eventsPath, authHeader, controller.signal)
      : null;
    if (isUnmounted || controller.signal.aborted) return;
    if ((!snap || !VIDEO_JOB_TERMINAL_STATES.has((snap.status || "").trim().toLowerCase())) && pending.statusPath) {
      snap = await pollVideoJobUntilTerminal(pending.statusPath, authHeader, controller.signal);
      if (isUnmounted || controller.signal.aborted) return;
    }
    if (!snap) {
      snap = { status: pending.lastStatus || "running", stage: pending.lastStage, progress: pending.lastProgress ?? undefined };
    }
    const outcome = finalizeAsyncVideoJob(snap, pending);
    keepPending = outcome.keepPending;
  } catch (err) {
    if (isUnmounted || controller.signal.aborted) return;
    if (err instanceof DOMException && err.name === "AbortError") {
      ui.notify("info", "已中止视频进度查询等待");
      keepPending = false;
    } else {
      const msg = translateNetworkError(err);
      errorText.value = msg;
      errorGuide.value = classifyPlaygroundError(lastHttpStatus, msg);
      // 仅在已知任务因非终态查询失败时保留任务编号，避免误丢任务或重复提交
      if (recoverableJob.value) {
        recoverableJob.value = { ...recoverableJob.value, elapsedBaseSec: elapsedSec.value };
        keepPending = true;
      } else {
        keepPending = false;
      }
    }
  } finally {
    if (abortCtrl === controller) {
      stopTimer();
      if (!keepPending) {
        resetJobProgress();
      }
      abortCtrl = null;
      loading.value = false;
    }
  }
}

function formatFrameSourceTag(v: VideoOutputItem): string {
  if (v.hasFirstFrame && v.hasLastFrame) return "首尾帧过渡";
  if (v.hasFirstFrame) return "首帧图生";
  if (v.hasLastFrame) return "尾帧图生";
  return "";
}

async function generateVideo(): Promise<void> {
  const prompt = promptText.value.trim();
  const model = props.model.trim();
  if (!prompt || loading.value) return;
  errorGuide.value = null;
  if (!model) {
    errorText.value = "请先在上方选择或输入在线视频生成模型标识";
    errorGuide.value = {
      kind: "no_model",
      hint: "当前未选定在线视频模型，可从顶部切换或前往模型广场部署视频模型。",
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

  const requestedSteps = steps.value === "" ? undefined : steps.value;
  if (
    requestedSteps !== undefined &&
    (!Number.isInteger(requestedSteps) || requestedSteps < minSteps.value || requestedSteps > 200)
  ) {
    errorText.value = `去噪步数须为 ${minSteps.value} 到 200 之间的整数，留空将遵循模型/热调最优默认。`;
    return;
  }

  const caps = videoCaps.value;
  const firstFrameUrl = caps.supportsFirstFrame ? firstFrameImage.value?.dataUrl || "" : "";
  const lastFrameUrl = caps.supportsLastFrame ? lastFrameImage.value?.dataUrl || "" : "";
  const hasFirstFrame = Boolean(firstFrameUrl);
  const hasLastFrame = Boolean(lastFrameUrl);
  // 内置改写开关：支持改写且关闭时显式传 enhance_prompt: false；开启时省略交由后端自动判定中文改写；不支持改写模型严禁携带该字段
  const explicitEnhanceFalse = caps.builtinPromptRewrite && !enhancePromptEnabled.value;

  loading.value = true;
  errorText.value = "";
  clearRecoverableJob();
  resetJobProgress();
  jobStatusText.value = "正在提交视频渲染任务...";
  startTimer();
  const controller = new AbortController();
  abortCtrl = controller;
  let lastHttpStatus = 0;
  let keepPending = false;
  let submittedJobContext: RecoverableVideoJob | null = null;

  try {
    const requestedFrames = frames.value !== null && isMiniMaxH3.value ? Math.max(124, frames.value) : frames.value;
    const samplingParams = {
      ...(requestedFrames !== null ? { frames: requestedFrames } : {}),
      ...(fps.value !== null ? { fps: fps.value } : {}),
      ...(requestedSteps !== undefined ? { steps: requestedSteps } : {}),
      ...(resolution.value ? { resolution: resolution.value } : {})
    };
    // 归档参数与发包载荷物理隔离：严禁把参考图 Base64 写入 archive 事件
    const archiveParams: Record<string, unknown> = {
      ...samplingParams,
      ...(hasFirstFrame ? { has_first_frame: true } : {}),
      ...(hasLastFrame ? { has_last_frame: true } : {}),
      ...(explicitEnhanceFalse ? { enhance_prompt: false } : {})
    };
    const requestPayload: Record<string, unknown> = {
      model,
      prompt,
      ...samplingParams,
      ...(samplingParams.frames !== undefined ? { num_frames: samplingParams.frames } : {}),
      ...(hasFirstFrame ? { image_url: firstFrameUrl } : {}),
      ...(hasLastFrame ? { last_image_url: lastFrameUrl } : {}),
      ...(explicitEnhanceFalse ? { enhance_prompt: false } : {})
    };
    const authHeader = `Bearer ${props.apiKey.trim()}`;
    const pinnedDeploymentId = (props.deploymentId || "").trim();
    const requestHeaders: Record<string, string> = {
      "Content-Type": "application/json",
      Authorization: authHeader
    };
    if (pinnedDeploymentId) {
      requestHeaders["X-Nexus-Deployment-ID"] = pinnedDeploymentId;
    }
    const reqBody = JSON.stringify(requestPayload);

    // 优先对接新异步视频队列 POST /v1/videos/jobs；遇旧后端 404/405/501 自动平滑回退同步接口
    const jobRes = await modelFetch(
      resolveApiUrl("/v1/videos/jobs"),
      {
        method: "POST",
        headers: requestHeaders,
        body: reqBody,
        signal: controller.signal
      },
      2 * 60_000
    );

    if (jobRes.status !== 404 && jobRes.status !== 405 && jobRes.status !== 501) {
      lastHttpStatus = jobRes.status;
      const simulatedJob = jobRes.headers.get("X-Nexus-Mode") === "simulation";
      const rawJob = await jobRes.text();
      if (isUnmounted || controller.signal.aborted) return;
      if (!jobRes.ok) {
        let parsedErr: Record<string, unknown> | null = null;
        try {
          parsedErr = JSON.parse(rawJob) as Record<string, unknown>;
        } catch {
          parsedErr = null;
        }
        throw new Error(translateHttpError(jobRes.status, parsedErr, rawJob, "/v1/videos/jobs"));
      }
      let snap = JSON.parse(rawJob) as VideoJobSnapshot;
      const jobId = (snap.job_id || snap.id || "").trim();
      if (jobId) activeJobId.value = jobId;
      applyJobSnapshot(snap);

      const statusPath = (snap.status_url || (jobId ? `/v1/videos/jobs/${encodeURIComponent(jobId)}` : "")).trim();
      const eventsPath = (snap.events_url || (jobId ? `/v1/videos/jobs/${encodeURIComponent(jobId)}/events` : "")).trim();
      const jobCtx = {
        jobId,
        statusPath,
        eventsPath,
        model,
        prompt,
        simulated: simulatedJob,
        hasFirstFrame,
        hasLastFrame,
        archiveParams,
        nodeId: snap.node_id || archiveNodeId(jobRes)
      };
      if (jobId) {
        submittedJobContext = {
          ...jobCtx,
          lastStatus: (snap.status || "").trim().toLowerCase() || "queued",
          lastStage: (snap.stage || "").trim(),
          lastProgress: jobProgress.value,
          lastQueuePos: jobQueuePos.value,
          elapsedBaseSec: elapsedSec.value
        };
      }
      const initialState = (snap.status || "").trim().toLowerCase();
      if (jobId && !VIDEO_JOB_TERMINAL_STATES.has(initialState)) {
        const sseSnap = eventsPath ? await subscribeVideoJobEvents(eventsPath, authHeader, controller.signal) : null;
        if (isUnmounted || controller.signal.aborted) return;
        if (sseSnap) snap = sseSnap;
        if (!VIDEO_JOB_TERMINAL_STATES.has((snap.status || "").trim().toLowerCase()) && statusPath) {
          snap = await pollVideoJobUntilTerminal(statusPath, authHeader, controller.signal);
          if (isUnmounted || controller.signal.aborted) return;
        }
      }

      if (VIDEO_JOB_TERMINAL_STATES.has((snap.status || "").trim().toLowerCase())) {
        submittedJobContext = null;
      }
      const outcome = finalizeAsyncVideoJob(snap, jobCtx);
      keepPending = outcome.keepPending;
      return;
    }

    // 兼容回退路径：旧后端尚无 /v1/videos/jobs 时平滑回退同步 /v1/videos/generations
    jobStatusText.value = "当前后端使用同步通道，正在渲染视频...";
    const res = await modelFetch(resolveApiUrl("/v1/videos/generations"), {
      method: "POST",
      headers: requestHeaders,
      body: reqBody,
      signal: controller.signal
    }, 20 * 60_000);

    lastHttpStatus = res.status;
    const contentType = (res.headers.get("content-type") || "").toLowerCase();
    const simulated = res.headers.get("X-Nexus-Mode") === "simulation";

    if (!res.ok) {
      const rawErr = await res.text();
      if (isUnmounted || controller.signal.aborted) return;
      let parsedErr: Record<string, unknown> | null = null;
      try {
        parsedErr = JSON.parse(rawErr) as Record<string, unknown>;
      } catch {
        parsedErr = null;
      }
      throw new Error(translateHttpError(res.status, parsedErr, rawErr, "/v1/videos/generations"));
    }

    // 路径一：上游直接返回裸视频流或二进制视频流（综合响应头与字节魔数识别真实容器，绝不强标 MP4）
    if (contentType.startsWith("video/") || contentType.includes("application/octet-stream")) {
      const rawBlob = await res.blob();
      if (isUnmounted || controller.signal.aborted) return;
      if (rawBlob.size === 0) throw new Error("服务端返回了空的视频二进制流");
      let rawBytes: Uint8Array | null = null;
      if (typeof rawBlob.arrayBuffer === "function") {
        rawBytes = new Uint8Array(await rawBlob.arrayBuffer());
        if (looksLikeMarkupBytes(rawBytes)) {
          throw new Error("服务端返回了不受支持的媒体类型，已安全拦截");
        }
      }
      const isOctetStream = contentType.includes("application/octet-stream");
      const detectedFormat = resolveSafeVideoFormat({
        mimeType: isOctetStream ? undefined : contentType,
        bytes: rawBytes
      });
      if (!detectedFormat) {
        throw new Error("无法识别服务端返回的视频容器格式（仅支持 MP4 / WebM / Ogg），已安全拦截");
      }
      const safeType = detectedFormat.mime;
      const ext = detectedFormat.ext;
      const blob = new Blob([rawBlob], { type: safeType });
      const videoUrl = URL.createObjectURL(blob);
      const resultLabel = simulated ? "演练样片（未调用真实模型）" : `直出 ${detectedFormat.label} 视频流`;
      const meta = `${resultLabel} · ${formatBytes(blob.size)} · 耗时 ${elapsedSec.value} 秒`;
      pushVideoWithCap({
        id: `vid-${Date.now()}`,
        url: videoUrl,
        isBlob: true,
        ext,
        mimeType: safeType,
        formatLabel: detectedFormat.label,
        model,
        prompt,
        hasFirstFrame,
        hasLastFrame,
        meta
      });
      ui.notify("success", simulated ? "已取得演练样片" : "视频渲染完成", meta);
      emit("archive", {
        model,
        nodeId: archiveNodeId(res),
        prompt,
        outputText: meta,
        params: {
          ...archiveParams,
          ...(simulated ? { mode: "simulation" } : {})
        }
      });
      return;
    }

    // 路径二：JSON 响应
    const raw = await res.text();
    if (isUnmounted || controller.signal.aborted) return;
    const parsed = JSON.parse(raw) as {
      id?: string;
      task_id?: string;
      status?: string;
      message?: string;
      url?: string;
      video_url?: string;
      original_prompt?: string;
      enhanced_prompt?: string;
      prompt_rewrite_mode?: string;
      data?: VideoResultEntry[];
    };

    const first = parsed.data?.[0];
    const directUrl = first?.url || parsed.video_url || parsed.url || "";
    const hasMedia = Boolean(first?.b64_json || directUrl);

    if (!hasMedia) {
      const asyncState = (parsed.status || "").toLowerCase();
      const hasAsyncState = ["queued", "pending", "processing", "running", "in_progress", "submitted"].includes(asyncState);
      if (hasAsyncState || Boolean(parsed.task_id)) {
        const taskId = parsed.task_id || parsed.id || "未知编号";
        const meta = `异步视频任务已受理（状态：${parsed.status || "处理中"} · 耗时 ${elapsedSec.value} 秒）`;
        pushVideoWithCap({
          id: `vid-task-${Date.now()}`,
          url: "",
          isBlob: false,
          model,
          prompt,
          hasFirstFrame,
          hasLastFrame,
          meta: parsed.message ? `${meta} · ${parsed.message}` : meta,
          asyncStatus: parsed.status || "处理中",
          taskId
        });
        ui.notify("info", "视频已进入异步渲染队列", `任务编号：${taskId}`);
        return;
      }
      throw new Error("服务端未返回有效视频流或异步任务回执");
    }

    let videoUrl = "";
    let isBlob = false;
    let videoFormat: SafeVideoFormatInfo | null = null;
    if (first?.b64_json) {
      const declaredMime = first.mime_type?.trim();
      if (declaredMime && !isSafeMediaMime(declaredMime, "video")) {
        throw new Error("服务端返回的视频媒体类型不受支持，已安全拦截");
      }
      videoFormat = resolveSafeVideoFormat({ mimeType: declaredMime, b64: first.b64_json });
      if (!videoFormat) {
        throw new Error("无法识别服务端返回的视频容器格式（仅支持 MP4 / WebM / Ogg），已安全拦截");
      }
      videoUrl = decodeBase64ToBlobUrl(first.b64_json, videoFormat.mime, "video");
      isBlob = true;
    } else if (/^data:/i.test(directUrl.trim())) {
      const declaredMime = first?.mime_type?.trim();
      if (declaredMime && !isSafeMediaMime(declaredMime, "video")) {
        throw new Error("服务端返回的视频媒体类型不受支持，已安全拦截");
      }
      videoFormat = resolveSafeVideoFormat({ mimeType: declaredMime, b64: directUrl, url: directUrl });
      if (!videoFormat) {
        throw new Error("无法识别服务端返回的视频容器格式（仅支持 MP4 / WebM / Ogg），已安全拦截");
      }
      videoUrl = decodeBase64ToBlobUrl(directUrl, videoFormat.mime, "video");
      isBlob = true;
    } else if (SAFE_VIDEO_FILE_PATH_RE.test(directUrl.trim())) {
      const declaredMime = first?.mime_type?.trim();
      if (declaredMime && !isSafeMediaMime(declaredMime, "video")) {
        throw new Error("服务端返回的视频媒体类型不受支持，已安全拦截");
      }
      videoFormat = resolveSafeVideoFormat({ mimeType: declaredMime, url: directUrl });
      videoUrl = resolveApiUrl(directUrl.trim());
    } else if (isSafeHttpUrl(directUrl)) {
      const declaredMime = first?.mime_type?.trim();
      if (declaredMime && !isSafeMediaMime(declaredMime, "video")) {
        throw new Error("服务端返回的视频媒体类型不受支持，已安全拦截");
      }
      videoFormat = resolveSafeVideoFormat({ mimeType: declaredMime, url: directUrl });
      videoUrl = directUrl.trim();
    } else {
      // 上游返回的地址会绑定到下载链接，非 http(s) 协议（如 javascript:、blob:）一律丢弃。
      throw new Error("服务端返回的视频地址协议不受支持，已拦截");
    }

    const rewriteInfo = extractPromptRewriteInfo(parsed, prompt);
    const formatLabel = videoFormat?.label || "视频";
    const resultLabel = simulated ? "演练样片（未调用真实模型）" : `生成 ${formatLabel} 视频`;
    const meta = simulated
      ? `${resultLabel} · 耗时 ${elapsedSec.value} 秒`
      : `${first?.frames ? `${first.frames} 帧 · ` : ""}${first?.fps ? `${first.fps} 帧/秒 · ` : ""}${videoFormat ? `${formatLabel} · ` : ""}耗时 ${elapsedSec.value} 秒`;
    pushVideoWithCap({
      id: `vid-${Date.now()}`,
      url: videoUrl,
      isBlob,
      ext: videoFormat?.ext,
      mimeType: videoFormat?.mime,
      formatLabel: videoFormat?.label,
      model,
      prompt,
      ...rewriteInfo,
      hasFirstFrame,
      hasLastFrame,
      meta
    });
    ui.notify("success", simulated ? "已取得演练样片" : "视频渲染完成", meta);
    emit("archive", {
      model,
      nodeId: archiveNodeId(res),
      prompt,
      outputText: simulated ? meta : `${resultLabel}（${meta}）`,
      params: {
        ...archiveParams,
        ...(simulated ? { mode: "simulation" } : {})
      }
    });
  } catch (err) {
    if (isUnmounted || controller.signal.aborted) return;
    if (err instanceof DOMException && err.name === "AbortError") {
      ui.notify("info", "已中止视频生成等待");
    } else {
      const msg = translateNetworkError(err);
      errorText.value = msg;
      errorGuide.value = classifyPlaygroundError(lastHttpStatus, msg);
      // 异步建单已成功但中途遇到网络/状态查询波动（非远端终态失败）时，保留任务编号供继续查询，避免重复提交
      if (submittedJobContext && activeJobId.value) {
        recoverableJob.value = {
          ...submittedJobContext,
          lastProgress: jobProgress.value,
          lastQueuePos: jobQueuePos.value,
          elapsedBaseSec: elapsedSec.value
        };
        pollExhaustedNotice.value = "查询进度时连接中断，远端视频任务可能仍在处理中，已保留任务编号，可点击「继续轮询 / 刷新进度」恢复，无需重新提交。";
        keepPending = true;
      }
    }
  } finally {
    if (abortCtrl === controller) {
      stopTimer();
      if (!keepPending) {
        resetJobProgress();
      }
      abortCtrl = null;
      loading.value = false;
    }
  }
}

onBeforeUnmount(() => {
  isUnmounted = true;
  cancelGenerate();
  for (const v of videos.value) revokeVideo(v);
  videos.value = [];
});
const mediaElements = ref<HTMLMediaElement[]>([]);
onDeactivated(() => {
  for (const media of mediaElements.value) media.pause();
});
</script>

<template>
  <div class="media-workspace" data-mode="video">
    <div class="media-settings nexus-card" @paste="handlePasteImage">
      <div class="media-head">
        <span class="media-title"><ModelMark kind="video" />视频时长与采样参数</span>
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
          跟随模型/热调最优
        </span>
      </div>

      <div class="space-y-1.5">
        <span class="block text-nexus-muted">
          视频帧数
          <span
            class="ml-1"
            :class="isMiniMaxH3 ? 'text-amber-600 dark:text-amber-400' : 'text-sky-700 dark:text-sky-300'"
          >· {{ frameGridHint }}</span>
        </span>
        <div class="media-chips frame-count" role="group" aria-label="视频帧数">
          <button
            type="button"
            :aria-pressed="frames === null"
            @click="frames = null"
          >
            跟随默认
          </button>
          <button
            v-for="f in frameOptions"
            :key="f"
            type="button"
            :aria-pressed="frames === f"
            @click="frames = f"
          >
            {{ f }} 帧 (~{{ (f / (fps || 24)).toFixed(1) }}秒)
          </button>
        </div>
      </div>

      <div class="media-fields frames">
        <label class="space-y-1">
          <span class="text-nexus-muted">帧率</span>
          <select v-model="fps" class="nexus-select py-1.5 font-mono">
            <option :value="null">自动默认</option>
            <option v-for="opt in fpsOptions" :key="opt.value" :value="opt.value">{{ opt.label }}</option>
          </select>
        </label>
        <label class="space-y-1">
          <span class="text-nexus-muted">步数（{{ minSteps }}–200）</span>
          <input
            v-model.number="steps"
            type="number"
            :min="minSteps"
            max="200"
            placeholder="模型最优"
            class="nexus-input py-1.5 font-mono"
          />
        </label>
        <label class="space-y-1">
          <span class="text-nexus-muted">画幅</span>
          <select v-model="resolution" class="nexus-select py-1.5">
            <option value="">自动最优</option>
            <option v-for="opt in resolutionOptions" :key="opt.value" :value="opt.value">{{ opt.label }}</option>
          </select>
        </label>
      </div>

      <!-- 首帧 / 尾帧参考图输入区（按当前模型能力自动切换单槽/双槽/纯文生轻提示） -->
      <div v-if="videoCaps.supportsFirstFrame" class="space-y-2" data-testid="video-ref-section">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <div class="flex flex-wrap items-center gap-1.5">
            <span class="text-xs font-semibold text-nexus-secondary">
              {{ videoCaps.supportsLastFrame ? "首尾帧参考图（可选）" : "首帧参考图（可选）" }}
            </span>
            <span
              data-testid="video-mode-badge"
              class="rounded-full border border-amber-500/30 bg-amber-500/10 px-2 py-0.5 text-[10px] font-semibold text-amber-700 dark:text-amber-300"
            >
              {{ videoGenerationMode }}
            </span>
          </div>
          <button
            v-if="videoCaps.supportsLastFrame && (firstFrameImage || lastFrameImage)"
            type="button"
            class="inline-flex min-h-8 items-center gap-1 rounded-lg border border-nexus-border bg-nexus-elevated px-2 py-0.5 text-[11px] font-medium text-nexus-secondary hover:border-amber-500/45 hover:text-nexus-text"
            @click="swapFrameImages"
          >
            <ArrowLeftRight class="h-3 w-3" />
            互换首尾帧
          </button>
        </div>

        <div class="video-ref-grid" :class="{ dual: videoCaps.supportsLastFrame }">
          <!-- 首帧参考图槽位 -->
          <div
            class="video-frame-slot"
            :class="{ dragging: activeDropSlot === 'first', 'has-image': Boolean(firstFrameImage) }"
            data-testid="first-frame-slot"
            @dragover.prevent="activeDropSlot = 'first'"
            @dragleave="handleFrameDragLeave('first')"
            @drop.prevent="handleFrameDrop('first', $event)"
          >
            <input
              ref="firstFrameInputRef"
              type="file"
              accept="image/png,image/jpeg,image/webp"
              aria-label="选择首帧参考图"
              class="sr-only"
              @change="chooseFrameFile('first', $event)"
            />
            <div class="flex items-center justify-between gap-2">
              <span class="text-[11px] font-semibold text-nexus-text">首帧参考图</span>
              <button
                v-if="firstFrameImage"
                type="button"
                aria-label="清除首帧参考图"
                class="inline-flex min-h-7 items-center gap-0.5 rounded-md border border-nexus-border bg-nexus-surface px-1.5 py-0.5 text-[10px] text-nexus-muted hover:border-rose-500/45 hover:text-rose-600 dark:hover:text-rose-300"
                @click="clearFrameImage('first')"
              >
                <X class="h-3 w-3" />
                清除
              </button>
            </div>
            <template v-if="firstFrameImage">
              <img :src="firstFrameImage.dataUrl" alt="首帧参考图预览" class="video-frame-thumb" />
              <div class="flex flex-wrap items-center justify-between gap-1 text-[10px] text-nexus-muted">
                <span class="truncate font-mono" :title="firstFrameImage.name">
                  {{ firstFrameImage.width && firstFrameImage.height ? `${firstFrameImage.width}×${firstFrameImage.height}` : firstFrameImage.name }}
                </span>
                <span class="shrink-0 font-mono tabular-nums">
                  {{ formatBytes(firstFrameImage.bytes) }}{{ firstFrameImage.compressed ? " · 已压缩" : "" }}
                </span>
              </div>
            </template>
            <button
              v-else
              type="button"
              class="flex min-h-[5.5rem] w-full flex-col items-center justify-center gap-1 rounded-lg bg-nexus-surface/70 px-2 py-3 text-center text-[11px] text-nexus-secondary transition hover:bg-nexus-surface hover:text-nexus-text"
              @click="firstFrameInputRef?.click()"
            >
              <ImagePlus class="h-4 w-4 text-amber-600 dark:text-amber-400" />
              <span class="font-medium">点击选图 / 拖拽 / 粘贴</span>
              <span class="text-[10px] text-nexus-muted">支持 PNG / JPEG / WebP，自动缩至 ≤1920 像素</span>
            </button>
          </div>

          <!-- 尾帧参考图槽位（仅 MiniMax-H3 等支持尾帧模型展示） -->
          <div
            v-if="videoCaps.supportsLastFrame"
            class="video-frame-slot"
            :class="{ dragging: activeDropSlot === 'last', 'has-image': Boolean(lastFrameImage) }"
            data-testid="last-frame-slot"
            @dragover.prevent="activeDropSlot = 'last'"
            @dragleave="handleFrameDragLeave('last')"
            @drop.prevent="handleFrameDrop('last', $event)"
          >
            <input
              ref="lastFrameInputRef"
              type="file"
              accept="image/png,image/jpeg,image/webp"
              aria-label="选择尾帧参考图"
              class="sr-only"
              @change="chooseFrameFile('last', $event)"
            />
            <div class="flex items-center justify-between gap-2">
              <span class="text-[11px] font-semibold text-nexus-text">尾帧参考图（可选）</span>
              <button
                v-if="lastFrameImage"
                type="button"
                aria-label="清除尾帧参考图"
                class="inline-flex min-h-7 items-center gap-0.5 rounded-md border border-nexus-border bg-nexus-surface px-1.5 py-0.5 text-[10px] text-nexus-muted hover:border-rose-500/45 hover:text-rose-600 dark:hover:text-rose-300"
                @click="clearFrameImage('last')"
              >
                <X class="h-3 w-3" />
                清除
              </button>
            </div>
            <template v-if="lastFrameImage">
              <img :src="lastFrameImage.dataUrl" alt="尾帧参考图预览" class="video-frame-thumb" />
              <div class="flex flex-wrap items-center justify-between gap-1 text-[10px] text-nexus-muted">
                <span class="truncate font-mono" :title="lastFrameImage.name">
                  {{ lastFrameImage.width && lastFrameImage.height ? `${lastFrameImage.width}×${lastFrameImage.height}` : lastFrameImage.name }}
                </span>
                <span class="shrink-0 font-mono tabular-nums">
                  {{ formatBytes(lastFrameImage.bytes) }}{{ lastFrameImage.compressed ? " · 已压缩" : "" }}
                </span>
              </div>
            </template>
            <button
              v-else
              type="button"
              class="flex min-h-[5.5rem] w-full flex-col items-center justify-center gap-1 rounded-lg bg-nexus-surface/70 px-2 py-3 text-center text-[11px] text-nexus-secondary transition hover:bg-nexus-surface hover:text-nexus-text"
              @click="lastFrameInputRef?.click()"
            >
              <UploadCloud class="h-4 w-4 text-amber-600 dark:text-amber-400" />
              <span class="font-medium">添加尾帧实现首尾过渡</span>
              <span class="text-[10px] text-nexus-muted">支持单尾帧或首尾帧联合控制</span>
            </button>
          </div>
        </div>

        <p
          v-if="imageError"
          role="alert"
          class="rounded-lg border border-rose-500/35 bg-rose-500/10 px-2.5 py-1.5 text-[11px] text-rose-700 dark:text-rose-300"
        >
          {{ imageError }}
        </p>
      </div>
      <p
        v-else-if="props.model.trim()"
        role="note"
        data-testid="video-t2v-only-note"
        class="rounded-lg border border-nexus-border bg-nexus-bg/80 px-2.5 py-1.5 text-[11px] text-nexus-muted"
      >
        当前模型为纯文生视频，不支持参考图输入
      </p>

      <div class="space-y-1.5">
        <div class="prompt-title">
          <div class="flex flex-wrap items-center gap-1.5">
            <span class="font-medium text-nexus-text">画面与运镜描述</span>
            <span
              data-testid="video-lang-badge"
              class="rounded-full px-2 py-0.5 text-[10px] font-medium"
              :class="
                languageBadge.tone === 'rewrite'
                  ? 'border border-emerald-500/30 bg-emerald-500/12 text-emerald-700 dark:text-emerald-300'
                  : languageBadge.tone === 'native'
                  ? 'border border-sky-500/30 bg-sky-500/12 text-sky-700 dark:text-sky-300'
                  : 'border border-amber-500/35 bg-amber-500/12 text-amber-800 dark:text-amber-300'
              "
            >
              {{ languageBadge.label }}
            </span>
          </div>
          <div class="flex gap-1">
            <button
              v-for="sp in SAMPLE_PROMPTS"
              :key="sp.label"
              type="button"
              class="rounded-md border border-nexus-border bg-nexus-elevated px-2 py-0.5 text-[10px] text-nexus-muted hover:text-sky-500"
              @click="promptText = sp.text"
            >
              {{ sp.label }}
            </button>
          </div>
        </div>
        <textarea
          v-model="promptText"
          rows="4"
          placeholder="描述画面主体动作、镜头运镜与环境氛围（Ctrl+Enter 快捷生成）..."
          class="nexus-input studio-prompt"
          @keydown.ctrl.enter.prevent="void generateVideo()"
          @keydown.meta.enter.prevent="void generateVideo()"
        />

        <!-- 仅内置改写器模型展示智能改写中文提示词开关 -->
        <div
          v-if="videoCaps.builtinPromptRewrite"
          data-testid="video-rewrite-toggle-box"
          class="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-emerald-500/25 bg-emerald-500/8 px-3 py-2 text-[11px]"
        >
          <label class="inline-flex cursor-pointer items-center gap-2 font-medium text-nexus-text">
            <input
              v-model="enhancePromptEnabled"
              type="checkbox"
              aria-label="智能改写中文提示词"
              class="h-4 w-4 rounded border-nexus-border accent-emerald-600 focus:ring-emerald-500 dark:accent-emerald-400"
            />
            <span>智能改写中文提示词</span>
          </label>
          <span class="text-[10px] text-nexus-secondary">
            {{
              enhancePromptEnabled
                ? "检测到中文时自动原地转为结构化英文提示词（零额外显存）"
                : "已关闭自动改写，本次将按原提示词直出"
            }}
          </span>
        </div>

        <!-- 偏向英文提示词的模型检测到中文时给出温和非阻断提醒 -->
        <p
          v-if="showEnglishPromptNotice"
          role="note"
          data-testid="video-english-prompt-notice"
          class="rounded-lg border border-amber-500/30 bg-amber-500/10 px-2.5 py-1.5 text-[11px] text-amber-800 dark:text-amber-200"
        >
          当前模型更擅长理解英文提示词，中文输入仍可直接提交，若画面动作不够准确建议改用简明英文描述。
        </p>
      </div>

      <div v-if="loading" class="space-y-2 rounded-xl border border-sky-500/30 bg-sky-500/10 p-3 text-sky-800 dark:text-sky-200">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <span>
            {{ jobStatusText || "正在逐帧渲染视频" }}，已耗时 <strong class="font-mono">{{ elapsedSec }}</strong> 秒
          </span>
          <span v-if="activeJobId" class="font-mono text-[10px] opacity-80">任务 {{ activeJobId.slice(0, 12) }}</span>
        </div>
        <div v-if="jobProgress !== null" class="h-1.5 w-full overflow-hidden rounded-full bg-sky-500/20">
          <div
            class="h-full rounded-full bg-sky-600 transition-all duration-300 dark:bg-sky-400"
            :style="{ width: `${jobProgress}%` }"
          />
        </div>
      </div>

      <div
        v-if="!loading && recoverableJob"
        role="status"
        data-testid="video-poll-exhausted-banner"
        class="space-y-2 rounded-xl border border-amber-500/35 bg-amber-500/10 p-3 text-amber-800 dark:text-amber-200"
      >
        <div class="flex flex-wrap items-center justify-between gap-2">
          <span class="font-medium">{{ pollExhaustedNotice || "本地轮询已达上限，远端视频任务仍在处理中（未中断）" }}</span>
          <span class="font-mono text-[10px] opacity-85">任务 {{ recoverableJob.jobId }}</span>
        </div>
        <div class="flex flex-wrap items-center gap-2">
          <button
            type="button"
            data-testid="video-resume-poll-btn"
            class="inline-flex items-center gap-1 rounded-lg bg-amber-600 px-2.5 py-1 text-[11px] font-semibold text-white hover:bg-amber-500"
            @click="void resumePendingVideoJob()"
          >
            <RefreshCw class="h-3 w-3" />
            继续轮询 / 刷新进度
          </button>
          <CopyButton :text="recoverableJob.jobId" label="复制任务编号" toast-target="异步任务编号" size="xs" />
          <button
            type="button"
            data-testid="video-cancel-pending-btn"
            class="inline-flex items-center gap-1 rounded-lg border border-rose-500/40 bg-rose-500/10 px-2.5 py-1 text-[11px] font-medium text-rose-700 hover:bg-rose-500/20 dark:text-rose-300"
            @click="cancelGenerate"
          >
            <Square class="h-3 w-3" />
            中止远端任务
          </button>
        </div>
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
          :disabled="loading || !promptText.trim()"
          class="nexus-btn-primary flex-1 py-2.5"
          @click="void generateVideo()"
        >
          <Sparkles class="h-4 w-4" />
          {{ loading ? `视频渲染中（已耗时 ${elapsedSec} 秒）...` : "立即生成短视频" }}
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

    <!-- 右侧双主题自适应视频放映舞台（云瓷柔和画室 + 黑曜石深邃影棚 + 加载脉冲码表，上限 8 段自动回收内存） -->
    <div class="media-stage nexus-card">
      <div v-if="videos.length > 0" class="media-result-head">
        <span class="font-mono tabular-nums">本会话视频舞台（{{ videos.length }} / {{ MAX_VIDEOS }} 段，超限自动回收内存）</span>
        <button
          type="button"
          class="inline-flex min-h-[34px] items-center gap-1 rounded-lg border border-nexus-border bg-nexus-elevated px-2.5 py-1 text-nexus-muted hover:border-rose-500/40 hover:text-rose-500 sm:min-h-0 sm:px-2 sm:py-0.5"
          @click="clearVideos"
        >
          <Trash2 class="h-3 w-3" />
          清空释放
        </button>
      </div>

      <div
        v-if="videos.length === 0"
        class="media-wait" role="status"
      >
        <PreviewMark kind="video" :busy="loading" />
        <p class="mt-3 text-base font-semibold text-nexus-text">
          {{ loading ? "推理显卡正在逐帧渲染视频" : "等待视频生成结果" }}
        </p>
        <p class="mt-1.5 max-w-xs leading-relaxed text-nexus-muted">
          {{
            loading
              ? "长帧视频通常耗时 30 秒 ~ 4 分钟，完成后将在此直接流畅播放并开放下载"
              : "生成后可在这里查看任务状态、播放或下载视频。"
          }}
        </p>
        <div
          v-if="loading"
          class="mt-3 inline-flex items-center gap-2 rounded-full border border-amber-500/35 bg-amber-500/12 px-3 py-1 font-mono text-[11px] font-medium tabular-nums text-amber-700 dark:text-amber-300"
        >
          <span class="h-2 w-2 animate-ping rounded-full bg-amber-500" />
          已渲染 {{ elapsedSec }} 秒
        </div>
      </div>
      <div v-else class="space-y-4">
        <div
          v-for="v in videos"
          :key="v.id"
          class="media-result space-y-2.5"
        >
          <div class="flex items-center justify-between gap-2 text-[11px] text-nexus-muted dark:text-slate-400">
            <div class="flex min-w-0 flex-wrap items-center gap-1.5">
              <span class="truncate font-mono tabular-nums">{{ v.meta }}</span>
              <span
                v-if="formatFrameSourceTag(v)"
                class="shrink-0 rounded-full border border-amber-500/30 bg-amber-500/10 px-1.5 py-0.5 text-[10px] font-medium text-amber-700 dark:text-amber-300"
              >
                {{ formatFrameSourceTag(v) }}
              </span>
            </div>
            <button
              type="button"
              title="移除该视频并释放内存"
              class="rounded-md p-1 text-nexus-muted hover:bg-nexus-surface hover:text-rose-500 dark:text-slate-400 dark:hover:bg-slate-800 dark:hover:text-rose-400"
              @click="removeVideo(v.id)"
            >
              <X class="h-3.5 w-3.5" />
            </button>
          </div>
          <video ref="mediaElements"
            v-if="v.url"
            :src="v.url"
            controls
            playsinline
            class="max-h-[420px] w-full rounded-lg bg-black"
          />
          <div
            v-else
            class="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-sky-500/30 bg-sky-500/10 px-3 py-2.5 text-sky-800 dark:text-sky-200"
          >
            <div class="flex items-center gap-2">
              <Clock class="h-4 w-4 text-sky-500 dark:text-sky-400" />
              <span>异步任务编号：<code class="font-mono">{{ v.taskId }}</code></span>
            </div>
            <div class="flex items-center gap-1.5">
              <CopyButton v-if="v.taskId" :text="v.taskId" label="复制编号" toast-target="异步任务编号" size="xs" />
              <StatusBadge tone="info" :label="v.asyncStatus || '处理中'" size="xs" />
            </div>
          </div>
          <p class="line-clamp-2 text-[11px] text-nexus-muted dark:text-slate-400">{{ v.prompt }}</p>

          <!-- 原生折叠提示词改写对比区（仅在存在改写结果或有意义的改写状态时展示，空 skipped 不渲染） -->
          <details
            v-if="shouldShowVideoRewriteDetails(v)"
            class="video-rewrite-details"
            data-testid="video-rewrite-details"
          >
            <summary>
              <span>提示词改写对比</span>
              <span
                class="rounded-full px-2 py-0.5 text-[10px] font-medium"
                :class="
                  videoRewriteModeTone(v.promptRewriteMode) === 'success'
                    ? 'bg-emerald-500/15 text-emerald-700 dark:text-emerald-300'
                    : videoRewriteModeTone(v.promptRewriteMode) === 'warning'
                    ? 'bg-amber-500/15 text-amber-800 dark:text-amber-300'
                    : 'bg-slate-500/15 text-nexus-secondary'
                "
              >
                {{ formatVideoRewriteModeLabel(v.promptRewriteMode) }}
              </span>
            </summary>
            <div class="video-rewrite-body text-[11px]">
              <p
                v-if="v.promptRewriteMode === 'fallback'"
                class="rounded-lg border border-amber-500/35 bg-amber-500/10 px-2.5 py-1.5 text-amber-800 dark:text-amber-200"
              >
                内置改写器本次未能产出有效结构化结果，已温和回退并直接使用原始提示词直出视频。
              </p>
              <p
                v-else-if="v.promptRewriteMode === 'off' && !v.enhancedPrompt"
                class="rounded-lg border border-nexus-border bg-nexus-elevated px-2.5 py-1.5 text-nexus-secondary"
              >
                已按您的设置关闭内置中文自动改写，本次直接使用原始提示词生成视频。
              </p>
              <p
                v-else-if="v.promptRewriteMode === 'skipped_english' && !v.enhancedPrompt"
                class="rounded-lg border border-nexus-border bg-nexus-elevated px-2.5 py-1.5 text-nexus-secondary"
              >
                检测到提示词为英文，已直接按英文原词生成，未额外触发中文改写。
              </p>
              <p
                v-else-if="v.promptRewriteMode === 'skipped' && !v.enhancedPrompt"
                class="rounded-lg border border-nexus-border bg-nexus-elevated px-2.5 py-1.5 text-nexus-secondary"
              >
                本次未触发内置提示词改写，已直接使用原始提示词生成视频。
              </p>
              <div class="space-y-1">
                <span class="block text-[10px] font-semibold text-nexus-muted">原始提示词</span>
                <p class="whitespace-pre-wrap break-words rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1.5 text-nexus-text">
                  {{ v.originalPrompt || v.prompt }}
                </p>
              </div>
              <div v-if="v.enhancedPrompt" class="space-y-1">
                <div class="flex flex-wrap items-center justify-between gap-2">
                  <span class="text-[10px] font-semibold text-emerald-700 dark:text-emerald-300">改写后英文结构化提示词</span>
                  <CopyButton :text="v.enhancedPrompt" label="复制改写词" toast-target="改写后提示词" size="xs" />
                </div>
                <pre class="whitespace-pre-wrap break-words rounded-lg border border-emerald-500/25 bg-emerald-500/8 px-2.5 py-2 font-mono text-[11px] leading-relaxed text-nexus-text">{{ v.enhancedPrompt }}</pre>
              </div>
            </div>
          </details>

          <div class="flex flex-wrap items-center justify-end gap-1.5 text-[11px] text-nexus-muted dark:text-slate-400">
            <button
              type="button"
              class="inline-flex items-center gap-1 rounded-lg border border-nexus-border bg-nexus-surface px-2 py-1 text-[11px] text-nexus-text hover:border-sky-500/50 dark:border-slate-700 dark:bg-slate-900 dark:text-slate-300 dark:hover:text-white"
              @click="reusePrompt(v.prompt)"
            >
              <RotateCcw class="h-3 w-3" />
              复用
            </button>
            <a
              v-if="v.url"
              :href="v.url"
              :download="buildReadableDownloadName('星穹视频', v.model, v.prompt, v.ext || 'mp4')"
              class="inline-flex items-center gap-1 rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 font-medium text-nexus-text hover:border-sky-500/50 dark:border-slate-700 dark:bg-slate-800/90 dark:text-slate-200 dark:hover:text-white"
            >
              <Download class="h-3 w-3" />
              下载 {{ v.formatLabel || (v.ext ? v.ext.toUpperCase() : "视频") }}
            </a>
          </div>
        </div>
      </div>
    </div>
  </div>
</template>
