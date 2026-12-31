<script setup lang="ts">
// 单张在线模型部署卡片子组件（全模态语义图标与精准文案、安全剪贴板兜底、动态就绪边线、保活周期快切、就地重签与高亮日志终端）
import { computed, defineAsyncComponent, nextTick, onBeforeUnmount, ref, watch } from "vue";
import { lazyModule } from "@/shared/lazyModule";
import {
  Activity,
  AudioLines,
  Box,
  CalendarClock,
  Clapperboard,
  Hourglass,
  Image as Picture,
  Link2,
  MessageSquareText,
  Mic,
  Wallet,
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
import { copyToClipboard, formatDeploymentNode, formatShortTime, maskDeploymentText } from "@/shared/utils/format";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import GpuTelemetryBar from "@/shared/components/GpuTelemetryBar.vue";
import CopyButton from "@/shared/components/CopyButton.vue";
const ClientConnectDrawer = defineAsyncComponent(
  lazyModule("ClientConnectDrawer", () => import("./ClientConnectDrawer.vue"))
);
import FixedKeySwitch from "./FixedKeySwitch.vue";
import ModelSpeedReadout from "./ModelSpeedReadout.vue";
import NodeAccountPoints from "../accounts/NodeAccountPoints.vue";
import NodeExpiryCountdown from "../accounts/NodeExpiryCountdown.vue";
import type { AccountPoints } from "../accounts/poolAccountPoints";
import { deploymentAudioProtocol } from "../playground/audioCapabilities";
import {
  adaptLiveStatusTextForModality,
  awaitingOnlineProbe,
  CONTEXT_PRESETS,
  resolveStartupProgress,
  resolveModalityUiMeta
} from "../recipes/vramEstimate";
import DeploymentStartupProgress from "../recipes/DeploymentStartupProgress.vue";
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
  (e: "request-fixed-key", dep: RecipeDeploymentOut): void;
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

const keyUnavailable = computed(() => props.deployment.gateway_access?.key_unavailable_reason || "");
const resolvedApiKey = computed(() => props.active && !keyUnavailable.value ? props.freshKey || props.deployment.gateway_access?.api_key || "" : "");
watch(resolvedApiKey, () => { bundleCopied.value = false; });
// 实时探活结果优先：ready_at 在失败时也会写入，且在线部署掉回 starting 后不会清空，不能单独当作"已就绪"。
const isReadyNow = computed(() => {
  if (props.liveStatus) return Boolean(props.liveStatus.ready);
  const st = (props.deployment.status || "").toLowerCase();
  return (st === "running" || st === "deployed") && Boolean(props.deployment.ready_at);
});
// 已运行模型的远端探针可能暂时不可达，仍保留首次就绪时的启动耗时。
const waitingForProbe = computed(() => awaitingOnlineProbe(props.liveStatus, props.deployment));
const isStarting = computed(() => props.active && !isReadyNow.value && !waitingForProbe.value);
// 只有明确的启动阶段才提供入口，老版本的运行记录可能没有 ready_at。
const canViewProgress = computed(() => {
  if (!props.active || props.liveStatus?.ready || waitingForProbe.value) return false;
  const stage = props.liveStatus?.stage;
  return ["deploying", "starting", "loading", "downloading", "compiling"].includes(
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

function displayText(text?: string) {
  return maskDeploymentText(text, ui.privacyMask, props.hostNode, props.deployment);
}
const startupProgress = computed(() => resolveStartupProgress(props.liveStatus, props.deployment));
const adaptedStage = computed(() =>
  adaptLiveStatusTextForModality(
    effectiveProtocol.value,
    props.deployment.model_name,
    props.liveStatus?.ready ? "ready" : props.liveStatus?.stage,
    waitingForProbe.value && props.liveStatus?.stage === "starting" ? "等待探活确认" : displayText(props.liveStatus?.stage_label),
    displayText(props.liveStatus?.hint),
    startupProgress.value
  )
);

const modelIcons = {
  chat: MessageSquareText,
  image: Picture,
  video: Clapperboard,
  audio: AudioLines,
  transcription: Mic
} as const;

const logLines = computed<string[]>(() => {
  const recent = props.liveStatus?.recent_logs;
  return (recent?.length ? recent : props.deployment.logs || []).map(displayText);
});

const logsPlainText = computed(() => logLines.value.join("\n"));
const diagnosis = computed(() => {
  if (props.active && (props.liveStatus?.ready || waitingForProbe.value)) return null;
  if (!props.active && (props.deployment.status || "").toLowerCase() === "stopped") return null;
  return diagnoseDeploymentLogs(
    logLines.value,
    props.liveStatus?.stage === "failed" ? "failed" : props.deployment.status,
    CONTEXT_PRESETS,
    { engineType: props.deployment.engine_type }
  );
});
const failureTailLines = computed<string[]>(() => diagnosis.value?.remoteTailLines ?? []);
const failureTailPlainText = computed(() => failureTailLines.value.join("\n"));

const hostIsSsh = computed(() => isSshNode(props.hostNode));
const hostSshEndpoint = computed(() => formatSshEndpoint(props.hostNode, ui.privacyMask));
const hostVerifiedStopped = computed(() =>
  Boolean(props.hostNode && props.hostNode.source_type === "colab" && props.hostNode.status === "stopped" && props.hostNode.verified_stopped)
);
const hostAccountMissing = computed(() =>
  Boolean(props.hostNode && props.hostNode.source_type === "colab" && props.hostNode.account_missing && !hostVerifiedStopped.value)
);
const hostStoppedAccountMissing = computed(() =>
  Boolean(props.hostNode && hostVerifiedStopped.value && (props.hostNode.account_missing || (!props.hostNode.account_alias && !props.accountPoints)))
);
function parseHostTimestampUtc(raw?: string | null): number | null {
  const s = (raw || "").trim();
  if (!s) return null;
  const normalized = /^\d{4}-\d{2}-\d{2}[ T]\d{2}:\d{2}:\d{2}(?:\.\d+)?$/.test(s)
    ? s.replace(" ", "T") + "Z"
    : s;
  const ms = Date.parse(normalized);
  return Number.isFinite(ms) ? ms : null;
}

const balanceRunsOutBeforeExpiry = computed(() => {
  const node = props.hostNode;
  const hours = props.accountPoints?.runwayHours;
  if (!node || node.source_type !== "colab" || (node.status !== "running" && node.status !== "warm")) return false;
  const isCurrentlyFreeZeroCuT4 =
    typeof node.cu_per_hour === "number" &&
    Number.isFinite(node.cu_per_hour) &&
    node.cu_per_hour <= 0 &&
    (node.zero_cu_t4 === true || (node.cu_per_hour === 0 && /\bT4\b|^T4[-_/]/i.test((node.gpu_type || "").trim())));
  if (isCurrentlyFreeZeroCuT4) return false;
  if (hours == null || !Number.isFinite(hours) || hours < 0) return false;
  const nowMs = props.accountNowMs;
  const recorded = parseHostTimestampUtc(node.created_at);
  const official = parseHostTimestampUtc(node.runtime_started_at);
  const estimated = parseHostTimestampUtc(node.runtime_estimated_at);
  const tolerance = 60_000;
  let startMs: number | null = null;
  if (official !== null && official <= nowMs + tolerance && (recorded === null || official <= recorded + tolerance)) {
    startMs = official;
  } else if (recorded !== null && (node.id.startsWith("node-race-") || node.id.startsWith("node-adopt-"))) {
    startMs = recorded;
  } else if (estimated !== null && estimated > 0 && estimated <= nowMs + tolerance && (recorded === null || estimated <= recorded + tolerance)) {
    startMs = estimated;
  }
  if (startMs === null) return false;
  const expiresAt = startMs + 24 * 3_600_000;
  return expiresAt > nowMs && hours * 3_600_000 < expiresAt - nowMs;
});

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
  const text = `接口地址：${baseUrl}\n模型标识：${props.deployment.model_name}` +
    (hasPlain ? `\n专属密钥：${plainKey}` : "");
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
      ui.notify("info", "已复制接口地址与模型标识，未包含密钥");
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
  <article class="deployment nexus-card min-w-0 text-xs" :data-kind="modalityMeta.kind"
    :class="{ 'is-pinned': pinned, 'is-offline': !active }">
    <header class="model-head">
      <div class="model-identity">
        <div class="model-sign" aria-hidden="true"><component :is="modelIcons[modalityMeta.kind]" /></div>
        <div class="min-w-0">
          <div class="identity-row">
            <h3 :title="deployment.model_name">{{ deployment.model_name }}</h3>
            <span v-if="pinned" class="inline-flex items-center gap-1 rounded-md bg-nexus-accent-soft px-2 py-1 text-xs font-semibold text-nexus-accent">
              <Pin class="h-3 w-3" aria-hidden="true" />已置顶
            </span>
            <StatusBadge
              :title="displayText(probeError) || undefined"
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
          </div>
          <div class="recipe-row">
            <span class="modality">{{ modalityMeta.label }}</span>
            <span class="truncate" :title="deployment.recipe_name">{{ deployment.recipe_name }}</span>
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
        </div>
      </div>
      <div v-if="active" class="model-quick">
        <button
          v-if="canViewProgress"
          type="button"
          aria-haspopup="dialog"
          class="nexus-btn-primary"
          @click="emit('open-progress', deployment.id)"
        >
          <Activity class="h-4 w-4" aria-hidden="true" />
          查看部署进度
        </button>
        <button
          type="button"
          :class="canViewProgress ? 'nexus-btn-secondary' : 'nexus-btn-primary'"
          @click="emit('open-playground', deployment)"
        >
          {{ modalityMeta.actionLabel }}
          <ArrowRight class="h-3.5 w-3.5" />
        </button>
        <button
          v-if="deployment.supports_tuning"
          type="button"
          class="nexus-btn-secondary"
          @click="emit('open-tuning', deployment)"
        >
          <SlidersHorizontal class="h-3.5 w-3.5" />
          调优参数
        </button>
      </div>
    </header>

    <div class="model-body">
      <div class="model-source">
        <button
          type="button"
          title="直达远端工作台并锁定该承载显卡节点"
          class="node-link"
          @click="emit('navigate-fix', '/workbench')"
        >
          <Terminal class="h-3 w-3 shrink-0" />
          <span class="min-w-0 [overflow-wrap:anywhere]">{{ formatDeploymentNode(deployment, hostNode, ui.privacyMask) }}</span>
        </button>
        <span
          v-if="hostNode"
          class="inline-flex items-center gap-1 rounded-full border px-1.5 py-0.5 text-[10px] font-medium"
          :class="nodeSourceBadgeClass(hostNode)"
        >
          <Server v-if="hostIsSsh" class="h-2.5 w-2.5" />
          {{ nodeSourceShortLabel(hostNode) }}
        </span>
        <span class="deploy-date"><CalendarClock class="size-3.5" />部署于 {{ formatShortTime(deployment.created_at) }}</span>
        <div v-if="paramBadges.length > 0" class="model-params">
          <span
            v-for="b in paramBadges"
            :key="b"
            class="max-w-full break-words rounded-md border border-nexus-border bg-nexus-bg px-2 py-0.5 text-xs text-nexus-secondary"
          >
            {{ b }}
          </span>
        </div>
      </div>
      <DeploymentStartupProgress
        v-if="canViewProgress && startupProgress"
        class="rounded-xl border border-sky-500/25 bg-sky-500/5 px-3 py-2.5"
        :progress="startupProgress"
      />

      <!-- 部署报错中文智能排障诊断卡（失败记录或日志检出致命报错时直出） -->
      <div
        v-if="diagnosis"
        class="failure-panel space-y-2 rounded-xl border border-rose-500/40 bg-rose-500/8 px-3.5 py-3 text-rose-900 dark:text-rose-100"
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
        <div
          v-if="failureTailLines.length > 0"
          data-testid="card-failure-remote-tail"
          class="overflow-hidden rounded-lg border border-rose-500/35 bg-slate-950 shadow-sm"
        >
          <div class="flex flex-wrap items-center justify-between gap-2 border-b border-slate-800 bg-slate-900/90 px-2.5 py-1 text-[10px] text-slate-300">
            <span class="font-semibold text-rose-300">远端真实错误尾行（已脱敏，共 {{ failureTailLines.length }} 行）</span>
            <CopyButton
              :text="failureTailPlainText"
              label="复制错误尾行"
              toast-target="远端错误尾行"
              variant="dark"
              size="xs"
            />
          </div>
          <div class="max-h-48 overflow-y-auto p-2 font-mono text-[10px] leading-relaxed">
            <div
              v-for="(line, idx) in failureTailLines"
              :key="idx"
              class="whitespace-pre-wrap break-all"
              :class="logLineClass(line)"
            >
              {{ line }}
            </div>
          </div>
        </div>
      </div>


      <div class="model-resources">
        <section v-if="hostNode?.source_type === 'colab'" class="billing-panel" role="group" aria-label="账号与续航">
          <div class="billing-label"><Wallet class="size-4" aria-hidden="true" />账号与续航</div>
          <NodeAccountPoints
            :account="accountPoints"
            :label="hostNode.account_alias"
            :linked="Boolean(hostNode.account_id)"
            :account-missing="hostAccountMissing"
            :stopped-account-missing="hostStoppedAccountMissing"
            :simulation="hostNode.mode === 'simulation'"
          />
        </section>
        <GpuTelemetryBar
          v-if="active"
          panel role="group" aria-label="显卡运行状态"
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
      </div>
      <div v-if="hostNode?.source_type === 'colab' && (hostNode.status === 'running' || hostNode.status === 'warm')" class="host-expiry">
        <Hourglass class="size-3.5" aria-hidden="true" />
        <NodeExpiryCountdown :node="hostNode" :now-ms="accountNowMs" show-host-start />
        <span
          v-if="balanceRunsOutBeforeExpiry"
          role="status"
          class="ml-auto inline-flex items-center gap-1 rounded-md border border-rose-500/35 bg-rose-500/12 px-2 py-0.5 text-[11px] font-medium text-rose-700 dark:text-rose-300"
        >
          <AlertTriangle class="size-3 shrink-0" aria-hidden="true" />
          账号余额预计先于本卡自动销卡耗尽
        </span>
      </div>
      <p v-else-if="!hostNode" class="text-xs text-nexus-muted">暂无承载显卡信息</p>
      <ModelSpeedReadout
        v-if="active && modalityMeta.kind === 'chat' && ['deployed', 'running'].includes(deployment.status)"
        :live-status="liveStatus"
      />
      <div v-if="showKeepAliveBar && hostNode" class="keep-row">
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
          <span class="keep-label" :class="hostNode.keep_alive_enabled ? 'enabled' : 'text-amber-800 dark:text-amber-300'">
            <HeartPulse class="size-4" aria-hidden="true" />
            {{
              hostNode.keep_alive_enabled
                ? `自动保活 · 每 ${keepAliveMinutes} 分 · 成功 ${hostNode.keep_alive_count || 0} 次`
                : "自动保活未开启"
            }}
          </span>
          <span v-if="hostNode.last_keep_alive_at" class="num-tabular text-nexus-muted">
            上次成功心跳 {{ formatShortTime(hostNode.last_keep_alive_at) }}
          </span>
          <div class="keep-controls">
            <div
              v-if="hostNode.keep_alive_enabled"
              class="keep-presets" role="group" aria-label="保活间隔"
            >
              <button
                v-for="p in KEEP_ALIVE_PRESETS"
                :key="p.seconds"
                type="button"
                :disabled="togglingKeepAlive"
                :aria-pressed="(hostNode.keep_alive_interval_seconds || 300) === p.seconds"
                @click="emit('change-keep-alive-interval', { node: hostNode, intervalSeconds: p.seconds })"
              >
                {{ p.label }}
              </button>
            </div>
            <button
              type="button"
              :disabled="togglingKeepAlive"
              :title="hostNode.keep_alive_enabled ? '关闭承载显卡周期自动保活' : '开启承载显卡周期自动保活，防云端空闲回收'"
              class="nexus-btn-secondary min-h-11 sm:min-h-8 sm:px-2 sm:py-1"
              @click="emit('toggle-keep-alive', hostNode)"
            >
              {{ togglingKeepAlive ? "切换中..." : hostNode.keep_alive_enabled ? "关闭保活" : "开启保活" }}
            </button>
          </div>
          <span
            v-if="hostNode.last_keep_alive_error"
            :title="displayText(hostNode.last_keep_alive_error)"
            class="inline-flex max-w-full items-center gap-1 break-words text-[10px] text-amber-700 dark:text-amber-300"
          >
            <AlertTriangle class="h-3 w-3 shrink-0" />
            <span class="truncate">上次保活告警：{{ displayText(hostNode.last_keep_alive_error) }}</span>
          </span>
        </template>
      </div>
      <div class="endpoint-grid" role="group" aria-label="模型接入信息">
        <div class="endpoint">
          <div class="endpoint-label">
            <Link2 aria-hidden="true" /><span>接口地址</span>
            <CopyButton :text="deployment.gateway_access?.base_url || defaultBaseUrl" toast-target="接口地址" size="xs" variant="ghost" />
          </div>
          <div class="endpoint-value">{{ deployment.gateway_access?.base_url || defaultBaseUrl }}</div>
        </div>
        <div class="endpoint">
          <div class="endpoint-label">
            <Box aria-hidden="true" /><span>模型标识</span>
            <CopyButton :text="deployment.model_name" toast-target="模型标识" size="xs" variant="ghost" />
          </div>
          <div class="endpoint-value">{{ deployment.model_name }}</div>
        </div>
        <div class="endpoint access-key">
          <div class="endpoint-label">
            <KeyRound aria-hidden="true" />
            <FixedKeySwitch
              v-if="active"
              :checked="Boolean(deployment.fixed_model_key)"
              :disabled="rotating || Boolean(deployment.gateway_access && !deployment.gateway_access.key_version && !deployment.gateway_access.api_key && !deployment.gateway_access.api_key_id && !deployment.gateway_access.api_key_prefix && !deployment.gateway_access.key_unavailable_reason)"
              :title="deployment.gateway_access && !deployment.gateway_access.key_version && !deployment.gateway_access.api_key && !deployment.gateway_access.api_key_id && !deployment.gateway_access.api_key_prefix && !deployment.gateway_access.key_unavailable_reason
                ? '正在同步该卡最新密钥版本，请稍候列表刷新后再操作。'
                : deployment.fixed_model_key
                ? '同一模式下，该模型跨卡共用密钥，停服仍保留。点击可恢复每张卡独立使用密钥。'
                : '开启后，同一模式下该模型的所有显卡将共用这把密钥，停服后也会保留。'"
              @toggle="emit('request-fixed-key', deployment)"
            />
            <span v-else>专属密钥</span>
            <div class="inline-flex items-center gap-1">
              <CopyButton
                v-if="resolvedApiKey"
                :key="deployment.gateway_access?.api_key_id"
                :text="resolvedApiKey"
                toast-target="专属接口密钥"
                size="xs" variant="ghost"
              />
              <button
                v-if="active"
                type="button"
                :disabled="rotating || Boolean(deployment.gateway_access && !deployment.gateway_access.key_version && !deployment.gateway_access.api_key && !deployment.gateway_access.api_key_id && !deployment.gateway_access.api_key_prefix && !deployment.gateway_access.key_unavailable_reason)"
                :title="deployment.gateway_access && !deployment.gateway_access.key_version && !deployment.gateway_access.api_key && !deployment.gateway_access.api_key_id && !deployment.gateway_access.api_key_prefix && !deployment.gateway_access.key_unavailable_reason
                  ? '正在同步该卡最新密钥版本，请稍候列表刷新后再重签。'
                  : deployment.fixed_model_key
                  ? '重签将同步更新该模型所有显卡的固定密钥，旧密钥立即失效。'
                  : '重签后旧密钥立即失效，使用该密钥的客户端也需要更新。'"
                class="inline-flex items-center gap-0.5 rounded-md border border-amber-500/40 bg-amber-500/10 px-1.5 py-0.5 text-[10px] font-medium text-amber-800 hover:bg-amber-500/20 disabled:opacity-50 dark:text-amber-300"
                @click="emit('request-rotate-key', deployment)"
              >
                <KeyRound class="h-2.5 w-2.5" />
                重签
              </button>
            </div>
          </div>
          <div v-if="!active" class="endpoint-value">部署已结束</div>
          <div v-else-if="keyUnavailable" class="break-words text-[11px] text-nexus-secondary">
            {{ keyUnavailable }} 可在「试验场」的「密钥」中管理。
          </div>
          <div
            v-else
            class="endpoint-value"
            :title="ui.privacyMask ? undefined : resolvedApiKey || deployment.gateway_access?.api_key_prefix || ''"
          >
            {{
              ui.privacyMask && (resolvedApiKey || deployment.gateway_access?.api_key_prefix) ? '••••••••' : resolvedApiKey ||
              (deployment.gateway_access?.api_key_prefix
                ? `${deployment.gateway_access.api_key_prefix}（旧密钥，可重签升级直显）`
                : "请刷新列表获取密钥")
            }}
          </div>
        </div>
      </div>

      <footer class="deployment-actions">
        <div class="client-actions">
          <button
            type="button"
            class="nexus-btn-secondary shrink-0 transition"
            :class="bundleCopied ? 'border-emerald-500/45 bg-emerald-500/12 text-emerald-700 dark:text-emerald-300' : ''"
            @click="void copyBundleSafely()"
          >
            <Check v-if="bundleCopied" class="h-3.5 w-3.5 text-emerald-500" />
            <ClipboardCopy v-else class="h-3.5 w-3.5 text-sky-500" />
            {{ bundleCopied ? "已复制" : resolvedApiKey ? "复制完整三件套" : "复制地址与模型" }}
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
        <div class="runtime-actions">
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
      </footer>
      <!-- 可展开第三方客户端接入指南抽屉 -->
      <ClientConnectDrawer
        v-if="guideOpen"
        :deployment="deployment"
        :default-base-url="defaultBaseUrl"
        :fresh-key="freshKey"
        :can-rotate-key="active && !rotating && !(deployment.gateway_access && !deployment.gateway_access.key_version && !deployment.gateway_access.api_key && !deployment.gateway_access.api_key_id && !deployment.gateway_access.api_key_prefix && !deployment.gateway_access.key_unavailable_reason)"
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
          <div v-if="logLines.length === 0" class="text-slate-400">
            {{ probing ? "正在从承载节点拉取最新进程日志..." : "暂无启动日志，点击右上角「刷新日志」拉取最新输出。" }}
          </div>
        </div>
      </div>
    </div>
  </article>
</template>

<style scoped src="./deploymentCard.css"></style>
