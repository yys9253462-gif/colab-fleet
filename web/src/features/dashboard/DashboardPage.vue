<script setup lang="ts">
import { deploymentListQuery } from "@/shared/api/deploymentList";
// 账户余额、计费、消耗与运行资源共用当前工作区的查询快照。
import { computed } from "vue";
import { useRouter } from "vue-router";
import { useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import {
  Activity,
  AlertTriangle,
  ArchiveRestore,
  ArrowRight,
  ArrowUpRight,
  Boxes,
  Calculator,
  Coins,
  Cpu,
  Database,
  Film,
  Flame,
  Hourglass,
  Image as ImageIcon,
  MessageSquare,
  Mic,
  Radar,
  RefreshCw,
  Server,
  Terminal,
  Volume2,
  Zap
} from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import GpuTelemetryBar from "@/shared/components/GpuTelemetryBar.vue";
import MetricCard from "@/shared/components/MetricCard.vue";
import MiniLineChart, { type ChartDataPoint } from "@/shared/components/MiniLineChart.vue";
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
import StatusBadge, { type StatusTone } from "@/shared/components/StatusBadge.vue";
import { useDraftStore, type PlaygroundModality } from "@/shared/stores/draftStore";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatCu, formatCuRate, formatDuration, formatShortTime } from "@/shared/utils/format";
import QuickStartChecklist from "@/features/onboarding/QuickStartChecklist.vue";
import BalanceOrbit from "./BalanceOrbit.vue";
import type { PreflightReport } from "@/features/onboarding/HealthCheckModal.vue";

type AccountListSummary = components["schemas"]["AccountListSummary"];
type LedgerSummaryOut = components["schemas"]["LedgerSummaryOut"];
type ListNodesOutputBody = components["schemas"]["ListNodesOutputBody"];
type PoolNodeOut = components["schemas"]["PoolNodeOut"];
type RecipeDeploymentOut = components["schemas"]["RecipeDeploymentOut"];
type OrphanScanResult = components["schemas"]["OrphanScanResult"];

const router = useRouter();
const ui = useUiStore();
const draftStore = useDraftStore();
const queryClient = useQueryClient();

const accountsQuery = useQuery({
  queryKey: ["accounts-summary"],
  queryFn: () => apiFetch<AccountListSummary>("/api/accounts"),
  refetchInterval: 20_000
});

const ledgerQuery = useQuery({
  queryKey: ["ledger-summary-30d"],
  queryFn: () => apiFetch<LedgerSummaryOut>("/api/ledger/summary?days=30"),
  refetchInterval: 30_000
});

const nodesQuery = useQuery({
  queryKey: ["pool-nodes"],
  queryFn: () => apiFetch<ListNodesOutputBody>("/api/pool/nodes"),
  refetchInterval: 15_000
});

const deploymentsQuery = useQuery({
  ...deploymentListQuery(),
  refetchInterval: 20_000
});

const preflightQuery = useQuery({
  queryKey: ["system-preflight"],
  queryFn: () => apiFetch<PreflightReport>("/api/system/preflight"),
  staleTime: 60_000
});

const scanOrphansMutation = useMutation({
  mutationFn: () => apiFetch<OrphanScanResult>("/api/pool/scan-orphans", { method: "POST" }),
  onSuccess: (res) => {
    ui.notify(
      res.orphans_found > 0 ? "info" : "success",
      `游离卡巡检完成（检查 ${res.scanned_accounts} 个账号）`,
      res.orphans_found > 0 ? `发现 ${res.orphans_found} 台游离实例，建议前往显卡池核查释放` : "未发现游离计费实例"
    );
    void queryClient.invalidateQueries({ queryKey: ["pool-nodes"] });
  },
  onError: (err) => {
    ui.notify("error", "扫描游离卡失败", err instanceof Error ? err.message : "请稍后重试");
  }
});

const isRefreshing = computed(
  () =>
    accountsQuery.isFetching.value ||
    ledgerQuery.isFetching.value ||
    nodesQuery.isFetching.value ||
    deploymentsQuery.isFetching.value ||
    preflightQuery.isFetching.value
);

async function refreshAll(): Promise<void> {
  if (typeof navigator !== "undefined" && !navigator.onLine) {
    ui.notify("info", "当前处于离线状态", "网络恢复后将自动重连并同步总览数据");
    return;
  }
  const options = { throwOnError: true };
  const requests = [
    { label: "账号余额", request: accountsQuery.refetch(options) },
    { label: "账本", request: ledgerQuery.refetch(options) },
    { label: "显卡池", request: nodesQuery.refetch(options) },
    { label: "在线模型", request: deploymentsQuery.refetch(options) },
    { label: "安全体检", request: preflightQuery.refetch(options) }
  ];
  const results = await Promise.allSettled(requests.map(({ request }) => request));
  const failed = requests.filter((_, i) => results[i].status === "rejected").map(({ label }) => label);
  if (failed.length > 0) {
    const title = failed.length === requests.length ? "刷新总览数据失败" : "部分总览数据刷新失败";
    ui.notify("error", title, `${failed.join("、")}未能更新，可点击「刷新」重试。`);
    return;
  }
  ui.notify("info", "总览驾驶舱数据已刷新");
}

const accountItems = computed(() => accountsQuery.data.value?.items ?? []);
const unreportedBalanceCount = computed(
  () => accountItems.value.filter((acc) => acc.cu_balance_reported === false).length
);
const reportedBalanceCount = computed(
  () => accountItems.value.filter((acc) => acc.cu_balance_reported !== false).length
);

const reportedTotalBalance = computed(() => accountsQuery.data.value?.total_cu_balance ?? 0);

const usableBalance = computed(() => accountsQuery.data.value?.usable_cu_balance ?? 0);
const allUnreported = computed(
  () => accountItems.value.length > 0 && unreportedBalanceCount.value === accountItems.value.length
);

const balanceCardSubtitle = computed(() => {
  const totalAcc = accountsQuery.data.value?.total ?? accountItems.value.length;
  if (allUnreported.value) {
    return `${unreportedBalanceCount.value} 个账号余额未公开，请在官方控制台核对`;
  }
  if (unreportedBalanceCount.value > 0) {
    return `${reportedBalanceCount.value} 个账号已公开余额 · 另有 ${unreportedBalanceCount.value} 个未公开`;
  }
  return `可调度 ${formatCu(usableBalance.value, 1)} · 托管 ${totalAcc} 个账号`;
});

const burnRate = computed(() => accountsQuery.data.value?.total_burn_rate_cu_per_hour ?? 0);
const activeBillingCount = computed(() => accountsQuery.data.value?.active_billing_nodes_count ?? 0);
const runwayHours = computed(() => accountsQuery.data.value?.pool_runway_hours_at_current_burn ?? null);
const runwayLabel = computed(() => {
  if (burnRate.value <= 0) return "当前零消耗";
  if (runwayHours.value === null || !Number.isFinite(runwayHours.value)) return "待估算";
  if (runwayHours.value <= 0) return "余额已耗尽";
  return `预计续航 ${runwayHours.value.toFixed(1)} 小时`;
});

const todayConsumed = computed(() => ledgerQuery.data.value?.today_consumed_cu ?? 0);
const windowConsumed = computed(() => ledgerQuery.data.value?.window_consumed_cu ?? 0);

const curvePoints = computed<ChartDataPoint[]>(() =>
  (ledgerQuery.data.value?.daily_curve ?? []).map((pt) => ({
    label: pt.date.length >= 10 ? pt.date.slice(5, 10) : pt.date,
    value: pt.consumed_cu,
    detail: `运行 ${Math.round(pt.duration_minutes)} 分钟 · ${pt.records_count} 笔流水`
  }))
);

const allNodes = computed(() => nodesQuery.data.value?.items ?? []);
const onlineNodes = computed(() =>
  allNodes.value.filter((n) => n.status === "running" || n.status === "warm")
);
const warningNodes = computed(() =>
  allNodes.value.filter((n) => n.status === "orphan" || n.status === "error")
);

const fleetVramUsed = computed(() =>
  onlineNodes.value.reduce((s, n) => s + (Number.isFinite(n.vram_used_gb) ? n.vram_used_gb : 0), 0)
);
const fleetVramTotal = computed(() =>
  onlineNodes.value.reduce((s, n) => s + (Number.isFinite(n.vram_total_gb) ? n.vram_total_gb : 0), 0)
);
const fleetVramPct = computed(() =>
  fleetVramTotal.value > 0 ? Math.min(100, Math.round((fleetVramUsed.value / fleetVramTotal.value) * 100)) : 0
);

const expiringSoonTotal = computed(() => {
  const fromPreflight = preflightQuery.data.value?.expiring_soon_cu ?? 0;
  if (fromPreflight > 0) return fromPreflight;
  return accountItems.value.reduce(
    (sum, a) => sum + (Number.isFinite(a.expiring_soon_cu) ? a.expiring_soon_cu : 0),
    0
  );
});

const expiringAccountsCount = computed(() => {
  const fromPreflight = preflightQuery.data.value?.expiring_accounts_count ?? 0;
  if (fromPreflight > 0) return fromPreflight;
  return accountItems.value.filter((a) => (a.expiring_soon_cu || 0) > 0).length;
});

const failedLoginsCount = computed(() => preflightQuery.data.value?.recent_failed_logins ?? 0);
const readyScore = computed(() => preflightQuery.data.value?.ready_score ?? null);

const allDeployments = computed(() => deploymentsQuery.data.value?.items ?? []);
const totalDeploymentsCount = computed(
  () => deploymentsQuery.data.value?.total ?? allDeployments.value.length
);
// 全新零数据空库工作台（0 账号且 0 节点且 0 模型）：自动把四步快速上手路线图置顶首屏黄金位
const isBrandNewWorkspace = computed(
  () =>
    !accountsQuery.isLoading.value &&
    !nodesQuery.isLoading.value &&
    accountItems.value.length === 0 &&
    allNodes.value.length === 0 &&
    allDeployments.value.length === 0
);
const runningDeployments = computed(() =>
  allDeployments.value.filter((d) => {
    const st = (d.status || "").toLowerCase();
    return st !== "stopped" && st !== "failed";
  })
);
const runningDeploymentsCount = computed(
  () => deploymentsQuery.data.value?.running_count ?? runningDeployments.value.length
);

const ENGINE_LABEL_MAP: Record<string, string> = {
  vllm: "高性能对话引擎",
  sglang: "高吞吐推理引擎",
  llama_cpp: "轻量量化引擎",
  "llama.cpp": "轻量量化引擎",
  "diffusers-video": "视频生成引擎",
  "diffusers-image": "图像生成引擎",
  "diffusers-audio": "语音合成引擎",
  "kokoro-tts": "语音合成引擎",
  kokoro: "语音合成引擎",
  "qwen-tts": "语音合成引擎",
  "f5-tts": "语音合成引擎",
  tts: "语音合成引擎",
  comfyui: "工作流绘图引擎",
  "faster-whisper": "语音转写引擎",
  whisper: "语音转写引擎",
  sensevoice: "语音转写引擎",
  funasr: "语音转写引擎",
  asr: "语音转写引擎",
  custom: "自定义推理引擎"
};

function detectDeploymentModality(dep: RecipeDeploymentOut): PlaygroundModality {
  const proto = (dep.tuning_protocol || dep.gateway_access?.protocol || "").toLowerCase();
  const engine = (dep.engine_type || "").toLowerCase();
  const text = `${dep.recipe_id || ""} ${dep.model_name || ""} ${dep.recipe_name || ""}`.toLowerCase();

  if (
    proto.includes("transcription") ||
    proto.includes("asr") ||
    engine.includes("whisper") ||
    engine.includes("sensevoice") ||
    engine.includes("funasr") ||
    /(whisper|sensevoice|funasr|parakeet|speech-to-text|\basr\b)/i.test(text)
  ) {
    return "transcription";
  }
  if (
    proto.includes("audio") ||
    proto.includes("tts") ||
    proto.includes("speech") ||
    engine.includes("audio") ||
    engine.includes("tts") ||
    engine.includes("kokoro") ||
    /(kokoro|bark|f5-tts|cosyvoice|qwen.*tts|orpheus|chatterbox|musicgen)/i.test(text)
  ) {
    return "audio";
  }
  if (
    proto.includes("video") ||
    engine.includes("video") ||
    /(ltx-2|wan2|cogvideo|hunyuan.*video|mochi|svd)/i.test(text)
  ) {
    return "video";
  }
  if (
    proto.includes("image") ||
    engine.includes("image") ||
    engine.includes("comfy") ||
    /(flux|sdxl|sd3|qwen-image|z-image|kolors|hidream)/i.test(text)
  ) {
    return "image";
  }
  if (
    proto.includes("embed") ||
    engine.includes("embed") ||
    /(embed|bge-|rerank|e5-large)/i.test(text)
  ) {
    return "embedding";
  }
  return "chat";
}

function formatEngineLabel(dep: RecipeDeploymentOut): string {
  const modality = detectDeploymentModality(dep);
  if (modality === "transcription") return "语音转写引擎";
  const key = (dep.engine_type || "").trim().toLowerCase();
  if (ENGINE_LABEL_MAP[key]) return ENGINE_LABEL_MAP[key];
  if (modality === "audio") return "语音合成引擎";
  if (modality === "video") return "视频生成引擎";
  if (modality === "image") return "图像生成引擎";
  if (modality === "embedding") return "向量检索引擎";
  return "高性能对话引擎";
}

function resolveDeploymentAction(dep: RecipeDeploymentOut): {
  modality: PlaygroundModality;
  label: string;
  icon: typeof MessageSquare;
  iconClass: string;
} {
  const modality = detectDeploymentModality(dep);
  if (modality === "image") {
    return { modality: "image", label: "画一张", icon: ImageIcon, iconClass: "text-violet-500" };
  }
  if (modality === "video") {
    return { modality: "video", label: "生视频", icon: Film, iconClass: "text-amber-500" };
  }
  if (modality === "transcription") {
    return { modality: "transcription", label: "去转写", icon: Mic, iconClass: "text-teal-500" };
  }
  if (modality === "audio") {
    return { modality: "audio", label: "试语音", icon: Volume2, iconClass: "text-emerald-500" };
  }
  if (modality === "embedding") {
    return { modality: "embedding", label: "测向量", icon: Database, iconClass: "text-cyan-500" };
  }
  return { modality: "chat", label: "试聊", icon: MessageSquare, iconClass: "text-blue-500" };
}

function formatNodeSubtitle(node: PoolNodeOut): string {
  const parts: string[] = [];
  const nameLower = node.name.toLowerCase();
  const gpuClean = (node.gpu_type || "").trim();
  if (gpuClean && !nameLower.includes(gpuClean.toLowerCase())) {
    parts.push(gpuClean);
  }
  parts.push(node.source_type === "ssh" ? "自有主机" : node.account_alias || "云端协作卡");
  if (node.allocated_region) {
    parts.push(node.allocated_region);
  }
  return parts.join(" · ");
}

function nodeStatusMeta(status: string): { label: string; tone: StatusTone; pulse: boolean } {
  if (status === "running") return { label: "运行中", tone: "success", pulse: true };
  if (status === "warm") return { label: "热池待命", tone: "info", pulse: true };
  if (status === "orphan") return { label: "游离实例", tone: "danger", pulse: false };
  if (status === "error") return { label: "状态异常", tone: "danger", pulse: false };
  return { label: "已停机", tone: "neutral", pulse: false };
}

function deployOnNode(node: PoolNodeOut): void {
  draftStore.setDeployNodeDraft({
    nodeId: node.id,
    nodeName: node.name,
    gpuType: node.gpu_type,
    vramTotalGb: node.vram_total_gb,
    sourceLabel: "算力总览在线节点直达"
  });
  void router.push("/recipes");
}

function openPlaygroundWithDeployment(dep: RecipeDeploymentOut): void {
  const action = resolveDeploymentAction(dep);
  draftStore.setPlaygroundDraft({
    model: dep.model_name,
    modality: action.modality,
    deploymentId: dep.id,
    nodeId: dep.node_id,
    sourceLabel: "算力总览快捷入口"
  });
  void router.push({
    path: "/playground",
    query: { tab: action.modality, model: dep.model_name }
  });
}

const expiringRaceAccounts = computed(() => accountItems.value.filter(
  (acc) => acc.expiring_soon_cu > 0 && acc.active_gpu_count === 0 && acc.status === "active" && acc.role !== "storage"
));

function consumeExpiringInRacer(): void {
  const targetAccounts = expiringRaceAccounts.value;
  if (!targetAccounts.length) return;
  const gpuSet = new Set<string>();
  for (const acc of targetAccounts) {
    if (acc.recommended_gpu) gpuSet.add(acc.recommended_gpu);
  }
  const gpuTiers = gpuSet.size > 0 ? Array.from(gpuSet) : ["L4-24GB", "A100-40GB"];
  draftStore.setRacerDraft({
    gpuTiers,
    accountIds: targetAccounts.map((a) => a.id),
    sourceLabel: `总览 14 天内临期算力优先消纳（${targetAccounts.length} 个账号）`
  });
  void router.push("/racer");
}

function openWorkbenchForNode(node: PoolNodeOut): void {
  draftStore.setWorkbenchNodeDraft(node.id);
  void router.push("/workbench");
}
</script>

<template>
  <div class="dashboard">
    <QueryErrorBanner
      v-if="accountsQuery.isError.value && !accountsQuery.data.value"
      title="总览算力数据加载失败"
      :message="accountsQuery.error.value instanceof Error ? accountsQuery.error.value.message : undefined"
      :retrying="isRefreshing"
      @retry="void refreshAll()"
    />

    <div class="dashboard-toolbar flex flex-wrap items-center justify-between gap-x-4 gap-y-1">
      <div class="tools flex flex-wrap items-center text-xs text-nexus-secondary">
        <button
          type="button"
          class="num-tabular"
          title="打开系统环形安全与就绪体检中心"
          @click="ui.openHealthCheck()"
        >
          <svg class="h-5 w-5 shrink-0" viewBox="0 0 24 24" fill="none" stroke-width="3" aria-hidden="true">
            <circle cx="12" cy="12" r="9" stroke="currentColor" opacity=".16" />
            <circle
              v-if="readyScore !== null"
              cx="12" cy="12" r="9" pathLength="100"
              stroke="currentColor" stroke-linecap="round" transform="rotate(-90 12 12)"
              :stroke-dasharray="`${readyScore} 100`"
              :class="readyScore >= 85 ? 'text-teal-600 dark:text-teal-400' : readyScore >= 60 ? 'text-amber-500' : 'text-rose-500'"
            />
          </svg>
          <span>{{ readyScore !== null ? `安全体检 · ${readyScore} 分` : "安全体检 · --" }}</span>
        </button>
        <button type="button" @click="ui.openQuotaCalc(reportedTotalBalance > 0 ? reportedTotalBalance : undefined)">
          <Calculator class="h-4 w-4" />
          算力换算
        </button>
        <button type="button" @click="router.push('/settings?tab=backup')">
          <ArchiveRestore class="h-4 w-4" />
          备份恢复
        </button>
        <button
          v-if="failedLoginsCount > 0"
          type="button"
          class="num-tabular text-rose-700 dark:text-rose-300"
          @click="router.push('/settings?tab=security')"
        >
          <AlertTriangle class="h-4 w-4" />
          {{ failedLoginsCount }} 次失败登录
        </button>
      </div>
      <div class="actions flex flex-wrap items-center gap-2">
        <button type="button" :disabled="isRefreshing" class="nexus-btn-secondary" @click="refreshAll">
          <RefreshCw class="h-4 w-4" :class="{ 'motion-safe:animate-spin': isRefreshing }" />
          刷新
        </button>
        <button
          type="button"
          :disabled="scanOrphansMutation.isPending.value"
          class="nexus-btn-secondary"
          title="跨账号扫描云端游离计费实例"
          @click="scanOrphansMutation.mutate()"
        >
          <Radar class="h-4 w-4" :class="{ 'motion-safe:animate-spin': scanOrphansMutation.isPending.value }" />
          扫游离
        </button>
        <button type="button" class="nexus-btn-primary" @click="router.push('/racer')">
          <Zap class="h-4 w-4" />
          开始抢卡
        </button>
      </div>
    </div>

    <!-- 首装保留上手入口，已有资源的工作区优先展示计费与负载。 -->
    <QuickStartChecklist v-if="isBrandNewWorkspace" />

    <div class="metrics">
      <button
        type="button"
        class="balance nexus-card-hover text-left"
        :aria-busy="accountsQuery.isLoading.value"
        @click="router.push('/accounts')"
      >
        <BalanceOrbit class="balance-orbit" />
        <span class="flex items-center gap-2 text-sm font-medium">
          <Coins class="h-4 w-4" />
          <span>全池剩余计算单元</span>
          <ArrowUpRight class="h-4 w-4" />
        </span>

        <template v-if="accountsQuery.isLoading.value">
          <span class="nexus-skeleton h-10 w-32" />
          <span class="nexus-skeleton h-4 w-3/4" />
        </template>
        <template v-else>
          <span class="flex flex-wrap items-baseline gap-x-2">
            <span class="balance-value tabular-nums">{{ allUnreported ? "待核对" : reportedTotalBalance.toFixed(1) }}</span>
            <span v-if="!allUnreported" class="text-xs">计算单元</span>
          </span>
          <span class="text-xs leading-relaxed">{{ balanceCardSubtitle }}</span>
        </template>
      </button>
      <MetricCard
        :label="allUnreported ? '账本记录燃速' : '实时燃烧速率'"
        :value="burnRate.toFixed(2)"
        unit="计算单元/时"
        :subtitle="allUnreported ? '按当前计费流水汇总，部分账号未公开实时费率' : `${runwayLabel} · 自动对账`"
        :trend="activeBillingCount > 0 ? `${activeBillingCount} 卡计费` : ''"
        :trend-direction="!allUnreported && runwayHours !== null && runwayHours < 6 && burnRate > 0 ? 'down' : 'neutral'"
        tone="amber"
        :loading="accountsQuery.isLoading.value"
      >
        <template #icon><Flame class="h-4 w-4" /></template>
      </MetricCard>

      <MetricCard
        label="今日已耗算力"
        :value="todayConsumed.toFixed(2)"
        unit="计算单元"
        :subtitle="`近 30 天累计 ${formatCu(windowConsumed, 2)}`"
        tone="indigo"
        :loading="ledgerQuery.isLoading.value"
        clickable
        @click="router.push('/ledger')"
      >
        <template #icon><Activity class="h-4 w-4" /></template>
      </MetricCard>

      <MetricCard
        label="在线显卡"
        :value="onlineNodes.length"
        unit="台在线"
        :subtitle="`运行模型 ${runningDeploymentsCount} 个 · 池内共 ${allNodes.length} 台`"
        tone="emerald"
        :loading="nodesQuery.isLoading.value || deploymentsQuery.isLoading.value"
        clickable
        @click="router.push('/gpu-pool')"
      >
        <template #icon><Cpu class="h-4 w-4" /></template>
        <template v-if="fleetVramTotal > 0" #footer>
          <div class="num-tabular mt-2 flex flex-wrap items-center gap-x-2 gap-y-1 text-xs text-nexus-muted">
            <span>总显存水位</span>
            <span
              class="h-1.5 min-w-6 flex-1 overflow-hidden rounded-full bg-nexus-elevated"
              role="progressbar"
              aria-label="总显存水位"
              :aria-valuenow="fleetVramPct"
            >
              <span class="block h-full rounded-full bg-teal-600 dark:bg-teal-400" :style="{ width: `${fleetVramPct}%` }" />
            </span>
            <span>{{ fleetVramUsed.toFixed(1) }} / {{ fleetVramTotal.toFixed(0) }} GB</span>
          </div>
        </template>
      </MetricCard>
    </div>
    <section
      v-if="expiringSoonTotal > 0"
      aria-label="临期算力防浪费预警"
      class="flex flex-col gap-2.5 rounded-2xl border border-amber-500/35 bg-amber-500/10 px-4 py-3 text-xs sm:flex-row sm:items-center sm:justify-between"
    >
      <div class="flex min-w-0 items-center gap-2.5 text-nexus-secondary">
        <Hourglass class="h-4 w-4 shrink-0 text-amber-500" />
        <span class="min-w-0">
          <strong class="text-nexus-text">临期预警 {{ expiringSoonTotal.toFixed(1) }} 计算单元</strong>
          （涉及 {{ expiringAccountsCount }} 个账号），建议优先开启高性价比卡消纳防过期清零
        </span>
      </div>
      <div class="flex shrink-0 flex-wrap items-center gap-2">
        <button type="button" class="nexus-btn-secondary py-1" @click="router.push('/accounts?filter=expiring')">查看批次</button>
        <button
          type="button"
          class="inline-flex items-center gap-1 rounded-xl border border-amber-500/40 bg-amber-500/18 px-3 py-1 font-medium text-amber-800 transition hover:bg-amber-500/25 disabled:cursor-not-allowed disabled:opacity-60 dark:text-amber-200"
          :disabled="!expiringRaceAccounts.length"
          :title="expiringRaceAccounts.length ? undefined : '没有可参与抢卡的空闲临期账号'"
          @click="consumeExpiringInRacer"
        >
          <Zap class="h-3 w-3" />
          去消纳
        </button>
      </div>
    </section>

    <section
      v-if="warningNodes.length > 0"
      aria-label="游离异常节点预警"
      class="flex flex-col gap-2.5 rounded-2xl border border-rose-500/35 bg-rose-500/10 px-4 py-3 text-xs sm:flex-row sm:items-center sm:justify-between"
    >
      <div class="flex min-w-0 items-center gap-2.5 text-nexus-secondary">
        <AlertTriangle class="h-4 w-4 shrink-0 text-rose-500" />
        <span>
          检测到 <strong class="font-mono text-nexus-text">{{ warningNodes.length }}</strong> 台游离或状态异常显卡节点，建议尽快前往显卡池核查释放防漏计费
        </span>
      </div>
      <button type="button" class="nexus-btn-danger shrink-0 py-1" @click="router.push('/gpu-pool')">
        前往处理
      </button>
    </section>

    <div class="activity">
      <section class="nexus-card min-w-0 p-4 sm:p-5">
        <div class="panel-heading">
          <h2><Activity class="size-[18px]" aria-hidden="true" />近 30 天每日算力消耗</h2>
          <button type="button" @click="router.push('/ledger')">
            完整账本 <ArrowRight class="h-4 w-4" />
          </button>
          <p>按世界标准时间（UTC）自然日汇总实际消耗</p>
        </div>
        <div v-if="ledgerQuery.isLoading.value && curvePoints.length === 0" class="space-y-1.5">
          <div class="flex h-5 items-center justify-between">
            <div class="nexus-skeleton h-3.5 w-1/2" />
            <div class="nexus-skeleton h-3.5 w-20" />
          </div>
          <div class="nexus-skeleton h-[176px] w-full rounded-xl" />
          <div class="flex h-[15px] items-center justify-between pl-11">
            <div v-for="i in 5" :key="i" class="nexus-skeleton h-3 w-1/12" />
          </div>
        </div>
        <MiniLineChart
          v-else
          :data="curvePoints"
          :height="176"
          tone="sky"
          unit="计算单元"
          empty-text="近 30 天暂无消耗流水"
        />
      </section>

      <section class="nexus-card flex min-w-0 flex-col p-4 sm:p-5">
        <div class="panel-heading">
          <h2><Boxes class="size-[18px]" aria-hidden="true" />在线模型速览</h2>
          <button type="button" @click="router.push('/deployments')">
            管理模型 <ArrowRight class="h-4 w-4" />
          </button>
          <p class="num-tabular">
            运行中 {{ runningDeploymentsCount }} 个 · 累计部署 {{ totalDeploymentsCount }} 次
          </p>
        </div>

        <div v-if="deploymentsQuery.isLoading.value && allDeployments.length === 0" class="space-y-2.5">
          <div v-for="i in 3" :key="i" class="nexus-skeleton h-14 w-full rounded-xl" />
        </div>

        <div v-else-if="runningDeployments.length === 0" class="empty-models">
          <span class="empty-icon" aria-hidden="true"><Boxes class="h-7 w-7" /></span>
          <h3 class="mt-4 text-sm font-semibold">暂无运行中模型</h3>
          <p class="mt-1 max-w-xs text-xs leading-relaxed text-nexus-muted">
            选择一款配方，部署到在线显卡。
          </p>
          <button type="button" class="nexus-btn-secondary mt-3" @click="router.push('/recipes')">
            去部署模型 <ArrowRight class="h-4 w-4 text-nexus-accent" />
          </button>
        </div>

        <ul v-else class="model-rows divide-y divide-nexus-border" :class="{ single: runningDeployments.length === 1 }">
          <li
            v-for="dep in runningDeployments.slice(0, 4)"
            :key="dep.id"
            class="flex items-center gap-3 py-3 first:pt-1 last:pb-1"
          >
            <span class="model-symbol grid size-10 shrink-0 place-items-center rounded-xl bg-nexus-accent-soft">
              <component :is="resolveDeploymentAction(dep).icon" class="h-4 w-4" :class="resolveDeploymentAction(dep).iconClass" />
            </span>
            <div class="min-w-0 flex-1">
              <div class="model-name truncate text-sm font-semibold" :title="dep.model_name || dep.recipe_name">
                {{ dep.model_name || dep.recipe_name }}
              </div>
              <div
                v-if="runningDeployments.length > 1"
                class="mt-1 truncate text-xs text-nexus-muted"
                :title="`${dep.node_name} · ${formatEngineLabel(dep)} · ${formatShortTime(dep.created_at)}`"
              >
                {{ dep.node_name }} · {{ formatEngineLabel(dep) }} · {{ formatShortTime(dep.created_at) }}
              </div>
            </div>
            <button
              type="button"
              class="service-link"
              @click="openPlaygroundWithDeployment(dep)"
            >
              {{ resolveDeploymentAction(dep).label }} <ArrowUpRight aria-hidden="true" class="size-3.5" />
            </button>
            <dl v-if="runningDeployments.length === 1" class="model-details">
              <div><dt>承载显卡</dt><dd>{{ dep.node_name || "未关联" }}</dd></div>
              <div><dt>推理引擎</dt><dd>{{ formatEngineLabel(dep) }}</dd></div>
              <div><dt>部署时间</dt><dd class="num-tabular">{{ formatShortTime(dep.created_at) }}</dd></div>
            </dl>
          </li>
        </ul>
      </section>
    </div>

    <section class="nexus-card min-w-0 p-4 sm:p-5">
      <div class="panel-heading">
        <h2><Cpu class="size-[18px]" aria-hidden="true" />在线显卡池实时负载</h2>
        <button type="button" @click="router.push('/gpu-pool')">
          全部节点（{{ allNodes.length }}）<ArrowRight class="h-4 w-4" />
        </button>
        <p>
          {{ accountsQuery.data.value?.burn_forecast_text || "集中展示云端协作卡与自有主机实时显存、负载与温度" }}
        </p>
      </div>

      <div v-if="nodesQuery.isLoading.value && allNodes.length === 0" class="nodes">
        <div v-for="i in 2" :key="i" class="space-y-3 p-4">
          <div class="nexus-skeleton h-5 w-1/2" />
          <div class="nexus-skeleton h-3.5 w-3/4" />
          <div class="nexus-skeleton h-2.5 w-full" />
        </div>
      </div>

      <div v-else-if="onlineNodes.length === 0" class="flex flex-wrap items-center gap-4 border-t border-nexus-border py-3">
        <span class="empty-icon" aria-hidden="true"><Server class="h-6 w-6" /></span>
        <div class="min-w-0 flex-1 basis-52">
          <h3 class="text-sm font-semibold">当前暂无在线显卡</h3>
          <p class="mt-1 text-xs leading-relaxed text-nexus-muted">
            接入算力账号后可一键发起多区域并发抢卡，或直接纳管自有安全外壳显卡主机。
          </p>
        </div>
        <div class="flex flex-wrap gap-2">
          <button type="button" class="nexus-btn-primary" @click="router.push('/racer')">去多区域抢卡</button>
          <button type="button" class="nexus-btn-secondary" @click="router.push('/gpu-pool')">前往显卡池</button>
        </div>
      </div>

      <div v-else class="nodes">
        <article
          v-for="node in onlineNodes"
          :key="node.id"
          class="dashboard-node min-w-0 space-y-3 rounded-xl border border-nexus-border p-3 sm:p-4"
        >
          <div class="node-heading">
            <div class="min-w-0">
              <div class="flex items-center gap-2">
                <h3 class="min-w-0 truncate text-sm font-semibold text-nexus-text" :title="node.name">
                  {{ node.name }}
                </h3>
                <StatusBadge
                  :label="nodeStatusMeta(node.status).label"
                  :tone="nodeStatusMeta(node.status).tone"
                  :pulse="nodeStatusMeta(node.status).pulse"
                  dot
                  size="xs"
                />
              </div>
              <div class="mt-1 break-words text-xs leading-relaxed text-nexus-muted">
                {{ formatNodeSubtitle(node) }} · {{ formatCuRate(node.cu_per_hour) }} · 闲置 {{ formatDuration(node.idle_seconds) }}
              </div>
            </div>

            <div class="flex shrink-0 flex-wrap items-center gap-2">
              <button type="button" class="service-link" @click="deployOnNode(node)">
                搭模型
              </button>
              <button type="button" class="nexus-btn-secondary" @click="openWorkbenchForNode(node)">
                <Terminal class="h-4 w-4" />
                工作台
              </button>
            </div>
          </div>
          <GpuTelemetryBar
            compact
            :vram-used-gb="node.vram_used_gb"
            :vram-total-gb="node.vram_total_gb"
            :vram-percent="node.vram_percent"
            :gpu-util-percent="node.gpu_util_percent"
            :temperature-c="node.gpu_temperature_c"
            :source-label="node.keep_alive_enabled ? `保活 #${node.keep_alive_count}` : '节点快照'"
            :live="node.status === 'running'"
          />
        </article>
      </div>
    </section>

    <QuickStartChecklist v-if="!isBrandNewWorkspace" />
  </div>
</template>

<style scoped>
.dashboard {
  container: dashboard / inline-size;
  display: grid;
  grid-template-columns: minmax(0, 1fr);
  gap: var(--nexus-section-gap);
}

.dashboard-toolbar { row-gap: .65rem; }
.tools {
  gap: 0 .35rem;
  padding: 2px;
  border-radius: 12px;
  border: 1px solid var(--nexus-border);
  background: rgb(var(--nexus-surface-rgb) / .76);
}
.tools button { padding-inline: .55rem; border-radius: 9px; font-size: var(--nexus-label-size); }
.tools button:hover { background: var(--nexus-accent-soft); }
.tools :deep(svg) { flex: none; }
.panel-heading h2 > svg { color: var(--nexus-accent); flex: none; }
.model-rows { min-width: 0; }
.model-rows.single {
  flex: 1;
  display: flex;
  flex-direction: column;
  border-radius: 13px;
  border: 1px solid var(--nexus-border);
  background: linear-gradient(118deg, rgb(var(--nexus-accent-rgb) / .035), transparent 82%);
}
.model-rows.single li { flex: 1; flex-wrap: wrap; align-content: center; padding: clamp(14px, 1.4vw, 22px); }
.single .model-name { white-space: normal; overflow-wrap: anywhere; line-height: 1.45; font-size: calc(.975rem * var(--nexus-font-scale)); }
.single .model-symbol { background: var(--nexus-surface); border: 1px solid var(--nexus-border); box-shadow: var(--nexus-shadow-control); }
.model-details {
  width: 100%;
  display: grid;
  gap: .6rem;
  padding-top: 1rem;
  border-top: 1px solid var(--nexus-border);
  font-size: var(--nexus-label-size);
}
.model-details div { display: flex; justify-content: space-between; gap: 14px; }
.model-details dt { color: var(--nexus-muted); flex: none; }
.model-details dd { color: var(--nexus-secondary); font-weight: 550; overflow-wrap: anywhere; text-align: right; }
.dashboard-node { background: rgb(var(--nexus-elevated-rgb) / .26); }
.dashboard-node [data-testid="gpu-telemetry-bar"] { background: var(--nexus-surface); }
@container dashboard (min-width: 58rem) {
  .dashboard-node:only-child { display: grid; align-items: center; grid-template-columns: minmax(0, 1fr) minmax(0, .95fr); gap: 16px; }
  .dashboard-node:only-child > :last-child { margin-top: 0; }
}
@media (prefers-reduced-motion: no-preference) {
  .metrics > * { animation: nexus-page-enter .32s var(--nexus-ease) backwards; }
  .metrics > :nth-child(2) { animation-delay: 60ms; }
  .metrics > :nth-child(3) { animation-delay: 120ms; }
  .metrics > :nth-child(4) { animation-delay: 180ms; }
}
.tools button {
  display: inline-flex;
  align-items: center;
  gap: .4rem;
  min-height: 2.25rem;
  font-weight: 500;
}
.tools button:hover { color: var(--nexus-accent); }

.metrics, .activity, .nodes {
  display: grid;
  gap: var(--nexus-section-gap);
  grid-template-columns: minmax(0, 1fr);
}
.metrics > * { min-width: 0; }
.nodes { grid-template-columns: repeat(auto-fit, minmax(min(100%, 28rem), 1fr)); }
.nodes article { container-type: inline-size; }
.node-heading {
  display: flex;
  flex-direction: column;
  gap: .75rem;
}
@container (min-width: 26rem) {
  .node-heading { flex-direction: row; align-items: center; justify-content: space-between; }
}

/* 星轨只在右半边显现，数字区保留稳定的深蓝底色。 */
.balance {
  --orbit-base: #0b2354;
  --orbit-blue: #114db7;
  --orbit-label: #dfedff;
  --orbit-value: #fff;
  --nexus-skeleton-base: rgb(255 255 255 / .14);
  position: relative;
  isolation: isolate;
  display: flex;
  flex-direction: column;
  justify-content: space-between;
  align-items: flex-start;
  gap: .75rem;
  overflow: hidden;
  min-height: 9.5rem;
  padding: 1.25rem;
  color: var(--orbit-label);
  background: radial-gradient(ellipse 74% 105% at 95% 20%, rgb(29 130 255 / .55), transparent), linear-gradient(118deg, var(--orbit-base), var(--orbit-blue));
  border-color: rgb(117 176 255 / .23);
  box-shadow: var(--nexus-shadow-card);
}
.balance-orbit {
  position: absolute;
  z-index: -1;
  inset: 0;
  width: 100%;
  height: 100%;
  pointer-events: none;
  mask-image: linear-gradient(90deg, transparent 37%, #000 83%),
              linear-gradient(0deg, transparent 2%, #000 40%);
  mask-composite: intersect;
}
.balance-value {
  color: var(--orbit-value);
  font: 600 calc(2.55rem * var(--nexus-font-scale))/1.12 var(--nexus-display);
  font-variant-numeric: tabular-nums;
  letter-spacing: -.025em;
  overflow-wrap: anywhere;
}

.panel-heading {
  display: grid;
  grid-template-columns: minmax(0, 1fr) auto;
  align-items: center;
  gap: .25rem .5rem;
  margin-bottom: 1rem;
}
.panel-heading h2 {
  display: inline-flex;
  align-items: center;
  gap: 9px;
  font-size: var(--nexus-heading-size);
  font-weight: 650;
}
.panel-heading p {
  grid-column: 1 / -1;
  color: var(--nexus-muted);
  font-size: calc(.75rem * var(--nexus-font-scale));
  line-height: 1.6;
}
.panel-heading button, .service-link {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: .25rem;
  font-size: calc(.8125rem * var(--nexus-font-scale));
  font-weight: 500;
  color: var(--nexus-accent);
}
.panel-heading button {
  min-height: 2.5rem;
  margin-block: -.5rem;
}
.panel-heading button:hover { text-decoration: underline; text-underline-offset: 4px; }
.service-link {
  min-height: 2.25rem;
  padding: .375rem .75rem;
  border-radius: .5rem;
  background: var(--nexus-accent-soft);
  white-space: nowrap;
}
.service-link:hover { box-shadow: inset 0 0 0 1px var(--nexus-accent); }
.empty-models {
  display: flex;
  flex: 1;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  text-align: center;
  padding: .75rem .5rem;
  background:
    radial-gradient(circle, var(--nexus-grid-dot) 1px, transparent 1px) center / 14px 14px;
}
.empty-icon {
  display: grid;
  place-items: center;
  width: 3rem;
  height: 3rem;
  border-radius: .875rem;
  background: var(--nexus-accent-soft);
  color: var(--nexus-accent);
}

@container dashboard (min-width: 21rem) {
  .metrics { grid-template-columns: repeat(2, minmax(0, 1fr)); }
}
@container dashboard (max-width: 36rem) {
  .metrics { gap: .625rem; }
  .metrics > :first-child, .metrics > :last-child { grid-column: 1 / -1; }
  .actions { width: 100%; }
  .actions button { flex: 1 0 auto; padding-inline: .625rem; }
  .tools { gap: 0; width: 100%; justify-content: space-around; }
  .tools button { padding-inline: .3rem; font-size: calc(.75rem * var(--nexus-font-scale)); }
  .dashboard button { min-height: 2.75rem; }
  .dashboard .balance { min-height: 9rem; }
}
@container dashboard (min-width: 52rem) {
  .activity { grid-template-columns: minmax(0, 7fr) minmax(0, 5fr); }
}
@container dashboard (min-width: 58rem) {
  .metrics { grid-template-columns: minmax(0, 1.44fr) minmax(0, 1.12fr) minmax(0, 1fr) minmax(0, 1.1fr); }
}
@media (prefers-reduced-motion: no-preference) {
  .balance-orbit { transition: transform .32s ease-out; }
  .balance:hover .balance-orbit { transform: scale(1.04); }
}
</style>
