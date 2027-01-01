<script setup lang="ts">
import { useUiStore } from "@/shared/stores/uiStore";
import { maskSensitive } from "@/shared/utils/format";
// 在线模型客户端接入指南抽屉子组件（内置 Cherry Studio / ChatBox / Cursor 分步填表 + 横向无裁切深色终端命令与 Python 示例）
import { computed, ref, watch } from "vue";
import { BookOpen, Code2, Info, KeyRound, Terminal } from "lucide-vue-next";
import { makeGatewayExample } from "./gatewayExamples";
import { audioCapabilities, CLONE_VOICE_PLACEHOLDER, deploymentAudioProtocol } from "../playground/audioCapabilities";
import type { components } from "@/shared/api/schema.generated";
import CopyButton from "@/shared/components/CopyButton.vue";
import HighlightedCodeBlock from "../playground/HighlightedCodeBlock.vue";

type RecipeDeploymentOut = components["schemas"]["RecipeDeploymentOut"];

const ui = useUiStore();
const props = defineProps<{
  deployment: RecipeDeploymentOut;
  defaultBaseUrl: string;
  freshKey?: string;
  canRotateKey?: boolean;
}>();

const emit = defineEmits<{
  (e: "request-rotate-key"): void;
}>();

const baseUrl = computed(() => props.deployment.gateway_access?.base_url || props.defaultBaseUrl);
const displayBaseUrl = computed(() => maskSensitive(baseUrl.value, ui.privacyMask, 12, 6));
const modelName = computed(() => props.deployment.model_name);
const protocol = computed(() =>
  deploymentAudioProtocol(props.deployment.gateway_access?.protocol, props.deployment.tuning_protocol || "openai-chat")
);
const chat = computed(() => protocol.value === "openai-chat");
const audio = computed(() => protocol.value.includes("audio"));
const audioCaps = computed(() => audioCapabilities(modelName.value, protocol.value, props.deployment.recipe_id));
const transcription = ref(false);
watch(modelName, () => {
  transcription.value = false;
});
const activeClient = ref<"cherry" | "chatbox" | "cursor" | "curl" | "powershell" | "python">(chat.value ? "cherry" : "curl");

const CLIENT_TABS = [
  { key: "cherry", label: "Cherry Studio" },
  { key: "chatbox", label: "ChatBox" },
  { key: "cursor", label: "Cursor" },
  { key: "curl", label: "终端命令" },
  { key: "powershell", label: "PowerShell 7" },
  { key: "python", label: "Python 代码" }
] as const;

const visibleTabs = computed(() => (chat.value ? CLIENT_TABS : CLIENT_TABS.slice(3)));
watch(chat, (canChat) => {
  if (!canChat) activeClient.value = "curl";
});

const requiresCloneVoice = computed(
  () => audio.value && audioCaps.value.speech && !transcription.value && audioCaps.value.requiresClone
);

const examples = computed(() => {
  const access = props.deployment.gateway_access;
  const key = activeApiKey.value || "YOUR_API_KEY";
  const savedKey = access?.api_key || access?.api_key_prefix || "sk-nexus-YOUR_API_KEY";
  const fallback = makeGatewayExample(
    protocol.value,
    baseUrl.value,
    modelName.value,
    key,
    transcription.value,
    props.deployment.recipe_id
  );
  if (audio.value || protocol.value === "openai-video" || !activeApiKey.value || props.deployment.fixed_model_key || props.freshKey) return { ...fallback, key };
  return {
    powershell: fallback.powershell,
    curl: access?.curl_example?.replaceAll(savedKey, key) || fallback.curl,
    python: access?.python_example?.replaceAll(savedKey, key) || fallback.python,
    key
  };
});

const snippet = computed(() => (activeClient.value === "curl" ? examples.value.curl : activeClient.value === "powershell" ? examples.value.powershell : examples.value.python));
const displaySnippet = computed(() => {
  let code = snippet.value;
  if (!ui.privacyMask) return code;
  if (activeApiKey.value) code = code.replaceAll(activeApiKey.value, "••••••••");
  if (baseUrl.value) code = code.replaceAll(baseUrl.value, displayBaseUrl.value);
  return code;
});
const ended = computed(() => ["failed", "stopped"].includes(props.deployment.status));
const keyUnavailable = computed(() => props.deployment.gateway_access?.key_unavailable_reason || "");
const activeApiKey = computed(() => ended.value || keyUnavailable.value ? "" : props.freshKey || props.deployment.gateway_access?.api_key || "");
const hasRealKey = computed(() => examples.value.key !== "YOUR_API_KEY");

const guideSteps = computed(() => {
  if (activeClient.value === "cherry") {
    return [
      "打开 Cherry Studio → 左下角「设置」→「模型服务」→ 点击「添加自定义服务商」，类型选「OpenAI 兼容」。",
      `在「API 地址」栏粘贴：${displayBaseUrl.value}（注意保留末尾 /v1）。`,
      activeApiKey.value ? "可从下方复制密钥，粘贴到「API 密钥」栏。" : "请先在「试验场」的「密钥」中确认可用的密钥。",
      `点击「添加模型」并填入模型标识：${modelName.value}，保存后点击「检查连通性」即可对话。`
    ];
  }
  if (activeClient.value === "chatbox") {
    return [
      "打开 ChatBox → 左下角「设置」→「模型提供方」→ 选择「添加自定义提供方（OpenAI API 兼容）」。",
      `在「API 域名」填入：${displayBaseUrl.value}，「API 路径」保持 /chat/completions。`,
      "在「API 密钥」填入专属密钥，点击「新建模型」并填入下方模型标识。",
      "保存设置后即可在左侧新建对话窗口并选中该自托管模型。"
    ];
  }
  return [
    "打开 Cursor → 右上角齿轮「Settings」→「Models」→ 展开「OpenAI API Key」设置区。",
    `开启「Override OpenAI Base URL」并填入：${displayBaseUrl.value}。`,
    "在上方「OpenAI API Key」栏填入模型专属密钥并点击验证。",
    `在「Model Names」点击「+ Add model」填入：${modelName.value}，勾选启用即可在编程对话框选用。`
  ];
});
</script>

<template>
  <div class="connect-guide min-w-0 max-w-full space-y-3 rounded-xl border border-nexus-border bg-nexus-elevated/60 p-3 text-xs sm:p-3.5">
    <div
      v-if="!chat"
      class="flex items-start gap-2 text-nexus-secondary"
    >
      <Info class="mt-0.5 h-4 w-4 shrink-0 text-nexus-accent" />
      <span>
        {{
          audio && !audioCaps.speech
            ? "可在试验场的「转写」中上传录音，或参照下方示例调用 /v1/audio/transcriptions。"
            : "可在试验场体验多模态生成，或参照下方代码调用接口。"
        }}
      </span>
    </div>

    <div
      v-if="requiresCloneVoice"
      role="note"
      data-testid="clone-voice-prerequisite"
      class="flex items-start gap-2 rounded-lg border border-amber-500/35 bg-amber-500/10 px-2.5 py-2 text-[11px] leading-relaxed text-amber-800 dark:text-amber-200"
    >
      <Info class="mt-0.5 h-3.5 w-3.5 shrink-0 text-amber-600 dark:text-amber-400" />
      <span>
        前置说明：该声音克隆模型必须提供参考录音音色，请先在试验场「我的音色」上传并登记参考录音，再将下方示例中的
        <code class="font-mono">{{ CLONE_VOICE_PLACEHOLDER }}</code>
        替换为已登记音色名称（若已在部署热调中配置合法默认参考音色，可省略 <code class="font-mono">voice</code> 直接沿用默认）。
      </span>
    </div>

    <label v-if="audio && audioCaps.speech && audioCaps.transcription" class="block space-y-1">
      <span class="text-nexus-muted">示例操作类型</span>
      <select v-model="transcription" class="nexus-select">
        <option :value="false">合成音频（文字转语音/音乐）</option>
        <option :value="true">转写音频（语音转文字）</option>
      </select>
    </label>

    <div class="flex flex-wrap items-center justify-between gap-2">
      <div class="inline-flex items-center gap-2 font-semibold text-nexus-text">
        <BookOpen class="h-4 w-4 shrink-0 text-nexus-accent" />
        第三方客户端接入清单
      </div>
    </div>
    <div role="group" aria-label="选择客户端" class="flex flex-wrap gap-1 rounded-xl border border-nexus-border bg-nexus-surface p-1">
      <button
        v-for="tab in visibleTabs"
        :key="tab.key"
        type="button"
        :aria-pressed="activeClient === tab.key"
        class="flex-auto rounded-lg px-2.5 py-1.5 font-medium transition-colors"
        :class="
          activeClient === tab.key
            ? 'bg-nexus-accent-soft text-nexus-accent'
            : 'text-nexus-muted hover:bg-nexus-elevated hover:text-nexus-text'
        "
        @click="activeClient = tab.key"
      >
        {{ tab.label }}
      </button>
    </div>

    <div v-if="activeClient === 'cherry' || activeClient === 'chatbox' || activeClient === 'cursor'" class="space-y-2.5">
      <ol class="space-y-2 text-nexus-secondary">
        <li v-for="(step, idx) in guideSteps" :key="idx" class="flex gap-2 leading-relaxed">
          <span class="grid h-6 w-6 shrink-0 place-items-center rounded-full bg-nexus-accent-soft font-mono font-semibold text-nexus-accent" aria-hidden="true">{{ idx + 1 }}</span>
          <span class="min-w-0">{{ step }}</span>
        </li>
      </ol>
      <div class="connect-fields grid gap-2 pt-1">
        <div>
          <span class="truncate font-mono text-[11px] text-nexus-secondary" :title="ui.privacyMask ? undefined : baseUrl">{{ displayBaseUrl }}</span>
          <CopyButton :text="baseUrl" label="地址" toast-target="接口地址" size="xs" />
        </div>
        <div>
          <span class="truncate font-mono text-[11px] text-nexus-secondary" :title="modelName">{{ modelName }}</span>
          <CopyButton :text="modelName" label="模型" toast-target="模型标识" size="xs" />
        </div>
        <div>
          <span
            class="truncate font-mono text-[11px] text-amber-600 dark:text-amber-300"
            :title="ui.privacyMask || ended || keyUnavailable ? undefined : activeApiKey || deployment.gateway_access?.api_key_prefix || ''"
          >
            {{ ended ? '部署已结束' : keyUnavailable || (ui.privacyMask ? '••••••••' : activeApiKey || deployment.gateway_access?.api_key_prefix || "暂无密钥") }}
          </span>
          <CopyButton v-if="activeApiKey" :text="activeApiKey" label="密钥" toast-target="专属密钥" size="xs" />
          <button
            v-else-if="canRotateKey"
            type="button"
            class="inline-flex shrink-0 items-center gap-1 rounded-md border border-amber-500/40 bg-amber-500/12 px-2 py-0.5 text-[10px] font-medium text-amber-700 transition hover:bg-amber-500/20 dark:text-amber-300"
            @click="emit('request-rotate-key')"
          >
            <KeyRound class="h-2.5 w-2.5" />
            去重签
          </button>
        </div>
      </div>
    </div>

    <!-- 深色代码块：显式约束 min-w-0 与横向滚动，亮色柔化外框，彻底消灭右端文字硬裁切 -->
    <div v-else class="min-w-0 max-w-full overflow-hidden rounded-xl border border-slate-300/80 bg-slate-950 shadow-sm dark:border-slate-800">
      <div class="flex flex-wrap items-center justify-between gap-2 border-b border-slate-800 bg-slate-900/90 px-3 py-1.5 text-[11px] text-slate-300">
        <span class="inline-flex items-center gap-1.5">
          <Terminal v-if="activeClient === 'curl'" class="h-3.5 w-3.5 text-emerald-400" />
          <Code2 v-else class="h-3.5 w-3.5 text-indigo-400" />
          {{ activeClient === "powershell" ? "Windows PowerShell 7 调用示例" : activeClient === "curl" ? "终端命令调用示例（支持左右滑动查看完整命令）" : "Python 调用示例" }}
        </span>
        <div class="flex items-center gap-1.5">
          <CopyButton
            :text="snippet"
            label="复制代码"
            :toast-target="activeClient !== 'python' ? '终端调用命令' : 'Python 调用代码'"
            variant="dark"
            size="xs"
          />
        </div>
      </div>
      <div v-if="!hasRealKey" class="border-b border-slate-800/80 bg-slate-900/40 px-3 py-1.5 text-[11px] text-slate-400">
        运行前请将示例中的 <code class="font-mono text-amber-300">YOUR_API_KEY</code> 替换为您的完整专属密钥。
      </div>
      <div class="max-h-52 w-full max-w-full overflow-auto p-3" tabindex="0" role="region" aria-label="调用示例">
        <HighlightedCodeBlock
          :code="displaySnippet"
          :lang="activeClient === 'curl' ? 'bash' : activeClient"
          :show-line-numbers="activeClient === 'python'"
        />
      </div>
    </div>
  </div>
</template>

<style scoped>
.connect-guide { overflow-wrap: anywhere; }
.connect-fields { grid-template-columns: repeat(auto-fit, minmax(min(100%, 15em), 1fr)); }
.connect-fields > div {
  @apply flex min-w-0 items-center justify-between gap-2 rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1.5;
}
@media (max-width: 639px), (pointer: coarse) {
  .connect-guide :deep(button) { min-height: 44px; }
  .nexus-select { font-size: max(16px, var(--nexus-label-size)); }
}
</style>
