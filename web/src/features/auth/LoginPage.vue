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
  Eye,
  EyeOff,
  KeyRound,
  LoaderCircle,
  Lock,
  Moon,
  Network,
  ShieldCheck,
  Sun,
  Zap
} from "lucide-vue-next";
import BrandMark from "@/shared/components/BrandMark.vue";
import OrbitalGlobe from "./OrbitalGlobe.vue";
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
    return { score: 1, label: "长度不符", barColor: "bg-rose-500", textColor: "text-rose-700 dark:text-rose-400", tip: setupLengthError.value };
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
    return { score: 1, label: "偏弱", barColor: "bg-rose-500", textColor: "text-rose-700 dark:text-rose-400", tip: "建议混用字母与数字" };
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

let lockoutDeadlineMs = 0;

function syncLockoutCountdown(): void {
  if (!lockoutDeadlineMs) return;
  const remaining = Math.ceil((lockoutDeadlineMs - Date.now()) / 1000);
  if (remaining <= 0) {
    lockoutDeadlineMs = 0;
    lockoutSeconds.value = 0;
    errorText.value = "";
    window.clearInterval(lockoutTimer);
    lockoutTimer = undefined;
    void nextTick(() => passwordInputRef.value?.focus({ preventScroll: true }));
    return;
  }
  lockoutSeconds.value = remaining;
}

function handleLockoutVisibilitySync(): void {
  if (typeof document !== "undefined" && document.visibilityState === "hidden") return;
  syncLockoutCountdown();
}

function startLockoutCountdown(seconds: number): void {
  const safe = Math.max(1, Math.ceil(seconds));
  lockoutDeadlineMs = Date.now() + safe * 1000;
  lockoutSeconds.value = safe;
  window.clearInterval(lockoutTimer);
  lockoutTimer = window.setInterval(syncLockoutCountdown, 500);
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
  document.addEventListener("visibilitychange", handleLockoutVisibilitySync);
  window.addEventListener("focus", handleLockoutVisibilitySync);
  void nextTick(() => {
    passwordInputRef.value?.focus({ preventScroll: true });
  });
});

onBeforeUnmount(() => {
  document.removeEventListener("visibilitychange", handleLockoutVisibilitySync);
  window.removeEventListener("focus", handleLockoutVisibilitySync);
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
  <div class="auth-stage">
    <button class="theme-switch nexus-btn-secondary" type="button" @click="ui.toggleDarkMode()"
      :title="ui.darkMode ? '切换浅色云瓷主题' : '切换深色黑曜石主题'">
      <Sun v-if="ui.darkMode" class="size-4 text-amber-400" />
      <Moon v-else class="size-4 text-nexus-accent" />
      <span>{{ ui.darkMode ? "浅色模式" : "深色模式" }}</span>
    </button>

    <div class="login-panel nexus-page-enter">
      <section class="brand-scene">
        <div class="flex min-w-0 items-center gap-3">
          <BrandMark class="size-11 shrink-0" />
          <h1 class="min-w-0 truncate text-xl font-semibold tracking-wide">{{ ui.siteTitle }}</h1>
        </div>
        <OrbitalGlobe class="globe" />
        <div class="brand-footer">
          <p class="mb-4 text-lg font-semibold">混合显卡与多模态模型工作台</p>
          <div class="brand-capabilities text-xs text-blue-100">
            <span><Zap />六档显卡</span>
            <span><Blocks />106 款配方</span>
            <span><Network />统一网关</span>
          </div>
        </div>
      </section>

      <section class="entry-form">
        <div class="entry-intro">
          <div class="entry-meta">
            <div class="entry-symbol" aria-hidden="true">
              <KeyRound v-if="isSetupMode" />
              <ShieldCheck v-else />
            </div>
            <div class="entry-mode inline-flex items-center gap-2 text-xs text-nexus-secondary">
              <span class="size-2 rounded-full" :class="auth.runtimeMode === 'simulation' ? 'bg-amber-500' : 'bg-emerald-500'" />
              {{ modeLabel }} <span aria-hidden="true">·</span><span class="nexus-display">{{ shortVersion }}</span>
            </div>
          </div>
          <h2 class="text-2xl font-semibold tracking-tight text-nexus-text">{{ isSetupMode ? "首次设置管理员口令" : "管理员登录" }}</h2>
          <p class="mt-2 text-sm leading-relaxed text-nexus-muted">
            {{ isSetupMode ? "请设置本机的管理口令，日后登录时使用。" : "输入管理口令，进入你的算力工作台。" }}
          </p>
          <span v-if="safeRedirectTarget && !isSetupMode" class="mt-1 block text-xs text-nexus-accent">登录后自动回原页</span>
        </div>

        <form class="space-y-4" :aria-busy="submitting" novalidate @submit.prevent="handleSubmit">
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
                :aria-invalid="isSetupMode && Boolean(setupLengthError) && Boolean(password)"
                :aria-describedby="isSetupMode ? 'password-guidance' : undefined"
                :disabled="isLockedOut"
                :placeholder="isSetupMode ? '设置面板管理员口令' : '输入管理员口令'"
                class="nexus-input py-2.5 pl-10 pr-10 text-sm focus:shadow-[0_0_0_3px_rgba(59,130,246,0.14)] disabled:cursor-not-allowed disabled:opacity-55"
                @keydown="handleCapsCheck"
                @keyup="handleCapsCheck"
              />
              <button
                type="button"
                :aria-label="showPassword ? '隐藏口令' : '显示口令'"
                class="absolute right-0.5 top-1/2 grid size-11 -translate-y-1/2 place-items-center rounded-lg text-nexus-muted transition hover:bg-nexus-elevated hover:text-nexus-text"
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
            <div v-if="isSetupMode" id="password-guidance" class="strength-panel">
              <div class="grid grid-cols-4 gap-1.5" aria-hidden="true">
                <div
                  v-for="level in 4"
                  :key="level"
                  class="h-1 rounded-full transition-colors duration-200"
                  :class="strength.score >= level ? strength.barColor : 'bg-nexus-elevated'"
                />
              </div>
              <div class="flex flex-wrap items-center justify-between gap-1.5 text-xs" aria-live="polite">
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
              <span v-if="confirmMatched" class="inline-flex items-center gap-1 text-[11px] font-medium text-emerald-700 dark:text-emerald-400">
                <CheckCircle2 class="h-3 w-3" />
                一致
              </span>
              <span v-else-if="confirmMismatch" class="text-[11px] font-medium text-rose-700 dark:text-rose-400">
                不一致
              </span>
            </div>
            <div class="relative">
              <Lock class="pointer-events-none absolute left-3.5 top-1/2 h-4 w-4 -translate-y-1/2 text-nexus-muted" />
              <input
                id="confirm-password"
                v-model="confirmPassword"
                :aria-invalid="confirmMismatch"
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
                class="absolute right-0.5 top-1/2 grid size-11 -translate-y-1/2 place-items-center rounded-lg text-nexus-muted transition hover:bg-nexus-elevated hover:text-nexus-text"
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
            class="entry-error rounded-xl border border-rose-500/35 bg-rose-500/10 px-3 py-2 text-xs text-rose-700 dark:text-rose-300"
          >
            <AlertTriangle aria-hidden="true" class="size-4 shrink-0" />
            <span>{{ errorText }}</span>
          </div>

          <button
            type="submit"
            :disabled="submitting || isLockedOut"
            class="nexus-btn-primary !mt-6 min-h-12 w-full text-sm font-semibold"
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
            <LoaderCircle v-if="submitting" aria-hidden="true" class="size-4 motion-safe:animate-spin" />
            <ArrowRight v-else-if="!isLockedOut" aria-hidden="true" class="size-4" />
          </button>
        </form>

        <p class="mt-6 flex items-center gap-2 text-xs text-nexus-muted">
          <KeyRound v-if="isSetupMode" class="size-4 shrink-0" />
          <ShieldCheck v-else class="size-4 shrink-0" />
          管理口令仅以加盐哈希形式保存在本机
        </p>
      </section>
    </div>
  </div>
</template>

<style scoped>
.auth-stage {
  position: relative;
  isolation: isolate;
  min-height: 100dvh;
  padding: max(76px, env(safe-area-inset-top)) 24px max(64px, env(safe-area-inset-bottom));
  display: grid;
  place-items: center;
  background-color: var(--nexus-bg);
  background-image:
    radial-gradient(ellipse at 22% 35%, rgb(var(--nexus-accent-rgb) / .09), transparent 54%),
    radial-gradient(ellipse at 80% 90%, rgb(33 180 202 / .07), transparent 55%);
}
.auth-stage::before {
  content: "";
  z-index: -1;
  position: absolute;
  inset: 0;
  background-image: radial-gradient(var(--nexus-grid-dot) 1px, transparent 1px);
  background-size: 22px 22px;
  mask-image: radial-gradient(ellipse at center, #000, transparent 87%);
}
.theme-switch { position: absolute; right: max(24px, env(safe-area-inset-right)); top: max(20px, env(safe-area-inset-top)); }
.login-panel {
  display: grid;
  width: min(100%, 1024px);
  min-height: 572px;
  grid-template-columns: 1fr 1.06fr;
  border-radius: 26px;
  overflow: hidden;
  background: var(--nexus-surface);
  box-shadow: 0 26px 86px -28px rgb(20 52 116 / .3), 0 0 0 1px var(--nexus-border);
}
.brand-scene {
  position: relative;
  padding: 38px 40px;
  color: white;
  overflow: hidden;
  display: flex;
  flex-direction: column;
  justify-content: space-between;
  background: radial-gradient(ellipse at 97% 2%, #157bed65, transparent 51%),
    radial-gradient(ellipse at 17% 85%, #673afb45, transparent 44%),
    radial-gradient(ellipse at 49% 33%, #13409c, transparent 65%),
    linear-gradient(140deg,#0d2245,#081b44 72%,#0d325b);
}
.brand-scene::before {
  content: "";
  position: absolute;
  inset: 0;
  background-image: linear-gradient(#91baff0c 1px,transparent 1px),linear-gradient(90deg,#91baff0c 1px,transparent 1px);
  background-size: 40px 40px;
  mask-image: linear-gradient(transparent, black 24%, black 74%, transparent);
  pointer-events: none;
}
.globe {
  /* 外圈光晕延伸到品牌画布边缘，避免 SVG 视口切出直线。 */
  overflow: visible;
  position: absolute;
  top: 47%;
  left: 50%;
  width: 104%;
  max-width: none;
  transform: translate(-50%, -50%);
  pointer-events: none;
}
.brand-footer { position: relative; }
.brand-capabilities {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: .625rem;
}
.brand-footer span {
  display: inline-flex;
  align-items: center;
  gap: .375rem;
  padding: .375rem .625rem;
  border-radius: .625rem;
  border: 1px solid rgb(177 220 255 / .19);
  background: rgb(143 198 255 / .08);
}
.brand-footer svg { width: 16px; height: 16px; color: #8ddfff; }
.entry-form { align-self: center; padding: 48px clamp(42px, 5vw, 76px); min-width: 0; }
.entry-intro { margin-bottom: 1.5rem; }
.entry-meta {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: .5rem;
  margin-bottom: 1.125rem;
}
.entry-symbol {
  display: grid;
  place-items: center;
  width: 2.875rem;
  height: 2.875rem;
  background: linear-gradient(120deg, rgb(var(--nexus-accent-rgb) / .175), rgb(var(--nexus-accent-rgb) / .035));
  color: var(--nexus-accent);
  border: 1px solid rgb(var(--nexus-accent-rgb) / .18);
  border-radius: .925rem;
}
.entry-symbol svg { width: 1.45rem; height: 1.45rem; }
.entry-mode {
  border-radius: .625rem;
  padding: .375rem .75rem;
  background: var(--nexus-bg);
  border: 1px solid var(--nexus-border);
  overflow-wrap: anywhere;
  max-width: 100%;
}
.entry-mode > span:first-child { flex: none; box-shadow: 0 0 0 3px rgb(var(--nexus-border-rgb) / .065); }
.entry-mode .nexus-display { font-size: 1em; font-weight: 600; }
.entry-form form > div:focus-within label { color: var(--nexus-accent); }
.entry-form form .relative:focus-within > svg { color: var(--nexus-accent); }
.entry-form label { font-weight: 600; }
.strength-panel { display: grid; gap: .5rem; padding-top: .75rem; }
.strength-panel .rounded-full { height: .3125rem; }
.entry-error { display: flex; align-items: flex-start; gap: .5rem; line-height: 1.6; overflow-wrap: anywhere; }
.entry-form .nexus-btn-primary:enabled { background-image: linear-gradient(125deg,#2d70f0 0%,var(--nexus-primary) 60%,#414eca); box-shadow: var(--nexus-shadow-glow); }
.entry-form .nexus-btn-primary:enabled:hover { background-image: linear-gradient(125deg,#195bd6, #3349bd); }
.entry-form input { min-height: 52px; padding-right: 46px; border-radius: 12px; }
.entry-form h2 { font-size: calc(clamp(1.5rem, 2.1vw, 1.875rem) * var(--nexus-font-scale, 1)); letter-spacing: -.025em; line-height: 1.4; }
.entry-form label { font-size: var(--nexus-label-size); }
.entry-form .nexus-btn-primary { min-height: 50px; border-radius: 12px; font-size: calc(.9375rem * var(--nexus-font-scale)); }
.entry-form > p { padding-top: 18px; border-top: 1px solid var(--nexus-border); line-height: 1.7; }
.entry-form > p svg { color: var(--nexus-positive); }
.brand-scene > div:first-child { z-index: 1; }
.brand-footer p { font-size: calc(1.26rem * var(--nexus-font-scale)); letter-spacing: .025em; }
.brand-footer span { font-size: var(--nexus-label-size); }
@media (max-width: 480px) {
  .entry-form input { font-size: 16px; }
  .entry-form > p { margin-top: 16px; padding-top: 14px; }
}
@media (max-width: 840px) {
  .entry-meta { margin-bottom: .875rem; }
  .entry-symbol { width: 2.25rem; height: 2.25rem; border-radius: .75rem; }
  .entry-symbol svg { width: 1.2rem; height: 1.2rem; }
  .login-panel { max-width: 452px; min-height: auto; grid-template-columns: minmax(0, 1fr); border-radius: 20px; }
  .brand-scene { justify-content: center; min-height: 124px; padding: 24px; }
  .brand-scene > div:first-child { position: relative; max-width: 76%; z-index: 1; }
  .brand-footer { display: none; }
  .globe { width: 244px; top: 48%; left: 94%; }
  .entry-form { padding: 30px 26px; }
  .auth-stage { padding-inline: 16px; }
  .theme-switch { right: max(16px, env(safe-area-inset-right)); top: max(15px, env(safe-area-inset-top)); }
}
@media (max-width: 359px), (max-height: 760px) and (max-width: 840px) {
  .entry-symbol { display: none; }
  .entry-form { padding: 1.25rem; }
  .entry-intro { margin-bottom: 1rem; }
  .brand-scene { padding-inline: 1.25rem; min-height: 96px; }
  .brand-scene h1 { font-size: calc(1.125rem * var(--nexus-font-scale, 1)); }
}
@media (max-height: 670px) and (max-width: 840px) {
  .brand-scene { min-height: 82px; padding-block: 16px; }
  .entry-form { padding-block: 23px; }
}
@media (prefers-reduced-motion: no-preference) {
  .entry-form > div, .entry-form form, .entry-form > p { animation: nexus-page-enter 320ms var(--nexus-ease) backwards; }
  .entry-form form { animation-delay: 75ms; }
  .entry-form > p { animation-delay: 150ms; }
}
</style>
