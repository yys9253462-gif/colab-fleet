<script setup lang="ts">
import { ChevronDown, ChevronUp, Cpu, Layers, Search, SlidersHorizontal, Star, X } from "lucide-vue-next";
import type { NoviceSceneFilter, useRecipeFilters } from "./useRecipeFilters";
import { RECIPE_GPU_TIER_OPTIONS } from "./vramEstimate";

const props = defineProps<{
  controls: ReturnType<typeof useRecipeFilters>["controls"];
  initialLoading: boolean;
  compareCount: number;
}>();
const emit = defineEmits<{ compare: []; clear: [] }>();

const {
  activeCategory, gpuTierFilter, sceneFilter, onlyStarred, onlyCustom, mobileFiltersOpen,
  activeAdvancedFilterCount, visibleCategoryTabs, categoryCounts, gpuTierCounts, customRecipesCount,
  starredIds, searchInputRef, searchQuery, sortBy, handleSearchEscape, toggleSceneFilter
} = props.controls;

const NOVICE_SCENE_CHIPS: ReadonlyArray<{ key: NoviceSceneFilter; label: string; hint: string }> = [
  { key: "light16", label: "≤16 GB 轻量入门", hint: "配方预估显存不超过 16 GB" },
  { key: "coding", label: "代码编程", hint: "擅长写代码、排障与架构生成" },
  { key: "thinking", label: "深度思考", hint: "具备慢思考链与复杂数学逻辑推理" },
  { key: "media", label: "视觉与音画", hint: "中文海报绘图、音画同生视频与声音克隆" },
  { key: "asr", label: "语音转写", hint: "Whisper 与 SenseVoice 多语种极速语音识别与字幕导出" }
] as const;
</script>

<template>
  <div class="nexus-card recipe-filters rounded-2xl text-xs">
    <div class="filter-top flex flex-wrap items-center justify-between gap-x-4 border-b border-nexus-border px-3 sm:px-4">
      <div class="model-types flex min-w-0 max-w-full items-center gap-3 overflow-x-auto sm:gap-4" role="group" aria-label="模型类型">
        <button
          v-for="tab in visibleCategoryTabs"
          :key="tab.key"
          type="button"
          :aria-pressed="activeCategory === tab.key"
          class="inline-flex min-h-11 shrink-0 items-center gap-1.5 whitespace-nowrap border-b-2 px-0.5 font-medium focus-visible:-outline-offset-2 sm:min-h-12 sm:text-sm"
          :class="activeCategory === tab.key ? 'border-nexus-accent text-nexus-accent' : 'border-transparent text-nexus-secondary hover:text-nexus-accent'"
          @click="activeCategory = tab.key"
        >
          {{ tab.label }}
          <span v-if="!initialLoading" class="type-count num-tabular">{{ categoryCounts[tab.key] || 0 }}</span>
        </button>
      </div>
      <div class="filter-search flex min-w-0 flex-1 flex-wrap items-center justify-end gap-2 py-2.5 sm:flex-none">
        <div class="relative min-w-0 basis-full sm:basis-auto sm:flex-1">
          <Search class="pointer-events-none absolute left-3 top-1/2 h-4 w-4 -translate-y-1/2 text-nexus-muted" />
          <input
            ref="searchInputRef"
            v-model="searchQuery"
            type="text"
            aria-label="搜索模型配方"
            placeholder="搜模型名、仓库、标签或显存（按 / 聚焦）..."
            class="nexus-input min-h-11 pl-9 pr-7 sm:min-h-9"
            @keydown.escape="handleSearchEscape"
          />
          <button
            v-if="searchQuery"
            type="button"
            aria-label="清空搜索"
            class="absolute right-0 top-1/2 inline-flex h-11 w-11 -translate-y-1/2 items-center justify-center rounded-md text-nexus-muted hover:text-nexus-text sm:h-8 sm:w-8"
            @click="searchQuery = ''"
          >
            <X class="h-4 w-4" />
          </button>
        </div>
        <select v-model="sortBy" aria-label="排序方式" class="nexus-select min-h-11 min-w-0 flex-1 sm:min-h-9 sm:w-auto sm:flex-none">
          <option value="default">旗舰推荐置顶</option>
          <option value="params_desc">参数量从大到小</option>
          <option value="vram_asc">显存从小到大</option>
          <option value="vram_desc">显存从大到小</option>
        </select>
        <button type="button" class="nexus-btn-secondary min-h-11 sm:hidden"
          :aria-expanded="mobileFiltersOpen" aria-controls="recipe-advanced"
          :class="{ 'text-nexus-accent': mobileFiltersOpen || activeAdvancedFilterCount }"
          @click="mobileFiltersOpen = !mobileFiltersOpen"
        >
          <SlidersHorizontal class="h-4 w-4" />
          高级筛选
          <span v-if="activeAdvancedFilterCount" class="num-tabular">{{ activeAdvancedFilterCount }}</span>
          <ChevronUp v-if="mobileFiltersOpen" class="h-3.5 w-3.5" />
          <ChevronDown v-else class="h-3.5 w-3.5" />
        </button>
      </div>
    </div>

    <div id="recipe-advanced" class="space-y-2 px-3 py-3 sm:px-4" :class="{ 'hidden sm:block': !mobileFiltersOpen }">
      <div class="flex flex-wrap items-center justify-between gap-1.5">
        <div class="filter-row" role="group" aria-label="显卡档位">
          <span class="filter-label"><Cpu class="h-3.5 w-3.5" />显卡档位</span>
          <button v-for="opt in RECIPE_GPU_TIER_OPTIONS" :key="opt.key" type="button"
            :title="opt.hint" :aria-pressed="gpuTierFilter === opt.key" @click="gpuTierFilter = opt.key">
            {{ opt.label }} <span class="num-tabular">{{ gpuTierCounts[opt.key] }}</span>
          </button>
        </div>
        <div class="filter-row">
          <button type="button" :aria-pressed="onlyStarred" @click="onlyStarred = !onlyStarred">
            <Star class="h-3.5 w-3.5" :class="onlyStarred ? 'fill-amber-400 text-amber-600' : ''" />
            仅看收藏 <span class="num-tabular">{{ starredIds.length }}</span>
          </button>
          <button type="button" :aria-pressed="onlyCustom" title="查看克隆副本、手工或社区导入的配方" @click="onlyCustom = !onlyCustom">
            <Layers class="h-3.5 w-3.5" />仅看自定义 <span class="num-tabular">{{ customRecipesCount }}</span>
          </button>
        </div>
      </div>
      <div class="filter-row" role="group" aria-label="常用场景">
        <span class="filter-label"><SlidersHorizontal class="h-3.5 w-3.5" />常用场景</span>
        <button v-for="sc in NOVICE_SCENE_CHIPS" :key="sc.key" type="button"
          :title="sc.hint" :aria-pressed="sceneFilter === sc.key" @click="toggleSceneFilter(sc.key)">
          {{ sc.label }}
        </button>
      </div>
    </div>

    <slot name="reference" />
    <div v-if="compareCount > 0" class="flex flex-wrap items-center gap-3 border-t border-nexus-border px-4 py-2 text-nexus-secondary">
      <span>已选 {{ compareCount }} 款模型待对比</span>
      <button type="button" class="min-h-11 font-semibold text-nexus-accent hover:underline sm:min-h-7" @click="emit('compare')">立即并排对比</button>
      <button type="button" class="min-h-11 text-nexus-muted hover:text-rose-600 sm:min-h-7" @click="emit('clear')">清空</button>
    </div>
  </div>
</template>

<style scoped>
.recipe-filters { container-type: inline-size; }
.type-count {
  min-width: 1.4rem;
  padding: .05rem .35rem;
  border-radius: .4rem;
  background: var(--nexus-elevated);
  font: 600 calc(.75rem * var(--nexus-font-scale))/1.45 var(--nexus-display);
}
.model-types [aria-pressed="true"] .type-count { background: var(--nexus-accent-soft); }
.filter-search { width: 100%; }
.filter-search input { background: var(--nexus-bg); }
.filter-search input:focus { background: var(--nexus-surface); }
@container (min-width: 68rem) {
  .filter-search { width: 39%; }
  .model-types { flex: 1; }
  .model-types button { min-height: 3.625rem; }
}
@container (max-width: 67.99rem) {
  .model-types { width: 100%; border-bottom: 1px solid var(--nexus-border); }
}
.filter-row {
  @apply flex flex-wrap items-center gap-x-1.5 gap-y-1;
}
.filter-label {
  @apply mr-2 inline-flex items-center gap-1.5 font-medium text-nexus-muted;
}
.filter-row button {
  @apply inline-flex min-h-11 items-center gap-1.5 rounded-lg border border-transparent px-2 font-medium text-nexus-secondary hover:bg-nexus-elevated sm:min-h-8 sm:px-2.5;
}
.filter-row button[aria-pressed="true"] {
  @apply border-nexus-accent/20 bg-nexus-accent-soft text-nexus-accent;
}
.filter-row .num-tabular { font-family: var(--nexus-display); color: var(--nexus-muted); }
.filter-row [aria-pressed="true"] .num-tabular { color: inherit; }
@media (max-width: 639px) {
  .filter-row .filter-label { width: 100%; margin-block: .35rem; }
}
</style>
