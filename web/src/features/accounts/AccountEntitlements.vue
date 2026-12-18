<script setup lang="ts">
import { computed } from "vue";
import { Check, Clock3, Crown, LockKeyhole, Pencil, ShieldCheck } from "lucide-vue-next";
import { formatAsyncQuotaSource, isOfficialCliAccount, readAccountAsyncQuota } from "@/shared/api/asyncQuota";
import type { components } from "@/shared/api/schema.generated";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatDateTime, maskPrivacyText, maskSensitive } from "@/shared/utils/format";
import { accountPlan, monthlyLabel } from "./accountPlans";
import { deniedFamilies, gpuEligibility, gpuFamilies } from "./gpuEligibility";
import HardwareRecheck from "./HardwareRecheck.vue";

type AccountOut = components["schemas"]["AccountOut"];
const props = defineProps<{ account: AccountOut; alias: string; authorization: string; syncing: boolean }>();
const emit = defineEmits<{ edit: []; close: []; sync: [] }>();

const rights = computed(() => props.account.entitlements);
const plan = computed(() => accountPlan(props.account));
const ui = useUiStore();
const planSummary = computed(() => {
  const { source, filter } = plan.value;
  if (filter !== "suggested") return source === "手动" ? "手动标注" : source || "可在 Google One 核对套餐";
  const { plan_status: status, matched_months: months } = rights.value ?? {};
  if (status === "upgraded") return source + " · 可能升级";
  if (status === "downgraded") return source + " · 可能降级";
  return months ? `${source} · 匹配 ${months} 个月` : source;
});
const planReason = computed(() => {
  const reason = rights.value?.plan_reason || (plan.value.filter === "suggested" && rights.value?.suggestion_reason);
  if (!reason) return plan.value.filter === "unknown" ? "历史记录不足，还无法识别 Google AI 套餐。" : "";
  return maskPrivacyText(reason, ui.privacyMask, [
    { value: props.account.alias, kind: "alias" },
    { value: props.account.email, kind: "email" }
  ]);
});
const forecast = computed(() => {
  const { next_grant_at: at, next_grant_cu: amount } = rights.value ?? {};
  if (!at || !Number.isFinite(Date.parse(at)) || !amount || !Number.isFinite(amount) || amount <= 0) return null;
  if (["unknown", "review", "none"].includes(plan.value.filter)) return null;
  return { at, amount };
});
const evidence = computed(() => rights.value?.plan_evidence?.slice(0, 3) ?? []);
function cu(value: number | null | undefined) {
  return value != null && Number.isFinite(value) ? value.toLocaleString("zh-CN", { maximumFractionDigits: 4 }) : "—";
}

const colabNames: Record<string, string> = {
  free: "Colab 免费版",
  pro: "Colab Pro",
  pro_plus: "Colab Pro+"
};
const colab = computed(() => colabNames[rights.value?.subscription_tier || ""]);
const asyncQuota = computed(() => readAccountAsyncQuota(props.account));
const showAsyncQuota = computed(() => isOfficialCliAccount(props.account) && Boolean(asyncQuota.value.status || asyncQuota.value.projectId));
const asyncStatusLabel = computed(() => {
  switch (asyncQuota.value.status) {
    case "ready": return "异步抢卡已就绪";
    case "tos_required": return "需同意谷歌云服务条款";
    case "unavailable": return "暂不可用（自动走同步接口）";
    case "disabled": return "未启用";
    default: return "待检测";
  }
});
const asyncSourceLabel = computed(() => formatAsyncQuotaSource(asyncQuota.value.source));
const asyncProjectDisplay = computed(() => asyncQuota.value.projectId ? maskSensitive(asyncQuota.value.projectId, ui.privacyMask) : "");
const subscriptionHint = computed(() => {
  switch (rights.value?.subscription_status) {
    case "ok": return "Google 官方查询";
    case "api_disabled": return "当前授权项目未启用订阅查询";
    case "permission_denied": return "当前授权缺少订阅查询权限";
    case "unavailable": return "上次查询失败";
    default: return "暂未取得官方档位";
  }
});

const fresh = computed(() => rights.value?.hardware_status === "ok" && rights.value.hardware_fresh);
const available = computed(() => {
  const list = rights.value?.eligible_gpus;
  if (!list) return null;
  return fresh.value
    ? list.filter(name => gpuEligibility(props.account, name) !== "denied")
    : list.filter(name => !rights.value?.ineligible_gpus?.includes(name));
});
const denied = computed(() => fresh.value
  ? deniedFamilies(props.account)
  : rights.value?.ineligible_gpus ?? []);
const unknown = computed(() => fresh.value
  ? gpuFamilies.filter(name => gpuEligibility(props.account, name) === "unknown") : []);
const hardwareLabel = computed(() => {
  if (fresh.value) return "Google 官方清单";
  if (rights.value?.hardware_checked_at) return "历史记录 · 待更新";
  return "待同步";
});
const hardware = computed(() => [
  { label: fresh.value ? "可申请 GPU" : "上次允许 GPU", items: available.value, locked: false },
  { label: fresh.value ? "无权限 GPU" : "上次排除 GPU", items: denied.value, locked: true },
  { label: fresh.value ? "可申请 TPU" : "上次允许 TPU", items: rights.value?.eligible_tpus, locked: false },
  { label: fresh.value ? "无权限 TPU" : "上次排除 TPU", items: rights.value?.ineligible_tpus, locked: true }
].filter(row => !row.locked || row.items?.length));
</script>

<template>
  <ModalDialog open size="md" :title="`账号权益 · ${alias}`" @close="emit('close')">
    <template #icon><ShieldCheck class="size-5 text-nexus-accent" aria-hidden="true" /></template>
    <div class="rights-body">
      <div class="plan-band">
        <span class="plan-symbol"><Crown class="size-5" aria-hidden="true" /></span>
        <div class="plan-title">
          <strong>{{ plan.label }}</strong>
          <span>{{ planSummary }}</span>
        </div>
        <div v-if="plan.monthly" class="plan-quota">
          <strong class="num-tabular">{{ monthlyLabel(plan.monthly) }}</strong>
          <span>每月参考额度</span>
        </div>
      </div>
      <div v-if="plan.filter !== 'none'" class="plan-forecast" role="group" aria-label="预计下次到账">
        <span>预计下次到账</span>
        <template v-if="forecast">
          <time :datetime="forecast.at" class="num-tabular">{{ formatDateTime(forecast.at).slice(0, 16) }}（本地时间）</time>
          <strong class="num-tabular">{{ cu(forecast.amount) }} CU</strong>
        </template>
        <span v-else>暂无法预计</span>
      </div>
      <p v-if="planReason" class="plan-note"><strong>识别依据</strong>{{ planReason }}</p>
      <p v-if="plan.monthly || forecast" class="plan-note">{{ plan.monthly ? "试用期不含此额度，" : "" }}实际到账以 Google 为准。</p>
      <details v-if="evidence.length" class="plan-evidence">
        <summary>账单明细 · 最近 {{ evidence.length }} 笔</summary>
        <p>按余额净变动和同期消耗估算到账，只计入已核实的到期额度。记录按本地时区显示，实际到账可能更早。</p>
        <ul class="num-tabular">
          <li v-for="row in evidence" :key="row.observed_at">
            <div>
              <time :datetime="row.observed_at">{{ formatDateTime(row.observed_at).slice(0, 16) }}</time>
              <strong>估算到账 {{ cu(row.estimated_cu) }} CU</strong>
            </div>
            <div>
              <span>余额净变动 {{ cu(row.net_cu) }} CU</span>
              <span>{{ row.usage_estimated ? "估算消耗" : "消耗" }} {{ cu(row.usage_cu) }} CU</span>
              <span v-if="row.expired_cu > 0">已核实到期 {{ cu(row.expired_cu) }} CU</span>
            </div>
          </li>
        </ul>
      </details>
      <dl class="source-info">
        <dt>授权方式</dt><dd>{{ authorization }}</dd>
        <dt>Colab 订阅</dt>
        <dd>
          <strong v-if="colab">{{ rights?.subscription_status === "ok" ? colab : "上次 " + colab }}</strong>
          <span>{{ subscriptionHint }}</span>
          <time v-if="rights?.subscription_checked_at" class="num-tabular">{{ formatDateTime(rights.subscription_checked_at) }}</time>
        </dd>
        <template v-if="showAsyncQuota">
          <dt>异步抢卡</dt>
          <dd>
            <strong>{{ asyncStatusLabel }}</strong>
            <span v-if="asyncSourceLabel">{{ asyncSourceLabel }}</span>
            <span v-if="asyncProjectDisplay" class="font-mono">{{ asyncProjectDisplay }}</span>
            <time v-if="asyncQuota.checkedAt" class="num-tabular">{{ formatDateTime(asyncQuota.checkedAt) }}</time>
          </dd>
        </template>
      </dl>
      <section aria-label="硬件申请资格" :class="{ current: fresh }">
        <div class="hardware-heading">
          <h4>硬件申请资格</h4><span>{{ hardwareLabel }}</span>
        </div>
        <dl class="hardware-list">
          <template v-for="row in hardware" :key="row.label">
            <dt>{{ row.label }}</dt>
            <dd>
              <span v-if="!row.items?.length">{{ row.items ? "暂无" : "未知" }}</span>
              <span v-for="code in row.items" :key="code" class="device" :class="{ allowed: !row.locked }">
                <LockKeyhole v-if="fresh && row.locked" aria-hidden="true" />
                <Check v-else-if="fresh" aria-hidden="true" />
                {{ code }}
              </span>
            </dd>
          </template>
        </dl>
        <p v-if="unknown.length">{{ unknown.join("、") }} 权限待核对，仍可尝试申请。</p>
        <p>{{ fresh ? "可申请不代表有库存，A100 显存以分配结果为准。" : "当前权限待核对，仍可尝试申请。" }}</p>
      </section>
    </div>
    <template #footer>
      <div class="rights-footer">
        <HardwareRecheck v-if="!fresh || denied.length || unknown.length || rights?.ineligible_tpus?.length"
          :account-id="account.id" :checked-at="rights?.hardware_checked_at" :pending="syncing" @sync="emit('sync')">
          上次同步 ·
        </HardwareRecheck>
        <span v-else><Clock3 class="size-3.5" aria-hidden="true" />上次同步
          <time class="num-tabular">{{ rights?.hardware_checked_at ? formatDateTime(rights.hardware_checked_at) : "尚未成功同步" }}</time>
        </span>
        <button type="button" class="nexus-btn-primary" @click="emit('edit')">
          <Pencil class="size-4" aria-hidden="true" />设置套餐
        </button>
      </div>
    </template>
  </ModalDialog>
</template>

<style scoped>
.rights-body, .rights-footer {
  font-size: var(--nexus-label-size);
  color: var(--nexus-secondary);
  line-height: 1.6;
  overflow-wrap: anywhere;
}
.plan-band, .hardware-heading, .rights-footer {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: .625rem;
}
.plan-band {
  border-radius: var(--nexus-control-radius);
  padding: 1rem;
  background: var(--nexus-accent-soft);
}
.plan-symbol {
  display: grid;
  place-items: center;
  width: 2.5rem;
  aspect-ratio: 1;
  border-radius: 50%;
  background: var(--nexus-surface);
  color: var(--nexus-accent);
}
.plan-title { flex: 1 1 9rem; }
.plan-quota { text-align: end; }
.plan-band strong, .hardware-heading h4 {
  display: block;
  color: var(--nexus-text);
  font-size: 1.15em;
  font-weight: 650;
}
.plan-quota strong { color: var(--nexus-accent); font-family: var(--nexus-display); }
.plan-forecast, .plan-evidence li > div {
  display: flex;
  flex-wrap: wrap;
  align-items: baseline;
  gap: .125rem .75rem;
}
.plan-forecast { margin-top: .875rem; }
.plan-forecast time, .plan-forecast strong, .plan-evidence li > div:first-child { color: var(--nexus-text); }
.plan-forecast strong, .plan-evidence li > div:first-child strong { margin-left: auto; font-weight: 650; }
.plan-note { margin-top: .375rem; }
.plan-note strong { color: var(--nexus-text); font-weight: 600; margin-right: .5em; }
.plan-evidence summary {
  cursor: pointer;
  margin-block: .375rem;
  border-radius: .375rem;
  padding-block: .5rem;
  font-weight: 550;
  color: var(--nexus-accent);
}
.plan-evidence ul {
  margin-top: .5rem;
  background: var(--nexus-elevated);
  border-radius: var(--nexus-control-radius);
  padding-inline: .75rem;
}
.plan-evidence li { padding-block: .625rem; }
.plan-evidence li + li { border-top: 1px solid var(--nexus-border); }
.plan-evidence li > div + div { margin-top: .25rem; font-size: .925em; }
.rights-body dl {
  display: grid;
  grid-template-columns: 6em minmax(0, 1fr);
  gap: .75rem .625rem;
  margin-block: 1rem;
}
.rights-body dd { display: flex; align-items: center; flex-wrap: wrap; gap: .375rem; color: var(--nexus-text); }
.source-info dd strong { font-weight: 600; }
.source-info dd time { width: 100%; color: var(--nexus-muted); }
.rights-body section { border-top: 1px solid var(--nexus-border); padding-top: 1rem; }
.hardware-heading span, .rights-body p, .rights-footer span { font-size: .925em; }
.hardware-list dt { padding-block: .15rem; }
.device, .rights-footer span { display: inline-flex; align-items: center; gap: .3rem; }
.device {
  border-radius: .4rem;
  padding: .15rem .55rem;
  background: var(--nexus-elevated);
  color: var(--nexus-secondary);
  font-weight: 600;
}
.device svg { width: 1em; height: 1em; }
.current .device.allowed {
  color: var(--nexus-positive);
  background: color-mix(in srgb, var(--nexus-positive) 9%, var(--nexus-surface));
}
.rights-footer { width: 100%; }
.rights-footer span { flex-wrap: wrap; }
.rights-footer button { min-height: 2.75rem; margin-left: auto; }
@media (max-width: 500px) {
  .plan-band { padding: .75rem; }
  .plan-symbol { display: none; }
  .plan-quota { text-align: left; }
  .plan-forecast time { order: 1; flex-basis: 100%; }
  .rights-footer span { flex: 1 1 8rem; gap: .125rem .3rem; }
  .rights-footer time { width: 100%; }
}
</style>
