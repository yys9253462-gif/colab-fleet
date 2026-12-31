<script setup lang="ts">
import { lazyModule } from "@/shared/lazyModule";
import { RECIPE_NAME_LIMIT } from "./recipeName";
import "./recipeDialogs.css";
import { deploymentListQuery } from "@/shared/api/deploymentList";
import { isDiscoveredCloud } from "@/features/accounts/remoteNode";
import { formatDeploymentNode, formatNodeLabel } from "@/shared/utils/format";
// 模型配方广场主页面（141 款全模态旗舰置顶排序、智能选型决策台、语音转写场景快筛、显卡档位快筛、星标收藏、多模型并排对比、显存矩阵与社区导入）
import { computed, defineAsyncComponent, nextTick, onBeforeUnmount, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import {
  Activity,
  AlertTriangle,
  ArrowRight,
  Calculator,
  Copy,
  Cpu,
  Globe,
  Library,
  RefreshCw,
  Scale,
  Server,
  Upload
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
import { syncDeploymentKeys } from "../deployments/deploymentKeySync";
const VramMatrixModal = defineAsyncComponent(lazyModule("VramMatrixModal", () => import("./VramMatrixModal.vue")));
const DeployWizardModal = defineAsyncComponent(lazyModule("DeployWizardModal", () => import("./DeployWizardModal.vue")));
const ImportRecipeModal = defineAsyncComponent(lazyModule("ImportRecipeModal", () => import("./ImportRecipeModal.vue")));
const ModelCompareDrawer = defineAsyncComponent(lazyModule("ModelCompareDrawer", () => import("./ModelCompareDrawer.vue")));
import { playgroundModality, toCompatibleDraftModality } from "../playground/audioCapabilities";
import {
  calcMinVramGbForRacer,
  defaultVramGb,
  isBasaltRecipe,
  isDeploymentReadyForExperience,
  isVllmRecipe,
  partitionRecipeDeployments,
  recommendedRacerTiersForVram,
  VRAM_SAFE_FRACTION,
  triggerJsonDownload,
  type RecipeGpuTierFilter
} from "./vramEstimate";
import { resolveEffectiveNodeVramGb, resolveNodeRamTelemetry } from "@/shared/utils/gpuTiers";
import { CATEGORY_LABEL_MAP, useRecipeFilters } from "./useRecipeFilters";
import RecipeFilterBar from "./RecipeFilterBar.vue";
import RecipeRecommendationDeck from "./RecipeRecommendationDeck.vue";
import type { RecipeWithGuide } from "./recipeGuide";
import {
  isSshNode,
  isExclusivelyLocked,
  nodeSourceBadgeClass,
  nodeSourcePrefix,
  nodeSourceShortLabel
} from "./nodeSource";

type RecipeOut = RecipeWithGuide;
type PoolNodeOut = components["schemas"]["PoolNodeOut"];
type RecipeDeploymentOut = components["schemas"]["RecipeDeploymentOut"];

const MAX_COMPARE_MODELS = 3;

const route = useRoute();
const router = useRouter();
const ui = useUiStore();
const draftStore = useDraftStore();
const queryClient = useQueryClient();

const compareIds = ref<string[]>([]);
const compareOpen = ref(false);
const cloneInputRef = ref<HTMLInputElement | null>(null);
function handleCloneEnter(ev: KeyboardEvent): void {
  if (ev.isComposing || ev.keyCode === 229) return;
  ev.preventDefault();
  submitClone();
}
function submitClone(): void {
  if (cloneTarget.value && cloneNameInput.value.trim() && !cloneNameTooLong.value && !cloneMutation.isPending.value) {
    cloneMutation.mutate({ recipeId: cloneTarget.value.id, customName: cloneNameInput.value.trim() });
  }
}

const selectedGuideNodeId = ref("");

const matrixOpen = ref(false);
const matrixInitial = ref<RecipeOut | null>(null);
const deployTarget = ref<RecipeOut | null>(null);
const deployOpen = ref(false);
const importOpen = ref(false);
const importInitialTab = ref<"manual" | "hub">("manual");
const editingRecipe = ref<RecipeOut | null>(null);
const deleteTarget = ref<RecipeOut | null>(null);
const cloneTarget = ref<RecipeOut | null>(null);
const cloneNameInput = ref("");
const cloneNameTooLong = computed(() => Array.from(cloneNameInput.value.trim()).length > RECIPE_NAME_LIMIT);
const cloneOpenEditorAfter = ref(true);

const recipesQuery = useQuery({
  queryKey: ["recipes-catalog"],
  queryFn: () => apiFetch<{ items: RecipeOut[] | null; total: number }>("/api/recipes")
});
const nodesRequestedAt = ref(0);
const nodesQuery = useQuery({
  queryKey: ["pool-nodes"],
  queryFn: async () => {
    const startedAt = Date.now();
    const res = await apiFetch<{ items: PoolNodeOut[] | null; total: number }>("/api/pool/nodes");
    nodesRequestedAt.value = startedAt;
    return res;
  }
});
const deploymentsQuery = useQuery({ ...deploymentListQuery({ status: "active", limit: 200 }), staleTime: 0 });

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

const isReadyDep = (dep: RecipeDeploymentOut): boolean => {
  if (typeof isDeploymentReadyForExperience === "function") {
    return isDeploymentReadyForExperience(dep);
  }
  const st = (dep.status || "").trim().toLowerCase();
  if (st === "ready") return true;
  if (st === "running" || st === "deployed") {
    return dep.mode === "simulation" || Boolean((dep.ready_at || "").trim());
  }
  return false;
};

const runningDepsByRecipe = computed(() => {
  const m = new Map<string, RecipeDeploymentOut[]>();
  for (const d of activeDeployments.value) {
    if (!isReadyDep(d)) continue;
    const key = d.recipe_id || d.model_name;
    if (!key) continue;
    const list = m.get(key) || [];
    list.push(d);
    m.set(key, list);
  }
  return m;
});

const startingDepsByRecipe = computed(() => {
  const m = new Map<string, RecipeDeploymentOut[]>();
  for (const d of activeDeployments.value) {
    if (isReadyDep(d)) continue;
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

function getStartingDepsForRecipe(rec: RecipeOut): RecipeDeploymentOut[] {
  return startingDepsByRecipe.value.get(rec.id) || [];
}

function openProgressRecipe(rec: RecipeOut): void {
  const starting = getStartingDepsForRecipe(rec);
  const first = starting[0];
  if (first) {
    void router.push({ path: "/deployments", query: { deploymentId: first.id } });
    return;
  }
  void router.push("/deployments");
}

function openRunningRecipe(rec: RecipeOut): void {
  const running = getRunningDepsForRecipe(rec);
  const first = running[0];
  if (!first) {
    openProgressRecipe(rec);
    return;
  }
  const tab = playgroundModality(first.gateway_access?.protocol, first.tuning_protocol, first.model_name);
  draftStore.setPlaygroundDraft({
    model: first.model_name,
    modality: toCompatibleDraftModality(tab),
    deploymentId: first.id,
    apiKey: first.gateway_access?.api_key || undefined,
    nodeId: first.node_id,
    sourceLabel: "模型广场运行中直达"
  });
  void router.push({ path: "/playground", query: { tab, model: first.model_name, deploymentId: first.id } });
}

function guidePriority(node: PoolNodeOut) {
  if (isExclusivelyLocked(node)) return 3;
  if (busyNodeMap.value.has(node.id)) return 1;
  return isDiscoveredCloud(node) ? 2 : 0;
}

const onlineNodes = computed(() =>
  nodes.value
    .filter((n) => n.status === "running" || n.status === "warm")
    .slice()
    .sort((a, b) => {
      return guidePriority(a) - guidePriority(b) || b.vram_total_gb - a.vram_total_gb;
    })
);

const currentGuideNode = computed(() => {
  if (selectedGuideNodeId.value) {
    return onlineNodes.value.find(n => n.id === selectedGuideNodeId.value) ?? null;
  }
  return onlineNodes.value[0] ?? null;
});

const maxActiveVramGb = computed(() =>
  currentGuideNode.value
    ? resolveEffectiveNodeVramGb(
        currentGuideNode.value.gpu_type,
        currentGuideNode.value.source_type,
        currentGuideNode.value.vram_total_gb
      )
    : 0
);

const maxActiveRamGb = computed(() => {
  if (!currentGuideNode.value) return 0;
  const ram = resolveNodeRamTelemetry(currentGuideNode.value);
  return ram.availGb > 0 ? ram.availGb : ram.totalGb;
});

const {
  controls, onlyFitCurrentGpu, recentCustomId, starredSet, filteredRecipes, getVramFit,
  handlePickCapability, toggleStar, resetAllFilters
} = useRecipeFilters(recipes, currentGuideNode, selectedGuideNodeId);

const highlightedRecipeId = ref("");
let highlightTimer: number | null = null;

function clearHighlightTimer(): void {
  if (highlightTimer !== null && typeof window !== "undefined") {
    window.clearTimeout(highlightTimer);
    highlightTimer = null;
  }
}

onBeforeUnmount(() => {
  clearHighlightTimer();
});

// 点击决策台「定位卡片」：清除可能遮挡该卡片的筛选并平滑滚动到卡片施加 1.8 秒柔光高亮
async function locateRecipeCard(rec: RecipeOut): Promise<void> {
  const alreadyVisible = filteredRecipes.value.some((item) => item.id === rec.id);
  if (!alreadyVisible) {
    resetAllFilters();
    if (rec.category && rec.category !== "all") {
      controls.activeCategory.value = rec.category;
    }
  }
  highlightedRecipeId.value = rec.id;
  clearHighlightTimer();
  await nextTick();
  if (typeof document !== "undefined") {
    const escapedId =
      typeof CSS !== "undefined" && typeof CSS.escape === "function"
        ? CSS.escape(rec.id)
        : rec.id.replace(/["\\]/g, "\\$&");
    const targetEl = document.querySelector<HTMLElement>(`[data-recipe-id="${escapedId}"]`);
    targetEl?.scrollIntoView({ behavior: "smooth", block: "center" });
  }
  if (typeof window !== "undefined") {
    highlightTimer = window.setTimeout(() => {
      if (highlightedRecipeId.value === rec.id) {
        highlightedRecipeId.value = "";
      }
      highlightTimer = null;
    }, 1800);
  }
}

function applyDeckGpuTier(tier: RecipeGpuTierFilter): void {
  controls.gpuTierFilter.value = tier;
  const labelMap: Record<RecipeGpuTierFilter, string> = {
    all: "全部档位",
    t4: "T4 16GB",
    l4: "L4 24GB",
    a100: "A100 40/80GB",
    g4: "G4 96GB / H100"
  };
  ui.notify("info", `已按显卡档位「${labelMap[tier]}」筛选全量模型列表`);
}

// 打开部署向导时主动拉取最新节点缓存，避免停留期间外部独占锁变化未及时同步
function openDeployWizard(rec: RecipeOut): void {
  deployTarget.value = rec;
  deployOpen.value = true;
  void nodesQuery.refetch();
}

// 支持从「我的在线模型」失败卡片一键直达重新弹出对应模型的部署向导
watch(
  [() => route.query.deployRecipe, recipes],
  ([recipeId, list]) => {
    if (typeof recipeId !== "string" || !recipeId.trim() || list.length === 0) return;
    const matched = list.find((r) => r.id === recipeId.trim());
    if (matched) {
      openDeployWizard(matched);
      const query = { ...route.query };
      delete query.deployRecipe;
      void router.replace({ path: "/recipes", query });
    }
  },
  { immediate: true }
);

const deleteTargetRunningDeps = computed(() =>
  deleteTarget.value ? getRunningDepsForRecipe(deleteTarget.value) : []
);

const comparedModels = computed(() =>
  compareIds.value
    .map((id) => recipes.value.find((r) => r.id === id))
    .filter((r): r is RecipeOut => Boolean(r))
);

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
  const basalt = isBasaltRecipe(rec);
  const required = defaultVramGb(rec) || (basalt ? 36 : 24);
  const vllm = isVllmRecipe(rec);
  const targetVram = basalt ? Math.max(96, calcMinVramGbForRacer(required, false)) : calcMinVramGbForRacer(required, vllm);
  draftStore.setRacerDraft({
    gpuTiers: basalt ? ["G4-Blackwell-96GB"] : recommendedRacerTiersForVram(required, rec.default_gpu, vllm),
    minVramGb: targetVram,
    sourceLabel: `模型「${rec.name}」`
  });
  compareOpen.value = false;
  void router.push("/racer");
}

function requestCloneRecipe(rec: RecipeOut): void {
  cloneTarget.value = rec;
  const suffix = "（自定义副本）";
  cloneNameInput.value = Array.from(rec.name).slice(0, RECIPE_NAME_LIMIT - suffix.length).join("") + suffix;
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
    controls.activeCategory.value = "all";
    controls.onlyCustom.value = true;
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
  matrixInitial.value = rec ?? null;
  matrixOpen.value = true;
}

function formatNodeTag(node: PoolNodeOut): string {
  const srcTag = nodeSourcePrefix(node);
  const models = busyNodeMap.value.get(node.id);
  const tag = isExclusivelyLocked(node) ? "[已独占]" : models?.length
    ? models.length > 1
      ? `[忙·${models.length}模型]`
      : `[忙·${models[0].split("/").pop()?.slice(0, 10)}]`
    : isDiscoveredCloud(node) ? "[占用待核实]" : "[空闲]";
  return `${srcTag}${tag} ${formatNodeLabel(node, ui.privacyMask)} (${node.vram_total_gb.toFixed(1)} GB)`;
}

function runningNodeLabel(dep: RecipeDeploymentOut): string {
  const host = nodes.value.find(node => node.id === dep.node_id && node.mode === dep.mode);
  return formatDeploymentNode(dep, host, ui.privacyMask);
}

function refreshAll(): void {
  void Promise.all([recipesQuery.refetch(), nodesQuery.refetch(), deploymentsQuery.refetch()]);
}

function refreshAfterDeploy(dep: RecipeDeploymentOut, replaced: string[]): void {
  void syncDeploymentKeys(queryClient, dep, false, replaced);
  void queryClient.invalidateQueries({ queryKey: ["pool-nodes"] });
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
  <div v-if="recipesQuery.data.value || !recipesQuery.isError.value" class="recipe-catalog">
    <header class="catalog-heading">
      <div class="catalog-title">
        <span class="catalog-emblem"><Library aria-hidden="true" /></span>
        <div>
          <h2>模型目录</h2>
          <p v-if="recipesQuery.isLoading.value && recipes.length === 0" class="nexus-skeleton h-4 w-24" />
          <p v-else aria-live="polite" class="num-tabular">
            <strong>{{ filteredRecipes.length }}</strong> 款配方
            <span v-if="filteredRecipes.length !== recipes.length"> · 共 {{ recipes.length }} 款</span>
          </p>
        </div>
      </div>
      <div class="recipe-toolbar grid w-full grid-cols-3 items-stretch gap-1.5 sm:flex sm:w-auto sm:flex-wrap sm:gap-2">
        <button
          type="button"
          class="nexus-btn-secondary min-h-11 min-w-0 px-1.5 sm:min-h-9 sm:px-3"
          @click="void router.push('/deployments')"
        >
          <Activity class="h-3.5 w-3.5" />
          在线模型
          <span class="online-total num-tabular text-emerald-700 dark:text-emerald-300">
            {{ activeDeployments.length }}
          </span>
        </button>
        <button
          type="button"
          class="nexus-btn-secondary min-h-11 min-w-0 px-1.5 sm:min-h-9 sm:px-3"
          :class="comparedModels.length > 0 ? 'border-sky-500/50 text-sky-600 dark:text-sky-300' : ''"
          @click="compareOpen = true"
        >
          <Scale class="h-3.5 w-3.5" />
          模型对比
          <span
            v-if="comparedModels.length > 0"
            class="rounded-full bg-sky-500/15 px-1.5 num-tabular text-xs text-sky-600 dark:text-sky-300"
          >
            {{ comparedModels.length }}/3
          </span>
        </button>
        <button type="button" class="nexus-btn-secondary min-h-11 min-w-0 px-1.5 sm:min-h-9 sm:px-3" @click="openMatrixFor()">
          <Calculator class="h-3.5 w-3.5" />
          显存矩阵
        </button>
        <button
          type="button"
          class="nexus-btn-secondary min-h-11 min-w-0 px-1.5 sm:min-h-9 sm:px-3"
          @click="editingRecipe = null; importInitialTab = 'hub'; importOpen = true"
        >
          <Globe class="h-3.5 w-3.5" />
          社区搜索
        </button>
        <button
          type="button"
          class="nexus-btn-primary min-h-11 min-w-0 px-1.5 sm:min-h-9 sm:px-3"
          @click="editingRecipe = null; importInitialTab = 'manual'; importOpen = true"
        >
          <Upload class="h-3.5 w-3.5" />
          导入配方
        </button>
        <button
          type="button"
          class="nexus-btn-secondary min-h-11 min-w-11 px-2 sm:min-h-9 sm:min-w-9"
          title="刷新模型列表" aria-label="刷新模型列表"
          @click="refreshAll"
        >
          <RefreshCw class="h-3.5 w-3.5" :class="recipesQuery.isFetching.value ? 'animate-spin' : ''" />
        </button>
      </div>
    </header>

    <RecipeRecommendationDeck
      v-if="recipes.length > 0"
      :recipes="recipes"
      :active-category="controls.activeCategory.value"
      :online-gpu-type="currentGuideNode?.gpu_type || ''"
      :online-node-label="currentGuideNode ? formatNodeLabel(currentGuideNode, ui.privacyMask) : ''"
      :active-list-gpu-tier="controls.gpuTierFilter.value"
      :is-searching="Boolean(controls.searchQuery.value.trim())"
      :only-starred="controls.onlyStarred.value"
      :only-custom="controls.onlyCustom.value"
      @deploy="openDeployWizard"
      @locate="locateRecipeCard"
      @apply-gpu-tier="applyDeckGpuTier"
    />

    <RecipeFilterBar
      :controls="controls"
      :initial-loading="recipesQuery.isLoading.value && recipes.length === 0"
      :compare-count="comparedModels.length"
      @compare="compareOpen = true"
      @clear="compareIds = []"
    >
      <template #reference>
        <div class="reference-controls">
          <span class="reference-label">
            <Cpu class="h-4 w-4" />参考显卡
          </span>
          <select
            v-if="onlineNodes.length > 0"
            v-model="selectedGuideNodeId"
            aria-label="选择参考在线显卡"
            :title="currentGuideNode ? formatNodeTag(currentGuideNode) : undefined"
            class="nexus-select min-h-11 w-full min-w-0 sm:min-h-9 sm:w-auto sm:max-w-[34rem] sm:flex-1"
          >
            <option value="">自动参考 · {{ onlineNodes[0] ? formatNodeTag(onlineNodes[0]) : "暂无在线显卡" }}</option>
            <option v-if="selectedGuideNodeId && !currentGuideNode" :value="selectedGuideNodeId" disabled>所选显卡已离线，请重新选择</option>
            <option v-for="n in onlineNodes" :key="n.id" :value="n.id">{{ formatNodeTag(n) }}</option>
          </select>
          <span
            v-if="currentGuideNode"
            class="reference-source inline-flex items-center gap-1 rounded-full border px-2 py-0.5 text-[10px] font-semibold"
            :class="nodeSourceBadgeClass(currentGuideNode)"
          >
            <Server v-if="isSshNode(currentGuideNode)" class="h-3 w-3" />
            {{ nodeSourceShortLabel(currentGuideNode) }}
          </span>
          <StatusBadge
            v-if="currentGuideNode"
            class="reference-budget"
            :tone="guidePriority(currentGuideNode) ? 'warning' : 'success'"
            dot
            :label="
              currentGuideNode.vram_used_gb > 0.5
                ? `${currentGuideNode.gpu_type} · 安全线 ${(maxActiveVramGb * VRAM_SAFE_FRACTION).toFixed(1)} GiB（已占 ${currentGuideNode.vram_used_gb.toFixed(1)} GB）`
                : `${currentGuideNode.gpu_type} · 空卡安全线 ${(maxActiveVramGb * VRAM_SAFE_FRACTION).toFixed(1)} GiB`
            "
          />
          <span v-if="!currentGuideNode && !onlineNodes.length" class="text-nexus-muted">当前暂无在线显卡，部署前请先抢卡或纳管自有主机</span>
          <button
            v-if="onlineNodes.length > 0"
            type="button"
            class="capacity-toggle"
            :aria-pressed="onlyFitCurrentGpu"
            @click="onlyFitCurrentGpu = !onlyFitCurrentGpu"
          >
            <span aria-hidden="true"></span>
            仅看符合空卡容量
          </button>
          <button v-else type="button" class="nexus-btn-primary sm:ml-auto" @click="void router.push('/racer')">
            去多区域抢卡 <ArrowRight class="h-3.5 w-3.5" />
          </button>
        </div>
      </template>
    </RecipeFilterBar>

    <p v-if="currentGuideNode" class="flex items-center gap-2 text-xs text-nexus-muted">
      <span class="relative h-1.5 w-9 shrink-0 rounded-full bg-nexus-border" aria-hidden="true">
        <span class="absolute inset-y-0 left-0 w-3/5 rounded-full bg-emerald-500"></span>
        <span class="absolute inset-y-0 left-[92%] w-0.5 bg-rose-500"></span>
      </span>
      按默认参数估算显存，红线为参考卡容量的 92%。部署时另计同卡占用。
    </p>

    <!-- 冷加载占位 -->
    <div v-if="recipesQuery.isLoading.value && recipes.length === 0" class="recipe-grid grid gap-4">
      <div
        v-for="i in 6"
        :key="i"
        class="nexus-card flex min-h-[318px] flex-col justify-between rounded-2xl p-4"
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
      class="catalog-empty"
      illustration="search"
      title="未找到匹配的开源模型配方"
      description="试试其他关键词，或重置类型、显卡和收藏筛选，查看全部配方。"
      primary-label="重置全部筛选"
      @primary="resetAllFilters"
    />

    <!-- 模型卡片网格 -->
    <div v-else class="recipe-grid grid gap-4">
      <RecipeCard
        v-for="rec in filteredRecipes"
        :key="rec.id"
        :recipe="rec"
        :category-label="CATEGORY_LABEL_MAP[rec.category] || rec.category"
        :fit-level="getVramFit(rec).level"
        :fit-tone="getVramFit(rec).tone"
        :fit-label="getVramFit(rec).label"
        :reference-vram-gb="maxActiveVramGb"
        :running-count="getRunningDepsForRecipe(rec).length"
        :starting-count="getStartingDepsForRecipe(rec).length"
        :starred="starredSet.has(rec.id)"
        :compared="compareIds.includes(rec.id)"
        :compare-full="compareIds.length >= MAX_COMPARE_MODELS"
        :cloning="cloneMutation.isPending.value"
        :highlighted="highlightedRecipeId === rec.id"
        @matrix="openMatrixFor"
        @clone="requestCloneRecipe"
        @export="(r) => exportMutation.mutate(r)"
        @deploy="openDeployWizard"
        @open-running="openRunningRecipe"
        @open-progress="openProgressRecipe"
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
      :max-active-ram-gb="maxActiveRamGb"
      @deploy="(r) => { compareOpen = false; openDeployWizard(r); }"
      @race="goRaceForRecipe"
      @remove="(id) => { compareIds = compareIds.filter((x) => x !== id); }"
      @clear="compareIds = []"
    />
    <DeployWizardModal
      v-if="deployOpen && deployTarget"
      v-model:open="deployOpen"
      :recipe="deployTarget"
      :nodes="nodes"
      :nodes-updated-at="nodesQuery.dataUpdatedAt.value"
      :nodes-requested-at="nodesRequestedAt"
      :active-deployments="activeDeployments"
      :preferred-node-id="selectedGuideNodeId || undefined"
      @deployed="refreshAfterDeploy"
      @refresh-nodes="void nodesQuery.refetch()"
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
        <span class="recipe-dialog-mark"><Copy aria-hidden="true" /></span>
      </template>
      <div class="recipe-sheet clone-fields space-y-3 text-xs">
        <label class="block space-y-1">
          <span class="text-nexus-muted">自定义副本名称</span>
          <input
            ref="cloneInputRef"
            v-model="cloneNameInput"
            type="text"
            :aria-invalid="cloneNameTooLong"
            placeholder="输入便于辨识的自定义配方名称..."
            class="nexus-input"
            @keydown.enter="handleCloneEnter"
          />
          <span v-if="cloneNameTooLong" role="alert" class="block text-rose-700 dark:text-rose-300">副本名称不能超过 {{ RECIPE_NAME_LIMIT }} 个字符</span>
        </label>
        <label class="flex cursor-pointer items-center gap-2 text-xs text-nexus-secondary">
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
          :disabled="!cloneNameInput.trim() || cloneNameTooLong || cloneMutation.isPending.value"
          @click="submitClone"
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
      <div class="recipe-sheet space-y-3 text-xs">
        <div class="rounded-xl border border-rose-500/35 bg-rose-500/10 p-3 text-rose-800 dark:text-rose-200">
          以下 {{ deleteTargetRunningDeps.length }} 个在线模型部署正在使用此自定义配方，请先前往「我的在线模型」下线停服后再执行删除：
        </div>
        <ul class="space-y-1.5 rounded-xl border border-nexus-border bg-nexus-elevated p-3">
          <li
            v-for="dep in deleteTargetRunningDeps"
            :key="dep.id"
            class="flex flex-wrap items-center justify-between gap-2 text-xs"
          >
            <span class="truncate font-mono font-medium text-nexus-text">{{ dep.model_name }}</span>
            <span class="shrink-0 text-nexus-muted">{{ runningNodeLabel(dep) }}</span>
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

<style scoped>
.recipe-catalog {
  display: grid;
  grid-template-columns: minmax(0, 1fr);
  gap: var(--nexus-section-gap);
}
.catalog-heading, .catalog-title {
  display: flex;
  align-items: center;
  gap: .75rem;
}
.catalog-heading { flex-wrap: wrap; justify-content: space-between; }
.catalog-emblem {
  display: grid;
  place-items: center;
  width: 2.75rem;
  height: 2.75rem;
  border-radius: .875rem;
  background: linear-gradient(140deg, var(--nexus-surface), var(--nexus-accent-soft));
  border: 1px solid color-mix(in srgb, var(--nexus-accent) 18%, transparent);
  color: var(--nexus-accent);
  box-shadow: var(--nexus-shadow-card);
}
.catalog-emblem svg { width: 1.4rem; height: 1.4rem; }
.catalog-title h2 { font-weight: 650; font-size: calc(1.125rem * var(--nexus-font-scale)); line-height: 1.4; }
.catalog-title p { color: var(--nexus-muted); font-size: calc(.75rem * var(--nexus-font-scale)); }
.catalog-title strong { color: var(--nexus-accent); font: 650 1.12em/1.4 var(--nexus-display); }
.online-total { display: inline-grid; place-items: center; min-width: 1.375rem; padding-inline: .25rem; font-weight: 650; }
.recipe-toolbar .nexus-btn-primary { box-shadow: var(--nexus-shadow-glow); }
.recipe-toolbar button svg { flex-shrink: 0; }
.catalog-empty { border: 1px dashed var(--nexus-border-strong); border-radius: 1rem; background: var(--nexus-surface); }
.recipe-grid {
  grid-template-columns: repeat(auto-fill, minmax(min(100%, calc(20.75rem * var(--nexus-font-scale))), 1fr));
}
.recipe-toolbar > button { overflow-wrap: anywhere; }
.reference-controls {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: .625rem;
  padding: .75rem var(--gutter);
  border-top: 1px solid var(--nexus-border);
  border-bottom-left-radius: inherit;
  border-bottom-right-radius: inherit;
  background: linear-gradient(105deg, var(--nexus-accent-soft), var(--nexus-bg));
}
.reference-label, .capacity-toggle {
  display: inline-flex;
  align-items: center;
  gap: .5rem;
  color: var(--nexus-secondary);
  font-weight: 600;
}
.reference-label svg { color: var(--nexus-accent); }
.capacity-toggle { min-height: 2.25rem; margin-left: auto; border-radius: .5rem; justify-content: center; }
.capacity-toggle span {
  width: 2.125rem;
  height: 1.25rem;
  padding: 3px;
  border-radius: 1rem;
  background: var(--nexus-muted);
}
.capacity-toggle span::before {
  content: "";
  display: block;
  width: .875rem;
  height: .875rem;
  border-radius: 50%;
  background: white;
  box-shadow: 0 1px 3px #06112b36;
}
.capacity-toggle[aria-pressed="true"] span { background: var(--nexus-primary); }
.capacity-toggle[aria-pressed="true"] span::before { transform: translateX(.875rem); }
.capacity-toggle:is(:hover, [aria-pressed="true"]) { color: var(--nexus-accent); }
@media (prefers-reduced-motion: no-preference) {
  .capacity-toggle span::before { transition: transform var(--nexus-speed) var(--nexus-ease); }
}
.reference-controls .reference-budget {
  max-width: 100%;
  white-space: normal;
  overflow-wrap: anywhere;
}
.reference-controls select { flex: 1 1 min(20rem, 100%); }
@container (max-width: 70rem) {
  .reference-controls select { max-width: none; flex-basis: 60%; }
  .reference-controls .reference-budget { margin-right: auto; }
}
@container (max-width: 33rem) {
  .reference-controls select { order: 1; flex-basis: 100%; }
  .reference-controls .reference-source { margin-left: auto; }
  .reference-controls .reference-budget { order: 2; }
  .reference-controls button { order: 3; flex: 1 1 auto; min-height: 2.75rem; }
}
@media (max-width: 639px) {
  .catalog-heading { gap: .625rem; }
  .catalog-title { gap: .625rem; }
  .catalog-title > div { display: flex; flex-wrap: wrap; align-items: baseline; gap: .25rem .5rem; }
  .catalog-emblem { width: 2.25rem; height: 2.25rem; border-radius: .75rem; }
  .recipe-toolbar > button { gap: .25rem; padding-inline: .25rem; }
  .recipe-toolbar > button:first-child svg, .recipe-toolbar > button:nth-child(2) svg { display: none; }
}
@media (max-width: 359px) {
  .recipe-toolbar { grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .recipe-toolbar button { white-space: normal; }
}
</style>
