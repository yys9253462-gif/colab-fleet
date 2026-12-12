<script setup lang="ts">
// 应用根容器：会话初始化加载态与顶层防遮挡磨砂吐司栈（z-[90] 绝不被弹窗遮罩压糊，同屏限 2 条）
import { computed, onScopeDispose, watch } from "vue";
import { useQueryClient } from "@tanstack/vue-query";
import { onStoredSessionChange } from "@/shared/api/client";
import { useRoute, useRouter } from "vue-router";
import { AlertCircle, ArrowRight, CheckCircle2, Cpu, Info, X } from "lucide-vue-next";
import { sanitizeRedirectPath } from "@/app/router";
import { useAuthStore } from "@/shared/stores/authStore";
import { useUiStore, type ToastMessage } from "@/shared/stores/uiStore";

const auth = useAuthStore();
const ui = useUiStore();
const queryClient = useQueryClient();

const route = useRoute();
const router = useRouter();

function redirectToLogin() {
  const target = sanitizeRedirectPath(route.fullPath);
  return router.replace(
    target && target !== "/dashboard" && target !== "/"
      ? { name: "login", query: { redirect: target } }
      : { name: "login" }
  );
}

onScopeDispose(onStoredSessionChange((hasSession) => {
  if (!hasSession) {
    // 首次核验失败时 authenticated 已是 false，清掉错误后不会触发下面的状态监听。
    const needsRedirect = !auth.authenticated && !route.meta.public;
    auth.markSignedOut();
    if (needsRedirect) {
      queryClient.clear();
      void redirectToLogin();
    }
    return;
  }
  queryClient.clear();
  void reconnect();
}));

watch(
  () => auth.authenticated,
  (current, previous) => {
    if (previous && !current) {
      queryClient.clear();
      if (!route.meta.public) void redirectToLogin();
    }
  }
);

async function reconnect() {
  if (!(await auth.refreshStatus())) return;
  if (!auth.authenticated && !route.meta.public) {
    await redirectToLogin();
  } else if (auth.authenticated && route.meta.public) {
    const safeBack = sanitizeRedirectPath(route.query.redirect);
    await router.replace(safeBack || { name: "dashboard" });
  }
}

const visibleToasts = computed(() => ui.toasts.slice(-2));

const toastContainerClass = computed(() =>
  // 批次弹窗关闭后保持原提示位置，避免通知跳到下一张账号卡的操作栏上。
  ui.hasTopModalOpen || (route.name === "accounts" && visibleToasts.value.some(item => item.fromDialog))
    ? "pointer-events-none fixed left-1/2 top-3 z-[90] flex w-[calc(100vw-1.5rem)] max-w-md -translate-x-1/2 flex-col gap-2 sm:top-4"
    : "pointer-events-none fixed inset-x-3 bottom-[calc(5.25rem+env(safe-area-inset-bottom,0px))] z-[90] flex flex-col-reverse gap-2 sm:inset-x-auto sm:right-5 sm:w-[22rem] sm:max-w-sm md:bottom-[98px] lg:bottom-5"
);

function handleToastAction(item: ToastMessage) {
  if (item.action?.onClick) {
    item.action.onClick();
  } else if (item.action?.route) {
    void router.push(item.action.route);
  }
  ui.dismissToast(item.id);
}
</script>

<template>
  <div class="nexus-ambient-bg min-h-[100dvh] bg-nexus-bg text-nexus-text">
    <div
      v-if="auth.loading"
      class="flex min-h-[100dvh] flex-col items-center justify-center gap-3.5 text-nexus-muted"
    >
      <div
        class="flex h-12 w-12 items-center justify-center rounded-2xl bg-gradient-to-br from-blue-600 to-indigo-600 text-white shadow-glow"
      >
        <Cpu class="h-6 w-6 animate-pulse" />
      </div>
      <p class="text-xs tracking-wide">正在连接{{ ui.siteTitle }}并核验会话态...</p>
    </div>

    <div v-else-if="auth.statusError" class="flex min-h-[100dvh] items-center justify-center p-4">
      <section class="nexus-glass w-full max-w-md p-6" role="alert">
        <h1 class="text-lg font-semibold">无法连接{{ ui.siteTitle }}</h1>
        <p class="mt-2 text-sm text-nexus-muted">{{ auth.statusError }}</p>
        <button type="button" class="nexus-btn-primary mt-5" @click="reconnect">重新连接</button>
      </section>
    </div>
    <RouterView v-else-if="route.meta.public || auth.authenticated" />

    <!-- 全局防遮挡顶层磨砂吐司栈（z-[90] 永不被弹窗 z-50 压糊，弹窗开启自动顶置居中，带平滑退场动效） -->
    <Teleport to="body">
      <TransitionGroup
        tag="div"
        name="nexus-toast"
        :class="toastContainerClass"
        aria-live="polite"
        data-testid="nexus-toast-stack"
        data-max-toasts="2"
      >
        <div
          v-for="item in visibleToasts"
          :key="item.id"
          class="pointer-events-auto relative flex items-start justify-between gap-2.5 overflow-hidden rounded-2xl border border-nexus-border-strong bg-nexus-surface/95 py-3.5 pl-4 pr-3 shadow-glass backdrop-blur-xl"
        >
          <span
            aria-hidden="true"
            class="absolute inset-y-0 left-0 w-[3px] bg-gradient-to-b"
            :class="{
              'from-emerald-400 to-teal-500 shadow-[0_0_10px_rgba(16,185,129,0.5)]': item.type === 'success',
              'from-rose-400 to-pink-500 shadow-[0_0_10px_rgba(244,63,94,0.5)]': item.type === 'error',
              'from-sky-400 to-indigo-500 shadow-[0_0_10px_rgba(56,189,248,0.5)]': item.type === 'info'
            }"
          />
          <div class="flex min-w-0 items-start gap-2">
            <CheckCircle2
              v-if="item.type === 'success'"
              class="mt-0.5 h-4 w-4 shrink-0 text-emerald-500"
            />
            <AlertCircle
              v-else-if="item.type === 'error'"
              class="mt-0.5 h-4 w-4 shrink-0 text-rose-500"
            />
            <Info v-else class="mt-0.5 h-4 w-4 shrink-0 text-sky-500" />
            <div class="min-w-0">
              <div class="text-sm font-semibold leading-snug text-nexus-text">{{ item.title }}</div>
              <div
                v-if="item.detail"
                class="mt-1 break-words text-[11px] leading-relaxed text-nexus-muted"
              >
                {{ item.detail }}
              </div>
              <button
                v-if="item.action"
                type="button"
                class="mt-1.5 inline-flex items-center gap-1 text-[11px] font-medium text-sky-600 hover:underline dark:text-sky-400"
                @click="handleToastAction(item)"
              >
                <span>{{ item.action.label }}</span>
                <ArrowRight class="h-3 w-3" />
              </button>
            </div>
          </div>
          <button
            type="button"
            aria-label="关闭通知"
            class="inline-flex h-8 w-8 shrink-0 items-center justify-center rounded-lg text-nexus-muted transition hover:bg-nexus-elevated hover:text-nexus-text sm:h-6 sm:w-6"
            @click="ui.dismissToast(item.id)"
          >
            <X class="h-3.5 w-3.5" />
          </button>
        </div>
      </TransitionGroup>
    </Teleport>
  </div>
</template>
