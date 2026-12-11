<script setup lang="ts">
// 新建与编辑谷歌算力账号表单弹窗（禁用浏览器原生英文气泡，全中文行内校验标红与契约对齐）
import { computed, reactive, watch } from "vue";
import { useMutation } from "@tanstack/vue-query";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import { useUiStore } from "@/shared/stores/uiStore";

type AccountOut = components["schemas"]["AccountOut"];
type AccountCreateInput = components["schemas"]["AccountCreateInput"];
type AccountUpdateInput = components["schemas"]["AccountUpdateInput"];

const EMAIL_RE = /^[^\s@]+@[^\s@]+\.[^\s@]{2,}$/;
const PROXY_URL_RE = /^(https?|socks5h?):\/\/\S+$/i;

const props = defineProps<{
  open: boolean;
  editing: AccountOut | null;
}>();

const emit = defineEmits<{
  (e: "update:open", val: boolean): void;
  (e: "saved"): void;
}>();

const ui = useUiStore();
const isEdit = computed(() => props.editing !== null);

const form = reactive({
  alias: "",
  email: "",
  tier: "pro",
  role: "compute",
  cu_balance: 100,
  status: "active",
  proxy_url: "",
  clear_proxy: false,
  note: "",
  clear_cooldown: false
});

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
    }
  }

  if (!form.clear_proxy && cleanProxy && !PROXY_URL_RE.test(cleanProxy)) {
    fieldErrors.proxy_url = "代理地址须以 http://、https:// 或 socks5:// 开头";
  }

  return !fieldErrors.alias && !fieldErrors.email && !fieldErrors.cu_balance && !fieldErrors.proxy_url;
}

watch(
  () => [props.open, props.editing] as const,
  ([isOpen, acc]) => {
    if (!isOpen) return;
    clearFieldErrors();
    if (acc) {
      form.alias = acc.alias;
      form.email = acc.email;
      form.tier = acc.tier || "pro";
      form.role = acc.role || "compute";
      form.cu_balance = acc.cu_balance;
      form.status = acc.status || "active";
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
  mutationFn: async () => {
    const cleanAlias = form.alias.trim();
    const cleanEmail = form.email.trim();
    const original = props.editing;
    if (original) {
      const payload: AccountUpdateInput = {};
      if (cleanAlias !== original.alias.trim()) payload.alias = cleanAlias;
      if (cleanEmail !== original.email.trim()) payload.email = cleanEmail;
      if (form.tier !== (original.tier || "pro")) payload.tier = form.tier;
      if (form.role !== (original.role || "compute")) payload.role = form.role;
      if (form.status !== (original.status || "active")) payload.status = form.status;
      if (form.note.trim() !== (original.note || "").trim()) payload.note = form.note.trim();
      if (form.clear_cooldown) payload.clear_cooldown = true;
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
  onSuccess: (saved) => {
    if (saved) ui.notify("success", isEdit.value ? "账号信息已更新" : "账号已添加至保险库");
    else ui.notify("info", "账号信息没有变化");
    emit("update:open", false);
    emit("saved");
  },
  onError: (err) => {
    ui.notify("error", isEdit.value ? "更新账号失败" : "新建账号失败", err instanceof Error ? err.message : "");
  }
});

function handleSubmit(): void {
  if (saveMutation.isPending.value) return;
  if (!validateForm()) return;
  saveMutation.mutate();
}
</script>

<template>
  <ModalDialog
    :open="open"
    :title="isEdit ? '编辑算力账号' : '手动新建算力账号'"
    :subtitle="isEdit ? '修改别名、档位、调度状态与专属出口代理' : '登记账号基础档案，后续可随时绑定官方开放授权凭据'"
    size="md"
    :busy="saveMutation.isPending.value"
    @update:open="emit('update:open', $event)"
  >
    <form id="account-form" class="space-y-3.5 text-xs" novalidate @submit.prevent="handleSubmit">
      <div class="grid gap-3 sm:grid-cols-2">
        <div>
          <label for="acc-alias-input" class="mb-1 block font-medium text-nexus-muted">账号别名</label>
          <input
            id="acc-alias-input"
            v-model="form.alias"
            type="text"
            maxlength="60"
            placeholder="例如：主力 Pro 账号 A1"
            class="nexus-input"
            :class="fieldErrors.alias ? 'border-rose-500/70 focus:border-rose-500 focus:ring-rose-500/20' : ''"
            @input="fieldErrors.alias = ''"
            @blur="form.alias = form.alias.trim()"
          />
          <p v-if="fieldErrors.alias" role="alert" class="mt-1 text-[11px] text-rose-600 dark:text-rose-400">
            {{ fieldErrors.alias }}
          </p>
        </div>
        <div>
          <label for="acc-email-input" class="mb-1 block font-medium text-nexus-muted">谷歌邮箱</label>
          <input
            id="acc-email-input"
            v-model="form.email"
            type="email"
            :readonly="editing?.cli_managed"
            placeholder="user@example.com"
            class="nexus-input"
            :class="fieldErrors.email ? 'border-rose-500/70 focus:border-rose-500 focus:ring-rose-500/20' : ''"
            @input="fieldErrors.email = ''"
            @blur="form.email = form.email.trim()"
          />
          <p v-if="fieldErrors.email" role="alert" class="mt-1 text-[11px] text-rose-600 dark:text-rose-400">
            {{ fieldErrors.email }}
          </p>
        </div>
      </div>

      <div class="grid gap-3 sm:grid-cols-3">
        <div>
          <label class="mb-1 block font-medium text-nexus-muted">{{ editing?.cli_managed ? "本地参考档位" : "订阅档位" }}</label>
          <select
            v-model="form.tier"
            class="nexus-select"
          >
            <option value="free">免费版</option>
            <option value="pro">专业版</option>
            <option value="pro_plus">专业加强版</option>
            <option value="enterprise">企业版</option>
          </select>
        </div>
        <div>
          <label class="mb-1 block font-medium text-nexus-muted">分工角色</label>
          <select
            v-model="form.role"
            class="nexus-select"
          >
            <option value="compute">纯算力号</option>
            <option value="hybrid">存算一体号</option>
            <option value="storage">纯存储号</option>
          </select>
        </div>
        <div v-if="!isEdit">
          <label class="mb-1 block font-medium text-nexus-muted">初始余额（计算单元）</label>
          <input
            v-model.number="form.cu_balance"
            type="number"
            min="0"
            step="0.5"
            class="nexus-input font-mono num-tabular"
            :class="fieldErrors.cu_balance ? 'border-rose-500/70 focus:border-rose-500 focus:ring-rose-500/20' : ''"
            @input="fieldErrors.cu_balance = ''"
          />
          <p v-if="fieldErrors.cu_balance" role="alert" class="mt-1 text-[11px] text-rose-600 dark:text-rose-400">
            {{ fieldErrors.cu_balance }}
          </p>
        </div>
        <div v-else>
          <label class="mb-1 block font-medium text-nexus-muted">调度状态</label>
          <select
            v-model="form.status"
            class="nexus-select"
          >
            <option value="active">健康可用</option>
            <option value="paused">暂停调度</option>
            <option value="frozen">风控冻结</option>
            <option value="cooldown">限流冷却</option>
          </select>
        </div>
      </div>

      <div>
        <div class="mb-1 flex items-center justify-between gap-2">
          <label class="block font-medium text-nexus-muted">
            专属出口代理（可选{{ isEdit ? "，留空保持原配置" : "" }}）
          </label>
          <label
            v-if="isEdit && editing?.proxy_url_masked"
            class="inline-flex cursor-pointer items-center gap-1.5 text-[11px] text-amber-600 dark:text-amber-300"
          >
            <input v-model="form.clear_proxy" type="checkbox" class="h-3.5 w-3.5 rounded accent-amber-600" />
            <span>清空当前已存代理</span>
          </label>
        </div>
        <input
          v-model="form.proxy_url"
          type="text"
          :disabled="form.clear_proxy"
          :placeholder="editing?.proxy_url_masked ? `当前已绑定 ${editing.proxy_url_masked}（输入新地址覆盖）` : 'socks5://127.0.0.1:7890 或 http://127.0.0.1:7890'"
          class="nexus-input font-mono disabled:opacity-50"
          :class="fieldErrors.proxy_url ? 'border-rose-500/70 focus:border-rose-500' : ''"
          @input="fieldErrors.proxy_url = ''"
        />
        <p v-if="fieldErrors.proxy_url" role="alert" class="mt-1 text-[11px] text-rose-600 dark:text-rose-400">
          {{ fieldErrors.proxy_url }}
        </p>
      </div>

      <div>
        <label class="mb-1 block font-medium text-nexus-muted">备注说明</label>
        <input
          v-model="form.note"
          type="text"
          placeholder="例如：主用于高显存模型推理"
          class="nexus-input"
        />
      </div>

      <label v-if="isEdit && editing?.status === 'cooldown'" class="flex cursor-pointer items-center gap-2 pt-1">
        <input v-model="form.clear_cooldown" type="checkbox" class="h-4 w-4 rounded accent-sky-600" />
        <span>同时清除当前限流冷却倒计时</span>
      </label>
    </form>

    <template #footer>
      <button
        type="button"
        class="nexus-btn-secondary px-4 py-2"
        @click="emit('update:open', false)"
      >
        取消
      </button>
      <button
        type="submit"
        form="account-form"
        :disabled="saveMutation.isPending.value"
        class="nexus-btn-primary px-4 py-2"
      >
        {{ saveMutation.isPending.value ? "保存中..." : "保存账号" }}
      </button>
    </template>
  </ModalDialog>
</template>
