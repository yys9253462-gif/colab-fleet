<script setup lang="ts">
// 统一网关密钥企业级细粒度策略治理抽屉（新建/在线编辑、有效期与临期倒计时、模型白名单多选、MCP 读写分级与 24 小时用量统计）
import { computed, reactive, ref, watch } from "vue";
import { useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import {
  Activity,
  CalendarClock,
  ChevronDown,
  ChevronUp,
  Edit3,
  KeyRound,
  Layers,
  Plus,
  Power,
  RefreshCw,
  RotateCcw,
  ShieldAlert,
  ShieldCheck,
  Trash2,
  X
} from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatCompactNumber, formatLatencyMs, formatShortTime } from "@/shared/utils/format";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import CopyButton from "@/shared/components/CopyButton.vue";
import ConfirmActionModal from "@/shared/components/ConfirmActionModal.vue";
import GatewayRequestsTab from "./GatewayRequestsTab.vue";
import {
  computeExpiryIso,
  EXPIRY_PRESETS,
  normalizeAllowedModels,
  resolveKeyLifecycle,
  SCOPE_SCENARIO_PRESETS,
  scopeShortLabel,
  STANDARD_SCOPES,
  toggleScopeWithMcpRule,
  toLocalDatetimeInput,
  type ExpiryPreset,
  type PolicyGatewayKeyLike
} from "./gatewayKeyPolicy";

type GatewayKey = components["schemas"]["GatewayKey"];
type GatewayKeyCreateResult = components["schemas"]["GatewayKeyCreateResult"];
type GatewayUsageStats = components["schemas"]["GatewayUsageStats"];
type RecipeDeploymentOut = components["schemas"]["RecipeDeploymentOut"];

type PolicyGatewayKey = GatewayKey & {
  allowed_models?: string[] | null;
  expires_at?: string | null;
  is_expired?: boolean;
};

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
  (e: "use-key", rawKey: string): void;
}>();

const ui = useUiStore();
const queryClient = useQueryClient();

const drawerTab = ref<"keys" | "requests">("keys");
const policyFormExpanded = ref(true);
const editingKey = ref<PolicyGatewayKey | null>(null);
const formError = ref("");
const customModelInput = ref("");

const form = reactive({
  name: "",
  rate_limit_rpm: 60,
  scopes: ["chat", "messages", "images", "videos", "audio", "embeddings", "mcp_read"] as string[],
  expiryPreset: "never" as ExpiryPreset,
  customExpiryLocal: "",
  restrictModels: false,
  allowedModels: [] as string[]
});

const latestIssuedKey = ref<GatewayKeyCreateResult | null>(null);
const deleteTarget = ref<PolicyGatewayKey | null>(null);
const rotateTarget = ref<PolicyGatewayKey | null>(null);
const cleanDisabledOpen = ref(false);
const renewingKeyId = ref("");

const keysQuery = useQuery({
  queryKey: ["gateway-keys"],
  queryFn: () => apiFetch<{ items: PolicyGatewayKey[] | null; total: number }>("/api/gateway/keys"),
  enabled: computed(() => props.open)
});

const deploymentsQuery = useQuery({
  queryKey: ["recipe-deployments"],
  queryFn: () => apiFetch<{ items: RecipeDeploymentOut[] | null; total: number }>("/api/recipes/deployments"),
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

const keys = computed<PolicyGatewayKey[]>(() => keysQuery.data.value?.items || []);
const disabledKeysCount = computed(() => keys.value.filter((k) => !k.enabled).length);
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

const isEditMode = computed(() => Boolean(editingKey.value));
const hasScopeSelected = computed(() => form.scopes.length > 0);
const hasMcpRead = computed(() => form.scopes.includes("mcp_read"));
const hasMcpFull = computed(() => form.scopes.includes("mcp"));

const expiryPreviewText = computed(() => {
  if (form.expiryPreset === "never") return "长期有效（永不过期）";
  const iso = computeExpiryIso(form.expiryPreset, form.customExpiryLocal);
  if (!iso) return "请选择晚于当前时刻的有效到期时间";
  return `将于 ${formatShortTime(iso)} 自动失效`;
});

// 已有 >= 2 把密钥且刚打开抽屉时默认折叠新建区，释放首屏空间给密钥治理列表
watch(
  () => [props.open, keys.value.length] as const,
  ([isOpen, count], prev) => {
    if (isOpen && (!prev || !prev[0])) {
      editingKey.value = null;
      formError.value = "";
      policyFormExpanded.value = count < 2;
    }
  },
  { immediate: true }
);

function resetCreateForm(): void {
  editingKey.value = null;
  form.name = "";
  form.rate_limit_rpm = 60;
  form.scopes = ["chat", "messages", "images", "videos", "audio", "embeddings", "mcp_read"];
  form.expiryPreset = "never";
  form.customExpiryLocal = "";
  form.restrictModels = false;
  form.allowedModels = [];
  customModelInput.value = "";
  formError.value = "";
}

function startEditKey(k: PolicyGatewayKey): void {
  editingKey.value = k;
  policyFormExpanded.value = true;
  formError.value = "";
  form.name = k.name;
  form.rate_limit_rpm = k.rate_limit_rpm || 60;
  form.scopes = Array.isArray(k.scopes) && k.scopes.length > 0 ? [...k.scopes] : ["chat"];
  if (k.expires_at) {
    form.expiryPreset = "custom";
    form.customExpiryLocal = toLocalDatetimeInput(k.expires_at);
  } else {
    form.expiryPreset = "never";
    form.customExpiryLocal = "";
  }
  const existingModels = normalizeAllowedModels(k.allowed_models || []);
  form.restrictModels = existingModels.length > 0;
  form.allowedModels = existingModels;
  customModelInput.value = "";
}

function cancelEdit(): void {
  resetCreateForm();
  if (keys.value.length >= 2) {
    policyFormExpanded.value = false;
  }
}

function toggleScope(val: string): void {
  formError.value = "";
  form.scopes = toggleScopeWithMcpRule(form.scopes, val);
}

function applyScopePreset(scopes: readonly string[]): void {
  formError.value = "";
  form.scopes = [...scopes];
}

function toggleAllowedModel(model: string): void {
  const clean = model.trim();
  if (!clean) return;
  if (form.allowedModels.some((m) => m.toLowerCase() === clean.toLowerCase())) {
    form.allowedModels = form.allowedModels.filter((m) => m.toLowerCase() !== clean.toLowerCase());
  } else {
    form.allowedModels = normalizeAllowedModels([...form.allowedModels, clean]);
  }
}

function addCustomAllowedModel(): void {
  const raw = customModelInput.value.trim();
  if (!raw) return;
  const parts = raw.split(/[,，\s]+/).map((s) => s.trim()).filter(Boolean);
  form.allowedModels = normalizeAllowedModels([...form.allowedModels, ...parts]);
  customModelInput.value = "";
}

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

const createMutation = useMutation({
  mutationFn: (payload: {
    name: string;
    rate_limit_rpm: number;
    scopes: string[];
    expires_at?: string;
    allowed_models?: string[];
  }) =>
    apiFetch<GatewayKeyCreateResult>("/api/gateway/keys", {
      method: "POST",
      body: payload
    }),
  onSuccess: (res) => {
    latestIssuedKey.value = res;
    resetCreateForm();
    policyFormExpanded.value = true;
    ui.notify("success", `新网关密钥「${res.key.name}」已签发`, "明文仅本次可见，请立即复制或填入试验场");
    void queryClient.invalidateQueries({ queryKey: ["gateway-keys"] });
  },
  onError: (err) => {
    formError.value = err instanceof Error ? err.message : "签发密钥失败";
  }
});

const patchPolicyMutation = useMutation({
  mutationFn: (payload: {
    id: string;
    body: {
      name: string;
      rate_limit_rpm: number;
      scopes: string[];
      expires_at: string;
      allowed_models: string[];
    };
  }) =>
    apiFetch<PolicyGatewayKey>(`/api/gateway/keys/${encodeURIComponent(payload.id)}`, {
      method: "PATCH",
      body: payload.body
    }),
  onSuccess: (updated) => {
    ui.notify("success", `密钥「${updated.name}」策略已热更新`, "新权限与限速已实时生效，无需更换密钥明文");
    cancelEdit();
    void queryClient.invalidateQueries({ queryKey: ["gateway-keys"] });
  },
  onError: (err) => {
    formError.value = err instanceof Error ? err.message : "保存密钥策略失败";
  }
});

function handlePolicySubmit(): void {
  formError.value = "";
  if (form.scopes.length === 0) {
    formError.value = "请至少勾选 1 项授权作用域（禁止空作用域提交）";
    return;
  }
  const cleanModels = form.restrictModels ? normalizeAllowedModels(form.allowedModels) : [];
  if (form.restrictModels && cleanModels.length === 0) {
    formError.value = "已启用模型白名单模式，请至少选择或输入 1 款允许调用的模型，或切回「不限模型」";
    return;
  }
  const expiresIso = computeExpiryIso(form.expiryPreset, form.customExpiryLocal);
  if (expiresIso === null) {
    formError.value = "自定义过期时间无效或早于当前时刻，请重新选择";
    return;
  }
  const cleanName = form.name.trim() || "试验场与外部客户端密钥";
  const rpm = Math.max(1, Math.min(10000, Math.round(Number(form.rate_limit_rpm) || 60)));

  if (editingKey.value) {
    patchPolicyMutation.mutate({
      id: editingKey.value.id,
      body: {
        name: cleanName,
        rate_limit_rpm: rpm,
        scopes: [...form.scopes],
        expires_at: expiresIso,
        allowed_models: cleanModels
      }
    });
  } else {
    createMutation.mutate({
      name: cleanName,
      rate_limit_rpm: rpm,
      scopes: [...form.scopes],
      ...(expiresIso ? { expires_at: expiresIso } : {}),
      ...(cleanModels.length > 0 ? { allowed_models: cleanModels } : {})
    });
  }
}

const quickRenewMutation = useMutation({
  mutationFn: (k: PolicyGatewayKey) => {
    renewingKeyId.value = k.id;
    const nextIso = new Date(Date.now() + 30 * 24 * 3600 * 1000).toISOString();
    return apiFetch<PolicyGatewayKey>(`/api/gateway/keys/${encodeURIComponent(k.id)}`, {
      method: "PATCH",
      body: { expires_at: nextIso, enabled: true }
    });
  },
  onSuccess: (updated) => {
    ui.notify("success", `密钥「${updated.name}」已续期 30 天并恢复可用`);
    void queryClient.invalidateQueries({ queryKey: ["gateway-keys"] });
  },
  onError: (err) => {
    ui.notify("error", "一键续期失败", err instanceof Error ? err.message : undefined);
  },
  onSettled: () => {
    renewingKeyId.value = "";
  }
});

const toggleMutation = useMutation({
  mutationFn: (k: PolicyGatewayKey) =>
    apiFetch<PolicyGatewayKey>(`/api/gateway/keys/${encodeURIComponent(k.id)}`, {
      method: "PATCH",
      body: { enabled: !k.enabled }
    }),
  onSuccess: (updated) => {
    ui.notify("success", `密钥「${updated.name}」已${updated.enabled ? "启用" : "停用"}`);
    void queryClient.invalidateQueries({ queryKey: ["gateway-keys"] });
  },
  onError: (err) => {
    ui.notify("error", "切换密钥状态失败", err instanceof Error ? err.message : undefined);
  }
});

const rotateMutation = useMutation({
  mutationFn: (k: PolicyGatewayKey) =>
    apiFetch<GatewayKeyCreateResult>(`/api/gateway/keys/${encodeURIComponent(k.id)}/rotate`, {
      method: "POST"
    }),
  onSuccess: (res) => {
    rotateTarget.value = null;
    latestIssuedKey.value = res;
    policyFormExpanded.value = true;
    ui.notify("success", `密钥「${res.key.name}」已完成原地轮换`, "旧密钥立即失效，请复制上方新明文");
    void queryClient.invalidateQueries({ queryKey: ["gateway-keys"] });
  },
  onError: (err) => {
    ui.notify("error", "轮换密钥失败", err instanceof Error ? err.message : undefined);
  }
});

const cleanDisabledMutation = useMutation({
  mutationFn: () =>
    apiFetch<{ ok: boolean; deleted_count: number; message: string }>("/api/gateway/keys/disabled", {
      method: "DELETE"
    }),
  onSuccess: (res) => {
    cleanDisabledOpen.value = false;
    ui.notify("success", res.message || `已清理 ${res.deleted_count} 条已停用密钥`);
    void queryClient.invalidateQueries({ queryKey: ["gateway-keys"] });
  },
  onError: (err) => {
    ui.notify("error", "清理停用密钥失败", err instanceof Error ? err.message : undefined);
  }
});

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

const deleteMutation = useMutation({
  mutationFn: (id: string) =>
    apiFetch<{ message: string }>(`/api/gateway/keys/${encodeURIComponent(id)}`, {
      method: "DELETE"
    }),
  onSuccess: (res) => {
    if (editingKey.value && deleteTarget.value && editingKey.value.id === deleteTarget.value.id) {
      resetCreateForm();
    }
    deleteTarget.value = null;
    ui.notify("success", res.message || "密钥已永久吊销删除");
    void queryClient.invalidateQueries({ queryKey: ["gateway-keys"] });
  },
  onError: (err) => {
    ui.notify("error", "吊销密钥失败", err instanceof Error ? err.message : undefined);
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
  if (!latestIssuedKey.value?.raw_key) return;
  emit("use-key", latestIssuedKey.value.raw_key);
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
      <KeyRound class="h-4 w-4 text-amber-500" />
    </template>

    <div class="space-y-4 pb-5 text-xs">
      <!-- 抽屉页签切换 -->
      <div class="flex flex-wrap items-center justify-between gap-2">
        <div class="inline-flex max-w-full flex-nowrap overflow-x-auto rounded-xl border border-nexus-border bg-nexus-elevated p-1">
          <button
            type="button"
            class="inline-flex min-h-[36px] shrink-0 items-center gap-1.5 whitespace-nowrap rounded-lg px-3 py-1.5 font-medium transition sm:min-h-0"
            :class="drawerTab === 'keys' ? 'bg-nexus-surface text-sky-600 shadow-sm dark:text-sky-400' : 'text-nexus-muted hover:text-nexus-text'"
            @click="drawerTab = 'keys'"
          >
            <KeyRound class="h-3.5 w-3.5" />
            密钥策略与用量统计
          </button>
          <button
            type="button"
            class="inline-flex min-h-[36px] shrink-0 items-center gap-1.5 whitespace-nowrap rounded-lg px-3 py-1.5 font-medium transition sm:min-h-0"
            :class="drawerTab === 'requests' ? 'bg-nexus-surface text-sky-600 shadow-sm dark:text-sky-400' : 'text-nexus-muted hover:text-nexus-text'"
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
        <div v-if="stats" class="grid grid-cols-2 gap-2 sm:grid-cols-4 sm:gap-3">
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

        <!-- 新建 / 在线编辑统一策略面板（多密钥时可折叠释放首屏空间） -->
        <div
          class="rounded-xl border transition"
          :class="
            isEditMode
              ? 'border-sky-500/50 bg-sky-500/5'
              : 'border-nexus-border bg-nexus-elevated'
          "
        >
          <div class="flex flex-wrap items-center justify-between gap-2 px-4 py-3">
            <div class="flex items-center gap-2 font-semibold text-nexus-text">
              <Edit3 v-if="isEditMode" class="h-3.5 w-3.5 text-sky-500" />
              <Plus v-else class="h-3.5 w-3.5 text-sky-500" />
              <span>{{ isEditMode ? `正在编辑密钥策略 · ${editingKey?.name}` : "签发新统一网关接口密钥" }}</span>
              <span
                v-if="isEditMode && editingKey"
                class="max-w-[260px] truncate rounded bg-nexus-surface px-1.5 py-0.5 font-mono text-[10px] font-normal text-nexus-muted tabular-nums"
                :title="editingKey.raw_key || editingKey.key_prefix"
              >
                {{ editingKey.raw_key || editingKey.key_prefix }}
              </span>
            </div>
            <div class="flex items-center gap-1.5">
              <button
                v-if="isEditMode"
                type="button"
                class="nexus-btn-secondary min-h-[34px] px-2.5 py-1 text-[11px] sm:min-h-0"
                @click="cancelEdit"
              >
                取消编辑
              </button>
              <button
                v-else
                type="button"
                class="inline-flex min-h-[34px] items-center gap-1 rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 text-[11px] font-medium text-nexus-text hover:border-sky-500/40 sm:min-h-0"
                @click="policyFormExpanded = !policyFormExpanded"
              >
                <ChevronUp v-if="policyFormExpanded" class="h-3.5 w-3.5" />
                <ChevronDown v-else class="h-3.5 w-3.5" />
                {{ policyFormExpanded ? "收起签发面板" : "展开签发新密钥" }}
              </button>
            </div>
          </div>

          <form
            v-if="policyFormExpanded"
            class="space-y-3.5 border-t border-nexus-border/70 px-3.5 py-3.5 sm:px-4"
            @submit.prevent="handlePolicySubmit"
          >
            <!-- 第一步：基本名称与每分钟限速（主提交按钮自然置于策略区正下方，告别手机端填完折返上滑） -->
            <div class="grid grid-cols-1 gap-3 sm:grid-cols-12">
              <label class="space-y-1 sm:col-span-7">
                <span class="text-[11px] text-nexus-muted">密钥备注名称</span>
                <input
                  v-model="form.name"
                  type="text"
                  maxlength="80"
                  placeholder="如 Cherry Studio 主力密钥"
                  class="nexus-input bg-nexus-surface"
                />
              </label>
              <label class="space-y-1 sm:col-span-5">
                <span class="text-[11px] text-nexus-muted">每分钟限速上限</span>
                <div class="relative flex items-center">
                  <input
                    v-model.number="form.rate_limit_rpm"
                    type="number"
                    min="1"
                    max="10000"
                    aria-label="每分钟限速上限（次/分）"
                    class="nexus-input bg-nexus-surface pr-14 font-mono tabular-nums"
                  />
                  <span class="pointer-events-none absolute right-3 text-[11px] font-medium text-nexus-muted">次/分</span>
                </div>
              </label>
            </div>

            <!-- 第二步：授权作用域与智能体读写分权 -->
            <div class="space-y-2 rounded-xl border border-nexus-border/80 bg-nexus-surface/65 p-3">
              <div class="flex flex-wrap items-center justify-between gap-2">
                <span class="font-medium text-nexus-text">授权作用域（至少选 1 项）</span>
                <div class="flex flex-wrap items-center gap-1.5">
                  <span class="text-[10px] text-nexus-muted">场景快选：</span>
                  <button
                    v-for="preset in SCOPE_SCENARIO_PRESETS"
                    :key="preset.key"
                    type="button"
                    :title="preset.hint"
                    class="inline-flex min-h-[32px] items-center rounded-md border border-nexus-border bg-nexus-elevated px-2.5 py-1 text-[11px] text-nexus-muted transition hover:border-sky-500/45 hover:text-sky-600 dark:hover:text-sky-300 sm:min-h-[28px] sm:px-2 sm:py-0.5 sm:text-[10px]"
                    @click="applyScopePreset(preset.scopes)"
                  >
                    {{ preset.label }}
                  </button>
                </div>
              </div>

              <div class="flex flex-wrap items-center gap-1.5">
                <button
                  v-for="sc in STANDARD_SCOPES"
                  :key="sc.value"
                  type="button"
                  class="min-h-[36px] rounded-lg border px-2.5 py-1 text-[11px] font-medium transition sm:min-h-[30px]"
                  :class="
                    form.scopes.includes(sc.value)
                      ? 'border-sky-500 bg-sky-500/15 text-sky-700 dark:text-sky-300'
                      : 'border-nexus-border bg-nexus-surface text-nexus-muted hover:text-nexus-text'
                  "
                  @click="toggleScope(sc.value)"
                >
                  {{ sc.label }}
                </button>

                <span class="mx-0.5 hidden h-4 w-px bg-nexus-border sm:inline-block" aria-hidden="true" />

                <!-- MCP 智能体读写分权互斥双胶囊 -->
                <button
                  type="button"
                  title="允许调用 6 项只读查询工具（概览/账号/节点/模型/配方/账单），禁止远端执行与释放显卡"
                  class="inline-flex min-h-[36px] items-center gap-1 rounded-lg border px-2.5 py-1 text-[11px] font-medium transition sm:min-h-[30px]"
                  :class="
                    hasMcpRead
                      ? 'border-emerald-500/60 bg-emerald-500/15 text-emerald-700 dark:text-emerald-300'
                      : 'border-nexus-border bg-nexus-surface text-nexus-muted hover:text-nexus-text'
                  "
                  @click="toggleScope('mcp_read')"
                >
                  <ShieldCheck class="h-3 w-3" />
                  智能体只读（推荐）
                </button>
                <button
                  type="button"
                  title="开放全部 11 项智能体工具，包含远端代码执行、抢卡、部署与释放节点，请谨慎授予"
                  class="inline-flex min-h-[36px] items-center gap-1 rounded-lg border px-2.5 py-1 text-[11px] font-medium transition sm:min-h-[30px]"
                  :class="
                    hasMcpFull
                      ? 'border-amber-500/65 bg-amber-500/15 text-amber-800 dark:text-amber-300'
                      : 'border-nexus-border bg-nexus-surface text-nexus-muted hover:text-nexus-text'
                  "
                  @click="toggleScope('mcp')"
                >
                  <ShieldAlert class="h-3 w-3" />
                  智能体全权（含执行/停卡）
                </button>
              </div>
              <p v-if="!hasScopeSelected" class="text-[11px] font-medium text-rose-600 dark:text-rose-400">
                请至少勾选 1 项授权作用域；系统已禁止空选默认全开以防误授权。
              </p>
            </div>

            <!-- 第三步：有效期与模型白名单双栏治理 -->
            <div class="grid grid-cols-1 gap-3 lg:grid-cols-2">
              <!-- 有效期设置 -->
              <div class="space-y-2 rounded-xl border border-nexus-border/80 bg-nexus-surface/65 p-3">
                <div class="flex items-center justify-between gap-2">
                  <span class="inline-flex items-center gap-1 font-medium text-nexus-text">
                    <CalendarClock class="h-3.5 w-3.5 text-sky-500" />
                    有效期策略
                  </span>
                  <span class="font-mono text-[10px] text-nexus-muted tabular-nums">{{ expiryPreviewText }}</span>
                </div>
                <div class="flex flex-wrap gap-1.5">
                  <button
                    v-for="ep in EXPIRY_PRESETS"
                    :key="ep.key"
                    type="button"
                    :title="ep.hint"
                    class="min-h-[36px] rounded-lg border px-2.5 py-1 text-[11px] font-medium transition sm:min-h-[30px] sm:px-2"
                    :class="
                      form.expiryPreset === ep.key
                        ? 'border-sky-500 bg-sky-500/15 text-sky-700 dark:text-sky-300'
                        : 'border-nexus-border bg-nexus-surface text-nexus-muted hover:text-nexus-text'
                    "
                    @click="form.expiryPreset = ep.key"
                  >
                    {{ ep.label }}
                  </button>
                </div>
                <input
                  v-if="form.expiryPreset === 'custom'"
                  v-model="form.customExpiryLocal"
                  type="datetime-local"
                  aria-label="自定义密钥到期时间"
                  class="nexus-input bg-nexus-surface py-1.5 font-mono text-[11px] tabular-nums"
                />
              </div>

              <!-- 模型白名单限制 -->
              <div class="space-y-2 rounded-xl border border-nexus-border/80 bg-nexus-surface/65 p-3">
                <div class="flex flex-wrap items-center justify-between gap-2">
                  <span class="inline-flex items-center gap-1 font-medium text-nexus-text">
                    <Layers class="h-3.5 w-3.5 text-indigo-500" />
                    模型调用白名单
                  </span>
                  <div class="inline-flex rounded-lg border border-nexus-border bg-nexus-elevated p-0.5 text-[11px] sm:text-[10px]">
                    <button
                      type="button"
                      class="min-h-[32px] rounded-md px-2.5 py-1 font-medium transition sm:min-h-[26px] sm:px-2 sm:py-0.5"
                      :class="!form.restrictModels ? 'bg-nexus-surface text-sky-600 shadow-sm dark:text-sky-400' : 'text-nexus-muted'"
                      @click="form.restrictModels = false"
                    >
                      不限模型
                    </button>
                    <button
                      type="button"
                      class="min-h-[32px] rounded-md px-2.5 py-1 font-medium transition sm:min-h-[26px] sm:px-2 sm:py-0.5"
                      :class="form.restrictModels ? 'bg-nexus-surface text-indigo-600 shadow-sm dark:text-indigo-400' : 'text-nexus-muted'"
                      @click="form.restrictModels = true"
                    >
                      仅限指定模型
                    </button>
                  </div>
                </div>

                <div v-if="!form.restrictModels" class="text-[11px] text-nexus-muted">
                  当前允许访问授权作用域内的全部在线模型；切至「仅限指定模型」可锁定单模型或指定模型组。
                </div>
                <div v-else class="space-y-2">
                  <div v-if="onlineModelChoices.length > 0" class="flex flex-wrap gap-1.5">
                    <button
                      v-for="m in onlineModelChoices"
                      :key="m"
                      type="button"
                      class="min-h-[32px] max-w-full truncate rounded-md border px-2.5 py-1 font-mono text-[11px] transition sm:min-h-[28px] sm:px-2 sm:py-0.5 sm:text-[10px]"
                      :class="
                        form.allowedModels.some((x) => x.toLowerCase() === m.toLowerCase())
                          ? 'border-indigo-500/60 bg-indigo-500/15 text-indigo-700 dark:text-indigo-300'
                          : 'border-nexus-border bg-nexus-surface text-nexus-muted hover:text-nexus-text'
                      "
                      :title="m"
                      @click="toggleAllowedModel(m)"
                    >
                      {{ m }}
                    </button>
                  </div>
                  <div class="flex gap-1.5">
                    <input
                      v-model="customModelInput"
                      type="text"
                      placeholder="输入模型标识后回车添加（逗号分隔多项）..."
                      class="nexus-input flex-1 bg-nexus-surface py-1.5 font-mono text-[11px]"
                      @keydown.enter="(ev: KeyboardEvent) => { if (ev.isComposing || ev.keyCode === 229) return; ev.preventDefault(); addCustomAllowedModel(); }"
                    />
                    <button
                      type="button"
                      class="nexus-btn-secondary min-h-[36px] shrink-0 px-3 py-1 text-[11px] sm:min-h-0 sm:px-2.5"
                      @click="addCustomAllowedModel"
                    >
                      添加
                    </button>
                  </div>
                  <div v-if="form.allowedModels.length > 0" class="flex flex-wrap gap-1.5">
                    <span
                      v-for="m in form.allowedModels"
                      :key="m"
                      class="inline-flex max-w-full items-center gap-1 rounded-full border border-indigo-500/40 bg-indigo-500/12 px-2.5 py-1 font-mono text-[10px] text-indigo-700 dark:text-indigo-300 sm:px-2 sm:py-0.5"
                    >
                      <span class="truncate">{{ m }}</span>
                      <button
                        type="button"
                        aria-label="移除白名单模型"
                        class="inline-flex h-5 w-5 items-center justify-center rounded-full hover:bg-rose-500/15 hover:text-rose-500"
                        @click="toggleAllowedModel(m)"
                      >
                        <X class="h-3 w-3" />
                      </button>
                    </span>
                  </div>
                </div>
              </div>
            </div>

            <div
              v-if="formError"
              class="rounded-xl border border-rose-500/35 bg-rose-500/10 px-3 py-2 text-rose-700 dark:text-rose-300"
            >
              {{ formError }}
            </div>

            <!-- 第四步：自然顺手的主提交操作栏（填完策略后直接位于底部点击，手机端彻底告别上滑折返） -->
            <div class="flex flex-col-reverse gap-2 border-t border-nexus-border/70 pt-3 sm:flex-row sm:items-center sm:justify-between">
              <span class="text-[11px] text-nexus-muted">
                {{
                  isEditMode
                    ? "保存后立即热生效，不影响已绑定的外部客户端密钥明文。"
                    : "服务端仅存储不可逆哈希；签发后的明文仅在下方展示一次。"
                }}
              </span>
              <div class="flex items-center gap-2">
                <button
                  v-if="isEditMode"
                  type="button"
                  class="nexus-btn-secondary min-h-[40px] flex-1 sm:min-h-[36px] sm:flex-none"
                  @click="cancelEdit"
                >
                  取消编辑
                </button>
                <button
                  type="submit"
                  :disabled="!hasScopeSelected || createMutation.isPending.value || patchPolicyMutation.isPending.value"
                  class="nexus-btn-primary min-h-[40px] w-full px-4 py-2 disabled:opacity-50 sm:min-h-[36px] sm:w-auto sm:min-w-[168px]"
                >
                  <ShieldCheck v-if="isEditMode" class="h-3.5 w-3.5" />
                  <Plus v-else class="h-3.5 w-3.5" />
                  {{
                    isEditMode
                      ? patchPolicyMutation.isPending.value
                        ? "保存中..."
                        : "保存策略热生效"
                      : createMutation.isPending.value
                      ? "签发中..."
                      : "签发新密钥"
                  }}
                </button>
              </div>
            </div>

            <!-- 一次性明文密钥回显卡 -->
            <div
              v-if="latestIssuedKey"
              class="space-y-2 rounded-xl border border-amber-500/40 bg-amber-500/10 p-3 text-amber-800 dark:text-amber-200"
            >
              <div class="flex flex-wrap items-center justify-between gap-2">
                <span class="font-semibold">新密钥明文（已安全加密存档，可在下方列表随时查看复制）</span>
                <div class="flex items-center gap-1.5">
                  <CopyButton :text="latestIssuedKey.raw_key" toast-target="新签网关密钥" size="xs" />
                  <button
                    type="button"
                    class="rounded-lg bg-emerald-600 px-2.5 py-1 text-[11px] font-semibold text-white hover:bg-emerald-500"
                    @click="applyIssuedKey"
                  >
                    直接填入试验场使用
                  </button>
                </div>
              </div>
              <div class="break-all font-mono font-semibold text-nexus-text">
                {{ latestIssuedKey.raw_key }}
              </div>
            </div>
          </form>
        </div>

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
                <td class="px-3 py-1.5 text-right font-mono tabular-nums text-emerald-600 dark:text-emerald-400">
                  {{ (m.success_rate * (m.success_rate <= 1 ? 100 : 1)).toFixed(1) }}%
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
                  :disabled="renewingKeyId === k.id"
                  class="inline-flex min-h-[32px] items-center rounded-md border border-amber-500/45 bg-amber-500/12 px-2 py-1 text-[10px] font-medium text-amber-700 hover:bg-amber-500/20 disabled:opacity-50 dark:text-amber-300"
                  @click="quickRenewMutation.mutate(k)"
                >
                  {{ renewingKeyId === k.id ? "续期中" : "续 30 天" }}
                </button>
              </div>
            </div>

            <!-- 移动端密钥明文/前缀直显与一键复制/填入试验场 -->
            <div class="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-nexus-border/80 bg-nexus-elevated/60 px-2.5 py-1.5">
              <span
                class="min-w-0 flex-1 break-all font-mono text-[11px]"
                :class="k.raw_key ? 'font-medium text-nexus-text' : 'text-nexus-muted'"
              >
                {{ k.raw_key || `${k.key_prefix}（旧密钥，可轮换升级明文）` }}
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
                  class="inline-flex min-h-[36px] items-center gap-1 rounded-lg border border-nexus-border bg-nexus-elevated px-2.5 py-1 text-[11px] text-nexus-text hover:border-amber-500/45"
                  @click="rotateTarget = k"
                >
                  <RefreshCw class="h-3.5 w-3.5 text-amber-500" />
                  轮换
                </button>
                <button
                  type="button"
                  class="inline-flex min-h-[36px] items-center gap-1 rounded-lg border border-nexus-border bg-nexus-elevated px-2.5 py-1 text-[11px] text-nexus-text hover:border-sky-500/45"
                  @click="toggleMutation.mutate(k)"
                >
                  <Power class="h-3.5 w-3.5" />
                  {{ k.enabled ? "停用" : "启用" }}
                </button>
              </div>
              <button
                type="button"
                class="inline-flex min-h-[36px] items-center gap-1 rounded-lg border border-rose-500/35 bg-rose-500/10 px-2.5 py-1 text-[11px] font-medium text-rose-600 hover:bg-rose-500/20 dark:text-rose-400"
                @click="deleteTarget = k"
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
                        :title="k.raw_key"
                      >
                        {{ k.raw_key }}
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
                    <div>{{ k.key_prefix }}</div>
                    <div class="text-[10px] opacity-75">旧密钥 · 轮换后直显明文</div>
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
                      :disabled="renewingKeyId === k.id"
                      title="一键续期 30 天并保持启用"
                      class="inline-flex min-h-[28px] items-center rounded-md border border-amber-500/45 bg-amber-500/12 px-2 py-0.5 text-[10px] font-medium text-amber-700 hover:bg-amber-500/20 disabled:opacity-50 dark:text-amber-300"
                      @click="quickRenewMutation.mutate(k)"
                    >
                      {{ renewingKeyId === k.id ? "续期中..." : "续 30 天" }}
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
                      class="inline-flex min-h-[32px] min-w-[32px] items-center justify-center rounded-lg border border-nexus-border bg-nexus-elevated p-1.5 text-nexus-muted hover:text-amber-600"
                      title="原地轮换新密钥（旧密钥立即失效）"
                      @click="rotateTarget = k"
                    >
                      <RefreshCw class="h-3.5 w-3.5" />
                    </button>
                    <button
                      type="button"
                      class="inline-flex min-h-[32px] min-w-[32px] items-center justify-center rounded-lg border border-nexus-border bg-nexus-elevated p-1.5 text-nexus-muted hover:text-sky-500"
                      :title="k.enabled ? '停用密钥' : '启用密钥'"
                      @click="toggleMutation.mutate(k)"
                    >
                      <Power class="h-3.5 w-3.5" />
                    </button>
                    <button
                      type="button"
                      class="ml-0.5 inline-flex min-h-[32px] min-w-[32px] items-center justify-center rounded-lg border border-rose-500/30 bg-rose-500/10 p-1.5 text-rose-600 hover:bg-rose-500/20 dark:text-rose-400"
                      title="永久吊销删除"
                      @click="deleteTarget = k"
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
      :open="Boolean(rotateTarget)"
      title="确认原地轮换网关密钥"
      :description="`即将为「${rotateTarget?.name || ''}」生成新明文密钥并保留原有作用域、白名单、有效期与限速配置，旧密钥将立即失效。`"
      tone="warning"
      confirm-label="确认轮换"
      :loading="rotateMutation.isPending.value"
      @update:open="(v) => { if (!v) rotateTarget = null; }"
      @confirm="() => { if (rotateTarget) rotateMutation.mutate(rotateTarget); }"
    />

    <ConfirmActionModal
      :open="cleanDisabledOpen"
      title="一键清理已停用密钥"
      :description="`将永久删除当前 ${disabledKeysCount} 条处于「已停用」状态的失效密钥记录，不影响启用中的密钥。`"
      tone="warning"
      confirm-label="确认清理"
      :loading="cleanDisabledMutation.isPending.value"
      @update:open="(v) => { cleanDisabledOpen = v; }"
      @confirm="() => cleanDisabledMutation.mutate()"
    />

    <ConfirmActionModal
      :open="Boolean(deleteTarget)"
      title="确认永久吊销网关密钥"
      :description="`即将永久吊销密钥「${deleteTarget?.name || ''}」（${deleteTarget?.key_prefix || ''}），使用该密钥的所有外部软件将立即失去访问权限。`"
      tone="danger"
      confirm-label="永久吊销"
      :loading="deleteMutation.isPending.value"
      @update:open="(v) => { if (!v) deleteTarget = null; }"
      @confirm="() => { if (deleteTarget) deleteMutation.mutate(deleteTarget.id); }"
    />
  </ModalDialog>
</template>
