<script setup lang="ts">
import { computed } from "vue";
import { Check, Clock3, Crown, LockKeyhole, Pencil, ShieldCheck } from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import { formatDateTime } from "@/shared/utils/format";
import { accountPlan, monthlyLabel } from "./accountPlans";
import { gpuEligibility, gpuFamilies } from "./gpuEligibility";

type AccountOut = components["schemas"]["AccountOut"];
const props = defineProps<{ account: AccountOut; alias: string; authorization: string }>();
const emit = defineEmits<{ edit: []; close: [] }>();

const rights = computed(() => props.account.entitlements);
const plan = computed(() => accountPlan(props.account));
const colabNames: Record<string, string> = {
  free: "Colab 免费版",
  pro: "Colab Pro",
  pro_plus: "Colab Pro+"
};
const colab = computed(() => colabNames[rights.value?.subscription_tier || ""]);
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
  const denied = new Set(rights.value?.ineligible_gpus);
  return list.filter(name => !denied.has(name));
});
const denied = computed(() => fresh.value
  ? gpuFamilies.filter(name => gpuEligibility(props.account, name) === "denied")
  : rights.value?.ineligible_gpus ?? []);
const hardwareLabel = computed(() => {
  if (fresh.value) return "Google 官方清单";
  if (rights.value?.hardware_checked_at) return "历史记录 · 待更新";
  return "待同步";
});
const hardware = computed(() => [
  { label: "可申请 GPU", items: available.value, locked: false },
  { label: "无权限 GPU", items: denied.value, locked: true },
  { label: "可申请 TPU", items: rights.value?.eligible_tpus, locked: false },
  { label: "无权限 TPU", items: rights.value?.ineligible_tpus, locked: true }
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
          <span>{{ plan.source === "手动" ? "手动标注" : plan.source || "可在 Google One 核对套餐" }}</span>
        </div>
        <div v-if="plan.monthly" class="plan-quota">
          <strong class="num-tabular">{{ monthlyLabel(plan.monthly) }}</strong>
          <span>每月参考额度</span>
        </div>
      </div>
      <p v-if="plan.monthly" class="plan-note">试用期不含此额度，实际到账以 Google 为准。</p>
      <p v-if="plan.filter === 'suggested' && rights?.suggestion_reason" class="plan-note">
        {{ rights.suggestion_reason }}
      </p>
      <dl class="source-info">
        <dt>授权方式</dt><dd>{{ authorization }}</dd>
        <dt>Colab 订阅</dt>
        <dd>
          <strong v-if="colab">{{ rights?.subscription_status === "ok" ? colab : "上次 " + colab }}</strong>
          <span>{{ subscriptionHint }}</span>
          <time v-if="rights?.subscription_checked_at" class="num-tabular">{{ formatDateTime(rights.subscription_checked_at) }}</time>
        </dd>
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
                <LockKeyhole v-if="row.locked" aria-hidden="true" />
                <Check v-else-if="fresh" aria-hidden="true" />
                {{ code }}
              </span>
            </dd>
          </template>
        </dl>
        <p>{{ fresh ? "可申请不代表有库存，A100 显存以分配结果为准。" : "当前权限待核对，仍可尝试申请。可回到账号卡片点击「同步」。" }}</p>
      </section>
    </div>
    <template #footer>
      <div class="rights-footer">
        <span><Clock3 class="size-3.5" aria-hidden="true" />上次同步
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
.plan-note { margin: .5rem 0 0; }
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
  .rights-footer span { flex: 1 1 8rem; gap: .125rem .3rem; }
  .rights-footer time { width: 100%; }
}
</style>
