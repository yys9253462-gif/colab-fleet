<script setup lang="ts">
// 星穹算力台旗舰工作台主壳层（232px 精简侧栏带运行徽标与模式切换、56px 优雅顶栏、移动底栏、返回顶部、断线重连与共享高频工具宿主）
import { computed, defineAsyncComponent, nextTick, onBeforeUnmount, onMounted, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import {
  ArrowUp,
  Coins,
  Compass,
  Cpu,
  Eye,
  EyeOff,
  Keyboard,
  LogOut,
  Menu,
  Moon,
  MoreHorizontal,
  PanelLeftClose,
  PanelLeftOpen,
  RefreshCw,
  Search,
  ShieldAlert,
  Sparkles,
  Sun,
  WifiOff,
  X
} from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import { panelUpdateQuery } from "@/shared/api/panelUpdates";
import { onboardingStepCount, resolveOnboardingProgress } from "@/features/onboarding/progress";
import type { components } from "@/shared/api/schema.generated";
import { useAuthStore } from "@/shared/stores/authStore";
import { useUiStore } from "@/shared/stores/uiStore";
import NavigationMenu from "./NavigationMenu.vue";
import { mobilePrimaryNav, shortcutRoutes } from "./navigation";
import FontScaleControl from "@/shared/components/FontScaleControl.vue";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import {
  getFocusableElements,
  isTopOverlay,
  pushOverlay,
  removeOverlay,
  trapTabKeyInContainer
} from "@/shared/utils/overlayStack";

// 全站按需工具弹窗统一异步分包，大幅削减 AppShell 首屏同步体积
const AccountQuotaCalculatorModal = defineAsyncComponent(
  () => import("@/features/onboarding/AccountQuotaCalculatorModal.vue")
);
const CommandPaletteModal = defineAsyncComponent(
  () => import("@/features/onboarding/CommandPaletteModal.vue")
);
const HealthCheckModal = defineAsyncComponent(
  () => import("@/features/onboarding/HealthCheckModal.vue")
);
const KeyboardShortcutsModal = defineAsyncComponent(
  () => import("@/features/onboarding/KeyboardShortcutsModal.vue")
);
const VpsReverseProxyBuilder = defineAsyncComponent(
  () => import("@/features/onboarding/VpsReverseProxyBuilder.vue")
);

type AccountListSummary = components["schemas"]["AccountListSummary"];
type ListNodesOutputBody = components["schemas"]["ListNodesOutputBody"];
type DeploymentListResponse = components["schemas"]["DeploymentListResponse"];
type OverviewOut = components["schemas"]["OverviewOut"];
type SystemSettingsOut = components["schemas"]["SystemSettingsOut"];
type OnboardingStateOut = components["schemas"]["OnboardingStateOut"];

const SIDEBAR_COLLAPSED_KEY = "nexus_v2_sidebar_collapsed";

const route = useRoute();
const router = useRouter();
const auth = useAuthStore();
const ui = useUiStore();
const queryClient = useQueryClient();
const updateSummary = useQuery({
  ...panelUpdateQuery,
  refetchInterval: ({ state }) => state.data?.checking ? 5_000 : 10 * 60_000
});

const sidebarCollapsed = ref(
  typeof window !== "undefined" && localStorage.getItem(SIDEBAR_COLLAPSED_KEY) === "1"
);
const modeModalOpen = ref(false);
const refreshingGlobal = ref(false);
const showBackToTop = ref(false);
const networkOffline = ref(typeof navigator !== "undefined" ? !navigator.onLine : false);

// 轻量共享摘要查询（复用 TanStack 缓存，零额外开销）
const settingsQuery = useQuery({
  queryKey: ["system-settings"],
  queryFn: () => apiFetch<SystemSettingsOut>("/api/settings"),
  staleTime: 30_000
});

const accountsSummaryQuery = useQuery({
  queryKey: ["accounts-summary"],
  queryFn: () => apiFetch<AccountListSummary>("/api/accounts"),
  staleTime: 15_000
});

const nodesQuery = useQuery({
  queryKey: ["pool-nodes"],
  queryFn: () => apiFetch<ListNodesOutputBody>("/api/pool/nodes"),
  staleTime: 15_000
});

const deploymentsQuery = useQuery({
  queryKey: ["recipe-deployments"],
  queryFn: () => apiFetch<DeploymentListResponse>("/api/recipes/deployments"),
  staleTime: 20_000
});

const proxiesQuery = useQuery({
  queryKey: ["proxies-overview"],
  queryFn: () => apiFetch<OverviewOut>("/api/proxies/overview"),
  staleTime: 60_000
});

const onboardingQuery = useQuery({
  queryKey: ["settings-onboarding"],
  queryFn: () => apiFetch<OnboardingStateOut>("/api/settings/onboarding"),
  staleTime: 30_000
});

// 热同步系统站点名称与默认隐私打码设置
watch(
  () => settingsQuery.data.value,
  (cfg) => {
    if (!cfg) return;
    ui.applySystemSettings({
      siteTitle: cfg.site_title,
      privacyMaskDefault: cfg.privacy_mask_default
    });
  },
  { immediate: true }
);

const currentMode = computed<"live" | "simulation">(() => {
  const m = settingsQuery.data.value?.mode || accountsSummaryQuery.data.value?.mode;
  return m === "simulation" ? "simulation" : "live";
});

const totalCuBalance = computed(() => accountsSummaryQuery.data.value?.total_cu_balance ?? 0);
const unavailableBalanceLabel = computed(() => {
  const items = accountsSummaryQuery.data.value?.items;
  if (!items?.length || items.some((account) => account.cu_balance_reported !== false)) return null;
  return items.some((account) => account.cli_managed && !account.cli_web_oauth) ? "待核实" : "未公开";
});

const activeNodes = computed(() => {
  const list = nodesQuery.data.value;
  return list ? (list.items ?? []).filter(n => n.status === "running" || n.status === "warm") : undefined;
});
const activeNodesCount = computed(() => activeNodes.value?.length ?? 0);

const runningDeploymentsCount = computed(
  () =>
    deploymentsQuery.data.value?.running_count ??
    (deploymentsQuery.data.value?.items ?? []).filter((d) => {
      const s = (d.status || "").toLowerCase();
      return s !== "stopped" && s !== "failed";
    }).length
);

const healthyProxiesCount = computed(() => proxiesQuery.data.value?.healthy_nodes ?? 0);
const proxyRegionsCount = computed(() => proxiesQuery.data.value?.regions?.length ?? 0);

// 跨平台命令面板快捷键标签：苹果系统展示 ⌘K，其余系统展示 Ctrl K
const isApplePlatform =
  typeof navigator !== "undefined" &&
  /mac|iphone|ipad|ipod/i.test(navigator.platform || navigator.userAgent || "");
const cmdShortcutLabel = isApplePlatform ? "⌘K" : "Ctrl K";

const onboardingCompletedCount = computed(() => {
  const state = onboardingQuery.data.value;
  return state ? resolveOnboardingProgress(state).filter(step => step.done).length : null;
});
const onboardingComplete = computed(() => onboardingCompletedCount.value === onboardingStepCount);
const onboardingFraction = computed(() =>
  onboardingCompletedCount.value === null ? "" : `${onboardingCompletedCount.value}/${onboardingStepCount}`
);

// 资源摘要只触发重新检测。步骤是否达成以服务端引导结果为准。
const activeComputeAccounts = computed(() => {
  const list = accountsSummaryQuery.data.value;
  return list ? (list.items ?? []).filter(a => a.status === "active" && (a.role === "compute" || a.role === "hybrid")) : undefined;
});
watch(
  [
    () => accountsSummaryQuery.data.value?.mode,
    () => activeComputeAccounts.value?.length,
    () => activeComputeAccounts.value?.some(a => a.cli_managed || a.has_credentials),
    () => activeNodes.value?.length,
    () => activeNodes.value?.some(n => n.source_type === "ssh"),
    () => deploymentsQuery.data.value ? (deploymentsQuery.data.value.items ?? []).some(d => d.status === "running") : undefined
  ],
  (next, prev) => {
    if (next.some((value, index) => prev[index] !== undefined && value !== prev[index])) {
      void queryClient.invalidateQueries({ queryKey: ["settings-onboarding"] });
    }
  }
);

function handleOnboardingBadgeClick(): void {
  if (!onboardingComplete.value) {
    ui.revealOnboardingGuide();
    if (route.path !== "/dashboard") {
      void router.push("/dashboard");
    }
    return;
  }
  ui.openHealthCheck();
}

// 精简版本号展示，彻底根治侧栏左下角版本号被省略号截断
const shortVersion = computed(() => {
  const raw = (auth.version || "2.0.0").trim();
  const base = raw.split("+")[0].split("-")[0];
  return base.startsWith("v") ? base : `v${base}`;
});

const currentTitle = computed(() => String(route.meta.title || ui.siteTitle));

const isOverflowMobilePage = computed(() => !mobilePrimaryNav.some((item) => item.to === route.path));

const switchModeMutation = useMutation({
  mutationFn: (nextMode: "live" | "simulation") =>
    apiFetch<SystemSettingsOut>("/api/settings", {
      method: "PATCH",
      body: { mode: nextMode }
    }),
  onSuccess: (res) => {
    modeModalOpen.value = false;
    ui.notify(
      "success",
      `已切换至${res.mode === "simulation" ? "仿真演练模式" : "真实云端模式"}`,
      "全部看板与列表数据已自动隔离刷新"
    );
    void queryClient.invalidateQueries();
  },
  onError: (err) => {
    ui.notify("error", "切换运行模式失败", err instanceof Error ? err.message : "请稍后重试");
  }
});

function toggleSidebar(): void {
  sidebarCollapsed.value = !sidebarCollapsed.value;
  if (typeof window !== "undefined") {
    localStorage.setItem(SIDEBAR_COLLAPSED_KEY, sidebarCollapsed.value ? "1" : "0");
  }
}

let refreshSpinTimer: number | undefined;

async function handleGlobalRefresh(): Promise<void> {
  if (networkOffline.value || (typeof navigator !== "undefined" && !navigator.onLine)) {
    networkOffline.value = true;
    ui.notify("info", "当前处于离线状态", "网络恢复后将自动重连并同步最新算力数据");
    return;
  }
  refreshingGlobal.value = true;
  try {
    await queryClient.refetchQueries({ type: "active" });
    if (typeof navigator !== "undefined" && !navigator.onLine) {
      networkOffline.value = true;
      ui.notify("error", "网络已断开，刷新未能完成", "请检查网络连接后重试");
      return;
    }
    ui.notify("info", "全局算力摘要已刷新");
  } catch {
    ui.notify("error", "刷新算力摘要失败", "请检查后端服务状态或网络连接后重试");
  } finally {
    window.clearTimeout(refreshSpinTimer);
    refreshSpinTimer = window.setTimeout(() => {
      refreshingGlobal.value = false;
    }, 350);
  }
}

async function handleLogout(): Promise<void> {
  const confirmed = await auth.logout();
  if (confirmed === null) return;
  if (confirmed) {
    ui.notify("info", "已安全退出登录");
  } else {
    ui.notify("error", "服务器会话注销未确认", "此浏览器已退出。重新登录后可在系统设置中撤销其他会话。");
  }
  await router.replace({ name: "login" });
}

function handleScroll(): void {
  const y = window.scrollY || document.documentElement.scrollTop || 0;
  const threshold = window.innerWidth < 640 ? 480 : 340;
  showBackToTop.value = y >= threshold;
}

function scrollToTop(): void {
  const reduce = window.matchMedia?.("(prefers-reduced-motion: reduce)").matches;
  window.scrollTo({ top: 0, behavior: reduce ? "auto" : "smooth" });
}

function handleOnline(): void {
  networkOffline.value = false;
  ui.notify("success", "网络连接已恢复", "正在同步最新节点与算力状态");
  void queryClient.invalidateQueries();
}

function handleOffline(): void {
  networkOffline.value = true;
}

const mobileDrawerRef = ref<HTMLElement | null>(null);
const mobileDrawerOverlayId = Symbol("mobile-nav-drawer");
let mobileDrawerCounted = false;
let mobileDrawerOpener: HTMLElement | null = null;

const backToTopVisible = computed<boolean>(
  () => showBackToTop.value && !ui.hasTopModalOpen && ui.toasts.length === 0
);

function handleDrawerKeydown(ev: KeyboardEvent): void {
  if (!ui.mobileNavOpen || !isTopOverlay(mobileDrawerOverlayId)) return;
  if (ev.key === "Escape") {
    ev.preventDefault();
    ev.stopImmediatePropagation();
    ui.mobileNavOpen = false;
    return;
  }
  if (ev.key === "Tab") {
    trapTabKeyInContainer(ev, mobileDrawerRef.value);
  }
}

watch(
  () => ui.mobileNavOpen,
  (opened) => {
    if (opened) {
      mobileDrawerOpener =
        document.activeElement instanceof HTMLElement ? document.activeElement : null;
      pushOverlay(mobileDrawerOverlayId);
      if (!mobileDrawerCounted) {
        mobileDrawerCounted = true;
        ui.registerModalOpen();
      }
      window.addEventListener("keydown", handleDrawerKeydown);
      void nextTick(() => {
        if (!isTopOverlay(mobileDrawerOverlayId)) return;
        const focusables = getFocusableElements(mobileDrawerRef.value);
        (focusables[0] ?? mobileDrawerRef.value)?.focus({ preventScroll: true });
      });
    } else {
      const wasTop = removeOverlay(mobileDrawerOverlayId);
      window.removeEventListener("keydown", handleDrawerKeydown);
      if (mobileDrawerCounted) {
        mobileDrawerCounted = false;
        ui.registerModalClose();
      }
      const target = mobileDrawerOpener;
      mobileDrawerOpener = null;
      if (wasTop && target && target.isConnected) {
        void nextTick(() => {
          if (target.isConnected) target.focus({ preventScroll: true });
        });
      }
    }
  }
);

function handleGlobalHotkeys(ev: KeyboardEvent): void {
  if (ev.isComposing || ev.keyCode === 229) return;

  // Ctrl+K / Cmd+K 随时呼出或收起全局超级指令面板（提交忙碌态保护不中断事务）
  if ((ev.ctrlKey || ev.metaKey) && ev.key.toLowerCase() === "k") {
    if (ui.hasBusyModal) return;
    ev.preventDefault();
    if (ui.commandPaletteOpen) {
      ui.commandPaletteOpen = false;
    } else {
      ui.openCommandPalette();
    }
    return;
  }

  const target = ev.target as HTMLElement | null;
  const inInput =
    target &&
    (target.tagName === "INPUT" ||
      target.tagName === "TEXTAREA" ||
      target.tagName === "SELECT" ||
      target.isContentEditable);

  // Alt + 数字键秒切十大页面（输入焦点内、提交忙碌态或业务弹窗打开时保护未保存草稿不被误切丢失）
  if (ev.altKey && !ev.ctrlKey && !ev.metaKey) {
    const destination = shortcutRoutes.get(ev.key);
    if (!destination) return;
    if (inInput || ui.hasBusyModal) return;
    const hasBlockingBusinessModal =
      ui.activeModalCount > 0 && !ui.shortcutsOpen && !ui.commandPaletteOpen;
    if (hasBlockingBusinessModal) return;
    ev.preventDefault();
    ui.closeAllUtilityModals();
    void router.push(destination);
    return;
  }

  // 非输入框且无其他弹窗时按 ? 弹出快捷键速查
  if (!inInput && !ui.hasTopModalOpen && !ev.ctrlKey && !ev.metaKey && !ev.altKey && ev.key === "?") {
    ev.preventDefault();
    ui.openShortcuts();
  }
}

onMounted(() => {
  handleScroll();
  window.addEventListener("scroll", handleScroll, { passive: true });
  window.addEventListener("online", handleOnline);
  window.addEventListener("offline", handleOffline);
  window.addEventListener("keydown", handleGlobalHotkeys);
});

onBeforeUnmount(() => {
  window.clearTimeout(refreshSpinTimer);
  window.removeEventListener("scroll", handleScroll);
  window.removeEventListener("online", handleOnline);
  window.removeEventListener("offline", handleOffline);
  window.removeEventListener("keydown", handleGlobalHotkeys);
  window.removeEventListener("keydown", handleDrawerKeydown);
  removeOverlay(mobileDrawerOverlayId);
  if (mobileDrawerCounted) {
    mobileDrawerCounted = false;
    ui.registerModalClose();
  }
});
</script>

<template>
  <div class="nexus-ambient-bg flex min-h-[100dvh] bg-nexus-bg text-nexus-text">
    <!-- 键盘无障碍直达主内容跳链（仅键盘 Tab 聚焦时浮现） -->
    <a
      href="#main-content"
      class="sr-only focus:not-sr-only focus:fixed focus:left-3 focus:top-3 focus:z-[100] focus:rounded-xl focus:border focus:border-blue-500/50 focus:bg-nexus-surface focus:px-3.5 focus:py-2 focus:text-xs focus:font-semibold focus:text-blue-600 focus:shadow-lg dark:focus:text-blue-300"
    >
      跳过侧边导航，直达主内容
    </a>
    <!-- 桌面端可折叠左侧导航栏（收紧至 232px / 折叠 68px，带实时运行数字徽标与模式微胶囊） -->
    <aside
      class="hidden shrink-0 flex-col border-r border-nexus-border bg-nexus-surface/95 backdrop-blur-xl transition-[width] duration-200 lg:flex"
      :class="sidebarCollapsed ? 'w-[68px]' : 'w-[232px]'"
    >
      <div class="sticky top-0 flex h-[100dvh] flex-col">
        <!-- 品牌头（与顶栏等高 56px） -->
        <div
          class="flex h-14 items-center border-b border-nexus-border"
          :class="sidebarCollapsed ? 'justify-center px-2' : 'justify-between px-4'"
        >
          <div class="flex min-w-0 items-center gap-2.5">
            <button
              type="button"
              class="flex h-8 w-8 shrink-0 items-center justify-center rounded-xl bg-gradient-to-br from-blue-600 to-indigo-600 text-white shadow-sm transition hover:shadow-glow"
              :title="sidebarCollapsed ? '展开侧边栏' : '返回总览'"
              @click="sidebarCollapsed ? toggleSidebar() : router.push('/dashboard')"
            >
              <Cpu class="h-4 w-4" />
            </button>
            <button
              v-if="!sidebarCollapsed"
              type="button"
              class="truncate text-[15px] font-semibold tracking-tight text-nexus-text transition hover:text-nexus-accent"
              @click="router.push('/dashboard')"
            >
              {{ ui.siteTitle }}
            </button>
          </div>
          <button
            v-if="!sidebarCollapsed"
            type="button"
            class="rounded-lg p-1.5 text-nexus-muted transition hover:bg-nexus-elevated hover:text-nexus-text"
            title="收起侧边导航"
            aria-label="收起侧边导航"
            @click="toggleSidebar"
          >
            <PanelLeftClose class="h-4 w-4" />
          </button>
        </div>

        <NavigationMenu
          :collapsed="sidebarCollapsed"
          :active-nodes-count="activeNodesCount"
          :healthy-proxies-count="healthyProxiesCount"
          :proxy-regions-count="proxyRegionsCount"
          :running-deployments-count="runningDeploymentsCount"
        />

        <!-- 底部：运行模式一键微胶囊 + 完整无截断版本号 + 快捷键速查 -->
        <div class="border-t border-nexus-border p-3">
          <div v-if="sidebarCollapsed" class="flex flex-col items-center gap-2">
            <button
              type="button"
              class="inline-flex h-8 w-8 items-center justify-center rounded-xl border border-nexus-border bg-nexus-elevated/80 transition hover:border-nexus-border-strong"
              :title="`当前：${currentMode === 'simulation' ? '仿真演练' : '真实云端'}（点击切换模式）`"
              aria-label="切换运行模式"
              @click="modeModalOpen = true"
            >
              <span
                class="h-2 w-2 rounded-full animate-pulse-dot"
                :class="currentMode === 'live' ? 'bg-emerald-500' : 'bg-amber-500'"
              />
            </button>
            <button
              type="button"
              class="inline-flex h-8 w-8 items-center justify-center rounded-xl text-nexus-muted transition hover:bg-nexus-elevated hover:text-nexus-text"
              title="全站快捷键速查（按 ?）"
              aria-label="快捷键速查"
              @click="ui.openShortcuts()"
            >
              <Keyboard class="h-4 w-4" />
            </button>
            <button
              type="button"
              class="inline-flex h-8 w-8 items-center justify-center rounded-xl text-nexus-muted transition hover:bg-nexus-elevated hover:text-nexus-text"
              title="展开侧边栏"
              aria-label="展开侧边栏"
              @click="toggleSidebar"
            >
              <PanelLeftOpen class="h-4 w-4" />
            </button>
          </div>

          <div v-else class="flex items-center justify-between gap-1.5">
            <button
              type="button"
              class="flex min-w-0 flex-1 items-center gap-2 rounded-xl border border-nexus-border bg-nexus-elevated/60 px-2.5 py-1.5 text-left text-[11px] font-medium text-nexus-secondary transition hover:border-nexus-border-strong hover:text-nexus-text"
              title="点击切换真实云端 / 仿真演练运行模式"
              @click="modeModalOpen = true"
            >
              <span
                class="h-2 w-2 shrink-0 rounded-full animate-pulse-dot"
                :class="currentMode === 'live' ? 'bg-emerald-500' : 'bg-amber-500'"
              />
              <span class="truncate">{{ currentMode === "live" ? "真实云端" : "仿真演练" }}</span>
            </button>

            <button
              type="button"
              class="shrink-0 whitespace-nowrap rounded-xl border border-nexus-border bg-nexus-elevated/50 px-2 py-1.5 font-mono text-[10px] font-medium text-nexus-muted transition hover:border-sky-500/40 hover:text-sky-600 dark:hover:text-sky-300"
              :title="`当前内核完整版本：${auth.version || '2.0.0'}（点击打开系统体检）`"
              @click="ui.openHealthCheck()"
            >
              {{ shortVersion }}
            </button>

            <button
              type="button"
              class="inline-flex h-7 w-7 shrink-0 items-center justify-center rounded-xl text-nexus-muted transition hover:bg-nexus-elevated hover:text-nexus-text"
              title="全站快捷键速查（按 ?）"
              aria-label="快捷键速查"
              @click="ui.openShortcuts()"
            >
              <Keyboard class="h-3.5 w-3.5" />
            </button>
          </div>
        </div>
      </div>
    </aside>

    <!-- 移动端抽屉导航（含平滑过渡、Esc 关闭与底部快捷工具区） -->
    <Transition
      enter-active-class="transition duration-200 ease-out"
      enter-from-class="opacity-0"
      enter-to-class="opacity-100"
      leave-active-class="transition duration-150 ease-in"
      leave-from-class="opacity-100"
      leave-to-class="opacity-0"
    >
      <div v-if="ui.mobileNavOpen" class="fixed inset-0 z-50 flex lg:hidden">
        <div class="fixed inset-0 bg-slate-950/55 backdrop-blur-sm" @click="ui.mobileNavOpen = false" />
        <aside
          id="mobile-navigation-drawer"
          ref="mobileDrawerRef"
          role="dialog"
          aria-modal="true"
          aria-label="主导航菜单"
          tabindex="-1"
          class="nexus-drawer-in relative z-10 flex w-64 max-w-[82vw] flex-col border-r border-nexus-border bg-nexus-surface shadow-2xl"
        >
          <div class="flex h-14 items-center justify-between border-b border-nexus-border px-4">
            <div class="flex min-w-0 items-center gap-2.5">
              <div class="flex h-8 w-8 shrink-0 items-center justify-center rounded-xl bg-gradient-to-br from-blue-600 to-indigo-600 text-white shadow-sm">
                <Cpu class="h-4 w-4" />
              </div>
              <span class="truncate text-sm font-semibold">{{ ui.siteTitle }}</span>
            </div>
            <button
              type="button"
              aria-label="关闭菜单"
              class="inline-flex h-9 w-9 items-center justify-center rounded-xl text-nexus-muted transition hover:bg-nexus-elevated hover:text-nexus-text"
              @click="ui.mobileNavOpen = false"
            >
              <X class="h-4 w-4" />
            </button>
          </div>

          <NavigationMenu
            mobile
            :active-nodes-count="activeNodesCount"
            :healthy-proxies-count="healthyProxiesCount"
            :proxy-regions-count="proxyRegionsCount"
            :running-deployments-count="runningDeploymentsCount"
            @navigate="ui.mobileNavOpen = false"
          />

          <div class="space-y-2 border-t border-nexus-border p-3 text-xs">
            <div class="grid grid-cols-2 gap-1.5">
              <button
                type="button"
                class="inline-flex items-center justify-center gap-1.5 rounded-xl border border-nexus-border bg-nexus-elevated/70 px-2.5 py-1.5 font-medium text-nexus-secondary"
                @click="ui.mobileNavOpen = false; ui.openHealthCheck()"
              >
                <Compass class="h-3.5 w-3.5 text-blue-500" />
                体检 {{ onboardingFraction }}
              </button>
              <button
                type="button"
                class="inline-flex items-center justify-center gap-1.5 rounded-xl border border-nexus-border bg-nexus-elevated/70 px-2.5 py-1.5 font-medium text-nexus-secondary"
                @click="ui.mobileNavOpen = false; void handleGlobalRefresh()"
              >
                <RefreshCw class="h-3.5 w-3.5" :class="refreshingGlobal ? 'animate-spin text-blue-500' : ''" />
                刷新摘要
              </button>
            </div>
            <div class="flex items-center gap-1.5">
              <button
                type="button"
                class="flex min-w-0 flex-1 items-center justify-between rounded-xl border border-nexus-border bg-nexus-elevated/70 px-3 py-2 text-nexus-secondary"
                @click="ui.mobileNavOpen = false; modeModalOpen = true"
              >
                <span class="inline-flex items-center gap-2 truncate">
                  <span class="h-2 w-2 shrink-0 rounded-full" :class="currentMode === 'live' ? 'bg-emerald-500' : 'bg-amber-500'" />
                  {{ currentMode === "live" ? "真实云端" : "仿真演练" }}
                </span>
                <span class="font-mono text-[10px] text-nexus-muted">{{ shortVersion }}</span>
              </button>
              <button
                type="button"
                aria-label="退出登录"
                title="退出登录"
                class="inline-flex h-9 w-9 shrink-0 items-center justify-center rounded-xl border border-rose-500/30 bg-rose-500/10 text-rose-600 dark:text-rose-400"
                @click="ui.mobileNavOpen = false; void handleLogout()"
              >
                <LogOut class="h-4 w-4" />
              </button>
            </div>
          </div>
        </aside>
      </div>
    </Transition>

    <!-- 主内容区 -->
    <div class="flex min-w-0 flex-1 flex-col">
      <!-- 56px 极简高奢通透顶栏（左留干净页题，右列余额胶囊 + 在线绿点 + 快捷键搜索 + 上手进度 + 轻图标组） -->
      <header class="sticky top-0 z-30 border-b border-nexus-border bg-nexus-glass backdrop-blur-xl">
        <!-- 跨国路由切页顶部柔和极光进度细条（彻底消灭分包加载期静默黑屏错觉） -->
        <div
          v-if="ui.routeLoading"
          aria-hidden="true"
          class="pointer-events-none absolute inset-x-0 bottom-0 h-[2.5px] overflow-hidden bg-blue-500/10"
        >
          <div class="nexus-route-bar h-full w-2/5 rounded-full bg-gradient-to-r from-sky-400 via-blue-500 to-indigo-500 shadow-[0_0_10px_rgba(59,130,246,0.65)]" />
        </div>
        <div class="flex h-14 flex-nowrap items-center justify-between gap-2 px-3.5 sm:px-5 lg:px-6">
          <div class="flex min-w-0 items-center gap-2.5">
            <button
              type="button"
              aria-label="打开导航菜单"
              aria-haspopup="dialog"
              aria-controls="mobile-navigation-drawer"
              :aria-expanded="ui.mobileNavOpen"
              class="inline-flex h-9 w-9 shrink-0 items-center justify-center rounded-xl border border-nexus-border bg-nexus-surface text-nexus-secondary sm:h-8 sm:w-8 lg:hidden"
              @click="ui.mobileNavOpen = true"
            >
              <Menu class="h-4 w-4" />
            </button>
            <span
              class="h-2 w-2 shrink-0 rounded-full sm:hidden animate-pulse-dot"
              :class="currentMode === 'live' ? 'bg-emerald-500' : 'bg-amber-500'"
            />
            <h1 class="min-w-0 truncate whitespace-nowrap text-[15px] font-semibold tracking-tight text-nexus-text">
              {{ currentTitle }}
            </h1>
            <RouterLink v-if="updateSummary.data.value?.comparison === 'available' && (route.path !== '/settings' || route.query.tab)"
              :to="{ path: '/settings', hash: '#software-updates' }"
              :aria-label="`有新版本 ${updateSummary.data.value.latest?.tag || ''}，查看软件更新`"
              class="inline-flex shrink-0 items-center gap-1 rounded-lg border border-blue-500/30 bg-blue-500/10 px-2 py-1.5 text-[11px] font-medium text-blue-700 hover:bg-blue-500/20 dark:text-blue-300">
              有更新
            </RouterLink>
          </div>

          <div class="flex shrink-0 items-center gap-1.5 sm:gap-2">
            <!-- 1. 全局余额紧凑胶囊（定宽防冷加载数字变更横跳） -->
            <button
              type="button"
              class="hidden h-8 min-w-[68px] items-center justify-center gap-1.5 rounded-xl border border-nexus-border bg-nexus-surface/85 px-2.5 text-xs transition hover:border-nexus-border-strong md:inline-flex"
              :title="unavailableBalanceLabel ? `账号余额${unavailableBalanceLabel}（点击查看账号）` : `账号总余额：${totalCuBalance.toFixed(1)} 计算单元（点击查看账号）`"
              @click="router.push('/accounts')"
            >
              <Coins class="h-3.5 w-3.5 shrink-0 text-amber-500" />
              <span class="font-mono font-semibold text-nexus-text num-tabular">
                {{ unavailableBalanceLabel ?? totalCuBalance.toFixed(1) }}
              </span>
            </button>

            <!-- 2. 在线显卡绿点胶囊（定宽防节点数加载横跳） -->
            <button
              type="button"
              class="hidden h-8 min-w-[46px] items-center justify-center gap-1.5 rounded-xl border border-nexus-border bg-nexus-surface/85 px-2.5 text-xs transition hover:border-nexus-border-strong md:inline-flex"
              :title="`当前在线及热池显卡：${activeNodesCount} 台（点击查看显卡池）`"
              @click="router.push('/gpu-pool')"
            >
              <span
                class="h-2 w-2 shrink-0 rounded-full"
                :class="activeNodesCount > 0 ? 'bg-emerald-500 animate-pulse-dot' : 'bg-slate-400/70'"
              />
              <span class="font-mono font-semibold text-nexus-text num-tabular">{{ activeNodesCount }}</span>
            </button>

            <!-- 3. 紧凑跨平台命令面板搜索框 -->
            <button
              type="button"
              class="inline-flex h-9 min-w-[36px] items-center justify-center gap-1.5 rounded-xl border border-nexus-border bg-nexus-elevated/70 px-2 text-xs text-nexus-muted transition hover:border-nexus-border-strong hover:text-nexus-text sm:h-8 sm:min-w-0 sm:px-2.5"
              :title="`打开全局超级指令面板（${cmdShortcutLabel}）`"
              aria-label="快捷跳转"
              @click="ui.openCommandPalette()"
            >
              <Search class="h-3.5 w-3.5 shrink-0" />
              <span class="hidden text-[12px] lg:inline">搜索…</span>
              <kbd class="hidden rounded border border-nexus-border bg-nexus-surface px-1 py-0.5 font-mono text-[10px] text-nexus-muted sm:inline">
                {{ cmdShortcutLabel }}
              </kbd>
            </button>

            <!-- 4. 新手上手进度直达钮（固定最小宽度避免异步加载前后挤压顶栏横跳） -->
            <button
              type="button"
              class="hidden h-8 min-w-[82px] items-center justify-center gap-1 rounded-xl border px-2.5 text-xs font-medium transition sm:inline-flex"
              :class="
                !onboardingComplete
                  ? 'border-sky-500/35 bg-sky-500/10 text-sky-600 hover:bg-sky-500/18 dark:text-sky-300'
                  : 'border-nexus-border bg-nexus-surface/85 text-nexus-secondary hover:border-nexus-border-strong hover:text-nexus-text'
              "
              :title="
                onboardingComplete ? '打开系统安全与就绪体检' : '前往总览查看四步快速上手路线图'
              "
              :aria-label="onboardingComplete ? '系统安全体检' : onboardingFraction ? `上手进度 ${onboardingFraction}` : '上手指南'"
              @click="handleOnboardingBadgeClick"
            >
              <Compass class="h-3.5 w-3.5 shrink-0" />
              <span class="whitespace-nowrap font-mono text-[11px] num-tabular">
                {{ onboardingComplete ? "安全体检" : onboardingFraction ? `上手 ${onboardingFraction}` : "上手指南" }}
              </span>
            </button>

            <span aria-hidden="true" class="mx-0.5 hidden h-4 w-px bg-nexus-border sm:inline-block" />

            <!-- 5. 轻图标操作组（手机端精简保留隐私与主题两钮，为标题留足 180px+） -->
            <div class="flex items-center gap-1">
              <div class="hidden sm:block">
                <FontScaleControl />
              </div>

              <button
                type="button"
                class="inline-flex h-9 w-9 items-center justify-center rounded-xl border transition sm:h-8 sm:w-8"
                :class="
                  ui.privacyMask
                    ? 'border-amber-500/45 bg-amber-500/12 text-amber-600 dark:text-amber-300'
                    : 'border-transparent text-nexus-secondary hover:bg-nexus-elevated hover:text-nexus-text'
                "
                :title="
                  ui.privacyMask
                    ? '隐私打码已开（隐藏邮箱、节点、代理与回调地址，点击关闭）'
                    : '开启录屏隐私打码（隐藏邮箱、节点、代理与回调地址）'
                "
                :aria-label="ui.privacyMask ? '关闭隐私打码' : '开启隐私打码'"
                @click="ui.togglePrivacyMask()"
              >
                <EyeOff v-if="ui.privacyMask" class="h-4 w-4" />
                <Eye v-else class="h-4 w-4" />
              </button>

              <button
                type="button"
                class="hidden h-8 w-8 items-center justify-center rounded-xl text-nexus-secondary transition hover:bg-nexus-elevated hover:text-nexus-text sm:inline-flex"
                title="全局刷新算力摘要"
                aria-label="全局刷新"
                @click="void handleGlobalRefresh()"
              >
                <RefreshCw class="h-3.5 w-3.5" :class="refreshingGlobal ? 'animate-spin text-sky-500' : ''" />
              </button>

              <button
                type="button"
                class="inline-flex h-9 w-9 items-center justify-center rounded-xl text-nexus-secondary transition hover:bg-nexus-elevated hover:text-nexus-text sm:h-8 sm:w-8"
                :title="ui.darkMode ? '切换亮色模式' : '切换暗色模式'"
                :aria-label="ui.darkMode ? '切换亮色模式' : '切换暗色模式'"
                @click="ui.toggleDarkMode()"
              >
                <Sun v-if="ui.darkMode" class="h-4 w-4 text-amber-400" />
                <Moon v-else class="h-4 w-4 text-indigo-600" />
              </button>

              <button
                type="button"
                class="hidden h-8 w-8 items-center justify-center rounded-xl text-nexus-secondary transition hover:bg-rose-500/10 hover:text-rose-600 dark:hover:text-rose-400 sm:inline-flex"
                title="退出登录"
                aria-label="退出登录"
                @click="handleLogout"
              >
                <LogOut class="h-4 w-4" />
              </button>
            </div>
          </div>
        </div>
      </header>

      <!-- 离线断线提醒横幅 -->
      <div
        v-if="networkOffline"
        role="status"
        aria-live="polite"
        class="border-b border-amber-500/30 bg-amber-500/10 px-4 py-2 text-xs text-amber-900 dark:text-amber-200"
      >
        <div class="mx-auto flex max-w-[1440px] items-center justify-between gap-2">
          <span class="inline-flex items-center gap-2 font-medium">
            <WifiOff class="h-3.5 w-3.5 shrink-0 text-amber-500 animate-pulse" />
            当前浏览器已离线，恢复网络后将自动重连并同步最新状态
          </span>
          <button
            type="button"
            class="rounded-lg border border-amber-500/35 bg-amber-500/15 px-2.5 py-0.5 text-[11px] font-medium hover:bg-amber-500/25"
            @click="void handleGlobalRefresh()"
          >
            重试同步
          </button>
        </div>
      </div>

      <!-- 主画布（移动端与平板显式保留 6rem + 安全区底距，绝不被 p-4/sm:p-5 实用类覆盖） -->
      <main
        id="main-content"
        tabindex="-1"
        class="nexus-mobile-safe-bottom relative mx-auto w-full min-w-0 max-w-[1440px] flex-1 overflow-x-clip px-4 pt-4 pb-[calc(6rem+env(safe-area-inset-bottom,0px))] outline-none sm:px-5 sm:pt-5 lg:px-6 lg:pt-6 lg:pb-8"
      >
        <!-- 跨国懒加载切页柔和反馈胶囊，避免等待分包期间界面静默 -->
        <Transition
          enter-active-class="transition duration-150 ease-out"
          enter-from-class="opacity-0 -translate-y-1"
          enter-to-class="opacity-100 translate-y-0"
          leave-active-class="transition duration-120 ease-in"
          leave-from-class="opacity-100"
          leave-to-class="opacity-0"
        >
          <div
            v-if="ui.routeLoading"
            role="status"
            aria-live="polite"
            class="pointer-events-none fixed left-1/2 top-16 z-40 inline-flex -translate-x-1/2 items-center gap-2 rounded-full border border-blue-500/30 bg-nexus-surface/95 px-3.5 py-1.5 text-xs font-medium text-nexus-text shadow-glass backdrop-blur-xl"
          >
            <span class="h-2 w-2 rounded-full bg-blue-500 animate-ping" />
            <span>正在加载页面模块…</span>
          </div>
        </Transition>

        <div
          :key="route.path"
          class="nexus-page-enter transition-opacity duration-150"
          :class="ui.routeLoading ? 'opacity-60' : 'opacity-100'"
        >
          <RouterView />
        </div>
      </main>
    </div>

    <!-- 平滑返回顶部悬浮圆钮（不可见时动态禁用键盘聚焦与读屏，消灭幽灵制表键停靠点） -->
    <button
      type="button"
      data-testid="nexus-back-to-top"
      aria-label="返回顶部"
      title="返回顶部"
      :tabindex="backToTopVisible ? 0 : -1"
      :aria-hidden="!backToTopVisible"
      class="fixed bottom-[84px] right-3.5 z-40 flex h-9 w-9 items-center justify-center rounded-full border border-nexus-border-strong bg-nexus-surface/95 text-nexus-secondary shadow-lg backdrop-blur-md transition-all duration-200 hover:border-sky-500/45 hover:text-sky-600 dark:hover:text-sky-400 md:bottom-[96px] lg:bottom-6 lg:right-5"
      :class="
        backToTopVisible
          ? 'pointer-events-auto translate-y-0 opacity-100'
          : 'pointer-events-none translate-y-2 opacity-0'
      "
      @click="scrollToTop"
    >
      <ArrowUp class="h-4 w-4" />
    </button>

    <!-- 移动端吸底 / 768px 平板居中悬浮玻璃胶囊导航栏 -->
    <nav
      aria-label="移动端底部导航"
      class="fixed inset-x-0 bottom-0 z-40 border-t border-nexus-border bg-nexus-surface/95 backdrop-blur-xl md:inset-x-auto md:bottom-3 md:left-1/2 md:w-[460px] md:-translate-x-1/2 md:rounded-2xl md:border md:border-nexus-border-strong md:shadow-glass lg:hidden"
      style="padding-bottom: env(safe-area-inset-bottom, 0px)"
    >
      <div class="grid grid-cols-6">
        <RouterLink
          v-for="item in mobilePrimaryNav"
          :key="item.to"
          :to="item.to"
          class="relative flex flex-col items-center justify-center gap-0.5 py-2 text-[11px] font-medium transition"
          :class="route.path === item.to ? 'text-sky-600 dark:text-sky-400' : 'text-nexus-muted hover:text-nexus-text'"
        >
          <span
            v-if="route.path === item.to"
            aria-hidden="true"
            class="absolute left-1/2 top-0 h-[2px] w-7 -translate-x-1/2 rounded-b-full bg-nexus-accent"
          />
          <span
            class="flex h-6 w-10 items-center justify-center rounded-full transition"
            :class="route.path === item.to ? 'bg-sky-500/12' : ''"
          >
            <component :is="item.icon" class="h-4 w-4" />
          </span>
          <span class="truncate">{{ item.mobileLabel }}</span>
        </RouterLink>

        <button
          type="button"
          class="relative flex flex-col items-center justify-center gap-0.5 py-2 text-[11px] font-medium transition"
          aria-haspopup="dialog"
          aria-controls="mobile-navigation-drawer"
          :aria-expanded="ui.mobileNavOpen"
          :class="isOverflowMobilePage || ui.mobileNavOpen ? 'text-sky-600 dark:text-sky-400' : 'text-nexus-muted hover:text-nexus-text'"
          @click="ui.mobileNavOpen = true"
        >
          <span
            v-if="isOverflowMobilePage || ui.mobileNavOpen"
            aria-hidden="true"
            class="absolute left-1/2 top-0 h-[2px] w-7 -translate-x-1/2 rounded-b-full bg-nexus-accent"
          />
          <span
            class="flex h-6 w-10 items-center justify-center rounded-full transition"
            :class="isOverflowMobilePage || ui.mobileNavOpen ? 'bg-sky-500/12' : ''"
          >
            <MoreHorizontal class="h-4 w-4" />
          </span>
          <span>更多</span>
        </button>
      </div>
    </nav>

    <!-- 全站共享高频工具弹窗宿主（均采用按需异步分包挂载，大幅减轻首屏负担） -->
    <CommandPaletteModal v-if="ui.commandPaletteOpen" v-model:open="ui.commandPaletteOpen" />
    <HealthCheckModal v-if="ui.healthCheckOpen" v-model:open="ui.healthCheckOpen" />
    <AccountQuotaCalculatorModal
      v-if="ui.quotaCalcOpen"
      v-model:open="ui.quotaCalcOpen"
      :initial-cu="ui.quotaCalcInitialCu ?? (totalCuBalance > 0 ? totalCuBalance : null)"
    />
    <KeyboardShortcutsModal v-if="ui.shortcutsOpen" v-model:open="ui.shortcutsOpen" />
    <ModalDialog
      v-model:open="ui.reverseProxyOpen"
      title="云主机可视化反向代理生成器"
      subtitle="防注入生成流式对话、网页终端与大视频传输可用的 Caddy / Nginx 配置"
      size="lg"
    >
      <VpsReverseProxyBuilder v-if="ui.reverseProxyOpen" />
    </ModalDialog>

    <!-- 运行模式快捷切换弹窗 -->
    <ModalDialog
      v-model:open="modeModalOpen"
      title="切换全局运行模式"
      subtitle="真实云端与仿真演练数据完全隔离，可随时无损切换"
      size="sm"
      :busy="switchModeMutation.isPending.value"
    >
      <div class="space-y-2.5 text-xs">
        <button
          type="button"
          :disabled="switchModeMutation.isPending.value"
          class="flex w-full items-start gap-3 rounded-2xl border p-4 text-left transition"
          :class="
            currentMode === 'live'
              ? 'border-emerald-500/60 bg-emerald-500/10'
              : 'border-nexus-border bg-nexus-elevated/55 hover:border-nexus-border-strong'
          "
          @click="switchModeMutation.mutate('live')"
        >
          <ShieldAlert class="mt-0.5 h-4 w-4 shrink-0 text-emerald-500" />
          <div>
            <div class="text-sm font-semibold text-nexus-text">真实云端模式</div>
            <p class="mt-0.5 text-xs text-nexus-muted">直连真实云端显卡与自有主机，开启官方实时燃速自动对账。</p>
          </div>
        </button>

        <button
          type="button"
          :disabled="switchModeMutation.isPending.value"
          class="flex w-full items-start gap-3 rounded-2xl border p-4 text-left transition"
          :class="
            currentMode === 'simulation'
              ? 'border-amber-500/60 bg-amber-500/10'
              : 'border-nexus-border bg-nexus-elevated/55 hover:border-nexus-border-strong'
          "
          @click="switchModeMutation.mutate('simulation')"
        >
          <Sparkles class="mt-0.5 h-4 w-4 shrink-0 text-amber-500" />
          <div>
            <div class="text-sm font-semibold text-nexus-text">仿真演练模式</div>
            <p class="mt-0.5 text-xs text-nexus-muted">无账号全链路离线演示与压测，不消耗真实云端算力额度。</p>
          </div>
        </button>
      </div>
    </ModalDialog>
  </div>
</template>
