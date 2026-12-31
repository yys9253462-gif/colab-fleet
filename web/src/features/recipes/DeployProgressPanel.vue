<script setup lang="ts">
// 向导和在线模型共用展示层，探活由各自的页面调度。
import { computed, nextTick, onBeforeUnmount, ref, watch } from "vue";
import {
  Activity, AlertTriangle, ArrowDown, Check, CheckCircle2, Clock, Loader2, RefreshCw, Server, Terminal, Wrench
} from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import { useUiStore } from "@/shared/stores/uiStore";
import { maskDeploymentText } from "@/shared/utils/format";
import CopyButton from "@/shared/components/CopyButton.vue";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import { adaptLiveStatusTextForModality, awaitingOnlineProbe, CONTEXT_PRESETS, resolveStartupProgress } from "./vramEstimate";
import DeploymentStartupProgress from "./DeploymentStartupProgress.vue";
import { classifyLogLineTone, diagnoseDeploymentLogs, type DiagnosisActionKind } from "./deployDiagnostics";
import {
  formatSshEndpoint,
  isSshNode,
  nodeSourceBadgeClass,
  nodeSourceShortLabel
} from "./nodeSource";
import {
  DEPLOY_MILESTONES,
  formatHumanDuration,
  isDeploymentFailure, isDeploymentStopped,
  formatTimerClock,
  resolveDeployMilestoneIndex,
  resolveLiveElapsedSeconds
} from "./deployProgress";

type RecipeDeploymentOut = components["schemas"]["RecipeDeploymentOut"];
type PoolNodeOut = components["schemas"]["PoolNodeOut"];
type LiveStatus = components["schemas"]["DeploymentLiveStatusResponse"];
const props = defineProps<{
  deployment: Pick<RecipeDeploymentOut, "id" | "status" | "created_at" | "ready_at" | "elapsed_seconds" | "model_name" | "logs" | "mode" | "node_id" | "node_name"> & { engine_type?: string | null };
  hostNode?: PoolNodeOut | null;
  protocol: string;
  liveStatus?: LiveStatus | null;
  polling: boolean;
  pollError?: string;
  showActions?: boolean;
}>();
const emit = defineEmits<{ refresh: []; diagnose: [kind: DiagnosisActionKind] }>();
const ui = useUiStore();
// 同一部署短暂断线时仍显示上次进度。转为失败后，列表会移除探活缓存，保留末次失败日志。
const liveStatus = computed<LiveStatus | undefined>((last) => {
  if (props.liveStatus) return props.liveStatus;
  if (props.pollError || last?.stage === props.deployment.status) return last;
  return undefined;
});
const hostIsSsh = computed(() => isSshNode(props.hostNode));
const hostEndpoint = computed(() => formatSshEndpoint(props.hostNode, ui.privacyMask));
const logsExpanded = ref(true);
const logBoxRef = ref<HTMLElement | null>(null);
// 基于 deployment.created_at 每秒刷新部署耗时（关窗重开按真实创建时间精准续算，就绪/异常自动冻结）
const nowTickMs = ref(Date.now());
const frozenEndMs = ref<number | null>(null);
let elapsedTimer: number | null = null;

function displayText(text?: string) {
  return maskDeploymentText(text, ui.privacyMask, props.hostNode, props.deployment);
}
const logLines = computed<string[]>(() => {
  const recent = liveStatus.value?.recent_logs;
  return (recent?.length ? recent : props.deployment.logs || []).map(displayText);
});

const logsPlainText = computed(() => logLines.value.join("\n"));

const waitingForProbe = computed(() => awaitingOnlineProbe(liveStatus.value, props.deployment));
const startupProgress = computed(() => resolveStartupProgress(liveStatus.value, props.deployment));

// 重启和失败记录也可能带有上次的 ready_at，进度以本次实时状态为准。
const isStopped = computed(() => isDeploymentStopped(props.deployment.status, liveStatus.value?.stage));
const isReady = computed(() => !isStopped.value && (liveStatus.value?.ready ??
  (["running", "deployed"].includes(props.deployment.status) && Boolean(props.deployment.ready_at))
));
const isFailed = computed(() => isDeploymentFailure(props.deployment.status, liveStatus.value?.stage));


// 实时根据日志与状态生成中文排障诊断卡（就绪后不再显示）
const diagnosis = computed(() => {
  if (isReady.value || isStopped.value || waitingForProbe.value) return null;
  return diagnoseDeploymentLogs(
    logLines.value,
    isFailed.value ? "failed" : liveStatus.value?.stage,
    CONTEXT_PRESETS,
    { engineType: props.deployment.engine_type }
  );
});
const failureTailLines = computed<string[]>(() => (isFailed.value ? diagnosis.value?.remoteTailLines ?? [] : []));
const failureTailPlainText = computed(() => failureTailLines.value.join("\n"));

const stageTone = computed<"success" | "danger" | "info" | "neutral">(() => {
  if (isStopped.value) return "neutral";
  if (isReady.value) return "success";
  if (isFailed.value || diagnosis.value) return "danger";
  return "info";
});

const adaptedStatus = computed(() =>
  adaptLiveStatusTextForModality(
    props.protocol,
    props.deployment.model_name,
    isReady.value ? "ready" : liveStatus.value?.stage,
    displayText(liveStatus.value?.stage_label),
    displayText(liveStatus.value?.hint),
    startupProgress.value
  )
);

const stageText = computed(() => {
  if (isStopped.value) return "已停服";
  if (waitingForProbe.value && liveStatus.value?.stage === "starting") return "等待探活确认";
  if (isFailed.value && !liveStatus.value) return "部署失败";
  if (isReady.value) {
    return liveStatus.value?.latency_ms
      ? `${adaptedStatus.value.stageLabel} · 探测 ${liveStatus.value.latency_ms}ms`
      : adaptedStatus.value.stageLabel;
  }
  return adaptedStatus.value.stageLabel;
});

const effectiveReadyAt = computed(() => isReady.value || isFailed.value || isStopped.value || waitingForProbe.value
  ? liveStatus.value?.ready_at || props.deployment.ready_at
  : undefined
);
const effectiveBackendElapsed = computed<number | null>(() => {
  if (liveStatus.value?.ready_at && typeof liveStatus.value.elapsed_seconds === "number") {
    return liveStatus.value.elapsed_seconds;
  }
  if (props.deployment.ready_at && typeof props.deployment.elapsed_seconds === "number") {
    return props.deployment.elapsed_seconds;
  }
  if (typeof liveStatus.value?.elapsed_seconds === "number" && liveStatus.value.elapsed_seconds > 0) {
    return liveStatus.value.elapsed_seconds;
  }
  return typeof props.deployment.elapsed_seconds === "number" && props.deployment.elapsed_seconds > 0
    ? props.deployment.elapsed_seconds
    : null;
});

const elapsedSeconds = computed(() =>
  resolveLiveElapsedSeconds(
    props.deployment.created_at,
    effectiveReadyAt.value,
    effectiveBackendElapsed.value,
    frozenEndMs.value,
    nowTickMs.value,
    isReady.value || isFailed.value || isStopped.value
  )
);

const elapsedBadgeText = computed(() => {
  if (isStopped.value) {
    return effectiveReadyAt.value || (effectiveBackendElapsed.value !== null && effectiveBackendElapsed.value > 0)
      ? `启动耗时 ${formatHumanDuration(elapsedSeconds.value)}`
      : "已停服";
  }
  if (waitingForProbe.value) return effectiveReadyAt.value ? `启动耗时 ${formatHumanDuration(elapsedSeconds.value)}` : "启动耗时未知";
  if (isReady.value) return `总耗时 ${formatHumanDuration(elapsedSeconds.value)}`;
  if (isFailed.value) return `耗时 ${formatHumanDuration(elapsedSeconds.value)}`;
  return `已耗时 ${formatTimerClock(elapsedSeconds.value)}`;
});

const activeMilestoneIdx = computed(() =>
  resolveDeployMilestoneIndex(startupProgress.value?.phase || liveStatus.value?.stage || props.deployment.status, isReady.value, logLines.value)
);

function stopElapsedTimer(): void {
  if (elapsedTimer !== null) {
    window.clearInterval(elapsedTimer);
    elapsedTimer = null;
  }
}

function startElapsedTimer(): void {
  if (!props.deployment.id || elapsedTimer !== null) return;
  frozenEndMs.value = null;
  nowTickMs.value = Date.now();
  elapsedTimer = window.setInterval(() => {
    nowTickMs.value = Date.now();
  }, 1000);
}

watch(
  () => [isReady.value, isFailed.value || isStopped.value || waitingForProbe.value] as const,
  ([ready, failed]) => {
    if (ready || failed) {
      if (frozenEndMs.value === null) {
        frozenEndMs.value = Date.now();
      }
      stopElapsedTimer();
    } else {
      startElapsedTimer();
    }
  },
  { immediate: true }
);

function scrollLogsToBottom(): void {
  void nextTick(() => {
    if (logBoxRef.value) {
      logBoxRef.value.scrollTop = logBoxRef.value.scrollHeight;
    }
  });
}

watch(
  () => [logsExpanded.value, logLines.value.at(-1)] as const,
  ([expanded]) => {
    if (expanded) scrollLogsToBottom();
  },
  { immediate: true }
);

onBeforeUnmount(stopElapsedTimer);
</script>

<template>
  <div class="space-y-4 text-xs">
    <!-- 实时就绪进度与下载进度条 -->
    <div
      class="space-y-2.5 rounded-xl border p-3.5"
      :class="
        isStopped ? 'border-nexus-border bg-nexus-elevated text-nexus-secondary' : isReady
          ? 'border-emerald-500/35 bg-emerald-500/10 text-emerald-800 dark:text-emerald-200'
          : isFailed || diagnosis
          ? 'border-rose-500/35 bg-rose-500/10 text-rose-800 dark:text-rose-200'
          : 'border-sky-500/35 bg-sky-500/10 text-sky-900 dark:text-sky-200'
      "
    >
      <div class="flex flex-wrap items-center justify-between gap-2">
        <div class="flex flex-wrap items-center gap-2">
          <CheckCircle2 v-if="isReady" class="h-4 w-4 shrink-0 text-emerald-500" />
          <Activity v-else-if="isStopped" class="h-4 w-4 shrink-0 text-nexus-muted" />
          <Loader2 v-else-if="!isFailed && !diagnosis" class="h-4 w-4 shrink-0 animate-spin text-sky-500" />
          <Activity v-else class="h-4 w-4 shrink-0 text-rose-500" />
          <span class="font-semibold" role="status">{{ stageText }}</span>
          <StatusBadge :tone="stageTone" :pulse="!isReady && !isFailed && !isStopped" :label="isReady ? '已就绪' : isStopped ? '已停服' : isFailed ? '启动异常' : diagnosis ? '检测到报错' : '自动轮询中'" size="xs" />
          <span
            class="inline-flex items-center gap-1 rounded-full border px-2 py-0.5 font-mono text-[10px] font-semibold tabular-nums"
            :class="
              isStopped
                ? 'border-nexus-border bg-nexus-surface text-nexus-muted'
                : isReady
                ? 'border-emerald-500/40 bg-emerald-500/15 text-emerald-700 dark:text-emerald-300'
                : isFailed
                ? 'border-rose-500/40 bg-rose-500/15 text-rose-700 dark:text-rose-300'
                : 'border-sky-500/40 bg-sky-500/15 text-sky-700 dark:text-sky-300'
            "
            title="基于部署创建时刻持续计时，关窗重开按真实时间续算绝不归零"
          >
            <Clock class="h-3 w-3 shrink-0" :class="!isReady && !isFailed && !isStopped ? 'animate-pulse' : ''" />
            {{ elapsedBadgeText }}
          </span>
          <span
            v-if="hostNode"
            class="inline-flex items-center gap-1 rounded-full border px-2 py-0.5 text-[10px] font-semibold"
            :class="nodeSourceBadgeClass(hostNode)"
          >
            <Server v-if="hostIsSsh" class="h-3 w-3" />
            {{ nodeSourceShortLabel(hostNode) }}
            <template v-if="hostIsSsh && hostEndpoint"> · {{ hostEndpoint }}</template>
          </span>
        </div>
        <div class="flex items-center gap-1.5">
          <button
            type="button"
            v-if="!isStopped && (showActions || (!isFailed && !isReady))"
            :disabled="polling"
            class="inline-flex min-h-11 items-center gap-1 rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 text-xs sm:min-h-8 font-medium text-nexus-text hover:border-sky-500/40 disabled:opacity-50"
            @click="emit('refresh')"
          >
            <RefreshCw class="h-3 w-3" :class="polling ? 'animate-spin text-sky-500' : ''" />
            刷新进度
          </button>
          <slot name="tools" />
        </div>
      </div>

      <p v-if="(showActions || liveStatus?.hint) && (!pollError || liveStatus?.hint !== pollError)" class="text-[11px] leading-relaxed opacity-90">
        {{ isStopped ? "该模型已正常停服，部署进度不再刷新。" : adaptedStatus.hint }}
      </p>
      <p v-if="pollError && !isFailed" role="alert" class="break-words text-xs text-amber-800 dark:text-amber-300">
        部署进度刷新失败。{{ displayText(pollError) }}
      </p>

      <!-- 四阶段可视化搭建进度轨（下发装引擎 → 架构与核函数 → 拉取权重与显存加载 → 端口就绪） -->
      <div v-if="!isStopped && !waitingForProbe" class="grid grid-cols-2 gap-1.5 pt-0.5 sm:grid-cols-4" aria-label="模型搭建四阶段进度">
        <div
          v-for="(ms, idx) in DEPLOY_MILESTONES"
          :key="ms.step"
          class="flex items-center gap-1.5 rounded-lg border px-2 py-1.5 text-[10px] transition"
          :class="
            isReady || idx < activeMilestoneIdx
              ? 'border-emerald-500/35 bg-emerald-500/12 text-emerald-700 dark:text-emerald-300'
              : idx === activeMilestoneIdx
              ? isFailed || diagnosis
                ? 'border-rose-500/45 bg-rose-500/15 font-semibold text-rose-700 dark:text-rose-300'
                : 'border-sky-500/50 bg-sky-500/15 font-semibold text-sky-700 dark:text-sky-200'
              : 'border-nexus-border/70 bg-nexus-surface/55 text-nexus-muted opacity-75'
          "
        >
          <span
            class="inline-flex h-4 w-4 shrink-0 items-center justify-center rounded-full font-mono text-[9px] font-bold"
            :class="
              isReady || idx < activeMilestoneIdx
                ? 'bg-emerald-500 text-white'
                : idx === activeMilestoneIdx
                ? isFailed || diagnosis
                  ? 'bg-rose-500 text-white'
                  : 'animate-pulse bg-sky-500 text-white'
                : 'bg-nexus-elevated text-nexus-muted'
            "
          >
            <Check v-if="isReady || idx < activeMilestoneIdx" class="h-2.5 w-2.5" />
            <span v-else>{{ ms.step }}</span>
          </span>
          <span class="break-words">{{ idx === 2 && startupProgress?.phase === "compiling" ? startupProgress.title : ms.label }}</span>
        </div>
      </div>

      <DeploymentStartupProgress
        v-if="!isReady && !isFailed && !isStopped && startupProgress"
        class="pt-1"
        :progress="startupProgress"
      />
    </div>

    <!-- 部署报错中文智能排障诊断卡 -->
    <div
      v-if="diagnosis"
      class="space-y-2.5 rounded-xl border border-rose-500/40 bg-rose-500/8 p-3.5 text-rose-900 dark:text-rose-100"
    >
      <div class="flex flex-wrap items-center justify-between gap-2">
        <div class="flex items-center gap-2 font-semibold text-rose-700 dark:text-rose-300">
          <AlertTriangle class="h-4 w-4 shrink-0" />
          <span>智能排障诊断：{{ diagnosis.title }}</span>
        </div>
        <button
          v-if="showActions && diagnosis.actionKind !== 'none'"
          type="button"
          class="inline-flex items-center gap-1 rounded-lg bg-rose-600 px-2.5 py-1 text-[11px] font-semibold text-white transition hover:bg-rose-500"
          @click="emit('diagnose', diagnosis.actionKind)"
        >
          <Wrench class="h-3 w-3" />
          {{ diagnosis.actionLabel }}
        </button>
      </div>
      <p class="text-[11px] leading-relaxed text-rose-800/90 dark:text-rose-200/90">
        {{ diagnosis.summary }}
      </p>
      <ul class="space-y-1 pl-4 text-[11px] text-rose-800 dark:text-rose-200">
        <li v-for="(tip, i) in diagnosis.suggestions" :key="i" class="list-disc leading-relaxed">
          {{ tip }}
        </li>
      </ul>
      <div
        v-if="diagnosis.matchedLine"
        class="break-words rounded-lg border border-rose-500/25 bg-rose-500/10 px-2.5 py-1.5 font-mono text-[10px] text-rose-800 dark:bg-slate-950/90 dark:text-rose-300"
        :title="diagnosis.matchedLine"
      >
        命中日志：{{ diagnosis.matchedLine }}
      </div>
      <!-- SE-OPS-08：清晰展示远端真实错误尾行（完整多行可滚动 + 一键复制 + 隐私脱敏） -->
      <div
        v-if="failureTailLines.length > 0"
        data-testid="failure-remote-tail"
        class="overflow-hidden rounded-lg border border-rose-500/35 bg-slate-950 shadow-sm"
      >
        <div class="flex flex-wrap items-center justify-between gap-2 border-b border-slate-800 bg-slate-900/90 px-2.5 py-1.5 text-[10px] text-slate-300">
          <span class="font-semibold text-rose-300">远端真实错误尾行（已脱敏，共 {{ failureTailLines.length }} 行）</span>
          <CopyButton
            :text="failureTailPlainText"
            label="复制错误尾行"
            toast-target="远端错误尾行"
            variant="dark"
            size="xs"
          />
        </div>
        <div class="max-h-60 overflow-y-auto p-2.5 font-mono text-[11px] leading-relaxed">
          <div
            v-for="(line, idx) in failureTailLines"
            :key="idx"
            class="whitespace-pre-wrap break-all"
            :class="classifyLogLineTone(line)"
          >
            {{ line }}
          </div>
        </div>
      </div>
    </div>

    <slot />
    <!-- 脱敏实时启动日志终端（分级着色 + 自动滚底 + 亮色柔化外框） -->
    <div class="overflow-hidden rounded-xl border border-slate-300/80 bg-slate-950 shadow-sm dark:border-slate-800">
      <div class="flex flex-wrap items-center justify-between gap-2 border-b border-slate-800 bg-slate-900/90 px-3 py-1.5 text-[11px] text-slate-400">
        <button
          type="button"
          class="inline-flex items-center gap-1.5 font-mono text-slate-300 hover:text-white"
          @click="logsExpanded = !logsExpanded"
        >
          <Terminal class="h-3.5 w-3.5 text-emerald-400" />
          <span>{{ hostIsSsh ? "自有主机" : "远端节点" }}脱敏启动日志（{{ logLines.length }} 行）· {{ logsExpanded ? "点击收起" : "点击展开" }}</span>
        </button>
        <div class="flex items-center gap-1.5">
          <button
            v-if="logsExpanded && logLines.length > 0"
            type="button"
            title="滚动到最新日志底部"
            class="inline-flex min-h-[32px] items-center gap-1 rounded-md border border-slate-700 bg-slate-800/90 px-2.5 py-1 text-[10px] text-slate-200 hover:border-sky-500/60 hover:text-white sm:min-h-0 sm:px-2 sm:py-0.5"
            @click="scrollLogsToBottom"
          >
            <ArrowDown class="h-3 w-3" />
            到底部
          </button>
          <CopyButton
            v-if="logsPlainText"
            :text="logsPlainText"
            label="复制日志"
            toast-target="模型启动日志"
            variant="dark"
            size="xs"
          />
        </div>
      </div>
      <div
        v-if="logsExpanded"
        ref="logBoxRef"
        class="overflow-y-auto p-3 font-mono text-[11px] leading-relaxed"
        :class="isFailed ? 'max-h-72' : 'max-h-40'"
      >
        <div
          v-for="(line, idx) in logLines"
          :key="idx"
          class="whitespace-pre-wrap break-all"
          :class="classifyLogLineTone(line)"
        >
          {{ line }}
        </div>
        <div v-if="logLines.length === 0" class="text-slate-400">
          正在拉取远端容器初始化日志，请稍候...
        </div>
      </div>
    </div>
    <slot name="footer" :hasDiagnosis="Boolean(diagnosis)" />
  </div>
</template>
