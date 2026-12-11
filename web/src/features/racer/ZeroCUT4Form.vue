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
const emit = defineEmits<{ submit: [accountId: string] }>();
const accountId = ref("");
const selected = computed(() => props.accounts.find((account) => account.id === accountId.value));
</script>

<template>
  <form class="nexus-card min-w-0 space-y-4 p-5 text-sm" @submit.prevent="selected && !pending && emit('submit', selected.id)">
    <div>
      <h2 class="text-base font-semibold">零余额 T4 单次申请</h2>
      <p class="mt-1 text-xs leading-relaxed text-nexus-muted">
        提交前会核对所选账号的余额。确认是 0 CU 后，直连申请一次标准 T4。配额不足即停止，成功后默认关闭自动保活。
      </p>
    </div>
    <label class="block space-y-1.5">
      <span id="zero-cu-account-label">零余额账号</span>
      <select v-model="accountId" aria-labelledby="zero-cu-account-label" class="nexus-input w-full min-w-0" :disabled="loading || unavailable || !accounts.length || pending">
        <option disabled value="">请选择本次申请的账号</option>
        <option v-for="account in accounts" :key="account.id" :value="account.id">{{ account.alias }} · 0 CU</option>
      </select>
    </label>
    <p v-if="!loading && !unavailable && !accounts.length" role="status" class="text-xs leading-relaxed text-nexus-muted">
      暂无符合条件的账号。请在<RouterLink to="/accounts" class="text-sky-600 underline">账号页</RouterLink>同步余额。账号须健康、空闲且余额为 0 CU<span v-if="!simulation">，并已通过原生命令行授权</span>。
    </p>
    <p v-if="simulation" class="text-xs text-nexus-muted">当前为演练模式，仅模拟本次申请。</p>
    <p v-else class="rounded-xl bg-amber-500/10 px-3 py-2.5 text-xs leading-relaxed text-amber-800 dark:text-amber-300">
      Google 在分配时决定配额和计费。查询余额与申请是两个步骤，官方接口无法锁定免费配额。
    </p>
    <button type="submit" :disabled="!selected || pending || loading || unavailable" class="nexus-btn-primary">
      {{ pending ? "提交中…" : "申请一次 T4" }}
    </button>
  </form>
</template>
