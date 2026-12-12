<script setup lang="ts">
import VpsReverseProxyBuilder from "@/features/onboarding/VpsReverseProxyBuilder.vue";
import SettingsDraftForm from "./SettingsDraftForm.vue";
import { useSettingsDraft } from "./useSettingsDraft";

const { query, proxyInput, clearProxy } = useSettingsDraft();
</script>

<template>
  <div class="space-y-4">
    <SettingsDraftForm title="默认出口代理">
      <div>
        <div class="mb-2 flex flex-wrap items-center justify-between gap-2 text-xs">
          <label for="settings-proxy" class="text-nexus-muted">全局默认出口代理（留空则保持现值不变）</label>
          <button
            v-if="query.data.value?.has_default_proxy"
            type="button"
            class="text-[11px] text-rose-600 hover:underline dark:text-rose-400"
            @click="clearProxy.mutate()"
          >
            清空已存代理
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
          class="mt-2 break-all font-mono text-xs text-nexus-muted"
        >
          当前已加密托管：{{ query.data.value.default_proxy_masked }}
        </div>
      </div>
    </SettingsDraftForm>
    <VpsReverseProxyBuilder />
  </div>
</template>
