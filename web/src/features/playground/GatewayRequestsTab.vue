<script setup lang="ts">
// 统一网关调用明细表子组件（全协议含语音转写/消息筛选、密钥归属映射与筛选、防公式注入表格导出及 30 天历史流水清理）
import { computed, onBeforeUnmount, ref, watch } from "vue";
import { keepPreviousData, useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import { Download, RefreshCw, Search, Trash2 } from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatLatencyMs, formatShortTime } from "@/shared/utils/format";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import ConfirmActionModal from "@/shared/components/ConfirmActionModal.vue";
import { escapeCsvCellSafely, type PolicyGatewayKeyLike } from "./gatewayKeyPolicy";

type GatewayRequestLog = components["schemas"]["GatewayRequestLog"] & {
  key_id?: string | null;
};

const props = withDefaults(
  defineProps<{
    enabled: boolean;
    keys?: PolicyGatewayKeyLike[];
  }>(),
  { keys: () => [] }
);

const ui = useUiStore();
function displayError(value?: string | null) {
  return ui.privacyMask && value ? "已隐藏" : value || "";
}
const queryClient = useQueryClient();

const modelFilter = ref("");
const debouncedModelFilter = ref("");
const protocolFilter = ref("");
const statusGroupFilter = ref<"" | "2xx" | "429" | "4xx" | "5xx" | "error">("");
const keyIdFilter = ref("");
const pruneOpen = ref(false);
let filterTimer: number | null = null;

watch(modelFilter, (val) => {
  if (filterTimer !== null) window.clearTimeout(filterTimer);
  filterTimer = window.setTimeout(() => {
    debouncedModelFilter.value = val.trim();
    filterTimer = null;
  }, 280);
});

onBeforeUnmount(() => {
  if (filterTimer !== null) {
    window.clearTimeout(filterTimer);
    filterTimer = null;
  }
});

const queryUrl = computed(() => {
  const qs = new URLSearchParams({ limit: "100", offset: "0" });
  if (debouncedModelFilter.value) qs.set("model", debouncedModelFilter.value);
  if (keyIdFilter.value) qs.set("key_id", keyIdFilter.value);
  if (protocolFilter.value) qs.set("protocol", protocolFilter.value);
  if (statusGroupFilter.value) qs.set("status_group", statusGroupFilter.value);
  return `/api/gateway/requests?${qs.toString()}`;
});

const requestsQuery = useQuery({
  queryKey: computed(() => ["gateway-requests-recent", queryUrl.value]),
  queryFn: () =>
    apiFetch<{ items: GatewayRequestLog[] | null; total: number; total_matched?: number }>(queryUrl.value),
  enabled: computed(() => props.enabled),
  placeholderData: keepPreviousData
});

const keyMap = computed(() => {
  const m = new Map<string, PolicyGatewayKeyLike>();
  for (const k of props.keys || []) {
    m.set(k.id, k);
  }
  return m;
});

const items = computed(() => requestsQuery.data.value?.items || []);
const totalMatched = computed(() =>
  requestsQuery.data.value?.total_matched ?? requestsQuery.data.value?.total ?? items.value.length
);

function resolveKeyLabel(keyId?: string | null): string {
  const clean = (keyId || "").trim();
  if (!clean) return "未归属";
  const matched = keyMap.value.get(clean);
  if (matched) return matched.name;
  return clean.slice(0, 10);
}

function resolveKeyTitle(keyId?: string | null): string {
  const clean = (keyId || "").trim();
  if (!clean) return "无关联密钥标识";
  const matched = keyMap.value.get(clean);
  if (matched) return `${matched.name}（${matched.key_prefix}）`;
  return `已吊销或外部密钥（编号：${clean}）`;
}

const pruneMutation = useMutation({
  mutationFn: () =>
    apiFetch<{ ok: boolean; deleted_count: number; message: string }>("/api/gateway/requests/prune?older_than_days=30", {
      method: "DELETE"
    }),
  onSuccess: (res) => {
    pruneOpen.value = false;
    ui.notify("success", res.message || `已清理 ${res.deleted_count} 条历史流水`);
    void queryClient.invalidateQueries({ queryKey: ["gateway-requests-recent"] });
  },
  onError: (err) => {
    ui.notify("error", "清理网关流水失败", err instanceof Error ? err.message : undefined);
  }
});

function protocolLabel(raw: string): string {
  const p = (raw || "").toLowerCase();
  if (p.includes("transcription")) return "转写";
  if (p.includes("chat")) return "对话";
  if (p.includes("message") || p.includes("anthropic")) return "消息";
  if (p.includes("image")) return "图像";
  if (p.includes("video")) return "视频";
  if (p.includes("audio")) return "音频";
  if (p.includes("embed")) return "向量";
  if (p.includes("mcp")) return "智能体";
  return raw || "网关";
}

function protocolTone(raw: string): "info" | "success" | "warning" | "neutral" {
  const p = (raw || "").toLowerCase();
  if (p.includes("transcription") || p.includes("audio")) return "success";
  if (p.includes("video")) return "warning";
  if (p.includes("chat") || p.includes("message") || p.includes("anthropic") || p.includes("image")) return "info";
  return "neutral";
}

function statusTone(code: number): "success" | "warning" | "danger" {
  if (code >= 200 && code < 300) return "success";
  if (code >= 400 && code < 500) return "warning";
  return "danger";
}

function exportLogsCsv(): void {
  if (items.value.length === 0) {
    ui.notify("info", "当前筛选条件下没有可导出的调用流水");
    return;
  }
  const header = ["时间", "协议", "调用密钥", "目标模型", "状态码", "耗时(ms)", "输入词元", "输出词元", "说明"];
  const rows = items.value.map((r) => [
    r.created_at,
    protocolLabel(r.protocol),
    resolveKeyLabel(r.key_id),
    r.model,
    r.status_code,
    r.latency_ms,
    r.prompt_tokens,
    r.completion_tokens,
    displayError(r.error_message) || "正常"
  ]);
  const csv = "\uFEFF" + [header, ...rows].map((row) => row.map(escapeCsvCellSafely).join(",")).join("\n");
  const blob = new Blob([csv], { type: "text/csv;charset=utf-8" });
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = `网关调用流水_${new Date().toISOString().slice(0, 10)}.csv`;
  document.body.appendChild(a);
  a.click();
  a.remove();
  window.setTimeout(() => URL.revokeObjectURL(url), 1000);
  ui.notify("success", `已导出 ${items.value.length} 条网关调用流水（已防表格公式注入）`);
}
</script>

<template>
  <div class="gateway-calls space-y-3 pb-3 text-xs">
    <!-- 筛选与导出工具条 -->
    <div class="flex flex-wrap items-center justify-between gap-2">
      <div class="call-filters">
        <div class="relative w-full sm:w-44">
          <Search class="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-nexus-muted" />
          <input
            v-model="modelFilter"
            aria-label="按模型名筛选"
            type="text"
            placeholder="按模型名筛选..."
            class="nexus-input py-1.5 pl-8 pr-2.5"
          />
        </div>
        <select v-model="protocolFilter" aria-label="按协议筛选" class="nexus-select w-auto flex-1 py-1.5 sm:flex-none">
          <option value="">全部协议</option>
          <option value="openai-chat">对话补全</option>
          <option value="anthropic-messages">消息协议（Anthropic）</option>
          <option value="openai-image">图像生成</option>
          <option value="openai-video">视频生成</option>
          <option value="openai-audio">语音合成</option>
          <option value="audio-transcriptions">语音转写</option>
          <option value="openai-embeddings">文本向量</option>
          <option value="mcp">智能体协议（MCP）</option>
        </select>
        <select
          v-if="keys.length > 0"
          v-model="keyIdFilter"
          aria-label="按调用密钥筛选"
          class="nexus-select w-auto max-w-[170px] flex-1 py-1.5 sm:flex-none"
        >
          <option value="">全部来源密钥</option>
          <option v-for="k in keys" :key="k.id" :value="k.id">
            {{ k.name }}
          </option>
        </select>
        <select v-model="statusGroupFilter" aria-label="按状态码分组筛选" class="nexus-select w-auto flex-1 py-1.5 sm:flex-none">
          <option value="">全部状态码</option>
          <option value="2xx">成功（2xx）</option>
          <option value="429">限流（429）</option>
          <option value="4xx">客户端错误（4xx）</option>
          <option value="5xx">服务端错误（5xx）</option>
          <option value="error">全部异常（非 2xx）</option>
        </select>
        <span class="font-mono text-[11px] text-nexus-muted">
          共 {{ totalMatched }} 条{{ requestsQuery.isPlaceholderData.value ? "（筛选同步中…）" : "" }}
        </span>
      </div>

      <div class="flex flex-wrap items-center gap-1.5">
        <button type="button" class="nexus-btn-secondary min-h-[36px] whitespace-nowrap py-1.5 sm:min-h-0" @click="exportLogsCsv">
          <Download class="h-3.5 w-3.5 text-sky-500" />
          导出表格
        </button>
        <button type="button" class="nexus-btn-secondary min-h-[36px] whitespace-nowrap py-1.5 sm:min-h-0" @click="pruneOpen = true">
          <Trash2 class="h-3.5 w-3.5 text-amber-500" />
          清理旧流水
        </button>
        <button type="button" class="nexus-btn-secondary min-h-[36px] whitespace-nowrap py-1.5 sm:min-h-0" @click="requestsQuery.refetch()">
          <RefreshCw class="h-3.5 w-3.5" :class="requestsQuery.isFetching.value ? 'animate-spin text-sky-500' : ''" />
          刷新
        </button>
      </div>
    </div>

    <!-- 移动端零横滚精简流水卡片（md:hidden） -->
    <div class="space-y-2 md:hidden">
      <div
        v-if="!requestsQuery.isLoading.value && items.length === 0"
        class="rounded-xl border border-nexus-border bg-nexus-elevated/40 px-3 py-8 text-center text-nexus-muted"
      >
        暂无匹配的网关调用流水，完成一次模型推理或调整筛选条件后查看。
      </div>
      <article
        v-for="row in items"
        :key="`m-${row.id}`"
        class="space-y-1.5 rounded-xl border border-nexus-border bg-nexus-surface p-3"
      >
        <div class="flex flex-wrap items-center justify-between gap-1.5">
          <div class="flex items-center gap-1.5">
            <StatusBadge :tone="statusTone(row.status_code)" :label="String(row.status_code)" size="xs" />
            <StatusBadge :tone="protocolTone(row.protocol)" :label="protocolLabel(row.protocol)" size="xs" />
          </div>
          <span class="font-mono text-[10px] text-nexus-muted tabular-nums">{{ formatShortTime(row.created_at) }}</span>
        </div>
        <div class="flex items-center justify-between gap-2">
          <span class="truncate font-mono text-xs font-semibold text-nexus-text" :title="row.model">{{ row.model }}</span>
          <span class="shrink-0 rounded bg-nexus-elevated px-1.5 py-0.5 font-mono text-[10px] text-nexus-muted">
            {{ resolveKeyLabel(row.key_id) }}
          </span>
        </div>
        <div class="flex items-center justify-between gap-2 font-mono text-[11px] text-nexus-muted tabular-nums">
          <span>耗时 {{ formatLatencyMs(row.latency_ms) }}</span>
          <span>词元 {{ row.prompt_tokens }} / {{ row.completion_tokens }}</span>
        </div>
        <div
          v-if="row.error_message"
          class="break-words rounded-lg bg-rose-500/10 px-2 py-1 text-[11px] text-rose-600 dark:text-rose-400"
        >
          {{ displayError(row.error_message) }}
        </div>
      </article>
    </div>

    <div class="hidden overflow-x-auto rounded-xl border border-nexus-border md:block">
      <table class="w-full min-w-[740px] text-left text-xs">
        <thead class="border-b border-nexus-border bg-nexus-elevated text-nexus-muted">
          <tr>
            <th class="px-3 py-2 font-medium">时间</th>
            <th class="px-3 py-2 font-medium">协议</th>
            <th class="px-3 py-2 font-medium">调用密钥</th>
            <th class="px-3 py-2 font-medium">目标模型</th>
            <th class="px-3 py-2 font-medium">状态码</th>
            <th class="px-3 py-2 text-right font-medium">耗时</th>
            <th class="px-3 py-2 text-right font-medium">输入/输出词元</th>
            <th class="px-3 py-2 font-medium">说明</th>
          </tr>
        </thead>
        <tbody class="divide-y divide-nexus-border/70">
          <tr v-for="row in items" :key="row.id" class="hover:bg-nexus-elevated/40">
            <td class="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-nexus-muted tabular-nums">
              {{ formatShortTime(row.created_at) }}
            </td>
            <td class="whitespace-nowrap px-3 py-2">
              <StatusBadge :tone="protocolTone(row.protocol)" :label="protocolLabel(row.protocol)" size="xs" />
            </td>
            <td class="max-w-[130px] truncate px-3 py-2 text-[11px] text-nexus-text" :title="resolveKeyTitle(row.key_id)">
              <span
                class="inline-block max-w-full truncate rounded bg-nexus-elevated px-1.5 py-0.5 font-mono text-[10px]"
                :class="row.key_id ? 'text-nexus-text' : 'text-nexus-muted'"
              >
                {{ resolveKeyLabel(row.key_id) }}
              </span>
            </td>
            <td class="max-w-[170px] truncate px-3 py-2 font-mono text-nexus-text" :title="row.model">
              {{ row.model }}
            </td>
            <td class="whitespace-nowrap px-3 py-2">
              <StatusBadge :tone="statusTone(row.status_code)" :label="String(row.status_code)" size="xs" />
            </td>
            <td class="whitespace-nowrap px-3 py-2 text-right font-mono text-nexus-muted tabular-nums">
              {{ formatLatencyMs(row.latency_ms) }}
            </td>
            <td class="whitespace-nowrap px-3 py-2 text-right font-mono text-[11px] text-nexus-muted tabular-nums">
              {{ row.prompt_tokens }} / {{ row.completion_tokens }}
            </td>
            <td class="max-w-[190px] truncate px-3 py-2 text-[11px]" :class="displayError(row.error_message) ? 'text-rose-600 dark:text-rose-400' : 'text-nexus-muted'" :title="displayError(row.error_message)">
              {{ displayError(row.error_message) || "正常" }}
            </td>
          </tr>
          <tr v-if="!requestsQuery.isLoading.value && items.length === 0">
            <td colspan="8" class="px-3 py-8 text-center text-nexus-muted">
              暂无匹配的网关调用流水，完成一次模型推理或调整筛选条件后查看。
            </td>
          </tr>
        </tbody>
      </table>
    </div>

    <ConfirmActionModal
      :open="pruneOpen"
      title="清理 30 天前网关调用流水"
      description="仅删除 30 天前的历史调用日志记录以释放数据库空间，不影响密钥与近 30 天统计。"
      tone="warning"
      confirm-label="确认清理"
      :loading="pruneMutation.isPending.value"
      @update:open="(v) => { pruneOpen = v; }"
      @confirm="() => pruneMutation.mutate()"
    />
  </div>
</template>
