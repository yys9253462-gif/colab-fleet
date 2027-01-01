<script setup lang="ts">
import InventoryWarning from "./InventoryWarning.vue";
import { lazyModule } from "@/shared/lazyModule";
import { deploymentListQuery } from "@/shared/api/deploymentList";
import { computed, defineAsyncComponent, onBeforeUnmount, reactive, ref } from "vue";
import { useRoute, useRouter } from "vue-router";
import { useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import { CircleCheck, CircuitBoard, Radar, Server, TriangleAlert, X, Zap } from "lucide-vue-next";
import { ApiError, apiFetch, getStoredToken } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import ConfirmActionModal from "@/shared/components/ConfirmActionModal.vue";
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
import { useDraftStore } from "@/shared/stores/draftStore";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatCu, formatNodeLabel, maskPrivacyText } from "@/shared/utils/format";
import PoolNodesSection, { type NodeDeploymentBrief, type PoolStateFilter } from "./PoolNodesSection.vue";
import PoolOverview from "./PoolOverview.vue";
import { nodeStopCopy } from "./nodeRelease";
import { stopConflict, stopPayload, type StopConflict, type StopIntent } from "./stopPolicy";
import { isDiscoveredCloud, missingCloudReadings } from "./remoteNode";
import { useAccountSummary, usePoolNodes, useInvalidatePoolData } from "./poolQueries";

import { stopAndVerifyNode, UnconfirmedStopError } from "@/shared/api/stopReceipts";

const NodeResetModal = defineAsyncComponent(lazyModule("NodeResetModal", () => import("./NodeResetModal.vue")));
const SshNodeModal = defineAsyncComponent(lazyModule("SshNodeModal", () => import("./SshNodeModal.vue")));

type PoolNodeOut = components["schemas"]["PoolNodeOut"];
type UpdateNodeRequest = components["schemas"]["UpdateNodeRequest"];
type ReconcileNodeResult = components["schemas"]["ReconcileNodeResult"];
type KeepAliveToggleResult = components["schemas"]["KeepAliveToggleResult"];
type HeartbeatResult = components["schemas"]["HeartbeatResult"];
type OrphanScanResult = components["schemas"]["OrphanScanResult"];
type DeleteNodeOutputBody = components["schemas"]["DeleteNodeOutputBody"];
type ClearStoppedNodesResult = components["schemas"]["ClearStoppedNodesResult"];

const route = useRoute();
const router = useRouter();
const ui = useUiStore();
const draftStore = useDraftStore();
const queryClient = useQueryClient();

const sshModalOpen = ref(false);
const orphanResult = ref<OrphanScanResult | null>(null);
const pendingStopNode = ref<PoolNodeOut | null>(null);
const protectedStop = ref<{ node: PoolNodeOut; kind: StopConflict } | null>(null);
const pendingResetNode = ref<PoolNodeOut | null>(null);
const stopCopy = computed(() => (pendingStopNode.value ? nodeStopCopy(pendingStopNode.value, ui.privacyMask) : null));
function displayNodeName(node?: PoolNodeOut | null): string {
  return node ? formatNodeLabel(node, ui.privacyMask) : "";
}
function maskNodeText(text: string | undefined, node?: PoolNodeOut | string | null): string | undefined {
  if (!text) return text;
  if (!ui.privacyMask) return text;
  if (typeof node === "string") {
    return maskPrivacyText(text, true, [{ value: node, kind: "alias" }]);
  }
  return maskPrivacyText(text, true, node ? [
    { value: node.name, kind: "alias" },
    { value: node.account_alias, kind: "alias" },
    { value: node.ssh_host, kind: "sensitive" },
    { value: node.ssh_user, kind: "user" },
    { value: node.colab_endpoint, kind: "sensitive" }
  ] : []);
}
function isActiveAccountMissing(node: PoolNodeOut | null | undefined): boolean {
  if (!node || node.source_type !== "colab" || !node.account_missing) return false;
  return !(node.status === "stopped" && Boolean(node.verified_stopped));
}
const pendingDeleteNode = ref<PoolNodeOut | null>(null);
const pendingForceDeleteNode = ref<PoolNodeOut | null>(null);
const pendingClearIds = ref<string[]>([]);
const reconcilingIds = reactive(new Set<string>());
const failedCloudNodeIds = reactive(new Set<string>());
const togglingNodeId = ref<string | null>(null);
const heartbeatingNodeId = ref<string | null>(null);
const startingNodeId = ref<string | null>(null);
const batchHeartbeating = ref(false);

const accountsQuery = useAccountSummary(60_000);
const nodesQuery = usePoolNodes(60_000, true);
const invalidateAll = useInvalidatePoolData();

const activeDeploymentsQuery = useQuery({
  ...deploymentListQuery({ status: "active", limit: 200 }),
  staleTime: 20_000,
  refetchInterval: 60_000,
  retry: 1
});

function refreshActiveDeploymentsIfStale(): void {
  const updatedAt = activeDeploymentsQuery.dataUpdatedAt?.value ?? 0;
  if (!updatedAt || Date.now() - updatedAt > 15_000) {
    void activeDeploymentsQuery.refetch?.({ cancelRefetch: false });
  }
}

// 导出显卡快照前实时校验并刷新活跃部署快照，避免 60 秒轮询陈旧或单次轮询失败造成 capturedAt 滞后自检报错
async function refreshSnapshotForNode(nodeId: string): Promise<{ models: string[]; observedAt: number } | null> {
  const result = await activeDeploymentsQuery.refetch?.({ cancelRefetch: false });
  if (result?.isError) {
    throw result.error instanceof Error ? result.error : new Error("未能刷新最新在线模型列表，请稍后重试。");
  }
  const observedAt = activeDeploymentsQuery.dataUpdatedAt?.value || Date.now();
  const models = (activeDeploymentsByNode.value[nodeId] ?? []).map((item) => item.name);
  return { models, observedAt };
}

let pageUnmounted = false;
let batchHeartbeatController: AbortController | null = null;
onBeforeUnmount(() => {
  pageUnmounted = true;
  batchHeartbeatController?.abort();
  batchHeartbeatController = null;
});

const scanOrphansMutation = useMutation({
  mutationFn: () => apiFetch<OrphanScanResult>("/api/pool/scan-orphans", { method: "POST" }),
  onSuccess: (res) => {
    orphanResult.value = res;
    const warningCount = res.warnings?.length ?? 0;
    ui.notify(
      res.errors?.length ? "error" : res.busy_accounts || warningCount > 0 || res.orphans_found > 0 ? "info" : "success",
      res.errors?.length
        ? "游离巡检存在错误"
        : warningCount > 0
        ? "游离巡检存在待人工核对警告"
        : res.busy_accounts
        ? "部分账号暂缓巡检"
        : "游离巡检完成",
      [
        res.busy_accounts ? `${res.busy_accounts} 个账号正在抢卡复核，稍后扫描` : `已巡检 ${res.scanned_accounts} 个账号，实际登记 ${res.orphans_found} 台`,
        warningCount > 0 ? `另有 ${warningCount} 条未知型号或待人工核对警告，请查看下方巡检结果` : ""
      ].filter(Boolean).join("；")
    );
    invalidateAll();
  },
  onError: (err) => {
    if (err?.name === "AbortError") return;
    ui.notify("error", "扫描游离卡失败", maskNodeText(err instanceof Error ? err.message : "") || "");
  }
});

function notifyNodeError(error: unknown, node: PoolNodeOut, action: "核对" | "释放") {
  const live = node.source_type === "colab" && node.mode === "live";
  if (error instanceof ApiError && error.status === 404) {
    ui.notify("info", "未找到显卡记录，正在刷新列表", live ? "请在 Google Colab 核对会话，卡仍在线时可能继续计费。" : "");
    return;
  }
  const detail = maskNodeText(error instanceof Error ? error.message : "请稍后重试。", node) || "请稍后重试。";
  if (!live) {
    ui.notify("error", action === "核对" ? "核对失败" : "停机失败", detail);
    return;
  }
  // 云端清单请求失败时，不要沿用通用 502/504 的模型推理排障提示。
  failedCloudNodeIds.add(node.id);
  const upstream = error instanceof ApiError && (error.status === 502 || error.status === 504);
  ui.notify("error", `显卡${action}未确认，仍可能计费`,
    upstream ? "请在 Google Colab 核对该账号的运行时；若账号已失效或卡已消失，可使用卡片上的「强制移除」清理本地记录。" : `${detail}（若账号已失效或卡已消失，可使用卡片上的「强制移除」清理本地记录）`);
}

async function reconcileNode(node: PoolNodeOut) {
  if (reconcilingIds.has(node.id)) return;
  reconcilingIds.add(node.id);
  let cancelled = false;
  try {
    const result = await apiFetch<ReconcileNodeResult>(`/api/pool/nodes/${encodeURIComponent(node.id)}/reconcile`, {
      method: "POST"
    });
    if (result.online) {
      failedCloudNodeIds.delete(node.id);
      ui.notify("info", "显卡仍在线", `已保留「${displayNodeName(node)}」。如需停机，请点击「${nodeStopCopy(node, ui.privacyMask).action}」。`);
    } else if (result.removed) {
      failedCloudNodeIds.delete(node.id);
      ui.notify("success", "已清理显卡记录", maskNodeText(result.message, node) || displayNodeName(node));
    } else {
      notifyNodeError(new Error(result.message || "未能确认显卡状态，请稍后重试。"), node, "核对");
    }
  } catch (error) {
    cancelled = error instanceof Error && error.name === "AbortError";
    if (!cancelled) notifyNodeError(error, node, "核对");
  } finally {
    if (!cancelled) invalidateAll();
    reconcilingIds.delete(node.id);
  }
}

const stopNodeMutation = useMutation({
  mutationFn: ({ node, intent }: { node: PoolNodeOut; intent: StopIntent }) =>
    stopAndVerifyNode(apiFetch, node, stopPayload(intent)),
  onSuccess: (res, { node }) => {
    pendingStopNode.value = null;
    protectedStop.value = null;
    failedCloudNodeIds.delete(node.id);
    ui.notify(
      "success",
      maskNodeText(res.message, node) || "节点状态已更新",
      `本站本次记账 ${formatCu(res.settled_cu, 2)} · 已下线 ${res.cascaded_deployments} 个模型部署`
    );
  },
  onError: (err, { node, intent }) => {
    if (err?.name === "AbortError") return;
    pendingStopNode.value = null;
    protectedStop.value = null;
    const kind = err instanceof ApiError ? stopConflict(err.status, err.detail) : null;
    if (kind && intent === "normal") {
      protectedStop.value = { node, kind };
      return;
    }
    if (err instanceof ApiError && err.status === 409) {
      ui.notify("error", "显卡未释放", maskNodeText(err.detail, node) || err.detail);
      return;
    }
    if (err instanceof UnconfirmedStopError || (err instanceof ApiError && (err.status === 0 || (err.status >= 200 && err.status < 300) || err.status >= 500))) {
      ui.notify("info", "释放结果尚待确认", err.message);
      return;
    }
    notifyNodeError(err, node, "释放");
  },
  onSettled: (_, error) => { if (error?.name !== "AbortError") invalidateAll(); }
});

const keepAliveMutation = useMutation({
  mutationFn: (node: PoolNodeOut) => {
    togglingNodeId.value = node.id;
    return apiFetch<KeepAliveToggleResult>(
      `/api/pool/nodes/${encodeURIComponent(node.id)}/keep-alive`,
      {
        method: "POST",
        body: {
          enabled: !node.keep_alive_enabled,
          interval_seconds: node.keep_alive_interval_seconds || 300
        }
      }
    );
  },
  onSuccess: (res, node) => {
    ui.notify("success", maskNodeText(res.message, node) || "保活状态已更新");
    invalidateAll();
  },
  onError: (err, node) => {
    if (err?.name === "AbortError") return;
    ui.notify("error", "切换保活失败", maskNodeText(err instanceof Error ? err.message : "", node) || "");
  },
  onSettled: () => {
    togglingNodeId.value = null;
  }
});

const heartbeatMutation = useMutation({
  mutationFn: (node: PoolNodeOut) => {
    heartbeatingNodeId.value = node.id;
    return apiFetch<HeartbeatResult>(
      `/api/pool/nodes/${encodeURIComponent(node.id)}/heartbeat`,
      { method: "POST" }
    );
  },
  onSuccess: (res, node) => {
    const label = displayNodeName(node);
    if (res.ok) {
      ui.notify("success", maskNodeText(res.message, node) || `「${label}」心跳探测成功`, res.token_refreshed ? "已刷新代理令牌" : undefined);
    } else if (res.session_gone) {
      ui.notify("info", `「${label}」云端会话已回收`, ui.privacyMask ? "云端会话已失效，报错明细在隐私模式下已隐藏" : (res.message || res.error_message));
    } else {
      ui.notify("error", `「${label}」心跳探测失败`, ui.privacyMask ? "探测失败，报错明细在隐私模式下已隐藏" : (res.error_message || res.message));
    }
    invalidateAll();
  },
  onError: (err, node) => {
    if (err?.name === "AbortError") return;
    ui.notify("error", "执行保活心跳失败", maskNodeText(err instanceof Error ? err.message : "", node) || "");
  },
  onSettled: () => {
    heartbeatingNodeId.value = null;
  }
});

const updateNodeMetaMutation = useMutation({
  mutationFn: (payload: { nodeId: string; patch: UpdateNodeRequest }) =>
    apiFetch<PoolNodeOut>(`/api/pool/nodes/${encodeURIComponent(payload.nodeId)}`, {
      method: "PATCH",
      body: payload.patch
    }),
  onSuccess: (_res, payload) => {
    const hasSshUpdate = Boolean(
      payload.patch.ssh_host !== undefined ||
      payload.patch.ssh_port !== undefined ||
      payload.patch.ssh_user !== undefined ||
      payload.patch.ssh_auth_type !== undefined ||
      payload.patch.ssh_credential !== undefined
    );
    ui.notify(
      "success",
      hasSshUpdate ? "自有主机配置已保存" : "节点名称与备注已保存",
      hasSshUpdate ? "已失效旧连接隧道，可点击「探活自检」或「重新启用」验证新配置" : undefined
    );
    invalidateAll();
  },
  onError: (err) => {
    if (err?.name === "AbortError") return;
    ui.notify("error", "更新节点信息失败", ui.privacyMask ? "错误明细已隐藏" : err instanceof Error ? err.message : "");
  }
});

const startNodeMutation = useMutation({
  mutationFn: (node: PoolNodeOut) => {
    startingNodeId.value = node.id;
    return apiFetch<PoolNodeOut>(`/api/pool/nodes/${encodeURIComponent(node.id)}/start`, {
      method: "POST"
    });
  },
  onSuccess: (res, node) => {
    ui.notify(
      "success",
      `自有主机「${displayNodeName(res.name ? res : node)}」已重新启用`,
      "主机连通正常，已恢复至显卡池可随时部署模型"
    );
    invalidateAll();
  },
  onError: (err, node) => {
    if (err?.name === "AbortError") return;
    ui.notify("error", "重新启用自有主机失败", maskNodeText(err instanceof Error ? err.message : "", node) || "");
  },
  onSettled: () => {
    startingNodeId.value = null;
  }
});

const deleteNodeMutation = useMutation({
  mutationFn: (node: PoolNodeOut) =>
    apiFetch<DeleteNodeOutputBody>(`/api/pool/nodes/${encodeURIComponent(node.id)}`, { method: "DELETE" }),
  onSuccess: (res, node) => {
    pendingDeleteNode.value = null;
    ui.notify("success", maskNodeText(res.message, node) || "节点记录已移除");
  },
  onError: (err, node) => {
    if (err?.name === "AbortError") return;
    pendingDeleteNode.value = null;
    ui.notify("error", "移除记录失败，正在刷新列表", maskNodeText(err instanceof Error ? err.message : "", node) || "");
  },
  onSettled: (_, error) => { if (error?.name !== "AbortError") invalidateAll(); }
});

const forceDeleteNodeMutation = useMutation({
  mutationFn: (node: PoolNodeOut) =>
    apiFetch<DeleteNodeOutputBody>(`/api/pool/nodes/${encodeURIComponent(node.id)}?force=true`, { method: "DELETE" }),
  onSuccess: (res, node) => {
    pendingForceDeleteNode.value = null;
    failedCloudNodeIds.delete(node.id);
    ui.notify("success", maskNodeText(res.message, node) || "已强制移除本地显卡记录");
  },
  onError: (err, node) => {
    if (err?.name === "AbortError") return;
    pendingForceDeleteNode.value = null;
    ui.notify("error", "强制移除本地记录失败，正在刷新列表", maskNodeText(err instanceof Error ? err.message : "", node) || "");
  },
  onSettled: (_, error) => { if (error?.name !== "AbortError") invalidateAll(); }
});

const clearStoppedMutation = useMutation({
  mutationFn: (nodeIds: string[]) =>
    apiFetch<ClearStoppedNodesResult>("/api/pool/nodes/clear-stopped", {
      method: "POST",
      body: { node_ids: nodeIds }
    }),
  onSuccess: ({ removed, skipped }) => {
    pendingClearIds.value = [];
    ui.notify(
      skipped ? "info" : "success",
      `已清除 ${removed} 条显卡记录`,
      skipped ? `${skipped} 条记录已移除或状态已变化，本次已跳过。` : ""
    );
  },
  onError: (err) => {
    if (err?.name === "AbortError") return;
    pendingClearIds.value = [];
    ui.notify("error", "清除已停止显卡失败", ui.privacyMask ? "错误明细已隐藏" : err instanceof Error ? err.message : "");
  },
  onSettled: (_, error) => error?.name === "AbortError" ? undefined :
    queryClient.invalidateQueries({ queryKey: ["pool-nodes"] })
});

const accounts = computed(() => accountsQuery.data.value?.items ?? []);
const nodes = computed(() => nodesQuery.data.value?.items ?? []);

const stats = computed(() => nodesQuery.data.value?.stats);
const stoppedRetainedCount = computed(() =>
  nodes.value.filter((n) => n.source_type === "colab" && n.status === "stopped" && Boolean(n.verified_stopped)).length
);
const initialStateFilter = computed<PoolStateFilter>(() => {
  const raw = typeof route.query.state === "string" ? route.query.state : "";
  if (raw === "online" || raw === "attention" || raw === "stopped") return raw;
  return "all";
});
const accountFilterId = computed(() => typeof route.query.account === "string" ? route.query.account : null);
const accountFilterLabel = computed(() => accounts.value.find((account) => account.id === accountFilterId.value)?.alias);

function clearAccountFilter(): void {
  const query = { ...route.query };
  delete query.account;
  void router.replace({ query });
}

// 明确区分活跃模型部署查询的三种观测态：加载中 / 查询失败待核对 / 已成功核对，绝不将尚未返回的查询结果误报为显卡空闲
const deploymentsLoadState = computed<"loading" | "error" | "ready">(() => {
  if (activeDeploymentsQuery.data.value !== undefined) return "ready";
  if (activeDeploymentsQuery.isError.value) return "error";
  return "loading";
});
const deploymentsStaleError = computed(
  () => activeDeploymentsQuery.data.value !== undefined && activeDeploymentsQuery.isError.value
);

// 按节点标识汇总当前活跃模型部署（过滤已停止、失败、异常与停止中记录）
const activeDeploymentsByNode = computed<Record<string, NodeDeploymentBrief[]>>(() => {
  const map: Record<string, NodeDeploymentBrief[]> = {};
  const list = activeDeploymentsQuery.data.value?.items ?? [];
  for (const item of list) {
    const st = (item.status || "").toLowerCase();
    if (!item.node_id || st === "stopped" || st === "failed" || st === "error" || st === "stopping") continue;
    const displayName = item.model_name || item.recipe_name || item.id;
    if (!map[item.node_id]) map[item.node_id] = [];
    map[item.node_id].push({
      id: item.id,
      name: displayName,
      status: item.status,
      protocol: item.gateway_access?.protocol || item.tuning_protocol
    });
  }
  return map;
});

const pendingStopDeployments = computed<NodeDeploymentBrief[]>(() =>
  pendingStopNode.value ? (activeDeploymentsByNode.value[pendingStopNode.value.id] ?? []) : []
);

const pendingForceDeleteDeployments = computed<NodeDeploymentBrief[]>(() =>
  pendingForceDeleteNode.value ? (activeDeploymentsByNode.value[pendingForceDeleteNode.value.id] ?? []) : []
);

const forceDeleteBullets = computed<string[]>(() => {
  const node = pendingForceDeleteNode.value;
  if (!node) return [];
  const list: string[] = [];
  const mounted = pendingForceDeleteDeployments.value;
  if (mounted.length > 0) {
    const names = mounted.slice(0, 4).map((d) => `「${d.name}」`).join("、");
    const extra = mounted.length > 4 ? ` 等共 ${mounted.length} 个模型` : "";
    list.push(`将同步下线该卡关联的 ${mounted.length} 个本地模型部署记录：${names}${extra}`);
  }
  if (isActiveAccountMissing(node)) {
    list.push("该显卡所属账号已从本站移除，本站已无法调用谷歌官方接口执行核对或释放。");
  }
  list.push("仅删除本站本地显卡记录，不会向谷歌云端发送停机请求，也不会误补扣计算点。");
  list.push("如果这张显卡在 Google Colab 仍处于运行状态，请自行登录对应谷歌账号手动断开运行时，避免继续扣费。");
  return list;
});

const stopConfirmBullets = computed<string[]>(() => {
  const mounted = pendingStopDeployments.value;
  if (mounted.length > 0) {
    const names = mounted.slice(0, 4).map((d) => `「${d.name}」`).join("、");
    const extra = mounted.length > 4 ? ` 等共 ${mounted.length} 个模型` : "";
    return [
      `当前节点正在承载 ${mounted.length} 个在线模型：${names}${extra}`,
      "停机后将同步下线上述模型部署并切断对应统一网关路由，请确认业务调用已切换。"
    ];
  }
  if (pendingStopNode.value && isDiscoveredCloud(pendingStopNode.value)) {
    return ["这张卡可能还在其他控制台运行模型。释放显卡会中断卡上的全部任务，请先在原面板核实。"];
  }
  return ["本站会同步结算该节点算力账本，并清理关联的模型部署记录"];
});

async function runBatchHeartbeat(targetNodes: PoolNodeOut[]): Promise<void> {
  if (batchHeartbeating.value || pageUnmounted) return;
  const candidates = targetNodes.filter((n) => n.status === "running" || n.status === "warm");
  if (candidates.length === 0) {
    ui.notify("info", "当前暂无运行中或热池节点可探活");
    return;
  }
  const session = getStoredToken();
  const controller = new AbortController();
  batchHeartbeatController = controller;
  batchHeartbeating.value = true;
  let successCount = 0;
  let sessionGoneCount = 0;
  let failedCount = 0;
  try {
    // 限流分批探活（每批 3 台），避免并发打满远端会话接口；组件卸载时中止后续批次与在途请求
    const batchSize = 3;
    for (let i = 0; i < candidates.length; i += batchSize) {
      if (pageUnmounted || controller.signal.aborted || session !== getStoredToken()) return;
      const slice = candidates.slice(i, i + batchSize);
      const settled = await Promise.allSettled(
        slice.map((node) =>
          apiFetch<HeartbeatResult>(`/api/pool/nodes/${encodeURIComponent(node.id)}/heartbeat`, {
            method: "POST",
            signal: controller.signal
          })
        )
      );
      if (pageUnmounted || controller.signal.aborted || session !== getStoredToken()) return;
      for (const result of settled) {
        if (result.status === "fulfilled" && result.value.ok) {
          successCount += 1;
        } else if (result.status === "fulfilled" && result.value.session_gone) {
          sessionGoneCount += 1;
        } else {
          failedCount += 1;
        }
      }
    }
    if (pageUnmounted || controller.signal.aborted || session !== getStoredToken()) return;
    const tone = failedCount > 0 ? "error" : sessionGoneCount > 0 ? "info" : "success";
    ui.notify(
      tone,
      `批量心跳探活完成（共 ${candidates.length} 台）`,
      `成功 ${successCount} 台 · 会话已回收 ${sessionGoneCount} 台 · 失败 ${failedCount} 台`
    );
    invalidateAll();
  } finally {
    if (batchHeartbeatController === controller) {
      batchHeartbeatController = null;
    }
    batchHeartbeating.value = false;
  }
}

function deployOnNode(node: PoolNodeOut): void {
  draftStore.setDeployNodeDraft({
    nodeId: node.id,
    nodeMode: node.mode,
    nodeName: node.name,
    gpuType: node.gpu_type,
    vramTotalGb: node.vram_total_gb,
    sourceLabel: "显卡池"
  });
  void router.push("/recipes");
}

function openWorkbenchOnNode(node: PoolNodeOut): void {
  draftStore.setWorkbenchNodeDraft(node.id);
  void router.push("/workbench");
}

</script>

<template>
  <div class="pool-page">
    <QueryErrorBanner
      v-if="nodesQuery.isError.value && !nodesQuery.data.value"
      title="显卡列表加载失败"
      :message="nodesQuery.error.value?.message"
      :retrying="nodesQuery.isFetching.value"
      @retry="nodesQuery.refetch()"
    />
    <QueryErrorBanner
      v-if="accountsQuery.isError.value && !accountsQuery.data.value"
      title="显卡所属账号和余额加载失败"
      :message="accountsQuery.error.value?.message"
      :retrying="accountsQuery.isFetching.value"
      @retry="accountsQuery.refetch()"
    />
    <QueryErrorBanner
      v-if="activeDeploymentsQuery.isError.value && !activeDeploymentsQuery.data.value"
      title="显卡上的模型部署信息加载失败"
      :message="activeDeploymentsQuery.error.value?.message"
      :retrying="activeDeploymentsQuery.isFetching.value"
      @retry="activeDeploymentsQuery.refetch()"
    />

    <header class="pool-header">
      <div class="pool-intro">
        <span class="intro-symbol"><CircuitBoard aria-hidden="true" class="size-6" /></span>
        <div>
          <h2 class="text-lg font-semibold text-nexus-text">管理显卡</h2>
          <p class="mt-0.5 text-xs text-nexus-muted">查看显存占用、计费和自动销卡时间。</p>
        </div>
      </div>
      <div class="node-actions" role="group" aria-label="显卡池操作">
        <button
          type="button"
          class="nexus-btn-secondary"
          title="查找已开卡但尚未登记到显卡池的云端实例"
          :disabled="scanOrphansMutation.isPending.value"
          :aria-busy="scanOrphansMutation.isPending.value"
          @click="scanOrphansMutation.mutate()"
        >
          <Radar aria-hidden="true" class="scan-icon" :class="{ 'motion-safe:animate-spin': scanOrphansMutation.isPending.value }" />
          {{ scanOrphansMutation.isPending.value ? "扫描中…" : "扫描游离卡" }}
        </button>
        <button type="button" class="nexus-btn-secondary" @click="sshModalOpen = true">
          <Server aria-hidden="true" />
          纳管自有主机
        </button>
        <button type="button" class="nexus-btn-primary" aria-label="前往多区域抢卡" @click="router.push('/racer')">
          <Zap aria-hidden="true" />
          <span><span class="hidden sm:inline">前往</span>多区域抢卡</span>
        </button>
      </div>
    </header>

    <InventoryWarning
      :accounts="accounts"
      :winners="nodesQuery.data.value?.unlocated_winners ?? []"
      :verifications="nodesQuery.data.value?.cloud_verifications ?? []"
    />

    <PoolOverview v-if="stats || nodesQuery.isLoading.value" :stats="stats" :loading="nodesQuery.isLoading.value"
      :missing-readings="nodes.filter(missingCloudReadings).length"
      :stopped-retained-count="stoppedRetainedCount" />

    <section
      v-if="orphanResult"
      class="scan-result"
      :class="{ warning: orphanResult.errors?.length || orphanResult.warnings?.length || orphanResult.orphans_found || orphanResult.busy_accounts }"
      aria-label="游离卡巡检结果"
      role="status"
    >
      <span class="result-icon" aria-hidden="true">
        <TriangleAlert v-if="orphanResult.errors?.length || orphanResult.warnings?.length || orphanResult.busy_accounts" />
        <Radar v-else-if="orphanResult.orphans_found" />
        <CircleCheck v-else />
      </span>
      <div>
        <div class="scan-summary">
          <h3 class="font-semibold text-nexus-text">游离卡巡检结果</h3>
          <span>共检查 {{ orphanResult.scanned_accounts }} 个账号，登记 {{ orphanResult.orphans_found }} 台游离实例</span>
        </div>
        <p v-if="orphanResult.busy_accounts" class="mt-1">{{ orphanResult.busy_accounts }} 个账号正在抢卡复核，稍后扫描</p>
        <ul v-if="orphanResult.warnings?.length" class="mt-1 list-inside list-disc text-amber-800 dark:text-amber-300">
          <li v-if="ui.privacyMask">巡检共出现 {{ orphanResult.warnings.length }} 条未知型号或待人工核对警告，隐私打码模式下已隐藏明细</li>
          <li v-else v-for="(warn, index) in orphanResult.warnings" :key="index">{{ warn }}</li>
        </ul>
        <ul v-if="orphanResult.errors?.length" class="mt-1 list-inside list-disc text-rose-700 dark:text-rose-300">
          <li v-if="ui.privacyMask">巡检共出现 {{ orphanResult.errors.length }} 条账号异常，隐私打码模式下已隐藏明细</li>
          <li v-else v-for="(error, index) in orphanResult.errors" :key="index">{{ error }}</li>
        </ul>
      </div>
      <button type="button" class="close-result" aria-label="关闭巡检结果" title="关闭" @click="orphanResult = null">
        <X class="size-4" aria-hidden="true" />
      </button>
    </section>

    <div>
      <h2 class="sr-only">显卡列表</h2>

      <PoolNodesSection
        v-if="nodesQuery.data.value || !nodesQuery.isError.value"
        :nodes="nodes"
        :loading="nodesQuery.isLoading.value"
        :toggling-node-id="togglingNodeId"
        :heartbeating-node-id="heartbeatingNodeId"
        :starting-node-id="startingNodeId"
        :enable-ssh-restart="true"
        :batch-heartbeating="batchHeartbeating"
        :deployments-by-node="activeDeploymentsByNode"
        :deployments-observed-at="activeDeploymentsQuery.isSuccess.value ? activeDeploymentsQuery.dataUpdatedAt.value : 0"
        :deployments-state="deploymentsLoadState"
        :deployments-stale-error="deploymentsStaleError"
        :refresh-snapshot-for-node="refreshSnapshotForNode"
        :accounts="accounts"
        :accounts-ready="accountsQuery.isSuccess.value"
        :account-mode="accountsQuery.data.value?.mode"
        :updating-meta="updateNodeMetaMutation.isPending.value"
        :clearing-stopped="clearStoppedMutation.isPending.value"
        :reconciling-ids="reconcilingIds"
        :failed-cloud-node-ids="failedCloudNodeIds"
        :account-filter-id="accountFilterId"
        :account-filter-label="accountFilterLabel"
        :initial-state-filter="initialStateFilter"
        @deploy="deployOnNode"
        @open-workbench="openWorkbenchOnNode"
        @heartbeat="(n) => heartbeatMutation.mutate(n)"
        @batch-heartbeat="runBatchHeartbeat"
        @view-deployments="() => router.push('/deployments')"
        @update-meta="(p, done) => updateNodeMetaMutation.mutate(p, { onSuccess: done })"
        @ssh-pin-reset="invalidateAll"
        @toggle-keep-alive="(n) => keepAliveMutation.mutate(n)"
        @request-start="(n) => startNodeMutation.mutate(n)"
        @request-stop="(n) => { refreshActiveDeploymentsIfStale(); pendingStopNode = n; }"
        @reconcile="reconcileNode"
        @request-reset="(n) => { refreshActiveDeploymentsIfStale(); pendingResetNode = n; }"
        @request-delete="(n) => (pendingDeleteNode = n)"
        @request-force-delete="(n) => { refreshActiveDeploymentsIfStale(); pendingForceDeleteNode = n; }"
        @request-clear-stopped="(ids) => (pendingClearIds = ids)"
        @clear-account-filter="clearAccountFilter"
        @go-racer="router.push('/racer')"
        @open-ssh="sshModalOpen = true"
      />
    </div>

    <SshNodeModal v-if="sshModalOpen" v-model:open="sshModalOpen" @created="invalidateAll" />
    <NodeResetModal
      v-if="pendingResetNode"
      :open="true"
      :node="pendingResetNode"
      :deployment-names="pendingResetNode ? (activeDeploymentsByNode[pendingResetNode.id] ?? []).map((d) => d.name) : []"
      @update:open="(v) => { if (!v) pendingResetNode = null; }"
      @done="invalidateAll()"
    />
    <ConfirmActionModal
      :open="pendingStopNode !== null"
      :title="`确认${stopCopy?.action ?? '停止节点'}`"
      :description="stopCopy?.description ?? ''"
      :bullets="stopConfirmBullets"
      :tone="pendingStopDeployments.length > 0 ? 'danger' : 'warning'"
      :confirm-label="pendingStopDeployments.length > 0 ? `仍要${stopCopy?.action ?? '停机'}` : (stopCopy?.action ?? '确认')"
      :loading="stopNodeMutation.isPending.value"
      @update:open="(v) => { if (!v) pendingStopNode = null; }"
      @confirm="pendingStopNode && stopNodeMutation.mutate({ node: pendingStopNode, intent: 'normal' })"
    />
    <ConfirmActionModal
      :open="protectedStop !== null"
      :title="protectedStop?.kind === 'training' ? '正在训练，已阻止释放' : '显卡已被独占，已阻止释放'"
      :description="protectedStop ? `「${displayNodeName(protectedStop.node)}」仍在使用。建议先停止训练或解除独占。${protectedStop.node.source_type === 'ssh' ? '强制停用只会断开面板管理，不会关闭自有主机。' : '强制释放会断开云端实例，未保存的训练进度可能丢失。'}` : ''"
      tone="danger"
      require-check-text="我已核对显卡，接受中断训练或其他任务的风险"
      confirm-label="强制停止并结算"
      cancel-label="保留显卡"
      :loading="stopNodeMutation.isPending.value"
      @update:open="(v) => { if (!v) protectedStop = null; }"
      @confirm="protectedStop && stopNodeMutation.mutate({ node: protectedStop.node, intent: 'confirmed-force' })"
    />
    <ConfirmActionModal
      :open="pendingDeleteNode !== null"
      title="移除已停机节点记录"
      :description="`确定移除已停机节点「${displayNodeName(pendingDeleteNode)}」？`"
      confirm-label="确认移除"
      :loading="deleteNodeMutation.isPending.value"
      @update:open="(v) => { if (!v) pendingDeleteNode = null; }"
      @confirm="pendingDeleteNode && deleteNodeMutation.mutate(pendingDeleteNode)"
    />
    <ConfirmActionModal
      :open="pendingForceDeleteNode !== null"
      :title="isActiveAccountMissing(pendingForceDeleteNode) ? '移除无主显卡本地记录' : '强制移除云端显卡本地记录'"
      :description="isActiveAccountMissing(pendingForceDeleteNode)
        ? `确定从显卡池移除「${displayNodeName(pendingForceDeleteNode)}」的本地记录？`
        : `确定强制移除「${displayNodeName(pendingForceDeleteNode)}」的本地记录？此操作不会向云端发送停机请求。`"
      :bullets="forceDeleteBullets"
      tone="danger"
      :confirm-label="isActiveAccountMissing(pendingForceDeleteNode) ? '确认移除本地记录' : '确认强制移除'"
      :require-check-text="isActiveAccountMissing(pendingForceDeleteNode)
        ? '我已知晓仅删除本地记录，不会向谷歌云端发送停机请求'
        : '我已确认云端显卡已消失，或将自行前往 Google Colab 停止计费'"
      :loading="forceDeleteNodeMutation.isPending.value"
      @update:open="(v) => { if (!v) pendingForceDeleteNode = null; }"
      @confirm="pendingForceDeleteNode && forceDeleteNodeMutation.mutate(pendingForceDeleteNode)"
    />
    <ConfirmActionModal
      :open="pendingClearIds.length > 0"
      title="清除已停止显卡"
      :description="`从显卡池移除当前列表中 ${pendingClearIds.length} 条已确认停止的云端显卡记录？`"
      confirm-label="确认清除"
      :loading="clearStoppedMutation.isPending.value"
      @update:open="(v) => { if (!v) pendingClearIds = []; }"
      @confirm="clearStoppedMutation.mutate(pendingClearIds)"
    />
  </div>
</template>

<style scoped>
.pool-page {
  display: flex;
  flex-direction: column;
  gap: var(--nexus-section-gap);
}
.pool-header, .pool-intro, .node-actions, .scan-summary {
  display: flex;
  align-items: center;
  gap: .75rem;
  min-width: 0;
}
.pool-header { justify-content: space-between; flex-wrap: wrap; }
.pool-intro { flex: 1 1 20rem; }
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
.node-actions { gap: .5rem; flex-wrap: wrap; }
.node-actions button { min-height: max(2.25rem, var(--nexus-control-size)); }
.node-actions svg { width: 1rem; height: 1rem; }
.scan-icon { color: var(--nexus-positive); }
.node-actions .nexus-btn-primary { box-shadow: var(--nexus-shadow-glow); }
.scan-result {
  --tint: 16 185 129;
  --mark: var(--nexus-positive);
  display: grid;
  grid-template-columns: auto minmax(0, 1fr) auto;
  align-items: center;
  gap: .75rem;
  padding: .625rem .75rem .625rem 1rem;
  border: 1px solid rgb(var(--tint) / .24);
  border-radius: var(--nexus-radius);
  background: linear-gradient(rgb(var(--tint) / .055), rgb(var(--tint) / .055)), var(--nexus-card-bg);
  font-size: var(--nexus-label-size);
  line-height: 1.6;
  color: var(--nexus-secondary);
  overflow-wrap: anywhere;
}
.scan-result.warning { --tint: 245 158 11; --mark: #b45309; }
html.dark .scan-result.warning { --mark: #fbbf24; }
.scan-summary { flex-wrap: wrap; gap: .125rem .75rem; }
.result-icon, .close-result {
  display: grid;
  place-items: center;
  width: 2rem;
  height: 2rem;
  border-radius: var(--nexus-control-radius);
}
.result-icon { background: rgb(var(--tint) / .12); color: var(--mark); }
.result-icon svg { width: 1.125rem; height: 1.125rem; }
.close-result:hover { background: rgb(var(--tint) / .11); color: var(--nexus-text); }
@media (max-width: 639px) {
  .pool-header { gap: .625rem; }
  .pool-intro { flex-basis: 100%; }
  .intro-symbol { width: 2.5rem; height: 2.5rem; border-radius: 12px; }
  .node-actions {
    display: grid;
    width: 100%;
    grid-template-columns: minmax(0, 1fr) minmax(0, 1.16fr) minmax(0, 1fr);
    gap: .375rem;
  }
  .node-actions button { padding-inline: .25rem; gap: .25rem; text-wrap: balance; }
  .scan-result { padding: .5rem; gap: .5rem; align-items: flex-start; }
  .scan-summary { display: grid; }
}
@media (max-width: 639px), (pointer: coarse) {
  .node-actions button { min-height: 2.75rem; }
  .close-result { width: 2.75rem; height: 2.75rem; }
}
</style>
