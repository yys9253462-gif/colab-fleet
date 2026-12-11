<script setup lang="ts">
// 图像生成试验场面板（Base64 自动转轻量 Blob URL 止漏、上限 16 张淘汰回收、分级排障补救、高清灯箱与可读下载命名）
import { computed, onBeforeUnmount, ref, watch } from "vue";
import { archiveNodeId, type PlaygroundArchiveResult } from "./archiveResult";
import {
  Download,
  Image as ImageIcon,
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
import { buildReadableDownloadName } from "./downloadName";
import {
  classifyPlaygroundError,
  decodeBase64ToBlobUrl,
  type PlaygroundErrorGuide
} from "./errorGuidance";

interface GeneratedImageItem {
  id: string;
  src: string;
  isBlob: boolean;
  prompt: string;
  size: string;
  latencySec: string;
  simulated: boolean;
}

const MAX_IMAGES = 16;

const SIZE_OPTIONS = [
  { value: "", label: "跟随热调/默认" },
  { value: "512x512", label: "512×512 · 极速" },
  { value: "1024x1024", label: "1024×1024 · 方形" },
  { value: "1024x576", label: "1024×576 · 横屏" },
  { value: "768x1024", label: "768×1024 · 竖屏" }
];

const SAMPLE_PROMPTS = [
  { label: "霓虹古镇海报", text: "雨夜赛博古镇，青石板倒映温暖灯光，清晰招牌汉字「星穹算力」，电影级写实光影" },
  { label: "水墨山水国风", text: "晨雾江南山水画卷，古亭与一叶扁舟，宣纸淡雅墨韵，高美学留白构图" }
];

const props = defineProps<{
  model: string;
  apiKey: string;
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
// 默认全部中性留空，仅在用户主动指定时覆盖在线模型热调参数
const size = ref("");
const steps = ref<number | null>(null);
const count = ref<number | null>(null);
const loading = ref(false);
const elapsedSec = ref(0);
const errorText = ref("");
const errorGuide = ref<PlaygroundErrorGuide | null>(null);
const gallery = ref<GeneratedImageItem[]>([]);
const previewItem = ref<GeneratedImageItem | null>(null);

let abortCtrl: AbortController | null = null;
let ticker: number | null = null;
let isUnmounted = false;

const isSdxlTurbo = computed(() => /sdxl[-_]?turbo/i.test(props.model || ""));
const hasOverride = computed(() => Boolean(size.value || steps.value !== null || count.value !== null));

watch(
  () => props.prefillPrompt?.id,
  () => {
    const p = props.prefillPrompt;
    if (!p) return;
    if (p.text) {
      promptText.value = p.text;
    }
    if (p.params) {
      const sz = typeof p.params.size === "string" ? p.params.size : "";
      size.value = SIZE_OPTIONS.some((o) => o.value === sz) ? sz : "";
      const st = Number(p.params.steps);
      steps.value = Number.isFinite(st) && st > 0 ? st : null;
      const n = Number(p.params.n);
      count.value = Number.isFinite(n) && n >= 1 && n <= 4 ? Math.round(n) : null;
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

  loading.value = true;
  errorText.value = "";
  startTimer();
  const controller = new AbortController();
  abortCtrl = controller;
  const started = performance.now();
  let lastHttpStatus = 0;

  try {
    const params = {
      ...(size.value ? { size: size.value } : {}),
      ...(count.value !== null && count.value > 0 ? { n: count.value } : {}),
      ...(steps.value !== null && steps.value > 0 ? { steps: steps.value } : {})
    };

    const res = await fetch(resolveApiUrl("/v1/images/generations"), {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        Authorization: `Bearer ${props.apiKey.trim()}`
      },
      body: JSON.stringify({ model, prompt, response_format: "b64_json", ...params }),
      signal: controller.signal
    });

    lastHttpStatus = res.status;
    const raw = await res.text();
    if (isUnmounted || controller.signal.aborted) return;
    if (!res.ok) {
      let parsedErr: Record<string, unknown> | null = null;
      try {
        parsedErr = JSON.parse(raw) as Record<string, unknown>;
      } catch {
        parsedErr = null;
      }
      throw new Error(translateHttpError(res.status, parsedErr, raw));
    }

    const parsed = JSON.parse(raw) as { data?: Array<{ b64_json?: string; url?: string }> };
    const simulated = res.headers.get("X-Nexus-Mode") === "simulation";
    const elapsed = ((performance.now() - started) / 1000).toFixed(2);
    const displaySize = params.size || "模型最优画幅";
    const items: GeneratedImageItem[] = [];
    for (let idx = 0; idx < (parsed.data || []).length; idx += 1) {
      const entry = (parsed.data || [])[idx];
      let src = "";
      let isBlob = false;
      if (entry.b64_json) {
        src = decodeBase64ToBlobUrl(entry.b64_json, "image/png");
        isBlob = true;
      } else if (entry.url?.startsWith("data:")) {
        src = decodeBase64ToBlobUrl(entry.url, "image/png");
        isBlob = true;
      } else if (entry.url) {
        src = entry.url;
      }
      if (src) {
        items.push({
          id: `img-${Date.now()}-${idx}`,
          src,
          isBlob,
          prompt,
          size: displaySize,
          latencySec: elapsed,
          simulated
        });
      }
    }

    if (isUnmounted) {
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
  a.href = item.src;
  a.download = buildReadableDownloadName("星穹绘图", props.model, item.prompt, "png");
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
  <div class="grid grid-cols-1 gap-4 lg:grid-cols-12">
    <!-- 左侧绘图参数 -->
    <div class="nexus-card space-y-4 rounded-2xl p-4 text-xs lg:col-span-5">
      <div class="flex items-center justify-between gap-2">
        <span class="font-semibold text-nexus-text">画面尺寸与采样</span>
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
        <div class="grid grid-cols-2 gap-1.5">
          <button
            v-for="opt in SIZE_OPTIONS"
            :key="opt.value || 'auto'"
            type="button"
            class="rounded-xl border px-2.5 py-1.5 font-mono text-[11px] transition"
            :class="size === opt.value ? 'border-sky-500 bg-sky-500/15 text-sky-600 dark:text-sky-400' : 'border-nexus-border bg-nexus-elevated text-nexus-muted'"
            @click="size = opt.value"
          >
            {{ opt.label }}
          </button>
        </div>
      </div>

      <div class="grid grid-cols-2 gap-3">
        <div class="space-y-1.5">
          <span class="block text-nexus-muted">推理步数</span>
          <div class="flex gap-1">
            <button
              v-for="st in [{ v: null, l: '模型最优' }, { v: 4, l: '4步' }, { v: 20, l: '20步' }]"
              :key="String(st.v)"
              type="button"
              class="flex-1 rounded-lg border py-1.5 text-[11px] transition"
              :class="steps === st.v ? 'border-sky-500 bg-sky-500/15 text-sky-600 dark:text-sky-400' : 'border-nexus-border bg-nexus-elevated text-nexus-muted'"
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
            <option :value="1">1 张</option>
            <option :value="2">2 张</option>
            <option :value="4">4 张</option>
          </select>
        </label>
      </div>

      <div class="space-y-1.5">
        <div class="flex items-center justify-between">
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
          class="nexus-input resize-none bg-nexus-bg"
          @keydown.ctrl.enter.prevent="void generateImage()"
          @keydown.meta.enter.prevent="void generateImage()"
        />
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

      <div class="flex items-center gap-2">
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
    <div class="nexus-card space-y-3 rounded-2xl p-4 text-xs lg:col-span-7">
      <div v-if="gallery.length > 0" class="flex items-center justify-between gap-2 text-[11px] text-nexus-muted">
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
        class="flex h-full min-h-[360px] flex-col items-center justify-center rounded-xl border border-slate-200/90 bg-gradient-to-b from-slate-50 via-white to-violet-50/45 px-6 text-center text-slate-600 shadow-inner dark:border-slate-800/80 dark:from-slate-950 dark:via-slate-900/95 dark:to-slate-950 dark:text-slate-400"
      >
        <div
          class="flex h-12 w-12 items-center justify-center rounded-2xl border border-violet-500/30 bg-violet-500/12 shadow-sm"
          :class="loading ? 'animate-pulse ring-4 ring-violet-500/20' : ''"
        >
          <ImageIcon class="h-6 w-6 text-violet-600 dark:text-violet-400" />
        </div>
        <p class="mt-3 text-sm font-semibold text-slate-800 dark:text-slate-100">
          {{ loading ? "视觉推理引擎正在绘制画面" : "等待图像生成结果" }}
        </p>
        <p class="mt-1 max-w-xs text-slate-500 dark:text-slate-400">
          {{
            loading
              ? "已送达统一网关推理节点，高清成图渲染完成后将自动落入此画廊"
              : "出图后将在此影棚画幅中展示高清预览，点击图片可灯箱放大并无损下载"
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
      <div v-else class="grid grid-cols-1 gap-4 sm:grid-cols-2">
        <div
          v-for="item in gallery"
          :key="item.id"
          class="space-y-2.5 rounded-xl border border-nexus-border bg-nexus-elevated/65 p-3 text-nexus-text shadow-sm dark:border-slate-800/80 dark:bg-slate-950/95 dark:text-slate-200 dark:shadow-lg"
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
          无损下载 PNG
        </button>
      </template>
    </ModalDialog>
  </div>
</template>
