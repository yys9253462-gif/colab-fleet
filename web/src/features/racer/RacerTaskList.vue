<script setup lang="ts">
// 近期抢卡任务列表子组件（状态快筛、默认前 8 条折叠展开防长页、彩色状态竖条、单条重试与删除、胜出一键搭模型）
import { computed, ref } from "vue";
import { ArrowUpRight, TriangleAlert, ChevronDown, ChevronUp, Clock, Cpu, Eye, History, Layers, RotateCcw, Square, Timer, Trash2 } from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import EmptyState from "@/shared/components/EmptyState.vue";
import StatusBadge, { type StatusTone } from "@/shared/components/StatusBadge.vue";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatDateTime, formatShortTime, maskPrivacyText, type PrivacyMaskTarget } from "@/shared/utils/format";
import { isActiveRacerTask, isDrainingRacerTask, isWonTask, unresolvedReleaseUnconfirmed, type racerProgress } from "./taskStatus";

type RacerTaskOut = components["schemas"]["RacerTaskOut"] & { completeLogs?: boolean; progress?: ReturnType<typeof racerProgress> };

const props = withDefaults(
  defineProps<{
    tasks: RacerTaskOut[];
    winDurations: ReadonlyMap<string, string>;
    selectedTaskId: string | null;
    loading?: boolean;
    clearing?: boolean;
    stopping?: boolean;
    retryingTaskIds?: Set<string>;
    retryBlockReasons: Record<string, string>;
    deletingTaskId?: string | null;
    privacyTargets?: ReadonlyArray<PrivacyMaskTarget>;
  }>(),
  { loading: false, clearing: false, retryingTaskIds: () => new Set<string>(), deletingTaskId: null, privacyTargets: () => [] }
);

const ui = useUiStore();

function maskTaskText(raw: string | null | undefined): string {
  return maskPrivacyText(raw, ui.privacyMask, props.privacyTargets);
}

const emit = defineEmits<{
  (e: "select", taskId: string): void;
  (e: "stop", taskId: string): void;
  (e: "abandon", taskId: string): void;
  (e: "retry", task: RacerTaskOut): void;
  (e: "delete-task", task: RacerTaskOut): void;
  (e: "deploy", task: RacerTaskOut): void;
  (e: "clear-history"): void;
}>();

const COLLAPSED_LIMIT = 8;
const statusFilter = ref<"all" | "running" | "won" | "failed">("all");
const expandedAll = ref(false);

const finishedCount = computed(
  () => props.tasks.filter((t) => !isActiveRacerTask(t)).length
);
const unconfirmedTasks = computed(() => new Set(
  props.tasks
    .filter((task) =>
      (task.progress?.hasUnconfirmedRelease ?? unresolvedReleaseUnconfirmed(task).length > 0) ||
      (!isActiveRacerTask(task) && unresolvedWarnings(task).some((entry) => entry.type === "review_alert"))
    )
    .map((task) => task.id)
));

// 兼容历史任务。列表通常只有末尾 12 条（首条 60 条），其中一条旧告警不能代表整个任务。
function unresolvedWarnings(task: RacerTaskOut) {
  const logs = task.logs ?? [];
  const isLater = (a: Partial<components["schemas"]["RacerLogEntry"]>, aIdx: number, b: Partial<components["schemas"]["RacerLogEntry"]>, bIdx: number) => {
    if (a.event_source && b.event_source && a.event_source === b.event_source && a.seq && b.seq) return a.seq > b.seq;
    if (!a.event_source && !b.event_source && a.seq && b.seq) return a.seq > b.seq;
    const aMs = Date.parse(a.last_timestamp || a.timestamp || "");
    const bMs = Date.parse(b.last_timestamp || b.timestamp || "");
    if (Number.isFinite(aMs) && Number.isFinite(bMs) && aMs !== bMs) return aMs > bMs;
    return aIdx > bIdx;
  };
  const resumed = logs
    .map((entry, index) => ({ entry, index }))
    .filter(({ entry }) => entry.type === "account_resumed" && entry.account_id);
  const clearedAll = logs
    .map((entry, index) => ({ entry, index }))
    .filter(({ entry }) => entry.type === "task_cancelled" && /已自动核对全部待核对回执，没有新增计费/.test(entry.message || ""));
  const pending = logs.filter((entry, index) => {
    if (entry.type !== "release_unconfirmed") return false;
    if (clearedAll.some(({ entry: c, index: cIdx }) => isLater(c, cIdx, entry, index))) return false;
    if (!entry.account_id) return true;
    return !resumed.some(({ entry: r, index: rIdx }) => r.account_id === entry.account_id && isLater(r, rIdx, entry, index));
  });
  if (pending.length > 0) return pending;
  const reviewAlerts = logs.filter((entry, index) => {
    if (entry.type !== "review_alert") return false;
    if (clearedAll.some(({ entry: c, index: cIdx }) => isLater(c, cIdx, entry, index))) return false;
    if (!entry.account_id) return true;
    return !resumed.some(({ entry: r, index: rIdx }) => r.account_id === entry.account_id && isLater(r, rIdx, entry, index));
  });
  if (reviewAlerts.length > 0) return reviewAlerts;
  return logs.filter(
    (entry, index) =>
      (entry.type === "task_cancelled" || entry.type === "task_failed") &&
      /仍有\s*\d+\s*个账号.*未能确认|回执自动核对未能确认/.test(entry.message || "") &&
      !clearedAll.some(({ entry: c, index: cIdx }) => isLater(c, cIdx, entry, index))
  );
}
function mayHaveEarlierWarnings(task: RacerTaskOut) {
  const logs = task.logs ?? [];
  return task.truncated ?? (!task.completeLogs && logs.length >= 12);
}
function receiptNotice(task: RacerTaskOut): string {
  const warnings = unresolvedWarnings(task);
  if (warnings.length && warnings.every(entry => entry.type === "review_alert")) {
    return warnings[0].message?.trim() || "重启补查发现仍有未定位的云端创建请求，可能仍在计费。请前往显卡池核对并扫描游离卡。";
  }
  if (!mayHaveEarlierWarnings(task) && warnings.length && warnings.every(entry => !entry.node_id && entry.message?.includes("代理连接中断"))) {
    return "代理中断，未确认是否开卡。请先同步账号并扫描游离卡，确认没有新增计费后再重试。";
  }
  if (!mayHaveEarlierWarnings(task) && warnings.length && warnings.every(entry => !entry.node_id && entry.message?.includes("等待分配回执时申请被取消"))) {
    return "部分申请取消时未收到回执。请扫描游离卡，核对是否有额外实例计费。";
  }
  return "云端尚未确认清理结果。再次申请前，请扫描游离卡并核对是否仍在计费。";
}

function recheckTarget(task: RacerTaskOut): string {
  const warnings = unresolvedWarnings(task);
  const id = warnings[0]?.account_id;
  return !mayHaveEarlierWarnings(task) && id && warnings.every(entry => entry.account_id === id)
    ? `/gpu-pool?account=${encodeURIComponent(id)}`
    : "/gpu-pool";
}

const taskCounts = computed(() => ({
  all: props.tasks.length,
  running: props.tasks.filter(isActiveRacerTask).length,
  won: props.tasks.filter(isWonTask).length,
  failed: props.tasks.filter((t) => !isActiveRacerTask(t) && !isWonTask(t)).length
}));

const filteredTasks = computed(() => {
  if (statusFilter.value === "all") return props.tasks;
  if (statusFilter.value === "running") return props.tasks.filter(isActiveRacerTask);
  if (statusFilter.value === "won") return props.tasks.filter(isWonTask);
  return props.tasks.filter((t) => !isActiveRacerTask(t) && !isWonTask(t));
});

const visibleTasks = computed(() =>
  expandedAll.value ? filteredTasks.value : filteredTasks.value.slice(0, COLLAPSED_LIMIT)
);
const hiddenCount = computed(() => Math.max(0, filteredTasks.value.length - visibleTasks.value.length));

function taskStatusMeta(task: RacerTaskOut): { label: string; tone: StatusTone; pulse: boolean; barClass: string } {
  const st = (task.status || "").toLowerCase();
  if (isDrainingRacerTask(task) && task.pending_winner) {
    return { label: "胜卡待登记", tone: "warning", pulse: true, barClass: "bg-amber-500" };
  }
  if (isDrainingRacerTask(task)) {
    return { label: "收尾中", tone: "warning", pulse: true, barClass: "bg-amber-500" };
  }
  if (task.progress?.label) {
    return { label: task.progress.label, tone: "warning", pulse: true, barClass: "bg-amber-500" };
  }
  if (isActiveRacerTask(task)) {
    return { label: st === "queued" ? "排队中" : "竞速中", tone: "info", pulse: true, barClass: "bg-nexus-accent" };
  }
  if (isWonTask(task)) {
    return { label: "抢卡胜出", tone: "success", pulse: false, barClass: "bg-emerald-500" };
  }
  if (unconfirmedTasks.value.has(task.id)) {
    return { label: "待核对云端实例", tone: "warning", pulse: false, barClass: "bg-amber-500" };
  }
  if (st === "stopped" || st === "cancelled") {
    return { label: "已停止", tone: "neutral", pulse: false, barClass: "bg-nexus-muted/60" };
  }
  return { label: "未中签", tone: "danger", pulse: false, barClass: "bg-rose-500/80" };
}

function taskRounds(task: RacerTaskOut): number {
  const logs = task.logs ?? [];
  let maxAttempt = 0;
  for (const item of logs) {
    if (typeof item.attempt === "number" && item.attempt > maxAttempt) {
      maxAttempt = item.attempt;
    }
  }
  return maxAttempt;
}
</script>

<template>
  <section class="nexus-card race-history">
    <header class="history-head">
      <div class="history-heading">
        <span class="history-icon" aria-hidden="true"><History /></span>
        <div>
          <h3>近期竞速任务</h3>
          <p>选择任务可回看该任务最近的日志</p>
        </div>
      </div>
      <div class="history-controls">
        <span class="num-tabular">共 {{ tasks.length }} 条</span>
        <button type="button" :disabled="clearing || finishedCount === 0" class="clear-history"
          :title="finishedCount > 0 ? `一键清空 ${finishedCount} 条已结束的抢卡历史与实时事件流` : '暂无已结束的历史记录可清空'"
          @click="emit('clear-history')">
          <Trash2 aria-hidden="true" /> {{ clearing ? "清空中…" : "一键清空" }}
        </button>
      </div>
    </header>

    <div v-if="tasks.length >= 3" class="task-filters" role="group" aria-label="按任务状态筛选">
      <button
        v-for="tab in ([
          { k: 'all', l: '全部' },
          { k: 'running', l: '竞速中' },
          { k: 'won', l: '胜出' },
          { k: 'failed', l: '未中签/已停' }
        ] as const)"
        :key="tab.k" type="button"
        :aria-label="`${tab.l} (${taskCounts[tab.k]})`"
        :aria-pressed="statusFilter === tab.k"
        @click="statusFilter = tab.k; expandedAll = false"
      >
        {{ tab.l }} <span class="num-tabular">{{ taskCounts[tab.k] }}</span>
      </button>
    </div>

    <div v-if="loading && tasks.length === 0" class="space-y-2.5" role="status" aria-label="正在读取抢卡任务">
      <div v-for="i in 3" :key="i" class="nexus-skeleton h-20 w-full rounded-xl" />
    </div>

    <EmptyState v-else-if="tasks.length === 0" compact illustration="terminal"
      title="暂无抢卡记录"
      description="选好目标显卡档位与算力账号后点击启动，胜出后会自动取消其余并发探测并入池。" />
    <EmptyState v-else-if="filteredTasks.length === 0" compact illustration="search"
      title="当前状态下暂无竞速记录" description="可切换状态标签或一键查看全部历史竞速任务。"
      primary-label="查看全部记录" @primary="statusFilter = 'all'" />

    <div v-else class="task-list">
      <div v-for="task in visibleTasks" :key="task.id" class="group task-row"
        :class="{ 'is-selected': selectedTaskId === task.id }" @click="emit('select', task.id)">
        <span aria-hidden="true" class="task-accent" :class="taskStatusMeta(task).barClass" />

        <div class="task-title">
          <button type="button" class="task-name" :aria-pressed="selectedTaskId === task.id"
            @click.stop="emit('select', task.id)">{{ maskTaskText(task.name) }}</button>
          <StatusBadge :label="taskStatusMeta(task).label" :tone="taskStatusMeta(task).tone"
            :pulse="taskStatusMeta(task).pulse" dot size="sm" />
          <span v-if="task.progress?.resumed" class="replaying">已自动续跑</span>
          <span v-if="task.stagger_accounts" class="replaying" title="该任务已开启多账号错峰分波发车">多号错峰</span>
          <span v-if="selectedTaskId === task.id" class="replaying">
            <Eye aria-hidden="true" /> 日志回看中
          </span>
          <span v-if="task.winner_gpu_type" class="winner-gpu num-tabular">
            <Cpu aria-hidden="true" /> 胜出 {{ task.winner_gpu_type }}（{{ task.winner_vram_gb }}G）
          </span>
        </div>

        <div class="task-summary">
          <span v-if="task.gpu_priority?.length" class="target-gpus">
            <Layers aria-hidden="true" />{{ task.gpu_priority.join(" → ") }}
          </span>
          <span v-if="taskRounds(task) > 0" class="num-tabular">已测 {{ taskRounds(task) }} 轮</span>
          <span v-if="isActiveRacerTask(task) && task.in_flight != null" class="num-tabular">
            当前并发 {{ task.in_flight }} 路
          </span>
          <span v-if="task.peak_concurrency != null" class="num-tabular">峰值 {{ task.peak_concurrency }} 路</span>
          <span v-if="winDurations.get(task.id)" class="duration num-tabular"
            :title="`任务开始 ${formatDateTime(task.created_at)} · 抢卡胜出 ${formatDateTime(task.finished_at)}`">
            <Timer aria-hidden="true" /> 总耗时 {{ winDurations.get(task.id) }}
          </span>
          <span class="num-tabular" :title="formatDateTime(task.created_at)">
            <Clock aria-hidden="true" />{{ formatShortTime(task.created_at) }}
          </span>
        </div>

        <div v-if="task.progress?.reason || task.progress?.isolated.length || task.progress?.rechecking?.length" class="recheck-notice" role="status">
          <TriangleAlert aria-hidden="true" />
          <div class="min-w-0">
            <p v-if="task.progress.reason">{{ maskTaskText(task.progress.reason) }}</p>
            <p v-for="(reason, i) in task.progress.isolated" :key="`iso-${i}`">
              等待核对 · {{ maskTaskText(reason) }}
            </p>
            <p v-for="(reason, i) in task.progress.rechecking" :key="`chk-${i}`">
              后台复查中 · {{ maskTaskText(reason) }}
            </p>
          </div>
        </div>
        <div v-if="retryBlockReasons[task.id]" class="blocked-reason">
          <p>{{ retryBlockReasons[task.id] }}</p>
          <div @click.stop><slot name="retry-recheck" :task-id="task.id" /></div>
        </div>
        <p v-if="task.zero_cu_t4 && task.status === 'failed'" class="quota-failure">
          {{ maskTaskText(task.logs?.find(entry => entry.type === "task_failed")?.message) }}
        </p>
        <div v-if="unconfirmedTasks.has(task.id)" class="recheck-notice" @click.stop>
          <TriangleAlert aria-hidden="true" />
          <div>
            <p>{{ maskTaskText(receiptNotice(task)) }}</p>
            <RouterLink :to="recheckTarget(task)">前往显卡池核对 <ArrowUpRight aria-hidden="true" /></RouterLink>
          </div>
        </div>

        <div class="task-actions">
          <template v-if="isDrainingRacerTask(task) && task.pending_winner">
            <span class="text-xs text-nexus-muted">正在核对胜卡，最多等待 30 分钟</span>
            <button type="button" class="nexus-btn-danger" @click.stop="emit('abandon', task.id)">放弃待登记</button>
          </template>
          <span v-else-if="isDrainingRacerTask(task)" class="text-xs text-nexus-muted">核对在途申请与退卡回执</span>
          <button v-else-if="isActiveRacerTask(task)" type="button" class="nexus-btn-danger" :disabled="stopping"
            @click.stop="emit('stop', task.id)">
            <Square aria-hidden="true" /> 停止
          </button>
          <template v-else>
            <button v-if="isWonTask(task) && task.winner_node_id" type="button"
              class="nexus-btn-primary" @click.stop="emit('deploy', task)">
              <Cpu aria-hidden="true" /> 一键搭模型
            </button>
            <button type="button" :disabled="retryingTaskIds?.has(task.id) || Boolean(retryBlockReasons[task.id])"
              class="nexus-btn-secondary"
              :title="retryBlockReasons[task.id] || (task.zero_cu_t4 ? '重新核对原账号余额并单次申请标准 T4' : '按原参数再抢一次')"
              @click.stop="emit('retry', task)">
              <RotateCcw aria-hidden="true" :class="retryingTaskIds?.has(task.id) ? 'motion-safe:animate-spin' : ''" />
              重试
            </button>
            <button type="button" class="delete-task" title="删除该条历史记录" aria-label="删除该条历史记录"
              :disabled="deletingTaskId === task.id" @click.stop="emit('delete-task', task)">
              <Trash2 aria-hidden="true" />
            </button>
          </template>
        </div>
      </div>

      <button v-if="filteredTasks.length > COLLAPSED_LIMIT" type="button" class="history-toggle"
        :aria-expanded="expandedAll" @click="expandedAll = !expandedAll">
        <ChevronUp v-if="expandedAll" aria-hidden="true" />
        <ChevronDown v-else aria-hidden="true" />
        {{ expandedAll ? `收起至前 ${COLLAPSED_LIMIT} 条` : `展开其余 ${hiddenCount} 条竞速记录` }}
      </button>
    </div>
  </section>
</template>

<style scoped src="./racerTasks.css"></style>
