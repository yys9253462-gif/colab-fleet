<script setup lang="ts">
// 单张在线模型部署卡片子组件（全模态语义图标与精准文案、安全剪贴板兜底、动态就绪边线、保活周期快切、就地重签与高亮日志终端）
import { computed, nextTick, onBeforeUnmount, ref, watch } from "vue";
import {
  Activity,
  AlertTriangle,
  ArrowDown,
  ArrowRight,
  BookOpen,
  Check,
  ClipboardCopy,
  Clock,
  HeartPulse,
  KeyRound,
  Pin,
  PowerOff,
  RefreshCw,
  RotateCcw,
  Server,
  SlidersHorizontal,
  Terminal,
  Wrench
} from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import { useUiStore } from "@/shared/stores/uiStore";
import { copyToClipboard, formatShortTime } from "@/shared/utils/format";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import GpuTelemetryBar from "@/shared/components/GpuTelemetryBar.vue";
import CopyButton from "@/shared/components/CopyButton.vue";
import ClientConnectDrawer from "./ClientConnectDrawer.vue";
import ModelMark from "../recipes/ModelMark.vue";
import ModelSpeedReadout from "./ModelSpeedReadout.vue";
import NodeAccountPoints from "../accounts/NodeAccountPoints.vue";
import NodeExpiryCountdown from "../accounts/NodeExpiryCountdown.vue";
import type { AccountPoints } from "../accounts/poolAccountPoints";
import { deploymentAudioProtocol } from "../playground/audioCapabilities";
import {
  adaptLiveStatusTextForModality,
  CONTEXT_PRESETS,
  extractDownloadProgress,
  resolveModalityUiMeta
} from "../recipes/vramEstimate";
import { classifyLogLineTone, diagnoseDeploymentLogs } from "../recipes/deployDiagnostics";
import {
  formatSshEndpoint,
  isSshNode,
  nodeSourceBadgeClass,
  nodeSourceShortLabel
} from "../recipes/nodeSource";
import {
  computeElapsedSeconds,
  formatHumanDuration,
  formatTimerClock,
  resolvePersistedReadySeconds
} from "../recipes/deployProgress";

type RecipeDeploymentOut = components["schemas"]["RecipeDeploymentOut"];
type PoolNodeOut = components["schemas"]["PoolNodeOut"];
type LiveStatus = components["schemas"]["DeploymentLiveStatusResponse"];

export interface CardTelemetry {
  vramUsedGb: number | null;
  vramTotalGb: number | null;
  vramPercent: number | null;
  gpuUtilPercent: number | null;
  temperatureC: number | null;
  live: boolean;
  sourceLabel: string;
}

const KEEP_ALIVE_PRESETS = [
  { seconds: 180, label: "3 分" },
  { seconds: 300, label: "5 分" },
  { seconds: 600, label: "10 分" }
] as const;

const props = defineProps<{
  deployment: RecipeDeploymentOut;
  active: boolean;
  pinned?: boolean;
  hostNode?: PoolNodeOut;
  accountPoints?: AccountPoints;
  accountNowMs: number;
  liveStatus?: LiveStatus;
  probeError?: string;
  telemetry: CardTelemetry;
  paramBadges: string[];
  defaultBaseUrl: string;
  freshKey?: string;
  probing?: boolean;
  rotating?: boolean;
  heartbeating?: boolean;
  togglingKeepAlive?: boolean;
}>();

const emit = defineEmits<{
  (e: "refresh-telemetry", id: string): void;
  (e: "open-progress", id: string): void;
  (e: "open-playground", dep: RecipeDeploymentOut): void;
  (e: "open-tuning", dep: RecipeDeploymentOut): void;
  (e: "request-rotate-key", dep: RecipeDeploymentOut): void;
  (e: "heartbeat", nodeId: string): void;
  (e: "toggle-keep-alive", node: PoolNodeOut): void;
  (e: "change-keep-alive-interval", payload: { node: PoolNodeOut; intervalSeconds: number }): void;
  (e: "request-stop", dep: RecipeDeploymentOut): void;
  (e: "redeploy", dep: RecipeDeploymentOut): void;
  (e: "navigate-fix", routePath: "/workbench" | "/settings"): void;
}>();

const ui = useUiStore();
const logsOpen = ref(false);
const guideOpen = ref(false);
const bundleCopied = ref(false);
const logBoxRef = ref<HTMLElement | null>(null);
const nowTickMs = ref(Date.now());
const frozenReadyEndMs = ref<number | null>(null);
let startupTimer: number | null = null;
let bundleCopiedTimer: number | null = null;

const resolvedApiKey = computed(() => props.freshKey || props.deployment.gateway_access?.api_key || "");
// 实时探活结果优先：ready_at 在失败时也会写入，且在线部署掉回 starting 后不会清空，不能单独当作"已就绪"。
const isReadyNow = computed(() => {
  if (props.liveStatus) return Boolean(props.liveStatus.ready);
  const st = (props.deployment.status || "").toLowerCase();
  return (st === "running" || st === "deployed") && Boolean(props.deployment.ready_at);
});
// 已运行模型的远端探针可能暂时不可达，仍保留首次就绪时的启动耗时。
const runningWithUnknownProbe = computed(() =>
  props.liveStatus?.stage === "unknown" && ["running", "deployed"].includes(props.deployment.status)
);
const isStarting = computed(() => props.active && !isReadyNow.value && !runningWithUnknownProbe.value);
// 只有明确的启动阶段才提供入口，老版本的运行记录可能没有 ready_at。
const canViewProgress = computed(() => {
  if (!props.active || props.liveStatus?.ready) return false;
  const stage = props.liveStatus?.stage;
  return ["deploying", "starting", "loading", "downloading"].includes(
    stage && stage !== "unknown" ? stage : props.deployment.status
  );
});
const startupElapsedSeconds = computed(() =>
  computeElapsedSeconds(props.deployment.created_at, frozenReadyEndMs.value, nowTickMs.value)
);
const persistedReadySeconds = computed<number | null>(() => {
  const readyAt = props.liveStatus?.ready_at || props.deployment.ready_at || "";
  const backendSec = props.liveStatus?.ready_at
    ? props.liveStatus.elapsed_seconds
    : props.deployment.ready_at
    ? props.deployment.elapsed_seconds
    : null;
  return resolvePersistedReadySeconds(props.deployment.created_at, readyAt, backendSec, frozenReadyEndMs.value);
});

function stopStartupTimer(): void {
  if (startupTimer !== null) {
    window.clearInterval(startupTimer);
    startupTimer = null;
  }
}

watch(
  () => [isStarting.value, isReadyNow.value] as const,
  ([starting, ready]) => {
    if (starting) {
      frozenReadyEndMs.value = null;
      nowTickMs.value = Date.now();
      if (startupTimer === null && typeof window !== "undefined") {
        startupTimer = window.setInterval(() => {
          nowTickMs.value = Date.now();
        }, 1000);
      }
    } else {
      if (props.active && ready && startupTimer !== null && frozenReadyEndMs.value === null) {
        frozenReadyEndMs.value = Date.now();
      }
      stopStartupTimer();
    }
  },
  { immediate: true }
);

const effectiveProtocol = computed(() =>
  deploymentAudioProtocol(props.deployment.gateway_access?.protocol, props.deployment.tuning_protocol || "openai-chat")
);

const modalityMeta = computed(() =>
  resolveModalityUiMeta(effectiveProtocol.value, props.deployment.model_name)
);

const adaptedStage = computed(() =>
  adaptLiveStatusTextForModality(
    effectiveProtocol.value,
    props.deployment.model_name,
    props.liveStatus?.ready ? "ready" : props.liveStatus?.stage,
    props.liveStatus?.stage_label,
    props.liveStatus?.hint
  )
);

const leftBorderClass = computed(() => {
  if (!props.active) return "";
  return props.liveStatus?.ready ? "border-l-[3px] border-l-emerald-500" : "border-l-[3px] border-l-nexus-accent";
});

const logLines = computed<string[]>(() => {
  if (props.liveStatus?.recent_logs?.length) return props.liveStatus.recent_logs;
  return props.deployment.logs || [];
});

const logsPlainText = computed(() => logLines.value.join("\n"));
const downloadProgress = computed(() => extractDownloadProgress(logLines.value));
const diagnosis = computed(() => {
  if (props.active && props.liveStatus?.ready) return null;
  if (!props.active && (props.deployment.status || "").toLowerCase() === "stopped") return null;
  return diagnoseDeploymentLogs(logLines.value, props.liveStatus?.stage === "failed" ? "failed" : props.deployment.status, CONTEXT_PRESETS);
});

const hostIsSsh = computed(() => isSshNode(props.hostNode));
const hostSshEndpoint = computed(() => formatSshEndpoint(props.hostNode, ui.privacyMask));

const showKeepAliveBar = computed(
  () =>
    props.active &&
    Boolean(props.hostNode && (props.hostNode.status === "running" || props.hostNode.status === "warm"))
);

const keepAliveMinutes = computed(() =>
  Math.max(1, Math.round((Number(props.hostNode?.keep_alive_interval_seconds) || 300) / 60))
);

function scrollLogsToBottom(): void {
  void nextTick(() => {
    if (logBoxRef.value) {
      logBoxRef.value.scrollTop = logBoxRef.value.scrollHeight;
    }
  });
}

watch(
  () => [logsOpen.value, logLines.value.length] as const,
  ([open]) => {
    if (open) scrollLogsToBottom();
  }
);

function toggleLogs(): void {
  logsOpen.value = !logsOpen.value;
  if (logsOpen.value && props.active && !props.liveStatus?.recent_logs?.length && !props.probing) {
    emit("refresh-telemetry", props.deployment.id);
  }
}

function logLineClass(line: string): string {
  return classifyLogLineTone(line);
}

function handleDiagnosisAction(): void {
  const kind = diagnosis.value?.actionKind;
  if (kind === "workbench") {
    emit("navigate-fix", "/workbench");
    return;
  }
  if (kind === "settings") {
    emit("navigate-fix", "/settings");
    return;
  }
  emit("redeploy", props.deployment);
}

// 统一使用全站安全复制兜底函数 copyToClipboard，并补齐 1.6 秒就地绿钩反馈
async function copyBundleSafely(): Promise<void> {
  const baseUrl = props.deployment.gateway_access?.base_url || props.defaultBaseUrl;
  const plainKey = resolvedApiKey.value;
  const hasPlain = Boolean(plainKey);
  const keyLine = hasPlain
    ? plainKey
    : "<旧历史密钥未存档明文，请点击「重签」升级为永久可显明文>";
  const text = `接口地址：${baseUrl}\n模型标识：${props.deployment.model_name}\n专属密钥：${keyLine}`;
  const ok = await copyToClipboard(text);
  if (ok) {
    bundleCopied.value = true;
    if (bundleCopiedTimer !== null) window.clearTimeout(bundleCopiedTimer);
    bundleCopiedTimer = window.setTimeout(() => {
      bundleCopied.value = false;
      bundleCopiedTimer = null;
    }, 1600);
    if (hasPlain) {
      ui.notify("success", "已复制完整网关三件套（含可用明文密钥）");
    } else {
      ui.notify(
        "info",
        "已复制接口地址与模型标识（密钥为占位符）",
        "该部署属于旧版历史密钥；点击下方密钥槽「重签」即可加密存档并永久直显明文"
      );
    }
  } else {
    ui.notify("error", "浏览器剪贴板受限，请手动选中三件套内容复制");
  }
}

onBeforeUnmount(() => {
  stopStartupTimer();
  if (bundleCopiedTimer !== null) {
    window.clearTimeout(bundleCopiedTimer);
    bundleCopiedTimer = null;
  }
});
</script>

<template>
  <article
    class="deployment nexus-card min-w-0 space-y-4 rounded-2xl p-4 text-xs sm:p-5"
    :class="leftBorderClass"
  >
    <div class="flex flex-wrap items-start justify-between gap-3">
      <div class="min-w-0 flex-auto space-y-2.5 sm:flex-1">
        <div class="flex flex-wrap items-center gap-x-2.5 gap-y-1.5">
          <div class="flex min-w-0 items-center gap-2.5">
            <ModelMark :kind="modalityMeta.kind" class="h-11 w-11" />
            <div class="min-w-0">
              <h3 class="break-words text-base font-semibold leading-snug text-nexus-text sm:text-lg" :title="deployment.model_name">
                {{ deployment.model_name }}
              </h3>
              <span class="text-nexus-muted">{{ modalityMeta.label }}</span>
            </div>
          </div>
          <span v-if="pinned" class="inline-flex items-center gap-1 rounded-md bg-nexus-accent-soft px-2 py-1 text-xs font-semibold text-nexus-accent">
            <Pin class="h-3 w-3" aria-hidden="true" />已置顶
          </span>
          <StatusBadge
            :title="probeError"
            :tone="
              !active
                ? deployment.status === 'failed'
                  ? 'danger'
                  : 'neutral'
                : probeError
                ? 'danger'
                : liveStatus?.ready
                ? 'success'
                : 'info'
            "
            dot
            :pulse="active && !liveStatus?.ready"
            :label="
              !active
                ? deployment.status === 'failed'
                  ? '部署失败'
                  : '已下线'
                : liveStatus?.ready
                ? `已就绪 · ${liveStatus.latency_ms}ms`
                : probeError && !liveStatus
                ? '探活失败'
                : adaptedStage.stageLabel
            "
          />
          <span
            v-if="isStarting"
            class="num-tabular inline-flex items-center gap-1 text-nexus-accent"
            title="从部署创建时刻实时累计启动耗时"
          >
            <Clock class="h-3 w-3 shrink-0 animate-pulse" />
            已耗时 {{ formatTimerClock(startupElapsedSeconds) }}
          </span>
          <span
            v-else-if="active && persistedReadySeconds !== null"
            class="num-tabular inline-flex items-center gap-1 text-nexus-muted"
            title="本次模型拉起至端口就绪累计启动耗时（已持久化记录）"
          >
            <Clock class="h-3 w-3 shrink-0" />
            启动耗时 {{ formatHumanDuration(persistedReadySeconds) }}
          </span>
        </div>
        <div class="flex flex-wrap items-center gap-x-2 gap-y-1 text-nexus-muted">
          <span class="truncate">{{ deployment.recipe_name }}</span>
          <span>·</span>
          <button
            type="button"
            title="直达远端工作台并锁定该承载显卡节点"
            class="inline-flex min-h-11 min-w-0 max-w-full items-center gap-1 rounded-md py-1 text-nexus-accent hover:underline sm:min-h-0"
            @click="emit('navigate-fix', '/workbench')"
          >
            <Terminal class="h-3 w-3 shrink-0" />
            <span class="truncate">{{ deployment.node_name }}</span>
          </button>
          <span
            v-if="hostNode"
            class="inline-flex items-center gap-1 rounded-full border px-1.5 py-0.5 text-[10px] font-medium"
            :class="nodeSourceBadgeClass(hostNode)"
          >
            <Server v-if="hostIsSsh" class="h-2.5 w-2.5" />
            {{ nodeSourceShortLabel(hostNode) }}
          </span>
          <span>·</span>
          <span class="num-tabular">{{ formatShortTime(deployment.created_at) }}</span>
        </div>

        <!-- 承载节点托管状态栏：自有主机展示常驻直连徽标，云端算力展示防空闲回收保活开关与周期快切 -->
        <div v-if="showKeepAliveBar && hostNode" class="flex flex-wrap items-center gap-2">
          <template v-if="hostIsSsh">
            <span class="inline-flex items-center gap-1.5 rounded-full border border-indigo-500/35 bg-indigo-500/12 px-2.5 py-0.5 font-medium text-indigo-700 dark:text-indigo-300">
              <Server class="h-3 w-3 shrink-0" />
              自有主机常驻 · 免防回收保活
            </span>
            <span
              v-if="hostSshEndpoint"
              class="truncate font-mono text-[10px] text-nexus-muted"
              title="自有主机连接端点（受右上角隐私打码保护）"
            >
              {{ hostSshEndpoint }}
            </span>
            <span v-if="hostNode.last_heartbeat_at" class="num-tabular text-nexus-muted">
              最近连通 {{ formatShortTime(hostNode.last_heartbeat_at) }}
            </span>
          </template>

          <template v-else>
            <span
              class="inline-flex items-center gap-1.5 rounded-full border px-2 py-0.5 font-medium"
              :class="
                hostNode.keep_alive_enabled
                  ? 'border-emerald-500/30 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300'
                  : 'border-amber-500/35 bg-amber-500/10 text-amber-700 dark:text-amber-300'
              "
            >
              <span
                class="h-1.5 w-1.5 rounded-full"
                :class="hostNode.keep_alive_enabled ? 'animate-pulse bg-emerald-500' : 'bg-amber-500'"
              />
              {{
                hostNode.keep_alive_enabled
                  ? `自动保活 · 每 ${keepAliveMinutes} 分 · 成功 ${hostNode.keep_alive_count || 0} 次`
                  : "自动保活未开启"
              }}
            </span>

            <span v-if="hostNode.last_keep_alive_at" class="num-tabular text-nexus-muted">
              上次成功心跳 {{ formatShortTime(hostNode.last_keep_alive_at) }}
            </span>

            <button
              type="button"
              :disabled="togglingKeepAlive"
              :title="hostNode.keep_alive_enabled ? '关闭承载显卡周期自动保活' : '开启承载显卡周期自动保活，防云端空闲回收'"
              class="nexus-btn-secondary min-h-11 sm:min-h-8 sm:px-2 sm:py-1"
              @click="emit('toggle-keep-alive', hostNode)"
            >
              {{ togglingKeepAlive ? "切换中..." : hostNode.keep_alive_enabled ? "关闭保活" : "开启保活" }}
            </button>

            <!-- 保活周期快切（3 分 / 5 分 / 10 分，移动端热区放大防误触） -->
            <div
              v-if="hostNode.keep_alive_enabled"
              class="keep-presets inline-flex max-w-full flex-wrap items-center gap-1 rounded-lg border border-nexus-border bg-nexus-bg p-0.5 text-xs sm:gap-0.5"
            >
              <button
                v-for="p in KEEP_ALIVE_PRESETS"
                :key="p.seconds"
                type="button"
                :disabled="togglingKeepAlive"
                class="inline-flex min-h-11 items-center rounded px-2.5 py-1 text-xs disabled:opacity-50 sm:min-h-7 sm:px-2"
                :class="
                  (hostNode.keep_alive_interval_seconds || 300) === p.seconds
                    ? 'bg-nexus-surface font-semibold text-nexus-accent'
                    : 'text-nexus-muted hover:text-nexus-text'
                "
                @click="emit('change-keep-alive-interval', { node: hostNode, intervalSeconds: p.seconds })"
              >
                {{ p.label }}
              </button>
            </div>

            <span
              v-if="hostNode.last_keep_alive_error"
              :title="hostNode.last_keep_alive_error"
              class="inline-flex max-w-full items-center gap-1 break-words text-[10px] text-amber-700 dark:text-amber-300"
            >
              <AlertTriangle class="h-3 w-3 shrink-0" />
              <span class="truncate">上次保活告警：{{ hostNode.last_keep_alive_error }}</span>
            </span>
          </template>
        </div>

        <div v-if="paramBadges.length > 0" class="flex flex-wrap gap-1.5 pt-0.5">
          <span
            v-for="b in paramBadges"
            :key="b"
            class="max-w-full break-words rounded-md border border-nexus-border bg-nexus-bg px-2 py-0.5 text-xs text-nexus-secondary"
          >
            {{ b }}
          </span>
        </div>
      </div>

      <div class="flex flex-wrap items-center gap-2" :class="{ 'w-full sm:w-auto': canViewProgress }">
        <button
          v-if="canViewProgress"
          type="button"
          aria-haspopup="dialog"
          class="nexus-btn-primary min-h-11 flex-1 whitespace-nowrap sm:min-h-9 sm:flex-none"
          @click="emit('open-progress', deployment.id)"
        >
          <Activity class="h-4 w-4" aria-hidden="true" />
          查看部署进度
        </button>
        <button
          type="button"
          class="nexus-btn-secondary shrink-0 transition"
          :class="bundleCopied ? 'border-emerald-500/45 bg-emerald-500/12 text-emerald-700 dark:text-emerald-300' : ''"
          @click="void copyBundleSafely()"
        >
          <Check v-if="bundleCopied" class="h-3.5 w-3.5 text-emerald-500" />
          <ClipboardCopy v-else class="h-3.5 w-3.5 text-sky-500" />
          {{ bundleCopied ? "已复制" : freshKey ? "复制完整三件套" : "复制地址与模型" }}
        </button>
      </div>
    </div>

    <div v-if="hostNode?.source_type === 'colab'" class="space-y-1 border-t border-nexus-border pt-3 text-xs text-nexus-muted">
      <NodeAccountPoints
        :account="accountPoints"
        :label="hostNode.account_alias"
        :linked="Boolean(hostNode.account_id)"
        :simulation="hostNode.mode === 'simulation'"
      />
      <div v-if="hostNode.status === 'running' || hostNode.status === 'warm'" class="flex flex-wrap items-baseline gap-x-3">
        <NodeExpiryCountdown :node="hostNode" :now-ms="accountNowMs" show-host-start />
      </div>
    </div>
    <p v-else-if="!hostNode" class="text-[11px] text-nexus-muted">暂无承载显卡信息</p>

    <!-- 实时显卡占用率监控条 -->
    <GpuTelemetryBar
      v-if="active"
      :vram-used-gb="telemetry.vramUsedGb"
      :vram-total-gb="telemetry.vramTotalGb"
      :vram-percent="telemetry.vramPercent"
      :gpu-util-percent="telemetry.gpuUtilPercent"
      :temperature-c="telemetry.temperatureC"
      :source-label="telemetry.sourceLabel"
      :live="telemetry.live"
      show-refresh
      :refreshing="Boolean(probing)"
      @refresh="emit('refresh-telemetry', deployment.id)"
    />

    <ModelSpeedReadout
      v-if="active && modalityMeta.kind === 'chat' && ['deployed', 'running'].includes(deployment.status)"
      :live-status="liveStatus"
    />

    <!-- 启动中内嵌实时权重下载进度条（非就绪且日志出现下载进度时展示） -->
    <div
      v-if="active && !liveStatus?.ready && downloadProgress.percent !== null"
      class="space-y-1 rounded-xl border border-sky-500/30 bg-sky-500/8 px-3 py-2 text-[11px] text-sky-800 dark:text-sky-200"
    >
      <div class="flex items-center justify-between font-mono">
        <span>正在拉取模型权重 {{ downloadProgress.summaryText || "" }}</span>
        <span>{{ downloadProgress.percent }}%{{ downloadProgress.speedText ? ` · ${downloadProgress.speedText}` : "" }}</span>
      </div>
      <div class="h-1.5 w-full overflow-hidden rounded-full bg-slate-900/15 dark:bg-slate-950/60">
        <div
          class="h-full rounded-full bg-nexus-accent"
          :style="{ width: `${Math.min(100, Math.max(4, downloadProgress.percent))}%` }"
        />
      </div>
    </div>

    <!-- 部署报错中文智能排障诊断卡（失败记录或日志检出致命报错时直出） -->
    <div
      v-if="diagnosis"
      class="space-y-2 rounded-xl border border-rose-500/40 bg-rose-500/8 px-3.5 py-3 text-rose-900 dark:text-rose-100"
    >
      <div class="flex flex-wrap items-center justify-between gap-2">
        <div class="flex items-center gap-1.5 font-semibold text-rose-700 dark:text-rose-300">
          <AlertTriangle class="h-3.5 w-3.5 shrink-0" />
          <span>排障诊断：{{ diagnosis.title }}</span>
        </div>
        <div class="flex items-center gap-1.5">
          <button
            v-if="!logsOpen"
            type="button"
            class="rounded-lg border border-rose-500/35 bg-nexus-surface px-2 py-0.5 text-[10px] font-medium text-nexus-text hover:border-sky-500/40"
            @click="logsOpen = true"
          >
            展开日志
          </button>
          <button
            v-if="diagnosis.actionKind !== 'none'"
            type="button"
            class="inline-flex items-center gap-1 rounded-lg bg-rose-600 px-2.5 py-1 text-[10px] font-semibold text-white transition hover:bg-rose-500"
            @click="handleDiagnosisAction"
          >
            <Wrench class="h-3 w-3" />
            {{ diagnosis.actionLabel }}
          </button>
        </div>
      </div>
      <p class="text-[11px] leading-relaxed text-rose-800/90 dark:text-rose-200/90">
        {{ diagnosis.summary }}
      </p>
      <ul class="space-y-0.5 pl-4 text-[11px] text-rose-800 dark:text-rose-200">
        <li v-for="(tip, i) in diagnosis.suggestions" :key="i" class="list-disc leading-relaxed">
          {{ tip }}
        </li>
      </ul>
      <div
        v-if="diagnosis.matchedLine"
        class="break-words rounded-md border border-rose-500/25 bg-rose-500/10 px-2 py-1 font-mono text-[10px] text-rose-800 dark:bg-slate-950/90 dark:text-rose-300"
        :title="diagnosis.matchedLine"
      >
        命中日志：{{ diagnosis.matchedLine }}
      </div>
    </div>

    <!-- 网关接入信息 -->
    <div class="endpoint-grid grid grid-cols-1 divide-y divide-nexus-border rounded-xl border border-nexus-border bg-nexus-bg md:grid-cols-3 md:divide-x md:divide-y-0">
      <div class="min-w-0 px-3 py-2.5">
        <div class="mb-1 flex flex-wrap items-center justify-between gap-1 text-nexus-muted">
          <span>接口地址</span>
          <CopyButton :text="deployment.gateway_access?.base_url || defaultBaseUrl" toast-target="接口地址" size="xs" />
        </div>
        <div class="truncate font-mono text-nexus-text" :title="deployment.gateway_access?.base_url || defaultBaseUrl">
          {{ deployment.gateway_access?.base_url || defaultBaseUrl }}
        </div>
      </div>

      <div class="min-w-0 px-3 py-2.5">
        <div class="mb-1 flex flex-wrap items-center justify-between gap-1 text-nexus-muted">
          <span>模型标识</span>
          <CopyButton :text="deployment.model_name" toast-target="模型标识" size="xs" />
        </div>
        <div class="truncate font-mono text-nexus-text" :title="deployment.model_name">{{ deployment.model_name }}</div>
      </div>

      <div class="min-w-0 px-3 py-2.5">
        <div class="mb-1 flex flex-wrap items-center justify-between gap-1 text-nexus-muted">
          <span>专属密钥</span>
          <div class="flex items-center gap-1">
            <CopyButton
              v-if="resolvedApiKey"
              :text="resolvedApiKey"
              toast-target="专属接口密钥"
              size="xs"
            />
            <button
              v-if="active"
              type="button"
              :disabled="rotating"
              title="原地重签新明文密钥并加密存档（旧密钥立即失效，重签后永久直接回显明文）"
              class="inline-flex items-center gap-0.5 rounded-md border border-amber-500/40 bg-amber-500/10 px-1.5 py-0.5 text-[10px] font-medium text-amber-800 hover:bg-amber-500/20 disabled:opacity-50 dark:text-amber-300"
              @click="emit('request-rotate-key', deployment)"
            >
              <KeyRound class="h-2.5 w-2.5" />
              重签
            </button>
          </div>
        </div>
        <div
          class="truncate font-mono text-amber-700 dark:text-amber-300"
          :title="resolvedApiKey || deployment.gateway_access?.api_key_prefix || ''"
        >
          {{
            resolvedApiKey ||
            (deployment.gateway_access?.api_key_prefix
              ? `${deployment.gateway_access.api_key_prefix}（旧密钥，可重签升级直显）`
              : "点击右侧重签获取明文")
          }}
        </div>
      </div>
    </div>

    <!-- 快捷操作栏（按模态精准命名主动作按钮） -->
    <div class="deployment-actions flex flex-wrap items-center justify-between gap-2 border-t border-nexus-border pt-4 max-sm:[&>div]:grid max-sm:[&>div]:w-full max-sm:[&>div]:grid-cols-2 max-sm:[&_button]:min-h-11">
      <div class="flex flex-wrap items-center gap-2">
        <button
          v-if="active"
          type="button"
          class="nexus-btn-primary py-1.5"
          @click="emit('open-playground', deployment)"
        >
          {{ modalityMeta.actionLabel }}
          <ArrowRight class="h-3.5 w-3.5" />
        </button>
        <button
          v-if="active && deployment.supports_tuning"
          type="button"
          class="nexus-btn-secondary"
          @click="emit('open-tuning', deployment)"
        >
          <SlidersHorizontal class="h-3.5 w-3.5" />
          调优参数
        </button>
        <button
          type="button"
          class="nexus-btn-secondary"
          :aria-expanded="guideOpen"
          :class="{ 'border-nexus-accent/40 bg-nexus-accent-soft text-nexus-accent': guideOpen }"
          @click="guideOpen = !guideOpen"
        >
          <BookOpen class="h-3.5 w-3.5" />
          {{ guideOpen ? "收起接入指南" : "客户端接入指南" }}
        </button>
        <button
          type="button"
          class="nexus-btn-secondary"
          :aria-expanded="logsOpen"
          @click="toggleLogs"
        >
          <Terminal class="h-3.5 w-3.5" />
          {{ logsOpen ? "收起日志" : active ? "实时日志" : "部署日志" }}
        </button>
      </div>

      <div class="flex flex-wrap items-center gap-2">
        <button
          v-if="active"
          type="button"
          :disabled="heartbeating"
          :title="hostIsSsh ? '立即检测自有主机连通状态并刷新显存与温度遥测' : '立即向承载显卡发送一次保活心跳并刷新令牌与实时负载'"
          class="nexus-btn-secondary"
          @click="emit('heartbeat', deployment.node_id)"
        >
          <HeartPulse class="h-3.5 w-3.5" :class="heartbeating ? 'animate-pulse' : ''" />
          {{ heartbeating ? (hostIsSsh ? "自检中..." : "心跳中...") : hostIsSsh ? "连通自检" : "立即心跳" }}
        </button>
        <button
          v-if="active"
          type="button"
          class="nexus-btn-danger"
          @click="emit('request-stop', deployment)"
        >
          <PowerOff class="h-3.5 w-3.5" />
          下线停服
        </button>
        <button
          v-else
          type="button"
          class="nexus-btn-primary col-span-2"
          @click="emit('redeploy', deployment)"
        >
          <RotateCcw class="h-3.5 w-3.5" />
          重新部署该模型
        </button>
      </div>
    </div>

    <!-- 可展开第三方客户端接入指南抽屉 -->
    <ClientConnectDrawer
      v-if="guideOpen"
      :deployment="deployment"
      :default-base-url="defaultBaseUrl"
      :fresh-key="freshKey"
      :can-rotate-key="active"
      @request-rotate-key="emit('request-rotate-key', deployment)"
    />

    <!-- 折叠暗黑日志终端（分级着色 + 一键滚底 + variant="dark" 复制钮 + 亮色柔化外框） -->
    <div v-if="logsOpen" class="overflow-hidden rounded-xl border border-slate-300/80 bg-slate-950 shadow-sm dark:border-slate-800">
      <div class="flex flex-wrap items-center justify-between gap-2 border-b border-slate-800 bg-slate-900/80 px-3 py-1.5 text-[11px] text-slate-400">
        <div class="flex items-center gap-1.5">
          <span class="h-2 w-2 rounded-full bg-rose-500/80" />
          <span class="h-2 w-2 rounded-full bg-amber-400/80" />
          <span class="h-2 w-2 rounded-full bg-emerald-400/80" />
          <span class="ml-1 font-mono text-slate-300">{{ active ? "远端推理实时日志" : "已保存的部署日志" }}（{{ logLines.length }} 行）</span>
        </div>
        <div class="flex items-center gap-1.5">
          <button
            v-if="logLines.length > 0"
            type="button"
            title="滚动到最新日志底部"
            class="inline-flex min-h-[32px] items-center gap-1 rounded-md border border-slate-700 bg-slate-800/90 px-2.5 py-1 text-[10px] text-slate-200 hover:border-sky-500/60 hover:text-white sm:min-h-0 sm:px-2 sm:py-0.5"
            @click="scrollLogsToBottom"
          >
            <ArrowDown class="h-3 w-3" />
            到底部
          </button>
          <button
            v-if="active"
            type="button"
            :disabled="probing"
            class="inline-flex min-h-[32px] items-center gap-1 rounded-md border border-slate-700 bg-slate-800/90 px-2.5 py-1 text-[10px] text-slate-200 hover:border-sky-500/60 hover:text-white disabled:opacity-50 sm:min-h-0 sm:px-2 sm:py-0.5"
            @click="emit('refresh-telemetry', deployment.id)"
          >
            <RefreshCw class="h-3 w-3" :class="probing ? 'animate-spin text-sky-400' : ''" />
            刷新日志
          </button>
          <CopyButton
            v-if="logsPlainText"
            :text="logsPlainText"
            label="复制日志"
            :toast-target="active ? '模型实时日志' : '部署日志'"
            variant="dark"
            size="xs"
          />
        </div>
      </div>
      <div ref="logBoxRef" class="max-h-56 overflow-y-auto p-3 font-mono text-[11px] leading-relaxed">
        <div
          v-for="(line, idx) in logLines"
          :key="idx"
          class="whitespace-pre-wrap break-all"
          :class="logLineClass(line)"
        >
          {{ line }}
        </div>
        <div v-if="logLines.length === 0" class="text-slate-500">
          {{ probing ? "正在从承载节点拉取最新进程日志..." : "暂无启动日志，点击右上角「刷新日志」拉取最新输出。" }}
        </div>
      </div>
    </div>
  </article>
</template>

<style scoped>
.deployment { container-type: inline-size; }
.deployment h3 { overflow-wrap: anywhere; }
.keep-presets button { min-width: 2.75rem; font-family: var(--nexus-display); }
.endpoint-grid > div { padding-inline: 1rem; }
.endpoint-grid > div > :first-child { color: var(--nexus-secondary); font-weight: 500; }
.deployment-actions button[aria-expanded="true"] { color: var(--nexus-accent); background: var(--nexus-accent-soft); }
@container (max-width: 50rem) {
  .deployment-actions > div { width: 100%; }
  .deployment-actions button { flex: 1 1 auto; min-width: 0; padding-inline: .375rem; }
  .deployment-actions svg { flex-shrink: 0; }
}
@media (max-width: 639px) {
  .endpoint-grid > div { padding: .5rem .8rem .75rem; }
  .endpoint-grid :deep(button) { min-height: 44px; min-width: 44px; justify-content: center; }
}
</style>
