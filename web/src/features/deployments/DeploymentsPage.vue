<script setup lang="ts">
import { deploymentListQuery } from "@/shared/api/deploymentList";
// 我的在线模型管理中心主页面（多模型态势条 + 3 指标卡 + 实时探活 + 自动保活切换 + 停服/清理与四模态调优挂载）
import { computed, defineAsyncComponent, onBeforeUnmount, onMounted, reactive, ref, watch } from "vue";
import { useRouter } from "vue-router";
import { useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import { Activity, ChevronLeft, ChevronRight, KeyRound, Link2, RefreshCw, Rocket, Search, Trash2, X } from "lucide-vue-next";
import { apiFetch, resolveApiUrl } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import { useUiStore } from "@/shared/stores/uiStore";
import { useDraftStore } from "@/shared/stores/draftStore";
import { deploymentAudioProtocol, playgroundModality, toCompatibleDraftModality } from "../playground/audioCapabilities";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import MetricCard from "@/shared/components/MetricCard.vue";
import CopyButton from "@/shared/components/CopyButton.vue";
import EmptyState from "@/shared/components/EmptyState.vue";
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
import ConfirmActionModal from "@/shared/components/ConfirmActionModal.vue";
import DeploymentCard from "./DeploymentCard.vue";
import OnlineNodesBanner, { type MergedNodeStatus } from "./OnlineNodesBanner.vue";
const DeployProgressPanel = defineAsyncComponent(() => import("../recipes/DeployProgressPanel.vue"));
const TuningReconfigureModal = defineAsyncComponent(() => import("./TuningReconfigureModal.vue"));
import { buildParamBadges, resolveCardTelemetry } from "./deploymentHelpers";
import { isSshNode } from "../recipes/nodeSource";
import { useAccountSummary, usePoolNodes } from "../accounts/poolQueries";
import { useNodeAccountPoints } from "../accounts/useNodeAccountPoints";

type RecipeDeploymentOut = components["schemas"]["RecipeDeploymentOut"];
type RecipeOut = components["schemas"]["RecipeOut"];
type PoolNodeOut = components["schemas"]["PoolNodeOut"];
type LiveStatus = components["schemas"]["DeploymentLiveStatusResponse"];

const PAGE_SIZE = 12;

const router = useRouter();
const ui = useUiStore();
const draftStore = useDraftStore();
const queryClient = useQueryClient();

const statusFilter = ref<"active" | "failed" | "ended" | "all">("active");
const searchQuery = ref("");
const debouncedSearch = ref("");
const searchInputRef = ref<HTMLInputElement | null>(null);
const currentPage = ref(1);
const pinnedNode = ref<Pick<PoolNodeOut, "id" | "mode"> | null>(null);

function toggleNodePin(node: PoolNodeOut): void {
  pinnedNode.value = pinnedNode.value?.id === node.id && pinnedNode.value.mode === node.mode
    ? null
    : { id: node.id, mode: node.mode };
}

function isPinnedDeployment(dep: RecipeDeploymentOut): boolean {
  const node = pinnedNode.value;
  return node !== null && dep.node_id === node.id && dep.mode === node.mode;
}

let searchTimer: number | null = null;
let isUnmounted = false;

watch(searchQuery, (val) => {
  if (searchTimer !== null) window.clearTimeout(searchTimer);
  if (!val.trim()) {
    debouncedSearch.value = "";
    currentPage.value = 1;
    return;
  }
  searchTimer = window.setTimeout(() => {
    debouncedSearch.value = val;
    currentPage.value = 1;
    searchTimer = null;
  }, 150);
});

watch([statusFilter, pinnedNode], () => {
  currentPage.value = 1;
});

const probingAll = ref(false);
// undefined 表示已被更新的部署状态取代，静默丢弃本次回执。
type ProbeResult = boolean | undefined;
const pendingProbes = reactive(new Map<string, { controller: AbortController; request: Promise<ProbeResult> }>());
const probeErrors = reactive<Record<string, string>>({});
const liveMap = reactive<Record<string, LiveStatus>>({});
// 仅保存在页面内存的重签一次性明文密钥（刷新即清）
const freshKeyMap = reactive<Record<string, string>>({});

const tuningTarget = ref<RecipeDeploymentOut | null>(null);
const tuningOpen = ref(false);
const rotateTarget = ref<RecipeDeploymentOut | null>(null);
const stopTarget = ref<RecipeDeploymentOut | null>(null);
const pruneOpen = ref(false);
const heartbeatingNodes = reactive(new Set<string>());
const updatingKeepAlive = reactive(new Set<string>());

const depsQuery = useQuery(deploymentListQuery({ limit: 100 }));
const accountsQuery = useAccountSummary(60_000);
const nodesQuery = usePoolNodes(60_000);
const recipesQuery = useQuery({
  queryKey: ["recipes-catalog"],
  queryFn: () => apiFetch<{ items: RecipeOut[] | null; total: number }>("/api/recipes")
});

const deployments = computed(() => depsQuery.data.value?.items || []);
const nodes = computed(() => nodesQuery.data.value?.items || []);
const recipes = computed(() => recipesQuery.data.value?.items || []);
const nodeById = computed(() => new Map(nodes.value.map((n) => [n.id, n])));
const recipeById = computed(() => new Map(recipes.value.map((r) => [r.id, r])));
const { nowMs, nodePoints } = useNodeAccountPoints(
  () => accountsQuery.data.value?.items ?? [],
  () => nodes.value,
  () => accountsQuery.data.value?.mode
);

function hostNodeFor(deployment: RecipeDeploymentOut) {
  const node = nodeById.value.get(deployment.node_id);
  return node?.mode === deployment.mode ? node : undefined;
}

function isActiveStatus(st: string): boolean {
  const s = (st || "").toLowerCase();
  return s !== "stopped" && s !== "failed";
}

// 只记录部署编号。列表刷新后继续看同一次部署，进度面板不接收网关凭据。
const progressId = ref("");
const progressTarget = computed(() => {
  const dep = deployments.value.find(d => d.id === progressId.value);
  if (!dep) return null;
  const { id, status, created_at, ready_at, elapsed_seconds, model_name, logs } = dep;
  return {
    deployment: { id, status, created_at, ready_at, elapsed_seconds, model_name, logs },
    host: hostNodeFor(dep),
    name: dep.recipe_name || model_name,
    nodeName: dep.node_name,
    protocol: deploymentAudioProtocol(dep.gateway_access?.protocol, dep.tuning_protocol || "openai-chat")
  };
});

function openProgress(id: string): void {
  progressId.value = id;
  // 复用列表的首次探活和 8 秒轮询，手动刷新也走同一请求去重。
  if (!liveMap[id] || probeErrors[id]) void probeOne(id);
}

const activeDeployments = computed(() => deployments.value.filter((d) => isActiveStatus(d.status)));
const failedDeployments = computed(() =>
  deployments.value.filter((d) => (d.status || "").toLowerCase() === "failed")
);
const endedDeployments = computed(() => deployments.value.filter((d) => !isActiveStatus(d.status)));
const onlineNodes = computed(() => nodes.value.filter((n) => n.status === "running" || n.status === "warm"));

// 优先消费后端全量统计字段，彻底避免历史超过 30 条时页签计数被截断失真
const totalAllCount = computed(() => Math.max(depsQuery.data.value?.total ?? 0, deployments.value.length));
const totalRunningCount = computed(() =>
  depsQuery.data.value?.running_count !== undefined ? depsQuery.data.value.running_count : activeDeployments.value.length
);
const totalFailedCount = computed(() =>
  depsQuery.data.value?.failed_count !== undefined ? depsQuery.data.value.failed_count : failedDeployments.value.length
);
const totalEndedCount = computed(() => {
  if (depsQuery.data.value?.stopped_count !== undefined && depsQuery.data.value?.failed_count !== undefined) {
    return depsQuery.data.value.stopped_count + depsQuery.data.value.failed_count;
  }
  return endedDeployments.value.length;
});

// 同一显卡节点可能混部多个模型，必须完整聚合所有运行中模型名与部署对象
const busyDepsByNode = computed(() => {
  const map = new Map<string, RecipeDeploymentOut[]>();
  for (const d of activeDeployments.value) {
    if (!hostNodeFor(d)) continue;
    const list = map.get(d.node_id) || [];
    list.push(d);
    map.set(d.node_id, list);
  }
  return map;
});

// 轮询会替换节点对象。只有确认节点离线、模式切换或最后一个模型离开时才撤销置顶。
watch([onlineNodes, busyDepsByNode], ([online, busy]) => {
  const node = pinnedNode.value;
  if (!node || !nodesQuery.data.value || !depsQuery.data.value) return;
  if (!busy.has(node.id) || !online.some(n => n.id === node.id && n.mode === node.mode)) {
    pinnedNode.value = null;
  }
});

const idleOnlineCount = computed(
  () => onlineNodes.value.filter((n) => !(busyDepsByNode.value.get(n.id)?.length)).length
);

const defaultGatewayBaseUrl = computed(() => {
  const sample = activeDeployments.value.find((d) => d.gateway_access?.base_url)?.gateway_access?.base_url;
  if (sample) return sample;
  if (typeof window !== "undefined") return new URL(resolveApiUrl("/v1"), window.location.href).toString();
  return "/v1";
});

const filteredDeployments = computed(() => {
  const base =
    statusFilter.value === "active"
      ? activeDeployments.value
      : statusFilter.value === "failed"
      ? failedDeployments.value
      : statusFilter.value === "ended"
      ? endedDeployments.value
      : deployments.value;
  const q = debouncedSearch.value.trim().toLowerCase();
  if (!q) return base;
  return base.filter((d) => `${d.model_name} ${d.recipe_name} ${d.node_name} ${d.id}`.toLowerCase().includes(q));
});

// 在筛选之后、分页之前稳定分组，不改查询缓存和探活顺序。
const orderedDeployments = computed(() => {
  const rows = filteredDeployments.value;
  if (!pinnedNode.value) return rows;
  const first: RecipeDeploymentOut[] = [];
  const rest: RecipeDeploymentOut[] = [];
  for (const dep of rows) {
    (isPinnedDeployment(dep) ? first : rest).push(dep);
  }
  return first.concat(rest);
});

const totalPages = computed(() => Math.max(1, Math.ceil(filteredDeployments.value.length / PAGE_SIZE)));
const safeCurrentPage = computed(() => Math.min(currentPage.value, totalPages.value));
const pagedDeployments = computed(() => {
  const start = (safeCurrentPage.value - 1) * PAGE_SIZE;
  return orderedDeployments.value.slice(start, start + PAGE_SIZE);
});

const mergedNodeItems = computed<MergedNodeStatus[]>(() =>
  onlineNodes.value.map((node) => {
    const depsOnNode = busyDepsByNode.value.get(node.id) || [];
    const live = depsOnNode.map((d) => liveMap[d.id]).find((item) => Boolean(item));
    // 严格跟随节点真实显存总量，杜绝演练态兜底把 24GB 刷成 96GB
    const totalGb =
      node.vram_total_gb > 0
        ? node.vram_total_gb
        : live?.vram_total_gb !== undefined && live.vram_total_gb !== null
        ? live.vram_total_gb
        : 0;
    const rawUsed =
      live?.vram_used_gb !== undefined && live.vram_used_gb !== null ? live.vram_used_gb : node.vram_used_gb;
    const usedGb = totalGb > 0 ? Math.min(rawUsed, totalGb) : rawUsed;
    return {
      node,
      usedGb,
      totalGb,
      tempC: live?.gpu_temperature_c ?? node.gpu_temperature_c ?? null,
      busyModels: depsOnNode.map((d) => d.model_name || d.recipe_name)
    };
  })
);

// 同一轮经常有多个部署同时就绪。首个状态变化启动短计时，慢探测不会推迟已有的刷新。
let listRefreshTimer: number | undefined;

function flushListRefresh() {
  if (listRefreshTimer === undefined) return;
  window.clearTimeout(listRefreshTimer);
  listRefreshTimer = undefined;
  void queryClient.invalidateQueries({ queryKey: ["recipe-deployments"] });
}

function discardProbe(id: string): void {
  pendingProbes.get(id)?.controller.abort();
  pendingProbes.delete(id);
  delete liveMap[id];
  delete probeErrors[id];
}

// 模型可以由另一页重建。旧探针返回时即使还是同一部署编号，也不能覆盖新进度。
watch(deployments, (current, previous) => {
  const states = new Map(current.map(d => [d.id, d.status]));
  if (progressId.value && !states.has(progressId.value)) progressId.value = "";
  for (const before of previous) {
    const status = states.get(before.id);
    if (!status || !isActiveStatus(status) ||
        (status !== before.status && status !== "running" && status !== "deployed")) {
      discardProbe(before.id);
    }
  }
});

async function refreshAfterTuningError(id: string): Promise<void> {
  discardProbe(id);
  await queryClient.invalidateQueries({ queryKey: ["recipe-deployments"] });
  if (!isUnmounted && activeDeployments.value.some(d => d.id === id)) void probeOne(id);
}

async function readProbe(depId: string, signal: AbortSignal): Promise<ProbeResult> {
  try {
    const res = await apiFetch<LiveStatus>(`/api/recipes/deployments/${encodeURIComponent(depId)}/live-status`, { signal });
    if (signal.aborted || isUnmounted) return;
    const prevStatus = deployments.value.find((d) => d.id === depId)?.status;
    liveMap[depId] = res;
    // 后端在探活时会推进部署状态（就绪/失败/掉回启动），状态跃迁后刷新列表，避免卡片计时器与 8 秒轮询停在旧状态。
    const nextStatus = res.stage === "failed" ? "failed" : res.ready ? "running" : null;
    const sameOnline = nextStatus === "running" && prevStatus === "deployed";
    if (nextStatus && prevStatus && prevStatus !== nextStatus && !sameOnline) {
      listRefreshTimer ??= window.setTimeout(flushListRefresh, 150);
    }
    if (res.stage === "unknown" || res.stage === "failed") {
      probeErrors[depId] = res.hint || res.stage_label;
      return false;
    }
    delete probeErrors[depId];
    return true;
  } catch (err) {
    if (signal.aborted || isUnmounted) return;
    delete liveMap[depId];
    probeErrors[depId] = err instanceof Error ? err.message : "暂时无法读取模型状态";
    return false;
  }
}

function probeOne(depId: string): Promise<ProbeResult> {
  const pending = pendingProbes.get(depId);
  if (pending) return pending.request;
  const controller = new AbortController();
  const request = readProbe(depId, controller.signal).finally(() => {
    if (pendingProbes.get(depId)?.controller === controller) pendingProbes.delete(depId);
  });
  pendingProbes.set(depId, { controller, request });
  return request;
}

async function refreshProbe(depId: string): Promise<void> {
  const success = await probeOne(depId);
  if (isUnmounted || success === undefined) return;
  const name = deployments.value.find(d => d.id === depId)?.model_name || depId;
  if (success) {
    void queryClient.invalidateQueries({ queryKey: ["pool-nodes"] });
    ui.notify("success", `「${name}」实时遥测已刷新`, liveMap[depId]?.stage_label);
  } else {
    ui.notify("error", `「${name}」探活失败`, probeErrors[depId]);
  }
}

async function probeAllActive(silent = false): Promise<void> {
  const targets = activeDeployments.value;
  if (targets.length === 0 || isUnmounted) return;
  probingAll.value = true;
  try {
    const results = await Promise.all(targets.map((d) => probeOne(d.id)));
    if (isUnmounted) return;
    const failed = targets.filter((_, index) => results[index] === false);
    const succeeded = results.filter(Boolean).length;
    if (!succeeded && !failed.length) return;
    if (succeeded > 0) {
      // 整批探活完毕仅统一失效 1 次节点缓存，彻底消除 N 连重复刷新风暴
      void queryClient.invalidateQueries({ queryKey: ["pool-nodes"] });
    }
    if (!silent) {
      if (failed.length) {
        ui.notify("error", `探活成功 ${succeeded} 个，失败 ${failed.length} 个`, failed.map(d => d.model_name).join("、"));
      } else {
        ui.notify("success", `${succeeded} 个模型探活成功`);
      }
    }
  } finally {
    probingAll.value = false;
  }
}

const autoProbedRef = ref(false);
let startingPollTimer: number | null = null;
let pageHidden = false;

const startingDeploymentIds = computed(() =>
  activeDeployments.value
    .filter((d) => !liveMap[d.id]?.ready)
    .map((d) => d.id)
);

function clearStartingPoll(): void {
  if (startingPollTimer !== null) {
    window.clearInterval(startingPollTimer);
    startingPollTimer = null;
  }
}

function syncStartingPoll(): void {
  clearStartingPoll();
  if (pageHidden || startingDeploymentIds.value.length === 0) return;
  startingPollTimer = window.setInterval(() => {
    if (isUnmounted || pageHidden || startingDeploymentIds.value.length === 0) {
      clearStartingPoll();
      return;
    }
    void Promise.all(startingDeploymentIds.value.map(probeOne)).then((res) => {
      if (!isUnmounted && res.some(Boolean)) {
        void queryClient.invalidateQueries({ queryKey: ["pool-nodes"] });
      }
    });
  }, 8000);
}

function handleVisibilityChange(): void {
  pageHidden = typeof document !== "undefined" && document.hidden;
  syncStartingPoll();
}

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
    currentPage.value = 1;
  }
  searchInputRef.value?.blur();
}

onMounted(() => {
  isUnmounted = false;
  pageHidden = typeof document !== "undefined" && document.hidden;
  document.addEventListener("visibilitychange", handleVisibilityChange);
  window.addEventListener("keydown", handlePageKeydown);
});

onBeforeUnmount(() => {
  isUnmounted = true;
  for (const id of pendingProbes.keys()) discardProbe(id);
  flushListRefresh();
  clearStartingPoll();
  if (searchTimer !== null) {
    window.clearTimeout(searchTimer);
    searchTimer = null;
  }
  document.removeEventListener("visibilitychange", handleVisibilityChange);
  window.removeEventListener("keydown", handlePageKeydown);
});

watch(
  activeDeployments,
  (list) => {
    if (list.length > 0 && !autoProbedRef.value) {
      autoProbedRef.value = true;
      void probeAllActive(true);
    }
  },
  { immediate: true }
);

watch(startingDeploymentIds, () => syncStartingPoll(), { immediate: true });

const rotateKeyMutation = useMutation({
  mutationFn: (depId: string) =>
    apiFetch<RecipeDeploymentOut>(`/api/recipes/deployments/${encodeURIComponent(depId)}/rotate-key`, {
      method: "POST",
      body: { revoke_previous: true }
    }),
  onSuccess: (updated) => {
    rotateTarget.value = null;
    if (updated.gateway_access?.api_key) freshKeyMap[updated.id] = updated.gateway_access.api_key;
    ui.notify("success", `模型「${updated.model_name}」专属密钥已重签`, "请立即复制保存新明文密钥");
    void queryClient.invalidateQueries({ queryKey: ["recipe-deployments"] });
  },
  onError: (err) => ui.notify("error", "重签密钥失败", err instanceof Error ? err.message : undefined)
});

const heartbeatMutation = useMutation({
  mutationFn: (nodeId: string) => {
    return apiFetch<components["schemas"]["HeartbeatResult"]>(
      `/api/pool/nodes/${encodeURIComponent(nodeId)}/heartbeat`,
      { method: "POST" }
    );
  },
  onSuccess: (res, nodeId) => {
    if (res.ok) {
      ui.notify("success", res.message || "心跳探测成功", res.token_refreshed ? "已刷新云端代理令牌" : undefined);
    } else {
      const title = isSshNode(nodeById.value.get(nodeId)) ? "自有主机连通自检失败" : "节点心跳探测失败";
      ui.notify("error", title, res.message || res.error_message);
    }
    void queryClient.invalidateQueries({ queryKey: ["pool-nodes"] });
  },
  onError: (err, nodeId) => {
    const targetNode = nodeById.value.get(nodeId);
    ui.notify(
      "error",
      isSshNode(targetNode) ? "自有主机连通自检失败" : "发送立即心跳失败",
      err instanceof Error ? err.message : undefined
    );
  },
  onSettled: (_result, _error, nodeId) => {
    heartbeatingNodes.delete(nodeId);
  }
});

function sendHeartbeat(nodeId: string): void {
  if (heartbeatingNodes.has(nodeId)) return;
  heartbeatingNodes.add(nodeId);
  heartbeatMutation.mutate(nodeId);
}

const keepAliveMutation = useMutation({
  mutationFn: (payload: { node: PoolNodeOut; enabled: boolean; intervalSeconds: number }) => {
    return apiFetch<{ message?: string }>(`/api/pool/nodes/${encodeURIComponent(payload.node.id)}/keep-alive`, {
      method: "POST",
      body: {
        enabled: payload.enabled,
        interval_seconds: Math.max(60, Math.min(1800, Math.round(payload.intervalSeconds) || 300))
      }
    });
  },
  onSuccess: (res, payload) => {
    ui.notify(
      "success",
      res?.message ||
        (payload.enabled
          ? `已更新「${payload.node.name}」自动保活（每 ${Math.round(payload.intervalSeconds / 60)} 分钟）`
          : `已关闭「${payload.node.name}」自动保活`)
    );
    void queryClient.invalidateQueries({ queryKey: ["pool-nodes"] });
  },
  onError: (err) => ui.notify("error", "更新自动保活设置失败", err instanceof Error ? err.message : undefined),
  onSettled: (_result, _error, { node }) => {
    updatingKeepAlive.delete(node.id);
  }
});

// 开关和间隔共用同一写接口。同一节点的所有模型卡共用状态，其他节点仍可操作。
function updateKeepAlive(node: PoolNodeOut, enabled: boolean, intervalSeconds: number): void {
  if (updatingKeepAlive.has(node.id)) return;
  updatingKeepAlive.add(node.id);
  keepAliveMutation.mutate({ node, enabled, intervalSeconds });
}

const stopMutation = useMutation({
  mutationFn: (depId: string) =>
    apiFetch<{ message: string }>(`/api/recipes/deployments/${encodeURIComponent(depId)}/stop`, { method: "POST" }),
  onSuccess: (res, depId) => {
    delete freshKeyMap[depId];
    stopTarget.value = null;
    ui.notify("success", res.message || "模型已安全下线停服");
    void Promise.all([
      queryClient.invalidateQueries({ queryKey: ["recipe-deployments"] }),
      queryClient.invalidateQueries({ queryKey: ["pool-nodes"] })
    ]);
  },
  onError: (err) => ui.notify("error", "下线模型失败", err instanceof Error ? err.message : undefined)
});

const pruneMutation = useMutation({
  mutationFn: () =>
    apiFetch<{ message: string; deleted_count: number }>("/api/recipes/deployments/prune?older_than_days=30", {
      method: "DELETE"
    }),
  onSuccess: (res) => {
    pruneOpen.value = false;
    ui.notify("success", res.message || `已清理 ${res.deleted_count} 条历史停服记录`);
    void queryClient.invalidateQueries({ queryKey: ["recipe-deployments"] });
  },
  onError: (err) => ui.notify("error", "清理历史记录失败", err instanceof Error ? err.message : undefined)
});

function getTelemetry(dep: RecipeDeploymentOut) {
  return resolveCardTelemetry(liveMap[dep.id], nodeById.value.get(dep.node_id));
}

function goPlayground(dep: RecipeDeploymentOut): void {
  const tab = playgroundModality(dep.gateway_access?.protocol, dep.tuning_protocol, dep.model_name);
  draftStore.setPlaygroundDraft({
    model: dep.model_name,
    modality: toCompatibleDraftModality(tab),
    deploymentId: dep.id,
    nodeId: dep.node_id,
    apiKey: freshKeyMap[dep.id] || undefined,
    sourceLabel: "我的在线模型直达"
  });
  void router.push({ path: "/playground", query: { tab, model: dep.model_name } });
}

function handleNavigateFix(routePath: "/workbench" | "/settings", dep: RecipeDeploymentOut): void {
  if (routePath === "/workbench" && dep.node_id) {
    void router.push({ path: "/workbench", query: { nodeId: dep.node_id } });
    return;
  }
  void router.push(routePath);
}

function pickModelForIdleNode(node: PoolNodeOut): void {
  draftStore.setDeployNodeDraft({
    nodeId: node.id,
    nodeName: node.name,
    gpuType: node.gpu_type,
    vramTotalGb: node.vram_total_gb,
    sourceLabel: "空闲显卡直达"
  });
  void router.push("/recipes");
}

function handleRedeploy(dep: RecipeDeploymentOut): void {
  const query: Record<string, string> = {};
  if (dep.recipe_id) query.deployRecipe = dep.recipe_id;
  else if (dep.model_name) query.search = dep.model_name;
  void router.push({ path: "/recipes", query });
}

function refreshAll(): void {
  void Promise.all([depsQuery.refetch(), nodesQuery.refetch(), accountsQuery.refetch()]);
}
</script>

<template>
  <QueryErrorBanner
    v-if="depsQuery.isError.value"
    class="mb-4"
    title="在线模型列表加载失败"
    :message="depsQuery.error.value?.message"
    :retrying="depsQuery.isFetching.value"
    @retry="depsQuery.refetch()"
  />
  <div v-if="depsQuery.data.value || !depsQuery.isError.value" class="space-y-4">
    <QueryErrorBanner
      v-if="nodesQuery.isError.value"
      title="承载显卡信息加载失败"
      :message="nodesQuery.error.value?.message"
      :retrying="nodesQuery.isFetching.value"
      @retry="nodesQuery.refetch()"
    />
    <QueryErrorBanner
      v-if="accountsQuery.isError.value"
      title="显卡所属账号和余额加载失败"
      :message="accountsQuery.error.value?.message"
      :retrying="accountsQuery.isFetching.value"
      @retry="accountsQuery.refetch()"
    />
    <div class="flex flex-wrap items-center justify-between gap-2 text-xs">
      <div class="relative min-w-0 w-full sm:max-w-md sm:flex-1">
        <Search class="pointer-events-none absolute left-3 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-nexus-muted" />
        <input
          ref="searchInputRef"
          v-model="searchQuery"
          type="text"
          placeholder="搜索模型名或承载显卡（按 / 聚焦）..."
          aria-label="搜索模型名或承载显卡"
          class="nexus-input min-h-11 pl-9 pr-9 sm:min-h-9"
          @keydown.escape="handleSearchEscape"
        />
        <button
          v-if="searchQuery"
          type="button"
          aria-label="清空搜索"
          class="absolute right-0 top-1/2 flex h-11 w-11 -translate-y-1/2 items-center justify-center sm:h-8 sm:w-8 text-nexus-muted hover:text-nexus-text"
          @click="searchQuery = ''"
        >
          <X class="h-3.5 w-3.5" />
        </button>
      </div>
      <div class="deployment-tools flex w-full flex-wrap items-center justify-between gap-1.5 sm:w-auto sm:justify-end sm:gap-2">
        <div class="flex items-center gap-1.5">
          <button type="button" class="nexus-btn-secondary min-h-11 sm:min-h-9" @click="refreshAll">
            <RefreshCw class="h-3.5 w-3.5" :class="depsQuery.isFetching.value ? 'animate-spin' : ''" />
            刷新
          </button>
          <button
            type="button"
            :disabled="probingAll || activeDeployments.length === 0"
            class="nexus-btn-secondary min-h-11 sm:min-h-9"
            @click="void probeAllActive(false)"
          >
            <Activity class="h-3.5 w-3.5 text-emerald-500" />
            {{ probingAll ? "探活中..." : "全量探活" }}
          </button>
        </div>
        <button type="button" class="nexus-btn-primary min-h-11 sm:min-h-9" @click="void router.push('/recipes')">
          <Rocket class="h-3.5 w-3.5" />
          部署新模型
        </button>
      </div>
    </div>

    <!-- 移动端紧凑汇总条（大幅释放首屏空间，让首张运行中模型卡直接入屏） -->
    <div class="mobile-deployment-stats nexus-card space-y-2 rounded-2xl p-3 text-xs md:hidden">
      <div class="grid grid-cols-3 divide-x divide-nexus-border text-center">
        <div class="px-1 py-1">
          <div class="text-xs text-nexus-muted">在线模型</div>
          <div class="num-tabular mt-1 text-lg font-semibold text-nexus-text">{{ activeDeployments.length }}</div>
        </div>
        <div class="px-1 py-1">
          <div class="text-xs text-nexus-muted">在线 / 空闲</div>
          <div class="num-tabular mt-1 text-lg font-semibold text-nexus-text tabular-nums">{{ onlineNodes.length }}/{{ idleOnlineCount }}</div>
        </div>
        <div class="px-1 py-1">
          <div class="text-xs text-nexus-muted">专属密钥</div>
          <div class="num-tabular mt-1 text-lg font-semibold text-nexus-text">
            {{ activeDeployments.filter((d) => Boolean(d.gateway_access?.api_key_prefix)).length }}/{{ activeDeployments.length }}
          </div>
        </div>
      </div>
      <div class="flex items-center justify-between gap-2 border-t border-nexus-border px-2 pt-2">
        <div class="flex min-w-0 items-center gap-1.5">
          <Link2 class="h-3.5 w-3.5 shrink-0 text-sky-500" />
          <span class="truncate font-mono text-[11px] font-medium text-nexus-text">{{ defaultGatewayBaseUrl }}</span>
        </div>
        <CopyButton :text="defaultGatewayBaseUrl" toast-target="统一网关基址" size="xs" />
      </div>
    </div>

    <!-- 平板与桌面三联指标卡 -->
    <div class="hidden gap-4 md:grid md:grid-cols-[1fr_1fr_1.4fr]">
      <MetricCard
        label="在线模型服务"
        :value="activeDeployments.length"
        :subtitle="`当前在线显卡 ${onlineNodes.length} 张 · 空闲 ${idleOnlineCount} 张`"
        tone="emerald"
      >
        <template #icon><Activity class="h-4 w-4" /></template>
      </MetricCard>

      <div class="nexus-card flex min-w-0 flex-col justify-between p-5 md:order-last">
        <div class="flex items-center justify-between text-xs text-nexus-muted">
          <span class="inline-flex items-center gap-1.5"><Link2 class="h-3.5 w-3.5 text-nexus-accent" />统一网关基址</span>
          <CopyButton :text="defaultGatewayBaseUrl" toast-target="统一网关基址" size="xs" />
        </div>
        <div class="mt-2 break-all rounded-lg border border-nexus-border bg-nexus-bg px-2.5 py-2 font-mono text-xs font-medium text-nexus-text" :title="defaultGatewayBaseUrl">
          {{ defaultGatewayBaseUrl }}
        </div>
        <div class="mt-1.5 text-xs text-nexus-muted">兼容 OpenAI、Cherry Studio、ChatBox 和 Cursor</div>
      </div>

      <MetricCard
        label="专属密钥覆盖"
        :value="`${activeDeployments.filter((d) => Boolean(d.gateway_access?.api_key_prefix)).length} / ${activeDeployments.length}`"
        subtitle="下线停服后自动吊销专属密钥"
        tone="amber"
      >
        <template #icon><KeyRound class="h-4 w-4" /></template>
      </MetricCard>
    </div>

    <OnlineNodesBanner
      :items="mergedNodeItems"
      :idle-count="idleOnlineCount"
      :pinned-id="pinnedNode?.id"
      :has-pinned-results="Boolean(pinnedNode && filteredDeployments.some(isPinnedDeployment))"
      @toggle-pin="toggleNodePin"
      @pick-model="pickModelForIdleNode"
      @open-workbench="(n) => void router.push({ path: '/workbench', query: { nodeId: n.id } })"
    />

    <div class="flex flex-wrap items-center justify-between gap-2 border-b border-nexus-border text-xs">
      <div role="group" aria-label="部署状态" class="inline-flex w-full max-w-full items-center justify-between gap-2 overflow-x-auto sm:w-auto sm:flex-wrap sm:gap-6">
        <button
          v-for="tab in [
            { k: 'active', l: '运行中', c: totalRunningCount, danger: false },
            { k: 'failed', l: '失败', c: totalFailedCount, danger: totalFailedCount > 0 },
            { k: 'ended', l: '已结束', c: totalEndedCount, danger: false },
            { k: 'all', l: '全部', c: totalAllCount, danger: false }
          ]"
          :key="tab.k"
          type="button"
          :aria-pressed="statusFilter === tab.k"
          class="min-h-11 shrink-0 whitespace-nowrap border-b-2 px-1 font-medium focus-visible:-outline-offset-2 sm:text-sm"
          :class="[
            statusFilter === tab.k ? 'border-nexus-accent text-nexus-accent' : 'border-transparent text-nexus-muted hover:text-nexus-text',
            { 'text-rose-700 dark:text-rose-300': tab.danger }
          ]"
          @click="statusFilter = tab.k as 'active' | 'failed' | 'ended' | 'all'"
        >
          {{ tab.l }} <span class="nexus-display ml-1 inline-block min-w-5 rounded-md bg-nexus-elevated px-1 text-xs">{{ tab.c }}</span>
        </button>
      </div>

      <button
        v-if="endedDeployments.length > 0"
        type="button" class="nexus-btn-secondary text-nexus-muted hover:text-amber-700 dark:hover:text-amber-300"
        @click="pruneOpen = true"
      >
        <Trash2 class="h-3.5 w-3.5" />清理历史
      </button>
    </div>

    <!-- 首屏 1:1 等高加载骨架屏（对齐真实部署卡高度与底部操作栏，消灭冷启 CLS 跳动） -->
    <div v-if="depsQuery.isLoading.value && deployments.length === 0" class="space-y-4">
      <div v-for="i in 2" :key="i" class="nexus-card flex min-h-[280px] flex-col justify-between space-y-3.5 rounded-2xl p-5">
        <div class="space-y-3">
          <div class="flex items-center justify-between gap-3">
            <div class="space-y-2">
              <div class="nexus-skeleton h-5 w-64 rounded-lg" />
              <div class="nexus-skeleton h-3.5 w-48 rounded-md" />
            </div>
            <div class="nexus-skeleton h-8 w-28 rounded-xl" />
          </div>
          <div class="nexus-skeleton h-10 w-full rounded-xl" />
          <div class="grid grid-cols-1 gap-2.5 lg:grid-cols-3">
            <div class="nexus-skeleton h-14 rounded-lg" />
            <div class="nexus-skeleton h-14 rounded-lg" />
            <div class="nexus-skeleton h-14 rounded-lg" />
          </div>
        </div>
        <div class="flex flex-wrap items-center justify-between gap-2 border-t border-nexus-border pt-3">
          <div class="flex items-center gap-2">
            <div class="nexus-skeleton h-8 w-24 rounded-xl" />
            <div class="nexus-skeleton h-8 w-24 rounded-xl" />
            <div class="nexus-skeleton h-8 w-20 rounded-xl" />
          </div>
          <div class="flex items-center gap-2">
            <div class="nexus-skeleton h-8 w-20 rounded-xl" />
            <div class="nexus-skeleton h-8 w-20 rounded-xl" />
          </div>
        </div>
      </div>
    </div>

    <EmptyState
      v-else-if="filteredDeployments.length === 0"
      illustration="models"
      :title="statusFilter === 'active' ? '当前没有运行中的在线模型' : '暂无匹配的模型部署记录'"
      description="从配方广场部署模型后，可在这里查看显卡负载、调整推理参数和复制接入信息。"
      primary-label="前往模型配方广场"
      @primary="void router.push('/recipes')"
    />

    <div v-else class="space-y-4">
      <DeploymentCard
        v-for="dep in pagedDeployments"
        :key="dep.id"
        :deployment="dep"
        :pinned="isPinnedDeployment(dep)"
        :active="isActiveStatus(dep.status)"
        :host-node="hostNodeFor(dep)"
        :account-points="nodePoints(hostNodeFor(dep))"
        :account-now-ms="nowMs"
        :live-status="liveMap[dep.id]"
        :telemetry="getTelemetry(dep)"
        :param-badges="buildParamBadges(dep)"
        :default-base-url="defaultGatewayBaseUrl"
        :fresh-key="freshKeyMap[dep.id]"
        :probing="pendingProbes.has(dep.id)"
        :probe-error="probeErrors[dep.id]"
        :rotating="rotateKeyMutation.isPending.value"
        :heartbeating="heartbeatingNodes.has(dep.node_id)"
        :toggling-keep-alive="updatingKeepAlive.has(dep.node_id)"
        @refresh-telemetry="refreshProbe"
        @open-progress="openProgress"
        @open-playground="goPlayground"
        @open-tuning="(d) => { tuningTarget = d; tuningOpen = true; }"
        @request-rotate-key="(d) => { rotateTarget = d; }"
        @heartbeat="sendHeartbeat"
        @toggle-keep-alive="(node) => updateKeepAlive(node, !node.keep_alive_enabled, Number(node.keep_alive_interval_seconds) || 300)"
        @change-keep-alive-interval="({ node, intervalSeconds }) => updateKeepAlive(node, true, intervalSeconds)"
        @request-stop="(d) => { stopTarget = d; }"
        @redeploy="handleRedeploy"
        @navigate-fix="(p) => handleNavigateFix(p, dep)"
      />

      <!-- 超过 12 条部署记录时启用分页条，防百条历史部署拖爆 DOM 节点与首开掉帧 -->
      <div
        v-if="totalPages > 1"
        class="nexus-card flex flex-wrap items-center justify-between gap-2 rounded-xl px-4 py-2.5 text-xs"
      >
        <span class="font-mono text-nexus-muted tabular-nums">
          第 {{ safeCurrentPage }} / {{ totalPages }} 页 · 共 {{ filteredDeployments.length }} 条匹配记录
        </span>
        <div class="flex items-center gap-1.5">
          <button
            type="button"
            :disabled="safeCurrentPage <= 1"
            class="nexus-btn-secondary px-2.5 py-1 text-[11px] disabled:opacity-45"
            @click="currentPage = Math.max(1, safeCurrentPage - 1)"
          >
            <ChevronLeft class="h-3.5 w-3.5" />
            上一页
          </button>
          <button
            type="button"
            :disabled="safeCurrentPage >= totalPages"
            class="nexus-btn-secondary px-2.5 py-1 text-[11px] disabled:opacity-45"
            @click="currentPage = Math.min(totalPages, safeCurrentPage + 1)"
          >
            下一页
            <ChevronRight class="h-3.5 w-3.5" />
          </button>
        </div>
      </div>
    </div>

    <ModalDialog
      v-if="progressTarget"
      open
      :title="`部署进度 · ${progressTarget.name}`"
      :subtitle="`承载节点 ${progressTarget.nodeName} · 关闭窗口不会中断部署`"
      size="lg"
      @close="progressId = ''"
    >
      <template #icon><Activity class="h-4 w-4 text-nexus-accent" /></template>
      <DeployProgressPanel
        :key="progressId"
        :deployment="progressTarget.deployment"
        :host-node="progressTarget.host"
        :protocol="progressTarget.protocol"
        :live-status="liveMap[progressId]"
        :polling="pendingProbes.has(progressId)"
        :poll-error="probeErrors[progressId]"
        @refresh="probeOne(progressId)"
      />
    </ModalDialog>

    <!-- 严格 v-if 门控按需挂载调优重配弹窗，首屏直省 30 kB 异步分包加载 -->
    <TuningReconfigureModal
      v-if="tuningOpen && tuningTarget"
      v-model:open="tuningOpen"
      :deployment="tuningTarget"
      :host-node="tuningTarget ? nodeById.get(tuningTarget.node_id) ?? null : null"
      :recipe="tuningTarget ? recipeById.get(tuningTarget.recipe_id) ?? null : null"
      @updated="() => void queryClient.invalidateQueries({ queryKey: ['recipe-deployments'] })"
      @submission-failed="refreshAfterTuningError"
    />
    <ConfirmActionModal
      :open="Boolean(rotateTarget)"
      title="确认重签模型专属密钥"
      :description="`即将为在线模型「${rotateTarget?.model_name || ''}」生成全新的专属接口密钥。`"
      :bullets="['旧专属密钥将立即吊销失效，已配置的外部客户端需更新为新密钥', '模型推理进程零中断，新明文仅展示一次请及时保存']"
      tone="warning"
      confirm-label="确认重签新密钥"
      :loading="rotateKeyMutation.isPending.value"
      @update:open="(v) => { if (!v) rotateTarget = null; }"
      @confirm="() => { if (rotateTarget) rotateKeyMutation.mutate(rotateTarget.id); }"
    />
    <ConfirmActionModal
      :open="Boolean(stopTarget)"
      title="确认下线停服在线模型"
      :description="`即将停止运行在「${stopTarget?.node_name || ''}」上的模型「${stopTarget?.model_name || ''}」，释放显存并关闭对应推理路由。`"
      :bullets="['远端推理进程与端口将被安全清理，绑定专属密钥同步停用', '显卡节点本身保持在线不被释放，可随时部署新模型']"
      tone="danger"
      confirm-label="确认下线停服"
      :loading="stopMutation.isPending.value"
      @update:open="(v) => { if (!v) stopTarget = null; }"
      @confirm="() => { if (stopTarget) stopMutation.mutate(stopTarget.id); }"
    />
    <ConfirmActionModal
      :open="pruneOpen"
      title="清理 30 天前已停服历史记录"
      description="仅清理超过 30 天的已停服或失败部署记录，不影响运行中的在线模型与算力账本。"
      tone="warning"
      confirm-label="确认清理"
      :loading="pruneMutation.isPending.value"
      @update:open="(v) => { pruneOpen = v; }"
      @confirm="() => pruneMutation.mutate()"
    />
  </div>
</template>

<style scoped>
[aria-label="部署状态"] button[aria-pressed="true"] { font-weight: 650; }
[aria-label="部署状态"] button[aria-pressed="true"] span { background: var(--nexus-accent-soft); }
.mobile-deployment-stats .num-tabular { font-family: var(--nexus-display); }
@media (max-width: 639px) {
  .deployment-tools > div { display: contents; }
  .deployment-tools button { flex: 1 1 auto; padding-inline: .4rem; }
}
</style>
