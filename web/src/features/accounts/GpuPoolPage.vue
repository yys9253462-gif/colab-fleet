<script setup lang="ts">
import { lazyModule } from "@/shared/lazyModule";
import { deploymentListQuery } from "@/shared/api/deploymentList";
import { computed, defineAsyncComponent, ref } from "vue";
import { useRoute, useRouter } from "vue-router";
import { useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import { CircleCheck, CircuitBoard, Radar, Server, TriangleAlert, X, Zap } from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import ConfirmActionModal from "@/shared/components/ConfirmActionModal.vue";
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
import { useDraftStore } from "@/shared/stores/draftStore";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatCu } from "@/shared/utils/format";
import PoolNodesSection, { type NodeDeploymentBrief } from "./PoolNodesSection.vue";
import PoolOverview from "./PoolOverview.vue";
import { nodeStopCopy } from "./nodeRelease";
import { isDiscoveredCloud, missingCloudReadings } from "./remoteNode";
import { useAccountSummary, usePoolNodes, useInvalidatePoolData } from "./poolQueries";

const NodeResetModal = defineAsyncComponent(lazyModule("NodeResetModal", () => import("./NodeResetModal.vue")));
const SshNodeModal = defineAsyncComponent(lazyModule("SshNodeModal", () => import("./SshNodeModal.vue")));

type PoolNodeOut = components["schemas"]["PoolNodeOut"];
type StopNodeResult = components["schemas"]["StopNodeResult"];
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
const pendingResetNode = ref<PoolNodeOut | null>(null);
const stopCopy = computed(() => (pendingStopNode.value ? nodeStopCopy(pendingStopNode.value) : null));
const pendingDeleteNode = ref<PoolNodeOut | null>(null);
const pendingClearIds = ref<string[]>([]);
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
  retry: 1
});

const scanOrphansMutation = useMutation({
  mutationFn: () => apiFetch<OrphanScanResult>("/api/pool/scan-orphans", { method: "POST" }),
  onSuccess: (res) => {
    orphanResult.value = res;
    ui.notify(
      res.errors?.length ? "error" : res.orphans_found > 0 ? "info" : "success",
      res.errors?.length ? "游离巡检存在错误" : "游离巡检完成",
      `已巡检 ${res.scanned_accounts} 个账号，实际登记 ${res.orphans_found} 台`
    );
    invalidateAll();
  },
  onError: (err) => ui.notify("error", "扫描游离卡失败", err instanceof Error ? err.message : "")
});

const stopNodeMutation = useMutation({
  mutationFn: (node: PoolNodeOut) =>
    apiFetch<StopNodeResult>(`/api/pool/nodes/${encodeURIComponent(node.id)}/stop`, {
      method: "POST",
      body: { enforce_double_check: true, force: true, reason: "用户主动一键停机结算" }
    }),
  onSuccess: (res) => {
    pendingStopNode.value = null;
    ui.notify(
      "success",
      res.message || "节点状态已更新",
      `本站本次记账 ${formatCu(res.settled_cu, 2)} · 已下线 ${res.cascaded_deployments} 个模型部署`
    );
    invalidateAll();
  },
  onError: (err) => ui.notify("error", "停机结算失败", err instanceof Error ? err.message : "")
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
  onSuccess: (res) => {
    ui.notify("success", res.message || "保活状态已更新");
    invalidateAll();
  },
  onError: (err) => ui.notify("error", "切换保活失败", err instanceof Error ? err.message : ""),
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
    if (res.ok) {
      ui.notify("success", res.message || `「${node.name}」心跳探测成功`, res.token_refreshed ? "已刷新代理令牌" : undefined);
    } else if (res.session_gone) {
      ui.notify("info", `「${node.name}」云端会话已回收`, res.message || res.error_message);
    } else {
      ui.notify("error", `「${node.name}」心跳探测失败`, res.error_message || res.message);
    }
    invalidateAll();
  },
  onError: (err) => ui.notify("error", "执行保活心跳失败", err instanceof Error ? err.message : ""),
  onSettled: () => {
    heartbeatingNodeId.value = null;
  }
});

const updateNodeMetaMutation = useMutation({
  mutationFn: (payload: { nodeId: string; name: string; note: string }) =>
    apiFetch<PoolNodeOut>(`/api/pool/nodes/${encodeURIComponent(payload.nodeId)}`, {
      method: "PATCH",
      body: { name: payload.name, note: payload.note }
    }),
  onSuccess: () => {
    ui.notify("success", "节点名称与备注已保存");
    invalidateAll();
  },
  onError: (err) => ui.notify("error", "更新节点信息失败", err instanceof Error ? err.message : "")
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
      `自有主机「${res.name || node.name}」已重新启用`,
      "主机连通正常，已恢复至显卡池可随时部署模型"
    );
    invalidateAll();
  },
  onError: (err) => ui.notify("error", "重新启用自有主机失败", err instanceof Error ? err.message : ""),
  onSettled: () => {
    startingNodeId.value = null;
  }
});

const deleteNodeMutation = useMutation({
  mutationFn: (id: string) =>
    apiFetch<DeleteNodeOutputBody>(`/api/pool/nodes/${encodeURIComponent(id)}`, { method: "DELETE" }),
  onSuccess: (res) => {
    pendingDeleteNode.value = null;
    ui.notify("success", res.message || "节点记录已移除");
    invalidateAll();
  },
  onError: (err) => ui.notify("error", "删除节点失败", err instanceof Error ? err.message : "")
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
  onError: (err) => ui.notify("error", "清除已停止显卡失败", err instanceof Error ? err.message : ""),
  onSettled: () =>
    queryClient.invalidateQueries({ queryKey: ["pool-nodes"] })
});

const accounts = computed(() => accountsQuery.data.value?.items ?? []);
const nodes = computed(() => nodesQuery.data.value?.items ?? []);

const stats = computed(() => nodesQuery.data.value?.stats);
const accountFilterId = computed(() => typeof route.query.account === "string" ? route.query.account : null);
const accountFilterLabel = computed(() => accounts.value.find((account) => account.id === accountFilterId.value)?.alias);

function clearAccountFilter(): void {
  const query = { ...route.query };
  delete query.account;
  void router.replace({ query });
}

// 按节点标识汇总当前活跃模型部署（过滤已停止与已失败记录）
const activeDeploymentsByNode = computed<Record<string, NodeDeploymentBrief[]>>(() => {
  const map: Record<string, NodeDeploymentBrief[]> = {};
  const list = activeDeploymentsQuery.data.value?.items ?? [];
  for (const item of list) {
    if (!item.node_id || item.status === "stopped" || item.status === "failed") continue;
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
  if (batchHeartbeating.value) return;
  const candidates = targetNodes.filter((n) => n.status === "running" || n.status === "warm");
  if (candidates.length === 0) {
    ui.notify("info", "当前暂无运行中或热池节点可探活");
    return;
  }
  batchHeartbeating.value = true;
  let successCount = 0;
  let sessionGoneCount = 0;
  let failedCount = 0;
  try {
    // 限流分批探活（每批 3 台），避免并发打满远端会话接口
    const batchSize = 3;
    for (let i = 0; i < candidates.length; i += batchSize) {
      const slice = candidates.slice(i, i + batchSize);
      const settled = await Promise.allSettled(
        slice.map((node) =>
          apiFetch<HeartbeatResult>(`/api/pool/nodes/${encodeURIComponent(node.id)}/heartbeat`, {
            method: "POST"
          })
        )
      );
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
    const tone = failedCount > 0 ? "error" : sessionGoneCount > 0 ? "info" : "success";
    ui.notify(
      tone,
      `批量心跳探活完成（共 ${candidates.length} 台）`,
      `成功 ${successCount} 台 · 会话已回收 ${sessionGoneCount} 台 · 失败 ${failedCount} 台`
    );
    invalidateAll();
  } finally {
    batchHeartbeating.value = false;
  }
}

function deployOnNode(node: PoolNodeOut): void {
  draftStore.setDeployNodeDraft({
    nodeId: node.id,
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

    <PoolOverview v-if="stats || nodesQuery.isLoading.value" :stats="stats" :loading="nodesQuery.isLoading.value"
      :missing-readings="nodes.filter(missingCloudReadings).length" />

    <section
      v-if="orphanResult"
      class="scan-result"
      :class="{ warning: orphanResult.errors?.length || orphanResult.orphans_found }"
      aria-label="游离卡巡检结果"
      role="status"
    >
      <span class="result-icon" aria-hidden="true">
        <TriangleAlert v-if="orphanResult.errors?.length" />
        <Radar v-else-if="orphanResult.orphans_found" />
        <CircleCheck v-else />
      </span>
      <div>
        <div class="scan-summary">
          <h3 class="font-semibold text-nexus-text">游离卡巡检结果</h3>
          <span>共检查 {{ orphanResult.scanned_accounts }} 个账号，登记 {{ orphanResult.orphans_found }} 台游离实例</span>
        </div>
        <ul v-if="orphanResult.errors?.length" class="mt-1 list-inside list-disc text-rose-700 dark:text-rose-300">
          <li v-for="(error, index) in orphanResult.errors" :key="index">{{ error }}</li>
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
        :accounts="accounts"
        :account-mode="accountsQuery.data.value?.mode"
        :updating-meta="updateNodeMetaMutation.isPending.value"
        :clearing-stopped="clearStoppedMutation.isPending.value"
        :account-filter-id="accountFilterId"
        :account-filter-label="accountFilterLabel"
        @deploy="deployOnNode"
        @open-workbench="openWorkbenchOnNode"
        @heartbeat="(n) => heartbeatMutation.mutate(n)"
        @batch-heartbeat="runBatchHeartbeat"
        @view-deployments="() => router.push('/deployments')"
        @update-meta="(p) => updateNodeMetaMutation.mutate(p)"
        @toggle-keep-alive="(n) => keepAliveMutation.mutate(n)"
        @request-start="(n) => startNodeMutation.mutate(n)"
        @request-stop="(n) => (pendingStopNode = n)"
        @request-reset="(n) => (pendingResetNode = n)"
        @request-delete="(n) => (pendingDeleteNode = n)"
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
      @confirm="pendingStopNode && stopNodeMutation.mutate(pendingStopNode)"
    />
    <ConfirmActionModal
      :open="pendingDeleteNode !== null"
      title="移除已停机节点记录"
      :description="`确定移除已停机节点「${pendingDeleteNode?.name || ''}」？`"
      confirm-label="确认移除"
      :loading="deleteNodeMutation.isPending.value"
      @update:open="(v) => { if (!v) pendingDeleteNode = null; }"
      @confirm="pendingDeleteNode && deleteNodeMutation.mutate(pendingDeleteNode.id)"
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
