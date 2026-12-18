<script setup lang="ts">
import { AlertTriangle, Check, Info, LockKeyhole, RotateCcw, UserPlus } from "lucide-vue-next";
import { computed } from "vue";
import { deniedFamilies } from "../accounts/gpuEligibility";
import HardwareRecheck from "../accounts/HardwareRecheck.vue";
import AccountOrbit from "@/features/accounts/AccountOrbit.vue";
import { useRouter } from "vue-router";
import type { components } from "@/shared/api/schema.generated";
import { useUiStore } from "@/shared/stores/uiStore";
import { maskAccountAlias } from "@/shared/utils/format";
import { accountRestrictions, balanceLabel, canRaceNormally, isPublicGrantAccount } from "./racerAccounts";
import "./racerPicker.css";

type Account = components["schemas"]["AccountOut"];

const props = defineProps<{
  checkedAt: number;
  gpuTargets: string[];
  accounts: Account[];
  recheckIds: ReadonlySet<string>;
  syncingAccountIds: ReadonlySet<string>;
  selectedAccountIds: string[] | null;
  healthyCount: number;
  poolEligibleCount: number;
  publicOnlyCount: number;
  solePublicAccountId?: string | null;
  hasZeroBalance: boolean;
  participatingCount: number;
  skippedAccountCount: number;
  mixedPublicAccounts: boolean;
  isZeroAccounts: boolean;
}>();
const emit = defineEmits<{ toggle: [account: Account]; reset: []; "select-single": [accountId: string]; sync: [id: string] }>();
const router = useRouter();
const ui = useUiStore();

const choices = computed(() => props.accounts.map(acc => {
  const recheck = props.recheckIds.has(acc.id);
  const denied = deniedFamilies(acc, props.gpuTargets);
  const reasons = recheck ? [`核对占用 · ${acc.active_gpu_count} 张`] : accountRestrictions(acc, props.checkedAt);
  return { acc, denied, summary: reasons.join(" · "), selectable: recheck || canRaceNormally(acc, props.checkedAt) };
}));

const showSingleAccountPoolHint = computed(() => {
  if (props.selectedAccountIds === null || props.selectedAccountIds.length !== 1) return false;
  if (props.poolEligibleCount <= 1 || props.mixedPublicAccounts) return false;
  const only = props.accounts.find((a) => a.id === props.selectedAccountIds?.[0]);
  return Boolean(only && !isPublicGrantAccount(only));
});

function accountChannelTag(acc: Account): string {
  if (isPublicGrantAccount(acc)) return "公开直连";
  if (acc.cli_managed) return "CLI多区域";
  return "多区域";
}
</script>

<template>
  <div class="race-picker">
    <div class="picker-row">
      <h3 class="race-step"><span>02</span>参与算力账号</h3>
      <div class="picker-actions">
        <span class="picker-total" role="status">
          {{ selectedAccountIds === null ? `默认全池 ${poolEligibleCount} 个` : `已指定 ${selectedAccountIds.length} 个` }}
        </span>
        <button v-if="selectedAccountIds !== null" type="button" class="picker-link" @click="emit('reset')">
          <RotateCcw aria-hidden="true" />恢复全池
        </button>
      </div>
    </div>

    <div v-if="isZeroAccounts" data-testid="racer-zero-account-guide" class="picker-empty">
      <span class="picker-art" aria-hidden="true"><UserPlus /></span>
      <div>
        <p class="font-semibold text-nexus-text">尚未接入可用算力账号</p>
        <p>抢卡需要至少 1 个算力账号。请先到「账号」页面完成原生命令行授权。</p>
      </div>
      <button type="button" class="nexus-btn-primary" @click="router.push('/accounts')">前往接入首个账号 →</button>
    </div>

    <div v-else class="account-options" :class="{ compact: accounts.every(a => a.alias.length <= 3) }">
      <div v-for="({ acc, denied, summary, selectable }, index) in choices" :key="acc.id" class="account-row">
        <button
          type="button"
          class="picker-option account-choice"
          :data-planet="index % 6"
          :disabled="!selectable"
          :aria-pressed="selectedAccountIds?.includes(acc.id) ?? false"
          @click="emit('toggle', acc)"
        >
          <span class="account-symbol" aria-hidden="true"><AccountOrbit :index="index" /></span>
          <span class="account-title">
            <strong>{{ maskAccountAlias(acc.alias, ui.privacyMask) }}</strong>
            <span>
              <span v-if="summary" class="occupied">{{ summary }}</span>
              <span v-else class="account-balance num-tabular">{{ balanceLabel(acc, false) }}</span>
              <span v-if="denied.length" class="occupied"> · {{ denied.join("、") }} 无权限</span>
            </span>
          </span>
          <span class="channel" :class="{ native: acc.cli_managed && !acc.cli_web_oauth }">
            {{ accountChannelTag(acc) }}
          </span>
          <span v-if="selectable" class="picker-mark" aria-hidden="true">
            <Check v-if="selectedAccountIds?.includes(acc.id)" />
          </span>
          <LockKeyhole v-else aria-hidden="true" class="account-lock" />
        </button>
        <HardwareRecheck v-if="denied.length" :account-id="acc.id" :checked-at="acc.entitlements?.hardware_checked_at"
          :pending="syncingAccountIds.has(acc.id)" @sync="emit('sync', acc.id)" />
      </div>
    </div>

    <div v-if="showSingleAccountPoolHint" role="status" class="picker-notice">
      <Info aria-hidden="true" />
      <div class="picker-row">
        <span>当前仅指定 1 个账号抢卡，算力池还有其余 {{ poolEligibleCount - 1 }} 个可用多区域账号未参与，启用全池并发可显著提高抢卡命中率。</span>
        <button type="button" class="picker-link" @click="emit('reset')">一键全选全池（{{ poolEligibleCount }} 个）</button>
      </div>
    </div>
    <p v-if="recheckIds.size > 0" class="picker-notice">
      <Info aria-hidden="true" />
      <span>如显卡已释放，可选中「核对占用」账号。启动时先查官方清单，云端仍有实例或消费时不会申请。<strong v-if="selectedAccountIds?.some(id => recheckIds.has(id))">核对通过后会再申请一张新卡，原池记录会保留。</strong></span>
    </p>
    <p v-if="selectedAccountIds === null && poolEligibleCount === 0 && publicOnlyCount > 0" role="status" class="picker-notice warning">
      <Info aria-hidden="true" />
      <span>
        当前仅剩 {{ publicOnlyCount }} 个通过云端公开接口直连的账号，不可用于全池模式；请点击上方单个账号直连启动，或使用<RouterLink to="/racer?single=1">单账号单次申请</RouterLink>。
        <button v-if="solePublicAccountId" type="button" class="picker-link ml-1 inline" @click="emit('select-single', solePublicAccountId)">
          选中该直连账号
        </button>
      </span>
    </p>
    <p v-else-if="hasZeroBalance && !participatingCount" role="status" class="picker-notice">
      <Info aria-hidden="true" />
      <span>已同步为 0 CU 的账号可在<RouterLink to="/racer?zero_cu_t4=1">零余额档位</RouterLink>单次申请标准 T4。</span>
    </p>
    <p v-else-if="accounts.length && !participatingCount" role="status" class="picker-notice">
      <Info aria-hidden="true" />
      <span>
        {{ selectedAccountIds === null ? "当前没有可参与抢卡的空闲账号。" : "指定范围内没有可参与的空闲账号，请重新选择或恢复全池。" }}
        <RouterLink to="/gpu-pool">查看显卡池</RouterLink>
      </span>
    </p>
    <p v-else-if="skippedAccountCount" role="status" class="picker-notice">
      <Info aria-hidden="true" />
      <span>已跳过 {{ skippedAccountCount }} 个已占用或不可用的指定账号。</span>
    </p>
    <p v-if="mixedPublicAccounts" role="alert" class="picker-notice warning">
      <AlertTriangle aria-hidden="true" /><span>请单独选择一个通过云端公开接口申请的账号。</span>
    </p>
    <p v-else-if="selectedAccountIds === null && poolEligibleCount > 0 && publicOnlyCount > 0" class="picker-notice">
      <Info aria-hidden="true" />
      <span>当前默认全池仅调度 {{ poolEligibleCount }} 个多区域账号；另有 {{ publicOnlyCount }} 个云端公开接口直连账号需单独点选，也可使用<RouterLink to="/racer?single=1">单账号单次申请</RouterLink>。</span>
    </p>
    <p v-else-if="accounts.some(isPublicGrantAccount) && !(selectedAccountIds === null && poolEligibleCount === 0 && publicOnlyCount > 0)" class="picker-notice">
      <Info aria-hidden="true" />
      <span>通过云端公开接口直接申请的账号需单独选择，也可使用<RouterLink to="/racer?single=1">单账号单次申请</RouterLink>。</span>
    </p>
  </div>
</template>

<style scoped>
.picker-total { font-variant-numeric: tabular-nums; }
.account-options {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(min(100%, 19em), 1fr));
  gap: .5rem;
}
.account-row { min-width: 0; display: flex; flex-direction: column; }
.account-row .hardware-recheck { margin-inline: .375rem; }
.account-choice {
  flex: 1;
  --planet-main: #2864ed;
  --planet-light: #8bdcff;
  --planet-shadow: #303bd2;
  display: grid;
  grid-template-columns: 2.125rem minmax(0, 1fr) auto 1rem;
  align-items: center;
  gap: .5rem;
  padding: .5rem .625rem;
  text-align: left;
}
.account-choice[data-planet="1"] { --planet-main: #009f9d; --planet-light: #85f5cc; --planet-shadow: #0862a4; }
.account-choice[data-planet="2"] { --planet-main: #8360e8; --planet-light: #f8b7ff; --planet-shadow: #5136be; }
.account-choice[data-planet="3"] { --planet-main: #eb8734; --planet-light: #ffe797; --planet-shadow: #d24d28; }
.account-choice[data-planet="4"] { --planet-main: #128bd9; --planet-light: #a7edf7; --planet-shadow: #2050b5; }
.account-choice[data-planet="5"] { --planet-main: #dc5d84; --planet-light: #ffcede; --planet-shadow: #b43a7d; }
.account-symbol { position: relative; }
.account-symbol::after {
  content: "";
  position: absolute;
  right: 0;
  bottom: 0;
  width: .625rem;
  height: .625rem;
  border: 2px solid var(--nexus-surface);
  border-radius: 50%;
  background: #10b981;
}
.account-title { min-width: 0; display: grid; justify-items: start; gap: .125rem; }
.account-title strong { font-size: 1.15em; font-weight: 650; line-height: 1.35; }
.account-balance { color: var(--nexus-secondary); }
.channel {
  border-radius: .375rem;
  padding: .125rem .375rem;
  background: var(--nexus-elevated);
  color: var(--nexus-secondary);
  font-size: .94em;
  font-weight: 550;
}
.channel.native { background: var(--nexus-accent-soft); color: var(--nexus-accent); }
.account-choice[aria-pressed="true"] .channel { background: var(--nexus-surface); }
.account-choice:disabled { background: var(--nexus-bg); color: var(--nexus-secondary); cursor: not-allowed; }
.account-choice:disabled .account-symbol { filter: saturate(.45); }
.account-choice:disabled .account-symbol::after { background: #f59e0b; }
.account-choice:disabled .channel { background: var(--nexus-elevated); color: var(--nexus-secondary); }
.occupied { @apply inline-block text-amber-800 dark:text-amber-300; }
.account-lock { width: .94rem; height: .94rem; color: var(--nexus-muted); }
@container picker (max-width: 46em) {
  .account-choice { grid-template-columns: 1.75rem minmax(0, 1fr) auto 1rem; padding: .5rem; gap: .375rem; }
  .channel { padding: .125rem .25rem; }
}
@container picker (min-width: 25em) and (max-width: 39em) {
  .account-options.compact { grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .compact .account-choice { grid-template-columns: 1.4rem minmax(0, 1fr) auto 1rem; gap: .25rem; }
  .compact .account-title { display: contents; }
  .compact .account-title strong { grid-area: 1 / 2; }
  .compact .account-title > span { grid-area: 2 / 1 / 3 / -1; }
  .compact .channel { grid-area: 1 / 3; font-size: .875em; }
}
</style>
