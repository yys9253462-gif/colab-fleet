<script setup lang="ts">
import { maskAccountAlias } from "@/shared/utils/format";
// 代理节点池页：单聚焦空态引导、订阅源管理、大号国旗国家墙（按地区批量启停）、并发批量测活与节点治理
import { computed, onBeforeUnmount, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import {
  AlertTriangle,
  CalendarClock,
  FileText,
  FileEdit,
  Filter,
  Globe2,
  Link2,
  Plus,
  RefreshCw,
  Square,
  Trash2,
  Wifi,
  Zap
} from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import ConfirmActionModal from "@/shared/components/ConfirmActionModal.vue";
import EmptyState from "@/shared/components/EmptyState.vue";
import ProxyOverview from "./ProxyOverview.vue";
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import BeginnerTipBanner from "@/features/onboarding/BeginnerTipBanner.vue";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatShortTime, maskPrivacyText, maskSensitive } from "@/shared/utils/format";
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
const togglingRegionCodes = ref(new Set<string>());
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

function maskProxyText(text: string | null | undefined, extra?: Array<{ value?: string | null; kind?: "alias" | "sensitive" }>): string {
  const targets = [
    ...(extra ?? []),
    ...subscriptions.value.flatMap((s) => [
      { value: s.name, kind: "alias" as const },
      { value: s.url_masked, kind: "sensitive" as const }
    ])
  ];
  return maskPrivacyText(text, ui.privacyMask, targets);
}

const syncSubMutation = useMutation({
  mutationFn: (id: string) => {
    syncingSubIds.value.add(id);
    return apiFetch<SubscriptionOut>(`/api/proxies/subscriptions/${encodeURIComponent(id)}/sync`, {
      method: "POST"
    });
  },
  onSuccess: (sub) => {
    const label = sub.name ? maskAccountAlias(sub.name, ui.privacyMask) : "";
    ui.notify("success", `订阅「${label}」已同步`, `共 ${sub.node_count} 个节点`);
  },
  onError: (err) =>
    ui.notify(
      "error",
      "同步订阅失败",
      ui.privacyMask ? "同步失败，隐私模式下已隐藏报错明细" : (err instanceof Error ? err.message : "")
    ),
  onSettled: (_sub, _error, id) => {
    syncingSubIds.value.delete(id);
    void refreshOverview();
  }
});

const deleteSubMutation = useMutation({
  mutationFn: (sub: SubscriptionOut) =>
    apiFetch<SimpleDeleteOutputBody>(`/api/proxies/subscriptions/${encodeURIComponent(sub.id)}`, {
      method: "DELETE"
    }),
  onSuccess: (res, sub) => {
    pendingDeleteSub.value = null;
    if (activeSubFilterId.value === sub.id) {
      activeSubFilterId.value = "ALL";
    }
    ui.notify(
      "success",
      maskProxyText(res.message, [{ value: sub.name, kind: "alias" }]) || "已删除订阅源及关联节点"
    );
    refreshOverview();
  },
  onError: (err, sub) =>
    ui.notify(
      "error",
      "删除订阅失败",
      ui.privacyMask ? "删除失败，隐私模式下已隐藏报错明细" : maskProxyText(err instanceof Error ? err.message : "", [{ value: sub.name, kind: "alias" }])
    )
});

let testAbortCtrl: AbortController | null = null;
let isUnmounted = false;

const testMutation = useMutation({
  mutationFn: (opts: { scope: string; payload: TestNodesInput }) => {
    testingScope.value = opts.scope;
    const ctrl = new AbortController();
    testAbortCtrl = ctrl;
    return apiFetch<TestNodesResult>("/api/proxies/nodes/test", {
      method: "POST",
      timeoutMs: 15 * 60_000,
      signal: ctrl.signal,
      body: opts.payload
    });
  },
  onSuccess: (res) => {
    if (isUnmounted) return;
    ui.notify(
      res.healthy > 0 ? "success" : res.tested > 0 ? "error" : "info",
      maskProxyText(res.message) || `并发测活完成：通过 ${res.healthy}/${res.tested}`,
      res.cancelled ? "已取消 " + res.cancelled + " 个，已刷新落库结果" : res.failed > 0 ? `失败 ${res.failed} 个，可在下方明细查看诊断` : undefined
    );
    return refreshOverview();
  },
  onError: (err) => {
    if (isUnmounted) return;
    if (err instanceof DOMException && err.name === "AbortError") {
      return refreshOverview();
    }
    ui.notify(
      "error",
      "批量测活失败",
      ui.privacyMask ? "批量测活失败，隐私模式下已隐藏报错明细" : (err instanceof Error ? err.message : "")
    );
    return refreshOverview();
  },
  onSettled: () => {
    testAbortCtrl = null;
    testingScope.value = null;
  }
});

const toggleRegionMutation = useMutation({
  mutationFn: (payload: { regionCode: string; enabled: boolean }) => {
    togglingRegionCodes.value.add(payload.regionCode);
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
      maskProxyText(res.message) || `地区 ${res.region_code} 已${res.enabled ? "批量启用" : "批量停用"}`,
      `共更新 ${res.updated_count} 个节点`
    );
    return refreshOverview();
  },
  onError: (err) =>
    ui.notify(
      "error",
      "按地区批量切换失败",
      ui.privacyMask ? "切换失败，隐私模式下已隐藏报错明细" : (err instanceof Error ? err.message : "")
    ),
  onSettled: (_data, _err, payload) => {
    togglingRegionCodes.value.delete(payload.regionCode);
  }
});

const toggleNodeMutation = useMutation({
  mutationFn: (node: ProxyNodeOut) =>
    apiFetch<ProxyNodeOut>(`/api/proxies/nodes/${encodeURIComponent(node.id)}`, {
      method: "PATCH",
      body: { enabled: !node.enabled }
    }),
  onSuccess: (updated) => {
    const label = updated.name ? maskAccountAlias(updated.name, ui.privacyMask) : "";
    ui.notify("info", `节点「${label}」已${updated.enabled ? "启用" : "停用"}`);
    return refreshOverview();
  },
  onError: (err, node) => {
    const label = node.name ? maskAccountAlias(node.name, ui.privacyMask) : "";
    ui.notify(
      "error",
      `节点「${label}」${node.enabled ? "停用" : "启用"}失败`,
      ui.privacyMask ? "操作失败，隐私模式下已隐藏报错明细" : (err instanceof Error ? err.message : "")
    );
  },
  onSettled: (_updated, _error, node) => {
    togglingNodeIds.value.delete(node.id);
  }
});

function syncSub(id: string): void {
  if (syncingSubIds.value.has(id)) return;
  syncingSubIds.value.add(id);
  syncSubMutation.mutate(id);
}

function toggleRegion(payload: { regionCode: string; enabled: boolean }): void {
  if (togglingRegionCodes.value.has(payload.regionCode)) return;
  togglingRegionCodes.value.add(payload.regionCode);
  toggleRegionMutation.mutate(payload);
}

function toggleNode(node: ProxyNodeOut): void {
  if (togglingNodeIds.value.has(node.id)) return;
  togglingNodeIds.value.add(node.id);
  toggleNodeMutation.mutate(node);
}

const deleteNodeMutation = useMutation({
  mutationFn: (node: ProxyNodeOut) =>
    apiFetch<SimpleDeleteOutputBody>(`/api/proxies/nodes/${encodeURIComponent(node.id)}`, { method: "DELETE" }),
  onSuccess: (res, node) => {
    pendingDeleteNode.value = null;
    ui.notify(
      "success",
      maskProxyText(res.message, [{ value: node.name, kind: "alias" }]) || "代理节点已删除"
    );
    refreshOverview();
  },
  onError: (err) =>
    ui.notify(
      "error",
      "删除节点失败",
      ui.privacyMask ? "删除失败，隐私模式下已隐藏报错明细" : (err instanceof Error ? err.message : "")
    )
});

const FAILED_BATCH_MAX_ITEMS = 2000;

// 确认框内只保留选择范围，当前测活状态由服务端在写事务中复核；超过后端单批 2000 上限时自动分批顺序提交。
function useFailedBatch(action: "disable" | "delete") {
  const verb = action === "delete" ? "清理" : "停用";
  return useMutation({
    mutationFn: async (nodes: ProxyNodeOut[]) => {
      const ids = nodes.map(node => node.id);
      let updated_count = 0;
      let skipped_count = 0;
      let lastRes: components["schemas"]["FailedNodeBatchResult"] | null = null;
      for (let i = 0; i < ids.length; i += FAILED_BATCH_MAX_ITEMS) {
        const chunk = ids.slice(i, i + FAILED_BATCH_MAX_ITEMS);
        const res = await apiFetch<components["schemas"]["FailedNodeBatchResult"]>("/api/proxies/nodes/failed", {
          method: "POST",
          body: { action, node_ids: chunk }
        });
        lastRes = res;
        updated_count += res.updated_count ?? 0;
        skipped_count += res.skipped_count ?? 0;
      }
      return {
        ...(lastRes ?? { ok: true, action, message: "" }),
        updated_count,
        skipped_count
      };
    },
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
      ui.notify(
        "error",
        `批量${verb}异常节点失败`,
        ui.privacyMask ? "操作失败，隐私模式下已隐藏报错明细" : (err instanceof Error ? err.message : "")
      );
    }
  });
}

const batchDisableFailedMutation = useFailedBatch("disable");
const batchDeleteFailedMutation = useFailedBatch("delete");

const overview = computed(() => overviewQuery.data.value);
const subscriptions = computed(() => overview.value?.subscriptions ?? []);
const regions = computed(() => overview.value?.regions ?? []);
const allNodes = computed(() => overview.value?.nodes ?? []);
const hasEnabledNodes = computed(() => allNodes.value.some(node => node.enabled));

watch(subscriptions, (list) => {
  if (activeSubFilterId.value !== "ALL" && !list.some((s) => s.id === activeSubFilterId.value)) {
    activeSubFilterId.value = "ALL";
  }
});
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
  if (!hasEnabledNodes.value || testingScope.value !== null || testMutation.isPending.value) return;
  testingScope.value = "all";
  testMutation.mutate({ scope: "all", payload: { timeout_seconds: 6 } });
}

function runTestRegion(code: string): void {
  if (testingScope.value !== null || testMutation.isPending.value) return;
  const scope = `region:${code}`;
  testingScope.value = scope;
  testMutation.mutate({ scope, payload: { region_codes: [code], timeout_seconds: 6 } });
}

function runTestNode(node: ProxyNodeOut): void {
  if (testingScope.value !== null || testMutation.isPending.value) return;
  const scope = `node:${node.id}`;
  testingScope.value = scope;
  testMutation.mutate({ scope, payload: { node_ids: [node.id], timeout_seconds: 6 } });
}

function cancelTest(): void {
  if (!testAbortCtrl) return;
  const ctrl = testAbortCtrl;
  testAbortCtrl = null;
  testingScope.value = null;
  ctrl.abort();
  if (!isUnmounted) {
    ui.notify("info", "已取消批量测活");
  }
}

onBeforeUnmount(() => {
  isUnmounted = true;
  if (testAbortCtrl) {
    testAbortCtrl.abort();
    testAbortCtrl = null;
  }
});
</script>

<template>
  <div class="proxy-page">
    <QueryErrorBanner
      v-if="overviewQuery.isError.value"
      title="代理节点池概览加载失败"
      :message="overviewQuery.error.value instanceof Error ? overviewQuery.error.value.message : undefined"
      :retrying="overviewQuery.isFetching.value"
      @retry="overviewQuery.refetch()"
    />

    <header class="proxy-header">
      <div class="proxy-title">
        <span class="title-icon"><Globe2 aria-hidden="true" /></span>
        <div>
          <h2 class="text-lg font-semibold">管理代理线路</h2>
          <div class="proxy-engine">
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
        </div>
      </div>
      <div class="proxy-actions" role="group" aria-label="代理池操作">
        <button type="button" class="nexus-btn-secondary min-h-11 sm:min-h-9" :aria-busy="overviewQuery.isFetching.value" @click="overviewQuery.refetch()">
          <RefreshCw class="h-3.5 w-3.5" :class="overviewQuery.isFetching.value ? 'animate-spin text-blue-500' : ''" />
          刷新
        </button>
        <button
          type="button"
          :disabled="testingScope !== null || !hasEnabledNodes"
          :title="!hasEnabledNodes ? '请先启用至少一个代理节点' : undefined"
          class="nexus-btn-secondary min-h-11 sm:min-h-9"
          @click="runTestAll"
        >
          <Wifi class="h-3.5 w-3.5" :class="testingScope === 'all' ? 'animate-pulse' : ''" />
          {{ testingScope === "all" ? "批量测活中..." : "一键并发测活" }}
        </button>
        <button
          v-if="testingScope !== null"
          type="button"
          class="nexus-btn-secondary min-h-11 border-rose-500/40 text-rose-600 hover:bg-rose-500/10 dark:text-rose-300 sm:min-h-9"
          @click="cancelTest"
        >
          <Square class="h-3.5 w-3.5" />
          取消测活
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
    </header>

    <ProxyOverview v-if="overview || overviewQuery.isLoading.value"
      :overview="overview" :loading="overviewQuery.isLoading.value" />

    <BeginnerTipBanner
      tip-key="proxies_pool_guide"
      title="多国代理选路技巧"
      summary="导入后自动按国家聚合 · 优先勾选带「抢卡推荐」且延迟低于 600ms 的国家"
      :tips="[
        '支持订阅链接与原始节点文本双模式，自动识别主流格式并按国旗归类。',
        '点击国家卡片可整区一键启用/停用或单区并发测活，快速剔除失效线路。'
      ]"
    />

    <div v-if="overviewQuery.isLoading.value && !overview" class="nexus-card grid gap-4 p-5"
      role="status" aria-label="正在加载订阅与节点">
      <div class="nexus-skeleton h-6 w-40 max-w-full" />
      <div class="subscription-grid">
        <div v-for="n in 2" :key="n" class="nexus-skeleton h-24" />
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
      <section v-if="subscriptions.length > 0" class="nexus-card subscriptions">
        <div class="subscription-header">
          <h2><span class="section-icon"><Link2 aria-hidden="true" /></span>代理订阅源（{{ subscriptions.length }}）</h2>
          <button type="button" class="add-more" @click="openAddSubModal">+ 继续导入</button>
        </div>

        <div class="subscription-grid">
          <div v-for="sub in subscriptions" :key="sub.id" class="subscription-card"
            :class="{ 'is-selected': activeSubFilterId === sub.id }">
            <div class="subscription-body">
              <span class="source-icon" :class="{ raw: sub.source_type !== 'url' }" aria-hidden="true">
                <component :is="sub.source_type === 'url' ? Link2 : FileText" />
              </span>
              <div class="subscription-name">
                <span class="text-sm font-semibold">{{ sub.name ? maskAccountAlias(sub.name, ui.privacyMask) : "" }}</span>
                <StatusBadge :label="sub.source_type === 'url' ? '订阅链接' : '节点文本'" tone="neutral" size="xs" />
              </div>
              <div class="subscription-meta">
                <span class="num-tabular">{{ sub.region_count }} 区 · {{ sub.node_count }} 点 · {{ sub.healthy_node_count }} 健康</span>
                <span v-if="sub.last_synced_at" class="sync-time"><CalendarClock aria-hidden="true" />同步于 {{ formatShortTime(sub.last_synced_at) }}</span>
              </div>
              <span v-if="sub.url_masked" class="source-address truncate font-mono"
                :title="maskSensitive(sub.url_masked, ui.privacyMask)">
                {{ maskSensitive(sub.url_masked, ui.privacyMask) }}
              </span>
              <div v-if="sub.last_error" class="subscription-error">
                <AlertTriangle aria-hidden="true" />
                <span>{{ ui.privacyMask ? "订阅同步异常，详情已隐藏" : sub.last_error }}</span>
              </div>
            </div>

            <div class="subscription-tools">
              <button type="button" :aria-pressed="activeSubFilterId === sub.id" @click="toggleSubFilter(sub.id)">
                <Filter aria-hidden="true" />
                {{ activeSubFilterId === sub.id ? "已筛本源" : "看节点" }}
              </button>
              <button v-if="sub.source_type === 'url'" type="button" :disabled="syncingSubIds.has(sub.id)"
                :aria-busy="syncingSubIds.has(sub.id)" @click="syncSub(sub.id)">
                <RefreshCw aria-hidden="true" :class="{ 'motion-safe:animate-spin': syncingSubIds.has(sub.id) }" />
                同步
              </button>
              <button v-else type="button" title="原地覆盖粘贴型订阅正文，保留节点编号与停用状态"
                @click="openRawSubEditor(sub)">
                <FileEdit aria-hidden="true" /> 更新正文
              </button>
              <button type="button" @click="pendingDeleteSub = sub"><Trash2 aria-hidden="true" /> 删除</button>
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
        :toggling-region-codes="togglingRegionCodes"
        :batch-busy="batchDisableFailedMutation.isPending.value || batchDeleteFailedMutation.isPending.value"
        :initial-status="initialProxyStatus"
        :initial-region="initialProxyRegion"
        @update:selected-subscription-id="(val) => (activeSubFilterId = val)"
        @test-region="runTestRegion"
        @toggle-region="toggleRegion"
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
      :description="`确定删除订阅源「${pendingDeleteSub?.name ? maskAccountAlias(pendingDeleteSub.name, ui.privacyMask) : ''}」及其关联的全部节点？`"
      confirm-label="确认删除"
      :loading="deleteSubMutation.isPending.value"
      @update:open="(v) => { if (!v) pendingDeleteSub = null; }"
      @confirm="pendingDeleteSub && deleteSubMutation.mutate(pendingDeleteSub)"
    />
    <ConfirmActionModal
      :open="pendingDeleteNode !== null"
      title="确认删除代理节点"
      :description="`确定永久删除代理节点「${pendingDeleteNode?.name ? maskAccountAlias(pendingDeleteNode.name, ui.privacyMask) : ''}」？`"
      confirm-label="确认删除"
      :loading="deleteNodeMutation.isPending.value"
      @update:open="(v) => { if (!v) pendingDeleteNode = null; }"
      @confirm="pendingDeleteNode && deleteNodeMutation.mutate(pendingDeleteNode)"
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
.proxy-page {
  container: proxy / inline-size;
  --proxy-small: calc(.75rem * var(--nexus-font-scale));
  --proxy-space: clamp(.875rem, 1.35vw, 1.25rem);
  display: grid;
  grid-template-columns: minmax(0, 1fr);
  gap: var(--nexus-section-gap);
  font-size: var(--proxy-small);
  color: var(--nexus-text);
}
.proxy-header, .proxy-title, .proxy-engine, .proxy-actions, .subscription-header, .subscription-header h2,
.subscription-name, .subscription-meta, .sync-time, .subscription-tools, .subscription-tools button {
  display: flex;
  align-items: center;
  gap: .5rem;
  min-width: 0;
}
.proxy-header, .subscription-header { justify-content: space-between; flex-wrap: wrap; }
.proxy-header, .proxy-title { gap: .75rem; }
.proxy-title > div { min-width: 0; }
.proxy-engine { margin-top: .25rem; gap: .375rem; flex-wrap: wrap; }
.proxy-engine :deep(span) { white-space: normal; overflow-wrap: anywhere; }
.title-icon, .section-icon, .source-icon {
  display: grid;
  place-items: center;
  flex: none;
  color: var(--nexus-accent);
  width: 2rem;
  height: 2rem;
  border-radius: .625rem;
  background: var(--nexus-accent-soft);
}
.title-icon {
  width: 2.875rem;
  height: 2.875rem;
  border-radius: .875rem;
  border: 1px solid rgb(var(--nexus-accent-rgb) / .16);
  background: linear-gradient(135deg, var(--nexus-surface), var(--nexus-accent-soft));
  box-shadow: var(--nexus-shadow-card);
}
.title-icon svg { width: 1.4rem; height: 1.4rem; }
.section-icon svg, .source-icon svg { width: 1.125rem; height: 1.125rem; }
.proxy-actions { flex-wrap: wrap; }
.proxy-actions button { min-height: max(2.25rem, var(--nexus-control-size)); }
.proxy-actions button > svg { width: 1rem; height: 1rem; flex: none; }
.proxy-actions button:nth-child(2) svg { color: var(--nexus-positive); }
.proxy-actions .nexus-btn-primary { box-shadow: var(--nexus-shadow-glow); }
.subscriptions { padding: var(--proxy-space); }
.subscription-header { margin-bottom: .875rem; }
.subscription-header h2 { font-size: calc(1rem * var(--nexus-font-scale)); font-weight: 650; }
.add-more { color: var(--nexus-accent); font-weight: 600; min-height: 2.25rem; padding-inline: .6rem; border-radius: var(--nexus-control-radius); }
.add-more:hover { background: var(--nexus-accent-soft); }
.subscription-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(min(100%, 29rem), 1fr));
  gap: .75rem;
}
.subscription-card {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  min-width: 0;
  gap: .75rem;
  padding: .8125rem;
  border: 1px solid var(--nexus-border);
  border-radius: .875rem;
  background: linear-gradient(115deg, rgb(var(--nexus-accent-rgb) / .035), transparent 65%);
}
.subscription-card.is-selected {
  border-color: rgb(var(--nexus-accent-rgb) / .55);
  background: var(--nexus-accent-soft);
}
.subscription-body {
  display: grid;
  gap: .375rem .75rem;
  grid-template-columns: auto minmax(0,1fr);
  min-width: 0;
  flex: 1 1 15rem;
  overflow-wrap: anywhere;
}
.source-icon { grid-row: 1 / 3; width: 2.375rem; height: 2.375rem; }
.source-icon.raw { @apply bg-teal-500/10 text-teal-700 dark:text-teal-300; }
.subscription-name, .subscription-meta { flex-wrap: wrap; row-gap: .25rem; }
.subscription-meta { color: var(--nexus-secondary); }
.sync-time { color: var(--nexus-muted); gap: .25rem; }
.sync-time svg { width: 1em; height: 1em; }
.source-address, .subscription-error { grid-column: 1 / -1; }
.source-address { color: var(--nexus-muted); }
.subscription-error { @apply flex items-start gap-1.5 rounded-lg bg-rose-500/10 px-2 py-1.5 text-rose-700 dark:text-rose-300; }
.subscription-error svg { width: 1.15em; height: 1.15em; flex: none; margin-top: .125rem; }
.subscription-tools { gap: .25rem; flex: 1 0 auto; max-width: 100%; flex-wrap: wrap; justify-content: flex-end; }
.subscription-tools button {
  min-height: 2.25rem;
  padding: .375rem .55rem;
  gap: .375rem;
  border-radius: var(--nexus-control-radius);
  justify-content: center;
  font-weight: 550;
  color: var(--nexus-secondary);
}
.subscription-tools button:nth-child(2), .subscription-tools [aria-pressed="true"] {
  background: var(--nexus-accent-soft);
  color: var(--nexus-accent);
}
.subscription-tools button:disabled { opacity: .55; cursor: not-allowed; }
.subscription-tools button:last-child { @apply text-rose-700 hover:bg-rose-500/10 dark:text-rose-300; }
.subscription-tools button:not(:last-child):enabled:hover { color: var(--nexus-accent); background: var(--nexus-elevated); }
.subscription-tools svg { width: 1.16em; height: 1.16em; flex: none; }
@container proxy (max-width: 55rem) {
  .proxy-actions { width: 100%; }
  .proxy-actions button { flex: auto; }
}
@container proxy (max-width: 34rem) {
  .proxy-actions { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .proxy-actions button { min-width: 0; padding-inline: .25rem; }
  .title-icon { width: 2.5rem; height: 2.5rem; }
  .subscription-tools { width: 100%; display: grid; grid-template-columns: 1fr 1.25fr 1fr; padding-top: .5rem; border-top: 1px solid var(--nexus-border); }
  .subscription-tools button { padding-inline: .15rem; }
  .subscription-body { column-gap: .5rem; }
  .source-icon { width: 1.875rem; height: 1.875rem; }
}
@container proxy (max-width: 20rem) {
  .subscription-tools svg { display: none; }
  .subscription-tools button { text-wrap: balance; }
}
@media (max-width: 639px), (pointer: coarse) {
  .add-more, .proxy-actions button, .subscription-tools button { min-height: 2.75rem; }
}
</style>
