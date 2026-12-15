<script setup lang="ts">
import { computed } from "vue";
import { ExternalLink, TriangleAlert } from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import { useUiStore } from "@/shared/stores/uiStore";
import { maskAccountAlias } from "@/shared/utils/format";

const props = defineProps<{
  accounts: components["schemas"]["AccountOut"][];
  winners?: components["schemas"]["UnlocatedWinner"][];
}>();
const ui = useUiStore();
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
        <p>以下胜卡未完成登记。请在 Colab 管理会话中核对，放弃登记不会停止云端计费。</p>
        <ul class="mt-1 space-y-1">
          <li v-for="winner in winners" :key="winner.endpoint">
            <span>未定位实例 · </span>
            <code>{{ ui.privacyMask ? "端点已隐藏" : winner.endpoint }}</code>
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
