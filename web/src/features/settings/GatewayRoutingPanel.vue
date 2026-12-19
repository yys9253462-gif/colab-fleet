<script setup lang="ts">
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
import { computed, ref, watch } from "vue";
import { useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import { Activity, CheckCircle2, Coins, Gauge, GitBranch, Layers, Network, RefreshCw, Save, Wallet } from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatDateTime } from "@/shared/utils/format";
import type { components } from "@/shared/api/schema.generated";

type GatewayConfig = components["schemas"]["GatewayConfig"];

const ROUTING_OPTIONS = [
  {
    key: "cache_aware", icon: Layers,
    name: "缓存亲和 · 忙时溢出（默认最优）",
    desc: "同对话/智能体优先复用同卡前缀缓存，拥堵差 ≥2 并发自动溢流到闲卡"
  },
  {
    key: "least_inflight", icon: Activity,
    name: "最少实时并发",
    desc: "优先分发至此刻正在处理请求最少的健康显卡，长短请求自动错开"
  },
  {
    key: "lowest_latency", icon: Gauge,
    name: "最低延迟优先",
    desc: "优先分发至近期实测延迟最低的健康显卡节点"
  },
  {
    key: "round_robin", icon: RefreshCw,
    name: "均匀轮询分发",
    desc: "在多张健康同协议节点之间均衡轮转并发负载"
  },
  {
    key: "lowest_cost", icon: Coins,
    name: "最低算力成本",
    desc: "优先挑选每小时计算单元消耗更低的承载节点"
  },
  {
    key: "highest_balance", icon: Wallet,
    name: "最高余额账号优先",
    desc: "优先调度计算单元最充裕的账号名下算力卡"
  },
  {
    key: "failover", icon: GitBranch,
    name: "主备故障转移",
    desc: "主节点健康时固定直连，发生断连自动切换备卡"
  }
];

const VALID_STRATEGY_SET = new Set(ROUTING_OPTIONS.map((o) => o.key));
const ui = useUiStore();
const queryClient = useQueryClient();

const routingStrategy = ref("cache_aware");
const normalizedLegacyStrategy = ref("");
const threshold = ref(3);
const cooldownSec = ref(60);
const maxRetries = ref(2);
const timeoutSec = ref(300);

const dirty = ref(false);
const canSave = computed(() => dirty.value || Boolean(normalizedLegacyStrategy.value));
const validation = computed(() => {
  for (const [label, value, min, max] of [
    ["熔断阈值", threshold.value, 1, 50],
    ["冷却时间", cooldownSec.value, 5, 3600],
    ["重试次数", maxRetries.value, 0, 10],
    ["超时时间", timeoutSec.value, 5, 3600]
  ] as const) {
    if (!Number.isFinite(value) || !Number.isInteger(value) || value < min || value > max) return `${label}应为 ${min} 至 ${max} 之间的整数`;
  }
  return "";
});
const gwConfigQuery = useQuery({
  queryKey: ["settings-gateway-config"],
  queryFn: () => apiFetch<GatewayConfig>("/api/gateway/config")
});

watch(
  () => gwConfigQuery.data.value,
  (cfg) => {
    if (!cfg || dirty.value) return;
    const raw = (cfg.routing_strategy || "").trim();
    if (VALID_STRATEGY_SET.has(raw)) {
      routingStrategy.value = raw;
      normalizedLegacyStrategy.value = "";
    } else {
      routingStrategy.value = "cache_aware";
      normalizedLegacyStrategy.value = raw || "（空配置）";
    }
    threshold.value = cfg.circuit_breaker_threshold;
    cooldownSec.value = cfg.circuit_breaker_cooldown_seconds;
    maxRetries.value = cfg.max_retries;
    timeoutSec.value = cfg.timeout_seconds;
  },
  { immediate: true }
);

const saveGatewayMutation = useMutation({
  mutationFn: () => {
    if (!gwConfigQuery.data.value || gwConfigQuery.isError.value || validation.value) {
      throw new Error(validation.value || "网关配置尚未成功加载，请重试");
    }
    return apiFetch<GatewayConfig>("/api/gateway/config", {
      method: "PATCH",
      body: {
        routing_strategy: routingStrategy.value,
        circuit_breaker_threshold: Math.max(1, Math.min(50, Math.round(threshold.value))),
        circuit_breaker_cooldown_seconds: Math.max(5, Math.min(3600, Math.round(cooldownSec.value))),
        max_retries: Math.max(0, Math.min(10, Math.round(maxRetries.value))),
        timeout_seconds: Math.max(5, Math.min(3600, Math.round(timeoutSec.value)))
      }
    });
  },
  onSuccess: saved => {
    dirty.value = false;
    queryClient.setQueryData(["settings-gateway-config"], saved);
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
  <section class="ops-panel routing-panel nexus-card space-y-4 rounded-2xl p-5">
    <div class="panel-heading flex flex-wrap items-center justify-between gap-2">
      <div class="flex items-center gap-2">
        <span class="ops-symbol" aria-hidden="true"><Network /></span>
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
      检测到一代遗留路由策略 <code class="font-mono">{{ normalizedLegacyStrategy }}</code>，已自动为您对齐高亮为「缓存亲和 · 忙时溢出」，点击下方保存即可持久化更新。
    </div>

    <!-- 首次加载骨架占位（与七选一路由卡片及四格参数等高，杜绝切入网关子页签闪现默认值跳动） -->
    <div v-if="gwConfigQuery.isLoading.value && !gwConfigQuery.data.value" class="space-y-4">
      <div class="policy-options">
        <div v-for="i in 7" :key="i" class="nexus-skeleton h-20 w-full rounded-xl" />
      </div>
      <div class="routing-fields">
        <div v-for="i in 4" :key="i" class="nexus-skeleton h-14 w-full rounded-xl" />
      </div>
    </div>

    <QueryErrorBanner v-else-if="gwConfigQuery.isError.value || !gwConfigQuery.data.value"
      title="无法读取网关配置，已暂停编辑" :retrying="gwConfigQuery.isFetching.value" @retry="gwConfigQuery.refetch()" />
    <template v-else>
    <!-- 七选一路由策略卡片 -->
    <div class="policy-options" role="group" aria-label="网关路由策略">
      <button
        v-for="opt in ROUTING_OPTIONS"
        :key="opt.key"
        type="button"
        :aria-pressed="routingStrategy === opt.key"
        class="policy-choice"
        :disabled="saveGatewayMutation.isPending.value" @click="routingStrategy = opt.key; dirty = true"
      >
        <span class="policy-figure">
          <component :is="opt.icon" aria-hidden="true" />
          <CheckCircle2 v-if="routingStrategy === opt.key" class="selected-mark" aria-hidden="true" />
        </span>
        <span class="policy-name">{{ opt.name }}</span>
        <span class="policy-note">{{ opt.desc }}</span>
      </button>
    </div>

    <!-- 熔断与超时数值参数（与后端 1~50 / 5~3600s 校验范围 100% 对齐） -->
    <div class="routing-fields" @input="dirty = true">
      <div>
        <label for="gateway-threshold">连续失败熔断阈值（1~50 次）</label>
        <input
          id="gateway-threshold"
          v-model.number="threshold"
          :disabled="saveGatewayMutation.isPending.value" type="number"
          min="1"
          max="50"
          class="nexus-input font-mono num-tabular"
        />
      </div>
      <div>
        <label for="gateway-cooldownSec">熔断冷却恢复（5~3600 秒）</label>
        <input
          id="gateway-cooldownSec"
          v-model.number="cooldownSec"
          :disabled="saveGatewayMutation.isPending.value" type="number"
          min="5"
          max="3600"
          class="nexus-input font-mono num-tabular"
        />
      </div>
      <div>
        <label for="gateway-maxRetries">故障自动重试上限（0~10 次）</label>
        <input
          id="gateway-maxRetries"
          v-model.number="maxRetries"
          :disabled="saveGatewayMutation.isPending.value" type="number"
          min="0"
          max="10"
          class="nexus-input font-mono num-tabular"
        />
      </div>
      <div>
        <label for="gateway-timeoutSec">转发默认超时（5~3600 秒）</label>
        <input
          id="gateway-timeoutSec"
          v-model.number="timeoutSec"
          :disabled="saveGatewayMutation.isPending.value" type="number"
          min="5"
          max="3600"
          class="nexus-input font-mono num-tabular"
        />
      </div>
    </div>

    <p v-if="validation" role="alert" class="text-xs text-rose-600 dark:text-rose-400">{{ validation }}</p>
    <p v-else-if="dirty" class="text-xs text-nexus-muted">配置已修改，尚未保存。</p>
    <div class="ops-footer">
      <span class="text-[11px] text-nexus-muted">
        单模型推理报错（HTTP 500）仅透传清晰中文错误，绝不误拉黑整张承载显卡；视频生成模态自动保底 ≥ 600 秒防超时。
      </span>
      <button
        type="button"
        :disabled="saveGatewayMutation.isPending.value || Boolean(validation) || !canSave"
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
