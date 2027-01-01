<script setup lang="ts">
import { useUiStore } from "@/shared/stores/uiStore";
const ui = useUiStore();
import { ChevronDown } from "lucide-vue-next";
import { formatCuRate, formatShortTime, maskAccountAlias } from "@/shared/utils/format";
import type { AccountPoints } from "./poolAccountPoints";

defineProps<{
  account?: AccountPoints;
  label?: string;
  linked: boolean;
  accountMissing?: boolean;
  stoppedAccountMissing?: boolean;
  simulation: boolean;
}>();

const numberFormat = new Intl.NumberFormat("zh-CN", { minimumFractionDigits: 2, maximumFractionDigits: 2 });
function formatPoints(value: number | null | undefined, fallback: string): string {
  if (value == null) return fallback;
  if (value > 0 && value < 0.01) return "<0.01 计算单元";
  return `${numberFormat.format(value)} 计算单元`;
}

function formatRunway(account?: AccountPoints): string {
  if (!account) return "—";
  if (account.rate === 0) return "暂无消耗";
  const hours = account.runwayHours;
  if (hours == null) return account.estimateNote;
  if (hours === 0) return "0 分钟";
  if (hours >= 24) {
    const days = Math.floor(hours / 24);
    const rest = Math.floor(hours % 24);
    return rest ? `${days} 天 ${rest} 小时` : `${days} 天`;
  }
  const minutes = Math.floor(hours * 60);
  if (minutes === 0) return "不足 1 分钟";
  if (minutes < 60) return `${minutes} 分钟`;
  const wholeHours = Math.floor(minutes / 60);
  const rest = minutes % 60;
  return rest ? `${wholeHours} 小时 ${rest} 分钟` : `${wholeHours} 小时`;
}
</script>

<template>
  <div class="account-points mt-2 w-full min-w-0 rounded-xl bg-nexus-elevated/60 px-3 py-2.5 text-xs leading-relaxed text-nexus-muted">
    <dl class="grid gap-x-3 gap-y-1.5">
      <div class="flex min-w-0 flex-wrap items-baseline justify-between gap-x-2 [overflow-wrap:anywhere]">
        <dt>剩余计算点</dt>
        <dd class="num-tabular text-sm font-semibold text-nexus-text">{{ formatPoints(account?.remaining, account?.remainingNote ?? (linked ? "待同步" : "—")) }}</dd>
      </div>
      <div class="flex min-w-0 flex-wrap items-baseline justify-between gap-x-2 [overflow-wrap:anywhere]">
        <dt>预计可用计算点</dt>
        <dd class="num-tabular text-sm font-semibold text-nexus-accent">{{ formatPoints(account?.estimated, account?.estimateNote ?? "—") }}</dd>
      </div>
      <div class="flex min-w-0 flex-wrap items-baseline justify-between gap-x-2 [overflow-wrap:anywhere]">
        <dt>账号预计可用时长</dt>
        <dd class="num-tabular text-sm font-semibold text-nexus-text">{{ formatRunway(account) }}</dd>
      </div>
    </dl>
    <details class="group/points mt-2">
      <summary class="flex min-h-11 w-full cursor-pointer list-none flex-wrap items-center gap-x-1.5 rounded-md border-t border-nexus-border pt-1.5 text-nexus-secondary hover:text-nexus-accent sm:min-h-0 [&::-webkit-details-marker]:hidden">
        <span class="min-w-0 break-all">{{ stoppedAccountMissing ? "原账号已删除（已确认停机）" : account?.alias || label ? `账号 ${maskAccountAlias(account?.alias || label || "", ui.privacyMask)}` : accountMissing ? "所属账号已删除" : linked ? "所属账号待核对" : "未关联账号" }}</span>
        <span v-if="account?.observedAt" class="shrink-0">· {{ formatShortTime(account.observedAt) }} 同步</span>
        <span v-else-if="simulation && account" class="shrink-0">· 演练账面</span>
        <ChevronDown aria-hidden="true" class="ml-auto h-3.5 w-3.5 shrink-0 group-open/points:rotate-180" />
      </summary>
      <p class="mt-1">
        <template v-if="simulation">演练模式显示本地账面余额。</template>
        <template v-else-if="stoppedAccountMissing">该云端显卡已完成停费复核，原关联账号随后已被删除。记录保留最多 72 小时用于对账，也可随时点击下方移除。</template>
        <template v-else-if="accountMissing">该云端显卡关联的账号已从本站移除，无法同步计算点或联动云端释放。</template>
        <template v-else-if="!account">核对节点关联的账号后，可查看计算点。</template>
        <template v-else-if="account.remaining == null">{{ account.remainingNote === "未公开" ? "上游未提供该账号的计算点余额。" : "账号完成首次余额同步后显示计算点。" }}</template>
        <template v-else>
          剩余计算点取自最近一次官方余额同步。预计可用计算点按有效账面余额扣减同步后在途消耗（单卡在途估算上限 2 小时，新开卡从开卡时起算，待复核停机云卡按仍在计费纳入估算）。
          <template v-if="account.rate != null">账号当前合计费率 {{ formatCuRate(account.rate) }}。</template>
          <template v-if="account.estimateDetail">{{ account.estimateDetail }}</template>
          <template v-else-if="account.estimateNote === '待核对费率'">部分在用显卡的费率尚待核对。</template>
          <template v-else-if="account.estimated == null">批次到期或卡的起始时间不明确时，请重新同步账号余额。</template>
          <template v-else>可用时长按预计可用计算点与当前合计费率同源估算，并结合已确认到期批次。</template>
          <template v-if="account.hasUnconfirmedExpiry"> 含到期日待确认批次，未含未知到期日风险。</template>
          <template v-if="(account.unverifiedStoppedCount ?? 0) > 0"> 其中含 {{ account.unverifiedStoppedCount }} 张待复核停机云卡，已按可能继续计费纳入当前燃速与预计可用计算点。</template>
        </template>
      </p>
    </details>
  </div>
</template>

<style scoped>
.account-points {
  container-type: inline-size;
}
@container (min-width: 21rem) {
  dl {
    grid-template-columns: 1fr 1fr 1.1fr;
  }
  dl > div {
    flex-direction: column;
    align-items: stretch;
    justify-content: start;
  }
}
</style>
