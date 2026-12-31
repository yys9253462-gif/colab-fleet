<script setup lang="ts">
import {
  Brain, CheckCircle2, ChevronDown, ChevronUp, Code2, Cpu, Feather, Images, Layers, Mic,
  Search, ShieldCheck, SlidersHorizontal, Sparkles, Star, X
} from "lucide-vue-next";
import RecipeCategoryIcon from "./RecipeCategoryIcon.vue";
import { RECIPE_ENGINE_FILTER_OPTIONS, type NoviceSceneFilter, type useRecipeFilters } from "./useRecipeFilters";
import { RECIPE_GPU_TIER_OPTIONS } from "./vramEstimate";

const props = defineProps<{
  controls: ReturnType<typeof useRecipeFilters>["controls"];
  initialLoading: boolean;
  compareCount: number;
}>();
const emit = defineEmits<{ compare: []; clear: [] }>();

const {
  activeCategory, gpuTierFilter, engineFilter, sceneFilter, onlyStarred, onlyCustom,
  onlyRecommended, onlyVerifiedSpeed, onlyCommercialFriendly, mobileFiltersOpen,
  activeAdvancedFilterCount, visibleCategoryTabs, categoryCounts, gpuTierCounts, engineCounts, customRecipesCount,
  recommendedCount, verifiedSpeedCount, commercialFriendlyCount,
  starredIds, searchInputRef, searchQuery, sortBy, handleSearchEscape, toggleSceneFilter
} = props.controls;

const NOVICE_SCENE_CHIPS: ReadonlyArray<{ key: NoviceSceneFilter; icon: typeof Feather; label: string; hint: string }> = [
  { key: "light16", icon: Feather, label: "≤16 GB 轻量入门", hint: "默认参数的显存预估不超过 16 GB" },
  { key: "coding", icon: Code2, label: "代码编程", hint: "擅长写代码、排障与架构生成" },
  { key: "thinking", icon: Brain, label: "深度思考", hint: "具备慢思考链与复杂数学逻辑推理" },
  { key: "media", icon: Images, label: "视觉与音画", hint: "中文海报绘图、音画同生视频与声音克隆" },
  { key: "asr", icon: Mic, label: "语音转写", hint: "Whisper 与 SenseVoice 多语种极速语音识别与字幕导出" }
] as const;
</script>

<template>
  <div class="nexus-card recipe-filters rounded-2xl text-xs">
    <div class="model-types" :class="{ 'has-custom': visibleCategoryTabs.length > 6 }" role="group" aria-label="模型类型">
      <button
        v-for="tab in visibleCategoryTabs"
        :key="tab.key"
        type="button"
        :aria-pressed="activeCategory === tab.key"
        @click="activeCategory = tab.key"
      >
        <RecipeCategoryIcon :category="tab.key" />
        <span class="type-label">{{ tab.label }}</span>
        <span v-if="!initialLoading" class="type-count num-tabular">{{ categoryCounts[tab.key] || 0 }}</span>
      </button>
    </div>
    <div class="filter-body">
      <div class="filter-search flex min-w-0 flex-wrap items-center gap-2">
        <div class="relative min-w-0 basis-full sm:basis-auto sm:flex-1">
          <Search class="pointer-events-none absolute left-3 top-1/2 h-4 w-4 -translate-y-1/2 text-nexus-muted" />
          <input
            ref="searchInputRef"
            v-model="searchQuery"
            type="text"
            aria-label="搜索模型配方"
            placeholder="搜模型名、场景、速度或商用条件（如 中文海报 / 克隆 / 商用）"
            title="搜索模型名、仓库、适用场景、实测速度或商用条件，按 / 聚焦"
            aria-keyshortcuts="/"
            class="nexus-input min-h-11 pl-9 pr-7 sm:min-h-9"
            @keydown.escape="handleSearchEscape"
          />
          <kbd v-if="!searchQuery" aria-hidden="true">/</kbd>
          <button
            v-else
            type="button"
            aria-label="清空搜索"
            class="absolute right-0 top-1/2 inline-flex h-11 w-11 -translate-y-1/2 items-center justify-center rounded-md text-nexus-muted hover:text-nexus-text sm:h-8 sm:w-8"
            @click="searchQuery = ''"
          >
            <X class="h-4 w-4" />
          </button>
        </div>
        <select v-model="sortBy" aria-label="排序方式" class="nexus-select min-h-11 min-w-0 flex-1 sm:min-h-9 sm:w-auto sm:flex-none">
          <option value="default">推荐优先（默认）</option>
          <option value="vram_asc">显存从小到大</option>
          <option value="vram_desc">显存从大到小</option>
          <option value="params_desc">参数量从大到小</option>
          <option value="name_asc">名称顺序 A→Z</option>
          <option value="newest">最新收录优先</option>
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

      <div id="recipe-advanced" :class="{ open: mobileFiltersOpen }">
        <div class="filter-row tiers" role="group" aria-label="显卡档位">
          <span class="filter-label"><Cpu />显卡档位</span>
          <button v-for="opt in RECIPE_GPU_TIER_OPTIONS" :key="opt.key" type="button"
            :title="opt.hint" :aria-pressed="gpuTierFilter === opt.key" @click="gpuTierFilter = opt.key">
            {{ opt.label }} <span class="num-tabular">{{ gpuTierCounts[opt.key] }}</span>
          </button>
        </div>
        <div v-if="engineFilter && engineCounts" class="filter-row engines" role="group" aria-label="推理引擎">
          <span class="filter-label"><Layers />推理引擎</span>
          <button
            v-for="eng in RECIPE_ENGINE_FILTER_OPTIONS"
            :key="eng.key"
            type="button"
            :data-testid="`filter-engine-${eng.key}`"
            :title="eng.hint"
            :aria-pressed="engineFilter === eng.key"
            @click="engineFilter = eng.key"
          >
            {{ eng.label }} <span class="num-tabular">{{ engineCounts[eng.key] || 0 }}</span>
          </button>
        </div>
        <div class="filter-row scenes" role="group" aria-label="常用场景">
          <span class="filter-label"><SlidersHorizontal />常用场景</span>
          <button v-for="sc in NOVICE_SCENE_CHIPS" :key="sc.key" type="button"
            :title="sc.hint" :aria-pressed="sceneFilter === sc.key" @click="toggleSceneFilter(sc.key)">
            <component :is="sc.icon" aria-hidden="true" />{{ sc.label }}
          </button>
        </div>
        <div class="filter-row guide-picks" role="group" aria-label="选型快筛">
          <span class="filter-label"><Sparkles />选型快筛</span>
          <button
            type="button"
            data-testid="filter-only-recommended"
            title="只看推荐分级为首推王者与强力推荐的主力模型"
            :aria-pressed="onlyRecommended"
            @click="onlyRecommended = !onlyRecommended"
          >
            <Sparkles class="guide-icon-rec" aria-hidden="true" />
            仅看首推/强推 <span class="num-tabular">{{ recommendedCount }}</span>
          </button>
          <button
            type="button"
            data-testid="filter-only-verified"
            title="只看具备真机实测速度记录的模型"
            :aria-pressed="onlyVerifiedSpeed"
            @click="onlyVerifiedSpeed = !onlyVerifiedSpeed"
          >
            <CheckCircle2 class="guide-icon-verified" aria-hidden="true" />
            仅看真机实测 <span class="num-tabular">{{ verifiedSpeedCount }}</span>
          </button>
          <button
            type="button"
            data-testid="filter-only-commercial"
            title="只看无门槛商用友好（Apache-2.0 / MIT / OpenMDW 等）模型"
            :aria-pressed="onlyCommercialFriendly"
            @click="onlyCommercialFriendly = !onlyCommercialFriendly"
          >
            <ShieldCheck class="guide-icon-commercial" aria-hidden="true" />
            仅看商用友好 <span class="num-tabular">{{ commercialFriendlyCount }}</span>
          </button>
        </div>
        <div class="filter-row personal">
          <button type="button" :aria-pressed="onlyStarred" @click="onlyStarred = !onlyStarred">
            <Star :class="{ 'fill-amber-400': onlyStarred }" />
            仅看收藏 <span class="num-tabular">{{ starredIds.length }}</span>
          </button>
          <button type="button" :aria-pressed="onlyCustom" title="查看克隆副本、手工或社区导入的配方" @click="onlyCustom = !onlyCustom">
            <Layers />仅看自定义 <span class="num-tabular">{{ customRecipesCount }}</span>
          </button>
        </div>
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
.recipe-filters {
  container-type: inline-size;
  --gutter: clamp(.625rem, 1.3cqi, 1.125rem);
}
.model-types {
  display: grid;
  grid-auto-flow: column;
  grid-auto-columns: minmax(0, 1fr);
  padding: var(--gutter) var(--gutter) 0;
  gap: clamp(.4rem, .8cqi, .875rem);
}
.model-types button {
  display: flex;
  align-items: center;
  gap: clamp(.375rem, .7cqi, .75rem);
  min-height: 4rem;
  padding: .5rem clamp(.5rem, 1cqi, 1rem);
  border-radius: 13px;
  border: 1px solid var(--nexus-border);
  background: linear-gradient(115deg, var(--nexus-bg), var(--nexus-card-bg));
  font-size: calc(.875rem * var(--nexus-font-scale));
  font-weight: 650;
  line-height: 1.4;
  color: var(--nexus-text);
}
.type-label { text-wrap: balance; }
.type-count {
  margin-left: auto;
  padding: .125rem .5rem;
  text-align: center;
  border-radius: 8px;
  font: 600 calc(.8125rem * var(--nexus-font-scale))/1.4 var(--nexus-display);
  color: var(--nexus-secondary);
  background: var(--nexus-elevated);
}
.model-types button[aria-pressed="true"] {
  color: white;
  border-color: transparent;
  background:
    radial-gradient(circle at 94% 136%, transparent 3.5rem, #ffffff32 3.56rem, transparent 3.62rem 4.35rem, #ffffff24 4.41rem, transparent 4.47rem),
    linear-gradient(116deg, #2148c9, #2268ed 78%, #2e7bf2) border-box;
  box-shadow: var(--nexus-shadow-glow);
}
.model-types [aria-pressed="true"] svg { color: white; --ink: #2456d7; filter: none; }
.model-types [aria-pressed="true"] .type-count { color: white; background: #fff3; }
.filter-body {
  display: grid;
  grid-template-columns: 1fr minmax(26rem, 37%);
  grid-template-areas: "tiers query" "engines engines" "scenes personal" "guide-picks guide-picks";
  gap: .625rem 1rem;
  padding: 1rem var(--gutter);
}
.filter-search { grid-area: query; }
.filter-search input { background: var(--nexus-bg); }
.filter-search input:focus { background: var(--nexus-surface); }
.filter-search kbd {
  position: absolute;
  right: .625rem;
  top: 50%;
  transform: translateY(-50%);
  padding: 0 .375rem;
  border-radius: 5px;
  border: 1px solid var(--nexus-border-strong);
  color: var(--nexus-muted);
  background: var(--nexus-card-bg);
  pointer-events: none;
}
#recipe-advanced { display: contents; }
.tiers { grid-area: tiers; }
.engines { grid-area: engines; }
.scenes { grid-area: scenes; }
.guide-picks { grid-area: guide-picks; }
.personal { grid-area: personal; justify-content: flex-end; }
.filter-row { display: flex; align-items: center; flex-wrap: wrap; gap: .5rem; }
.filter-row svg { width: .95rem; height: .95rem; flex: none; }
.filter-label, .filter-row button {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: .375rem;
  font-weight: 550;
}
.filter-label { margin-right: .5rem; color: var(--nexus-muted); }
.filter-label svg { color: var(--nexus-accent); }
.filter-row button {
  min-height: 2.125rem;
  background: var(--nexus-bg);
  color: var(--nexus-secondary);
  border: 1px solid transparent;
  border-radius: 9px;
  padding: .25rem .75rem;
}
.tiers button, .engines button, .personal button, .guide-picks button {
  background: var(--nexus-card-bg);
  border-color: var(--nexus-border);
}
.guide-picks .guide-icon-rec { color: #d97706; }
.guide-picks .guide-icon-verified { color: #059669; }
.guide-picks .guide-icon-commercial { color: #0284c7; }
html.dark .guide-picks .guide-icon-rec { color: #fbbf24; }
html.dark .guide-picks .guide-icon-verified { color: #34d399; }
html.dark .guide-picks .guide-icon-commercial { color: #38bdf8; }
.filter-row .num-tabular {
  padding-left: .375rem;
  border-left: 1px solid var(--nexus-border);
  font: 600 calc(.75rem * var(--nexus-font-scale))/1.2 var(--nexus-display);
  color: var(--nexus-muted);
}
.scenes button { border-radius: 2rem; }
.scenes button svg { color: var(--nexus-muted); }
.personal button:first-child svg { color: #d98a06; }
.personal button:last-child svg { color: var(--nexus-accent); }
.filter-row button[aria-pressed="true"] {
  color: var(--nexus-accent);
  background: var(--nexus-accent-soft);
  border-color: rgb(var(--nexus-accent-rgb) / .45);
}
.filter-row [aria-pressed="true"] .num-tabular, .scenes [aria-pressed="true"] svg { color: inherit; }
@media (hover: hover) {
  .model-types button:hover, .filter-row button:hover { border-color: var(--nexus-accent); }
  .model-types [aria-pressed="false"]:hover { box-shadow: var(--nexus-shadow-card-hover); color: var(--nexus-accent); }
}
@container (max-width: 81rem) {
  .model-types svg { width: 1.875rem; }
  .filter-row button { padding-inline: .5rem; }
  .filter-row { gap: .375rem; }
  .filter-label { margin-right: .125rem; }
}
@container (max-width: 70rem) {
  .filter-body {
    grid-template-columns: minmax(0, 1fr) auto;
    grid-template-areas: "query personal" "tiers tiers" "engines engines" "scenes scenes" "guide-picks guide-picks";
  }
  .model-types button { min-height: 3.5rem; font-size: var(--nexus-label-size); }
  .type-count { padding-inline: .375rem; }
}
@container (61rem < width <= 70rem) or (max-width: 33rem) {
  .model-types button {
    display: grid;
    grid-template-columns: auto 1fr;
    row-gap: .125rem;
    padding: .5rem .75rem;
  }
  .model-types svg { width: 1.625rem; }
  .type-label { grid-column: 1 / -1; grid-row: 2; }
}
@container (max-width: 61rem) {
  .model-types { grid-auto-flow: row; grid-template-columns: repeat(3, minmax(0, 1fr)); }
  .has-custom { grid-template-columns: repeat(12, minmax(0, 1fr)); }
  .has-custom button { grid-column: span 3; }
  .has-custom button:nth-child(n+5) { grid-column: span 4; }
}
@container (max-width: 46rem) {
  .filter-body { grid-template-columns: minmax(0, 1fr); grid-template-areas: "query" "tiers" "engines" "scenes" "guide-picks" "personal"; }
  .filter-label { width: 100%; justify-content: flex-start; }
  .personal { justify-content: flex-start; }
  .model-types, .has-custom { grid-template-columns: repeat(3, minmax(0, 1fr)); }
  .has-custom button:nth-child(n) { grid-column: auto; }
  .has-custom button:last-child { grid-column: 1 / -1; }
}
@container (max-width: 33rem) {
  .model-types button { min-width: 0; padding-inline: .375rem; }
  .model-types.has-custom button:last-child { display: flex; }
  .type-count { font-size: calc(.75rem * var(--nexus-font-scale)); }
  .filter-body { padding-block: .75rem; }
  .filter-row button { flex: 1 1 auto; min-height: 2.75rem; }
}
@media (max-width: 639px) {
  .filter-body:has(#recipe-advanced:not(.open)) { display: block; }
  #recipe-advanced:not(.open), .filter-search kbd { display: none; }
}
</style>
