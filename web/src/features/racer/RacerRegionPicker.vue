<script setup lang="ts">
// 多国家区域并发抢卡选择器子组件（延迟色点、单号并发区域数调节与未选国家防退化提醒）
import { AlertTriangle, Check, CheckCheck, Gauge, Globe, Info } from "lucide-vue-next";
import { computed } from "vue";
import type { components } from "@/shared/api/schema.generated";
import RegionFlag from "@/shared/components/RegionFlag.vue";
import { formatLatencyMs } from "@/shared/utils/format";
import "./racerPicker.css";

type RegionItem = NonNullable<components["schemas"]["OverviewOut"]["regions"]>[number];

const props = withDefaults(
  defineProps<{
    regions: RegionItem[];
    inputError: string;
    loading?: boolean;
    loadError?: boolean;
    multiRegionEnabled: boolean;
    regionCodes: string[];
    includeDirectRegion: boolean;
    regionProbeConcurrency?: number;
    staggerAccounts?: boolean;
    staggerEligibleCount?: number;
    continuousMode?: boolean;
    autoKeepAlive: boolean;
  }>(),
  { regionProbeConcurrency: 3, staggerAccounts: true, staggerEligibleCount: 0, continuousMode: true, loading: false, loadError: false }
);

const emit = defineEmits<{
  (e: "update:multiRegionEnabled", val: boolean): void;
  (e: "toggle-region", code: string): void;
  (e: "select-recommended"): void;
  (e: "update:includeDirectRegion", val: boolean): void;
  (e: "update:regionProbeConcurrency", val: number): void;
  (e: "update:staggerAccounts", val: boolean): void;
  (e: "update:autoKeepAlive", val: boolean): void;
  (e: "manage-proxies"): void;
  (e: "retry-proxies"): void;
}>();

const CONCURRENCY_OPTIONS = [1, 2, 3, 4, 5, 6] as const;

function latencyDotClass(r: RegionItem): string {
  if (r.healthy_nodes <= 0) return "bg-rose-500";
  const ms = r.best_latency_ms || 0;
  if (ms > 0 && ms < 600) return "bg-emerald-500";
  if (ms > 0 && ms < 1500) return "bg-amber-400";
  return "bg-rose-500";
}

function isSingleSlowRegion(r: RegionItem): boolean {
  return !r.self_loop_only && r.enabled_nodes === 1 && (r.best_latency_ms ?? 0) >= 1000;
}

function regionChoiceTitle(r: RegionItem): string | undefined {
  if (r.enabled_nodes <= 0) return "该地区当前无已启用代理节点";
  if (r.self_loop_only) return "该地区已启用节点与当前服务器同出口地址，开启本机直连时抢卡将自动去重";
  if (isSingleSlowRegion(r)) return "该地区仅 1 个已启用节点且延迟不低于 1 秒，断流时无同国备胎";
  if (r.has_stale_test) return "该地区尚未测活或测活记录已超过 24 小时未更新，建议先在代理节点池刷新延迟";
  return undefined;
}

const selectedRegionItems = computed(() =>
  props.regions.filter((r) => r.enabled_nodes > 0 && props.regionCodes.includes(r.region_code))
);

const selfLoopSelectedLabels = computed(() =>
  props.includeDirectRegion
    ? selectedRegionItems.value.filter((r) => r.self_loop_only).map((r) => r.region_label)
    : []
);

const staleSelectedLabels = computed(() =>
  selectedRegionItems.value.filter((r) => r.has_stale_test).map((r) => r.region_label)
);

const staggerWaveHint = computed(() => {
  const n = props.staggerEligibleCount ?? 0;
  if (n <= 1) return 1;
  if (n === 2) return 2;
  if (n === 3) return 3;
  if (n <= 8) return 4;
  return 5;
});
</script>

<template>
  <div class="race-picker">
    <div class="picker-row">
      <label class="switch-label">
        <input :checked="props.multiRegionEnabled" type="checkbox" class="picker-switch"
          @change="emit('update:multiRegionEnabled', ($event.target as HTMLInputElement).checked)" />
        多国家区域并发抢卡
      </label>
      <div class="picker-actions">
        <button v-if="props.regions.length > 0 && props.multiRegionEnabled" type="button" class="picker-link"
          @click="emit('select-recommended')">
          <CheckCheck aria-hidden="true" />全选推荐
        </button>
        <button type="button" class="picker-link subtle" @click="emit('manage-proxies')">管理订阅 →</button>
      </div>
    </div>

    <template v-if="props.multiRegionEnabled">
      <p class="region-help">最多选择 20 个地区。所选地区是请求出口，实际机房由 Colab 分配。</p>
      <p v-if="props.inputError" role="alert" class="picker-notice warning">
        <AlertTriangle aria-hidden="true" /><span>{{ props.inputError }}</span>
      </p>
      <div v-if="props.regions.length === 0" class="picker-empty">
        <span class="picker-art" aria-hidden="true"><Globe /></span>
        <template v-if="props.loadError">
          <p>代理地区列表加载失败，暂无法校验或选择代理地区。</p>
          <button type="button" class="picker-link" @click="emit('retry-proxies')">重新加载代理地区</button>
        </template>
        <p v-else-if="props.loading">正在加载可用代理地区列表…</p>
        <p v-else>尚无可选代理地区。{{ props.includeDirectRegion ? "当前将使用本机直连。" : "" }}可到「代理节点池」导入订阅。</p>
      </div>
      <template v-else>
        <div class="region-options">
          <button v-for="r in props.regions" :key="r.region_code" type="button"
            class="picker-option region-choice"
            :disabled="r.enabled_nodes <= 0 || (props.regionCodes.length >= 20 && !props.regionCodes.includes(r.region_code))"
            :title="regionChoiceTitle(r)"
            :aria-pressed="r.enabled_nodes > 0 && props.regionCodes.includes(r.region_code)"
            @click="emit('toggle-region', r.region_code)">
            <RegionFlag :code="r.region_code" size="sm" class="region-flag" />
            <span class="region-label">
              <span>{{ r.region_label }}</span>
              <span v-if="r.self_loop_only" class="region-tag loop">同本机</span>
              <span v-else-if="isSingleSlowRegion(r)" class="region-tag slow">单点慢</span>
            </span>
            <span class="region-latency num-tabular">
              <i aria-hidden="true" :class="latencyDotClass(r)" />
              {{ r.enabled_nodes <= 0 ? "已停用" : r.healthy_nodes > 0 ? formatLatencyMs(r.best_latency_ms) : `${r.enabled_nodes}点` }}
            </span>
            <span aria-hidden="true" class="picker-mark">
              <Check v-if="r.enabled_nodes > 0 && props.regionCodes.includes(r.region_code)" />
            </span>
          </button>
        </div>

        <div v-if="selfLoopSelectedLabels.length > 0" role="status" class="picker-notice">
          <Info aria-hidden="true" />
          <span>
            已选中的「{{ selfLoopSelectedLabels.join("、") }}」仅含同本机出口节点；当前已开启本机直连，抢卡将自动去重跳过以避免重复请求同机房。
          </span>
        </div>

        <div v-if="staleSelectedLabels.length > 0" role="status" class="picker-notice warning">
          <AlertTriangle aria-hidden="true" />
          <div class="picker-row">
            <span>「{{ staleSelectedLabels.slice(0, 4).join("、") }}{{ staleSelectedLabels.length > 4 ? ` 等 ${staleSelectedLabels.length} 区` : "" }}」尚未测活或测活记录已超过 24 小时未更新，建议刷新延迟以剔除死节点。</span>
            <button type="button" class="picker-link" @click="emit('manage-proxies')">前往刷新测活 →</button>
          </div>
        </div>

        <div v-if="props.regionCodes.length === 0 && props.includeDirectRegion" class="picker-notice warning">
          <AlertTriangle aria-hidden="true" />
          <div class="picker-row">
            <span>已允许本机直连。本次将从服务器直接申请。</span>
            <button type="button" class="picker-link" @click="emit('select-recommended')">一键全选推荐</button>
          </div>
        </div>

        <div class="picker-row concurrency">
          <span class="limit-label">
            <Gauge aria-hidden="true" />
            单账号每轮并发上限
          </span>
          <div class="limit-options">
            <button v-for="num in CONCURRENCY_OPTIONS" :key="num"
              type="button" :aria-pressed="props.regionProbeConcurrency === num"
              :title="`每个账号每轮最多并发 ${num} 路申请`"
              @click="emit('update:regionProbeConcurrency', num)">
              {{ num }}
            </button>
          </div>
        </div>
        <p class="region-help">
          每个账号每轮可并发 1～6 路，实际路数取决于可用出口和账号状态。首张卡胜出后取消其余申请，重复分配的卡会自动尝试释放。若释放未确认，请到显卡池核对计费。
        </p>
      </template>
    </template>

    <div class="picker-row routing-options">
      <label v-if="props.multiRegionEnabled" class="switch-label">
        <input :checked="props.includeDirectRegion" type="checkbox" class="picker-switch"
          @change="emit('update:includeDirectRegion', ($event.target as HTMLInputElement).checked)" />
        并发富余时保留本机直连
      </label>
      <span v-else class="direct-note"><Globe aria-hidden="true" />当前使用本机直连探测</span>

      <label v-if="props.continuousMode" class="switch-label"
        title="多账号持续抢卡时自动错峰分波滚动发车，消除谷歌约 30 秒长排队空窗">
        <input :checked="props.staggerAccounts" type="checkbox" class="picker-switch"
          @change="emit('update:staggerAccounts', ($event.target as HTMLInputElement).checked)" />
        多账号错峰发车
      </label>

      <label class="switch-label">
        <input :checked="props.autoKeepAlive" type="checkbox" class="picker-switch keep-alive"
          @change="emit('update:autoKeepAlive', ($event.target as HTMLInputElement).checked)" />
        胜出自动保活
      </label>
    </div>

    <p v-if="props.continuousMode && props.staggerAccounts && (props.staggerEligibleCount ?? 0) >= 2" class="region-help">
      已开启多账号错峰发车：当前 {{ props.staggerEligibleCount }} 个参与号将自动分为 {{ staggerWaveHint }} 波滚动探测，消除约 30 秒排队空窗；首张达标卡胜出后立即取消其余各波在途申请。
    </p>
  </div>
</template>

<style scoped>
.switch-label, .limit-label, .direct-note {
  display: inline-flex;
  align-items: center;
  gap: .5rem;
  font-weight: 550;
}
.switch-label {
  cursor: pointer;
  user-select: none;
  color: var(--nexus-text);
  min-height: 2rem;
}
.switch-label:hover { color: var(--nexus-accent); }
.picker-switch {
  appearance: none;
  flex-shrink: 0;
  cursor: pointer;
  box-sizing: border-box;
  display: grid;
  place-content: center start;
  width: 2.125rem;
  height: 1.25rem;
  border-radius: 1rem;
  padding: .1875rem;
  background-color: var(--nexus-muted);
}
.picker-switch::before {
  content: "";
  width: .875rem;
  height: .875rem;
  border-radius: 50%;
  background: white;
  box-shadow: 0 1px 2px rgb(0 0 0 / 15%);
}
.picker-switch:checked { background-color: var(--nexus-primary); }
.picker-switch.keep-alive:checked { background-color: #058467; }
.picker-switch:checked::before { transform: translateX(.875rem); }
@media (prefers-reduced-motion: no-preference) {
  .picker-switch { transition: background-color .15s; }
  .picker-switch::before { transition: transform .15s; }
}
@media (forced-colors: active) {
  .picker-switch { appearance: auto; width: 1.25rem; }
  .picker-switch::before { content: none; }
}
.region-help { color: var(--nexus-muted); line-height: 1.6; margin-top: -.25rem; }
.region-options {
  display: grid;
  gap: .5rem;
  grid-template-columns: repeat(auto-fill, minmax(min(100%, 12em), 1fr));
}
.region-choice {
  display: grid;
  align-items: center;
  grid-template-columns: auto 1fr auto;
  gap: .125rem .5rem;
  padding: .5rem .625rem;
  text-align: left;
}
.region-flag { grid-row: span 2; }
.region-label { display: flex; flex-wrap: wrap; align-items: center; gap: .25rem; font-size: 1.08em; font-weight: 600; }
.region-tag {
  display: inline-flex;
  align-items: center;
  padding: .06rem .32rem;
  border-radius: .35rem;
  font-size: .72em;
  font-weight: 600;
  line-height: 1.3;
}
.region-tag.loop { @apply bg-sky-500/12 text-sky-700 dark:text-sky-300; }
.region-tag.slow { @apply bg-amber-500/15 text-amber-800 dark:text-amber-300; }
.region-latency { display: flex; align-items: center; gap: .375rem; color: var(--nexus-secondary); grid-area: 2 / 2; }
.region-latency i { display: block; width: .375rem; height: .375rem; flex: none; border-radius: 50%; }
.region-choice .picker-mark { grid-area: 1 / 3 / 3; }
.limit-label { color: var(--nexus-text); }
.limit-label svg, .direct-note svg { color: var(--nexus-accent); width: 1rem; height: 1rem; flex: none; }
.limit-options {
  display: grid;
  grid-template-columns: repeat(6, minmax(0, 1fr));
  width: min(100%, 15rem);
  padding: .25rem;
  gap: .125rem;
  border-radius: .75rem;
  background: var(--nexus-elevated);
}
.limit-options button {
  display: grid;
  place-items: center;
  min-height: 2rem;
  border-radius: .5rem;
  font: 650 1.1em/1 var(--nexus-display);
}
.limit-options button:hover { color: var(--nexus-accent); background: var(--nexus-surface); }
.limit-options [aria-pressed="true"], .limit-options [aria-pressed="true"]:hover {
  background: var(--nexus-primary);
  color: white;
  box-shadow: var(--nexus-shadow-glow);
}
.routing-options { border-top: 1px solid var(--nexus-border); padding-top: .625rem; }
@container picker (max-width: 27rem) {
  .limit-options { width: 100%; }
  .routing-options { align-items: stretch; }
  .routing-options .switch-label { flex-direction: row-reverse; justify-content: space-between; width: 100%; }
  .region-options { grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .region-choice { gap: .125rem .375rem; padding-inline: .5rem; }
}
@container picker (max-width: 18rem) {
  .region-choice { grid-template-columns: auto minmax(0, 1fr) auto; }
  .region-flag { grid-row: 1; }
  .region-latency { grid-column: 1 / -1; }
  .region-choice .picker-mark { grid-row: 1; }
}
@container picker (max-width: 14rem) {
  .region-options { grid-template-columns: minmax(0, 1fr); }
}
@media (max-width: 639px), (pointer: coarse) {
  .switch-label, .limit-options button { min-height: 2.75rem; }
}
</style>
