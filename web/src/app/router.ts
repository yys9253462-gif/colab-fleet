// 十大业务特性按页动态懒加载路由表（轻量登录页同步静态导入省去冷启往返，支持跨国切页微光进度条）
import { isLoadFailure, lazyModule, moduleProblem, reportModuleProblem } from "@/shared/lazyModule";
import { createRouter, createWebHashHistory, type RouteRecordRaw } from "vue-router";
import LoginPage from "@/features/auth/LoginPage.vue";
import { useAuthStore } from "@/shared/stores/authStore";
import { useUiStore } from "@/shared/stores/uiStore";

const routes: RouteRecordRaw[] = [
  {
    path: "/login",
    name: "login",
    component: LoginPage,
    meta: { public: true, title: "管理员登录" }
  },
  {
    path: "/",
    component: lazyModule("AppShell", () => import("@/app/layout/AppShell.vue")),
    redirect: "/dashboard",
    children: [
      {
        path: "dashboard",
        name: "dashboard",
        component: lazyModule("DashboardPage", () => import("@/features/dashboard/DashboardPage.vue")),
        meta: { title: "算力总览" }
      },
      {
        path: "accounts",
        name: "accounts",
        component: lazyModule("AccountsPage", () => import("@/features/accounts/AccountsPage.vue")),
        meta: { title: "账号" }
      },
      {
        path: "gpu-pool",
        name: "gpu-pool",
        component: lazyModule("GpuPoolPage", () => import("@/features/accounts/GpuPoolPage.vue")),
        meta: { title: "显卡池" }
      },
      {
        path: "racer",
        name: "racer",
        component: lazyModule("RacerPage", () => import("@/features/racer/RacerPage.vue")),
        meta: { title: "多区域抢卡" }
      },
      {
        path: "proxies",
        name: "proxies",
        component: lazyModule("ProxiesPage", () => import("@/features/proxies/ProxiesPage.vue")),
        meta: { title: "代理节点池" }
      },
      {
        path: "recipes",
        name: "recipes",
        component: lazyModule("RecipesPage", () => import("@/features/recipes/RecipesPage.vue")),
        meta: { title: "模型配方广场" }
      },
      {
        path: "deployments",
        name: "deployments",
        component: lazyModule("DeploymentsPage", () => import("@/features/deployments/DeploymentsPage.vue")),
        meta: { title: "我的在线模型" }
      },
      {
        path: "playground",
        name: "playground",
        component: lazyModule("PlaygroundPage", () => import("@/features/playground/PlaygroundPage.vue")),
        meta: { title: "统一网关试验场" }
      },
      {
        path: "training",
        name: "training",
        component: lazyModule("TrainingPage", () => import("@/features/training/TrainingPage.vue")),
        meta: { title: "模型训练" }
      },
      {
        path: "workbench",
        name: "workbench",
        component: lazyModule("WorkbenchPage", () => import("@/features/workbench/WorkbenchPage.vue")),
        meta: { title: "远端工作台" }
      },
      {
        path: "ledger",
        name: "ledger",
        component: lazyModule("LedgerPage", () => import("@/features/ledger/LedgerPage.vue")),
        meta: { title: "算力账本审计" }
      },
      {
        path: "settings",
        name: "settings",
        component: lazyModule("SettingsPage", () => import("@/features/settings/SettingsPage.vue")),
        meta: { title: "系统设置" }
      }
    ]
  },
  {
    path: "/:pathMatch(.*)*",
    redirect: "/dashboard"
  }
];

export const router = createRouter({
  history: createWebHashHistory(),
  routes
});

/**
 * 校验登录回跳目标，严格仅允许站内相对路径且排除登录页变体、双斜杠协议路径与控制字符（防开放重定向）
 */
export function sanitizeRedirectPath(raw: unknown): string | null {
  if (typeof raw !== "string") return null;
  const trimmed = raw.trim();
  if (!trimmed || /[\u0000-\u001f\u007f]/.test(trimmed)) return null;
  if (!trimmed.startsWith("/") || trimmed.startsWith("//") || trimmed.startsWith("/\\")) {
    return null;
  }
  if (/^\/login(?:[/?#]|$)/i.test(trimmed)) {
    return null;
  }
  try {
    const parsed = new URL(trimmed, "http://local.invalid");
    if (parsed.origin !== "http://local.invalid" || /^\/login(?:\/|$)/i.test(parsed.pathname)) {
      return null;
    }
  } catch {
    return null;
  }
  return trimmed;
}

router.beforeEach(async (to, from) => {
  moduleProblem.value = null;
  // 兼容拆页前的书签，同时保留账号筛选、搜索词和锚点。
  if (to.name === "accounts" && to.query.tab !== undefined) {
    const { tab, ...query } = to.query;
    return { name: tab === "nodes" ? "gpu-pool" : "accounts", query, hash: to.hash, replace: true };
  }

  const auth = useAuthStore();
  const ui = useUiStore();
  if (from.name && to.path !== from.path) {
    ui.startRouteLoading();
  }
  if (auth.loading) {
    await auth.refreshStatus();
  }
  if (auth.statusError) return true;
  const isPublic = Boolean(to.meta.public);
  if (!isPublic && !auth.authenticated) {
    const safeTarget = sanitizeRedirectPath(to.fullPath);
    if (safeTarget && safeTarget !== "/dashboard" && safeTarget !== "/") {
      return { name: "login", query: { redirect: safeTarget } };
    }
    return { name: "login" };
  }
  if (isPublic && auth.authenticated) {
    const safeBack = sanitizeRedirectPath(to.query.redirect);
    return safeBack || { name: "dashboard" };
  }
  return true;
});

router.afterEach(() => {
  useUiStore().finishRouteLoading();
});

router.onError((error, to, from) => {
  const ui = useUiStore();
  ui.finishRouteLoading();
  if (isLoadFailure(error)) {
    void reportModuleProblem(to.fullPath, () =>
      router.currentRoute.value === from && !ui.hasTopModalOpen && !ui.hasBusyModal &&
      !!from.name && ["accounts", "dashboard", "gpu-pool"].includes(String(from.name)) &&
      !document.querySelector('textarea, [contenteditable="true"], #main-content button[aria-busy="true"]') &&
      !Array.from(document.querySelectorAll("input")).some(el => el.value !== el.defaultValue)
    );
  }
});
