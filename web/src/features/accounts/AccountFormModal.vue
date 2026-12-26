<script setup lang="ts">
// 新建与编辑谷歌算力账号表单弹窗（禁用浏览器原生英文气泡，全中文行内校验标红与契约对齐）
import { computed, reactive, ref, watch } from "vue";
import { useMutation } from "@tanstack/vue-query";
import { Eye, EyeOff, LoaderCircle, LockKeyhole, Save, UserPen, UserPlus } from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import { useUiStore } from "@/shared/stores/uiStore";
import { maskPrivacyText, maskSensitive } from "@/shared/utils/format";
import { isAccountCooling } from "../racer/racerAccounts";
import { accountPlan, googlePlans, manualPlan, monthlyLabel } from "./accountPlans";

type AccountOut = components["schemas"]["AccountOut"];
type AccountCreateInput = components["schemas"]["AccountCreateInput"];
type AccountUpdateInput = components["schemas"]["AccountUpdateInput"];

const EMAIL_RE = /^[^\s@]+@[^\s@]+\.[^\s@]{2,}$/;
const PROXY_URL_RE = /^(https?|socks5h?):\/\/\S+$/i;
const MAX_INITIAL_CU = 1_000_000;

const props = defineProps<{
  open: boolean;
  editing: AccountOut | null;
  storageInUse?: boolean;
}>();

const emit = defineEmits<{
  (e: "update:open", val: boolean): void;
  (e: "saved"): void;
}>();

const ui = useUiStore();
const isEdit = computed(() => props.editing !== null);
const revealEmailInPrivacy = ref(false);
const revealProxyInPrivacy = ref(false);
const maskEmailInput = computed(() => ui.privacyMask && !revealEmailInPrivacy.value);
const maskProxyInput = computed(() => ui.privacyMask && !revealProxyInPrivacy.value);
watch(
  () => ui.privacyMask,
  (masked) => {
    if (masked) {
      revealEmailInPrivacy.value = false;
      revealProxyInPrivacy.value = false;
    }
  }
);

const form = reactive({
  alias: "",
  email: "",
  tier: "pro",
  googleAI: "auto" as NonNullable<AccountUpdateInput["google_ai_plan"]>,
  role: "compute",
  cu_balance: 100,
  status: "active",
  proxy_url: "",
  clear_proxy: false,
  note: "",
  clear_cooldown: false
});

const confirmOwnerChange = ref(false);
// 原生命令行托管账号及已绑定开放授权凭据的账号，后端拒绝直接修改邮箱。
const emailLocked = computed(() =>
  Boolean(props.editing && (props.editing.cli_managed || props.editing.cli_web_oauth || props.editing.has_credentials))
);
const editingCooling = computed(() => isAccountCooling(props.editing));
const changingEmail = computed(() => Boolean(props.editing && !emailLocked.value &&
  form.email.trim().toLowerCase() !== props.editing.email.trim().toLowerCase()));
watch([() => form.email, () => props.editing?.id, () => props.open], () => { confirmOwnerChange.value = false; });

const fieldErrors = reactive({
  alias: "",
  email: "",
  cu_balance: "",
  proxy_url: ""
});

function clearFieldErrors(): void {
  fieldErrors.alias = "";
  fieldErrors.email = "";
  fieldErrors.cu_balance = "";
  fieldErrors.proxy_url = "";
}

function validateForm(): boolean {
  clearFieldErrors();
  const cleanAlias = form.alias.trim();
  const cleanEmail = form.email.trim();
  const cleanProxy = form.proxy_url.trim();

  if (!cleanAlias) {
    fieldErrors.alias = "请填写账号别名，方便区分多个算力账号";
  } else if (Array.from(cleanAlias).length > 60) {
    fieldErrors.alias = "账号别名长度不能超过 60 个字符";
  }

  if (!cleanEmail) {
    fieldErrors.email = "请填写谷歌邮箱地址";
  } else if (!EMAIL_RE.test(cleanEmail)) {
    fieldErrors.email = "邮箱格式不正确，请输入包含 @ 和完整域名的邮箱（如 user@gmail.com）";
  }

  if (!isEdit.value) {
    if (!Number.isFinite(form.cu_balance) || form.cu_balance < 0) {
      fieldErrors.cu_balance = "初始余额必须为大于或等于 0 的有效数字";
    } else if (form.cu_balance > MAX_INITIAL_CU) {
      fieldErrors.cu_balance = `初始余额不能超过 ${MAX_INITIAL_CU.toLocaleString("zh-CN")} 计算单元`;
    }
  }

  if (!form.clear_proxy && cleanProxy && !PROXY_URL_RE.test(cleanProxy)) {
    fieldErrors.proxy_url = "代理地址须以 http://、https://、socks5:// 或 socks5h:// 开头";
  }

  return !fieldErrors.alias && !fieldErrors.email && !fieldErrors.cu_balance && !fieldErrors.proxy_url;
}

const dialogGeneration = ref(0);
watch(
  () => [props.open, props.editing] as const,
  ([isOpen, acc]) => {
    dialogGeneration.value += 1;
    if (!isOpen) return;
    clearFieldErrors();
    revealEmailInPrivacy.value = false;
    revealProxyInPrivacy.value = false;
    form.googleAI = acc ? manualPlan(acc) : "auto";
    if (acc) {
      form.alias = acc.alias;
      form.email = acc.email;
      form.tier = acc.tier || "pro";
      form.role = acc.role || "compute";
      form.cu_balance = acc.cu_balance;
      form.status = acc.status === "active" && isAccountCooling(acc) ? "cooldown" : (acc.status || "active");
      form.proxy_url = "";
      form.clear_proxy = false;
      form.note = acc.note || "";
      form.clear_cooldown = false;
    } else {
      form.alias = "";
      form.email = "";
      form.tier = "pro";
      form.role = "compute";
      form.cu_balance = 100;
      form.status = "active";
      form.proxy_url = "";
      form.clear_proxy = false;
      form.note = "";
      form.clear_cooldown = false;
    }
  },
  { immediate: true }
);

const saveMutation = useMutation({
  mutationFn: async (_submittedGen?: number) => {
    const cleanAlias = form.alias.trim();
    const cleanEmail = form.email.trim();
    const original = props.editing;
    if (original) {
      if (props.storageInUse && form.role === "compute" && original.role !== "compute") {
        throw new Error("该账号仍被其他账号用作存储号，请先解除绑定。");
      }
      const payload: AccountUpdateInput = {};
      const isEmailLocked = Boolean(original.cli_managed || original.cli_web_oauth || original.has_credentials);
      if (cleanAlias !== original.alias.trim()) payload.alias = cleanAlias;
      if (!isEmailLocked && cleanEmail.toLowerCase() !== original.email.trim().toLowerCase()) {
        payload.email = cleanEmail;
        if (changingEmail.value && confirmOwnerChange.value) payload.confirm_node_owner_change = true;
      }
      if (form.tier !== (original.tier || "pro")) payload.tier = form.tier;
      if (form.googleAI !== manualPlan(original)) payload.google_ai_plan = form.googleAI;
      if (form.role !== (original.role || "compute")) payload.role = form.role;
      const wasCooling = isAccountCooling(original);
      const initialDisplayStatus = original.status === "active" && wasCooling ? "cooldown" : (original.status || "active");
      if (form.status !== initialDisplayStatus && form.status !== (original.status || "active")) {
        payload.status = form.status;
      }
      if (form.note.trim() !== (original.note || "").trim()) payload.note = form.note.trim();
      if (form.clear_cooldown || (wasCooling && form.status === "active")) {
        payload.clear_cooldown = true;
      }
      if (form.clear_proxy) {
        payload.proxy_url = "";
        payload.clear_proxy = true;
      } else if (form.proxy_url.trim()) {
        payload.proxy_url = form.proxy_url.trim();
      }
      if (Object.keys(payload).length === 0) return;
      return apiFetch<AccountOut>(`/api/accounts/${encodeURIComponent(original.id)}`, {
        method: "PATCH",
        body: payload
      });
    }
    const payload: AccountCreateInput = {
      alias: cleanAlias,
      email: cleanEmail,
      tier: form.tier,
      role: form.role,
      cu_balance: Number(form.cu_balance) || 0,
      note: form.note.trim() || undefined,
      proxy_url: form.proxy_url.trim() || undefined
    };
    return apiFetch<AccountOut>("/api/accounts", {
      method: "POST",
      body: payload
    });
  },
  onSuccess: (saved, submittedGen?: number) => {
    if (saved) ui.notify("success", isEdit.value ? "账号信息已更新" : "账号已添加至保险库");
    else ui.notify("info", "账号信息没有变化");
    if (submittedGen === undefined || (typeof dialogGeneration !== "undefined" && submittedGen === dialogGeneration.value)) {
      emit("update:open", false);
    }
    emit("saved");
  },
  onError: (err) => {
    if (err?.name === "AbortError") return;
    const detail = maskPrivacyText(err instanceof Error ? err.message : "", ui.privacyMask, [
      { value: form.alias, kind: "alias" },
      { value: form.email, kind: "email" },
      { value: props.editing?.proxy_url_masked, kind: "sensitive" }
    ]);
    ui.notify("error", isEdit.value ? "更新账号失败" : "新建账号失败", detail);
  }
});

function handleSubmit(): void {
  if (saveMutation.isPending.value) return;
  if (!validateForm() || (changingEmail.value && !confirmOwnerChange.value)) return;
  saveMutation.mutate(dialogGeneration.value);
}
</script>

<template>
  <ModalDialog
    :open="open"
    :title="isEdit ? '编辑算力账号' : '手动新建算力账号'"
    :subtitle="isEdit ? '管理账号信息、调度状态和代理' : '先填写账号信息，保存后可继续授权。'"
    size="lg"
    :busy="saveMutation.isPending.value"
    @update:open="emit('update:open', $event)"
  >
    <template #icon>
      <span class="grid h-8 w-8 place-items-center rounded-lg bg-nexus-accent-soft text-nexus-accent" aria-hidden="true">
        <UserPen v-if="isEdit" class="h-[18px] w-[18px]" />
        <UserPlus v-else class="h-[18px] w-[18px]" />
      </span>
    </template>
    <form id="account-form" class="space-y-4 text-xs" novalidate @submit.prevent="handleSubmit">
      <div class="grid grid-cols-1 gap-3 sm:grid-cols-[2fr_3fr]">
        <div class="min-w-0">
          <label for="acc-alias-input" class="field-label">账号别名</label>
          <input
            id="acc-alias-input"
            v-model="form.alias"
            type="text"
            maxlength="60"
            aria-required="true"
            :aria-invalid="Boolean(fieldErrors.alias)"
            :aria-describedby="fieldErrors.alias ? 'acc-alias-error' : undefined"
            placeholder="例如：主力 Pro 账号 A1"
            class="nexus-input"
            @input="fieldErrors.alias = ''"
            @blur="form.alias = form.alias.trim()"
          />
          <p v-if="fieldErrors.alias" id="acc-alias-error" role="alert" class="mt-1 text-[11px] text-rose-700 dark:text-rose-300">
            {{ fieldErrors.alias }}
          </p>
        </div>
        <div class="min-w-0">
          <div class="field-label flex items-center justify-between gap-2">
            <div class="flex items-center gap-1.5">
              <label for="acc-email-input">谷歌邮箱</label>
              <span v-if="emailLocked" class="inline-flex items-center gap-1 text-[11px] font-normal text-nexus-muted">
                <LockKeyhole class="h-3 w-3" aria-hidden="true" />只读
              </span>
            </div>
            <button
              v-if="ui.privacyMask"
              type="button"
              class="inline-flex items-center gap-1 text-[11px] font-normal text-nexus-accent hover:underline"
              @click="revealEmailInPrivacy = !revealEmailInPrivacy"
            >
              <EyeOff v-if="revealEmailInPrivacy" class="h-3 w-3" aria-hidden="true" />
              <Eye v-else class="h-3 w-3" aria-hidden="true" />
              {{ revealEmailInPrivacy ? "隐藏" : "临时显示" }}
            </button>
          </div>
          <input
            id="acc-email-input"
            v-model="form.email"
            :type="maskEmailInput ? 'password' : 'email'"
            autocomplete="off"
            :readonly="emailLocked"
            aria-required="true"
            :aria-invalid="Boolean(fieldErrors.email)"
            :aria-describedby="fieldErrors.email ? 'acc-email-error' : undefined"
            placeholder="user@example.com"
            class="nexus-input"
            :class="{ 'bg-nexus-elevated text-nexus-secondary': emailLocked }"
            @input="fieldErrors.email = ''"
            @blur="form.email = form.email.trim()"
          />
          <p v-if="emailLocked" class="mt-1 text-[11px] text-nexus-muted">
            {{ editing?.cli_managed ? "原生命令行托管账号不支持直接修改邮箱，请重新授权或重建账号。" : "已绑定开放授权凭据的账号不支持直接修改邮箱，请重新授权或重建账号。" }}
          </p>
          <label v-if="changingEmail" class="mt-2 flex items-start gap-2 rounded-lg bg-amber-500/10 p-3 leading-relaxed text-amber-800 dark:text-amber-200">
            <input v-model="confirmOwnerChange" type="checkbox" class="mt-0.5 shrink-0" />
            <span>确认变更登记邮箱，并更新关联显卡的登记身份。我已核对原邮箱下的会话，了解此操作不会转移或停止云端实例。</span>
          </label>
          <p v-if="fieldErrors.email" id="acc-email-error" role="alert" class="mt-1 text-[11px] text-rose-700 dark:text-rose-300">
            {{ fieldErrors.email }}
          </p>
        </div>
      </div>

      <div v-if="editing && form.role !== 'storage'" class="space-y-1.5">
        <label for="acc-google-ai" class="field-label">Google AI 套餐</label>
        <select id="acc-google-ai" v-model="form.googleAI" class="nexus-select">
          <option value="auto">自动识别（清除手动标注）</option>
          <option v-for="item in googlePlans" :key="item.value" :value="item.value">
            {{ item.label }}{{ item.monthly ? " · " + monthlyLabel(item.monthly) : "" }}
          </option>
        </select>
        <p v-if="form.googleAI === 'auto' && accountPlan(editing).filter === 'suggested'" class="text-xs text-nexus-muted">
          根据已有记录推测为 {{ accountPlan(editing).label }}，请以 Google One 订阅页为准。
        </p>
        <p class="text-xs leading-relaxed text-nexus-muted">
          <a class="text-nexus-accent underline" href="https://one.google.com/" target="_blank" rel="noopener noreferrer">前往 Google One 核对</a>，请确认登录的是此账号。手动标注只改变本地记录，月额度仅供参考。显卡权限以 Google 返回的清单为准。
        </p>
      </div>

      <div class="account-options grid gap-3 rounded-xl border border-nexus-border bg-nexus-elevated/65 p-3 sm:grid-cols-3">
        <div class="min-w-0">
          <label for="acc-tier" class="field-label">本地参考档位（与订阅无关）</label>
          <select
            id="acc-tier"
            v-model="form.tier"
            class="nexus-select"
          >
            <option value="free">免费版（本地默认）</option>
            <option value="pro">专业版</option>
            <option value="pro_plus">专业加强版</option>
            <option value="enterprise">企业版</option>
          </select>
        </div>
        <div class="min-w-0">
          <label for="acc-role" class="field-label">分工角色</label>
          <select
            id="acc-role"
            v-model="form.role"
            class="nexus-select"
          >
            <option value="compute" :disabled="storageInUse">纯算力号</option>
            <option value="hybrid">存算一体号</option>
            <option value="storage">纯存储号</option>
          </select>
          <p v-if="storageInUse" class="mt-1 text-xs text-nexus-muted">仍有账号使用此存储号，解除绑定后才能改为纯算力号。</p>
        </div>
        <div v-if="!isEdit" class="min-w-0">
          <label for="acc-balance" class="field-label">初始余额（计算单元）</label>
          <input
            id="acc-balance"
            v-model.number="form.cu_balance"
            type="number"
            inputmode="decimal"
            min="0"
            max="1000000"
            step="0.5"
            class="nexus-input font-mono num-tabular"
            :aria-invalid="Boolean(fieldErrors.cu_balance)"
            :aria-describedby="fieldErrors.cu_balance ? 'acc-balance-error' : undefined"
            @input="fieldErrors.cu_balance = ''"
          />
          <p v-if="fieldErrors.cu_balance" id="acc-balance-error" role="alert" class="mt-1 text-[11px] text-rose-700 dark:text-rose-300">
            {{ fieldErrors.cu_balance }}
          </p>
        </div>
        <div v-else class="min-w-0">
          <label for="acc-status" class="field-label">调度状态</label>
          <select
            id="acc-status"
            v-model="form.status"
            class="nexus-select"
            :class="{ 'text-emerald-800 dark:text-emerald-300': form.status === 'active' }"
          >
            <option value="active">健康可用</option>
            <option value="paused">暂停调度</option>
            <option value="frozen">风控冻结</option>
            <option value="cooldown">限流冷却</option>
            <option value="expired" :disabled="editing?.status !== 'expired'">需重新授权（已过期）</option>
          </select>
        </div>
      </div>

      <div>
        <div class="field-label flex flex-wrap items-center justify-between gap-2">
          <label for="acc-proxy">专属出口代理<span class="font-normal text-nexus-muted">（可选{{ isEdit ? "，留空保持原配置" : "" }}）</span>
          </label>
          <div class="flex items-center gap-2">
            <button
              v-if="ui.privacyMask"
              type="button"
              class="inline-flex items-center gap-1 text-[11px] font-normal text-nexus-accent hover:underline"
              @click="revealProxyInPrivacy = !revealProxyInPrivacy"
            >
              <EyeOff v-if="revealProxyInPrivacy" class="h-3 w-3" aria-hidden="true" />
              <Eye v-else class="h-3 w-3" aria-hidden="true" />
              {{ revealProxyInPrivacy ? "隐藏" : "临时显示" }}
            </button>
            <label
              v-if="isEdit && editing?.proxy_url_masked"
              class="account-check inline-flex cursor-pointer items-center gap-2 text-[11px] text-amber-800 dark:text-amber-300"
            >
              <input v-model="form.clear_proxy" type="checkbox" class="h-4 w-4 rounded accent-amber-600" />
              <span>清空当前已存代理</span>
            </label>
          </div>
        </div>
        <input
          id="acc-proxy"
          v-model="form.proxy_url"
          :type="maskProxyInput ? 'password' : 'text'"
          autocomplete="off"
          spellcheck="false"
          :disabled="form.clear_proxy"
          :placeholder="editing?.proxy_url_masked ? `已绑定 ${maskSensitive(editing.proxy_url_masked, ui.privacyMask)}` : 'socks5://127.0.0.1:7890'"
          class="nexus-input font-mono disabled:opacity-50"
          :aria-invalid="Boolean(fieldErrors.proxy_url)"
          :aria-describedby="fieldErrors.proxy_url ? 'acc-proxy-error' : undefined"
          @input="fieldErrors.proxy_url = ''"
        />
        <p v-if="fieldErrors.proxy_url" id="acc-proxy-error" role="alert" class="mt-1 text-[11px] text-rose-700 dark:text-rose-300">
          {{ fieldErrors.proxy_url }}
        </p>
      </div>

      <div>
        <label for="acc-note" class="field-label">备注说明</label>
        <input
          id="acc-note"
          v-model="form.note"
          type="text"
          placeholder="例如：主用于高显存模型推理"
          class="nexus-input"
        />
      </div>

      <label v-if="isEdit && editingCooling" class="account-check flex cursor-pointer items-center gap-2">
        <input v-model="form.clear_cooldown" type="checkbox" class="h-4 w-4 rounded accent-sky-600" />
        <span>同时清除当前限流冷却倒计时</span>
      </label>
    </form>

    <template #footer>
      <button :disabled="saveMutation.isPending.value"
        type="button"
        class="nexus-btn-secondary flex-1 px-4 py-2 sm:flex-none"
        @click="emit('update:open', false)"
      >
        取消
      </button>
      <button
        type="submit"
        form="account-form"
        :disabled="saveMutation.isPending.value || Boolean(changingEmail && !confirmOwnerChange)"
        class="nexus-btn-primary flex-[2] px-4 py-2 sm:flex-none"
      >
        <LoaderCircle v-if="saveMutation.isPending.value" class="h-4 w-4 motion-safe:animate-spin" aria-hidden="true" />
        <Save v-else class="h-4 w-4" aria-hidden="true" />
        {{ saveMutation.isPending.value ? "保存中..." : "保存账号" }}
      </button>
    </template>
  </ModalDialog>
</template>

<style scoped>
.field-label {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 0 8px;
  margin-bottom: 6px;
  color: var(--nexus-secondary);
  font-weight: 600;
}
.account-options option { color: var(--nexus-text); background: var(--nexus-surface); }
@media (min-width: 360px) and (max-width: 639px) {
  .account-options { grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .account-options > :last-child { grid-column: 1 / -1; }
}
@media (max-width: 639px), (pointer: coarse) {
  .account-check { min-height: 44px; }
  .nexus-input, .nexus-select { font-size: max(16px, var(--nexus-label-size)); }
}
</style>
