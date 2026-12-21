<script setup lang="ts">
import { computed } from "vue";
import { Coins, Gauge, Users } from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import { formatCu, formatRunwayHoursText } from "@/shared/utils/format";
import BalanceOrbit from "@/features/dashboard/BalanceOrbit.vue";

const DISABLED_ACCOUNT_STATUSES = new Set(["frozen", "paused", "disabled", "expired"]);

const props = defineProps<{
  summary: components["schemas"]["AccountListSummary"] | undefined;
  loading: boolean;
}>();

const metrics = computed(() => {
  const summary = props.summary;
  const accounts = summary?.items ?? [];
  // 统一与顶栏、总览页口径：仅考察非存储且非停用的活跃算力账号判别全池未公开状态
  const activeCompute = accounts.filter(
    (acc) => acc.role !== "storage" && !DISABLED_ACCOUNT_STATUSES.has((acc.status || "").toLowerCase())
  );
  const unreported = activeCompute.filter((acc) => acc.cu_balance_reported === false);
  const reported = activeCompute.length - unreported.length;
  const pending = unreported.some((acc) => acc.cli_managed && !acc.cli_web_oauth);
  const unavailable = pending ? "待核实" : "未公开";
  const isSimulation = summary?.mode === "simulation";
  const minRunway = summary?.min_active_account_runway_hours ?? summary?.pool_runway_hours_at_current_burn;
  const activePoolRunway = summary?.active_pool_runway_hours;
  const idleStandbyCu = summary?.idle_standby_cu_balance ?? 0;
  const activeBillingCount = summary?.active_billing_nodes_count ?? 0;
  const totalBurnRate = summary?.total_burn_rate_cu_per_hour ?? 0;
  const usableBalance = summary?.usable_cu_balance ?? 0;
  const hasBilling = activeBillingCount > 0 || totalBurnRate > 0;
  const burnForecastText = (summary?.burn_forecast_text ?? "").trim();

  // 总余额与可调度余额的统计范围不同。活跃算力账号全部未公开时保留文字占位，绝不显示为零。
  const balanceHidden = activeCompute.length > 0 && reported === 0;
  const hasUnreportedWithZeroUsable = !balanceHidden && unreported.length > 0 && usableBalance <= 0;

  let rateNote = isSimulation
    ? "演练模式 · 当前零消耗"
    : "当前零计费显卡 · 官方费率自动对账";
  if (hasBilling) {
    if (isSimulation) {
      rateNote = "演练模式计量，不按真实余额折算续航";
    } else if (hasUnreportedWithZeroUsable) {
      rateNote = "含未公开余额账号，续航待核对";
    } else if (typeof minRunway === "number" && Number.isFinite(minRunway)) {
      if (minRunway <= 0) {
        rateNote = burnForecastText || "可用算力余额已耗尽，请及时充值或停机";
      } else {
        const parts = [`最快断卡 ${formatRunwayHoursText(minRunway)}`];
        if (typeof activePoolRunway === "number" && Number.isFinite(activePoolRunway)) {
          parts.push(`在跑账号池可续 ${formatRunwayHoursText(activePoolRunway)}`);
        }
        if (Number.isFinite(idleStandbyCu) && idleStandbyCu > 0) {
          parts.push(`闲置备用 ${formatCu(idleStandbyCu, 1)}`);
        }
        rateNote = parts.join(" · ");
      }
    } else {
      rateNote = burnForecastText || `${activeBillingCount > 0 ? `${activeBillingCount} 台` : "当前存在"}计费显卡运行中 · 续航待核对`;
    }
  }

  let balanceNote = "支持单号与全量官方余额自动同步";
  if (balanceHidden) {
    balanceNote = pending ? "全部活跃算力账号尚待同步官方计算单元余额" : "全部活跃算力账号官方余额需在云端查看或于批次页记账";
  } else if (unreported.length) {
    balanceNote = `${reported} 个账号已公开余额 · 另有 ${unreported.length} 个未公开`;
  }

  return [
    {
      key: "managed", icon: Users, label: "托管算力账号",
      value: accounts.length, unit: "个",
      note: unreported.length
        ? `${reported} 个已公开余额 · ${unreported.length} 个${unavailable}`
        : `可调度余额 ${formatCu(usableBalance, 1)}`
    },
    {
      key: "balance", icon: Coins, label: "账号总余额",
      value: balanceHidden ? unavailable : (summary?.total_cu_balance ?? 0).toFixed(1),
      unit: balanceHidden ? "" : "计算单元",
      note: balanceNote
    },
    {
      key: "rate", icon: Gauge, label: unreported.length ? "账本记录费率" : "实时燃烧速率",
      value: totalBurnRate.toFixed(2), unit: "计算单元/时",
      note: rateNote
    }
  ];
});
</script>

<template>
  <section class="resource-metrics account-overview" aria-label="账号算力概览" :aria-busy="loading">
    <div v-for="item in metrics" :key="item.key" class="metric-card nexus-card-hover" :class="item.key">
      <BalanceOrbit v-if="item.key === 'managed'" class="account-orbit" />
      <div class="overview-label">
        <span class="overview-icon" aria-hidden="true">
          <component :is="item.icon" class="size-[1.125rem]" />
        </span>
        <span>{{ item.label }}</span>
      </div>
      <div class="overview-number">
        <div v-if="loading" class="nexus-skeleton h-7 w-24 max-w-full" />
        <template v-else>
          <span class="nexus-display tabular-nums">{{ item.value }}</span>
          <span v-if="item.unit" class="overview-unit">{{ item.unit }}</span>
        </template>
      </div>
      <div class="overview-note">
        <div v-if="loading" class="nexus-skeleton h-3.5 w-36 max-w-full" />
        <template v-else>{{ item.note }}</template>
      </div>
    </div>
  </section>
</template>

<style scoped>
.account-overview {
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: var(--nexus-section-gap);
}
.account-overview .metric-card {
  --icon-color: var(--nexus-positive);
  --tint: 16 185 129;
  position: relative;
  isolation: isolate;
  overflow: hidden;
  display: flex;
  flex-direction: column;
  align-items: flex-start;
  gap: .45rem;
  padding: 1rem clamp(1rem, 1.55vw, 1.5rem);
  background-image: radial-gradient(ellipse at top right, rgb(var(--tint) / .09), transparent 64%);
}
.account-overview .managed {
  --nexus-secondary: #e9f4ff;
  --nexus-text: white;
  --nexus-muted: #deecff;
  --nexus-skeleton-base: rgb(255 255 255 / .18);
  --icon-color: white;
  --tint: 255 255 255;
  background: linear-gradient(115deg, #102d61, #174fc2);
  border-color: rgb(95 156 245 / .3);
}
.account-orbit {
  position: absolute;
  z-index: -1;
  top: 0;
  right: 0;
  height: 100%;
  width: 58%;
  pointer-events: none;
  mask-image: linear-gradient(90deg, transparent, black 68%), linear-gradient(0deg, transparent, black 36%);
  mask-composite: intersect;
}
.account-overview .rate {
  --icon-color: #b45309;
  --tint: 245 158 11;
}
html.dark .account-overview .rate { --icon-color: #fbbf24; }
.overview-label, .overview-number {
  display: flex;
  align-items: center;
  gap: .5rem;
  color: var(--nexus-secondary);
  font-size: var(--nexus-label-size);
  font-weight: 600;
}
.overview-icon {
  display: grid;
  place-items: center;
  width: 1.875rem;
  height: 1.875rem;
  border-radius: 10px;
  color: var(--icon-color);
  background: rgb(var(--tint) / .13);
  box-shadow: inset 0 0 0 1px rgb(var(--tint) / .16);
}
.overview-number {
  max-width: 100%;
  align-items: baseline;
  flex-wrap: wrap;
  gap: .125rem .4rem;
  color: var(--nexus-text);
  line-height: 1.12;
  font-size: calc(2.125rem * var(--nexus-font-scale));
  overflow-wrap: anywhere;
}
.overview-unit, .overview-note {
  color: var(--nexus-muted);
  font-size: calc(.78125rem * var(--nexus-font-scale));
  line-height: 1.5;
  font-weight: 500;
}
.overview-note { margin-top: auto; max-width: 100%; overflow-wrap: anywhere; }
@media (max-width: 639px) {
  .account-overview { grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 0; }
  .account-overview .metric-card { padding: .75rem; gap: .35rem; }
  .account-overview .rate:last-child {
    display: grid;
    grid-column: 1 / -1;
    grid-template-columns: minmax(0, 1fr) minmax(0, auto);
    gap: .125rem .625rem;
    align-items: center;
  }
  .rate .overview-number { grid-area: 1 / 2 / 3 / 3; flex-direction: column; align-items: flex-end; }
  .rate .overview-note { margin-top: 0; }
  .overview-number { font-size: calc(1.5rem * var(--nexus-font-scale)); }
  .overview-note, .overview-unit { font-size: calc(.71875rem * var(--nexus-font-scale)); }
  .overview-label { gap: .375rem; font-size: calc(.75rem * var(--nexus-font-scale)); }
  .overview-icon { width: 1.375rem; height: 1.375rem; border-radius: 7px; }
  .overview-icon svg { width: .9375rem; height: .9375rem; }
  .account-orbit { opacity: .45; top: 8%; }
}
@media (max-width: 359px) {
  .account-overview { grid-template-columns: minmax(0, 1fr); }
  .account-overview .rate:last-child { display: flex; }
  .rate .overview-number { flex-direction: row; align-items: baseline; }
}
</style>
