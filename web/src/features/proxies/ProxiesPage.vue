<script setup lang="ts">
// 代理节点池页：单聚焦空态引导、订阅源管理、大号国旗国家墙（按地区批量启停）、并发批量测活与节点治理
import { computed, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import {
  AlertTriangle,
  CheckCircle2,
  FileEdit,
  Filter,
  Globe,
  Link2,
  Plus,
  RefreshCw,
  Server,
  Trash2,
  Wifi,
  Zap
} from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import ConfirmActionModal from "@/shared/components/ConfirmActionModal.vue";
import EmptyState from "@/shared/components/EmptyState.vue";
import MetricCard from "@/shared/components/MetricCard.vue";
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import BeginnerTipBanner from "@/features/onboarding/BeginnerTipBanner.vue";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatShortTime, maskSensitive } from "@/shared/utils/format";
import ProxyNodesTable, { type ProxyStatusFilter } from "./ProxyNodesTable.vue";
import ProxySubscriptionModal from "./ProxySubscriptionModal.vue";

type OverviewOut = components["schemas"]["OverviewOut"];
type SubscriptionOut = components["schemas"]["SubscriptionOut"];
type ProxyNodeOut = components["schemas"]["ProxyNodeOut"];
type TestNodesInput = components["schemas"]["TestNodesInput"];
type TestNodesResult = components["schemas"]["TestNodesResult"];
type SimpleDeleteOutputBody = components["schemas"]["SimpleDeleteOutputBody"];

interface ToggleRegionResult {
  ok: boolean;
  region_code: string;
  enabled: boolean;
  updated_count: number;
  message?: string;
}

const route = useRoute();
const router = useRouter();
const ui = useUiStore();
const queryClient = useQueryClient();

function parseProxyStatusQuery(raw: unknown): ProxyStatusFilter {
  if (raw === "unhealthy" || raw === "failed") return "failed";
  if (raw === "healthy" || raw === "enabled" || raw === "disabled") return raw;
  return "all";
}

function parseProxyRegionQuery(raw: unknown): string {
  if (typeof raw === "string" && raw.trim()) {
    return raw.trim().toUpperCase();
  }
  return "ALL";
}

const initialProxyStatus = ref<ProxyStatusFilter>(parseProxyStatusQuery(route.query.status));
const initialProxyRegion = ref<string>(parseProxyRegionQuery(route.query.region));

watch(
  () => [route.query.status, route.query.region] as const,
  ([rawStatus, rawRegion]) => {
    initialProxyStatus.value = parseProxyStatusQuery(rawStatus);
    initialProxyRegion.value = parseProxyRegionQuery(rawRegion);
  }
);

const addModalOpen = ref(false);
const editingRawSub = ref<SubscriptionOut | null>(null);
const activeSubFilterId = ref<string>("ALL");
const syncingSubIds = ref(new Set<string>());
const togglingNodeIds = ref(new Set<string>());
const togglingRegionCode = ref<string | null>(null);
const testingScope = ref<string | null>(null);
const pendingDeleteSub = ref<SubscriptionOut | null>(null);
const pendingDeleteNode = ref<ProxyNodeOut | null>(null);
const pendingBatchDeleteNodes = ref<ProxyNodeOut[]>([]);

const overviewQuery = useQuery({
  queryKey: ["proxies-overview"],
  queryFn: ({ signal }) => apiFetch<OverviewOut>("/api/proxies/overview", { signal })
});

function refreshOverview() {
  return queryClient.invalidateQueries({ queryKey: ["proxies-overview"] });
}

const syncSubMutation = useMutation({
  mutationFn: (id: string) => {
    syncingSubIds.value.add(id);
    return apiFetch<SubscriptionOut>(`/api/proxies/subscriptions/${encodeURIComponent(id)}/sync`, {
      method: "POST"
    });
  },
  onSuccess: (sub) => {
    ui.notify("success", `订阅「${sub.name}」已同步`, `共 ${sub.node_count} 个节点`);
  },
  onError: (err) => ui.notify("error", "同步订阅失败", err instanceof Error ? err.message : ""),
  onSettled: (_sub, _error, id) => {
    syncingSubIds.value.delete(id);
    void refreshOverview();
  }
});

const deleteSubMutation = useMutation({
  mutationFn: (id: string) =>
    apiFetch<SimpleDeleteOutputBody>(`/api/proxies/subscriptions/${encodeURIComponent(id)}`, {
      method: "DELETE"
    }),
  onSuccess: (res) => {
    pendingDeleteSub.value = null;
    ui.notify("success", res.message || "已删除订阅源及关联节点");
    refreshOverview();
  },
  onError: (err) => ui.notify("error", "删除订阅失败", err instanceof Error ? err.message : "")
});

const testMutation = useMutation({
  mutationFn: (opts: { scope: string; payload: TestNodesInput }) => {
    testingScope.value = opts.scope;
    return apiFetch<TestNodesResult>("/api/proxies/nodes/test", {
      method: "POST",
      body: opts.payload
    });
  },
  onSuccess: (res) => {
    ui.notify(
      res.healthy > 0 ? "success" : "info",
      res.message || `并发测活完成：通过 ${res.healthy}/${res.tested}`,
      res.failed > 0 ? `失败 ${res.failed} 个，可在下方明细查看诊断` : undefined
    );
    refreshOverview();
  },
  onError: (err) => ui.notify("error", "批量测活失败", err instanceof Error ? err.message : ""),
  onSettled: () => {
    testingScope.value = null;
  }
});

const toggleRegionMutation = useMutation({
  mutationFn: (payload: { regionCode: string; enabled: boolean }) => {
    togglingRegionCode.value = payload.regionCode;
    return apiFetch<ToggleRegionResult>(
      `/api/proxies/regions/${encodeURIComponent(payload.regionCode)}/toggle`,
      {
        method: "POST",
        body: { enabled: payload.enabled }
      }
    );
  },
  onSuccess: (res) => {
    ui.notify(
      "success",
      res.message || `地区 ${res.region_code} 已${res.enabled ? "批量启用" : "批量停用"}`,
      `共更新 ${res.updated_count} 个节点`
    );
    refreshOverview();
  },
  onError: (err) => ui.notify("error", "按地区批量切换失败", err instanceof Error ? err.message : ""),
  onSettled: () => {
    togglingRegionCode.value = null;
  }
});

const toggleNodeMutation = useMutation({
  mutationFn: (node: ProxyNodeOut) =>
    apiFetch<ProxyNodeOut>(`/api/proxies/nodes/${encodeURIComponent(node.id)}`, {
      method: "PATCH",
      body: { enabled: !node.enabled }
    }),
  onSuccess: (updated) => {
    ui.notify("info", `节点「${updated.name}」已${updated.enabled ? "启用" : "停用"}`);
    return refreshOverview();
  },
  onError: (err, node) => {
    ui.notify("error", `节点「${node.name}」${node.enabled ? "停用" : "启用"}失败`, err instanceof Error ? err.message : "");
  },
  onSettled: (_updated, _error, node) => {
    togglingNodeIds.value.delete(node.id);
  }
});

function toggleNode(node: ProxyNodeOut): void {
  if (togglingNodeIds.value.has(node.id)) return;
  togglingNodeIds.value.add(node.id);
  toggleNodeMutation.mutate(node);
}

const deleteNodeMutation = useMutation({
  mutationFn: (id: string) =>
    apiFetch<SimpleDeleteOutputBody>(`/api/proxies/nodes/${encodeURIComponent(id)}`, { method: "DELETE" }),
  onSuccess: (res) => {
    pendingDeleteNode.value = null;
    ui.notify("success", res.message || "代理节点已删除");
    refreshOverview();
  },
  onError: (err) => ui.notify("error", "删除节点失败", err instanceof Error ? err.message : "")
});

// 确认框内只保留选择范围，当前测活状态由服务端在写事务中复核。
function useFailedBatch(action: "disable" | "delete") {
  const verb = action === "delete" ? "清理" : "停用";
  return useMutation({
    mutationFn: (nodes: ProxyNodeOut[]) =>
      apiFetch<components["schemas"]["FailedNodeBatchResult"]>("/api/proxies/nodes/failed", {
        method: "POST",
        body: { action, node_ids: nodes.map(node => node.id) }
      }),
    onSuccess: ({ updated_count, skipped_count }) => {
      if (action === "delete") pendingBatchDeleteNodes.value = [];
      ui.notify(
        skipped_count > 0 ? "info" : "success",
        `已批量${verb} ${updated_count} 个测活异常节点`,
        skipped_count > 0
          ? `跳过 ${skipped_count} 个状态已变化或无需处理的节点`
          : undefined
      );
      return refreshOverview();
    },
    onError: (err) => {
      ui.notify("error", `批量${verb}异常节点失败`, err instanceof Error ? err.message : "");
    }
  });
}

const batchDisableFailedMutation = useFailedBatch("disable");
const batchDeleteFailedMutation = useFailedBatch("delete");

const overview = computed(() => overviewQuery.data.value);
const subscriptions = computed(() => overview.value?.subscriptions ?? []);
const regions = computed(() => overview.value?.regions ?? []);
const allNodes = computed(() => overview.value?.nodes ?? []);
const isTotallyEmpty = computed(
  () => Boolean(overview.value) && subscriptions.value.length === 0 && allNodes.value.length === 0
);

function openAddSubModal(): void {
  editingRawSub.value = null;
  addModalOpen.value = true;
}

function openRawSubEditor(sub: SubscriptionOut): void {
  editingRawSub.value = sub;
  addModalOpen.value = true;
}

function handleSubModalOpenChange(isOpen: boolean): void {
  addModalOpen.value = isOpen;
  if (!isOpen) editingRawSub.value = null;
}

function toggleSubFilter(subId: string): void {
  activeSubFilterId.value = activeSubFilterId.value === subId ? "ALL" : subId;
}

function runTestAll(): void {
  testMutation.mutate({ scope: "all", payload: { timeout_seconds: 6 } });
}

function runTestRegion(code: string): void {
  testMutation.mutate({ scope: `region:${code}`, payload: { region_codes: [code], timeout_seconds: 6 } });
}

function runTestNode(node: ProxyNodeOut): void {
  testMutation.mutate({ scope: `node:${node.id}`, payload: { node_ids: [node.id], timeout_seconds: 6 } });
}
</script>

<template>
  <div class="space-y-5">
    <QueryErrorBanner
      v-if="overviewQuery.isError.value"
      title="代理节点池概览加载失败"
      :message="overviewQuery.error.value instanceof Error ? overviewQuery.error.value.message : undefined"
      :retrying="overviewQuery.isFetching.value"
      @retry="overviewQuery.refetch()"
    />

    <!-- 顶部内核状态与订阅操作 -->
    <div class="nexus-card flex flex-wrap items-center justify-between gap-3 p-3.5 sm:px-5">
      <div class="proxy-engine flex flex-wrap items-center gap-2">
        <StatusBadge
          :label="overview?.engine_available ? `${overview.engine_name} 内核就绪` : '检查拨号核中'"
          :tone="overview?.engine_available ? 'success' : 'warning'"
          dot
          :pulse="Boolean(overview?.engine_available)"
          size="xs"
        />
        <span
          v-if="overview?.quic_enabled"
          title="已编译开启高速抗丢包传输协议（QUIC/Hysteria2），提升海外抢卡连接稳定度"
          class="inline-flex cursor-help"
        >
          <StatusBadge label="高速抗丢包传输" tone="neutral" size="xs" />
        </span>
        <span
          v-if="overview?.utls_enabled"
          title="已编译开启浏览器指纹仿真（uTLS），降低云端握手风控拦截"
          class="inline-flex cursor-help"
        >
          <StatusBadge label="指纹仿真启用" tone="neutral" size="xs" />
        </span>
      </div>

      <div class="proxy-actions grid w-full grid-cols-2 gap-2 text-xs sm:flex sm:w-auto sm:flex-wrap sm:items-center">
        <button type="button" class="nexus-btn-secondary min-h-11 sm:min-h-9" @click="overviewQuery.refetch()">
          <RefreshCw class="h-3.5 w-3.5" :class="overviewQuery.isFetching.value ? 'animate-spin text-blue-500' : ''" />
          刷新
        </button>
        <button
          type="button"
          :disabled="testingScope !== null || allNodes.length === 0"
          class="nexus-btn-secondary min-h-11 sm:min-h-9"
          @click="runTestAll"
        >
          <Wifi class="h-3.5 w-3.5" :class="testingScope === 'all' ? 'animate-pulse' : ''" />
          {{ testingScope === "all" ? "批量测活中..." : "一键并发测活" }}
        </button>
        <button type="button" class="nexus-btn-secondary min-h-11 sm:min-h-9" @click="router.push('/racer')">
          <Zap class="h-3.5 w-3.5 text-nexus-accent" />
          去并发抢卡
        </button>
        <button type="button" class="nexus-btn-primary min-h-11 sm:min-h-9" @click="openAddSubModal">
          <Plus class="h-3.5 w-3.5" />
          新增订阅
        </button>
      </div>
    </div>

    <BeginnerTipBanner
      tip-key="proxies_pool_guide"
      title="多国代理选路技巧"
      summary="导入后自动按国家聚合 · 优先勾选带「抢卡推荐」且延迟低于 600ms 的国家"
      :tips="[
        '支持订阅链接与原始节点文本双模式，自动识别主流格式并按国旗归类。',
        '点击国家卡片可整区一键启用/停用或单区并发测活，快速剔除失效线路。'
      ]"
    />

    <!-- 移动端的订阅与节点统计 -->
    <div v-if="overview" class="grid grid-cols-2 gap-2 sm:hidden">
      <div class="nexus-card flex items-center justify-between px-3 py-2.5">
        <div class="min-w-0">
          <div class="text-xs text-nexus-muted">托管订阅源</div>
          <div class="num-tabular mt-1 text-xl font-semibold text-nexus-text">
            {{ overview?.total_subscriptions ?? 0 }} <span class="text-xs font-normal text-nexus-muted">个</span>
          </div>
        </div>
        <Link2 class="h-4 w-4 shrink-0 text-nexus-accent" />
      </div>
      <div class="nexus-card flex items-center justify-between px-3 py-2.5">
        <div class="min-w-0">
          <div class="text-xs text-nexus-muted">覆盖国家/地区</div>
          <div class="num-tabular mt-1 text-xl font-semibold text-nexus-text">
            {{ regions.length }} <span class="text-xs font-normal text-nexus-muted">区</span>
          </div>
        </div>
        <Globe class="h-4 w-4 shrink-0 text-nexus-accent" />
      </div>
      <div class="nexus-card flex items-center justify-between px-3 py-2.5">
        <div class="min-w-0">
          <div class="text-xs text-nexus-muted">节点总数 / 启用</div>
          <div class="num-tabular mt-1 text-xl font-semibold text-nexus-text">
            {{ overview?.total_nodes ?? 0 }}
            <span class="text-xs font-normal text-nexus-muted">/ {{ overview?.enabled_nodes ?? 0 }}</span>
          </div>
        </div>
        <Server class="h-4 w-4 shrink-0 text-nexus-muted" />
      </div>
      <div class="nexus-card flex items-center justify-between px-3 py-2.5">
        <div class="min-w-0">
          <div class="text-xs text-nexus-muted">谷歌测活健康</div>
          <div class="num-tabular mt-1 text-xl font-semibold text-emerald-700 dark:text-emerald-300">
            {{ overview?.healthy_nodes ?? 0 }} <span class="text-xs font-normal text-nexus-muted">连通</span>
          </div>
        </div>
        <CheckCircle2 class="h-4 w-4 shrink-0 text-emerald-500" />
      </div>
    </div>

    <!-- 平板及桌面端四格完整指标卡 -->
    <div v-if="overview || overviewQuery.isLoading.value" class="hidden gap-4 sm:grid sm:grid-cols-2 xl:grid-cols-4">
      <MetricCard label="托管订阅源" :value="overview?.total_subscriptions ?? 0" unit="个" :loading="overviewQuery.isLoading.value" tone="indigo">
        <template #icon><Link2 class="h-4 w-4" /></template>
      </MetricCard>
      <MetricCard label="覆盖国家 / 地区" :value="regions.length" unit="区" :loading="overviewQuery.isLoading.value" tone="sky">
        <template #icon><Globe class="h-4 w-4" /></template>
      </MetricCard>
      <MetricCard
        label="节点总数"
        :value="overview?.total_nodes ?? 0"
        unit="个"
        :subtitle="`当前启用 ${overview?.enabled_nodes ?? 0} 个`"
        :loading="overviewQuery.isLoading.value"
        tone="default"
      >
        <template #icon><Server class="h-4 w-4" /></template>
      </MetricCard>
      <MetricCard label="谷歌测活健康" :value="overview?.healthy_nodes ?? 0" unit="个连通" :loading="overviewQuery.isLoading.value" tone="emerald">
        <template #icon><CheckCircle2 class="h-4 w-4" /></template>
      </MetricCard>
    </div>

    <!-- 首次加载骨架屏（防跨国 RTT 下先闪空态） -->
    <div v-if="overviewQuery.isLoading.value && !overview" class="space-y-4">
      <div class="nexus-card grid gap-3 p-5 sm:grid-cols-2 lg:grid-cols-4">
        <div v-for="i in 4" :key="i" class="nexus-skeleton h-28 w-full rounded-2xl" />
      </div>
    </div>

    <!-- 完成首次读取后再展示空态 -->
    <EmptyState
      v-else-if="isTotallyEmpty && !overviewQuery.isError.value"
      illustration="nodes"
      title="尚未导入多国家代理订阅"
      description="粘贴订阅链接或节点文本，自动按国家归类并并发探测真实延迟；若暂不需要多国线路，也可以直接前往抢卡页使用本机直连模式。"
      primary-label="立即导入订阅"
      secondary-label="先去直连抢卡"
      @primary="openAddSubModal"
      @secondary="router.push('/racer')"
    />

    <!-- 有订阅或节点时再展示订阅源 + 大号国旗墙 + 节点明细 -->
    <template v-else-if="overview && !isTotallyEmpty">
      <section v-if="subscriptions.length > 0" class="nexus-card p-4 sm:p-5">
        <div class="mb-3 flex flex-wrap items-center justify-between gap-2">
          <h2 class="text-base font-semibold text-nexus-text">代理订阅源（{{ subscriptions.length }}）</h2>
          <button
            type="button"
            class="text-xs font-semibold text-nexus-accent hover:underline max-sm:min-h-11"
            @click="openAddSubModal"
          >
            + 继续导入
          </button>
        </div>

        <div class="subscription-grid grid gap-3">
          <div
            v-for="sub in subscriptions"
            :key="sub.id"
            class="subscription-card flex min-w-0 flex-wrap items-center justify-between gap-3 rounded-xl border border-nexus-border bg-nexus-elevated/35 p-3.5 text-xs"
            :class="{ 'is-selected': activeSubFilterId === sub.id }"
          >
            <div class="min-w-0 flex-[1_1_14rem] space-y-1.5">
              <div class="flex flex-wrap items-center gap-2">
                <span class="min-w-0 text-sm font-semibold text-nexus-text [overflow-wrap:anywhere]">{{ sub.name }}</span>
                <StatusBadge :label="sub.source_type === 'url' ? '订阅链接' : '节点文本'" tone="neutral" size="xs" />
                <span class="num-tabular text-xs text-nexus-muted">
                  {{ sub.region_count }} 区 · {{ sub.node_count }} 点 · {{ sub.healthy_node_count }} 健康
                </span>
              </div>
              <div class="flex min-w-0 flex-wrap items-center gap-x-3 text-xs text-nexus-muted">
                <span
                  v-if="sub.url_masked"
                  class="max-w-full truncate font-mono"
                  :title="maskSensitive(sub.url_masked, ui.privacyMask)"
                >
                  {{ maskSensitive(sub.url_masked, ui.privacyMask) }}
                </span>
                <span v-if="sub.last_synced_at">同步于 {{ formatShortTime(sub.last_synced_at) }}</span>
              </div>
              <div v-if="sub.last_error" class="flex items-start gap-1 text-xs text-rose-600 dark:text-rose-400">
                <AlertTriangle class="mt-0.5 h-3 w-3 shrink-0" />
                <span class="min-w-0 [overflow-wrap:anywhere]">{{ sub.last_error }}</span>
              </div>
            </div>

            <div class="grid w-full grid-cols-3 gap-1.5 sm:flex sm:w-auto sm:flex-wrap sm:items-center">
              <button
                type="button"
                class="inline-flex min-h-11 items-center justify-center gap-1.5 rounded-lg px-2 py-1 text-xs font-medium transition-colors sm:min-h-9"
                :aria-pressed="activeSubFilterId === sub.id"
                :class="
                  activeSubFilterId === sub.id
                    ? 'bg-nexus-accent-soft text-nexus-accent'
                    : 'text-nexus-secondary hover:bg-nexus-surface hover:text-nexus-accent'
                "
                @click="toggleSubFilter(sub.id)"
              >
                <Filter class="h-3 w-3" />
                {{ activeSubFilterId === sub.id ? "已筛本源" : "看节点" }}
              </button>
              <button
                v-if="sub.source_type === 'url'"
                type="button"
                :disabled="syncingSubIds.has(sub.id)"
                class="nexus-btn-secondary min-h-11 px-2 sm:min-h-9"
                @click="syncSubMutation.mutate(sub.id)"
              >
                <RefreshCw class="h-3.5 w-3.5 text-nexus-accent" :class="syncingSubIds.has(sub.id) ? 'animate-spin' : ''" />
                同步
              </button>
              <button
                v-else
                type="button"
                class="nexus-btn-secondary min-h-11 px-2 sm:min-h-9"
                title="原地覆盖粘贴型订阅正文，保留节点编号与停用状态"
                @click="openRawSubEditor(sub)"
              >
                <FileEdit class="h-3.5 w-3.5 text-nexus-accent" />
                更新正文
              </button>
              <button
                type="button"
                class="inline-flex min-h-11 items-center justify-center gap-1.5 rounded-lg px-2 py-1 font-medium text-rose-700 hover:bg-rose-500/10 dark:text-rose-300 sm:min-h-9"
                @click="pendingDeleteSub = sub"
              >
                <Trash2 class="h-3 w-3" />
                删除
              </button>
            </div>
          </div>
        </div>
      </section>

      <ProxyNodesTable
        :regions="regions"
        :nodes="allNodes"
        :subscriptions="subscriptions"
        :selected-subscription-id="activeSubFilterId"
        :testing-scope="testingScope"
        :toggling-node-ids="togglingNodeIds"
        :toggling-region-code="togglingRegionCode"
        :batch-busy="batchDisableFailedMutation.isPending.value || batchDeleteFailedMutation.isPending.value"
        :initial-status="initialProxyStatus"
        :initial-region="initialProxyRegion"
        @update:selected-subscription-id="(val) => (activeSubFilterId = val)"
        @test-region="runTestRegion"
        @toggle-region="(p) => toggleRegionMutation.mutate(p)"
        @test-node="runTestNode"
        @toggle-node="toggleNode"
        @request-delete="(n) => (pendingDeleteNode = n)"
        @batch-disable-failed="(list) => batchDisableFailedMutation.mutate(list)"
        @batch-delete-failed="(list) => (pendingBatchDeleteNodes = list)"
      />
    </template>

    <ProxySubscriptionModal
      :open="addModalOpen"
      :editing-subscription="editingRawSub"
      @update:open="handleSubModalOpenChange"
      @created="refreshOverview"
    />

    <ConfirmActionModal
      :open="pendingDeleteSub !== null"
      title="确认删除代理订阅源"
      :description="`确定删除订阅源「${pendingDeleteSub?.name || ''}」及其关联的全部节点？`"
      confirm-label="确认删除"
      :loading="deleteSubMutation.isPending.value"
      @update:open="(v) => { if (!v) pendingDeleteSub = null; }"
      @confirm="pendingDeleteSub && deleteSubMutation.mutate(pendingDeleteSub.id)"
    />
    <ConfirmActionModal
      :open="pendingDeleteNode !== null"
      title="确认删除代理节点"
      :description="`确定永久删除代理节点「${pendingDeleteNode?.name || ''}」？`"
      confirm-label="确认删除"
      :loading="deleteNodeMutation.isPending.value"
      @update:open="(v) => { if (!v) pendingDeleteNode = null; }"
      @confirm="pendingDeleteNode && deleteNodeMutation.mutate(pendingDeleteNode.id)"
    />
    <ConfirmActionModal
      :open="pendingBatchDeleteNodes.length > 0"
      title="批量清理测活异常节点"
      :description="`将复核选中的 ${pendingBatchDeleteNodes.length} 个节点，确定永久移除仍然测活失败的节点？`"
      :bullets="['健康连通与尚未测活的节点不会受任何影响', '订阅源本身会保留，后续可随时再次同步拉回']"
      tone="danger"
      confirm-label="确认批量清理"
      :loading="batchDeleteFailedMutation.isPending.value"
      @update:open="(v) => { if (!v) pendingBatchDeleteNodes = []; }"
      @confirm="batchDeleteFailedMutation.mutate(pendingBatchDeleteNodes)"
    />
  </div>
</template>

<style scoped>
.subscription-grid { grid-template-columns: repeat(auto-fit, minmax(min(100%, 31rem), 1fr)); }
.subscription-card.is-selected {
  border-color: rgb(var(--nexus-accent-rgb) / .55);
  background: var(--nexus-accent-soft);
}
.subscription-card .num-tabular { font-family: var(--nexus-display); }
@media (max-width: 27rem) {
  .proxy-engine { column-gap: .35rem; }
  .proxy-actions > button { min-width: 0; padding-inline: .375rem; }
}
@media (min-width: 40rem) and (max-width: 55rem) {
  .proxy-actions { width: 100%; }
  .proxy-actions > button { flex: 1 1 auto; }
}
</style>
