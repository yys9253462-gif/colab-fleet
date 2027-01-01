<script setup lang="ts">
// 显卡池节点列表（来源筛选、立即心跳、工作台直达、编辑主机配置与指纹、保活开关与停机结算）
import { computed, ref, watch } from "vue";
import { Activity, ArrowUpRight, Boxes, CalendarClock, Clock3, Fingerprint, Globe2, HardDrive, HeartPulse, Hourglass, ListChecks, LoaderCircle, Pencil, Play, PowerOff, Rocket, RotateCcw, Search, Server, Terminal, Trash2, X } from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import EmptyState from "@/shared/components/EmptyState.vue";
import ConfirmActionModal from "@/shared/components/ConfirmActionModal.vue";
import PoolTelemetry from "./PoolTelemetry.vue";
import PoolNodeEditor from "./PoolNodeEditor.vue";
import GpuIllustration from "./GpuIllustration.vue";
import StatusBadge, { type StatusTone } from "@/shared/components/StatusBadge.vue";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatCuRate, formatDuration, formatNodeLabel, formatShortTime, maskAccountAlias, maskPrivacyText, maskSensitive } from "@/shared/utils/format";
import { cloudNodeExpiryAt, displayNodeStart, isFreeZeroCuT4Node, needsReleaseCheck, nodeStopCopy } from "./nodeRelease";
import { isDiscoveredCloud, remoteNodeSummary } from "./remoteNode";
import { isExclusivelyLocked } from "../recipes/nodeSource";
import NodeSnapshot from "./NodeSnapshot.vue";
import NodeAccountPoints from "./NodeAccountPoints.vue";
import NodeExpiryCountdown from "./NodeExpiryCountdown.vue";
import { useNodeAccountPoints } from "./useNodeAccountPoints";

type PoolNodeOut = components["schemas"]["PoolNodeOut"];
type UpdateNodeRequest = components["schemas"]["UpdateNodeRequest"];
export type PoolStateFilter = "all" | "online" | "attention" | "stopped";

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
  "audio-speech": "语音",
  "openai-audio-speech": "语音",
  "audio-transcriptions": "转写",
  "openai-audio-transcriptions": "转写",
  "openai-transcription": "转写",
  "openai-audio-transcription": "转写",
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
    deploymentsObservedAt?: number;
    /** 活跃模型部署列表的查询状态：loading=加载中 / error=查询失败待核对 / ready=已成功取得观测 */
    deploymentsState?: "loading" | "error" | "ready";
    /** 已有旧观测数据时最近一次后台刷新是否失败 */
    deploymentsStaleError?: boolean;
    refreshSnapshotForNode?: (nodeId: string) => Promise<{ models: string[]; observedAt: number } | null>;
    accountsReady?: boolean;
    accounts: components["schemas"]["AccountOut"][];
    accountMode?: string;
    updatingMeta?: boolean;
    clearingStopped: boolean;
    reconcilingIds: ReadonlySet<string>;
    failedCloudNodeIds?: ReadonlySet<string>;
    accountFilterId?: string | null;
    accountFilterLabel?: string;
    initialStateFilter?: PoolStateFilter;
  }>(),
  {
    accountsReady: true,
    heartbeatingNodeId: null,
    startingNodeId: null,
    enableSshRestart: true,
    batchHeartbeating: false,
    deploymentsByNode: () => ({}),
    deploymentsObservedAt: 0,
    deploymentsState: "ready",
    deploymentsStaleError: false,
    updatingMeta: false,
    failedCloudNodeIds: () => new Set<string>(),
    accountFilterId: null,
    accountFilterLabel: "",
    initialStateFilter: "all"
  }
);

const emit = defineEmits<{
  (e: "deploy", node: PoolNodeOut): void;
  (e: "open-workbench", node: PoolNodeOut): void;
  (e: "heartbeat", node: PoolNodeOut): void;
  (e: "batch-heartbeat", nodes: PoolNodeOut[]): void;
  (e: "view-deployments", node: PoolNodeOut): void;
  (e: "update-meta", payload: { nodeId: string; patch: UpdateNodeRequest }, done: () => void): void;
  (e: "ssh-pin-reset"): void;
  (e: "toggle-keep-alive", node: PoolNodeOut): void;
  (e: "request-start", node: PoolNodeOut): void;
  (e: "request-stop", node: PoolNodeOut): void;
  (e: "reconcile", node: PoolNodeOut): void;
  (e: "request-reset", node: PoolNodeOut): void;
  (e: "request-delete", node: PoolNodeOut): void;
  (e: "request-force-delete", node: PoolNodeOut): void;
  (e: "request-clear-stopped", ids: string[]): void;
  (e: "clear-account-filter"): void;
  (e: "go-racer"): void;
  (e: "open-ssh"): void;
}>();

const ui = useUiStore();

const { nowMs, nodePoints } = useNodeAccountPoints(() => props.accounts, () => props.nodes, () => props.accountMode);

const timeLabels = {
  confirmed: ["开卡", "已运行", "抢卡回执或官方会话记录确认的开卡时间"],
  estimate: ["估算开卡", "约已运行", "依据远端运行时估算，仅供参考，不影响账本和计费"],
  snapshot: ["开卡", "已运行", "原面板快照中的开卡时间"],
  recorded: ["纳管", "已纳管", "本站纳管这张卡的时间，实际开卡可能更早"]
};

const runtimeByNode = computed(() => Object.fromEntries(props.nodes.map(node => {
  const { at, source } = displayNodeStart(node, nowMs.value);
  const [label, elapsed, title] = timeLabels[source];
  const duration = at === null ? "--" : formatDuration(Math.max(0, (nowMs.value - at) / 1000));
  return [node.id, { label, elapsed: node.source_type === "ssh" ? "已运行" : elapsed, title, time: formatShortTime(at), duration }];
})));

function balanceRunsOutBeforeExpiry(node: PoolNodeOut): boolean {
  const expiresAt = cloudNodeExpiryAt(node, nowMs.value);
  const hours = nodePoints(node)?.runwayHours;
  return expiresAt != null && expiresAt > nowMs.value && hours != null && hours >= 0 && hours * 3_600_000 < expiresAt - nowMs.value;
}
const sourceFilter = ref<"all" | "colab" | "ssh">("all");
const stateFilter = ref<PoolStateFilter>(props.initialStateFilter);
watch(
  () => props.initialStateFilter,
  (next) => {
    if (next) stateFilter.value = next;
  }
);

const editingNode = ref<PoolNodeOut | null>(null);
const pendingLockedDeployNode = ref<PoolNodeOut | null>(null);

function lockedBadgeLabel(node: PoolNodeOut): string {
  if (ui.privacyMask) return "已独占";
  const holder = (node.lock_holder || "").trim();
  if (!holder) return "已独占";
  return holder.length > 14 ? `已独占 · ${holder.slice(0, 14)}…` : `已独占 · ${holder}`;
}

function lockedBadgeTitle(node: PoolNodeOut): string {
  if (ui.privacyMask) return "当前显卡正被外部任务独占使用（隐私模式已隐藏持有者）";
  const holder = (node.lock_holder || "").trim();
  return holder ? `当前由「${holder}」独占使用，操作前请先核对业务冲突` : "当前显卡正被独占使用";
}

function requestDeployNode(node: PoolNodeOut): void {
  if (isExclusivelyLocked(node)) {
    pendingLockedDeployNode.value = node;
    return;
  }
  emit("deploy", node);
}

function confirmLockedDeploy(): void {
  const target = pendingLockedDeployNode.value;
  pendingLockedDeployNode.value = null;
  if (target) emit("deploy", target);
}

function saveMeta(payload: { nodeId: string; patch: UpdateNodeRequest }) {
  emit("update-meta", payload, () => {
    if (editingNode.value?.id === payload.nodeId) editingNode.value = null;
  });
}
const search = ref("");
const hasFilters = computed(() =>
  Boolean(search.value.trim() || props.accountFilterId) || sourceFilter.value !== "all" || stateFilter.value !== "all"
);

function clearFilters() {
  search.value = "";
  sourceFilter.value = "all";
  stateFilter.value = "all";
  if (props.accountFilterId) emit("clear-account-filter");
}

function isVerifiedStoppedCloud(node: PoolNodeOut): boolean {
  return node.source_type === "colab" && node.status === "stopped" && Boolean(node.verified_stopped);
}

// 仅仍运行或尚未确认停费的无主云卡才属于高危异常；已完成停机复核的 72 小时对账保留卡不再误标红警。
function isAccountMissing(node: PoolNodeOut): boolean {
  return node.source_type === "colab" && Boolean(node.account_missing) && !isVerifiedStoppedCloud(node);
}

function isStoppedAccountMissing(node: PoolNodeOut): boolean {
  return isVerifiedStoppedCloud(node) && (Boolean(node.account_missing) ||
    (props.accountsReady !== false && !node.account_alias && !props.accounts.some(a => a.id === node.account_id)));
}

function isAttentionNode(node: PoolNodeOut): boolean {
  return node.status === "error" || node.status === "orphan" || needsReleaseCheck(node) || isAccountMissing(node);
}

function canForceRemoveCloud(node: PoolNodeOut): boolean {
  if (node.source_type !== "colab") return false;
  if (node.status === "stopped" && !needsReleaseCheck(node)) return false;
  return isAttentionNode(node) || props.failedCloudNodeIds.has(node.id);
}

const stoppedNodesCount = computed(() =>
  props.nodes.filter((n) => n.status === "stopped" && !needsReleaseCheck(n)).length
);

const filteredNodes = computed(() => {
  const keyword = search.value.trim().toLowerCase();
  return props.nodes.filter((n) => {
    if (sourceFilter.value !== "all" && n.source_type !== sourceFilter.value) return false;
    if (props.accountFilterId && n.account_id !== props.accountFilterId) return false;
    if (stateFilter.value === "online" && n.status !== "running" && n.status !== "warm") return false;
    if (stateFilter.value === "attention" && !isAttentionNode(n)) return false;
    if (stateFilter.value === "stopped" && (n.status !== "stopped" || needsReleaseCheck(n))) return false;
    if (!keyword) return true;
    const deployments = nodeDeployments(n.id);
    const models = deployments.length ? deployments.map(d => d.name) : remoteNodeSummary(n, nowMs.value)?.models ?? [];
    return [formatNodeLabel(n, ui.privacyMask), n.gpu_type, n.allocated_region, ui.privacyMask ? '' : n.note, ...models]
      .some(field => field?.toLowerCase().includes(keyword));
  });
});

function formatNodeErrorReason(node: PoolNodeOut): string {
  const raw = (node.last_keep_alive_error ?? "").trim();
  if (!raw) return "";
  return maskPrivacyText(raw, ui.privacyMask, [
    { value: node.name, kind: "alias" },
    { value: node.account_alias, kind: "alias" },
    { value: node.ssh_host, kind: "sensitive" },
    { value: node.ssh_user, kind: "user" },
    { value: node.colab_endpoint, kind: "sensitive" }
  ]);
}

const onlineFilteredNodes = computed(() =>
  filteredNodes.value.filter((n) => n.status === "running" || n.status === "warm")
);

const heartbeatCandidates = computed(() =>
  onlineFilteredNodes.value.filter((n) => !isAccountMissing(n))
);

const onlineSummary = computed(() => {
  const list = onlineFilteredNodes.value;
  let totalVramGb = 0;
  let totalBurnPerHour = 0;
  for (const node of list) {
    if (Number.isFinite(node.vram_total_gb)) totalVramGb += node.vram_total_gb;
    if (Number.isFinite(node.cu_per_hour) && node.cu_per_hour > 0) totalBurnPerHour += node.cu_per_hour;
  }
  // 补算游离计费实例（orphan）的燃速，与顶部 PoolStats.total_burn_rate_per_hour 保持 100% 同源一致
  let orphanBillingCount = 0;
  for (const node of filteredNodes.value) {
    if (node.status === "orphan" && node.source_type === "colab" && Number.isFinite(node.cu_per_hour) && node.cu_per_hour > 0) {
      totalBurnPerHour += node.cu_per_hour;
      orphanBillingCount += 1;
    }
  }
  return {
    count: list.length,
    orphanBillingCount,
    totalVramGb,
    totalBurnPerHour
  };
});

function nodeDeployments(nodeId: string): NodeDeploymentBrief[] {
  return props.deploymentsByNode[nodeId] ?? [];
}

const stoppedCloudIds = computed(() =>
  filteredNodes.value.filter((node) => node.can_clear_stopped_gpu).map((node) => node.id)
);

function nodeStatusMeta(node: PoolNodeOut): { label: string; tone: StatusTone; pulse: boolean } {
  const status = node.status;
  if (isAccountMissing(node)) return { label: "账号已删除", tone: "danger", pulse: false };
  if (needsReleaseCheck(node)) return { label: "待复核释放", tone: "warning", pulse: false };
  if (status === "running") return { label: "运行中", tone: "success", pulse: true };
  if (status === "warm") return { label: "热池待命", tone: "info", pulse: true };
  if (status === "orphan") return { label: "游离实例", tone: "danger", pulse: false };
  if (status === "error") return { label: "异常", tone: "danger", pulse: false };
  return { label: node.source_type === "ssh" ? "已停用" : "已停止", tone: "neutral", pulse: false };
}

function estimateTypicalRamGbByGpu(gpuType?: string | null): number {
  const norm = (gpuType || "").trim().toUpperCase().replace(/^NVIDIA\s+/, "");
  if (!norm) return 0;
  if (norm.includes("BLACKWELL") || /\bG4\b|^G4[-_/]/.test(norm)) return 170;
  if (norm.includes("H100")) return 160;
  if (norm.includes("A100")) return norm.includes("80") ? 160 : 80;
  if (/\bL4\b|^L4[-_/]/.test(norm)) return 50;
  if (/\bT4\b|^T4[-_/]/.test(norm)) return 12;
  if (norm.includes("V6E")) return 90;
  if (norm.includes("V5E") || norm.includes("V5P") || norm.includes("V2-8") || norm.includes("V28")) return 45;
  return 0;
}

function formatNodeRamLine(node: PoolNodeOut): string {
  const total = Number(node.ram_total_gb || 0);
  const avail = Number(node.ram_avail_gb || 0);
  if (node.ram_observed && total > 0 && Number.isFinite(avail)) {
    return `${avail.toFixed(1)} / ${total.toFixed(1)} GiB`;
  }
  if (total > 0) {
    if (Number.isFinite(avail) && avail > 0) {
      return `${avail.toFixed(1)} / ${total.toFixed(1)} GiB（规格估算）`;
    }
    return `约 ${total.toFixed(1)} GiB（规格估算）`;
  }
  if (node.source_type !== "ssh") {
    const typical = estimateTypicalRamGbByGpu(node.gpu_type);
    if (typical > 0) return `约 ${typical} GiB（规格估算）`;
  }
  return "待心跳采集";
}

function formatNodeDiskLine(node: PoolNodeOut): string {
  const total = Number(node.disk_total_gb || 0);
  const used = Number(node.disk_used_gb || 0);
  if (total > 0 && Number.isFinite(used)) {
    return `${used.toFixed(1)} / ${total.toFixed(1)} GB`;
  }
  if (total > 0) {
    return `总量 ${total.toFixed(1)} GB`;
  }
  return "待心跳采集";
}

function formatNodeMetaLine(node: PoolNodeOut): string {
  const parts: string[] = [];
  if (node.source_type === "ssh") {
    parts.push("不消耗计算单元");
    if (node.ssh_host) {
      const userPrefix = node.ssh_user ? `${ui.privacyMask ? "***" : node.ssh_user}@` : "";
      parts.push(`${userPrefix}${maskSensitive(node.ssh_host, ui.privacyMask)}:${node.ssh_port}`);
    }
    return parts.join(" · ");
  }
  if (isFreeZeroCuT4Node(node)) {
    parts.push("免费 T4（零计算单元）");
  } else if (typeof node.cu_per_hour === "number" && Number.isFinite(node.cu_per_hour) && node.cu_per_hour > 0) {
    parts.push(formatCuRate(node.cu_per_hour));
  } else if (typeof node.cu_per_hour === "number" && Number.isFinite(node.cu_per_hour) && node.cu_per_hour === 0) {
    parts.push(formatCuRate(0));
  } else {
    parts.push("费率待核实");
  }
  if (!isDiscoveredCloud(node)) parts.push(`闲置 ${formatDuration(node.idle_seconds)}`);
  if (node.ssh_host) {
    parts.push(`${maskSensitive(node.ssh_host, ui.privacyMask)}:${node.ssh_port}`);
  }
  return parts.join(" · ");
}

</script>

<template>
  <section class="pool-directory" aria-label="显卡列表">
    <div class="nexus-card pool-toolbar">
      <div class="pool-search">
        <Search aria-hidden="true" />
        <input v-model="search" type="search" placeholder="搜索显卡、地区或模型" aria-label="搜索显卡"
          class="nexus-input" @keydown.esc="search = ''" />
        <button v-if="search" type="button" aria-label="清空搜索" @click="search = ''"><X /></button>
      </div>
      <div class="resource-filters" role="group" aria-label="显卡来源">
        <button v-for="tab in ([{ k: 'all', l: '全部节点' }, { k: 'colab', l: '云端协作卡' }, { k: 'ssh', l: '自有主机' }] as const)"
          :key="tab.k" type="button" :aria-pressed="sourceFilter === tab.k" @click="sourceFilter = tab.k">
          {{ tab.l }}
        </button>
      </div>
      <div class="resource-filters" role="group" aria-label="显卡状态">
        <button v-for="st in ([{ k: 'all', l: '全部状态' }, { k: 'online', l: '运行中' }, { k: 'attention', l: '异常待复核' }, { k: 'stopped', l: stoppedNodesCount > 0 ? `已停止 (${stoppedNodesCount})` : '已停止' }] as const)"
          :key="st.k" type="button" :aria-pressed="stateFilter === st.k" @click="stateFilter = st.k">
          {{ st.l }}
        </button>
      </div>
      <div v-if="heartbeatCandidates.length || sourceFilter !== 'ssh'" class="pool-tools">
        <button v-if="heartbeatCandidates.length" type="button" :disabled="loading || batchHeartbeating"
          class="nexus-btn-secondary"
          :aria-label="batchHeartbeating ? '批量探活中...' : `全部在线卡一键心跳（${heartbeatCandidates.length}）`"
          title="对当前筛选下的全部可探活在线和热池节点发送心跳，刷新显卡读数"
          @click="emit('batch-heartbeat', heartbeatCandidates)">
          <Activity class="text-emerald-600 dark:text-emerald-400" :class="{ 'animate-spin': batchHeartbeating }" />
          {{ batchHeartbeating ? "批量探活中…" : "一键心跳" }}
          <b v-if="!batchHeartbeating">{{ heartbeatCandidates.length }}</b>
        </button>
        <button v-if="sourceFilter !== 'ssh'" type="button"
          :disabled="loading || clearingStopped || !stoppedCloudIds.length"
          :aria-label="`清除已停止显卡（${stoppedCloudIds.length}）`" class="clear-stopped"
          title="只清除当前列表中已确认停止的云端显卡记录"
          @click="emit('request-clear-stopped', stoppedCloudIds)">
          <Trash2 /> 清除已停止 <b>{{ stoppedCloudIds.length }}</b>
        </button>
      </div>
      <div v-if="hasFilters && filteredNodes.length" class="pool-selection">
        <button v-if="accountFilterId" type="button" class="account-scope"
          aria-label="清除账号节点筛选" @click="emit('clear-account-filter')">
          <span>已定位账号「{{ maskAccountAlias(accountFilterLabel || accountFilterId, ui.privacyMask) }}」名下节点</span><X />
        </button>
        <span role="status">匹配 <b>{{ filteredNodes.length }}</b> / {{ nodes.length }} 台</span>
        <template v-if="onlineSummary.count || onlineSummary.orphanBillingCount">
          <span v-if="onlineSummary.count">在线 <b>{{ onlineSummary.count }}</b> 台</span>
          <span v-if="onlineSummary.count">总显存 <b>{{ onlineSummary.totalVramGb.toFixed(0) }}</b> GB</span>
          <span v-if="onlineSummary.orphanBillingCount">含游离计费 <b>{{ onlineSummary.orphanBillingCount }}</b> 台</span>
          <span>总费率 <b>{{ formatCuRate(onlineSummary.totalBurnPerHour) }}</b></span>
        </template>
        <button type="button" @click="clearFilters"><RotateCcw /> 重置筛选</button>
      </div>
    </div>

    <div v-if="loading && !filteredNodes.length" class="resource-grid" role="status" aria-label="正在加载显卡">
      <div v-for="i in 2" :key="i" class="nexus-card space-y-4 p-5">
        <div class="nexus-skeleton h-10 w-2/3" />
        <div class="nexus-skeleton h-16" />
        <div class="nexus-skeleton h-16" />
        <div class="nexus-skeleton h-8 w-1/2" />
      </div>
    </div>
    <EmptyState v-else-if="!filteredNodes.length && hasFilters" illustration="nodes"
      title="没有符合条件的显卡" description="试试其他名称，或清除筛选查看所有显卡。"
      primary-label="重置筛选" @primary="clearFilters" />
    <EmptyState v-else-if="!filteredNodes.length" illustration="nodes" title="还没有接入显卡"
      description="可以申请云端显卡，也可以通过 SSH 接入自己的主机。"
      primary-label="去多区域抢卡" secondary-label="纳管自有主机"
      @primary="emit('go-racer')" @secondary="emit('open-ssh')" />

    <div v-else class="resource-grid">
      <article v-for="node in filteredNodes" :key="node.id"
        class="nexus-card-hover resource-item gpu-node" :data-source="node.source_type" :data-status="node.status"
        :class="{ attention: isAttentionNode(node) }">
        <header class="gpu-header">
          <GpuIllustration class="gpu-symbol" :source="node.source_type" :inactive="node.status === 'stopped'" />
          <div class="gpu-title">
            <h3>{{ formatNodeLabel(node, ui.privacyMask) }}</h3>
            <StatusBadge :label="nodeStatusMeta(node).label" :tone="nodeStatusMeta(node).tone"
              :pulse="nodeStatusMeta(node).pulse" dot size="xs" />
            <StatusBadge
              v-if="isExclusivelyLocked(node)"
              :label="lockedBadgeLabel(node)"
              :title="lockedBadgeTitle(node)"
              tone="warning"
              size="xs"
            />
          </div>
          <div class="gpu-meta">
            <span class="node-origin">
              <template v-if="node.source_type === 'ssh'"><Server /> 自有主机</template>
              <template v-else><Globe2 /> {{ node.allocated_region || '云端' }}</template>
            </span>
            <strong v-if="!ui.privacyMask && node.gpu_type && !node.name.toLowerCase().includes(node.gpu_type.toLowerCase())">{{ node.gpu_type }}</strong>
            <span>{{ formatNodeMetaLine(node) }}</span>
            <button
              v-if="node.source_type === 'colab' && !isAccountMissing(node) && (node.status !== 'stopped' || needsReleaseCheck(node))"
              type="button"
              class="reconcile-node"
              :disabled="reconcilingIds.has(node.id)"
              :aria-busy="reconcilingIds.has(node.id)"
              :title="node.mode === 'simulation' ? '仅清理已停止的演练记录' : '核对这张显卡的云端状态，只清理确认已离线的记录，不会停卡'"
              @click="emit('reconcile', node)"
            >
              <LoaderCircle v-if="reconcilingIds.has(node.id)" class="motion-safe:animate-spin" aria-hidden="true" />
              <ListChecks v-else aria-hidden="true" />
              {{ reconcilingIds.has(node.id) ? "正在核对…" : "核对并清理" }}
            </button>
          </div>
          <button
            type="button"
            class="edit-node"
            :title="node.source_type === 'ssh' ? '编辑主机配置与公钥指纹' : '编辑节点名称与备注'"
            :aria-label="node.source_type === 'ssh' ? '编辑主机配置与公钥指纹' : '编辑节点名称与备注'"
            @click="editingNode = node"
          >
            <Pencil />
          </button>
          <p v-if="node.note" class="node-note">备注：{{ ui.privacyMask ? '已隐藏' : node.note }}</p>
        </header>

        <div v-if="isAccountMissing(node)" class="node-warning">
          所属账号已删除，无法联动云端探活或释放。如确认云端实例已消失，可点击下方「移除本地记录」清理。
        </div>
        <div v-if="needsReleaseCheck(node)" class="node-warning">
          云端尚未确认释放，仍可能产生费用。「核对并清理」只移除已确认离线的记录，不会停卡。
          <span v-if="formatNodeErrorReason(node)" class="mt-0.5 block opacity-90">原因：{{ formatNodeErrorReason(node) }}</span>
        </div>
        <div v-if="node.status === 'orphan'" class="node-warning">
          发现未纳管的云端会话，请核对是否仍在使用。
        </div>
        <div v-if="node.status === 'error'" class="node-warning">
          {{ node.source_type === "ssh" ? "该自有主机近期连通或状态异常，请先探活自检、检查凭据/主机指纹，或直接点击重新启用恢复。" : "该云端显卡处于异常状态，请点击「核对并清理」确认运行状态，避免意外计费。" }}
          <span v-if="formatNodeErrorReason(node)" class="mt-0.5 block opacity-90">最近故障：{{ formatNodeErrorReason(node) }}</span>
        </div>
        <div v-if="isVerifiedStoppedCloud(node) && node.mode === 'live'" class="px-[var(--node-pad)] pt-2.5 text-xs text-nexus-muted">
          72 小时对账保留 · 停机于 {{ formatShortTime(node.stopped_at || node.updated_at) }}（用于核对云端延迟出账，确认无需对账可直接移除）
        </div>
        <div v-if="node.status === 'running' || node.status === 'warm' || nodeDeployments(node.id).length"
          class="gpu-models">
          <span class="model-label">
            <Boxes /> 当前模型
            <b v-if="nodeDeployments(node.id).length > 1">{{ nodeDeployments(node.id).length }}</b>
          </span>
          <div v-if="nodeDeployments(node.id).length" class="model-links">
            <button v-for="dep in nodeDeployments(node.id)" :key="dep.id" type="button" class="gpu-model"
              :title="`${dep.name}（${isDeploymentOnline(dep.status) ? '运行中' : '启动中'}），点击前往我的在线模型`"
              @click="emit('view-deployments', node)">
              <span class="model-name">{{ dep.name }}</span>
              <span v-if="deploymentKindLabel(dep.protocol)" class="model-kind">{{ deploymentKindLabel(dep.protocol) }}</span>
              <span v-if="!isDeploymentOnline(dep.status)" class="starting">启动中</span>
              <ArrowUpRight />
            </button>
            <span v-if="deploymentsStaleError" class="idle-message" data-testid="node-deployments-stale">刷新失败 · 显示上次观测</span>
          </div>
          <span
            v-else-if="deploymentsState === 'loading'"
            class="idle-message"
            data-testid="node-deployments-loading"
          >部署状态加载中…</span>
          <span
            v-else-if="deploymentsState === 'error' || deploymentsStaleError"
            class="idle-message"
            data-testid="node-deployments-error"
          >部署状态待核对（查询失败）</span>
          <span v-else-if="!isDiscoveredCloud(node) || node.mode !== 'live'" class="idle-message" data-testid="node-deployments-idle">未搭建模型（显卡空闲）</span>
          <NodeSnapshot v-if="node.source_type === 'colab' && node.mode === 'live' && (node.colab_endpoint || isDiscoveredCloud(node)) && ['running', 'warm'].includes(node.status)"
            :node="node" :models="nodeDeployments(node.id).map(d => d.name)" :now-ms="nowMs"
            :observed-at="deploymentsObservedAt" :refresh-before-export="refreshSnapshotForNode"
            :receiving="deploymentsState !== 'loading' && deploymentsState !== 'error' && isDiscoveredCloud(node) && !nodeDeployments(node.id).length" />
        </div>

        <div class="gpu-readings" :class="{ 'has-account': node.source_type === 'colab' }">
          <PoolTelemetry :node="node" />
          <NodeAccountPoints v-if="node.source_type === 'colab'" role="group" aria-label="账号与续航"
            class="node-balance" :account="nodePoints(node)" :label="node.account_alias"
            :linked="Boolean(node.account_id)" :account-missing="isAccountMissing(node)"
            :stopped-account-missing="isStoppedAccountMissing(node)" :simulation="node.mode === 'simulation'" />
          <dl v-else-if="node.source_type === 'ssh'" class="host-data">
            <div>
              <dt><HardDrive /> 磁盘用量</dt>
              <dd v-if="node.disk_total_gb > 0 && Number.isFinite(node.disk_used_gb)">
                {{ node.disk_used_gb.toFixed(1) }} / {{ node.disk_total_gb.toFixed(1) }} GB
              </dd>
              <dd v-else>暂无读数</dd>
            </div>
            <div>
              <dt><Activity /> 最近连通</dt>
              <dd>{{ node.last_heartbeat_at ? formatShortTime(node.last_heartbeat_at) : "暂无记录" }}</dd>
            </div>
          </dl>
        </div>

        <div v-if="node.status === 'running' || node.status === 'warm'" class="host-subtelemetry" data-testid="node-ram-disk-bar">
          <span class="subtelemetry-item" :title="node.ram_observed ? '已通过远端心跳实测主机系统内存（可用 / 总量）' : '尚未收到远端实测，暂按规格估算显示'">
            <Server aria-hidden="true" />
            <span class="subtelemetry-label">系统内存</span>
            <strong>{{ formatNodeRamLine?.(node) ?? (node.ram_observed && node.ram_total_gb > 0 ? `${node.ram_avail_gb.toFixed(1)} / ${node.ram_total_gb.toFixed(1)} GiB` : node.ram_total_gb > 0 ? `约 ${node.ram_total_gb.toFixed(1)} GiB（规格估算）` : '待心跳采集') }}</strong>
          </span>
          <span class="subtelemetry-item" title="节点磁盘占用（已用 / 总量）">
            <HardDrive aria-hidden="true" />
            <span class="subtelemetry-label">磁盘</span>
            <strong>{{ formatNodeDiskLine?.(node) ?? (node.disk_total_gb > 0 && Number.isFinite(node.disk_used_gb) ? `${node.disk_used_gb.toFixed(1)} / ${node.disk_total_gb.toFixed(1)} GB` : '待心跳采集') }}</strong>
          </span>
        </div>

        <div v-if="node.status === 'running' || node.status === 'warm'" class="node-runtime">
          <span :title="runtimeByNode[node.id].title">
            <CalendarClock aria-hidden="true" />
            <span>{{ runtimeByNode[node.id].label }} <strong>{{ runtimeByNode[node.id].time }}</strong></span>
          </span>
          <span><Hourglass aria-hidden="true" /><span>{{ runtimeByNode[node.id].elapsed }} <strong>{{ runtimeByNode[node.id].duration }}</strong></span></span>
          <span v-if="node.source_type === 'colab'" class="node-expiry">
            <Clock3 /><NodeExpiryCountdown :node="node" :now-ms="nowMs" />
          </span>
          <span v-else-if="node.source_type === 'ssh'" class="unlimited">自有主机 · 不限时</span>
          <span v-if="balanceRunsOutBeforeExpiry(node)" class="node-warning">账号余额预计先于本卡自动销卡耗尽</span>
        </div>
        <div class="action-group">
          <template v-if="isAccountMissing(node)">
            <button
              type="button"
              class="stop-action"
              title="所属账号已删除，仅移除本站本地显卡记录，不向云端发送停机请求"
              @click="emit('request-force-delete', node)"
            >
              <Trash2 class="h-3 w-3" />
              移除本地记录
            </button>
          </template>
          <template v-else>
            <button
              v-if="node.status === 'running' || node.status === 'warm'"
              type="button"
              class="lead-action deploy-action"
              :title="isExclusivelyLocked(node) ? lockedBadgeTitle(node) : '在该显卡上部署新模型'"
              @click="requestDeployNode(node)"
            >
              <Rocket class="h-3 w-3" />
              {{ isExclusivelyLocked(node) ? "独占中·搭模型" : "搭模型" }}
            </button>
            <button
              v-if="node.status === 'running' || node.status === 'warm'"
              type="button"
              class="plain-action"
              @click="emit('open-workbench', node)"
            >
              <Terminal class="h-3 w-3" />
              工作台
            </button>
            <button
              v-if="node.status === 'running' || node.status === 'warm' || (node.source_type === 'ssh' && node.status === 'error')"
              type="button"
              :disabled="heartbeatingNodeId === node.id"
              class="plain-action"
              :title="node.source_type === 'ssh' ? '立即探测自有主机连通性与显存状态' : '立即发送真实心跳并刷新显卡遥测'"
              @click="emit('heartbeat', node)"
            >
              <Activity class="h-3 w-3" :class="heartbeatingNodeId === node.id ? 'animate-spin' : ''" />
              {{ node.source_type === "ssh" ? "探活自检" : "立即心跳" }}
            </button>
            <button
              v-if="node.source_type === 'ssh'"
              type="button"
              class="plain-action"
              title="查看或重置主机公钥指纹，更新主机地址、端口与登录凭据"
              @click="editingNode = node"
            >
              <Fingerprint class="h-3 w-3" />
              连接与指纹
            </button>
            <button
              v-if="node.source_type !== 'ssh' && (node.status === 'running' || node.status === 'warm')"
              type="button"
              :disabled="togglingNodeId === node.id"
              :aria-pressed="node.keep_alive_enabled"
              class="num-tabular keep-action"
              :title="node.keep_alive_enabled ? '关闭自动保活' : '开启自动保活'"
              :class="
                node.keep_alive_enabled
                  ? 'bg-emerald-500/10 text-emerald-800 enabled:hover:bg-emerald-500/20 dark:text-emerald-300'
                  : 'plain-action'
              "
              @click="emit('toggle-keep-alive', node)"
            >
              <HeartPulse class="h-3 w-3" />
              {{ node.keep_alive_enabled ? `保活 #${node.keep_alive_count}` : "开启保活" }}
            </button>
            <button
              v-if="enableSshRestart && node.source_type === 'ssh' && (node.status === 'stopped' || node.status === 'error')"
              type="button"
              :disabled="startingNodeId === node.id"
              class="lead-action bg-emerald-500/10 text-emerald-800 enabled:hover:bg-emerald-500/20 dark:text-emerald-300"
              :title="node.status === 'error' ? '探测连通性并从异常态恢复启用' : '探测连通性并重新启用该自有主机'"
              @click="emit('request-start', node)"
            >
              <Play class="h-3 w-3" />
              {{ startingNodeId === node.id ? "启用中..." : node.status === "error" ? "重新启用 / 恢复" : "重新启用" }}
            </button>
            <button
              v-if="node.status === 'running' || node.status === 'warm'"
              type="button"
              class="reset-action"
              :title="isExclusivelyLocked(node) ? `${lockedBadgeTitle(node)}；重置会中断该卡任务` : '下线全部模型并清空显存，恢复到刚抢到时的纯净状态（不释放显卡）'"
              @click="emit('request-reset', node)"
            >
              <RotateCcw class="h-3 w-3" />
              {{ isExclusivelyLocked(node) ? "独占中·重置" : "重置显卡" }}
            </button>
            <button
              v-if="node.status !== 'stopped' || needsReleaseCheck(node)"
              type="button"
              class="stop-action"
              :disabled="reconcilingIds.has(node.id)"
              @click="emit('request-stop', node)"
            >
              <PowerOff class="h-3 w-3" />
              {{ nodeStopCopy(node).action }}
            </button>
            <button
              v-else
              type="button"
              class="stop-action"
              @click="emit('request-delete', node)"
            >
              <Trash2 class="h-3 w-3" />
              移除
            </button>
            <button
              v-if="canForceRemoveCloud(node)"
              type="button"
              class="stop-action"
              title="仅删除本站本地记录（不向云端发送停机请求），用于账号失效或云端实例已消失却无法核对的场景"
              @click="emit('request-force-delete', node)"
            >
              <Trash2 class="h-3 w-3" />
              强制移除
            </button>
          </template>
        </div>
      </article>
    </div>

    <PoolNodeEditor v-if="editingNode" :node="editingNode" :saving="updatingMeta"
      @close="editingNode = null" @save="saveMeta" @pin-reset="emit('ssh-pin-reset')" />
    <ConfirmActionModal
      :open="pendingLockedDeployNode !== null"
      title="目标显卡当前处于独占锁定状态"
      :description="pendingLockedDeployNode ? `「${formatNodeLabel(pendingLockedDeployNode, ui.privacyMask)}」${ui.privacyMask ? '当前正被外部任务独占使用' : `当前由「${(pendingLockedDeployNode.lock_holder || '').trim() || '外部任务'}」独占使用`}。继续前往搭模型可能因显存冲突触发 409 或干扰占用任务。` : ''"
      tone="warning"
      confirm-label="仍要前往搭模型"
      cancel-label="先不操作"
      @update:open="(v) => { if (!v) pendingLockedDeployNode = null; }"
      @confirm="confirmLockedDeploy"
    />
  </section>
</template>

<style scoped src="./resourceControls.css"></style>
<style scoped src="./poolCards.css"></style>
