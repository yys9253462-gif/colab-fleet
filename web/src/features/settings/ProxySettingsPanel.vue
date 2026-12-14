<script setup lang="ts">
import { ref } from "vue";
import ConfirmActionModal from "@/shared/components/ConfirmActionModal.vue";
import VpsReverseProxyBuilder from "@/features/onboarding/VpsReverseProxyBuilder.vue";
import { LockKeyhole, Trash2 } from "lucide-vue-next";
import SettingsDraftForm from "./SettingsDraftForm.vue";
import { useSettingsDraft } from "./useSettingsDraft";

import { useUiStore } from "@/shared/stores/uiStore";

const ui = useUiStore();
const { query, proxyInput, clearProxy, busy } = useSettingsDraft();
const confirmClear = ref(false);
function clearDefault() {
  if (busy.value) return;
  clearProxy.mutate(undefined, { onSuccess: () => { confirmClear.value = false; } });
}
</script>

<template>
  <div class="space-y-4">
    <SettingsDraftForm title="默认出口代理" kind="proxy">
      <div class="proxy-field">
        <div class="mb-2 flex flex-wrap items-center justify-between gap-2 text-xs">
          <label for="settings-proxy">全局默认出口代理（留空则保持现值不变）</label>
          <button
            v-if="query.data.value?.has_default_proxy"
            type="button"
            class="proxy-clear"
            :disabled="busy" @click="confirmClear = true"
          >
            <Trash2 aria-hidden="true" />清空已存代理
          </button>
        </div>
        <input
          id="settings-proxy"
          v-model="proxyInput"
          type="text"
          placeholder="例如：http://127.0.0.1:7890 或 socks5://127.0.0.1:1080"
          class="nexus-input font-mono"
        />
        <div
          v-if="query.data.value?.has_default_proxy"
          class="proxy-current"
        >
          <LockKeyhole aria-hidden="true" /><span>当前已加密托管 <code>{{ ui.privacyMask ? '已隐藏' : query.data.value.default_proxy_masked }}</code></span>
        </div>
      </div>
    </SettingsDraftForm>
    <ConfirmActionModal v-model:open="confirmClear" title="清空默认出口代理"
      description="清空后，依赖默认代理的账号会改用直连。确定继续吗？"
      confirm-label="确认清空" :loading="clearProxy.isPending.value" @confirm="clearDefault" />
    <VpsReverseProxyBuilder />
  </div>
</template>
