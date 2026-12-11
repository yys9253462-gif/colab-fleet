<script setup lang="ts">
// 对话流式试验场面板（旗舰 2×2 空态示范提问卡、5 套人设高亮、单条编辑重发与删除、清空二次确认、无密钥秒签与可读导出）
import { computed, nextTick, onBeforeUnmount, onMounted, reactive, ref, watch } from "vue";
import {
  ArrowDown,
  Check,
  ChevronDown,
  ChevronRight,
  ChevronUp,
  ClipboardCopy,
  Download,
  Edit3,
  KeyRound,
  RefreshCw,
  RotateCcw,
  Send,
  SlidersHorizontal,
  Sparkles,
  Square,
  Trash2,
  Wrench,
  X
} from "lucide-vue-next";
import { resolveApiUrl } from "@/shared/api/client";
import { useUiStore } from "@/shared/stores/uiStore";
import { copyToClipboard } from "@/shared/utils/format";
import { translateHttpError, translateNetworkError } from "@/shared/utils/friendlyErrors";
import CopyButton from "@/shared/components/CopyButton.vue";
import ConfirmActionModal from "@/shared/components/ConfirmActionModal.vue";
import ChatMarkdownView from "./ChatMarkdownView.vue";
import { buildReadableDownloadName } from "./downloadName";

interface ToolCallEntry {
  id: string;
  name: string;
  argumentsText: string;
}

interface ChatMessage {
  id: string;
  role: "user" | "assistant";
  content: string;
  modelName?: string;
  reasoning?: string;
  reasoningOpen?: boolean;
  userToggledReasoning?: boolean;
  isThinking?: boolean;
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
  insideThink: boolean;
  pending: string;
  thinkStartedAt: number;
  thinkEnded: boolean;
}

const OPEN_THINK_TAG = "<think>";
const CLOSE_THINK_TAG = "</think>";

const ROLE_PRESETS = [
  { key: "default", label: "通用助手", prompt: "" },
  { key: "architect", label: "代码专家", prompt: "你是资深全栈与系统架构师，回答简洁准确，直接给出可运行代码与边界说明。" },
  { key: "reasoning", label: "逻辑推理", prompt: "你是严谨的数学与逻辑推理专家，先拆解条件再逐步推导，最后给出清晰结论。" },
  { key: "translator", label: "翻译润色", prompt: "你是专业中英技术翻译与文案润色专家，保留专有名词准确度，输出自然流畅的简体中文。" },
  { key: "concise", label: "精简总结", prompt: "请用极简结构化要点回答问题，直击核心结论，杜绝客套话。" }
] as const;

const QUICK_PROMPTS = [
  { label: "连通性自检", desc: "快速验证远端显卡推理通路与延迟", text: "你好，请用一句话介绍自己，并确认当前远端推理服务运行正常。" },
  { label: "显存监控脚本", desc: "测试 Python 代码块高亮与一键复制", text: "用 Python 写一段极简脚本打印当前 PyTorch CUDA 显卡名与显存占用，附中文注释。" },
  { label: "深度思考逻辑题", desc: "实测思考链折叠与逻辑推导准确度", text: "一个水池有进水管 3 小时注满、出水管 6 小时排空，同时打开几小时注满？请简明分步作答。" },
  { label: "显卡对比表格", desc: "检验结构化表格排版与技术归纳", text: "请用 Markdown 表格对比 NVIDIA T4、L4、A100-40G 与 G4-96G 在显存、精度支持与适用模型规模上的差异。" }
] as const;

const props = defineProps<{
  model: string;
  apiKey: string;
  issuingKey?: boolean;
  nodeId?: string;
  prefillPrompt?: { id: number; text: string; params?: Record<string, unknown> } | null;
}>();

const emit = defineEmits<{
  (e: "archive", payload: { prompt: string; outputText: string; params: Record<string, unknown> }): void;
  (e: "request-quick-key"): void;
}>();

const ui = useUiStore();
const messages = ref<ChatMessage[]>([]);
const inputText = ref("");
const systemPrompt = ref("");
// 默认中性留空，不向网关强传 temperature / top_p / max_tokens，确保在线模型热调生效且绝不截断思考链
const temperatureInput = ref("");
const topPInput = ref("");
const maxTokensInput = ref("");
const streaming = ref(false);
const errorText = ref("");
const missingKeyError = ref(false);
const clearConfirmOpen = ref(false);
const editingMsgId = ref<string | null>(null);
const editingDraft = ref("");
const copiedAll = ref(false);
const listEl = ref<HTMLElement | null>(null);
const inputEl = ref<HTMLTextAreaElement | null>(null);
const userNearBottom = ref(true);

let abortCtrl: AbortController | null = null;
let scrollRafId: number | null = null;
let copyAllTimer: number | null = null;

const hasCustomParams = computed(() =>
  Boolean(temperatureInput.value.trim() || topPInput.value.trim() || maxTokensInput.value.trim())
);
const activePresetKey = computed(() => {
  const cur = systemPrompt.value.trim();
  const matched = ROLE_PRESETS.find((p) => p.prompt === cur);
  return matched ? matched.key : "";
});
const inputCharCount = computed(() => inputText.value.length);

function estimateTextTokens(text: string): number {
  if (!text) return 0;
  let cjk = 0;
  let other = 0;
  for (let i = 0; i < text.length; i += 1) {
    const code = text.charCodeAt(i);
    if (code >= 0x4e00 && code <= 0x9fff) cjk += 1;
    else other += 1;
  }
  return Math.ceil(cjk / 1.5 + other / 3.8);
}

const contextStats = computed(() => {
  const turns = messages.value.filter((m) => m.role === "user").length;
  let chars = systemPrompt.value.trim().length + inputText.value.trim().length;
  let tokens =
    (systemPrompt.value.trim() ? estimateTextTokens(systemPrompt.value.trim()) + 4 : 0) +
    (inputText.value.trim() ? estimateTextTokens(inputText.value.trim()) : 0);
  for (const m of messages.value) {
    const body = `${m.content || ""}${m.reasoning || ""}`;
    chars += body.length;
    tokens += estimateTextTokens(body) + 4;
  }
  const tokenLabel = tokens >= 1000 ? `${(tokens / 1000).toFixed(1)}k` : String(tokens);
  return { turns, chars, tokens, tokenLabel };
});

watch(
  () => props.prefillPrompt?.id,
  () => {
    const p = props.prefillPrompt;
    if (!p) return;
    if (p.text) {
      inputText.value = p.text;
      void nextTick(() => inputEl.value?.focus());
    }
    if (p.params) {
      temperatureInput.value = p.params.temperature !== undefined ? String(p.params.temperature) : "";
      topPInput.value = p.params.top_p !== undefined ? String(p.params.top_p) : "";
      maxTokensInput.value = p.params.max_tokens !== undefined ? String(p.params.max_tokens) : "";
    }
  },
  { immediate: true }
);

watch(
  () => props.apiKey,
  (val) => {
    if (val.trim() && missingKeyError.value) {
      missingKeyError.value = false;
      errorText.value = "";
    }
  }
);

function resetNeutralParams(): void {
  temperatureInput.value = "";
  topPInput.value = "";
  maxTokensInput.value = "";
}

function handleListScroll(): void {
  const el = listEl.value;
  if (!el) return;
  userNearBottom.value = el.scrollHeight - el.scrollTop - el.clientHeight <= 48;
}

function scheduleScrollToBottom(force = false): void {
  if (!force && !userNearBottom.value) return;
  if (force) userNearBottom.value = true;
  if (scrollRafId !== null) return;
  scrollRafId = window.requestAnimationFrame(() => {
    scrollRafId = null;
    if (listEl.value && (force || userNearBottom.value)) {
      listEl.value.scrollTop = listEl.value.scrollHeight;
    }
  });
}

function jumpToBottom(): void {
  userNearBottom.value = true;
  void nextTick(() => {
    if (listEl.value) {
      listEl.value.scrollTo({ top: listEl.value.scrollHeight, behavior: "smooth" });
    }
  });
}

function stopStreaming(): void {
  if (abortCtrl) {
    abortCtrl.abort();
    abortCtrl = null;
  }
  streaming.value = false;
  void nextTick(() => inputEl.value?.focus());
}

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

function formatToolArgs(raw: string): string {
  const trimmed = raw.trim();
  if (!trimmed) return "{}";
  try {
    return JSON.stringify(JSON.parse(trimmed), null, 2);
  } catch {
    return trimmed;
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

function toggleReasoning(msg: ChatMessage): void {
  msg.userToggledReasoning = true;
  msg.reasoningOpen = !msg.reasoningOpen;
}

function processSseLine(
  rawLine: string,
  assistantMsg: ChatMessage,
  started: number,
  state: ThinkStreamState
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
  scheduleScrollToBottom(false);
  return false;
}

async function sendMessage(overrideText?: string, skipPushUser = false): Promise<void> {
  const prompt = (overrideText ?? inputText.value).trim();
  if (!prompt || streaming.value) return;
  missingKeyError.value = false;
  if (!props.model.trim()) {
    errorText.value = "请先在上方选择或输入目标在线模型标识";
    return;
  }
  if (!props.apiKey.trim()) {
    missingKeyError.value = true;
    errorText.value = "当前尚未配置统一网关接口密钥，点击右侧按钮即可一键签发临时会话密钥。";
    return;
  }

  const parsedTemp = temperatureInput.value.trim() === "" ? undefined : Number(temperatureInput.value);
  if (parsedTemp !== undefined && (!Number.isFinite(parsedTemp) || parsedTemp < 0 || parsedTemp > 2)) {
    errorText.value = "采样温度须在 0 ~ 2 之间，留空则跟随在线模型热调默认。";
    return;
  }
  const parsedTopP = topPInput.value.trim() === "" ? undefined : Number(topPInput.value);
  if (parsedTopP !== undefined && (!Number.isFinite(parsedTopP) || parsedTopP <= 0 || parsedTopP > 1)) {
    errorText.value = "核采样（Top-P）须在 0 ~ 1 之间（不含 0），留空则跟随在线模型热调默认。";
    return;
  }
  const parsedMaxTokens = maxTokensInput.value.trim() === "" ? undefined : Math.round(Number(maxTokensInput.value));
  if (parsedMaxTokens !== undefined && (!Number.isFinite(parsedMaxTokens) || parsedMaxTokens < 1)) {
    errorText.value = "最大输出词元数须为正整数，留空则不截断输出。";
    return;
  }

  errorText.value = "";
  editingMsgId.value = null;
  if (overrideText === undefined) inputText.value = "";

  if (!skipPushUser) {
    const userMsg: ChatMessage = {
      id: `u-${Date.now()}`,
      role: "user",
      content: prompt
    };
    messages.value.push(userMsg);
  }

  // 使用 reactive 包裹助手消息气泡，确保流式循环中修改 content/reasoning/toolCalls 实时驱动 Vue 3 逐帧吐字与跟底
  const assistantMsg = reactive<ChatMessage>({
    id: `a-${Date.now() + 1}`,
    role: "assistant",
    content: "",
    modelName: props.model.trim() || undefined,
    reasoning: "",
    reasoningOpen: true,
    userToggledReasoning: false,
    isThinking: false
  });
  messages.value.push(assistantMsg);
  scheduleScrollToBottom(true);

  const reqMessages: Array<{ role: string; content: string }> = [];
  if (systemPrompt.value.trim()) {
    reqMessages.push({ role: "system", content: systemPrompt.value.trim() });
  }
  for (const m of messages.value.slice(0, -1)) {
    reqMessages.push({ role: m.role, content: m.content });
  }

  const reqBody: Record<string, unknown> = {
    model: props.model.trim(),
    messages: reqMessages,
    stream: true
  };
  if (parsedTemp !== undefined) reqBody.temperature = parsedTemp;
  if (parsedTopP !== undefined) reqBody.top_p = parsedTopP;
  if (parsedMaxTokens !== undefined) reqBody.max_tokens = parsedMaxTokens;

  const myCtrl = new AbortController();
  abortCtrl = myCtrl;
  streaming.value = true;
  const started = performance.now();
  const thinkState: ThinkStreamState = {
    insideThink: false,
    pending: "",
    thinkStartedAt: 0,
    thinkEnded: false
  };

  try {
    const res = await fetch(resolveApiUrl("/v1/chat/completions"), {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        Authorization: `Bearer ${props.apiKey.trim()}`
      },
      body: JSON.stringify(reqBody),
      signal: myCtrl.signal
    });

    if (!res.ok) {
      const errBody = await res.text();
      let parsed: Record<string, unknown> | null = null;
      try {
        parsed = JSON.parse(errBody) as Record<string, unknown>;
      } catch {
        parsed = null;
      }
      throw new Error(translateHttpError(res.status, parsed, errBody));
    }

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
      scheduleScrollToBottom(false);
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
          if (processSseLine(rawLine, assistantMsg, started, thinkState)) {
            finished = true;
            break;
          }
        }
        // 每批流式分片解码后经浏览器重绘帧节流平滑跟底（用户手动上翻 >48px 时立即松手不抢滚动条）
        scheduleScrollToBottom(false);
      }
      buffer += decoder.decode();
      if (!finished && buffer.trim()) {
        for (const tailLine of buffer.split(/\r?\n/)) {
          if (processSseLine(tailLine, assistantMsg, started, thinkState)) {
            finished = true;
            break;
          }
        }
      }
      if (!finished) throw new Error("流式回复提前结束。请重试。");
      flushThinkStream(assistantMsg, started, thinkState);
      scheduleScrollToBottom(false);
    }

    assistantMsg.latencyMs = Math.round(performance.now() - started);
    if (assistantMsg.content || (assistantMsg.toolCalls?.length ?? 0) > 0) {
      emit("archive", {
        prompt,
        outputText: (assistantMsg.content || "[触发工具调用]").slice(0, 2000),
        params: {
          ...(parsedTemp !== undefined ? { temperature: parsedTemp } : {}),
          ...(parsedTopP !== undefined ? { top_p: parsedTopP } : {}),
          ...(parsedMaxTokens !== undefined ? { max_tokens: parsedMaxTokens } : {})
        }
      });
    }
  } catch (err) {
    flushThinkStream(assistantMsg, started, thinkState);
    if (err instanceof DOMException && err.name === "AbortError") {
      ui.notify("info", "已手动停止流式生成");
    } else {
      errorText.value = translateNetworkError(err);
      if (!assistantMsg.content && !assistantMsg.reasoning && !(assistantMsg.toolCalls?.length)) {
        messages.value = messages.value.filter((m) => m.id !== assistantMsg.id);
      }
    }
  } finally {
    // 用户停止后立刻发出新消息时，旧请求的 finally 才结算；只清理本次请求自己的控制器，避免清掉新请求的状态。
    if (abortCtrl === myCtrl) {
      streaming.value = false;
      abortCtrl = null;
    }
    scheduleScrollToBottom(false);
  }
}

function regenerateLastAssistant(): void {
  if (streaming.value || messages.value.length < 2) return;
  const last = messages.value[messages.value.length - 1];
  const prev = messages.value[messages.value.length - 2];
  if (last.role !== "assistant" || prev.role !== "user") return;
  messages.value.pop();
  void sendMessage(prev.content, true);
}

function startEditUserMessage(msg: ChatMessage): void {
  if (streaming.value) return;
  editingMsgId.value = msg.id;
  editingDraft.value = msg.content;
  void nextTick(() => {
    const editor = listEl.value?.querySelector<HTMLTextAreaElement>('textarea[data-chat-inline-edit="true"]');
    editor?.focus();
  });
}

function cancelEditUserMessage(): void {
  editingMsgId.value = null;
  editingDraft.value = "";
  void nextTick(() => inputEl.value?.focus());
}

function commitEditAndResend(index: number): void {
  const nextText = editingDraft.value.trim();
  if (!nextText || streaming.value) return;
  messages.value = messages.value.slice(0, index + 1);
  messages.value[index].content = nextText;
  editingMsgId.value = null;
  editingDraft.value = "";
  void sendMessage(nextText, true);
}

function removeSingleMessage(id: string): void {
  if (streaming.value) return;
  messages.value = messages.value.filter((m) => m.id !== id);
  if (editingMsgId.value === id) editingMsgId.value = null;
}

function confirmClearConversation(): void {
  messages.value = [];
  errorText.value = "";
  missingKeyError.value = false;
  editingMsgId.value = null;
  clearConfirmOpen.value = false;
  ui.notify("info", "已清空当前试验场对话记录");
  void nextTick(() => inputEl.value?.focus());
}

function formatSpeedHint(msg: ChatMessage): string {
  const totalChars = (msg.content?.length || 0) + (msg.reasoning?.length || 0);
  if (!msg.latencyMs || msg.latencyMs < 200 || totalChars < 8) return "";
  const rate = Math.round(totalChars / (msg.latencyMs / 1000));
  return rate > 0 ? `约 ${rate} 字/秒` : "";
}

function buildConversationMarkdown(): string {
  const lines: string[] = [
    `# 星穹统一网关对话记录`,
    ``,
    `- 当前模型：\`${props.model || "未指定"}\``,
    `- 导出时间：${new Date().toLocaleString("zh-CN")}`,
    systemPrompt.value.trim() ? `- 系统指令：${systemPrompt.value.trim()}` : "",
    ``,
    `---`,
    ``
  ].filter(Boolean);

  for (const m of messages.value) {
    if (m.role === "user") {
      lines.push("## 用户");
    } else {
      const metaParts = [
        m.modelName ? `模型：${m.modelName}` : "",
        m.latencyMs ? `耗时 ${(m.latencyMs / 1000).toFixed(2)} 秒` : ""
      ].filter(Boolean);
      lines.push(`## 助手${metaParts.length > 0 ? `（${metaParts.join(" · ")}）` : ""}`);
    }
    lines.push("");
    if (m.reasoning) {
      lines.push("<details><summary>深度思考过程</summary>", "", m.reasoning, "", "</details>", "");
    }
    if (m.toolCalls?.length) {
      lines.push("### 工具调用", "");
      for (const tc of m.toolCalls) {
        lines.push(`- **${tc.name || "未命名工具"}** (\`${tc.id}\`)`, "```json", formatToolArgs(tc.argumentsText), "```", "");
      }
    }
    if (m.content) {
      lines.push(m.content, "");
    }
  }
  return lines.join("\n");
}

async function copyAllMarkdown(): Promise<void> {
  if (messages.value.length === 0) {
    ui.notify("info", "当前对话为空，暂无可复制内容");
    return;
  }
  const ok = await copyToClipboard(buildConversationMarkdown());
  if (ok) {
    copiedAll.value = true;
    if (copyAllTimer !== null) window.clearTimeout(copyAllTimer);
    copyAllTimer = window.setTimeout(() => {
      copiedAll.value = false;
      copyAllTimer = null;
    }, 1600);
    ui.notify("success", "已复制整段对话 Markdown 到剪贴板");
  } else {
    ui.notify("error", "浏览器剪贴板受限，请改用「导出记录」下载文件");
  }
}

function exportMarkdown(): void {
  if (messages.value.length === 0) {
    ui.notify("info", "当前对话为空，暂无可导出内容");
    return;
  }
  const firstPrompt = messages.value.find((m) => m.role === "user")?.content || "";
  const blob = new Blob([buildConversationMarkdown()], { type: "text/markdown;charset=utf-8" });
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = buildReadableDownloadName("星穹对话", props.model, firstPrompt, "md");
  document.body.appendChild(a);
  a.click();
  a.remove();
  window.setTimeout(() => URL.revokeObjectURL(url), 1000);
  ui.notify("success", "已导出当前对话为 Markdown 文件");
}

function handleEnter(ev: KeyboardEvent): void {
  if (ev.isComposing || ev.keyCode === 229 || ev.shiftKey) return;
  ev.preventDefault();
  void sendMessage();
}

const mobileParamsOpen = ref(false);

function handleChatGlobalKeydown(ev: KeyboardEvent): void {
  if (typeof document !== "undefined" && document.querySelector('[role="dialog"]')) return;
  // 流式生成期间按 Escape 一键中止，并回位至聊天输入框
  if (ev.key === "Escape" && streaming.value && !editingMsgId.value) {
    ev.preventDefault();
    stopStreaming();
    return;
  }
  // 极客快捷热键 Alt+I 或 Ctrl+Shift+L：从左侧参数/系统指令框直跳右侧聊天输入框
  const isAltI = ev.altKey && !ev.ctrlKey && !ev.metaKey && ev.key.toLowerCase() === "i";
  const isCtrlShiftL = (ev.ctrlKey || ev.metaKey) && ev.shiftKey && !ev.altKey && ev.key.toLowerCase() === "l";
  if (isAltI || isCtrlShiftL) {
    ev.preventDefault();
    inputEl.value?.focus();
  }
}

onMounted(() => {
  window.addEventListener("keydown", handleChatGlobalKeydown);
});

onBeforeUnmount(() => {
  window.removeEventListener("keydown", handleChatGlobalKeydown);
  stopStreaming();
  if (scrollRafId !== null) {
    window.cancelAnimationFrame(scrollRafId);
    scrollRafId = null;
  }
  if (copyAllTimer !== null) {
    window.clearTimeout(copyAllTimer);
    copyAllTimer = null;
  }
});
</script>

<template>
  <div class="grid grid-cols-1 gap-3 lg:grid-cols-12">
    <!-- 左侧采样参数与人设预设：移动端/竖屏平板收拢为顶部可展开单行胶囊（释放首屏），桌面端 lg: 常驻左栏零回退 -->
    <div class="nexus-card order-1 flex flex-col justify-between rounded-2xl text-xs lg:order-1 lg:col-span-4 lg:max-h-[calc(100dvh-195px)] lg:overflow-y-auto lg:p-3.5">
      <!-- 移动端单行可展开摘要条 -->
      <button
        type="button"
        class="flex min-h-[42px] w-full items-center justify-between gap-2 px-3.5 py-2.5 text-left lg:hidden"
        @click="mobileParamsOpen = !mobileParamsOpen"
      >
        <div class="flex min-w-0 items-center gap-2">
          <SlidersHorizontal class="h-3.5 w-3.5 shrink-0 text-sky-500" />
          <span class="font-semibold text-nexus-text">采样参数与人设</span>
          <span
            class="truncate rounded-full px-2 py-0.5 text-[10px] font-medium"
            :class="
              hasCustomParams
                ? 'bg-sky-500/15 text-sky-700 dark:text-sky-300'
                : 'bg-emerald-500/12 text-emerald-700 dark:text-emerald-300'
            "
          >
            {{ hasCustomParams ? "已自定义参数" : "跟随在线热调" }}
          </span>
        </div>
        <span class="inline-flex shrink-0 items-center gap-1 text-[11px] text-nexus-muted">
          {{ mobileParamsOpen ? "收起" : "展开调节" }}
          <ChevronUp v-if="mobileParamsOpen" class="h-3.5 w-3.5" />
          <ChevronDown v-else class="h-3.5 w-3.5" />
        </span>
      </button>

      <div
        class="space-y-3"
        :class="mobileParamsOpen ? 'border-t border-nexus-border p-3.5 lg:border-0 lg:p-0' : 'hidden lg:block'"
      >
        <div class="flex items-center justify-between gap-2">
          <span class="hidden font-semibold text-nexus-text lg:inline">采样参数与人设预设</span>
          <span class="text-[11px] text-nexus-muted lg:hidden">参数微调</span>
          <button
            v-if="hasCustomParams"
            type="button"
            class="inline-flex min-h-[32px] items-center gap-1 rounded-md border border-nexus-border bg-nexus-elevated px-2.5 py-1 text-[11px] text-nexus-muted hover:text-nexus-text sm:min-h-0 sm:px-2 sm:py-0.5 sm:text-[10px]"
            @click="resetNeutralParams"
          >
            <RotateCcw class="h-2.5 w-2.5" />
            恢复中性默认
          </button>
          <span v-else class="rounded-full bg-emerald-500/12 px-2 py-0.5 text-[10px] font-medium text-emerald-700 dark:text-emerald-300">
            跟随在线模型热调
          </span>
        </div>

        <div class="grid grid-cols-1 gap-2 sm:grid-cols-3">
          <label class="block space-y-1">
            <span class="text-[11px] text-nexus-muted">温度（0~2）</span>
            <input
              v-model="temperatureInput"
              type="number"
              step="0.05"
              min="0"
              max="2"
              placeholder="跟热调"
              class="nexus-input py-1.5 font-mono tabular-nums"
            />
          </label>
          <label class="block space-y-1">
            <span class="text-[11px] text-nexus-muted">核采样 Top-P</span>
            <input
              v-model="topPInput"
              type="number"
              step="0.05"
              min="0.05"
              max="1"
              placeholder="跟热调"
              class="nexus-input py-1.5 font-mono tabular-nums"
            />
          </label>
          <label class="block space-y-1">
            <span class="text-[11px] text-nexus-muted">最大输出</span>
            <input
              v-model="maxTokensInput"
              type="number"
              min="1"
              max="131072"
              placeholder="不截断"
              class="nexus-input py-1.5 font-mono tabular-nums"
            />
          </label>
        </div>

        <div class="space-y-1.5">
          <span class="block text-[11px] text-nexus-muted">系统指令（人设快捷切换）</span>
          <div class="flex flex-wrap gap-1.5">
            <button
              v-for="p in ROLE_PRESETS"
              :key="p.key"
              type="button"
              class="min-h-[34px] rounded-lg border px-2.5 py-1 text-[11px] font-medium transition sm:min-h-0 sm:px-2"
              :class="
                activePresetKey === p.key
                  ? 'border-sky-500/55 bg-sky-500/15 text-sky-600 dark:text-sky-300'
                  : 'border-nexus-border bg-nexus-elevated text-nexus-text hover:border-sky-500/40'
              "
              @click="systemPrompt = p.prompt"
            >
              {{ p.label }}
            </button>
          </div>
          <textarea
            v-model="systemPrompt"
            rows="2"
            placeholder="选填：自定义系统角色指令..."
            class="nexus-input resize-none py-1.5"
          />
        </div>

        <div class="space-y-1.5 border-t border-nexus-border pt-2.5">
          <span class="block text-[11px] text-nexus-muted">小白快捷测通提示词</span>
          <button
            v-for="qp in QUICK_PROMPTS.slice(0, 3)"
            :key="qp.label"
            type="button"
            :disabled="streaming"
            class="block w-full rounded-xl border border-nexus-border bg-nexus-elevated px-2.5 py-2 text-left transition hover:border-sky-500/40 disabled:opacity-50"
            @click="void sendMessage(qp.text)"
          >
            <div class="font-medium text-sky-600 dark:text-sky-400">{{ qp.label }} →</div>
            <div class="mt-0.5 line-clamp-1 text-[11px] text-nexus-muted">{{ qp.text }}</div>
          </button>
        </div>
      </div>
    </div>

    <!-- 右侧流式对话气泡区（手机端首屏直接入屏、桌面端动态锁高确保「发送」按钮 100% 露出） -->
    <div class="nexus-card relative order-2 flex h-[calc(100dvh-290px)] min-h-[380px] flex-col rounded-2xl sm:h-[480px] lg:order-2 lg:col-span-8 lg:h-[calc(100dvh-195px)] lg:min-h-[340px] lg:max-h-[640px]">
      <div class="flex flex-wrap items-center justify-between gap-2 border-b border-nexus-border px-4 py-2 text-xs">
        <div class="flex min-w-0 items-center gap-2">
          <span class="truncate font-mono font-semibold text-nexus-text">{{ model || "未选择对话模型" }}</span>
          <span
            v-if="messages.length > 0 || contextStats.chars > 0"
            :title="`启发式上下文估算（共 ${contextStats.chars} 字），仅供参考，助您预判是否接近上下文窗口上限`"
            class="shrink-0 rounded-full border border-nexus-border bg-nexus-elevated px-2 py-0.5 font-mono text-[10px] tabular-nums text-nexus-muted"
          >
            {{ contextStats.turns }} 轮 · 约 {{ contextStats.tokenLabel }} 词元
          </span>
        </div>
        <div class="flex shrink-0 items-center gap-1.5">
          <button
            type="button"
            :disabled="messages.length === 0"
            title="一键复制整段对话为 Markdown 到剪贴板"
            class="inline-flex items-center gap-1 rounded-lg border px-2 py-1 text-[11px] transition disabled:opacity-40"
            :class="
              copiedAll
                ? 'border-emerald-500/45 bg-emerald-500/12 text-emerald-700 dark:text-emerald-300'
                : 'border-nexus-border bg-nexus-elevated text-nexus-muted hover:border-sky-500/40 hover:text-nexus-text'
            "
            @click="void copyAllMarkdown()"
          >
            <Check v-if="copiedAll" class="h-3 w-3 text-emerald-500" />
            <ClipboardCopy v-else class="h-3 w-3 text-sky-500" />
            {{ copiedAll ? "已复制" : "复制全文" }}
          </button>
          <button
            type="button"
            :disabled="messages.length === 0"
            class="inline-flex items-center gap-1 rounded-lg border border-nexus-border bg-nexus-elevated px-2 py-1 text-[11px] text-nexus-muted hover:border-sky-500/40 hover:text-nexus-text disabled:opacity-40"
            @click="exportMarkdown"
          >
            <Download class="h-3 w-3 text-sky-500" />
            导出记录
          </button>
          <button
            type="button"
            :disabled="messages.length === 0 || streaming"
            class="inline-flex items-center gap-1 rounded-lg px-2 py-1 text-[11px] text-nexus-muted hover:bg-nexus-elevated hover:text-rose-500 disabled:opacity-40"
            @click="clearConfirmOpen = true"
          >
            <Trash2 class="h-3.5 w-3.5" />
            清空
          </button>
        </div>
      </div>

      <div
        ref="listEl"
        class="relative min-h-0 flex-1 space-y-3 overflow-y-auto p-3.5 text-xs"
        @scroll="handleListScroll"
      >
        <!-- 旗舰对话空态：自适应竖直居中，125% 矮屏滚动不裁顶 -->
        <div v-if="messages.length === 0" class="my-auto flex min-h-full flex-col items-center justify-center py-3 text-center">
          <div class="flex h-10 w-10 items-center justify-center rounded-2xl border border-sky-500/30 bg-sky-500/10">
            <Sparkles class="h-5 w-5 text-sky-500" />
          </div>
          <p class="mt-2 text-sm font-semibold text-nexus-text">星穹统一大模型实时流式试验场</p>
          <p class="mt-0.5 text-[11px] text-nexus-muted">
            点击下方示范卡片一键直发测试，或在底部输入任意问题
          </p>
          <div class="mt-4 grid w-full max-w-xl grid-cols-1 gap-2 text-left sm:grid-cols-2">
            <button
              v-for="qp in QUICK_PROMPTS"
              :key="qp.label"
              type="button"
              :disabled="streaming"
              class="group rounded-xl border border-nexus-border bg-nexus-elevated/70 p-2.5 shadow-sm transition hover:-translate-y-0.5 hover:border-sky-500/45 hover:bg-nexus-elevated disabled:opacity-50"
              @click="void sendMessage(qp.text)"
            >
              <div class="flex items-center justify-between gap-1 text-xs font-semibold text-nexus-text group-hover:text-sky-600 dark:group-hover:text-sky-400">
                <span class="inline-flex items-center gap-1.5">
                  <span class="h-1.5 w-1.5 rounded-full bg-sky-500/80 transition group-hover:scale-125" aria-hidden="true" />
                  {{ qp.label }}
                </span>
                <span class="text-[10px] text-sky-500">直发 →</span>
              </div>
              <p class="mt-0.5 line-clamp-1 text-[11px] text-nexus-muted">{{ qp.desc }}</p>
            </button>
          </div>
        </div>

        <div
          v-for="(msg, idx) in messages"
          :key="msg.id"
          class="group/msg flex"
          :class="msg.role === 'user' ? 'justify-end' : 'justify-start'"
        >
          <div
            class="max-w-[90%] space-y-2 rounded-2xl px-3.5 py-2.5"
            :class="
              msg.role === 'user'
                ? 'bg-gradient-to-br from-sky-600 to-indigo-600 text-white shadow-sm'
                : 'border border-nexus-border bg-nexus-elevated text-nexus-text shadow-sm'
            "
          >
            <!-- 助手回复所属模型微徽章（多轮切换对比模型时归属清晰） -->
            <div
              v-if="msg.role === 'assistant' && msg.modelName"
              class="flex items-center gap-1.5 text-[10px] text-nexus-muted"
            >
              <Sparkles class="h-3 w-3 shrink-0 text-sky-500" />
              <span class="truncate font-mono font-medium">{{ msg.modelName }}</span>
            </div>

            <!-- 可折叠深度思考过程块 -->
            <div v-if="msg.role === 'assistant' && msg.reasoning" class="rounded-xl border border-nexus-border bg-nexus-surface p-2.5">
              <button
                type="button"
                class="flex w-full items-center justify-between gap-2 text-[11px] font-medium text-sky-600 dark:text-sky-400"
                @click="toggleReasoning(msg)"
              >
                <span class="inline-flex items-center gap-1">
                  <ChevronDown v-if="msg.reasoningOpen" class="h-3.5 w-3.5" />
                  <ChevronRight v-else class="h-3.5 w-3.5" />
                  {{ msg.isThinking ? "正在深度思考中..." : "深度思考完成" }}
                </span>
                <span class="font-mono text-[10px] text-nexus-muted">
                  {{ msg.thinkingMs ? `${(msg.thinkingMs / 1000).toFixed(1)} 秒 · ` : "" }}{{ msg.reasoning.length }} 字
                </span>
              </button>
              <p
                v-if="msg.reasoningOpen"
                class="mt-1.5 whitespace-pre-wrap text-[11px] leading-relaxed text-nexus-muted"
              >
                {{ msg.reasoning }}
              </p>
            </div>

            <!-- 可折叠工具调用展示块 -->
            <div v-if="msg.role === 'assistant' && msg.toolCalls && msg.toolCalls.length > 0" class="rounded-xl border border-indigo-500/30 bg-indigo-500/8 p-2.5">
              <button
                type="button"
                class="flex w-full items-center gap-1.5 text-[11px] font-medium text-indigo-700 dark:text-indigo-300"
                @click="msg.toolCallsOpen = !msg.toolCallsOpen"
              >
                <ChevronDown v-if="msg.toolCallsOpen" class="h-3.5 w-3.5" />
                <ChevronRight v-else class="h-3.5 w-3.5" />
                <Wrench class="h-3 w-3" />
                工具调用（{{ msg.toolCalls.length }} 项）
              </button>
              <div v-if="msg.toolCallsOpen" class="mt-2 space-y-2">
                <div
                  v-for="tc in msg.toolCalls"
                  :key="tc.id"
                  class="rounded-lg border border-nexus-border bg-slate-100/90 p-2 font-mono text-[11px] text-slate-800 dark:border-slate-800 dark:bg-slate-950 dark:text-slate-200"
                >
                  <div class="mb-1 flex items-center justify-between text-sky-700 dark:text-sky-300">
                    <span>{{ tc.name || "未命名函数" }}</span>
                    <span class="text-[10px] text-slate-500 dark:text-slate-400">{{ tc.id }}</span>
                  </div>
                  <pre class="m-0 overflow-x-auto whitespace-pre-wrap break-all text-slate-700 dark:text-slate-300">{{ formatToolArgs(tc.argumentsText) }}</pre>
                </div>
              </div>
            </div>

            <!-- 用户消息原位编辑态 vs 普通展示态 -->
            <template v-if="msg.role === 'user'">
              <div v-if="editingMsgId === msg.id" class="min-w-[240px] space-y-2">
                <textarea
                  v-model="editingDraft"
                  data-chat-inline-edit="true"
                  rows="3"
                  class="w-full resize-y rounded-lg border border-white/30 bg-black/20 p-2 text-xs text-white outline-none placeholder:text-white/60 focus:border-white/70"
                  @keydown.ctrl.enter.prevent="commitEditAndResend(idx)"
                  @keydown.meta.enter.prevent="commitEditAndResend(idx)"
                  @keydown.escape.stop.prevent="cancelEditUserMessage"
                />
                <div class="flex items-center justify-end gap-1.5 text-[11px]">
                  <button
                    type="button"
                    class="inline-flex min-h-[34px] items-center gap-0.5 rounded-md bg-white/15 px-2.5 py-1 text-white hover:bg-white/25 sm:min-h-0 sm:px-2 sm:py-0.5"
                    @click="cancelEditUserMessage"
                  >
                    <X class="h-3 w-3" />
                    取消
                  </button>
                  <button
                    type="button"
                    :disabled="!editingDraft.trim()"
                    class="inline-flex min-h-[34px] items-center gap-0.5 rounded-md bg-white px-3 py-1 font-semibold text-sky-700 hover:bg-sky-50 disabled:opacity-50 sm:min-h-0 sm:px-2.5 sm:py-0.5"
                    @click="commitEditAndResend(idx)"
                  >
                    <Check class="h-3 w-3" />
                    保存并重发
                  </button>
                </div>
              </div>
              <template v-else>
                <div class="whitespace-pre-wrap break-words leading-relaxed">
                  {{ msg.content }}
                </div>
                <div
                  v-if="!streaming"
                  class="flex items-center justify-end gap-2 pt-0.5 text-[10px] text-white/80 opacity-90 transition group-hover/msg:opacity-100 sm:gap-1.5"
                >
                  <button
                    type="button"
                    title="原位编辑并从此处分叉重发"
                    class="inline-flex min-h-[32px] items-center gap-1 rounded px-2 py-1 hover:bg-white/15 hover:text-white sm:min-h-0 sm:gap-0.5 sm:px-1.5 sm:py-0.5"
                    @click="startEditUserMessage(msg)"
                  >
                    <Edit3 class="h-3 w-3" />
                    编辑重发
                  </button>
                  <CopyButton :text="msg.content" toast-target="提问内容" variant="dark" size="xs" />
                  <button
                    type="button"
                    title="删除本条消息"
                    class="inline-flex min-h-[32px] min-w-[32px] items-center justify-center rounded p-1.5 hover:bg-white/15 hover:text-rose-200 sm:min-h-0 sm:min-w-0 sm:p-0.5"
                    @click="removeSingleMessage(msg.id)"
                  >
                    <Trash2 class="h-3 w-3" />
                  </button>
                </div>
              </template>
            </template>

            <!-- 助手正文区：实时安全 Markdown 排版 + 流式生成脉冲光标 -->
            <template v-else-if="msg.content">
              <ChatMarkdownView :content="msg.content" />
              <div
                v-if="streaming && idx === messages.length - 1"
                class="flex items-center gap-1.5 pt-0.5 text-[10px] text-sky-600 dark:text-sky-400"
              >
                <span class="inline-block h-3 w-1.5 animate-pulse rounded-sm bg-sky-500" aria-hidden="true" />
                <span>流式生成中...</span>
              </div>
            </template>
            <div v-else class="text-nexus-muted">
              {{
                streaming
                  ? msg.isThinking
                    ? "正在整理思路，正文即将输出..."
                    : "正在连接推理节点并流式生成..."
                  : msg.toolCalls?.length
                  ? "模型已发出工具调用指令（见上方折叠块）。"
                  : ""
              }}
            </div>

            <!-- 遥测底条：首字延迟、总耗时、吐字速率 + 重生成 / 复制 / 删除 -->
            <div
              v-if="msg.role === 'assistant' && (msg.content || msg.toolCalls?.length)"
              class="flex flex-wrap items-center justify-between gap-2 border-t border-nexus-border/50 pt-1.5 text-[10px] text-nexus-muted"
            >
              <div class="flex flex-wrap items-center gap-2 font-mono tabular-nums">
                <span v-if="msg.firstTokenMs !== undefined">首字 {{ (msg.firstTokenMs / 1000).toFixed(2) }} 秒</span>
                <span v-if="msg.latencyMs">总耗时 {{ (msg.latencyMs / 1000).toFixed(2) }} 秒</span>
                <span v-if="formatSpeedHint(msg)">{{ formatSpeedHint(msg) }}</span>
              </div>
              <div class="flex items-center gap-1">
                <button
                  v-if="!streaming && idx === messages.length - 1"
                  type="button"
                  title="重新生成本轮回复"
                  class="inline-flex items-center gap-1 rounded-md px-1.5 py-0.5 text-[10px] text-nexus-muted transition hover:bg-nexus-surface hover:text-sky-600 dark:hover:text-sky-400"
                  @click="regenerateLastAssistant"
                >
                  <RefreshCw class="h-3 w-3" />
                  重生成
                </button>
                <CopyButton v-if="msg.content" :text="msg.content" toast-target="回复内容" variant="ghost" size="xs" />
                <button
                  v-if="!streaming"
                  type="button"
                  title="删除本条回复"
                  class="rounded-md p-1 text-nexus-muted transition hover:bg-rose-500/10 hover:text-rose-500"
                  @click="removeSingleMessage(msg.id)"
                >
                  <Trash2 class="h-3 w-3" />
                </button>
              </div>
            </div>
          </div>
        </div>
      </div>

      <!-- 用户上翻历史时浮现的回到底部胶囊 -->
      <button
        v-if="!userNearBottom && messages.length > 0"
        type="button"
        class="absolute bottom-24 right-5 z-10 inline-flex items-center gap-1 rounded-full border border-sky-500/40 bg-nexus-surface/95 px-3 py-1 text-[11px] font-medium text-sky-600 shadow-lg backdrop-blur transition hover:bg-sky-500/15 dark:text-sky-300"
        @click="jumpToBottom"
      >
        <ArrowDown class="h-3.5 w-3.5" />
        回到底部
      </button>

      <!-- 错误提示条（若因未填密钥，就地内嵌一键签发按钮零阻力恢复） -->
      <div
        v-if="errorText"
        class="mx-3.5 mb-2 flex flex-wrap items-center justify-between gap-2 rounded-xl border border-rose-500/35 bg-rose-500/10 px-3 py-2 text-xs text-rose-700 dark:text-rose-300"
      >
        <span>{{ errorText }}</span>
        <button
          v-if="missingKeyError"
          type="button"
          :disabled="issuingKey"
          class="inline-flex shrink-0 items-center gap-1 rounded-lg bg-sky-600 px-2.5 py-1 text-[11px] font-semibold text-white hover:bg-sky-500 disabled:opacity-50"
          @click="emit('request-quick-key')"
        >
          <KeyRound class="h-3 w-3" />
          {{ issuingKey ? "正在签发..." : "一键签发临时密钥" }}
        </button>
      </div>

      <div class="shrink-0 space-y-1.5 border-t border-nexus-border p-2.5">
        <div class="flex items-end gap-2">
          <textarea
            ref="inputEl"
            v-model="inputText"
            rows="2"
            placeholder="输入测试消息，回车发送 · Shift+回车换行 · 生成中按 Esc 中止 · Alt+I 秒聚此处..."
            class="nexus-input flex-1 resize-none bg-nexus-bg"
            @keydown.enter="handleEnter"
          />
          <button
            v-if="streaming"
            type="button"
            class="inline-flex shrink-0 items-center gap-1 rounded-xl bg-rose-600 px-3.5 py-2.5 text-xs font-semibold text-white hover:bg-rose-500"
            @click="stopStreaming"
          >
            <Square class="h-3.5 w-3.5" />
            停止
          </button>
          <button
            v-else
            type="button"
            :disabled="!inputText.trim()"
            class="nexus-btn-primary shrink-0 px-4 py-2.5"
            @click="void sendMessage()"
          >
            <Send class="h-3.5 w-3.5" />
            发送
          </button>
        </div>
        <div class="flex items-center justify-between px-0.5 text-[10px] text-nexus-muted">
          <span>Enter 发送 · Shift+Enter 换行</span>
          <span class="font-mono tabular-nums">已输入 {{ inputCharCount }} 字</span>
        </div>
      </div>
    </div>

    <ConfirmActionModal
      :open="clearConfirmOpen"
      title="确认清空当前对话记录"
      :description="`确定清空当前会话中的 ${messages.length} 条对话消息吗？已自动归档的历史记录不受影响。`"
      tone="warning"
      confirm-label="确认清空"
      @update:open="(v) => { clearConfirmOpen = v; }"
      @confirm="confirmClearConversation"
    />
  </div>
</template>
