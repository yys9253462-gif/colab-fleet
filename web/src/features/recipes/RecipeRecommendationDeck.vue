<script setup lang="ts">
// 顶部「智能选型决策台（一键抄作业）」组件：零侵入联动显卡视角，严守不占用 article / h3 / 精确「一键部署」文案红线
import { computed, ref, watch } from "vue";
import {
  ChevronDown,
  ChevronUp,
  Compass,
  Cpu,
  Crosshair,
  Filter,
  Info,
  Rocket,
  Sparkles
} from "lucide-vue-next";
import { safeLocal } from "@/shared/utils/safeStorage";
import {
  defaultVramGb,
  splitRecipeTitle,
  type RecipeGpuTierFilter
} from "./vramEstimate";
import {
  DECK_GPU_PERSPECTIVE_OPTIONS,
  normalizeDeckGpuTier,
  pickRecommendedDeck,
  type RecipeWithGuide
} from "./recipeGuide";

const COLLAPSED_STORAGE_KEY = "nexus_v2_recipe_deck_collapsed";

const props = withDefaults(
  defineProps<{
    recipes: RecipeWithGuide[];
    activeCategory: string;
    onlineGpuType?: string;
    onlineNodeLabel?: string;
    activeListGpuTier?: RecipeGpuTierFilter;
    isSearching?: boolean;
    onlyStarred?: boolean;
    onlyCustom?: boolean;
  }>(),
  {
    onlineGpuType: "",
    onlineNodeLabel: "",
    activeListGpuTier: "all",
    isSearching: false,
    onlyStarred: false,
    onlyCustom: false
  }
);

const emit = defineEmits<{
  (e: "deploy", recipe: RecipeWithGuide): void;
  (e: "locate", recipe: RecipeWithGuide): void;
  (e: "apply-gpu-tier", tier: RecipeGpuTierFilter): void;
}>();

function readInitialCollapsed(): boolean {
  try {
    return safeLocal.getItem(COLLAPSED_STORAGE_KEY) === "1";
  } catch {
    return false;
  }
}

const userCollapsed = ref<boolean>(readInitialCollapsed());
const manualExpandOverride = ref(false);
const userPickedTier = ref(false);

const onlinePerspectiveTier = computed<RecipeGpuTierFilter>(() =>
  props.onlineGpuType ? normalizeDeckGpuTier(props.onlineGpuType) : "all"
);

const selectedGpuTier = ref<RecipeGpuTierFilter>(onlinePerspectiveTier.value);

// 在线参考显卡变化且用户未手工切换其他预演视角时，自动跟随当前在线卡
watch(onlinePerspectiveTier, (nextTier) => {
  if (!userPickedTier.value) {
    selectedGpuTier.value = nextTier;
  }
});

const autoCompactReason = computed<string>(() => {
  if (props.isSearching) return "当前处于关键词搜索中";
  if (props.onlyStarred) return "当前仅看收藏模型";
  if (props.onlyCustom || props.activeCategory === "custom") return "当前专注浏览自定义配方";
  return "";
});

const isAutoCompacted = computed(() => Boolean(autoCompactReason.value));

// 退出自动退让场景时复位临时展开标记
watch(isAutoCompacted, (compacted) => {
  if (!compacted) manualExpandOverride.value = false;
});

const isExpanded = computed(() => {
  if (isAutoCompacted.value) return manualExpandOverride.value;
  return !userCollapsed.value;
});

function toggleCollapsed(): void {
  if (isAutoCompacted.value) {
    manualExpandOverride.value = !manualExpandOverride.value;
    return;
  }
  userCollapsed.value = !userCollapsed.value;
  safeLocal.setItem(COLLAPSED_STORAGE_KEY, userCollapsed.value ? "1" : "0");
}

function selectPerspectiveTier(tier: RecipeGpuTierFilter): void {
  userPickedTier.value = true;
  selectedGpuTier.value = tier;
}

const matchedOnlineGpu = computed(
  () => onlinePerspectiveTier.value !== "all" && selectedGpuTier.value === onlinePerspectiveTier.value
);

const deckItems = computed(() =>
  pickRecommendedDeck(props.recipes, props.activeCategory, selectedGpuTier.value)
);

const currentTierOption = computed(
  () => DECK_GPU_PERSPECTIVE_OPTIONS.find((opt) => opt.key === selectedGpuTier.value) || DECK_GPU_PERSPECTIVE_OPTIONS[0]
);

const canSyncListFilter = computed(() => selectedGpuTier.value !== "all");
const isListSyncedWithDeck = computed(
  () => selectedGpuTier.value !== "all" && props.activeListGpuTier === selectedGpuTier.value
);

const categorySummaryLabel = computed(() => {
  const map: Record<string, string> = {
    all: "全赛道代表王牌",
    llm: "大语言模型精选",
    uncensored: "无审查模型精选",
    image: "图像生成精选",
    video: "视频生成精选",
    audio: "语音与音乐精选"
  };
  return map[props.activeCategory] || "场景精选推荐";
});

const isVideoOnT4Empty = computed(
  () => props.activeCategory === "video" && selectedGpuTier.value === "t4" && deckItems.value.length === 0
);
</script>

<template>
  <section
    class="nexus-card recommendation-deck"
    :class="{ 'is-collapsed': !isExpanded }"
    data-testid="recipe-recommendation-deck"
    aria-label="智能选型决策台"
  >
    <!-- 折叠态 / 搜索过滤自动退让态：1 行极简紧凑提示条 -->
    <div v-if="!isExpanded" class="deck-compact-bar">
      <div class="deck-compact-left">
        <span class="deck-emblem-sm" aria-hidden="true">
          <Compass class="h-3.5 w-3.5" />
        </span>
        <span class="deck-compact-title">智能选型决策台</span>
        <span class="deck-compact-sub">
          <template v-if="isAutoCompacted">
            {{ autoCompactReason }} · 已自动收起以便直览结果
          </template>
          <template v-else>
            {{ categorySummaryLabel }} · 当前视角 {{ currentTierOption.shortLabel }}（{{ deckItems.length }} 款首推）
          </template>
        </span>
      </div>
      <button
        type="button"
        class="deck-toggle-btn"
        data-testid="deck-toggle-collapse"
        :aria-expanded="false"
        @click="toggleCollapsed"
      >
        <span>展开一键抄作业</span>
        <ChevronDown class="h-3.5 w-3.5" />
      </button>
    </div>

    <!-- 展开态：完整决策台 -->
    <template v-else>
      <div class="deck-header">
        <div class="deck-title-group">
          <span class="deck-emblem" aria-hidden="true">
            <Compass class="h-4 w-4" />
          </span>
          <div class="min-w-0">
            <div class="deck-heading-row">
              <span class="deck-heading">智能选型决策台</span>
              <span class="deck-subtitle-pill">{{ categorySummaryLabel }}</span>
              <span
                v-if="matchedOnlineGpu"
                class="deck-online-pill"
                data-testid="deck-online-matched"
                :title="onlineNodeLabel ? `已自动匹配当前参考显卡：${onlineNodeLabel}` : '已匹配当前在线参考显卡档位'"
              >
                <span class="deck-online-dot" aria-hidden="true" />
                已匹配当前在线卡
              </span>
            </div>
            <p class="deck-hint">
              按显卡档位快速对比实测主力与适用场景；切换此处仅预演推荐，不改动下方全量列表。
            </p>
          </div>
        </div>

        <div class="deck-controls">
          <div class="deck-tier-pills" role="group" aria-label="决策台显卡视角">
            <button
              v-for="opt in DECK_GPU_PERSPECTIVE_OPTIONS"
              :key="opt.key"
              type="button"
              class="deck-tier-pill"
              :data-testid="`deck-gpu-${opt.key}`"
              :title="opt.hint"
              :aria-pressed="selectedGpuTier === opt.key"
              @click="selectPerspectiveTier(opt.key)"
            >
              {{ opt.label }}
            </button>
          </div>

          <div class="deck-header-actions">
            <button
              v-if="canSyncListFilter"
              type="button"
              class="deck-sync-btn"
              data-testid="deck-apply-gpu-filter"
              :class="{ 'is-synced': isListSyncedWithDeck }"
              :title="`将下方全量模型列表也筛选为「${currentTierOption.shortLabel}」可运行配方`"
              @click="emit('apply-gpu-tier', selectedGpuTier)"
            >
              <Filter class="h-3 w-3" />
              <span>{{ isListSyncedWithDeck ? "已按此档位筛选" : "按此档位筛全列表" }}</span>
            </button>
            <button
              type="button"
              class="deck-toggle-btn"
              data-testid="deck-toggle-collapse"
              :aria-expanded="true"
              @click="toggleCollapsed"
            >
              <span>收起</span>
              <ChevronUp class="h-3.5 w-3.5" />
            </button>
          </div>
        </div>
      </div>

      <!-- 客观空档提示（例如 T4 + 视频生成） -->
      <div v-if="isVideoOnT4Empty" class="deck-empty-notice" data-testid="deck-t4-video-notice">
        <Info class="h-4 w-4 shrink-0 text-amber-700 dark:text-amber-300" />
        <p class="min-w-0 flex-1">
          当前 11 款现代视频生成模型均超出 T4 16GB 显存或架构门槛，不建议在 T4 上运行视频；请升级至 L4 24GB 起步。
        </p>
        <button
          type="button"
          class="deck-sync-btn"
          @click="selectPerspectiveTier('l4')"
        >
          查看 L4 24GB 推荐
        </button>
      </div>

      <div v-else-if="deckItems.length === 0" class="deck-empty-notice">
        <Info class="h-4 w-4 shrink-0 text-nexus-muted" />
        <p class="min-w-0 flex-1">当前视角暂无匹配的首推模型，可切换「全部」档位浏览完整推荐。</p>
        <button
          type="button"
          class="deck-sync-btn"
          @click="selectPerspectiveTier('all')"
        >
          切回全部视角
        </button>
      </div>

      <!-- 3~5 张场景首推快选卡（严禁使用 article 与 h3，部署按钮固定「快选部署」） -->
      <div v-else class="deck-grid" :data-count="deckItems.length">
        <div
          v-for="item in deckItems"
          :key="item.recipe.id"
          class="deck-card"
          :data-deck-recipe-id="item.recipe.id"
        >
          <div class="deck-card-top">
            <div class="deck-card-head-primary">
              <span class="deck-scene-pill" :title="item.sceneTitle">{{ item.sceneTitle }}</span>
              <span
                v-if="item.commercialMeta"
                class="deck-commercial-dot-chip"
                :class="item.commercialMeta.className"
                :title="item.commercialMeta.title"
              >
                <span class="deck-dot" aria-hidden="true" />
                {{ item.commercialMeta.label }}
              </span>
            </div>
            <div v-if="activeCategory === 'all' || item.tierMeta" class="deck-card-head-meta">
              <span v-if="activeCategory === 'all'" class="deck-cat-chip">{{ item.categoryLabel }}</span>
              <span
                v-if="item.tierMeta"
                class="deck-tier-chip"
                :class="item.tierMeta.className"
              >
                <Sparkles v-if="item.tierMeta.tier === 'flagship'" class="h-2.5 w-2.5" />
                {{ item.tierMeta.shortLabel }}
              </span>
            </div>
          </div>

          <h4 class="deck-card-title line-clamp-1" :title="item.recipe.name">
            {{ splitRecipeTitle(item.recipe.name).mainTitle }}
          </h4>

          <div class="deck-card-metrics">
            <span
              v-if="item.speedMeta && item.speedMeta.summaryText"
              class="deck-speed-chip"
              :class="item.speedMeta.verified ? 'is-verified' : 'is-estimated'"
              :title="item.speedMeta.summaryText"
            >
              <span class="deck-speed-tag">{{ item.speedMeta.pillLabel || (item.speedMeta.verified ? "真机实测" : "估算") }}</span>
              <span class="truncate">{{ item.speedMeta.summaryText }}</span>
            </span>
            <span class="deck-hw-meta num-tabular">
              <Cpu class="h-3 w-3 shrink-0" aria-hidden="true" />
              {{ defaultVramGb(item.recipe) }} GB · {{ item.recommendedGpuText }}
            </span>
          </div>

          <p class="deck-card-why line-clamp-2" :title="item.whyChoose">
            {{ item.whyChoose }}
          </p>

          <div class="deck-card-actions">
            <button
              type="button"
              class="nexus-btn-secondary deck-btn-locate"
              @click="emit('locate', item.recipe)"
            >
              <Crosshair class="h-3.5 w-3.5" aria-hidden="true" />
              定位卡片
            </button>
            <button
              type="button"
              class="nexus-btn-primary deck-btn-deploy"
              @click="emit('deploy', item.recipe)"
            >
              <Rocket class="h-3.5 w-3.5" aria-hidden="true" />
              快选部署
            </button>
          </div>
        </div>
      </div>
    </template>
  </section>
</template>

<style scoped>
.recommendation-deck {
  container: deck / inline-size;
  padding: clamp(.75rem, 1.2vw, 1rem) clamp(.875rem, 1.3vw, 1.125rem);
  border-radius: 1rem;
  background:
    linear-gradient(125deg, color-mix(in srgb, var(--nexus-accent) 6%, var(--nexus-card-bg)), var(--nexus-card-bg) 52%);
  font-size: calc(.75rem * var(--nexus-font-scale));
}
.recommendation-deck.is-collapsed {
  padding-block: .55rem;
}
.deck-compact-bar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: .5rem .75rem;
}
.deck-compact-left {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: .45rem;
  min-width: 0;
}
.deck-emblem,
.deck-emblem-sm {
  display: inline-grid;
  place-items: center;
  flex: none;
  border-radius: .625rem;
  background: var(--nexus-accent-soft);
  color: var(--nexus-accent);
  border: 1px solid rgb(var(--nexus-accent-rgb) / .22);
}
.deck-emblem { width: 2.125rem; height: 2.125rem; }
.deck-emblem-sm { width: 1.625rem; height: 1.625rem; border-radius: .45rem; }
.deck-compact-title {
  font-weight: 650;
  color: var(--nexus-text);
}
.deck-compact-sub {
  color: var(--nexus-muted);
  overflow-wrap: anywhere;
}
.deck-header {
  display: flex;
  flex-wrap: wrap;
  align-items: flex-start;
  justify-content: space-between;
  gap: .75rem 1rem;
  margin-bottom: .75rem;
}
.deck-title-group {
  display: flex;
  align-items: flex-start;
  gap: .625rem;
  min-width: 0;
  flex: 1 1 18rem;
}
.deck-heading-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: .4rem;
}
.deck-heading {
  font-size: calc(.9375rem * var(--nexus-font-scale));
  font-weight: 650;
  color: var(--nexus-text);
  line-height: 1.35;
}
.deck-subtitle-pill {
  padding: .1rem .45rem;
  border-radius: 9999px;
  font-size: calc(.6875rem * var(--nexus-font-scale));
  font-weight: 600;
  background: var(--nexus-elevated);
  color: var(--nexus-secondary);
  border: 1px solid var(--nexus-border);
}
.deck-online-pill {
  display: inline-flex;
  align-items: center;
  gap: .3rem;
  padding: .1rem .45rem;
  border-radius: 9999px;
  font-size: calc(.6875rem * var(--nexus-font-scale));
  font-weight: 600;
  background: rgb(16 185 129 / .12);
  color: #047857;
  border: 1px solid rgb(16 185 129 / .3);
}
html.dark .deck-online-pill { color: #6ee7b7; }
.deck-online-dot {
  width: .4rem;
  height: .4rem;
  border-radius: 9999px;
  background: #10b981;
}
.deck-hint {
  margin-top: .2rem;
  color: var(--nexus-muted);
  line-height: 1.45;
}
.deck-controls {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: flex-end;
  gap: .5rem;
}
.deck-tier-pills {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: .25rem;
  padding: .2rem;
  border-radius: .7rem;
  background: var(--nexus-elevated);
  border: 1px solid var(--nexus-border-strong);
}
html.dark .deck-tier-pills {
  border-color: var(--nexus-border);
}
.deck-tier-pill {
  min-height: 1.875rem;
  padding: .2rem .55rem;
  border-radius: .5rem;
  border: 1px solid transparent;
  background: transparent;
  font-weight: 600;
  color: var(--nexus-text);
}
.deck-tier-pill:hover {
  background: rgb(var(--nexus-surface-rgb) / .75);
  color: var(--nexus-accent);
}
.deck-tier-pill[aria-pressed="true"] {
  background: var(--nexus-surface);
  color: var(--nexus-accent);
  border-color: rgb(var(--nexus-accent-rgb) / .3);
  box-shadow: var(--nexus-shadow-control);
}
html.dark .deck-tier-pill {
  color: var(--nexus-secondary);
}
html.dark .deck-tier-pill:hover {
  background: rgb(var(--nexus-surface-rgb) / .65);
  color: var(--nexus-text);
}
html.dark .deck-tier-pill[aria-pressed="true"] {
  background: var(--nexus-surface);
  color: var(--nexus-accent);
  border-color: rgb(var(--nexus-accent-rgb) / .38);
  box-shadow: var(--nexus-shadow-control);
}
.deck-header-actions {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: .375rem;
}
.deck-sync-btn,
.deck-toggle-btn {
  display: inline-flex;
  align-items: center;
  gap: .3rem;
  min-height: 2rem;
  padding: .2rem .6rem;
  border-radius: .55rem;
  border: 1px solid var(--nexus-border-strong);
  background: var(--nexus-surface);
  color: var(--nexus-text);
  font-weight: 600;
  box-shadow: var(--nexus-shadow-control);
}
.deck-sync-btn:hover,
.deck-toggle-btn:hover {
  border-color: var(--nexus-accent);
  color: var(--nexus-accent);
  background: var(--nexus-accent-soft);
}
.deck-sync-btn.is-synced {
  border-color: rgb(var(--nexus-accent-rgb) / .45);
  background: var(--nexus-accent-soft);
  color: var(--nexus-accent);
}
html.dark .deck-sync-btn,
html.dark .deck-toggle-btn {
  background: var(--nexus-surface);
  color: var(--nexus-secondary);
  border-color: var(--nexus-border-strong);
}
html.dark .deck-sync-btn:hover,
html.dark .deck-toggle-btn:hover,
html.dark .deck-sync-btn.is-synced {
  border-color: rgb(var(--nexus-accent-rgb) / .45);
  background: var(--nexus-accent-soft);
  color: var(--nexus-accent);
}
.deck-empty-notice {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: .625rem;
  padding: .75rem .875rem;
  border-radius: .75rem;
  border: 1px dashed var(--nexus-border-strong);
  background: rgb(var(--nexus-elevated-rgb) / .55);
  color: var(--nexus-secondary);
}
.deck-grid {
  display: grid;
  grid-template-columns: minmax(0, 1fr);
  gap: .625rem;
}
@container deck (min-width: 620px) {
  .deck-grid:not([data-count="1"]) {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
}
@container deck (min-width: 860px) {
  .deck-grid[data-count="3"] {
    grid-template-columns: repeat(3, minmax(0, 1fr));
  }
  .deck-grid[data-count="4"] {
    grid-template-columns: repeat(4, minmax(0, 1fr));
  }
  .deck-grid[data-count="5"] {
    grid-template-columns: repeat(3, minmax(0, 1fr));
  }
}
@container deck (min-width: 1040px) {
  .deck-grid[data-count="5"] {
    grid-template-columns: repeat(5, minmax(0, 1fr));
  }
}
.deck-card {
  container: deck-card / inline-size;
  display: flex;
  flex-direction: column;
  min-width: 0;
  gap: .45rem;
  padding: .75rem;
  border-radius: .875rem;
  border: 1px solid var(--nexus-border);
  background: var(--nexus-surface);
  box-shadow: var(--nexus-shadow-control);
  transition: border-color .16s, box-shadow .16s, transform .16s;
}
@media (hover: hover) {
  .deck-card:hover {
    border-color: rgb(var(--nexus-accent-rgb) / .42);
    box-shadow: var(--nexus-shadow-card-hover);
  }
}
.deck-card-top {
  display: flex;
  flex-direction: column;
  gap: .3rem;
  min-width: 0;
}
.deck-card-head-primary {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: .375rem;
  min-width: 0;
}
.deck-card-head-meta {
  display: flex;
  align-items: center;
  flex-wrap: nowrap;
  gap: .3rem;
  min-width: 0;
}
.deck-scene-pill {
  min-width: 0;
  max-width: 100%;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  padding: .1rem .45rem;
  border-radius: .4rem;
  font-weight: 650;
  font-size: calc(.6875rem * var(--nexus-font-scale));
  background: var(--nexus-accent-soft);
  color: var(--nexus-accent);
}
.deck-cat-chip {
  flex: none;
  white-space: nowrap;
  padding: .08rem .35rem;
  border-radius: .35rem;
  font-size: calc(.6875rem * var(--nexus-font-scale));
  font-weight: 550;
  background: var(--nexus-elevated);
  color: var(--nexus-secondary);
}
.deck-tier-chip {
  display: inline-flex;
  align-items: center;
  flex: none;
  white-space: nowrap;
  gap: .15rem;
  padding: .08rem .38rem;
  border-radius: .35rem;
  font-size: calc(.6875rem * var(--nexus-font-scale));
  font-weight: 650;
}
.deck-tier-chip.is-tier-flagship {
  background: rgb(245 158 11 / .14);
  color: #92400e;
}
html.dark .deck-tier-chip.is-tier-flagship { color: #fcd34d; }
.deck-tier-chip.is-tier-recommended {
  background: rgb(79 70 229 / .12);
  color: #3730a3;
}
html.dark .deck-tier-chip.is-tier-recommended { color: #a5b4fc; }
.deck-tier-chip.is-tier-specialized {
  background: rgb(14 116 144 / .12);
  color: #155e75;
}
html.dark .deck-tier-chip.is-tier-specialized { color: #67e8f9; }
.deck-tier-chip.is-tier-legacy {
  background: rgb(100 116 139 / .14);
  color: #475569;
}
html.dark .deck-tier-chip.is-tier-legacy { color: #cbd5e1; }
.deck-commercial-dot-chip {
  display: inline-flex;
  align-items: center;
  flex: none;
  flex-shrink: 0;
  white-space: nowrap;
  gap: .25rem;
  margin-left: auto;
  font-size: calc(.6875rem * var(--nexus-font-scale));
  font-weight: 600;
}
.deck-dot {
  width: .42rem;
  height: .42rem;
  border-radius: 9999px;
  flex: none;
}
.deck-commercial-dot-chip.is-commercial-friendly { color: #047857; }
.deck-commercial-dot-chip.is-commercial-friendly .deck-dot { background: #10b981; }
html.dark .deck-commercial-dot-chip.is-commercial-friendly { color: #6ee7b7; }
.deck-commercial-dot-chip.is-commercial-conditional { color: #92400e; }
.deck-commercial-dot-chip.is-commercial-conditional .deck-dot { background: #f59e0b; }
html.dark .deck-commercial-dot-chip.is-commercial-conditional { color: #fcd34d; }
.deck-commercial-dot-chip.is-commercial-non-commercial { color: #be123c; }
.deck-commercial-dot-chip.is-commercial-non-commercial .deck-dot { background: #f43f5e; }
html.dark .deck-commercial-dot-chip.is-commercial-non-commercial { color: #fda4af; }
.deck-card-title {
  color: var(--nexus-text);
  font: 650 calc(.875rem * var(--nexus-font-scale))/1.35 var(--nexus-display);
  overflow-wrap: anywhere;
}
.deck-card-metrics {
  display: flex;
  flex-direction: column;
  gap: .25rem;
  min-width: 0;
}
.deck-speed-chip {
  display: inline-flex;
  align-items: center;
  gap: .3rem;
  max-width: 100%;
  min-width: 0;
  padding: .15rem .45rem;
  border-radius: .45rem;
  font-size: calc(.6875rem * var(--nexus-font-scale));
  line-height: 1.35;
}
.deck-speed-chip.is-verified {
  background: rgb(16 185 129 / .11);
  color: #065f46;
}
html.dark .deck-speed-chip.is-verified { color: #6ee7b7; }
.deck-speed-chip.is-estimated {
  background: rgb(14 165 233 / .11);
  color: #075985;
}
html.dark .deck-speed-chip.is-estimated { color: #7dd3fc; }
.deck-speed-tag {
  flex: none;
  font-weight: 700;
}
.deck-hw-meta {
  display: inline-flex;
  align-items: center;
  gap: .25rem;
  color: var(--nexus-muted);
  font-size: calc(.6875rem * var(--nexus-font-scale));
}
.deck-card-why {
  color: var(--nexus-secondary);
  line-height: 1.5;
  overflow-wrap: anywhere;
  margin-bottom: auto;
}
.deck-card-actions {
  display: grid;
  grid-template-columns: minmax(0, 1fr) minmax(0, 1.08fr);
  gap: .375rem;
  padding-top: .375rem;
  border-top: 1px dashed var(--nexus-border);
}
.deck-btn-locate,
.deck-btn-deploy {
  min-width: 0;
  min-height: 2.125rem;
  padding: .25rem .425rem;
  gap: .25rem;
  white-space: nowrap;
  font-size: calc(.75rem * var(--nexus-font-scale));
}
.deck-btn-locate {
  background-color: var(--nexus-surface);
  color: var(--nexus-text);
  border-color: var(--nexus-border-strong);
  box-shadow: var(--nexus-shadow-control);
  transition: box-shadow .15s, transform .15s;
}
.deck-btn-locate:hover:not(:disabled) {
  background-color: var(--nexus-accent-soft);
  border-color: rgb(var(--nexus-accent-rgb) / .42);
  color: var(--nexus-accent);
}
html.dark .deck-btn-locate {
  background-color: var(--nexus-surface);
  color: var(--nexus-secondary);
  border-color: var(--nexus-border-strong);
}
html.dark .deck-btn-locate:hover:not(:disabled) {
  background-color: var(--nexus-accent-soft);
  border-color: rgb(var(--nexus-accent-rgb) / .45);
  color: var(--nexus-accent);
}
@container deck-card (max-width: 12.75rem) {
  .deck-btn-locate svg,
  .deck-btn-deploy svg {
    display: none;
  }
  .deck-btn-locate,
  .deck-btn-deploy {
    padding-inline: .3rem;
  }
}
@media (max-width: 639px) {
  .deck-controls {
    width: 100%;
    justify-content: flex-start;
  }
  .deck-tier-pills {
    width: 100%;
  }
  .deck-tier-pill {
    flex: 1 1 auto;
    min-height: 2.25rem;
    text-align: center;
  }
  .deck-btn-locate,
  .deck-btn-deploy,
  .deck-sync-btn,
  .deck-toggle-btn {
    min-height: 2.5rem;
  }
}
</style>
