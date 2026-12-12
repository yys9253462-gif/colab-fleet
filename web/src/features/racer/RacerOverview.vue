<script setup lang="ts">
import { computed } from "vue";
import { Activity, ArrowUpRight, Globe2, Trophy, Users } from "lucide-vue-next";
import BalanceOrbit from "@/features/dashboard/BalanceOrbit.vue";

const props = defineProps<{
  hasTasks: boolean;
  running: number;
  activeSummary: string;
  wins: number;
  winner?: string;
  accounts: number;
  participating: number;
  balance: number;
  directOnly: boolean;
  multiRegion: boolean;
  selectedRegions: number;
  healthyRegions: number;
  regions: number;
  tasksLoading: boolean;
  accountsLoading: boolean;
  regionsLoading: boolean;
  accountsFailed: boolean;
  regionsFailed: boolean;
}>();

const formatBalance = new Intl.NumberFormat("zh-CN", { minimumFractionDigits: 1, maximumFractionDigits: 1 });
const metrics = computed(() => {
  const regional = !props.directOnly && props.multiRegion;
  return [
    {
      id: "activity", icon: Activity, label: "当前竞速状态",
      value: !props.hasTasks ? "状态未知" : props.running || "待命",
      unit: props.hasTasks && props.running ? "个任务" : "",
      note: !props.hasTasks ? "请检查任务列表" : props.running ? (props.activeSummary || "正在等待任务回执") : "选择显卡和账号后即可启动",
      loading: props.tasksLoading
    },
    {
      id: "accounts", icon: Users, label: "可用算力账号",
      value: props.accountsFailed ? "—" : props.accounts, unit: props.accountsFailed ? "" : "个空闲",
      note: props.accountsFailed ? "账号列表读取失败" : `本轮参与 ${props.participating} 个 · 约 ${formatBalance.format(props.balance)} CU`,
      loading: props.accountsLoading, to: "/accounts"
    },
    {
      id: "routes", icon: Globe2, label: "探测加速通道",
      value: regional ? props.selectedRegions : "直连", unit: props.directOnly ? "公开接口" : regional ? "个区域" : "单路",
      note: props.directOnly ? "平台自动分配运行区域" : props.regionsFailed ? "区域信息暂不可用" :
        `代理池健康区域 ${props.healthyRegions} / ${props.regions} 个`,
      loading: props.regionsLoading, to: "/proxies"
    },
    {
      id: "wins", icon: Trophy, label: "近期抢卡战绩",
      value: props.hasTasks ? props.wins : "—", unit: props.hasTasks ? "次胜出" : "",
      note: !props.hasTasks ? "请检查任务列表" : props.winner ? `最近锁定 ${props.winner}` : "暂无胜出记录",
      loading: props.tasksLoading
    }
  ];
});
</script>

<template>
  <section class="race-overview" aria-label="抢卡概览">
    <component :is="item.to ? 'button' : 'div'" v-for="item in metrics" :key="item.id"
      class="metric-card" :class="[item.id, item.to ? 'nexus-card-hover' : 'nexus-card']"
      :type="item.to ? 'button' : undefined" :aria-busy="item.loading"
      :title="item.to ? (item.id === 'accounts' ? '查看账号' : '查看代理节点池') : undefined"
      @click="item.to && $router.push(item.to)">
      <BalanceOrbit v-if="item.id === 'activity'" class="race-orbit" />
      <span class="metric-label">
        <span class="metric-icon"><component :is="item.icon" aria-hidden="true" /></span>
        {{ item.label }}
        <ArrowUpRight v-if="item.to" aria-hidden="true" class="metric-arrow" />
      </span>
      <span v-if="item.loading" class="nexus-skeleton h-7 w-16 max-w-full" />
      <span v-else class="metric-value">
        <span class="nexus-display num-tabular">{{ item.value }}</span>
        <span v-if="item.unit" class="metric-unit">{{ item.unit }}</span>
      </span>
      <span class="metric-note">{{ item.loading ? "正在读取…" : item.note }}</span>
    </component>
  </section>
</template>

<style scoped>
.race-overview {
  display: grid;
  grid-template-columns: repeat(4, minmax(0, 1fr));
  gap: var(--nexus-section-gap);
}
.metric-card {
  display: flex;
  position: relative;
  isolation: isolate;
  flex-direction: column;
  gap: .4rem;
  padding: 1rem clamp(1rem, 1.45vw, 1.5rem);
  text-align: start;
  overflow: hidden;
  min-width: 0;
  color: var(--nexus-secondary);
  background-image: radial-gradient(ellipse at top right, rgb(var(--tint) / .09), transparent 64%);
}
.activity {
  --tint: 255 255 255;
  --icon: white;
  --nexus-text: white;
  --nexus-muted: #e5f1ff;
  --nexus-skeleton-base: rgb(255 255 255 / .2);
  background: linear-gradient(115deg, #102d61, #174fc2);
  border-color: rgb(95 156 245 / .3);
  color: white;
}
.race-orbit {
  position: absolute;
  z-index: -1;
  inset: 0 0 auto auto;
  pointer-events: none;
  width: 58%;
  height: 100%;
  mask-image: linear-gradient(90deg, transparent, black 68%), linear-gradient(0deg, transparent, black 42%);
  mask-composite: intersect;
}
.accounts { --tint: 16 185 129; --icon: var(--nexus-positive); }
.routes { --tint: 88 95 244; --icon: #5343c6; }
.wins { --tint: 245 158 11; --icon: #b45309; }
.dark .routes { --icon: #bbb4ff; }
.dark .wins { --icon: #fbbf24; }
.metric-label, .metric-value {
  display: flex;
  gap: .5rem;
  align-items: center;
  font-size: var(--nexus-label-size);
  font-weight: 600;
  line-height: 1.4;
}
.metric-icon {
  display: grid;
  place-items: center;
  width: 1.875rem;
  height: 1.875rem;
  flex: none;
  border-radius: 10px;
  color: var(--icon);
  background: rgb(var(--tint) / .13);
  box-shadow: inset 0 0 0 1px rgb(var(--tint) / .15);
}
.metric-icon svg { width: 1.125rem; height: 1.125rem; }
.metric-arrow { width: 1rem; height: 1rem; margin-left: auto; color: var(--nexus-muted); }
.metric-card:hover .metric-arrow { color: var(--nexus-accent); }
.metric-value {
  color: var(--nexus-text);
  align-items: baseline;
  flex-wrap: wrap;
  gap: .125rem .375rem;
  font-size: calc(2rem * var(--nexus-font-scale));
  line-height: 1.12;
}
.metric-unit, .metric-note {
  color: var(--nexus-muted);
  font-size: var(--race-small);
  font-weight: 500;
  line-height: 1.5;
  overflow-wrap: anywhere;
}
.metric-note { margin-top: auto; }
@container racer (max-width: 52rem) {
  .race-overview { grid-template-columns: repeat(2, minmax(0, 1fr)); gap: .625rem; }
  .metric-card { padding: .8rem; }
  .metric-value { font-size: calc(1.5rem * var(--nexus-font-scale)); }
}
@container racer (max-width: 36rem) {
  .race-overview { gap: .5rem; }
  .metric-card { gap: .25rem; padding: .625rem; }
  .metric-label { gap: .35rem; font-size: var(--race-small); }
  .metric-icon { width: 1.375rem; height: 1.375rem; border-radius: 7px; }
  .metric-icon svg { width: .9375rem; height: .9375rem; }
  .metric-arrow { display: none; }
  .metric-note { font-size: calc(.6875rem * var(--nexus-font-scale)); }
  .race-orbit { opacity: .5; }
}
@container racer (max-width: 21rem) {
  .metric-card { padding: .5rem; }
  .metric-value { font-size: calc(1.25rem * var(--nexus-font-scale)); }
  .metric-label { gap: .2rem; }
}
</style>
