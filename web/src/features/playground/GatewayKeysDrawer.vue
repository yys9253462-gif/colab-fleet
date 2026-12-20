<script setup lang="ts">
import "./gatewayDialogs.css";
import { deploymentListQuery } from "@/shared/api/deploymentList";
// 统一网关密钥企业级细粒度策略治理抽屉（新建/在线编辑、有效期与临期倒计时、模型白名单多选、MCP 读写分级与 24 小时用量统计）
import { computed, ref, watch } from "vue";
import { useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import {
  Activity,
  Edit3,
  KeyRound,
  Power,
  RefreshCw,
  RotateCcw,
  ShieldAlert,
  Trash2
} from "lucide-vue-next";
import { ApiError, apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatCompactNumber, formatLatencyMs, formatShortTime } from "@/shared/utils/format";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import CopyButton from "@/shared/components/CopyButton.vue";
import ConfirmActionModal from "@/shared/components/ConfirmActionModal.vue";
import GatewayRequestsTab from "./GatewayRequestsTab.vue";
import GatewayKeyPolicyForm from "./GatewayKeyPolicyForm.vue";
import { useGatewayKeyEditor, type PolicyGatewayKey } from "./useGatewayKeyEditor";
import { gatewayKeyPath, normalizeAllowedModels, resolveKeyLifecycle, scopeShortLabel, type PolicyGatewayKeyLike } from "./gatewayKeyPolicy";

type GatewayKeyCreateResult = components["schemas"]["GatewayKeyCreateResult"];
// 兼容后端扩展只读字段：普通密钥是否仍被活跃模型部署引用（契约文件集成后统一生成）
type GatewayKeyWithActiveRef = PolicyGatewayKey & {
  referenced_by_active_deployment?: boolean;
};
type GatewayKeyList = { items: GatewayKeyWithActiveRef[] | null; total: number };
type CleanDisabledKeysResult = {
  ok: boolean;
  deleted_count: number;
  skipped_active_count?: number;
  message: string;
};
type GatewayUsageStats = components["schemas"]["GatewayUsageStats"];

interface StatusBreakdownResponse {
  total_requests: number;
  status_2xx: number;
  status_429: number;
  status_4xx: number;
  status_5xx: number;
  status_other: number;
}

interface ModelMetricItem {
  model: string;
  protocol: string;
  total_requests: number;
  success_requests: number;
  error_requests: number;
  success_rate: number;
  avg_latency_ms: number;
  prompt_tokens: number;
  completion_tokens: number;
}

const props = defineProps<{
  open: boolean;
}>();

const emit = defineEmits<{
  (e: "update:open", value: boolean): void;
  (e: "invalidate-key", key: PolicyGatewayKey): void;
  (e: "use-key", rawKey: string): void;
}>();

const ui = useUiStore();
const queryClient = useQueryClient();

const drawerTab = ref<"keys" | "requests">("keys");
const deleteTarget = ref<PolicyGatewayKey | null>(null);
const unpinTarget = ref<PolicyGatewayKey | null>(null);
const rotateTarget = ref<PolicyGatewayKey | null>(null);
const cleanDisabledOpen = ref(false);
const renewingKeyIds = ref<Set<string>>(new Set());
const togglingKeyIds = ref<Set<string>>(new Set());

const keysQuery = useQuery({
  queryKey: ["gateway-keys"],
  staleTime: 0,
  queryFn: ({ signal }) => apiFetch<GatewayKeyList>("/api/gateway/keys", { signal }),
  enabled: computed(() => props.open)
});

const deploymentsQuery = useQuery({
  ...deploymentListQuery({ status: "active", limit: 200 }),
  enabled: computed(() => props.open)
});

const statsQuery = useQuery({
  queryKey: ["gateway-stats-24h"],
  queryFn: () => apiFetch<GatewayUsageStats>("/api/gateway/stats?hours=24"),
  enabled: computed(() => props.open)
});

const breakdownQuery = useQuery({
  queryKey: ["gateway-status-breakdown-24h"],
  queryFn: () => apiFetch<StatusBreakdownResponse>("/api/gateway/status-breakdown?hours=24"),
  enabled: computed(() => props.open),
  retry: false
});

const metricsQuery = useQuery({
  queryKey: ["gateway-models-metrics-24h"],
  queryFn: () => apiFetch<{ items: ModelMetricItem[] | null; total: number }>("/api/gateway/models/metrics?hours=24&limit=8"),
  enabled: computed(() => props.open),
  retry: false
});

const keys = computed<GatewayKeyWithActiveRef[]>(() => keysQuery.data.value?.items || []);
const activeDeploymentKeyIds = computed(() => {
  const ids = new Set<string>();
  for (const dep of deploymentsQuery.data.value?.items || []) {
    const st = (dep.status || "").toLowerCase();
    if (st === "stopped" || st === "failed" || st === "error") continue;
    const keyId = dep.gateway_access?.api_key_id;
    if (keyId) ids.add(keyId);
  }
  return ids;
});
function isReferencedByActiveDeployment(k: GatewayKeyWithActiveRef): boolean {
  return Boolean(k.referenced_by_active_deployment || k.has_active_deployments || activeDeploymentKeyIds.value.has(k.id));
}
const purgeableKeys = computed(() =>
  keys.value.filter((k) => !k.enabled && !k.fixed_model && !isReferencedByActiveDeployment(k))
);
const skippedActiveDisabledCount = computed(() =>
  keys.value.filter((k) => !k.enabled && !k.fixed_model && isReferencedByActiveDeployment(k)).length
);
const disabledKeysCount = computed(() => purgeableKeys.value.length);
const stats = computed(() => statsQuery.data.value || null);
const breakdown = computed(() => breakdownQuery.data.value || null);
const modelMetrics = computed(() => metricsQuery.data.value?.items || []);

// 从活跃部署提取可供白名单一键勾选的在线模型名（去重）
const onlineModelChoices = computed<string[]>(() => {
  const list = (deploymentsQuery.data.value?.items || [])
    .filter((d) => {
      const st = (d.status || "").toLowerCase();
      return st !== "stopped" && st !== "failed" && st !== "error" && Boolean(d.model_name?.trim());
    })
    .map((d) => d.model_name.trim());
  return normalizeAllowedModels(list);
});

const editor = useGatewayKeyEditor(() => props.open, () => keys.value.length);
const { editingKey, latestIssuedKey, policyFormExpanded, startEditKey, resetCreateForm } = editor;

const successRate = computed(() => {
  if (!stats.value || stats.value.total_requests <= 0) return "--";
  return `${((stats.value.success_requests / stats.value.total_requests) * 100).toFixed(1)}%`;
});

const statusSegments = computed(() => {
  const b = breakdown.value;
  if (!b || b.total_requests <= 0) return [];
  const total = b.total_requests;
  return [
    { key: "2xx", label: "2xx 正常", count: b.status_2xx, pct: (b.status_2xx / total) * 100, cls: "bg-emerald-500" },
    { key: "429", label: "429 限流", count: b.status_429, pct: (b.status_429 / total) * 100, cls: "bg-amber-400" },
    { key: "4xx", label: "4xx 异常", count: b.status_4xx, pct: (b.status_4xx / total) * 100, cls: "bg-orange-500" },
    { key: "5xx", label: "5xx 失败", count: b.status_5xx + b.status_other, pct: ((b.status_5xx + b.status_other) / total) * 100, cls: "bg-rose-500" }
  ].filter((s) => s.count > 0);
});

function retireKey(key: PolicyGatewayKey) {
  emit("invalidate-key", key);
  if (latestIssuedKey.value?.key.id === key.id) latestIssuedKey.value = null;
}

// 列表刷新后，旧签发结果和编辑框都不能继续显示已失效的明文。
watch(keys, (current, previous) => {
  const byId = new Map(current.map(k => [k.id, k]));
  for (const before of previous) {
    if (before.raw_key && before.raw_key !== byId.get(before.id)?.raw_key) emit("invalidate-key", before);
  }
  const issued = latestIssuedKey.value;
  if (issued && byId.get(issued.key.id)?.raw_key !== issued.raw_key) latestIssuedKey.value = null;
  const editing = editingKey.value;
  if (!editing) return;
  const next = byId.get(editing.id);
  if (!next || next.fixed_model !== editing.fixed_model || next.fixed_mode !== editing.fixed_mode ||
      next.key_version !== editing.key_version || next.key_prefix !== editing.key_prefix) {
    resetCreateForm();
    ui.notify("info", "密钥已变化，请重新选择要编辑的密钥");
  } else if (next.raw_key !== editing.raw_key) {
    editingKey.value = { ...editing, raw_key: next.raw_key };
  }
});

function refreshKeys(clearInactiveDeployments = false, updated?: PolicyGatewayKey, removedId?: string) {
  const lists = { queryKey: ["recipe-deployments"] };
  void queryClient.cancelQueries({ queryKey: ["gateway-keys"] });
  // 先用写入回执更新明文和版本，列表请求失败时也不能把已经吊销的旧值留给复制按钮。
  if (updated || removedId) {
    queryClient.setQueryData<GatewayKeyList>(["gateway-keys"], old => {
      if (!old?.items) return old;
      const items = updated ? old.items.map(k => k.id === updated.id ? updated : k) : old.items.filter(k => k.id !== removedId);
      return { ...old, items, total: old.total - (old.items.length - items.length) };
    });
  }
  void queryClient.cancelQueries(lists);
  if (clearInactiveDeployments) {
    queryClient.removeQueries({ ...lists, type: "inactive" });
  }
  void queryClient.invalidateQueries(lists);
  void queryClient.invalidateQueries({ queryKey: ["gateway-keys"] });
}

function handleKeyError(err: Error, title: string) {
  if (err instanceof ApiError && err.status === 409) {
    refreshKeys(true);
    ui.notify("info", "密钥设置已变化，请核对后重新确认", err.message);
    return;
  }
  ui.notify("error", title, err.message);
}

const quickRenewMutation = useMutation({
  mutationFn: (k: PolicyGatewayKey) => {
    renewingKeyIds.value.add(k.id);
    const nextIso = new Date(Date.now() + 30 * 24 * 3600 * 1000).toISOString();
    return apiFetch<PolicyGatewayKey>(gatewayKeyPath(k), {
      method: "PATCH",
      body: { expires_at: nextIso }
    });
  },
  onSuccess: (updated) => {
    ui.notify("success", `密钥「${updated.name}」已续期 30 天${updated.enabled ? "" : "，仍保持停用"}`);
    refreshKeys(!!updated.fixed_mode, updated);
  },
  onError: (err) => {
    handleKeyError(err, "一键续期失败");
  },
  onSettled: (_data, _err, k) => {
    renewingKeyIds.value.delete(k.id);
  }
});

function handleQuickRenew(k: PolicyGatewayKey): void {
  if (renewingKeyIds.value.has(k.id)) return;
  renewingKeyIds.value.add(k.id);
  quickRenewMutation.mutate(k);
}

const toggleMutation = useMutation({
  mutationFn: (k: PolicyGatewayKey) => {
    togglingKeyIds.value.add(k.id);
    return apiFetch<PolicyGatewayKey>(gatewayKeyPath(k), {
      method: "PATCH",
      body: { enabled: !k.enabled }
    });
  },
  onSuccess: (updated, old) => {
    if (!updated.enabled) retireKey(old);
    ui.notify("success", `密钥「${updated.name}」已${updated.enabled ? "启用" : "停用"}`);
    refreshKeys(!!updated.fixed_mode, updated);
  },
  onError: (err) => {
    handleKeyError(err, "切换密钥状态失败");
  },
  onSettled: (_data, _err, k) => {
    togglingKeyIds.value.delete(k.id);
  }
});

function handleToggleKey(k: PolicyGatewayKey): void {
  if (togglingKeyIds.value.has(k.id)) return;
  togglingKeyIds.value.add(k.id);
  toggleMutation.mutate(k);
}

const rotateMutation = useMutation({
  mutationFn: (k: PolicyGatewayKey) =>
    apiFetch<GatewayKeyCreateResult>(gatewayKeyPath(k, true), {
      method: "POST"
    }),
  onSuccess: (res, old) => {
    retireKey(old);
    rotateTarget.value = null;
    latestIssuedKey.value = res;
    policyFormExpanded.value = true;
    ui.notify("success", `密钥「${res.key.name}」已完成原地轮换`, "旧密钥立即失效，请复制上方新明文");
    refreshKeys(!!old.fixed_mode, { ...res.key, raw_key: res.raw_key });
  },
  onError: (err) => {
    rotateTarget.value = null;
    handleKeyError(err, "轮换密钥失败");
  }
});

interface CleanDisabledSnapshot {
  skippedCount: number;
  purgeable: GatewayKeyWithActiveRef[];
}

let pendingCleanSnapshot: CleanDisabledSnapshot = { skippedCount: 0, purgeable: [] };

const cleanDisabledMutation = useMutation({
  mutationFn: (snapshot?: CleanDisabledSnapshot) => {
    pendingCleanSnapshot = snapshot ?? {
      skippedCount: skippedActiveDisabledCount.value,
      purgeable: [...purgeableKeys.value]
    };
    return apiFetch<CleanDisabledKeysResult>("/api/gateway/keys/disabled", {
      method: "DELETE"
    });
  },
  onSuccess: (res, snapshot) => {
    const captured = snapshot ?? pendingCleanSnapshot;
    const deleted = Number(res.deleted_count ?? 0);
    const backendSkipped = res.skipped_active_count;
    const skipped =
      typeof backendSkipped === "number" && Number.isFinite(backendSkipped)
        ? Math.max(0, Math.floor(backendSkipped))
        : captured.skippedCount;
    if (deleted > 0) {
      captured.purgeable.forEach(retireKey);
    }
    cleanDisabledOpen.value = false;
    if (deleted === 0 && skipped > 0) {
      ui.notify(
        "info",
        "暂无可清理的已停用密钥",
        `已跳过 ${skipped} 条仍被在线部署引用的已停用密钥，请先在「在线模型」停服或重签后再清理。`
      );
    } else if (skipped > 0) {
      const rawMsg = (res.message || "").trim();
      const title = /跳过|在线部署/.test(rawMsg)
        ? `已安全清理 ${deleted} 条已停用网关密钥`
        : (rawMsg || `已清理 ${deleted} 条已停用密钥`);
      ui.notify(
        "info",
        title,
        `另有 ${skipped} 条仍被在线部署引用已跳过保留。`
      );
    } else {
      ui.notify("success", res.message || `已清理 ${deleted} 条已停用密钥`);
    }
    refreshKeys();
  },
  onError: (err) => {
    ui.notify("error", "清理停用密钥失败", err instanceof Error ? err.message : undefined);
  }
});

function handleConfirmCleanDisabled(): void {
  cleanDisabledMutation.mutate({
    skippedCount: skippedActiveDisabledCount.value,
    purgeable: [...purgeableKeys.value]
  });
}

const resetBreakersMutation = useMutation({
  mutationFn: () =>
    apiFetch<{ ok: boolean; cleared_count: number; message: string }>("/api/gateway/circuit-breakers/reset", {
      method: "POST",
      body: {}
    }),
  onSuccess: (res) => {
    ui.notify("success", res.message || `已复位 ${res.cleared_count} 个熔断节点`);
    void queryClient.invalidateQueries({ queryKey: ["gateway-stats-24h"] });
  },
  onError: (err) => {
    ui.notify("error", "复位熔断器失败", err instanceof Error ? err.message : undefined);
  }
});

function requestDelete(k: PolicyGatewayKey) {
  if (k.fixed_model && k.enabled) {
    ui.notify("info", "请先停用固定密钥", "停用会立即撤销访问。没有活跃部署时，可单独吊销并解除固定。");
    return;
  }
  deleteTarget.value = k;
}

function fixedKeyLabel(k: PolicyGatewayKey) {
  const mode = k.fixed_mode === "simulation" ? "演练" : "真实";
  if (k.fixed_model && k.has_active_deployments === false) {
    return `固定于 ${k.fixed_model}，当前无部署（${mode}）`;
  }
  return k.fixed_model ? `固定密钥 · ${mode} · ${k.fixed_model}` : `独立密钥 · 仅限${mode} · ${k.allowed_models?.[0] || ""}`;
}

const unpinMutation = useMutation({
  mutationFn: (key: PolicyGatewayKey) =>
    apiFetch<PolicyGatewayKey>(gatewayKeyPath(key), {
      method: "PATCH",
      body: { unpin: true, enabled: false }
    }),
  onSuccess: (updated, previous) => {
    retireKey(previous);
    unpinTarget.value = null;
    refreshKeys(true, updated);
    ui.notify("success", "已解除固定并停用密钥", "下次部署该模型时将使用独立密钥。");
  },
  onError: (err) => {
    unpinTarget.value = null;
    handleKeyError(err, "解除固定失败");
  }
});

const deleteMutation = useMutation({
  mutationFn: (key: PolicyGatewayKey) =>
    apiFetch<{ message: string }>(gatewayKeyPath(key), {
      method: "DELETE"
    }),
  onSuccess: (res, old) => {
    const id = old.id;
    retireKey(old);
    if (editingKey.value?.id === id) {
      resetCreateForm();
    }
    if (deleteTarget.value?.id === id) {
      deleteTarget.value = null;
    }
    ui.notify("success", res.message || "密钥已永久吊销删除");
    refreshKeys(true, undefined, id);
  },
  onError: (err) => {
    deleteTarget.value = null;
    handleKeyError(err, "吊销密钥失败");
  }
});

const isRefreshingAll = computed(
  () =>
    keysQuery.isFetching.value ||
    statsQuery.isFetching.value ||
    breakdownQuery.isFetching.value ||
    metricsQuery.isFetching.value
);

function refreshDrawerStats(): void {
  void Promise.all([
    keysQuery.refetch(),
    deploymentsQuery.refetch(),
    statsQuery.refetch(),
    breakdownQuery.refetch(),
    metricsQuery.refetch()
  ]);
}

function applyIssuedKey(): void {
  const issued = latestIssuedKey.value;
  if (!issued?.raw_key) return;
  const key = issued.key as PolicyGatewayKeyLike;
  if (key.enabled === false || keyLifecycle(key).kind === "expired") {
    ui.notify("info", "该密钥当前不可直接调用", "请先启用或续期后再填入试验场");
    return;
  }
  emit("use-key", issued.raw_key);
  emit("update:open", false);
}

function applyExistingKey(rawKey: string, keyName: string): void {
  if (!rawKey) return;
  emit("use-key", rawKey);
  ui.notify("success", `已将密钥「${keyName}」填入试验场`);
  emit("update:open", false);
}

function keyLifecycle(k: PolicyGatewayKeyLike) {
  return resolveKeyLifecycle(k);
}
</script>

<template>
  <ModalDialog
    :open="open"
    title="统一网关密钥策略治理与调用统计"
    subtitle="支持有效期控制、模型白名单、智能体读写分权与热改策略，密钥静态加密存档支持后台随时查看复制"
    size="xl"
    @update:open="emit('update:open', $event)"
  >
    <template #icon>
      <span class="playground-dialog-mark keys"><KeyRound aria-hidden="true" /></span>
    </template>

    <div class="gateway-access space-y-4 pb-5 text-xs">
      <!-- 抽屉页签切换 -->
      <div class="flex flex-wrap items-center justify-between gap-2">
        <div class="gateway-dialog-tabs" role="group" aria-label="网关管理视图">
          <button
            type="button"
            :aria-pressed="drawerTab === 'keys'"
            @click="drawerTab = 'keys'"
          >
            <KeyRound class="h-3.5 w-3.5" />
            密钥策略与用量统计
          </button>
          <button
            type="button"
            :aria-pressed="drawerTab === 'requests'"
            @click="drawerTab = 'requests'"
          >
            <Activity class="h-3.5 w-3.5" />
            调用明细流水
          </button>
        </div>

        <div class="flex flex-wrap items-center gap-1.5">
          <button
            v-if="drawerTab === 'keys' && disabledKeysCount > 0"
            type="button"
            class="nexus-btn-secondary min-h-[36px] py-1.5 text-amber-700 hover:border-amber-500/40 dark:text-amber-300 sm:min-h-0"
            @click="cleanDisabledOpen = true"
          >
            <Trash2 class="h-3.5 w-3.5" />
            清理已停用密钥（{{ disabledKeysCount }}）
          </button>
          <button
            v-if="drawerTab === 'keys'"
            type="button"
            class="nexus-btn-secondary min-h-[36px] py-1.5 sm:min-h-0"
            title="刷新密钥列表与近 24 小时调用统计"
            @click="refreshDrawerStats"
          >
            <RefreshCw class="h-3.5 w-3.5" :class="isRefreshingAll ? 'animate-spin text-sky-500' : ''" />
            刷新数据
          </button>
        </div>
      </div>

      <GatewayRequestsTab
        v-if="drawerTab === 'requests'"
        :enabled="open && drawerTab === 'requests'"
        :keys="keys"
      />

      <div v-else class="space-y-4">
        <!-- 近 24 小时统计概览（手机端紧凑 2×2 条带省出首屏空间，平板及桌面展开四列） -->
        <div v-if="stats" class="key-summary grid grid-cols-2 gap-2 sm:grid-cols-4 sm:gap-3">
          <div class="rounded-xl border border-nexus-border bg-nexus-elevated p-2.5 sm:p-3">
            <div class="text-[11px] text-nexus-muted">近 24 小时总调用</div>
            <div class="mt-0.5 flex items-baseline gap-1.5 sm:mt-1 sm:block">
              <div class="font-mono text-base font-semibold text-nexus-text tabular-nums sm:text-lg">{{ stats.total_requests }}</div>
              <div class="text-[10px] text-nexus-muted tabular-nums sm:text-[11px]">成功率 {{ successRate }}</div>
            </div>
          </div>
          <div class="rounded-xl border border-nexus-border bg-nexus-elevated p-2.5 sm:p-3">
            <div class="text-[11px] text-nexus-muted">平均响应延迟</div>
            <div class="mt-0.5 flex items-baseline gap-1.5 sm:mt-1 sm:block">
              <div class="font-mono text-base font-semibold text-nexus-text tabular-nums sm:text-lg">
                {{ formatLatencyMs(stats.avg_latency_ms) }}
              </div>
              <div class="hidden text-[11px] text-nexus-muted tabular-nums sm:block">限流 429 命中 {{ stats.rate_limited_requests }} 次</div>
            </div>
          </div>
          <div class="rounded-xl border border-nexus-border bg-nexus-elevated p-2.5 sm:p-3">
            <div class="text-[11px] text-nexus-muted">累计词元消耗</div>
            <div class="mt-0.5 font-mono text-base font-semibold text-sky-600 tabular-nums dark:text-sky-400 sm:mt-1 sm:text-lg">
              {{ formatCompactNumber(stats.total_prompt_tokens + stats.total_completion_tokens) }}
            </div>
            <div class="hidden text-[11px] text-nexus-muted tabular-nums sm:block">
              入 {{ formatCompactNumber(stats.total_prompt_tokens) }} · 出 {{ formatCompactNumber(stats.total_completion_tokens) }}
            </div>
          </div>
          <div class="rounded-xl border border-nexus-border bg-nexus-elevated p-2.5 sm:p-3">
            <div class="flex items-center justify-between text-[11px] text-nexus-muted">
              <span>熔断节点数</span>
              <button
                v-if="(stats.open_circuit_node_ids?.length || 0) > 0"
                type="button"
                :disabled="resetBreakersMutation.isPending.value"
                class="inline-flex min-h-[28px] items-center gap-0.5 rounded-md border border-rose-500/40 bg-rose-500/12 px-2 py-0.5 text-[10px] font-medium text-rose-600 hover:bg-rose-500/20 dark:text-rose-300"
                @click="resetBreakersMutation.mutate()"
              >
                <RotateCcw class="h-2.5 w-2.5" />
                复位
              </button>
            </div>
            <div class="mt-0.5 flex items-center gap-1.5 font-mono text-base font-semibold tabular-nums sm:mt-1 sm:text-lg">
              <ShieldAlert v-if="(stats.open_circuit_node_ids?.length || 0) > 0" class="h-4 w-4 text-rose-500" />
              <span>{{ stats.open_circuit_node_ids?.length || 0 }}</span>
            </div>
            <div class="hidden text-[11px] text-nexus-muted sm:block">单模型内部 500 绝不误拉黑整卡</div>
          </div>
        </div>

        <!-- 近 24 小时状态码分布彩条 -->
        <div v-if="statusSegments.length > 0" class="space-y-1.5 rounded-xl border border-nexus-border bg-nexus-elevated/60 p-3">
          <div class="flex flex-wrap items-center justify-between gap-2 text-[11px]">
            <span class="font-medium text-nexus-text">近 24 小时状态码健康分布</span>
            <div class="flex flex-wrap items-center gap-3 text-nexus-muted">
              <span v-for="seg in statusSegments" :key="seg.key" class="inline-flex items-center gap-1 font-mono tabular-nums">
                <span class="h-2 w-2 rounded-full" :class="seg.cls" />
                {{ seg.label }} {{ seg.count }}
              </span>
            </div>
          </div>
          <div class="flex h-2 w-full overflow-hidden rounded-full bg-nexus-surface">
            <div
              v-for="seg in statusSegments"
              :key="seg.key"
              :style="{ width: `${Math.max(2, seg.pct)}%` }"
              :class="seg.cls"
              :title="`${seg.label}：${seg.count} 次（${seg.pct.toFixed(1)}%）`"
            />
          </div>
        </div>

        <GatewayKeyPolicyForm
          :editor="editor"
          :online-model-choices="onlineModelChoices"
          @apply-issued="applyIssuedKey"
        />

        <!-- 按模型近 24 小时指标快览 -->
        <div v-if="modelMetrics.length > 0" class="overflow-x-auto rounded-xl border border-nexus-border">
          <div class="border-b border-nexus-border bg-nexus-elevated px-3 py-2 text-[11px] font-semibold text-nexus-text">
            近 24 小时高频调用模型指标
          </div>
          <table class="w-full text-left text-[11px]">
            <thead class="border-b border-nexus-border/70 bg-nexus-elevated/40 text-nexus-muted">
              <tr>
                <th class="px-3 py-1.5 font-medium">模型标识</th>
                <th class="px-3 py-1.5 text-right font-medium">请求数</th>
                <th class="px-3 py-1.5 text-right font-medium">成功率</th>
                <th class="px-3 py-1.5 text-right font-medium">平均延迟</th>
                <th class="px-3 py-1.5 text-right font-medium">累计词元</th>
              </tr>
            </thead>
            <tbody class="divide-y divide-nexus-border/60">
              <tr v-for="m in modelMetrics" :key="`${m.model}-${m.protocol}`">
                <td class="max-w-[220px] truncate px-3 py-1.5 font-mono text-nexus-text" :title="m.model">{{ m.model }}</td>
                <td class="px-3 py-1.5 text-right font-mono tabular-nums">{{ m.total_requests }}</td>
                <td class="px-3 py-1.5 text-right font-mono tabular-nums"
                    :class="m.success_rate >= 95 ? 'text-emerald-600 dark:text-emerald-400' : m.success_rate >= 80 ? 'text-amber-600 dark:text-amber-400' : 'text-rose-600 dark:text-rose-400'">
                  {{ m.success_rate.toFixed(1) }}%
                </td>
                <td class="px-3 py-1.5 text-right font-mono tabular-nums text-nexus-muted">{{ formatLatencyMs(m.avg_latency_ms) }}</td>
                <td class="px-3 py-1.5 text-right font-mono tabular-nums text-nexus-muted">
                  {{ formatCompactNumber(m.prompt_tokens + m.completion_tokens) }}
                </td>
              </tr>
            </tbody>
          </table>
        </div>

        <!-- 已有密钥治理列表：移动端零横滚指尖卡片（md:hidden）+ 平板桌面高清表格（hidden md:block） -->
        <div class="space-y-2.5 md:hidden">
          <div
            v-if="keys.length === 0"
            class="rounded-xl border border-nexus-border bg-nexus-elevated/40 px-3 py-8 text-center text-nexus-muted"
          >
            尚未签发统一网关密钥，请在上方签发一把新密钥即可接入试验场与外部软件。
          </div>
          <article
            v-for="k in keys"
            :key="`card-${k.id}`"
            class="space-y-2.5 rounded-xl border border-nexus-border bg-nexus-surface p-3"
            :class="editingKey?.id === k.id ? 'border-sky-500/50 bg-sky-500/5' : ''"
          >
            <div class="flex items-start justify-between gap-2">
              <div class="min-w-0 flex-1">
                <div class="truncate font-semibold text-nexus-text">{{ k.name }}</div>
                <div class="mt-0.5 text-[11px] text-nexus-muted tabular-nums">
                  限速 <span class="font-mono">{{ k.rate_limit_rpm }}</span> 次/分
                </div>
              </div>
              <div class="flex shrink-0 items-center gap-1.5">
                <StatusBadge :tone="keyLifecycle(k).tone" :label="keyLifecycle(k).label" size="xs" />
                <button
                  v-if="keyLifecycle(k).kind === 'expired' || keyLifecycle(k).kind === 'expiring'"
                  type="button"
                  :disabled="renewingKeyIds.has(k.id)"
                  class="inline-flex min-h-[32px] items-center rounded-md border border-amber-500/45 bg-amber-500/12 px-2 py-1 text-[10px] font-medium text-amber-700 hover:bg-amber-500/20 disabled:opacity-50 dark:text-amber-300"
                  @click="handleQuickRenew(k)"
                >
                  {{ renewingKeyIds.has(k.id) ? "续期中" : "续 30 天" }}
                </button>
              </div>
            </div>

            <p v-if="k.fixed_mode" class="break-all text-[11px] font-medium text-indigo-700 dark:text-indigo-300">
              {{ fixedKeyLabel(k) }}
            </p>
            <button
              v-if="k.fixed_model && k.has_active_deployments === false"
              type="button"
              :disabled="unpinMutation.isPending.value || !k.key_version"
              class="mt-1 inline-flex min-h-8 items-center gap-1 rounded-lg border border-amber-500/35 bg-amber-500/10 px-2 text-xs font-medium text-amber-800 transition hover:bg-amber-500/20 disabled:opacity-50 dark:text-amber-300"
              @click="unpinTarget = k"
            >
              <Power class="h-3 w-3" aria-hidden="true" />
              解除固定并停用
            </button>
            <!-- 移动端密钥明文/前缀直显与一键复制/填入试验场 -->
            <div class="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-nexus-border/80 bg-nexus-elevated/60 px-2.5 py-1.5">
              <span
                class="min-w-0 flex-1 break-all font-mono text-[11px]"
                :class="k.raw_key ? 'font-medium text-nexus-text' : 'text-nexus-muted'"
              >
                {{ ui.privacyMask ? '••••••••' : k.raw_key || (k.fixed_mode ? k.key_prefix : `${k.key_prefix}（旧密钥，可轮换升级明文）`) }}
              </span>
              <div v-if="k.raw_key" class="flex shrink-0 items-center gap-1.5">
                <CopyButton :text="k.raw_key" label="复制" toast-target="网关接口密钥" size="xs" />
                <button
                  v-if="k.enabled && keyLifecycle(k).kind !== 'expired'"
                  type="button"
                  class="inline-flex min-h-[30px] items-center rounded-md border border-emerald-500/40 bg-emerald-500/12 px-2 py-0.5 text-[10px] font-semibold text-emerald-700 hover:bg-emerald-500/20 dark:text-emerald-300"
                  @click="applyExistingKey(k.raw_key, k.name)"
                >
                  填入试验场
                </button>
              </div>
            </div>

            <div class="flex flex-wrap items-center gap-1">
              <template v-if="k.scopes && k.scopes.length > 0">
                <span
                  v-for="sc in k.scopes"
                  :key="sc"
                  class="rounded px-1.5 py-0.5 text-[10px]"
                  :class="
                    sc === 'mcp'
                      ? 'bg-amber-500/15 font-medium text-amber-700 dark:text-amber-300'
                      : sc === 'mcp_read'
                      ? 'bg-emerald-500/15 font-medium text-emerald-700 dark:text-emerald-300'
                      : 'bg-nexus-elevated text-nexus-muted'
                  "
                >
                  {{ scopeShortLabel(sc) }}
                </span>
              </template>
              <span
                v-if="k.allowed_models && k.allowed_models.length > 0"
                class="rounded border border-indigo-500/35 bg-indigo-500/10 px-1.5 py-0.5 font-mono text-[10px] text-indigo-700 dark:text-indigo-300"
              >
                限 {{ k.allowed_models.length }} 款模型
              </span>
              <span v-else class="rounded bg-nexus-elevated/70 px-1.5 py-0.5 text-[10px] text-nexus-muted">
                全模型
              </span>
            </div>

            <div class="flex flex-wrap items-center justify-between gap-1 text-[10px] text-nexus-muted tabular-nums">
              <span>{{ keyLifecycle(k).detail }}</span>
              <span class="font-mono">{{ k.last_used_at ? `调用 ${formatShortTime(k.last_used_at)}` : "尚未调用" }}</span>
            </div>

            <div class="flex items-center justify-between gap-2 border-t border-nexus-border/70 pt-2">
              <div class="flex items-center gap-1.5">
                <button
                  type="button"
                  class="inline-flex min-h-[36px] items-center gap-1 rounded-lg border border-nexus-border bg-nexus-elevated px-2.5 py-1 text-[11px] text-nexus-text hover:border-sky-500/45"
                  @click="startEditKey(k)"
                >
                  <Edit3 class="h-3.5 w-3.5 text-sky-500" />
                  编辑
                </button>
                <button
                  type="button"
                  class="inline-flex min-h-[36px] items-center gap-1 rounded-lg border border-nexus-border bg-nexus-elevated px-2.5 py-1 text-[11px] text-nexus-text hover:border-amber-500/45 disabled:opacity-50"
                  :disabled="!k.enabled || !!k.fixed_mode && keyLifecycle(k).kind === 'expired'"
                  @click="rotateTarget = k"
                >
                  <RefreshCw class="h-3.5 w-3.5 text-amber-500" />
                  轮换
                </button>
                <button
                  type="button"
                  :disabled="togglingKeyIds.has(k.id)"
                  class="inline-flex min-h-[36px] items-center gap-1 rounded-lg border border-nexus-border bg-nexus-elevated px-2.5 py-1 text-[11px] text-nexus-text hover:border-sky-500/45 disabled:opacity-50"
                  @click="handleToggleKey(k)"
                >
                  <Power class="h-3.5 w-3.5" />
                  {{ togglingKeyIds.has(k.id) ? "处理中" : k.enabled ? "停用" : "启用" }}
                </button>
              </div>
              <button
                type="button"
                class="inline-flex min-h-[36px] items-center gap-1 rounded-lg border border-rose-500/35 bg-rose-500/10 px-2.5 py-1 text-[11px] font-medium text-rose-600 hover:bg-rose-500/20 dark:text-rose-400"
                @click="requestDelete(k)"
              >
                <Trash2 class="h-3.5 w-3.5" />
                吊销
              </button>
            </div>
          </article>
        </div>

        <div class="hidden overflow-x-auto rounded-xl border border-nexus-border md:block">
          <table class="w-full min-w-[680px] text-left text-xs">
            <thead class="border-b border-nexus-border bg-nexus-elevated text-nexus-muted">
              <tr>
                <th class="px-3 py-2.5 font-medium">备注名称 / 策略范围</th>
                <th class="px-3 py-2.5 font-medium">接口密钥（明文 / 前缀）</th>
                <th class="px-3 py-2.5 font-medium">限速 / 生命周期</th>
                <th class="px-3 py-2.5 font-medium">最近调用 / 创建</th>
                <th class="px-3 py-2.5 text-right font-medium">操作</th>
              </tr>
            </thead>
            <tbody>
              <tr
                v-for="k in keys"
                :key="k.id"
                class="border-b border-nexus-border last:border-none"
                :class="editingKey?.id === k.id ? 'bg-sky-500/8' : ''"
              >
                <td class="px-3 py-2.5">
                  <div class="font-medium text-nexus-text">{{ k.name }}</div>
                  <div v-if="k.fixed_mode" class="mt-1 max-w-[260px] break-all text-[11px] font-medium text-indigo-700 dark:text-indigo-300">
                    {{ fixedKeyLabel(k) }}
                  </div>
                  <button
                    v-if="k.fixed_model && k.has_active_deployments === false"
                    type="button"
                    :disabled="unpinMutation.isPending.value || !k.key_version"
                    class="mt-1 inline-flex min-h-8 items-center gap-1 rounded-lg border border-amber-500/35 bg-amber-500/10 px-2 text-xs font-medium text-amber-800 transition hover:bg-amber-500/20 disabled:opacity-50 dark:text-amber-300"
                    @click="unpinTarget = k"
                  >
                    <Power class="h-3 w-3" aria-hidden="true" />
                    解除固定并停用
                  </button>
                  <div class="mt-1 flex flex-wrap items-center gap-1">
                    <template v-if="k.scopes && k.scopes.length > 0">
                      <span
                        v-for="sc in k.scopes.slice(0, 4)"
                        :key="sc"
                        class="rounded px-1.5 py-0.5 text-[10px]"
                        :class="
                          sc === 'mcp'
                            ? 'bg-amber-500/15 font-medium text-amber-700 dark:text-amber-300'
                            : sc === 'mcp_read'
                            ? 'bg-emerald-500/15 font-medium text-emerald-700 dark:text-emerald-300'
                            : 'bg-nexus-elevated text-nexus-muted'
                        "
                      >
                        {{ scopeShortLabel(sc) }}
                      </span>
                      <span
                        v-if="k.scopes.length > 4"
                        :title="`完整作用域：${k.scopes.map(scopeShortLabel).join(' / ')}`"
                        class="rounded bg-sky-500/10 px-1.5 py-0.5 font-mono text-[10px] tabular-nums text-sky-600 dark:text-sky-400"
                      >
                        +{{ k.scopes.length - 4 }}
                      </span>
                    </template>
                    <span
                      v-if="k.allowed_models && k.allowed_models.length > 0"
                      :title="`模型白名单：${k.allowed_models.join('、')}`"
                      class="rounded border border-indigo-500/35 bg-indigo-500/10 px-1.5 py-0.5 font-mono text-[10px] text-indigo-700 dark:text-indigo-300"
                    >
                      限 {{ k.allowed_models.length }} 款模型
                    </span>
                    <span
                      v-else
                      class="rounded bg-nexus-elevated/70 px-1.5 py-0.5 text-[10px] text-nexus-muted"
                    >
                      全模型
                    </span>
                  </div>
                </td>
                <td class="px-3 py-2.5">
                  <div v-if="k.raw_key" class="flex max-w-[260px] flex-col gap-1">
                    <div class="flex items-center gap-1.5">
                      <span
                        class="min-w-0 flex-1 truncate font-mono text-[11px] font-medium text-nexus-text tabular-nums"
                        :title="ui.privacyMask ? undefined : k.raw_key"
                      >
                        {{ ui.privacyMask ? '••••••••' : k.raw_key }}
                      </span>
                      <CopyButton :text="k.raw_key" toast-target="网关接口密钥" size="xs" />
                    </div>
                    <div v-if="k.enabled && keyLifecycle(k).kind !== 'expired'">
                      <button
                        type="button"
                        class="inline-flex items-center rounded border border-emerald-500/35 bg-emerald-500/10 px-1.5 py-0.5 text-[10px] font-medium text-emerald-700 transition hover:bg-emerald-500/20 dark:text-emerald-300"
                        @click="applyExistingKey(k.raw_key, k.name)"
                      >
                        一键填入试验场
                      </button>
                    </div>
                  </div>
                  <div v-else class="whitespace-nowrap font-mono text-[11px] text-nexus-muted tabular-nums">
                    <div>{{ ui.privacyMask ? '••••••••' : k.key_prefix }}</div>
                    <div v-if="!k.fixed_mode" class="text-[10px] opacity-75">旧密钥 · 轮换后直显明文</div>
                  </div>
                </td>
                <td class="px-3 py-2.5">
                  <div class="flex flex-wrap items-center gap-1.5">
                    <span class="whitespace-nowrap font-mono text-[11px] text-nexus-muted tabular-nums">{{ k.rate_limit_rpm }} 次/分</span>
                    <StatusBadge
                      :tone="keyLifecycle(k).tone"
                      :label="keyLifecycle(k).label"
                      size="xs"
                    />
                    <button
                      v-if="keyLifecycle(k).kind === 'expired' || keyLifecycle(k).kind === 'expiring'"
                      type="button"
                      :disabled="renewingKeyIds.has(k.id)"
                      title="一键续期 30 天"
                      class="inline-flex min-h-[28px] items-center rounded-md border border-amber-500/45 bg-amber-500/12 px-2 py-0.5 text-[10px] font-medium text-amber-700 hover:bg-amber-500/20 disabled:opacity-50 dark:text-amber-300"
                      @click="handleQuickRenew(k)"
                    >
                      {{ renewingKeyIds.has(k.id) ? "续期中..." : "续 30 天" }}
                    </button>
                  </div>
                  <div class="mt-0.5 text-[10px] text-nexus-muted tabular-nums">
                    {{ keyLifecycle(k).detail }}
                  </div>
                </td>
                <td class="whitespace-nowrap px-3 py-2.5 font-mono text-[11px] text-nexus-muted tabular-nums">
                  <div>{{ k.last_used_at ? `调用 ${formatShortTime(k.last_used_at)}` : "尚未调用" }}</div>
                  <div class="text-[10px] opacity-75">建于 {{ formatShortTime(k.created_at) }}</div>
                </td>
                <td class="whitespace-nowrap px-3 py-2.5 text-right">
                  <div class="inline-flex items-center gap-1.5">
                    <button
                      type="button"
                      class="inline-flex min-h-[32px] min-w-[32px] items-center justify-center rounded-lg border border-nexus-border bg-nexus-elevated p-1.5 text-nexus-muted hover:border-sky-500/45 hover:text-sky-600 dark:hover:text-sky-400"
                      title="在线编辑备注、限速、有效期、作用域与模型白名单"
                      @click="startEditKey(k)"
                    >
                      <Edit3 class="h-3.5 w-3.5" />
                    </button>
                    <button
                      type="button"
                      class="inline-flex min-h-[32px] min-w-[32px] items-center justify-center rounded-lg border border-nexus-border bg-nexus-elevated p-1.5 text-nexus-muted hover:text-amber-600 disabled:opacity-50"
                      title="原地轮换新密钥（旧密钥立即失效）"
                      :disabled="!k.enabled || !!k.fixed_mode && keyLifecycle(k).kind === 'expired'"
                      @click="rotateTarget = k"
                    >
                      <RefreshCw class="h-3.5 w-3.5" />
                    </button>
                    <button
                      type="button"
                      :disabled="togglingKeyIds.has(k.id)"
                      class="inline-flex min-h-[32px] min-w-[32px] items-center justify-center rounded-lg border border-nexus-border bg-nexus-elevated p-1.5 text-nexus-muted hover:text-sky-500 disabled:opacity-50"
                      :title="k.enabled ? '停用密钥' : '启用密钥'"
                      @click="handleToggleKey(k)"
                    >
                      <Power class="h-3.5 w-3.5" />
                    </button>
                    <button
                      type="button"
                      class="ml-0.5 inline-flex min-h-[32px] min-w-[32px] items-center justify-center rounded-lg border border-rose-500/30 bg-rose-500/10 p-1.5 text-rose-600 hover:bg-rose-500/20 dark:text-rose-400"
                      title="永久吊销删除"
                      @click="requestDelete(k)"
                    >
                      <Trash2 class="h-3.5 w-3.5" />
                    </button>
                  </div>
                </td>
              </tr>
              <tr v-if="keys.length === 0">
                <td colspan="5" class="px-3 py-8 text-center text-nexus-muted">
                  尚未签发统一网关密钥，请在上方签发一把新密钥即可接入试验场与外部软件。
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>
    </div>

    <ConfirmActionModal
      :open="Boolean(unpinTarget)"
      title="确认解除固定并停用"
      :description="`将解除「${unpinTarget?.fixed_model || ''}」的固定密钥，并立即停用这把密钥。保留密钥记录，下次部署不再复用。`"
      tone="danger"
      confirm-label="确认解除并停用"
      :loading="unpinMutation.isPending.value"
      @update:open="(v) => { if (!v) unpinTarget = null; }"
      @confirm="() => { if (unpinTarget) unpinMutation.mutate(unpinTarget); }"
    />
    <ConfirmActionModal
      :open="Boolean(rotateTarget)"
      title="确认原地轮换网关密钥"
      :description="rotateTarget?.fixed_model
        ? `「${rotateTarget.fixed_model}」的所有关联显卡将同步换用新密钥，此后部署也会复用。旧密钥立即失效，请同步更新外部客户端。`
        : rotateTarget?.fixed_mode
        ? '本次仅轮换当前独立密钥。旧密钥立即失效，新密钥保留原运行模式和模型限制。'
        : `即将为「${rotateTarget?.name || ''}」生成新明文密钥并保留原有作用域、白名单、有效期与限速配置，旧密钥将立即失效。`"
      tone="warning"
      confirm-label="确认轮换"
      :loading="rotateMutation.isPending.value"
      @update:open="(v) => { if (!v) rotateTarget = null; }"
      @confirm="() => { if (rotateTarget) rotateMutation.mutate(rotateTarget); }"
    />

    <ConfirmActionModal
      :open="cleanDisabledOpen"
      title="一键清理已停用密钥"
      :description="skippedActiveDisabledCount > 0
        ? `将永久删除 ${disabledKeysCount} 条未被引用的已停用普通密钥。另有 ${skippedActiveDisabledCount} 条仍被在线部署引用的已停用密钥、所有固定密钥和启用中的密钥都会保留。`
        : `将永久删除 ${disabledKeysCount} 条已停用的普通密钥。所有固定密钥、启用中的密钥以及仍被在线部署引用的密钥都会保留。`"
      tone="warning"
      confirm-label="确认清理"
      :loading="cleanDisabledMutation.isPending.value"
      @update:open="(v) => { cleanDisabledOpen = v; }"
      @confirm="handleConfirmCleanDisabled"
    />

    <ConfirmActionModal
      :open="Boolean(deleteTarget)"
      title="确认永久吊销网关密钥"
      :description="deleteTarget?.fixed_model
        ? `将永久删除「${fixedKeyLabel(deleteTarget)}」并解除固定，未来部署不再复用。有活跃部署时，请先在「在线模型」中关闭「固定密钥」。`
        : `即将永久吊销密钥「${deleteTarget?.name || ''}」（${ui.privacyMask ? '••••••••' : deleteTarget?.key_prefix || ''}），使用该密钥的所有外部软件将立即失去访问权限。`"
      tone="danger"
      :confirm-label="deleteTarget?.fixed_model ? '删除并解除固定' : '永久吊销'"
      :loading="deleteMutation.isPending.value"
      @update:open="(v) => { if (!v) deleteTarget = null; }"
      @confirm="() => { if (deleteTarget) deleteMutation.mutate(deleteTarget); }"
    />
  </ModalDialog>
</template>
