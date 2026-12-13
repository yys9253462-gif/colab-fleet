// 管理员会话状态仓（对接后端 /api/auth/* 强类型契约，支持挂载前预取去重与登录响应同步消费零冗余往返）
import { defineStore } from "pinia";
import { ref } from "vue";
import { apiFetch, getStoredToken, onUnauthorized, setStoredToken } from "../api/client";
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
  const loading = ref<boolean>(true);
  const statusError = ref("");
  const version = ref<string>("");
  const runtimeMode = ref<"live" | "simulation">("live");
  const sessionCount = ref<number>(0);

  let inFlightStatus: { controller: AbortController; result: Promise<boolean> } | null = null;

  function applyPublicMeta(meta?: { mode?: string; site_title?: string; version?: string }) {
    if (!meta) return;
    if (meta.mode === "simulation" || meta.mode === "live") {
      runtimeMode.value = meta.mode;
    }
    if (typeof meta.site_title === "string" && meta.site_title.trim()) {
      ui.applySystemSettings({ siteTitle: meta.site_title });
    }
    if (typeof meta.version === "string" && meta.version.trim()) {
      version.value = meta.version.trim();
    }
  }

  function markSignedOut() {
    // 退出已由当前浏览器确认，不再等待先前发出的状态请求。
    inFlightStatus?.controller.abort();
    inFlightStatus = null;
    loading.value = false;
    authenticated.value = false;
    sessionCount.value = 0;
    statusError.value = "";
  }

  onUnauthorized(() => {
    setStoredToken("");
    markSignedOut();
  });

  async function readCurrentStatus(signal: AbortSignal): Promise<boolean> {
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
        statusError.value = "暂时无法连接管理服务，请检查网络或稍后重试。";
        return false;
      }
    }
  }

  async function refreshStatus(force = false): Promise<boolean> {
    if (inFlightStatus && !force) return inFlightStatus.result;
    inFlightStatus?.controller.abort();
    loading.value = true;
    const controller = new AbortController();
    const req = { controller, result: readCurrentStatus(controller.signal) };
    inFlightStatus = req;
    try {
      return await req.result;
    } finally {
      if (inFlightStatus === req) {
        loading.value = false;
        inFlightStatus = null;
      }
    }
  }

  async function setup(password: string) {
    const res = await apiFetch<AuthTokenResponse>("/api/auth/setup", {
      method: "POST",
      body: { password },
      skipAuth: true
    });
    setStoredToken(res.access_token);
    initialized.value = true;
    authenticated.value = true;
    statusError.value = "";
    loading.value = false;
    sessionCount.value = Math.max(1, sessionCount.value);
    applyPublicMeta(res);
  }

  async function login(password: string) {
    const res = await apiFetch<AuthTokenResponse>("/api/auth/login", {
      method: "POST",
      body: { password },
      skipAuth: true
    });
    setStoredToken(res.access_token);
    initialized.value = true;
    authenticated.value = true;
    statusError.value = "";
    loading.value = false;
    sessionCount.value = Math.max(1, sessionCount.value);
    applyPublicMeta(res);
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
    statusError,
    version,
    runtimeMode,
    sessionCount,
    refreshStatus,
    setup,
    login,
    markSignedOut,
    logout
  };
});
