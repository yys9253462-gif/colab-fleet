<script setup lang="ts">
import { lazyModule } from "@/shared/lazyModule";
import { deploymentListQuery } from "@/shared/api/deploymentList";
import { isDiscoveredCloud, remoteNodeSummary } from "@/features/accounts/remoteNode";
// 我的在线模型管理中心主页面（多模型态势条 + 3 指标卡 + 实时探活 + 自动保活切换 + 停服/清理与四模态调优挂载）
import { computed, defineAsyncComponent, onBeforeUnmount, onMounted, reactive, ref, watch } from "vue";
import { useRouter } from "vue-router";
import { useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import { Activity, ChevronLeft, ChevronRight, Layers, RefreshCw, Rocket, Search, Trash2, X } from "lucide-vue-next";
import { ApiError, apiFetch, resolveApiUrl } from "@/shared/api/client";
import { stopAndVerifyDeployment, UnconfirmedStopError } from "@/shared/api/stopReceipts";
import type { components } from "@/shared/api/schema.generated";
import { useUiStore } from "@/shared/stores/uiStore";
import { useDraftStore } from "@/shared/stores/draftStore";
import { formatDeploymentNode, formatNodeLabel, maskDeploymentText } from "@/shared/utils/format";
import { deploymentAudioProtocol, playgroundModality, toCompatibleDraftModality } from "../playground/audioCapabilities";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import DeploymentOverview from "./DeploymentOverview.vue";
import EmptyState from "@/shared/components/EmptyState.vue";
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
import ConfirmActionModal from "@/shared/components/ConfirmActionModal.vue";
import DeploymentCard from "./DeploymentCard.vue";
import OnlineNodesBanner, { type MergedNodeStatus } from "./OnlineNodesBanner.vue";
const DeployProgressPanel = defineAsyncComponent(lazyModule("DeployProgressPanel", () => import("../recipes/DeployProgressPanel.vue")));
const TuningReconfigureModal = defineAsyncComponent(lazyModule("TuningReconfigureModal", () => import("./TuningReconfigureModal.vue")));
import { buildParamBadges, resolveCardTelemetry, resolveDeploymentsEmptyState } from "./deploymentHelpers";
import { isDeploymentKeyPending, sameModel, syncDeploymentKeys } from "./deploymentKeySync";
import { isExclusivelyLocked, isSshNode } from "../recipes/nodeSource";
import { useAccountSummary, usePoolNodes } from "../accounts/poolQueries";
import { useNodeAccountPoints } from "../accounts/useNodeAccountPoints";

type RecipeDeploymentOut = components["schemas"]["RecipeDeploymentOut"];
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
// 仅保存在页面内存的重签一次性明文密钥（刷新即清），附带版本与时间戳元数据防止覆盖服务端新重签密钥
interface FreshKeyEntry {
  key: string;
  keyId: string;
  prefix: string;
  rotatedAt: number;
  prevKey: string;
  prevKeyId: string;
  prevPrefix: string;
  observedFromServer: boolean;
}
const freshKeyMap = reactive<Record<string, string>>({});
const freshKeyMeta = new Map<string, FreshKeyEntry>();

function clearFreshKey(depId: string): void {
  delete freshKeyMap[depId];
  freshKeyMeta.delete(depId);
}

function recordFreshKey(
  updated: RecipeDeploymentOut,
  previousAccess?: RecipeDeploymentOut["gateway_access"]
): void {
  const key = updated.gateway_access?.api_key;
  if (!key) return;
  freshKeyMap[updated.id] = key;
  freshKeyMeta.set(updated.id, {
    key,
    keyId: updated.gateway_access?.api_key_id || "",
    prefix: updated.gateway_access?.api_key_prefix || "",
    rotatedAt: Date.now(),
    prevKey: previousAccess?.api_key || "",
    prevKeyId: previousAccess?.api_key_id || "",
    prevPrefix: previousAccess?.api_key_prefix || "",
    observedFromServer: false
  });
}

function reconcileFreshKeyMap(list: RecipeDeploymentOut[], listFetchedAt: number): void {
  if (freshKeyMeta.size === 0) return;
  const byId = new Map(list.map((d) => [d.id, d]));
  for (const [depId, meta] of Array.from(freshKeyMeta.entries())) {
    const dep = byId.get(depId);
    if (!dep || !isActiveStatus(dep.status) || dep.gateway_access?.key_unavailable_reason) {
      clearFreshKey(depId);
      continue;
    }
    const ga = dep.gateway_access;
    const serverKey = ga?.api_key || "";
    const serverKeyId = ga?.api_key_id || "";
    const serverPrefix = ga?.api_key_prefix || "";

    // 服务端列表已带回与本次重签一致的新明文时立即清理本地易失缓存，后续跨端轮换可直接透传最新密钥。
    if (serverKey && serverKey === meta.key) {
      clearFreshKey(depId);
      continue;
    }
    const matchesRotatedMeta = Boolean(
      (meta.keyId && serverKeyId === meta.keyId && (!meta.prefix || !serverPrefix || serverPrefix === meta.prefix)) ||
      (!meta.keyId && meta.prefix && serverPrefix === meta.prefix)
    );
    if (matchesRotatedMeta && !serverKey) {
      meta.observedFromServer = true;
      continue;
    }
    // 服务端返回了既不同于本次重签也不同于重签前旧版本的新密钥/前缀/编号，说明已发生跨端重签。
    const differsFromBoth = Boolean(
      (serverKey && serverKey !== meta.key && serverKey !== meta.prevKey) ||
      (serverKeyId && serverKeyId !== meta.keyId && serverKeyId !== meta.prevKeyId) ||
      (serverPrefix && serverPrefix !== meta.prefix && serverPrefix !== meta.prevPrefix)
    );
    const fetchedAfterRotate = listFetchedAt > meta.rotatedAt;
    const differsFromRotated = Boolean(
      (serverKey && serverKey !== meta.key) ||
      (meta.keyId && serverKeyId && serverKeyId !== meta.keyId) ||
      (meta.prefix && serverPrefix && serverPrefix !== meta.prefix)
    );
    if (differsFromBoth || ((meta.observedFromServer || fetchedAfterRotate) && differsFromRotated)) {
      clearFreshKey(depId);
    }
  }
}

const tuningTarget = ref<RecipeDeploymentOut | null>(null);
const tuningOpen = ref(false);
// 确认范围按打开弹窗时的状态锁定，不随后台列表刷新改变，也不复制明文密钥。
function keyTarget(dep: RecipeDeploymentOut) {
  const { id, mode, model_name, fixed_model_key, gateway_access } = dep;
  return {
    id,
    mode,
    model_name,
    fixed_model_key,
    key_version: gateway_access?.key_version,
    key_sync_pending: isDeploymentKeyPending(dep)
  };
}
type KeyTarget = ReturnType<typeof keyTarget>;
const rotateTarget = ref<KeyTarget | null>(null);
const fixedTarget = ref<KeyTarget | null>(null);
function requestRotateKey(dep: RecipeDeploymentOut): void {
  if (isDeploymentKeyPending(dep)) {
    ui.notify("info", "正在同步最新密钥版本", "请等待列表刷新完成后再执行重签。");
    void queryClient.invalidateQueries({ queryKey: ["recipe-deployments"] });
    return;
  }
  rotateTarget.value = keyTarget(dep);
}
function requestFixedKey(dep: RecipeDeploymentOut): void {
  if (isDeploymentKeyPending(dep)) {
    ui.notify("info", "正在同步最新密钥版本", "请等待列表刷新完成后再更改固定密钥设置。");
    void queryClient.invalidateQueries({ queryKey: ["recipe-deployments"] });
    return;
  }
  fixedTarget.value = keyTarget(dep);
}
const stopTarget = ref<RecipeDeploymentOut | null>(null);
const pruneOpen = ref(false);
const heartbeatingNodes = reactive(new Set<string>());
const updatingKeepAlive = reactive(new Set<string>());

const depsQuery = useQuery({ ...deploymentListQuery({ limit: 100 }), staleTime: 0 });
const needsActiveSupplement = computed(() => {
  const data = depsQuery.data.value;
  if (!data) return false;
  const recentItems = data.items || [];
  const recentActiveCount = recentItems.filter((d) => isActiveStatus(d.status)).length;
  const reportedRunning = data.running_count ?? 0;
  const reportedTotal = data.total ?? recentItems.length;
  return reportedRunning > recentActiveCount || reportedTotal > recentItems.length || recentItems.length >= 100;
});
const activeDepsQuery = useQuery({
  ...deploymentListQuery({ status: "active", limit: 200 }),
  staleTime: 0,
  enabled: needsActiveSupplement
});
const needsFailedSupplement = computed(() => {
  if (statusFilter.value !== "failed") return false;
  const data = depsQuery.data.value;
  if (!data) return false;
  const recentItems = data.items || [];
  const localFailed = recentItems.filter((d) => (d.status || "").toLowerCase() === "failed").length;
  const reportedFailed = data.failed_count ?? localFailed;
  return reportedFailed > localFailed || (data.total ?? recentItems.length) > recentItems.length;
});
const failedDepsQuery = useQuery({
  ...deploymentListQuery({ status: "failed", limit: 200 }),
  staleTime: 0,
  enabled: needsFailedSupplement
});
const needsEndedSupplement = computed(() => {
  if (statusFilter.value !== "ended") return false;
  const data = depsQuery.data.value;
  if (!data) return false;
  const recentItems = data.items || [];
  const localEnded = recentItems.filter((d) => !isActiveStatus(d.status)).length;
  const reportedEnded =
    data.stopped_count !== undefined && data.failed_count !== undefined
      ? data.stopped_count + data.failed_count
      : localEnded;
  return reportedEnded > localEnded || (data.total ?? recentItems.length) > recentItems.length;
});
const endedDepsQuery = useQuery({
  ...deploymentListQuery({ status: "ended", limit: 200 }),
  staleTime: 0,
  enabled: needsEndedSupplement
});
const needsAllSupplement = computed(() => {
  if (statusFilter.value !== "all") return false;
  const data = depsQuery.data.value;
  if (!data) return false;
  const recentItems = data.items || [];
  return (data.total ?? recentItems.length) > recentItems.length;
});
const allExtraDepsQuery = useQuery({
  ...deploymentListQuery({ limit: 200, offset: 100 }),
  staleTime: 0,
  enabled: needsAllSupplement
});
const accountsQuery = useAccountSummary(60_000);
const nodesQuery = usePoolNodes(60_000, true);
type DeploymentWithOptionalUpdated = RecipeDeploymentOut & { updated_at?: string | null };

function serverRevisionMs(dep: DeploymentWithOptionalUpdated): number | null {
  const raw = dep.updated_at?.trim();
  if (!raw) return null;
  const ms = Date.parse(raw);
  return Number.isFinite(ms) ? ms : null;
}

function pickNewerDeployment(
  recentItem: RecipeDeploymentOut,
  activeItem: RecipeDeploymentOut,
  activeQueryNewer: boolean
): RecipeDeploymentOut {
  const recentRev = serverRevisionMs(recentItem as DeploymentWithOptionalUpdated);
  const activeRev = serverRevisionMs(activeItem as DeploymentWithOptionalUpdated);
  if (recentRev !== null && activeRev !== null && recentRev !== activeRev) {
    return activeRev > recentRev ? activeItem : recentItem;
  }
  // 部署状态单向走向终态：近期快照已停服/失败时，绝不被迟到的旧活跃查询覆写复活。
  if (!isActiveStatus(recentItem.status) && isActiveStatus(activeItem.status)) {
    return recentItem;
  }
  if (!isActiveStatus(activeItem.status) && isActiveStatus(recentItem.status)) {
    return activeItem;
  }
  const recentReady = recentItem.ready_at ? Date.parse(recentItem.ready_at) : NaN;
  const activeReady = activeItem.ready_at ? Date.parse(activeItem.ready_at) : NaN;
  if (Number.isFinite(recentReady) && Number.isFinite(activeReady) && recentReady !== activeReady) {
    return activeReady > recentReady ? activeItem : recentItem;
  }
  return activeQueryNewer ? activeItem : recentItem;
}

const activeSupplementPending = computed(
  () => needsActiveSupplement.value && activeDepsQuery.isPending.value
);
const deploymentsOverviewLoading = computed(
  () => depsQuery.isLoading.value || activeSupplementPending.value
);

// 历史超 100 条时合并全量活跃部署查询，按服务端 updated_at 与终态不可逆规则择新，防止早期常驻运行中模型隐身或刚停服模型复活。
const deployments = computed<RecipeDeploymentOut[]>(() => {
  const recentItems = depsQuery.data.value?.items || [];
  if (!needsActiveSupplement.value) return recentItems;
  const activeItems = (activeDepsQuery.data.value?.items || []).filter((d) => isActiveStatus(d.status));
  if (activeItems.length === 0) return recentItems;
  if (recentItems.length === 0) return activeItems;
  const byId = new Map<string, RecipeDeploymentOut>();
  const activeNewer = activeDepsQuery.dataUpdatedAt.value >= depsQuery.dataUpdatedAt.value;
  for (const item of recentItems) byId.set(item.id, item);
  for (const item of activeItems) {
    const existing = byId.get(item.id);
    byId.set(item.id, existing ? pickNewerDeployment(existing, item, activeNewer) : item);
  }
  return Array.from(byId.values()).sort((a, b) => {
    const cmp = (b.created_at || "").localeCompare(a.created_at || "");
    return cmp !== 0 ? cmp : b.id.localeCompare(a.id);
  });
});
const nodes = computed(() => nodesQuery.data.value?.items || []);
const nodeById = computed(() => new Map(nodes.value.map((n) => [n.id, n])));
const { nowMs, nodePoints } = useNodeAccountPoints(
  () => accountsQuery.data.value?.items ?? [],
  () => nodes.value,
  () => accountsQuery.data.value?.mode
);

function hostNodeFor(deployment: RecipeDeploymentOut) {
  return nodes.value.find(node => node.id === deployment.node_id && node.mode === deployment.mode);
}

function displayNode(dep: RecipeDeploymentOut) {
  return formatDeploymentNode(dep, hostNodeFor(dep), ui.privacyMask);
}

function deploymentMessage(depId: string, message?: string) {
  const dep = deployments.value.find(d => d.id === depId);
  return maskDeploymentText(message, ui.privacyMask, dep && hostNodeFor(dep), dep);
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
  const { id, status, created_at, ready_at, elapsed_seconds, model_name, logs, node_id, node_name, mode, engine_type } = dep;
  return {
    deployment: { id, status, created_at, ready_at, elapsed_seconds, model_name, logs, node_id, node_name, mode, engine_type },
    host: hostNodeFor(dep),
    name: dep.recipe_name || model_name,
    nodeName: displayNode(dep),
    protocol: deploymentAudioProtocol(dep.gateway_access?.protocol, dep.tuning_protocol || "openai-chat")
  };
});

function openProgress(id: string): void {
  progressId.value = id;
  // 复用列表的首次探活和 8 秒轮询，手动刷新也走同一请求去重。
  if (!liveMap[id] || probeErrors[id]) void probeOne(id);
}

const activeDeployments = computed(() => deployments.value.filter((d) => isActiveStatus(d.status)));
function mergeExtraDeployments(base: RecipeDeploymentOut[], extras: RecipeDeploymentOut[] | undefined): RecipeDeploymentOut[] {
  if (!extras?.length) return base;
  const byId = new Map<string, RecipeDeploymentOut>();
  for (const item of base) byId.set(item.id, item);
  for (const item of extras) {
    if (!byId.has(item.id)) byId.set(item.id, item);
  }
  return Array.from(byId.values()).sort((a, b) => {
    const cmp = (b.created_at || "").localeCompare(a.created_at || "");
    return cmp !== 0 ? cmp : b.id.localeCompare(a.id);
  });
}
// 分页追拉更多历史记录状态：防止总库超 300 条时只能停留前 300 条而无法搜到更早历史
type HistoryTab = "all" | "failed" | "ended";
const extraHistoryByTab = reactive<Record<HistoryTab, RecipeDeploymentOut[]>>({
  all: [],
  failed: [],
  ended: []
});
const extraHistoryNextOffset = reactive<Record<HistoryTab, number>>({
  all: 300,
  failed: 200,
  ended: 200
});
const extraHistoryExhausted = reactive<Record<HistoryTab, boolean>>({
  all: false,
  failed: false,
  ended: false
});
const loadingMoreHistory = ref(false);

const failedDeployments = computed(() => {
  const local = deployments.value.filter((d) => (d.status || "").toLowerCase() === "failed");
  const base = !needsFailedSupplement.value
    ? local
    : mergeExtraDeployments(
        local,
        (failedDepsQuery.data.value?.items || []).filter((d) => (d.status || "").toLowerCase() === "failed")
      );
  return mergeExtraDeployments(base, extraHistoryByTab.failed);
});
const endedDeployments = computed(() => {
  const local = deployments.value.filter((d) => !isActiveStatus(d.status));
  const base = !needsEndedSupplement.value
    ? local
    : mergeExtraDeployments(
        local,
        (endedDepsQuery.data.value?.items || []).filter((d) => !isActiveStatus(d.status))
      );
  return mergeExtraDeployments(base, extraHistoryByTab.ended);
});
const allTabDeployments = computed(() => {
  const base = !needsAllSupplement.value
    ? deployments.value
    : mergeExtraDeployments(deployments.value, allExtraDepsQuery.data.value?.items ?? []);
  return mergeExtraDeployments(base, extraHistoryByTab.all);
});
const tabSupplementPending = computed(() =>
  (statusFilter.value === "failed" && needsFailedSupplement.value && failedDepsQuery.isPending.value) ||
  (statusFilter.value === "ended" && needsEndedSupplement.value && endedDepsQuery.isPending.value) ||
  (statusFilter.value === "all" && needsAllSupplement.value && allExtraDepsQuery.isPending.value)
);
const onlineNodes = computed(() => nodes.value.filter((n) => n.status === "running" || n.status === "warm"));

// 优先消费后端全量统计字段，彻底避免历史超过 30 条时页签计数被截断失真
const totalAllCount = computed(() => Math.max(depsQuery.data.value?.total ?? 0, deployments.value.length));
const totalRunningCount = computed(() => {
  const recentData = depsQuery.data.value;
  const activeData = needsActiveSupplement.value ? activeDepsQuery.data.value : undefined;
  if (activeData && activeDepsQuery.dataUpdatedAt.value >= depsQuery.dataUpdatedAt.value) {
    return activeData.running_count ?? activeDeployments.value.length;
  }
  if (recentData?.running_count !== undefined) {
    return recentData.running_count;
  }
  return activeDeployments.value.length;
});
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
    const key = d.mode + ":" + d.node_id;
    const list = map.get(key) || [];
    list.push(d);
    map.set(key, list);
  }
  return map;
});

// 轮询会替换节点对象。只有确认节点离线、模式切换或最后一个模型离开时才撤销置顶。
watch([onlineNodes, busyDepsByNode], ([online, busy]) => {
  const node = pinnedNode.value;
  if (!node || !nodesQuery.data.value || !depsQuery.data.value) return;
  if (!busy.has(node.mode + ":" + node.id) || !online.some(n => n.id === node.id && n.mode === node.mode)) {
    pinnedNode.value = null;
  }
});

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
      : allTabDeployments.value;
  const q = debouncedSearch.value.trim().toLowerCase();
  if (!q) return base;
  return base.filter((d) => `${d.model_name} ${d.recipe_name} ${displayNode(d)} ${d.id}`.toLowerCase().includes(q));
});
const loadedCurrentTabLocalCount = computed(() => {
  if (statusFilter.value === "active") return activeDeployments.value.length;
  if (statusFilter.value === "failed") return failedDeployments.value.length;
  if (statusFilter.value === "ended") return endedDeployments.value.length;
  return allTabDeployments.value.length;
});
const unfilteredCurrentTabLocalTotal = computed(() => {
  if (statusFilter.value === "active") return Math.max(totalRunningCount.value, activeDeployments.value.length);
  if (statusFilter.value === "failed") return Math.max(totalFailedCount.value, failedDeployments.value.length);
  if (statusFilter.value === "ended") return Math.max(totalEndedCount.value, endedDeployments.value.length);
  return Math.max(totalAllCount.value, allTabDeployments.value.length);
});
const hasMoreUnloadedHistory = computed(
  () => unfilteredCurrentTabLocalTotal.value > loadedCurrentTabLocalCount.value
);
const unloadedHistoryCount = computed(() =>
  Math.max(0, unfilteredCurrentTabLocalTotal.value - loadedCurrentTabLocalCount.value)
);
const canLoadMoreHistory = computed(() => {
  if (statusFilter.value === "active") return false;
  return hasMoreUnloadedHistory.value && !extraHistoryExhausted[statusFilter.value];
});

async function loadMoreHistory(): Promise<void> {
  if (loadingMoreHistory.value || statusFilter.value === "active") return;
  const tab: HistoryTab = statusFilter.value;
  if (extraHistoryExhausted[tab] || !hasMoreUnloadedHistory.value) return;
  loadingMoreHistory.value = true;
  try {
    const pageLimit = 200;
    const offset = extraHistoryNextOffset[tab];
    const params = new URLSearchParams({ limit: String(pageLimit), offset: String(offset) });
    if (tab !== "all") params.set("status", tab);
    const res = await apiFetch<components["schemas"]["DeploymentListResponse"]>(
      `/api/recipes/deployments?${params.toString()}`
    );
    const fetched = res.items ?? [];
    if (fetched.length > 0) {
      extraHistoryByTab[tab] = mergeExtraDeployments(extraHistoryByTab[tab], fetched);
      extraHistoryNextOffset[tab] = offset + fetched.length;
    }
    if (fetched.length < pageLimit) {
      extraHistoryExhausted[tab] = true;
    }
  } catch (err) {
    ui.notify("error", "加载更多历史部署失败", err instanceof Error ? err.message : "");
  } finally {
    loadingMoreHistory.value = false;
  }
}

const unfilteredCurrentTabCount = computed(() => {
  if (statusFilter.value === "active") return unfilteredCurrentTabLocalTotal.value + remoteModels.value.length;
  if (statusFilter.value === "failed") return unfilteredCurrentTabLocalTotal.value;
  if (statusFilter.value === "ended") return unfilteredCurrentTabLocalTotal.value;
  return unfilteredCurrentTabLocalTotal.value + remoteModels.value.length;
});
const loadedCurrentTabCount = computed(() => {
  if (statusFilter.value === "active" || statusFilter.value === "all") {
    return loadedCurrentTabLocalCount.value + remoteModels.value.length;
  }
  return loadedCurrentTabLocalCount.value;
});

const deploymentsEmptyState = computed(() => {
  const input = {
    statusFilter: statusFilter.value,
    searchQuery: debouncedSearch.value,
    hasRemoteNodes: hasRemoteNodes.value,
    runningCount: Math.max(totalRunningCount.value, activeDeployments.value.length) + remoteModels.value.length,
    currentTabUnfilteredCount: unfilteredCurrentTabCount.value,
    loadedCurrentTabCount: loadedCurrentTabCount.value,
    canLoadMoreHistory: canLoadMoreHistory.value
  };
  if (typeof resolveDeploymentsEmptyState === "function") {
    return resolveDeploymentsEmptyState(input);
  }
  const cleanSearch = input.searchQuery.trim();
  if (cleanSearch) {
    if (input.loadedCurrentTabCount < input.currentTabUnfilteredCount) {
      return {
        isFilteredEmpty: true,
        isPartialHistoryScope: true,
        title: `当前已加载的 ${input.loadedCurrentTabCount} 条历史中无匹配`,
        description: `仅在当前已加载的 ${input.loadedCurrentTabCount} 条记录中搜索「${cleanSearch}」未命中（全库共 ${input.currentTabUnfilteredCount} 条，另有 ${input.currentTabUnfilteredCount - input.loadedCurrentTabCount} 条更早历史尚未加载）。`,
        primaryLabel: input.canLoadMoreHistory ? "继续加载更多历史" : "清空筛选条件",
        primaryAction: (input.canLoadMoreHistory ? "load-more" : "clear-search") as "load-more" | "clear-search",
        secondaryLabel: input.canLoadMoreHistory ? "清空筛选条件" : "前往模型配方广场",
        secondaryAction: (input.canLoadMoreHistory ? "clear-search" : "go-recipes") as "clear-search" | "go-recipes"
      };
    }
    return {
      isFilteredEmpty: true,
      title: input.statusFilter === "active" ? "没有匹配的在线模型" : "没有匹配的模型部署记录",
      description:
        input.statusFilter === "active" && input.runningCount > 0
          ? `搜索「${cleanSearch}」未匹配到结果，可清空筛选条件查看全部 ${input.runningCount} 个运行中模型。`
          : `搜索「${cleanSearch}」未匹配到结果，可清空筛选条件重新查看。`,
      primaryLabel: "清空筛选条件",
      primaryAction: "clear-search" as const,
      secondaryLabel: "前往模型配方广场",
      secondaryAction: "go-recipes" as const
    };
  }
  return {
    isFilteredEmpty: false,
    title: input.statusFilter !== "active" ? "暂无匹配的模型部署记录" : input.hasRemoteNodes ? "本面板暂无运行中的模型" : "当前没有运行中的在线模型",
    description: input.hasRemoteNodes
      ? "异地显卡的模型会自动同步，查看和操作原部署请回到原面板。"
      : "从配方广场部署模型后，可在这里查看显卡负载、调整推理参数和复制接入信息。",
    primaryLabel: "前往模型配方广场",
    primaryAction: "go-recipes" as const
  };
});

function clearSearchFilter(): void {
  searchQuery.value = "";
  debouncedSearch.value = "";
}

function handleEmptyPrimaryAction(): void {
  const act = deploymentsEmptyState.value.primaryAction;
  if (act === "load-more") {
    void loadMoreHistory();
    return;
  }
  if (act === "clear-search") {
    clearSearchFilter();
    return;
  }
  if (act === "show-all") {
    statusFilter.value = "all";
    return;
  }
  void router.push("/recipes");
}

function handleEmptySecondaryAction(): void {
  const act = deploymentsEmptyState.value.secondaryAction;
  if (act === "clear-search") {
    clearSearchFilter();
    return;
  }
  if (act === "go-recipes") {
    void router.push("/recipes");
  }
}

const currentTabTotalCount = computed(() => {
  if (debouncedSearch.value.trim()) return filteredDeployments.value.length;
  if (statusFilter.value === "active") return totalRunningCount.value;
  if (statusFilter.value === "failed") return totalFailedCount.value;
  if (statusFilter.value === "ended") return totalEndedCount.value;
  return totalAllCount.value;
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
watch(totalPages, pages => { currentPage.value = Math.min(currentPage.value, pages); });
const safeCurrentPage = computed(() => Math.min(currentPage.value, totalPages.value));
const pagedDeployments = computed(() => {
  const start = (safeCurrentPage.value - 1) * PAGE_SIZE;
  return orderedDeployments.value.slice(start, start + PAGE_SIZE);
});

const mergedNodeItems = computed<MergedNodeStatus[]>(() =>
  onlineNodes.value.map((node) => {
    const depsOnNode = busyDepsByNode.value.get(node.mode + ":" + node.id) || [];
    const readings = depsOnNode.map(d => liveMap[d.id]).filter(Boolean);
    const reportedTotal = readings.find(item => item.vram_total_gb != null)?.vram_total_gb;
    // 严格跟随节点真实显存总量，杜绝演练态兜底把 24GB 刷成 96GB
    const totalGb =
      node.vram_total_gb > 0
        ? node.vram_total_gb
        : reportedTotal ?? 0;
    const rawUsed = readings.find(item => item.vram_used_gb != null)?.vram_used_gb ?? node.vram_used_gb;
    const usedGb = totalGb > 0 ? Math.min(rawUsed, totalGb) : rawUsed;
    return {
      node,
      usedGb,
      totalGb,
      tempC: readings.find(item => item.gpu_temperature_c != null)?.gpu_temperature_c ?? node.gpu_temperature_c ?? null,
      busyModels: depsOnNode.map((d) => d.model_name || d.recipe_name),
      // 原面板的快照只供核对，不加入本面板的探活、置顶或部署操作。
      remote: !depsOnNode.length && isDiscoveredCloud(node) ? remoteNodeSummary(node, nowMs.value) : undefined
    };
  })
);

const idleOnlineCount = computed(() =>
  mergedNodeItems.value.filter(item => !item.busyModels.length && item.remote === undefined && !isExclusivelyLocked(item.node)).length
);
const hasRemoteNodes = computed(() => mergedNodeItems.value.some(item => item.remote !== undefined));
// 同一远端模型可以出现在不同显卡上。单独供检索与展示，避免混入本站的管理、探活和清理流程。
const remoteModels = computed(() => mergedNodeItems.value.flatMap(({ node, remote }) =>
  remote?.automatic ? remote.models.map(name => ({ name, node })) : []
));
const remoteMatches = computed(() => {
  if (statusFilter.value !== "active" && statusFilter.value !== "all") return [];
  const query = debouncedSearch.value.trim().toLowerCase();
  return !query ? remoteModels.value : remoteModels.value.filter(({ name, node }) =>
    [name, formatNodeLabel(node, ui.privacyMask), node.gpu_type].some(text => text?.toLowerCase().includes(query))
  );
});

// 同一轮经常有多个部署同时就绪。首个状态变化启动短计时，慢探测不会推迟已有的刷新。
let listRefreshTimer: number | undefined;

function cancelListRefresh(): void {
  if (listRefreshTimer !== undefined) {
    window.clearTimeout(listRefreshTimer);
    listRefreshTimer = undefined;
  }
}

function flushListRefresh() {
  if (listRefreshTimer === undefined) return;
  cancelListRefresh();
  if (isUnmounted) return;
  void queryClient.invalidateQueries({ queryKey: ["recipe-deployments"] });
}

const MAX_AUTO_PROBE_FAILURES = 20;
const probeBackoff = new Map<string, { failures: number; totalFailures: number; retryAfter: number }>();
function deferProbe(id: string) {
  const prev = probeBackoff.get(id);
  const totalFailures = (prev?.totalFailures || 0) + 1;
  const failures = Math.min(5, (prev?.failures || 0) + 1);
  const exhausted = totalFailures >= MAX_AUTO_PROBE_FAILURES;
  probeBackoff.set(id, {
    failures,
    totalFailures,
    retryAfter: exhausted ? Number.POSITIVE_INFINITY : Date.now() + 8000 * 2 ** (failures - 1)
  });
  if (exhausted) {
    probeErrors[id] = "连续自动探活已达上限，已暂停后台轮询，请点击「刷新」手动探活";
  }
}

function isAutoProbeExhausted(id: string): boolean {
  return (probeBackoff.get(id)?.totalFailures || 0) >= MAX_AUTO_PROBE_FAILURES;
}

function discardProbe(id: string): void {
  pendingProbes.get(id)?.controller.abort();
  pendingProbes.delete(id);
  probeBackoff.delete(id);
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
        (["running", "deployed"].includes(before.status) && !["running", "deployed"].includes(status))) {
      discardProbe(before.id);
      autoProbedIds.delete(before.id);
    }
  }
});

async function refreshAfterTuning(updated: RecipeDeploymentOut): Promise<void> {
  const id = tuningTarget.value?.id;
  if (id && id !== updated.id) {
    discardProbe(id);
    autoProbedIds.delete(id);
    clearFreshKey(id);
  }
  if (updated.gateway_access?.api_key && freshKeyMap[updated.id] && freshKeyMap[updated.id] !== updated.gateway_access.api_key) {
    clearFreshKey(updated.id);
  }
  const lists = { queryKey: ["recipe-deployments"] };
  const nodes = { queryKey: ["pool-nodes"] };
  await Promise.all([
    queryClient.cancelQueries(nodes).then(() => queryClient.invalidateQueries(nodes)),
    id && id !== updated.id
      ? syncDeploymentKeys(queryClient, updated, false, [id])
      : queryClient.cancelQueries(lists).then(() => queryClient.invalidateQueries(lists))
  ]);
}

async function refreshAfterTuningError(id: string): Promise<void> {
  discardProbe(id);
  await queryClient.invalidateQueries({ queryKey: ["recipe-deployments"] });
  if (!isUnmounted && activeDeployments.value.some(d => d.id === id)) void probeOne(id);
}

watch(
  [deployments, () => depsQuery.dataUpdatedAt.value, () => activeDepsQuery.dataUpdatedAt.value],
  ([current, recentAt, activeAt]) => {
    reconcileFreshKeyMap(current, Math.max(recentAt || 0, activeAt || 0));
  },
  { flush: "sync" }
);

async function readProbe(depId: string, signal: AbortSignal): Promise<ProbeResult> {
  function retainProgress(errorStatus?: LiveStatus) {
    const last = liveMap[depId];
    if (!last) {
      if (errorStatus) liveMap[depId] = errorStatus;
      return;
    }
    // 断线时保留已确认的启动阶段与日志。旧的速度、显存和就绪延迟不能标成实时结果。
    liveMap[depId] = {
      ...last,
      ...(last.ready || last.stage === "unknown" ? {
        stage: "unknown", stage_label: errorStatus?.stage_label || "探活失败",
        hint: errorStatus?.hint || "", ready: false, latency_ms: 0
      } : {}),
      checked_at: "", vram_used_gb: undefined, vram_total_gb: undefined, vram_percent: undefined,
      gpu_util_percent: undefined, gpu_temperature_c: undefined, inference_speed: undefined
    };
  }

  try {
    const res = await apiFetch<LiveStatus>(`/api/recipes/deployments/${encodeURIComponent(depId)}/live-status`, { signal });
    if (signal.aborted || isUnmounted) return;
    const prevStatus = deployments.value.find((d) => d.id === depId)?.status;
    if (res.stage === "unknown") retainProgress(res);
    else liveMap[depId] = res;
    // 后端在探活时会推进部署状态（就绪/失败/掉回启动），状态跃迁后刷新列表，避免卡片计时器与 8 秒轮询停在旧状态。
    const nextStatus = res.stage === "failed" || res.stage === "stopped" ? res.stage : res.ready ? "running" :
      res.stage === "starting" && (prevStatus === "running" || prevStatus === "deployed") ? "starting" : null;
    const sameOnline = nextStatus === "running" && prevStatus === "deployed";
    if (nextStatus && prevStatus && prevStatus !== nextStatus && !sameOnline) {
      listRefreshTimer ??= window.setTimeout(flushListRefresh, 150);
    }
    if (res.stage === "unknown" || res.stage === "failed") {
      probeErrors[depId] = res.hint || res.stage_label;
      deferProbe(depId);
      return false;
    }
    probeBackoff.delete(depId);
    delete probeErrors[depId];
    return true;
  } catch (err) {
    if (signal.aborted || isUnmounted) return;
    retainProgress();
    probeErrors[depId] = err instanceof Error ? err.message : "暂时无法读取模型状态";
    deferProbe(depId);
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
  // 手动点击刷新时清零连续失败退避与轮询上限，重新允许自动轮询跟踪启动进度。
  probeBackoff.delete(depId);
  const success = await probeOne(depId);
  syncStartingPoll();
  if (isUnmounted || success === undefined) return;
  const name = deployments.value.find(d => d.id === depId)?.model_name || depId;
  if (success) {
    void queryClient.invalidateQueries({ queryKey: ["pool-nodes"] });
    ui.notify("success", `「${name}」实时遥测已刷新`, deploymentMessage(depId, liveMap[depId]?.stage_label));
  } else {
    ui.notify("error", `「${name}」探活失败`, deploymentMessage(depId, probeErrors[depId]));
  }
}

async function probeDeployments(targets: RecipeDeploymentOut[], silent = false): Promise<void> {
  if (targets.length === 0 || isUnmounted) return;
  for (const d of targets) autoProbedIds.add(d.id);
  if (!silent) probingAll.value = true;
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
    if (!silent) probingAll.value = false;
  }
}

async function probeAllActive(silent = false): Promise<void> {
  if (!silent) {
    for (const d of activeDeployments.value) probeBackoff.delete(d.id);
  }
  await probeDeployments(activeDeployments.value, silent);
  if (!silent) syncStartingPoll();
}

const autoProbedIds = new Set<string>();
let startingPollTimer: number | null = null;
let pageHidden = false;

const startingDeploymentIds = computed(() =>
  activeDeployments.value
    .filter((d) => !liveMap[d.id]?.ready && !["stopped", "failed"].includes(liveMap[d.id]?.stage || ""))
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
  const eligibleIds = startingDeploymentIds.value.filter((id) => !isAutoProbeExhausted(id));
  if (pageHidden || eligibleIds.length === 0) return;
  startingPollTimer = window.setInterval(() => {
    const activeEligible = startingDeploymentIds.value.filter((id) => !isAutoProbeExhausted(id));
    if (isUnmounted || pageHidden || activeEligible.length === 0) {
      clearStartingPoll();
      return;
    }
    void Promise.all(activeEligible.filter(id => Date.now() >= (probeBackoff.get(id)?.retryAfter ?? 0)).map(probeOne)).then((res) => {
      if (isUnmounted) return;
      if (startingDeploymentIds.value.every((id) => isAutoProbeExhausted(id))) {
        clearStartingPoll();
      }
      if (res.some(Boolean)) {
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
  autoProbedIds.clear();
  cancelListRefresh();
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
    const unprobed = list.filter((d) => !autoProbedIds.has(d.id));
    if (unprobed.length > 0 && !isUnmounted) {
      void probeDeployments(unprobed, true);
    }
  },
  { immediate: true }
);

watch(() => [...startingDeploymentIds.value].sort().join(","), () => syncStartingPoll(), { immediate: true });

async function applyKeyChange(updated: RecipeDeploymentOut, split = false) {
  for (const dep of deployments.value) {
    if (dep.id === updated.id || ((updated.fixed_model_key || split) && sameModel(dep, updated))) {
      clearFreshKey(dep.id);
    }
  }
  const previous = deployments.value.find(dep => dep.id === updated.id);
  recordFreshKey(updated, previous?.gateway_access);
  await syncDeploymentKeys(queryClient, updated, split);
}

function keyActionPath(target: KeyTarget, action: "rotate-key" | "fixed-key") {
  const version = target.key_version?.trim();
  if (target.key_sync_pending && !version) {
    throw new Error("当前部署正在同步最新密钥版本，请等待列表刷新后再操作");
  }
  const params = new URLSearchParams({
    expected_binding: target.fixed_model_key ? "fixed" : "independent"
  });
  if (version) params.set("expected_key_version", version);
  return `/api/recipes/deployments/${encodeURIComponent(target.id)}/${action}?${params}`;
}

async function keyActionFailed(err: Error, target: KeyTarget, title: string) {
  const detail = deploymentMessage(target.id, err.message);
  if (!(err instanceof ApiError && err.status === 409)) {
    ui.notify("error", title, detail);
    return;
  }
  fixedTarget.value = null;
  rotateTarget.value = null;
  ui.notify("error", "请核对最新密钥设置后重新确认", detail);
  for (const dep of deployments.value) {
    if (dep.mode === target.mode && dep.model_name === target.model_name) clearFreshKey(dep.id);
  }
  await Promise.all(["recipe-deployments", "gateway-keys"].map(async name => {
    const filter = { queryKey: [name] };
    await queryClient.cancelQueries(filter);
    queryClient.removeQueries({ ...filter, type: "inactive" });
    await queryClient.invalidateQueries(filter);
  }));
}

const fixedKeyMutation = useMutation({
  mutationFn: (target: KeyTarget) =>
    apiFetch<RecipeDeploymentOut>(keyActionPath(target, "fixed-key"), {
      method: "PUT", body: { enabled: !target.fixed_model_key }
    }),
  onSuccess: async updated => {
    await applyKeyChange(updated, !updated.fixed_model_key);
    fixedTarget.value = null;
    ui.notify("success", updated.fixed_model_key ? "已开启固定密钥" : "已关闭固定密钥",
      updated.fixed_model_key ? "同一模式下该模型的所有显卡已共用这把密钥，停服后仍保留。" : "本卡密钥已保留，其他显卡已恢复独立密钥。");
  },
  onError: (err, target) => keyActionFailed(err, target, "更改固定密钥失败")
});

const rotateKeyMutation = useMutation({
  mutationFn: (target: KeyTarget) =>
    apiFetch<RecipeDeploymentOut>(keyActionPath(target, "rotate-key"), {
      method: "POST",
      body: { revoke_previous: true }
    }),
  onSuccess: async (updated) => {
    await applyKeyChange(updated);
    rotateTarget.value = null;
    ui.notify("success", `模型「${updated.model_name}」密钥已重签`,
      updated.fixed_model_key ? "所有显卡已同步，请更新客户端密钥。" : "请更新客户端密钥。");
  },
  onError: (err, target) => keyActionFailed(err, target, "重签密钥失败")
});

const heartbeatMutation = useMutation({
  mutationFn: (nodeId: string) => {
    return apiFetch<components["schemas"]["HeartbeatResult"]>(
      `/api/pool/nodes/${encodeURIComponent(nodeId)}/heartbeat`,
      { method: "POST" }
    );
  },
  onSuccess: (res, nodeId) => {
    const host = nodeById.value.get(nodeId);
    if (res.ok) {
      ui.notify("success", maskDeploymentText(res.message, ui.privacyMask, host) || "心跳探测成功", res.token_refreshed ? "已刷新云端代理令牌" : undefined);
    } else {
      const title = isSshNode(host) ? "自有主机连通自检失败" : "节点心跳探测失败";
      ui.notify("error", title, maskDeploymentText(res.message || res.error_message, ui.privacyMask, host));
    }
    void queryClient.invalidateQueries({ queryKey: ["pool-nodes"] });
  },
  onError: (err, nodeId) => {
    const targetNode = nodeById.value.get(nodeId);
    ui.notify(
      "error",
      isSshNode(targetNode) ? "自有主机连通自检失败" : "发送立即心跳失败",
      err instanceof Error ? maskDeploymentText(err.message, ui.privacyMask, targetNode) : undefined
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
    const safeNodeName = formatNodeLabel(payload.node, ui.privacyMask);
    ui.notify(
      "success",
      maskDeploymentText(res?.message, ui.privacyMask, payload.node) ||
        (payload.enabled
          ? `已更新「${safeNodeName}」自动保活（每 ${Math.round(payload.intervalSeconds / 60)} 分钟）`
          : `已关闭「${safeNodeName}」自动保活`)
    );
    void queryClient.invalidateQueries({ queryKey: ["pool-nodes"] });
  },
  onError: (err, { node }) => ui.notify("error", "更新自动保活设置失败", err instanceof Error ? maskDeploymentText(err.message, ui.privacyMask, node) : undefined),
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
  mutationFn: (depId: string) => stopAndVerifyDeployment(apiFetch, depId),
  onSuccess: (res, depId) => {
    clearFreshKey(depId);
    autoProbedIds.delete(depId);
    discardProbe(depId);
    stopTarget.value = null;
    ui.notify(res.current_status === "stopped" ? "success" : "info",
      deploymentMessage(depId, res.message) || (res.current_status === "stopped" ? "模型已确认下线" : "模型已处于失败终态"));
    void (async () => {
      // 先取消旧在途部署查询并同步收敛两路缓存，防止迟到旧活跃查询把刚停服模型复活或残留计数。
      await queryClient.cancelQueries({ queryKey: ["recipe-deployments"] });
      queryClient.setQueriesData<components["schemas"]["DeploymentListResponse"]>(
        { queryKey: ["recipe-deployments"] },
        (old) => {
          if (!old) return old;
          const hadActive = (old.items || []).some((d) => d.id === depId && isActiveStatus(d.status));
          return {
            ...old,
            items: (old.items || []).map((d) => (d.id === depId ? { ...d, status: res.current_status, gateway_access: undefined } : d)),
            running_count:
              hadActive && old.running_count !== undefined
                ? Math.max(0, old.running_count - 1)
                : old.running_count
          };
        }
      );
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: ["recipe-deployments"] }),
        queryClient.invalidateQueries({ queryKey: ["gateway-keys"] }),
        queryClient.invalidateQueries({ queryKey: ["pool-nodes"] })
      ]);
    })();
  },
  onError: (err, id) => {
    if (err?.name === "AbortError") return;
    stopTarget.value = null;
    if (err instanceof UnconfirmedStopError || (err instanceof ApiError && (err.status === 0 || (err.status >= 200 && err.status < 300) || err.status >= 500))) {
      ui.notify("info", "模型下线结果尚待确认", deploymentMessage(id, err.message));
    } else {
      ui.notify("error", "下线模型失败", deploymentMessage(id, err instanceof Error ? err.message : undefined));
    }
    // 即使回执无效，远端可能已执行；重新读取，绝不伪造停服状态。
    void queryClient.invalidateQueries({ queryKey: ["recipe-deployments"] });
    void queryClient.invalidateQueries({ queryKey: ["gateway-keys"] });
    void queryClient.invalidateQueries({ queryKey: ["pool-nodes"] });
  }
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
  return resolveCardTelemetry(liveMap[dep.id], hostNodeFor(dep));
}

function goPlayground(dep: RecipeDeploymentOut): void {
  const tab = playgroundModality(dep.gateway_access?.protocol, dep.tuning_protocol, dep.model_name);
  draftStore.setPlaygroundDraft({
    model: dep.model_name,
    modality: toCompatibleDraftModality(tab),
    deploymentId: dep.id,
    nodeId: dep.node_id,
    apiKey: freshKeyMap[dep.id] || dep.gateway_access?.api_key || undefined,
    sourceLabel: "我的在线模型直达"
  });
  void router.push({ path: "/playground", query: { tab, model: dep.model_name, deploymentId: dep.id } });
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
    nodeMode: node.mode,
    nodeName: node.name,
    gpuType: node.gpu_type,
    vramTotalGb: node.vram_total_gb,
    sourceLabel: "空闲显卡直达"
  });
  void router.push("/recipes");
}

function diagnoseProgress(kind: string) {
  const dep = deployments.value.find(d => d.id === progressId.value);
  if (!dep || kind === "none") return;
  progressId.value = "";
  if (kind === "redeploy") handleRedeploy(dep);
  else if (kind === "workbench" || kind === "settings") handleNavigateFix(kind === "workbench" ? "/workbench" : "/settings", dep);
}

function handleRedeploy(dep: RecipeDeploymentOut): void {
  const query: Record<string, string> = {};
  if (dep.recipe_id) query.deployRecipe = dep.recipe_id;
  else if (dep.model_name) query.search = dep.model_name;
  void router.push({ path: "/recipes", query });
}

function refreshAll(): void {
  const tasks: Promise<unknown>[] = [depsQuery.refetch(), nodesQuery.refetch(), accountsQuery.refetch()];
  if (needsActiveSupplement.value) tasks.push(activeDepsQuery.refetch());
  void Promise.all(tasks);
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
  <QueryErrorBanner
    v-else-if="needsActiveSupplement && activeDepsQuery.isError.value"
    class="mb-4"
    title="活跃运行中模型补充列表加载失败"
    :message="activeDepsQuery.error.value?.message"
    :retrying="activeDepsQuery.isFetching.value"
    @retry="activeDepsQuery.refetch()"
  />
  <div v-if="depsQuery.data.value || !depsQuery.isError.value" class="deployment-page">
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
    <header class="deployment-header">
      <div class="deployment-intro">
        <span class="intro-symbol"><Layers class="size-6" aria-hidden="true" /></span>
        <div>
          <h2 class="text-lg font-semibold text-nexus-text">管理模型服务</h2>
          <p class="mt-0.5 text-xs text-nexus-muted">查看部署进度、检查服务状态和调整推理参数。</p>
        </div>
      </div>
      <div class="deployment-tools" role="group" aria-label="模型操作">
        <button type="button" class="nexus-btn-secondary" :aria-busy="depsQuery.isFetching.value || activeDepsQuery.isFetching.value" @click="refreshAll">
          <RefreshCw aria-hidden="true" :class="{ 'motion-safe:animate-spin': depsQuery.isFetching.value || activeDepsQuery.isFetching.value }" />
          刷新
        </button>
        <button
          type="button"
          :disabled="probingAll || activeDeployments.length === 0"
          :aria-busy="probingAll"
          class="nexus-btn-secondary"
          @click="void probeAllActive(false)"
        >
          <Activity aria-hidden="true" class="pulse-icon" />
          {{ probingAll ? "探活中..." : "全量探活" }}
        </button>
        <button type="button" class="nexus-btn-primary" @click="void router.push('/recipes')">
          <Rocket aria-hidden="true" />
          部署新模型
        </button>
      </div>
    </header>

    <DeploymentOverview
      :active-count="totalRunningCount"
      :remote-count="remoteModels.length"
      :covered-count="Math.min(activeDeployments.filter((d) => Boolean(d.gateway_access?.api_key_prefix) && !d.gateway_access?.key_unavailable_reason).length, totalRunningCount)"
      :online-count="onlineNodes.length"
      :idle-count="idleOnlineCount"
      :gateway-url="defaultGatewayBaseUrl"
      :loading="deploymentsOverviewLoading"
      :nodes-loading="nodesQuery.isLoading.value"
    />

    <OnlineNodesBanner
      :items="mergedNodeItems"
      :now-ms="nowMs"
      :idle-count="idleOnlineCount"
      :deployments-loading="deploymentsOverviewLoading"
      :pinned-id="pinnedNode?.id"
      :pinned-mode="pinnedNode?.mode"
      :has-pinned-results="Boolean(pinnedNode && filteredDeployments.some(isPinnedDeployment))"
      @toggle-pin="toggleNodePin"
      @pick-model="pickModelForIdleNode"
      @open-workbench="(n) => void router.push({ path: '/workbench', query: { nodeId: n.id } })"
    />

    <div class="nexus-card deployment-toolbar">
      <div class="deployment-search relative min-w-0">
        <Search class="pointer-events-none absolute left-3 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-nexus-muted" />
        <input
          ref="searchInputRef"
          v-model="searchQuery"
          type="text"
          placeholder="搜索模型名或显卡"
          aria-label="搜索模型名或承载显卡"
          class="nexus-input pl-9 pr-11"
          @keydown.escape="handleSearchEscape"
        />
        <button
          v-if="searchQuery"
          type="button"
          aria-label="清空搜索"
          class="absolute right-0 top-1/2 flex h-11 w-11 -translate-y-1/2 items-center justify-center rounded-lg text-nexus-muted hover:text-nexus-text"
          @click="searchQuery = ''"
        >
          <X class="h-3.5 w-3.5" />
        </button>
        <kbd v-else aria-hidden="true" class="search-key">/</kbd>
      </div>

      <div role="group" aria-label="部署状态" class="deployment-filters">
        <button
          v-for="tab in [
            { k: 'active', l: '运行中', c: totalRunningCount + remoteModels.length, danger: false },
            { k: 'failed', l: '失败', c: totalFailedCount, danger: totalFailedCount > 0 },
            { k: 'ended', l: '已结束', c: totalEndedCount, danger: false },
            { k: 'all', l: '全部', c: totalAllCount + remoteModels.length, danger: false }
          ]"
          :key="tab.k"
          type="button"
          :aria-pressed="statusFilter === tab.k"
          :class="{ failed: tab.danger }"
          @click="statusFilter = tab.k as 'active' | 'failed' | 'ended' | 'all'"
        >
          {{ tab.l }} <span class="num-tabular">{{ tab.c }}</span>
        </button>
      </div>

      <button
        v-if="totalEndedCount > 0 || endedDeployments.length > 0"
        type="button"
        aria-label="清理历史"
        title="清理 30 天前已停服或失败的部署记录"
        class="nexus-btn-secondary prune-history"
        @click="pruneOpen = true"
      >
        <Trash2 class="size-4" aria-hidden="true" /><span>清理历史</span>
      </button>
    </div>

    <section v-if="remoteMatches.length" aria-label="远端模型" class="remote-list nexus-card">
      <h3>远端模型 {{ remoteMatches.length }} · 只读</h3>
      <p>自动同步自云端实例，请在原面板管理这些模型。</p>
      <ul>
        <li v-for="item of remoteMatches" :key="item.node.id + ':' + item.name">
          <strong>{{ item.name }}</strong>
          <span>{{ formatNodeLabel(item.node, ui.privacyMask) }}</span>
        </li>
      </ul>
    </section>

    <!-- 首屏 1:1 等高加载骨架屏（对齐真实部署卡高度与底部操作栏，消灭冷启 CLS 跳动） -->
    <div v-if="(depsQuery.isLoading.value && deployments.length === 0) || (statusFilter === 'active' && activeSupplementPending && activeDeployments.length === 0) || (tabSupplementPending && filteredDeployments.length === 0)" class="space-y-4">
      <div v-for="i in 2" :key="i" class="nexus-card flex min-h-[280px] min-w-0 flex-col justify-between space-y-3.5 rounded-2xl p-5">
        <div class="space-y-3">
          <div class="flex items-center justify-between gap-3">
            <div class="min-w-0 space-y-2">
              <div class="nexus-skeleton h-5 w-64 max-w-full rounded-lg" />
              <div class="nexus-skeleton h-3.5 w-48 max-w-full rounded-md" />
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
          <div class="flex flex-wrap items-center gap-2">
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
      v-else-if="filteredDeployments.length === 0 && !remoteMatches.length"
      illustration="models"
      :title="deploymentsEmptyState.title"
      :description="deploymentsEmptyState.description"
      :primary-label="deploymentsEmptyState.primaryLabel"
      :secondary-label="deploymentsEmptyState.secondaryLabel"
      @primary="handleEmptyPrimaryAction"
      @secondary="handleEmptySecondaryAction"
    />

    <div v-else-if="filteredDeployments.length" class="space-y-4">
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
        :rotating="rotateKeyMutation.isPending.value || fixedKeyMutation.isPending.value"
        :heartbeating="heartbeatingNodes.has(dep.node_id)"
        :toggling-keep-alive="updatingKeepAlive.has(dep.node_id)"
        @refresh-telemetry="refreshProbe"
        @open-progress="openProgress"
        @open-playground="goPlayground"
        @open-tuning="(d) => { tuningTarget = d; tuningOpen = true; }"
        @request-rotate-key="requestRotateKey"
        @request-fixed-key="requestFixedKey"
        @heartbeat="sendHeartbeat"
        @toggle-keep-alive="(node) => updateKeepAlive(node, !node.keep_alive_enabled, Number(node.keep_alive_interval_seconds) || 300)"
        @change-keep-alive-interval="({ node, intervalSeconds }) => updateKeepAlive(node, true, intervalSeconds)"
        @request-stop="(d) => { stopTarget = d; }"
        @redeploy="handleRedeploy"
        @navigate-fix="(p) => handleNavigateFix(p, dep)"
      />

      <!-- 超过 12 条部署记录或存在未加载历史时启用分页与加载更多入口，杜绝只搜前 300 条却不提示范围 -->
      <div
        v-if="totalPages > 1 || hasMoreUnloadedHistory"
        class="nexus-card deployment-pagination"
        role="navigation"
        aria-label="模型列表分页"
      >
        <span class="text-nexus-secondary tabular-nums" aria-live="polite" data-testid="deployments-scope-summary">
          <template v-if="debouncedSearch.trim() && hasMoreUnloadedHistory">
            第 {{ safeCurrentPage }} / {{ totalPages }} 页 · 仅在已加载的 {{ loadedCurrentTabLocalCount }} 条历史中匹配到 {{ filteredDeployments.length }} 条（全库共 {{ unfilteredCurrentTabLocalTotal }} 条，另有 {{ unloadedHistoryCount }} 条更早历史未加载）
          </template>
          <template v-else>
            第 {{ safeCurrentPage }} / {{ totalPages }} 页 · 共 {{ filteredDeployments.length }} 条匹配记录<template v-if="currentTabTotalCount > filteredDeployments.length">（全库共 {{ currentTabTotalCount }} 条，已展示最近 {{ filteredDeployments.length }} 条）</template>
          </template>
        </span>
        <div class="flex flex-wrap items-center gap-1.5">
          <button
            v-if="canLoadMoreHistory"
            type="button"
            data-testid="deployments-load-more"
            :disabled="loadingMoreHistory"
            class="nexus-btn-secondary"
            @click="loadMoreHistory"
          >
            {{ loadingMoreHistory ? "正在加载更多历史…" : `加载更多历史（剩余 ${unloadedHistoryCount} 条）` }}
          </button>
          <button
            v-if="totalPages > 1"
            type="button"
            :disabled="safeCurrentPage <= 1"
            class="nexus-btn-secondary"
            @click="currentPage = Math.max(1, safeCurrentPage - 1)"
          >
            <ChevronLeft class="h-3.5 w-3.5" />
            上一页
          </button>
          <button
            v-if="totalPages > 1"
            type="button"
            :disabled="safeCurrentPage >= totalPages"
            class="nexus-btn-secondary"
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
        show-actions
        @diagnose="diagnoseProgress"
        @refresh="probeOne(progressId)"
      />
    </ModalDialog>

    <!-- 严格 v-if 门控按需挂载调优重配弹窗，首屏直省 30 kB 异步分包加载 -->
    <TuningReconfigureModal
      v-if="tuningOpen && tuningTarget"
      v-model:open="tuningOpen"
      :deployment="tuningTarget"
      :host-node="tuningTarget ? hostNodeFor(tuningTarget) ?? null : null"
      @updated="refreshAfterTuning"
      @submission-failed="refreshAfterTuningError"
    />
    <ConfirmActionModal
      :open="Boolean(fixedTarget)"
      :title="fixedTarget?.fixed_model_key ? '关闭固定密钥' : '开启固定密钥'"
      :description="`此操作影响当前运行模式下，模型标识为「${fixedTarget?.model_name || ''}」的所有显卡。`"
      :bullets="fixedTarget?.fixed_model_key
        ? ['本卡保留当前密钥。其他在线卡将各自获得新的独立密钥，请更新对应客户端。', '此后每次部署独立签发密钥，停服时自动吊销。']
        : ['所有在线卡将改用本卡密钥。其他卡原有的专属密钥立即失效，请更新对应客户端。', '停服后保留这把密钥，换卡部署也会沿用。在任意一张卡上重签都会同步更新。']"
      tone="warning"
      :confirm-label="fixedTarget?.fixed_model_key ? '确认关闭固定密钥' : '确认开启固定密钥'"
      :loading="fixedKeyMutation.isPending.value"
      @update:open="(v) => { if (!v) fixedTarget = null; }"
      @confirm="() => { if (fixedTarget) fixedKeyMutation.mutate(fixedTarget); }"
    />
    <ConfirmActionModal
      :open="Boolean(rotateTarget)"
      :title="rotateTarget?.fixed_model_key ? '确认重签模型固定密钥' : '确认重签模型专属密钥'"
      :description="`即将为在线模型「${rotateTarget?.model_name || ''}」生成全新的专属接口密钥。`"
      :bullets="[rotateTarget?.fixed_model_key ? '当前模式下该模型的所有显卡将同步使用新密钥，停服后仍保留。' : '本次只更新这张卡上的部署密钥。', '旧密钥将立即失效，使用它的客户端需更新为新密钥。']"
      tone="warning"
      confirm-label="确认重签新密钥"
      :loading="rotateKeyMutation.isPending.value"
      @update:open="(v) => { if (!v) rotateTarget = null; }"
      @confirm="() => { if (rotateTarget) rotateKeyMutation.mutate(rotateTarget); }"
    />
    <ConfirmActionModal
      :open="Boolean(stopTarget)"
      title="确认下线停服在线模型"
      :description="`即将停止运行在「${stopTarget ? displayNode(stopTarget) : ''}」上的模型「${stopTarget?.model_name || ''}」，释放显存并关闭对应推理路由。`"
      :bullets="[stopTarget?.fixed_model_key ? '停服后保留固定密钥。其他卡可以继续使用，下次部署同一模型时自动沿用。' : '远端推理进程与端口将被安全清理，绑定专属密钥同步停用', '显卡节点本身保持在线不被释放，可随时部署新模型']"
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
.deployment-page {
  display: flex;
  flex-direction: column;
  gap: var(--nexus-section-gap);
  container: deployments / inline-size;
}
.deployment-header, .deployment-intro, .deployment-tools,
.deployment-toolbar, .deployment-pagination {
  display: flex;
  align-items: center;
  gap: .75rem;
  min-width: 0;
}
.deployment-header, .deployment-pagination { flex-wrap: wrap; justify-content: space-between; }
.deployment-intro { flex: 1 1 20rem; }
.intro-symbol {
  flex: none;
  display: grid;
  place-items: center;
  width: 2.875rem;
  height: 2.875rem;
  border-radius: 14px;
  color: var(--nexus-accent);
  border: 1px solid rgb(var(--nexus-accent-rgb) / .16);
  background: linear-gradient(135deg, var(--nexus-surface), var(--nexus-accent-soft));
  box-shadow: var(--nexus-shadow-card);
}
.deployment-tools { gap: .5rem; flex-wrap: wrap; }
.deployment-tools button { min-height: max(2.25rem, var(--nexus-control-size)); }
.deployment-tools svg { width: 1rem; height: 1rem; }
.deployment-tools .pulse-icon { color: var(--nexus-positive); }
.deployment-tools .nexus-btn-primary { box-shadow: var(--nexus-shadow-glow); }
.deployment-toolbar {
  flex-wrap: wrap;
  gap: .625rem 1rem;
  padding: .75rem;
}
.deployment-search { flex: 1 1 15rem; }
.remote-list { padding: .875rem 1rem; color: var(--nexus-muted); font-size: var(--nexus-label-size); }
.remote-list h3, .remote-list strong { font-weight: 600; color: var(--nexus-text); }
.remote-list p { margin: .25rem 0 .5rem; }
.remote-list li {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: .25rem .75rem;
  border-top: 1px solid var(--nexus-border);
  padding-block: .625rem;
  overflow-wrap: anywhere;
}
.deployment-search input {
  background: var(--nexus-bg);
  min-height: max(2.5rem, var(--nexus-control-size));
}
.deployment-search input:focus { background: var(--nexus-surface); }
.search-key {
  position: absolute;
  right: .625rem;
  top: 50%;
  transform: translateY(-50%);
  text-align: center;
  width: 1.375rem;
  border: 1px solid var(--nexus-border-strong);
  border-radius: .375rem;
  background: var(--nexus-surface);
  color: var(--nexus-muted);
  font-size: var(--nexus-label-size);
  line-height: 1.5;
  pointer-events: none;
}
.deployment-filters {
  display: flex;
  min-width: 0;
  flex-wrap: wrap;
  gap: .25rem;
}
.deployment-filters button {
  display: inline-flex;
  justify-content: center;
  align-items: center;
  min-height: max(2.5rem, var(--nexus-control-size));
  padding: .375rem .75rem;
  gap: .375rem;
  border-radius: var(--nexus-control-radius);
  color: var(--nexus-secondary);
  font-size: var(--nexus-label-size);
  font-weight: 550;
  line-height: 1.4;
  transition: background-color var(--nexus-speed), color var(--nexus-speed);
}
.deployment-filters .num-tabular {
  min-width: 1.375rem;
  padding: .25rem .3rem;
  color: var(--nexus-muted);
  background: var(--nexus-elevated);
  border-radius: .45rem;
  font: 600 calc(.75rem * var(--nexus-font-scale))/1.15 var(--nexus-display);
  overflow-wrap: anywhere;
}
.deployment-filters .failed[aria-pressed="false"] .num-tabular {
  @apply bg-rose-500/10 text-rose-700 dark:text-rose-300;
}
.deployment-filters button[aria-pressed="true"] {
  background: var(--nexus-accent-soft);
  color: var(--nexus-accent);
  font-weight: 650;
}
.deployment-filters [aria-pressed="true"] .num-tabular { background: var(--nexus-primary); color: white; }
@media (hover: hover) {
  .deployment-filters button[aria-pressed="false"]:hover { background: var(--nexus-elevated); color: var(--nexus-text); }
  .deployment-toolbar .prune-history:hover:enabled {
    @apply border-amber-500/40 bg-amber-500/10 text-amber-800 dark:text-amber-300;
  }
}
.deployment-pagination { padding: .75rem 1rem; font-size: var(--nexus-label-size); }
@container deployments (max-width: 56rem) {
  .deployment-filters { order: 3; width: 100%; }
  .deployment-filters button { flex: 1; padding-inline: .25rem; }
}
@container deployments (max-width: 44rem) {
  .deployment-intro { display: none; }
  .deployment-tools { width: 100%; }
  .deployment-tools button { flex: 1 1 auto; min-height: 2.75rem; padding-inline: .25rem; gap: .25rem; }
}
@container deployments (max-width: 32rem) {
  .deployment-toolbar { padding: .625rem; gap: .5rem; }
  .deployment-search { flex-basis: 10rem; }
  .prune-history { width: 2.75rem; min-height: 2.75rem; }
  .prune-history span, .search-key { display: none; }
  .deployment-filters button { flex-direction: column; gap: .125rem; padding: .25rem 0; }
  .deployment-filters .num-tabular { padding-block: .125rem; }
  .deployment-pagination { justify-content: center; gap: .5rem; }
  .deployment-pagination > div { width: 100%; }
  .deployment-pagination button { flex: 1; }
}
@container deployments (max-width: 21rem) {
  .deployment-tools svg { display: none; }
  .deployment-search input:placeholder-shown { padding-right: .5rem; }
  .deployment-tools { gap: .375rem; }
  .deployment-tools button, .deployment-filters button { font-size: calc(.75rem * var(--nexus-font-scale)); }
}
</style>
