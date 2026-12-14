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
}

const OPEN_THINK_TAG = "<think>";
const CLOSE_THINK_TAG = "</think>";

function extractChunkError(chunk: RawChatChunk): string | null {
  if (!chunk.error) return null;
  if (typeof chunk.error === "string") return chunk.error;
  return chunk.error.message || chunk.error.detail || "上游推理流返回未知错误";
}

function mergeToolCalls(target: ChatMessage, deltas: RawToolCallDelta[] | undefined): void {
  if (!Array.isArray(deltas) || deltas.length === 0) return;
  if (!target.toolCalls) {
    target.toolCalls = [];
    target.toolCallsOpen = true;
  }
  for (const tc of deltas) {
    const idx = typeof tc.index === "number" && tc.index >= 0 ? tc.index : target.toolCalls.length;
    while (target.toolCalls.length <= idx) {
      target.toolCalls.push({ id: `call-${target.toolCalls.length + 1}`, name: "", argumentsText: "" });
    }
    const slot = target.toolCalls[idx];
    if (tc.id) slot.id = tc.id;
    if (tc.function?.name) slot.name += tc.function.name;
    if (tc.function?.arguments) slot.argumentsText += tc.function.arguments;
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

function appendReasoningChunk(msg: ChatMessage, text: string, state: ThinkStreamState): void {
  if (!text) return;
  if (!state.thinkStartedAt) {
    state.thinkStartedAt = performance.now();
  }
  msg.isThinking = true;
  msg.reasoning = (msg.reasoning || "") + text;
}

function appendVisibleContent(msg: ChatMessage, text: string, started: number, state: ThinkStreamState): void {
  if (!text) return;
  if (msg.firstTokenMs === undefined && text.trim().length > 0) {
    msg.firstTokenMs = Math.round(performance.now() - started);
  }
  if (msg.reasoning && msg.isThinking) {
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
        if (thought) appendReasoningChunk(msg, thought, state);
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
        if (safe) appendReasoningChunk(msg, safe, state);
        state.pending = buf.slice(buf.length - keep);
      } else {
        appendReasoningChunk(msg, buf, state);
      }
      break;
    }
  }
}

function flushThinkStream(msg: ChatMessage, started: number, state: ThinkStreamState): void {
  if (state.pending) {
    if (state.insideThink) {
      appendReasoningChunk(msg, state.pending, state);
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
  if (!line.startsWith("data:")) return false;
  const payload = line.slice(5).trim();
  if (!payload || payload === "[DONE]") return payload === "[DONE]";
  let chunk: RawChatChunk;
  try {
    chunk = JSON.parse(payload) as RawChatChunk;
  } catch {
    return false;
  }
  const errMsg = extractChunkError(chunk);
  if (errMsg) {
    throw new Error(errMsg);
  }
  if (chunk.choices?.[0]?.finish_reason?.trim()) state.finishReceived = true;
  const delta = chunk.choices?.[0]?.delta;
  const rDelta = delta?.reasoning_content || delta?.reasoning || "";
  if (rDelta) {
    appendReasoningChunk(assistantMsg, rDelta, state);
  }
  if (delta?.content) {
    feedContentWithThinkTags(assistantMsg, delta.content, started, state);
  }
  if (delta?.tool_calls) {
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
  onProgress: () => void
): Promise<void> {
  const thinkState: ThinkStreamState = {
    insideThink: false,
    pending: "",
    thinkStartedAt: 0,
    thinkEnded: false
  };
  try {
    const contentType = res.headers.get("content-type") || "";
    if (contentType.includes("application/json")) {
      const json = (await res.json()) as RawChatChunk;
      const errMsg = extractChunkError(json);
      if (errMsg) throw new Error(errMsg);
      const msg = json.choices?.[0]?.message;
      const rText = msg?.reasoning_content || msg?.reasoning || "";
      if (rText) appendReasoningChunk(assistantMsg, rText, thinkState);
      if (msg?.content) feedContentWithThinkTags(assistantMsg, msg.content, started, thinkState);
      if (msg?.tool_calls) mergeToolCalls(assistantMsg, msg.tool_calls);
      flushThinkStream(assistantMsg, started, thinkState);
      onProgress();
    } else if (res.body) {
      const reader = res.body.getReader();
      const decoder = new TextDecoder("utf-8");
      let buffer = "";
      let finished = false;
      while (!finished) {
        const { done, value } = await reader.read();
        if (done) break;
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
      if (finished) void reader.cancel().catch(() => {});
      if (!finished && !thinkState.finishReceived) throw new Error("流式回复提前结束。请重试。");
      flushThinkStream(assistantMsg, started, thinkState);
      onProgress();
    }
  } catch (err) {
    flushThinkStream(assistantMsg, started, thinkState);
    throw err;
  }
}
