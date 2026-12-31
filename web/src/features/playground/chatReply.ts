export const CHAT_MAX_TOKENS_MIN = 1;
export const CHAT_MAX_TOKENS_MAX = 131072;

export type MaxTokensValidationResult =
  | { ok: true; value: number | undefined }
  | { ok: false; error: string };

/**
 * 严格校验最大输出词元数（max_tokens）：
 * - 留空（"" / null / undefined）：合法，返回 undefined（遵循模型默认、不截断）
 * - 合法值：必须为 [min, max] 区间内的纯正整数（绝不静默 Math.round 小数）
 * - 超上限、小于最小值、负数、小数、科学计数法或非有限值：一律拒绝并给出清晰简体中文提示
 */
export function validateMaxTokensInput(
  raw: string | number | null | undefined,
  options: { min?: number; max?: number } = {}
): MaxTokensValidationResult {
  const min = options.min ?? CHAT_MAX_TOKENS_MIN;
  const max = options.max ?? CHAT_MAX_TOKENS_MAX;

  if (raw === null || raw === undefined) {
    return { ok: true, value: undefined };
  }
  const text = String(raw).trim();
  if (!text) {
    return { ok: true, value: undefined };
  }

  const parsed = Number(text);
  if (!Number.isFinite(parsed)) {
    return {
      ok: false,
      error: `最大输出词元数须为 ${min} ~ ${max} 之间的正整数，留空则不截断输出。`
    };
  }
  if (!Number.isInteger(parsed) || text.includes(".") || !/^[+-]?\d+$/.test(text)) {
    return {
      ok: false,
      error: `最大输出词元数须为正整数（不支持小数），范围 ${min} ~ ${max}，留空则不截断输出。`
    };
  }
  if (parsed < min) {
    return {
      ok: false,
      error: `最大输出词元数须为 ${min} ~ ${max} 之间的正整数，留空则不截断输出。`
    };
  }
  if (parsed > max) {
    return {
      ok: false,
      error: `最大输出词元数不能超过 ${max}（当前输入 ${parsed}），请调低数值或留空遵循默认。`
    };
  }
  return { ok: true, value: parsed };
}

interface ToolCallEntry {
  id: string;
  name: string;
  argumentsText: string;
}

export interface ChatMessage {
  id: string;
  role: "user" | "assistant";
  content: string;
  modelName?: string;
  reasoning?: string;
  reasoningOpen?: boolean;
  userToggledReasoning?: boolean;
  isThinking?: boolean;
  interrupted?: boolean;
  thinkingMs?: number;
  toolCalls?: ToolCallEntry[];
  toolCallsOpen?: boolean;
  firstEventMs?: number;
  firstTokenMs?: number;
  latencyMs?: number;
}

interface RawToolCallDelta {
  index?: number;
  id?: string;
  function?: {
    name?: string;
    arguments?: string;
  };
}

interface RawChatChunk {
  error?: string | { message?: string; detail?: string; type?: string };
  choices?: Array<{
    finish_reason?: string | null;
    delta?: {
      content?: string;
      reasoning_content?: string;
      reasoning?: string;
      tool_calls?: RawToolCallDelta[];
    };
    message?: {
      content?: string;
      reasoning_content?: string;
      reasoning?: string;
      tool_calls?: RawToolCallDelta[];
    };
  }>;
}

interface ThinkStreamState {
  finishReceived?: boolean;
  insideThink: boolean;
  pending: string;
  thinkStartedAt: number;
  thinkEnded: boolean;
  lastEventType?: string;
  lastRawError?: string;
}

const OPEN_THINK_TAG = "<think>";
const CLOSE_THINK_TAG = "</think>";
const MAX_TOOL_CALL_SLOTS = 64;
const HEARTBEAT_PAYLOAD_RE = /^(?:ping|pong|keep-?alive|heartbeat|ok)$/i;

function extractChunkError(chunk: RawChatChunk): string | null {
  if (!chunk.error) return null;
  if (typeof chunk.error === "string") return chunk.error;
  return chunk.error.message || chunk.error.detail || "上游推理流返回未知错误";
}

// 严格校验工具调用槽位索引（有限非负整数且小于上限），省略索引时优先按编号复用或追加至末尾槽位。
export function mergeToolCalls(target: ChatMessage, deltas: RawToolCallDelta[] | undefined): void {
  if (!Array.isArray(deltas) || deltas.length === 0) return;
  for (const tc of deltas) {
    if (!tc || typeof tc !== "object") continue;
    const existing = target.toolCalls ?? [];
    let idx: number;
    if (tc.index !== undefined && tc.index !== null) {
      if (!Number.isInteger(tc.index) || tc.index < 0 || tc.index >= MAX_TOOL_CALL_SLOTS) {
        continue;
      }
      idx = tc.index;
    } else {
      const cleanId = typeof tc.id === "string" ? tc.id.trim() : "";
      const byId = cleanId ? existing.findIndex((item) => item.id === cleanId) : -1;
      if (byId !== -1) {
        idx = byId;
      } else if (cleanId) {
        if (existing.length >= MAX_TOOL_CALL_SLOTS) continue;
        idx = existing.length;
      } else {
        idx = existing.length > 0 ? existing.length - 1 : 0;
      }
    }
    if (!target.toolCalls) {
      target.toolCalls = [];
      target.toolCallsOpen = true;
    }
    while (target.toolCalls.length <= idx) {
      target.toolCalls.push({ id: `call-${target.toolCalls.length + 1}`, name: "", argumentsText: "" });
    }
    const slot = target.toolCalls[idx];
    if (typeof tc.id === "string" && tc.id.trim()) slot.id = tc.id.trim();
    if (typeof tc.function?.name === "string" && tc.function.name) slot.name += tc.function.name;
    if (typeof tc.function?.arguments === "string" && tc.function.arguments) slot.argumentsText += tc.function.arguments;
  }
}

function trailingTagPrefixLen(buf: string, tag: string): number {
  const lower = buf.toLowerCase();
  const maxCheck = Math.min(buf.length, tag.length - 1);
  for (let len = maxCheck; len > 0; len -= 1) {
    if (lower.endsWith(tag.slice(0, len))) return len;
  }
  return 0;
}

function appendReasoningChunk(msg: ChatMessage, text: string, started: number, state: ThinkStreamState): void {
  if (!text) return;
  if (msg.firstEventMs === undefined && text.trim().length > 0) {
    msg.firstEventMs = Math.round(performance.now() - started);
  }
  if (!state.thinkStartedAt) {
    state.thinkStartedAt = performance.now();
  }
  msg.isThinking = true;
  msg.reasoning = (msg.reasoning || "") + text;
}

function appendVisibleContent(msg: ChatMessage, text: string, started: number, state: ThinkStreamState): void {
  if (!text) return;
  const hasVisibleText = text.trim().length > 0;
  if (hasVisibleText) {
    const elapsed = Math.round(performance.now() - started);
    if (msg.firstEventMs === undefined) {
      msg.firstEventMs = elapsed;
    }
    if (msg.firstTokenMs === undefined) {
      msg.firstTokenMs = elapsed;
    }
  }
  if (hasVisibleText && msg.reasoning && msg.isThinking) {
    msg.isThinking = false;
    if (state.thinkStartedAt && !state.thinkEnded) {
      msg.thinkingMs = Math.max(100, Math.round(performance.now() - state.thinkStartedAt));
      state.thinkEnded = true;
    }
    if (!msg.userToggledReasoning) {
      msg.reasoningOpen = false;
    }
  }
  msg.content += text;
}

function feedContentWithThinkTags(
  msg: ChatMessage,
  incoming: string,
  started: number,
  state: ThinkStreamState
): void {
  if (!incoming) return;
  let buf = state.pending + incoming;
  state.pending = "";

  while (buf.length > 0) {
    if (!state.insideThink) {
      const openIdx = buf.toLowerCase().indexOf(OPEN_THINK_TAG);
      if (openIdx !== -1) {
        const before = buf.slice(0, openIdx);
        if (before) appendVisibleContent(msg, before, started, state);
        state.insideThink = true;
        if (!state.thinkStartedAt) state.thinkStartedAt = performance.now();
        msg.isThinking = true;
        buf = buf.slice(openIdx + OPEN_THINK_TAG.length);
        continue;
      }
      const keep = trailingTagPrefixLen(buf, OPEN_THINK_TAG);
      if (keep > 0) {
        const safe = buf.slice(0, buf.length - keep);
        if (safe) appendVisibleContent(msg, safe, started, state);
        state.pending = buf.slice(buf.length - keep);
      } else {
        appendVisibleContent(msg, buf, started, state);
      }
      break;
    } else {
      const closeIdx = buf.toLowerCase().indexOf(CLOSE_THINK_TAG);
      if (closeIdx !== -1) {
        const thought = buf.slice(0, closeIdx);
        if (thought) appendReasoningChunk(msg, thought, started, state);
        state.insideThink = false;
        msg.isThinking = false;
        if (state.thinkStartedAt && !state.thinkEnded) {
          msg.thinkingMs = Math.max(100, Math.round(performance.now() - state.thinkStartedAt));
          state.thinkEnded = true;
        }
        if (!msg.userToggledReasoning) {
          msg.reasoningOpen = false;
        }
        buf = buf.slice(closeIdx + CLOSE_THINK_TAG.length);
        continue;
      }
      const keep = trailingTagPrefixLen(buf, CLOSE_THINK_TAG);
      if (keep > 0) {
        const safe = buf.slice(0, buf.length - keep);
        if (safe) appendReasoningChunk(msg, safe, started, state);
        state.pending = buf.slice(buf.length - keep);
      } else {
        appendReasoningChunk(msg, buf, started, state);
      }
      break;
    }
  }
}

function flushThinkStream(msg: ChatMessage, started: number, state: ThinkStreamState): void {
  if (state.pending) {
    if (state.insideThink) {
      appendReasoningChunk(msg, state.pending, started, state);
    } else {
      appendVisibleContent(msg, state.pending, started, state);
    }
    state.pending = "";
  }
  msg.isThinking = false;
  if (state.thinkStartedAt && !state.thinkEnded) {
    msg.thinkingMs = Math.max(100, Math.round(performance.now() - state.thinkStartedAt));
    state.thinkEnded = true;
  }
}

function processSseLine(
  rawLine: string,
  assistantMsg: ChatMessage,
  started: number,
  state: ThinkStreamState,
  onProgress: () => void
): boolean {
  const line = rawLine.trim();
  if (!line) {
    state.lastEventType = undefined;
    return false;
  }
  if (line.startsWith("event:")) {
    state.lastEventType = line.slice(6).trim().toLowerCase();
    return false;
  }
  if (!line.startsWith("data:")) return false;
  const payload = line.slice(5).trim();
  if (!payload || payload === "[DONE]") return payload === "[DONE]";
  let chunk: RawChatChunk;
  try {
    chunk = JSON.parse(payload) as RawChatChunk;
  } catch {
    if (state.lastEventType === "error" || !HEARTBEAT_PAYLOAD_RE.test(payload)) {
      state.lastRawError = payload.slice(0, 300);
    }
    return false;
  }
  const errMsg = extractChunkError(chunk);
  if (errMsg) {
    throw new Error(errMsg);
  }
  if (state.lastEventType === "error") {
    const record = chunk as Record<string, unknown>;
    const detail =
      (typeof record.message === "string" && record.message.trim()) ||
      (typeof record.detail === "string" && record.detail.trim()) ||
      payload.slice(0, 300);
    throw new Error(detail);
  }
  if (chunk.choices?.[0]?.finish_reason?.trim()) state.finishReceived = true;
  const delta = chunk.choices?.[0]?.delta;
  const rDelta = delta?.reasoning_content || delta?.reasoning || "";
  if (rDelta) {
    appendReasoningChunk(assistantMsg, rDelta, started, state);
  }
  if (delta?.content) {
    feedContentWithThinkTags(assistantMsg, delta.content, started, state);
  }
  if (delta?.tool_calls) {
    if (assistantMsg.firstEventMs === undefined && delta.tool_calls.length > 0) {
      assistantMsg.firstEventMs = Math.round(performance.now() - started);
    }
    mergeToolCalls(assistantMsg, delta.tool_calls);
  }
  onProgress();
  return false;
}

// 只处理单次请求的协议与消息状态，滚动、取消和归档由调用方控制。
export async function readChatReply(
  res: Response,
  assistantMsg: ChatMessage,
  started: number,
  onProgress: () => void,
  signal?: AbortSignal
): Promise<void> {
  const thinkState: ThinkStreamState = {
    insideThink: false,
    pending: "",
    thinkStartedAt: 0,
    thinkEnded: false
  };
  const onAbort = () => {
    flushThinkStream(assistantMsg, started, thinkState);
  };
  if (signal) {
    if (signal.aborted) onAbort();
    else signal.addEventListener("abort", onAbort, { once: true });
  }
  try {
    const contentType = (res.headers.get("content-type") || "").toLowerCase();
    if (contentType.includes("application/json")) {
      const json = (await res.json()) as RawChatChunk;
      const errMsg = extractChunkError(json);
      if (errMsg) throw new Error(errMsg);
      const msg = json.choices?.[0]?.message;
      const rText = msg?.reasoning_content || msg?.reasoning || "";
      if (rText) appendReasoningChunk(assistantMsg, rText, started, thinkState);
      if (msg?.content) feedContentWithThinkTags(assistantMsg, msg.content, started, thinkState);
      if (msg?.tool_calls) {
        if (assistantMsg.firstEventMs === undefined && msg.tool_calls.length > 0) {
          assistantMsg.firstEventMs = Math.round(performance.now() - started);
        }
        mergeToolCalls(assistantMsg, msg.tool_calls);
      }
      flushThinkStream(assistantMsg, started, thinkState);
      onProgress();
    } else if (res.body) {
      const reader = res.body.getReader();
      const decoder = new TextDecoder("utf-8");
      let buffer = "";
      let finished = false;
      let readerClosed = false;
      try {
        while (!finished) {
          const { done, value } = await reader.read();
          if (done) {
            readerClosed = true;
            break;
          }
          buffer += decoder.decode(value, { stream: true });
          const lines = buffer.split(/\r?\n/);
          buffer = lines.pop() ?? "";
          for (const rawLine of lines) {
            if (processSseLine(rawLine, assistantMsg, started, thinkState, onProgress)) {
              finished = true;
              break;
            }
          }
          onProgress();
        }
        buffer += decoder.decode();
        if (!finished && buffer.trim()) {
          for (const tailLine of buffer.split(/\r?\n/)) {
            if (processSseLine(tailLine, assistantMsg, started, thinkState, onProgress)) {
              finished = true;
              break;
            }
          }
        }
        if (!finished && !thinkState.finishReceived) {
          if (thinkState.lastRawError) {
            throw new Error(`流式回复异常中断：${thinkState.lastRawError}`);
          }
          throw new Error("流式回复提前结束。请重试。");
        }
        flushThinkStream(assistantMsg, started, thinkState);
        onProgress();
      } finally {
        if (!readerClosed) {
          void reader.cancel().catch(() => {});
        }
        try {
          reader.releaseLock();
        } catch {
          // 读取锁已释放时忽略
        }
      }
    }
  } catch (err) {
    flushThinkStream(assistantMsg, started, thinkState);
    throw err;
  } finally {
    signal?.removeEventListener("abort", onAbort);
  }
}
