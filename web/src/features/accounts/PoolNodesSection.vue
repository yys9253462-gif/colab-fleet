<script setup lang="ts">
// 显卡池节点列表（来源筛选、立即心跳、工作台直达、编辑名称备注、保活开关与停机结算）
import { computed, ref } from "vue";
import { Activity, ArrowUpRight, Boxes, Clock3, HeartPulse, Pencil, Play, PowerOff, Rocket, RotateCcw, Server, Terminal, Trash2, X } from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import EmptyState from "@/shared/components/EmptyState.vue";
import PoolTelemetry from "./PoolTelemetry.vue";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import StatusBadge, { type StatusTone } from "@/shared/components/StatusBadge.vue";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatCuRate, formatDuration, formatShortTime, maskSensitive } from "@/shared/utils/format";
import { cloudNodeExpiryAt, needsReleaseCheck, nodeStartInfo, nodeStopCopy } from "./nodeRelease";
import NodeAccountPoints from "./NodeAccountPoints.vue";
import NodeExpiryCountdown from "./NodeExpiryCountdown.vue";
import { useNodeAccountPoints } from "./useNodeAccountPoints";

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

const { nowMs, nodePoints } = useNodeAccountPoints(() => props.accounts, () => props.nodes, () => props.accountMode);

function nodeUptimeText(node: PoolNodeOut): string {
  const { at: started } = nodeStartInfo(node, nowMs.value);
  if (started === null) return "--";
  return formatDuration(Math.max(0, (nowMs.value - started) / 1000));
}

function balanceRunsOutBeforeExpiry(node: PoolNodeOut): boolean {
  const expiresAt = cloudNodeExpiryAt(node, nowMs.value);
  const hours = nodePoints(node)?.runwayHours;
  return expiresAt != null && hours != null && hours > 0 && hours * 3_600_000 < expiresAt - nowMs.value;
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
    <div class="nexus-card resource-toolbar pool-toolbar flex flex-wrap items-center gap-2 p-3 text-xs">
      <div class="resource-filters w-full sm:w-auto" role="group" aria-label="显卡来源">
        <button
          v-for="tab in ([{ k: 'all', l: '全部节点' }, { k: 'colab', l: '云端协作卡' }, { k: 'ssh', l: '自有主机' }] as const)"
          :key="tab.k"
          type="button"
          :aria-pressed="sourceFilter === tab.k"
          @click="sourceFilter = tab.k"
        >
          {{ tab.l }}
        </button>
      </div>

      <div class="resource-filters w-full sm:w-auto" role="group" aria-label="显卡状态">
        <button
          v-for="st in ([
            { k: 'all', l: '全部状态' },
            { k: 'online', l: '运行中' },
            { k: 'attention', l: '异常待复核' }
          ] as const)"
          :key="st.k"
          type="button"
          :aria-pressed="stateFilter === st.k"
          @click="stateFilter = st.k"
        >
          {{ st.l }}
        </button>
      </div>

      <span
        v-if="accountFilterId"
        class="inline-flex min-w-0 items-center gap-1.5 rounded-lg bg-nexus-accent-soft px-2.5 py-1 font-medium text-nexus-accent [overflow-wrap:anywhere]"
      >
        <span>已定位账号「{{ accountFilterLabel || accountFilterId }}」名下节点</span>
        <button
          type="button"
          class="grid h-8 w-8 shrink-0 place-items-center rounded-lg hover:bg-nexus-accent/10 max-sm:h-11 max-sm:w-11"
          title="显示全部账号节点"
          aria-label="清除账号节点筛选"
          @click="emit('clear-account-filter')"
        >
          <X class="h-3 w-3" />
        </button>
      </span>

      <div class="pool-tools ml-auto flex min-w-0 flex-wrap items-center justify-end gap-2">
        <div
          v-if="onlineSummary.count > 0"
          class="pool-totals text-nexus-muted"
          :title="`当前筛选：在线 ${onlineSummary.count} 台 · 总显存 ${onlineSummary.totalVramGb.toFixed(0)} GB · 总燃速 ${onlineSummary.totalBurnPerHour.toFixed(2)} 计算单元/时`"
        >
          <span>
            在线 <strong class="font-semibold text-nexus-text num-tabular">{{ onlineSummary.count }}</strong> 台
          </span>
          <span>
            <span class="total-label">总显存 </span><strong class="font-semibold text-nexus-text num-tabular">{{ onlineSummary.totalVramGb.toFixed(0) }}</strong> GB
          </span>
          <span>
            <span class="total-label">总燃速 </span><strong class="font-semibold text-nexus-text num-tabular">{{ onlineSummary.totalBurnPerHour.toFixed(2) }}</strong>
            <span class="total-label"> 计算单元/时</span><span class="compact-unit" aria-hidden="true"> CU/时</span>
          </span>
        </div>

        <button
          v-if="onlineFilteredNodes.length > 0"
          type="button"
          :disabled="loading || batchHeartbeating"
          class="nexus-btn-secondary"
          :aria-label="batchHeartbeating ? '批量探活中...' : `全部在线卡一键心跳（${onlineFilteredNodes.length}）`"
          title="依次对当前筛选下的全部在线与热池节点发送真实心跳并刷新显存遥测"
          @click="emit('batch-heartbeat', onlineFilteredNodes)"
        >
          <Activity class="h-3.5 w-3.5 text-emerald-500" :class="batchHeartbeating ? 'animate-spin' : ''" />
          <span v-if="batchHeartbeating">批量探活中...</span>
          <span v-else><span class="full-action">全部在线卡</span>一键心跳（{{ onlineFilteredNodes.length }}）</span>
        </button>

        <button
          v-if="sourceFilter !== 'ssh'"
          type="button"
          :disabled="loading || clearingStopped || !stoppedCloudIds.length"
          :aria-label="`清除已停止显卡（${stoppedCloudIds.length}）`"
          class="inline-flex min-h-9 items-center justify-center gap-1 rounded-lg px-2 font-medium text-nexus-muted enabled:hover:bg-rose-500/10 enabled:hover:text-rose-700 disabled:cursor-not-allowed disabled:opacity-60 dark:enabled:hover:text-rose-300"
          @click="emit('request-clear-stopped', stoppedCloudIds)"
        >
          <Trash2 class="h-3.5 w-3.5" />
          <span>清除已停止<span class="full-action">显卡</span>（{{ stoppedCloudIds.length }}）</span>
        </button>
      </div>
    </div>

    <div v-if="loading && filteredNodes.length === 0" class="grid gap-4 min-[1110px]:grid-cols-2">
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

    <div v-else class="resource-grid">
      <div
        v-for="node in filteredNodes"
        :key="node.id"
        class="nexus-card-hover resource-item gpu-node flex min-w-0 flex-col justify-between gap-4 p-4 sm:p-5"
      >
        <div class="space-y-4">
          <div class="flex items-start justify-between gap-2.5 sm:gap-3.5">
            <div class="gpu-symbol" aria-hidden="true">
              <svg viewBox="0 0 56 36" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round" fill="none">
                <path d="M2 3h4v29M6 7h44l3 3v16l-3 2H6M12 28v4h6v-4m4 0v4h18v-4"/>
                <path d="M9 10h3m34 0h3M9 25h3m34 0h3" opacity=".55"/>
                <g v-for="x in [19, 39]" :key="x" :transform="`translate(${x} 17.5)`">
                  <circle r="7.5" />
                  <circle r="1.5" fill="currentColor"/>
                  <path v-for="i in 5" :key="i" :transform="`rotate(${i * 72})`" d="M0 -2Q-1 -5 2 -5.5" stroke-width="1.3"/>
                </g>
              </svg>
            </div>
            <div class="min-w-0 flex-1">
              <div class="flex flex-wrap items-center gap-1.5">
                <h3 class="min-w-0 text-base font-semibold text-nexus-text [overflow-wrap:anywhere] sm:text-lg">{{ node.name }}</h3>
                <StatusBadge
                  :label="nodeStatusMeta(node).label"
                  :tone="nodeStatusMeta(node).tone"
                  :pulse="nodeStatusMeta(node).pulse"
                  dot
                  size="xs"
                />
                <span
                  v-if="node.source_type === 'ssh'"
                  class="inline-flex items-center gap-1 rounded-md bg-nexus-elevated px-2 py-0.5 text-xs font-semibold text-nexus-secondary"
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
                  class="inline-flex items-center gap-1 rounded-md px-1 py-0.5 text-xs font-medium text-nexus-accent hover:bg-nexus-accent-soft max-sm:min-h-11"
                  @click="emit('view-deployments', node)"
                >
                  <Boxes class="h-3 w-3" />
                  <span class="num-tabular">运行 {{ nodeDeployments(node.id).length }} 个模型</span>
                  <ArrowUpRight class="h-3 w-3" />
                </button>
              </div>
              <div class="mt-1 flex flex-wrap items-baseline gap-x-3 gap-y-1 text-xs text-nexus-muted [overflow-wrap:anywhere]">
                <span v-if="node.gpu_type && !node.name.toLowerCase().includes(node.gpu_type.toLowerCase())"
                  class="nexus-display min-w-0 text-sm font-semibold text-nexus-accent">{{ node.gpu_type }}</span>
                <span>{{ formatNodeMetaLine(node) }}</span>
              </div>
              <div v-if="node.note" class="mt-1 truncate text-xs text-nexus-muted">
                备注：{{ node.note }}
              </div>
            </div>
            <button
              type="button"
              class="inline-flex h-11 w-11 shrink-0 items-center justify-center rounded-lg text-nexus-muted transition-colors hover:bg-nexus-elevated hover:text-nexus-accent sm:h-9 sm:w-9"
              title="编辑节点名称与备注"
              aria-label="编辑节点名称与备注"
              @click="openEditMeta(node)"
            >
              <Pencil class="h-3.5 w-3.5" />
            </button>
          </div>

          <div class="gpu-readings" :class="{ 'has-account': node.source_type === 'colab' }">
            <PoolTelemetry :node="node" />
            <NodeAccountPoints
              v-if="node.source_type === 'colab'"
              class="node-balance"
              :account="nodePoints(node)"
              :label="node.account_alias"
              :linked="Boolean(node.account_id)"
              :simulation="node.mode === 'simulation'"
            />
          </div>

          <div>
            <div
              v-if="node.status === 'running' || node.status === 'warm'"
              class="node-runtime flex flex-wrap items-center gap-x-4 gap-y-1.5 text-xs text-nexus-muted"
            >
              <span :title="nodeStartInfo(node, nowMs).exact ? '抢卡回执或官方会话记录确认的开卡时间' : '本站纳管这张卡的时间（同步或巡检发现），实际开卡可能更早'">
                {{ nodeStartInfo(node, nowMs).exact ? "开卡" : "纳管" }}
                <span class="num-tabular font-medium text-nexus-text">{{ formatShortTime(nodeStartInfo(node, nowMs).at) }}</span>
              </span>
              <span>已运行 <span class="num-tabular font-medium text-nexus-text">{{ nodeUptimeText(node) }}</span></span>
              <span v-if="node.source_type === 'colab' && cloudNodeExpiryAt(node, nowMs) != null" class="node-expiry">
                <Clock3 class="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
                <NodeExpiryCountdown :node="node" :now-ms="nowMs" />
              </span>
              <span v-else-if="node.source_type === 'ssh'">自有主机 · 不限时</span>
              <span v-if="balanceRunsOutBeforeExpiry(node)" class="w-full text-amber-800 dark:text-amber-300">账号余额预计先于本卡自动销卡耗尽</span>
            </div>
            <div
              v-if="node.status === 'running' || node.status === 'warm' || nodeDeployments(node.id).length > 0"
              class="mt-2 flex flex-wrap items-center gap-2"
            >
              <span class="text-xs text-nexus-muted">当前模型</span>
              <template v-if="nodeDeployments(node.id).length > 0">
                <button
                  v-for="dep in nodeDeployments(node.id)"
                  :key="dep.id"
                  type="button"
                  class="inline-flex max-w-full min-w-0 items-center gap-1.5 rounded-lg bg-nexus-elevated/75 px-2 py-1 text-xs text-nexus-text hover:bg-nexus-accent-soft hover:text-nexus-accent max-sm:min-h-11"
                  :title="`${dep.name}（${isDeploymentOnline(dep.status) ? '运行中' : '启动中'}），点击前往我的在线模型`"
                  @click="emit('view-deployments', node)"
                >
                  <span
                    class="h-1.5 w-1.5 shrink-0 rounded-full"
                    :class="isDeploymentOnline(dep.status) ? 'bg-emerald-500' : 'animate-pulse bg-amber-500'"
                  />
                  <span class="truncate font-mono">{{ dep.name }}</span>
                  <span v-if="deploymentKindLabel(dep.protocol)" class="shrink-0 text-nexus-muted">· {{ deploymentKindLabel(dep.protocol) }}</span>
                  <span v-if="!isDeploymentOnline(dep.status)" class="shrink-0 text-amber-800 dark:text-amber-300">启动中</span>
                </button>
              </template>
              <span v-else class="text-xs text-nexus-muted">未搭建模型（显卡空闲）</span>
            </div>
          </div>

        </div>

        <div class="action-group">
          <button
            v-if="node.status === 'running' || node.status === 'warm'"
            type="button"
            class="lead-action deploy-action"
            @click="emit('deploy', node)"
          >
            <Rocket class="h-3 w-3" />
            搭模型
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
            v-if="node.status === 'running' || node.status === 'warm'"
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
            v-if="node.source_type !== 'ssh' && (node.status === 'running' || node.status === 'warm')"
            type="button"
            :disabled="togglingNodeId === node.id"
            :aria-pressed="node.keep_alive_enabled"
            class="num-tabular"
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
            v-if="enableSshRestart && node.source_type === 'ssh' && node.status === 'stopped'"
            type="button"
            :disabled="startingNodeId === node.id"
            class="lead-action bg-emerald-500/10 text-emerald-800 enabled:hover:bg-emerald-500/20 dark:text-emerald-300"
            @click="emit('request-start', node)"
          >
            <Play class="h-3 w-3" />
            {{ startingNodeId === node.id ? "启用中..." : "重新启用" }}
          </button>
          <button
            v-if="node.status === 'running' || node.status === 'warm'"
            type="button"
            class="text-amber-800 hover:bg-amber-500/10 dark:text-amber-300"
            title="下线全部模型并清空显存，恢复到刚抢到时的纯净状态（不释放显卡）"
            @click="emit('request-reset', node)"
          >
            <RotateCcw class="h-3 w-3" />
            重置显卡
          </button>
          <button
            v-if="node.status !== 'stopped' || needsReleaseCheck(node)"
            type="button"
            class="text-rose-700 hover:bg-rose-500/10 dark:text-rose-300"
            @click="emit('request-stop', node)"
          >
            <PowerOff class="h-3 w-3" />
            {{ nodeStopCopy(node).action }}
          </button>
          <button
            v-else
            type="button"
            class="text-rose-700 hover:bg-rose-500/10 dark:text-rose-300"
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

<style scoped src="./resourceControls.css"></style>
<style scoped>
.pool-toolbar { container: pool-tools / inline-size; }
.pool-tools { width: 100%; }
.pool-tools > button { min-height: 2.75rem; flex: 1; min-width: 0; padding-inline: .25rem; }
.pool-tools > button > svg { flex-shrink: 0; }
.pool-totals, .full-action { display: none; }
@container pool-tools (min-width: 38rem) {
  .pool-tools > button { flex: none; min-height: 2.375rem; padding-inline: .625rem; }
  .pool-totals {
    display: flex;
    flex-wrap: wrap;
    gap: .4rem 0;
    margin-right: auto;
    align-items: baseline;
    font-variant-numeric: tabular-nums;
  }
  .pool-totals > span { white-space: nowrap; padding-inline: .625rem; }
  .pool-totals > span + span { border-left: 1px solid var(--nexus-border-strong); }
  .pool-totals strong { font-family: var(--nexus-display); }
  .total-label { @apply sr-only; }
}
@container pool-tools (min-width: 56rem) {
  .pool-tools { width: auto; }
  .pool-toolbar .resource-filters > button { padding-inline: .5rem; }
}
@container pool-tools (min-width: 56rem) and (max-width: 73rem) {
  .pool-totals > span { padding-inline: .375rem; }
  .pool-tools > button { padding-inline: .5rem; }
}
@container pool-tools (max-width: 22rem) {
  .pool-tools > button { gap: .25rem; }
  .pool-tools > button > svg { display: none; }
}
@container pool-tools (min-width: 80rem) {
  .total-label { @apply not-sr-only; }
  .compact-unit { display: none; }
  .full-action { display: inline; }
  .pool-toolbar .resource-filters > button { padding-inline: .75rem; }
}
@media (pointer: coarse) {
  .pool-tools > button { min-height: 2.75rem; }
}
.gpu-symbol {
  display: grid;
  flex: none;
  place-items: center;
  width: 3.75rem;
  height: 3.25rem;
  border-radius: .85rem;
  background: var(--nexus-accent-soft);
  color: var(--nexus-accent);
}
.gpu-symbol svg { width: 80%; }
.gpu-readings {
  display: grid;
  align-items: stretch;
  gap: 1rem;
  padding-top: 1rem;
  border-top: 1px solid var(--nexus-border);
}
.node-balance.account-points {
  margin: 0;
  padding: .875rem 1rem;
  border: 1px solid var(--nexus-border);
  background: rgb(var(--nexus-elevated-rgb) / .58);
  display: grid;
  align-content: center;
}
.node-balance :deep(dd) {
  font-family: var(--nexus-display);
  font-size: calc(1rem * var(--nexus-font-scale, 1));
  line-height: 1.4;
}
.node-balance :deep(dl > div:last-child dd) { color: var(--nexus-accent); }
.node-expiry {
  display: inline-flex;
  min-width: 0;
  align-items: center;
  gap: .4rem;
  color: var(--nexus-secondary);
}
.node-expiry :deep(.num-tabular) {
  font-family: var(--nexus-display);
  font-size: 1.17em;
  font-weight: 600;
}
.gpu-node .deploy-action {
  background: var(--nexus-primary);
  color: white;
  box-shadow: var(--nexus-shadow-glow);
}
.gpu-node .deploy-action:hover { background: var(--nexus-primary-hover); }
@container (min-width: 49rem) {
  .gpu-readings.has-account { grid-template-columns: minmax(0, 1fr) minmax(0, 1.05fr); gap: 2rem; }
  .gpu-readings :deep(.telemetry) { padding-inline: .375rem; }
  .node-runtime { border-top: 1px solid var(--nexus-border); padding-top: .875rem; }
  .node-expiry { margin-inline-start: auto; }
  .node-balance :deep(dd) { font-size: calc(1.125rem * var(--nexus-font-scale, 1)); }
}
@container (max-width: 24rem) {
  .gpu-symbol { width: 2.75rem; height: 2.5rem; border-radius: .65rem; }
  .node-expiry { flex-basis: 100%; }
  .node-balance.account-points { padding: .625rem .75rem; }
}
</style>
