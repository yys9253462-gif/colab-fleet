<script setup lang="ts">
import { ref, watch } from "vue";
import { useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import { CheckCircle2, Network, Save } from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatDateTime } from "@/shared/utils/format";
import type { components } from "@/shared/api/schema.generated";

type GatewayConfig = components["schemas"]["GatewayConfig"];

const ROUTING_OPTIONS = [
  {
    key: "lowest_latency",
    name: "最低延迟优先",
    desc: "优先分发至近期实测延迟最低的健康显卡节点"
  },
  {
    key: "round_robin",
    name: "均匀轮询分发",
    desc: "在多张健康同协议节点之间均衡轮转并发负载"
  },
  {
    key: "lowest_cost",
    name: "最低算力成本",
    desc: "优先挑选每小时计算单元消耗更低的承载节点"
  },
  {
    key: "highest_balance",
    name: "最高余额账号优先",
    desc: "优先调度计算单元最充裕的账号名下算力卡"
  },
  {
    key: "failover",
    name: "主备故障转移",
    desc: "主节点健康时固定直连，发生断连自动切换备卡"
  }
];

const VALID_STRATEGY_SET = new Set(ROUTING_OPTIONS.map((o) => o.key));
const ui = useUiStore();
const queryClient = useQueryClient();

const routingStrategy = ref("lowest_latency");
const normalizedLegacyStrategy = ref("");
const threshold = ref(3);
const cooldownSec = ref(60);
const maxRetries = ref(2);
const timeoutSec = ref(300);

const gwConfigQuery = useQuery({
  queryKey: ["settings-gateway-config"],
  queryFn: () => apiFetch<GatewayConfig>("/api/gateway/config")
});

watch(
  () => gwConfigQuery.data.value,
  (cfg) => {
    if (!cfg) return;
    const raw = (cfg.routing_strategy || "").trim();
    if (VALID_STRATEGY_SET.has(raw)) {
      routingStrategy.value = raw;
      normalizedLegacyStrategy.value = "";
    } else {
      routingStrategy.value = "lowest_latency";
      normalizedLegacyStrategy.value = raw;
    }
    threshold.value = cfg.circuit_breaker_threshold;
    cooldownSec.value = cfg.circuit_breaker_cooldown_seconds;
    maxRetries.value = cfg.max_retries;
    timeoutSec.value = cfg.timeout_seconds;
  },
  { immediate: true }
);

const saveGatewayMutation = useMutation({
  mutationFn: () =>
    apiFetch<GatewayConfig>("/api/gateway/config", {
      method: "PATCH",
      body: {
        routing_strategy: routingStrategy.value,
        circuit_breaker_threshold: Math.max(1, Math.min(50, Math.round(threshold.value))),
        circuit_breaker_cooldown_seconds: Math.max(5, Math.min(3600, Math.round(cooldownSec.value))),
        max_retries: Math.max(0, Math.min(5, Math.round(maxRetries.value))),
        timeout_seconds: Math.max(5, Math.min(3600, Math.round(timeoutSec.value)))
      }
    }),
  onSuccess: () => {
    ui.notify("success", "统一网关路由与熔断参数已保存并实时生效");
    void queryClient.invalidateQueries({ queryKey: ["settings-gateway-config"] });
  },
  onError: (err) => {
    ui.notify(
      "error",
      "保存网关配置失败",
      err instanceof Error ? err.message : "请检查参数范围"
    );
  }
});
</script>

<template>
  <section class="nexus-card space-y-4 rounded-2xl p-5">
    <div class="panel-heading flex flex-wrap items-center justify-between gap-2">
      <div class="flex items-center gap-2">
        <Network class="h-4 w-4 text-sky-600 dark:text-sky-400" />
        <h3 class="text-sm font-semibold text-nexus-text">统一网关路由策略与熔断参数</h3>
      </div>
      <span
        v-if="gwConfigQuery.data.value?.updated_at"
        class="font-mono text-[11px] text-nexus-muted num-tabular"
      >
        上次更新：{{ formatDateTime(gwConfigQuery.data.value.updated_at) }}
      </span>
    </div>

    <div
      v-if="normalizedLegacyStrategy"
      class="rounded-xl border border-amber-500/35 bg-amber-500/10 px-3.5 py-2 text-xs text-amber-700 dark:text-amber-300"
    >
      检测到一代遗留路由策略 <code class="font-mono">{{ normalizedLegacyStrategy }}</code>，已自动为您对齐高亮为「最低延迟优先」，点击下方保存即可持久化更新。
    </div>

    <!-- 首次加载骨架占位（与五选一路由卡片及四格参数等高，杜绝切入网关子页签闪现默认值跳动） -->
    <div v-if="gwConfigQuery.isLoading.value && !gwConfigQuery.data.value" class="space-y-4">
      <div class="grid grid-cols-1 gap-2.5 sm:grid-cols-2 lg:grid-cols-3">
        <div v-for="i in 5" :key="i" class="nexus-skeleton h-20 w-full rounded-xl" />
      </div>
      <div class="grid grid-cols-2 gap-3 lg:grid-cols-4">
        <div v-for="i in 4" :key="i" class="nexus-skeleton h-14 w-full rounded-xl" />
      </div>
    </div>

    <template v-else>
    <!-- 五选一路由策略卡片 -->
    <div class="grid grid-cols-1 gap-2.5 sm:grid-cols-2 lg:grid-cols-3">
      <button
        v-for="opt in ROUTING_OPTIONS"
        :key="opt.key"
        type="button"
        :aria-pressed="routingStrategy === opt.key"
        class="flex min-w-0 flex-col items-start rounded-xl border p-3.5 text-left transition"
        :class="
          routingStrategy === opt.key
            ? 'border-nexus-accent bg-nexus-accent-soft'
            : 'border-nexus-border bg-nexus-elevated/45 hover:border-sky-500/35'
        "
        @click="routingStrategy = opt.key"
      >
        <div class="flex w-full items-center justify-between gap-2">
          <span class="text-sm font-semibold text-nexus-text">{{ opt.name }}</span>
          <CheckCircle2
            v-if="routingStrategy === opt.key"
            class="h-3.5 w-3.5 shrink-0 text-sky-600 dark:text-sky-400"
          />
        </div>
        <p class="mt-1.5 text-xs leading-relaxed text-nexus-secondary">
          {{ opt.desc }}
        </p>
      </button>
    </div>

    <!-- 熔断与超时数值参数（与后端 1~50 / 5~3600s 校验范围 100% 对齐） -->
    <div class="grid grid-cols-2 gap-3 border-t border-nexus-border pt-4 lg:grid-cols-4 [&>div]:flex [&>div]:min-w-0 [&>div]:flex-col [&>div]:justify-between">
      <div>
        <label class="mb-1 block text-xs text-nexus-muted">连续失败熔断阈值（1~50 次）</label>
        <input
          v-model.number="threshold"
          type="number"
          min="1"
          max="50"
          class="nexus-input font-mono num-tabular"
        />
      </div>
      <div>
        <label class="mb-1 block text-xs text-nexus-muted">熔断冷却恢复（5~3600 秒）</label>
        <input
          v-model.number="cooldownSec"
          type="number"
          min="5"
          max="3600"
          class="nexus-input font-mono num-tabular"
        />
      </div>
      <div>
        <label class="mb-1 block text-xs text-nexus-muted">故障自动重试上限（0~5 次）</label>
        <input
          v-model.number="maxRetries"
          type="number"
          min="0"
          max="5"
          class="nexus-input font-mono num-tabular"
        />
      </div>
      <div>
        <label class="mb-1 block text-xs text-nexus-muted">转发默认超时（5~3600 秒）</label>
        <input
          v-model.number="timeoutSec"
          type="number"
          min="5"
          max="3600"
          class="nexus-input font-mono num-tabular"
        />
      </div>
    </div>

    <div class="flex flex-wrap items-center justify-between gap-2 pt-1">
      <span class="text-[11px] text-nexus-muted">
        单模型推理报错（HTTP 500）仅透传清晰中文错误，绝不误拉黑整张承载显卡；视频生成模态自动保底 ≥ 600 秒防超时。
      </span>
      <button
        type="button"
        :disabled="saveGatewayMutation.isPending.value"
        class="nexus-btn-primary inline-flex items-center gap-1.5 rounded-xl px-4 py-2 text-xs font-semibold text-white transition disabled:opacity-45"
        @click="saveGatewayMutation.mutate()"
      >
        <Save class="h-3.5 w-3.5" />
        {{ saveGatewayMutation.isPending.value ? "保存中..." : "保存网关配置" }}
      </button>
    </div>
    </template>
  </section>
</template>
