<script setup lang="ts">
// 管理员首次设密与安全登录页（零冗余健康检查往返、自动聚焦、429 精准读秒冷却、大写锁定提醒与实时 4 格口令强度条）
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import {
  AlertTriangle,
  ArrowRight,
  Blocks,
  CheckCircle2,
  Clock3,
  Cpu,
  Eye,
  EyeOff,
  KeyRound,
  Lock,
  Moon,
  Network,
  ShieldCheck,
  Sun,
  Zap
} from "lucide-vue-next";
import { sanitizeRedirectPath } from "@/app/router";
import { ApiError } from "@/shared/api/client";
import { useAuthStore } from "@/shared/stores/authStore";
import { useUiStore } from "@/shared/stores/uiStore";

interface PasswordStrength {
  score: 0 | 1 | 2 | 3 | 4;
  label: string;
  barColor: string;
  textColor: string;
  tip: string;
}

const route = useRoute();
const router = useRouter();
const auth = useAuthStore();
const ui = useUiStore();

const safeRedirectTarget = computed(() => sanitizeRedirectPath(route.query.redirect));

const passwordInputRef = ref<HTMLInputElement | null>(null);
const password = ref("");
const confirmPassword = ref("");
const showPassword = ref(false);
const showConfirmPassword = ref(false);
const capsLockOn = ref(false);
const submitting = ref(false);
const errorText = ref("");
const lockoutSeconds = ref(0);

let lockoutTimer: number | undefined;

const isSetupMode = computed(() => !auth.initialized);
const isLockedOut = computed(() => lockoutSeconds.value > 0);

const shortVersion = computed(() => {
  const raw = (auth.version || "2.0.0").trim();
  const base = raw.split("+")[0].split("-")[0];
  return base.startsWith("v") ? base : `v${base}`;
});

const modeLabel = computed(() =>
  auth.runtimeMode === "simulation" ? "仿真演练" : "真实云端"
);

const lockoutFormatted = computed(() => {
  const sec = lockoutSeconds.value;
  if (sec <= 0) return "";
  if (sec < 60) return `${sec} 秒`;
  const min = Math.floor(sec / 60);
  const rem = sec % 60;
  return rem > 0 ? `${min} 分 ${rem} 秒` : `${min} 分钟`;
});

const setupLengthError = computed(() => {
  // 服务端用去掉首尾 Unicode 空白后的字符数判断最短长度，总长度按原值计算。
  const trimmed = password.value.replace(/^\p{White_Space}+|\p{White_Space}+$/gu, "");
  if (Array.from(trimmed).length < 8) return "请设置至少 8 个字符的口令，首尾空白不计入最少字符数";
  if (Array.from(password.value).length > 128) return "管理员口令最多可输入 128 个字符";
  return "";
});

const strength = computed<PasswordStrength>(() => {
  const pwd = password.value;
  if (!pwd) {
    return {
      score: 0,
      label: "待输入",
      barColor: "bg-nexus-elevated",
      textColor: "text-nexus-muted",
      tip: "可设置 8～128 个字符"
    };
  }
  if (setupLengthError.value) {
    return { score: 1, label: "长度不符", barColor: "bg-rose-500", textColor: "text-rose-500 dark:text-rose-400", tip: setupLengthError.value };
  }
  const len = Array.from(pwd).length;
  let score = 0;
  if (len >= 8) score += 1;
  if (len >= 12) score += 1;
  const kinds = [/[a-z]/.test(pwd), /[A-Z]/.test(pwd), /\d/.test(pwd), /[^a-zA-Z0-9]/.test(pwd)].filter(Boolean).length;
  if (kinds >= 2) score += 1;
  if (kinds >= 3) score += 1;

  const clamped = Math.max(1, Math.min(4, score)) as 1 | 2 | 3 | 4;
  if (clamped === 1) {
    return { score: 1, label: "偏弱", barColor: "bg-rose-500", textColor: "text-rose-500 dark:text-rose-400", tip: "建议混用字母与数字" };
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
  () => isSetupMode.value && confirmPassword.value.length > 0 && password.value === confirmPassword.value
);
const confirmMismatch = computed(
  () => isSetupMode.value && confirmPassword.value.length > 0 && password.value !== confirmPassword.value
);

function startLockoutCountdown(seconds: number): void {
  const safe = Math.max(1, Math.ceil(seconds));
  lockoutSeconds.value = safe;
  window.clearInterval(lockoutTimer);
  lockoutTimer = window.setInterval(() => {
    if (lockoutSeconds.value <= 1) {
      lockoutSeconds.value = 0;
      errorText.value = "";
      window.clearInterval(lockoutTimer);
      lockoutTimer = undefined;
      void nextTick(() => passwordInputRef.value?.focus({ preventScroll: true }));
    } else {
      lockoutSeconds.value -= 1;
    }
  }, 1000);
}

function handleCapsCheck(ev: KeyboardEvent): void {
  if (typeof ev.getModifierState === "function") {
    capsLockOn.value = ev.getModifierState("CapsLock");
  }
}

// 重新编辑口令时立即清除旧错误提示（冷却锁定期间除外）
watch([password, confirmPassword], () => {
  if (!isLockedOut.value && errorText.value) {
    errorText.value = "";
  }
});

onMounted(() => {
  void nextTick(() => {
    passwordInputRef.value?.focus({ preventScroll: true });
  });
});

onBeforeUnmount(() => {
  window.clearInterval(lockoutTimer);
});

async function handleSubmit() {
  if (submitting.value || isLockedOut.value) return;
  errorText.value = "";
  if (!password.value) {
    errorText.value = "请输入管理员口令";
    passwordInputRef.value?.focus();
    return;
  }
  if (isSetupMode.value) {
    if (setupLengthError.value) {
      errorText.value = setupLengthError.value;
      passwordInputRef.value?.focus();
      return;
    }
    if (password.value !== confirmPassword.value) {
      errorText.value = "两次输入的口令不一致，请核对";
      return;
    }
  }

  submitting.value = true;
  try {
    if (isSetupMode.value) {
      await auth.setup(password.value);
      ui.notify("success", "管理员口令初始化完成", `欢迎进入${ui.siteTitle}`);
    } else {
      await auth.login(password.value);
      ui.notify("success", `欢迎回到${ui.siteTitle}`);
    }
    await router.replace(safeRedirectTarget.value || { name: "dashboard" });
  } catch (err) {
    if (err instanceof ApiError) {
      if (isSetupMode.value && err.status === 409) {
        // 安装终端或另一标签已完成设密，改用登录表单并保留原来的目标页。
        auth.initialized = true;
        password.value = "";
        confirmPassword.value = "";
        showPassword.value = false;
        showConfirmPassword.value = false;
        await nextTick();
        errorText.value = "管理员口令已设置。请输入已设置的口令登录。";
        passwordInputRef.value?.focus();
        return;
      }
      errorText.value = err.detail;
      if (err.status === 429) {
        const fallbackSec = Number(err.detail.match(/(\d+)\s*秒/)?.[1] || 0);
        const waitSec = err.retryAfterSeconds || fallbackSec || 60;
        startLockoutCountdown(waitSec);
      }
    } else {
      errorText.value = "请求异常，请检查后端服务状态";
    }
  } finally {
    submitting.value = false;
  }
}
</script>

<template>
  <div class="nexus-ambient-bg relative flex min-h-[100dvh] flex-col items-center justify-center overflow-hidden bg-nexus-bg px-4 py-12">
    <!-- 克制精密工程点阵底纹与居中对称双层极光星晕 -->
    <div aria-hidden="true" class="nexus-dot-matrix pointer-events-none absolute inset-0" />
    <div
      aria-hidden="true"
      class="pointer-events-none absolute -top-44 left-1/2 h-[420px] w-[780px] -translate-x-1/2 rounded-full bg-gradient-to-b from-blue-500/18 via-indigo-500/10 to-transparent blur-3xl dark:from-sky-500/18 dark:via-indigo-500/14"
    />
    <div
      aria-hidden="true"
      class="pointer-events-none absolute left-1/2 top-1/2 h-[360px] w-[520px] -translate-x-1/2 -translate-y-1/2 rounded-full bg-gradient-to-tr from-sky-400/10 via-blue-500/8 to-indigo-500/10 blur-3xl dark:from-blue-600/12 dark:via-indigo-600/10 dark:to-sky-500/10"
    />

    <!-- 右上角亮暗主题快捷切换 -->
    <button
      type="button"
      class="absolute right-4 top-4 inline-flex h-9 items-center gap-1.5 rounded-xl border border-nexus-border-strong/75 bg-nexus-surface/95 px-3 text-xs font-medium text-nexus-secondary shadow-card backdrop-blur-xl transition hover:border-nexus-border-strong hover:text-nexus-text active:scale-[0.985] sm:right-6 sm:top-6 dark:border-nexus-border dark:bg-nexus-glass"
      :title="ui.darkMode ? '切换浅色云瓷主题' : '切换深色黑曜石主题'"
      @click="ui.toggleDarkMode()"
    >
      <Sun v-if="ui.darkMode" class="h-3.5 w-3.5 text-amber-400" />
      <Moon v-else class="h-3.5 w-3.5 text-indigo-600" />
      <span>{{ ui.darkMode ? "云瓷浅色" : "黑曜石" }}</span>
    </button>

    <div class="nexus-page-enter relative z-10 w-full max-w-[416px]">
      <!-- 居中高奢品牌头 + 三枚低噪点核心能力微胶囊 -->
      <div class="mb-6 flex flex-col items-center text-center">
        <div class="relative mb-3.5 inline-flex items-center justify-center">
          <div
            aria-hidden="true"
            class="absolute -inset-2 rounded-3xl bg-gradient-to-br from-blue-500/25 via-indigo-500/20 to-sky-400/20 blur-xl dark:from-sky-500/30 dark:to-indigo-600/25"
          />
          <div class="relative flex h-[52px] w-[52px] items-center justify-center rounded-2xl bg-gradient-to-br from-blue-600 via-blue-600 to-indigo-600 text-white shadow-glow ring-1 ring-white/25">
            <Cpu class="h-6 w-6" />
          </div>
        </div>
        <div class="flex items-center justify-center gap-2">
          <h1 class="text-xl font-semibold tracking-tight text-nexus-text">
            {{ ui.siteTitle }}
          </h1>
          <span class="num-tabular rounded-full border border-nexus-border-strong/75 bg-nexus-surface px-2 py-0.5 font-mono text-[10px] font-medium text-nexus-secondary shadow-sm dark:border-nexus-border dark:text-nexus-muted">
            {{ shortVersion }}
          </span>
        </div>
        <p class="mt-1.5 text-xs text-nexus-muted">
          混合显卡算力与多模态模型工作台 ·
          <span class="font-medium text-nexus-secondary">{{ modeLabel }}</span>
        </p>
        <div class="mt-3.5 flex flex-wrap items-center justify-center gap-1.5 text-[11px] text-nexus-secondary">
          <span class="inline-flex items-center gap-1 rounded-full border border-nexus-border bg-nexus-surface/90 px-2.5 py-0.5 shadow-sm backdrop-blur-md">
            <Zap class="h-3 w-3 text-amber-500" />
            六档显卡多区竞速
          </span>
          <span class="inline-flex items-center gap-1 rounded-full border border-nexus-border bg-nexus-surface/90 px-2.5 py-0.5 shadow-sm backdrop-blur-md">
            <Blocks class="h-3 w-3 text-sky-500" />
            54 款开源多模态
          </span>
          <span class="inline-flex items-center gap-1 rounded-full border border-nexus-border bg-nexus-surface/90 px-2.5 py-0.5 shadow-sm backdrop-blur-md">
            <Network class="h-3 w-3 text-indigo-500" />
            双协议统一网关
          </span>
        </div>
      </div>

      <!-- 极简高奢毛玻璃登录卡（顶缘 1.5px 蓝靛高光棱线 + 清晰浮雕影） -->
      <div class="nexus-glass relative overflow-hidden border-nexus-border-strong/70 p-6 shadow-glass sm:p-7 dark:border-nexus-border">
        <span
          aria-hidden="true"
          class="pointer-events-none absolute inset-x-0 top-0 h-[2px] bg-gradient-to-r from-transparent via-blue-500/80 to-transparent dark:via-sky-400/75"
        />
        <div class="mb-5">
          <div class="flex items-center justify-between gap-2">
            <div class="flex items-center gap-2 text-sm font-semibold text-nexus-text">
              <KeyRound v-if="isSetupMode" class="h-4 w-4 text-emerald-500" />
              <ShieldCheck v-else class="h-4 w-4 text-sky-500" />
              <span>{{ isSetupMode ? "首次设置管理员口令" : "管理员登录" }}</span>
            </div>
            <span
              v-if="safeRedirectTarget && !isSetupMode"
              class="rounded-full border border-sky-500/30 bg-sky-500/10 px-2 py-0.5 text-[10px] font-medium text-sky-700 dark:text-sky-300"
            >
              登录后自动回原页
            </span>
          </div>
          <p class="mt-1 text-xs text-nexus-muted">
            {{ isSetupMode ? "设置以后，每次登录这个面板都使用此口令。" : "输入本控制台的本地管理口令以进入工作台" }}
          </p>
        </div>

        <form class="space-y-4" novalidate @submit.prevent="handleSubmit">
          <div>
            <label for="admin-password" class="mb-1.5 block text-xs font-medium text-nexus-secondary">
              {{ isSetupMode ? "管理口令（8～128 个字符）" : "管理口令" }}
            </label>
            <div class="relative">
              <Lock class="pointer-events-none absolute left-3.5 top-1/2 h-4 w-4 -translate-y-1/2 text-nexus-muted" />
              <input
                id="admin-password"
                ref="passwordInputRef"
                v-model="password"
                :type="showPassword ? 'text' : 'password'"
                :autocomplete="isSetupMode ? 'new-password' : 'current-password'"
                :disabled="isLockedOut"
                :placeholder="isSetupMode ? '设置面板管理员口令' : '输入管理员口令'"
                class="nexus-input py-2.5 pl-10 pr-10 text-sm focus:shadow-[0_0_0_3px_rgba(59,130,246,0.14)] disabled:cursor-not-allowed disabled:opacity-55"
                @keydown="handleCapsCheck"
                @keyup="handleCapsCheck"
              />
              <button
                type="button"
                :aria-label="showPassword ? '隐藏口令' : '显示口令'"
                class="absolute right-2.5 top-1/2 -translate-y-1/2 rounded-lg p-1 text-nexus-muted transition hover:bg-nexus-elevated hover:text-nexus-text"
                @click="showPassword = !showPassword"
              >
                <EyeOff v-if="showPassword" class="h-4 w-4" />
                <Eye v-else class="h-4 w-4" />
              </button>
            </div>

            <!-- 大写锁定即时提醒 -->
            <p
              v-if="capsLockOn"
              role="status"
              class="mt-1.5 inline-flex items-center gap-1 text-[11px] font-medium text-amber-600 dark:text-amber-300"
            >
              <AlertTriangle class="h-3 w-3 shrink-0" />
              <span>大写锁定（CapsLock）已开启，请留意口令大小写</span>
            </p>

            <!-- 首次初始化实时 4 格口令强度条 -->
            <div v-if="isSetupMode" class="mt-2 space-y-1">
              <div class="grid grid-cols-4 gap-1.5">
                <div
                  v-for="level in 4"
                  :key="level"
                  class="h-1 rounded-full transition-colors duration-200"
                  :class="strength.score >= level ? strength.barColor : 'bg-nexus-elevated'"
                />
              </div>
              <div class="flex items-center justify-between text-[11px]">
                <span class="text-nexus-muted">{{ strength.tip }}</span>
                <span class="font-medium" :class="strength.textColor">{{ strength.label }}</span>
              </div>
            </div>
          </div>

          <div v-if="isSetupMode">
            <div class="mb-1.5 flex items-center justify-between">
              <label for="confirm-password" class="block text-xs font-medium text-nexus-secondary">
                确认口令
              </label>
              <span v-if="confirmMatched" class="inline-flex items-center gap-1 text-[11px] font-medium text-emerald-500">
                <CheckCircle2 class="h-3 w-3" />
                一致
              </span>
              <span v-else-if="confirmMismatch" class="text-[11px] font-medium text-rose-500">
                不一致
              </span>
            </div>
            <div class="relative">
              <Lock class="pointer-events-none absolute left-3.5 top-1/2 h-4 w-4 -translate-y-1/2 text-nexus-muted" />
              <input
                id="confirm-password"
                v-model="confirmPassword"
                :type="showConfirmPassword ? 'text' : 'password'"
                autocomplete="new-password"
                placeholder="再次输入管理员口令"
                class="nexus-input py-2.5 pl-10 pr-10 text-sm"
                :class="
                  confirmMismatch
                    ? 'border-rose-500/60 focus:border-rose-500 focus:ring-rose-500/20'
                    : confirmMatched
                    ? 'border-emerald-500/60 focus:border-emerald-500 focus:ring-emerald-500/20'
                    : ''
                "
                @keydown="handleCapsCheck"
                @keyup="handleCapsCheck"
              />
              <button
                type="button"
                :aria-label="showConfirmPassword ? '隐藏确认口令' : '显示确认口令'"
                class="absolute right-2.5 top-1/2 -translate-y-1/2 rounded-lg p-1 text-nexus-muted transition hover:bg-nexus-elevated hover:text-nexus-text"
                @click="showConfirmPassword = !showConfirmPassword"
              >
                <EyeOff v-if="showConfirmPassword" class="h-4 w-4" />
                <Eye v-else class="h-4 w-4" />
              </button>
            </div>
          </div>

          <div
            v-if="isLockedOut"
            role="alert"
            class="flex items-start gap-2 rounded-xl border border-amber-500/40 bg-amber-500/10 px-3 py-2.5 text-xs text-amber-800 dark:text-amber-200"
          >
            <Clock3 class="mt-0.5 h-4 w-4 shrink-0 text-amber-500" />
            <div class="space-y-0.5">
              <div class="font-semibold">已触发防爆破安全冷却（剩余 {{ lockoutFormatted }}）</div>
              <p class="text-[11px] opacity-90">冷却结束后将自动解锁登录按钮，无需反复刷新页面。</p>
            </div>
          </div>

          <div
            v-else-if="errorText"
            role="alert"
            class="rounded-xl border border-rose-500/35 bg-rose-500/10 px-3 py-2 text-xs text-rose-600 dark:text-rose-300"
          >
            {{ errorText }}
          </div>

          <button
            type="submit"
            :disabled="submitting || isLockedOut"
            class="nexus-btn-primary w-full py-2.5 text-sm font-medium"
          >
            <span>
              {{
                isLockedOut
                  ? `冷却中 · 剩余 ${lockoutFormatted}`
                  : submitting
                    ? isSetupMode
                      ? "正在保存..."
                      : "正在验证..."
                    : isSetupMode
                      ? "保存并进入控制台"
                      : "进入控制台"
              }}
            </span>
            <ArrowRight v-if="!isLockedOut" class="h-4 w-4" />
          </button>
        </form>

        <p class="mt-5 text-center text-[11px] text-nexus-muted">
          本地加盐哈希加密存储 · 凭据绝不上传第三方
        </p>
      </div>
    </div>
  </div>
</template>
