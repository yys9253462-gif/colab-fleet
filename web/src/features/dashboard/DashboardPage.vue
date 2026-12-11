<script setup lang="ts">
// 算力总览驾驶舱：顶部快捷诊断条、按需风险防浪费横幅、4 格 KPI 置顶、30 天渐变曲线、在线模型/显卡池（手机零溢出）与折叠新手引导
import { computed } from "vue";
import { useRouter } from "vue-router";
import { useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import {
  Activity,
  AlertTriangle,
  ArchiveRestore,
  Calculator,
  ClipboardCheck,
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
  Terminal,
  Volume2,
  Zap
} from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import EmptyState from "@/shared/components/EmptyState.vue";
import GpuTelemetryBar from "@/shared/components/GpuTelemetryBar.vue";
import MetricCard from "@/shared/components/MetricCard.vue";
import MiniLineChart, { type ChartDataPoint } from "@/shared/components/MiniLineChart.vue";
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
import StatusBadge, { type StatusTone } from "@/shared/components/StatusBadge.vue";
import { useDraftStore, type PlaygroundModality } from "@/shared/stores/draftStore";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatCu, formatCuRate, formatDuration, formatShortTime } from "@/shared/utils/format";
import QuickStartChecklist from "@/features/onboarding/QuickStartChecklist.vue";
import type { PreflightReport } from "@/features/onboarding/HealthCheckModal.vue";

type AccountListSummary = components["schemas"]["AccountListSummary"];
type LedgerSummaryOut = components["schemas"]["LedgerSummaryOut"];
type ListNodesOutputBody = components["schemas"]["ListNodesOutputBody"];
type DeploymentListResponse = components["schemas"]["DeploymentListResponse"];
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
  queryKey: ["recipe-deployments"],
  queryFn: () => apiFetch<DeploymentListResponse>("/api/recipes/deployments"),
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
  <div class="space-y-5">
    <QueryErrorBanner
      v-if="accountsQuery.isError.value && !accountsQuery.data.value"
      title="总览算力数据加载失败"
      :message="accountsQuery.error.value instanceof Error ? accountsQuery.error.value.message : undefined"
      :retrying="isRefreshing"
      @retry="void refreshAll()"
    />

    <!-- 1. 顶部诊断工具胶囊条 + 核心行动栏（合并安全体检与评分，1024px 稳稳单行齐平） -->
    <div class="flex flex-wrap items-center justify-between gap-2.5">
      <div class="flex flex-wrap items-center gap-1.5">
        <button
          type="button"
          class="inline-flex h-8 min-w-[124px] items-center justify-center gap-1.5 rounded-xl border border-nexus-border bg-nexus-surface px-2.5 text-xs font-medium text-nexus-secondary transition hover:border-nexus-border-strong hover:text-nexus-text"
          title="打开系统环形安全与就绪体检中心"
          @click="ui.openHealthCheck()"
        >
          <ClipboardCheck
            class="h-3.5 w-3.5 shrink-0"
            :class="
              readyScore === null
                ? 'text-emerald-500'
                : readyScore >= 85
                  ? 'text-emerald-500'
                  : readyScore >= 60
                    ? 'text-amber-500'
                    : 'text-rose-500'
            "
          />
          <span class="num-tabular whitespace-nowrap">
            {{ readyScore !== null ? `安全体检 · ${readyScore} 分` : "安全体检 · --" }}
          </span>
        </button>

        <button
          type="button"
          class="inline-flex h-8 items-center gap-1.5 rounded-xl border border-nexus-border bg-nexus-surface px-2.5 text-xs font-medium text-nexus-secondary transition hover:border-nexus-border-strong hover:text-nexus-text"
          @click="ui.openQuotaCalc(reportedTotalBalance > 0 ? reportedTotalBalance : undefined)"
        >
          <Calculator class="h-3.5 w-3.5 text-amber-500" />
          <span class="whitespace-nowrap">算力换算</span>
        </button>

        <button
          type="button"
          class="hidden h-8 items-center gap-1.5 rounded-xl border border-nexus-border bg-nexus-surface px-2.5 text-xs font-medium text-nexus-secondary transition hover:border-nexus-border-strong hover:text-nexus-text sm:inline-flex"
          @click="router.push('/settings?tab=backup')"
        >
          <ArchiveRestore class="h-3.5 w-3.5 text-indigo-500" />
          <span class="whitespace-nowrap">备份恢复</span>
        </button>

        <button
          v-if="failedLoginsCount > 0"
          type="button"
          class="inline-flex h-8 items-center gap-1.5 rounded-xl border border-rose-500/35 bg-rose-500/10 px-2.5 text-xs font-medium text-rose-600 transition hover:bg-rose-500/18 dark:text-rose-300"
          @click="router.push('/settings?tab=security')"
        >
          <AlertTriangle class="h-3.5 w-3.5" />
          <span class="num-tabular whitespace-nowrap">{{ failedLoginsCount }} 次失败登录</span>
        </button>
      </div>

      <div class="flex flex-wrap items-center gap-2">
        <button type="button" :disabled="isRefreshing" class="nexus-btn-secondary h-8 py-0" @click="refreshAll">
          <RefreshCw class="h-3.5 w-3.5" :class="isRefreshing ? 'animate-spin text-sky-500' : ''" />
          刷新
        </button>
        <button
          type="button"
          :disabled="scanOrphansMutation.isPending.value"
          class="nexus-btn-secondary h-8 py-0"
          title="跨账号扫描云端游离计费实例"
          @click="scanOrphansMutation.mutate()"
        >
          <Radar class="h-3.5 w-3.5 text-sky-500" :class="scanOrphansMutation.isPending.value ? 'animate-spin' : ''" />
          扫游离
        </button>
        <button type="button" class="nexus-btn-primary h-8 py-0" @click="router.push('/racer')">
          <Zap class="h-3.5 w-3.5" />
          开始抢卡
        </button>
      </div>
    </div>

    <!-- 2. 全新空库初见置顶引导（0 账号 0 节点时首屏第一眼即见四步路线图，有数据后自动退居底部） -->
    <QuickStartChecklist v-if="isBrandNewWorkspace" />

    <!-- 3. 核心 4 格高浮雕 KPI 指标卡置顶（固定在晚到预警条上方，彻底消除冷启首屏 74px 下砸抖动） -->
    <div class="grid gap-4 sm:grid-cols-2 xl:grid-cols-4">
      <MetricCard
        label="全池剩余计算单元"
        :value="allUnreported ? '待核对' : reportedTotalBalance.toFixed(1)"
        :unit="allUnreported ? undefined : '计算单元'"
        :subtitle="balanceCardSubtitle"
        tone="sky"
        :loading="accountsQuery.isLoading.value"
        clickable
        @click="router.push('/accounts')"
      >
        <template #icon><Coins class="h-4 w-4" /></template>
      </MetricCard>

      <MetricCard
        :label="allUnreported ? '账本记录燃速' : '实时燃烧速率'"
        :value="burnRate.toFixed(2)"
        unit="计算单元/时"
        :subtitle="allUnreported ? '按当前计费流水汇总，部分账号未公开实时费率' : `${runwayLabel} · 官方费率自动对账`"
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
          <div class="mt-2 space-y-1">
            <div class="flex items-center justify-between font-mono text-[10px] text-nexus-muted num-tabular">
              <span>总显存水位</span>
              <span>{{ fleetVramUsed.toFixed(1) }} / {{ fleetVramTotal.toFixed(0) }} GB</span>
            </div>
            <div class="h-1.5 w-full overflow-hidden rounded-full bg-nexus-elevated">
              <div
                class="h-full rounded-full bg-gradient-to-r from-sky-500 to-indigo-500 transition-all duration-300"
                :style="{ width: `${fleetVramPct}%` }"
              />
            </div>
          </div>
        </template>
      </MetricCard>
    </div>

    <!-- 3.5 按需风险预警条（置于 4 格核心 KPI 卡下方，避免异步数据返回下砸首屏指标卡） -->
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

    <!-- 4. 近 30 天渐变曲线 + 在线模型速览 -->
    <div class="grid gap-5 xl:grid-cols-12">
      <section class="nexus-card min-w-0 p-5 xl:col-span-7">
        <div class="mb-3 flex items-center justify-between gap-2">
          <div>
            <h2 class="text-sm font-semibold text-nexus-text">近 30 天每日算力消耗</h2>
            <p class="mt-0.5 text-xs text-nexus-muted">按世界标准时间（UTC）自然日自动对账真实实扣，悬停或按 ←/→ 查看逐日分钟数</p>
          </div>
          <button
            type="button"
            class="shrink-0 text-xs font-medium text-sky-600 hover:underline dark:text-sky-400"
            @click="router.push('/ledger')"
          >
            完整账本 →
          </button>
        </div>
        <div v-if="ledgerQuery.isLoading.value && curvePoints.length === 0" class="space-y-1.5">
          <div class="flex h-5 items-center justify-between">
            <div class="nexus-skeleton h-3.5 w-44" />
            <div class="nexus-skeleton h-3.5 w-20" />
          </div>
          <div class="nexus-skeleton h-[176px] w-full rounded-xl" />
          <div class="flex h-[15px] items-center justify-between pl-11">
            <div v-for="i in 5" :key="i" class="nexus-skeleton h-3 w-10" />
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

      <section class="nexus-card min-w-0 p-5 xl:col-span-5">
        <div class="mb-3 flex items-center justify-between gap-2">
          <div>
            <h2 class="text-sm font-semibold text-nexus-text">在线模型速览</h2>
            <p class="mt-0.5 text-xs text-nexus-muted">
              运行中 {{ runningDeploymentsCount }} 个 · 累计部署 {{ totalDeploymentsCount }} 次
            </p>
          </div>
          <button
            type="button"
            class="shrink-0 text-xs font-medium text-sky-600 hover:underline dark:text-sky-400"
            @click="router.push('/deployments')"
          >
            管理模型 →
          </button>
        </div>

        <div v-if="deploymentsQuery.isLoading.value && allDeployments.length === 0" class="space-y-2.5">
          <div v-for="i in 3" :key="i" class="nexus-skeleton h-14 w-full rounded-xl" />
        </div>

        <EmptyState
          v-else-if="runningDeployments.length === 0"
          compact
          illustration="models"
          title="暂无运行中模型"
          description="前往模型配方广场挑选任意内置模型一键部署到在线显卡。"
          primary-label="去部署模型"
          @primary="router.push('/recipes')"
        />

        <div v-else class="space-y-2.5">
          <div
            v-for="dep in runningDeployments.slice(0, 4)"
            :key="dep.id"
            class="flex items-center justify-between gap-3 rounded-xl border border-nexus-border bg-nexus-elevated/75 p-3"
          >
            <div class="min-w-0 flex-1">
              <div class="flex items-center gap-2">
                <component
                  :is="resolveDeploymentAction(dep).icon"
                  class="h-3.5 w-3.5 shrink-0"
                  :class="resolveDeploymentAction(dep).iconClass"
                />
                <span
                  class="truncate text-xs font-semibold text-nexus-text"
                  :title="dep.model_name || dep.recipe_name"
                >
                  {{ dep.model_name || dep.recipe_name }}
                </span>
              </div>
              <div
                class="mt-1 truncate text-[11px] text-nexus-muted"
                :title="`${dep.node_name} · ${formatEngineLabel(dep)} · ${formatShortTime(dep.created_at)}`"
              >
                {{ dep.node_name }} · {{ formatEngineLabel(dep) }} · {{ formatShortTime(dep.created_at) }}
              </div>
            </div>
            <button
              type="button"
              class="shrink-0 whitespace-nowrap rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 text-[11px] font-medium text-blue-600 transition hover:border-blue-500/40 dark:text-blue-400"
              @click="openPlaygroundWithDeployment(dep)"
            >
              {{ resolveDeploymentAction(dep).label }}
            </button>
          </div>
        </div>
      </section>
    </div>

    <!-- 5. 在线显卡池实时负载（手机 390px 响应式竖排换行，长节点名永不挤落状态徽章） -->
    <section class="nexus-card p-5">
      <div class="mb-4 flex flex-wrap items-center justify-between gap-2">
        <div class="min-w-0">
          <h2 class="text-sm font-semibold text-nexus-text">在线显卡池实时负载</h2>
          <p class="mt-0.5 text-xs text-nexus-muted">
            {{ accountsQuery.data.value?.burn_forecast_text || "集中展示云端协作卡与自有主机实时显存、负载与温度" }}
          </p>
        </div>
        <button
          type="button"
          class="shrink-0 text-xs font-medium text-sky-600 hover:underline dark:text-sky-400"
          @click="router.push('/gpu-pool')"
        >
          全部节点（{{ allNodes.length }}）
        </button>
      </div>

      <div v-if="nodesQuery.isLoading.value && allNodes.length === 0" class="grid gap-3.5 lg:grid-cols-2">
        <div v-for="i in 2" :key="i" class="nexus-card space-y-3 p-4">
          <div class="nexus-skeleton h-5 w-44" />
          <div class="nexus-skeleton h-3.5 w-64" />
          <div class="nexus-skeleton h-2.5 w-full" />
        </div>
      </div>

      <EmptyState
        v-else-if="onlineNodes.length === 0"
        compact
        illustration="nodes"
        title="当前暂无在线显卡"
        description="接入算力账号后可一键发起多区域并发抢卡，或直接纳管自有安全外壳显卡主机。"
        primary-label="去多区域抢卡"
        secondary-label="前往显卡池"
        @primary="router.push('/racer')"
        @secondary="router.push('/gpu-pool')"
      />

      <div v-else class="grid gap-3.5 lg:grid-cols-2">
        <div
          v-for="node in onlineNodes"
          :key="node.id"
          class="nexus-card-hover min-w-0 space-y-3 overflow-hidden p-4"
        >
          <div class="flex flex-col gap-2.5 sm:flex-row sm:items-start sm:justify-between">
            <div class="min-w-0 flex-1">
              <div class="flex items-center gap-2">
                <span class="min-w-0 truncate text-sm font-semibold text-nexus-text" :title="node.name">
                  {{ node.name }}
                </span>
                <StatusBadge
                  :label="nodeStatusMeta(node.status).label"
                  :tone="nodeStatusMeta(node.status).tone"
                  :pulse="nodeStatusMeta(node.status).pulse"
                  dot
                  size="xs"
                />
              </div>
              <div
                class="mt-1 truncate text-xs text-nexus-muted"
                :title="`${formatNodeSubtitle(node)} · ${formatCuRate(node.cu_per_hour)} · 闲置 ${formatDuration(node.idle_seconds)}`"
              >
                {{ formatNodeSubtitle(node) }} · {{ formatCuRate(node.cu_per_hour) }} · 闲置 {{ formatDuration(node.idle_seconds) }}
              </div>
            </div>

            <div class="flex shrink-0 flex-wrap items-center gap-1.5">
              <button
                type="button"
                class="rounded-lg border border-sky-500/35 bg-sky-500/12 px-2.5 py-1 text-[11px] font-medium text-sky-700 transition hover:bg-sky-500/20 dark:text-sky-300"
                @click="deployOnNode(node)"
              >
                搭模型
              </button>
              <button
                type="button"
                class="inline-flex items-center gap-1 rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 text-[11px] text-nexus-secondary transition hover:border-sky-500/40 hover:text-nexus-text"
                @click="openWorkbenchForNode(node)"
              >
                <Terminal class="h-3 w-3" />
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
        </div>
      </div>
    </section>

    <!-- 6. 四步新手引导折叠卡片（老用户置于核心看板之后，不抢占首屏 KPI 视野） -->
    <QuickStartChecklist v-if="!isBrandNewWorkspace" />
  </div>
</template>
