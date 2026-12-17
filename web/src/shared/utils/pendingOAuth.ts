import { safeLocal, safeSession } from "./safeStorage";
import type { components } from "@/shared/api/schema.generated";

type StartResult = components["schemas"]["PKCEStartOutputBody"];
export type OAuthStep = Pick<StartResult, "session_id" | "state" | "mode" | "expires_at">
  & Partial<Pick<StartResult, "auth_url" | "instructions">>;

export interface PendingOAuth {
  session: OAuthStep;
  targetId: string | null;
}

const pendingKey = "nexus_v2_pending_oauth";
const loginKey = "nexus_v2_login_marker";
export const loginChangedEvent = "nexus-login-changed";

export function clearPendingOAuth(): void {
  safeSession.removeItem(pendingKey);
}

// This random marker identifies a login locally. It grants no authenticated access.
export function currentLoginMarker(): string {
  let marker = safeLocal.getItem(loginKey);
  if (!marker) {
    marker = crypto.getRandomValues(new Uint32Array(4)).join("-");
    safeLocal.setItem(loginKey, marker);
  }
  return marker;
}

export function changeLoginMarker(): void {
  clearPendingOAuth();
  safeLocal.removeItem(loginKey);
  window.dispatchEvent(new Event(loginChangedEvent));
}

export function consentLink(raw: unknown, expectedState?: string): string | undefined {
  if (typeof raw !== "string") return;
  try {
    const input = new URL(raw);
    const endpoint = "https://accounts.google.com/o/oauth2/v2/auth";
    if (input.origin + input.pathname !== endpoint || input.username || input.password || input.hash) return;
    const query = input.searchParams;
    if (!query.get("state") || (expectedState !== undefined && query.get("state") !== expectedState) || query.get("response_type") !== "code"
      || query.get("code_challenge_method") !== "S256" || !/^[\w-]{43}$/.test(query.get("code_challenge") ?? "")
      || !query.get("client_id") || !query.get("scope") || !query.get("redirect_uri")) return;
    const redirect = new URL(query.get("redirect_uri")!);
    const isLoopback = ["127.0.0.1", "[::1]", "localhost"].includes(redirect.hostname);
    if ((redirect.protocol !== "https:" && !(redirect.protocol === "http:" && isLoopback))
      || redirect.username || redirect.password || redirect.hash
      || ["code", "state", "error", "access_token", "refresh_token", "id_token", "client_secret"].some(k => redirect.searchParams.has(k))) return;
    const clean = new URL(endpoint);
    const allowed = ["client_id", "redirect_uri", "response_type", "scope", "state", "code_challenge", "code_challenge_method", "access_type", "prompt", "include_granted_scopes"];
    for (const [key, value] of query) {
      if (key === "login_hint") continue;
      if (!allowed.includes(key) || clean.searchParams.has(key)) return;
      clean.searchParams.set(key, value);
    }
    return clean.href;
  } catch { return; }
}

export function savePendingOAuth(session: OAuthStep, targetId: string | null, login: string): void {
  const { session_id, state, mode, expires_at } = session;
  const auth_url = mode === "live" ? consentLink(session.auth_url, state) : undefined;
  safeSession.setItem(pendingKey, JSON.stringify({ session_id, state, mode, expires_at, targetId, login, auth_url }));
}

export function readPendingOAuth(): PendingOAuth | "expired" | "restart" | null {
  const raw = safeSession.getItem(pendingKey);
  if (!raw) return null;
  try {
    const draft = JSON.parse(raw);
    if (draft && draft.login === safeLocal.getItem(loginKey) && typeof draft.login === "string"
      && typeof draft.session_id === "string" && draft.session_id && typeof draft.state === "string" && draft.state
      && (draft.mode === "live" || draft.mode === "simulation")
      && (draft.targetId === null || typeof draft.targetId === "string")
      && typeof draft.expires_at === "string" && Number.isFinite(Date.parse(draft.expires_at))) {
      if (Date.parse(draft.expires_at) <= Date.now()) {
        clearPendingOAuth();
        return "expired";
      }
      const { session_id, state, mode, expires_at, targetId } = draft;
      const auth_url = mode === "live" ? consentLink(draft.auth_url, state) : undefined;
      if (mode === "simulation" || auth_url) {
        return { session: { session_id, state, mode, expires_at, auth_url }, targetId };
      }
      clearPendingOAuth();
      return "restart";
    }
  } catch { /* An incomplete or older draft cannot be resumed. */ }
  clearPendingOAuth();
  return null;
}

export type CLICommandStyle = "service" | "path";

const cliServicePath = "/[A-Za-z0-9._/+-]{1,255}";
const cliServiceCommandPattern = new RegExp(
  `^cd /opt/colab-nexus-v2 && sudo -u [a-z_][a-z0-9_-]{0,31} env COLAB_NEXUS_DATA_DIR=${cliServicePath} COLAB_NEXUS_CLI_BIN=${cliServicePath} HOME=${cliServicePath} \\./colab-nexus cli-login --environment (cli-[a-f0-9]{32})$`
);

export function cliLoginCommand(id: string): string {
  return `colab-nexus cli-login --environment ${id}`;
}

// 校验终端备用登录命令风格与安全字符集，保证草稿恢复入口与弹窗内校验口径一致。
export function cliCommandStyleOf(id: string, command: unknown): CLICommandStyle | undefined {
  if (typeof command !== "string") return undefined;
  if (command === cliLoginCommand(id)) return "path";
  const match = cliServiceCommandPattern.exec(command);
  return match && match[1] === id && !command.includes("..") ? "service" : undefined;
}

interface PendingCLIDraftMeta {
  environment_id: string;
  alias: string;
  commandStyle: CLICommandStyle;
  terminal_command?: string;
  expires_at: string;
  login: string;
  reauthorize_account_id?: string;
}

function readValidPendingCLIDraft(): PendingCLIDraftMeta | null {
  try {
    const draft = JSON.parse(safeLocal.getItem("nexus_v2_pending_cli_environment") || "null");
    if (
      !draft ||
      draft.login !== currentLoginMarker() ||
      !/^cli-[a-f0-9]{32}$/.test(draft.environment_id) ||
      typeof draft.alias !== "string" ||
      !["service", "path"].includes(draft.commandStyle) ||
      !(Date.parse(draft.expires_at) > Date.now())
    ) {
      return null;
    }
    if (draft.commandStyle === "service" && cliCommandStyleOf(draft.environment_id, draft.terminal_command) !== "service") {
      return null;
    }
    if (draft.reauthorize_account_id !== undefined && draft.reauthorize_account_id !== null && typeof draft.reauthorize_account_id !== "string") {
      return null;
    }
    return draft as PendingCLIDraftMeta;
  } catch {
    return null;
  }
}

// 仅对同一次登录中仍有效且属于新建账号的授权草稿恢复弹窗，避免把定向重授权草稿误弹成新建弹窗。
export function hasPendingCLI(): boolean {
  const draft = readValidPendingCLIDraft();
  return Boolean(draft && !(draft.reauthorize_account_id || "").trim());
}

// 读取同一次登录中尚未完成的定向重授权草稿归属账号编号。
export function pendingCLIReauthorizeAccountId(): string | null {
  const draft = readValidPendingCLIDraft();
  const id = draft?.reauthorize_account_id?.trim() || "";
  return id || null;
}

// 返回同一次登录中有效原生命令行授权草稿的唯一指纹（含归属与环境编号），用于防止页面刷新反复重弹。
export function pendingCLIDraftKey(): string | null {
  const draft = readValidPendingCLIDraft();
  if (!draft) return null;
  const targetId = (draft.reauthorize_account_id || "").trim();
  return targetId ? `reauth:${targetId}:${draft.environment_id}` : `new:${draft.environment_id}`;
}
