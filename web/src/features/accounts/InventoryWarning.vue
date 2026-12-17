<script setup lang="ts">
import { computed } from "vue";
import { useMutation, useQueryClient } from "@tanstack/vue-query";
import { apiFetch } from "@/shared/api/client";
import { Check, ExternalLink, TriangleAlert } from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatDateTime, maskAccountAlias, maskPrivacyText } from "@/shared/utils/format";

const props = defineProps<{
  accounts: components["schemas"]["AccountOut"][];
  winners?: components["schemas"]["UnlocatedWinner"][];
}>();
const ui = useUiStore();
const query = useQueryClient();
const acknowledge = useMutation({
  mutationFn: (id: string) => apiFetch(`/api/pool/unlocated-winners/${encodeURIComponent(id)}/acknowledge`, { method: "POST" }),
  onSuccess: () => ui.notify("success", "提示已关闭", "本次核对已记入审计日志，未执行停机。"),
  onError: (err) => ui.notify("error", "关闭提示失败", err instanceof Error ? err.message : "请稍后重试"),
  onSettled: () => query.invalidateQueries({ queryKey: ["pool-nodes"] })
});
const pending = computed(() => props.accounts.filter((item) => item.inventory_warning));
</script>

<template>
  <section v-if="pending.length || winners?.length" class="inventory-warning" role="alert">
    <TriangleAlert class="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
    <div class="min-w-0 flex-1">
      <h3 class="font-semibold">云端实例未定位，可能仍在扣费</h3>
      <p v-for="item in pending" :key="item.id" class="mt-1">
        <strong>{{ maskAccountAlias(item.alias, ui.privacyMask) }}</strong> · {{ item.inventory_warning }}
      </p>
      <div v-if="winners?.length" class="mt-2">
        <p v-if="winners.some((w) => w.source_type === 'restart_peer_recheck' || w.source_type === 'restart_stop_recheck' || w.phase === 'restart_peer_recheck')">
          以下云端实例或创建请求尚未完成核对。请在 Colab 管理会话中核对，关闭提示不会停止云端计费。
        </p>
        <p v-else>以下胜卡未完成登记。请在 Colab 管理会话中核对，关闭提示不会停止云端计费。</p>
        <ul class="mt-1 space-y-1">
          <li v-for="(winner, idx) in winners" :key="winner.notice_id || winner.endpoint || idx" class="flex flex-wrap items-center justify-between gap-2 py-1">
            <span class="min-w-0">
              <strong
                v-if="winner.account_alias || (winner.account_id && accounts.find((a) => a.id === winner.account_id)?.alias)"
                class="mr-1"
              >{{ maskAccountAlias(winner.account_alias || accounts.find((a) => a.id === winner.account_id)?.alias || '', ui.privacyMask) }} ·</strong>
              {{
                winner.source_type === "restart_peer_recheck" || winner.source_type === "restart_stop_recheck" || winner.phase === "restart_peer_recheck"
                  ? "重启补查待核对"
                  : "未定位实例"
              }} ·
              <code v-if="winner.endpoint && !winner.endpoint_is_label">{{ ui.privacyMask ? "端点已隐藏" : winner.endpoint }}</code>
              <span v-else>{{ maskPrivacyText(winner.endpoint || "未定位到实例端点", ui.privacyMask) }}</span>
              <span v-if="winner.created_at" class="ml-1.5 text-xs opacity-85 num-tabular">· 登记于 {{ formatDateTime(winner.created_at) }}</span>
            </span>
            <button v-if="winner.notice_id" type="button" class="nexus-btn-secondary text-xs"
              :disabled="acknowledge.isPending.value"
              @click="acknowledge.mutate(winner.notice_id)">
              <Check aria-hidden="true" />
              {{ acknowledge.isPending.value && acknowledge.variables.value === winner.notice_id ? "正在关闭…" : "已核对，关闭提示" }}
            </button>
          </li>
        </ul>
      </div>
      <a href="https://colab.research.google.com/" target="_blank" rel="noopener noreferrer"
        class="mt-2 inline-flex items-center gap-1 font-semibold underline underline-offset-2">
        打开 Colab 核对会话 <ExternalLink class="h-3.5 w-3.5" aria-hidden="true" />
      </a>
    </div>
  </section>
</template>

<style scoped>
.inventory-warning {
  display: flex;
  gap: .625rem;
  padding: .875rem 1rem;
  border: 1px solid rgb(245 158 11 / .4);
  border-radius: .875rem;
  background: rgb(245 158 11 / .08);
  color: #92400e;
  font-size: .8125rem;
  line-height: 1.6;
  overflow-wrap: anywhere;
}
html.dark .inventory-warning { color: #fcdba2; }
</style>
