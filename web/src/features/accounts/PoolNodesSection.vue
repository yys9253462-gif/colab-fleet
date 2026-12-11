<script setup lang="ts">
// 显卡池节点列表（来源筛选、立即心跳、工作台直达、编辑名称备注、保活开关与停机结算）
import { computed, onBeforeUnmount, ref } from "vue";
import { Activity, ArrowUpRight, Boxes, HeartPulse, Pencil, Play, PowerOff, Rocket, RotateCcw, Server, Terminal, Trash2, X } from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import EmptyState from "@/shared/components/EmptyState.vue";
import GpuTelemetryBar from "@/shared/components/GpuTelemetryBar.vue";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import StatusBadge, { type StatusTone } from "@/shared/components/StatusBadge.vue";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatCuRate, formatDuration, maskSensitive } from "@/shared/utils/format";
import { needsReleaseCheck, nodeStopCopy } from "./nodeRelease";
import NodeAccountPoints from "./NodeAccountPoints.vue";
import { poolAccountPoints } from "./poolAccountPoints";

type PoolNodeOut = components["schemas"]["PoolNodeOut"];

export interface NodeDeploymentBrief {
  id: string;
  name: string;
  status: string;
  /** 推理协议（openai-chat / openai-image / openai-video / openai-audio …），用于标注模型类型 */
  protocol?: string;
}

const PROTOCOL_LABELS: Record<string, string> = {
  "openai-chat": "对话",
  "openai-image": "图像",
  "openai-video": "视频",
  "openai-audio": "语音",
  "openai-embeddings": "向量"
};

function deploymentKindLabel(protocol?: string): string {
  return PROTOCOL_LABELS[(protocol || "").toLowerCase()] ?? "";
}

function isDeploymentOnline(status: string): boolean {
  return status === "running" || status === "deployed";
}

const props = withDefaults(
  defineProps<{
    nodes: PoolNodeOut[];
    loading: boolean;
    togglingNodeId: string | null;
    heartbeatingNodeId?: string | null;
    startingNodeId?: string | null;
    enableSshRestart?: boolean;
    batchHeartbeating?: boolean;
    deploymentsByNode?: Record<string, NodeDeploymentBrief[]>;
    accounts: components["schemas"]["AccountOut"][];
    accountMode?: string;
    updatingMeta?: boolean;
    clearingStopped: boolean;
    accountFilterId?: string | null;
    accountFilterLabel?: string;
  }>(),
  {
    heartbeatingNodeId: null,
    startingNodeId: null,
    enableSshRestart: true,
    batchHeartbeating: false,
    deploymentsByNode: () => ({}),
    updatingMeta: false,
    accountFilterId: null,
    accountFilterLabel: ""
  }
);

const emit = defineEmits<{
  (e: "deploy", node: PoolNodeOut): void;
  (e: "open-workbench", node: PoolNodeOut): void;
  (e: "heartbeat", node: PoolNodeOut): void;
  (e: "batch-heartbeat", nodes: PoolNodeOut[]): void;
  (e: "view-deployments", node: PoolNodeOut): void;
  (e: "update-meta", payload: { nodeId: string; name: string; note: string }): void;
  (e: "toggle-keep-alive", node: PoolNodeOut): void;
  (e: "request-start", node: PoolNodeOut): void;
  (e: "request-stop", node: PoolNodeOut): void;
  (e: "request-reset", node: PoolNodeOut): void;
  (e: "request-delete", node: PoolNodeOut): void;
  (e: "request-clear-stopped", ids: string[]): void;
  (e: "clear-account-filter"): void;
  (e: "go-racer"): void;
  (e: "open-ssh"): void;
}>();

const ui = useUiStore();

// 运行时长每 30 秒刷新一次（卸载时清理定时器）。
const nowMs = ref(Date.now());
const runtimeTimer = window.setInterval(() => {
  nowMs.value = Date.now();
}, 30_000);
onBeforeUnmount(() => window.clearInterval(runtimeTimer));

const points = computed(() => poolAccountPoints(props.accounts, props.nodes, props.accountMode ?? "", nowMs.value));
function nodePoints(node: PoolNodeOut) {
  return node.account_id && node.mode === props.accountMode ? points.value.get(node.account_id) : undefined;
}

function nodeUptimeText(node: PoolNodeOut): string {
  const started = Date.parse(node.created_at);
  if (!Number.isFinite(started)) return "--";
  return formatDuration(Math.max(0, (nowMs.value - started) / 1000));
}

// Colab 云卡自开卡起最长运行 24 小时，到点由谷歌自动回收销卡。
const CLOUD_MAX_LIFETIME_MS = 24 * 3600 * 1000;

// 只有抢卡胜出写入的节点 created_at 就是谷歌分配时间；同步或游离卡巡检纳管的节点记录的是发现时间，实际销卡可能更早。
function isGrabTimeExact(node: PoolNodeOut): boolean {
  // 抢卡胜出（node-race-）与按官方 CLI 历史取到真实分配时间的纳管卡（node-adopt-）开卡时间准确；名称可被用户改掉，不能据名称判断。
  return node.id.startsWith("node-race-") || node.id.startsWith("node-adopt-");
}

function nodeStartedAtText(node: PoolNodeOut): string {
  const started = new Date(node.created_at);
  if (Number.isNaN(started.getTime())) return "--";
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${pad(started.getMonth() + 1)}-${pad(started.getDate())} ${pad(started.getHours())}:${pad(started.getMinutes())}`;
}

/** 距 24 小时自动销卡还剩多久；不足 3 小时显示黄色、不足 1 小时显示红色。 */
function nodeExpiryInfo(node: PoolNodeOut): { text: string; at: string; tone: "ok" | "warn" | "danger" } | null {
  if (node.source_type === "ssh") return null;
  const started = Date.parse(node.created_at);
  if (!Number.isFinite(started)) return null;
  const expiresAt = started + CLOUD_MAX_LIFETIME_MS;
  const leftMs = expiresAt - nowMs.value;
  const d = new Date(expiresAt);
  const pad = (n: number) => String(n).padStart(2, "0");
  const at = `${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
  if (leftMs <= 0) return { text: "已到 24 小时，即将被自动销卡", at, tone: "danger" };
  const hours = leftMs / 3600_000;
  return { text: formatDuration(leftMs / 1000), at, tone: hours < 1 ? "danger" : hours < 3 ? "warn" : "ok" };
}

/** 账号余额撑不到 24 小时销卡时，额外提示按余额估算的可运行时长。 */
function nodeBalanceWarning(node: PoolNodeOut): string {
  if (node.source_type === "ssh" || !node.account_id) return "";
  const budget = nodePoints(node);
  if (!budget || budget.estimated == null || budget.estimated <= 0 || !budget.rate) return "";
  const balanceMs = (budget.estimated / budget.rate) * 3600_000;
  const expiry = Date.parse(node.created_at) + CLOUD_MAX_LIFETIME_MS - nowMs.value;
  if (!Number.isFinite(expiry) || balanceMs >= expiry) return "";
  return `账号余额仅够约 ${formatDuration(balanceMs / 1000)}，会早于销卡时间耗尽`;
}
const sourceFilter = ref<"all" | "colab" | "ssh">("all");
const stateFilter = ref<"all" | "online" | "attention">("all");

const editingNode = ref<PoolNodeOut | null>(null);
const editName = ref("");
const editNote = ref("");

const filteredNodes = computed(() => {
  return props.nodes.filter((n) => {
    if (sourceFilter.value !== "all" && n.source_type !== sourceFilter.value) return false;
    if (props.accountFilterId && n.account_id !== props.accountFilterId) return false;
    if (stateFilter.value === "online" && n.status !== "running" && n.status !== "warm") return false;
    if (stateFilter.value === "attention" && n.status !== "orphan" && !needsReleaseCheck(n)) return false;
    return true;
  });
});

const onlineFilteredNodes = computed(() =>
  filteredNodes.value.filter((n) => n.status === "running" || n.status === "warm")
);

const onlineSummary = computed(() => {
  const list = onlineFilteredNodes.value;
  let totalVramGb = 0;
  let totalBurnPerHour = 0;
  for (const node of list) {
    if (Number.isFinite(node.vram_total_gb)) totalVramGb += node.vram_total_gb;
    if (Number.isFinite(node.cu_per_hour)) totalBurnPerHour += node.cu_per_hour;
  }
  return {
    count: list.length,
    totalVramGb,
    totalBurnPerHour
  };
});

function nodeDeployments(nodeId: string): NodeDeploymentBrief[] {
  return props.deploymentsByNode[nodeId] ?? [];
}

function nodeDeploymentsTooltip(nodeId: string): string {
  const list = nodeDeployments(nodeId);
  if (list.length === 0) return "";
  return `当前承载模型：${list.map((d) => d.name).join("、")}（点击前往我的在线模型）`;
}

const stoppedCloudIds = computed(() =>
  filteredNodes.value.filter((node) => node.can_clear_stopped_gpu).map((node) => node.id)
);

function nodeStatusMeta(node: PoolNodeOut): { label: string; tone: StatusTone; pulse: boolean } {
  const status = node.status;
  if (needsReleaseCheck(node)) return { label: "待复核释放", tone: "warning", pulse: false };
  if (status === "running") return { label: "运行中", tone: "success", pulse: true };
  if (status === "warm") return { label: "热池待命", tone: "info", pulse: true };
  if (status === "orphan") return { label: "游离实例", tone: "danger", pulse: false };
  return { label: node.source_type === "ssh" ? "已停用" : "已停止", tone: "neutral", pulse: false };
}

function formatNodeMetaLine(node: PoolNodeOut): string {
  const parts: string[] = [];
  if (node.gpu_type && !node.name.toLowerCase().includes(node.gpu_type.toLowerCase())) {
    parts.push(node.gpu_type);
  }
  if (node.source_type === "ssh") {
    parts.push("零计算单元 · 自有托管");
    if (node.ssh_host) {
      const userPrefix = node.ssh_user ? `${node.ssh_user}@` : "";
      parts.push(`${userPrefix}${maskSensitive(node.ssh_host, ui.privacyMask)}:${node.ssh_port}`);
    }
    return parts.join(" · ");
  }
  parts.push(formatCuRate(node.cu_per_hour));
  parts.push(`闲置 ${formatDuration(node.idle_seconds)}`);
  if (node.ssh_host) {
    parts.push(`${maskSensitive(node.ssh_host, ui.privacyMask)}:${node.ssh_port}`);
  }
  return parts.join(" · ");
}

function openEditMeta(node: PoolNodeOut): void {
  editingNode.value = node;
  editName.value = node.name;
  editNote.value = node.note || "";
}

function submitEditMeta(): void {
  if (!editingNode.value) return;
  const trimmedName = editName.value.trim();
  if (!trimmedName) {
    ui.notify("error", "节点名称不能为空");
    return;
  }
  emit("update-meta", {
    nodeId: editingNode.value.id,
    name: trimmedName,
    note: editNote.value.trim()
  });
  editingNode.value = null;
}
</script>

<template>
  <section class="space-y-3.5">
    <div class="flex flex-wrap items-center gap-2 text-xs">
      <div class="inline-flex flex-wrap items-center gap-1.5">
        <button
          v-for="tab in ([{ k: 'all', l: '全部节点' }, { k: 'colab', l: '云端协作卡' }, { k: 'ssh', l: '自有主机' }] as const)"
          :key="tab.k"
          type="button"
          class="rounded-full border px-3 py-1 font-medium transition"
          :class="
            sourceFilter === tab.k
              ? 'border-blue-500/40 bg-blue-500/12 text-blue-700 dark:text-blue-300'
              : 'border-nexus-border bg-nexus-surface text-nexus-muted hover:text-nexus-text'
          "
          @click="sourceFilter = tab.k"
        >
          {{ tab.l }}
        </button>
      </div>

      <span class="hidden h-4 w-px bg-nexus-border sm:inline-block" aria-hidden="true" />

      <div class="inline-flex flex-wrap items-center gap-1.5">
        <button
          v-for="st in ([
            { k: 'all', l: '全部状态' },
            { k: 'online', l: '运行中' },
            { k: 'attention', l: '异常待复核' }
          ] as const)"
          :key="st.k"
          type="button"
          class="rounded-full border px-2.5 py-1 text-[11px] font-medium transition"
          :class="
            stateFilter === st.k
              ? 'border-emerald-500/40 bg-emerald-500/12 text-emerald-700 dark:text-emerald-300'
              : 'border-nexus-border bg-nexus-surface text-nexus-muted hover:text-nexus-text'
          "
          @click="stateFilter = st.k"
        >
          {{ st.l }}
        </button>
      </div>

      <span
        v-if="accountFilterId"
        class="inline-flex items-center gap-1.5 rounded-full border border-emerald-500/35 bg-emerald-500/12 px-2.5 py-1 text-[11px] font-medium text-emerald-700 dark:text-emerald-300"
      >
        <span>已定位账号「{{ accountFilterLabel || accountFilterId }}」名下节点</span>
        <button
          type="button"
          class="rounded-full p-0.5 transition hover:bg-emerald-500/20"
          title="显示全部账号节点"
          aria-label="清除账号节点筛选"
          @click="emit('clear-account-filter')"
        >
          <X class="h-3 w-3" />
        </button>
      </span>

      <div class="ml-auto flex flex-wrap items-center gap-2">
        <div
          v-if="onlineSummary.count > 0"
          class="hidden items-center gap-2 rounded-xl border border-nexus-border/80 bg-nexus-elevated/60 px-2.5 py-1 text-[11px] text-nexus-muted md:inline-flex"
        >
          <span>
            在线 <strong class="font-mono font-semibold text-nexus-text num-tabular">{{ onlineSummary.count }}</strong> 台
          </span>
          <span class="text-nexus-border">·</span>
          <span>
            总显存 <strong class="font-mono font-semibold text-nexus-text num-tabular">{{ onlineSummary.totalVramGb.toFixed(0) }}</strong> GB
          </span>
          <span class="text-nexus-border">·</span>
          <span>
            总燃速 <strong class="font-mono font-semibold text-amber-700 num-tabular dark:text-amber-300">{{ onlineSummary.totalBurnPerHour.toFixed(2) }}</strong> 计算单元/时
          </span>
        </div>

        <button
          v-if="onlineFilteredNodes.length > 0"
          type="button"
          :disabled="loading || batchHeartbeating"
          class="nexus-btn-secondary py-1.5"
          title="依次对当前筛选下的全部在线与热池节点发送真实心跳并刷新显存遥测"
          @click="emit('batch-heartbeat', onlineFilteredNodes)"
        >
          <Activity class="h-3.5 w-3.5 text-emerald-500" :class="batchHeartbeating ? 'animate-spin' : ''" />
          {{ batchHeartbeating ? "批量探活中..." : `全部在线卡一键心跳（${onlineFilteredNodes.length}）` }}
        </button>

        <button
          v-if="sourceFilter !== 'ssh'"
          type="button"
          :disabled="loading || clearingStopped || !stoppedCloudIds.length"
          class="nexus-btn-secondary py-1.5 enabled:hover:text-rose-600"
          @click="emit('request-clear-stopped', stoppedCloudIds)"
        >
          <Trash2 class="h-3.5 w-3.5" />
          清除已停止显卡（{{ stoppedCloudIds.length }}）
        </button>
      </div>
    </div>

    <div v-if="loading && filteredNodes.length === 0" class="grid gap-3.5 lg:grid-cols-2">
      <div v-for="i in 2" :key="i" class="nexus-card space-y-3 p-4">
        <div class="nexus-skeleton h-5 w-44" />
        <div class="nexus-skeleton h-3.5 w-60" />
        <div class="nexus-skeleton h-2.5 w-full" />
      </div>
    </div>

    <EmptyState
      v-else-if="!loading && filteredNodes.length === 0"
      illustration="nodes"
      title="当前筛选下暂无显卡节点"
      description="可前往多区域抢卡页获取云端显卡，或纳管自有安全外壳显卡机。"
      primary-label="去多区域抢卡"
      secondary-label="纳管自有主机"
      @primary="emit('go-racer')"
      @secondary="emit('open-ssh')"
    />

    <div v-else class="grid gap-3.5 lg:grid-cols-2">
      <div
        v-for="node in filteredNodes"
        :key="node.id"
        class="nexus-card-hover relative flex min-w-0 flex-col justify-between gap-3 overflow-hidden p-4"
        :class="node.source_type === 'ssh' ? 'border-indigo-500/30 dark:border-indigo-400/25' : ''"
      >
        <span
          v-if="node.source_type === 'ssh'"
          aria-hidden="true"
          class="pointer-events-none absolute inset-x-0 top-0 h-[2px] bg-gradient-to-r from-indigo-500/70 via-violet-500/60 to-sky-500/60"
        />
        <div class="space-y-3">
          <div class="flex items-start justify-between gap-2.5">
            <div class="min-w-0 flex-1">
              <div class="flex flex-wrap items-center gap-1.5">
                <span class="truncate text-sm font-semibold text-nexus-text">{{ node.name }}</span>
                <StatusBadge
                  :label="nodeStatusMeta(node).label"
                  :tone="nodeStatusMeta(node).tone"
                  :pulse="nodeStatusMeta(node).pulse"
                  dot
                  size="xs"
                />
                <span
                  v-if="node.source_type === 'ssh'"
                  class="inline-flex items-center gap-1 rounded-full border border-indigo-500/35 bg-indigo-500/12 px-2 py-0.5 text-[10px] font-semibold text-indigo-700 dark:text-indigo-300"
                >
                  <Server class="h-3 w-3 shrink-0" />
                  自有主机
                </span>
                <StatusBadge
                  v-else
                  :label="node.allocated_region || '云端'"
                  tone="neutral"
                  size="xs"
                />
                <button
                  v-if="nodeDeployments(node.id).length > 0"
                  type="button"
                  :title="nodeDeploymentsTooltip(node.id)"
                  class="inline-flex items-center gap-1 rounded-full border border-indigo-500/35 bg-indigo-500/12 px-2 py-0.5 text-[11px] font-medium text-indigo-700 transition hover:bg-indigo-500/20 dark:text-indigo-300"
                  @click="emit('view-deployments', node)"
                >
                  <Boxes class="h-3 w-3" />
                  <span class="num-tabular">运行 {{ nodeDeployments(node.id).length }} 个模型</span>
                  <ArrowUpRight class="h-3 w-3" />
                </button>
              </div>
              <div class="mt-1 truncate text-xs text-nexus-muted">
                {{ formatNodeMetaLine(node) }}
              </div>
              <div v-if="node.note" class="mt-1 truncate text-[11px] text-nexus-muted/85">
                备注：{{ node.note }}
              </div>
              <NodeAccountPoints
                v-if="node.source_type === 'colab'"
                :account="nodePoints(node)"
                :label="node.account_alias"
                :linked="Boolean(node.account_id)"
                :simulation="node.mode === 'simulation'"
              />
              <div
                v-if="node.status === 'running' || node.status === 'warm'"
                class="mt-1.5 flex flex-wrap items-center gap-x-3 gap-y-0.5 text-[11px] text-nexus-muted"
              >
                <span :title="isGrabTimeExact(node) ? '抢到卡的时间' : '本站纳管这张卡的时间（同步或巡检发现），实际开卡可能更早'">
                  {{ isGrabTimeExact(node) ? "开卡" : "纳管" }}
                  <span class="num-tabular font-medium text-nexus-text">{{ nodeStartedAtText(node) }}</span>
                </span>
                <span>已运行 <span class="num-tabular font-medium text-nexus-text">{{ nodeUptimeText(node) }}</span></span>
                <span v-if="nodeExpiryInfo(node)" :title="`开卡满 24 小时（${nodeExpiryInfo(node)!.at}）谷歌会自动回收销卡`">
                  距自动销卡还剩
                  <span
                    class="num-tabular font-medium"
                    :class="{
                      'text-emerald-600 dark:text-emerald-400': nodeExpiryInfo(node)!.tone === 'ok',
                      'text-amber-600 dark:text-amber-400': nodeExpiryInfo(node)!.tone === 'warn',
                      'text-rose-600 dark:text-rose-400': nodeExpiryInfo(node)!.tone === 'danger'
                    }"
                  >{{ nodeExpiryInfo(node)!.text }}</span>
                  <span class="text-nexus-muted/80">（{{ isGrabTimeExact(node) ? "" : "最晚 " }}{{ nodeExpiryInfo(node)!.at }} 销卡）</span>
                </span>
                <span v-else-if="node.source_type === 'ssh'">自有主机 · 不限时</span>
                <span v-if="nodeBalanceWarning(node)" class="w-full text-amber-600 dark:text-amber-400">{{ nodeBalanceWarning(node) }}</span>
              </div>
              <div
                v-if="node.status === 'running' || node.status === 'warm' || nodeDeployments(node.id).length > 0"
                class="mt-2 flex flex-wrap items-center gap-1.5"
              >
                <span class="text-[11px] text-nexus-muted">当前模型</span>
                <template v-if="nodeDeployments(node.id).length > 0">
                  <button
                    v-for="dep in nodeDeployments(node.id)"
                    :key="dep.id"
                    type="button"
                    class="inline-flex max-w-full min-w-0 items-center gap-1.5 rounded-lg border border-nexus-border bg-nexus-elevated/60 px-2 py-0.5 text-[11px] text-nexus-text transition hover:border-indigo-500/40"
                    :title="`${dep.name}（${isDeploymentOnline(dep.status) ? '运行中' : '启动中'}），点击前往我的在线模型`"
                    @click="emit('view-deployments', node)"
                  >
                    <span
                      class="h-1.5 w-1.5 shrink-0 rounded-full"
                      :class="isDeploymentOnline(dep.status) ? 'bg-emerald-500' : 'animate-pulse bg-amber-500'"
                    />
                    <span class="truncate font-mono">{{ dep.name }}</span>
                    <span v-if="deploymentKindLabel(dep.protocol)" class="shrink-0 text-nexus-muted">· {{ deploymentKindLabel(dep.protocol) }}</span>
                    <span v-if="!isDeploymentOnline(dep.status)" class="shrink-0 text-amber-600 dark:text-amber-400">启动中</span>
                  </button>
                </template>
                <span v-else class="text-[11px] text-nexus-muted/80">未搭建模型（显卡空闲）</span>
              </div>
            </div>
            <button
              type="button"
              class="inline-flex h-9 w-9 shrink-0 items-center justify-center rounded-lg border border-nexus-border bg-nexus-elevated/50 text-nexus-muted transition hover:border-blue-500/40 hover:text-nexus-text sm:h-7 sm:w-7"
              title="编辑节点名称与备注"
              aria-label="编辑节点名称与备注"
              @click="openEditMeta(node)"
            >
              <Pencil class="h-3.5 w-3.5" />
            </button>
          </div>

          <GpuTelemetryBar
            compact
            :vram-used-gb="node.vram_used_gb"
            :vram-total-gb="node.vram_total_gb"
            :vram-percent="node.vram_percent"
            :gpu-util-percent="node.gpu_util_percent"
            :temperature-c="node.gpu_temperature_c"
            :live="node.status === 'running'"
          />
        </div>

        <div class="flex flex-wrap items-center justify-end gap-1.5 border-t border-nexus-border/80 pt-3">
          <button
            v-if="node.status === 'running' || node.status === 'warm'"
            type="button"
            class="inline-flex min-h-[36px] items-center gap-1 rounded-lg bg-blue-600/12 px-3 py-1.5 text-xs font-medium text-blue-700 transition hover:bg-blue-600/20 dark:text-blue-300 sm:min-h-0 sm:px-2.5 sm:py-1 sm:text-[11px]"
            @click="emit('deploy', node)"
          >
            <Rocket class="h-3 w-3" />
            搭模型
          </button>
          <button
            v-if="node.status === 'running' || node.status === 'warm'"
            type="button"
            class="inline-flex min-h-[36px] items-center gap-1 rounded-lg border border-nexus-border bg-nexus-elevated/60 px-3 py-1.5 text-xs font-medium text-nexus-muted transition hover:border-indigo-500/40 hover:text-nexus-text sm:min-h-0 sm:px-2.5 sm:py-1 sm:text-[11px]"
            @click="emit('open-workbench', node)"
          >
            <Terminal class="h-3 w-3 text-indigo-500" />
            工作台
          </button>
          <button
            v-if="node.status === 'running' || node.status === 'warm'"
            type="button"
            :disabled="heartbeatingNodeId === node.id"
            class="inline-flex min-h-[36px] items-center gap-1 rounded-lg border border-nexus-border bg-nexus-elevated/60 px-3 py-1.5 text-xs font-medium text-nexus-muted transition hover:border-emerald-500/40 hover:text-nexus-text disabled:opacity-50 sm:min-h-0 sm:px-2.5 sm:py-1 sm:text-[11px]"
            :title="node.source_type === 'ssh' ? '立即探测自有主机连通性与显存状态' : '立即发送真实心跳并刷新显卡遥测'"
            @click="emit('heartbeat', node)"
          >
            <Activity class="h-3 w-3 text-emerald-500" :class="heartbeatingNodeId === node.id ? 'animate-spin' : ''" />
            {{ node.source_type === "ssh" ? "探活自检" : "立即心跳" }}
          </button>
          <button
            v-if="node.source_type !== 'ssh' && (node.status === 'running' || node.status === 'warm')"
            type="button"
            :disabled="togglingNodeId === node.id"
            class="inline-flex min-h-[36px] items-center gap-1 rounded-lg border px-2.5 py-1.5 text-xs font-medium transition sm:min-h-0 sm:px-2 sm:py-1 sm:text-[11px]"
            :class="
              node.keep_alive_enabled
                ? 'border-emerald-500/35 bg-emerald-500/12 text-emerald-700 dark:text-emerald-300'
                : 'border-nexus-border text-nexus-muted hover:text-nexus-text'
            "
            @click="emit('toggle-keep-alive', node)"
          >
            <HeartPulse class="h-3 w-3" />
            {{ node.keep_alive_enabled ? `保活 #${node.keep_alive_count}` : "开启保活" }}
          </button>
          <button
            v-if="enableSshRestart && node.source_type === 'ssh' && node.status === 'stopped'"
            type="button"
            :disabled="startingNodeId === node.id"
            class="inline-flex min-h-[36px] items-center gap-1 rounded-lg border border-emerald-500/35 bg-emerald-500/10 px-3 py-1.5 text-xs font-medium text-emerald-700 transition hover:bg-emerald-500/20 disabled:opacity-45 dark:text-emerald-300 sm:min-h-0 sm:px-2.5 sm:py-1 sm:text-[11px]"
            @click="emit('request-start', node)"
          >
            <Play class="h-3 w-3" />
            {{ startingNodeId === node.id ? "启用中..." : "重新启用" }}
          </button>
          <button
            v-if="node.status === 'running' || node.status === 'warm'"
            type="button"
            class="inline-flex min-h-[36px] items-center gap-1 rounded-lg border border-amber-500/35 bg-amber-500/10 px-3 py-1.5 text-xs font-medium text-amber-700 transition hover:bg-amber-500/20 dark:text-amber-300 sm:min-h-0 sm:px-2.5 sm:py-1 sm:text-[11px]"
            title="下线全部模型并清空显存，恢复到刚抢到时的纯净状态（不释放显卡）"
            @click="emit('request-reset', node)"
          >
            <RotateCcw class="h-3 w-3" />
            重置显卡
          </button>
          <button
            v-if="node.status !== 'stopped' || needsReleaseCheck(node)"
            type="button"
            class="inline-flex min-h-[36px] items-center gap-1 rounded-lg border border-rose-500/30 bg-rose-500/10 px-3 py-1.5 text-xs font-medium text-rose-600 transition hover:bg-rose-500/20 dark:text-rose-400 sm:min-h-0 sm:px-2.5 sm:py-1 sm:text-[11px]"
            @click="emit('request-stop', node)"
          >
            <PowerOff class="h-3 w-3" />
            {{ nodeStopCopy(node).action }}
          </button>
          <button
            v-else
            type="button"
            class="inline-flex min-h-[36px] items-center gap-1 rounded-lg border border-nexus-border px-2.5 py-1.5 text-xs text-nexus-muted transition hover:text-rose-500 sm:min-h-0 sm:px-2 sm:py-1 sm:text-[11px]"
            @click="emit('request-delete', node)"
          >
            <Trash2 class="h-3 w-3" />
            移除
          </button>
        </div>
      </div>
    </div>

    <!-- 编辑节点名称与备注弹窗 -->
    <ModalDialog
      :open="editingNode !== null"
      title="编辑节点名称与备注"
      subtitle="方便区分主力推理卡、实验卡与自有宿主机用途"
      size="sm"
      @update:open="(v) => { if (!v) editingNode = null; }"
    >
      <form class="space-y-3.5 text-xs" @submit.prevent="submitEditMeta">
        <label class="block space-y-1.5">
          <span class="font-medium text-nexus-muted">节点展示名称</span>
          <input
            v-model="editName"
            type="text"
            required
            maxlength="64"
            class="nexus-input"
            placeholder="例如：美西主力 A100 节点"
          />
        </label>
        <label class="block space-y-1.5">
          <span class="font-medium text-nexus-muted">节点备注（可选）</span>
          <textarea
            v-model="editNote"
            rows="3"
            maxlength="240"
            class="nexus-input resize-none"
            placeholder="记录承载的模型、到期提醒或网络线路说明"
          />
        </label>
        <div class="flex justify-end gap-2 pt-1">
          <button type="button" class="nexus-btn-secondary py-1.5" @click="editingNode = null">取消</button>
          <button type="submit" :disabled="updatingMeta" class="nexus-btn-primary py-1.5">
            {{ updatingMeta ? "保存中..." : "保存更改" }}
          </button>
        </div>
      </form>
    </ModalDialog>
  </section>
</template>
