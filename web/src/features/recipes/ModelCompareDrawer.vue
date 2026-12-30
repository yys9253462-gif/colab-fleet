<script setup lang="ts">
// 多模型并排对比抽屉弹窗（支持 2~3 款模型对比显存/磁盘/量化/模态/推荐显卡与当前卡适配度，并一键部署或去抢卡）
import { computed } from "vue";
import {
  ArrowRight,
  Cpu,
  Flame,
  HardDrive,
  Layers,
  Rocket,
  Scale,
  Trash2,
  X
} from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import {
  RAM_SAFE_FRACTION,
  extractL4RecipeMeta,
  extractRecipeCapabilityBadges,
  defaultVramGb,
  emptyCardFit,
  formatQuantLabel,
  isStrataRecipe,
  isTranscriptionRecipe,
  isVllmRecipe,
  recipeRamBounds,
  splitRecipeTitle
} from "./vramEstimate";
import {
  resolveCommercialMeta,
  resolveGuideSpeedMeta,
  resolveGuideTierMeta,
  type RecipeWithGuide
} from "./recipeGuide";

type RecipeOut = RecipeWithGuide;

const MAX_COLAB_DISK_GB = 195;

const props = withDefaults(
  defineProps<{
    open: boolean;
    models: RecipeOut[];
    maxActiveVramGb?: number;
    maxActiveRamGb?: number;
  }>(),
  { maxActiveVramGb: 0, maxActiveRamGb: 0 }
);

const hasAnyRamRequirement = computed(() =>
  props.models.some((m) => isStrataRecipe(m) || recipeRamBounds(m).estimatedRamGb > 0)
);

function isRamExceededForCompare(item: RecipeOut): boolean {
  const refRam = Number(props.maxActiveRamGb) || 0;
  if (refRam <= 0) return false;
  const bounds = recipeRamBounds(item);
  const floor = bounds.supportsLowRam ? bounds.minRamGb : bounds.estimatedRamGb;
  return floor > 0 && refRam * RAM_SAFE_FRACTION + 1e-6 < floor;
}

const emit = defineEmits<{
  (e: "update:open", value: boolean): void;
  (e: "deploy", recipe: RecipeOut): void;
  (e: "race", recipe: RecipeOut): void;
  (e: "remove", recipeId: string): void;
  (e: "clear"): void;
}>();

interface ModalityMeta {
  categoryLabel: string;
  protocolLabel: string;
  endpointPath: string;
  isUncensored: boolean;
}

function resolveModalityMeta(item: RecipeOut): ModalityMeta {
  if (isTranscriptionRecipe(item)) {
    return { categoryLabel: "语音转写", protocolLabel: "语音转写接口", endpointPath: "/v1/audio/transcriptions", isUncensored: false };
  }
  const norm = (item.category || "").trim().toLowerCase();
  if (norm === "uncensored") {
    return { categoryLabel: "无审查对话", protocolLabel: "对话补全接口", endpointPath: "/v1/chat/completions", isUncensored: true };
  }
  if (norm === "llm") {
    return { categoryLabel: "大语言对话", protocolLabel: "对话补全接口", endpointPath: "/v1/chat/completions", isUncensored: false };
  }
  if (norm === "image") {
    return { categoryLabel: "图像生成", protocolLabel: "视觉绘图接口", endpointPath: "/v1/images/generations", isUncensored: false };
  }
  if (norm === "video") {
    return { categoryLabel: "视频生成", protocolLabel: "视频生成接口", endpointPath: "/v1/videos/generations", isUncensored: false };
  }
  if (norm === "audio") {
    return { categoryLabel: "语音与音乐", protocolLabel: "音频合成接口", endpointPath: "/v1/audio/speech", isUncensored: false };
  }
  return { categoryLabel: "自定义工作流", protocolLabel: "通用网关接口", endpointPath: "/v1/chat/completions", isUncensored: false };
}

function evaluateFit(recipe: RecipeOut) {
  return emptyCardFit(defaultVramGb(recipe), props.maxActiveVramGb, { isVllm: isVllmRecipe(recipe) });
}

function compareTierBadgeClass(policyOrTier: string): string {
  if (policyOrTier === "flagship") {
    return "border-amber-500/35 bg-amber-500/12 text-amber-800 dark:text-amber-300";
  }
  if (policyOrTier === "recommended") {
    return "border-indigo-500/35 bg-indigo-500/12 text-indigo-800 dark:text-indigo-300";
  }
  if (policyOrTier === "specialized") {
    return "border-cyan-500/35 bg-cyan-500/12 text-cyan-800 dark:text-cyan-300";
  }
  return "border-slate-500/35 bg-slate-500/12 text-slate-700 dark:text-slate-300";
}

function compareCommercialBadgeClass(policy: string): string {
  if (policy === "friendly") {
    return "border-emerald-500/35 bg-emerald-500/12 text-emerald-800 dark:text-emerald-300";
  }
  if (policy === "conditional") {
    return "border-amber-500/35 bg-amber-500/12 text-amber-800 dark:text-amber-300";
  }
  return "border-rose-500/35 bg-rose-500/12 text-rose-800 dark:text-rose-300";
}

const minVramId = computed(() => {
  if (props.models.length < 2) return "";
  let best = props.models[0];
  for (const m of props.models) {
    if (defaultVramGb(m) < defaultVramGb(best)) best = m;
  }
  return best.id;
});

const maxParamId = computed(() => {
  if (props.models.length < 2) return "";
  let best = props.models[0];
  for (const m of props.models) {
    if ((m.params_b || 0) > (best.params_b || 0)) best = m;
  }
  return (best.params_b || 0) > 0 ? best.id : "";
});

const gridColsClass = computed(() => {
  if (props.models.length >= 3) return "md:grid-cols-3";
  if (props.models.length === 2) return "md:grid-cols-2";
  return "grid-cols-1";
});
</script>

<template>
  <ModalDialog
    :open="open"
    title="多模型并排对比"
    :subtitle="
      maxActiveVramGb > 0
        ? `已选 ${models.length} / 3 款模型 · 参考卡总容量 ${maxActiveVramGb.toFixed(1)} GB`
        : `已选 ${models.length} / 3 款模型 · 并排核对显存、量化精度、模态与推荐显卡`
    "
    size="2xl"
    @update:open="emit('update:open', $event)"
  >
    <template #icon>
      <span class="recipe-dialog-mark"><Scale aria-hidden="true" /></span>
    </template>

    <div v-if="models.length === 0" class="recipe-compare-empty">
      <span class="recipe-dialog-mark"><Scale aria-hidden="true" /></span>
      <h3>尚未选择对比模型</h3>
      <p>点击配方卡片右上角的「对比」，可同时比较 2 至 3 款模型。</p>
    </div>

    <div v-else class="recipe-sheet compare-fields space-y-4 text-xs">
      <div class="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-nexus-border bg-nexus-elevated/70 px-3.5 py-2">
        <span class="text-nexus-muted">
          按默认参数比较空卡容量，部署时另计同卡占用。
        </span>
        <button
          type="button"
          class="inline-flex items-center gap-1 rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 text-[11px] text-nexus-muted hover:border-rose-500/40 hover:text-rose-600"
          @click="emit('clear')"
        >
          <Trash2 class="h-3 w-3" />
          清空对比清单
        </button>
      </div>

      <div class="grid grid-cols-1 gap-3.5" :class="gridColsClass">
        <article
          v-for="item in models"
          :key="item.id"
          class="compare-item flex min-w-0 flex-col justify-between rounded-2xl border border-nexus-border bg-nexus-elevated/45 p-4"
        >
          <div class="space-y-3">
            <!-- 模型标题与移除钮 -->
            <div class="flex items-start justify-between gap-2">
              <div class="min-w-0">
                <h4 class="line-clamp-3 text-sm font-semibold leading-snug text-nexus-text" :title="item.name">
                  {{ splitRecipeTitle(item.name).mainTitle }}
                </h4>
                <p
                  v-if="splitRecipeTitle(item.name).tagline"
                  class="mt-0.5 truncate text-[11px] font-medium text-sky-600/90 dark:text-sky-400/90"
                  :title="splitRecipeTitle(item.name).tagline"
                >
                  {{ splitRecipeTitle(item.name).tagline }}
                </p>
                <p v-if="item.model_repo" class="mt-0.5 truncate font-mono text-[11px] text-nexus-muted" :title="item.model_repo">
                  {{ item.model_repo }}
                </p>
              </div>
              <button
                type="button"
                aria-label="移出对比"
                title="移出对比"
                class="shrink-0 rounded-lg p-1 text-nexus-muted hover:bg-nexus-surface hover:text-nexus-text"
                @click="emit('remove', item.id)"
              >
                <X class="h-3.5 w-3.5" />
              </button>
            </div>

            <!-- 适配红绿灯与亮点徽章 -->
            <div class="flex flex-wrap items-center gap-1.5">
              <StatusBadge
                :tone="evaluateFit(item).tone"
                dot
                :label="evaluateFit(item).label"
                size="xs"
              />
              <StatusBadge
                v-if="item.id === minVramId"
                tone="success"
                label="最省显存"
                size="xs"
              />
              <StatusBadge
                v-if="item.id === maxParamId"
                tone="info"
                label="最大参数"
                size="xs"
              />
              <StatusBadge
                v-if="resolveModalityMeta(item).isUncensored"
                tone="danger"
                label="无审查"
                size="xs"
              >
                <template #icon><Flame class="h-2.5 w-2.5" /></template>
              </StatusBadge>
            </div>

            <!-- 核心参数对照表 -->
            <dl class="space-y-2 rounded-xl border border-nexus-border bg-nexus-surface p-3">
              <div
                v-if="resolveGuideTierMeta(item)"
                class="flex items-center justify-between gap-2 border-b border-dashed border-nexus-border pb-2"
                data-testid="compare-guide-tier"
              >
                <dt class="shrink-0 text-nexus-muted">推荐分级</dt>
                <dd class="flex flex-wrap items-center justify-end gap-1.5 text-right">
                  <span
                    class="inline-flex items-center rounded-md border px-1.5 py-0.5 text-[10px] font-semibold"
                    :class="compareTierBadgeClass(resolveGuideTierMeta(item)!.tier)"
                  >
                    {{ resolveGuideTierMeta(item)!.label }}
                  </span>
                  <span v-if="item.guide?.badge" class="text-[11px] font-medium text-nexus-text">
                    {{ item.guide.badge }}
                  </span>
                </dd>
              </div>
              <div
                v-if="resolveCommercialMeta(item)"
                class="flex items-center justify-between gap-2"
                data-testid="compare-guide-commercial"
              >
                <dt class="shrink-0 text-nexus-muted">商用合规</dt>
                <dd class="flex flex-wrap items-center justify-end gap-1.5 text-right">
                  <span
                    class="inline-flex items-center rounded-md border px-1.5 py-0.5 text-[10px] font-semibold"
                    :class="compareCommercialBadgeClass(resolveCommercialMeta(item)!.policy)"
                    :title="resolveCommercialMeta(item)!.title"
                  >
                    {{ resolveCommercialMeta(item)!.label }}
                  </span>
                  <span v-if="item.license_name" class="max-w-[10rem] truncate font-mono text-[10px] text-nexus-muted" :title="item.license_name">
                    {{ item.license_name }}
                  </span>
                </dd>
              </div>
              <div class="flex items-center justify-between gap-2">
                <dt class="inline-flex items-center gap-1 text-nexus-muted">
                  <Cpu class="h-3.5 w-3.5 text-sky-500" />
                  预计显存
                </dt>
                <dd class="font-mono font-semibold text-nexus-text tabular-nums">
                  {{ defaultVramGb(item) }} GB
                </dd>
              </div>
              <div v-if="hasAnyRamRequirement" class="flex items-center justify-between gap-2" data-testid="compare-ram-row">
                <dt class="inline-flex items-center gap-1 text-nexus-muted">
                  <Layers class="h-3.5 w-3.5 text-indigo-500" />
                  预计系统内存（RAM）
                </dt>
                <dd
                  class="text-right font-mono font-semibold tabular-nums"
                  :class="isRamExceededForCompare(item) ? 'text-rose-600 dark:text-rose-400' : 'text-nexus-text'"
                >
                  <template v-if="recipeRamBounds(item).estimatedRamGb > 0">
                    {{ recipeRamBounds(item).estimatedRamGb }} GiB
                    <span
                      v-if="recipeRamBounds(item).supportsLowRam && recipeRamBounds(item).minRamGb < recipeRamBounds(item).estimatedRamGb"
                      class="block text-[10px] font-normal text-nexus-muted"
                    >低内存最低 {{ recipeRamBounds(item).minRamGb }} GiB</span>
                  </template>
                  <span v-else class="font-sans text-[11px] font-normal text-nexus-muted">常规内存即可</span>
                </dd>
              </div>
              <div class="flex items-center justify-between gap-2">
                <dt class="inline-flex items-center gap-1 text-nexus-muted">
                  <HardDrive class="h-3.5 w-3.5 text-emerald-500" />
                  预计磁盘
                </dt>
                <dd
                  class="font-mono font-semibold tabular-nums"
                  :class="item.estimated_disk_gb > MAX_COLAB_DISK_GB ? 'text-rose-600 dark:text-rose-400' : 'text-nexus-text'"
                  :title="item.estimated_disk_gb > MAX_COLAB_DISK_GB ? '超出常见云端单盘 195 GB 红线（自有大容量主机不受此限）' : '处于常见云端单盘安全范围内'"
                >
                  {{ item.estimated_disk_gb }} GB
                  <span v-if="item.estimated_disk_gb > MAX_COLAB_DISK_GB" class="ml-0.5 text-[10px] font-normal">(云盘偏大)</span>
                </dd>
              </div>
              <div class="flex items-center justify-between gap-2">
                <dt class="inline-flex items-center gap-1 text-nexus-muted">
                  <Layers class="h-3.5 w-3.5 text-indigo-500" />
                  参数规模
                </dt>
                <dd class="font-mono text-nexus-text tabular-nums">
                  {{ item.params_b > 0 ? `${item.params_b}B` : "多模态专精" }}
                </dd>
              </div>
              <div class="flex items-center justify-between gap-2">
                <dt class="text-nexus-muted">默认量化</dt>
                <dd class="max-w-[60%] truncate font-mono text-[11px] text-nexus-text" :title="formatQuantLabel(item.default_quant)">
                  {{ item.default_quant || "bf16" }}
                </dd>
              </div>
              <div class="flex items-center justify-between gap-2">
                <dt class="text-nexus-muted">网关协议</dt>
                <dd class="max-w-[62%] truncate font-mono text-[10px] text-nexus-text" :title="resolveModalityMeta(item).protocolLabel">
                  {{ resolveModalityMeta(item).protocolLabel }}
                </dd>
              </div>
              <div class="flex items-center justify-between gap-2">
                <dt class="text-nexus-muted">推荐显卡</dt>
                <dd class="font-mono text-[11px] font-medium text-nexus-text">{{ item.default_gpu }}</dd>
              </div>
              <div
                v-if="resolveGuideSpeedMeta(item) || extractL4RecipeMeta(item)"
                class="space-y-1 border-t border-dashed border-nexus-border pt-2"
                data-testid="compare-guide-speed"
              >
                <div class="flex items-start justify-between gap-2">
                  <dt class="shrink-0 text-nexus-muted">
                    {{ resolveGuideSpeedMeta(item)?.pillLabel || extractL4RecipeMeta(item)?.speedSourceTag || "实测 / 速度口径" }}
                  </dt>
                  <dd class="text-right text-[11px] font-medium text-nexus-text">
                    <span
                      v-if="resolveGuideSpeedMeta(item)?.summaryText"
                      :class="resolveGuideSpeedMeta(item)?.verified ? 'text-emerald-700 dark:text-emerald-300' : 'text-nexus-text'"
                    >
                      {{ resolveGuideSpeedMeta(item)?.summaryText }}
                    </span>
                    <template v-else-if="extractL4RecipeMeta(item)">
                      {{ extractL4RecipeMeta(item)?.speedLabel }}
                      <span v-if="extractL4RecipeMeta(item)?.ttftLabel" class="block text-[10px] text-nexus-muted">
                        {{ extractL4RecipeMeta(item)?.ttftLabel }}
                      </span>
                    </template>
                  </dd>
                </div>
                <div
                  v-if="resolveGuideSpeedMeta(item)?.vramLedger || extractL4RecipeMeta(item)?.vramLedger"
                  class="text-[10px] leading-relaxed text-nexus-muted"
                >
                  显存账：{{ resolveGuideSpeedMeta(item)?.vramLedger || extractL4RecipeMeta(item)?.vramLedger }}
                </div>
              </div>
              <div class="flex items-center justify-between gap-2">
                <dt class="text-nexus-muted">模态 / 接口</dt>
                <dd class="text-right">
                  <div class="font-medium text-nexus-text">{{ resolveModalityMeta(item).categoryLabel }}</div>
                  <div class="font-mono text-[10px] text-nexus-muted">{{ resolveModalityMeta(item).endpointPath }}</div>
                </dd>
              </div>
            </dl>

            <!-- 能力微标签 -->
            <div v-if="extractRecipeCapabilityBadges(item).length > 0" class="flex flex-wrap gap-1.5">
              <span
                v-for="badge in extractRecipeCapabilityBadges(item)"
                :key="badge.label"
                class="rounded-md border border-nexus-border bg-nexus-surface px-2 py-0.5 text-[10px] font-medium text-nexus-text"
              >
                {{ badge.label }}
              </span>
            </div>

            <div
              v-if="item.guide?.why_choose || item.guide?.avoid_when"
              class="space-y-1.5 rounded-xl border border-nexus-border bg-nexus-surface/80 p-2.5 text-[11px] leading-relaxed"
              data-testid="compare-guide-advice"
            >
              <p v-if="item.guide?.why_choose" class="text-nexus-text">
                <span class="mr-1.5 inline-block rounded bg-nexus-accent-soft px-1.5 py-0.5 text-[10px] font-semibold text-nexus-accent">为什么选它</span>
                {{ item.guide.why_choose }}
              </p>
              <p v-if="item.guide?.avoid_when" class="border-l-2 border-amber-500/60 pl-2 text-nexus-secondary">
                <span class="mr-1 font-semibold text-amber-800 dark:text-amber-300">避坑 / 替代：</span>
                {{ item.guide.avoid_when }}
              </p>
            </div>
            <p v-else class="line-clamp-3 text-[11px] leading-relaxed text-nexus-muted">
              {{ item.description }}
            </p>
          </div>

          <!-- 底部操作钮 -->
          <div class="mt-4 flex flex-col gap-2 border-t border-nexus-border pt-3">
            <button
              v-if="evaluateFit(item).level === 'blocked'"
              type="button"
              class="inline-flex w-full items-center justify-center gap-1.5 rounded-xl border border-amber-500/40 bg-amber-500/12 px-3 py-2 font-semibold text-amber-700 transition hover:bg-amber-500/20 dark:text-amber-300"
              @click="emit('race', item)"
            >
              默认参数超出空卡安全线 · 去抢推荐显卡
              <ArrowRight class="h-3.5 w-3.5" />
            </button>
            <button
              type="button"
              class="nexus-btn-primary w-full py-2"
              @click="emit('deploy', item)"
            >
              <Rocket class="h-3.5 w-3.5" />
              一键部署此模型
            </button>
          </div>
        </article>
      </div>
    </div>

    <template #footer>
      <button type="button" class="nexus-btn-secondary" @click="emit('update:open', false)">
        关闭对比
      </button>
    </template>
  </ModalDialog>
</template>
