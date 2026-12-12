<script setup lang="ts">
import { computed, ref } from "vue";
import type { components } from "@/shared/api/schema.generated";

const props = defineProps<{
  accounts: components["schemas"]["AccountOut"][];
  simulation: boolean;
  loading: boolean;
  unavailable: boolean;
  pending: boolean;
}>();
const emit = defineEmits<{ submit: [accountId: string, autoKeepAlive: boolean] }>();
const accountId = ref("");
const autoKeepAlive = ref(true);
const selected = computed(() => props.accounts.find((account) => account.id === accountId.value));
</script>

<template>
  <form class="nexus-card min-w-0 space-y-4 p-4 text-sm sm:p-5" @submit.prevent="selected && !pending && emit('submit', selected.id, autoKeepAlive)">
    <div>
      <h2 class="text-base font-semibold">零余额 T4 单次申请</h2>
      <p class="mt-1 text-xs leading-relaxed text-nexus-muted">
        提交前会核对所选账号的余额。确认是 0 CU 后，直连申请一次标准 T4。配额不足即停止。
      </p>
    </div>
    <label class="block space-y-1.5">
      <span id="zero-cu-account-label">零余额账号</span>
      <select v-model="accountId" aria-labelledby="zero-cu-account-label" class="nexus-select min-h-11 w-full min-w-0" :disabled="loading || unavailable || !accounts.length || pending">
        <option disabled value="">请选择本次申请的账号</option>
        <option v-for="account in accounts" :key="account.id" :value="account.id">{{ account.alias }} · 0 CU</option>
      </select>
    </label>
    <div>
      <label class="inline-flex min-h-11 cursor-pointer items-center gap-2">
        <input v-model="autoKeepAlive" type="checkbox" aria-describedby="zero-cu-monitor-help" class="h-4 w-4 rounded accent-emerald-600" :disabled="pending" />
        自动保活
      </label>
      <p id="zero-cu-monitor-help" class="mt-1 text-xs text-nexus-muted">获卡后定期查看 Google 官方会话是否在线。Google 仍可回收空闲实例。</p>
    </div>
    <p v-if="!loading && !unavailable && !accounts.length" role="status" class="text-xs leading-relaxed text-nexus-muted">
      暂无符合条件的账号。请在<RouterLink to="/accounts" class="text-nexus-accent underline">账号页</RouterLink>同步余额。账号须健康、空闲且余额为 0 CU<span v-if="!simulation">，并已通过原生命令行授权</span>。
    </p>
    <p v-if="simulation" class="text-xs text-nexus-muted">当前为演练模式，仅模拟本次申请。</p>
    <p v-else class="rounded-xl bg-amber-500/10 px-3 py-2.5 text-xs leading-relaxed text-amber-800 dark:text-amber-300">
      Google 在分配时决定配额和计费。查询余额与申请是两个步骤，官方接口无法锁定免费配额。
    </p>
    <button type="submit" :disabled="!selected || pending || loading || unavailable" class="nexus-btn-primary min-h-11 w-full">
      {{ pending ? "提交中…" : "申请一次 T4" }}
    </button>
  </form>
</template>
