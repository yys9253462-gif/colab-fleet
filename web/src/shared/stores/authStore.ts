// 管理员会话状态仓（对接后端 /api/auth/* 强类型契约，区分冷启动首检与后台静默刷新，防止卸载路由树与登录竞态）
import { defineStore } from "pinia";
import { ref } from "vue";
import { ApiError, apiFetch, getStoredToken, onUnauthorized, setStoredToken } from "../api/client";
import type { components } from "../api/schema.generated";
import { useUiStore } from "./uiStore";

export type AuthStatusModel = components["schemas"]["AuthStatus"] & {
  mode?: string;
  site_title?: string;
};
export type SessionItemModel = components["schemas"]["SessionItem"];

interface AuthTokenResponse {
  access_token: string;
  expires_at: string;
  mode?: string;
  site_title?: string;
  version?: string;
}

export const useAuthStore = defineStore("auth", () => {
  const ui = useUiStore();
  const initialized = ref<boolean>(true);
  const authenticated = ref<boolean>(false);
  // 仅代表冷启动首次核验、未登录态重新核验或全屏错误页重试尚未完成，已登录态后台静默刷新不得再次置真以免卸载整棵路由树。
  const loading = ref<boolean>(true);
  const bootChecked = ref<boolean>(false);
  const refreshing = ref<boolean>(false);
  const statusError = ref("");
  const version = ref<string>("");
  const runtimeMode = ref<"live" | "simulation">("live");
  const sessionCount = ref<number>(0);

  let inFlightStatus: { controller: AbortController; result: Promise<boolean> } | null = null;

  function syncRuntimeMode(mode?: string) {
    if (mode === "simulation" || mode === "live") {
      runtimeMode.value = mode;
    }
  }

  function applyPublicMeta(meta?: { mode?: string; site_title?: string; version?: string }) {
    if (!meta) return;
    syncRuntimeMode(meta.mode);
    if (typeof meta.site_title === "string" && meta.site_title.trim()) {
      ui.applySystemSettings({ siteTitle: meta.site_title });
    }
    if (typeof meta.version === "string" && meta.version.trim()) {
      version.value = meta.version.trim();
    }
  }

  function abortInFlightStatus() {
    inFlightStatus?.controller.abort();
    inFlightStatus = null;
  }

  function markSignedOut() {
    // 退出已由当前浏览器确认，不再等待先前发出的状态请求。
    abortInFlightStatus();
    bootChecked.value = true;
    loading.value = false;
    refreshing.value = false;
    authenticated.value = false;
    sessionCount.value = 0;
    statusError.value = "";
  }

  onUnauthorized(() => {
    setStoredToken("");
    markSignedOut();
  });

  async function readCurrentStatus(signal: AbortSignal, background: boolean): Promise<boolean> {
    // 其他标签页可能在等待服务响应时完成登录或退出。
    for (;;) {
      let requestToken = "";
      try {
        requestToken = getStoredToken();
        const data = await apiFetch<AuthStatusModel>("/api/auth/status", { signal });
        if (signal.aborted) return false;
        if (requestToken !== getStoredToken()) continue;
        if (typeof data.authenticated !== "boolean" || typeof data.initialized !== "boolean") {
          throw new Error("服务返回了无法识别的会话状态");
        }
        bootChecked.value = true;
        statusError.value = "";
        initialized.value = data.initialized;
        authenticated.value = data.authenticated;
        version.value = data.version || version.value;
        sessionCount.value = data.session_count ?? 0;
        applyPublicMeta(data);
        if (!data.authenticated && getStoredToken()) {
          setStoredToken("");
        }
        return true;
      } catch {
        if (signal.aborted) return false;
        if (requestToken !== getStoredToken()) continue;
        if (background) {
          // 已登录态的后台静默刷新失败不覆写全屏连接错误，仅轻提示以免冲掉当前工作区。
          ui.notify("error", "刷新会话状态失败", "暂时无法连接管理服务，当前会话保持不变，请稍后重试");
          return false;
        }
        statusError.value = "暂时无法连接管理服务，请检查网络或稍后重试。";
        return false;
      }
    }
  }

  async function refreshStatus(force = false): Promise<boolean> {
    if (inFlightStatus && !force) return inFlightStatus.result;
    abortInFlightStatus();
    const blocking = !bootChecked.value || !authenticated.value || Boolean(statusError.value);
    if (blocking) {
      loading.value = true;
    }
    refreshing.value = true;
    const controller = new AbortController();
    const req = { controller, result: readCurrentStatus(controller.signal, !blocking) };
    inFlightStatus = req;
    try {
      return await req.result;
    } finally {
      if (inFlightStatus === req) {
        if (blocking) {
          loading.value = false;
        }
        refreshing.value = false;
        inFlightStatus = null;
      }
    }
  }

  function applyAuthenticatedToken(res: AuthTokenResponse) {
    const token = typeof res?.access_token === "string" ? res.access_token.trim() : "";
    if (!token) {
      throw new ApiError(500, "登录服务未返回有效的访问令牌，请检查反向代理或后端服务配置");
    }
    // 写入新会话前中止旧的在途状态请求，防止慢响应或瞬断回写 statusError 覆盖刚登录的工作台。
    abortInFlightStatus();
    setStoredToken(token);
    bootChecked.value = true;
    initialized.value = true;
    authenticated.value = true;
    statusError.value = "";
    loading.value = false;
    refreshing.value = false;
    sessionCount.value = Math.max(1, sessionCount.value);
    applyPublicMeta(res);
  }

  async function setup(password: string) {
    const res = await apiFetch<AuthTokenResponse>("/api/auth/setup", {
      method: "POST",
      body: { password },
      skipAuth: true
    });
    applyAuthenticatedToken(res);
  }

  async function login(password: string) {
    const res = await apiFetch<AuthTokenResponse>("/api/auth/login", {
      method: "POST",
      body: { password },
      skipAuth: true
    });
    applyAuthenticatedToken(res);
  }

  async function logout(): Promise<boolean | null> {
    const requestToken = getStoredToken();
    let confirmed = false;
    try {
      const result = await apiFetch<{ ok: boolean }>("/api/auth/logout", { method: "POST" });
      confirmed = result.ok === true;
    } catch {
      // 服务端未确认时仍结束本机的原会话，交给调用方提示用户。
    }
    const current = getStoredToken();
    if (current && current !== requestToken) return null;
    if (current) setStoredToken("");
    markSignedOut();
    return confirmed;
  }

  return {
    initialized,
    authenticated,
    loading,
    bootChecked,
    refreshing,
    statusError,
    version,
    runtimeMode,
    sessionCount,
    syncRuntimeMode,
    refreshStatus,
    setup,
    login,
    markSignedOut,
    logout
  };
});
