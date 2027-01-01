<script setup lang="ts">
import { modelFetch } from "./modelFetch";
import { isRasterData } from "./modelFetch";
import { isSafeHttpUrl } from "@/shared/utils/safeUrl";
import ModelMark from "../recipes/ModelMark.vue";
import PreviewMark from "./PreviewMark.vue";
import "./playgroundMedia.css";
// 图像生成试验场面板（Base64 自动转轻量 Blob URL 止漏、上限 16 张淘汰回收、分级排障补救、高清灯箱与可读下载命名）
import { computed, onBeforeUnmount, ref, watch } from "vue";
import { archiveNodeId, type PlaygroundArchiveResult } from "./archiveResult";
import {
  Download,
  KeyRound,
  Maximize2,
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
import { translateHttpError, translateNetworkError } from "@/shared/utils/friendlyErrors";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import { buildReadableDownloadName, resolveImageDownloadExt } from "./downloadName";
import {
  classifyPlaygroundError,
  decodeBase64ToBlobUrl,
  detectSafeImageMimeFromBytes,
  isSafeMediaMime,
  looksLikeMarkupBytes,
  normalizeImageMime,
  resolveBase64ImageMime,
  type PlaygroundErrorGuide
} from "./errorGuidance";

interface GeneratedImageItem {
  id: string;
  src: string;
  isBlob: boolean;
  mimeType: string;
  ext: string;
  model: string;
  prompt: string;
  revisedPrompt?: string;
  enhancerModel?: string;
  size: string;
  latencySec: string;
  simulated: boolean;
}

const FALLBACK_SAFE_IMAGE_MIMES = new Set(["image/png", "image/jpeg", "image/webp", "image/gif", "image/avif"]);

function safeNormalizeImageMime(mime?: string | null): string {
  if (typeof normalizeImageMime === "function") return normalizeImageMime(mime);
  const clean = (mime || "").split(";", 1)[0].trim().toLowerCase();
  return clean === "image/jpg" ? "image/jpeg" : clean;
}

function safeIsImageMime(mime?: string | null): boolean {
  if (typeof isSafeMediaMime === "function") return isSafeMediaMime(mime, "image");
  return FALLBACK_SAFE_IMAGE_MIMES.has(safeNormalizeImageMime(mime));
}

function safeDetectImageBytesMime(bytes: Uint8Array): string | null {
  return typeof detectSafeImageMimeFromBytes === "function" ? detectSafeImageMimeFromBytes(bytes) : null;
}

function safeLooksLikeMarkup(bytes: Uint8Array): boolean {
  return typeof looksLikeMarkupBytes === "function" ? looksLikeMarkupBytes(bytes) : false;
}

function safeResolveBase64ImageMime(b64: string, fallback = "image/png"): string {
  if (typeof resolveBase64ImageMime === "function") return resolveBase64ImageMime(b64, fallback);
  return safeNormalizeImageMime(fallback) || "image/png";
}

function safeResolveImageExt(mime?: string | null, fallbackUrl?: string): string {
  if (typeof resolveImageDownloadExt === "function") return resolveImageDownloadExt(mime, fallbackUrl);
  const m = safeNormalizeImageMime(mime);
  if (m === "image/jpeg") return "jpg";
  if (m === "image/webp") return "webp";
  if (m === "image/gif") return "gif";
  if (m === "image/avif") return "avif";
  return "png";
}

const MAX_IMAGES = 16;

const SIZE_OPTIONS = [
  { value: "", label: "跟随热调/默认" },
  { value: "512x512", label: "512×512 · 极速" },
  { value: "1024x1024", label: "1024×1024 · 方形" },
  { value: "1344x768", label: "1344×768 · 16:9" },
  { value: "768x1344", label: "768×1344 · 9:16" },
  { value: "1024x576", label: "1024×576 · 横屏" },
  { value: "768x1024", label: "768×1024 · 竖屏" },
  { value: "2048x2048", label: "2048×2048 · 2K" }
];

const BASE_STEP_OPTIONS: ReadonlyArray<{ v: number | null; l: string }> = [
  { v: null, l: "模型最优" },
  { v: 4, l: "4步" },
  { v: 6, l: "6步" },
  { v: 12, l: "12步" },
  { v: 16, l: "16步" },
  { v: 20, l: "20步" },
  { v: 28, l: "28步" },
  { v: 40, l: "40步" },
  { v: 50, l: "50步" }
];

const DEFAULT_NEGATIVE_PRESET = "模糊, 低分辨率, 畸形手指, 多余肢体, 变形人脸, 塑料质感, 水印, 乱码文字, 过曝, 噪点";

const BASE_COUNT_OPTIONS: ReadonlyArray<number> = [1, 2, 4];

const SAMPLE_PROMPTS = [
  { label: "霓虹古镇海报", text: "雨夜赛博古镇，青石板倒映温暖灯光，清晰招牌汉字「星穹算力」，电影级写实光影" },
  { label: "电影人像原片", text: "35mm 胶片街头自然光人像，黄昏逆光下的亚洲年轻女摄影师手持复古相机，发丝透光、真实皮肤纹理、柔和浅景深" },
  { label: "水墨山水国风", text: "晨雾江南山水画卷，古亭与一叶扁舟，宣纸淡雅墨韵，高美学留白构图" }
];

const props = defineProps<{
  model: string;
  apiKey: string;
  deploymentId?: string;
  issuingKey?: boolean;
  prefillPrompt?: { id: number; text: string; params?: Record<string, unknown> } | null;
  onlineChatModels?: string[];
  /** 当前生图部署承载显卡总显存（GB），用于判定 FLUX.3 内置 9B 扩写器是否在 <34GB 卡上自动停用 */
  nodeVramGb?: number | null;
  nodeGpuType?: string | null;
}>();

const emit = defineEmits<{
  (e: "archive", payload: PlaygroundArchiveResult): void;
  (e: "request-quick-key"): void;
  (e: "open-key-editor"): void;
  (e: "go-deploy"): void;
}>();

const ui = useUiStore();
const promptText = ref("");
// 默认全部中性留空，仅在用户主动指定时覆盖在线模型热调参数
const size = ref("");
const steps = ref<number | null>(null);
const count = ref<number | null>(null);
const negativePrompt = ref("");
const guidanceScale = ref<string | number>("");
const seed = ref<string | number>("");
const enhancePrompt = ref(false);
const enhancerModel = ref("");
const advancedOpen = ref(false);
const loading = ref(false);
const elapsedSec = ref(0);
const errorText = ref("");
const errorGuide = ref<PlaygroundErrorGuide | null>(null);
const gallery = ref<GeneratedImageItem[]>([]);
const previewItem = ref<GeneratedImageItem | null>(null);

let abortCtrl: AbortController | null = null;
let ticker: number | null = null;
let isUnmounted = false;

const MAX_SEED_INT32 = 2147483647;
const isSdxlTurbo = computed(() => /sdxl[-_]?turbo/i.test(props.model || ""));
const isFlux3Model = computed(() => /flux[-_]?3[-_]?image/i.test(props.model || ""));
// FLUX.3 运行时在显存低于 34 GB（如默认推荐卡 L4-24GB）时会摘除内置 9B 扩写器；自动模式留空交由后端熔断与最低延迟选路。
const flux3BuiltinEnhancerDisabled = computed(
  () => isFlux3Model.value && typeof props.nodeVramGb === "number" && props.nodeVramGb > 0 && props.nodeVramGb < 34
);
const hasOnlineChatModels = computed(() => (props.onlineChatModels?.length || 0) > 0);
const hasOverride = computed(() => Boolean(
  size.value || steps.value !== null || count.value !== null ||
  negativePrompt.value.trim() || String(guidanceScale.value ?? "").trim() || String(seed.value ?? "").trim() || enhancePrompt.value
));

const stepOptions = computed(() => {
  if (steps.value !== null && !BASE_STEP_OPTIONS.some((o) => o.v === steps.value)) {
    return [...BASE_STEP_OPTIONS, { v: steps.value, l: `${steps.value}步（复用）` }];
  }
  return [...BASE_STEP_OPTIONS];
});

const countOptions = computed(() => {
  const list = BASE_COUNT_OPTIONS.map((v) => ({ value: v, label: `${v} 张` }));
  if (count.value !== null && !BASE_COUNT_OPTIONS.includes(count.value)) {
    list.push({ value: count.value, label: `${count.value} 张（复用）` });
    list.sort((a, b) => a.value - b.value);
  }
  return list;
});

watch(
  () => props.prefillPrompt?.id,
  () => {
    const p = props.prefillPrompt;
    if (!p) return;
    if (p.text) {
      promptText.value = p.text;
    }
    if (p.params) {
      const sz = typeof p.params.size === "string" ? p.params.size.trim() : "";
      size.value = SIZE_OPTIONS.some((o) => o.value === sz) ? sz : "";
      const st = Number(p.params.steps);
      steps.value = Number.isFinite(st) && st >= 1 && st <= 200 ? Math.round(st) : null;
      const n = Number(p.params.n);
      count.value = Number.isFinite(n) && n >= 1 && n <= 4 ? Math.round(n) : null;
      negativePrompt.value = typeof p.params.negative_prompt === "string" ? p.params.negative_prompt : "";
      const gs = Number(p.params.guidance_scale);
      guidanceScale.value = Number.isFinite(gs) && gs >= 0 && gs <= 30 ? String(gs) : "";
      const sd = Number(p.params.seed);
      seed.value = Number.isFinite(sd) && sd >= 0 && sd <= MAX_SEED_INT32 ? String(Math.round(sd)) : "";
      enhancePrompt.value = p.params.enhance_prompt === true;
      enhancerModel.value = typeof p.params.prompt_enhancer_model === "string" ? p.params.prompt_enhancer_model.trim() : "";
      if (negativePrompt.value || String(guidanceScale.value ?? "").trim() || String(seed.value ?? "").trim()) {
        advancedOpen.value = true;
      }
    }
  },
  { immediate: true }
);

watch(
  () => props.model,
  (next, prev) => {
    if (prev && prev.trim() && next !== prev) {
      enhancerModel.value = "";
      if (abortCtrl) {
        abortCtrl.abort();
        abortCtrl = null;
        stopTimer();
        loading.value = false;
      }
    }
  }
);

watch(
  () => [props.apiKey, props.model] as const,
  () => {
    errorGuide.value = null;
    errorText.value = "";
  }
);

function revokeItem(item: GeneratedImageItem): void {
  if (item.isBlob && item.src) {
    URL.revokeObjectURL(item.src);
  }
}

function removeImage(id: string): void {
  const target = gallery.value.find((x) => x.id === id);
  if (target) revokeItem(target);
  if (previewItem.value?.id === id) previewItem.value = null;
  gallery.value = gallery.value.filter((x) => x.id !== id);
}

function clearGallery(): void {
  for (const item of gallery.value) revokeItem(item);
  gallery.value = [];
  previewItem.value = null;
  ui.notify("info", "已清空生图画廊并释放浏览器内存");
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
    if (!isUnmounted) ui.notify("info", "已取消本次绘图等待");
  }
  stopTimer();
  loading.value = false;
}

function resetNeutral(): void {
  size.value = "";
  steps.value = null;
  count.value = null;
  negativePrompt.value = "";
  guidanceScale.value = "";
  seed.value = "";
  enhancePrompt.value = false;
  enhancerModel.value = "";
}

function reusePrompt(text: string): void {
  promptText.value = text;
  ui.notify("info", "已回填该作品提示词，可调整参数后再画一张");
}

function handleErrorAction(): void {
  const act = errorGuide.value?.action;
  if (act === "issue_key") emit("request-quick-key");
  else if (act === "change_key") emit("open-key-editor");
  else if (act === "deploy_model") emit("go-deploy");
  else if (act === "retry") void generateImage();
}

async function generateImage(): Promise<void> {
  const prompt = promptText.value.trim();
  const model = props.model.trim();
  if (!prompt || loading.value) return;
  errorGuide.value = null;
  if (!model) {
    errorText.value = "请先在上方选择或输入在线图像生成模型标识";
    errorGuide.value = {
      kind: "no_model",
      hint: "当前未选定在线绘图模型，可从顶部列表选择或前往模型广场部署生图旗舰模型。",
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

  const cleanNeg = negativePrompt.value.trim();
  const cleanGs = String(guidanceScale.value ?? "").trim();
  let parsedGs: number | undefined;
  if (cleanGs) {
    const gsNum = Number(cleanGs);
    if (!Number.isFinite(gsNum) || gsNum < 0 || gsNum > 30) {
      errorText.value = "引导系数 CFG 须在 0 ~ 30 之间，留空将跟随模型默认最优值。";
      return;
    }
    parsedGs = gsNum;
  }
  const cleanSeed = String(seed.value ?? "").trim();
  let parsedSeed: number | undefined;
  if (cleanSeed) {
    if (!/^\d+$/.test(cleanSeed)) {
      errorText.value = `随机种子 Seed 须为 0 ~ ${MAX_SEED_INT32} 之间的整数，留空则每次随机。`;
      return;
    }
    const seedNum = Number(cleanSeed);
    if (!Number.isSafeInteger(seedNum) || seedNum < 0 || seedNum > MAX_SEED_INT32) {
      errorText.value = `随机种子 Seed 须为 0 ~ ${MAX_SEED_INT32} 之间的整数，留空则每次随机。`;
      return;
    }
    parsedSeed = seedNum;
  }

  loading.value = true;
  errorText.value = "";
  startTimer();
  const controller = new AbortController();
  abortCtrl = controller;
  const started = performance.now();
  let lastHttpStatus = 0;

  try {
    // 仅在用户显式指定扩写对话模型时传 prompt_enhancer_model；自动模式留空交由后端自动避开熔断节点并按最低延迟优选。
    const effectiveEnhancerModel = enhancePrompt.value ? enhancerModel.value.trim() : "";
    const params: Record<string, unknown> = {
      ...(size.value ? { size: size.value } : {}),
      ...(count.value !== null && count.value > 0 ? { n: count.value } : {}),
      ...(steps.value !== null && steps.value > 0 ? { steps: steps.value } : {}),
      ...(cleanNeg ? { negative_prompt: cleanNeg } : {}),
      ...(parsedGs !== undefined ? { guidance_scale: parsedGs } : {}),
      ...(parsedSeed !== undefined ? { seed: parsedSeed } : {}),
      ...(enhancePrompt.value ? { enhance_prompt: true } : {}),
      ...(effectiveEnhancerModel ? { prompt_enhancer_model: effectiveEnhancerModel } : {})
    };

    const pinnedDeploymentId = (props.deploymentId || "").trim();
    const requestHeaders: Record<string, string> = {
      "Content-Type": "application/json",
      Authorization: `Bearer ${props.apiKey.trim()}`
    };
    if (pinnedDeploymentId) {
      requestHeaders["X-Nexus-Deployment-ID"] = pinnedDeploymentId;
    }

    const res = await modelFetch(resolveApiUrl("/v1/images/generations"), {
      method: "POST",
      headers: requestHeaders,
      body: JSON.stringify({ model, prompt, response_format: "b64_json", ...params }),
      signal: controller.signal
    }, 10 * 60_000);

    lastHttpStatus = res.status;
    if (!res.ok) {
      const rawErr = await res.text();
      if (isUnmounted || controller.signal.aborted) return;
      let parsedErr: Record<string, unknown> | null = null;
      try {
        parsedErr = JSON.parse(rawErr) as Record<string, unknown>;
      } catch {
        parsedErr = null;
      }
      throw new Error(translateHttpError(res.status, parsedErr, rawErr, "/v1/images/generations"));
    }

    const rawContentType = res.headers.get("content-type") || "";
    const normalizedContentType = safeNormalizeImageMime(rawContentType);
    const simulated = res.headers.get("X-Nexus-Mode") === "simulation";
    const elapsed = ((performance.now() - started) / 1000).toFixed(2);
    const displaySize = (typeof params.size === "string" && params.size) || "模型最优画幅";
    const items: GeneratedImageItem[] = [];

    // 路径一：同步接口直接返回合法裸栅格图像二进制响应（image/png、image/jpeg、image/webp、image/gif、image/avif）
    if (normalizedContentType.startsWith("image/") || normalizedContentType === "application/octet-stream") {
      if (normalizedContentType.startsWith("image/") && !safeIsImageMime(normalizedContentType)) {
        throw new Error("服务端返回了不受支持的图像媒体类型，已安全拦截");
      }
      const rawBuf =
        typeof res.arrayBuffer === "function"
          ? await res.arrayBuffer()
          : await (await res.blob()).arrayBuffer();
      if (isUnmounted || controller.signal.aborted) return;
      const bytes = new Uint8Array(rawBuf);
      if (bytes.byteLength === 0) {
        throw new Error("服务端返回了空的图像数据");
      }
      if (safeLooksLikeMarkup(bytes)) {
        throw new Error("服务端返回了不受支持的图像媒体类型，已安全拦截");
      }
      const detectedMime = safeDetectImageBytesMime(bytes);
      if (normalizedContentType === "application/octet-stream" && !detectedMime) {
        throw new Error("服务端返回了不受支持的图像媒体类型，已安全拦截");
      }
      const finalMime = detectedMime || normalizedContentType;
      const ext = safeResolveImageExt(finalMime);
      const src = URL.createObjectURL(new Blob([bytes], { type: finalMime }));
      items.push({
        id: `img-${Date.now()}-0`,
        src,
        isBlob: true,
        mimeType: finalMime,
        ext,
        model,
        prompt,
        size: displaySize,
        latencySec: elapsed,
        simulated
      });
    } else {
      // 路径二：标准 JSON 信封响应（支持 b64_json、data: URL 及安全外链，按真实 MIME 与魔数保留格式与下载扩展名）
      const raw = await res.text();
      if (isUnmounted || controller.signal.aborted) return;
      let parsed: {
        data?: Array<{ b64_json?: string; url?: string; mime_type?: string; revised_prompt?: string }>;
        x_nexus_prompt_enhancer?: { original_prompt?: string; revised_prompt?: string; enhancer_model?: string };
      };
      try {
        parsed = JSON.parse(raw) as {
          data?: Array<{ b64_json?: string; url?: string; mime_type?: string; revised_prompt?: string }>;
          x_nexus_prompt_enhancer?: { original_prompt?: string; revised_prompt?: string; enhancer_model?: string };
        };
      } catch {
        throw new Error("服务端返回的生图响应既非受支持的图像流，也非合法的 JSON 结构。");
      }
      const enhMeta = parsed.x_nexus_prompt_enhancer;
      try {
        for (let idx = 0; idx < (parsed.data || []).length; idx += 1) {
          const entry = (parsed.data || [])[idx];
          let src = "";
          let isBlob = false;
          let mimeType = "image/png";
          let ext = "png";
          if (entry.b64_json) {
            const declaredMime = safeNormalizeImageMime(entry.mime_type);
            if (declaredMime && !safeIsImageMime(declaredMime)) {
              throw new Error("服务端返回了不受支持的媒体类型，已安全拦截");
            }
            src = declaredMime
              ? decodeBase64ToBlobUrl(entry.b64_json, declaredMime, "image")
              : decodeBase64ToBlobUrl(entry.b64_json, "image/png", "image");
            mimeType = safeResolveBase64ImageMime(entry.b64_json, declaredMime || "image/png");
            ext = safeResolveImageExt(mimeType);
            isBlob = true;
          } else if (entry.url && isRasterData(entry.url)) {
            src = decodeBase64ToBlobUrl(entry.url, "image/png", "image");
            mimeType = safeResolveBase64ImageMime(entry.url, "image/png");
            ext = safeResolveImageExt(mimeType);
            isBlob = true;
          } else if (entry.url && isSafeHttpUrl(entry.url)) {
            src = entry.url;
            const declaredMime = safeNormalizeImageMime(entry.mime_type);
            mimeType = declaredMime && safeIsImageMime(declaredMime) ? declaredMime : "";
            ext = safeResolveImageExt(mimeType, entry.url);
          }
          if (src) {
            const rev = (entry.revised_prompt || enhMeta?.revised_prompt || "").trim();
            items.push({
              id: `img-${Date.now()}-${idx}`,
              src,
              isBlob,
              mimeType,
              ext,
              model,
              prompt,
              ...(rev && rev !== prompt ? { revisedPrompt: rev } : {}),
              ...(enhMeta?.enhancer_model ? { enhancerModel: enhMeta.enhancer_model } : {}),
              size: displaySize,
              latencySec: elapsed,
              simulated
            });
          }
        }
      } catch (decodeErr) {
        // 多图批次解码中途抛错时释放已创建的前序对象链接，防止内存泄漏
        for (const it of items) revokeItem(it);
        throw decodeErr;
      }
    }

    if (isUnmounted || controller.signal.aborted) {
      for (const it of items) revokeItem(it);
      return;
    }

    if (items.length === 0) {
      throw new Error("服务端未返回有效图像数据");
    }

    const combined = [...items, ...gallery.value];
    const kept = combined.slice(0, MAX_IMAGES);
    const evicted = combined.slice(MAX_IMAGES);
    for (const old of evicted) revokeItem(old);
    if (previewItem.value && evicted.some((old) => old.id === previewItem.value?.id)) {
      previewItem.value = null;
    }
    gallery.value = kept;

    const resultLabel = simulated ? "演练样图（未调用真实模型）" : `生成 ${items.length} 张图片`;
    ui.notify("success", resultLabel, `耗时 ${elapsed} 秒`);
    emit("archive", {
      model,
      nodeId: archiveNodeId(res),
      prompt,
      outputText: `${resultLabel} · 耗时 ${elapsed} 秒`,
      params: {
        ...params,
        ...(simulated ? { mode: "simulation" } : {})
      }
    });
  } catch (err) {
    if (isUnmounted || controller.signal.aborted) return;
    if (err instanceof DOMException && err.name === "AbortError") {
      ui.notify("info", "已取消本次绘图等待");
    } else {
      const msg = translateNetworkError(err);
      errorText.value = msg;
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

function downloadImage(item: GeneratedImageItem): void {
  const a = document.createElement("a");
  if (!item.isBlob && !isSafeHttpUrl(item.src)) return;
  a.href = item.src;
  const ext = item.ext || safeResolveImageExt(item.mimeType, item.isBlob ? undefined : item.src);
  a.download = buildReadableDownloadName("星穹绘图", item.model, item.prompt, ext);
  document.body.appendChild(a);
  a.click();
  a.remove();
}

onBeforeUnmount(() => {
  isUnmounted = true;
  cancelGenerate();
  for (const item of gallery.value) revokeItem(item);
  gallery.value = [];
});
</script>

<template>
  <div class="media-workspace" data-mode="image">
    <!-- 左侧绘图参数 -->
    <div class="media-settings nexus-card">
      <div class="media-head">
        <span class="media-title"><ModelMark kind="image" />画面尺寸与采样</span>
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
        <span class="block text-nexus-muted">
          画面尺寸
          <span v-if="isSdxlTurbo" class="text-sky-600 dark:text-sky-400">· SDXL-Turbo 推荐 512×512</span>
        </span>
        <div class="media-chips sizes" role="group" aria-label="画面尺寸">
          <button
            v-for="opt in SIZE_OPTIONS"
            :key="opt.value || 'auto'"
            type="button"
            :aria-pressed="size === opt.value"
            @click="size = opt.value"
          >
            <span aria-hidden="true" class="aspect" :class="{ landscape: opt.value === '1024x576' || opt.value === '1344x768', portrait: opt.value === '768x1024' || opt.value === '768x1344' }" />
            {{ opt.label }}
          </button>
        </div>
      </div>

      <div class="media-fields">
        <div class="space-y-1.5">
          <span class="block text-nexus-muted">推理步数</span>
          <div class="media-chips steps" role="group" aria-label="推理步数">
            <button
              v-for="st in stepOptions"
              :key="String(st.v)"
              type="button"
              :aria-pressed="steps === st.v"
              @click="steps = st.v"
            >
              {{ st.l }}
            </button>
          </div>
        </div>
        <label class="space-y-1.5">
          <span class="block text-nexus-muted">生成张数</span>
          <select v-model="count" class="nexus-select py-1.5">
            <option :value="null">跟随热调默认</option>
            <option v-for="opt in countOptions" :key="opt.value" :value="opt.value">{{ opt.label }}</option>
          </select>
        </label>
      </div>

      <div class="space-y-1.5">
        <div class="prompt-title">
          <span class="font-medium text-nexus-text">画面提示词（支持纯中文）</span>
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
          placeholder="描述您想绘制的场景、风格与光影细节（Ctrl+Enter 快捷生成）..."
          class="nexus-input studio-prompt"
          @keydown.ctrl.enter.prevent="void generateImage()"
          @keydown.meta.enter.prevent="void generateImage()"
        />
      </div>

      <!-- AI 提示词大师扩写开关（自动借用站内在线对话大模型或原厂扩写器） -->
      <div class="space-y-2 rounded-xl border border-nexus-border bg-nexus-elevated/70 p-2.5 text-[11px]">
        <label class="flex cursor-pointer items-center justify-between gap-2">
          <span class="flex items-center gap-1.5 font-medium text-nexus-text">
            <Sparkles class="h-3.5 w-3.5 text-violet-500" />
            AI 提示词大师扩写
          </span>
          <input v-model="enhancePrompt" type="checkbox" class="h-4 w-4 accent-violet-600" />
        </label>
        <p class="leading-relaxed text-nexus-muted">
          {{
            enhancePrompt
              ? "将自动把简短中文扩写为构图、光影、镜头质感完整的专业生图提示词（优先原厂扩写器或站内在线对话模型）。"
              : "开启后随手输入十几个字也能自动扩写出大片级画面描述。"
          }}
        </p>
        <p
          v-if="enhancePrompt && flux3BuiltinEnhancerDisabled"
          role="status"
          class="rounded-lg border border-amber-500/35 bg-amber-500/10 px-2.5 py-1.5 leading-relaxed text-amber-800 dark:text-amber-200"
        >
          {{
            enhancerModel.trim()
              ? `当前承载节点（${nodeGpuType || `${nodeVramGb} GB 显存`}）低于 34 GB，FLUX.3 内置 9B 扩写器已自动停用；已改用指定对话模型「${enhancerModel.trim()}」完成扩写。`
              : hasOnlineChatModels
              ? `当前承载节点（${nodeGpuType || `${nodeVramGb} GB 显存`}）低于 34 GB，FLUX.3 内置 9B 扩写器已自动停用；将由后端自动避开熔断节点并择最低延迟的站内在线对话模型代为扩写。`
              : `当前承载节点（${nodeGpuType || `${nodeVramGb} GB 显存`}）低于 34 GB，FLUX.3 内置 9B 扩写器已自动停用；站内暂无在线对话模型可代为扩写，本次将按原提示词直出（可先部署轻量对话模型或换用 ≥40 GB 显卡）。`
          }}
        </p>
        <label v-if="enhancePrompt && hasOnlineChatModels" class="block space-y-1">
          <span class="text-nexus-muted">指定扩写对话模型（可选）</span>
          <select v-model="enhancerModel" class="nexus-select py-1">
            <option value="">
              {{
                flux3BuiltinEnhancerDisabled
                  ? "自动改用最快的站内在线对话模型（后端自动避开熔断节点）"
                  : "自动选用原厂扩写器或最快的在线对话模型"
              }}
            </option>
            <option v-for="cm in onlineChatModels" :key="cm" :value="cm">{{ cm }}</option>
          </select>
        </label>
      </div>

      <!-- 折叠高阶采样控制（反向提示词 / 引导强度 CFG / 随机种子） -->
      <div class="rounded-xl border border-nexus-border bg-nexus-elevated/60 text-[11px]">
        <button
          type="button"
          class="flex w-full items-center justify-between gap-2 px-3 py-2 text-left font-medium text-nexus-secondary hover:text-nexus-text"
          :aria-expanded="advancedOpen"
          @click="advancedOpen = !advancedOpen"
        >
          <span>高阶画质控制（反向提示词 / CFG 引导 / 种子）</span>
          <span class="text-[10px] text-nexus-muted">{{ advancedOpen ? "收起" : "展开" }}</span>
        </button>
        <div v-if="advancedOpen" class="space-y-2.5 border-t border-nexus-border p-3">
          <div class="space-y-1">
            <div class="flex items-center justify-between gap-2">
              <span class="text-nexus-muted">反向提示词（过滤画面瑕疵）</span>
              <button
                type="button"
                class="rounded border border-nexus-border bg-nexus-surface px-1.5 py-0.5 text-[10px] text-nexus-muted hover:text-sky-500"
                @click="negativePrompt = DEFAULT_NEGATIVE_PRESET"
              >
                一键填入通用防畸形词
              </button>
            </div>
            <textarea
              v-model="negativePrompt"
              rows="2"
              maxlength="4000"
              placeholder="例如：模糊, 畸形手指, 塑料感, 水印..."
              class="nexus-input resize-none py-1.5"
            />
          </div>
          <div class="grid grid-cols-2 gap-2">
            <label class="space-y-1">
              <span class="text-nexus-muted">引导系数 CFG（留空最优）</span>
              <input v-model="guidanceScale" type="number" step="0.5" min="0" max="30" placeholder="例如 4.0" class="nexus-input py-1 font-mono" />
            </label>
            <label class="space-y-1">
              <span class="text-nexus-muted">随机种子 Seed（留空随机）</span>
              <input v-model="seed" type="number" min="0" max="2147483647" placeholder="固定复现构图" class="nexus-input py-1 font-mono" />
            </label>
          </div>
        </div>
      </div>

      <div v-if="loading" class="rounded-xl border border-sky-500/30 bg-sky-500/10 p-3 text-sky-700 dark:text-sky-300">
        推理显卡正在渲染画面，已耗时 <strong class="font-mono">{{ elapsedSec }}</strong> 秒...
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
          @click="void generateImage()"
        >
          <Sparkles class="h-4 w-4" />
          {{ loading ? `绘图中（已耗时 ${elapsedSec} 秒）...` : "立即生成图片" }}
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

    <!-- 右侧双主题自适应影棚画廊（云瓷柔和画室 + 黑曜石深邃影棚 + 加载脉冲码表，上限 16 张自动回收内存） -->
    <div class="media-stage nexus-card">
      <div v-if="gallery.length > 0" class="media-result-head">
        <span class="font-mono tabular-nums">本会话预览画廊（{{ gallery.length }} / {{ MAX_IMAGES }} 张，超限自动回收内存）</span>
        <button
          type="button"
          class="inline-flex min-h-[34px] items-center gap-1 rounded-lg border border-nexus-border bg-nexus-elevated px-2.5 py-1 text-nexus-muted hover:border-rose-500/40 hover:text-rose-500 sm:min-h-0 sm:px-2 sm:py-0.5"
          @click="clearGallery"
        >
          <Trash2 class="h-3 w-3" />
          清空释放
        </button>
      </div>

      <div
        v-if="gallery.length === 0"
        class="media-wait" role="status"
      >
        <PreviewMark kind="image" :busy="loading" />
        <p class="mt-3 text-base font-semibold text-nexus-text">
          {{ loading ? "正在生成图片" : "等待图像生成结果" }}
        </p>
        <p class="mt-1.5 max-w-xs leading-relaxed text-nexus-muted">
          {{
            loading
              ? "图片生成后会自动显示在这里。"
              : "输入画面描述并生成图片，点击结果可放大预览或下载。"
          }}
        </p>
        <div
          v-if="loading"
          class="mt-3 inline-flex items-center gap-2 rounded-full border border-violet-500/30 bg-violet-500/10 px-3 py-1 font-mono text-[11px] font-medium tabular-nums text-violet-700 dark:text-violet-300"
        >
          <span class="h-2 w-2 animate-ping rounded-full bg-violet-500" />
          已耗时 {{ elapsedSec }} 秒
        </div>
      </div>
      <div v-else class="image-gallery" :class="{ single: gallery.length === 1 }">
        <div
          v-for="item in gallery"
          :key="item.id"
          class="media-result space-y-2.5"
        >
          <div class="group relative flex aspect-square w-full items-center justify-center overflow-hidden rounded-lg bg-slate-100/90 dark:bg-slate-950">
            <button
              type="button"
              title="点击灯箱放大查看高清原图"
              class="flex h-full w-full items-center justify-center"
              @click="previewItem = item"
            >
              <img :src="item.src" :alt="item.prompt" class="max-h-full max-w-full rounded-lg object-contain transition duration-200 group-hover:scale-[1.02]" />
            </button>
            <span class="pointer-events-none absolute left-2 top-2 inline-flex items-center gap-1 rounded-lg bg-slate-900/75 px-2 py-0.5 text-[10px] text-slate-100 opacity-0 transition group-hover:opacity-100">
              <Maximize2 class="h-3 w-3" />
              放大
            </span>
            <button
              type="button"
              aria-label="移除该图并释放内存"
              title="移除该图并释放内存"
              class="absolute right-2 top-2 inline-flex min-h-[32px] min-w-[32px] items-center justify-center rounded-lg bg-slate-900/75 p-1.5 text-slate-200 opacity-100 transition hover:bg-rose-600 hover:text-white focus-visible:opacity-100 sm:opacity-0 sm:group-hover:opacity-100"
              @click.stop="removeImage(item.id)"
            >
              <X class="h-3.5 w-3.5" />
            </button>
          </div>
          <p class="line-clamp-2 text-[11px] text-nexus-muted dark:text-slate-400" :title="item.prompt">{{ item.prompt }}</p>
          <p v-if="item.revisedPrompt" class="line-clamp-2 rounded-md bg-violet-500/8 px-2 py-1 text-[10px] text-violet-700 dark:text-violet-300" :title="item.revisedPrompt">
            扩写：{{ item.revisedPrompt }}
          </p>
          <div class="flex flex-wrap items-center justify-between gap-1.5 text-[11px] text-nexus-muted dark:text-slate-400">
            <span class="font-mono tabular-nums">{{ item.simulated ? "演练样图（未调真机）" : item.size }} · {{ item.latencySec }} 秒</span>
            <div class="flex items-center gap-1.5">
              <button
                type="button"
                class="inline-flex items-center gap-1 rounded-lg border border-nexus-border bg-nexus-surface px-2 py-1 text-[11px] text-nexus-text hover:border-sky-500/50 dark:border-slate-700 dark:bg-slate-900 dark:text-slate-300 dark:hover:text-white"
                @click="reusePrompt(item.prompt)"
              >
                <RotateCcw class="h-3 w-3" />
                复用
              </button>
              <button
                type="button"
                class="inline-flex items-center gap-1 rounded-lg border border-nexus-border bg-nexus-surface px-2 py-1 font-medium text-nexus-text hover:border-sky-500/50 dark:border-slate-700 dark:bg-slate-800/90 dark:text-slate-200 dark:hover:text-white"
                @click="downloadImage(item)"
              >
                <Download class="h-3 w-3" />
                下载
              </button>
            </div>
          </div>
        </div>
      </div>
    </div>

    <!-- 高清原图灯箱预览弹窗 -->
    <ModalDialog
      :open="Boolean(previewItem)"
      title="高清原图灯箱预览"
      :subtitle="previewItem ? `${previewItem.size} · 耗时 ${previewItem.latencySec} 秒` : ''"
      size="xl"
      @update:open="(v) => { if (!v) previewItem = null; }"
    >
      <div v-if="previewItem" class="space-y-3 text-xs">
        <div class="flex max-h-[68vh] items-center justify-center overflow-hidden rounded-xl border border-nexus-border bg-slate-100/85 p-2 dark:border-slate-800 dark:bg-slate-950">
          <img :src="previewItem.src" :alt="previewItem.prompt" class="max-h-[64vh] max-w-full rounded-lg object-contain" />
        </div>
        <div class="rounded-xl border border-nexus-border bg-nexus-elevated p-3 text-nexus-text">
          <span class="font-semibold text-nexus-muted">画面提示词：</span>{{ previewItem.prompt }}
        </div>
        <div v-if="previewItem.revisedPrompt" class="rounded-xl border border-violet-500/30 bg-violet-500/8 p-3 text-nexus-text">
          <span class="font-semibold text-violet-700 dark:text-violet-300">
            AI 扩写后的实际生图提示词{{ previewItem.enhancerModel ? `（${previewItem.enhancerModel}）` : "" }}：
          </span>
          {{ previewItem.revisedPrompt }}
        </div>
      </div>
      <template #footer>
        <button
          v-if="previewItem"
          type="button"
          class="nexus-btn-secondary"
          @click="() => { if (previewItem) { reusePrompt(previewItem.prompt); previewItem = null; } }"
        >
          <RotateCcw class="h-3.5 w-3.5" />
          复用提示词
        </button>
        <button
          v-if="previewItem"
          type="button"
          class="nexus-btn-primary"
          @click="() => { if (previewItem) downloadImage(previewItem); }"
        >
          <Download class="h-3.5 w-3.5" />
          {{ (previewItem.ext || "png") === "png" ? "无损下载 PNG" : `下载原图 ${(previewItem.ext || "png").toUpperCase()}` }}
        </button>
      </template>
    </ModalDialog>
  </div>
</template>
