<script setup lang="ts">
// 三步谷歌开放授权接入向导弹窗（支持表单内联红框校验、第 2 步返回修改与常用代理快捷选单）
import { computed, reactive, ref, watch } from "vue";
import { safeHref } from "@/shared/utils/safeUrl";
import { useMutation, useQuery } from "@tanstack/vue-query";
import {
  AlertCircle, ArrowLeft, ArrowRight, CheckCircle2, ChevronDown, Cpu, CreditCard, ExternalLink,
  Globe, Info, KeyRound, Link2, LoaderCircle, Mail, RotateCw, ShieldCheck, Terminal, UserRound
} from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import CopyButton from "@/shared/components/CopyButton.vue";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import { useUiStore } from "@/shared/stores/uiStore";
import { maskAccountAlias, maskEmail, maskSensitive, maskPrivacyText, redactOAuthCode } from "@/shared/utils/format";
import { clearPendingOAuth, currentLoginMarker, savePendingOAuth, type OAuthStep } from "@/shared/utils/pendingOAuth";

type PKCEStartInputBody = components["schemas"]["PKCEStartInputBody"];
type PKCEStartOutputBody = components["schemas"]["PKCEStartOutputBody"];
type PKCEExchangeInputBody = components["schemas"]["PKCEExchangeInputBody"];
type PKCEExchangeOutputBody = components["schemas"]["PKCEExchangeOutputBody"];
type CLIProfileStatus = components["schemas"]["CLIProfileStatus"];
type OAuthConfigStatus = components["schemas"]["OAuthConfigStatus"];
type AccountOut = components["schemas"]["AccountOut"];
type OverviewOut = components["schemas"]["OverviewOut"];

const oauthIssueLabels: Record<string, string> = {
  missing_client_id: "缺少谷歌开放授权客户端标识",
  missing_client_secret: "缺少网页开放授权客户端密钥",
  missing_redirect_uri: "缺少已在谷歌云登记的回调地址",
  invalid_redirect_uri: "回调地址格式无效或与开放授权客户端类型不匹配",
  invalid_client_type: "开放授权客户端类型无效"
};

const PROXY_PRESETS = [
  { value: "", label: "不单独绑定（遵循全局代理或抢卡多区域池）" },
  { value: "http://127.0.0.1:7890", label: "本机常用端口 · http://127.0.0.1:7890" },
  { value: "socks5://127.0.0.1:7890", label: "本机袜子代理 · socks5://127.0.0.1:7890" },
  { value: "socks5://127.0.0.1:1080", label: "本机通用代理 · socks5://127.0.0.1:1080" },
  { value: "__custom__", label: "手动输入其他专属代理地址..." }
];

const props = defineProps<{ open: boolean; account?: AccountOut | null; resume?: OAuthStep | null }>();
const emit = defineEmits<{
  (e: "update:open", val: boolean): void;
  (e: "completed"): void;
}>();

const ui = useUiStore();
const step = ref<1 | 2 | 3>(1);
const startResult = ref<OAuthStep | null>(null);
const authCode = ref("");
const stepError = ref("");
const aliasInvalid = ref(false);
const codeInvalid = ref(false);
const proxyChoice = ref("");
const cliCheck = useMutation({
  mutationFn: () => apiFetch<CLIProfileStatus>("/api/accounts/cli/verify", { method: "POST" })
});
const oauthConfig = useQuery({
  queryKey: ["accounts-oauth-config"],
  queryFn: ({ signal }) => apiFetch<OAuthConfigStatus>("/api/accounts/oauth/status", { signal }),
  enabled: computed(() => props.open && step.value === 1),
  staleTime: 0,
  retry: false,
  networkMode: "always",
  refetchOnWindowFocus: false
});
const oauthReady = computed(() =>
  !oauthConfig.isFetching.value && !oauthConfig.isError.value && oauthConfig.data.value?.ready === true
);
const oauthIssues = computed(() => (oauthConfig.data.value?.issues ?? [])
  .map((issue) => oauthIssueLabels[issue]).filter(Boolean));

const form = reactive({
  alias: "",
  email: "",
  tier: "pro",
  role: "compute",
  proxy_url: "",
  note: ""
});

function displayOAuthMessage(text?: string): string {
  const safe = redactOAuthCode(text, authCode.value);
  return maskPrivacyText(safe, ui.privacyMask, [
    { value: props.account?.alias ?? form.alias, kind: "alias" },
    { value: props.account?.email ?? form.email, kind: "email" },
    { value: form.proxy_url, kind: "user" }
  ]);
}

const proxiesQuery = useQuery({
  queryKey: ["proxies-overview"],
  queryFn: () => apiFetch<OverviewOut>("/api/proxies/overview"),
  enabled: computed(() => props.open)
});

const healthyRegionSummary = computed(() => {
  const list = (proxiesQuery.data.value?.regions ?? []).filter((r) => r.healthy_nodes > 0);
  if (list.length === 0) return "";
  return `当前代理池已就绪 ${list.length} 个健康区域（${list.slice(0, 4).map((r) => r.region_label).join("、")}等）`;
});

watch(
  () => props.open,
  (isOpen) => {
    if (!isOpen) {
      clearPendingOAuth();
      authCode.value = "";
      startResult.value = null;
      return;
    }
    step.value = props.resume ? 2 : 1;
    cliCheck.reset();
    startResult.value = props.resume ?? null;
    authCode.value = "";
    stepError.value = "";
    aliasInvalid.value = false;
    codeInvalid.value = false;
    proxyChoice.value = "";
    form.alias = "";
    form.email = "";
    form.tier = "pro";
    form.role = "compute";
    form.proxy_url = "";
    form.note = "";
  },
  { immediate: true }
);

watch(() => step.value === 2 ? startResult.value?.expires_at : undefined, (expiry, _, onCleanup) => {
  if (!expiry) return;
  const expiresAtMs = Date.parse(expiry);
  if (!Number.isFinite(expiresAtMs)) return;
  const timer = window.setTimeout(() => {
    backToStepOne();
    stepError.value = "授权会话已过期，请重新生成授权链接。";
  }, Math.max(0, expiresAtMs - Date.now()));
  onCleanup(() => window.clearTimeout(timer));
}, { immediate: true });

watch(proxyChoice, (val) => {
  if (val !== "__custom__") {
    form.proxy_url = val;
  }
});

const startMutation = useMutation({
  mutationFn: async () => {
    stepError.value = "";
    aliasInvalid.value = false;
    const cleanAlias = (props.account?.alias ?? form.alias).trim();
    if (!cleanAlias) {
      aliasInvalid.value = true;
      stepError.value = "请先填写一个易记的账号别名（例如：东京主力号、A5）";
      throw new Error(stepError.value);
    }
    const payload: PKCEStartInputBody = props.account ? {
      alias: cleanAlias,
      reauthorize_account_id: props.account.id
    } : {
      alias: cleanAlias,
      email: form.email.trim() || undefined,
      tier: form.tier,
      role: form.role,
      proxy_url: form.proxy_url.trim() || undefined,
      note: form.note.trim() || undefined
    };
    const login = currentLoginMarker();
    const res = await apiFetch<PKCEStartOutputBody>("/api/accounts/oauth/start", {
      method: "POST",
      body: payload
    });
    if (!props.open || currentLoginMarker() !== login) throw new DOMException("会话已切换", "AbortError");
    return { res, login };
  },
  onSuccess: ({ res, login }) => {
    if (!props.open || currentLoginMarker() !== login) return;
    savePendingOAuth(res, props.account?.id ?? null, login);
    startResult.value = res;
    authCode.value = "";
    stepError.value = "";
    step.value = 2;
    if (res.mode === "simulation") {
      ui.notify("info", "已生成演练授权会话", "可直接填写测试授权码");
    } else {
      ui.notify("info", "已生成一次性开放授权链接", "请在浏览器打开确认后回填回调授权码");
    }
  },
  onError: (err) => {
    if (err?.name === "AbortError") return;
    const msg = err instanceof Error ? err.message : "生成授权链接失败";
    stepError.value = redactOAuthCode(msg, authCode.value);
    ui.notify("error", "生成授权链接失败", displayOAuthMessage(stepError.value));
  }
});

const exchangeMutation = useMutation({
  mutationFn: async () => {
    stepError.value = "";
    codeInvalid.value = false;
    if (!startResult.value) {
      stepError.value = "授权会话尚未建立，请先返回第一步生成链接";
      throw new Error(stepError.value);
    }
    const raw = authCode.value.trim();
    if (!raw) {
      codeInvalid.value = true;
      stepError.value = "请粘贴谷歌返回的授权码或包含 code= 参数的完整回调地址";
      throw new Error(stepError.value);
    }
    const payload: PKCEExchangeInputBody = {
      session_id: startResult.value.session_id,
      state: startResult.value.state,
      code: raw
    };
    const login = currentLoginMarker();
    const res = await apiFetch<PKCEExchangeOutputBody>("/api/accounts/oauth/exchange", {
      method: "POST",
      body: payload
    });
    return { res, login, sessionId: payload.session_id };
  },
  onSuccess: ({ res, login, sessionId }) => {
    if (!props.open || currentLoginMarker() !== login || sessionId !== startResult.value?.session_id) return;
    clearPendingOAuth();
    authCode.value = "";
    stepError.value = "";
    step.value = 3;
    ui.notify(res.account.last_error ? "info" : "success", res.message || "账号开放授权绑定成功");
    emit("completed");
  },
  onError: (err) => {
    if (err?.name === "AbortError") return;
    const msg = err instanceof Error ? err.message : "换取加密凭据失败";
    stepError.value = redactOAuthCode(msg, authCode.value);
    ui.notify("error", "换取加密凭据失败", displayOAuthMessage(stepError.value));
  }
});

function backToStepOne(): void {
  clearPendingOAuth();
  authCode.value = "";
  startResult.value = null;
  stepError.value = "";
  codeInvalid.value = false;
  step.value = 1;
}
</script>

<template>
  <ModalDialog
    :open="open"
    :title="account ? '重新授权谷歌账号' : '谷歌开放授权三步接入'"
    subtitle="连接谷歌账号以管理云端算力"
    size="lg"
    :busy="startMutation.isPending.value || exchangeMutation.isPending.value"
    @update:open="emit('update:open', $event)"
  >
    <template #icon>
      <span class="auth-mark"><KeyRound :size="18" aria-hidden="true" /></span>
    </template>

    <!-- 三步进度指示条 -->
    <ol class="mb-4 grid grid-cols-3 gap-2 text-xs" aria-label="授权进度">
      <li
        v-for="(label, idx) in [account ? '1. 确认原账号' : '1. 填写账号信息', '2. 授权并回填码', account ? '3. 更新授权' : '3. 加密绑定完成']"
        :key="label"
        class="oauth-step"
        :aria-current="step === idx + 1 ? 'step' : undefined"
        :class="{ 'is-complete': step > idx + 1 }"
      >
        <CheckCircle2 v-if="step > idx + 1" class="h-4 w-4 shrink-0" aria-hidden="true" />
        <span>{{ label }}</span>
      </li>
    </ol>

    <!-- 弹窗内联红框校验反馈 -->
    <div
      v-if="stepError"
      role="alert"
      id="oauth-step-error"
      class="auth-body mb-4 flex items-start gap-2 rounded-xl border border-rose-500/40 bg-rose-500/10 px-3.5 py-2.5 text-rose-700 dark:text-rose-300"
    >
      <AlertCircle class="mt-0.5 h-4 w-4 shrink-0" />
      <span>{{ displayOAuthMessage(stepError) }}</span>
    </div>

    <!-- 第一步 -->
    <div v-if="step === 1" class="auth-body space-y-3.5">
      <div v-if="oauthConfig.isFetching.value" role="status" class="auth-note">
        <LoaderCircle class="h-4 w-4 animate-spin" aria-hidden="true" /> 正在检查网页授权配置…
      </div>
      <div v-else-if="!oauthReady" class="rounded-xl border border-amber-500/30 bg-amber-500/10 p-3.5">
        <div role="status" class="flex items-start gap-2">
          <AlertCircle class="mt-0.5 h-4 w-4 shrink-0 text-amber-600 dark:text-amber-400" aria-hidden="true" />
          <div>
            <p class="font-semibold text-nexus-text">{{ oauthConfig.isError.value ? "暂时无法检查网页授权配置" : "网页授权尚未配置完成" }}</p>
            <p class="mt-1 leading-relaxed text-nexus-secondary">
              {{ oauthConfig.isError.value ? "请确认能连接算力台，然后重新检查。" : "请管理员核对以下设置，完成后重新检查。" }}
            </p>
            <ul v-if="!oauthConfig.isError.value && oauthIssues.length" class="mt-2 list-disc space-y-1 pl-4 text-amber-900 dark:text-amber-200">
              <li v-for="issue in oauthIssues" :key="issue">{{ issue }}</li>
            </ul>
            <details v-if="!oauthConfig.isError.value && oauthIssues.length && oauthConfig.data.value?.message" class="mt-2">
              <summary class="cursor-pointer py-1 font-medium text-nexus-accent">管理员配置说明</summary>
              <p class="mt-1 break-words leading-relaxed text-nexus-muted">{{ oauthConfig.data.value.message }}</p>
            </details>
            <p v-else-if="!oauthConfig.isError.value && oauthConfig.data.value?.message" class="mt-2 text-nexus-muted">{{ oauthConfig.data.value.message }}</p>
          </div>
        </div>
        <button type="button" class="nexus-btn-secondary mt-3" @click="oauthConfig.refetch()">
          <RotateCw class="h-3.5 w-3.5" aria-hidden="true" />重新检查配置
        </button>
      </div>
      <p v-else role="status" class="flex items-start gap-2 rounded-xl border border-emerald-500/20 bg-emerald-500/5 px-3 py-2.5 leading-relaxed text-nexus-secondary">
        <CheckCircle2 class="mt-0.5 h-4 w-4 shrink-0 text-[color:var(--nexus-positive)]" aria-hidden="true" />
        {{ oauthConfig.data.value?.mode === "simulation" ? "当前为演练模式，可使用测试授权码体验绑定流程。" : account ? "网页授权配置已就绪，请使用原谷歌账号完成授权。" : "网页授权配置已就绪，可填写账号信息并生成谷歌授权链接。" }}
      </p>
      <div v-if="account" class="flex items-start gap-3">
        <span class="auth-mark"><UserRound class="h-4 w-4" aria-hidden="true" /></span>
        <div class="min-w-0 space-y-1">
          <p class="text-sm font-semibold">正在为「{{ maskAccountAlias(account.alias, ui.privacyMask) }}」更新授权</p>
          <p v-if="account.email" class="break-all text-nexus-secondary">{{ maskEmail(account.email, ui.privacyMask) }}</p>
          <p class="leading-relaxed text-nexus-muted">
            {{ oauthConfig.data.value?.mode === "simulation" ? "测试授权将更新这条演练账号记录。" : "请在谷歌同意页选择这个账号。新的授权将关联原账号及其余额记录。" }}
          </p>
        </div>
      </div>
      <div v-if="oauthReady && !account" class="grid grid-cols-1 gap-3 sm:grid-cols-2">
        <div>
          <label class="auth-label" for="oauth-alias">
            <UserRound aria-hidden="true" />账号别名 <span class="text-rose-500">*</span>
          </label>
          <input
            id="oauth-alias"
            aria-required="true"
            :aria-invalid="aliasInvalid"
            :aria-describedby="aliasInvalid ? 'oauth-step-error' : undefined"
            v-model="form.alias"
            type="text"
            placeholder="例如：东京主力号 / A5"
            class="nexus-input"
            :class="aliasInvalid ? 'border-rose-500 ring-2 ring-rose-500/20' : ''"
            @input="aliasInvalid = false; stepError = ''"
          />
        </div>
        <div>
          <label class="auth-label" for="oauth-email"><Mail aria-hidden="true" />参考邮箱（可选）</label>
          <input
            id="oauth-email"
            v-model="form.email"
            type="email"
            placeholder="留空将在授权后自动识别"
            class="nexus-input"
          />
        </div>
        <div>
          <label class="auth-label" for="oauth-tier"><CreditCard aria-hidden="true" />本地参考档位</label>
          <select id="oauth-tier" v-model="form.tier" class="nexus-select">
            <option value="free">免费版</option>
            <option value="pro">专业版</option>
            <option value="pro_plus">专业加强版</option>
            <option value="enterprise">企业版</option>
          </select>
        </div>
        <div>
          <label class="auth-label" for="oauth-role"><Cpu aria-hidden="true" />分工角色</label>
          <select id="oauth-role" v-model="form.role" class="nexus-select">
            <option value="compute">纯算力号</option>
            <option value="hybrid">存算一体号</option>
            <option value="storage">纯存储号</option>
          </select>
        </div>
      </div>

      <div v-if="oauthReady && !account" class="space-y-2">
        <label class="auth-label" for="oauth-proxy"><Globe aria-hidden="true" />专属出口代理（可选）</label>
        <select id="oauth-proxy" v-model="proxyChoice" class="nexus-select">
          <option v-for="p in PROXY_PRESETS" :key="p.value" :value="p.value">{{ p.label }}</option>
        </select>
        <input
          v-if="proxyChoice === '__custom__'"
          aria-label="专属代理地址"
          v-model="form.proxy_url"
          type="text"
          placeholder="输入专属代理，如 socks5://127.0.0.1:7890"
          class="nexus-input font-mono"
        />
        <p v-if="healthyRegionSummary" class="text-[color:var(--nexus-positive)]">
          提示：{{ healthyRegionSummary }}，留空即可在多区域抢卡中自动调度。
        </p>
      </div>
      <details class="auth-advanced">
        <summary>
          <Terminal class="h-4 w-4 text-nexus-accent" aria-hidden="true" />
          使用官方原生命令行
          <ChevronDown class="h-4 w-4" aria-hidden="true" />
        </summary>
        <p class="border-t border-nexus-border pt-2.5 leading-relaxed text-nexus-muted">在服务器原生命令行终端运行 <code class="font-mono text-nexus-text">colab whoami</code>。首次使用时打开谷歌授权确认页，将授权码输入该终端；已有环境可在此检查身份与云端算力权限。</p>
        <button type="button" class="nexus-btn-secondary mt-2" :disabled="cliCheck.isPending.value" @click="cliCheck.mutate()">
          <LoaderCircle v-if="cliCheck.isPending.value" class="h-4 w-4 animate-spin" aria-hidden="true" />
          {{ cliCheck.isPending.value ? "正在验证…" : "验证服务器上的原生命令行授权" }}
        </button>
        <p v-if="cliCheck.data.value || cliCheck.error.value" class="mt-2 text-nexus-muted" role="status">{{ displayOAuthMessage(cliCheck.data.value?.message || cliCheck.error.value?.message) }}</p>
      </details>
    </div>

    <!-- 第二步 -->
    <div v-else-if="step === 2 && startResult" class="auth-body space-y-4">
      <div class="auth-note">
        <Info class="mt-0.5 h-4 w-4 shrink-0 text-nexus-accent" aria-hidden="true" />
        {{ startResult.instructions ?? (startResult.mode === "simulation" ? "已恢复此标签的演练授权会话。请在下方填写测试授权码。" : "已恢复此标签的授权会话。如果还没有授权，请点「新窗口打开」继续。授权完成后，复制谷歌跳回本站的完整链接，粘贴到下方。") }}
      </div>

      <div v-if="startResult.auth_url" class="space-y-1.5">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <span class="auth-label"><Link2 aria-hidden="true" />{{ startResult.mode === "simulation" ? "演练授权链接" : "官方授权链接" }}</span>
          <div class="flex flex-wrap items-center gap-2">
            <CopyButton :text="startResult.auth_url" label="复制链接" toast-target="授权链接" class="auth-copy" />
            <a
              v-if="startResult.mode !== 'simulation'"
              :href="safeHref(startResult.auth_url)"
              target="_blank"
              rel="noopener noreferrer"
              class="nexus-btn-primary"
            >
              <ExternalLink class="h-4 w-4" aria-hidden="true" />
              新窗口打开
            </a>
          </div>
        </div>
        <div tabindex="0" class="max-h-28 overflow-y-auto break-all rounded-xl border border-nexus-border bg-nexus-elevated/60 p-2.5 font-mono text-nexus-secondary">
          {{ maskSensitive(startResult.auth_url, ui.privacyMask, 24, 8) }}
        </div>
      </div>

      <div class="space-y-1.5">
        <label class="auth-label" for="oauth-code">
          <KeyRound aria-hidden="true" />
          <span>粘贴回调授权码（或包含 code= 的回调完整链接） <span class="text-rose-500">*</span></span>
        </label>
        <input
          id="oauth-code"
          type="password"
          autocomplete="off"
          spellcheck="false"
          aria-required="true"
          :aria-invalid="codeInvalid"
          :aria-describedby="codeInvalid ? 'oauth-step-error' : undefined"
          v-model="authCode"
          placeholder="4/0A... 或直接粘贴浏览器地址栏完整链接"
          class="nexus-input p-3 font-mono"
          :class="codeInvalid ? 'border-rose-500 ring-2 ring-rose-500/20' : ''"
          @input="codeInvalid = false; stepError = ''"
        />
      </div>
    </div>

    <!-- 第三步 -->
    <div v-else role="status" class="auth-body flex flex-col items-center py-6 text-center">
      <div v-if="exchangeMutation.data.value?.res.account.last_error" class="flex h-12 w-12 items-center justify-center rounded-2xl bg-amber-500/12 text-amber-600 dark:text-amber-400">
        <AlertCircle class="h-6 w-6" />
      </div>
      <div v-else class="flex h-12 w-12 items-center justify-center rounded-2xl bg-emerald-500/10 text-[color:var(--nexus-positive)] ring-4 ring-emerald-500/5">
        <CheckCircle2 class="h-6 w-6" />
      </div>
      <h4 class="mt-3 text-base font-semibold">{{ account ? "原账号的授权已更新" : startResult?.mode === "simulation" ? "演练账号绑定完成" : "账号授权已保存" }}</h4>
      <p class="mt-1 text-xs text-nexus-muted">
        {{ !account && startResult?.mode === "simulation" ? "已添加演练账号。" : displayOAuthMessage(exchangeMutation.data.value?.res.message) }}
      </p>
    </div>

    <div class="mt-4 flex items-start gap-2 border-t border-nexus-border pt-3 text-xs text-nexus-muted">
      <ShieldCheck class="mt-0.5 h-4 w-4 shrink-0 text-[color:var(--nexus-positive)]" aria-hidden="true" />
      <span>刷新令牌采用本地主密钥加密持久化，严禁上传任何第三方服务</span>
    </div>

    <template #footer>
      <button :disabled="startMutation.isPending.value || exchangeMutation.isPending.value"
        v-if="step === 2"
        type="button"
        class="nexus-btn-secondary mr-auto max-sm:flex-auto"
        @click="backToStepOne"
      >
        <ArrowLeft class="h-3.5 w-3.5" />
        {{ account ? "返回确认原账号" : "返回修改信息" }}
      </button>
      <button :disabled="startMutation.isPending.value || exchangeMutation.isPending.value"
        type="button"
        class="max-sm:flex-auto"
        :class="step === 3 ? 'nexus-btn-primary' : 'nexus-btn-secondary'"
        @click="emit('update:open', false)"
      >
        {{ step === 3 ? "完成关闭" : step === 2 && stepError ? "返回账号列表" : "取消" }}
      </button>
      <button
        v-if="step === 1"
        type="button"
        :disabled="!oauthReady || startMutation.isPending.value"
        class="nexus-btn-primary max-sm:flex-auto"
        @click="startMutation.mutate()"
      >
        <LoaderCircle v-if="startMutation.isPending.value" class="h-4 w-4 animate-spin" aria-hidden="true" />
        {{ startMutation.isPending.value ? "生成中..." : "下一步：生成授权链接" }}
        <ArrowRight v-if="!startMutation.isPending.value" class="h-4 w-4" aria-hidden="true" />
      </button>
      <button
        v-else-if="step === 2"
        type="button"
        :disabled="exchangeMutation.isPending.value"
        class="nexus-btn-primary max-sm:w-full"
        @click="exchangeMutation.mutate()"
      >
        <LoaderCircle v-if="exchangeMutation.isPending.value" class="h-4 w-4 animate-spin" aria-hidden="true" />
        <ShieldCheck v-else class="h-4 w-4" aria-hidden="true" />
        {{ exchangeMutation.isPending.value ? "核验绑定中..." : account ? "提交授权码更新原账号" : "提交授权码完成绑定" }}
      </button>
    </template>
  </ModalDialog>
</template>

<style scoped src="./authDialog.css"></style>
<style scoped>
.oauth-step {
  @apply flex min-w-0 items-center justify-center gap-1.5 border-b-[3px] border-nexus-border pb-2 text-center font-medium text-nexus-muted;
  text-wrap: balance;
  transition: color var(--nexus-speed), border-color var(--nexus-speed);
}
.oauth-step[aria-current="step"] {
  color: var(--nexus-accent);
  border-color: currentColor;
  font-weight: 600;
}
.oauth-step.is-complete {
  color: var(--nexus-positive);
  border-color: currentColor;
}
@media (max-width: 479px) {
  .oauth-step { flex-direction: column; gap: .25rem; justify-content: flex-end; }
}
</style>
