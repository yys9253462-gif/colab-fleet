<script setup lang="ts">
import { Check } from "lucide-vue-next";
import { useRouter } from "vue-router";
import type { components } from "@/shared/api/schema.generated";
import { balanceLabel, canRaceNormally, publicBalanceUnreported } from "./racerAccounts";

type Account = components["schemas"]["AccountOut"];

defineProps<{
  accounts: Account[];
  selectedAccountIds: string[] | null;
  healthyCount: number;
  hasZeroBalance: boolean;
  participatingCount: number;
  skippedAccountCount: number;
  mixedPublicAccounts: boolean;
  isZeroAccounts: boolean;
}>();
const emit = defineEmits<{ toggle: [account: Account]; reset: [] }>();
const router = useRouter();

function accountChannelTag(acc: Account): string {
  if (acc.cli_managed && !acc.cli_web_oauth) return "CLI多区域";
  if (acc.cli_web_oauth) return "公开直连";
  return "多区域";
}
</script>

<template>
  <div class="space-y-2">
    <div class="flex flex-wrap items-center justify-between gap-2">
      <span class="inline-flex items-center gap-2 text-sm font-semibold text-nexus-text">
        <span class="num-tabular inline-flex h-6 w-6 items-center justify-center rounded-md bg-nexus-accent-soft text-xs text-nexus-accent">02</span>
        参与算力账号
      </span>
      <div class="flex items-center gap-2 text-xs">
        <span class="text-nexus-muted">
          {{ selectedAccountIds === null ? `默认全池 ${healthyCount} 个` : `已指定 ${selectedAccountIds.length} 个` }}
        </span>
        <button
          v-if="selectedAccountIds !== null"
          type="button"
          class="font-semibold text-nexus-accent hover:underline max-sm:min-h-11"
          @click="emit('reset')"
        >
          恢复全池
        </button>
      </div>
    </div>

    <!-- 零账号引导卡片（消除空白洞，一步直达账号接入） -->
    <div
      v-if="isZeroAccounts"
      data-testid="racer-zero-account-guide"
      class="flex flex-col gap-2.5 rounded-xl bg-nexus-elevated/65 p-3.5 text-xs"
    >
      <div class="space-y-1">
        <div class="font-semibold text-nexus-text">尚未接入可用算力账号</div>
        <p class="text-xs leading-relaxed text-nexus-muted">
          多区域抢卡需要至少 1 个算力账号发起探测；请先前往「账号」通过原生命令行授权接入，或在仿真演练模式下手动建档体验。
        </p>
      </div>
      <div class="flex flex-wrap items-center gap-2">
        <button
          type="button"
          class="nexus-btn-primary max-sm:min-h-11"
          @click="router.push('/accounts')"
        >
          前往接入首个账号 →
        </button>
      </div>
    </div>

    <div v-else class="account-options grid gap-2">
      <button
        v-for="acc in accounts"
        :key="acc.id"
        type="button"
        :disabled="!canRaceNormally(acc)"
        :aria-pressed="selectedAccountIds?.includes(acc.id) ?? false"
        class="flex min-h-11 min-w-0 flex-wrap items-center gap-x-2 gap-y-1 rounded-xl border px-3 py-2.5 text-left text-xs transition-colors [overflow-wrap:anywhere] disabled:cursor-not-allowed disabled:text-nexus-muted"
        :class="
          selectedAccountIds?.includes(acc.id)
            ? 'border-nexus-accent bg-nexus-accent-soft font-medium text-nexus-accent'
            : 'border-nexus-border bg-nexus-surface text-nexus-text enabled:hover:border-nexus-accent/50 disabled:bg-nexus-elevated/65'
        "
        @click="emit('toggle', acc)"
      >
        <span
          class="h-1.5 w-1.5 shrink-0 rounded-full"
          :class="acc.active_gpu_count > 0 || acc.status !== 'active' ? 'bg-amber-400' : 'bg-emerald-500'"
        />
        <span class="min-w-0 text-sm font-semibold">{{ acc.alias }}</span>
        <span v-if="acc.active_gpu_count > 0" class="rounded-md bg-amber-500/12 px-1.5 py-0.5 font-medium text-amber-800 dark:text-amber-300">
          已有显卡 · {{ acc.active_gpu_count }} 张
        </span>
        <span v-else class="num-tabular text-xs text-nexus-muted">{{ balanceLabel(acc, false) }}</span>
        <span
          class="ml-auto rounded-md px-1.5 py-0.5 text-xs font-medium"
          :class="
            acc.cli_managed && !acc.cli_web_oauth
              ? 'bg-nexus-accent-soft text-nexus-accent'
              : 'bg-nexus-elevated text-nexus-secondary'
          "
        >
          {{ accountChannelTag(acc) }}
        </span>
        <Check v-if="selectedAccountIds?.includes(acc.id)" class="h-3.5 w-3.5 shrink-0 text-nexus-accent" />
      </button>
    </div>

    <p v-if="hasZeroBalance && !participatingCount" role="status" class="text-xs leading-relaxed text-nexus-muted">
      已同步为 0 CU 的账号可在<RouterLink to="/racer?zero_cu_t4=1" class="text-nexus-accent underline">零余额档位</RouterLink>单次申请标准 T4。
    </p>
    <p v-else-if="accounts.length && !participatingCount" role="status" class="text-xs leading-relaxed text-nexus-muted">
      {{ selectedAccountIds === null ? "当前没有可参与抢卡的空闲账号。" : "指定范围内没有可参与的空闲账号，请重新选择或恢复全池。" }}
      <RouterLink to="/gpu-pool" class="text-nexus-accent underline">查看显卡池</RouterLink>
    </p>
    <p v-else-if="skippedAccountCount" role="status" class="text-xs leading-relaxed text-nexus-muted">
      已跳过 {{ skippedAccountCount }} 个已占用或不可用的指定账号。
    </p>
    <p v-if="mixedPublicAccounts" role="alert" class="rounded-lg border border-amber-500/30 bg-amber-500/10 px-2.5 py-1.5 text-xs text-amber-700 dark:text-amber-300">
      请单独选择一个通过云端公开接口申请的账号。
    </p>
    <p v-else-if="accounts.some(publicBalanceUnreported)" class="text-xs leading-relaxed text-nexus-muted">
      通过云端公开接口直接申请的账号需单独选择，也可使用
      <RouterLink to="/racer?single=1" class="text-nexus-accent underline">单账号单次申请</RouterLink>。
    </p>
  </div>
</template>

<style scoped>
.account-options { grid-template-columns: repeat(auto-fit, minmax(min(100%, 16rem), 1fr)); }
</style>
