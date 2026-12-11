<script setup lang="ts">
// 部署成功后的实时就绪轮询进度、8 类中文智能排障诊断卡、分级着色自动滚底日志与五大客户端傻瓜接入清单
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from "vue";
import { useRouter } from "vue-router";
import {
  Activity,
  AlertTriangle,
  ArrowDown,
  ArrowRight,
  Check,
  CheckCircle2,
  Clock,
  Loader2,
  RefreshCw,
  RotateCcw,
  Server,
  Terminal,
  Wrench
} from "lucide-vue-next";
import { apiFetch, resolveApiUrl } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import { useUiStore } from "@/shared/stores/uiStore";
import CopyButton from "@/shared/components/CopyButton.vue";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import ClientConnectDrawer from "../deployments/ClientConnectDrawer.vue";
import {
  adaptLiveStatusTextForModality,
  extractDownloadProgress,
  resolveModalityUiMeta
} from "./vramEstimate";
import { classifyLogLineTone, diagnoseDeploymentLogs } from "./deployDiagnostics";
import {
  formatSshEndpoint,
  isSshNode,
  nodeSourceBadgeClass,
  nodeSourceShortLabel
} from "./nodeSource";
import {
  DEPLOY_MILESTONES,
  formatHumanDuration,
  formatTimerClock,
  resolveDeployMilestoneIndex,
  resolveLiveElapsedSeconds
} from "./deployProgress";
import { deploymentAudioProtocol } from "../playground/audioCapabilities";

type RecipeDeploymentOut = components["schemas"]["RecipeDeploymentOut"];
type PoolNodeOut = components["schemas"]["PoolNodeOut"];
type LiveStatus = components["schemas"]["DeploymentLiveStatusResponse"];

const props = withDefaults(
  defineProps<{
    deployment: RecipeDeploymentOut;
    hostNode?: PoolNodeOut | null;
  }>(),
  { hostNode: null }
);

const hostIsSsh = computed(() => isSshNode(props.hostNode));
const hostEndpoint = computed(() => formatSshEndpoint(props.hostNode, ui.privacyMask));

const emit = defineEmits<{
  (e: "go-deployments"): void;
  (e: "go-playground"): void;
  (e: "retry-deploy"): void;
}>();

const router = useRouter();
const ui = useUiStore();
const polling = ref(false);
const pollError = ref("");
const liveStatus = ref<LiveStatus | null>(null);
const logsExpanded = ref(true);
const logBoxRef = ref<HTMLElement | null>(null);
// 基于 deployment.created_at 每秒刷新部署耗时（关窗重开按真实创建时间精准续算，就绪/异常自动冻结）
const nowTickMs = ref(Date.now());
const frozenEndMs = ref<number | null>(null);
let elapsedTimer: number | null = null;
let pollTimer: number | null = null;
let pollAbortCtrl: AbortController | null = null;
let pollSeq = 0;
let stoppedPolling = false;

const defaultBaseUrl = computed(() => {
  if (props.deployment.gateway_access?.base_url) return props.deployment.gateway_access.base_url;
  if (typeof window !== "undefined") return new URL(resolveApiUrl("/v1"), window.location.href).toString();
  return "/v1";
});

const logLines = computed<string[]>(() => {
  if (liveStatus.value?.recent_logs?.length) return liveStatus.value.recent_logs;
  return props.deployment.logs || [];
});

const logsPlainText = computed(() => logLines.value.join("\n"));

const downloadProgress = computed(() => extractDownloadProgress(logLines.value));

const isReady = computed(() => Boolean(liveStatus.value?.ready || props.deployment.ready_at));
const isFailed = computed(() => {
  const st = (liveStatus.value?.stage || props.deployment.status || "").toLowerCase();
  return st === "failed" || st === "error" || st === "stopped";
});

// 实时根据日志与状态生成中文排障诊断卡（就绪后不再显示）
const diagnosis = computed(() => {
  if (isReady.value) return null;
  return diagnoseDeploymentLogs(logLines.value, isFailed.value ? "failed" : liveStatus.value?.stage);
});

const stageTone = computed<"success" | "danger" | "info">(() => {
  if (isReady.value) return "success";
  if (isFailed.value || diagnosis.value) return "danger";
  return "info";
});

const effectiveProtocol = computed(() =>
  deploymentAudioProtocol(props.deployment.gateway_access?.protocol, props.deployment.tuning_protocol || "openai-chat")
);
const modalityMeta = computed(() =>
  resolveModalityUiMeta(effectiveProtocol.value, props.deployment.model_name)
);

const adaptedStatus = computed(() =>
  adaptLiveStatusTextForModality(
    effectiveProtocol.value,
    props.deployment.model_name,
    isReady.value ? "ready" : liveStatus.value?.stage,
    liveStatus.value?.stage_label,
    liveStatus.value?.hint
  )
);

const stageText = computed(() => {
  if (isReady.value) {
    return liveStatus.value?.latency_ms
      ? `${adaptedStatus.value.stageLabel} · 探测 ${liveStatus.value.latency_ms}ms`
      : adaptedStatus.value.stageLabel;
  }
  return adaptedStatus.value.stageLabel;
});

const effectiveReadyAt = computed(() => liveStatus.value?.ready_at || props.deployment.ready_at || "");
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
    isReady.value || isFailed.value
  )
);

const elapsedBadgeText = computed(() => {
  if (isReady.value) return `总耗时 ${formatHumanDuration(elapsedSeconds.value)}`;
  if (isFailed.value) return `耗时 ${formatHumanDuration(elapsedSeconds.value)}`;
  return `已耗时 ${formatTimerClock(elapsedSeconds.value)}`;
});

const activeMilestoneIdx = computed(() =>
  resolveDeployMilestoneIndex(liveStatus.value?.stage || props.deployment.status, isReady.value, logLines.value)
);

function stopElapsedTimer(): void {
  if (elapsedTimer !== null) {
    window.clearInterval(elapsedTimer);
    elapsedTimer = null;
  }
}

function startElapsedTimer(): void {
  stopElapsedTimer();
  if (!props.deployment.id || isReady.value || isFailed.value) return;
  nowTickMs.value = Date.now();
  elapsedTimer = window.setInterval(() => {
    nowTickMs.value = Date.now();
  }, 1000);
}

watch(
  () => [isReady.value, isFailed.value] as const,
  ([ready, failed]) => {
    if (ready || failed) {
      if (frozenEndMs.value === null) {
        frozenEndMs.value = Date.now();
      }
      stopElapsedTimer();
    } else if (elapsedTimer === null && !stoppedPolling) {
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
  () => [logsExpanded.value, logLines.value.length] as const,
  ([expanded]) => {
    if (expanded) scrollLogsToBottom();
  }
);

function clearPollTimer(): void {
  if (pollTimer !== null) {
    window.clearTimeout(pollTimer);
    pollTimer = null;
  }
}

function abortInflightPoll(): void {
  if (pollAbortCtrl) {
    pollAbortCtrl.abort();
    pollAbortCtrl = null;
  }
}

async function pollLiveStatus(): Promise<void> {
  if (stoppedPolling || !props.deployment?.id || polling.value) return;
  clearPollTimer();
  const mySeq = ++pollSeq;
  const ctrl = new AbortController();
  pollAbortCtrl = ctrl;
  polling.value = true;
  try {
    const res = await apiFetch<LiveStatus>(
      `/api/recipes/deployments/${encodeURIComponent(props.deployment.id)}/live-status`,
      { signal: ctrl.signal }
    );
    if (stoppedPolling || mySeq !== pollSeq) return;
    liveStatus.value = res;
    pollError.value = "";
  } catch (err) {
    if (stoppedPolling || mySeq !== pollSeq) return;
    pollError.value = err instanceof Error ? err.message : "请稍后重试。";
  } finally {
    if (pollAbortCtrl === ctrl) pollAbortCtrl = null;
    if (mySeq === pollSeq) polling.value = false;
  }
  if (!stoppedPolling && mySeq === pollSeq && !liveStatus.value?.ready && !isFailed.value) {
    pollTimer = window.setTimeout(() => void pollLiveStatus(), 4500);
  }
}

watch(
  () => props.deployment.id,
  (id) => {
    pollSeq += 1;
    abortInflightPoll();
    polling.value = false;
    pollError.value = "";
    liveStatus.value = null;
    frozenEndMs.value = null;
    nowTickMs.value = Date.now();
    clearPollTimer();
    if (!id) {
      stopElapsedTimer();
      return;
    }
    startElapsedTimer();
    void pollLiveStatus();
  }
);

onMounted(() => {
  stoppedPolling = false;
  startElapsedTimer();
  void pollLiveStatus();
});

onBeforeUnmount(() => {
  stoppedPolling = true;
  pollSeq += 1;
  stopElapsedTimer();
  clearPollTimer();
  abortInflightPoll();
});

function buildAllBundle(): string {
  const gw = props.deployment.gateway_access;
  if (!gw) return "";
  return `接口地址：${gw.base_url}\n模型标识：${gw.model_name}\n专属密钥：${gw.api_key || gw.api_key_prefix}`;
}

function handleDiagnosisAction(): void {
  const kind = diagnosis.value?.actionKind;
  if (kind === "workbench") {
    void router.push({
      path: "/workbench",
      query: props.deployment.node_id ? { nodeId: props.deployment.node_id } : undefined
    });
    return;
  }
  if (kind === "settings") {
    void router.push("/settings");
    return;
  }
  emit("retry-deploy");
}
</script>

<template>
  <div class="space-y-4 text-xs">
    <!-- 实时就绪进度与下载进度条 -->
    <div
      class="space-y-2.5 rounded-xl border p-3.5"
      :class="
        isReady
          ? 'border-emerald-500/35 bg-emerald-500/10 text-emerald-800 dark:text-emerald-200'
          : isFailed || diagnosis
          ? 'border-rose-500/35 bg-rose-500/10 text-rose-800 dark:text-rose-200'
          : 'border-sky-500/35 bg-sky-500/10 text-sky-900 dark:text-sky-200'
      "
    >
      <div class="flex flex-wrap items-center justify-between gap-2">
        <div class="flex flex-wrap items-center gap-2">
          <CheckCircle2 v-if="isReady" class="h-4 w-4 shrink-0 text-emerald-500" />
          <Loader2 v-else-if="!isFailed && !diagnosis" class="h-4 w-4 shrink-0 animate-spin text-sky-500" />
          <Activity v-else class="h-4 w-4 shrink-0 text-rose-500" />
          <span class="font-semibold">{{ stageText }}</span>
          <StatusBadge :tone="stageTone" :pulse="!isReady && !isFailed" :label="isReady ? '已就绪' : isFailed ? '启动异常' : diagnosis ? '检测到报错' : '自动轮询中'" size="xs" />
          <span
            class="inline-flex items-center gap-1 rounded-full border px-2 py-0.5 font-mono text-[10px] font-semibold tabular-nums"
            :class="
              isReady
                ? 'border-emerald-500/40 bg-emerald-500/15 text-emerald-700 dark:text-emerald-300'
                : isFailed
                ? 'border-rose-500/40 bg-rose-500/15 text-rose-700 dark:text-rose-300'
                : 'border-sky-500/40 bg-sky-500/15 text-sky-700 dark:text-sky-300'
            "
            title="基于部署创建时刻持续计时，关窗重开按真实时间续算绝不归零"
          >
            <Clock class="h-3 w-3 shrink-0" :class="!isReady && !isFailed ? 'animate-pulse' : ''" />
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
            :disabled="polling"
            class="inline-flex items-center gap-1 rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 text-[11px] font-medium text-nexus-text hover:border-sky-500/40 disabled:opacity-50"
            @click="void pollLiveStatus()"
          >
            <RefreshCw class="h-3 w-3" :class="polling ? 'animate-spin text-sky-500' : ''" />
            刷新进度
          </button>
          <CopyButton
            v-if="deployment.gateway_access"
            :text="buildAllBundle()"
            label="一键复制三件套"
            toast-target="全部接入信息"
            size="xs"
          />
        </div>
      </div>

      <p class="text-[11px] leading-relaxed opacity-90">
        {{ adaptedStatus.hint }}
      </p>
      <p v-if="pollError" role="alert" class="break-words text-xs text-amber-800 dark:text-amber-300">
        部署进度刷新失败。{{ pollError }}
      </p>

      <!-- 四阶段可视化搭建进度轨（下发装引擎 → 架构与核函数 → 拉取权重与显存加载 → 端口就绪） -->
      <div class="grid grid-cols-2 gap-1.5 pt-0.5 sm:grid-cols-4" aria-label="模型搭建四阶段进度">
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
          <span class="truncate">{{ ms.label }}</span>
        </div>
      </div>

      <!-- 若从日志中解析到真实权重下载进度，展示实时进度条 -->
      <div v-if="!isReady && downloadProgress.percent !== null" class="space-y-1 pt-0.5">
        <div class="flex items-center justify-between font-mono text-[10px]">
          <span>权重拉取进度 {{ downloadProgress.summaryText || "" }}</span>
          <span>{{ downloadProgress.percent }}%{{ downloadProgress.speedText ? ` · ${downloadProgress.speedText}` : "" }}</span>
        </div>
        <div class="h-1.5 w-full overflow-hidden rounded-full bg-slate-900/20 dark:bg-slate-950/60">
          <div
            class="h-full rounded-full bg-gradient-to-r from-sky-500 to-indigo-500 transition-all duration-300"
            :style="{ width: `${Math.min(100, Math.max(4, downloadProgress.percent))}%` }"
          />
        </div>
      </div>
    </div>

    <!-- 8 类高频部署报错中文智能排障诊断卡 -->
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
          v-if="diagnosis.actionKind !== 'none'"
          type="button"
          class="inline-flex items-center gap-1 rounded-lg bg-rose-600 px-2.5 py-1 text-[11px] font-semibold text-white transition hover:bg-rose-500"
          @click="handleDiagnosisAction"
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
        class="truncate rounded-lg border border-rose-500/25 bg-rose-500/10 px-2.5 py-1.5 font-mono text-[10px] text-rose-800 dark:bg-slate-950/90 dark:text-rose-300"
        :title="diagnosis.matchedLine"
      >
        命中日志：{{ diagnosis.matchedLine }}
      </div>
    </div>

    <!-- 统一网关接入三件套 -->
    <div v-if="deployment.gateway_access" class="space-y-3">
      <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
        <div class="rounded-xl border border-nexus-border bg-nexus-elevated p-3">
          <div class="mb-1 flex items-center justify-between text-nexus-muted">
            <span>统一接口地址</span>
            <CopyButton :text="deployment.gateway_access.base_url" toast-target="接口地址" size="xs" />
          </div>
          <div class="truncate font-mono font-semibold text-nexus-text">
            {{ deployment.gateway_access.base_url }}
          </div>
        </div>

        <div class="rounded-xl border border-nexus-border bg-nexus-elevated p-3">
          <div class="mb-1 flex items-center justify-between text-nexus-muted">
            <span>模型标识</span>
            <CopyButton :text="deployment.gateway_access.model_name" toast-target="模型标识" size="xs" />
          </div>
          <div class="truncate font-mono font-semibold text-nexus-text">
            {{ deployment.gateway_access.model_name }}
          </div>
        </div>
      </div>

      <div class="rounded-xl border border-amber-500/35 bg-amber-500/10 p-3">
        <div class="mb-1.5 flex items-center justify-between">
          <span class="font-medium text-amber-800 dark:text-amber-200">专属接口密钥</span>
          <div class="flex items-center gap-1.5">
            <CopyButton
              v-if="deployment.gateway_access.api_key"
              :text="deployment.gateway_access.api_key"
              toast-target="专属接口密钥"
              size="xs"
            />
          </div>
        </div>
        <div class="break-all font-mono font-semibold text-nexus-text">
          {{ deployment.gateway_access.api_key || deployment.gateway_access.api_key_prefix }}
        </div>
      </div>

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
          class="max-h-40 overflow-y-auto p-3 font-mono text-[11px] leading-relaxed"
        >
          <div
            v-for="(line, idx) in logLines"
            :key="idx"
            class="whitespace-pre-wrap break-all"
            :class="classifyLogLineTone(line)"
          >
            {{ line }}
          </div>
          <div v-if="logLines.length === 0" class="text-slate-500">
            正在拉取远端容器初始化日志，请稍候...
          </div>
        </div>
      </div>

      <!-- 五大客户端傻瓜接入清单 -->
      <ClientConnectDrawer
        :deployment="deployment"
        :default-base-url="defaultBaseUrl"
        :fresh-key="deployment.gateway_access.api_key || undefined"
      />
    </div>

    <div class="flex flex-wrap items-center justify-between gap-2 pt-1">
      <span class="text-[11px] text-nexus-muted">
        {{
          isFailed
            ? "可返回向导降低量化档位或切换更大显存显卡后再次部署。"
            : "直达试验场时会自动带入本次模型与会话密钥（仅在当前标签页会话内保活，关闭标签页自动销毁）。"
        }}
      </span>
      <div class="flex flex-wrap items-center gap-2">
        <button
          v-if="isFailed || diagnosis"
          type="button"
          class="inline-flex items-center gap-1 rounded-xl border border-amber-500/40 bg-amber-500/12 px-3 py-1.5 font-semibold text-amber-700 transition hover:bg-amber-500/20 dark:text-amber-300"
          @click="emit('retry-deploy')"
        >
          <RotateCcw class="h-3.5 w-3.5" />
          返回调参重部署
        </button>
        <button
          type="button"
          class="nexus-btn-secondary py-1.5"
          @click="emit('go-deployments')"
        >
          查看在线模型
        </button>
        <button
          v-if="!isFailed"
          type="button"
          class="nexus-btn-primary py-1.5"
          @click="emit('go-playground')"
        >
          {{ modalityMeta.actionLabel }}
          <ArrowRight class="h-3.5 w-3.5" />
        </button>
      </div>
    </div>
  </div>
</template>
