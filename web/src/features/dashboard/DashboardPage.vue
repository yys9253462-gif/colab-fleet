<script setup lang="ts">
import { formatDeploymentNode, formatNodeLabel, maskAccountAlias } from "@/shared/utils/format";
import { deploymentListQuery } from "@/shared/api/deploymentList";
// 账户余额、计费、消耗与运行资源共用当前工作区的查询快照。
import { computed, ref } from "vue";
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
  ChartColumn,
  ChartLine,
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
  Rocket,
  Server,
  Terminal,
  Volume2,
  Zap
} from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import GpuTelemetryBar from "@/shared/components/GpuTelemetryBar.vue";
import DashboardMetric from "./DashboardMetric.vue";
import GpuIllustration from "@/features/accounts/GpuIllustration.vue";
import { isFreeZeroCuT4Node, needsReleaseCheck } from "@/features/accounts/nodeRelease";
import { missingCloudReadings } from "@/features/accounts/remoteNode";
import MiniLineChart, { type ChartDataPoint } from "@/shared/components/MiniLineChart.vue";
import ConfirmActionModal from "@/shared/components/ConfirmActionModal.vue";
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
import StatusBadge, { type StatusTone } from "@/shared/components/StatusBadge.vue";
import { isExclusivelyLocked } from "@/features/recipes/nodeSource";
import { useDraftStore, type PlaygroundModality } from "@/shared/stores/draftStore";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatCu, formatCuRate, formatDuration, formatRunwayHoursText, formatShortTime } from "@/shared/utils/format";
import { normalizePreflightScore, resolvePreflightGrade } from "@/shared/utils/preflightGrade";
import QuickStartChecklist from "@/features/onboarding/QuickStartChecklist.vue";
import type { PreflightReport } from "@/features/onboarding/HealthCheckModal.vue";

import { resolvePoolBalanceCoverage } from "@/features/ledger/ledgerRecords";
import type { LedgerSummaryWithEstimate } from "@/features/ledger/ledgerRecords";

type AccountListSummary = components["schemas"]["AccountListSummary"];
type LedgerSummaryOut = LedgerSummaryWithEstimate;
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
  queryFn: ({ signal }) => apiFetch<AccountListSummary>("/api/accounts", { signal }),
  refetchInterval: 20_000
});

const ledgerQuery = useQuery({
  queryKey: ["ledger-summary-30d"],
  queryFn: ({ signal }) => apiFetch<LedgerSummaryOut>("/api/ledger/summary?days=30", { signal }),
  refetchInterval: 30_000
});

const nodesQuery = useQuery({
  queryKey: ["pool-nodes"],
  queryFn: ({ signal }) => apiFetch<ListNodesOutputBody>("/api/pool/nodes", { signal }),
  refetchInterval: 15_000
});

const deploymentsQuery = useQuery({
  ...deploymentListQuery({ status: "active" }),
  refetchInterval: 20_000
});

const preflightQuery = useQuery({
  queryKey: ["system-preflight"],
  queryFn: ({ signal }) => apiFetch<PreflightReport>("/api/system/preflight", { signal }),
  staleTime: 60_000
});

const scanOrphansMutation = useMutation({
  mutationFn: () => apiFetch<OrphanScanResult>("/api/pool/scan-orphans", { method: "POST" }),
  onSuccess: (res) => {
    const errorCount = res.errors?.length ?? 0;
    const warningCount = res.warnings?.length ?? 0;
    const busyCount = res.busy_accounts ?? 0;
    const tone = errorCount > 0 ? "error" : busyCount > 0 || warningCount > 0 || res.orphans_found > 0 ? "info" : "success";
    const title = errorCount > 0
      ? "游离卡巡检存在错误"
      : warningCount > 0
      ? "游离卡巡检存在待人工核对警告"
      : busyCount > 0
      ? "部分账号暂缓巡检"
      : `游离卡巡检完成（检查 ${res.scanned_accounts} 个账号）`;
    const parts: string[] = [];
    if (res.orphans_found > 0) parts.push(`发现 ${res.orphans_found} 台游离实例，建议前往显卡池核查释放`);
    if (busyCount > 0) parts.push(`${busyCount} 个账号正在抢卡复核，请稍后重试`);
    if (warningCount > 0) parts.push(`另有 ${warningCount} 条未知显卡型号或人工核对警告，请前往显卡池查看`);
    if (errorCount > 0) parts.push(`共 ${errorCount} 条扫描异常，请前往显卡池查看明细`);
    const detail = parts.length > 0 ? parts.join("；") : "未发现游离计费实例";
    ui.notify(tone, title, detail);
    void queryClient.invalidateQueries({ queryKey: ["pool-nodes"] });
    void queryClient.invalidateQueries({ queryKey: ["accounts-summary"] });
  },
  onError: (err) => {
    if (err?.name === "AbortError") return;
    ui.notify("error", "扫描游离卡失败", err instanceof Error ? err.message : "请稍后重试");
  }
});

const summaryError = computed(() => {
  const errors = [accountsQuery, nodesQuery, ledgerQuery, deploymentsQuery]
    .map((query, index) => query.isError.value ? ["账号", "显卡池", "账本", "部署"][index] : "")
    .filter(Boolean);
  return errors.length ? errors.join("、") + "数据未能加载，请重试" : "";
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

const DISABLED_ACCOUNT_STATUSES = new Set(["frozen", "paused", "disabled", "expired"]);
const accountItems = computed(() => accountsQuery.data.value?.items ?? []);
// 与全局顶栏及后端 total_cu_balance 口径保持一致：仅考察非存储且非停用的算力/存算一体账号判定全池未公开
const activeBalanceAccounts = computed(() =>
  accountItems.value.filter(
    (acc) => acc.role !== "storage" && !DISABLED_ACCOUNT_STATUSES.has((acc.status || "").toLowerCase())
  )
);
const unreportedBalanceCount = computed(
  () => activeBalanceAccounts.value.filter((acc) => acc.cu_balance_reported === false).length
);
const reportedBalanceCount = computed(
  () => activeBalanceAccounts.value.filter((acc) => acc.cu_balance_reported !== false).length
);

const reportedTotalBalance = computed(() => accountsQuery.data.value?.total_cu_balance ?? 0);

const isSimulationMode = computed(() => accountsQuery.data.value?.mode === "simulation");
const usableBalance = computed(() => accountsQuery.data.value?.usable_cu_balance ?? 0);

const coverageSummary = computed(() => {
  const ledgerVal = ledgerQuery.data.value as
    | Partial<Pick<AccountListSummary, "balance_partial" | "known_balance_accounts" | "unknown_balance_accounts">>
    | undefined;
  if (
    ledgerVal &&
    (typeof ledgerVal.known_balance_accounts === "number" ||
      typeof ledgerVal.unknown_balance_accounts === "number" ||
      typeof ledgerVal.balance_partial === "boolean")
  ) {
    return ledgerQuery.data.value;
  }
  const accVal = accountsQuery.data.value as
    | Partial<Pick<AccountListSummary, "balance_partial" | "known_balance_accounts" | "unknown_balance_accounts">>
    | undefined;
  if (
    accVal &&
    (typeof accVal.known_balance_accounts === "number" ||
      typeof accVal.unknown_balance_accounts === "number" ||
      typeof accVal.balance_partial === "boolean")
  ) {
    return accVal;
  }
  return ledgerQuery.data.value;
});

const poolBalanceCoverage = computed(() => {
  const input = {
    mode: isSimulationMode.value ? "simulation" : "live",
    summary: coverageSummary.value,
    accounts: accountItems.value,
    accountsLoaded: accountsQuery.isSuccess?.value ?? accountsQuery.data.value !== undefined,
    accountsError: accountsQuery.isError?.value ?? false,
    knownRemainingCu: reportedTotalBalance.value
  };
  if (typeof resolvePoolBalanceCoverage === "function") {
    return resolvePoolBalanceCoverage(input);
  }
  const allUnknown = !isSimulationMode.value && activeBalanceAccounts.value.length > 0 && unreportedBalanceCount.value === activeBalanceAccounts.value.length;
  const isPartial = !isSimulationMode.value && !allUnknown && unreportedBalanceCount.value > 0;
  return {
    state: isSimulationMode.value ? "simulation" : allUnknown ? "all_unknown" : isPartial ? "partial" : "complete",
    cardTitle: isPartial ? "已知余额合计" : "全池剩余计算单元",
    isPartial,
    allUnknown,
    knownCount: reportedBalanceCount.value,
    unknownCount: unreportedBalanceCount.value,
    maskLabel: "未公开",
    coverageNote: ""
  };
});

const allUnreported = computed(
  () =>
    !isSimulationMode.value &&
    ((activeBalanceAccounts.value.length > 0 && unreportedBalanceCount.value === activeBalanceAccounts.value.length) ||
      poolBalanceCoverage.value.allUnknown)
);
const hasUnreportedWithZeroUsable = computed(
  () => !allUnreported.value && (unreportedBalanceCount.value > 0 || poolBalanceCoverage.value.isPartial) && usableBalance.value <= 0
);
const balanceCardLabel = computed(() =>
  isSimulationMode.value
    ? "全池剩余计算单元"
    : allUnreported.value
    ? "全池剩余计算单元"
    : poolBalanceCoverage.value.isPartial
    ? "已知余额合计"
    : "全池剩余计算单元"
);

const balanceCardSubtitle = computed(() => {
  const totalAcc = accountsQuery.data.value?.total ?? accountItems.value.length;
  if (allUnreported.value) {
    const cnt = unreportedBalanceCount.value || poolBalanceCoverage.value.unknownCount;
    return `${cnt} 个活跃算力账号余额未公开，请在官方控制台核对`;
  }
  if (unreportedBalanceCount.value > 0 || poolBalanceCoverage.value.isPartial) {
    const knownCnt = unreportedBalanceCount.value > 0 ? reportedBalanceCount.value : poolBalanceCoverage.value.knownCount;
    const unknownCnt = unreportedBalanceCount.value > 0 ? unreportedBalanceCount.value : poolBalanceCoverage.value.unknownCount;
    const zeroHint = reportedTotalBalance.value <= 1e-9 ? "，不代表全池余额耗尽" : "";
    return `${knownCnt} 个账号已公开余额 · 另有 ${unknownCnt} 个未公开（非完整全池总额${zeroHint}）`;
  }
  return `可调度 ${formatCu(usableBalance.value, 1)} · 托管 ${totalAcc} 个账号`;
});

const burnRate = computed(() => accountsQuery.data.value?.total_burn_rate_cu_per_hour ?? 0);
const activeBillingCount = computed(() => accountsQuery.data.value?.active_billing_nodes_count ?? 0);
const runwayHours = computed(() => {
  if (isSimulationMode.value) return null;
  const data = accountsQuery.data.value;
  return data?.min_active_account_runway_hours ?? data?.pool_runway_hours_at_current_burn ?? null;
});
const activePoolRunwayHours = computed(() => {
  if (isSimulationMode.value) return null;
  const val = accountsQuery.data.value?.active_pool_runway_hours;
  return typeof val === "number" && Number.isFinite(val) ? val : null;
});
const idleStandbyCuBalance = computed(() => {
  const val = accountsQuery.data.value?.idle_standby_cu_balance;
  return typeof val === "number" && Number.isFinite(val) && val > 0 ? val : 0;
});
const runwayLabel = computed(() => {
  if (isSimulationMode.value) {
    return burnRate.value > 0
      ? "演练模式计量，不按真实余额折算续航"
      : "演练模式 · 当前零消耗";
  }
  if (burnRate.value <= 0) return "当前零消耗";
  if (hasUnreportedWithZeroUsable.value) return "含未公开余额账号，待核对";
  if (runwayHours.value === null || !Number.isFinite(runwayHours.value)) return "待估算";
  if (runwayHours.value <= 0) return "余额已耗尽";
  const parts = [`最快断卡 ${formatRunwayHoursText(runwayHours.value)}`];
  if (activePoolRunwayHours.value !== null) {
    parts.push(`在跑账号池可续 ${formatRunwayHoursText(activePoolRunwayHours.value)}`);
  }
  if (idleStandbyCuBalance.value > 0) {
    parts.push(`闲置备用 ${formatCu(idleStandbyCuBalance.value, 1)}`);
  }
  return parts.join(" · ");
});
const burnWarning = computed(
  () =>
    !isSimulationMode.value &&
    !allUnreported.value &&
    !hasUnreportedWithZeroUsable.value &&
    runwayHours.value !== null &&
    runwayHours.value < 6 &&
    burnRate.value > 0
);
const fleetPanelSubtitle = computed(() => {
  if (isSimulationMode.value) {
    return burnRate.value > 0
      ? `仿真演练当前 ${activeBillingCount.value} 台计费卡运行中（速率 ${burnRate.value.toFixed(2)} 计算单元/时），不消耗真实余额`
      : "仿真演练显卡池实时负载，不消耗真实云端算力额度";
  }
  if (hasUnreportedWithZeroUsable.value && burnRate.value > 0) {
    return `当前 ${activeBillingCount.value} 台计费卡运行中，含未公开余额账号，请以官方控制台核对为准`;
  }
  return accountsQuery.data.value?.burn_forecast_text || "云端协作卡与自有主机的显存、负载和温度";
});

const todayConsumed = computed(() => ledgerQuery.data.value?.today_consumed_cu ?? 0);
const windowConsumed = computed(() => ledgerQuery.data.value?.window_consumed_cu ?? 0);
const todayIncludesEstimate = computed(() => {
  if (isSimulationMode.value) return false;
  const s = ledgerQuery.data.value;
  return Boolean(s?.today_includes_estimate) || (typeof s?.today_estimated_consumed_cu === "number" && Math.abs(s.today_estimated_consumed_cu) > 1e-9);
});

const chartVariant = ref<"line" | "bar">("line");
const chartViews = [
  { id: "line", name: "折线图", icon: ChartLine },
  { id: "bar", name: "柱状图", icon: ChartColumn }
] as const;

const curvePoints = computed<ChartDataPoint[]>(() =>
  (ledgerQuery.data.value?.daily_curve ?? []).map((pt) => ({
    label: pt.date.length >= 10 ? pt.date.slice(5, 10) : pt.date,
    value: pt.consumed_cu,
    detail: `运行 ${Math.round(pt.duration_minutes)} 分钟 · ${pt.records_count} 笔流水`
  }))
);

const allNodes = computed(() => nodesQuery.data.value?.items ?? []);
const retainedStoppedNodes = computed(() =>
  allNodes.value.filter((n) => n.source_type === "colab" && n.status === "stopped" && Boolean(n.verified_stopped))
);
const activePoolNodes = computed(() =>
  allNodes.value.filter((n) => !(n.source_type === "colab" && n.status === "stopped" && Boolean(n.verified_stopped)))
);
const onlineNodes = computed(() =>
  allNodes.value.filter((n) => n.status === "running" || n.status === "warm")
);
const warningNodes = computed(() =>
  allNodes.value.filter((n) => {
    const activeMissing = n.source_type === "colab" && Boolean(n.account_missing) && !(n.status === "stopped" && Boolean(n.verified_stopped));
    return n.status === "orphan" || n.status === "error" || needsReleaseCheck(n) || activeMissing;
  })
);

// 排除尚未回传遥测的认领云端节点，避免 0/总显存 拉低全池显存水位占比。
const telemetryReadyOnlineNodes = computed(() =>
  onlineNodes.value.filter((n) => !missingCloudReadings(n))
);
const fleetVramUsed = computed(() =>
  telemetryReadyOnlineNodes.value.reduce((s, n) => s + (Number.isFinite(n.vram_used_gb) ? n.vram_used_gb : 0), 0)
);
const fleetVramTotal = computed(() =>
  telemetryReadyOnlineNodes.value.reduce((s, n) => s + (Number.isFinite(n.vram_total_gb) ? n.vram_total_gb : 0), 0)
);
const fleetVramPct = computed(() =>
  fleetVramTotal.value > 0 ? Math.min(100, Math.round((fleetVramUsed.value / fleetVramTotal.value) * 100)) : 0
);

// 临期算力统一基于轮询的 accountsQuery 按后端 preflightExpiry 相同口径汇总，排除冻结/暂停/禁用/过期、纯存储与未公开余额账号，避免 60s 脏缓存与禁用号穿透。
const eligibleExpiringAccounts = computed(() =>
  accountItems.value.filter(
    (acc) =>
      acc.role !== "storage" &&
      !DISABLED_ACCOUNT_STATUSES.has((acc.status || "").toLowerCase()) &&
      acc.cu_balance_reported !== false &&
      Number.isFinite(acc.expiring_soon_cu) &&
      acc.expiring_soon_cu > 0
  )
);

const expiringSoonTotal = computed(() =>
  eligibleExpiringAccounts.value.reduce((sum, a) => sum + a.expiring_soon_cu, 0)
);

const expiringAccountsCount = computed(() => eligibleExpiringAccounts.value.length);

const failedLoginsCount = computed(() => preflightQuery.data.value?.recent_failed_logins ?? 0);
const readyScore = computed(() => normalizePreflightScore(preflightQuery.data.value?.ready_score));
const readyGrade = computed(() => (readyScore.value === null ? null : resolvePreflightGrade(readyScore.value)));

const allDeployments = computed(() => deploymentsQuery.data.value?.items ?? []);
const totalDeploymentsCount = computed(
  () => deploymentsQuery.data.value?.total ?? allDeployments.value.length
);
// 全新零数据空库工作台（0 账号且 0 活跃节点且 0 模型）：仅在三项核心查询均无加载且无异常时置顶引导，避免接口报错时把引导顶到首屏
const isBrandNewWorkspace = computed(
  () =>
    !accountsQuery.isLoading.value &&
    !nodesQuery.isLoading.value &&
    !deploymentsQuery.isLoading.value &&
    !accountsQuery.isError.value &&
    !nodesQuery.isError.value &&
    !deploymentsQuery.isError.value &&
    accountItems.value.length === 0 &&
    activePoolNodes.value.length === 0 &&
    totalDeploymentsCount.value === 0
);
const runningDeployments = computed(() =>
  allDeployments.value.filter((d) => {
    const st = (d.status || "").toLowerCase();
    return st !== "stopped" && st !== "failed" && st !== "error" && st !== "stopping";
  })
);
const runningDeploymentsCount = computed(
  () => deploymentsQuery.data.value?.running_count ?? runningDeployments.value.length
);

const ENGINE_LABEL_MAP: Record<string, string> = {
  vllm: "高性能对话引擎",
  sglang: "高吞吐推理引擎",
  strata: "Strata 混合分层",
  basalt: "Basalt Blackwell 引擎",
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

const DASHBOARD_TRANSCRIPTION_PROTOCOLS = new Set([
  "audio-transcriptions",
  "openai-audio-transcriptions",
  "audio-transcription",
  "openai-audio-transcription"
]);
const DASHBOARD_SPEECH_PROTOCOLS = new Set(["audio-speech", "openai-audio-speech"]);
const DASHBOARD_TRANSCRIPTION_NAME_RE = /(whisper|qwen3[-_]?asr|paraformer|sensevoice|funasr|parakeet|speech-to-text|\basr\b|语音转写|自动语音识别)/i;

function resolveDashboardAudioProtocol(access?: string | null, tuning?: string | null): string {
  const explicit = [access, tuning].find((p) => {
    const norm = (p || "").trim().toLowerCase();
    return Boolean(norm) && (DASHBOARD_SPEECH_PROTOCOLS.has(norm) || DASHBOARD_TRANSCRIPTION_PROTOCOLS.has(norm) || norm.includes("transcription"));
  });
  return (explicit ?? access ?? tuning ?? "").trim().toLowerCase();
}

function detectDeploymentModality(dep: RecipeDeploymentOut): PlaygroundModality {
  const accessProto = (dep.gateway_access?.protocol || "").trim().toLowerCase();
  const tuningProto = (dep.tuning_protocol || "").trim().toLowerCase();
  const proto = resolveDashboardAudioProtocol(dep.gateway_access?.protocol, dep.tuning_protocol);
  const engine = (dep.engine_type || "").toLowerCase();
  const text = `${dep.recipe_id || ""} ${dep.model_name || ""} ${dep.recipe_name || ""}`.toLowerCase();

  // 先识别文本向量/重排，避免归入 chat
  if (
    accessProto.includes("embed") ||
    tuningProto.includes("embed") ||
    engine.includes("embed") ||
    /(embed|bge-|rerank|e5-large)/i.test(text)
  ) {
    return "embedding";
  }
  if (
    DASHBOARD_TRANSCRIPTION_PROTOCOLS.has(proto) ||
    proto.includes("transcription") ||
    proto.includes("asr") ||
    engine.includes("whisper") ||
    engine.includes("sensevoice") ||
    engine.includes("funasr") ||
    DASHBOARD_TRANSCRIPTION_NAME_RE.test(text)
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
  if (proto.includes("video") || engine.includes("video") || /(ltx-2|wan2|cogvideo|hunyuan.*video|mochi|svd)/i.test(text)) {
    return "video";
  }
  if (proto.includes("image") || engine.includes("image") || engine.includes("comfy") || /(flux|sdxl|sd3|qwen-image|z-image|kolors|hidream)/i.test(text)) {
    return "image";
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

function displayNodeName(dep: RecipeDeploymentOut): string {
  const host = allNodes.value.find(node => node.id === dep.node_id && node.mode === dep.mode);
  return formatDeploymentNode(dep, host, ui.privacyMask);
}

function formatNodeSubtitle(node: PoolNodeOut): string {
  const parts: string[] = [];
  const nameLower = node.name.toLowerCase();
  const gpuClean = (node.gpu_type || "").trim();
  if (!ui.privacyMask && gpuClean && !nameLower.includes(gpuClean.toLowerCase())) {
    parts.push(gpuClean);
  }
  parts.push(
    node.source_type === "ssh"
      ? "自有主机"
      : node.account_alias
        ? maskAccountAlias(node.account_alias, ui.privacyMask)
        : "云端协作卡"
  );
  if (node.allocated_region) {
    parts.push(node.allocated_region);
  }
  return parts.join(" · ");
}

function nodeStatusMeta(node: PoolNodeOut): { label: string; tone: StatusTone; pulse: boolean } {
  if (node.source_type === "colab" && node.account_missing) return { label: "账号已删除", tone: "danger", pulse: false };
  const status = node.status;
  if (status === "running") return { label: "运行中", tone: "success", pulse: true };
  if (status === "warm") return { label: "热池待命", tone: "info", pulse: true };
  if (status === "orphan") return { label: "游离实例", tone: "danger", pulse: false };
  if (status === "error") return { label: "状态异常", tone: "danger", pulse: false };
  return { label: "已停机", tone: "neutral", pulse: false };
}

const pendingLockedDeployNode = ref<PoolNodeOut | null>(null);

function lockedNodeBadgeLabel(node: PoolNodeOut): string {
  if (ui.privacyMask) return "已独占";
  const holder = (node.lock_holder || "").trim();
  if (!holder) return "已独占";
  return holder.length > 14 ? `已独占 · ${holder.slice(0, 14)}…` : `已独占 · ${holder}`;
}

function lockedNodeBadgeTitle(node: PoolNodeOut): string {
  if (ui.privacyMask) return "当前显卡正被外部任务独占使用（隐私模式已隐藏持有者）";
  const holder = (node.lock_holder || "").trim();
  return holder ? `当前由「${holder}」独占使用，操作前请先核对业务冲突` : "当前显卡正被独占使用";
}

function proceedDeployOnNode(node: PoolNodeOut): void {
  draftStore.setDeployNodeDraft({
    nodeId: node.id,
    nodeMode: node.mode,
    nodeName: node.name,
    gpuType: node.gpu_type,
    vramTotalGb: node.vram_total_gb,
    sourceLabel: "算力总览在线节点直达"
  });
  void router.push("/recipes");
}

function deployOnNode(node: PoolNodeOut): void {
  if (isExclusivelyLocked(node)) {
    pendingLockedDeployNode.value = node;
    return;
  }
  proceedDeployOnNode(node);
}

function confirmLockedDeployOnNode(): void {
  const target = pendingLockedDeployNode.value;
  pendingLockedDeployNode.value = null;
  if (target) proceedDeployOnNode(target);
}

const DASHBOARD_GPU_FAMILIES = ["T4", "L4", "A100", "G4", "H100"] as const;
const DASHBOARD_FALLBACK_TIERS = ["L4-24GB", "T4-16GB", "A100-40GB", "G4-Blackwell-96GB", "H100-80GB"] as const;

function dashboardGpuFamily(label: string): string {
  return label.trim().toUpperCase().split(/[-\s]/, 1)[0];
}

function isDashboardAccountCooling(acc: components["schemas"]["AccountOut"]): boolean {
  if (acc.status === "cooldown") return true;
  const raw = acc.cooldown_until?.trim();
  if (!raw) return false;
  const normalized = /^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(?:\.\d{1,9})?$/.test(raw)
    ? raw.replace(" ", "T") + "Z"
    : raw;
  const untilMs = Date.parse(normalized);
  return Number.isFinite(untilMs) && untilMs > Date.now();
}

function dashboardGpuEligibility(acc: components["schemas"]["AccountOut"], tier: string): "allowed" | "denied" | "unknown" {
  const rights = acc.entitlements;
  if (!rights?.hardware_fresh || rights.hardware_status !== "ok") return "unknown";
  if (/A100\/H100|H100\/A100/i.test(tier)) {
    const a = dashboardGpuEligibility(acc, "A100");
    const h = dashboardGpuEligibility(acc, "H100");
    if (a === "allowed" || h === "allowed") return "allowed";
    return a === "denied" && h === "denied" ? "denied" : "unknown";
  }
  const target = dashboardGpuFamily(tier);
  if (!DASHBOARD_GPU_FAMILIES.some((name) => name === target)) return "unknown";
  if (rights.ineligible_gpus?.some((name) => dashboardGpuFamily(name) === target)) return "denied";
  return rights.eligible_gpus?.some((name) => dashboardGpuFamily(name) === target) ? "allowed" : "unknown";
}

function dashboardPreferredRaceTier(acc: components["schemas"]["AccountOut"]): string | undefined {
  const preferred = acc.recommended_gpu?.trim();
  if (preferred && dashboardGpuEligibility(acc, preferred) !== "denied") return preferred;
  return (
    DASHBOARD_FALLBACK_TIERS.find((tier) => dashboardGpuEligibility(acc, tier) === "allowed") ??
    DASHBOARD_FALLBACK_TIERS.find((tier) => dashboardGpuEligibility(acc, tier) === "unknown")
  );
}

function openPlaygroundWithDeployment(dep: RecipeDeploymentOut): void {
  const action = resolveDeploymentAction(dep);
  const draftModality: PlaygroundModality = action.modality === "transcription" ? "audio" : action.modality;
  draftStore.setPlaygroundDraft({
    model: dep.model_name,
    modality: draftModality,
    deploymentId: dep.id,
    nodeId: dep.node_id,
    apiKey: dep.gateway_access?.api_key || undefined,
    sourceLabel: "算力总览快捷入口"
  });
  void router.push({
    path: "/playground",
    query: { tab: action.modality, model: dep.model_name }
  });
}

const expiringRaceAccounts = computed(() => accountItems.value.filter(
  (acc) =>
    acc.cu_balance_reported !== false &&
    acc.cu_balance > 0 &&
    acc.expiring_soon_cu > 0 &&
    acc.active_gpu_count === 0 &&
    acc.status === "active" &&
    acc.role !== "storage" &&
    !isDashboardAccountCooling(acc) &&
    Boolean(dashboardPreferredRaceTier(acc))
));

function consumeExpiringInRacer(): void {
  const targetAccounts = expiringRaceAccounts.value;
  if (!targetAccounts.length) return;
  const gpuSet = new Set<string>();
  for (const acc of targetAccounts) {
    const tier = dashboardPreferredRaceTier(acc);
    if (tier) gpuSet.add(tier);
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
      v-if="summaryError"
      title="总览算力数据加载失败"
      :message="summaryError"
      :retrying="isRefreshing"
      @retry="void refreshAll()"
    />

    <div class="dashboard-toolbar flex flex-wrap items-center justify-between gap-x-4 gap-y-1">
      <div class="tools" role="group" aria-label="总览工具">
        <button
          type="button"
          title="打开系统环形安全与就绪体检中心"
          class="health-score num-tabular"
          @click="ui.openHealthCheck()"
        >
          <svg class="h-5 w-5 shrink-0" viewBox="0 0 24 24" fill="none" stroke-width="3" aria-hidden="true">
            <circle cx="12" cy="12" r="9" stroke="currentColor" opacity=".16" />
            <circle
              v-if="readyScore !== null && readyGrade"
              cx="12" cy="12" r="9" pathLength="100"
              stroke="currentColor" stroke-linecap="round" transform="rotate(-90 12 12)"
              :stroke-dasharray="`${readyScore} 100`"
              :class="readyGrade.ringClass"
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
      <div class="actions" role="group" aria-label="显卡快捷操作">
        <button type="button" :disabled="isRefreshing" class="nexus-btn-secondary" :aria-busy="isRefreshing" @click="refreshAll">
          <RefreshCw class="h-4 w-4" :class="{ 'motion-safe:animate-spin': isRefreshing }" />
          刷新
        </button>
        <button
          type="button"
          :disabled="scanOrphansMutation.isPending.value"
          class="nexus-btn-secondary"
          :aria-busy="scanOrphansMutation.isPending.value"
          title="跨账号扫描云端游离计费实例"
          @click="scanOrphansMutation.mutate()"
        >
          <Radar class="h-4 w-4" :class="{ 'motion-safe:animate-spin': scanOrphansMutation.isPending.value }" />
          扫描游离卡
        </button>
        <button type="button" class="nexus-btn-primary" @click="router.push('/racer')">
          <Zap class="h-4 w-4" />
          开始抢卡
        </button>
      </div>
    </div>

    <!-- 首装保留上手入口，已有资源的工作区优先展示计费与负载。 -->
    <QuickStartChecklist v-if="isBrandNewWorkspace" />

    <section class="metrics" aria-label="算力与计费概览">
      <DashboardMetric
        :label="balanceCardLabel ?? '全池剩余计算单元'"
        tone="balance"
        :icon="Coins"
        :amount="allUnreported ? (poolBalanceCoverage?.maskLabel || '未公开') : reportedTotalBalance.toFixed(1)"
        :unit="allUnreported ? '' : '计算单元'"
        :note="balanceCardSubtitle"
        :loading="accountsQuery.isLoading.value"
        to="/accounts"
      />
      <DashboardMetric
        :label="allUnreported ? '账本记录燃速' : '实时燃烧速率'"
        tone="billing"
        :icon="Flame"
        :amount="burnRate.toFixed(2)"
        unit="计算单元/时"
        :note="allUnreported && !isSimulationMode ? '按当前计费流水汇总，部分账号未公开实时费率' : runwayLabel"
        :trend="activeBillingCount > 0 ? `${activeBillingCount} 卡计费` : ''"
        :warning="burnWarning"
        :loading="accountsQuery.isLoading.value"
      />
      <DashboardMetric
        label="今日已耗算力"
        tone="spent"
        :icon="Activity"
        :amount="todayConsumed.toFixed(2)"
        unit="计算单元"
        :note="todayIncludesEstimate
          ? `含待核对停机估算 · 近 30 天累计 ${formatCu(windowConsumed, 2)}`
          : `近 30 天累计 ${formatCu(windowConsumed, 2)}`"
        :loading="ledgerQuery.isLoading.value"
        to="/ledger"
      />
      <DashboardMetric
        label="在线显卡"
        tone="online"
        :icon="Cpu"
        :amount="onlineNodes.length"
        unit="台在线"
        :note="retainedStoppedNodes.length > 0
          ? `运行模型 ${runningDeploymentsCount} 个 · 活跃 ${activePoolNodes.length} 台（另保留 ${retainedStoppedNodes.length} 台 72h 停机记录）`
          : `运行模型 ${runningDeploymentsCount} 个 · 池内共 ${activePoolNodes.length} 台`"
        :loading="nodesQuery.isLoading.value || deploymentsQuery.isLoading.value"
        to="/gpu-pool"
      >
        <span v-if="fleetVramTotal > 0" class="fleet-memory num-tabular">
          <span>总显存水位</span>
          <span class="fleet-track" role="progressbar" aria-label="总显存水位"
            :aria-valuenow="fleetVramPct" aria-valuemin="0" aria-valuemax="100">
            <span :style="{ width: fleetVramPct + '%' }" />
          </span>
          <span>{{ fleetVramUsed.toFixed(1) }} / {{ fleetVramTotal.toFixed(0) }} GB</span>
        </span>
      </DashboardMetric>
    </section>

    <section v-if="expiringSoonTotal > 0" aria-label="临期算力防浪费预警" class="notice expiring">
      <span class="panel-icon"><Hourglass aria-hidden="true" /></span>
      <div>
        <strong>临期预警 {{ expiringSoonTotal.toFixed(1) }} 计算单元</strong>
        <p>{{ expiringAccountsCount }} 个账号的计算单元将在 14 天内过期，可优先使用这些账号。</p>
      </div>
      <div class="notice-actions">
        <button type="button" class="nexus-btn-secondary" @click="router.push('/accounts?filter=expiring')">查看批次</button>
        <button type="button" class="service-link"
          :disabled="!expiringRaceAccounts.length"
          :title="expiringRaceAccounts.length ? undefined : '没有可参与抢卡的空闲临期账号'"
          @click="consumeExpiringInRacer">
          <Zap aria-hidden="true" />去消纳
        </button>
      </div>
    </section>

    <section v-if="warningNodes.length > 0" aria-label="游离异常节点预警" class="notice attention">
      <span class="panel-icon"><AlertTriangle aria-hidden="true" /></span>
      <div>
        <strong>检测到 {{ warningNodes.length }} 台游离或状态异常的显卡</strong>
        <p>请前往显卡池核对运行状态，避免闲置显卡继续计费。</p>
      </div>
      <div class="notice-actions">
        <button type="button" class="nexus-btn-danger" @click="router.push({ path: '/gpu-pool', query: { state: 'attention' } })">前往处理</button>
      </div>
    </section>

    <div class="activity">
      <section class="nexus-card dashboard-panel chart-panel">
        <div class="panel-heading">
          <span class="panel-icon"><Activity aria-hidden="true" /></span>
          <div>
            <h2>近 30 天每日算力消耗</h2>
            <p>按世界标准时间（UTC）自然日汇总</p>
          </div>
          <div class="chart-views" role="group" aria-label="消耗图表类型">
            <button v-for="view in chartViews" :key="view.id" type="button"
              :aria-label="'切换为' + view.name" :aria-pressed="chartVariant === view.id" :title="view.name"
              @click="chartVariant = view.id">
              <component :is="view.icon" aria-hidden="true" />
            </button>
          </div>
        </div>
        <div v-if="ledgerQuery.isLoading.value && curvePoints.length === 0" class="space-y-1.5">
          <div class="flex h-5 items-center justify-between">
            <div class="nexus-skeleton h-3.5 w-1/2" />
            <div class="nexus-skeleton h-3.5 w-20" />
          </div>
          <div class="nexus-skeleton h-[176px] w-full rounded-xl" />
        </div>
        <MiniLineChart
          v-else
          :data="curvePoints"
          :height="176"
          :variant="chartVariant"
          tone="sky"
          unit="计算单元"
          empty-text="近 30 天暂无消耗流水"
        />
        <div class="chart-footer">
          <span>累计消耗 <strong class="num-tabular">{{ ledgerQuery.isLoading.value ? "—" : formatCu(windowConsumed, 2) }}</strong></span>
          <button type="button" class="panel-link" @click="router.push('/ledger')">
            完整账本 <ArrowRight aria-hidden="true" />
          </button>
        </div>
      </section>

      <section class="nexus-card dashboard-panel models-panel">
        <div class="panel-heading">
          <span class="panel-icon"><Boxes aria-hidden="true" /></span>
          <div>
            <h2>在线模型速览</h2>
            <p class="num-tabular">运行中 {{ runningDeploymentsCount }} 个 · 累计部署 {{ totalDeploymentsCount }} 次</p>
          </div>
          <button type="button" class="panel-link" @click="router.push('/deployments')">
            管理模型 <ArrowRight aria-hidden="true" />
          </button>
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

        <ul v-else class="model-rows" :class="{ single: runningDeployments.length === 1 }">
          <li
            v-for="dep in runningDeployments.slice(0, 4)"
            :key="dep.id"
            class="model-row"
            :data-kind="resolveDeploymentAction(dep).modality"
          >
            <span class="model-symbol" aria-hidden="true">
              <component :is="resolveDeploymentAction(dep).icon" class="h-5 w-5" />
            </span>
            <div class="min-w-0 flex-1">
              <div class="model-name text-sm font-semibold" :title="dep.model_name || dep.recipe_name">
                {{ dep.model_name || dep.recipe_name }}
              </div>
              <div
                v-if="runningDeployments.length > 1"
                class="model-caption mt-1 text-xs text-nexus-muted"
                :title="`${displayNodeName(dep)} · ${formatEngineLabel(dep)} · ${formatShortTime(dep.created_at)}`"
              >
                {{ displayNodeName(dep) }} · {{ formatEngineLabel(dep) }} · {{ formatShortTime(dep.created_at) }}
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
              <div><dt>承载显卡</dt><dd>{{ displayNodeName(dep) || "未关联" }}</dd></div>
              <div><dt>推理引擎</dt><dd>{{ formatEngineLabel(dep) }}</dd></div>
              <div><dt>部署时间</dt><dd class="num-tabular">{{ formatShortTime(dep.created_at) }}</dd></div>
            </dl>
          </li>
        </ul>
      </section>
    </div>

    <section class="nexus-card dashboard-panel fleet-panel">
      <div class="panel-heading">
        <span class="panel-icon"><Cpu aria-hidden="true" /></span>
        <div>
          <h2>在线显卡池实时负载</h2>
          <p>{{ fleetPanelSubtitle }}</p>
        </div>
        <button type="button" class="panel-link" @click="router.push('/gpu-pool')">
          {{ retainedStoppedNodes.length > 0 ? `全部节点（活跃 ${activePoolNodes.length} · 保留 ${retainedStoppedNodes.length}）` : `全部节点（${activePoolNodes.length}）` }}<ArrowRight aria-hidden="true" />
        </button>
      </div>

      <div v-if="nodesQuery.isLoading.value && allNodes.length === 0" class="nodes">
        <div v-for="i in 2" :key="i" class="space-y-3 p-4">
          <div class="nexus-skeleton h-5 w-1/2" />
          <div class="nexus-skeleton h-3.5 w-3/4" />
          <div class="nexus-skeleton h-2.5 w-full" />
        </div>
      </div>

      <div v-else-if="onlineNodes.length === 0" class="empty-fleet">
        <span class="empty-icon" aria-hidden="true"><Server class="h-6 w-6" /></span>
        <div class="min-w-0 flex-1 basis-52">
          <h3 class="text-sm font-semibold">当前暂无在线显卡</h3>
          <p class="mt-1 text-xs leading-relaxed text-nexus-muted">
            可以申请云端显卡，或在显卡池中通过 SSH 接入自有主机。
          </p>
        </div>
        <div class="flex flex-wrap gap-2">
          <button type="button" class="nexus-btn-primary" @click="router.push('/racer')">去多区域抢卡</button>
          <button type="button" class="nexus-btn-secondary" @click="router.push('/gpu-pool')">前往显卡池</button>
        </div>
      </div>

      <div v-else class="nodes">
        <article v-for="node in onlineNodes" :key="node.id" class="dashboard-node">
          <div class="node-heading">
            <GpuIllustration class="node-art" :source="node.source_type" :inactive="false" />
            <div class="node-identity">
              <h3 :title="formatNodeLabel(node, ui.privacyMask)">{{ formatNodeLabel(node, ui.privacyMask) }}</h3>
              <StatusBadge
                :label="nodeStatusMeta(node).label"
                :tone="nodeStatusMeta(node).tone"
                :pulse="nodeStatusMeta(node).pulse"
                dot size="xs"
              />
              <StatusBadge
                v-if="isExclusivelyLocked(node)"
                :label="lockedNodeBadgeLabel(node)"
                :title="lockedNodeBadgeTitle(node)"
                tone="warning"
                size="xs"
              />
              <p>
                <template v-if="node.source_type === 'ssh'">{{ formatNodeSubtitle(node) }} · 自有主机不消耗计算单元</template>
                <template v-else-if="isFreeZeroCuT4Node(node)">
                  {{ formatNodeSubtitle(node) }} · 免费 T4（零计算单元） · 闲置 {{ formatDuration(node.idle_seconds) }}
                </template>
                <template v-else>{{ formatNodeSubtitle(node) }} · {{ formatCuRate(node.cu_per_hour) }} · 闲置 {{ formatDuration(node.idle_seconds) }}</template>
              </p>
            </div>
          </div>
          <div v-if="node.source_type === 'colab' && node.account_missing" class="node-actions">
            <button type="button" class="nexus-btn-secondary" @click="router.push('/gpu-pool')">到显卡池核对</button>
          </div>
          <div v-else class="node-actions">
            <button
              type="button"
              class="service-link"
              :title="isExclusivelyLocked(node) ? lockedNodeBadgeTitle(node) : '在该显卡上部署新模型'"
              @click="deployOnNode(node)"
            >
              <Rocket aria-hidden="true" /> {{ isExclusivelyLocked(node) ? "独占中·搭模型" : "搭模型" }}
            </button>
            <button type="button" class="nexus-btn-secondary" @click="openWorkbenchForNode(node)">
              <Terminal class="h-4 w-4" aria-hidden="true" /> 工作台
            </button>
          </div>
          <GpuTelemetryBar
            panel
            :vram-used-gb="missingCloudReadings(node) ? null : node.vram_used_gb"
            :vram-total-gb="missingCloudReadings(node) ? null : node.vram_total_gb"
            :vram-percent="missingCloudReadings(node) ? null : node.vram_percent"
            :gpu-util-percent="missingCloudReadings(node) ? null : node.gpu_util_percent"
            :temperature-c="missingCloudReadings(node) ? null : node.gpu_temperature_c"
            :source-label="missingCloudReadings(node) ? '遥测待核实' : (node.keep_alive_enabled ? `保活 #${node.keep_alive_count}` : '节点快照')"
            :live="!missingCloudReadings(node) && node.status === 'running'"
          />
        </article>
      </div>
    </section>

    <QuickStartChecklist v-if="!isBrandNewWorkspace" />

    <ConfirmActionModal
      :open="pendingLockedDeployNode !== null"
      title="目标显卡当前处于独占锁定状态"
      :description="pendingLockedDeployNode ? `「${formatNodeLabel(pendingLockedDeployNode, ui.privacyMask)}」${ui.privacyMask ? '当前正被外部任务独占使用' : `当前由「${(pendingLockedDeployNode.lock_holder || '').trim() || '外部任务'}」独占使用`}。继续前往搭模型可能引发 409 冲突或干扰占用任务。` : ''"
      tone="warning"
      confirm-label="仍要前往搭模型"
      cancel-label="先不操作"
      @update:open="(v) => { if (!v) pendingLockedDeployNode = null; }"
      @confirm="confirmLockedDeployOnNode"
    />
  </div>
</template>

<style scoped src="./dashboard.css"></style>
