<script setup lang="ts">
import { computed, ref, watch } from "vue";
import { HeartPulse, Info, LoaderCircle, TriangleAlert, UserRound, Zap } from "lucide-vue-next";
import GpuIllustration from "@/features/accounts/GpuIllustration.vue";
import HardwareRecheck from "../accounts/HardwareRecheck.vue";
import type { components } from "@/shared/api/schema.generated";
import { useUiStore } from "@/shared/stores/uiStore";
import { maskAccountAlias } from "@/shared/utils/format";

const props = defineProps<{
  accounts: components["schemas"]["AccountOut"][];
  denied: components["schemas"]["AccountOut"][];
  syncingAccountIds: ReadonlySet<string>;
  simulation: boolean;
  loading: boolean;
  unavailable: boolean;
  pending: boolean;
  initialAccountId?: string;
}>();
const emit = defineEmits<{ submit: [accountId: string, autoKeepAlive: boolean]; sync: [id: string] }>();
const ui = useUiStore();
const accountId = ref("");
const autoKeepAlive = ref(true);
const selected = computed(() => props.accounts.find((account) => account.id === accountId.value));

watch(
  () => [props.initialAccountId, props.accounts] as const,
  ([initialId, list]) => {
    if (!initialId) return;
    if (list.some((account) => account.id === initialId)) {
      accountId.value = initialId;
    }
  },
  { immediate: true }
);
</script>

<template>
  <form class="nexus-card zero-t4"
    @submit.prevent="selected && !pending && emit('submit', selected.id, autoKeepAlive)">
    <header class="zero-header">
      <GpuIllustration source="colab" :inactive="false" class="zero-art" />
      <div>
        <h2 class="text-base font-semibold text-nexus-text">零余额 T4 单次申请</h2>
        <div class="zero-specs"><span>16 GB 显存</span><span>本机直连</span><span>单路 · 仅 1 轮</span></div>
      </div>
    </header>
    <div class="zero-body">
      <p>提交前会核对所选账号的余额。确认是 0 CU 后，直连申请一次标准 T4。配额不足即停止。</p>
      <label class="grid min-w-0 gap-2">
        <span id="zero-cu-account-label" class="zero-label">
          <UserRound aria-hidden="true" /> 零余额账号
        </span>
        <select v-model="accountId" aria-labelledby="zero-cu-account-label" class="nexus-select min-h-11 w-full min-w-0"
          :disabled="loading || unavailable || !accounts.length || pending">
          <option disabled value="">请选择本次申请的账号</option>
          <option v-for="account in accounts" :key="account.id" :value="account.id">{{ maskAccountAlias(account.alias, ui.privacyMask) }} · 0 CU</option>
        </select>
      </label>
      <HardwareRecheck v-for="account in denied" :key="account.id" :account-id="account.id" :checked-at="account.entitlements?.hardware_checked_at"
        :pending="syncingAccountIds.has(account.id)" @sync="emit('sync', account.id)">
        {{ maskAccountAlias(account.alias, ui.privacyMask) }} · T4 无权限 ·
      </HardwareRecheck>
      <p v-if="!loading && !unavailable && !accounts.length && !denied.length" role="status" class="zero-note">
        暂无符合条件的账号。请在<RouterLink to="/accounts" class="font-semibold text-nexus-accent underline underline-offset-2">账号页</RouterLink>同步余额。账号须健康、空闲且余额为 0 CU<span v-if="!simulation">，并已通过原生命令行授权</span>。
      </p>
      <div class="zero-monitor">
        <label class="zero-label">
          <HeartPulse aria-hidden="true" /> 自动保活
          <input v-model="autoKeepAlive" type="checkbox" aria-describedby="zero-cu-monitor-help" :disabled="pending" />
        </label>
        <p id="zero-cu-monitor-help">获卡后定期查看 Google 官方会话是否在线。Google 仍可回收空闲实例。</p>
      </div>
      <p v-if="simulation" class="quota-note simulation">
        <Info aria-hidden="true" />
        <span>当前为演练模式，仅模拟本次申请。</span>
      </p>
      <p v-else class="quota-note">
        <TriangleAlert aria-hidden="true" />
        <span>Google 在分配时决定配额和计费。查询余额与申请是两个步骤，官方接口无法锁定免费配额。</span>
      </p>
      <button type="submit" :disabled="!selected || pending || loading || unavailable" :aria-busy="pending"
        class="nexus-btn-primary min-h-11 w-full">
        <LoaderCircle v-if="pending" aria-hidden="true" class="h-4 w-4 motion-safe:animate-spin" />
        <Zap v-else aria-hidden="true" class="h-4 w-4" />
        {{ pending ? "提交中…" : "申请一次 T4" }}
      </button>
    </div>
  </form>
</template>

<style scoped>
.zero-t4 {
  --t4-padding: clamp(.875rem, 3vw, 1.25rem);
  min-width: 0;
  color: var(--nexus-secondary);
  font-size: var(--nexus-label-size);
  line-height: 1.65;
  overflow-wrap: anywhere;
  container: zero-t4 / inline-size;
}
.zero-header {
  display: flex;
  align-items: center;
  gap: .875rem;
  padding: 1rem var(--t4-padding);
  border-radius: var(--nexus-radius) var(--nexus-radius) 0 0;
  border-bottom: 1px solid var(--nexus-border);
  background: linear-gradient(110deg, var(--nexus-accent-soft), rgb(var(--nexus-accent-rgb) / .02));
}
.zero-header .zero-art { width: 4.5rem; flex: none; }
.zero-specs { display: flex; flex-wrap: wrap; gap: .25rem .625rem; margin-top: .25rem; font-size: .94em; }
.zero-specs span { white-space: nowrap; }
.zero-specs span:first-child { color: var(--nexus-accent); font-weight: 600; }
.zero-body {
  display: grid;
  grid-template-columns: minmax(0, 1fr);
  gap: 1rem;
  padding: var(--t4-padding);
}
.zero-label { display: flex; align-items: center; gap: .45rem; color: var(--nexus-text); font-weight: 600; }
.zero-label svg, .quota-note svg { width: 1rem; height: 1rem; flex: none; }
.zero-label svg { color: var(--nexus-accent); }
.zero-note { margin-top: -.5rem; }
.zero-monitor {
  border: 1px solid var(--nexus-border);
  background: rgb(var(--nexus-elevated-rgb) / .6);
  border-radius: .75rem;
  padding: .125rem .875rem .75rem;
}
.zero-monitor label { cursor: pointer; min-height: 2.75rem; }
.zero-monitor label svg { color: var(--nexus-positive); }
.zero-monitor input {
  cursor: pointer;
  appearance: none;
  width: 2.375rem;
  height: 1.375rem;
  margin-inline-start: auto;
  border-radius: 2rem;
  padding: .1875rem;
  background: var(--nexus-muted);
}
.zero-monitor input::before {
  display: block;
  content: "";
  width: 1rem;
  height: 1rem;
  border-radius: 50%;
  background: white;
  box-shadow: 0 1px 3px rgb(0 0 0 / .2);
}
.zero-monitor input:checked { background: #078263; }
.zero-monitor input:checked::before { transform: translateX(1rem); }
.zero-monitor input:disabled { cursor: not-allowed; opacity: .6; }
@media (prefers-reduced-motion: no-preference) {
  .zero-monitor input::before { transition: transform var(--nexus-speed) var(--nexus-ease); }
}
@media (forced-colors: active) {
  .zero-monitor input { appearance: auto; }
  .zero-monitor input::before { display: none; }
}
.quota-note {
  @apply flex items-start gap-2 rounded-xl bg-amber-500/10 px-3 py-2.5 text-amber-800 dark:text-amber-300;
}
.quota-note svg { margin-top: .18em; }
.quota-note.simulation { color: var(--nexus-accent); background: var(--nexus-accent-soft); }
@container zero-t4 (max-width: 23rem) {
  .zero-header { gap: .625rem; }
  .zero-header .zero-art { width: 3.25rem; }
  .zero-body { gap: .75rem; }
}
</style>
