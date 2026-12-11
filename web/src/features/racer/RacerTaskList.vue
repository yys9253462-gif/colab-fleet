<script setup lang="ts">
// 近期抢卡任务列表子组件（状态快筛、默认前 8 条折叠展开防长页、彩色状态竖条、单条重试与删除、胜出一键搭模型）
import { computed, ref } from "vue";
import { ChevronDown, ChevronUp, Clock, Cpu, Eye, History, Layers, RotateCcw, Square, Trash2 } from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import EmptyState from "@/shared/components/EmptyState.vue";
import StatusBadge, { type StatusTone } from "@/shared/components/StatusBadge.vue";
import { formatShortTime } from "@/shared/utils/format";

type RacerTaskOut = components["schemas"]["RacerTaskOut"];

const props = withDefaults(
  defineProps<{
    tasks: RacerTaskOut[];
    selectedTaskId: string | null;
    loading?: boolean;
    clearing?: boolean;
    retryingTaskId?: string | null;
    retryBlockReasons: Record<string, string>;
    deletingTaskId?: string | null;
  }>(),
  { loading: false, clearing: false, retryingTaskId: null, deletingTaskId: null }
);

const emit = defineEmits<{
  (e: "select", taskId: string): void;
  (e: "stop", taskId: string): void;
  (e: "retry", task: RacerTaskOut): void;
  (e: "delete-task", task: RacerTaskOut): void;
  (e: "deploy", task: RacerTaskOut): void;
  (e: "clear-history"): void;
}>();

const COLLAPSED_LIMIT = 8;
const statusFilter = ref<"all" | "running" | "won" | "failed">("all");
const expandedAll = ref(false);

const finishedCount = computed(
  () => props.tasks.filter((t) => t.status !== "running" && t.status !== "pending").length
);
const unconfirmedTasks = computed(() => new Set(
  props.tasks.filter((task) => task.logs?.some((entry) => entry.type === "release_unconfirmed")).map((task) => task.id)
));

function isRunningTask(task: RacerTaskOut): boolean {
  return task.status === "running" || task.status === "pending";
}

function isWonTask(task: RacerTaskOut): boolean {
  const st = (task.status || "").toLowerCase();
  return st === "won" || st === "succeeded" || st === "completed" || Boolean(task.winner_gpu_type);
}

const taskCounts = computed(() => ({
  all: props.tasks.length,
  running: props.tasks.filter(isRunningTask).length,
  won: props.tasks.filter(isWonTask).length,
  failed: props.tasks.filter((t) => !isRunningTask(t) && !isWonTask(t)).length
}));

const filteredTasks = computed(() => {
  if (statusFilter.value === "all") return props.tasks;
  if (statusFilter.value === "running") return props.tasks.filter(isRunningTask);
  if (statusFilter.value === "won") return props.tasks.filter(isWonTask);
  return props.tasks.filter((t) => !isRunningTask(t) && !isWonTask(t));
});

const visibleTasks = computed(() =>
  expandedAll.value ? filteredTasks.value : filteredTasks.value.slice(0, COLLAPSED_LIMIT)
);
const hiddenCount = computed(() => Math.max(0, filteredTasks.value.length - visibleTasks.value.length));

function taskStatusMeta(task: RacerTaskOut): { label: string; tone: StatusTone; pulse: boolean; barClass: string } {
  const st = (task.status || "").toLowerCase();
  if (st === "running" || st === "pending") {
    return { label: "竞速中", tone: "info", pulse: true, barClass: "bg-blue-500" };
  }
  if (isWonTask(task)) {
    return { label: "抢卡胜出", tone: "success", pulse: false, barClass: "bg-emerald-500" };
  }
  if (st === "stopped" || st === "cancelled") {
    return { label: "已停止", tone: "neutral", pulse: false, barClass: "bg-slate-400/70" };
  }
  if (unconfirmedTasks.value.has(task.id)) {
    return { label: "待核对云端实例", tone: "warning", pulse: false, barClass: "bg-amber-500" };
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
  <section class="nexus-card p-4 sm:p-5">
    <div class="mb-3.5 flex flex-wrap items-center justify-between gap-2">
      <div class="flex items-center gap-2">
        <div class="flex h-7 w-7 items-center justify-center rounded-xl bg-indigo-500/12 text-indigo-600 dark:text-indigo-400">
          <History class="h-3.5 w-3.5" />
        </div>
        <div>
          <h3 class="text-sm font-semibold leading-tight text-nexus-text">近期竞速任务</h3>
          <p class="text-[11px] text-nexus-muted">选择任务可回看该任务最近的日志</p>
        </div>
      </div>
      <div class="flex shrink-0 items-center gap-2">
        <span class="num-tabular rounded-full border border-nexus-border bg-nexus-elevated px-2.5 py-0.5 text-[11px] text-nexus-muted">
          共 {{ tasks.length }} 条
        </span>
        <button
          type="button"
          :disabled="clearing || finishedCount === 0"
          class="inline-flex items-center gap-1 rounded-lg border border-nexus-border bg-nexus-elevated px-2.5 py-1 text-[11px] font-medium text-nexus-muted transition hover:border-rose-500/40 hover:bg-rose-500/10 hover:text-rose-600 disabled:cursor-not-allowed disabled:opacity-45 dark:hover:text-rose-400"
          :title="finishedCount > 0 ? `一键清空 ${finishedCount} 条已结束的抢卡历史与实时事件流` : '暂无已结束的历史记录可清空'"
          @click="emit('clear-history')"
        >
          <Trash2 class="h-3 w-3" />
          {{ clearing ? "清空中…" : "一键清空" }}
        </button>
      </div>
    </div>

    <!-- 状态快筛胶囊（超过 3 条记录时出现，百条历史秒筛胜出/未中签） -->
    <div
      v-if="tasks.length >= 3"
      class="mb-3 inline-flex max-w-full overflow-x-auto rounded-xl border border-nexus-border bg-nexus-elevated p-0.5 text-[11px]"
    >
      <button
        v-for="tab in ([
          { k: 'all', l: `全部 (${taskCounts.all})` },
          { k: 'running', l: `竞速中 (${taskCounts.running})` },
          { k: 'won', l: `胜出 (${taskCounts.won})` },
          { k: 'failed', l: `未中签/已停 (${taskCounts.failed})` }
        ] as const)"
        :key="tab.k"
        type="button"
        class="shrink-0 whitespace-nowrap rounded-lg px-2.5 py-1 font-medium transition"
        :class="
          statusFilter === tab.k
            ? 'bg-nexus-surface text-nexus-text shadow-sm'
            : 'text-nexus-muted hover:text-nexus-text'
        "
        @click="statusFilter = tab.k; expandedAll = false"
      >
        {{ tab.l }}
      </button>
    </div>

    <div v-if="loading && tasks.length === 0" class="space-y-2.5">
      <div v-for="i in 3" :key="i" class="nexus-skeleton h-16 w-full rounded-xl" />
    </div>

    <EmptyState
      v-else-if="tasks.length === 0"
      compact
      illustration="terminal"
      title="暂无抢卡记录"
      description="在左侧选好目标显卡档位与算力账号后点击启动，胜出后会自动取消其余并发探测并入池。"
    />

    <EmptyState
      v-else-if="filteredTasks.length === 0"
      compact
      illustration="search"
      title="当前状态下暂无竞速记录"
      description="可切换状态标签或一键查看全部历史竞速任务。"
      primary-label="查看全部记录"
      @primary="statusFilter = 'all'"
    />

    <div v-else class="space-y-2.5">
      <div
        v-for="task in visibleTasks"
        :key="task.id"
        class="group relative flex cursor-pointer flex-wrap items-center justify-between gap-3 overflow-hidden rounded-xl border py-3 pl-4 pr-3.5 text-xs transition-all"
        :class="
          selectedTaskId === task.id
            ? 'border-blue-500/50 bg-blue-500/8 shadow-sm'
            : 'border-nexus-border bg-nexus-elevated/65 hover:border-blue-500/35 hover:bg-nexus-elevated'
        "
        @click="emit('select', task.id)"
      >
        <!-- 左侧状态指示竖条 -->
        <span
          aria-hidden="true"
          class="absolute inset-y-2 left-1 w-[3px] rounded-full"
          :class="taskStatusMeta(task).barClass"
        />

        <div class="min-w-0 flex-1 space-y-1.5">
          <div class="flex flex-wrap items-center gap-1.5">
            <button type="button" class="truncate text-left font-semibold text-nexus-text hover:underline" @click.stop="emit('select', task.id)">{{ task.name }}</button>
            <StatusBadge
              :label="taskStatusMeta(task).label"
              :tone="taskStatusMeta(task).tone"
              :pulse="taskStatusMeta(task).pulse"
              dot
              size="xs"
            />
            <span
              v-if="selectedTaskId === task.id"
              class="inline-flex items-center gap-1 rounded-full border border-blue-500/35 bg-blue-500/12 px-2 py-0.5 text-[10px] font-medium text-blue-700 dark:text-blue-300"
            >
              <Eye class="h-2.5 w-2.5" />
              日志回看中
            </span>
            <span
              v-if="task.winner_gpu_type"
              class="num-tabular inline-flex items-center gap-1 rounded-full border border-emerald-500/30 bg-emerald-500/12 px-2 py-0.5 text-[11px] font-medium text-emerald-700 dark:text-emerald-300"
            >
              胜出 {{ task.winner_gpu_type }}（{{ task.winner_vram_gb }}G）
            </span>
          </div>

          <div class="flex flex-wrap items-center gap-x-3 gap-y-1 text-[11px] text-nexus-muted">
            <span class="inline-flex items-center gap-1">
              <Layers class="h-3 w-3 opacity-70" />
              {{ (task.gpu_priority ?? []).join(" → ") }}
            </span>
            <span v-if="taskRounds(task) > 0" class="num-tabular">已测 {{ taskRounds(task) }} 轮</span>
            <span class="num-tabular inline-flex items-center gap-1">
              <Clock class="h-3 w-3 opacity-70" />
              {{ formatShortTime(task.created_at) }}
            </span>
          </div>
          <p v-if="retryBlockReasons[task.id]" class="text-[11px] text-nexus-muted">{{ retryBlockReasons[task.id] }}</p>
          <p v-if="task.zero_cu_t4 && task.status === 'failed'" class="break-words text-[11px] text-amber-800 dark:text-amber-300">
            {{ task.logs?.find(entry => entry.type === "task_failed")?.message }}
          </p>
          <div v-if="unconfirmedTasks.has(task.id)" class="space-y-1 rounded-lg bg-amber-500/10 px-2.5 py-2 text-[11px] leading-relaxed text-amber-800 dark:text-amber-200" @click.stop>
            <p>云端尚未确认清理结果。再次申请前，请扫描游离卡并核对是否仍在计费。</p>
            <RouterLink to="/gpu-pool" class="inline-block font-semibold underline">前往显卡池核对</RouterLink>
          </div>
        </div>

        <div class="flex shrink-0 flex-wrap items-center gap-1.5">
          <button
            v-if="isRunningTask(task)"
            type="button"
            class="inline-flex items-center gap-1 rounded-lg border border-rose-500/35 bg-rose-500/10 px-2.5 py-1.5 text-[11px] font-semibold text-rose-600 transition hover:bg-rose-500/20 dark:text-rose-400"
            @click.stop="emit('stop', task.id)"
          >
            <Square class="h-3 w-3" />
            停止
          </button>
          <template v-else>
            <button
              v-if="isWonTask(task) && task.winner_node_id"
              type="button"
              class="nexus-btn-primary px-3 py-1.5 text-[11px]"
              @click.stop="emit('deploy', task)"
            >
              <Cpu class="h-3 w-3" />
              一键搭模型
            </button>
            <button
              type="button"
              :disabled="retryingTaskId === task.id || Boolean(retryBlockReasons[task.id])"
              class="inline-flex items-center gap-1 rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1.5 text-[11px] font-medium text-nexus-muted transition hover:border-blue-500/40 hover:text-nexus-text disabled:opacity-50"
              :title="retryBlockReasons[task.id] || (task.zero_cu_t4 ? '重新核对原账号余额并单次申请标准 T4' : '按原参数再抢一次')"
              @click.stop="emit('retry', task)"
            >
              <RotateCcw class="h-3 w-3" :class="retryingTaskId === task.id ? 'animate-spin text-blue-500' : ''" />
              重试
            </button>
            <button
              type="button"
              :disabled="deletingTaskId === task.id"
              class="inline-flex items-center gap-1 rounded-lg border border-nexus-border bg-nexus-surface px-2 py-1.5 text-[11px] text-nexus-muted transition hover:border-rose-500/40 hover:bg-rose-500/10 hover:text-rose-600 disabled:opacity-50 dark:hover:text-rose-400"
              title="删除该条历史记录"
              @click.stop="emit('delete-task', task)"
            >
              <Trash2 class="h-3 w-3" />
            </button>
          </template>
        </div>
      </div>

      <!-- 超过 8 条历史时提供折叠/展开开关，避免拉长右栏 -->
      <div v-if="filteredTasks.length > COLLAPSED_LIMIT" class="pt-1 text-center">
        <button
          type="button"
          class="inline-flex items-center gap-1 rounded-xl border border-nexus-border bg-nexus-elevated/70 px-3.5 py-1.5 text-[11px] font-medium text-nexus-secondary transition hover:border-blue-500/40 hover:text-nexus-text"
          @click="expandedAll = !expandedAll"
        >
          <ChevronUp v-if="expandedAll" class="h-3.5 w-3.5" />
          <ChevronDown v-else class="h-3.5 w-3.5" />
          {{ expandedAll ? `收起至前 ${COLLAPSED_LIMIT} 条` : `展开其余 ${hiddenCount} 条竞速记录` }}
        </button>
      </div>
    </div>
  </section>
</template>
