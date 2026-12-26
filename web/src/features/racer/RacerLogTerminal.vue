<script setup lang="ts">
// 实时抢卡日志流终端（深空统一质感、高对比连通徽章、实时探测脉冲底栏与关键词筛选）
import { computed, nextTick, onBeforeUnmount, ref, watch } from "vue";
import { Activity, RefreshCw, Search, Terminal, Timer, Trash2, Wifi, WifiOff, X } from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import { getStoredToken, handleUnauthorizedResponse } from "@/shared/api/client";
import { useEventStream } from "@/shared/api/useEventStream";
import CopyButton from "@/shared/components/CopyButton.vue";
import { useUiStore } from "@/shared/stores/uiStore";
import { maskAccountAlias, maskPrivacyText, type PrivacyMaskTarget } from "@/shared/utils/format";

type RacerLogEntry = components["schemas"]["RacerLogEntry"];

const props = defineProps<{
  mode: "simulation" | "live";
  /** 外部注入的历史任务日志（用于切换任务回看） */
  seedLogs?: RacerLogEntry[];
  taskId: string | null;
  winDurations: ReadonlyMap<string, string>;
  taskName?: string;
  /** 当前运行中的抢卡任务数量 */
  runningCount?: number;
  /** 当前活跃任务摘要（如目标卡型与通道） */
  activeSummary?: string;
  inFlight?: number;
  peakConcurrency?: number;
  queued?: boolean;
  draining?: boolean;
  pendingWinner?: boolean;
  waitingLabel?: string;
  /** 最近一条活跃任务的创建时间（用于实时计时） */
  activeStartedAt?: string;
  /** 服务端正在清空实时事件流 */
  clearing?: boolean;
  /** 外部通知同步清屏的递增令牌 */
  clearToken?: number;
  /** 隐私打码已知脱敏实体（账号别名、邮箱等） */
  privacyTargets?: ReadonlyArray<PrivacyMaskTarget>;
}>();

const ui = useUiStore();

const emit = defineEmits<{
  (e: "task-event", entry: Partial<RacerLogEntry>): void;
  (e: "stream-ready"): void;
  (e: "stream-gap"): void;
  (e: "clear-events"): void;
  (e: "show-all"): void;
}>();

interface DisplayLogChannelBadge {
  kind: "async" | "fallback" | "sync";
  label: string;
}

interface DisplayLogLine {
  repeatCount: number;
  uid: string;
  seq: number;
  timeMs: number;
  insertOrder: number;
  type: string;
  message: string;
  region?: string;
  taskId?: string;
  attempt?: number;
  timestamp: string;
  channelBadge?: DisplayLogChannelBadge;
}

function detectChannelBadge(message: string): DisplayLogChannelBadge | undefined {
  if (!message) return undefined;
  if (/(?:降级|回退)[^\n，。；]{0,12}(?:同步通道|同步接口)/.test(message)) {
    return { kind: "fallback", label: "同步回退" };
  }
  if (/异步通道|异步公开接口|async_v1beta/i.test(message)) {
    return { kind: "async", label: "异步通道" };
  }
  if (/同步通道|sync_tunnel/i.test(message)) {
    return { kind: "sync", label: "同步通道" };
  }
  return undefined;
}

const liveLines = ref<DisplayLogLine[]>([]);
// 维护 uid -> 下标索引与帧级批处理队列：常态递增日志 O(1) 尾部追加，批量合并高频 SSE 事件减少响应式重算
const liveLineIndex = new Map<string, number>();
let pendingLineBatch: Array<{ entry: Partial<RacerLogEntry>; fallbackType: string }> = [];
let flushRafId: number | null = null;
let nextInsertOrder = 1;

function compareDisplayLines(a: DisplayLogLine, b: DisplayLogLine): number {
  if (a.timeMs !== b.timeMs) return a.timeMs - b.timeMs;
  if (a.seq > 0 && b.seq > 0 && a.seq !== b.seq) return a.seq - b.seq;
  return a.insertOrder - b.insertOrder;
}

function rebuildLiveLineIndex(list: DisplayLogLine[]): void {
  liveLineIndex.clear();
  for (let i = 0; i < list.length; i += 1) {
    liveLineIndex.set(list[i].uid, i);
  }
}

function cancelPendingFlush(): void {
  if (flushRafId !== null && typeof window !== "undefined" && typeof window.cancelAnimationFrame === "function") {
    window.cancelAnimationFrame(flushRafId);
  }
  flushRafId = null;
  pendingLineBatch = [];
}
const filterKeyword = ref("");
const outcomeLabels = {
  pending: "待核对",
  capacity: "无库存",
  allocated: "分配成功",
  skipped: "未执行"
} as const;
type OutcomeFilter = keyof typeof outcomeLabels;
const cardEventLabels: Record<string, string | undefined> = {
  gpu_attempt: "开始尝试",
  gpu_no_capacity: outcomeLabels.capacity,
  gpu_receipt: outcomeLabels.allocated,
  gpu_error: "申请异常",
  gpu_checked_idle: "复核无卡",
  gpu_skipped: outcomeLabels.skipped
};
const outcomeFilter = ref<OutcomeFilter | null>(null);
const selectedRegion = ref("");
watch(() => props.taskId, () => {
  outcomeFilter.value = null;
  selectedRegion.value = "";
});
const autoScroll = ref(true);
const logViewport = ref<HTMLElement | null>(null);
const nowTick = ref(Date.now());

const tickTimer = window.setInterval(() => {
  if ((props.runningCount ?? 0) > 0) {
    nowTick.value = Date.now();
  }
}, 1000);

onBeforeUnmount(() => {
  window.clearInterval(tickTimer);
  cancelPendingFlush();
});

const elapsedText = computed(() => {
  if (!props.activeStartedAt || (props.runningCount ?? 0) <= 0) return "";
  const startMs = Date.parse(props.activeStartedAt);
  if (!Number.isFinite(startMs)) return "";
  const sec = Math.max(0, Math.floor((nowTick.value - startMs) / 1000));
  if (sec < 60) return `${sec} 秒`;
  const min = Math.floor(sec / 60);
  const rem = sec % 60;
  return `${min} 分 ${rem} 秒`;
});

function sortLinesStable(list: DisplayLogLine[]): void {
  list.sort(compareDisplayLines);
}

function toLine(entry: Partial<RacerLogEntry>, insertOrder: number, fallbackType = "info"): DisplayLogLine | undefined {
  if (entry.type === "concurrency") return;
  const msg = typeof entry.message === "string" ? entry.message.trim() : "";
  if (!msg) return;
  const seq = typeof entry.seq === "number" ? entry.seq : 0;
  const ts = entry.last_timestamp || entry.timestamp || new Date().toISOString();
  const parsedMs = Date.parse(ts);
  const timeMs = Number.isFinite(parsedMs) ? parsedMs : Date.now();
  // 同一等待记录的新 SSE 帧使用最新游标，但按原始序号更新同一行。
  const uid = seq > 0 && (entry.type === "round_waiting" || entry.type === "account_isolated")
    ? JSON.stringify([entry.event_source, entry.task_id, entry.first_seq || seq, entry.type, entry.account_id])
    : JSON.stringify([entry.event_source, entry.task_id, seq, ts, entry.type, entry.account_id, entry.region, msg]);
  return {
    uid,
    repeatCount: entry.repeat_count ?? 1,
    seq,
    timeMs,
    insertOrder,
    type: entry.type || fallbackType,
    message: msg,
    region: entry.region || undefined,
    taskId: entry.task_id || undefined,
    attempt: typeof entry.attempt === "number" ? entry.attempt : undefined,
    timestamp: ts,
    channelBadge: detectChannelBadge(msg)
  };
}

function flushPendingLines(): void {
  flushRafId = null;
  if (pendingLineBatch.length === 0) return;
  const batch = pendingLineBatch;
  pendingLineBatch = [];

  const list = liveLines.value.slice();
  let needsSort = false;
  let changed = false;

  for (const item of batch) {
    const line = toLine(item.entry, nextInsertOrder++, item.fallbackType);
    if (!line) continue;
    const existingIdx = liveLineIndex.get(line.uid);
    if (existingIdx !== undefined && list[existingIdx]?.uid === line.uid) {
      if (list[existingIdx].seq >= line.seq) continue;
      list[existingIdx] = line;
      needsSort = true;
      changed = true;
    } else {
      const tail = list[list.length - 1];
      if (!tail || compareDisplayLines(tail, line) <= 0) {
        liveLineIndex.set(line.uid, list.length);
        list.push(line);
      } else {
        list.push(line);
        needsSort = true;
      }
      changed = true;
    }
  }

  if (!changed) return;
  if (needsSort) {
    sortLinesStable(list);
  }
  if (list.length > 400) {
    list.splice(0, list.length - 400);
    needsSort = true;
  }
  if (needsSort) {
    rebuildLiveLineIndex(list);
  }
  liveLines.value = list;
}

function pushLine(entry: Partial<RacerLogEntry>, fallbackType: string): void {
  pendingLineBatch.push({ entry, fallbackType });
  if (typeof window !== "undefined" && typeof window.requestAnimationFrame === "function") {
    if (flushRafId === null) {
      flushRafId = window.requestAnimationFrame(flushPendingLines);
    }
    return;
  }
  flushPendingLines();
}

// 父组件按模式重建终端。来自已替换会话的迟到撤销不能注销新会话。
let streamSession = "";
const stream = useEventStream<Partial<RacerLogEntry>>({
  url: `/api/racer/stream?mode=${props.mode}&replay=120`,
  purpose: "racer_sse",
  onTicketRequest: () => { streamSession = getStoredToken(); },
  autoConnect: true,
  events: ["ready", "racer", "shutdown", "gap", "session_revoked"],
  onMessage: (env) => {
    if (env.event === "session_revoked") {
      const current = getStoredToken();
      if (current && current !== streamSession) {
        void stream.reconnect();
      } else {
        stream.disconnect();
        handleUnauthorizedResponse(401, streamSession);
      }
      return;
    }
    if (env.event === "gap") {
      emit("stream-gap");
      return;
    }
    if (env.event === "shutdown") {
      pushLine(
        {
          type: "warn",
          message: "服务端正在平滑重启或升级，实时事件流将在数秒内自动续连…",
          timestamp: new Date().toISOString()
        },
        "warn"
      );
      return;
    }
    const data = env.data;
    if (!data || typeof data !== "object") return;
    if (env.event === "ready") emit("stream-ready");
    pushLine(data, env.event === "ready" ? "stream_ready" : "probe");
    // 并发计数也可随普通事件到达，纯状态事件没有正文。
    if (env.event === "racer") emit("task-event", data);
  }
});

const scopedLines = computed(() => {
  const seeds = props.seedLogs ?? [];
  if (seeds.length === 0) {
    if (!props.taskId) return liveLines.value;
    return liveLines.value.filter((line) => line.taskId === props.taskId);
  }
  const lines = new Map<string, DisplayLogLine>();
  const keepNewest = (line: DisplayLogLine) => {
    const previous = lines.get(line.uid);
    if (!previous || line.seq > previous.seq) lines.set(line.uid, line);
  };
  for (const [index, entry] of seeds.entries()) {
    if (props.taskId && entry.task_id && entry.task_id !== props.taskId) continue;
    const line = toLine(entry, index);
    if (line) keepNewest(line);
  }
  for (const line of liveLines.value) {
    if (!props.taskId || line.taskId === props.taskId) keepNewest(line);
  }
  const sorted = Array.from(lines.values());
  sortLinesStable(sorted);
  return sorted.slice(props.taskId ? -500 : -400);
});

const regionOptions = computed(() => Array.from(new Set(scopedLines.value.flatMap(line =>
  line.region && cardEventLabels[line.type] ? [line.region] : []
))));
watch(regionOptions, regions => {
  if (regions.length < 2 || !regions.includes(selectedRegion.value)) selectedRegion.value = "";
});
const regionLines = computed(() => selectedRegion.value
  ? scopedLines.value.filter(line => line.region === selectedRegion.value)
  : scopedLines.value);

function outcomeOf(line: DisplayLogLine): OutcomeFilter | null {
  if (line.type === "gpu_receipt") return "allocated";
  if (line.type === "gpu_skipped") return "skipped";
  if (line.type === "gpu_no_capacity") return "capacity";
  if (line.type === "release_unconfirmed" || line.type === "review_alert") return "pending";
  if (line.type === "no_capacity" || (line.type === "probe_error" && /无空闲|没有空闲|无库存|暂无库存/.test(line.message))) return "capacity";
  return null;
}

const outcomes = computed(() => {
  const counts = { pending: 0, capacity: 0, allocated: 0, skipped: 0 };
  for (const line of regionLines.value) {
    const outcome = outcomeOf(line);
    if (outcome) counts[outcome]++;
  }
  return counts;
});

watch(outcomes, counts => {
  if (outcomeFilter.value && !counts[outcomeFilter.value]) outcomeFilter.value = null;
});

function toggleOutcome(value: OutcomeFilter): void {
  outcomeFilter.value = outcomeFilter.value === value ? null : value;
}

const visibleLines = computed(() => {
  const search = filterKeyword.value.trim().toLowerCase();
  const scoped = outcomeFilter.value ? regionLines.value.filter(line => outcomeOf(line) === outcomeFilter.value) : regionLines.value;
  if (!search) return scoped;
  const terms = search.split(/\s+/);
  return scoped.filter(line => {
    const renderedMsg = renderLogMessage(line, !props.taskId);
    const text = [line.region, line.channelBadge?.label, renderedMsg, line.type, cardEventLabels[line.type]].join(" ").toLowerCase();
    return terms.every(term => text.includes(term));
  });
});

function pauseWhenScrolledUp() {
  const el = logViewport.value;
  if (el && el.scrollHeight - el.scrollTop - el.clientHeight > 36) autoScroll.value = false;
}

watch(
  // 日志满 400 行后长度不再变化，改为跟踪最后一行，保证持续自动滚到底。
  () => [autoScroll.value, visibleLines.value.length, visibleLines.value[visibleLines.value.length - 1]?.uid] as const,
  async () => {
    if (!autoScroll.value) return;
    await nextTick();
    if (autoScroll.value && logViewport.value) {
      logViewport.value.scrollTop = logViewport.value.scrollHeight;
    }
  },
  { immediate: true }
);

const streamBadge = computed(() => {
  if (stream.status.value === "open") {
    return {
      label: "实时流已连通",
      dotClass: "bg-emerald-400 animate-pulse",
      pillClass: "border-emerald-400/35 bg-emerald-500/15 text-emerald-300"
    };
  }
  if (stream.status.value === "connecting") {
    return {
      label: "连接事件流中",
      dotClass: "bg-amber-400 animate-pulse",
      pillClass: "border-amber-400/35 bg-amber-500/15 text-amber-300"
    };
  }
  if (stream.status.value === "reconnecting") {
    const stepText = stream.retryCount.value > 0 ? ` (${stream.retryCount.value}/${stream.maxRetries})` : "";
    return {
      label: `重连中${stepText}`,
      dotClass: "bg-amber-400 animate-pulse",
      pillClass: "border-amber-400/35 bg-amber-500/15 text-amber-300"
    };
  }
  if (stream.status.value === "error") {
    return {
      label: "流连接中断",
      dotClass: "bg-rose-400",
      pillClass: "border-rose-400/35 bg-rose-500/15 text-rose-300"
    };
  }
  return {
    label: "未连接",
    dotClass: "bg-slate-400",
    pillClass: "border-slate-600 bg-slate-800 text-slate-300"
  };
});

function lineMeta(type: string): { textClass: string; dotClass: string } {
  const t = type.toLowerCase();
  if (t === "account_resumed" || t === "task_resumed" || t === "gpu_receipt" || t.includes("won") || t.includes("winner") || t.includes("success") || t.includes("ready")) {
    return { textClass: "text-emerald-300", dotClass: "bg-emerald-400" };
  }
  if (t.includes("error") || t.includes("fail") || t.includes("reject") || t.includes("unconfirmed")) {
    return { textClass: "text-rose-300", dotClass: "bg-rose-400" };
  }
  if (t === "round_waiting" || t === "account_isolated" || t === "task_suspended" || t.endsWith("_alert")) {
    return { textClass: "text-amber-200 font-medium", dotClass: "bg-amber-400" };
  }
  if (t === "gpu_no_capacity" || t === "gpu_checked_idle" || t.includes("hint")) {
    return { textClass: "text-amber-200 font-medium", dotClass: "bg-amber-400" };
  }
  if (t.includes("warn") || t.includes("cooldown") || t.includes("rate_limited") || t.includes("stop") || t.includes("cancel") || t.includes("tripped")) {
    return { textClass: "text-amber-200", dotClass: "bg-amber-400" };
  }
  if (t === "gpu_skipped") {
    return { textClass: "text-slate-400", dotClass: "bg-slate-500" };
  }
  if (t === "gpu_attempt" || t.includes("started")) {
    return { textClass: "text-sky-300 font-medium", dotClass: "bg-sky-400" };
  }
  return { textClass: "text-slate-200", dotClass: "bg-slate-500" };
}

function shortClock(iso: string): string {
  if (!iso) return "--:--:--";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso.slice(11, 19) || "--:--:--";
  return d.toTimeString().slice(0, 8);
}

function cleanLogMessage(raw: string): string {
  return raw
    .replace(/!!1\s*503\.\s*That['’]s an error\.\s*(?:.*?That['’]s all we know\.?)?/gi, "")
    .replace(/Error\s*503\s*\(Service Unavailable\)/gi, "Colab 暂时无法分配（503）")
    .replace(/:\s*$/g, "")
    .trim();
}

// 针对后端 `账号别名·通道` 复合前缀在原账号已删除场景下的兜底脱敏
const ALIAS_CHANNEL_PREFIX_RE = /(^|[\s[（(【])([^\s[（(【「」:：·]{1,40})·(CLI|公开|多区域|直连|网页|原生|代理|异步通道|同步通道|异步|同步)/g;

function maskLogBody(raw: string): string {
  const cleaned = cleanLogMessage(raw);
  if (!ui.privacyMask) return cleaned;
  let masked = maskPrivacyText(cleaned, true, props.privacyTargets ?? []);
  masked = masked.replace(ALIAS_CHANNEL_PREFIX_RE, (full, lead: string, alias: string, channel: string) => {
    if (alias.includes("****")) return full;
    return `${lead}${maskAccountAlias(alias, true)}·${channel}`;
  });
  return masked;
}

// 按脱敏策略签名缓存单条日志脱敏结果，避免高频推送、关键词筛选与滚动重绘重复执行全量正则替换
const maskedBodyCache = new Map<string, string>();
let lastMaskSignature = "";

function currentMaskSignature(): string {
  if (!ui.privacyMask) return "plain";
  const targets = props.privacyTargets ?? [];
  return "mask:" + targets.map((t) => `${t.kind}:${t.value}`).join("\u001f");
}

function getCachedMaskedBody(line: DisplayLogLine): string {
  const sig = currentMaskSignature();
  if (sig !== lastMaskSignature) {
    maskedBodyCache.clear();
    lastMaskSignature = sig;
  }
  const key = `${line.uid}\u0000${line.seq}\u0000${line.message}`;
  const cached = maskedBodyCache.get(key);
  if (cached !== undefined) return cached;
  const computedBody = maskLogBody(line.message);
  if (maskedBodyCache.size >= 1200) maskedBodyCache.clear();
  maskedBodyCache.set(key, computedBody);
  return computedBody;
}

function renderLogMessage(line: DisplayLogLine, includeWinDuration: boolean): string {
  const message = getCachedMaskedBody(line) + (line.repeatCount > 1 ? ` · 累计 ${line.repeatCount} 次` : "");
  if (!includeWinDuration) return message;
  // 全部日志可能混合多个任务，仅为对应的胜出事件补上计时。
  const elapsed = line.taskId && (line.type === "winner_locked" || line.type === "won")
    ? props.winDurations.get(line.taskId) : "";
  return elapsed ? `${message} · 总耗时 ${elapsed}` : message;
}

const displayTaskName = computed(() => {
  const raw = props.taskName || props.taskId || "";
  return ui.privacyMask ? maskPrivacyText(raw, true, props.privacyTargets ?? []) : raw;
});

const copyableLogsText = computed(() =>
  visibleLines.value
    .map((l) => `[${shortClock(l.timestamp)}]${l.region ? ` [${l.region}]` : ""} ${renderLogMessage(l, true)}`)
    .join("\n")
);

watch(
  () => props.clearToken,
  (token, prev) => {
    if (token !== undefined && token !== prev) {
      cancelPendingFlush();
      liveLineIndex.clear();
      maskedBodyCache.clear();
      liveLines.value = [];
    }
  }
);

</script>

<template>
  <div class="racer-terminal">
    <header class="terminal-head">
      <div class="terminal-title">
        <span class="terminal-icon"><Terminal aria-hidden="true" /></span>
        <h3>{{ taskId ? `任务日志 · ${displayTaskName}` : "并发抢卡实时事件流" }}</h3>
      </div>
      <div class="terminal-status">
        <span class="line-count num-tabular">{{ visibleLines.length }} 条</span>
        <span class="stream-badge" :class="streamBadge.pillClass">
          <Wifi v-if="stream.status.value === 'open'" aria-hidden="true" />
          <WifiOff v-else aria-hidden="true" />
          {{ streamBadge.label }}
        </span>
      </div>
    </header>

    <div v-if="taskId" class="terminal-replay">
      <span v-if="winDurations.get(taskId)" role="status" class="num-tabular">
        <Timer aria-hidden="true" /> 总耗时 {{ winDurations.get(taskId) }}
      </span>
      <button type="button" @click="emit('show-all')">查看全部日志</button>
    </div>

    <div class="terminal-tools">
      <div class="terminal-search">
        <Search aria-hidden="true" />
        <input v-model="filterKeyword" type="text" placeholder="过滤日志，如「韩国 T4」" aria-label="过滤日志" />
        <button v-if="filterKeyword" type="button" aria-label="清空过滤词" @click="filterKeyword = ''">
          <X aria-hidden="true" />
        </button>
      </div>
      <div class="terminal-actions">
        <label>
          <input v-model="autoScroll" type="checkbox" />
          自动滚屏
        </label>
        <CopyButton :text="copyableLogsText" label="复制" toast-target="抢卡实时日志" variant="dark" size="xs" />
        <button type="button" title="重新连接实时流" @click="stream.reconnect()">
          <RefreshCw aria-hidden="true" /> 重连
        </button>
        <button type="button" :disabled="clearing" class="clear-stream"
          title="一键清空当前终端与服务端实时事件回放" @click="emit('clear-events')">
          <Trash2 aria-hidden="true" /> {{ clearing ? "清空中…" : "一键清空" }}
        </button>
      </div>
    </div>

    <div v-if="regionOptions.length > 1 || Object.values(outcomes).some(Boolean)"
      class="outcome-filters" role="group" aria-label="按出口和申请结果筛选当前日志">
      <select v-if="regionOptions.length > 1" v-model="selectedRegion" aria-label="按出口筛选日志">
        <option value="">全部出口</option>
        <option v-for="region in regionOptions" :key="region" :value="region">{{ region }}</option>
      </select>
      <span v-if="Object.values(outcomes).some(Boolean)" class="outcome-label">按结果筛选</span>
      <template v-for="(label, key) in outcomeLabels" :key="key">
        <button v-if="outcomes[key]" type="button" :data-result="key"
          :aria-pressed="outcomeFilter === key" @click="toggleOutcome(key)">{{ label }} {{ outcomes[key] }} 条</button>
      </template>
    </div>

    <div ref="logViewport" @scroll="pauseWhenScrolledUp" class="terminal-viewport overflow-y-auto font-mono" tabindex="0"
      role="region" aria-label="抢卡日志内容">
      <div v-if="stream.errorMessage.value" class="terminal-error" role="alert">
        <span>{{ stream.errorMessage.value }}</span>
        <button type="button" @click="stream.reconnect()"><RefreshCw aria-hidden="true" /> 立即重连</button>
      </div>

      <div v-for="line in visibleLines" :key="line.uid" class="group log-line">
        <span class="log-time num-tabular">
          <span aria-hidden="true" class="line-dot" :class="lineMeta(line.type).dotClass" />
          [{{ shortClock(line.timestamp) }}]
        </span>
        <span v-if="line.region" class="log-region">{{ line.region }}</span>
        <span v-if="line.channelBadge" class="log-channel" :data-channel="line.channelBadge.kind">
          {{ line.channelBadge.label }}
        </span>
        <span v-if="cardEventLabels[line.type]" class="log-kind" :class="lineMeta(line.type).textClass">
          <span v-if="line.attempt">第 {{ line.attempt }} 轮 · </span>{{ cardEventLabels[line.type] }}
        </span>
        <span class="log-message" :class="lineMeta(line.type).textClass">
          {{ renderLogMessage(line, !taskId) }}
        </span>
      </div>

      <div v-if="!stream.errorMessage.value && (!visibleLines.length ||
        (!taskId && !runningCount && !filterKeyword.trim() && visibleLines.every(line => line.type === 'stream_ready')))"
        class="terminal-empty">
        <div class="terminal-signal" aria-hidden="true">
          <Search v-if="filterKeyword.trim()" />
          <Activity v-else />
        </div>
        <p v-if="filterKeyword.trim()">没有匹配的日志</p>
        <p v-else-if="taskId">该任务暂无可回看的日志</p>
        <p v-else>等待并发抢卡实时日志推送…</p>
      </div>
    </div>

    <div v-if="(runningCount ?? 0) > 0" class="terminal-progress">
      <span class="terminal-target"><Activity aria-hidden="true" />{{ waitingLabel || (draining && pendingWinner ? "胜卡待登记" : draining ? "收尾中" : queued ? "任务排队中" : "竞速中") }}{{ activeSummary ? ` · ${activeSummary}` : "" }}</span>
      <span class="terminal-meter num-tabular"
        title="当前并发是该任务此刻在途的申请数，峰值是该任务同时在途的最高申请数">
        <strong>{{ inFlight == null ? "当前并发待更新" : `当前并发 ${inFlight} 路` }}</strong>
        <span v-if="peakConcurrency != null">峰值 {{ peakConcurrency }} 路</span>
      </span>
      <span v-if="elapsedText" class="num-tabular"><Timer aria-hidden="true" />已持续 {{ elapsedText }}</span>
    </div>
  </div>
</template>

<style scoped src="./racerTerminal.css"></style>
