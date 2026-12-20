<script setup lang="ts">
import { safeLocal } from "@/shared/utils/safeStorage";
import { deploymentListQuery } from "@/shared/api/deploymentList";
// 主导航、顶栏、移动端快捷入口与全局操作。
import { computed, onBeforeUnmount, onMounted, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { useQuery, useQueryClient } from "@tanstack/vue-query";
import {
  ArrowUp,
  Coins,
  Compass,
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
  Sun,
  WifiOff
} from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import { providePanelUpdates } from "@/features/settings/usePanelUpdates";
import VersionCheck from "./VersionCheck.vue";
import { onboardingStepCount, resolveOnboardingProgress } from "@/features/onboarding/progress";
import type { components } from "@/shared/api/schema.generated";
import { useAuthStore } from "@/shared/stores/authStore";
import { useUiStore } from "@/shared/stores/uiStore";
import BrandMark from "@/shared/components/BrandMark.vue";
import NavigationMenu from "./NavigationMenu.vue";
import { mobilePrimaryNav, navGroups, overviewItem, resolveShortcutRoute } from "./navigation";
import FontScaleControl from "@/shared/components/FontScaleControl.vue";
import MobileNavigationDrawer from "./MobileNavigationDrawer.vue";
import ShellDialogs from "./ShellDialogs.vue";

type AccountListSummary = components["schemas"]["AccountListSummary"];
type ListNodesOutputBody = components["schemas"]["ListNodesOutputBody"];
type OverviewOut = components["schemas"]["OverviewOut"];
type SystemSettingsOut = components["schemas"]["SystemSettingsOut"];
type OnboardingStateOut = components["schemas"]["OnboardingStateOut"];

const SIDEBAR_COLLAPSED_KEY = "nexus_v2_sidebar_collapsed";

const route = useRoute();
const router = useRouter();
const auth = useAuthStore();
const ui = useUiStore();
const queryClient = useQueryClient();
const { status: updateStatus, available: updateAvailable } = providePanelUpdates();

const sidebarCollapsed = ref(
  typeof window !== "undefined" && safeLocal.getItem(SIDEBAR_COLLAPSED_KEY) === "1"
);
const modeModalOpen = ref(false);
const refreshingGlobal = ref(false);
const showBackToTop = ref(false);
const networkOffline = ref(typeof navigator !== "undefined" ? !navigator.onLine : false);

// 轻量共享摘要查询（复用 TanStack 缓存，统一透传取消信号便于并发队列回收）
const settingsQuery = useQuery({
  queryKey: ["system-settings"],
  queryFn: ({ signal }) => apiFetch<SystemSettingsOut>("/api/settings", { signal }),
  staleTime: 30_000
});

const accountsSummaryQuery = useQuery({
  queryKey: ["accounts-summary"],
  queryFn: ({ signal }) => apiFetch<AccountListSummary>("/api/accounts", { signal }),
  staleTime: 15_000
});

const nodesQuery = useQuery({
  queryKey: ["pool-nodes"],
  queryFn: ({ signal }) => apiFetch<ListNodesOutputBody>("/api/pool/nodes", { signal }),
  staleTime: 15_000
});

const deploymentsQuery = useQuery({
  ...deploymentListQuery({ status: "active" }),
  staleTime: 20_000
});

const proxiesQuery = useQuery({
  queryKey: ["proxies-overview"],
  queryFn: ({ signal }) => apiFetch<OverviewOut>("/api/proxies/overview", { signal }),
  staleTime: 60_000
});

const onboardingQuery = useQuery({
  queryKey: ["settings-onboarding"],
  queryFn: ({ signal }) => apiFetch<OnboardingStateOut>("/api/settings/onboarding", { signal }),
  staleTime: 30_000
});

// 热同步系统站点名称、默认隐私打码设置与鉴权仓运行模式（确保登出后登录页徽章与当前模式一致）
watch(
  () => settingsQuery.data.value,
  (cfg) => {
    if (!cfg) return;
    auth.syncRuntimeMode(cfg.mode);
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
const INACTIVE_BALANCE_STATUSES = new Set(["frozen", "paused", "disabled", "expired"]);
const unavailableBalanceLabel = computed(() => {
  const items = accountsSummaryQuery.data.value?.items;
  if (!items?.length) return null;
  // 与后端 total_cu_balance 口径保持一致：仅考察参与算力调度的非停用算力/存算一体账号，避免纯存储号或停用号遮蔽“待核实/未公开”
  const activeCompute = items.filter(
    (account) => account.role !== "storage" && !INACTIVE_BALANCE_STATUSES.has(String(account.status || "").toLowerCase())
  );
  if (!activeCompute.length) return null;
  if (activeCompute.some((account) => account.cu_balance_reported !== false)) return null;
  return activeCompute.some((account) => account.cli_managed && !account.cli_web_oauth) ? "待核实" : "未公开";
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
      return s !== "stopped" && s !== "failed" && s !== "error" && s !== "stopping";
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

const fullVersion = computed(() => (updateStatus.value?.current_version || auth.version || "").trim());
const shortVersion = computed(() => {
  const base = fullVersion.value.split("+")[0];
  return /^\d/.test(base) ? `v${base}` : base || "读取中";
});

const currentGroup = computed(() => navGroups.find(group => group.items.some(item => item.to === route.path))?.title);
const pageIcon = computed(() => route.path === overviewItem.to
  ? overviewItem.icon
  : navGroups.flatMap(group => group.items).find(item => item.to === route.path)?.icon);
const currentTitle = computed(() => String(route.meta.title || ui.siteTitle));

const isOverflowMobilePage = computed(() => !mobilePrimaryNav.some((item) => item.to === route.path));

function toggleSidebar(): void {
  sidebarCollapsed.value = !sidebarCollapsed.value;
  if (typeof window !== "undefined") {
    safeLocal.setItem(SIDEBAR_COLLAPSED_KEY, sidebarCollapsed.value ? "1" : "0");
  }
}

function focusMainContent() {
  const main = document.getElementById("main-content");
  main?.focus({ preventScroll: true });
  main?.scrollIntoView({ block: "start" });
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
    await queryClient.refetchQueries({ type: "active" }, { throwOnError: true });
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

const backToTopVisible = computed<boolean>(
  () => showBackToTop.value && !ui.hasTopModalOpen && ui.toasts.length === 0
);

function isBusinessModalBlocking(): boolean {
  if (typeof ui.hasBlockingBusinessModal === "boolean") {
    return ui.hasBlockingBusinessModal;
  }
  const utilityOpenCount =
    (ui.commandPaletteOpen ? 1 : 0) +
    (ui.healthCheckOpen ? 1 : 0) +
    (ui.quotaCalcOpen ? 1 : 0) +
    (ui.shortcutsOpen ? 1 : 0) +
    (ui.reverseProxyOpen ? 1 : 0) +
    (ui.mobileNavOpen ? 1 : 0);
  return ui.activeModalCount > utilityOpenCount;
}

function handleGlobalHotkeys(ev: KeyboardEvent): void {
  if (ev.isComposing || ev.keyCode === 229) return;

  // Ctrl+K / Cmd+K 呼出或收起全局超级指令面板（提交忙碌态或业务模态窗打开时禁止叠加打开以保护表单草稿）
  if ((ev.ctrlKey || ev.metaKey) && (ev.code === "KeyK" || ev.key.toLowerCase() === "k")) {
    if (ui.hasBusyModal) return;
    if (ui.commandPaletteOpen) {
      ev.preventDefault();
      ui.commandPaletteOpen = false;
      return;
    }
    if (isBusinessModalBlocking()) return;
    ev.preventDefault();
    ui.openCommandPalette();
    return;
  }

  const target = ev.target as HTMLElement | null;
  const inInput =
    target &&
    (target.tagName === "INPUT" ||
      target.tagName === "TEXTAREA" ||
      target.tagName === "SELECT" ||
      target.isContentEditable);

  // Alt/Option + 物理键位切换核心页面（兼容 macOS Option 组合键，输入焦点内或业务弹窗打开时保护草稿，工具弹窗可直接收起切页）
  if (ev.altKey && !ev.ctrlKey && !ev.metaKey) {
    const destination = resolveShortcutRoute(ev);
    if (!destination) return;
    if (inInput || ui.hasBusyModal || isBusinessModalBlocking()) return;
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
});
</script>

<template>
  <div class="console-shell flex min-h-[100dvh] bg-nexus-bg text-nexus-text">
    <!-- 键盘无障碍直达主内容跳链（仅键盘 Tab 聚焦时浮现） -->
    <a
      href="#main-content"
      @click.prevent="focusMainContent"
      class="sr-only focus:not-sr-only focus:fixed focus:left-3 focus:top-3 focus:z-[100] focus:rounded-xl focus:border focus:border-blue-500/50 focus:bg-nexus-surface focus:px-3.5 focus:py-2 focus:text-xs focus:font-semibold focus:text-blue-600 focus:shadow-lg dark:focus:text-blue-300"
    >
      跳过侧边导航，直达主内容
    </a>
    <!-- 桌面导航 -->
    <aside
      class="nexus-sidebar hidden shrink-0 flex-col transition-[width] duration-200 lg:flex"
      :class="sidebarCollapsed ? 'w-[72px]' : 'w-[232px]'"
    >
      <div class="sticky top-0 flex h-[100dvh] flex-col">
        <!-- 品牌与侧栏开关 -->
        <div
          class="rail-brand flex h-[72px] shrink-0 items-center border-b border-nexus-border"
          :class="sidebarCollapsed ? 'justify-center px-2' : 'justify-between px-4'"
        >
          <div class="flex min-w-0 items-center gap-2.5">
            <button
              type="button"
              class="rail-logo size-10 shrink-0 rounded-xl transition hover:brightness-110"
              :title="sidebarCollapsed ? '展开侧边栏' : '返回总览'"
              @click="sidebarCollapsed ? toggleSidebar() : router.push('/dashboard')"
            >
              <BrandMark />
            </button>
            <button
              v-if="!sidebarCollapsed"
              type="button"
              class="truncate text-lg font-semibold tracking-wide text-nexus-text transition hover:text-nexus-accent"
              @click="router.push('/dashboard')"
            >
              {{ ui.siteTitle }}
            </button>
          </div>
          <button
            v-if="!sidebarCollapsed"
            type="button"
            class="shrink-0 rounded-lg p-1.5 text-nexus-muted transition hover:bg-nexus-elevated hover:text-nexus-text"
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

        <!-- 运行模式、当前版本和更新入口 -->
        <div class="rail-footer shrink-0 border-nexus-border" :class="sidebarCollapsed ? 'p-2' : 'mx-3 mb-3 rounded-2xl border p-2.5'">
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
            <VersionCheck collapsed />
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

          <div v-else class="rail-info flex items-center justify-between">
            <button
              type="button"
              class="flex min-w-0 flex-1 items-center gap-2 rounded-lg py-2 pl-1.5 text-left text-xs font-medium text-nexus-secondary transition hover:border-nexus-border-strong hover:text-nexus-text"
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
              class="rail-version shrink-0 rounded-md border border-nexus-border bg-nexus-elevated/60 py-1 font-mono text-[10px] font-medium text-nexus-secondary transition hover:border-sky-500/40 hover:text-sky-200"
              :title="`当前版本 ${fullVersion || '读取中'}（点击打开系统体检）`"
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
          <VersionCheck v-if="!sidebarCollapsed" class="mt-1.5" />
        </div>
      </div>
    </aside>

    <MobileNavigationDrawer
      :active-nodes-count="activeNodesCount"
      :healthy-proxies-count="healthyProxiesCount"
      :proxy-regions-count="proxyRegionsCount"
      :running-deployments-count="runningDeploymentsCount"
      :onboarding-fraction="onboardingFraction"
      :refreshing-global="refreshingGlobal"
      :current-mode="currentMode"
      :short-version="shortVersion"
      @refresh="handleGlobalRefresh"
      @switch-mode="modeModalOpen = true"
      @logout="handleLogout"
    />

    <!-- 主内容区 -->
    <div class="workspace flex min-w-0 flex-1 flex-col" :data-page="route.name">
      <!-- 当前页、余额与全局工具 -->
      <header class="app-topbar sticky top-0 z-30 border-b border-nexus-border bg-nexus-glass backdrop-blur-xl">
        <!-- 跨国路由切页顶部柔和极光进度细条（彻底消灭分包加载期静默黑屏错觉） -->
        <div
          v-if="ui.routeLoading"
          aria-hidden="true"
          class="pointer-events-none absolute inset-x-0 bottom-0 h-[2.5px] overflow-hidden bg-blue-500/10"
        >
          <div class="nexus-route-bar h-full w-2/5 rounded-full bg-gradient-to-r from-sky-400 via-blue-500 to-indigo-500 shadow-[0_0_10px_rgba(59,130,246,0.65)]" />
        </div>
        <div class="mx-auto flex min-h-[60px] max-w-[1540px] flex-nowrap items-center justify-between gap-1.5 px-2.5 sm:gap-2 sm:px-5 lg:min-h-[72px] lg:px-7">
          <div class="flex min-w-0 items-center gap-2.5">
            <button
              type="button"
              aria-label="打开导航菜单"
              aria-haspopup="dialog"
              aria-controls="mobile-navigation-drawer"
              :aria-expanded="ui.mobileNavOpen"
              class="inline-flex size-11 shrink-0 items-center justify-center rounded-xl text-nexus-secondary hover:bg-nexus-elevated lg:hidden"
              @click="ui.mobileNavOpen = true"
            >
              <Menu class="size-5" />
            </button>
            <span
              class="h-2 w-2 shrink-0 rounded-full sm:hidden animate-pulse-dot"
              :class="currentMode === 'live' ? 'bg-emerald-500' : 'bg-amber-500'"
            />
            <span v-if="pageIcon" aria-hidden="true" class="section-mark hidden size-9 shrink-0 items-center justify-center rounded-xl text-nexus-accent lg:inline-flex">
              <component :is="pageIcon" class="size-[19px]" />
            </span>
            <span v-if="currentGroup" aria-hidden="true" class="hidden shrink-0 items-center gap-2.5 text-sm text-nexus-muted min-[1380px]:inline-flex">
              {{ currentGroup }} <span class="text-nexus-muted/60">/</span>
            </span>
            <h1 class="topbar-title min-w-0 truncate whitespace-nowrap font-semibold tracking-tight text-nexus-text">
              {{ currentTitle }}
            </h1>
            <RouterLink v-if="updateAvailable && (route.path !== '/settings' || route.query.tab)"
              :to="{ path: '/settings', hash: '#software-updates' }"
              :aria-label="`有新版本 ${updateStatus?.latest?.tag || ''}，查看软件更新`"
              class="inline-flex shrink-0 items-center gap-1 rounded-lg border border-blue-500/30 bg-blue-500/10 px-2 py-1.5 text-[11px] font-medium text-blue-700 hover:bg-blue-500/20 dark:text-blue-300">
              有更新
            </RouterLink>
          </div>

          <div class="app-tools flex shrink-0 items-center sm:gap-2">
            <!-- 1. 全局余额紧凑胶囊（定宽防冷加载数字变更横跳） -->
            <button
              type="button"
              class="balance-link hidden h-9 items-center gap-2 rounded-lg px-2 text-sm hover:bg-nexus-elevated md:inline-flex"
              :title="unavailableBalanceLabel ? `账号余额${unavailableBalanceLabel}（点击查看账号）` : `账号总余额：${totalCuBalance.toFixed(1)} 计算单元（点击查看账号）`"
              @click="router.push('/accounts')"
            >
              <Coins class="size-4 shrink-0 text-amber-600 dark:text-amber-400" />
              <span class="nexus-display font-semibold text-nexus-text">
                {{ unavailableBalanceLabel ?? totalCuBalance.toFixed(1) }}
              </span>
            </button>

            <!-- 2. 在线显卡绿点胶囊（定宽防节点数加载横跳） -->
            <button
              type="button"
              class="node-link hidden h-9 items-center gap-1.5 rounded-lg px-2 text-sm hover:bg-nexus-elevated md:inline-flex"
              :title="`当前在线及热池显卡：${activeNodesCount} 台（点击查看显卡池）`"
              @click="router.push('/gpu-pool')"
            >
              <span
                class="h-2 w-2 shrink-0 rounded-full"
                :class="activeNodesCount > 0 ? 'bg-emerald-500 animate-pulse-dot' : 'bg-slate-400/70'"
              />
              <span class="nexus-display font-semibold text-nexus-text">{{ activeNodesCount }}</span>
              <span class="hidden text-xs text-nexus-muted xl:inline">在线</span>
            </button>

            <!-- 3. 紧凑跨平台命令面板搜索框 -->
            <button
              type="button"
              class="quick-find inline-flex h-11 min-w-11 items-center justify-center gap-2 rounded-[9px] px-2 text-xs text-nexus-muted transition hover:border-nexus-border-strong hover:text-nexus-text sm:h-9 sm:min-w-0 sm:border sm:border-nexus-border sm:bg-nexus-bg sm:px-2.5 xl:w-44"
              :title="`打开全局超级指令面板（${cmdShortcutLabel}）`"
              aria-label="快捷跳转"
              @click="ui.openCommandPalette()"
            >
              <Search class="size-[17px] shrink-0" />
              <span class="hidden flex-1 text-left text-xs xl:inline">搜索功能</span>
              <kbd class="hidden rounded border border-nexus-border bg-nexus-surface px-1 py-0.5 font-mono text-[10px] text-nexus-muted sm:inline">
                {{ cmdShortcutLabel }}
              </kbd>
            </button>

            <!-- 4. 新手上手进度直达钮（固定最小宽度避免异步加载前后挤压顶栏横跳） -->
            <button
              type="button"
              class="hidden h-9 min-w-[82px] items-center justify-center gap-1 rounded-[9px] border px-2.5 text-xs font-medium transition sm:inline-flex"
              :class="
                !onboardingComplete
                  ? 'border-transparent bg-nexus-accent-soft text-nexus-accent hover:border-blue-500/30'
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

            <span aria-hidden="true" class="mx-1 hidden h-5 w-px bg-nexus-border sm:inline-block" />

            <!-- 5. 轻图标操作组（手机端精简保留隐私与主题两钮，为标题留足 180px+） -->
            <div class="utility-bar flex items-center sm:gap-1">
              <div class="hidden sm:block">
                <FontScaleControl />
              </div>

              <button
                type="button"
                class="inline-flex size-11 items-center justify-center rounded-lg border transition sm:size-9"
                :class="
                  ui.privacyMask
                    ? 'border-transparent bg-nexus-accent-soft text-nexus-accent'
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
                class="hidden size-9 items-center justify-center rounded-lg text-nexus-secondary transition hover:bg-nexus-elevated hover:text-nexus-text sm:inline-flex"
                title="全局刷新算力摘要"
                aria-label="全局刷新"
                @click="void handleGlobalRefresh()"
              >
                <RefreshCw class="h-3.5 w-3.5" :class="refreshingGlobal ? 'animate-spin text-sky-500' : ''" />
              </button>

              <button
                type="button"
                class="inline-flex size-11 items-center justify-center rounded-lg text-nexus-secondary transition hover:bg-nexus-elevated hover:text-nexus-text sm:size-9"
                :title="ui.darkMode ? '切换亮色模式' : '切换暗色模式'"
                :aria-label="ui.darkMode ? '切换亮色模式' : '切换暗色模式'"
                @click="ui.toggleDarkMode()"
              >
                <Sun v-if="ui.darkMode" class="h-4 w-4 text-amber-400" />
                <Moon v-else class="h-4 w-4 text-nexus-secondary" />
              </button>

              <button
                type="button"
                class="hidden size-9 items-center justify-center rounded-lg text-nexus-secondary transition hover:bg-rose-500/10 hover:text-rose-600 dark:hover:text-rose-400 sm:inline-flex"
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
        class="nexus-mobile-safe-bottom relative mx-auto w-full min-w-0 max-w-[1540px] flex-1 overflow-x-clip px-3.5 pt-4 pb-[calc(6rem+env(safe-area-inset-bottom,0px))] outline-none sm:px-5 sm:pt-5 lg:px-7 lg:pt-6 lg:pb-8"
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
      class="app-tabbar fixed inset-x-0 bottom-0 z-40 border-t border-nexus-border bg-nexus-surface/95 backdrop-blur-xl md:inset-x-auto md:bottom-3 md:left-1/2 md:w-[460px] md:-translate-x-1/2 md:rounded-2xl md:border md:border-nexus-border-strong md:shadow-glass lg:hidden"
      style="padding-bottom: env(safe-area-inset-bottom, 0px)"
    >
      <div class="grid grid-cols-6">
        <RouterLink
          v-for="item in mobilePrimaryNav"
          :key="item.to"
          :to="item.to"
          class="relative flex flex-col items-center justify-center gap-0.5 py-2 text-[11px] font-medium transition"
          :class="route.path === item.to ? 'text-nexus-accent' : 'text-nexus-muted hover:text-nexus-text'"
        >
          <span
            v-if="route.path === item.to"
            aria-hidden="true"
            class="absolute left-1/2 top-0 h-[2px] w-7 -translate-x-1/2 rounded-b-full bg-nexus-accent"
          />
          <span
            class="flex h-7 w-10 items-center justify-center rounded-full transition"
            :class="route.path === item.to ? 'bg-nexus-accent-soft' : ''"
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
          :class="isOverflowMobilePage || ui.mobileNavOpen ? 'text-nexus-accent' : 'text-nexus-muted hover:text-nexus-text'"
          @click="ui.mobileNavOpen = true"
        >
          <span
            v-if="isOverflowMobilePage || ui.mobileNavOpen"
            aria-hidden="true"
            class="absolute left-1/2 top-0 h-[2px] w-7 -translate-x-1/2 rounded-b-full bg-nexus-accent"
          />
          <span
            class="flex h-7 w-10 items-center justify-center rounded-full transition"
            :class="isOverflowMobilePage || ui.mobileNavOpen ? 'bg-nexus-accent-soft' : ''"
          >
            <MoreHorizontal class="h-4 w-4" />
          </span>
          <span>更多</span>
        </button>
      </div>
    </nav>

    <ShellDialogs
      v-model:mode-modal-open="modeModalOpen"
      :current-mode="currentMode"
      :total-cu-balance="totalCuBalance"
    />
  </div>
</template>

<style scoped>
.workspace {
  --workspace-ink: var(--nexus-accent);
  --workspace-halo: var(--nexus-accent-rgb);
  background: radial-gradient(ellipse 90% 495px at 57% -182px, rgb(var(--workspace-halo) / .095), transparent);
}
.workspace:is([data-page="recipes"],[data-page="deployments"],[data-page="training"],[data-page="playground"]) {
  --workspace-ink: #5141cf;
  --workspace-halo: 119 94 246;
}
.workspace:is([data-page="workbench"],[data-page="settings"],[data-page="ledger"]) {
  --workspace-ink: #057569;
  --workspace-halo: 11 162 145;
}
.dark .workspace:is([data-page="recipes"],[data-page="deployments"],[data-page="training"],[data-page="playground"]) {
  --workspace-ink: #b9b5ff;
}
.dark .workspace:is([data-page="workbench"],[data-page="settings"],[data-page="ledger"]) {
  --workspace-ink: #62e1c5;
}
.rail-brand {
  position: relative;
  isolation: isolate;
  background: radial-gradient(ellipse at 15% 0, rgb(47 127 255 / .2), transparent 90%);
}
.rail-brand::before {
  position: absolute;
  inset: 0;
  z-index: -1;
  pointer-events: none;
  content: "";
  background: radial-gradient(ellipse 108px 66px at 55% -10%, transparent 96%, rgb(134 186 255 / .13) 97%, transparent 98%),
              radial-gradient(ellipse 125px 78px at 55% -10%, transparent 96%, rgb(134 186 255 / .10) 97%, transparent 98%);
  mask-image: linear-gradient(90deg,transparent 28%, black);
}
.rail-logo { filter: drop-shadow(0 3px 9px rgb(25 105 255 / .28)); }
.rail-footer {
  background: linear-gradient(118deg, rgb(80 148 254 / .13), rgb(98 153 236 / .055));
  box-shadow: inset 0 1px 0 rgb(233 246 255 / .045);
}
.rail-footer > div:first-child > button:first-child:hover { background-color: rgb(171 204 253 / .08); }
.rail-info { gap: .125rem; }
.rail-info > button:first-child {
  flex: none;
  min-width: max-content;
  gap: .375rem;
  padding-left: .25rem;
}
.rail-version {
  flex: 1 1 auto;
  min-width: 0;
  max-width: 38%;
  padding-inline: .25rem;
  white-space: normal;
  line-height: 1.35;
  overflow-wrap: anywhere;
  text-wrap: balance;
}
.rail-footer > div:first-child > button:first-child span:first-child { box-shadow: 0 0 0 4px rgb(148 186 246 / .09); }
.rail-footer :deep(a) { padding-left: 6px; }
.app-topbar { box-shadow: 0 3px 10px -5px rgb(18 45 84 / .09); }
.topbar-title {
  font-size: calc(1rem * var(--nexus-font-scale, 1));
  line-height: calc(1.5rem * var(--nexus-font-scale, 1));
}
@media (min-width: 640px) {
  .topbar-title {
    font-size: calc(1.25rem * var(--nexus-font-scale, 1));
    line-height: calc(1.75rem * var(--nexus-font-scale, 1));
  }
}
.section-mark {
  background: linear-gradient(130deg, rgb(var(--workspace-halo) / .16), rgb(var(--workspace-halo) / .045));
  color: var(--workspace-ink);
  box-shadow: inset 0 0 0 1px rgb(var(--workspace-halo) / .19);
}
@media (min-width: 768px) {
  .quick-find { border-radius: var(--nexus-control-radius); box-shadow: inset 0 1px 3px rgb(31 55 92 / .025); }
  .quick-find:hover { background: var(--nexus-surface); border-color: var(--nexus-accent); }
  .quick-find kbd { box-shadow: 0 1px 1px rgb(8 23 53 / .12); }
  .node-link { margin-inline-start: -.25rem; }
  .node-link > span:first-child { box-shadow: 0 0 0 4px rgb(16 185 129 / .10); }
  .balance-link, .node-link { transition: background-color var(--nexus-speed); }
  .balance-link .nexus-display, .node-link .nexus-display { font-size: calc(1rem * var(--nexus-font-scale)); }
  .utility-bar > button:not(:disabled):hover { color: var(--nexus-accent); background: var(--nexus-accent-soft); }
}
@media (min-width: 1280px) {
  .quick-find {
    width: max-content;
    min-width: 11rem;
    white-space: nowrap;
  }
  .quick-find > span { min-width: 4.1em; }
  .balance-link, .node-link {
    background: rgb(var(--nexus-elevated-rgb) / .65);
    border: 1px solid var(--nexus-border);
    padding-inline: .75rem;
  }
  .balance-link { border-radius: .7rem 0 0 .7rem; border-right: 0; }
  .node-link { margin-inline-start: -.5rem; border-radius: 0 .7rem .7rem 0; }
  .balance-link:hover, .node-link:hover { background: var(--nexus-accent-soft); }
}
@media (min-width: 1024px) and (max-width: 1279px) {
  .app-tools { gap: 3px; }
  .utility-bar { gap: 0; }
}
@media (min-width: 640px) and (max-width: 767px) {
  .app-tools { gap: 2px; }
}
@media (max-width: 767px) {
  .app-tabbar { border-radius: 17px 17px 0 0; }
}
.app-tabbar :is(a[aria-current="page"],button.text-nexus-accent) > span:nth-child(2) {
  background: var(--nexus-primary);
  color: white;
  box-shadow: var(--nexus-shadow-glow), inset 0 1px 0 rgb(255 255 255 / .18);
  border-radius: .75rem;
}
.app-tabbar a[aria-current="page"] > span:first-child,
.app-tabbar button.text-nexus-accent > span:first-child { display: none; }
.app-tabbar a, .app-tabbar button { min-width: 0; gap: .2rem; }
.app-tabbar a > span:last-child { max-width: 100%; }
.utility-bar > button { border-radius: var(--nexus-control-radius); }
.app-tools > div > button > svg { width: 17px; height: 17px; }
.app-tabbar { box-shadow: 0 -7px 26px rgb(17 39 80 / .075); }
.app-tabbar svg { width: 19px; height: 19px; }
@media (max-width: 639px) {
  .app-topbar > div > div:first-child { gap: 6px; }
  .app-tools > div > button > svg { width: 18px; height: 18px; }
}
</style>
