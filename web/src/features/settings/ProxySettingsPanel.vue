<script setup lang="ts">
import { computed, ref, watch } from "vue";
import ConfirmActionModal from "@/shared/components/ConfirmActionModal.vue";
import VpsReverseProxyBuilder from "@/features/onboarding/VpsReverseProxyBuilder.vue";
import { AlertTriangle, Eye, EyeOff, LockKeyhole, Trash2 } from "lucide-vue-next";
import SettingsDraftForm from "./SettingsDraftForm.vue";
import { useSettingsDraft } from "./useSettingsDraft";

import { useUiStore } from "@/shared/stores/uiStore";

const ui = useUiStore();
const { query, proxyInput, hfTokenInput, clearProxy, clearHFToken, busy } = useSettingsDraft();
const confirmClear = ref(false);
const confirmClearHF = ref(false);
const revealProxyInPrivacy = ref(false);
const maskProxyInput = computed(() => ui.privacyMask && !revealProxyInPrivacy.value);
watch(
  () => ui.privacyMask,
  (masked) => {
    if (masked) revealProxyInPrivacy.value = false;
  }
);
function clearDefault() {
  if (busy.value) return;
  clearProxy.mutate(undefined, { onSuccess: () => { confirmClear.value = false; } });
}
function clearDefaultHF() {
  if (busy.value) return;
  clearHFToken.mutate(undefined, { onSuccess: () => { confirmClearHF.value = false; } });
}
</script>

<template>
  <div class="space-y-4">
    <SettingsDraftForm title="默认出口代理" kind="proxy">
      <div class="proxy-field">
        <div class="mb-2 flex flex-wrap items-center justify-between gap-2 text-xs">
          <label for="settings-proxy">全局默认出口代理（留空则保持现值不变）</label>
          <div class="flex items-center gap-2">
            <button
              v-if="ui.privacyMask"
              type="button"
              class="inline-flex items-center gap-1 text-nexus-accent hover:underline"
              @click="revealProxyInPrivacy = !revealProxyInPrivacy"
            >
              <EyeOff v-if="revealProxyInPrivacy" class="h-3.5 w-3.5" aria-hidden="true" />
              <Eye v-else class="h-3.5 w-3.5" aria-hidden="true" />
              {{ revealProxyInPrivacy ? "隐藏" : "临时显示" }}
            </button>
            <button
              v-if="query.data.value?.has_default_proxy"
              type="button"
              class="proxy-clear"
              :disabled="busy" @click="confirmClear = true"
            >
              <Trash2 aria-hidden="true" />清空已存代理
            </button>
          </div>
        </div>
        <input
          id="settings-proxy"
          v-model="proxyInput"
          :type="maskProxyInput ? 'password' : 'text'"
          autocomplete="off"
          spellcheck="false"
          :disabled="busy"
          placeholder="例如：http://127.0.0.1:7890 或 socks5://127.0.0.1:1080"
          class="nexus-input font-mono"
        />
        <div
          v-if="query.data.value?.default_proxy_decrypt_failed"
          role="alert"
          class="mt-2 flex items-start gap-2 rounded-xl border border-rose-500/40 bg-rose-500/10 px-3 py-2 text-xs text-rose-700 dark:text-rose-300"
        >
          <AlertTriangle class="mt-0.5 h-3.5 w-3.5 shrink-0 text-rose-500" aria-hidden="true" />
          <span>
            已存默认出口代理密文无法解密（常见于主加密密钥变更或跨机迁移），当前代理未生效。请重新填写出口代理并保存，或点击「清空已存代理」重置。
          </span>
        </div>
        <div
          v-else-if="query.data.value?.has_default_proxy"
          class="proxy-current"
        >
          <LockKeyhole aria-hidden="true" /><span>当前已加密托管 <code>{{ ui.privacyMask ? '已隐藏' : query.data.value.default_proxy_masked }}</code></span>
        </div>
      </div>

      <div class="proxy-field mt-4 border-t border-nexus-border pt-4">
        <div class="mb-2 flex flex-wrap items-center justify-between gap-2 text-xs">
          <label for="settings-hf-token">HuggingFace 门禁访问令牌（用于部署 FLUX 3 / FLUX.2-dev / Krea-2 等门禁旗舰，留空不变）</label>
          <div class="flex items-center gap-2">
            <a
              href="https://huggingface.co/settings/tokens"
              target="_blank"
              rel="noreferrer"
              class="text-nexus-accent underline hover:opacity-80"
            >获取读取令牌 ↗</a>
            <button
              v-if="query.data.value?.has_hf_token"
              type="button"
              class="proxy-clear"
              :disabled="busy"
              @click="confirmClearHF = true"
            >
              <Trash2 aria-hidden="true" />清空已存令牌
            </button>
          </div>
        </div>
        <input
          id="settings-hf-token"
          v-model="hfTokenInput"
          type="password"
          :disabled="busy"
          autocomplete="off"
          placeholder="例如：hf_xxxxxxxxxxxxxxxxxxxxxxxxx（仅加密保存，界面永不回显明文）"
          class="nexus-input font-mono"
        />
        <div
          v-if="query.data.value?.hf_token_decrypt_failed"
          role="alert"
          class="mt-2 flex items-start gap-2 rounded-xl border border-rose-500/40 bg-rose-500/10 px-3 py-2 text-xs text-rose-700 dark:text-rose-300"
        >
          <AlertTriangle class="mt-0.5 h-3.5 w-3.5 shrink-0 text-rose-500" aria-hidden="true" />
          <span>
            已存 HuggingFace 门禁令牌密文无法解密（常见于主加密密钥变更或数据损坏），部署门禁模型前请重新粘贴有效令牌并保存，或点击「清空已存令牌」重置。
          </span>
        </div>
        <div v-else-if="query.data.value?.has_hf_token" class="proxy-current">
          <LockKeyhole aria-hidden="true" /><span>当前已加密托管 <code>{{ ui.privacyMask ? '已隐藏' : query.data.value.hf_token_masked }}</code></span>
        </div>
        <div v-else-if="query.data.value?.has_env_hf_token" class="proxy-current">
          <LockKeyhole aria-hidden="true" /><span>当前已检测到宿主机环境变量 <code>HF_TOKEN</code> 生效</span>
        </div>
      </div>
    </SettingsDraftForm>
    <ConfirmActionModal v-model:open="confirmClear" title="清空默认出口代理"
      description="清空后，依赖默认代理的账号会改用直连。确定继续吗？"
      confirm-label="确认清空" :loading="clearProxy.isPending.value" @confirm="clearDefault" />
    <ConfirmActionModal v-model:open="confirmClearHF" title="清空 HuggingFace 门禁令牌"
      description="清空后，部署 FLUX 3 / FLUX.2-dev 等门禁旗舰时需重新填写令牌。确定继续吗？"
      confirm-label="确认清空" :loading="clearHFToken.isPending.value" @confirm="clearDefaultHF" />
    <VpsReverseProxyBuilder />
  </div>
</template>
