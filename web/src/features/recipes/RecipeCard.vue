<script setup lang="ts">
import { computed } from "vue";
import { safeHref } from "@/shared/utils/safeUrl";
import {
  ArrowRight, Check, Copy, Download, Edit3, ExternalLink, Rocket, Scale,
  SlidersHorizontal, Sparkles, Star, Trash2
} from "lucide-vue-next";
import ModelMark from "./ModelMark.vue";
import type { components } from "@/shared/api/schema.generated";
import StatusBadge, { type StatusTone } from "@/shared/components/StatusBadge.vue";
import {
  extractRecipeCapabilityBadges,
  formatCompactQuantTag,
  isFlagshipRecipe,
  isTranscriptionRecipe,
  splitRecipeTitle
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

const titleParts = computed(() => splitRecipeTitle(props.recipe.name));
const capabilityBadges = computed(() => extractRecipeCapabilityBadges(props.recipe));
const isAsrRecipe = computed(() => isTranscriptionRecipe(props.recipe));
const isFlagship = computed(() => isFlagshipRecipe(props.recipe));
const compactQuantTag = computed(() => formatCompactQuantTag(props.recipe.default_quant));

const displayCategoryLabel = computed(() => (isAsrRecipe.value ? "语音转写" : props.categoryLabel));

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
    class="recipe-card nexus-card-hover flex min-w-0 flex-col gap-3 rounded-2xl p-4 text-xs"
    :class="{ 'border-nexus-accent ring-1 ring-nexus-accent/30': compared }"
  >
    <header class="flex items-start gap-3">
      <ModelMark :kind="isAsrRecipe ? 'transcription' : recipe.category" class="h-10 w-10" />
      <div class="min-w-0 flex-1">
        <h3 :title="recipe.name" class="line-clamp-2 break-words text-base font-semibold leading-snug text-nexus-text">
          {{ titleParts.mainTitle }}
        </h3>
        <p v-if="titleParts.tagline" :title="titleParts.tagline" class="mt-0.5 truncate text-nexus-muted">
          {{ titleParts.tagline }}
        </p>
      </div>
      <div class="-mr-1.5 -mt-1.5 flex shrink-0 items-center">
        <button
          type="button"
          :title="starred ? '取消星标收藏' : '星标收藏并置顶'"
          :aria-label="starred ? '取消收藏' : '收藏模型'"
          :aria-pressed="!!starred"
          class="icon-action hover:text-amber-600"
          @click="emit('toggle-star', recipe)"
        >
          <Star class="h-4 w-4" :class="starred ? 'fill-amber-400 text-amber-600 dark:text-amber-300' : ''" />
        </button>
        <button
          type="button"
          :disabled="!compared && compareFull"
          :title="compared ? '移出并排对比' : compareFull ? '最多同时对比 3 款模型' : '加入并排对比'"
          :aria-pressed="!!compared"
          class="inline-flex min-h-11 items-center gap-1 rounded-md px-1.5 font-medium hover:bg-nexus-elevated disabled:cursor-not-allowed disabled:opacity-40 sm:min-h-8"
          :class="compared ? 'bg-nexus-accent-soft text-nexus-accent' : 'text-nexus-muted'"
          @click="emit('toggle-compare', recipe)"
        >
          <Check v-if="compared" class="h-3.5 w-3.5" />
          <Scale v-else class="h-3.5 w-3.5" />
          <span>{{ compared ? "已选" : "对比" }}</span>
        </button>
      </div>
    </header>

    <div v-if="recipe.model_repo || recipe.params_b > 0" class="flex min-w-0 items-center gap-2 text-nexus-muted">
      <a
        v-if="recipe.model_repo"
        :href="safeHref(recipe.source_url) || `https://huggingface.co/${recipe.model_repo}`"
        target="_blank"
        rel="noreferrer"
        class="inline-flex min-w-0 items-center gap-1 hover:text-nexus-accent hover:underline"
        :title="recipe.model_repo"
      >
        <span class="truncate">{{ recipe.model_repo }}</span>
        <ExternalLink class="h-3 w-3 shrink-0" />
      </a>
      <span v-if="recipe.params_b > 0" class="nexus-display ml-auto shrink-0 rounded-md bg-nexus-elevated px-2 py-0.5 font-semibold text-nexus-secondary">{{ recipe.params_b }}B</span>
    </div>

    <div class="model-tags flex flex-wrap items-center gap-1.5 font-medium text-nexus-secondary">
      <span class="text-nexus-muted">{{ displayCategoryLabel }}</span>
      <span v-if="isFlagship" title="同类模型中的旗舰推荐" class="inline-flex items-center gap-0.5 text-amber-700 dark:text-amber-300">
        <Sparkles class="h-3 w-3" />旗舰
      </span>
      <span v-if="!recipe.builtin" class="text-nexus-accent">自定义</span>
      <button
        v-for="cap in capabilityBadges"
        :key="cap.label"
        type="button"
        :title="`点击一键筛选所有「${cap.label}」模型`"
        class="rounded-md bg-nexus-elevated px-2 py-1 hover:bg-nexus-accent-soft hover:text-nexus-accent"
        @click="emit('pick-capability', cap.label)"
      >{{ cap.label }}</button>
      <button
        v-if="(runningCount || 0) > 0"
        type="button"
        title="该模型已有在线实例运行中，点击直达体验避免重复部署"
        class="inline-flex items-center gap-1 rounded-md bg-emerald-500/10 px-2 py-1 text-emerald-800 hover:bg-emerald-500/20 dark:text-emerald-300"
        @click="emit('open-running', recipe)"
      >
        运行中{{ (runningCount || 0) > 1 ? ` ×${runningCount}` : "" }} · 去体验
        <ArrowRight class="h-3 w-3" />
      </button>
    </div>

    <p :title="recipe.description" class="line-clamp-2 break-words leading-relaxed text-nexus-secondary">{{ recipe.description }}</p>

    <div class="mt-auto space-y-2.5">
      <dl class="specs num-tabular text-nexus-muted">
        <div title="预计显存需求">
          <dt>显存</dt><dd>{{ recipe.estimated_vram_gb }} GB</dd>
        </div>
        <div title="预计磁盘占用">
          <dt>磁盘</dt><dd>{{ recipe.estimated_disk_gb }} GB</dd>
        </div>
        <div v-if="compactQuantTag" title="默认权重精度档位">
          <dt>精度</dt><dd>{{ compactQuantTag }}</dd>
        </div>
      </dl>
      <div v-if="vramPercent !== null" class="relative h-1.5 overflow-hidden rounded-full bg-nexus-elevated"
        :title="`预计占参考卡显存的 ${vramPercent}%`">
        <div class="h-full rounded-full" :class="vramBarClass"
          :style="{ width: `${Math.min(100, Math.max(3, vramPercent))}%` }" />
        <span class="absolute inset-y-0 w-0.5 bg-rose-500/80" style="left: 92%" title="92% 安全显存红线" />
      </div>
      <div class="flex flex-wrap items-center justify-between gap-1.5">
        <span class="min-w-0 truncate text-nexus-secondary" :title="recipe.default_gpu">{{ recipe.default_gpu }}</span>
        <span class="inline-flex min-w-0 flex-wrap items-center gap-1.5">
          <span v-if="vramPercent !== null" class="nexus-display text-nexus-muted" :title="`预计占参考卡显存的 ${vramPercent}%`">{{ vramPercent }}%</span>
          <StatusBadge :tone="fitTone" dot :label="fitLabel" size="xs" />
        </span>
      </div>
    </div>

    <div v-if="!recipe.builtin" class="flex flex-wrap gap-2">
      <button type="button" title="编辑自定义配方" aria-label="编辑自定义配方" class="nexus-btn-secondary flex-1" @click="emit('edit', recipe)">
        <Edit3 class="h-3.5 w-3.5" />编辑配方
      </button>
      <button type="button" title="删除自定义配方" aria-label="删除自定义配方" class="nexus-btn-danger flex-1" @click="emit('delete', recipe)">
        <Trash2 class="h-3.5 w-3.5" />删除配方
      </button>
    </div>
    <footer class="model-actions" :class="{ 'needs-gpu': fitLevel === 'blocked' }">
      <button
        type="button" title="导出脱敏配方模板（JSON）" aria-label="导出脱敏配方模板"
        class="icon-action border border-nexus-border hover:text-nexus-accent" @click="emit('export', recipe)"
      >
        <Download class="h-4 w-4" />
      </button>
      <button type="button" title="六档显卡显存预检矩阵" class="nexus-btn-secondary px-2" @click="emit('matrix', recipe)">
        <SlidersHorizontal class="h-3.5 w-3.5" :class="{ 'hidden 2xl:block': fitLevel === 'blocked' }" />
        测算
      </button>
      <button type="button" :disabled="cloning" title="克隆为可自定义编辑的本地副本" class="nexus-btn-secondary px-2" @click="emit('clone', recipe)">
        <Copy class="h-3.5 w-3.5" :class="{ 'hidden 2xl:block': fitLevel === 'blocked' }" />
        克隆
      </button>
      <button
        v-if="fitLevel === 'blocked'"
        type="button" title="预估显存需求超过参考卡安全线，按所需容量抢卡"
        class="nexus-btn-secondary flex-auto px-2 text-amber-800 dark:text-amber-300"
        @click="emit('race', recipe)"
      >
        去抢大卡
        <ArrowRight class="hidden h-3.5 w-3.5 2xl:block" />
      </button>
      <button
        type="button" class="nexus-btn-primary flex-auto px-2"
        :title="fitLevel === 'blocked' ? '仍可在向导中降量化或换卡部署' : undefined"
        @click="emit('deploy', recipe)"
      >
        <Rocket class="h-3.5 w-3.5" />
        {{ fitLevel === "blocked" ? "部署" : "一键部署" }}
      </button>
    </footer>
  </article>
</template>

<style scoped>
.icon-action {
  @apply inline-flex h-11 w-11 items-center justify-center rounded-md text-nexus-muted hover:bg-nexus-elevated sm:h-8 sm:w-8;
}
.recipe-card { container-type: inline-size; }
.recipe-card h3 { overflow-wrap: anywhere; }
.model-tags { font-size: calc(.75rem * var(--nexus-font-scale)); }
.specs {
  display: grid;
  grid-auto-columns: minmax(0, 1fr);
  grid-auto-flow: column;
  padding: .65rem 0;
  background: var(--nexus-bg);
  border: 1px solid var(--nexus-border);
  border-radius: .75rem;
}
.specs > div { padding-inline: clamp(.375rem, 3.4cqi, .875rem); }
.specs > div + div { border-inline-start: 1px solid var(--nexus-border); }
dt { font-size: calc(.75rem * var(--nexus-font-scale)); }
dd {
  margin-top: .15rem;
  font: 600 calc(.9375rem * var(--nexus-font-scale))/1.3 var(--nexus-display);
  color: var(--nexus-text);
  overflow-wrap: anywhere;
}
.model-actions {
  display: grid;
  grid-template-columns: auto 1fr 1fr 1.55fr;
  align-items: stretch;
  gap: .4rem;
  border-top: 1px solid var(--nexus-border);
  padding-top: .8rem;
}
.model-actions button { min-width: 0; white-space: nowrap; }
.model-actions .icon-action { height: auto; }
.model-actions.needs-gpu { grid-template-columns: auto 1fr 1fr 1.4fr 1.15fr; }
@container (max-width: 21rem) {
  .model-actions > button:not(:first-child) { padding-inline: .25rem; }
  .model-actions > button:nth-child(2) svg, .model-actions > button:nth-child(3) svg { display: none; }
  .model-actions.needs-gpu { grid-template-columns: auto 1fr 1fr 1.55fr; }
  .model-actions.needs-gpu > button:last-child { grid-column: 1/-1; }
}
@media (max-width: 639px) {
  .model-tags button { min-height: 44px; }
}
</style>
