// 十大业务特性按页动态懒加载路由表（轻量登录页同步静态导入省去冷启往返，支持跨国切页微光进度条）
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
    component: () => import("@/app/layout/AppShell.vue"),
    redirect: "/dashboard",
    children: [
      {
        path: "dashboard",
        name: "dashboard",
        component: () => import("@/features/dashboard/DashboardPage.vue"),
        meta: { title: "算力总览" }
      },
      {
        path: "accounts",
        name: "accounts",
        component: () => import("@/features/accounts/AccountsPage.vue"),
        meta: { title: "账号" }
      },
      {
        path: "gpu-pool",
        name: "gpu-pool",
        component: () => import("@/features/accounts/GpuPoolPage.vue"),
        meta: { title: "显卡池" }
      },
      {
        path: "racer",
        name: "racer",
        component: () => import("@/features/racer/RacerPage.vue"),
        meta: { title: "多区域抢卡" }
      },
      {
        path: "proxies",
        name: "proxies",
        component: () => import("@/features/proxies/ProxiesPage.vue"),
        meta: { title: "代理节点池" }
      },
      {
        path: "recipes",
        name: "recipes",
        component: () => import("@/features/recipes/RecipesPage.vue"),
        meta: { title: "模型配方广场" }
      },
      {
        path: "deployments",
        name: "deployments",
        component: () => import("@/features/deployments/DeploymentsPage.vue"),
        meta: { title: "我的在线模型" }
      },
      {
        path: "playground",
        name: "playground",
        component: () => import("@/features/playground/PlaygroundPage.vue"),
        meta: { title: "统一网关试验场" }
      },
      {
        path: "training",
        name: "training",
        component: () => import("@/features/training/TrainingPage.vue"),
        meta: { title: "模型训练" }
      },
      {
        path: "workbench",
        name: "workbench",
        component: () => import("@/features/workbench/WorkbenchPage.vue"),
        meta: { title: "远端工作台" }
      },
      {
        path: "ledger",
        name: "ledger",
        component: () => import("@/features/ledger/LedgerPage.vue"),
        meta: { title: "算力账本审计" }
      },
      {
        path: "settings",
        name: "settings",
        component: () => import("@/features/settings/SettingsPage.vue"),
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
 * 校验登录回跳目标，严格仅允许站内相对路径且排除登录页与双斜杠协议路径（防开放重定向）
 */
export function sanitizeRedirectPath(raw: unknown): string | null {
  if (typeof raw !== "string") return null;
  const trimmed = raw.trim();
  if (!trimmed.startsWith("/") || trimmed.startsWith("//") || trimmed.startsWith("/\\")) {
    return null;
  }
  if (trimmed === "/login" || trimmed.startsWith("/login?")) {
    return null;
  }
  return trimmed;
}

router.beforeEach(async (to, from) => {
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

router.onError(() => {
  useUiStore().finishRouteLoading();
});
