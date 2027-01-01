import { computed, onBeforeUnmount, onMounted, ref, watch, type Ref } from "vue";
import { useRoute } from "vue-router";
import type { components } from "@/shared/api/schema.generated";
import { useUiStore } from "@/shared/stores/uiStore";
import { useDraftStore } from "@/shared/stores/draftStore";
import { formatNodeLabel } from "@/shared/utils/format";
import { safeLocal } from "@/shared/utils/safeStorage";
import { resolveEffectiveNodeVramGb, resolveNodeRamTelemetry } from "@/shared/utils/gpuTiers";
import {
  checkBasaltNodeCompatibility,
  computeRecipeRecommendRank,
  evaluateRamGuard,
  extractRecipeCapabilityBadges,
  isBasaltRecipe,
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
import type { RecipeWithGuide, SelectionGuide } from "./recipeGuide";

type RecipeOut = RecipeWithGuide;
type PoolNodeOut = components["schemas"]["PoolNodeOut"];
const STARRED_STORAGE_KEY = "nexus_v2_starred_recipes";

export type RecipeSortBy = "default" | "vram_asc" | "vram_desc" | "params_desc" | "name_asc" | "newest";

const CATEGORY_MAIN_ORDER: Record<string, number> = {
  llm: 0,
  uncensored: 1,
  image: 2,
  video: 3,
  audio: 4,
  custom: 5
};

function readGuide(rec: RecipeOut): SelectionGuide | null {
  return rec.guide && typeof rec.guide === "object" ? rec.guide : null;
}

function guideTierSortWeight(rec: RecipeOut): number {
  const tier = readGuide(rec)?.tier;
  if (tier === "flagship") return 0;
  if (tier === "recommended") return 1;
  if (!tier) return 2; // 无导购自定义/旧模拟桩位于强推与场景专精之间
  if (tier === "specialized") return 3;
  if (tier === "legacy") return 4;
  return 2;
}

function isRecipeRecommended(rec: RecipeOut): boolean {
  const tier = readGuide(rec)?.tier;
  return tier === "flagship" || tier === "recommended";
}

function isRecipeVerifiedSpeed(rec: RecipeOut): boolean {
  const guide = readGuide(rec);
  if (guide) return guide.speed_verified === true;
  const rawSource = typeof rec.workflow_json?.l4_speed_source === "string"
    ? rec.workflow_json.l4_speed_source.trim().toLowerCase()
    : "";
  return rawSource === "measured";
}

function isRecipeCommercialFriendly(rec: RecipeOut): boolean {
  return readGuide(rec)?.commercial_use === "friendly";
}

function buildGuideSearchTerms(rec: RecipeOut): string {
  const guide = readGuide(rec);
  const parts: string[] = [];
  if (rec.license_name) parts.push(rec.license_name);
  if (guide) {
    if (guide.badge) parts.push(guide.badge);
    if (Array.isArray(guide.best_for) && guide.best_for.length > 0) parts.push(guide.best_for.join(" "));
    if (guide.why_choose) parts.push(guide.why_choose);
    if (guide.avoid_when) parts.push(guide.avoid_when);
    if (guide.measured_summary) parts.push(guide.measured_summary);
    if (Array.isArray(guide.recommended_gpus) && guide.recommended_gpus.length > 0) {
      parts.push(guide.recommended_gpus.join(" "));
    }
    if (guide.tier === "flagship") parts.push("首推 首推王者 旗舰 推荐");
    else if (guide.tier === "recommended") parts.push("强推 强力推荐 推荐");
    else if (guide.tier === "specialized") parts.push("专精 场景专精");
    else if (guide.tier === "legacy") parts.push("兜底 兼容兜底");

    if (guide.commercial_use === "friendly") parts.push("商用 可商用 无门槛商用 商用友好");
    else if (guide.commercial_use === "conditional") parts.push("有条件商用 社区许可 商用条件");
    else if (guide.commercial_use === "non_commercial") parts.push("非商用 仅非商用 研究许可");
  }
  if (isRecipeVerifiedSpeed(rec)) {
    parts.push("真机实测 实测 实测速度");
  }
  return parts.join(" ");
}

function recipeRecencyScore(rec: RecipeOut): number {
  const createdMs = rec.created_at ? Date.parse(rec.created_at) : NaN;
  const rel = (rec.release_label || "").trim();
  const ym = rel.match(/(20\d{2})\D{0,2}(\d{1,2})/);
  let releaseMs = NaN;
  if (ym) {
    const year = Number(ym[1]);
    const month = Math.min(12, Math.max(1, Number(ym[2])));
    releaseMs = Date.UTC(year, month - 1, 28);
  } else {
    const yOnly = rel.match(/(20\d{2})/);
    if (yOnly) releaseMs = Date.UTC(Number(yOnly[1]), 0, 1);
  }
  if (!rec.builtin && Number.isFinite(createdMs)) return createdMs;
  if (Number.isFinite(releaseMs)) return releaseMs;
  return Number.isFinite(createdMs) ? createdMs : 0;
}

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
export type RecipeEngineFilter = "all" | "llama-server" | "vllm" | "strata" | "basalt" | "media";
export const RECIPE_ENGINE_FILTER_OPTIONS: readonly { key: RecipeEngineFilter; label: string; hint: string }[] = [
  { key: "all", label: "全部引擎", hint: "展示全部推理引擎模型" },
  { key: "llama-server", label: "llama.cpp", hint: "轻量量化 GGUF 与 Unsloth UD v3.5 引擎" },
  { key: "vllm", label: "vLLM", hint: "高并发吞吐与原生 FP8/NVFP4 对话引擎" },
  { key: "strata", label: "Strata 混合分层", hint: "稀疏大专家混合分层引擎（含 q4_lite 轻量核）" },
  { key: "basalt", label: "Basalt Blackwell 引擎", hint: "NVIDIA Blackwell sm_120 专属原生加速引擎（NVFP4 / MXFP8）" },
  { key: "media", label: "多模态音画", hint: "图像、视频与语音/音乐专用推理引擎" }
] as const;

const VALID_SCENE_KEYS = new Set<NoviceSceneFilter>(["light16", "coding", "thinking", "media", "asr"]);
const VALID_ENGINE_KEYS = new Set<RecipeEngineFilter>(["all", "llama-server", "vllm", "strata", "basalt", "media"]);
const VALID_CATEGORY_KEYS = new Set(["all", "llm", "uncensored", "image", "video", "audio", "custom"]);

function resolveRecipeEngineKey(recipe: RecipeOut): Exclude<RecipeEngineFilter, "all"> {
  const engine = typeof recipe.workflow_json?.engine === "string"
    ? recipe.workflow_json.engine.trim().toLowerCase()
    : "";
  if (engine === "basalt") return "basalt";
  if (engine === "strata") return "strata";
  if (engine === "vllm") return "vllm";
  if (engine === "llama-server" || engine === "llama.cpp" || engine === "llama_cpp") return "llama-server";
  if (
    engine === "diffusers-image" ||
    engine === "diffusers-video" ||
    engine === "tts-server" ||
    engine === "transformers-audio" ||
    ["image", "video", "audio"].includes(recipe.category)
  ) {
    return "media";
  }
  return "llama-server";
}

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
  const engineFilter = ref<RecipeEngineFilter>("all");
  const sceneFilter = ref<NoviceSceneFilter>("all");
  const onlyStarred = ref(false);
  const onlyCustom = ref(false);
  const onlyRecommended = ref(false);
  const onlyVerifiedSpeed = ref(false);
  const onlyCommercialFriendly = ref(false);
  const mobileFiltersOpen = ref(false);
  const activeAdvancedFilterCount = computed(() => {
    let n = 0;
    if (gpuTierFilter.value !== "all") n += 1;
    if (engineFilter.value !== "all") n += 1;
    if (onlyStarred.value) n += 1;
    if (onlyCustom.value) n += 1;
    if (sceneFilter.value !== "all") n += 1;
    if (onlyRecommended.value) n += 1;
    if (onlyVerifiedSpeed.value) n += 1;
    if (onlyCommercialFriendly.value) n += 1;
    return n;
  });
  const recentCustomId = ref("");
  const starredIds = ref<string[]>(readStarredIds());
  const searchQuery = ref("");
  const debouncedSearch = ref("");
  const searchInputRef = ref<HTMLInputElement | null>(null);
  const sortBy = ref<RecipeSortBy>("default");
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

  interface RouteFilterSnapshot {
    category: string;
    scene: string;
    engine: string;
    search: string;
  }

  function readRouteFilterSnapshot(): RouteFilterSnapshot {
    return {
      category: typeof route.query.category === "string" ? route.query.category.trim().toLowerCase() : "",
      scene: typeof route.query.scene === "string" ? route.query.scene.trim().toLowerCase() : "",
      engine: typeof route.query.engine === "string" ? route.query.engine.trim().toLowerCase() : "",
      search: typeof route.query.search === "string" ? route.query.search.trim() : ""
    };
  }

  function applyRouteFilterQuery(fromRouteChange = false, prev?: RouteFilterSnapshot): void {
    const cur = readRouteFilterSnapshot();
    const prevCat = prev?.category ?? "";
    const prevScene = prev?.scene ?? "";
    const prevEngine = prev?.engine ?? "";
    const prevSearch = prev?.search ?? "";

    if (cur.category && VALID_CATEGORY_KEYS.has(cur.category)) {
      activeCategory.value = cur.category;
    } else if (fromRouteChange && (prevCat !== "" || (prevScene === "asr" && cur.scene !== "asr"))) {
      // 从带分类或语音场景深链后退/跳转回无分类查询参数的普通目录时，同步重置残留分类筛选
      activeCategory.value = "all";
    }

    if (cur.scene && VALID_SCENE_KEYS.has(cur.scene as NoviceSceneFilter)) {
      sceneFilter.value = cur.scene as NoviceSceneFilter;
      if (cur.scene === "asr" && !cur.category) {
        activeCategory.value = "audio";
      }
    } else if (cur.category || (fromRouteChange && prevScene !== "")) {
      // 路由携带新分类或移除原有场景查询参数时重置残留场景筛选，防止跨分区筛选交集恒为空
      sceneFilter.value = "all";
    }

    if (cur.engine && VALID_ENGINE_KEYS.has(cur.engine as RecipeEngineFilter)) {
      engineFilter.value = cur.engine as RecipeEngineFilter;
    } else if (fromRouteChange && cur.engine === "" && prevEngine !== "") {
      engineFilter.value = "all";
    }

    if (typeof route.query.search === "string") {
      if (cur.search || fromRouteChange) {
        if (searchTimer !== null) {
          window.clearTimeout(searchTimer);
          searchTimer = null;
        }
        searchQuery.value = cur.search;
        debouncedSearch.value = cur.search;
      }
    } else if (fromRouteChange && prevSearch !== "") {
      // 从带搜索词深链后退/返回普通目录时，同步清空深链注入的搜索关键词及未执行的去抖定时器
      if (searchTimer !== null) {
        window.clearTimeout(searchTimer);
        searchTimer = null;
      }
      searchQuery.value = "";
      debouncedSearch.value = "";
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
    () => [route.query.category, route.query.scene, route.query.engine, route.query.search] as const,
    (_next, prevTuple) => {
      const prevSnapshot: RouteFilterSnapshot = {
        category: typeof prevTuple?.[0] === "string" ? prevTuple[0].trim().toLowerCase() : "",
        scene: typeof prevTuple?.[1] === "string" ? prevTuple[1].trim().toLowerCase() : "",
        engine: typeof prevTuple?.[2] === "string" ? prevTuple[2].trim().toLowerCase() : "",
        search: typeof prevTuple?.[3] === "string" ? prevTuple[3].trim() : ""
      };
      applyRouteFilterQuery(true, prevSnapshot);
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

  const engineCounts = computed<Record<RecipeEngineFilter, number>>(() => {
    const map: Record<RecipeEngineFilter, number> = {
      all: categoryFiltered.value.length,
      "llama-server": 0,
      vllm: 0,
      strata: 0,
      basalt: 0,
      media: 0
    };
    for (const r of categoryFiltered.value) {
      map[resolveRecipeEngineKey(r)] += 1;
    }
    return map;
  });

  function guideArchitectureBlockReason(recipe: RecipeOut, gpuType?: string): string {
    if (!gpuType) return "";
    if (isBasaltRecipe(recipe)) {
      const compat = checkBasaltNodeCompatibility(recipe, gpuType);
      if (!compat.compatible) return compat.blockReason;
    }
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
      const strataHint = isStrataRecipe(r)
        ? `strata 混合分层 稀疏大专家 查表 ${strataFamily === "q4_lite" ? "q4_lite 轻量核 qwen4" : ""}`
        : "";
      const basaltVariant = typeof r.workflow_json?.basalt_variant === "string" ? r.workflow_json.basalt_variant : "";
      const basaltHint = isBasaltRecipe(r)
        ? `basalt blackwell sm_120 g4 basalt引擎 dflash2 nvfp4 mxfp8 stq ${basaltVariant}`
        : "";
      const ud35Hint = /ud[-_ ]?v3\.5|ud-q[2-8]_k|abliterated-ud-gguf/i.test(`${r.id} ${r.name} ${r.model_repo} ${r.default_quant}`)
        ? "ud v3.5 ud35 unsloth ple"
        : "";
      const paramRounded = r.params_b > 0 ? `${Math.round(r.params_b)}b` : "";
      const guideTerms = buildGuideSearchTerms(r);
      map.set(
        r.id,
        `${r.id} ${r.name} ${r.model_repo} ${r.description} ${r.default_gpu} ${r.default_quant} ${CATEGORY_LABEL_MAP[r.category] || ""} ${engineName} ${strataFamily} ${strataVariant} ${strataHint} ${basaltHint} ${ud35Hint} ${capLabels} ${asrHint} ${guideTerms} ${defaultVramGb(r)}g ${r.params_b}b ${paramRounded}`.toLowerCase()
      );
    }
    return map;
  });

  const customRecipesCount = computed(() => recipes.value.filter((r) => !r.builtin).length);
  const recommendedCount = computed(() => categoryFiltered.value.filter(isRecipeRecommended).length);
  const verifiedSpeedCount = computed(() => categoryFiltered.value.filter(isRecipeVerifiedSpeed).length);
  const commercialFriendlyCount = computed(() => categoryFiltered.value.filter(isRecipeCommercialFriendly).length);

  const filteredRecipes = computed(() => {
    const q = debouncedSearch.value.trim().toLowerCase();
    let list = categoryFiltered.value;
    if (gpuTierFilter.value !== "all") {
      list = list.filter((r) => matchesRecipeGpuTier(r, gpuTierFilter.value));
    }
    if (engineFilter.value !== "all") {
      list = list.filter((r) => resolveRecipeEngineKey(r) === engineFilter.value);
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
    if (onlyRecommended.value) {
      list = list.filter(isRecipeRecommended);
    }
    if (onlyVerifiedSpeed.value) {
      list = list.filter(isRecipeVerifiedSpeed);
    }
    if (onlyCommercialFriendly.value) {
      list = list.filter(isRecipeCommercialFriendly);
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
    } else if (sortBy.value === "name_asc") {
      sorted.sort((a, b) => a.name.localeCompare(b.name, "zh-Hans-CN", { numeric: true, sensitivity: "base" }));
    } else if (sortBy.value === "newest") {
      sorted.sort((a, b) => {
        const scoreDiff = recipeRecencyScore(b) - recipeRecencyScore(a);
        if (scoreDiff !== 0) return scoreDiff;
        const createdDiff = (Date.parse(b.created_at || "") || 0) - (Date.parse(a.created_at || "") || 0);
        if (createdDiff !== 0) return createdDiff;
        return computeRecipeRecommendRank(a) - computeRecipeRecommendRank(b);
      });
    } else {
      // 推荐优先排序：新建/克隆 > 星标收藏 > 分级权重（首推 > 强推 > 自定义/无导购 > 专精 > 兜底）> 同级真机实测优先 > 赛道主序 > 原细排
      sorted.sort((a, b) => {
        const recentDiff = (b.id === recentCustomId.value ? 1 : 0) - (a.id === recentCustomId.value ? 1 : 0);
        if (recentDiff !== 0) return recentDiff;
        const starDiff = (starredSet.value.has(b.id) ? 1 : 0) - (starredSet.value.has(a.id) ? 1 : 0);
        if (starDiff !== 0) return starDiff;
        const tierDiff = guideTierSortWeight(a) - guideTierSortWeight(b);
        if (tierDiff !== 0) return tierDiff;
        const verifiedDiff = (isRecipeVerifiedSpeed(b) ? 1 : 0) - (isRecipeVerifiedSpeed(a) ? 1 : 0);
        if (verifiedDiff !== 0) return verifiedDiff;
        const catDiff = (CATEGORY_MAIN_ORDER[a.category] ?? 6) - (CATEGORY_MAIN_ORDER[b.category] ?? 6);
        if (catDiff !== 0) return catDiff;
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
    engineFilter.value = "all";
    sceneFilter.value = "all";
    onlyRecommended.value = false;
    onlyVerifiedSpeed.value = false;
    onlyCommercialFriendly.value = false;
    onlyStarred.value = false;
    onlyCustom.value = false;
    onlyFitCurrentGpu.value = false;
  }

  return {
    controls: {
      activeCategory, gpuTierFilter, engineFilter, sceneFilter, onlyStarred, onlyCustom,
      onlyRecommended, onlyVerifiedSpeed, onlyCommercialFriendly, mobileFiltersOpen,
      activeAdvancedFilterCount, visibleCategoryTabs, categoryCounts, gpuTierCounts, engineCounts, customRecipesCount,
      recommendedCount, verifiedSpeedCount, commercialFriendlyCount,
      starredIds, searchInputRef, searchQuery, sortBy, handleSearchEscape, toggleSceneFilter
    },
    onlyFitCurrentGpu, recentCustomId, starredSet, filteredRecipes, getVramFit,
    handlePickCapability, toggleStar, resetAllFilters
  };
}
