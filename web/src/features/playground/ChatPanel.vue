<script setup lang="ts">
import { modelFetch } from "./modelFetch";
import BalanceOrbit from "@/features/dashboard/BalanceOrbit.vue";
// 对话流式试验场面板（旗舰 2×2 空态示范提问卡、5 套人设高亮、单条编辑重发与删除、清空二次确认、无密钥秒签与可读导出）
import { computed, nextTick, onActivated, onBeforeUnmount, onDeactivated, onMounted, reactive, ref, watch } from "vue";
import {
  ArrowDown,
  ArrowUpRight,
  Activity,
  Braces,
  BrainCircuit,
  Table2,
  Check,
  ChevronDown,
  ChevronRight,
  ClipboardCopy,
  Download,
  Edit3,
  KeyRound,
  RefreshCw,
  Send,
  Sparkles,
  Square,
  Trash2,
  Wrench,
  X
} from "lucide-vue-next";
import { resolveApiUrl } from "@/shared/api/client";
import { useUiStore } from "@/shared/stores/uiStore";
import { translateHttpError, translateNetworkError } from "@/shared/utils/friendlyErrors";
import CopyButton from "@/shared/components/CopyButton.vue";
import ConfirmActionModal from "@/shared/components/ConfirmActionModal.vue";
import { archiveNodeId, type PlaygroundArchiveResult } from "./archiveResult";
import ModelMark from "../recipes/ModelMark.vue";
import ChatMarkdownView from "./ChatMarkdownView.vue";
import ChatSamplingPanel from "./ChatSamplingPanel.vue";
import { CHAT_MAX_TOKENS_MAX, CHAT_MAX_TOKENS_MIN, readChatReply, validateMaxTokensInput, type ChatMessage } from "./chatReply";
import { formatToolArgs, useChatExport } from "./useChatExport";

const QUICK_PROMPTS = [
  { icon: Activity, label: "连通性自检", desc: "快速验证远端显卡推理通路与延迟", text: "你好，请用一句话介绍自己，并确认当前远端推理服务运行正常。" },
  { icon: Braces, label: "显存监控脚本", desc: "测试 Python 代码块高亮与一键复制", text: "用 Python 写一段极简脚本打印当前 PyTorch CUDA 显卡名与显存占用，附中文注释。" },
  { icon: BrainCircuit, label: "深度思考逻辑题", desc: "实测思考链折叠与逻辑推导准确度", text: "一个水池有进水管 3 小时注满、出水管 6 小时排空，同时打开几小时注满？请简明分步作答。" },
  { icon: Table2, label: "显卡对比表格", desc: "检验结构化表格排版与技术归纳", text: "请用 Markdown 表格对比 NVIDIA T4、L4、A100-40G 与 G4-96G 在显存、精度支持与适用模型规模上的差异。" }
] as const;

const props = defineProps<{
  model: string;
  apiKey: string;
  deploymentId?: string;
  issuingKey?: boolean;
  canUseDeploymentKey?: boolean;
  prefillPrompt?: { id: number; text: string; params?: Record<string, unknown> } | null;
}>();

const emit = defineEmits<{
  (e: "archive", payload: PlaygroundArchiveResult): void;
  (e: "request-quick-key"): void;
  (e: "use-deployment-key"): void;
  (e: "open-key-editor"): void;
}>();

const ui = useUiStore();
const messages = ref<ChatMessage[]>([]);
const inputText = ref("");
const systemPrompt = ref("");
// 默认中性留空，不向网关强传 temperature / top_p / max_tokens，确保在线模型热调生效且绝不截断思考链
const temperatureInput = ref<string | number>("");
const topPInput = ref<string | number>("");
const maxTokensInput = ref<string | number>("");
const streaming = ref(false);
const errorText = ref("");
const missingKeyError = ref(false);
const deniedKey = ref(false);
const clearConfirmOpen = ref(false);
const editingMsgId = ref<string | null>(null);
const editingDraft = ref("");
const { copiedAll, copyAllMarkdown, exportMarkdown } = useChatExport(() => props.model, systemPrompt, messages);
const listEl = ref<HTMLElement | null>(null);
const inputEl = ref<HTMLTextAreaElement | null>(null);
const userNearBottom = ref(true);

let isUnmounted = false;
let abortCtrl: AbortController | null = null;
let scrollRafId: number | null = null;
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

const messageTokenCache = new Map<string, { text: string; chars: number; tokens: number }>();

function formatToolCallsContextSummary(toolCalls: NonNullable<ChatMessage["toolCalls"]>): string {
  return toolCalls
    .map((tc) => `[工具调用 ${tc.name || "未命名函数"}] ${tc.argumentsText || "{}"}`)
    .join("\n");
}

// 仅统计实际随请求发往上游的文本，剔除不发送的思考链（reasoning）。
function messageContextText(m: ChatMessage): string {
  if (m.content) return m.content;
  if (m.role === "assistant" && m.toolCalls && m.toolCalls.length > 0) {
    return formatToolCallsContextSummary(m.toolCalls);
  }
  return "";
}

function measureSettledMessage(m: ChatMessage): { chars: number; tokens: number } {
  const text = messageContextText(m);
  if (!text) return { chars: 0, tokens: 0 };
  const cached = messageTokenCache.get(m.id);
  if (cached && cached.text === text) {
    return cached;
  }
  const next = { text, chars: text.length, tokens: estimateTextTokens(text) + 4 };
  messageTokenCache.set(m.id, next);
  return next;
}

// 已定稿历史消息单独缓存：按键输入或流式更新末条回复时不重扫历史。
const settledHistoryStats = computed(() => {
  const list = messages.value;
  const end = streaming.value && list.length > 0 ? list.length - 1 : list.length;
  let turns = 0;
  let chars = 0;
  let tokens = 0;
  const activeIds = new Set<string>();
  for (let i = 0; i < end; i += 1) {
    const m = list[i];
    activeIds.add(m.id);
    if (m.role === "user") turns += 1;
    const stat = measureSettledMessage(m);
    chars += stat.chars;
    tokens += stat.tokens;
  }
  if (messageTokenCache.size > activeIds.size + 16) {
    for (const id of messageTokenCache.keys()) {
      if (!activeIds.has(id)) messageTokenCache.delete(id);
    }
  }
  return { turns, chars, tokens };
});

const streamingTailStats = computed(() => {
  const list = messages.value;
  if (!streaming.value || list.length === 0) return { turns: 0, chars: 0, tokens: 0 };
  const tail = list[list.length - 1];
  const text = messageContextText(tail);
  return {
    turns: tail.role === "user" ? 1 : 0,
    chars: text.length,
    tokens: text ? estimateTextTokens(text) + 4 : 0
  };
});

const systemPromptStats = computed(() => {
  const trimmed = systemPrompt.value.trim();
  return {
    chars: trimmed.length,
    tokens: trimmed ? estimateTextTokens(trimmed) + 4 : 0
  };
});

const inputStats = computed(() => {
  const trimmed = inputText.value.trim();
  return {
    chars: trimmed.length,
    tokens: trimmed ? estimateTextTokens(trimmed) : 0
  };
});

const contextStats = computed(() => {
  const turns = settledHistoryStats.value.turns + streamingTailStats.value.turns;
  const chars =
    systemPromptStats.value.chars +
    inputStats.value.chars +
    settledHistoryStats.value.chars +
    streamingTailStats.value.chars;
  const tokens =
    systemPromptStats.value.tokens +
    inputStats.value.tokens +
    settledHistoryStats.value.tokens +
    streamingTailStats.value.tokens;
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
      temperatureInput.value = String(p.params.temperature ?? "").trim();
      topPInput.value = String(p.params.top_p ?? "").trim();
      maxTokensInput.value = String(p.params.max_tokens ?? "").trim();
    }
  },
  { immediate: true }
);

watch(
  () => [props.apiKey, props.model] as const,
  () => {
    // 同一对话内切换模型不取消原请求，回执和归档始终使用发送时的模型。
    deniedKey.value = false;
    missingKeyError.value = false;
    errorText.value = "";
  }
);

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
    const last = messages.value.at(-1);
    if (last?.role === "assistant" && !last.content && !last.reasoning && !last.toolCalls?.length) messages.value.pop();
    if (!isUnmounted) ui.notify("info", "已手动停止流式生成");
    abortCtrl = null;
  }
  streaming.value = false;
  if (!isUnmounted) void nextTick(() => inputEl.value?.focus());
}

function toggleReasoning(msg: ChatMessage): void {
  msg.userToggledReasoning = true;
  msg.reasoningOpen = !msg.reasoningOpen;
}

interface ValidatedSendParams {
  model: string;
  requestKey: string;
  parsedTemp: number | undefined;
  parsedTopP: number | undefined;
  parsedMaxTokens: number | undefined;
}

interface RequestChatMessage {
  role: string;
  content: string;
  tool_calls?: Array<{
    id: string;
    type: "function";
    function: {
      name: string;
      arguments: string;
    };
  }>;
}

function validateSendPreconditions(): ValidatedSendParams | null {
  missingKeyError.value = false;
  deniedKey.value = false;
  const model = props.model.trim();
  const requestKey = props.apiKey.trim();
  if (!model) {
    errorText.value = "请先在上方选择或输入目标在线模型标识";
    return null;
  }
  if (!requestKey) {
    missingKeyError.value = true;
    errorText.value = "当前尚未配置统一网关接口密钥，点击右侧按钮即可一键签发临时会话密钥。";
    return null;
  }

  const parsedTemp = temperatureInput.value === "" ? undefined : Number(temperatureInput.value);
  if (parsedTemp !== undefined && (!Number.isFinite(parsedTemp) || parsedTemp < 0 || parsedTemp > 2)) {
    errorText.value = "采样温度须在 0 ~ 2 之间，留空则跟随在线模型热调默认。";
    return null;
  }
  const parsedTopP = topPInput.value === "" ? undefined : Number(topPInput.value);
  if (parsedTopP !== undefined && (!Number.isFinite(parsedTopP) || parsedTopP <= 0 || parsedTopP > 1)) {
    errorText.value = "核采样（Top-P）须在 0 ~ 1 之间（不含 0），留空则跟随在线模型热调默认。";
    return null;
  }
  let parsedMaxTokens: number | undefined;
  if (typeof validateMaxTokensInput === "function") {
    const maxTokensCheck = validateMaxTokensInput(maxTokensInput.value);
    if (!maxTokensCheck.ok) {
      errorText.value = maxTokensCheck.error;
      return null;
    }
    parsedMaxTokens = maxTokensCheck.value;
  } else {
    const rawMaxTokensText = maxTokensInput.value === null || maxTokensInput.value === undefined ? "" : String(maxTokensInput.value).trim();
    if (rawMaxTokensText !== "") {
      const minLimit = typeof CHAT_MAX_TOKENS_MIN === "number" ? CHAT_MAX_TOKENS_MIN : 1;
      const maxLimit = typeof CHAT_MAX_TOKENS_MAX === "number" ? CHAT_MAX_TOKENS_MAX : 131072;
      const numVal = Number(rawMaxTokensText);
      if (!Number.isFinite(numVal) || !Number.isInteger(numVal) || rawMaxTokensText.includes(".") || !/^[+-]?\d+$/.test(rawMaxTokensText)) {
        errorText.value = `最大输出词元数须为正整数（不支持小数），范围 ${minLimit} ~ ${maxLimit}，留空则不截断输出。`;
        return null;
      }
      if (numVal < minLimit) {
        errorText.value = `最大输出词元数须为 ${minLimit} ~ ${maxLimit} 之间的正整数，留空则不截断输出。`;
        return null;
      }
      if (numVal > maxLimit) {
        errorText.value = `最大输出词元数不能超过 ${maxLimit}（当前输入 ${numVal}），请调低数值或留空遵循默认。`;
        return null;
      }
      parsedMaxTokens = numVal;
    }
  }

  return { model, requestKey, parsedTemp, parsedTopP, parsedMaxTokens };
}

async function sendMessage(overrideText?: string, skipPushUser = false): Promise<void> {
  const prompt = (overrideText ?? inputText.value).trim();
  if (!prompt || streaming.value) return;
  const validated = validateSendPreconditions();
  if (!validated) return;
  const { model, requestKey, parsedTemp, parsedTopP, parsedMaxTokens } = validated;
  const pinnedDeploymentId = (props.deploymentId || "").trim();
  const sameTarget = () =>
    props.model.trim() === model &&
    props.apiKey.trim() === requestKey &&
    (props.deploymentId || "").trim() === pinnedDeploymentId;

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
    modelName: model,
    reasoning: "",
    reasoningOpen: true,
    userToggledReasoning: false,
    isThinking: false
  });
  messages.value.push(assistantMsg);
  scheduleScrollToBottom(true);

  const reqMessages: RequestChatMessage[] = [];
  if (systemPrompt.value.trim()) {
    reqMessages.push({ role: "system", content: systemPrompt.value.trim() });
  }
  for (const m of messages.value.slice(0, -1)) {
    if (m.role === "assistant" && !m.content && !m.toolCalls?.length) continue;
    if (m.role === "assistant" && m.toolCalls && m.toolCalls.length > 0) {
      const content =
        m.content ||
        m.toolCalls
          .map((tc) => `[工具调用 ${tc.name || "未命名函数"}] ${tc.argumentsText || "{}"}`)
          .join("\n");
      reqMessages.push({
        role: "assistant",
        content,
        tool_calls: m.toolCalls.map((tc) => ({
          id: tc.id,
          type: "function",
          function: {
            name: tc.name,
            arguments: tc.argumentsText
          }
        }))
      });
      continue;
    }
    reqMessages.push({ role: m.role, content: m.content });
  }

  const reqBody: Record<string, unknown> = {
    model,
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

  try {
    const requestHeaders: Record<string, string> = {
      "Content-Type": "application/json",
      Authorization: `Bearer ${requestKey}`
    };
    // 仅在精确部署试聊锁定时透传 X-Nexus-Deployment-ID，未锁定时不传以保留模型池负载均衡
    if (pinnedDeploymentId) {
      requestHeaders["X-Nexus-Deployment-ID"] = pinnedDeploymentId;
    }
    const res = await modelFetch(resolveApiUrl("/v1/chat/completions"), {
      method: "POST",
      headers: requestHeaders,
      body: JSON.stringify(reqBody),
      signal: myCtrl.signal
    });

    if (isUnmounted || myCtrl.signal.aborted || abortCtrl !== myCtrl) return;
    if (!res.ok) {
      const errBody = await res.text();
      let parsed: Record<string, unknown> | null = null;
      try {
        parsed = JSON.parse(errBody) as Record<string, unknown>;
      } catch {
        parsed = null;
      }
      if (isUnmounted || myCtrl.signal.aborted || abortCtrl !== myCtrl) return;
      if (sameTarget()) deniedKey.value = res.status === 401 || res.status === 403;
      if (res.status === 401) throw new Error("密钥无效或已过期，请更换密钥后重新发送。");
      if (res.status === 403 && /model_not_allowed|未授权访问该模型/.test(errBody)) {
        throw new Error("当前密钥无权访问该模型，请更换密钥后重新发送。");
      }
      if (res.status === 403 && /insufficient_scope|缺少.*作用域/.test(errBody)) {
        throw new Error("当前密钥没有对话权限（chat）。请改用当前模型的专属密钥，或选择有对话权限的密钥后重新发送。");
      }
      throw new Error(translateHttpError(res.status, parsed, errBody));
    }

    // 解析写入普通对象，浏览器每帧至多渲染一次。保留用户手动展开状态。
    const buffer: ChatMessage = { ...assistantMsg };
    let frame = 0;
    const paint = () => {
      frame = 0;
      if (isUnmounted || abortCtrl !== myCtrl) return;
      const { userToggledReasoning, reasoningOpen, toolCalls, ...fields } = buffer;
      Object.assign(assistantMsg, fields);
      if (!assistantMsg.userToggledReasoning) assistantMsg.reasoningOpen = reasoningOpen;
      if (toolCalls) assistantMsg.toolCalls = toolCalls.map(call => ({ ...call }));
      scheduleScrollToBottom();
    };
    // abort 事件同步派发，此时控制器仍归本次请求所有。先由 readChatReply 同步冲刷挂起前缀与思考耗时，再冲刷末帧，最后才允许下一轮接管。
    const flush = () => {
      if (frame) cancelAnimationFrame(frame);
      buffer.isThinking = false;
      if (myCtrl.signal.aborted) buffer.interrupted = true;
      paint();
    };
    const replyPromise = readChatReply(
      res,
      buffer,
      started,
      () => {
        if (!frame && !myCtrl.signal.aborted && !isUnmounted) frame = requestAnimationFrame(paint);
      },
      myCtrl.signal
    );
    if (myCtrl.signal.aborted) flush();
    else myCtrl.signal.addEventListener("abort", flush, { once: true });
    try {
      await replyPromise;
    } catch (streamErr) {
      buffer.interrupted = true;
      throw streamErr;
    } finally {
      myCtrl.signal.removeEventListener("abort", flush);
      if (!myCtrl.signal.aborted) flush();
    }

    if (isUnmounted || myCtrl.signal.aborted || abortCtrl !== myCtrl) return;
    assistantMsg.latencyMs = Math.round(performance.now() - started);
    if (assistantMsg.content || (assistantMsg.toolCalls?.length ?? 0) > 0) {
      emit("archive", {
        model,
        nodeId: archiveNodeId(res),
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
    if (isUnmounted || myCtrl.signal.aborted || abortCtrl !== myCtrl) return;
    myCtrl.abort();
    if (sameTarget() && !(err instanceof DOMException && err.name === "AbortError")) errorText.value = translateNetworkError(err);
    if (!assistantMsg.content && !assistantMsg.reasoning && !assistantMsg.toolCalls?.length) {
      messages.value = messages.value.filter(m => m !== assistantMsg);
    }
  } finally {
    // 用户停止后立刻发出新消息时，旧请求的 finally 才结算；只清理本次请求自己的控制器，避免清掉新请求的状态。
    if (abortCtrl === myCtrl) {
      streaming.value = false;
      abortCtrl = null;
    }
    if (!isUnmounted && !abortCtrl) scheduleScrollToBottom(false);
  }
}

function regenerateLastAssistant(): void {
  if (streaming.value || messages.value.length < 2) return;
  const last = messages.value[messages.value.length - 1];
  const prev = messages.value[messages.value.length - 2];
  if (last.role !== "assistant" || prev.role !== "user") return;
  if (!prev.content.trim()) return;
  if (!validateSendPreconditions()) return;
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
  if (!isUnmounted) void nextTick(() => inputEl.value?.focus());
}

function commitEditAndResend(index: number): void {
  const nextText = editingDraft.value.trim();
  if (!nextText || streaming.value) return;
  if (index < 0 || index >= messages.value.length) return;
  if (!validateSendPreconditions()) return;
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
  deniedKey.value = false;
  errorText.value = "";
  missingKeyError.value = false;
  editingMsgId.value = null;
  clearConfirmOpen.value = false;
  ui.notify("info", "已清空当前试验场对话记录");
  if (!isUnmounted) void nextTick(() => inputEl.value?.focus());
}

function formatSpeedHint(msg: ChatMessage): string {
  const totalChars = (msg.content?.length || 0) + (msg.reasoning?.length || 0);
  if (!msg.latencyMs || msg.latencyMs < 200 || totalChars < 8) return "";
  const rate = Math.round(totalChars / (msg.latencyMs / 1000));
  return rate > 0 ? `约 ${rate} 字/秒` : "";
}

function handleEnter(ev: KeyboardEvent): void {
  if (ev.isComposing || ev.keyCode === 229 || ev.shiftKey) return;
  ev.preventDefault();
  void sendMessage();
}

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

let globalKeydownBound = false;

function bindChatGlobalKeydown(): void {
  if (globalKeydownBound) return;
  window.addEventListener("keydown", handleChatGlobalKeydown);
  globalKeydownBound = true;
}

function unbindChatGlobalKeydown(): void {
  if (!globalKeydownBound) return;
  window.removeEventListener("keydown", handleChatGlobalKeydown);
  globalKeydownBound = false;
}

onMounted(() => {
  bindChatGlobalKeydown();
});

onActivated(() => {
  bindChatGlobalKeydown();
});

onDeactivated(() => {
  unbindChatGlobalKeydown();
});

onBeforeUnmount(() => {
  isUnmounted = true;
  unbindChatGlobalKeydown();
  stopStreaming();
  if (scrollRafId !== null) {
    window.cancelAnimationFrame(scrollRafId);
    scrollRafId = null;
  }
});
</script>

<template>
  <div class="chat-workspace grid min-w-0 grid-cols-1 gap-3 lg:grid-cols-[minmax(16rem,28%)_minmax(0,1fr)] lg:gap-4">
    <ChatSamplingPanel
      v-model:temperature="temperatureInput"
      v-model:top-p="topPInput"
      v-model:max-tokens="maxTokensInput"
      v-model:system-prompt="systemPrompt"
      :quick-prompts="messages.length ? QUICK_PROMPTS : []"
      :streaming="streaming"
      @send="sendMessage"
    />

    <div class="chat-pane nexus-card relative flex min-w-0 flex-col rounded-2xl">
      <div class="chat-head flex flex-wrap items-center justify-between gap-x-3 gap-y-1 border-b border-nexus-border px-3 py-2 text-xs sm:px-4 sm:py-3">
        <div class="chat-identity flex min-w-0 items-center gap-2">
          <ModelMark kind="chat" class="h-7 w-7" />
          <span class="truncate text-sm font-semibold text-nexus-text" :title="model">{{ model || "未选择对话模型" }}</span>
          <span
            v-if="messages.length > 0 || contextStats.chars > 0"
            :title="`启发式上下文估算（共 ${contextStats.chars} 字，不含不随请求发送的思考链），仅供参考，助您预判是否接近上下文窗口上限`"
            class="nexus-display shrink-0 rounded-md bg-nexus-elevated px-2 py-0.5 text-xs text-nexus-secondary"
          >
            {{ contextStats.turns }} 轮 · 约 {{ contextStats.tokenLabel }} 词元
          </span>
        </div>
        <div class="chat-tools flex shrink-0 items-center gap-1 max-sm:[&_button]:min-h-11 max-sm:[&_button]:min-w-11 max-sm:[&_button]:justify-center">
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
            <ClipboardCopy v-else class="h-4 w-4 text-nexus-accent" />
            <span class="max-sm:sr-only">{{ copiedAll ? "已复制" : "复制全文" }}</span>
          </button>
          <button
            type="button"
            :disabled="messages.length === 0"
            class="inline-flex items-center gap-1 rounded-lg border border-nexus-border bg-nexus-elevated px-2 py-1 text-[11px] text-nexus-muted hover:border-sky-500/40 hover:text-nexus-text disabled:opacity-40"
            @click="exportMarkdown"
          >
            <Download class="h-4 w-4 text-nexus-accent" />
            <span class="max-sm:sr-only">导出记录</span>
          </button>
          <button
            type="button"
            :disabled="messages.length === 0 || streaming"
            class="inline-flex items-center gap-1 rounded-lg px-2 py-1 text-[11px] text-nexus-muted hover:bg-nexus-elevated hover:text-rose-500 disabled:opacity-40"
            @click="clearConfirmOpen = true"
          >
            <Trash2 class="h-3.5 w-3.5" />
            <span class="max-sm:sr-only">清空</span>
          </button>
        </div>
      </div>

      <div
        ref="listEl"
        class="chat-thread relative min-h-0 flex-1 space-y-4 overflow-y-auto px-3 py-3 text-sm sm:p-5"
        @scroll="handleListScroll"
      >
        <div v-if="messages.length === 0" class="chat-welcome flex min-h-full flex-col items-center justify-center gap-3 text-center sm:gap-4">
          <BalanceOrbit class="dialog-orbit" />
          <div>
            <p class="text-sm font-semibold text-nexus-text sm:text-lg">开始一次对话</p>
            <p class="mt-1 text-xs text-nexus-muted">点击示例直接发送，或在下方输入问题</p>
          </div>
          <div class="chat-prompts grid w-full max-w-2xl grid-cols-2 gap-2 sm:gap-3">
            <button
              v-for="qp in QUICK_PROMPTS"
              :key="qp.label"
              type="button"
              :disabled="streaming"
              :title="qp.text"
              class="group flex min-h-11 min-w-0 items-center gap-2 rounded-xl border border-nexus-border bg-nexus-surface px-2 py-2 text-left hover:border-nexus-accent/40 hover:bg-nexus-accent-soft disabled:opacity-50 sm:items-start sm:gap-2.5 sm:p-3.5"
              @click="void sendMessage(qp.text)"
            >
              <span class="prompt-symbol inline-flex shrink-0 items-center justify-center text-nexus-accent">
                <component :is="qp.icon" aria-hidden="true" class="h-4 w-4 sm:h-[18px] sm:w-[18px]" />
              </span>
              <span class="min-w-0 flex-1">
                <span class="block text-xs font-semibold text-nexus-text group-hover:text-nexus-accent sm:text-sm">{{ qp.label }}</span>
                <span class="mt-1 hidden text-xs text-nexus-muted sm:block">{{ qp.desc }}</span>
              </span>
              <ArrowUpRight class="hidden h-3.5 w-3.5 shrink-0 text-nexus-muted group-hover:text-nexus-accent sm:block" />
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
            class="message min-w-0 max-w-[94%] space-y-2 rounded-2xl px-3.5 py-3 sm:max-w-[90%]"
            :class="
              msg.role === 'user'
                ? 'message-user rounded-br-md text-white'
                : 'message-assistant rounded-bl-md border border-nexus-border bg-nexus-surface text-nexus-text'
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
                  {{ msg.isThinking ? "正在深度思考中..." : msg.interrupted ? "思考已停止" : "深度思考完成" }}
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
              <div v-if="editingMsgId === msg.id" class="edit-prompt space-y-2">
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
              <ChatMarkdownView :content="msg.content" :streaming="streaming && idx === messages.length - 1" />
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
                streaming && idx === messages.length - 1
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
              v-if="msg.role === 'assistant' && (msg.content || msg.reasoning || msg.toolCalls?.length)"
              class="flex flex-wrap items-center justify-between gap-2 border-t border-nexus-border/50 pt-1.5 text-[10px] text-nexus-muted"
            >
              <div class="flex flex-wrap items-center gap-2 font-mono tabular-nums">
                <template
                  v-if="
                    msg.reasoning &&
                    msg.firstEventMs !== undefined &&
                    msg.firstTokenMs !== undefined &&
                    msg.firstTokenMs - msg.firstEventMs >= 300
                  "
                >
                  <span title="后端输出首个思考词元的真实首包响应时间">首响 {{ (msg.firstEventMs / 1000).toFixed(2) }} 秒</span>
                  <span title="深度思考结束后正文首字出现时间">正文首字 {{ (msg.firstTokenMs / 1000).toFixed(2) }} 秒</span>
                </template>
                <span v-else-if="msg.firstTokenMs !== undefined">首字 {{ (msg.firstTokenMs / 1000).toFixed(2) }} 秒</span>
                <span v-else-if="msg.firstEventMs !== undefined" title="后端输出首个响应词元时间">首响 {{ (msg.firstEventMs / 1000).toFixed(2) }} 秒</span>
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
          v-if="deniedKey"
          type="button"
          class="nexus-btn-secondary min-h-9 text-xs"
          @click="canUseDeploymentKey ? emit('use-deployment-key') : emit('open-key-editor')"
        >
          {{ canUseDeploymentKey ? "使用模型专属密钥" : "更换密钥" }}
        </button>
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

      <div class="composer shrink-0 space-y-1.5 p-2.5 sm:px-4 sm:pb-3">
        <div class="composer-input flex items-end gap-2">
          <textarea
            ref="inputEl"
            v-model="inputText"
            rows="2"
            placeholder="输入测试消息…" aria-label="输入测试消息"
            class="nexus-input min-w-0 flex-1 resize-none text-sm"
            @keydown.enter="handleEnter"
          />
          <button
            v-if="streaming"
            type="button"
            class="inline-flex min-h-11 shrink-0 items-center gap-1 rounded-xl bg-rose-600 px-3.5 py-2.5 text-xs font-semibold text-white hover:bg-rose-500"
            @click="stopStreaming"
          >
            <Square class="h-3.5 w-3.5" />
            停止
          </button>
          <button
            v-else
            type="button"
            :disabled="!inputText.trim()"
            class="nexus-btn-primary min-h-11 shrink-0 px-4"
            @click="void sendMessage()"
          >
            <Send class="h-3.5 w-3.5" />
            发送
          </button>
        </div>
        <div class="composer-footer flex flex-wrap items-center justify-between gap-x-2 px-0.5 text-nexus-muted">
          <span>Enter 发送 · Shift+Enter 换行<span class="hidden sm:inline"> · Esc 停止 · Alt+I 聚焦</span></span>
          <span class="num-tabular">已输入 {{ inputCharCount }} 字</span>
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

<style scoped>
.chat-workspace { gap: var(--nexus-section-gap); --chat-height: clamp(27rem, calc(100dvh - 18.5rem), 44rem); }
.chat-pane { height: var(--chat-height); container-type: inline-size; }
.chat-head > :first-child { flex: 1 1 9rem; }
.chat-tools { margin-left: auto; }
.chat-tools button { font-size: calc(.75rem * var(--nexus-font-scale)); min-height: 2rem; }
.chat-thread {
  background: radial-gradient(ellipse at top right, rgb(var(--nexus-accent-rgb) / .05), transparent 58%), rgb(var(--nexus-bg-rgb) / .62);
  overscroll-behavior: contain;
  scrollbar-gutter: stable;
}
.dialog-orbit {
  display: none;
  width: 7.25rem;
  height: 4.75rem;
  pointer-events: none;
  filter: drop-shadow(0 .5rem .875rem rgb(38 109 247 / .14));
}
@media (min-width: 640px) and (min-height: 800px) {
  .dialog-orbit { display: block; }
}
.chat-pane .chat-head {
  background: linear-gradient(110deg, rgb(var(--nexus-accent-rgb) / .06), transparent 68%);
  border-radius: var(--nexus-radius) var(--nexus-radius) 0 0;
}
.chat-identity svg { width: 2rem; height: 2rem; }
.chat-pane .chat-tools { gap: .375rem; flex-wrap: wrap; min-width: 0; }
.chat-pane .chat-tools button { min-height: 2.25rem; }
.chat-welcome { padding: .625rem 0; }
.chat-prompts button {
  overflow-wrap: anywhere;
  transition: background-color .16s, border-color .16s, box-shadow .16s;
}
.chat-prompts button:hover { box-shadow: var(--nexus-shadow-card); }
.chat-prompts .prompt-symbol {
  width: 2rem;
  height: 2rem;
  border-radius: .625rem;
  color: var(--nexus-accent);
  background: var(--nexus-accent-soft);
}
.chat-prompts button:nth-child(2) .prompt-symbol { @apply bg-teal-500/10 text-teal-700 dark:text-teal-300; }
.chat-prompts button:nth-child(3) .prompt-symbol { @apply bg-violet-500/10 text-violet-700 dark:text-violet-300; }
.chat-prompts button:nth-child(4) .prompt-symbol { @apply bg-amber-500/10 text-amber-800 dark:text-amber-300; }
.chat-prompts button > svg:last-child { margin-top: .25rem; }
.message { overflow-wrap: anywhere; line-height: 1.7; }
.message-user {
  background: linear-gradient(125deg, var(--nexus-primary), #2255cb);
  box-shadow: 0 .25rem .625rem rgb(var(--nexus-accent-rgb) / .15);
}
.message-assistant > div:first-child:has(svg) { font-size: var(--studio-small); }
.message-assistant .rounded-xl:has(> button) { background: var(--nexus-bg); }
.message-assistant { box-shadow: var(--nexus-shadow-card); }
.edit-prompt { width: min(26rem, 68cqi); }
.composer { background: rgb(var(--nexus-bg-rgb) / .62); border-radius: 0 0 var(--nexus-radius) var(--nexus-radius); }
.composer-input {
  padding: .5rem;
  background: var(--nexus-surface);
  border-radius: .875rem;
  border: 1px solid var(--nexus-border-strong);
  box-shadow: var(--nexus-shadow-card);
}
.composer-input:focus-within {
  border-color: var(--nexus-accent);
  box-shadow: 0 0 0 3px var(--nexus-glow-primary);
}
.composer-input textarea {
  border: 0;
  background: transparent;
  box-shadow: none;
  padding: .375rem;
  line-height: 1.55;
}
.composer .nexus-btn-primary { box-shadow: var(--nexus-shadow-glow); }
.composer-footer { font-size: calc(.75rem * var(--nexus-font-scale)); }
@container (max-width: 36rem) {
  .chat-head > :first-child { flex-basis: 6rem; flex-wrap: wrap; gap: .25rem; }
  .chat-head > :first-child > svg { display: none; }
  .chat-head > :first-child > span { max-width: 100%; }
  .chat-prompts button { padding: .5rem; gap: .375rem; align-items: center; }
  .chat-prompts .prompt-symbol { width: 1.5rem; height: 1.5rem; border-radius: .5rem; }
  .chat-welcome { padding: 0; }
}
/* 小屏有固定底栏，给输入框和发送按钮留出底部安全区。 */
@media (max-width: 1023px) {
  .chat-workspace {
    --chat-height: clamp(22rem, calc(100dvh - 25rem - env(safe-area-inset-bottom, 0px)), 36rem);
  }
  .composer { scroll-margin-bottom: calc(6rem + env(safe-area-inset-bottom, 0px)); }
}
@media (max-width: 639px) {
  .chat-workspace {
    --chat-height: clamp(21rem, calc(100dvh - 26rem - (var(--nexus-font-scale) - 1) * 7rem - env(safe-area-inset-bottom, 0px)), 35rem);
  }
  .chat-pane .chat-tools button, .message :deep(button) { min-height: 44px; min-width: 44px; }
  .message :deep(button) { max-width: 100%; }
}
@container (max-width: 19rem) {
  .chat-prompts .prompt-symbol { display: none; }
  .composer-input > button { padding-inline: .625rem; }
  .composer-input > button svg { display: none; }
}
@media (prefers-reduced-motion: reduce) { .chat-prompts button { transition: none; } }
</style>
