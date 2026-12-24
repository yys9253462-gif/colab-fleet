// 强类型接口请求客户端（自动携带会话令牌、兼容反代相对路径与全量中文人话错误翻译）
import {
  extractValidationErrors,
  translateHttpError,
  translateNetworkError
} from "@/shared/utils/friendlyErrors";
import { changeLoginMarker, clearPendingOAuth, loginChangedEvent } from "@/shared/utils/pendingOAuth";
import { safeLocal } from "@/shared/utils/safeStorage";

const TOKEN_STORAGE_KEY = "nexus_v2_admin_token";

function isLocalStorageEvent(event: StorageEvent): boolean {
  try {
    return event.storageArea === window.localStorage;
  } catch {
    return false;
  }
}

export function onStoredSessionChange(notify: (hasSession: boolean) => void) {
  const handleStorage = (event: StorageEvent) => {
    if (!isLocalStorageEvent(event) || (event.key !== TOKEN_STORAGE_KEY && event.key !== null)) return;
    // 跨标签页真实存储变化优先于进程内配额回退缓存，避免旧令牌劫持登出同步。
    if (event.key === null) safeLocal.clearMemory();
    else safeLocal.invalidateMemoryKey(TOKEN_STORAGE_KEY);
    clearPendingOAuth();
    window.dispatchEvent(new Event(loginChangedEvent));
    // 连续退出、重新登录时，早到的事件可能已经过时。
    const hasToken = Boolean(getStoredToken());
    if (hasToken) emptyTokenUnauthorizedNotified = false;
    notify(hasToken);
  };
  window.addEventListener("storage", handleStorage);
  return () => window.removeEventListener("storage", handleStorage);
}

let unauthorizedHook: (() => void) | null = null;
let emptyTokenUnauthorizedNotified = false;

export function getStoredToken(): string {
  return safeLocal.getItem(TOKEN_STORAGE_KEY) || "";
}

export function setStoredToken(token: string): void {
  const current = getStoredToken();
  if (token !== current) changeLoginMarker();
  if (token) {
    safeLocal.setItem(TOKEN_STORAGE_KEY, token);
    emptyTokenUnauthorizedNotified = false;
  } else {
    safeLocal.removeItem(TOKEN_STORAGE_KEY);
  }
}

export function onUnauthorized(cb: () => void): void {
  unauthorizedHook = cb;
  emptyTokenUnauthorizedNotified = false;
}

export function handleUnauthorizedResponse(status: number, requestToken: string): void {
  if (status !== 401 || requestToken !== getStoredToken()) return;
  if (!requestToken) {
    if (emptyTokenUnauthorizedNotified) return;
    emptyTokenUnauthorizedNotified = true;
  }
  unauthorizedHook?.();
}

export class ApiError extends Error {
  status: number;
  detail: string;
  fieldErrors: string[];
  retryAfterSeconds?: number;

  constructor(
    status: number,
    detail: string,
    fieldErrors: string[] = [],
    retryAfterSeconds?: number
  ) {
    super(detail);
    this.name = "ApiError";
    this.status = status;
    this.detail = detail;
    this.fieldErrors = fieldErrors;
    this.retryAfterSeconds = retryAfterSeconds;
  }
}

function parseRetryAfterSeconds(
  headerVal: string | null,
  parsed: Record<string, unknown> | null
): number | undefined {
  if (headerVal) {
    const trimmed = headerVal.trim();
    const numeric = Number(trimmed);
    if (Number.isFinite(numeric) && numeric > 0) {
      return Math.ceil(numeric);
    }
    const targetMs = Date.parse(trimmed);
    if (Number.isFinite(targetMs)) {
      const diffSec = Math.ceil((targetMs - Date.now()) / 1000);
      if (diffSec > 0) return diffSec;
    }
  }
  if (parsed) {
    const rawBody = parsed.retry_after_seconds ?? parsed.retry_after;
    const numeric = typeof rawBody === "number" ? rawBody : Number(rawBody);
    if (Number.isFinite(numeric) && numeric > 0) {
      return Math.ceil(numeric);
    }
  }
  return undefined;
}

export function resolveApiUrl(path: string): string {
  const clean = path.startsWith("/") ? path.slice(1) : path;
  return `./${clean}`;
}

const DEFAULT_REQUEST_TIMEOUT_MS = 120_000;
// 远端执行、部署、重配、同步、扫描、抢卡、导入等后端本身可能运行数分钟（工作台命令最长 600 秒），给足 15 分钟。
const LONG_REQUEST_TIMEOUT_MS = 15 * 60_000;
const LONG_REQUEST_PATH_RE = /\/(exec|deploy|reconfigure|sync|sync-all|scan-orphans|allocate|import|restore|racer\/tasks|cli|oauth|whoami|terminal|files|upload|v1\/)/i;

// 切回标签时这些共享查询会同时重查。HTTP/1.1 下给路由脚本、弹窗和用户操作留出连接。
const sharedReads = new Set([
  "/api/settings", "/api/settings/onboarding", "/api/system/updates", "/api/accounts",
  "/api/pool/nodes", "/api/recipes/deployments", "/api/proxies/overview"
]);
interface WaitingReadEntry {
  signal?: AbortSignal;
  resume: () => void;
  cancel: () => void;
}
const waitingReads = new Set<WaitingReadEntry>();
let reading = 0;

function releaseReadNow() {
  while (waitingReads.size > 0) {
    const next = waitingReads.values().next().value as WaitingReadEntry;
    if (next.signal?.aborted) {
      next.cancel();
      continue;
    }
    next.resume();
    return;
  }
  reading = Math.max(0, reading - 1);
}

function releaseRead(deferWake = false) {
  if (waitingReads.size === 0) {
    reading = Math.max(0, reading - 1);
    return;
  }
  if (deferWake) {
    // 当前请求因超时退出时，让同批次已到期的超时定时器先触发中止出队，避免向已到期等待者发放无用 fetch。
    setTimeout(releaseReadNow, 0);
    return;
  }
  releaseReadNow();
}

function reserveRead(signal?: AbortSignal) {
  if (reading < 4) {
    reading++;
    return Promise.resolve(releaseRead);
  }
  return new Promise<typeof releaseRead>((resolve, reject) => {
    const entry: WaitingReadEntry = {
      signal,
      cancel() {
        waitingReads.delete(entry);
        signal?.removeEventListener("abort", entry.cancel);
        reject(signal?.reason ?? createAbortError("请求已取消"));
      },
      resume() {
        waitingReads.delete(entry);
        signal?.removeEventListener("abort", entry.cancel);
        resolve(releaseRead);
      }
    };
    if (signal?.aborted) return entry.cancel();
    waitingReads.add(entry);
    signal?.addEventListener("abort", entry.cancel, { once: true });
  });
}

function isAbortError(err: unknown): boolean {
  if (!err || typeof err !== "object") return false;
  return "name" in err && (err as { name?: unknown }).name === "AbortError";
}

function createAbortError(message = "请求已取消"): Error {
  if (typeof DOMException !== "undefined") {
    return new DOMException(message, "AbortError");
  }
  const err = new Error(message);
  err.name = "AbortError";
  return err;
}

export async function apiFetch<T>(
  path: string,
  options: {
    method?: string;
    body?: unknown;
    skipAuth?: boolean;
    /** 设备倒计时以当前响应的服务端时间为准，不需要暴露其余响应头。 */
    onServerDate?: (time: number) => void;
    signal?: AbortSignal;
    /** 请求超时毫秒数，默认 120 秒；传 0 关闭（长耗时操作自行传入 signal 控制）。 */
    timeoutMs?: number;
  } = {}
): Promise<T> {
  const headers: Record<string, string> = {
    Accept: "application/json"
  };
  if (options.body !== undefined) {
    headers["Content-Type"] = "application/json";
  }
  const requestToken = options.skipAuth ? "" : getStoredToken();
  const sessionChanged = () => !options.skipAuth && requestToken !== getStoredToken();
  if (requestToken) {
    headers.Authorization = `Bearer ${requestToken}`;
  }

  // 默认超时：后端或网络挂起时，弹窗的 busy 状态会让关闭按钮失效，没有超时用户只能刷新页面。
  const timeoutMs =
    options.timeoutMs ?? (LONG_REQUEST_PATH_RE.test(path) ? LONG_REQUEST_TIMEOUT_MS : DEFAULT_REQUEST_TIMEOUT_MS);
  const deadlineAt = timeoutMs > 0 ? Date.now() + timeoutMs : 0;
  const externalSignal = options.signal;
  let signal: AbortSignal | undefined = externalSignal;
  let timeoutTimer: ReturnType<typeof setTimeout> | undefined;
  let detachExternalAbort: (() => void) | undefined;
  let timedOut = false;

  // 使用 AbortController + 定时器组合外部取消与超时，兼容无 AbortSignal.any 环境并精确区分超时与主动取消。
  if (timeoutMs > 0 && typeof AbortController !== "undefined") {
    const controller = new AbortController();
    if (externalSignal) {
      if (externalSignal.aborted) {
        controller.abort(externalSignal.reason);
      } else {
        const forwardAbort = () => controller.abort(externalSignal.reason);
        externalSignal.addEventListener("abort", forwardAbort, { once: true });
        detachExternalAbort = () => externalSignal.removeEventListener("abort", forwardAbort);
      }
    }
    timeoutTimer = setTimeout(() => {
      timedOut = true;
      const timeoutReason =
        typeof DOMException !== "undefined" ? new DOMException("请求超时", "TimeoutError") : new Error("Request timeout");
      controller.abort(timeoutReason);
    }, timeoutMs);
    signal = controller.signal;
  }

  let res: Response;
  let rawText: string;
  let release: ((deferWake?: boolean) => void) | undefined;
  try {
    if ((!options.method || options.method.toUpperCase() === "GET") && sharedReads.has(path.split("?", 1)[0])) {
      release = await reserveRead(signal);
      if (signal?.aborted) {
        throw signal.reason ?? createAbortError("请求已取消");
      }
      if (deadlineAt > 0 && Date.now() >= deadlineAt) {
        timedOut = true;
        throw new Error("Request timeout");
      }
      if (!options.skipAuth && requestToken !== getStoredToken()) {
        throw createAbortError("会话已切换");
      }
    }
    res = await fetch(resolveApiUrl(path), {
      method: options.method || "GET",
      headers,
      body: options.body !== undefined ? JSON.stringify(options.body) : undefined,
      signal
    });
    if (sessionChanged()) throw createAbortError("会话已切换");
    if (!options.skipAuth && res.status === 401) {
      // 登出钩子会同步清空令牌。已经确认属于当前会话的拒绝仍须让实时流和终端停止重连。
      handleUnauthorizedResponse(res.status, requestToken);
      throw new ApiError(401, translateHttpError(401, null));
    }
    rawText = await res.text();
    if (sessionChanged()) throw createAbortError("会话已切换");
    if (res.ok && options.onServerDate) {
      const serverDate = Date.parse(res.headers.get("Date") ?? "");
      if (Number.isFinite(serverDate)) options.onServerDate(serverDate);
    }
  } catch (err) {
    if (err instanceof ApiError) throw err;
    if (sessionChanged()) throw createAbortError("会话已切换");
    // 保留非超时的主动取消 / 会话切换 AbortError 语义，供查询框架与组件卸载路径正确识别。
    if (!timedOut && (externalSignal?.aborted || isAbortError(err))) {
      throw isAbortError(err) ? err : createAbortError();
    }
    if (timedOut) {
      const timeoutErr =
        typeof DOMException !== "undefined" ? new DOMException("请求超时", "TimeoutError") : new Error("Request timeout");
      throw new ApiError(0, translateNetworkError(timeoutErr));
    }
    throw new ApiError(0, translateNetworkError(err));
  } finally {
    if (timeoutTimer !== undefined) clearTimeout(timeoutTimer);
    detachExternalAbort?.();
    release?.(timedOut);
  }

  let parsed: Record<string, unknown> | null = null;
  if (rawText) {
    try {
      parsed = JSON.parse(rawText) as Record<string, unknown>;
    } catch {
      parsed = null;
    }
  }

  if (!res.ok) {
    const fieldErrors = extractValidationErrors(parsed);
    const detail = translateHttpError(res.status, parsed, rawText, path);
    const retryAfterSeconds = parseRetryAfterSeconds(res.headers.get("Retry-After"), parsed);
    throw new ApiError(res.status, detail, fieldErrors, retryAfterSeconds);
  }

  // 非 204/205/HEAD 成功响应若正文非空但无法解析为 JSON（例如反代误返 200 HTML 首页），一律显式报错，拒绝静默返回空对象。
  if (parsed === null && res.status !== 204 && res.status !== 205 && options.method?.toUpperCase() !== "HEAD") {
    const trimmed = rawText.trim();
    const mediaType = res.headers.get("Content-Type")?.split(";")[0].trim().toLowerCase();
    if (trimmed !== "" && trimmed !== "null") {
      if (mediaType === "text/html" || /^<!doctype\s+html|^<html\b/i.test(trimmed)) {
        throw new ApiError(res.status, "接口返回了网页内容而非数据，请检查反向代理路径或后端服务配置");
      }
      throw new ApiError(res.status, "服务返回的数据不完整或格式有误，请检查反向代理或后端服务后重试");
    }
    if ((mediaType === "application/json" || mediaType?.endsWith("+json")) && trimmed === "") {
      throw new ApiError(res.status, "服务返回的数据不完整或格式有误，请重试");
    }
  }

  // 管理面非只读请求通常返回 JSON 操作回执。空壳 2xx 不能被当成写入成功；
  // 明确无内容的 HTTP 204/205 仍兼容。高风险调用还须验证回执字段与目标。
  const method = (options.method || "GET").toUpperCase();
  if (path.startsWith("/api/") && !["GET", "HEAD", "OPTIONS"].includes(method) &&
      res.status !== 204 && res.status !== 205 &&
      (!parsed || typeof parsed !== "object" || Array.isArray(parsed) || Object.keys(parsed).length === 0)) {
    throw new ApiError(res.status, "接口未返回有效操作回执，执行结果尚未确认，请刷新状态后核对");
  }
  return (parsed ?? {}) as T;
}
