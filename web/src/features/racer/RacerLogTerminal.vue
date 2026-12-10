<script setup lang="ts">
// 实时抢卡日志流终端（深空统一质感、高对比连通徽章、实时探测脉冲底栏与关键词筛选）
import { computed, nextTick, onBeforeUnmount, ref, watch } from "vue";
import { Activity, RefreshCw, Search, Trash2, Wifi, WifiOff, X } from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import { useEventStream } from "@/shared/api/useEventStream";
import CopyButton from "@/shared/components/CopyButton.vue";

type RacerLogEntry = components["schemas"]["RacerLogEntry"];

const props = defineProps<{
  /** 外部注入的历史任务日志（用于切换任务回看） */
  seedLogs?: RacerLogEntry[];
  /** 当前运行中的抢卡任务数量 */
  runningCount?: number;
  /** 当前活跃任务摘要（如目标卡型与通道） */
  activeSummary?: string;
  /** 最近一条活跃任务的创建时间（用于实时计时） */
  activeStartedAt?: string;
  /** 服务端正在清空实时事件流 */
  clearing?: boolean;
  /** 外部通知同步清屏的递增令牌 */
  clearToken?: number;
}>();

const emit = defineEmits<{
  (e: "task-event", entry: RacerLogEntry): void;
  (e: "clear-events"): void;
}>();

interface DisplayLogLine {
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
}

const liveLines = ref<DisplayLogLine[]>([]);
let nextInsertOrder = 1;
const filterKeyword = ref("");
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
  list.sort((a, b) => {
    if (a.timeMs !== b.timeMs) return a.timeMs - b.timeMs;
    if (a.seq > 0 && b.seq > 0 && a.seq !== b.seq) return a.seq - b.seq;
    return a.insertOrder - b.insertOrder;
  });
}

function pushLine(entry: Partial<RacerLogEntry>, fallbackType = "info", deferSort = false): void {
  const msg = typeof entry.message === "string" ? entry.message.trim() : "";
  if (!msg) return;
  const seq = typeof entry.seq === "number" ? entry.seq : 0;
  const ts = entry.timestamp || new Date().toISOString();
  const parsedMs = Date.parse(ts);
  const timeMs = Number.isFinite(parsedMs) ? parsedMs : Date.now();
  const uid = `${seq}-${ts}-${msg.slice(0, 32)}`;
  if (liveLines.value.some((l) => l.uid === uid)) return;
  liveLines.value.push({
    uid,
    seq,
    timeMs,
    insertOrder: nextInsertOrder++,
    type: entry.type || fallbackType,
    message: msg,
    region: entry.region || undefined,
    taskId: entry.task_id || undefined,
    attempt: typeof entry.attempt === "number" ? entry.attempt : undefined,
    timestamp: ts
  });
  if (!deferSort) {
    sortLinesStable(liveLines.value);
    if (liveLines.value.length > 400) {
      liveLines.value.splice(0, liveLines.value.length - 400);
    }
  }
}

const stream = useEventStream<Partial<RacerLogEntry>>({
  url: "/api/racer/stream?replay=30",
  purpose: "racer_sse",
  autoConnect: true,
  events: ["ready", "racer", "shutdown"],
  onMessage: (env) => {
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
    pushLine(data, env.event === "ready" ? "stream_ready" : "probe");
    if (env.event === "racer" && typeof data.message === "string") {
      emit("task-event", {
        seq: Number(data.seq || 0),
        task_id: String(data.task_id || ""),
        type: String(data.type || "probe"),
        message: data.message,
        account_id: data.account_id,
        region: data.region,
        node_id: data.node_id,
        attempt: data.attempt,
        timestamp: String(data.timestamp || "")
      });
    }
  }
});

watch(
  () => props.seedLogs,
  (logs) => {
    if (!logs || logs.length === 0) return;
    for (const item of logs) {
      pushLine(item, item.type || "info", true);
    }
    sortLinesStable(liveLines.value);
    if (liveLines.value.length > 400) {
      liveLines.value.splice(0, liveLines.value.length - 400);
    }
  },
  { immediate: true }
);

const visibleLines = computed(() => {
  const kw = filterKeyword.value.trim().toLowerCase();
  if (!kw) return liveLines.value;
  return liveLines.value.filter(
    (line) =>
      line.message.toLowerCase().includes(kw) ||
      (line.region && line.region.toLowerCase().includes(kw)) ||
      line.type.toLowerCase().includes(kw)
  );
});

watch(
  // 日志满 400 行后长度不再变化，改为跟踪最后一行，保证持续自动滚到底。
  () => [visibleLines.value.length, visibleLines.value[visibleLines.value.length - 1]?.uid] as const,
  async () => {
    if (!autoScroll.value) return;
    await nextTick();
    if (logViewport.value) {
      logViewport.value.scrollTop = logViewport.value.scrollHeight;
    }
  }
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
  if (t.includes("won") || t.includes("winner") || t.includes("success") || t.includes("ready")) {
    return { textClass: "text-emerald-300", dotClass: "bg-emerald-400" };
  }
  if (t.includes("error") || t.includes("fail") || t.includes("reject") || t.includes("unconfirmed")) {
    return { textClass: "text-rose-300", dotClass: "bg-rose-400" };
  }
  if (t.includes("hint")) {
    return { textClass: "text-amber-200 font-medium", dotClass: "bg-amber-400" };
  }
  if (t.includes("warn") || t.includes("cooldown") || t.includes("rate_limited") || t.includes("stop") || t.includes("cancel") || t.includes("tripped")) {
    return { textClass: "text-amber-200", dotClass: "bg-amber-400" };
  }
  if (t.includes("started")) {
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
    .replace(/!!1\s*503\.\s*That's an error\.\s*That's all we know\.?/gi, "")
    .replace(/Error\s*503\s*\(Service Unavailable\)/gi, "谷歌机房当前售罄，将自动重试")
    .replace(/:\s*$/g, "")
    .trim();
}

const copyableLogsText = computed(() =>
  visibleLines.value
    .map((l) => `[${shortClock(l.timestamp)}]${l.region ? ` [${l.region}]` : ""} ${cleanLogMessage(l.message)}`)
    .join("\n")
);

watch(
  () => props.clearToken,
  (token, prev) => {
    if (token !== undefined && token !== prev) {
      liveLines.value = [];
    }
  }
);

function clearLogs(): void {
  liveLines.value = [];
  emit("clear-events");
}
</script>

<template>
  <div class="flex flex-col overflow-hidden rounded-2xl border border-slate-300/90 bg-slate-900 text-slate-100 shadow-card ring-1 ring-slate-900/5 dark:border-slate-800/90 dark:bg-slate-950 dark:shadow-[0_14px_38px_-14px_rgba(2,6,23,0.65)] dark:ring-white/5">
    <!-- 经典三色圆点深空终端窗头（云瓷亮色采用温和石板深灰，黑曜石保持深邃黑底） -->
    <div class="flex flex-wrap items-center justify-between gap-2.5 border-b border-slate-700/80 bg-gradient-to-r from-slate-800 via-slate-800/95 to-slate-800/90 px-4 py-3 dark:border-slate-800/90 dark:from-slate-900 dark:via-slate-900/95 dark:to-slate-900/90">
      <div class="flex flex-wrap items-center gap-2.5">
        <div class="flex items-center gap-1.5" aria-hidden="true">
          <span class="h-2.5 w-2.5 rounded-full bg-rose-500/85 shadow-sm shadow-rose-500/40" />
          <span class="h-2.5 w-2.5 rounded-full bg-amber-400/85 shadow-sm shadow-amber-400/40" />
          <span class="h-2.5 w-2.5 rounded-full bg-emerald-400/85 shadow-sm shadow-emerald-400/40" />
        </div>
        <span class="text-xs font-semibold tracking-wide text-slate-100">并发抢卡实时事件流</span>
        <span
          class="inline-flex items-center gap-1.5 rounded-full border px-2.5 py-0.5 text-[11px] font-medium"
          :class="streamBadge.pillClass"
        >
          <span class="h-1.5 w-1.5 rounded-full" :class="streamBadge.dotClass" />
          {{ streamBadge.label }}
        </span>
      </div>

      <div class="flex flex-wrap items-center gap-1.5 text-[11px]">
        <label class="mr-1 inline-flex cursor-pointer select-none items-center gap-1.5 text-slate-300 hover:text-white">
          <input v-model="autoScroll" type="checkbox" class="h-3.5 w-3.5 rounded accent-sky-500" />
          自动滚屏
        </label>
        <CopyButton
          :text="copyableLogsText"
          label="复制"
          toast-target="抢卡实时日志"
          variant="dark"
          size="xs"
        />
        <button
          type="button"
          class="inline-flex items-center gap-1 rounded-lg border border-slate-700/90 bg-slate-800/90 px-2 py-1 font-medium text-slate-200 transition hover:border-sky-500/50 hover:bg-slate-800 hover:text-white"
          title="重新连接实时流"
          @click="stream.reconnect()"
        >
          <RefreshCw class="h-3 w-3" />
          重连
        </button>
        <button
          type="button"
          :disabled="clearing"
          class="inline-flex items-center gap-1 rounded-lg border border-slate-700/90 bg-slate-800/90 px-2 py-1 font-medium text-slate-200 transition hover:border-rose-500/45 hover:bg-slate-800 hover:text-rose-200 disabled:opacity-50"
          title="一键清空当前终端与服务端实时事件回放"
          @click="clearLogs"
        >
          <Trash2 class="h-3 w-3" />
          {{ clearing ? "清空中…" : "一键清空" }}
        </button>
      </div>
    </div>

    <!-- 关键词筛选与连接计数器 -->
    <div class="flex items-center justify-between gap-2.5 border-b border-slate-800/75 bg-slate-800/50 px-3.5 py-2 text-xs dark:border-slate-800/80 dark:bg-slate-900/55">
      <div class="relative flex-1">
        <Search class="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-slate-500" />
        <input
          v-model="filterKeyword"
          type="text"
          placeholder="过滤日志关键词、账号别名、国家代码或事件类型..."
          class="w-full rounded-lg border border-slate-700/80 bg-slate-900/90 py-1.5 pl-8 pr-7 text-xs text-slate-100 placeholder:text-slate-400 transition focus:border-sky-400/80 focus:outline-none focus:ring-2 focus:ring-sky-500/20 dark:border-slate-800 dark:bg-slate-950/90 dark:text-slate-200 dark:placeholder:text-slate-500"
        />
        <button
          v-if="filterKeyword"
          type="button"
          class="absolute right-2 top-1/2 -translate-y-1/2 rounded p-0.5 text-slate-500 hover:text-slate-200"
          aria-label="清空过滤词"
          @click="filterKeyword = ''"
        >
          <X class="h-3 w-3" />
        </button>
      </div>
      <div class="flex shrink-0 items-center gap-1.5 rounded-lg border border-slate-700/80 bg-slate-900/80 px-2.5 py-1 font-mono text-[11px] text-slate-200 num-tabular dark:border-slate-800 dark:bg-slate-950/70 dark:text-slate-300">
        <Wifi v-if="stream.status.value === 'open'" class="h-3.5 w-3.5 text-emerald-400" />
        <WifiOff v-else class="h-3.5 w-3.5 text-amber-400" />
        <span>{{ visibleLines.length }} 条</span>
      </div>
    </div>

    <!-- 日志滚动视口（低日志态适度收紧避免亮色模式底部黑洞，高日志态流畅扩展至 410px） -->
    <div
      ref="logViewport"
      class="min-h-[220px] max-h-[340px] space-y-1.5 overflow-y-auto px-4 py-3.5 font-mono text-[12px] leading-relaxed sm:min-h-[260px] sm:max-h-[410px]"
    >
      <div
        v-if="stream.errorMessage.value"
        class="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-rose-500/30 bg-rose-500/15 px-3 py-2 text-rose-200"
      >
        <span class="min-w-0 flex-1 break-words">{{ stream.errorMessage.value }}</span>
        <button
          type="button"
          class="inline-flex shrink-0 items-center gap-1 rounded-lg border border-rose-400/40 bg-rose-500/20 px-2 py-0.5 text-[11px] font-medium text-rose-100 transition hover:bg-rose-500/35"
          @click="stream.reconnect()"
        >
          <RefreshCw class="h-3 w-3" />
          立即重连
        </button>
      </div>

      <div v-if="visibleLines.length === 0" class="flex h-full flex-col items-center justify-center gap-2 text-center text-slate-400">
        <Activity class="h-6 w-6 text-slate-600" />
        <p class="text-xs">等待并发抢卡实时日志推送…</p>
        <p class="text-[11px] text-slate-500">点击左侧「启动并发抢卡」后，将实时回显每轮通道分配与机房库存状态</p>
      </div>

      <div
        v-for="line in visibleLines"
        :key="line.uid"
        class="group flex items-start gap-2 rounded-md px-1.5 py-0.5 transition hover:bg-slate-900/75"
      >
        <span class="mt-2 h-1.5 w-1.5 shrink-0 rounded-full" :class="lineMeta(line.type).dotClass" />
        <span class="shrink-0 select-none text-[11px] text-slate-400 num-tabular dark:text-slate-500">[{{ shortClock(line.timestamp) }}]</span>
        <span
          v-if="line.region"
          class="shrink-0 rounded-md border border-sky-400/25 bg-sky-500/15 px-1.5 py-[2px] text-[10px] font-medium text-sky-300"
        >
          {{ line.region }}
        </span>
        <span class="min-w-0 break-words" :class="lineMeta(line.type).textClass">
          {{ cleanLogMessage(line.message) }}
        </span>
      </div>
    </div>

    <!-- 竞速活跃实时脉冲底栏（消除探测耗时期间的静默等待焦虑） -->
    <div
      v-if="(runningCount ?? 0) > 0"
      class="flex flex-wrap items-center justify-between gap-2 border-t border-sky-500/25 bg-sky-500/10 px-4 py-2 text-[11px] text-sky-200"
    >
      <div class="flex min-w-0 items-center gap-2">
        <span class="relative flex h-2 w-2 shrink-0">
          <span class="absolute inline-flex h-full w-full animate-ping rounded-full bg-sky-400 opacity-75" />
          <span class="relative inline-flex h-2 w-2 rounded-full bg-sky-400" />
        </span>
        <span class="truncate font-medium">
          正在持续向谷歌机房发起探测{{ activeSummary ? ` · ${activeSummary}` : "" }}
        </span>
      </div>
      <span v-if="elapsedText" class="shrink-0 font-mono text-sky-300/90 num-tabular">已持续 {{ elapsedText }}</span>
    </div>
  </div>
</template>
