// 带一次性短时票据获取与指数退避自动重连的通用实时事件流（SSE）组合式钩子
import { onBeforeUnmount, ref, toValue, type MaybeRefOrGetter, type Ref } from "vue";
import { ApiError, apiFetch, resolveApiUrl } from "./client";
import type { components } from "./schema.generated";

export type StreamTicketPurpose = "racer_sse" | "workbench_ws" | (string & {});
export type StreamTicketModel = components["schemas"]["StreamTicketOutputBody"];
export type EventStreamStatus =
  | "idle"
  | "connecting"
  | "open"
  | "reconnecting"
  | "closed"
  | "error";

export interface StreamEventEnvelope<T = unknown> {
  /** 事件类型名称（默认流消息为 message） */
  event: string;
  /** 解析后的负载数据 */
  data: T;
  /** 原始文本负载 */
  raw: string;
  /** 服务端附带的事件序号 */
  lastEventId: string;
}

export interface UseEventStreamOptions<T = unknown> {
  /** 实时事件流相对接口路径，支持响应式值或返回函数 */
  url: MaybeRefOrGetter<string>;
  /** 一次性流票据用途（默认 racer_sse） */
  purpose?: StreamTicketPurpose;
  /** 是否在挂载时自动建立连接（默认 false） */
  autoConnect?: boolean;
  /** 是否自动将推送文本解析为 JSON（默认 true） */
  parseJson?: boolean;
  /** 额外监听的具名事件列表（除默认 message 外） */
  events?: string[];
  /** 最大连续重连次数（默认 8 次） */
  maxRetries?: number;
  /** 首次重连基础等待毫秒数（默认 1000 毫秒） */
  baseDelayMs?: number;
  /** 重连退避上限毫秒数（默认 30000 毫秒） */
  maxDelayMs?: number;
  /** 连接稳定存活超过该时长后再清零退避计数（默认 10000 毫秒，避免首包后断流引发 1 秒换票风暴） */
  stableResetMs?: number;
  /** 收到任意事件回调 */
  onMessage?: (envelope: StreamEventEnvelope<T>) => void;
  /** 每次换票前同步执行，供调用方记录该连接所属的会话。 */
  onTicketRequest?: () => void;
  /** 连接就绪回调 */
  onOpen?: () => void;
  /** 连接异常或重连失败回调 */
  onError?: (message: string) => void;
  /** 连接主动或终态关闭回调 */
  onClose?: () => void;
}

export interface UseEventStreamReturn<T = unknown> {
  status: Ref<EventStreamStatus>;
  retryCount: Ref<number>;
  maxRetries: number;
  lastEventId: Ref<string>;
  lastMessage: Ref<StreamEventEnvelope<T> | null>;
  errorMessage: Ref<string>;
  connect: () => Promise<void>;
  disconnect: () => void;
  reconnect: () => Promise<void>;
}

/**
 * 向后端申请一次性短时实时流票据（避免将长效会话令牌暴露在查询参数中，支持外部取消信号）
 */
export async function requestStreamTicket(
  purpose: StreamTicketPurpose = "racer_sse",
  signal?: AbortSignal
): Promise<string> {
  const res = await apiFetch<StreamTicketModel>("/api/auth/stream-ticket", {
    method: "POST",
    body: { purpose },
    signal
  });
  const ticket = typeof res.ticket === "string" ? res.ticket.trim() : "";
  if (!ticket) {
    throw new ApiError(500, "服务端未返回有效的实时流票据");
  }
  return ticket;
}

/**
 * 拼接携带一次性票据的流式连接地址（自动适配反代相对路径与加密协议）
 */
export function buildTicketStreamUrl(
  path: string,
  ticket: string,
  kind: "sse" | "ws" = "sse"
): string {
  const resolved = resolveApiUrl(path);
  const sep = resolved.includes("?") ? "&" : "?";
  const withTicket = `${resolved}${sep}ticket=${encodeURIComponent(ticket)}`;
  if (kind === "sse" || typeof window === "undefined") {
    return withTicket;
  }
  const abs = new URL(withTicket, window.location.href);
  abs.protocol = abs.protocol === "https:" ? "wss:" : "ws:";
  return abs.toString();
}

/**
 * 计算带轻微随机抖动的指数退避等待时长，避免多端同时重连冲击服务端
 */
function calcBackoffDelay(attempt: number, baseDelayMs: number, maxDelayMs: number): number {
  const exp = Math.min(maxDelayMs, baseDelayMs * Math.pow(2, Math.max(0, attempt - 1)));
  const jitter = 0.85 + Math.random() * 0.3;
  return Math.round(Math.min(maxDelayMs, exp * jitter));
}

export function useEventStream<T = unknown>(
  options: UseEventStreamOptions<T>
): UseEventStreamReturn<T> {
  const status = ref<EventStreamStatus>("idle");
  const retryCount = ref<number>(0);
  const lastEventId = ref<string>("");
  const lastMessage = ref<StreamEventEnvelope<T> | null>(null) as Ref<
    StreamEventEnvelope<T> | null
  >;
  const errorMessage = ref<string>("");

  const purpose = options.purpose ?? "racer_sse";
  const parseJson = options.parseJson ?? true;
  const maxRetries = Math.max(0, options.maxRetries ?? 8);
  const baseDelayMs = Math.max(200, options.baseDelayMs ?? 1000);
  const maxDelayMs = Math.max(baseDelayMs, options.maxDelayMs ?? 30_000);
  const stableResetMs = Math.max(0, options.stableResetMs ?? 10_000);

  type TimerHandle = ReturnType<typeof setTimeout> | number;
  let source: EventSource | null = null;
  let cursorTarget = "";
  let retryTimer: TimerHandle | null = null;
  let stableTimer: TimerHandle | null = null;
  let ticketController: AbortController | null = null;
  let manualClosed = false;
  let authExpired = false;
  let generation = 0;

  function scheduleTimer(fn: () => void, ms: number): TimerHandle | null {
    if (typeof window !== "undefined" && typeof window.setTimeout === "function") {
      return window.setTimeout(fn, ms);
    }
    if (typeof setTimeout === "function") {
      return setTimeout(fn, ms);
    }
    return null;
  }

  function cancelTimer(handle: TimerHandle | null): void {
    if (handle === null) return;
    if (typeof window !== "undefined" && typeof window.clearTimeout === "function") {
      window.clearTimeout(handle as number);
    } else if (typeof clearTimeout === "function") {
      clearTimeout(handle as ReturnType<typeof setTimeout>);
    }
  }

  function clearRetryTimer(): void {
    cancelTimer(retryTimer);
    retryTimer = null;
  }

  function clearStableTimer(): void {
    cancelTimer(stableTimer);
    stableTimer = null;
  }

  function abortTicketRequest(): void {
    ticketController?.abort();
    ticketController = null;
  }

  function closeSourceOnly(): void {
    clearStableTimer();
    if (source) {
      source.close();
      source = null;
    }
  }

  function handleIncoming(eventName: string, ev: MessageEvent<string>): void {
    const raw = typeof ev.data === "string" ? ev.data : "";
    let parsed: unknown = raw;
    if (parseJson && raw) {
      try {
        parsed = JSON.parse(raw);
      } catch {
        parsed = raw;
      }
    }
    if (ev.lastEventId) {
      lastEventId.value = ev.lastEventId;
    }
    const envelope: StreamEventEnvelope<T> = {
      event: eventName,
      data: parsed as T,
      raw,
      lastEventId: ev.lastEventId || lastEventId.value
    };
    lastMessage.value = envelope;
    options.onMessage?.(envelope);
  }

  function scheduleReconnect(currentGen: number, reason: string): void {
    if (manualClosed || currentGen !== generation) return;
    // 浏览器已离线时暂停盲耗重试配额，静候 online 事件自动复活
    if (typeof navigator !== "undefined" && !navigator.onLine) {
      clearRetryTimer();
      status.value = "reconnecting";
      errorMessage.value = "当前浏览器已离线，网络恢复后将自动续连实时流";
      return;
    }
    if (retryCount.value >= maxRetries) {
      status.value = "error";
      errorMessage.value = reason || "实时事件流连接中断，已达最大重连次数";
      options.onError?.(errorMessage.value);
      return;
    }
    retryCount.value += 1;
    status.value = "reconnecting";
    errorMessage.value = reason;
    const delay = calcBackoffDelay(retryCount.value, baseDelayMs, maxDelayMs);
    clearRetryTimer();
    retryTimer = scheduleTimer(() => {
      retryTimer = null;
      if (!manualClosed && currentGen === generation) {
        void openConnection(currentGen);
      }
    }, delay);
  }

  function handleWindowOffline(): void {
    if (manualClosed || !["open", "connecting", "reconnecting"].includes(status.value)) return;
    generation += 1;
    clearRetryTimer();
    abortTicketRequest();
    closeSourceOnly();
    status.value = "reconnecting";
    errorMessage.value = "当前浏览器已离线，网络恢复后将自动续连实时流";
  }

  function handleWindowOnline(): void {
    if (manualClosed || authExpired || (status.value !== "reconnecting" && status.value !== "error")) return;
    clearRetryTimer();
    abortTicketRequest();
    retryCount.value = 0;
    errorMessage.value = "";
    generation += 1;
    void openConnection(generation);
  }

  async function openConnection(currentGen: number): Promise<void> {
    closeSourceOnly();
    abortTicketRequest();
    const targetPath = (toValue(options.url) || "").trim();
    if (!targetPath) {
      status.value = "error";
      errorMessage.value = "实时流接口路径为空，无法建立连接";
      options.onError?.(errorMessage.value);
      return;
    }

    status.value = retryCount.value > 0 ? "reconnecting" : "connecting";
    const controller = typeof AbortController !== "undefined" ? new AbortController() : null;
    ticketController = controller;
    let ticket: string;
    try {
      options.onTicketRequest?.();
      ticket = await requestStreamTicket(purpose, controller?.signal);
    } catch (err) {
      if (ticketController === controller) ticketController = null;
      if (manualClosed || currentGen !== generation || controller?.signal.aborted) return;
      if (err instanceof ApiError && err.status === 401) {
        authExpired = true;
        status.value = "error";
        errorMessage.value = "登录会话已失效，请重新登录后再连接实时流";
        options.onError?.(errorMessage.value);
        return;
      }
      const msg = err instanceof Error ? err.message : "获取实时流一次性票据失败";
      scheduleReconnect(currentGen, msg);
      return;
    }
    if (ticketController === controller) ticketController = null;

    if (manualClosed || currentGen !== generation) return;

    // 换票必须新建 EventSource，浏览器不会把上一连接的 Last-Event-ID 一并传给它。
    // 更换模式或订阅地址时，游标只能由新流重新建立。
    if (targetPath !== cursorTarget) {
      lastEventId.value = "";
      cursorTarget = targetPath;
    }
    const cursor = lastEventId.value;
    const canResume = purpose === "racer_sse" && /^[1-9]\d{0,18}$/.test(cursor)
      && !/[?&]last_event_id=/.test(targetPath);
    const path = canResume
      ? `${targetPath}${targetPath.includes("?") ? "&" : "?"}last_event_id=${cursor}`
      : targetPath;
    const streamUrl = buildTicketStreamUrl(path, ticket, "sse");
    const es = new EventSource(streamUrl);
    source = es;

    es.onopen = () => {
      if (currentGen !== generation) return;
      errorMessage.value = "";
      status.value = "open";
      // 仅当连接稳定存活超过稳定窗口后再归零退避计数，避免首包后立即断流引发无限 1 秒换票风暴。
      clearStableTimer();
      if (stableResetMs === 0) {
        retryCount.value = 0;
      } else {
        stableTimer = scheduleTimer(() => {
          stableTimer = null;
          if (!manualClosed && currentGen === generation && status.value === "open") {
            retryCount.value = 0;
          }
        }, stableResetMs);
      }
      options.onOpen?.();
    };

    es.onmessage = (ev: MessageEvent<string>) => {
      if (currentGen !== generation) return;
      handleIncoming("message", ev);
    };

    for (const evtName of options.events ?? []) {
      const cleanName = evtName.trim();
      if (!cleanName || cleanName === "message") continue;
      es.addEventListener(cleanName, (ev) => {
        if (currentGen !== generation) return;
        handleIncoming(cleanName, ev as MessageEvent<string>);
      });
    }

    es.onerror = () => {
      if (manualClosed || currentGen !== generation) return;
      closeSourceOnly();
      scheduleReconnect(currentGen, "实时事件流连接波动，正在按退避策略自动重连");
    };
  }

  async function connect(): Promise<void> {
    manualClosed = false;
    authExpired = false;
    clearRetryTimer();
    abortTicketRequest();
    generation += 1;
    retryCount.value = 0;
    errorMessage.value = "";
    await openConnection(generation);
  }

  function disconnect(): void {
    manualClosed = true;
    generation += 1;
    clearRetryTimer();
    abortTicketRequest();
    closeSourceOnly();
    if (status.value !== "closed") {
      status.value = "closed";
      options.onClose?.();
    }
  }

  async function reconnect(): Promise<void> {
    disconnect();
    await connect();
  }

  if (typeof window !== "undefined") {
    window.addEventListener("offline", handleWindowOffline);
    window.addEventListener("online", handleWindowOnline);
  }

  if (options.autoConnect) {
    void connect();
  }

  onBeforeUnmount(() => {
    manualClosed = true;
    generation += 1;
    clearRetryTimer();
    abortTicketRequest();
    closeSourceOnly();
    if (typeof window !== "undefined") {
      window.removeEventListener("offline", handleWindowOffline);
      window.removeEventListener("online", handleWindowOnline);
    }
  });

  return {
    status,
    retryCount,
    maxRetries,
    lastEventId,
    lastMessage,
    errorMessage,
    connect,
    disconnect,
    reconnect
  };
}
