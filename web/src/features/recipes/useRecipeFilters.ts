import { computed, onBeforeUnmount, onMounted, ref, watch, type Ref } from "vue";
import { useRoute } from "vue-router";
import type { components } from "@/shared/api/schema.generated";
import { useUiStore } from "@/shared/stores/uiStore";
import { useDraftStore } from "@/shared/stores/draftStore";
import { formatNodeLabel } from "@/shared/utils/format";
import { safeLocal } from "@/shared/utils/safeStorage";
import { resolveEffectiveNodeVramGb, resolveNodeRamTelemetry } from "@/shared/utils/gpuTiers";
import {
  computeRecipeRecommendRank,
  evaluateRamGuard,
  extractRecipeCapabilityBadges,
  isBelowSM80Gpu,
  isStrataRecipe,
  isTranscriptionRecipe,
  isVllmRecipe,
  defaultVramGb,
  emptyCardFit,
  matchesRecipeGpuTier,
  nvfp4Unavailable,
  recipeRamBounds,
  type RecipeGpuTierFilter
} from "./vramEstimate";

type RecipeOut = components["schemas"]["RecipeOut"];
type PoolNodeOut = components["schemas"]["PoolNodeOut"];
const STARRED_STORAGE_KEY = "nexus_v2_starred_recipes";

const BASE_CATEGORY_TABS = [
  { key: "all", label: "全部最新" },
  { key: "llm", label: "大语言模型" },
  { key: "uncensored", label: "无审查模型" },
  { key: "image", label: "图像生成" },
  { key: "video", label: "视频生成" },
  { key: "audio", label: "语音与音乐" }
];
export const CATEGORY_LABEL_MAP: Record<string, string> = {
  llm: "大语言模型",
  uncensored: "无审查模型",
  image: "图像生成",
  video: "视频生成",
  audio: "语音与音乐",
  custom: "自定义配方"
};

function readStarredIds(): string[] {
  try {
    const raw = safeLocal.getItem(STARRED_STORAGE_KEY);
    if (!raw) return [];
    const parsed = JSON.parse(raw);
    return Array.isArray(parsed) ? parsed.filter((x): x is string => typeof x === "string") : [];
  } catch {
    return [];
  }
}

export type NoviceSceneFilter = "all" | "light16" | "coding" | "thinking" | "media" | "asr";
const VALID_SCENE_KEYS = new Set<NoviceSceneFilter>(["light16", "coding", "thinking", "media", "asr"]);
const VALID_CATEGORY_KEYS = new Set(["all", "llm", "uncensored", "image", "video", "audio", "custom"]);

// 同一个筛选状态同时接收快捷入口、卡片标签和筛选栏输入。
export function useRecipeFilters(
  recipes: Readonly<Ref<RecipeOut[]>>,
  currentGuideNode: Readonly<Ref<PoolNodeOut | null>>,
  selectedGuideNodeId: Ref<string>
) {
  const route = useRoute();
  const ui = useUiStore();
  const draftStore = useDraftStore();
  const activeCategory = ref<string>("all");
  const gpuTierFilter = ref<RecipeGpuTierFilter>("all");
  const sceneFilter = ref<NoviceSceneFilter>("all");
  const onlyStarred = ref(false);
  const onlyCustom = ref(false);
  const mobileFiltersOpen = ref(false);
  const activeAdvancedFilterCount = computed(() => {
    let n = 0;
    if (gpuTierFilter.value !== "all") n += 1;
    if (onlyStarred.value) n += 1;
    if (onlyCustom.value) n += 1;
    if (sceneFilter.value !== "all") n += 1;
    return n;
  });
  const recentCustomId = ref("");
  const starredIds = ref<string[]>(readStarredIds());
  const searchQuery = ref("");
  const debouncedSearch = ref("");
  const searchInputRef = ref<HTMLInputElement | null>(null);
  const sortBy = ref<"default" | "vram_asc" | "vram_desc" | "params_desc">("default");
  const onlyFitCurrentGpu = ref(false);

  let searchTimer: number | null = null;
  watch(searchQuery, (val) => {
    if (searchTimer !== null) window.clearTimeout(searchTimer);
    if (!val.trim()) {
      debouncedSearch.value = "";
      return;
    }
    searchTimer = window.setTimeout(() => {
      debouncedSearch.value = val;
      searchTimer = null;
    }, 120);
  });

  function isEditableElement(target: EventTarget | null): boolean {
    if (!(target instanceof HTMLElement)) return false;
    const tag = target.tagName;
    return tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT" || target.isContentEditable;
  }

  function handlePageKeydown(ev: KeyboardEvent): void {
    if (ev.key !== "/" || ev.ctrlKey || ev.metaKey || ev.altKey) return;
    if (isEditableElement(ev.target)) return;
    if (typeof document !== "undefined" && document.querySelector('[role="dialog"]')) return;
    ev.preventDefault();
    searchInputRef.value?.focus();
    searchInputRef.value?.select();
  }

  function handleSearchEscape(ev: KeyboardEvent): void {
    if (ev.isComposing || ev.keyCode === 229) return;
    ev.stopPropagation();
    if (searchQuery.value) {
      searchQuery.value = "";
      debouncedSearch.value = "";
    }
    searchInputRef.value?.blur();
  }

  onMounted(() => {
    window.addEventListener("keydown", handlePageKeydown);
  });
  onBeforeUnmount(() => {
    if (searchTimer !== null) window.clearTimeout(searchTimer);
    window.removeEventListener("keydown", handlePageKeydown);
  });

  watch(
    starredIds,
    (ids) => {
      safeLocal.setItem(STARRED_STORAGE_KEY, JSON.stringify(ids));
    },
    { deep: true }
  );

  const starredSet = computed(() => new Set(starredIds.value));

  function handlePickCapability(label: string): void {
    resetAllFilters();
    searchQuery.value = label;
    debouncedSearch.value = label;
    ui.notify("info", `已按能力标签「${label}」筛选同类模型`);
  }

  function toggleSceneFilter(key: NoviceSceneFilter): void {
    sceneFilter.value = sceneFilter.value === key ? "all" : key;
  }

  const visibleCategoryTabs = computed(() => {
    const hasCustom = recipes.value.some((r) => r.category === "custom");
    return hasCustom
      ? [...BASE_CATEGORY_TABS, { key: "custom", label: "自定义配方" }]
      : BASE_CATEGORY_TABS;
  });

  function applyRouteFilterQuery(fromRouteChange = false): void {
    const rawCat = typeof route.query.category === "string" ? route.query.category.trim().toLowerCase() : "";
    if (rawCat && VALID_CATEGORY_KEYS.has(rawCat)) {
      activeCategory.value = rawCat;
    }
    const rawScene = typeof route.query.scene === "string" ? route.query.scene.trim().toLowerCase() : "";
    if (rawScene && VALID_SCENE_KEYS.has(rawScene as NoviceSceneFilter)) {
      sceneFilter.value = rawScene as NoviceSceneFilter;
      if (rawScene === "asr" && !rawCat) {
        activeCategory.value = "audio";
      }
    } else if (rawCat || fromRouteChange) {
      // 路由携带新分类或查询变更未指定场景时重置残留场景筛选，防止跨分区筛选交集恒为空
      sceneFilter.value = "all";
    }
    if (typeof route.query.search === "string") {
      const trimmed = route.query.search.trim();
      if (trimmed || fromRouteChange) {
        searchQuery.value = trimmed;
        debouncedSearch.value = trimmed;
      }
    }
  }

  onMounted(() => {
    const draft = draftStore.consumeDeployNodeDraft();
    if (draft) {
      if (draft.nodeId) {
        selectedGuideNodeId.value = draft.nodeId;
        onlyFitCurrentGpu.value = true;
      }
      if (draft.category && VALID_CATEGORY_KEYS.has(draft.category)) {
        activeCategory.value = draft.category;
      }
      ui.notify(
        "info",
        draft.nodeId
          ? `已按显卡「${formatNodeLabel({
              id: draft.nodeId, mode: draft.nodeMode, name: draft.nodeName || draft.nodeId, gpu_type: draft.gpuType || ""
            }, ui.privacyMask)}」的空卡容量筛选默认配方`
          : `已为您定位至「${CATEGORY_LABEL_MAP[draft.category || ""] || "目标"}」模型分区`
      );
    }
    applyRouteFilterQuery(false);
  });

  watch(
    () => [route.query.category, route.query.scene, route.query.search] as const,
    () => {
      applyRouteFilterQuery(true);
    }
  );

  const categoryCounts = computed(() => {
    const counts: Record<string, number> = { all: recipes.value.length };
    for (const r of recipes.value) counts[r.category] = (counts[r.category] || 0) + 1;
    return counts;
  });

  const categoryFiltered = computed(() =>
    activeCategory.value === "all"
      ? recipes.value
      : recipes.value.filter((r) => r.category === activeCategory.value)
  );

  const gpuTierCounts = computed<Record<RecipeGpuTierFilter, number>>(() => {
    const map: Record<RecipeGpuTierFilter, number> = {
      all: categoryFiltered.value.length,
      t4: 0,
      l4: 0,
      a100: 0,
      g4: 0
    };
    for (const r of categoryFiltered.value) {
      if (matchesRecipeGpuTier(r, "t4")) map.t4 += 1;
      if (matchesRecipeGpuTier(r, "l4")) map.l4 += 1;
      if (matchesRecipeGpuTier(r, "a100")) map.a100 += 1;
      if (matchesRecipeGpuTier(r, "g4")) map.g4 += 1;
    }
    return map;
  });

  function guideArchitectureBlockReason(recipe: RecipeOut, gpuType?: string): string {
    if (!gpuType) return "";
    const modelRef =
      typeof recipe.workflow_json?.model_id === "string" && recipe.workflow_json.model_id.trim()
        ? recipe.workflow_json.model_id.trim()
        : recipe.model_repo || recipe.id || "";
    if (nvfp4Unavailable(recipe.default_quant, gpuType, modelRef)) {
      return "仅支持 G4 Blackwell 显卡（NVFP4 不兼容）";
    }
    if (!isBelowSM80Gpu(gpuType)) return "";
    if (isStrataRecipe(recipe)) return "Strata 需算力 ≥ 8.0 且大内存显卡（不兼容）";
    const sig = `${recipe.id} ${recipe.model_repo || ""} ${recipe.name || ""}`;
    if (/drama[-_]?3/i.test(sig)) return "需算力 ≥ 8.0 显卡（不兼容）";
    if (isVllmRecipe(recipe) && /fp8/i.test(`${recipe.default_quant || ""} ${recipe.model_repo || ""}`)) {
      return "旧架构不支持原生 FP8";
    }
    return "";
  }

  function getVramFit(recipeOrRequired: RecipeOut | number) {
    const node = currentGuideNode.value;
    const total = node
      ? resolveEffectiveNodeVramGb(node.gpu_type, node.source_type, node.vram_total_gb)
      : 0;
    const used = node && Number.isFinite(node.vram_used_gb) && node.vram_used_gb > 0.5 ? node.vram_used_gb : 0;
    if (typeof recipeOrRequired === "number") {
      return emptyCardFit(recipeOrRequired, total, { usedVramGb: used });
    }
    const baseFit = emptyCardFit(defaultVramGb(recipeOrRequired), total, {
      isVllm: isVllmRecipe(recipeOrRequired),
      usedVramGb: used,
      hardwareBlockReason: guideArchitectureBlockReason(recipeOrRequired, node?.gpu_type)
    });
    if (!node) return baseFit;
    const ramBounds = recipeRamBounds(recipeOrRequired);
    if (ramBounds.estimatedRamGb > 0 || isStrataRecipe(recipeOrRequired)) {
      const nodeRam = resolveNodeRamTelemetry(node);
      if (nodeRam.availGb > 0 || nodeRam.totalGb > 0) {
        const ramEval = evaluateRamGuard({
          availRamGb: nodeRam.availGb > 0 ? nodeRam.availGb : nodeRam.totalGb,
          totalRamGb: nodeRam.totalGb,
          estimatedRamGb: ramBounds.estimatedRamGb,
          minRamGb: ramBounds.minRamGb,
          supportsLowRam: ramBounds.supportsLowRam,
          lowRamMode: typeof recipeOrRequired.workflow_json?.low_ram_mode === "string"
            ? recipeOrRequired.workflow_json.low_ram_mode
            : "auto"
        });
        if (ramEval.blocked) {
          return {
            fits: false,
            level: "blocked",
            tone: "danger",
            label: `系统内存不足（需 ≥${ramEval.requiredRamGb} GiB）`
          } as const;
        }
        if (baseFit.fits && baseFit.level === "safe" && ramEval.autoSwitched) {
          return {
            fits: true,
            level: "tight",
            tone: "warning",
            label: "内存偏紧 · 自动低内存"
          } as const;
        }
      }
    }
    return baseFit;
  }

  // 预构建全量配方检索索引，避免每次按键重复运行 55+ 次能力标签正则
  const searchIndexMap = computed(() => {
    const map = new Map<string, string>();
    for (const r of recipes.value) {
      const capLabels = extractRecipeCapabilityBadges(r)
        .map((b) => b.label)
        .join(" ");
      const asrHint = isTranscriptionRecipe(r) ? "语音转写 语音识别 asr whisper sensevoice" : "";
      const engineName = typeof r.workflow_json?.engine === "string" ? r.workflow_json.engine : "";
      const strataFamily = typeof r.workflow_json?.strata_family === "string" ? r.workflow_json.strata_family : "";
      const strataVariant = typeof r.workflow_json?.strata_variant === "string" ? r.workflow_json.strata_variant : "";
      const strataHint = isStrataRecipe(r) ? "strata 混合分层 稀疏大专家 查表" : "";
      const paramRounded = r.params_b > 0 ? `${Math.round(r.params_b)}b` : "";
      map.set(
        r.id,
        `${r.id} ${r.name} ${r.model_repo} ${r.description} ${r.default_gpu} ${r.default_quant} ${CATEGORY_LABEL_MAP[r.category] || ""} ${engineName} ${strataFamily} ${strataVariant} ${strataHint} ${capLabels} ${asrHint} ${defaultVramGb(r)}g ${r.params_b}b ${paramRounded}`.toLowerCase()
      );
    }
    return map;
  });

  const customRecipesCount = computed(() => recipes.value.filter((r) => !r.builtin).length);

  const filteredRecipes = computed(() => {
    const q = debouncedSearch.value.trim().toLowerCase();
    let list = categoryFiltered.value;
    if (gpuTierFilter.value !== "all") {
      list = list.filter((r) => matchesRecipeGpuTier(r, gpuTierFilter.value));
    }
    if (sceneFilter.value === "light16") {
      list = list.filter((r) => matchesRecipeGpuTier(r, "t4"));
    } else if (sceneFilter.value === "coding") {
      list = list.filter((r) => /(代码|coder|编程|sql)/i.test(searchIndexMap.value.get(r.id) || ""));
    } else if (sceneFilter.value === "thinking") {
      list = list.filter((r) => /(深度思考|thinking|qwq|r1-|逻辑推理|reasoning)/i.test(searchIndexMap.value.get(r.id) || ""));
    } else if (sceneFilter.value === "media") {
      list = list.filter((r) => ["image", "video", "audio"].includes(r.category));
    } else if (sceneFilter.value === "asr") {
      list = list.filter((r) => isTranscriptionRecipe(r));
    }
    if (onlyStarred.value) {
      list = list.filter((r) => starredSet.value.has(r.id));
    }
    if (onlyCustom.value) {
      list = list.filter((r) => !r.builtin);
    }
    if (onlyFitCurrentGpu.value && currentGuideNode.value) {
      list = list.filter((r) => getVramFit(r).fits);
    }
    if (q) {
      // 允许直接粘贴 Markdown 标题或「发布者/模型名」，同时保留发布者和模型名两项条件。
      const tokens = q.replace(/^#{1,6}\s+/, "").split(/[\s/]+/).filter(Boolean);
      list = list.filter((r) => {
        const hay = searchIndexMap.value.get(r.id) || "";
        return tokens.every((t) => hay.includes(t));
      });
    }
    const sorted = [...list];
    if (sortBy.value === "vram_asc") {
      sorted.sort((a, b) => defaultVramGb(a) - defaultVramGb(b));
    } else if (sortBy.value === "vram_desc") {
      sorted.sort((a, b) => defaultVramGb(b) - defaultVramGb(a));
    } else if (sortBy.value === "params_desc") {
      sorted.sort((a, b) => (b.params_b || 0) - (a.params_b || 0) || defaultVramGb(b) - defaultVramGb(a));
    } else {
      // 推荐默认排序：刚新建/克隆的自定义副本 > 收藏星标置顶 > 旗舰大语言模型优先
      sorted.sort((a, b) => {
        const recentDiff = (b.id === recentCustomId.value ? 1 : 0) - (a.id === recentCustomId.value ? 1 : 0);
        if (recentDiff !== 0) return recentDiff;
        const starDiff = (starredSet.value.has(b.id) ? 1 : 0) - (starredSet.value.has(a.id) ? 1 : 0);
        if (starDiff !== 0) return starDiff;
        return computeRecipeRecommendRank(a) - computeRecipeRecommendRank(b);
      });
    }
    return sorted;
  });

  function toggleStar(rec: RecipeOut): void {
    if (starredSet.value.has(rec.id)) {
      starredIds.value = starredIds.value.filter((id) => id !== rec.id);
      ui.notify("info", `已取消收藏「${rec.name}」`);
    } else {
      starredIds.value = [rec.id, ...starredIds.value];
      ui.notify("success", `已收藏「${rec.name}」并置顶`);
    }
  }

  function resetAllFilters(): void {
    searchQuery.value = "";
    debouncedSearch.value = "";
    activeCategory.value = "all";
    gpuTierFilter.value = "all";
    sceneFilter.value = "all";
    onlyStarred.value = false;
    onlyCustom.value = false;
    onlyFitCurrentGpu.value = false;
  }

  return {
    controls: {
      activeCategory, gpuTierFilter, sceneFilter, onlyStarred, onlyCustom, mobileFiltersOpen,
      activeAdvancedFilterCount, visibleCategoryTabs, categoryCounts, gpuTierCounts, customRecipesCount,
      starredIds, searchInputRef, searchQuery, sortBy, handleSearchEscape, toggleSceneFilter
    },
    onlyFitCurrentGpu, recentCustomId, starredSet, filteredRecipes, getVramFit,
    handlePickCapability, toggleStar, resetAllFilters
  };
}
