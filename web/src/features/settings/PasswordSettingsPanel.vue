<script setup lang="ts">
import { computed, ref, watch } from "vue";
import { useMutation, useQueryClient } from "@tanstack/vue-query";
import { AlertCircle, CheckCircle2, Eye, EyeOff, KeyRound } from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import { useAuthStore } from "@/shared/stores/authStore";
import { useUiStore } from "@/shared/stores/uiStore";

interface PasswordStrength {
  score: 0 | 1 | 2 | 3 | 4;
  label: string;
  barColor: string;
  textColor: string;
  tip: string;
}

const ui = useUiStore();
const auth = useAuthStore();
const queryClient = useQueryClient();

const currentPassword = ref("");
const newPassword = ref("");
const confirmPassword = ref("");
const showCurrentPwd = ref(false);
const showNewPwd = ref(false);
const showConfirmPwd = ref(false);
const formError = ref("");

watch([currentPassword, newPassword, confirmPassword], () => {
  if (formError.value) formError.value = "";
});

const strength = computed<PasswordStrength>(() => {
  const pwd = newPassword.value;
  if (!pwd) {
    return {
      score: 0,
      label: "待输入",
      barColor: "bg-nexus-elevated",
      textColor: "text-nexus-muted",
      tip: "建议 12 位以上字母、数字与符号组合（8～128 位）"
    };
  }
  const hasControl = /[\u0000-\u001f\u007f]/.test(pwd);
  const trimmedLen = Array.from(pwd.replace(/^\p{White_Space}+|\p{White_Space}+$/gu, "")).length;
  const len = Array.from(pwd).length;
  if (hasControl) {
    return { score: 1, label: "含非法字符", barColor: "bg-rose-500", textColor: "text-rose-600 dark:text-rose-400", tip: "管理员口令不能包含控制字符" };
  }
  if (len > 128) {
    return { score: 1, label: "超过上限", barColor: "bg-rose-500", textColor: "text-rose-600 dark:text-rose-400", tip: "管理员口令最多可输入 128 个字符" };
  }
  if (trimmedLen < 8) {
    return { score: 1, label: "长度不足", barColor: "bg-rose-500", textColor: "text-rose-600 dark:text-rose-400", tip: "去除首尾空白后至少 8 位字符" };
  }
  let score = 0;
  if (len >= 8) score += 1;
  if (len >= 12) score += 1;
  const kinds = [/[a-z]/.test(pwd), /[A-Z]/.test(pwd), /\d/.test(pwd), /[^a-zA-Z0-9]/.test(pwd)].filter(Boolean).length;
  if (kinds >= 2) score += 1;
  if (kinds >= 3) score += 1;

  const clamped = Math.max(1, Math.min(4, score)) as 1 | 2 | 3 | 4;
  if (clamped === 1) {
    return { score: 1, label: "偏弱", barColor: "bg-rose-500", textColor: "text-rose-600 dark:text-rose-400", tip: "建议混用大小写与数字" };
  }
  if (clamped === 2) {
    return { score: 2, label: "尚可", barColor: "bg-amber-500", textColor: "text-amber-600 dark:text-amber-300", tip: "满足基础安全要求" };
  }
  if (clamped === 3) {
    return { score: 3, label: "良好", barColor: "bg-sky-500", textColor: "text-sky-600 dark:text-sky-300", tip: "防护强度良好" };
  }
  return { score: 4, label: "极佳", barColor: "bg-emerald-500", textColor: "text-emerald-600 dark:text-emerald-300", tip: "高强度管理员口令" };
});

const confirmMatched = computed(
  () => confirmPassword.value.length > 0 && newPassword.value === confirmPassword.value
);
const confirmMismatch = computed(
  () => confirmPassword.value.length > 0 && newPassword.value !== confirmPassword.value
);

const changePwdMutation = useMutation({
  mutationFn: () =>
    apiFetch<{ ok: boolean; message: string }>("/api/auth/change-password", {
      method: "POST",
      body: {
        current_password: currentPassword.value,
        new_password: newPassword.value
      }
    }),
  onSuccess: (res) => {
    ui.notify("success", res.message || "管理员口令修改成功");
    currentPassword.value = "";
    newPassword.value = "";
    confirmPassword.value = "";
    showCurrentPwd.value = false;
    showNewPwd.value = false;
    showConfirmPwd.value = false;
    formError.value = "";
    void auth.refreshStatus();
    void queryClient.invalidateQueries({ queryKey: ["settings-auth-sessions"] });
    void queryClient.invalidateQueries({ queryKey: ["system-preflight"] });
  },
  onError: (err) => {
    const msg = err instanceof Error ? err.message : "请核对原口令是否正确";
    formError.value = msg;
    ui.notify("error", "修改管理员口令失败", msg);
  }
});

function handleChangePassword(): void {
  if (changePwdMutation.isPending.value) return;
  formError.value = "";
  if (!currentPassword.value) {
    formError.value = "请输入当前管理员口令";
    return;
  }
  if (/[\u0000-\u001f\u007f]/.test(newPassword.value)) {
    formError.value = "新口令不能包含控制字符";
    return;
  }
  const trimmedNew = newPassword.value.replace(/^\p{White_Space}+|\p{White_Space}+$/gu, "");
  if (Array.from(trimmedNew).length < 8) {
    formError.value = "新口令去除首尾空白后至少需 8 位字符";
    return;
  }
  if (Array.from(newPassword.value).length > 128) {
    formError.value = "新口令长度最多不能超过 128 个字符";
    return;
  }
  if (newPassword.value !== confirmPassword.value) {
    formError.value = "两次输入的新口令不一致，请重新核对";
    return;
  }
  changePwdMutation.mutate();
}
</script>

<template>
  <section class="ops-panel password-panel nexus-card p-5">
    <div class="panel-heading mb-4 flex items-center gap-2">
      <span class="ops-symbol" aria-hidden="true"><KeyRound /></span>
      <h3 class="text-sm font-semibold text-nexus-text">修改管理员口令</h3>
    </div>

    <form class="space-y-4" @submit.prevent="handleChangePassword">
      <div class="password-fields">
        <div>
          <label class="ops-label" for="settings-currentPassword">当前口令</label>
          <div class="password-control">
            <input
              :disabled="changePwdMutation.isPending.value"
              id="settings-currentPassword"
              v-model="currentPassword"
              :type="showCurrentPwd ? 'text' : 'password'"
              autocomplete="current-password"
              placeholder="输入当前登录口令"
              class="nexus-input pr-9"
            />
            <button
              type="button"
              class="absolute right-2 top-1/2 -translate-y-1/2 rounded-lg p-1 text-nexus-muted transition hover:bg-nexus-elevated hover:text-nexus-text"
              :aria-label="showCurrentPwd ? '隐藏当前口令' : '显示当前口令'"
              @click="showCurrentPwd = !showCurrentPwd"
            >
              <EyeOff v-if="showCurrentPwd" class="h-3.5 w-3.5" />
              <Eye v-else class="h-3.5 w-3.5" />
            </button>
          </div>
        </div>

        <div>
          <label class="ops-label" for="settings-newPassword">新管理员口令（8～128 位）</label>
          <div class="password-control">
            <input
              :disabled="changePwdMutation.isPending.value"
              id="settings-newPassword"
              v-model="newPassword"
              maxlength="128"
              :type="showNewPwd ? 'text' : 'password'"
              autocomplete="new-password"
              placeholder="建议字母、数字与符号组合"
              class="nexus-input pr-9"
            />
            <button
              type="button"
              class="absolute right-2 top-1/2 -translate-y-1/2 rounded-lg p-1 text-nexus-muted transition hover:bg-nexus-elevated hover:text-nexus-text"
              :aria-label="showNewPwd ? '隐藏新口令' : '显示新口令'"
              @click="showNewPwd = !showNewPwd"
            >
              <EyeOff v-if="showNewPwd" class="h-3.5 w-3.5" />
              <Eye v-else class="h-3.5 w-3.5" />
            </button>
          </div>
          <!-- 4 格口令强度实时条 -->
          <div class="password-strength">
            <div class="grid grid-cols-4 gap-1">
              <div
                v-for="level in 4"
                :key="level"
                class="h-1 rounded-full transition-colors duration-200"
                :class="strength.score >= level ? strength.barColor : 'bg-nexus-elevated'"
              />
            </div>
            <div class="strength-details">
              <span class="text-nexus-muted">{{ strength.tip }}</span>
              <span class="shrink-0 font-medium" :class="strength.textColor">{{ strength.label }}</span>
            </div>
          </div>
        </div>

        <div>
          <div class="password-match">
            <label class="ops-label" for="settings-confirmPassword">再次确认新口令</label>
            <span v-if="confirmMatched" class="inline-flex items-center gap-0.5 text-[11px] font-medium text-emerald-600 dark:text-emerald-400">
              <CheckCircle2 class="h-3 w-3" />
              一致
            </span>
            <span v-else-if="confirmMismatch" class="text-[11px] font-medium text-rose-600 dark:text-rose-400">
              不一致
            </span>
          </div>
          <div class="password-control">
            <input
              :disabled="changePwdMutation.isPending.value"
              id="settings-confirmPassword"
              v-model="confirmPassword"
              maxlength="128"
              :aria-invalid="confirmMismatch"
              :type="showConfirmPwd ? 'text' : 'password'"
              autocomplete="new-password"
              placeholder="再次输入新口令"
              class="nexus-input pr-9"
              :class="
                confirmMismatch
                  ? 'border-rose-500/65 focus:border-rose-500 focus:ring-rose-500/20'
                  : confirmMatched
                    ? 'border-emerald-500/60 focus:border-emerald-500 focus:ring-emerald-500/20'
                    : ''
              "
            />
            <button
              type="button"
              class="absolute right-2 top-1/2 -translate-y-1/2 rounded-lg p-1 text-nexus-muted transition hover:bg-nexus-elevated hover:text-nexus-text"
              :aria-label="showConfirmPwd ? '隐藏确认口令' : '显示确认口令'"
              @click="showConfirmPwd = !showConfirmPwd"
            >
              <EyeOff v-if="showConfirmPwd" class="h-3.5 w-3.5" />
              <Eye v-else class="h-3.5 w-3.5" />
            </button>
          </div>
        </div>
      </div>

      <div
        v-if="formError"
        role="alert"
        class="flex items-center gap-2 rounded-xl border border-rose-500/35 bg-rose-500/10 px-3 py-2 text-xs text-rose-700 dark:text-rose-300"
      >
        <AlertCircle class="h-4 w-4 shrink-0 text-rose-500" />
        <span>{{ formError }}</span>
      </div>

      <div class="ops-footer">
        <span class="text-[11px] text-nexus-muted">
          口令经高强度单向哈希保存，修改后其余历史登录会话将按安全策略立即失效。
        </span>
        <button
          type="submit"
          :disabled="changePwdMutation.isPending.value"
          class="nexus-btn-primary py-2"
        >
          {{ changePwdMutation.isPending.value ? "保存中..." : "确认更新口令" }}
        </button>
      </div>
    </form>
  </section>
</template>
