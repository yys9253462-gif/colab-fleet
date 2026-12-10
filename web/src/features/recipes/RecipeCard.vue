<script setup lang="ts">
// 单张开源模型配方卡片子组件（主标题+卖点拆分防截断、六模态语义图标含语音转写、旗舰推荐微标、紧凑量化徽记与防削半字简介框）
import { computed } from "vue";
import { safeHref } from "@/shared/utils/safeUrl";
import {
  ArrowRight,
  Check,
  Copy,
  Cpu,
  Download,
  Edit3,
  ExternalLink,
  Film,
  Flame,
  HardDrive,
  Image as ImageIcon,
  Layers,
  MessageSquare,
  Mic,
  Music,
  Rocket,
  Scale,
  SlidersHorizontal,
  Sparkles,
  Star,
  Trash2
} from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import StatusBadge, { type StatusTone } from "@/shared/components/StatusBadge.vue";
import {
  extractRecipeCapabilityBadges,
  formatCompactQuantTag,
  isFlagshipRecipe,
  isTranscriptionRecipe,
  splitRecipeTitle,
  type RecipeCapabilityBadge
} from "./vramEstimate";

type RecipeOut = components["schemas"]["RecipeOut"];

const props = defineProps<{
  recipe: RecipeOut;
  categoryLabel: string;
  fitLevel: "safe" | "tight" | "blocked" | "none";
  fitTone: StatusTone;
  fitLabel: string;
  referenceVramGb?: number;
  runningCount?: number;
  starred?: boolean;
  compared?: boolean;
  compareFull?: boolean;
  cloning?: boolean;
}>();

const emit = defineEmits<{
  (e: "matrix", rec: RecipeOut): void;
  (e: "clone", rec: RecipeOut): void;
  (e: "export", rec: RecipeOut): void;
  (e: "deploy", rec: RecipeOut): void;
  (e: "open-running", rec: RecipeOut): void;
  (e: "pick-capability", keyword: string): void;
  (e: "race", rec: RecipeOut): void;
  (e: "edit", rec: RecipeOut): void;
  (e: "delete", rec: RecipeOut): void;
  (e: "toggle-star", rec: RecipeOut): void;
  (e: "toggle-compare", rec: RecipeOut): void;
}>();

const CAP_TONE_CLASS: Record<RecipeCapabilityBadge["tone"], string> = {
  sky: "border-sky-500/30 bg-sky-500/10 text-sky-700 dark:text-sky-300",
  indigo: "border-indigo-500/30 bg-indigo-500/10 text-indigo-700 dark:text-indigo-300",
  emerald: "border-emerald-500/30 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300",
  amber: "border-amber-500/30 bg-amber-500/10 text-amber-700 dark:text-amber-300",
  rose: "border-rose-500/30 bg-rose-500/10 text-rose-700 dark:text-rose-300"
};

const MODALITY_BADGE_CLASS: Record<string, string> = {
  llm: "border-sky-500/30 bg-sky-500/10 text-sky-700 dark:text-sky-300",
  uncensored: "border-rose-500/35 bg-rose-500/12 text-rose-700 dark:text-rose-300",
  image: "border-violet-500/30 bg-violet-500/12 text-violet-700 dark:text-violet-300",
  video: "border-amber-500/35 bg-amber-500/12 text-amber-700 dark:text-amber-300",
  audio: "border-emerald-500/30 bg-emerald-500/12 text-emerald-700 dark:text-emerald-300",
  transcription: "border-teal-500/35 bg-teal-500/12 text-teal-700 dark:text-teal-300",
  custom: "border-indigo-500/30 bg-indigo-500/10 text-indigo-700 dark:text-indigo-300"
};

const titleParts = computed(() => splitRecipeTitle(props.recipe.name));
const capabilityBadges = computed(() => extractRecipeCapabilityBadges(props.recipe));
const isAsrRecipe = computed(() => isTranscriptionRecipe(props.recipe));
const isFlagship = computed(() => isFlagshipRecipe(props.recipe));
const compactQuantTag = computed(() => formatCompactQuantTag(props.recipe.default_quant));

const displayCategoryLabel = computed(() => (isAsrRecipe.value ? "语音转写" : props.categoryLabel));

const modalityBadgeClass = computed(() =>
  isAsrRecipe.value
    ? MODALITY_BADGE_CLASS.transcription
    : MODALITY_BADGE_CLASS[props.recipe.category] || MODALITY_BADGE_CLASS.custom
);

const topGlowClass = computed(() => {
  if (props.fitLevel === "safe") return "from-emerald-400/85 via-teal-400/65 to-transparent";
  if (props.fitLevel === "tight") return "from-amber-400/90 via-orange-400/65 to-transparent";
  if (props.fitLevel === "blocked") return "from-rose-500/85 via-rose-400/55 to-transparent";
  if (isAsrRecipe.value) return "from-teal-400/75 via-emerald-400/45 to-transparent";
  if (props.recipe.category === "image") return "from-violet-400/65 via-fuchsia-400/40 to-transparent";
  if (props.recipe.category === "video") return "from-amber-400/65 via-orange-400/40 to-transparent";
  if (props.recipe.category === "audio") return "from-emerald-400/65 via-teal-400/40 to-transparent";
  return "from-sky-400/55 via-indigo-400/40 to-transparent";
});

const vramPercent = computed<number | null>(() => {
  const refVram = Number(props.referenceVramGb) || 0;
  if (refVram <= 0) return null;
  return Math.round((props.recipe.estimated_vram_gb / refVram) * 100);
});

const vramBarClass = computed(() => {
  if (props.fitLevel === "blocked") return "bg-rose-500";
  if (props.fitLevel === "tight") return "bg-amber-400";
  return "bg-emerald-500";
});
</script>

<template>
  <article
    class="nexus-card-hover relative flex flex-col justify-between overflow-hidden rounded-2xl border bg-nexus-surface p-4"
    :class="compared ? 'border-sky-500/60 ring-1 ring-sky-500/25' : 'border-nexus-border'"
  >
    <!-- 顶部语义微光边线（3px 高辨识度） -->
    <div
      class="pointer-events-none absolute inset-x-0 top-0 h-[3px] bg-gradient-to-r"
      :class="topGlowClass"
    />

    <div class="space-y-2">
      <!-- 标题行：优雅拆分主名称 + 中文亮点副行，彻底消灭括号中段截断 -->
      <div class="flex items-start justify-between gap-2">
        <div class="min-w-0 flex-1">
          <div class="flex items-center gap-1.5">
            <h3 :title="recipe.name" class="truncate text-sm font-semibold leading-snug text-nexus-text">
              {{ titleParts.mainTitle }}
            </h3>
            <span
              v-if="isFlagship"
              title="同模态核心旗舰推荐标杆"
              class="inline-flex shrink-0 items-center gap-0.5 rounded-full border border-amber-500/35 bg-amber-500/12 px-1.5 py-0.5 text-[10px] font-semibold text-amber-700 dark:text-amber-300"
            >
              <Sparkles class="h-2.5 w-2.5" />
              旗舰
            </span>
            <span
              v-if="!recipe.builtin"
              class="shrink-0 rounded-full bg-amber-500/15 px-1.5 py-0.5 text-[10px] font-medium text-amber-600 dark:text-amber-300"
            >
              自定义
            </span>
          </div>
          <p
            v-if="titleParts.tagline"
            :title="titleParts.tagline"
            class="mt-0.5 truncate text-[11px] font-medium text-sky-600/90 dark:text-sky-400/90"
          >
            {{ titleParts.tagline }}
          </p>
          <div v-if="recipe.model_repo || recipe.params_b > 0" class="mt-0.5 flex items-center gap-1.5 text-[11px] text-nexus-muted">
            <a
              v-if="recipe.model_repo"
              :href="safeHref(recipe.source_url) || `https://huggingface.co/${recipe.model_repo}`"
              target="_blank"
              rel="noreferrer"
              class="inline-flex min-w-0 items-center gap-1 truncate font-mono hover:text-sky-500"
              :title="recipe.model_repo"
            >
              <span class="truncate">{{ recipe.model_repo }}</span>
              <ExternalLink class="h-2.5 w-2.5 shrink-0" />
            </a>
            <span v-if="recipe.params_b > 0" class="shrink-0 font-mono tabular-nums">· {{ recipe.params_b }}B</span>
          </div>
        </div>

        <div class="flex shrink-0 items-center gap-1.5 sm:gap-1">
          <button
            type="button"
            :title="starred ? '取消星标收藏' : '星标收藏并置顶'"
            :aria-label="starred ? '取消收藏' : '收藏模型'"
            class="inline-flex min-h-[36px] min-w-[36px] items-center justify-center rounded-lg border p-2 transition sm:min-h-[28px] sm:min-w-[28px] sm:p-1"
            :class="
              starred
                ? 'border-amber-500/40 bg-amber-500/12 text-amber-500'
                : 'border-transparent text-nexus-muted hover:border-nexus-border hover:bg-nexus-elevated hover:text-amber-500'
            "
            @click="emit('toggle-star', recipe)"
          >
            <Star class="h-3.5 w-3.5" :class="starred ? 'fill-amber-400 text-amber-500' : ''" />
          </button>
          <button
            type="button"
            :disabled="!compared && compareFull"
            :title="compared ? '移出并排对比' : compareFull ? '最多同时对比 3 款模型' : '加入并排对比'"
            class="inline-flex min-h-[36px] items-center gap-1 rounded-lg border px-2 py-1 text-[11px] font-medium transition disabled:cursor-not-allowed disabled:opacity-40 sm:min-h-[28px] sm:gap-0.5 sm:px-1.5 sm:text-[10px]"
            :class="
              compared
                ? 'border-sky-500/50 bg-sky-500/15 text-sky-600 dark:text-sky-300'
                : 'border-nexus-border bg-nexus-elevated/70 text-nexus-muted hover:border-sky-500/40 hover:text-nexus-text'
            "
            @click="emit('toggle-compare', recipe)"
          >
            <Check v-if="compared" class="h-3 w-3" />
            <Scale v-else class="h-3 w-3" />
            <span>{{ compared ? "已选" : "对比" }}</span>
          </button>
        </div>
      </div>

      <!-- 六模态专属微色徽章（含独立语音转写麦克风）+ 显存红绿灯 + 能力微标签 -->
      <div class="flex flex-wrap items-center gap-1">
        <span
          class="inline-flex items-center gap-1 rounded-full border px-2 py-0.5 text-[10px] font-medium leading-tight"
          :class="modalityBadgeClass"
        >
          <Mic v-if="isAsrRecipe" class="h-2.5 w-2.5" />
          <Flame v-else-if="recipe.category === 'uncensored'" class="h-2.5 w-2.5" />
          <ImageIcon v-else-if="recipe.category === 'image'" class="h-2.5 w-2.5" />
          <Film v-else-if="recipe.category === 'video'" class="h-2.5 w-2.5" />
          <Music v-else-if="recipe.category === 'audio'" class="h-2.5 w-2.5" />
          <Layers v-else-if="recipe.category === 'custom'" class="h-2.5 w-2.5" />
          <MessageSquare v-else class="h-2.5 w-2.5" />
          {{ displayCategoryLabel }}
        </span>
        <StatusBadge :tone="fitTone" dot :label="fitLabel" size="xs" />
        <button
          v-if="(runningCount || 0) > 0"
          type="button"
          title="该模型已有在线实例运行中，点击直达体验避免重复部署"
          class="inline-flex items-center gap-1 rounded-full border border-emerald-500/45 bg-emerald-500/15 px-2 py-0.5 text-[10px] font-semibold text-emerald-700 transition hover:bg-emerald-500/25 dark:text-emerald-300"
          @click="emit('open-running', recipe)"
        >
          <span class="h-1.5 w-1.5 animate-pulse rounded-full bg-emerald-500" />
          运行中{{ (runningCount || 0) > 1 ? ` ×${runningCount}` : "" }} · 去体验 →
        </button>
        <button
          v-for="cap in capabilityBadges"
          :key="cap.label"
          type="button"
          :title="`点击一键筛选所有「${cap.label}」模型`"
          class="inline-flex items-center rounded-full border px-1.5 py-0.5 text-[10px] font-medium leading-tight transition hover:brightness-110"
          :class="CAP_TONE_CLASS[cap.tone]"
          @click="emit('pick-capability', cap.label)"
        >
          {{ cap.label }}
        </button>
      </div>

      <!-- 简介精确双行截断（外层保等高、内层严格 2×20px=40px，彻底杜绝亮色 100% 字号露出第 3 行半截字头） -->
      <div class="min-h-[2.5rem]">
        <p :title="recipe.description" class="line-clamp-2 max-h-[2.5rem] text-xs leading-5 text-nexus-muted">
          {{ recipe.description }}
        </p>
      </div>

      <!-- 硬件门槛胶囊条 + 紧凑量化徽记 + 可视化显存占比进度条（含 92% 安全红线刻度） -->
      <div class="space-y-1.5 rounded-xl border border-nexus-border bg-nexus-elevated/75 px-3 py-2 text-xs">
        <div class="flex items-center justify-between gap-2">
          <div class="flex min-w-0 flex-wrap items-center gap-2 font-mono text-[11px] tabular-nums">
            <span class="inline-flex shrink-0 items-center gap-1 text-nexus-text" title="预计显存需求">
              <Cpu class="h-3.5 w-3.5 text-sky-500" />
              {{ recipe.estimated_vram_gb }}G
            </span>
            <span class="inline-flex shrink-0 items-center gap-1 text-nexus-text" title="预计磁盘占用">
              <HardDrive class="h-3.5 w-3.5 text-emerald-500" />
              {{ recipe.estimated_disk_gb }}G
            </span>
            <span
              v-if="compactQuantTag"
              title="默认权重精度档位"
              class="shrink-0 rounded border border-nexus-border bg-nexus-surface px-1.5 py-0.5 text-[9.5px] font-semibold text-nexus-text"
            >
              {{ compactQuantTag }}
            </span>
            <span class="truncate text-[10px] text-nexus-muted">{{ recipe.default_gpu }}</span>
          </div>
          <div class="flex shrink-0 items-center gap-1.5 sm:gap-1">
            <button
              type="button"
              title="导出脱敏配方模板（JSON）"
              aria-label="导出脱敏配方模板"
              class="inline-flex min-h-[34px] min-w-[34px] items-center justify-center rounded-md p-2 text-nexus-muted transition hover:bg-nexus-surface hover:text-sky-500 sm:min-h-[28px] sm:min-w-[28px] sm:p-1"
              @click="emit('export', recipe)"
            >
              <Download class="h-3.5 w-3.5 sm:h-3 sm:w-3" />
            </button>
            <button
              v-if="!recipe.builtin"
              type="button"
              title="编辑自定义配方"
              aria-label="编辑自定义配方"
              class="inline-flex min-h-[34px] min-w-[34px] items-center justify-center rounded-md p-2 text-nexus-muted transition hover:bg-nexus-surface hover:text-sky-500 sm:min-h-[28px] sm:min-w-[28px] sm:p-1"
              @click="emit('edit', recipe)"
            >
              <Edit3 class="h-3.5 w-3.5 sm:h-3 sm:w-3" />
            </button>
            <button
              v-if="!recipe.builtin"
              type="button"
              title="删除自定义配方"
              aria-label="删除自定义配方"
              class="ml-0.5 inline-flex min-h-[34px] min-w-[34px] items-center justify-center rounded-md p-2 text-nexus-muted transition hover:bg-rose-500/12 hover:text-rose-500 sm:ml-0 sm:min-h-[28px] sm:min-w-[28px] sm:p-1"
              @click="emit('delete', recipe)"
            >
              <Trash2 class="h-3.5 w-3.5 sm:h-3 sm:w-3" />
            </button>
          </div>
        </div>

        <!-- 参考显卡显存占比可视化条（92% 红线刻度清晰可见） -->
        <div v-if="vramPercent !== null" class="space-y-0.5">
          <div class="relative h-1.5 w-full overflow-hidden rounded-full bg-slate-200/80 dark:bg-slate-800">
            <div
              class="h-full rounded-full transition-all duration-300"
              :class="vramBarClass"
              :style="{ width: `${Math.min(100, Math.max(3, vramPercent))}%` }"
            />
            <span
              class="pointer-events-none absolute inset-y-0 w-[1.5px] bg-rose-500/80"
              style="left: 92%"
              title="92% 安全显存红线"
            />
          </div>
        </div>
      </div>
    </div>

    <!-- 底部紧凑操作栏（移动端热区 ≥38px，桌面保持精致紧凑） -->
    <div class="mt-3 flex items-center gap-1.5 border-t border-nexus-border pt-3 text-xs">
      <button
        type="button"
        title="六档显卡显存防爆预检矩阵"
        class="nexus-btn-secondary min-h-[38px] px-2.5 py-1.5 text-[11px] sm:min-h-0 sm:px-2"
        @click="emit('matrix', recipe)"
      >
        <SlidersHorizontal class="h-3.5 w-3.5 text-indigo-500" />
        测算
      </button>
      <button
        type="button"
        :disabled="cloning"
        title="克隆为可自定义编辑的本地副本"
        class="nexus-btn-secondary min-h-[38px] px-2.5 py-1.5 text-[11px] sm:min-h-0 sm:px-2"
        @click="emit('clone', recipe)"
      >
        <Copy class="h-3.5 w-3.5" />
        克隆
      </button>
      <button
        v-if="fitLevel === 'blocked'"
        type="button"
        title="当前在线显卡显存不足，自动带入目标显存规格去多区域并发抢大卡"
        class="inline-flex min-h-[38px] flex-1 items-center justify-center gap-1 rounded-xl border border-amber-500/45 bg-amber-500/12 px-2.5 py-1.5 text-[11px] font-semibold text-amber-700 transition hover:bg-amber-500/20 dark:text-amber-300 sm:min-h-0"
        @click="emit('race', recipe)"
      >
        去抢大卡
        <ArrowRight class="h-3.5 w-3.5" />
      </button>
      <button
        v-if="fitLevel === 'blocked'"
        type="button"
        title="仍可在向导中降量化或换卡部署"
        class="nexus-btn-primary min-h-[38px] px-2.5 py-1.5 text-[11px] sm:min-h-0"
        @click="emit('deploy', recipe)"
      >
        <Rocket class="h-3.5 w-3.5" />
        部署
      </button>
      <button
        v-else
        type="button"
        class="nexus-btn-primary min-h-[38px] flex-1 py-1.5 sm:min-h-0"
        @click="emit('deploy', recipe)"
      >
        <Rocket class="h-3.5 w-3.5" />
        一键部署
      </button>
    </div>
  </article>
</template>
