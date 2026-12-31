<script setup lang="ts">
// 申请方式、竞速配置和任务回放共享同一份页面状态。
import { computed, defineAsyncComponent, reactive, ref, watch } from "vue";
import { lazyModule } from "@/shared/lazyModule";
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
import { useRoute, useRouter } from "vue-router";
import { useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import {
  ArrowUpRight, Bookmark, BookmarkPlus, Check, Cpu, Feather, Flame, Globe,
  Layers, ListChecks, Play, SlidersHorizontal, Square, Terminal,
  Ticket, Trash2, UserRound, Zap
} from "lucide-vue-next";
import { ApiError, apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import ConfirmActionModal from "@/shared/components/ConfirmActionModal.vue";
import RacerOverview from "./RacerOverview.vue";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import { useDraftStore } from "@/shared/stores/draftStore";
import { useUiStore } from "@/shared/stores/uiStore";
import { maskAccountAlias, maskPrivacyText } from "@/shared/utils/format";
import RacerLogTerminal from "./RacerLogTerminal.vue";
import RacerRegionPicker from "./RacerRegionPicker.vue";
import RacerAccountPicker from "./RacerAccountPicker.vue";
import { deniedFamilies, findProG4RiskAccounts, gpuEligibility, isProG4RiskAccount } from "../accounts/gpuEligibility";
import { useAccountSync } from "../accounts/poolQueries";
import RacerGpuPriority from "./RacerGpuPriority.vue";
import { accountRestrictions, balanceLabel, canRaceNormally, canRecheckOccupiedCLI, isAccountCooling, publicBalanceUnreported } from "./racerAccounts";
import { GPU_TIERS, filterAcceptableGpuTiers, pruneUnavailableRegions, resolveGpuTierId, useRacerDraft } from "./useRacerDraft";
import RacerTaskList from "./RacerTaskList.vue";
import { isActiveRacerTask, isDrainingRacerTask, isWonTask, racerWinDuration, racerProgress, recordRacerProgress } from "./taskStatus";
import { useRacerConcurrency } from "./useRacerConcurrency";

// 低频弹窗与二级场景子面板异步分包按需加载，显著压缩抢卡主路由首包体积
const RacerPresetsModal = defineAsyncComponent(lazyModule("RacerPresetsModal", () => import("./RacerPresetsModal.vue")));
const ZeroCUT4Form = defineAsyncComponent(lazyModule("ZeroCUT4Form", () => import("./ZeroCUT4Form.vue")));
const HardwareRecheck = defineAsyncComponent(lazyModule("HardwareRecheck", () => import("../accounts/HardwareRecheck.vue")));

type AccountListSummary = components["schemas"]["AccountListSummary"];
type Account = components["schemas"]["AccountOut"];
type OverviewOut = components["schemas"]["OverviewOut"];
type ListPresetsOutputBody = components["schemas"]["ListPresetsOutputBody"];
type PresetOut = components["schemas"]["PresetOut"];
type ListTasksOutputBody = components["schemas"]["ListTasksOutputBody"];
type RacerTaskOut = components["schemas"]["RacerTaskOut"];
type StartRacerRequest = components["schemas"]["StartRacerRequest"];
type StopRacerResult = components["schemas"]["StopRacerResult"];
type ClearRacerHistoryRequest = components["schemas"]["ClearRacerHistoryRequest"];
type ClearRacerHistoryResult = components["schemas"]["ClearRacerHistoryResult"];
type DeletePresetOutputBody = components["schemas"]["DeletePresetOutputBody"];
type RacerLogEntry = components["schemas"]["RacerLogEntry"];

const BUILTIN_QUICK_SCENES = [
  {
    id: "flagship", icon: Flame,
    name: "旗舰满血",
    subtitle: "G4 / H100 / A100-80G",
    tiers: ["G4-Blackwell-96GB", "H100-80GB", "A100-80GB"],
    interval: 5
  },
  {
    id: "mainstream", icon: Zap,
    name: "主力推理",
    subtitle: "G4 / A100-40G / L4",
    tiers: ["G4-Blackwell-96GB", "A100-40GB", "L4-24GB"],
    interval: 5
  },
  {
    id: "light", icon: Feather,
    name: "轻快尝鲜",
    subtitle: "L4 / T4",
    tiers: ["L4-24GB", "T4-16GB"],
    interval: 4
  }
];

const router = useRouter();
const route = useRoute();
const ui = useUiStore();
const draftStore = useDraftStore();
const queryClient = useQueryClient();

const presetModalOpen = ref(false);
const pendingDeletePreset = ref<PresetOut | null>(null);
const confirmClearTasksOpen = ref(false);
const confirmStopAllOpen = ref(false);
const pendingAbandon = ref<string | null>(null);
const stopWinnerNotice = "停止前已抢到的卡会入池。保活优先沿用显卡池的手动设置，未手动调整时按任务设置执行。如不需要请到显卡池释放。";
const pendingDeleteTask = ref<RacerTaskOut | null>(null);
const selectedTaskId = ref<string | null>(null);
const terminalSection = ref<HTMLElement | null>(null);
const configSection = ref<HTMLElement | null>(null);
const historySection = ref<HTMLElement | null>(null);

function jumpTo(target: HTMLElement | null) {
  target?.focus({ preventScroll: true });
  target?.scrollIntoView({ block: "start" });
}

const singleMode = computed(() => route.query.single === "1");
const zeroCUMode = computed(() => route.query.zero_cu_t4 === "1");
const zeroCUInitialAccountId = ref("");
watch(
  () => [zeroCUMode.value, route.query.account] as const,
  ([isZero, rawAccount]) => {
    if (!isZero) return;
    const picked = Array.isArray(rawAccount) ? rawAccount[0] : rawAccount;
    if (typeof picked === "string" && picked.trim()) {
      zeroCUInitialAccountId.value = picked.trim();
      const cleanQuery = { ...route.query };
      delete cleanQuery.account;
      void router.replace({ query: cleanQuery });
    }
  },
  { immediate: true }
);
const fullMode = computed(() => !singleMode.value && !zeroCUMode.value);
const modeLinks = [
  { name: "多区域抢卡", icon: Globe, to: "/racer" },
  { name: "单账号单次", icon: UserRound, to: "/racer?single=1" },
  { name: "0 CU · 尝试 T4", icon: Ticket, to: "/racer?zero_cu_t4=1" }
];
const currentModeLink = computed(() => modeLinks[zeroCUMode.value ? 2 : singleMode.value ? 1 : 0].to);
const suppressSeedLogs = ref(false);
const terminalClearToken = ref(0);
// 记录清空终端时刻及各事件来源已见最大序号，确保断档补拉时过滤旧日志同时保留清屏后的新事件。
const clearedSeqBySource = new Map<string, number>();
const terminalClearedAt = ref(0);
const clearedMaxSeenTimeMs = ref(0);
const seenStreamWatermarks = new Map<string, { seq: number; timeMs: number }>();

function noteStreamWatermark(entry: Partial<RacerLogEntry>): void {
  const source = entry.event_source || "";
  const seq = typeof entry.seq === "number" && Number.isSafeInteger(entry.seq) && entry.seq > 0 ? entry.seq : 0;
  const ts = Date.parse(entry.last_timestamp || entry.timestamp || "");
  const timeMs = Number.isFinite(ts) ? ts : 0;
  if (!seq && !timeMs) return;
  const prev = seenStreamWatermarks.get(source);
  seenStreamWatermarks.set(source, {
    seq: Math.max(prev?.seq ?? 0, seq),
    timeMs: Math.max(prev?.timeMs ?? 0, timeMs)
  });
}

function resetTerminalClearState(): void {
  suppressSeedLogs.value = false;
  clearedSeqBySource.clear();
  terminalClearedAt.value = 0;
  clearedMaxSeenTimeMs.value = 0;
}

function snapshotTerminalClearBoundary(): void {
  clearedSeqBySource.clear();
  let maxTime = 0;
  const absorb = (entry: Partial<RacerLogEntry>) => {
    const source = entry.event_source || "";
    if (typeof entry.seq === "number" && Number.isSafeInteger(entry.seq) && entry.seq > 0) {
      clearedSeqBySource.set(source, Math.max(clearedSeqBySource.get(source) ?? 0, entry.seq));
    }
    const ts = Date.parse(entry.last_timestamp || entry.timestamp || "");
    if (Number.isFinite(ts) && ts > maxTime) maxTime = ts;
  };
  for (const [source, mark] of seenStreamWatermarks.entries()) {
    if (mark.seq > 0) clearedSeqBySource.set(source, Math.max(clearedSeqBySource.get(source) ?? 0, mark.seq));
    if (mark.timeMs > maxTime) maxTime = mark.timeMs;
  }
  for (const task of tasks.value) {
    for (const entry of task.logs ?? []) absorb(entry);
    const createdMs = Date.parse(task.created_at || "");
    if (Number.isFinite(createdMs) && createdMs > maxTime) maxTime = createdMs;
    const finishedMs = Date.parse(task.finished_at || "");
    if (Number.isFinite(finishedMs) && finishedMs > maxTime) maxTime = finishedMs;
  }
  for (const entry of taskLogsQuery.data.value?.logs ?? []) absorb(entry);
  for (const entry of recoveredLogs.value) absorb(entry);
  clearedMaxSeenTimeMs.value = maxTime;
  terminalClearedAt.value = Date.now();
}

function isAfterTerminalClear(entry: RacerLogEntry): boolean {
  if (!suppressSeedLogs.value) return true;
  const source = entry.event_source || "";
  const clearedSeq = clearedSeqBySource.get(source);
  if (clearedSeq !== undefined && typeof entry.seq === "number" && entry.seq > 0) {
    return entry.seq > clearedSeq;
  }
  // 严禁拿浏览器本地 Date.now() 裁决服务端 UTC 时间戳（客户端时钟偏快会吞掉服务端新日志）；仅以已观测到的服务端水位线裁决
  if (clearedMaxSeenTimeMs.value > 0) {
    const ts = Date.parse(entry.last_timestamp || entry.timestamp || "");
    if (Number.isFinite(ts)) {
      return ts > clearedMaxSeenTimeMs.value;
    }
  }
  return clearedSeq === undefined;
}

function showAllTerminalLogs(): void {
  selectedTaskId.value = null;
  resetTerminalClearState();
}

const retryingTaskIds = ref(new Set<string>());
const deletingTaskId = ref<string | null>(null);

const accountsQuery = useQuery({ queryKey: ["accounts-summary"], queryFn: () => apiFetch<AccountListSummary>("/api/accounts"), refetchInterval: 15_000 });
const requestMode = computed(() => {
  const mode = accountsQuery.data.value?.mode;
  return !accountsQuery.isError.value && (mode === "simulation" || mode === "live") ? mode : undefined;
});
const proxiesQuery = useQuery({ queryKey: ["proxies-overview"], queryFn: () => apiFetch<OverviewOut>("/api/proxies/overview") });
const presetsQuery = useQuery({ queryKey: ["racer-presets"], queryFn: () => apiFetch<ListPresetsOutputBody>("/api/racer/presets") });
const tasksQuery = useQuery({ queryKey: ["racer-tasks"], queryFn: () => apiFetch<ListTasksOutputBody>("/api/racer/tasks?limit=200"), refetchInterval: 6_000 });

const {
  form,
  singleAccount,
  singleGpu,
  draftSourceBanner,
  autoSelectedRegionsDone,
  hadSavedNonEmptyRegions,
  minVramGB,
  numericInputError
} = useRacerDraft(singleMode, computed(() => ui.privacyMask));

function buildRequest(): StartRacerRequest {
  if (singleMode.value) {
    if (!canStartSingle.value) throw new Error("请选择一个空闲的算力账号");
    return {
      name: "单账号单次申请",
      gpu_priority: [singleGpu.value],
      account_ids: [singleAccount.value],
      min_vram_gb: 0,
      interval_seconds: 5,
      max_attempts: 1,
      multi_region_enabled: false,
      include_direct_region: true,
      region_probe_concurrency: 1,
      auto_keep_alive: false
    };
  }
  if (form.gpuPriority.length === 0) throw new Error("请至少勾选一个显卡档位");
  if (accounts.value.length === 0) {
    throw new Error("请先前往「账号」接入至少一个算力账号");
  }
  if (!participating.value.length) throw new Error("没有可参与抢卡的账号");
  if (!permitted.value.length) throw new Error(permissionNote.value);
  if (numericInputError.value) throw new Error(numericInputError.value);
  if (regionInputError.value) throw new Error(regionInputError.value);
  // 校验与提交严格复用同一份已清洗有效地区集；显式关闭本机直连且无有效地区时严禁静默退化为直连。
  const effectiveRegions = [...validRegionCodes.value];
  if (form.multiRegionEnabled && !form.includeDirectRegion && effectiveRegions.length === 0) {
    throw new Error("当前没有可用的已选代理地区，且已关闭本机直连；请先选择可用地区或显式允许本机直连。");
  }
  const useRegions = form.multiRegionEnabled && effectiveRegions.length > 0;
  const includeDirect = !form.multiRegionEnabled ? true : form.includeDirectRegion;
  return {
    name: form.name.trim() || "多区域并发抢卡",
    gpu_priority: [...form.gpuPriority],
    min_vram_gb: minVramGB.value,
    interval_seconds: form.intervalSeconds,
    max_attempts: form.maxAttempts,
    account_ids: selectedAccountIds.value ?? undefined,
    multi_region_enabled: useRegions,
    region_codes: useRegions ? effectiveRegions : undefined,
    include_direct_region: includeDirect,
    region_probe_concurrency: !useRegions ? 1 : Math.max(1, Math.min(6, Math.round(form.regionProbeConcurrency || 3))),
    stagger_accounts: form.maxAttempts === 0 ? form.staggerAccounts : false,
    auto_keep_alive: form.autoKeepAlive
  };
}

// 同步双击防重锁（拦截 60ms 内极速连点避免发两条 POST /api/racer/start）
let startDispatchLocked = false;
// 账号列表拉取失败时不能当成"零账号"引导用户去接入账号。
const isZeroAccounts = computed(
  () => !accountsQuery.isLoading.value && !accountsQuery.isError.value && accounts.value.length === 0
);

async function refreshAfterRequestError(err: unknown) {
  if (err instanceof ApiError && err.status === 409) {
    await Promise.all([
      accountsQuery.refetch(), tasksQuery.refetch(),
      queryClient.invalidateQueries({ queryKey: ["system-settings"] })
    ]);
  } else {
    await accountsQuery.refetch();
  }
}

const startMutation = useMutation({
  mutationFn: (body: StartRacerRequest) => apiFetch<RacerTaskOut>("/api/racer/start", { method: "POST", body }),
  onSuccess: (task, request) => {
    recordTask(task);
    resetTerminalClearState();
    selectedTaskId.value = task.id;
    ui.notify("success", request.zero_cu_t4 ? "已提交零余额 T4 申请" : "抢卡任务已启动", `任务号 ${task.id}`);
    void queryClient.invalidateQueries({ queryKey: ["racer-tasks"] });
  },
  onError: (err) => {
    ui.notify("error", "启动抢卡失败", maskRacerText(err instanceof Error ? err.message : ""));
    return refreshAfterRequestError(err);
  },
  onSettled: () => {
    startDispatchLocked = false;
  }
});

function triggerStartRacer(): void {
  if (zeroCUMode.value || !(singleMode.value ? canStartSingle.value : canStartRace.value)) return;
  try {
    dispatchStart(buildRequest());
  } catch (err) {
    ui.notify("error", "无法启动抢卡", maskRacerText(err instanceof Error ? err.message : "请检查当前抢卡配置"));
  }
}

function submitZeroCUT4(accountID: string, autoKeepAlive: boolean): void {
  if (!zeroCUMode.value || !zeroCUAccounts.value.some((acc) => acc.id === accountID)) return;
  dispatchStart({
    name: "零余额 T4 单次申请",
    zero_cu_t4: true,
    account_ids: [accountID],
    gpu_priority: ["T4-16GB"],
    max_attempts: 1,
    multi_region_enabled: false,
    include_direct_region: true,
    region_probe_concurrency: 1,
    auto_keep_alive: autoKeepAlive
  });
}

function dispatchStart(request: StartRacerRequest): void {
  const mode = requestMode.value;
  if (!mode || startDispatchLocked || startMutation.isPending.value) return;
  startDispatchLocked = true;
  startMutation.mutate({ ...request, expected_mode: mode });
}

const stopMutation = useMutation({
  mutationFn: (taskId?: string) =>
    apiFetch<StopRacerResult>("/api/racer/stop", { method: "POST", body: taskId ? { task_id: taskId } : {} }),
  onSuccess: (res, taskId) => {
    if (taskId === undefined) confirmStopAllOpen.value = false;
    ui.notify("info", res.message || `已停止 ${res.stopped_count} 个抢卡任务`);
    void queryClient.invalidateQueries({ queryKey: ["racer-tasks"] });
  },
  onError: (err) => ui.notify("error", "停止抢卡失败", err instanceof Error ? err.message : "")
});

const abandonWinner = useMutation({
  mutationFn: (id: string) =>
    apiFetch<components["schemas"]["AbandonOutputBody"]>(`/api/racer/tasks/${encodeURIComponent(id)}/abandon-winner`, { method: "POST" }),
  onSuccess: (res) => {
    pendingAbandon.value = null;
    ui.notify("info", res.message);
    void queryClient.invalidateQueries({ queryKey: ["pool-nodes"] });
  },
  onError: (err) => ui.notify("error", "放弃待登记失败", err instanceof Error ? err.message : ""),
  onSettled: () => { void queryClient.invalidateQueries({ queryKey: ["racer-tasks"] }); }
});

const deletePresetMutation = useMutation({
  mutationFn: (id: string) =>
    apiFetch<DeletePresetOutputBody>(`/api/racer/presets/${encodeURIComponent(id)}`, { method: "DELETE" }),
  onSuccess: () => {
    pendingDeletePreset.value = null;
    ui.notify("success", "已删除策略预设");
    void queryClient.invalidateQueries({ queryKey: ["racer-presets"] });
  },
  onError: (err) => ui.notify("error", "删除预设失败", err instanceof Error ? err.message : "")
});

const clearHistoryMutation = useMutation({
  mutationFn: (payload: ClearRacerHistoryRequest) =>
    apiFetch<ClearRacerHistoryResult>("/api/racer/history/clear", { method: "POST", body: payload }),
  onSuccess: (res, vars) => {
    snapshotTerminalClearBoundary();
    suppressSeedLogs.value = true;
    terminalClearToken.value += 1;
    if (vars.clear_finished_tasks) {
      confirmClearTasksOpen.value = false;
      selectedTaskId.value = null;
      void queryClient.invalidateQueries({ queryKey: ["racer-tasks"] });
    }
    ui.notify("success", res.message || "已清空抢卡记录");
  },
  onError: (err) => ui.notify("error", "清空记录失败", err instanceof Error ? err.message : "")
});

const retryTaskMutation = useMutation({
  mutationFn: (task: RacerTaskOut) => {
    retryingTaskIds.value.add(task.id);
    return apiFetch<RacerTaskOut>(`/api/racer/tasks/${encodeURIComponent(task.id)}/retry`, {
      method: "POST"
    });
  },
  onSuccess: (newTask) => {
    recordTask(newTask);
    resetTerminalClearState();
    selectedTaskId.value = newTask.id;
    ui.notify("success", "已按原策略重新派发抢卡", `新任务号 ${newTask.id}`);
    void queryClient.invalidateQueries({ queryKey: ["racer-tasks"] });
  },
  onError: (err) => {
    ui.notify("error", "重试抢卡失败", maskRacerText(err instanceof Error ? err.message : ""));
    return refreshAfterRequestError(err);
  },
  onSettled: (_data, _err, task) => {
    retryingTaskIds.value.delete(task.id);
  }
});

const deleteTaskMutation = useMutation({
  mutationFn: (task: RacerTaskOut) => {
    deletingTaskId.value = task.id;
    return apiFetch<{ ok: boolean; id: string; message?: string }>(
      `/api/racer/tasks/${encodeURIComponent(task.id)}`,
      { method: "DELETE" }
    );
  },
  onSuccess: (res, task) => {
    if (pendingDeleteTask.value?.id === task.id) pendingDeleteTask.value = null;
    if (selectedTaskId.value === task.id) {
      selectedTaskId.value = null;
    }
    ui.notify("success", res.message || "已删除该条抢卡历史记录");
    void queryClient.invalidateQueries({ queryKey: ["racer-tasks"] });
  },
  onError: (err) => ui.notify("error", "删除任务记录失败", err instanceof Error ? err.message : ""),
  onSettled: () => {
    deletingTaskId.value = null;
  }
});

function selectTaskForReplay(taskId: string): void {
  resetTerminalClearState();
  selectedTaskId.value = taskId;
  terminalSection.value?.scrollIntoView({ block: "start" });
}

const allAccounts = computed(() => accountsQuery.data.value?.items ?? []);
const privacyTargets = computed(() =>
  allAccounts.value.flatMap((acc) => [
    { value: acc.alias, kind: "alias" as const },
    { value: acc.email, kind: "email" as const },
    { value: acc.proxy_url_masked, kind: "sensitive" as const }
  ])
);
function maskRacerText(text: string | null | undefined): string {
  return maskPrivacyText(text, ui.privacyMask, privacyTargets.value);
}
const { syncAccount, syncingAccountIds } = useAccountSync(maskRacerText);
const accounts = computed(() => allAccounts.value.filter((a) => a.role !== "storage"));
const freeAccounts = computed(() => accounts.value.filter((acc) => acc.active_gpu_count === 0));
const accountsCheckedAt = computed(() => accountsQuery.dataUpdatedAt?.value || Date.now());
const healthyAccounts = computed(() => {
  const checkedAt = accountsCheckedAt.value;
  return freeAccounts.value.filter(acc => canRaceNormally(acc, checkedAt));
});
// 仅显式选择时允许用官方命令行核实旧占用记录，单轮和零余额申请保持原限制。
const recheckIds = computed(() => new Set(
  accounts.value
    .filter((acc) => canRecheckOccupiedCLI(acc, requestMode.value, form.maxAttempts, false, accountsCheckedAt.value))
    .map((acc) => acc.id)
));
function denied(account: Account, tier: string) {
  if (requestMode.value !== "live") return false;
  return gpuEligibility(account, tier) === "denied";
}
function hasTarget(account: Account, tiers: readonly string[]) {
  return tiers.some(tier => !denied(account, tier));
}
const zeroCUCandidates = computed(() => {
  const mode = requestMode.value;
  if (!mode) return [];
  const checkedAt = accountsCheckedAt.value;
  return freeAccounts.value.filter((acc) =>
    acc.status === "active" && !isAccountCooling(acc, checkedAt) && acc.cu_balance_reported && acc.cu_balance === 0 &&
    (mode === "simulation" || (acc.cli_managed && !acc.cli_web_oauth))
  );
});
const zeroCUAccounts = computed(() => zeroCUCandidates.value.filter(acc => !denied(acc, "T4")));
const zeroCUDenied = computed(() => zeroCUCandidates.value.filter(acc => denied(acc, "T4")));
const singleSelected = computed(() => accounts.value.find((acc) => acc.id === singleAccount.value));
const singleDenied = computed(() => !!singleSelected.value && denied(singleSelected.value, singleGpu.value));
const singleExcluded = computed(() => singleSelected.value && requestMode.value === "live"
  ? deniedFamilies(singleSelected.value) : []);
const singleProG4Risk = computed(() =>
  requestMode.value === "live" &&
  Boolean(singleSelected.value) &&
  /^G4(?:-|\s|$)/i.test(singleGpu.value.trim()) &&
  isProG4RiskAccount(singleSelected.value)
);
const canStartSingle = computed(() => requestMode.value && singleSelected.value && !singleDenied.value && canRaceNormally(singleSelected.value, accountsCheckedAt.value));

const participating = computed(() => {
  const ids = form.accountIds;
  return ids === null ? healthyAccounts.value : accounts.value.filter((acc) =>
    ids.includes(acc.id) && (canRaceNormally(acc, accountsCheckedAt.value) || recheckIds.value.has(acc.id))
  );
});
const selectedAccountIds = computed(() =>
  form.accountIds === null ? null : participating.value.map((acc) => acc.id)
);
const skippedAccountCount = computed(() =>
  form.accountIds === null ? 0 : form.accountIds.length - participating.value.length
);
// 同步后端最低显存档位剔除规则，权限预判仅针对满足最低显存要求的有效目标档位。
const effectiveGpuPriority = computed(() => filterAcceptableGpuTiers(form.gpuPriority, minVramGB.value));
// 不修改保存的优先级或全池范围，后端每轮按最新清单重新判断。
const permitted = computed(() => participating.value.filter(acc => hasTarget(acc, effectiveGpuPriority.value)));
const proG4RiskAccounts = computed(() =>
  requestMode.value === "live" ? findProG4RiskAccounts(permitted.value, effectiveGpuPriority.value) : []
);
function appendFallbackTiersForG4(): void {
  const next = [...form.gpuPriority];
  for (const tier of ["A100-40GB", "L4-24GB"]) {
    if (!next.includes(tier)) next.push(tier);
  }
  form.gpuPriority = next;
  if (minVramGB.value > 24) form.minVramGB = 0;
}
const participatingHealthy = computed(() =>
  permitted.value.filter((acc) => acc.status === "active" && !isAccountCooling(acc, accountsCheckedAt.value))
);
const permissionNote = computed(() => {
  const tiers = effectiveGpuPriority.value;
  if (requestMode.value !== "live" || !tiers.length || !participating.value.length) return "";
  if (!permitted.value.length) return `符合其他条件的 ${participating.value.length} 个账号均无满足当前显存要求的档位申请权限，请更换型号、调低最低显存或重新核对清单。`;
  const messages: string[] = [];
  for (const tier of tiers) {
    const count = participating.value.filter(acc => denied(acc, tier)).length;
    if (count) messages.push(`${tier.split("-")[0]} 跳过 ${count} 个无权限账号`);
  }
  const unknown = permitted.value.filter(acc => tiers.some(tier => gpuEligibility(acc, tier) === "unknown")).length;
  if (unknown) messages.push(`${unknown} 个账号权限待核对，仍可尝试申请`);
  return [...new Set(messages)].join(" · ");
});

const totalComputeCu = computed(() => participatingHealthy.value.reduce(
  (sum, acc) => sum + (acc.cu_balance_reported === false ? 0 : acc.cu_balance),
  0
));
const regions = computed(() => proxiesQuery.data.value?.regions ?? []);
const proxiesReady = computed(() => Boolean(proxiesQuery.data.value) && !proxiesQuery.isError.value);
const enabledRegionCodes = computed(() =>
  regions.value.filter((r) => r.enabled_nodes > 0).map((r) => r.region_code)
);
const validRegionCodes = computed(() =>
  proxiesReady.value
    ? pruneUnavailableRegions(form.regionCodes, enabledRegionCodes.value)
    : []
);
const healthyRegionsCount = computed(() => regions.value.filter((r) => r.healthy_nodes > 0).length);

const regionInputError = computed(() => {
  if (!form.multiRegionEnabled) return "";
  if (proxiesQuery.isError.value) {
    return "代理池地区列表加载失败，暂无法校验已选代理地区，请重试加载或先关闭多国家区域并发。";
  }
  if (!proxiesQuery.data.value) {
    return "正在加载代理池地区列表，请等待校验完成后再启动。";
  }
  if (validRegionCodes.value.length > 20) return "最多选择 20 个地区，请减少勾选。";
  if (form.includeDirectRegion) return "";
  if (enabledRegionCodes.value.length === 0) {
    return "当前代理池没有已启用的可用地区，且已关闭本机直连；请先到「代理节点池」启用节点或允许本机直连。";
  }
  if (!validRegionCodes.value.length) {
    return "请选择至少一个可用代理地区，或允许本机直连。";
  }
  return "";
});
const canStartRace = computed(() =>
  Boolean(requestMode.value) && permitted.value.length > 0 && effectiveGpuPriority.value.length > 0 &&
  !numericInputError.value && !regionInputError.value
);

const presets = computed(() => presetsQuery.data.value?.items ?? []);
const hasTaskList = computed(() => tasksQuery.data.value !== undefined);
const streamMode = computed(() => accountsQuery.data.value?.mode);
const currentTasks = computed(() => (tasksQuery.data.value?.items ?? []).filter(
  task => !streamMode.value || !task.mode || task.mode === streamMode.value
));
// 任务列表仅返回日志尾部。保留每个有效任务的最后状态，等服务器检查点追上实时回执。
const liveProgress = reactive(new Map<string, Map<string, Partial<RacerLogEntry>>>());
watch(currentTasks, rows => {
  const active = new Set<string>();
  for (const task of rows) {
    if (!isActiveRacerTask(task) || task.max_attempts !== 0 || task.zero_cu_t4) continue;
    active.add(task.id);
    if (!liveProgress.has(task.id)) liveProgress.set(task.id, new Map());
    const state = liveProgress.get(task.id)!;
    for (const entry of task.logs ?? []) {
      if (entry.task_id === task.id) recordRacerProgress(state, entry);
    }
  }
  for (const id of liveProgress.keys()) if (!active.has(id)) liveProgress.delete(id);
}, { immediate: true });
const tasks = computed(() => currentTasks.value.map(task => ({
  ...task, progress: racerProgress(task, liveProgress.get(task.id))
})));
const modeSwitchStale = ref(false);
watch(streamMode, (next, old) => {
  if (!old || old === next) return;
  selectedTaskId.value = null;
  resetTerminalClearState();
  seenStreamWatermarks.clear();
  modeSwitchStale.value = true;
  void tasksQuery.refetch().then((res) => {
    if (!res?.isError && streamMode.value === next) {
      modeSwitchStale.value = false;
    }
  });
});
watch(() => tasksQuery.dataUpdatedAt?.value, () => {
  if (!tasksQuery.isError.value && !tasksQuery.isFetching.value) {
    modeSwitchStale.value = false;
  }
});
const taskListModeMismatch = computed(() => {
  const data = tasksQuery.data.value as (ListTasksOutputBody & { mode?: string }) | undefined;
  if (!data || !streamMode.value) return false;
  if (data.mode && data.mode !== streamMode.value) return true;
  if (modeSwitchStale.value) return true;
  return (data.items ?? []).some((task) => Boolean(task.mode && task.mode !== streamMode.value));
});
const { counts, recordLog, recordTask } = useRacerConcurrency(tasks);
const runningTasks = computed(() => tasks.value.filter(isActiveRacerTask));
const runningTasksCount = computed(() =>
  taskListModeMismatch.value
    ? runningTasks.value.length
    : (tasksQuery.data.value?.running_count ?? runningTasks.value.length)
);
const selectedTask = computed(() => tasks.value.find(task => task.id === selectedTaskId.value));
const activeRunningTask = computed(() =>
  selectedTaskId.value ? (isActiveRacerTask(selectedTask.value) ? selectedTask.value : undefined) : runningTasks.value[0]
);

function willKeepWinner(task?: RacerTaskOut): boolean {
  return !!task?.pending_winner && task.max_attempts === 0 && !task.zero_cu_t4;
}
const stopAllDescription = computed(() => {
  if (tasksQuery.isError.value) return "当前无法确认任务数量。确定停止当前模式下全部正在竞速的任务？";
  const notice = runningTasks.value.some((task) => !isDrainingRacerTask(task) && willKeepWinner(task)) ? stopWinnerNotice : "";
  return `确定停止全部 ${stoppableCount.value} 个正在竞速的任务？${notice}`;
});

const draining = computed(() => isDrainingRacerTask(activeRunningTask.value));
const pendingWinnerDraining = computed(() => draining.value && Boolean(activeRunningTask.value?.pending_winner));
const drainingCount = computed(() => runningTasks.value.filter(isDrainingRacerTask).length);
const pendingWinnerDrainingCount = computed(() =>
  runningTasks.value.filter((task) => isDrainingRacerTask(task) && Boolean(task.pending_winner)).length
);
const normalDrainingCount = computed(() => Math.max(0, drainingCount.value - pendingWinnerDrainingCount.value));
// 若全库运行中任务数超过当前列表窗口内可见活跃任务数，明确标注超出近期 200 条窗口的较早持续任务，严禁与截断子集混算导致状态矛盾
const hiddenRunningCount = computed(() => Math.max(0, runningTasksCount.value - runningTasks.value.length));
const visibleStoppableCount = computed(() => Math.max(0, runningTasks.value.length - drainingCount.value));

const stoppableCount = computed(() => visibleStoppableCount.value + hiddenRunningCount.value);
const raceStatusLabel = computed(() => {
  if (!hasTaskList.value) return tasksQuery.isLoading.value ? "读取中" : "状态未知";
  if (!runningTasksCount.value) return "待命";
  const waiting = runningTasks.value.filter(task => task.progress.label);
  const racing = Math.max(0, visibleStoppableCount.value - waiting.length);
  return [
    racing ? `${racing} 任务竞速中` : "",
    waiting.length === 1 ? waiting[0].progress.label : waiting.length ? `${waiting.length} 等待中` : "",
    pendingWinnerDrainingCount.value ? `${pendingWinnerDrainingCount.value} 胜卡待登记` : "",
    normalDrainingCount.value ? `${normalDrainingCount.value} 收尾中` : "",
    hiddenRunningCount.value ? `另有 ${hiddenRunningCount.value} 个较早活跃任务` : ""
  ].filter(Boolean).join(" · ");
});

const wonTasks = computed(() => tasks.value.filter(isWonTask));
const winDurations = computed(() => new Map(wonTasks.value.map(task => [task.id, racerWinDuration(task)])));
const totalWonCount = computed(() =>
  taskListModeMismatch.value
    ? wonTasks.value.length
    : (tasksQuery.data.value?.won_count ?? wonTasks.value.length)
);
const latestWonTask = computed(() => wonTasks.value[0] ?? null);

function describeTask(t?: RacerTaskOut): string {
  if (!t) return "";
  const gpus = (t.gpu_priority ?? []).slice(0, 2).join(" / ");
  const regionsCount = t.region_codes?.length ?? 0;
  const channel = regionsCount > 0 ? `已选 ${regionsCount} 个区域` : "服务器直连";
  const name = runningTasksCount.value > 1 && gpus ? `${t.name} · ` : "";
  return `${name}${gpus || t.name} · ${channel}`;
}
const activePhase = computed(() => activeRunningTask.value?.progress);
const activeSummary = computed(() => describeTask(activeRunningTask.value));
const activeCounts = computed(() => activeRunningTask.value ? counts(activeRunningTask.value) : undefined);
const overviewSummary = computed(() => {
  const meter = activeCounts.value;
  if (!meter) return selectedTask.value ? `回看 · ${selectedTask.value.name}` : "";
  return [
    pendingWinnerDraining.value ? "正在核对胜卡补登记" : draining.value ? "核对在途申请与退卡回执" : meter.current == null ? "当前并发待更新" : `当前并发 ${meter.current} 路`,
    meter.peak == null ? "" : `峰值 ${meter.peak} 路`,
    activePhase.value?.reason ? maskRacerText(activePhase.value.reason) : activeSummary.value,
    activePhase.value?.isolated.length ? `${activePhase.value.isolated.length} 个账号等待核对` : "",
    activePhase.value?.rechecking?.length ? `${activePhase.value.rechecking.length} 个账号后台复查中` : ""
  ].filter(Boolean).join(" · ");
});
// 运行中的细节可能早于 SSE 回放窗口，已结束任务的列表摘要最多 12 条。
const selectedTaskActive = computed(() => isActiveRacerTask(selectedTask.value));
const historyKey = computed(() => selectedTask.value && (selectedTaskActive.value || (selectedTask.value.truncated ?? (selectedTask.value.logs?.length ?? 0) >= 12))
  ? selectedTask.value.id : "");
const taskLogsQuery = useQuery({
  queryKey: computed(() => ["racer-task-logs", historyKey.value, selectedTask.value?.mode, selectedTask.value?.status, selectedTask.value?.finished_at]),
  enabled: computed(() => Boolean(historyKey.value)),
  queryFn: ({ queryKey, signal }) => apiFetch<components["schemas"]["RacerTaskLogs"]>(
    `/api/racer/tasks/${encodeURIComponent(String(queryKey[1]))}/logs`, { signal }
  ),
  staleTime: computed(() => selectedTaskActive.value ? 0 : 60_000),
});
// 断档时重新读取当前任务。全部日志视图补回活跃任务及最新任务，随后与实时流按事件去重。
const recoveredLogs = ref<RacerLogEntry[]>([]);
let gapGeneration = 0;
async function recoverStreamGap(): Promise<void> {
  const generation = ++gapGeneration;
  const mode = streamMode.value;
  const selected = selectedTaskId.value;
  const fresh = await tasksQuery.refetch({ cancelRefetch: false });
  if (generation !== gapGeneration || streamMode.value !== mode || selected !== selectedTaskId.value) return;
  const targets = selected ? tasks.value.filter(task => task.id === selected)
    : tasks.value.filter((task, i) => i === 0 || isActiveRacerTask(task));
  const results = await Promise.allSettled(targets.map(task => queryClient.fetchQuery({
    queryKey: ["racer-task-logs", task.id, task.mode, task.status, task.finished_at],
    queryFn: ({ signal }) => apiFetch<components["schemas"]["RacerTaskLogs"]>(
      `/api/racer/tasks/${encodeURIComponent(task.id)}/logs`, { signal }
    ),
    staleTime: 0
  })));
  if (generation !== gapGeneration || streamMode.value !== mode || selected !== selectedTaskId.value) return;
  const recovered = results.flatMap((result, index) => result.status === "fulfilled"
    ? (result.value.logs ?? []).filter(log => log.task_id === targets[index].id && (!log.mode || log.mode === mode)) : []);
  recoveredLogs.value = recovered;
  for (const log of recovered) {
    recordLog(log);
    const state = log.task_id && liveProgress.get(log.task_id);
    if (state) recordRacerProgress(state, log);
  }
  if (fresh.isError || results.some(result => result.status === "rejected")) {
    ui.notify("error", "抢卡日志补拉未完成", "请重新打开对应任务查看保留的日志。");
  }
}
watch([streamMode, selectedTaskId, terminalClearToken], () => {
  gapGeneration++;
  recoveredLogs.value = [];
});
let streamOpened = false;
function refreshActiveTaskLogs(): void {
  if (streamOpened) void tasksQuery.refetch({ cancelRefetch: false });
  streamOpened = true;
  if (selectedTaskActive.value) void taskLogsQuery.refetch({ cancelRefetch: false });
}
watch(() => taskLogsQuery.data.value, data => {
  for (const entry of data?.logs ?? []) {
    if (entry.task_id === historyKey.value) recordLog(entry);
  }
}, { immediate: true });
const taskListWithHistory = computed(() => {
  const full = taskLogsQuery.data.value?.logs;
  if (!full || !historyKey.value) return tasks.value;
  return tasks.value.map(task => {
    if (task.id !== historyKey.value) return task;
    const merged = {
      ...task,
      truncated: taskLogsQuery.data.value?.truncated ?? full.length >= 500,
      logs: [...full.filter(entry => entry.task_id === task.id), ...(task.logs ?? [])]
    };
    return { ...merged, progress: racerProgress(merged, liveProgress.get(task.id)) };
  });
});
// 高频计数更新不重建历史日志，避免终端每次都排序、去重和滚动。
const taskRows = computed(() => taskListWithHistory.value.map(task => {
  const meter = counts(task);
  return task.in_flight === meter.current && task.peak_concurrency === meter.peak
    ? task : { ...task, in_flight: meter.current, peak_concurrency: meter.peak };
}));

// 保留原任务重试规则。指定账号须能按原参数重试，全池只需至少一个可用账号。
const retryBlocks = computed(() => {
  const reasons: Record<string, string> = {};
  const restricted: Record<string, Account[]> = {};
  const allById = new Map(allAccounts.value.map(acc => [acc.id, acc]));
  const checkedAt = accountsCheckedAt.value;
  for (const task of tasks.value) {
    if (isActiveRacerTask(task)) continue;
    if (!requestMode.value || (task.mode && task.mode !== requestMode.value)) {
      reasons[task.id] = "请先核对当前运行模式及对应的任务记录。";
      continue;
    }
    const ids = task.account_ids;
    const specified = !!ids?.length;
    const matched = specified ? ids.map(id => allById.get(id)).filter(
      (acc): acc is Account => !!acc && acc.role !== "storage"
    ) : accounts.value;
    const candidates = specified ? matched : healthyAccounts.value;
    const rawTiers = task.gpu_priority ?? [];
    const tiers = task.zero_cu_t4 ? ["T4"] : filterAcceptableGpuTiers(rawTiers, task.min_vram_gb ?? 0);
    const blocks: string[] = [];
    if (!task.zero_cu_t4 && rawTiers.length > 0 && tiers.length === 0) {
      blocks.push("原任务所选档位均低于最低显存要求");
    }
    if (task.zero_cu_t4 && !zeroCUAccounts.value.some(acc => ids?.includes(acc.id))) {
      blocks.push("原账号当前不符合零余额 T4 的申请条件");
    }
    if (specified) {
      if (matched.length !== ids.length) blocks.push("原任务指定账号已删除或已改为纯存储号");
    } else if (!candidates.length) {
      blocks.push("当前全池没有空闲账号");
    }
    const allDenied = tiers.length && candidates.length && !candidates.some(acc => hasTarget(acc, tiers));
    if (!specified && !blocks.length && !allDenied) continue;
    let blocked = blocks.length > 0 || Boolean(allDenied);
    const deniedAccounts: Account[] = [];
    for (const acc of matched) {
      const canCheck = specified && canRecheckOccupiedCLI(acc, requestMode.value, task.max_attempts, task.zero_cu_t4, checkedAt);
      const labels = canCheck ? [] : accountRestrictions(acc, checkedAt, task.zero_cu_t4);
      if (labels.length) blocked = true;
      if (tiers.length && !hasTarget(acc, tiers)) {
        labels.push(`${deniedFamilies(acc, tiers).join("、")} 无权限`);
        deniedAccounts.push(acc);
      }
      if (labels.length) blocks.push(`${maskAccountAlias(acc.alias, ui.privacyMask)} ${labels.join("、")}`);
    }
    // 有其他可用账号时，单个账号档位受限不妨碍按原参数启动。
    if (blocked && blocks.length) {
      reasons[task.id] = blocks.join("。") + "。";
      if (deniedAccounts.length) restricted[task.id] = deniedAccounts;
    }
  }
  return { reasons, restricted };
});
const retryBlockReasons = computed(() => retryBlocks.value.reasons);

const activeSeedLogs = computed<RacerLogEntry[]>(() => {
  if (suppressSeedLogs.value) return recoveredLogs.value.filter(isAfterTerminalClear);
  const picked = selectedTaskId.value
    ? taskListWithHistory.value.find(task => task.id === selectedTaskId.value) : tasks.value[0];
  return [...recoveredLogs.value, ...(picked?.logs ?? [])];
});

function toggleSelection(list: string[], id: string): void {
  const idx = list.indexOf(id);
  if (idx >= 0) list.splice(idx, 1);
  else list.push(id);
}

function toggleAccount(acc: Account): void {
  if (!canRaceNormally(acc, accountsCheckedAt.value) && !recheckIds.value.has(acc.id)) return;
  const ids = [...(selectedAccountIds.value ?? [])];
  toggleSelection(ids, acc.id);
  form.accountIds = ids;
}

function resetAccountPool(): void {
  form.accountIds = null;
}

function selectRecommendedRegions(): void {
  const enabled = regions.value.filter(r => r.enabled_nodes > 0);
  const nonLoop = form.includeDirectRegion ? enabled.filter(r => !r.self_loop_only) : enabled;
  const pool = nonLoop.length ? nonLoop : enabled;
  const rec = pool.filter(r => r.colab_recommended);
  form.regionCodes = (rec.length ? rec : pool)
    .sort((a, b) => b.healthy_nodes - a.healthy_nodes ||
      (a.best_latency_ms || Infinity) - (b.best_latency_ms || Infinity))
    .slice(0, 20).map(r => r.region_code);
}

// 同步监听代理池与 form.regionCodes（覆盖跨页草稿、?region= 路由注入与旧持久化草稿），及时清洗失效或全停用地区码
watch(
  [() => proxiesQuery.data.value, enabledRegionCodes, () => [...form.regionCodes]],
  ([overview, enabledCodes, currentCodes]) => {
    if (!overview) return;
    const cleaned = pruneUnavailableRegions(currentCodes, enabledCodes);
    const removedCodes = currentCodes.filter((code) => !cleaned.includes(code));
    const changed =
      cleaned.length !== currentCodes.length ||
      cleaned.some((code, idx) => code !== currentCodes[idx]);
    if (changed) {
      // 历史持久化草稿全部失效归零时，若有可用地区自动回填推荐地区；否则保留空态交由校验拦截（严禁退化直连）
      if (cleaned.length === 0 && hadSavedNonEmptyRegions.value && form.multiRegionEnabled && enabledCodes.length > 0) {
        hadSavedNonEmptyRegions.value = false;
        autoSelectedRegionsDone.value = true;
        selectRecommendedRegions();
        ui.notify("info", "已清理失效的历史代理地区", `原地区（${removedCodes.join(" / ")}）已不可用，已为您切换为当前推荐地区`);
        return;
      }
      hadSavedNonEmptyRegions.value = false;
      form.regionCodes = cleaned;
      if (removedCodes.length > 0) {
        ui.notify(
          "info",
          "已自动移除不可用的代理地区",
          `地区 ${removedCodes.join(" / ")} 不在当前已启用代理池中，已从勾选列表清除`
        );
      }
      return;
    }
    hadSavedNonEmptyRegions.value = false;
    if (autoSelectedRegionsDone.value || enabledCodes.length === 0) return;
    autoSelectedRegionsDone.value = true;
    if (form.multiRegionEnabled && form.regionCodes.length === 0) {
      selectRecommendedRegions();
    }
  },
  { immediate: true }
);

function isSceneMatched(scene: (typeof BUILTIN_QUICK_SCENES)[number]): boolean {
  return (
    form.gpuPriority.length === scene.tiers.length &&
    form.gpuPriority.every((t, i) => t === scene.tiers[i])
  );
}

function applyQuickScene(scene: (typeof BUILTIN_QUICK_SCENES)[number]): void {
  form.gpuPriority = [...scene.tiers];
  form.intervalSeconds = scene.interval;
  ui.notify("info", `已套用快捷场景「${scene.name}」`, `目标档位 ${scene.subtitle} · 探测间隔 ${scene.interval} 秒`);
}

function applyPreset(preset: PresetOut): void {
  const normalizedTiers = Array.from(
    new Set(
      (preset.gpu_tiers ?? [])
        .map((tier) => resolveGpuTierId(tier) || tier.trim())
        .filter(Boolean)
    )
  );
  form.gpuPriority = normalizedTiers;
  form.minVramGB = preset.min_vram_gb ?? 0;
  form.intervalSeconds = Math.max(0.5, Math.min(3600, Number(preset.poll_interval_seconds) || 5));
  form.maxAttempts = preset.continuous ? 0 : preset.max_rounds;
  form.accountIds = preset.account_ids?.length ? [...preset.account_ids] : null;
  ui.notify("info", `已套用预设「${preset.name}」`);
}

const TERMINAL_RACE_EVENTS = new Set([
  "won",
  "winner_locked",
  "winner_pending",
  "review_alert",
  "failed",
  "task_failed",
  "stopped",
  "task_cancelled",
  "task_resumed",
  "task_suspended",
  "account_resumed",
  "release_unconfirmed"
]);

function handleStreamEvent(ev: Partial<RacerLogEntry>): void {
  noteStreamWatermark(ev);
  recordLog(ev);
  const state = ev.task_id && liveProgress.get(ev.task_id);
  if (state) recordRacerProgress(state, ev);
  if (TERMINAL_RACE_EVENTS.has((ev.type || "").toLowerCase())) {
    void queryClient.invalidateQueries({ queryKey: ["racer-tasks"] });
    void queryClient.invalidateQueries({ queryKey: ["pool-nodes"] });
    void queryClient.invalidateQueries({ queryKey: ["accounts-summary"] });
  }
}

function deployWonTask(task: RacerTaskOut): void {
  if (!task.winner_node_id) return;
  draftStore.setDeployNodeDraft({
    nodeId: task.winner_node_id,
    nodeMode: task.mode,
    gpuType: task.winner_gpu_type || undefined,
    vramTotalGb: task.winner_vram_gb || undefined,
    sourceLabel: `抢卡胜出任务 ${task.name}`
  });
  void router.push("/recipes");
}
</script>

<template>
  <div class="racer-page">
    <QueryErrorBanner
      v-if="accountsQuery.isError.value"
      title="账号列表加载失败"
      :message="accountsQuery.error.value instanceof Error ? accountsQuery.error.value.message : undefined"
      :retrying="accountsQuery.isFetching.value"
      @retry="accountsQuery.refetch()"
    />
    <QueryErrorBanner
      v-if="tasksQuery.isError.value"
      :title="hasTaskList ? '抢卡任务刷新失败，当前显示上次读取的记录' : '抢卡任务列表读取失败'"
      :message="tasksQuery.error.value instanceof Error ? tasksQuery.error.value.message : undefined"
      :retrying="tasksQuery.isFetching.value"
      @retry="tasksQuery.refetch()"
    />
    <QueryErrorBanner
      v-if="fullMode && proxiesQuery.isError.value"
      title="代理池地区列表加载失败"
      :message="proxiesQuery.error.value instanceof Error ? proxiesQuery.error.value.message : undefined"
      :retrying="proxiesQuery.isFetching.value"
      @retry="proxiesQuery.refetch()"
    />
    <header class="race-header">
      <nav aria-label="申请方式" class="race-modes">
        <RouterLink v-for="link in modeLinks" :key="link.to" :to="link.to" custom v-slot="{ href, navigate }">
          <a :href="href" :aria-current="currentModeLink === link.to ? 'page' : undefined" @click="navigate">
            <component :is="link.icon" aria-hidden="true" />
            <span>{{ link.name }}</span>
          </a>
        </RouterLink>
      </nav>
      <div class="race-meta">
        <span role="status" aria-label="本次申请运行模式" class="request-badge" :class="{ live: requestMode === 'live' }">
          <span aria-hidden="true" />
          {{ requestMode === "live" ? "真实云端申请" : requestMode === "simulation" ? "演练申请" : "尚未确认申请模式" }}
        </span>
        <RouterLink to="/gpu-pool" class="nexus-btn-secondary">
          <Cpu aria-hidden="true" /> 查看显卡池 <ArrowUpRight aria-hidden="true" />
        </RouterLink>
      </div>
    </header>
    <div v-if="draftSourceBanner" class="draft-alert" role="status">
      <Bookmark aria-hidden="true" />
      <span>{{ draftSourceBanner }}</span>
      <button type="button" @click="draftSourceBanner = ''">知道了</button>
    </div>

    <RacerOverview v-if="fullMode"
      :has-tasks="hasTaskList" :running="runningTasksCount" :active-summary="overviewSummary"
      :wins="totalWonCount" :winner="latestWonTask?.winner_gpu_type"
      :accounts="healthyAccounts.length" :participating="participatingHealthy.length" :balance="totalComputeCu"
      :multi-region="form.multiRegionEnabled" :selected-regions="validRegionCodes.length"
      :healthy-regions="healthyRegionsCount" :regions="regions.length"
      :tasks-loading="tasksQuery.isLoading.value" :accounts-loading="accountsQuery.isLoading.value"
      :regions-loading="proxiesQuery.isLoading.value" :accounts-failed="accountsQuery.isError.value"
      :regions-failed="proxiesQuery.isError.value" />
    <QueryErrorBanner
      v-if="fullMode && presetsQuery.isError.value"
      title="保存的策略预设读取失败"
      :message="presetsQuery.error.value instanceof Error ? presetsQuery.error.value.message : undefined"
      :retrying="presetsQuery.isFetching.value"
      @retry="presetsQuery.refetch()"
    />
    <section v-if="fullMode" class="race-scenarios nexus-card" aria-label="抢卡方案">
      <h2><Layers aria-hidden="true" />{{ presets.length ? "我的策略预设" : "快捷抢卡场景" }}</h2>
      <div v-if="!presets.length" class="scene-list">
        <button v-for="scene in BUILTIN_QUICK_SCENES" :key="scene.id" type="button"
          class="quick-scene" :aria-pressed="isSceneMatched(scene)" @click="applyQuickScene(scene)">
          <span class="scene-icon" :class="scene.id"><component :is="scene.icon" aria-hidden="true" /></span>
          <span class="scene-name">{{ scene.name }}</span>
          <span class="scene-detail">{{ scene.subtitle }}</span>
          <Check aria-hidden="true" class="scene-selected" />
        </button>
      </div>
      <div v-else class="preset-list">
        <div v-for="preset in presets" :key="preset.id" class="preset">
          <button type="button" :title="preset.description || (preset.gpu_tiers ?? []).join(' → ')"
            @click="applyPreset(preset)">
            <Bookmark aria-hidden="true" />{{ preset.name }}
          </button>
          <button type="button" title="删除预设" aria-label="删除预设" @click="pendingDeletePreset = preset">
            <Trash2 aria-hidden="true" />
          </button>
        </div>
      </div>
      <button type="button" class="save-plan nexus-btn-secondary"
        :disabled="Boolean(numericInputError) || !form.gpuPriority.length || selectedAccountIds?.length === 0"
        @click="presetModalOpen = true">
        <BookmarkPlus aria-hidden="true" /> 保存当前方案
      </button>
    </section>

    <nav class="race-jump nexus-card" aria-label="抢卡页内导航">
      <button type="button" @click="jumpTo(configSection)"><SlidersHorizontal />抢卡配置</button>
      <button type="button" @click="jumpTo(terminalSection)"><Terminal />实时日志</button>
      <button type="button" :disabled="!hasTaskList && !tasksQuery.isLoading.value" @click="jumpTo(historySection)">
        <ListChecks />近期任务
      </button>
    </nav>

    <div class="race-columns">
      <div ref="configSection" class="config-section" tabindex="-1">
        <ZeroCUT4Form
          v-if="zeroCUMode"
          :accounts="zeroCUAccounts"
          :denied="zeroCUDenied"
          :syncing-account-ids="syncingAccountIds"
          @sync="syncAccount"
          :simulation="accountsQuery.data.value?.mode === 'simulation'"
          :loading="accountsQuery.isLoading.value"
          :unavailable="accountsQuery.isError.value"
          :pending="startMutation.isPending.value"
          :initial-account-id="zeroCUInitialAccountId"
          @submit="submitZeroCUT4"
        />
        <section v-else-if="singleMode" class="nexus-card single-request">
          <div class="race-config-header">
            <div class="panel-icon"><UserRound aria-hidden="true" /></div>
            <div>
              <h2>申请一台显卡</h2>
              <p>选一个账号和显卡型号，仅尝试一轮。申请成功后可前往显卡池查看。</p>
            </div>
          </div>
          <div class="single-fields">
            <label class="block space-y-1.5">
              <span id="single-account-label">算力账号</span>
              <select v-model="singleAccount" aria-labelledby="single-account-label" class="nexus-select min-h-11">
                <option value="" disabled>选择用于本次申请的账号</option>
                <option v-for="acc in accounts" :key="acc.id" :value="acc.id" :disabled="!canRaceNormally(acc, accountsCheckedAt)">
                  {{ maskAccountAlias(acc.alias, ui.privacyMask) }} · {{ accountRestrictions(acc, accountsCheckedAt).join(" · ") || balanceLabel(acc, true) }}
                </option>
              </select>
            </label>
            <p v-if="singleSelected && singleSelected.active_gpu_count > 0" role="status" class="text-xs text-nexus-muted">
              此账号已有显卡，请选择其他账号或先到<RouterLink to="/gpu-pool" class="text-nexus-accent underline">显卡池</RouterLink>释放。
            </p>
            <p v-else-if="accounts.length && !freeAccounts.length" role="status" class="text-xs text-nexus-muted">
              全部账号已有显卡，可到<RouterLink to="/gpu-pool" class="text-nexus-accent underline">显卡池</RouterLink>查看和释放。
            </p>
            <p v-else-if="zeroCUAccounts.length && (!singleSelected || !canStartSingle)" role="status" class="text-xs text-nexus-muted">
              已同步为 0 CU 的账号可在<RouterLink to="/racer?zero_cu_t4=1" class="text-nexus-accent underline">零余额档位</RouterLink>单次申请标准 T4。
            </p>
            <p v-else-if="singleSelected?.cli_web_oauth" class="text-xs leading-relaxed text-nexus-muted">云端未公开该账号的计算单元余额，控制台将通过云端公开接口申请显卡。</p>
            <p v-else-if="singleSelected?.cli_managed" class="text-xs leading-relaxed text-nexus-muted">原生命令行通道使用服务器直连。</p>
            <p v-else-if="singleSelected && publicBalanceUnreported(singleSelected)" class="text-xs leading-relaxed text-nexus-muted">云端未公开该账号的计算单元余额，提交时将先查询所选显卡是否可申请。</p>
            <RouterLink v-if="!accountsQuery.isLoading.value && !accounts.length" to="/accounts" class="text-sm text-nexus-accent underline">连接首个算力账号</RouterLink>
            <label class="block space-y-1.5">
              <span id="single-gpu-label">显卡型号</span>
              <select v-model="singleGpu" aria-labelledby="single-gpu-label" class="nexus-select min-h-11">
                <option v-for="gpu in GPU_TIERS" :key="gpu.id" :value="gpu.id"
                  :disabled="!!singleSelected && denied(singleSelected, gpu.id)">
                  {{ gpu.shortName }} ({{ gpu.vram }}){{ singleSelected && denied(singleSelected, gpu.id) ? " · 无权限" : "" }}
                </option>
              </select>
            </label>
            <HardwareRecheck v-if="singleSelected && singleExcluded.length" :account-id="singleSelected.id"
              :checked-at="singleSelected.entitlements?.hardware_checked_at" :pending="syncingAccountIds.has(singleSelected.id)"
              @sync="syncAccount(singleSelected.id)">
              <span class="text-amber-700 dark:text-amber-300">{{ singleExcluded.join("、") }} 无权限 · </span>
            </HardwareRecheck>
            <p v-if="singleSelected && requestMode === 'live' && gpuEligibility(singleSelected, singleGpu) === 'unknown'"
              role="status" class="text-xs text-nexus-muted">所选型号权限待核对，仍可尝试申请。</p>
            <div
              v-if="singleProG4Risk"
              role="status"
              data-testid="pro-g4-risk-banner"
              class="space-y-1.5 rounded-xl border border-amber-500/40 bg-amber-500/10 px-3 py-2.5 text-xs leading-relaxed text-amber-900 dark:text-amber-200"
            >
              <p class="font-medium">
                风险提示：当前账号属 Pro 档或无 H100 权限，Google 目前对 G4 优先放卡给 Pro+ / Ultra 订阅，单选 G4 易持续排队或返回无库存（不阻断本次尝试）。
              </p>
              <div class="flex flex-wrap items-center gap-2 text-[11px]">
                <button
                  type="button"
                  class="rounded-md border border-amber-600/35 bg-amber-500/15 px-2 py-0.5 font-medium hover:bg-amber-500/25"
                  @click="singleGpu = 'L4-24GB'"
                >
                  改选 L4-24GB
                </button>
                <button
                  type="button"
                  class="rounded-md border border-amber-600/35 bg-amber-500/15 px-2 py-0.5 font-medium hover:bg-amber-500/25"
                  @click="singleGpu = 'A100-40GB'"
                >
                  改选 A100-40GB
                </button>
              </div>
            </div>
            <button type="button" class="nexus-btn-primary min-h-11 w-full" :disabled="!canStartSingle || startMutation.isPending.value" @click="triggerStartRacer">
              <Play aria-hidden="true" class="h-4 w-4" />{{ startMutation.isPending.value ? "提交中…" : "提交单次申请" }}
            </button>
          </div>
        </section>

        <section v-else class="nexus-card race-config">
          <div class="race-config-header">
            <div class="panel-icon"><SlidersHorizontal aria-hidden="true" /></div>
            <div>
              <h2>竞速抢卡配置</h2>
              <p>按优先级轮询，首张显卡胜出后取消其余申请。</p>
            </div>
            <StatusBadge
              :label="raceStatusLabel"
              :tone="runningTasksCount > 0 ? 'info' : 'neutral'"
              :pulse="runningTasksCount > 0"
              dot size="xs"
            />
          </div>

          <div class="race-steps">
            <RacerGpuPriority
              v-model:gpu-priority="form.gpuPriority"
              v-model:minVramGB="form.minVramGB"
              v-model:interval-seconds="form.intervalSeconds"
              v-model:max-attempts="form.maxAttempts"
              :numeric-input-error="numericInputError"
            />

            <hr class="border-nexus-border/60" />

            <RacerAccountPicker
              :recheck-ids="recheckIds"
              :syncing-account-ids="syncingAccountIds"
              @sync="syncAccount"
              :accounts="accounts"
              :selected-account-ids="selectedAccountIds"
              :healthy-count="healthyAccounts.length"
              :has-zero-balance="zeroCUAccounts.length > 0"
              :participating-count="participating.length"
              :checked-at="accountsCheckedAt"
              :gpu-targets="requestMode === 'live' ? effectiveGpuPriority : []"
              :skipped-account-count="skippedAccountCount"
              :is-zero-accounts="isZeroAccounts"
              @toggle="toggleAccount"
              @reset="resetAccountPool"
            />
            <p v-if="permissionNote" role="status" data-testid="gpu-permission-note"
              class="rounded-lg px-3 py-2 text-xs leading-relaxed"
              :class="permitted.length ? 'bg-nexus-elevated/70 text-nexus-muted' : 'bg-amber-500/10 text-amber-800 dark:text-amber-200'">
              {{ permissionNote }}
            </p>
            <div
              v-if="proG4RiskAccounts.length > 0"
              role="status"
              data-testid="pro-g4-risk-banner"
              class="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-amber-500/40 bg-amber-500/10 px-3 py-2.5 text-xs leading-relaxed text-amber-900 dark:text-amber-200"
            >
              <span>
                风险提示：当前仅单选 G4，参与账号中有 <strong>{{ proG4RiskAccounts.length }}</strong> 个属 Pro 档或无 H100 权限，Google 当前对 G4 优先放卡给 Pro+ / Ultra，易持续排队返回无库存（不阻断启动，建议改用 Pro+ 账号或追加备选显卡）。
              </span>
              <button
                type="button"
                class="shrink-0 rounded-md border border-amber-600/35 bg-amber-500/15 px-2.5 py-1 text-[11px] font-medium hover:bg-amber-500/25"
                @click="appendFallbackTiersForG4"
              >
                一键追加 A100 / L4 备选
              </button>
            </div>

            <hr class="border-nexus-border/60" />

            <div class="space-y-3">
              <h3 class="race-step"><span>03</span>调度通道与保活策略</h3>
              <RacerRegionPicker
                :regions="regions"
                :input-error="regionInputError"
                :loading="proxiesQuery.isLoading.value"
                :load-error="proxiesQuery.isError.value"
                :multi-region-enabled="form.multiRegionEnabled"
                :region-codes="validRegionCodes"
                :include-direct-region="form.includeDirectRegion"
                :region-probe-concurrency="form.regionProbeConcurrency"
                :stagger-accounts="form.staggerAccounts"
                :stagger-eligible-count="permitted.length"
                :continuous-mode="form.maxAttempts === 0"
                :auto-keep-alive="form.autoKeepAlive"
                @update:multi-region-enabled="(v) => (form.multiRegionEnabled = v)"
                @toggle-region="(code) => toggleSelection(form.regionCodes, code)"
                @select-recommended="selectRecommendedRegions"
                @update:include-direct-region="(v) => (form.includeDirectRegion = v)"
                @update:region-probe-concurrency="(v) => (form.regionProbeConcurrency = v)"
                @update:stagger-accounts="(v) => (form.staggerAccounts = v)"
                @update:auto-keep-alive="(v) => (form.autoKeepAlive = v)"
                @manage-proxies="router.push('/proxies')"
                @retry-proxies="proxiesQuery.refetch()"
              />
            </div>

            <!-- 竞速中快捷状态条 -->
            <div
              v-if="activeRunningTask"
              class="active-race"
            >
              <span class="inline-flex min-w-0 items-center gap-1.5 font-medium">
                <span class="h-2 w-2 shrink-0 animate-pulse rounded-full bg-sky-500" />
                <span class="break-words">{{ activePhase?.label || (pendingWinnerDraining ? '胜卡待登记' : draining ? '收尾中' : activeRunningTask.status === 'queued' ? '排队中' : '竞速中') }} · {{ overviewSummary }}</span>
              </span>
              <button
                v-if="!draining"
                type="button"
                class="shrink-0 font-semibold text-rose-600 hover:underline dark:text-rose-400"
                :disabled="stopMutation.isPending.value"
                @click="stopMutation.mutate(activeRunningTask.id)"
              >
                立即停止
              </button>
            </div>

            <div
              v-else-if="hiddenRunningCount > 0"
              class="active-race"
              role="status"
            >
              <span class="inline-flex min-w-0 items-center gap-1.5 font-medium">
                <span class="h-2 w-2 shrink-0 animate-pulse rounded-full bg-amber-500" />
                <span class="break-words">当前还有 {{ hiddenRunningCount }} 个较早启动的活跃抢卡任务超出最近 200 条列表窗口，可清理已结束历史使其显现或点击「停止全部」统一终止。</span>
              </span>
            </div>

            <p v-if="willKeepWinner(activeRunningTask) && !draining" class="text-xs leading-relaxed text-nexus-muted" role="status">
              {{ stopWinnerNotice }}
            </p>

            <div class="race-submit">
              <button
                type="button"
                :disabled="!canStartRace || startMutation.isPending.value"
                class="nexus-btn-primary min-h-11 flex-1 font-semibold"
                @click="triggerStartRacer"
              >
                <Play class="h-4 w-4" aria-hidden="true" />
                {{
                  startMutation.isPending.value
                    ? "正在派发抢卡任务…"
                    : isZeroAccounts
                      ? "请先接入算力账号"
                      : "启动并发抢卡"
                }}
              </button>
              <button
                type="button"
                :disabled="stopMutation.isPending.value || (!tasksQuery.isError.value && stoppableCount === 0)"
                class="nexus-btn-danger min-h-11 shrink-0 whitespace-nowrap font-semibold"
                @click="confirmStopAllOpen = true"
              >
                <Square class="h-3.5 w-3.5" />
                停止全部
              </button>
            </div>
          </div>
        </section>

      </div>

      <div class="race-monitor">
        <div ref="terminalSection" class="terminal-section" tabindex="-1">
          <div v-if="historyKey && taskLogsQuery.isError.value" role="alert" class="history-error">
            <span>完整任务日志读取失败，当前显示已有记录。</span>
            <button type="button" class="nexus-btn-secondary" @click="taskLogsQuery.refetch()">重新加载</button>
          </div>
          <RacerLogTerminal
            v-if="streamMode === 'live' || streamMode === 'simulation'"
            :key="streamMode"
            :mode="streamMode"
            @stream-gap="recoverStreamGap"
            :seed-logs="activeSeedLogs"
            :win-durations="winDurations"
            :task-id="selectedTaskId"
            :task-name="selectedTask?.name"
            :running-count="selectedTaskId ? (activeRunningTask ? 1 : 0) : runningTasksCount"
            :active-summary="activeSummary"
            :in-flight="activeCounts?.current"
            :peak-concurrency="activeCounts?.peak"
            :queued="activeRunningTask?.status === 'queued'"
            :draining="draining"
            :pending-winner="pendingWinnerDraining"
            :waiting-label="activePhase?.label"
            :active-started-at="activeRunningTask?.created_at"
            :clearing="clearHistoryMutation.isPending.value"
            :clear-token="terminalClearToken"
            :privacy-targets="privacyTargets"
            @task-event="handleStreamEvent"
            @stream-ready="refreshActiveTaskLogs"
            @show-all="showAllTerminalLogs"
            @clear-events="clearHistoryMutation.mutate({ clear_events: true, clear_finished_tasks: false })"
          />
        </div>
        <div ref="historySection" v-if="hasTaskList || tasksQuery.isLoading.value" class="history-section" tabindex="-1">
          <RacerTaskList
            :tasks="taskRows"
            :win-durations="winDurations"
            :selected-task-id="selectedTaskId"
            :loading="tasksQuery.isLoading.value"
            :clearing="clearHistoryMutation.isPending.value"
            :stopping="stopMutation.isPending.value"
            :retrying-task-ids="retryingTaskIds"
            :retry-block-reasons="retryBlockReasons"
            :deleting-task-id="deletingTaskId"
            :privacy-targets="privacyTargets"
            @select="selectTaskForReplay"
            @stop="(id) => stopMutation.mutate(id)"
            @abandon="(id) => (pendingAbandon = id)"
            @retry="(task) => retryTaskMutation.mutate(task)"
            @delete-task="(task) => (pendingDeleteTask = task)"
            @deploy="deployWonTask"
            @clear-history="confirmClearTasksOpen = true"
          >
            <template #retry-recheck="{ taskId }">
              <HardwareRecheck v-for="acc in retryBlocks.restricted[taskId]" :key="acc.id" :account-id="acc.id"
                :checked-at="acc.entitlements?.hardware_checked_at" :pending="syncingAccountIds.has(acc.id)"
                @sync="syncAccount(acc.id)">
                {{ maskAccountAlias(acc.alias, ui.privacyMask) }} ·
              </HardwareRecheck>
            </template>
          </RacerTaskList>
        </div>
      </div>
    </div>

    <RacerPresetsModal
      v-if="presetModalOpen"
      v-model:open="presetModalOpen"
      :gpu-tiers="form.gpuPriority"
      :min-vram-gb="minVramGB"
      :poll-interval-seconds="form.intervalSeconds"
      :max-rounds="form.maxAttempts"
      :account-ids="selectedAccountIds"
      @saved="queryClient.invalidateQueries({ queryKey: ['racer-presets'] })"
    />

    <ConfirmActionModal
      :open="pendingDeletePreset !== null"
      title="确认删除抢卡预设"
      :description="`确定删除已保存的策略预设「${pendingDeletePreset?.name || ''}」？`"
      confirm-label="确认删除"
      :loading="deletePresetMutation.isPending.value"
      @update:open="(v) => { if (!v) pendingDeletePreset = null; }"
      @confirm="pendingDeletePreset && deletePresetMutation.mutate(pendingDeletePreset.id)"
    />

    <ConfirmActionModal
      :open="pendingAbandon !== null"
      title="放弃这张卡的补登记？"
      description="放弃后会结束本地补登记，不会停止云端实例。显卡可能仍在计费，请到 Colab「管理会话」核对。端点会保留在显卡池的未定位实例中。"
      confirm-label="确认放弃"
      :loading="abandonWinner.isPending.value"
      @update:open="(v) => { if (!v) pendingAbandon = null; }"
      @confirm="pendingAbandon && abandonWinner.mutate(pendingAbandon)"
    />
    <ConfirmActionModal
      :open="confirmStopAllOpen"
      title="停止全部抢卡任务"
      :description="stopAllDescription"
      confirm-label="确认停止"
      :loading="stopMutation.isPending.value"
      @update:open="(v) => (confirmStopAllOpen = v)"
      @confirm="stopMutation.mutate(undefined)"
    />
    <ConfirmActionModal
      :open="pendingDeleteTask !== null"
      title="删除抢卡历史记录"
      :description="`确定删除任务「${pendingDeleteTask?.name || ''}」的历史记录？删除后不可恢复。`"
      confirm-label="确认删除"
      :loading="deleteTaskMutation.isPending.value"
      @update:open="(v) => { if (!v) pendingDeleteTask = null; }"
      @confirm="pendingDeleteTask && deleteTaskMutation.mutate(pendingDeleteTask)"
    />
    <ConfirmActionModal
      :open="confirmClearTasksOpen"
      title="一键清空抢卡记录"
      description="确定清空全部已结束的近期竞速任务与实时事件流回放记录？"
      :bullets="['正在竞速中的任务将自动保留，不会被删除', '显卡池内已抢到的云端显卡与模型服务不受任何影响']"
      tone="warning"
      confirm-label="确认一键清空"
      :loading="clearHistoryMutation.isPending.value"
      @update:open="(v) => (confirmClearTasksOpen = v)"
      @confirm="clearHistoryMutation.mutate({ clear_events: true, clear_finished_tasks: true })"
    />
  </div>
</template>

<style scoped src="./racerPage.css"></style>
