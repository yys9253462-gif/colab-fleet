<script setup lang="ts">
// 模型配方广场主页面（54 款全模态旗舰置顶排序、语音转写场景快筛、显卡档位快筛、星标收藏、多模型并排对比、显存矩阵与社区导入）
import { computed, defineAsyncComponent, nextTick, onBeforeUnmount, onMounted, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import {
  Activity,
  AlertTriangle,
  ArrowRight,
  Calculator,
  ChevronDown,
  ChevronUp,
  Copy,
  Cpu,
  Flame,
  Globe,
  Layers,
  RefreshCw,
  Scale,
  Search,
  Server,
  SlidersHorizontal,
  Star,
  Upload,
  X
} from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import { useUiStore } from "@/shared/stores/uiStore";
import { useDraftStore } from "@/shared/stores/draftStore";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import EmptyState from "@/shared/components/EmptyState.vue";
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
import ConfirmActionModal from "@/shared/components/ConfirmActionModal.vue";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import RecipeCard from "./RecipeCard.vue";
import type { VramMatrixInitial } from "./VramMatrixModal.vue";
const VramMatrixModal = defineAsyncComponent(() => import("./VramMatrixModal.vue"));
const DeployWizardModal = defineAsyncComponent(() => import("./DeployWizardModal.vue"));
const ImportRecipeModal = defineAsyncComponent(() => import("./ImportRecipeModal.vue"));
const ModelCompareDrawer = defineAsyncComponent(() => import("./ModelCompareDrawer.vue"));
import { playgroundModality, toCompatibleDraftModality } from "../playground/audioCapabilities";
import {
  computeRecipeRecommendRank,
  extractRecipeCapabilityBadges,
  isTranscriptionRecipe,
  matchesRecipeGpuTier,
  RECIPE_GPU_TIER_OPTIONS,
  triggerJsonDownload,
  type RecipeGpuTierFilter
} from "./vramEstimate";
import {
  isSshNode,
  nodeSourceBadgeClass,
  nodeSourcePrefix,
  nodeSourceShortLabel
} from "./nodeSource";

type RecipeOut = components["schemas"]["RecipeOut"];
type PoolNodeOut = components["schemas"]["PoolNodeOut"];
type RecipeDeploymentOut = components["schemas"]["RecipeDeploymentOut"];

const STARRED_STORAGE_KEY = "nexus_v2_starred_recipes";
const MAX_COMPARE_MODELS = 3;

const BASE_CATEGORY_TABS = [
  { key: "all", label: "全部最新" },
  { key: "llm", label: "大语言模型" },
  { key: "uncensored", label: "无审查模型" },
  { key: "image", label: "图像生成" },
  { key: "video", label: "视频生成" },
  { key: "audio", label: "语音与音乐" }
];
const CATEGORY_LABEL_MAP: Record<string, string> = {
  llm: "大语言模型",
  uncensored: "无审查模型",
  image: "图像生成",
  video: "视频生成",
  audio: "语音与音乐",
  custom: "自定义配方"
};

function readStarredIds(): string[] {
  try {
    const raw = localStorage.getItem(STARRED_STORAGE_KEY);
    if (!raw) return [];
    const parsed = JSON.parse(raw);
    return Array.isArray(parsed) ? parsed.filter((x): x is string => typeof x === "string") : [];
  } catch {
    return [];
  }
}

type NoviceSceneFilter = "all" | "light16" | "coding" | "thinking" | "media" | "asr";

const NOVICE_SCENE_CHIPS: ReadonlyArray<{ key: NoviceSceneFilter; label: string; hint: string }> = [
  { key: "light16", label: "≤16G 轻量入门", hint: "显存需求不超过 16GB，T4/L4 轻松畅跑" },
  { key: "coding", label: "代码编程", hint: "擅长写代码、排障与架构生成" },
  { key: "thinking", label: "深度思考", hint: "具备慢思考链与复杂数学逻辑推理" },
  { key: "media", label: "视觉与音画", hint: "中文海报绘图、音画同生视频与声音克隆" },
  { key: "asr", label: "语音转写", hint: "Whisper 与 SenseVoice 多语种极速语音识别与字幕导出" }
] as const;

const VALID_SCENE_KEYS = new Set<NoviceSceneFilter>(["light16", "coding", "thinking", "media", "asr"]);
const VALID_CATEGORY_KEYS = new Set(["all", "llm", "uncensored", "image", "video", "audio", "custom"]);

const route = useRoute();
const router = useRouter();
const ui = useUiStore();
const draftStore = useDraftStore();
const queryClient = useQueryClient();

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
const compareIds = ref<string[]>([]);
const compareOpen = ref(false);
const searchQuery = ref("");
const debouncedSearch = ref("");
const searchInputRef = ref<HTMLInputElement | null>(null);
const cloneInputRef = ref<HTMLInputElement | null>(null);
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

function handleCloneEnter(ev: KeyboardEvent): void {
  if (ev.isComposing || ev.keyCode === 229) return;
  ev.preventDefault();
  if (cloneTarget.value && cloneNameInput.value.trim() && !cloneMutation.isPending.value) {
    cloneMutation.mutate({ recipeId: cloneTarget.value.id, customName: cloneNameInput.value.trim() });
  }
}

onMounted(() => {
  window.addEventListener("keydown", handlePageKeydown);
});
onBeforeUnmount(() => {
  if (searchTimer !== null) window.clearTimeout(searchTimer);
  window.removeEventListener("keydown", handlePageKeydown);
});
const sortBy = ref<"default" | "vram_asc" | "vram_desc" | "params_desc">("default");
const onlyFitCurrentGpu = ref(false);
const selectedGuideNodeId = ref("");

const matrixOpen = ref(false);
const matrixInitial = ref<VramMatrixInitial | null>(null);
const deployTarget = ref<RecipeOut | null>(null);
const deployOpen = ref(false);
const importOpen = ref(false);
const importInitialTab = ref<"manual" | "hub">("manual");
const editingRecipe = ref<RecipeOut | null>(null);
const deleteTarget = ref<RecipeOut | null>(null);
const cloneTarget = ref<RecipeOut | null>(null);
const cloneNameInput = ref("");
const cloneOpenEditorAfter = ref(true);

watch(
  starredIds,
  (ids) => {
    try {
      localStorage.setItem(STARRED_STORAGE_KEY, JSON.stringify(ids));
    } catch {
      // 忽略浏览器本地存储受限
    }
  },
  { deep: true }
);

const starredSet = computed(() => new Set(starredIds.value));

const recipesQuery = useQuery({
  queryKey: ["recipes-catalog"],
  queryFn: () => apiFetch<{ items: RecipeOut[] | null; total: number }>("/api/recipes")
});
const nodesQuery = useQuery({
  queryKey: ["pool-nodes"],
  queryFn: () => apiFetch<{ items: PoolNodeOut[] | null; total: number }>("/api/pool/nodes")
});
const deploymentsQuery = useQuery({
  queryKey: ["recipe-deployments"],
  queryFn: () =>
    apiFetch<{ items: RecipeDeploymentOut[] | null; total: number }>("/api/recipes/deployments")
});

const recipes = computed(() => recipesQuery.data.value?.items || []);
const nodes = computed(() => nodesQuery.data.value?.items || []);
const deployments = computed(() => deploymentsQuery.data.value?.items || []);

const activeDeployments = computed(() =>
  deployments.value.filter((d) => {
    const st = (d.status || "").toLowerCase();
    return st !== "stopped" && st !== "failed";
  })
);

const busyNodeMap = computed(() => {
  const m = new Map<string, string[]>();
  for (const d of activeDeployments.value) {
    const list = m.get(d.node_id) || [];
    list.push(d.model_name || d.recipe_name);
    m.set(d.node_id, list);
  }
  return m;
});

const runningDepsByRecipe = computed(() => {
  const m = new Map<string, RecipeDeploymentOut[]>();
  for (const d of activeDeployments.value) {
    const key = d.recipe_id || d.model_name;
    if (!key) continue;
    const list = m.get(key) || [];
    list.push(d);
    m.set(key, list);
  }
  return m;
});

function getRunningDepsForRecipe(rec: RecipeOut): RecipeDeploymentOut[] {
  return runningDepsByRecipe.value.get(rec.id) || [];
}

function openRunningRecipe(rec: RecipeOut): void {
  const running = getRunningDepsForRecipe(rec);
  const first = running[0];
  if (!first) {
    void router.push("/deployments");
    return;
  }
  const tab = playgroundModality(first.gateway_access?.protocol, first.tuning_protocol, first.model_name);
  draftStore.setPlaygroundDraft({
    model: first.model_name,
    modality: toCompatibleDraftModality(tab),
    deploymentId: first.id,
    nodeId: first.node_id,
    sourceLabel: "模型广场运行中直达"
  });
  void router.push({ path: "/playground", query: { tab, model: first.model_name } });
}

function handlePickCapability(label: string): void {
  activeCategory.value = "all";
  gpuTierFilter.value = "all";
  sceneFilter.value = "all";
  searchQuery.value = label;
  debouncedSearch.value = label;
  ui.notify("info", `已按能力标签「${label}」筛选同类模型`);
}

function toggleSceneFilter(key: NoviceSceneFilter): void {
  sceneFilter.value = sceneFilter.value === key ? "all" : key;
}

const onlineNodes = computed(() =>
  nodes.value
    .filter((n) => n.status === "running" || n.status === "warm")
    .slice()
    .sort((a, b) => {
      const ba = busyNodeMap.value.has(a.id) ? 1 : 0;
      const bb = busyNodeMap.value.has(b.id) ? 1 : 0;
      if (ba !== bb) return ba - bb;
      return b.vram_total_gb - a.vram_total_gb;
    })
);

const currentGuideNode = computed(() => {
  if (selectedGuideNodeId.value) {
    const matched = onlineNodes.value.find((n) => n.id === selectedGuideNodeId.value);
    if (matched) return matched;
  }
  return onlineNodes.value[0] ?? null;
});

const maxActiveVramGb = computed(() => {
  if (currentGuideNode.value) return currentGuideNode.value.vram_total_gb;
  return onlineNodes.value.reduce((max, n) => Math.max(max, n.vram_total_gb || 0), 0);
});

watch(
  onlineNodes,
  (list) => {
    if (list.length === 0) {
      selectedGuideNodeId.value = "";
      return;
    }
    if (!selectedGuideNodeId.value || !list.some((n) => n.id === selectedGuideNodeId.value)) {
      selectedGuideNodeId.value = list[0].id;
    }
  },
  { immediate: true }
);

const visibleCategoryTabs = computed(() => {
  const hasCustom = recipes.value.some((r) => r.category === "custom");
  return hasCustom
    ? [...BASE_CATEGORY_TABS, { key: "custom", label: "自定义配方" }]
    : BASE_CATEGORY_TABS;
});

function applyRouteFilterQuery(): void {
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
  }
  if (typeof route.query.search === "string" && route.query.search.trim()) {
    searchQuery.value = route.query.search.trim();
    debouncedSearch.value = route.query.search.trim();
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
        ? `已为您锁定显卡「${draft.nodeName || draft.nodeId}」并筛选可稳跑模型`
        : `已为您定位至「${CATEGORY_LABEL_MAP[draft.category || ""] || "目标"}」模型分区`
    );
  }
  applyRouteFilterQuery();
});

watch(
  () => [route.query.category, route.query.scene, route.query.search] as const,
  () => {
    applyRouteFilterQuery();
  }
);

// 支持从「我的在线模型」失败卡片一键直达重新弹出对应模型的部署向导
watch(
  [() => route.query.deployRecipe, recipes],
  ([recipeId, list]) => {
    if (typeof recipeId !== "string" || !recipeId.trim() || list.length === 0) return;
    const matched = list.find((r) => r.id === recipeId.trim());
    if (matched) {
      deployTarget.value = matched;
      deployOpen.value = true;
      void router.replace({ path: "/recipes", query: {} });
    }
  },
  { immediate: true }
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

function getVramFit(reqVram: number): {
  fits: boolean;
  level: "safe" | "tight" | "blocked" | "none";
  tone: "success" | "warning" | "danger" | "neutral";
  label: string;
} {
  const node = currentGuideNode.value;
  if (!node || node.vram_total_gb <= 0) {
    return { fits: false, level: "none", tone: "neutral", label: "暂无在线卡" };
  }
  const total = node.vram_total_gb;
  const ratio = reqVram / total;
  if (ratio <= 0.78) {
    return { fits: true, level: "safe", tone: "success", label: `可稳跑 · 余 ${Math.max(0, total - reqVram).toFixed(0)}G` };
  }
  if (ratio <= 0.92) {
    return { fits: true, level: "tight", tone: "warning", label: `紧凑 · 余 ${Math.max(0, total - reqVram).toFixed(1)}G` };
  }
  return { fits: false, level: "blocked", tone: "danger", label: `缺显存 · 差 ${Math.ceil(reqVram - total * 0.92)}G` };
}

// 预构建全量配方检索索引，避免每次按键重复运行 55+ 次能力标签正则
const searchIndexMap = computed(() => {
  const map = new Map<string, string>();
  for (const r of recipes.value) {
    const capLabels = extractRecipeCapabilityBadges(r)
      .map((b) => b.label)
      .join(" ");
    const asrHint = isTranscriptionRecipe(r) ? "语音转写 语音识别 asr whisper sensevoice" : "";
    map.set(
      r.id,
      `${r.name} ${r.model_repo} ${r.description} ${r.default_gpu} ${r.default_quant} ${CATEGORY_LABEL_MAP[r.category] || ""} ${capLabels} ${asrHint} ${r.estimated_vram_gb}g ${r.params_b}b`.toLowerCase()
    );
  }
  return map;
});

const customRecipesCount = computed(() => recipes.value.filter((r) => !r.builtin).length);

const deleteTargetRunningDeps = computed(() =>
  deleteTarget.value ? getRunningDepsForRecipe(deleteTarget.value) : []
);

const filteredRecipes = computed(() => {
  const q = debouncedSearch.value.trim().toLowerCase();
  let list = categoryFiltered.value;
  if (gpuTierFilter.value !== "all") {
    list = list.filter((r) => matchesRecipeGpuTier(r, gpuTierFilter.value));
  }
  if (sceneFilter.value === "light16") {
    list = list.filter((r) => (r.estimated_vram_gb || 0) <= 16);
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
    list = list.filter((r) => getVramFit(r.estimated_vram_gb).fits);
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
    sorted.sort((a, b) => a.estimated_vram_gb - b.estimated_vram_gb);
  } else if (sortBy.value === "vram_desc") {
    sorted.sort((a, b) => b.estimated_vram_gb - a.estimated_vram_gb);
  } else if (sortBy.value === "params_desc") {
    sorted.sort((a, b) => (b.params_b || 0) - (a.params_b || 0) || b.estimated_vram_gb - a.estimated_vram_gb);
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

const comparedModels = computed(() =>
  compareIds.value
    .map((id) => recipes.value.find((r) => r.id === id))
    .filter((r): r is RecipeOut => Boolean(r))
);

function toggleStar(rec: RecipeOut): void {
  if (starredSet.value.has(rec.id)) {
    starredIds.value = starredIds.value.filter((id) => id !== rec.id);
    ui.notify("info", `已取消收藏「${rec.name}」`);
  } else {
    starredIds.value = [rec.id, ...starredIds.value];
    ui.notify("success", `已收藏「${rec.name}」并置顶`);
  }
}

function toggleCompare(rec: RecipeOut): void {
  if (compareIds.value.includes(rec.id)) {
    compareIds.value = compareIds.value.filter((id) => id !== rec.id);
    return;
  }
  if (compareIds.value.length >= MAX_COMPARE_MODELS) {
    ui.notify("info", `最多同时对比 ${MAX_COMPARE_MODELS} 款模型`, "请先移出 1 款后再添加");
    return;
  }
  compareIds.value = [...compareIds.value, rec.id];
}

function goRaceForRecipe(rec: RecipeOut): void {
  const targetVram = Math.ceil(rec.estimated_vram_gb || 24);
  draftStore.setRacerDraft({
    gpuTiers:
      targetVram > 40
        ? ["G4-Blackwell-96GB", "H100-80GB", "A100-80GB"]
        : targetVram > 24
        ? ["A100-40GB", "A100-80GB", "G4-Blackwell-96GB"]
        : [rec.default_gpu || "L4-24GB", "A100-40GB"],
    minVramGb: targetVram,
    sourceLabel: `模型「${rec.name}」`
  });
  compareOpen.value = false;
  void router.push("/racer");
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

function requestCloneRecipe(rec: RecipeOut): void {
  cloneTarget.value = rec;
  cloneNameInput.value = `${rec.name}（自定义副本）`;
  cloneOpenEditorAfter.value = true;
  void nextTick(() => {
    cloneInputRef.value?.focus();
    cloneInputRef.value?.select();
  });
}

const cloneMutation = useMutation({
  mutationFn: (payload: { recipeId: string; customName?: string }) =>
    apiFetch<{ ok: boolean; recipe: RecipeOut; message: string }>(
      `/api/recipes/${encodeURIComponent(payload.recipeId)}/clone`,
      {
        method: "POST",
        body: payload.customName ? { name: payload.customName } : {}
      }
    ),
  onSuccess: (res) => {
    const shouldEdit = cloneOpenEditorAfter.value;
    cloneTarget.value = null;
    recentCustomId.value = res.recipe.id;
    activeCategory.value = "all";
    onlyCustom.value = true;
    ui.notify(
      "success",
      res.message || `已克隆自定义配方「${res.recipe.name}」`,
      shouldEdit ? "已自动打开参数编辑向导，改完即可保存部署" : "已为您切换至「仅看自定义」并置顶该副本"
    );
    void queryClient.invalidateQueries({ queryKey: ["recipes-catalog"] });
    if (shouldEdit) {
      editingRecipe.value = res.recipe;
      importInitialTab.value = "manual";
      importOpen.value = true;
    }
  },
  onError: (err) => ui.notify("error", "克隆配方失败", err instanceof Error ? err.message : undefined)
});

const deleteMutation = useMutation({
  mutationFn: (recipeId: string) =>
    apiFetch<{ message: string }>(`/api/recipes/${encodeURIComponent(recipeId)}`, { method: "DELETE" }),
  onSuccess: (res) => {
    ui.notify("success", res.message || "已删除自定义配方");
    deleteTarget.value = null;
    void queryClient.invalidateQueries({ queryKey: ["recipes-catalog"] });
  },
  onError: (err) => ui.notify("error", "删除配方失败", err instanceof Error ? err.message : undefined)
});

const exportMutation = useMutation({
  mutationFn: (recipe: RecipeOut) =>
    apiFetch<components["schemas"]["RecipeExportResponse"]>(`/api/recipes/${encodeURIComponent(recipe.id)}/export`),
  onSuccess: (exported) => {
    triggerJsonDownload(`配方模板_${exported.source_recipe_id}.json`, exported);
    ui.notify("success", `已导出脱敏配方模板「${exported.name}」`, "已自动脱敏，可直接导入或分享");
  },
  onError: (err) => ui.notify("error", "导出配方模板失败", err instanceof Error ? err.message : undefined)
});

function openMatrixFor(rec?: RecipeOut): void {
  matrixInitial.value = rec
    ? {
        recipeId: rec.id,
        name: rec.name,
        paramsB: rec.params_b > 0 ? rec.params_b : Math.max(2, rec.estimated_vram_gb / 1.4),
        quantization: rec.default_quant,
        diskGb: rec.estimated_disk_gb
      }
    : null;
  matrixOpen.value = true;
}

function formatNodeTag(node: PoolNodeOut): string {
  const srcTag = nodeSourcePrefix(node);
  const models = busyNodeMap.value.get(node.id);
  const tag = models?.length
    ? models.length > 1
      ? `[忙·${models.length}模型]`
      : `[忙·${models[0].split("/").pop()?.slice(0, 10)}]`
    : "[空闲]";
  return `${srcTag}${tag} ${node.name} (${node.vram_total_gb.toFixed(0)}G)`;
}

function refreshAll(): void {
  void Promise.all([recipesQuery.refetch(), nodesQuery.refetch(), deploymentsQuery.refetch()]);
}
</script>

<template>
  <QueryErrorBanner
    v-if="recipesQuery.isError.value"
    class="mb-4"
    title="模型配方列表加载失败"
    :message="recipesQuery.error.value?.message"
    :retrying="recipesQuery.isFetching.value"
    @retry="recipesQuery.refetch()"
  />
  <div v-if="recipesQuery.data.value || !recipesQuery.isError.value" class="space-y-4">
    <!-- 精简页头工具条（移动端单行横滑减负，消除与顶栏重复大标题） -->
    <div class="flex flex-col gap-2 text-xs sm:flex-row sm:flex-wrap sm:items-center sm:justify-between sm:gap-2.5">
      <p v-if="recipesQuery.isLoading.value && recipes.length === 0" class="inline-flex items-center gap-2 text-nexus-muted">
        <span class="nexus-skeleton inline-block h-4 w-56 rounded" />
      </p>
      <p v-else class="text-nexus-muted">
        精选 <strong class="font-mono text-nexus-text">{{ recipes.length }}</strong> 款全模态开源旗舰与自定义工作流<span class="hidden sm:inline">，一键部署自动签发网关三件套</span>
      </p>
      <div class="flex max-w-full flex-nowrap items-center gap-1.5 overflow-x-auto pb-0.5 sm:flex-wrap sm:gap-2 sm:overflow-visible sm:pb-0">
        <button
          type="button"
          class="nexus-btn-secondary min-h-[36px] shrink-0 whitespace-nowrap sm:min-h-0"
          @click="void router.push('/deployments')"
        >
          <Activity class="h-3.5 w-3.5 text-emerald-500" />
          在线模型
          <span class="rounded-full bg-emerald-500/15 px-1.5 font-mono text-[11px] text-emerald-600 dark:text-emerald-400">
            {{ activeDeployments.length }}
          </span>
        </button>
        <button
          type="button"
          class="nexus-btn-secondary min-h-[36px] shrink-0 whitespace-nowrap sm:min-h-0"
          :class="comparedModels.length > 0 ? 'border-sky-500/50 text-sky-600 dark:text-sky-300' : ''"
          @click="compareOpen = true"
        >
          <Scale class="h-3.5 w-3.5 text-sky-500" />
          模型对比
          <span
            v-if="comparedModels.length > 0"
            class="rounded-full bg-sky-500/15 px-1.5 font-mono text-[11px] text-sky-600 dark:text-sky-300"
          >
            {{ comparedModels.length }}/3
          </span>
        </button>
        <button type="button" class="nexus-btn-secondary min-h-[36px] shrink-0 whitespace-nowrap sm:min-h-0" @click="openMatrixFor()">
          <Calculator class="h-3.5 w-3.5 text-indigo-500" />
          显存矩阵
        </button>
        <button
          type="button"
          class="nexus-btn-secondary min-h-[36px] shrink-0 whitespace-nowrap sm:min-h-0"
          @click="editingRecipe = null; importInitialTab = 'hub'; importOpen = true"
        >
          <Globe class="h-3.5 w-3.5 text-emerald-500" />
          社区搜索
        </button>
        <button
          type="button"
          class="nexus-btn-secondary min-h-[36px] shrink-0 whitespace-nowrap sm:min-h-0"
          @click="editingRecipe = null; importInitialTab = 'manual'; importOpen = true"
        >
          <Upload class="h-3.5 w-3.5 text-sky-500" />
          导入配方
        </button>
        <button
          type="button"
          class="nexus-btn-secondary min-h-[36px] min-w-[36px] shrink-0 px-2.5 sm:min-h-0 sm:min-w-0"
          title="刷新模型列表"
          @click="refreshAll"
        >
          <RefreshCw class="h-3.5 w-3.5" :class="recipesQuery.isFetching.value ? 'animate-spin' : ''" />
        </button>
      </div>
    </div>

    <!-- 参考显卡与显存红绿灯条 -->
    <div class="nexus-card flex flex-wrap items-center justify-between gap-2.5 rounded-2xl px-3.5 py-2.5 text-xs sm:px-4">
      <div class="flex flex-wrap items-center gap-1.5 sm:gap-2">
        <span class="inline-flex items-center gap-1.5 font-medium text-nexus-text">
          <Cpu class="h-4 w-4 text-sky-500" />
          参考显卡
        </span>
        <span
          v-if="currentGuideNode"
          class="inline-flex items-center gap-1 rounded-full border px-2 py-0.5 text-[10px] font-semibold"
          :class="nodeSourceBadgeClass(currentGuideNode)"
        >
          <Server v-if="isSshNode(currentGuideNode)" class="h-3 w-3" />
          {{ nodeSourceShortLabel(currentGuideNode) }}
        </span>
        <StatusBadge
          v-if="currentGuideNode"
          :tone="busyNodeMap.has(currentGuideNode.id) ? 'warning' : 'success'"
          dot
          :label="`${currentGuideNode.gpu_type} · 安全显存约 ${(currentGuideNode.vram_total_gb * 0.92).toFixed(0)} GB`"
        />
        <span v-else class="text-nexus-muted">当前暂无在线显卡，部署前请先抢卡或纳管自有主机</span>
      </div>

      <div class="flex w-full min-w-0 flex-wrap items-center gap-2 sm:w-auto">
        <select
          v-if="onlineNodes.length > 0"
          v-model="selectedGuideNodeId"
          aria-label="选择参考在线显卡"
          class="nexus-select w-full min-w-0 max-w-full py-1.5 sm:w-auto sm:min-w-[260px]"
        >
          <option v-for="n in onlineNodes" :key="n.id" :value="n.id">{{ formatNodeTag(n) }}</option>
        </select>
        <button
          v-if="onlineNodes.length > 0"
          type="button"
          class="min-h-[36px] rounded-xl border px-3 py-1.5 font-medium transition sm:min-h-0"
          :class="
            onlyFitCurrentGpu
              ? 'border-emerald-500/40 bg-emerald-500/12 text-emerald-700 dark:text-emerald-300'
              : 'border-nexus-border bg-nexus-elevated text-nexus-muted hover:text-nexus-text'
          "
          @click="onlyFitCurrentGpu = !onlyFitCurrentGpu"
        >
          仅看当前卡可跑
        </button>
        <button
          v-else
          type="button"
          class="nexus-btn-primary min-h-[36px] py-1.5 sm:min-h-0"
          @click="void router.push('/racer')"
        >
          去多区域抢卡 →
        </button>
      </div>
    </div>

    <!-- 分类页签 + 搜索排序（手机端单行横滑 + 高级筛选可折叠，确保首张卡片直接入屏） -->
    <div class="space-y-2">
      <div class="flex flex-col gap-2 lg:flex-row lg:items-center lg:justify-between">
        <div class="nexus-card flex max-w-full flex-nowrap items-center gap-1 overflow-x-auto rounded-xl p-1 text-xs sm:flex-wrap sm:overflow-visible">
          <button
            v-for="tab in visibleCategoryTabs"
            :key="tab.key"
            type="button"
            class="inline-flex min-h-[34px] shrink-0 items-center gap-1 whitespace-nowrap rounded-lg px-2.5 py-1.5 font-medium transition sm:min-h-0"
            :class="
              activeCategory === tab.key
                ? 'bg-sky-500/15 text-sky-600 dark:text-sky-400'
                : 'text-nexus-muted hover:bg-nexus-elevated hover:text-nexus-text'
            "
            @click="activeCategory = tab.key"
          >
            <Flame v-if="tab.key === 'uncensored'" class="h-3 w-3 text-rose-500" />
            {{ tab.label }}
            <span
              v-if="!(recipesQuery.isLoading.value && recipes.length === 0)"
              class="font-mono text-[10px] opacity-75"
            >{{ categoryCounts[tab.key] || 0 }}</span>
          </button>
        </div>

        <div class="flex flex-wrap items-center gap-1.5 text-xs sm:gap-2">
          <div class="relative min-w-[160px] flex-1 sm:w-60">
            <Search class="pointer-events-none absolute left-3 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-nexus-muted" />
            <input
              ref="searchInputRef"
              v-model="searchQuery"
              type="text"
              placeholder="搜模型名、仓库、标签或显存（按 / 聚焦）..."
              class="nexus-input bg-nexus-surface py-1.5 pl-8 pr-8"
              @keydown.escape="handleSearchEscape"
            />
            <button
              v-if="searchQuery"
              type="button"
              aria-label="清空搜索"
              class="absolute right-1 top-1/2 inline-flex h-7 w-7 -translate-y-1/2 items-center justify-center rounded-md text-nexus-muted hover:text-nexus-text"
              @click="searchQuery = ''"
            >
              <X class="h-3.5 w-3.5" />
            </button>
          </div>
          <select
            v-model="sortBy"
            aria-label="排序方式"
            class="nexus-select w-auto bg-nexus-surface py-1.5"
          >
            <option value="default">旗舰推荐置顶</option>
            <option value="params_desc">参数量从大到小</option>
            <option value="vram_asc">显存从小到大</option>
            <option value="vram_desc">显存从大到小</option>
          </select>
          <button
            type="button"
            class="nexus-btn-secondary inline-flex min-h-[36px] shrink-0 items-center gap-1 px-2.5 text-[11px] sm:hidden"
            :class="
              mobileFiltersOpen || activeAdvancedFilterCount > 0
                ? 'border-sky-500/45 bg-sky-500/12 text-sky-600 dark:text-sky-300'
                : ''
            "
            @click="mobileFiltersOpen = !mobileFiltersOpen"
          >
            <SlidersHorizontal class="h-3.5 w-3.5" />
            <span>高级筛选</span>
            <span
              v-if="activeAdvancedFilterCount > 0"
              class="rounded-full bg-sky-600 px-1.5 font-mono text-[10px] font-semibold text-white"
            >
              {{ activeAdvancedFilterCount }}
            </span>
            <ChevronUp v-if="mobileFiltersOpen" class="h-3.5 w-3.5" />
            <ChevronDown v-else class="h-3.5 w-3.5" />
          </button>
        </div>
      </div>

      <!-- 显卡档位快筛 + 星标收藏快筛 + 常用场景 + 对比提示（手机默认折叠，平板与桌面常驻平铺） -->
      <div
        class="flex-wrap items-center justify-between gap-2 text-xs"
        :class="mobileFiltersOpen ? 'flex rounded-xl border border-nexus-border bg-nexus-surface/80 p-2.5 sm:border-0 sm:bg-transparent sm:p-0' : 'hidden sm:flex'"
      >
        <div class="flex flex-wrap items-center gap-1.5">
          <span class="text-[11px] text-nexus-muted">显卡档位：</span>
          <button
            v-for="opt in RECIPE_GPU_TIER_OPTIONS"
            :key="opt.key"
            type="button"
            :title="opt.hint"
            class="inline-flex min-h-[34px] items-center gap-1 rounded-full border px-2.5 py-1 text-[11px] font-medium transition sm:min-h-0"
            :class="
              gpuTierFilter === opt.key
                ? 'border-sky-500/50 bg-sky-500/15 text-sky-600 dark:text-sky-300'
                : 'border-nexus-border bg-nexus-surface text-nexus-muted hover:border-sky-500/35 hover:text-nexus-text'
            "
            @click="gpuTierFilter = opt.key"
          >
            <span>{{ opt.label }}</span>
            <span class="font-mono text-[10px] opacity-75">{{ gpuTierCounts[opt.key] }}</span>
          </button>

          <button
            type="button"
            class="inline-flex min-h-[34px] items-center gap-1 rounded-full border px-2.5 py-1 text-[11px] font-medium transition sm:min-h-0"
            :class="
              onlyStarred
                ? 'border-amber-500/50 bg-amber-500/15 text-amber-700 dark:text-amber-300'
                : 'border-nexus-border bg-nexus-surface text-nexus-muted hover:border-amber-500/35 hover:text-nexus-text'
            "
            @click="onlyStarred = !onlyStarred"
          >
            <Star class="h-3 w-3" :class="onlyStarred ? 'fill-amber-400 text-amber-500' : ''" />
            仅看收藏
            <span class="font-mono text-[10px] tabular-nums opacity-75">{{ starredIds.length }}</span>
          </button>

          <button
            type="button"
            title="集中查看全部克隆副本与手工/社区导入的自定义模型配方"
            class="inline-flex min-h-[34px] items-center gap-1 rounded-full border px-2.5 py-1 text-[11px] font-medium transition sm:min-h-0"
            :class="
              onlyCustom
                ? 'border-amber-500/55 bg-amber-500/15 text-amber-700 dark:text-amber-300'
                : 'border-nexus-border bg-nexus-surface text-nexus-muted hover:border-amber-500/35 hover:text-nexus-text'
            "
            @click="onlyCustom = !onlyCustom"
          >
            <Layers class="h-3 w-3" />
            仅看自定义
            <span class="font-mono text-[10px] tabular-nums opacity-75">{{ customRecipesCount }}</span>
          </button>

          <span class="mx-0.5 hidden h-3.5 w-px bg-nexus-border sm:inline-block" aria-hidden="true" />
          <span class="text-[11px] text-nexus-muted">常用场景：</span>
          <button
            v-for="sc in NOVICE_SCENE_CHIPS"
            :key="sc.key"
            type="button"
            :title="sc.hint"
            class="inline-flex min-h-[34px] items-center rounded-full border px-2.5 py-1 text-[11px] font-medium transition sm:min-h-0"
            :class="
              sceneFilter === sc.key
                ? 'border-indigo-500/50 bg-indigo-500/15 text-indigo-700 dark:text-indigo-300'
                : 'border-nexus-border bg-nexus-surface text-nexus-muted hover:border-indigo-500/35 hover:text-nexus-text'
            "
            @click="toggleSceneFilter(sc.key)"
          >
            {{ sc.label }}
          </button>
        </div>

        <div
          v-if="comparedModels.length > 0"
          class="flex items-center gap-2 rounded-full border border-sky-500/35 bg-sky-500/10 px-3 py-1 text-[11px] text-sky-700 dark:text-sky-300"
        >
          <span>已选 {{ comparedModels.length }} 款模型待对比</span>
          <button type="button" class="font-semibold underline" @click="compareOpen = true">立即并排对比</button>
          <button type="button" class="text-nexus-muted hover:text-rose-500" @click="compareIds = []">清空</button>
        </div>
      </div>
    </div>

    <!-- 1:1 等高骨架屏（对齐真实模型卡 ~290px 高度，消除冷加载切换纵跳 CLS） -->
    <div v-if="recipesQuery.isLoading.value && recipes.length === 0" class="grid gap-4 md:grid-cols-2 xl:grid-cols-3">
      <div
        v-for="i in 6"
        :key="i"
        class="nexus-card flex min-h-[288px] flex-col justify-between rounded-2xl p-4"
      >
        <div class="space-y-2.5">
          <div class="flex items-start justify-between gap-2">
            <div class="flex-1 space-y-1.5">
              <div class="nexus-skeleton h-5 w-3/4 rounded-lg" />
              <div class="nexus-skeleton h-3.5 w-1/2 rounded-md" />
            </div>
            <div class="flex shrink-0 items-center gap-1">
              <div class="nexus-skeleton h-7 w-7 rounded-lg" />
              <div class="nexus-skeleton h-7 w-12 rounded-lg" />
            </div>
          </div>
          <div class="flex items-center gap-1.5">
            <div class="nexus-skeleton h-5 w-16 rounded-full" />
            <div class="nexus-skeleton h-5 w-20 rounded-full" />
            <div class="nexus-skeleton h-5 w-14 rounded-full" />
          </div>
          <div class="space-y-1.5 pt-0.5">
            <div class="nexus-skeleton h-4 w-full rounded-md" />
            <div class="nexus-skeleton h-4 w-5/6 rounded-md" />
          </div>
          <div class="nexus-skeleton h-14 w-full rounded-xl" />
        </div>
        <div class="mt-3 flex items-center gap-1.5 border-t border-nexus-border pt-3">
          <div class="nexus-skeleton h-8 w-16 rounded-xl" />
          <div class="nexus-skeleton h-8 w-16 rounded-xl" />
          <div class="nexus-skeleton h-8 flex-1 rounded-xl" />
        </div>
      </div>
    </div>

    <!-- 空状态 -->
    <EmptyState
      v-else-if="filteredRecipes.length === 0"
      illustration="models"
      title="未找到匹配的开源模型配方"
      description="可尝试清空关键词、切回全部显卡档位或关闭收藏/当前卡筛选浏览完整模型目录。"
      primary-label="重置全部筛选"
      @primary="resetAllFilters"
    />

    <!-- 模型卡片网格 -->
    <div v-else class="grid grid-cols-1 gap-3.5 md:grid-cols-2 xl:grid-cols-3">
      <RecipeCard
        v-for="rec in filteredRecipes"
        :key="rec.id"
        :recipe="rec"
        :category-label="CATEGORY_LABEL_MAP[rec.category] || rec.category"
        :fit-level="getVramFit(rec.estimated_vram_gb).level"
        :fit-tone="getVramFit(rec.estimated_vram_gb).tone"
        :fit-label="getVramFit(rec.estimated_vram_gb).label"
        :reference-vram-gb="currentGuideNode?.vram_total_gb || 0"
        :running-count="getRunningDepsForRecipe(rec).length"
        :starred="starredSet.has(rec.id)"
        :compared="compareIds.includes(rec.id)"
        :compare-full="compareIds.length >= MAX_COMPARE_MODELS"
        :cloning="cloneMutation.isPending.value"
        @matrix="openMatrixFor"
        @clone="requestCloneRecipe"
        @export="(r) => exportMutation.mutate(r)"
        @deploy="(r) => { deployTarget = r; deployOpen = true; }"
        @open-running="openRunningRecipe"
        @pick-capability="handlePickCapability"
        @race="goRaceForRecipe"
        @edit="(r) => { editingRecipe = r; importInitialTab = 'manual'; importOpen = true; }"
        @delete="(r) => { deleteTarget = r; }"
        @toggle-star="toggleStar"
        @toggle-compare="toggleCompare"
      />
    </div>

    <!-- 4 个重弹窗全部严格按需挂载（v-if 门控），首屏立省 ~64 kB 异步分包请求 -->
    <VramMatrixModal v-if="matrixOpen" v-model:open="matrixOpen" :initial="matrixInitial" />
    <ModelCompareDrawer
      v-if="compareOpen"
      v-model:open="compareOpen"
      :models="comparedModels"
      :max-active-vram-gb="maxActiveVramGb"
      @deploy="(r) => { compareOpen = false; deployTarget = r; deployOpen = true; }"
      @race="goRaceForRecipe"
      @remove="(id) => { compareIds = compareIds.filter((x) => x !== id); }"
      @clear="compareIds = []"
    />
    <DeployWizardModal
      v-if="deployOpen && deployTarget"
      v-model:open="deployOpen"
      :recipe="deployTarget"
      :nodes="nodes"
      :active-deployments="activeDeployments"
      :preferred-node-id="currentGuideNode?.id"
      @deployed="() => { void queryClient.invalidateQueries({ queryKey: ['recipe-deployments'] }); void queryClient.invalidateQueries({ queryKey: ['pool-nodes'] }); void queryClient.invalidateQueries({ queryKey: ['gateway-keys'] }); }"
    />
    <ImportRecipeModal
      v-if="importOpen"
      v-model:open="importOpen"
      :editing-recipe="editingRecipe"
      :initial-tab="importInitialTab"
      @saved="(savedRec) => { recentCustomId = savedRec.id; void queryClient.invalidateQueries({ queryKey: ['recipes-catalog'] }); }"
    />

    <!-- 克隆自定义副本轻量命名弹窗 -->
    <ModalDialog
      :open="Boolean(cloneTarget)"
      title="克隆为可编辑自定义配方"
      :subtitle="cloneTarget ? `源模板：${cloneTarget.name}` : ''"
      size="sm"
      :busy="cloneMutation.isPending.value"
      @update:open="(v) => { if (!v) cloneTarget = null; }"
    >
      <template #icon>
        <Copy class="h-4 w-4 text-sky-500" />
      </template>
      <div class="space-y-3 text-xs">
        <label class="block space-y-1">
          <span class="text-nexus-muted">自定义副本名称</span>
          <input
            ref="cloneInputRef"
            v-model="cloneNameInput"
            type="text"
            maxlength="120"
            placeholder="输入便于辨识的自定义配方名称..."
            class="nexus-input"
            @keydown.enter="handleCloneEnter"
          />
        </label>
        <label class="flex cursor-pointer items-center gap-2 text-[11px] text-nexus-muted">
          <input v-model="cloneOpenEditorAfter" type="checkbox" class="h-3.5 w-3.5 accent-sky-600" />
          <span>克隆完成后立即打开参数与工作流编辑弹窗</span>
        </label>
      </div>
      <template #footer>
        <button type="button" class="nexus-btn-secondary" :disabled="cloneMutation.isPending.value" @click="cloneTarget = null">
          取消
        </button>
        <button
          type="button"
          class="nexus-btn-primary"
          :disabled="!cloneNameInput.trim() || cloneMutation.isPending.value"
          @click="() => { if (cloneTarget) cloneMutation.mutate({ recipeId: cloneTarget.id, customName: cloneNameInput.trim() }); }"
        >
          {{ cloneMutation.isPending.value ? "克隆中..." : "确认克隆" }}
        </button>
      </template>
    </ModalDialog>

    <!-- 删除自定义配方确认弹窗（实时检出运行中占用部署并前置拦截防误删） -->
    <ModalDialog
      v-if="deleteTarget && deleteTargetRunningDeps.length > 0"
      :open="true"
      title="当前无法删除：存在运行中部署占用"
      :subtitle="`自定义配方「${deleteTarget.name}」正在被活跃模型服务引用`"
      size="md"
      @update:open="(v) => { if (!v) deleteTarget = null; }"
    >
      <template #icon>
        <AlertTriangle class="h-4 w-4 text-rose-500" />
      </template>
      <div class="space-y-3 text-xs">
        <div class="rounded-xl border border-rose-500/35 bg-rose-500/10 p-3 text-rose-800 dark:text-rose-200">
          以下 {{ deleteTargetRunningDeps.length }} 个在线模型部署正在使用此自定义配方，请先前往「我的在线模型」下线停服后再执行删除：
        </div>
        <ul class="space-y-1.5 rounded-xl border border-nexus-border bg-nexus-elevated p-3">
          <li
            v-for="dep in deleteTargetRunningDeps"
            :key="dep.id"
            class="flex items-center justify-between gap-2 text-[11px]"
          >
            <span class="truncate font-mono font-medium text-nexus-text">{{ dep.model_name }}</span>
            <span class="shrink-0 text-nexus-muted">{{ dep.node_name }}</span>
          </li>
        </ul>
      </div>
      <template #footer>
        <button type="button" class="nexus-btn-secondary" @click="deleteTarget = null">关闭</button>
        <button
          type="button"
          class="nexus-btn-primary"
          @click="() => { deleteTarget = null; void router.push('/deployments'); }"
        >
          先去我的在线模型停服
          <ArrowRight class="h-3.5 w-3.5" />
        </button>
      </template>
    </ModalDialog>

    <ConfirmActionModal
      v-else
      :open="Boolean(deleteTarget)"
      title="确认删除自定义配方"
      :description="`删除后将无法恢复自定义配方「${deleteTarget?.name || ''}」。当前无运行中部署占用，可安全删除。`"
      tone="danger"
      confirm-label="确认删除"
      :loading="deleteMutation.isPending.value"
      @update:open="(v) => { if (!v) deleteTarget = null; }"
      @confirm="() => { if (deleteTarget) deleteMutation.mutate(deleteTarget.id); }"
    />
  </div>
</template>
