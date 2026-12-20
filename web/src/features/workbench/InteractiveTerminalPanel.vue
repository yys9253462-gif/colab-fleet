<script setup lang="ts">
// 远端工作台原生 WebSocket 交互式终端子组件（历史命令持久化、Ctrl+R 极客反搜、6 枚填入/直发双模式排查芯片与智能滚底）
import { computed, nextTick, onBeforeUnmount, ref, watch } from "vue";
import {
  AlertTriangle,
  ArrowDown,
  Play,
  Plug,
  PlugZap,
  RotateCcw,
  Search,
  Send,
  Terminal,
  Trash2,
  X
} from "lucide-vue-next";
import { heartbeatExpired, canReconnect, commandLanguage, isOnline } from "./consoleState";
import { ApiError, apiFetch, resolveApiUrl } from "@/shared/api/client";
import { safeLocal } from "@/shared/utils/safeStorage";
import { useUiStore } from "@/shared/stores/uiStore";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import CopyButton from "@/shared/components/CopyButton.vue";
import { isSshSourceType, nodeDiskCheckCommand } from "../recipes/nodeSource";

interface StreamTicketRes {
  ticket: string;
  purpose: string;
  ttl_seconds: number;
  expires_at: string;
}

interface WsServerFrame {
  type: "system" | "output" | "error" | "clear" | "pong" | string;
  node_id?: string;
  exit_code?: number;
  stdout?: string;
  stderr?: string;
  message?: string;
  duration_ms?: number;
  done?: boolean;
  timestamp?: string;
}

interface TerminalLine {
  id: number;
  kind: "system" | "input" | "stdout" | "stderr" | "error";
  text: string;
  meta?: string;
}

const HISTORY_STORAGE_KEY = "nexus_v2_workbench_term_history";
const MAX_HISTORY_ITEMS = 50;
// 过滤明显含密钥/口令字样的命令，绝不写入浏览器本地存储
const SENSITIVE_CMD_PATTERN =
  /(sk-[a-z0-9_-]{8,}|hf_[a-z0-9]{8,}|ghp_[a-z0-9]{8,}|bearer\s+\S+|password\s*[= ]|passwd\s*[= ]|token\s*[= ]|secret\s*[= ]|api[_-]?key\s*[= ]|--(api-key|token|password|secret)\b|[A-Z0-9_]*(KEY|TOKEN|SECRET|PASSWORD)\s*=)/i;

function loadPersistedHistory(): string[] {
  try {
    const raw = safeLocal.getItem(HISTORY_STORAGE_KEY);
    if (!raw) return [];
    const parsed = JSON.parse(raw);
    return Array.isArray(parsed)
      ? parsed.filter((x): x is string => typeof x === "string" && x.trim().length > 0).slice(0, MAX_HISTORY_ITEMS)
      : [];
  } catch {
    return [];
  }
}

function persistHistory(list: string[]): void {
  const safe = list.filter((c) => !SENSITIVE_CMD_PATTERN.test(c)).slice(0, MAX_HISTORY_ITEMS);
  safeLocal.setItem(HISTORY_STORAGE_KEY, JSON.stringify(safe));
}

const props = defineProps<{
  /** 当前选中的在线节点编号 */
  nodeId: string;
  /** 当前节点展示名称 */
  nodeLabel: string;
  /** 节点当前状态（stopped 不可连接） */
  nodeStatus: string;
  /** 节点来源类型（ssh 自有直连主机或 colab 云端算力） */
  sourceType?: string;
  /** 由远程文件管理器等模块联动预填的排查命令 */
  prefillCommand?: { id: number; command: string } | null;
}>();

const ui = useUiStore();
const connState = ref<"idle" | "connecting" | "connected" | "error">("idle");
const language = ref<"bash" | "python">("bash");
const commandInput = ref("");
const lines = ref<TerminalLine[]>([]);
const historyList = ref<string[]>(loadPersistedHistory());
const historyCursor = ref(-1);
const scrollBoxRef = ref<HTMLElement | null>(null);
const inputRef = ref<HTMLInputElement | null>(null);
const searchOpen = ref(false);
const searchQuery = ref("");
const searchIndex = ref(0);
const searchInputRef = ref<HTMLInputElement | null>(null);
const userNearBottom = ref(true);
const runningCmd = ref(false);
const cmdElapsedSec = ref(0);
// 服务端平滑重启或网络抖动时的指数退避自愈状态（2s → 4s → 8s，最多 3 次）
const reconnectBanner = ref<{ code: number; attempt: number; countdownSec: number; exhausted: boolean } | null>(null);

const RECONNECT_DELAYS_SEC = [2, 4, 8] as const;

let ws: WebSocket | null = null;
let ticketAbortCtrl: AbortController | null = null;
let heartbeatTimer: number | null = null;
let cmdTimer: number | null = null;
let reconnectTimer: number | null = null;
let reconnectTickTimer: number | null = null;
let connectSeq = 0;
let reconnectAttempts = 0;
let manualDisconnect = false;
let isUnmounted = false;
let lineSeq = 0;

const isNodeStopped = computed(() => !isOnline(props.nodeStatus));
const isSshTarget = computed(() => isSshSourceType(props.sourceType));
const allLinesText = computed(() => lines.value.map((l) => l.text).join("\n"));

const quickCommands = computed(() => [
  { label: "显卡状态", cmd: "nvidia-smi" },
  { label: "显存进程", cmd: "nvidia-smi --query-compute-apps=pid,process_name,used_memory --format=csv" },
  { label: "推理日志", cmd: "tail -n 60 /tmp/nexus*.log 2>/dev/null || ls -lh /tmp/nexus*" },
  { label: "监听端口", cmd: "ss -tlnp 2>/dev/null | grep -E ':(8000|8080|8090|8188|8200|11434)' || echo '当前无常见推理端口'" },
  { label: "磁盘余量", cmd: nodeDiskCheckCommand(props.sourceType) },
  { label: "缓存盘点", cmd: "du -sh ~/.cache/huggingface ~/.cache/modelscope /tmp/nexus* 2>/dev/null || true" }
]);

const filteredHistory = computed(() => {
  const kw = searchQuery.value.trim().toLowerCase();
  if (!kw) return historyList.value.slice(0, 8);
  return historyList.value.filter((cmd) => cmd.toLowerCase().includes(kw)).slice(0, 8);
});

watch(
  () => props.prefillCommand?.id,
  () => {
    if (props.prefillCommand?.command) {
      language.value = "bash";
      commandInput.value = props.prefillCommand.command;
      void nextTick(() => inputRef.value?.focus());
    }
  },
  { immediate: true }
);

watch(searchQuery, () => {
  searchIndex.value = 0;
});

function openReverseSearch(): void {
  searchOpen.value = true;
  searchQuery.value = "";
  searchIndex.value = 0;
  void nextTick(() => searchInputRef.value?.focus());
}

function pickHistoryCommand(cmd: string, autoSend = false): void {
  searchOpen.value = false;
  if (autoSend && connState.value === "connected") {
    if (runningCmd.value) return;
    // 历史反搜直发沿用当前所选终端语言（Python 模式绝不强转 Bash），成功发送后清空输入框与游标防止回车二次误发
    if (sendCommand(cmd, { forceBash: false })) {
      historyCursor.value = -1;
      commandInput.value = "";
    }
    void nextTick(() => inputRef.value?.focus());
  } else {
    commandInput.value = cmd;
    void nextTick(() => inputRef.value?.focus());
  }
}

function handleSearchKeydown(ev: KeyboardEvent): void {
  if (ev.key === "Escape") {
    ev.preventDefault();
    searchOpen.value = false;
    void nextTick(() => inputRef.value?.focus());
    return;
  }
  if (ev.key === "ArrowDown") {
    ev.preventDefault();
    if (filteredHistory.value.length > 0) {
      searchIndex.value = (searchIndex.value + 1) % filteredHistory.value.length;
    }
    return;
  }
  if (ev.key === "ArrowUp") {
    ev.preventDefault();
    if (filteredHistory.value.length > 0) {
      searchIndex.value = (searchIndex.value - 1 + filteredHistory.value.length) % filteredHistory.value.length;
    }
    return;
  }
  if (ev.key === "Enter") {
    ev.preventDefault();
    const chosen = filteredHistory.value[searchIndex.value];
    if (chosen) pickHistoryCommand(chosen, false);
  }
}

function fillQuickCommand(cmd: string): void {
  language.value = "bash";
  commandInput.value = cmd;
  void nextTick(() => inputRef.value?.focus());
}

function startCmdTimer(): void {
  runningCmd.value = true;
  cmdElapsedSec.value = 0;
  stopCmdTimer(false);
  cmdTimer = window.setInterval(() => {
    cmdElapsedSec.value += 1;
  }, 1000);
}

function stopCmdTimer(resetRunning = true): void {
  if (cmdTimer !== null) {
    window.clearInterval(cmdTimer);
    cmdTimer = null;
  }
  if (resetRunning) {
    runningCmd.value = false;
  }
}

function handleTerminalScroll(): void {
  const el = scrollBoxRef.value;
  if (!el) return;
  userNearBottom.value = el.scrollHeight - el.scrollTop - el.clientHeight <= 40;
}

function jumpToBottom(): void {
  userNearBottom.value = true;
  void nextTick(() => {
    if (scrollBoxRef.value) {
      scrollBoxRef.value.scrollTo({ top: scrollBoxRef.value.scrollHeight, behavior: "smooth" });
    }
  });
}

function appendLine(kind: TerminalLine["kind"], text: string, meta?: string, forceScroll = false) {
  lineSeq += 1;
  lines.value.push({ id: lineSeq, kind, text, meta });
  if (lines.value.length > 400) {
    lines.value = lines.value.slice(-320);
  }
  if (forceScroll) userNearBottom.value = true;
  if (forceScroll || userNearBottom.value) {
    void nextTick(() => {
      if (scrollBoxRef.value && (forceScroll || userNearBottom.value)) {
        scrollBoxRef.value.scrollTop = scrollBoxRef.value.scrollHeight;
      }
    });
  }
}

function stopHeartbeat() {
  if (heartbeatTimer !== null) {
    window.clearInterval(heartbeatTimer);
    heartbeatTimer = null;
  }
}

function clearReconnectTimers() {
  if (reconnectTimer !== null) {
    window.clearTimeout(reconnectTimer);
    reconnectTimer = null;
  }
  if (reconnectTickTimer !== null) {
    window.clearInterval(reconnectTickTimer);
    reconnectTickTimer = null;
  }
}

function cancelAutoReconnect() {
  clearReconnectTimers();
  reconnectBanner.value = null;
  reconnectAttempts = 0;
}

function scheduleAutoReconnect(closeCode: number) {
  if (isUnmounted || manualDisconnect || isNodeStopped.value || !props.nodeId) return;
  clearReconnectTimers();
  if (reconnectAttempts >= RECONNECT_DELAYS_SEC.length) {
    reconnectBanner.value = {
      code: closeCode,
      attempt: reconnectAttempts,
      countdownSec: 0,
      exhausted: true
    };
    return;
  }
  const delaySec = RECONNECT_DELAYS_SEC[reconnectAttempts];
  const nextAttempt = reconnectAttempts + 1;
  reconnectAttempts = nextAttempt;
  reconnectBanner.value = {
    code: closeCode,
    attempt: nextAttempt,
    countdownSec: delaySec,
    exhausted: false
  };
  reconnectTickTimer = window.setInterval(() => {
    if (!reconnectBanner.value || reconnectBanner.value.countdownSec <= 1) {
      if (reconnectTickTimer !== null) {
        window.clearInterval(reconnectTickTimer);
        reconnectTickTimer = null;
      }
      return;
    }
    reconnectBanner.value = {
      ...reconnectBanner.value,
      countdownSec: reconnectBanner.value.countdownSec - 1
    };
  }, 1000);
  reconnectTimer = window.setTimeout(() => {
    clearReconnectTimers();
    if (!isUnmounted && !manualDisconnect && !isNodeStopped.value && props.nodeId) {
      void connectTerminal(true);
    }
  }, delaySec * 1000);
}

function disconnect(silent = false, isUserAction = true) {
  connectSeq += 1;
  if (ticketAbortCtrl) {
    ticketAbortCtrl.abort();
    ticketAbortCtrl = null;
  }
  if (isUserAction) {
    manualDisconnect = true;
    cancelAutoReconnect();
  }
  stopHeartbeat();
  stopCmdTimer(true);
  if (ws) {
    const current = ws;
    ws = null;
    try {
      current.close(1000, "主动断开交互终端");
    } catch {
      // 静默忽略已关闭句柄
    }
  }
  if (connState.value !== "idle") {
    connState.value = "idle";
    if (!silent) {
      appendLine("system", "已断开交互式终端会话。");
    }
  }
}

function buildWsUrl(nodeId: string, ticket: string): string {
  const httpUrl = new URL(
    resolveApiUrl(`/api/workbench/ws/${encodeURIComponent(nodeId)}`),
    window.location.href
  );
  httpUrl.protocol = httpUrl.protocol === "https:" ? "wss:" : "ws:";
  httpUrl.searchParams.set("ticket", ticket);
  return httpUrl.toString();
}

async function connectTerminal(isAutoRetry = false) {
  if (isUnmounted) return;
  if (!props.nodeId || isNodeStopped.value) {
    if (!isAutoRetry) {
      ui.notify(
        "error",
        "无法接入终端",
        isSshTarget.value ? "该自有主机当前已停用，请先恢复启用后重试" : "请先选择一台运行中的在线算力节点"
      );
    }
    return;
  }
  if (!isAutoRetry) {
    reconnectAttempts = 0;
    // 手动重连时立即清除旧倒计时横幅，防止新握手失败后页面滞留已停止计数的假自动重连横幅
    reconnectBanner.value = null;
  }
  clearReconnectTimers();
  manualDisconnect = false;
  // 递增连接代际号，彻底拦截任何在途旧握手归来后误建幽灵 WebSocket 与心跳
  disconnect(true, false);
  const mySeq = ++connectSeq;
  const targetNodeId = props.nodeId;
  connState.value = "connecting";
  appendLine(
    "system",
    isAutoRetry
      ? `正在执行第 ${reconnectAttempts} 次自动重连并恢复「${props.nodeLabel}」终端...`
      : `正在申请一次性安全票据并接入「${props.nodeLabel}」...`,
    undefined,
    true
  );

  const myTicketCtrl = new AbortController();
  ticketAbortCtrl = myTicketCtrl;
  try {
    const ticketRes = await apiFetch<StreamTicketRes>("/api/auth/stream-ticket", {
      method: "POST",
      body: { purpose: "workbench_ws" },
      signal: myTicketCtrl.signal
    });
    if (ticketAbortCtrl === myTicketCtrl) ticketAbortCtrl = null;
    if (isUnmounted || mySeq !== connectSeq || targetNodeId !== props.nodeId) return;
    const url = buildWsUrl(targetNodeId, ticketRes.ticket);
    const socket = new WebSocket(url);
    ws = socket;
    let lastPacketAt = performance.now();
    let pendingPingAt: number | null = null;
    let previousTick = performance.now();
    let allowedWakeRetry = true;

    socket.onopen = () => {
      if (isUnmounted || mySeq !== connectSeq || ws !== socket) {
        try {
          socket.close(1000, "过期连接自动回收");
        } catch {
          // 忽略已关句柄
        }
        return;
      }
      const wasRecovering = Boolean(reconnectBanner.value);
      connState.value = "connected";
      cancelAutoReconnect();
      stopHeartbeat();
      pendingPingAt = null;
      heartbeatTimer = window.setInterval(() => {
        if (ws !== socket || socket.readyState !== WebSocket.OPEN) return;
        const now = performance.now();
        const suspended = now - previousTick >= 45_000;
        previousTick = now;
        if (pendingPingAt !== null && suspended && allowedWakeRetry) {
          // 已发心跳后休眠，给尚未派发的响应一次宽限机会。
          pendingPingAt = null;
          allowedWakeRetry = false;
        }
        if (pendingPingAt !== null && heartbeatExpired(pendingPingAt, now)) {
          const wasRunning = runningCmd.value;
          appendLine(
            "error",
            wasRunning
              ? "终端 45 秒未收到响应，已断开过期连接；先前执行中的命令可能仍在远端节点继续运行，重连后请先检查进程状态。"
              : "终端 45 秒未收到响应，已断开过期连接。"
          );
          disconnect(true, false);
          connState.value = "error";
          scheduleAutoReconnect(1006);
          return;
        }
        if (pendingPingAt === null && now - lastPacketAt >= 15_000) {
          socket.send(JSON.stringify({ type: "ping" }));
          pendingPingAt = now;
        }
      }, 15_000);
      if (wasRecovering) {
        appendLine("system", "终端连接已自动恢复，可继续输入命令。", undefined, true);
      }
      void nextTick(() => inputRef.value?.focus());
    };

    socket.onmessage = (event) => {
      if (isUnmounted || mySeq !== connectSeq || ws !== socket) return;
      try {
        const frame = JSON.parse(String(event.data || "{}")) as WsServerFrame;
        lastPacketAt = performance.now();
        allowedWakeRetry = true;
        pendingPingAt = null;
        if (frame.type === "pong") return;
        if (frame.type === "clear") {
          stopCmdTimer(true);
          lines.value = [];
          appendLine("system", frame.message || "屏幕已清空", undefined, true);
          return;
        }
        if (frame.type === "system") {
          // 仅当服务端明确携带 done: true 或内置快捷指令回执时才解锁命令输入态，防止普通系统通知提前释放执行锁。
          const isCommandReceipt = frame.done === true || /内置快捷指令|正在断开交互终端/.test(frame.message || "");
          if (runningCmd.value && isCommandReceipt) stopCmdTimer(true);
          appendLine("system", frame.message || "终端消息");
          return;
        }
        if (frame.type === "error") {
          stopCmdTimer(true);
          appendLine("error", frame.message || "远端执行返回错误");
          return;
        }
        if (frame.type === "output") {
          stopCmdTimer(true);
          const meta = `退出码 ${frame.exit_code ?? 0}${
            frame.duration_ms !== undefined ? ` · ${frame.duration_ms} 毫秒` : ""
          }`;
          if (frame.stdout) {
            appendLine("stdout", frame.stdout, meta);
          }
          if (frame.stderr) {
            appendLine("stderr", frame.stderr, frame.stdout ? undefined : meta);
          }
          if (!frame.stdout && !frame.stderr) {
            appendLine("system", "命令已执行完毕（无输出内容）", meta);
          }
        }
      } catch {
        stopCmdTimer(true);
        appendLine("stdout", String(event.data || ""));
      }
    };

    socket.onerror = () => {
      if (isUnmounted || mySeq !== connectSeq || ws !== socket) return;
      stopCmdTimer(true);
      connState.value = "error";
      appendLine("error", "交互终端连接异常。");
    };

    socket.onclose = (ev) => {
      if (mySeq !== connectSeq || ws !== socket) return;
      stopHeartbeat();
      stopCmdTimer(true);
      ws = null;
      if (isUnmounted) return;
      if (connState.value !== "error") {
        connState.value = "idle";
      }
      if (!canReconnect(ev.code)) {
        cancelAutoReconnect();
        if (ev.code !== 1000) appendLine("error", "终端授权已失效，请重新登录后再连接。");
      } else if (!manualDisconnect) {
        const reason =
          ev.code === 1001
            ? "检测到服务端平滑重启（代码 1001），历史输出已保留"
            : `终端连接异常中断（代码 ${ev.code}）`;
        appendLine("system", reason);
        scheduleAutoReconnect(ev.code);
      }
    };
  } catch (err) {
    if (ticketAbortCtrl === myTicketCtrl) ticketAbortCtrl = null;
    if (isUnmounted || mySeq !== connectSeq || myTicketCtrl.signal.aborted) return;
    connState.value = "error";
    const msg = err instanceof Error ? err.message : "申请终端票据失败";
    appendLine("error", `接入失败：${msg}`);
    if (err instanceof ApiError && !canReconnect(err.status)) {
      cancelAutoReconnect();
      ui.notify("error", "终端授权失败", msg);
    } else if (isAutoRetry) {
      scheduleAutoReconnect(1006);
    } else {
      ui.notify("error", "终端接入失败", msg);
    }
  }
}

function recordHistory(cmd: string): void {
  const deduped = [cmd, ...historyList.value.filter((c) => c !== cmd)].slice(0, MAX_HISTORY_ITEMS);
  historyList.value = deduped;
  persistHistory(deduped);
}

function cancelCommand() {
  if (!runningCmd.value) return;
  if (ws?.readyState !== WebSocket.OPEN) {
    stopCmdTimer(true);
    return;
  }
  try {
    ws.send(JSON.stringify({ type: "cancel" }));
  } catch (err) {
    stopCmdTimer(true);
    appendLine("error", `发送取消指令失败：${err instanceof Error ? err.message : "连接已中断"}`);
  }
}

function sendCommand(rawCmd?: string, options?: { forceBash?: boolean }): boolean {
  const cmd = (rawCmd ?? commandInput.value).trim();
  if (!cmd || runningCmd.value) return false;
  if (!ws || ws.readyState !== WebSocket.OPEN) {
    ui.notify("info", "终端尚未连接", "请先点击「连接终端」建立会话");
    return false;
  }
  const selectedLanguage = commandLanguage(language.value, Boolean(options?.forceBash));
  appendLine("input", `[${selectedLanguage}] $ ${cmd}`, undefined, true);
  startCmdTimer();
  try {
    ws.send(
      JSON.stringify({
        type: "exec",
        command: cmd,
        language: selectedLanguage
      })
    );
  } catch (err) {
    stopCmdTimer(true);
    const reason = err instanceof Error ? err.message : "终端连接已断开";
    appendLine("error", `发送命令失败：${reason}`);
    ui.notify("error", "命令发送失败", reason);
    return false;
  }
  // Python 模式下点击快捷排障（强制 Bash）不写入交互历史，避免后续按上键或反搜直发把 Shell 命令误送给 Python 解释器
  if (!(options?.forceBash && language.value !== "bash")) {
    recordHistory(cmd);
  }
  if (rawCmd === undefined) {
    historyCursor.value = -1;
    commandInput.value = "";
  }
  return true;
}

function handleInputKeydown(ev: KeyboardEvent) {
  if (ev.isComposing || ev.keyCode === 229) return;
  if ((ev.ctrlKey || ev.metaKey) && ev.key.toLowerCase() === "l") {
    ev.preventDefault();
    lines.value = [];
    userNearBottom.value = true;
    return;
  }
  if ((ev.ctrlKey || ev.metaKey) && ev.key.toLowerCase() === "r") {
    ev.preventDefault();
    openReverseSearch();
    return;
  }
  if (ev.key === "Enter") {
    ev.preventDefault();
    sendCommand();
    return;
  }
  if (ev.key === "ArrowUp") {
    if (historyList.value.length === 0) return;
    ev.preventDefault();
    const nextIdx = Math.min(historyList.value.length - 1, historyCursor.value + 1);
    historyCursor.value = nextIdx;
    commandInput.value = historyList.value[nextIdx] || "";
    return;
  }
  if (ev.key === "ArrowDown") {
    if (historyCursor.value < 0) return;
    ev.preventDefault();
    const nextIdx = historyCursor.value - 1;
    historyCursor.value = nextIdx;
    commandInput.value = nextIdx >= 0 ? historyList.value[nextIdx] || "" : "";
  }
}

watch(
  [() => props.nodeId, isNodeStopped],
  ([node], [previousNode]) => {
    disconnect(true, true);
    if (node === previousNode) return;
    lines.value = [];
    userNearBottom.value = true;
  }
);

onBeforeUnmount(() => {
  isUnmounted = true;
  disconnect(true, true);
});

const statusMeta = computed(() => {
  if (connState.value === "connected") {
    return { tone: "success" as const, label: "已连通", pulse: true };
  }
  if (connState.value === "connecting") {
    return { tone: "info" as const, label: "握手中", pulse: true };
  }
  if (connState.value === "error") {
    return { tone: "danger" as const, label: "连接异常", pulse: false };
  }
  return { tone: "neutral" as const, label: "未连接", pulse: false };
});
</script>

<template>
  <div class="interactive-console nexus-card relative flex min-w-0 flex-col overflow-hidden">
    <!-- 顶部终端工具条 -->
    <div
      class="console-tools flex flex-wrap items-center justify-between gap-3 border-b border-nexus-border px-4 py-3"
    >
      <div class="console-title flex min-w-0 flex-wrap items-center gap-2">
        <span class="console-mark"><Terminal aria-hidden="true" /></span>
        <div class="console-target">
          <h3 class="text-sm font-semibold text-nexus-text">原生加密交互终端</h3>
          <span class="text-xs text-nexus-secondary">{{ nodeLabel || "未选节点" }}</span>
        </div>
        <StatusBadge
          :tone="statusMeta.tone"
          :label="statusMeta.label"
          :dot="true"
          :pulse="statusMeta.pulse"
          size="xs"
        />
        <span
          v-if="runningCmd"
          class="inline-flex items-center gap-1 rounded-full border border-sky-500/35 bg-sky-500/10 px-2 py-0.5 font-mono text-[10px] text-sky-600 dark:text-sky-300"
        >
          执行中 · {{ cmdElapsedSec }} 秒
          <button type="button" class="ml-2 underline" @click="cancelCommand">取消执行</button>
        </span>
      </div>

      <div class="console-actions flex flex-wrap items-center gap-1.5">
        <div class="console-languages inline-flex rounded-lg border border-nexus-border bg-nexus-surface p-0.5 text-[11px]" role="group" aria-label="终端语言">
          <button
            v-for="lang in (['bash', 'python'] as const)"
            :key="lang"
            type="button"
            class="rounded-md px-2 py-0.5 font-mono transition"
            :class="
              language === lang
                ? 'bg-sky-500/15 font-semibold text-sky-600 dark:text-sky-300'
                : 'text-nexus-muted hover:text-nexus-text'
            "
            :aria-pressed="language === lang"
            @click="language = lang"
          >
            {{ lang === "bash" ? "脚本（bash）" : "脚本（python）" }}
          </button>
        </div>

        <button
          v-if="connState !== 'connected'"
          type="button"
          :disabled="!nodeId || isNodeStopped || connState === 'connecting'"
          class="nexus-btn-primary px-3 py-1.5"
          @click="void connectTerminal(false)"
        >
          <PlugZap class="h-3.5 w-3.5" />
          {{ connState === "connecting" ? "连接中..." : "连接终端" }}
        </button>
        <button
          v-else
          type="button"
          class="inline-flex items-center gap-1 rounded-xl border border-rose-500/35 bg-rose-500/10 px-3 py-1.5 text-xs font-medium text-rose-600 transition hover:bg-rose-500/18 dark:text-rose-300"
          @click="disconnect(false, true)"
        >
          <Plug class="h-3.5 w-3.5" />
          断开连接
        </button>
        <CopyButton
          v-if="lines.length > 0"
          :text="allLinesText"
          label="复制记录"
          toast-target="终端输出"
          size="xs"
        />
        <button
          type="button"
          title="重连终端"
          aria-label="重连终端"
          :disabled="!nodeId || isNodeStopped || connState === 'connecting'"
          class="rounded-lg border border-nexus-border bg-nexus-surface p-1.5 text-nexus-muted transition hover:text-nexus-text disabled:opacity-40"
          @click="void connectTerminal(false)"
        >
          <RotateCcw class="h-3.5 w-3.5" />
        </button>
        <button
          type="button"
          title="清空屏幕记录（Ctrl+L）"
          aria-label="清空屏幕记录（Ctrl+L）"
          class="rounded-lg border border-nexus-border bg-nexus-surface p-1.5 text-nexus-muted transition hover:text-nexus-text"
          @click="lines = []; userNearBottom = true"
        >
          <Trash2 class="h-3.5 w-3.5" />
        </button>
      </div>
    </div>

    <!-- 6 枚快捷排障芯片（移动端触控热区 ≥36px 防误触，点击名称填入微调，点击三角直接执行） -->
    <div
      class="console-shortcuts flex flex-wrap items-center gap-2 border-b border-nexus-border bg-nexus-bg/60 px-3.5 py-2 text-[11px] sm:gap-1.5 sm:px-4"
    >
      <span class="font-medium text-nexus-secondary">快捷排障</span>
      <div
        v-for="item in quickCommands"
        :key="item.label"
        class="inline-flex items-center overflow-hidden rounded-lg border border-nexus-border bg-nexus-surface"
      >
        <button
          type="button"
          :title="`点击填入输入框：${item.cmd}`"
          class="inline-flex min-h-[36px] items-center px-2.5 py-1.5 text-nexus-text transition hover:bg-sky-500/10 hover:text-sky-600 dark:hover:text-sky-300 sm:min-h-[28px] sm:px-2 sm:py-0.5"
          @click="fillQuickCommand(item.cmd)"
        >
          {{ item.label }}
        </button>
        <button
          type="button"
          :disabled="runningCmd || connState !== 'connected'"
          :title="`立即执行：${item.cmd}`"
          class="inline-flex min-h-[36px] min-w-[34px] items-center justify-center border-l border-nexus-border px-2.5 py-1.5 text-emerald-600 transition hover:bg-emerald-500/15 disabled:cursor-not-allowed disabled:opacity-35 dark:text-emerald-400 sm:min-h-[28px] sm:min-w-0 sm:px-1.5 sm:py-0.5"
          @click="sendCommand(item.cmd, { forceBash: true })"
        >
          <Play class="h-3 w-3 sm:h-2.5 sm:w-2.5" />
        </button>
      </div>

      <button
        type="button"
        title="按 Ctrl+R 反向搜索本地历史命令（最多保存 50 条）"
        class="ml-auto inline-flex min-h-[36px] items-center gap-1 rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 font-mono text-[11px] text-nexus-muted transition hover:border-sky-500/40 hover:text-nexus-text sm:min-h-[28px] sm:px-2 sm:py-0.5 sm:text-[10px]"
        @click="openReverseSearch"
      >
        <Search class="h-3 w-3 text-sky-500" />
        历史反搜（Ctrl+R · {{ historyList.length }}）
      </button>
    </div>

    <!-- Ctrl+R 极客反向搜索历史命令浮条 -->
    <div
      v-if="searchOpen"
      class="space-y-2 border-b border-sky-500/35 bg-slate-900/95 px-4 py-2.5 text-xs text-slate-200"
    >
      <div class="flex items-center gap-2">
        <Search class="h-3.5 w-3.5 shrink-0 text-sky-400" />
        <span class="shrink-0 font-mono text-[11px] text-sky-300">历史反搜：</span>
        <input
          ref="searchInputRef"
          v-model="searchQuery"
          aria-label="历史命令关键词"
          type="text"
          placeholder="输入关键词筛选历史命令（↑/↓ 选择 · 回车填入 · Esc 关闭）..."
          class="min-w-0 flex-1 rounded-lg border border-slate-700 bg-slate-950 px-2.5 py-1 font-mono text-[11px] text-slate-100 outline-none focus:border-sky-500"
          @keydown="handleSearchKeydown"
        />
        <button
          type="button"
          class="rounded p-1 text-slate-400 hover:text-white"
          aria-label="关闭历史搜索"
          @click="searchOpen = false"
        >
          <X class="h-3.5 w-3.5" />
        </button>
      </div>
      <div v-if="filteredHistory.length === 0" class="text-[11px] text-slate-400">
        暂无匹配的历史命令记录。
      </div>
      <div v-else class="max-h-36 space-y-1 overflow-y-auto">
        <div
          v-for="(cmd, idx) in filteredHistory"
          :key="cmd"
          class="flex items-center justify-between gap-2 rounded-lg px-2.5 py-1 font-mono text-[11px] transition"
          :class="idx === searchIndex ? 'bg-sky-500/20 text-sky-200' : 'text-slate-300 hover:bg-slate-800'"
        >
          <button type="button" class="min-w-0 flex-1 truncate text-left" @click="pickHistoryCommand(cmd, false)">
            {{ cmd }}
          </button>
          <button
            v-if="connState === 'connected'"
            type="button"
            :disabled="runningCmd"
            :title="runningCmd ? '当前命令正在执行，请等待完成或先取消执行' : '立即按当前终端语言发送该历史命令'"
            class="shrink-0 rounded bg-emerald-600/80 px-2 py-0.5 text-[10px] font-sans font-medium text-white hover:bg-emerald-500 disabled:cursor-not-allowed disabled:opacity-45"
            @click="pickHistoryCommand(cmd, true)"
          >
            直发
          </button>
        </div>
      </div>
    </div>

    <!-- 服务端平滑重启或网络抖动自愈横幅（指数退避自动重连 + 一键立即重连） -->
    <div
      v-if="reconnectBanner"
      class="flex flex-wrap items-center justify-between gap-2 border-b border-amber-500/35 bg-amber-500/12 px-4 py-2 text-[11px] text-amber-900 dark:text-amber-200"
    >
      <div class="flex items-center gap-1.5">
        <AlertTriangle class="h-3.5 w-3.5 shrink-0 text-amber-500" />
        <span v-if="!reconnectBanner.exhausted">
          {{
            reconnectBanner.code === 1001
              ? "服务端正在平滑重启，历史终端输出已完好保留"
              : `终端连接意外中断（代码 ${reconnectBanner.code}）`
          }}，将在 <strong class="font-mono">{{ reconnectBanner.countdownSec }}</strong> 秒后执行第 {{ reconnectBanner.attempt }}/3 次自动重连...
        </span>
        <span v-else>
          已尝试 3 次自动重连均未接通，请确认节点在线后手动重连。
        </span>
      </div>
      <div class="flex items-center gap-1.5">
        <button
          type="button"
          :disabled="!nodeId || isNodeStopped || connState === 'connecting'"
          class="rounded-lg bg-amber-600 px-2.5 py-0.5 text-[11px] font-semibold text-white hover:bg-amber-500 disabled:cursor-not-allowed disabled:opacity-45"
          @click="void connectTerminal(false)"
        >
          立即重连
        </button>
        <button
          v-if="!reconnectBanner.exhausted"
          type="button"
          class="rounded-lg border border-amber-500/40 bg-nexus-surface px-2 py-0.5 text-[11px] text-nexus-text hover:border-amber-500"
          @click="cancelAutoReconnect"
        >
          取消
        </button>
      </div>
    </div>

    <!-- 深色终端输出滚屏区（带智能滚底锁与亮色柔化外框，兼容 1280×720 + 125% 矮屏） -->
    <div class="relative border-t border-slate-300/70 dark:border-slate-800">
      <div
        ref="scrollBoxRef"
        role="region"
        aria-label="交互式终端输出"
        tabindex="0"
        class="console-screen space-y-2 overflow-y-auto p-4 font-mono text-xs leading-relaxed text-slate-200"
        @scroll="handleTerminalScroll"
      >
        <div v-if="lines.length === 0" class="console-welcome">
          <span><Terminal aria-hidden="true" /></span>
          <p v-if="connState === 'connected'">终端已连接，等待输出。</p>
          <p v-else-if="isNodeStopped || !nodeId">请选择在线节点后连接终端。</p>
          <p v-else>点击「连接终端」，通过{{ isSshTarget ? "自有主机加密通道" : "一次性短时票据" }}建立交互会话。</p>
          <p>切换到文件管理时会保留当前连接。</p>
          <div><kbd>Ctrl + R</kbd> 搜索历史 <kbd>Ctrl + L</kbd> 清屏</div>
        </div>
        <div v-for="line in lines" :key="line.id" class="space-y-0.5">
          <pre
            class="whitespace-pre-wrap break-all"
            :class="{
              'text-sky-300': line.kind === 'system',
              'font-semibold text-emerald-300': line.kind === 'input',
              'text-slate-100': line.kind === 'stdout',
              'text-amber-300': line.kind === 'stderr',
              'text-rose-400': line.kind === 'error'
            }"
          >{{ line.text }}</pre>
          <div v-if="line.meta" class="text-[11px] text-slate-400">
            {{ line.meta }}
          </div>
        </div>
      </div>

      <button
        v-if="!userNearBottom && lines.length > 0"
        type="button"
        class="absolute bottom-3 right-4 inline-flex items-center gap-1 rounded-full border border-sky-500/40 bg-slate-900/95 px-3 py-1 text-[11px] font-medium text-sky-300 shadow-lg backdrop-blur transition hover:bg-slate-800"
        @click="jumpToBottom"
      >
        <ArrowDown class="h-3.5 w-3.5" />
        回到底部
      </button>
    </div>

    <!-- 底部命令输入栏 -->
    <div class="console-entry flex items-center gap-2 border-t border-nexus-border bg-nexus-surface p-3">
      <span class="shrink-0 font-mono text-xs font-semibold text-sky-600 dark:text-sky-400">
        $
      </span>
      <input
        ref="inputRef"
        v-model="commandInput"
        aria-label="远端命令"
        type="text"
        :disabled="runningCmd || connState !== 'connected'"
        placeholder="输入远端命令并回车发送（↑/↓ 翻历史 · Ctrl+R 反搜 · Ctrl+L 清屏）..."
        class="nexus-input min-w-0 flex-1 bg-nexus-bg font-mono text-xs disabled:opacity-50"
        spellcheck="false" autocapitalize="off"
        @keydown="handleInputKeydown"
      />
      <button
        type="button"
        :disabled="runningCmd || connState !== 'connected' || !commandInput.trim()"
        class="nexus-btn-primary shrink-0 px-3.5 py-2"
        @click="sendCommand()"
      >
        <Send class="h-3.5 w-3.5" />
        发送
      </button>
    </div>
  </div>
</template>

<style scoped>
.interactive-console { container: console / inline-size; overflow-wrap: anywhere; }
.console-tools { background: linear-gradient(108deg,var(--nexus-accent-soft), transparent 25rem); }
.console-mark, .console-welcome > span {
  flex: none;
  display: grid;
  place-items: center;
  width: 2rem;
  height: 2rem;
  border-radius: .625rem;
  color: var(--nexus-accent);
  background: var(--nexus-surface);
  border: 1px solid var(--nexus-border);
}
.console-mark svg { width: 1.125rem; height: 1.125rem; }
.console-target { flex: 1 1 10rem; min-width: 0; }
.console-languages { gap: .125rem; padding: .1875rem; }
.console-languages button[aria-pressed="true"] { color: var(--nexus-accent); background: var(--nexus-accent-soft); }
.console-actions > button[title] { min-width: var(--nexus-control-size); }
.console-shortcuts button { min-height: 2rem; font-size: var(--work-small); }
.console-shortcuts > div { max-width: 100%; }
.console-welcome {
  display: flex;
  flex-direction: column;
  justify-content: center;
  align-items: center;
  text-align: center;
  color: var(--console-text);
  font: 500 var(--work-label)/1.6 var(--nexus-display);
  gap: .375rem;
  min-height: 100%;
}
.console-welcome > span {
  margin-bottom: .5rem;
  width: 3rem;
  height: 3rem;
  border-radius: .875rem;
  background: #193455;
  color: #8ad9ff;
  border-color: #396088;
}
.console-welcome > div { margin-top: .625rem; display: flex; align-items: center; flex-wrap: wrap; justify-content: center; gap: .5rem; font-size: var(--work-small); }
.console-welcome kbd { color: #b5d8ff; border: 1px solid #415b7e; background: var(--console-bar); padding: .125rem .4rem; border-radius: .375rem; }
.console-screen:focus-visible { outline: 2px solid #60afff; outline-offset: -2px; }
.console-entry { background: var(--console-bar); border-color: var(--console-border); }
.console-entry > span { color: #74e0c4; }
.console-entry input {
  color-scheme: dark;
  color: white;
  border-color: #456181;
  background: var(--console-bg);
  caret-color: #74e0c4;
}
.console-entry input::placeholder { color: #adc1d9; }
.console-entry input:disabled { opacity: .85; }
.console-entry input:focus { border-color: #7bb9ff; }
.console-entry input:focus-visible { outline: 2px solid #7bb9ff; outline-offset: -2px; }
.console-screen {
  height: clamp(18rem, 43dvh, 32rem);
  background: radial-gradient(ellipse at top left, #16315a80, transparent 25rem), var(--console-bg);
  scrollbar-color: #415673 var(--console-bg);
}
.console-tools > div { min-width: 0; }
.console-tools button { min-height: var(--nexus-control-size); }
@container console (max-width: 38rem) {
  .console-actions { width: 100%; }
  .console-languages { width: 100%; }
  .console-languages button { flex: 1; }
  .console-actions > button:first-of-type { flex: 1; }
  .console-title { width: 100%; }
  .console-shortcuts > span { width: 100%; }
  .console-shortcuts > div { flex: 1 1 8rem; }
  .console-shortcuts > div button:first-child { flex: 1; }
}
@media (max-width: 639px), (pointer: coarse) {
  .interactive-console button { min-height: 44px; min-width: 44px; }
  .console-tools button[aria-pressed] { padding-inline: 6px; }
  .console-tools > div:first-child { flex-wrap: wrap; }
  .console-entry .nexus-input { min-height: 44px; font-size: max(16px, var(--work-label)); }
}
</style>
