<script setup lang="ts">
// 多区域并发抢卡指挥台：顶部四指标态势感知、快捷场景预设、三步精雕抢卡配置与深空实时事件流
import { computed, reactive, ref, watch } from "vue";
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
import { useRoute, useRouter } from "vue-router";
import { useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import {
  Activity,
  ArrowDown,
  ArrowUp,
  BookmarkPlus,
  Check,
  Flame,
  Globe,
  Play,
  ShieldCheck,
  Sparkles,
  Square,
  Terminal,
  Trash2,
  Trophy,
  Users,
  X,
  Zap
} from "lucide-vue-next";
import { ApiError, apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import ConfirmActionModal from "@/shared/components/ConfirmActionModal.vue";
import MetricCard from "@/shared/components/MetricCard.vue";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import { useDraftStore } from "@/shared/stores/draftStore";
import { useUiStore } from "@/shared/stores/uiStore";
import RacerLogTerminal from "./RacerLogTerminal.vue";
import RacerPresetsModal from "./RacerPresetsModal.vue";
import RacerRegionPicker from "./RacerRegionPicker.vue";
import RacerTaskList from "./RacerTaskList.vue";
import { isActiveRacerTask } from "./taskStatus";
import ZeroCUT4Form from "./ZeroCUT4Form.vue";

type AccountListSummary = components["schemas"]["AccountListSummary"];
type Account = components["schemas"]["AccountOut"];
type OverviewOut = components["schemas"]["OverviewOut"];
type ListPresetsOutputBody = components["schemas"]["ListPresetsOutputBody"];
type PresetOut = components["schemas"]["PresetOut"];
type ListTasksOutputBody = components["schemas"]["ListTasksOutputBody"] & {
  won_count?: number;
  running_count?: number;
};
type RacerTaskOut = components["schemas"]["RacerTaskOut"];
type StartRacerRequest = components["schemas"]["StartRacerRequest"];
type StopRacerResult = components["schemas"]["StopRacerResult"];
type ClearRacerHistoryRequest = components["schemas"]["ClearRacerHistoryRequest"];
type ClearRacerHistoryResult = components["schemas"]["ClearRacerHistoryResult"];
type DeletePresetOutputBody = components["schemas"]["DeletePresetOutputBody"];
type RacerLogEntry = components["schemas"]["RacerLogEntry"];

const GPU_TIERS = [
  { id: "G4-Blackwell-96GB", shortName: "G4-Blackwell", vram: "96 GB", badge: "旗舰" },
  { id: "H100-80GB", shortName: "H100", vram: "80 GB", badge: "算力王" },
  { id: "A100-80GB", shortName: "A100-80G", vram: "80 GB", badge: "大显存" },
  { id: "A100-40GB", shortName: "A100-40G", vram: "40 GB", badge: "主力" },
  { id: "L4-24GB", shortName: "L4", vram: "24 GB", badge: "性价比" },
  { id: "T4-16GB", shortName: "T4", vram: "16 GB", badge: "入门" }
];

const BUILTIN_QUICK_SCENES = [
  {
    id: "flagship",
    name: "旗舰满血",
    subtitle: "G4 / H100 / A100-80G",
    tiers: ["G4-Blackwell-96GB", "H100-80GB", "A100-80GB"],
    interval: 5
  },
  {
    id: "mainstream",
    name: "主力推理",
    subtitle: "G4 / A100-40G / L4",
    tiers: ["G4-Blackwell-96GB", "A100-40GB", "L4-24GB"],
    interval: 5
  },
  {
    id: "light",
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

const REGION_PREFS_KEY = "nexus_v2_racer_region_prefs";

interface RacerRegionPrefs {
  multiRegionEnabled?: boolean;
  regionCodes?: string[];
  includeDirectRegion?: boolean;
  regionProbeConcurrency?: number;
  autoKeepAlive?: boolean;
}

function readRegionPrefs(): RacerRegionPrefs | null {
  try {
    const raw = localStorage.getItem(REGION_PREFS_KEY);
    if (!raw) return null;
    const parsed = JSON.parse(raw) as unknown;
    if (!parsed || typeof parsed !== "object") return null;
    return parsed as RacerRegionPrefs;
  } catch {
    return null;
  }
}

function saveRegionPrefs(prefs: RacerRegionPrefs): void {
  try {
    localStorage.setItem(REGION_PREFS_KEY, JSON.stringify(prefs));
  } catch {
    // 无痕或存储受限时忽略持久化失败
  }
}

const initialPrefs = readRegionPrefs();
const hasSavedRegionCodes = Array.isArray(initialPrefs?.regionCodes);

const draftSourceBanner = ref("");
const presetModalOpen = ref(false);
const pendingDeletePreset = ref<PresetOut | null>(null);
const confirmClearTasksOpen = ref(false);
const confirmStopAllOpen = ref(false);
const pendingDeleteTask = ref<RacerTaskOut | null>(null);
const selectedTaskId = ref<string | null>(null);
const terminalSection = ref<HTMLElement | null>(null);
const singleMode = computed(() => route.query.single === "1");
const zeroCUMode = computed(() => route.query.zero_cu_t4 === "1");
const fullMode = computed(() => !singleMode.value && !zeroCUMode.value);
const modeLinks = [
  { name: "多区域抢卡", to: "/racer" },
  { name: "单账号单次", to: "/racer?single=1" },
  { name: "0 CU · 尝试 T4", to: "/racer?zero_cu_t4=1" }
];
const currentModeLink = computed(() => modeLinks[zeroCUMode.value ? 2 : singleMode.value ? 1 : 0].to);
const singleAccount = ref("");
const singleGpu = ref("T4-16GB");
const suppressSeedLogs = ref(false);
const terminalClearToken = ref(0);
const autoSelectedRegionsDone = ref(hasSavedRegionCodes);
const retryingTaskId = ref<string | null>(null);
const deletingTaskId = ref<string | null>(null);

const form = reactive({
  name: "多区域并发抢卡",
  gpuPriority: ["G4-Blackwell-96GB", "A100-40GB", "L4-24GB"] as string[],
  minVramGB: 0 as number | "",
  intervalSeconds: 5,
  maxAttempts: 0,
  // null 表示全池。手动取消最后一个账号后，保留空名单直到用户明确恢复全池。
  accountIds: null as string[] | null,
  multiRegionEnabled: initialPrefs?.multiRegionEnabled ?? true,
  regionCodes: Array.isArray(initialPrefs?.regionCodes) ? [...initialPrefs.regionCodes] : ([] as string[]),
  includeDirectRegion: initialPrefs?.includeDirectRegion ?? true,
  regionProbeConcurrency:
    typeof initialPrefs?.regionProbeConcurrency === "number" &&
    initialPrefs.regionProbeConcurrency >= 1 &&
    initialPrefs.regionProbeConcurrency <= 6
      ? Math.round(initialPrefs.regionProbeConcurrency)
      : 3,
  autoKeepAlive: initialPrefs?.autoKeepAlive ?? true
});

watch(
  () => [
    form.multiRegionEnabled,
    [...form.regionCodes],
    form.includeDirectRegion,
    form.regionProbeConcurrency,
    form.autoKeepAlive
  ],
  () => {
    saveRegionPrefs({
      multiRegionEnabled: form.multiRegionEnabled,
      regionCodes: [...form.regionCodes],
      includeDirectRegion: form.includeDirectRegion,
      regionProbeConcurrency: form.regionProbeConcurrency,
      autoKeepAlive: form.autoKeepAlive
    });
  },
  { deep: true }
);

const accountsQuery = useQuery({ queryKey: ["accounts-summary"], queryFn: () => apiFetch<AccountListSummary>("/api/accounts"), refetchInterval: 15_000 });
const requestMode = computed(() => {
  const mode = accountsQuery.data.value?.mode;
  return !accountsQuery.isError.value && (mode === "simulation" || mode === "live") ? mode : undefined;
});
const proxiesQuery = useQuery({ queryKey: ["proxies-overview"], queryFn: () => apiFetch<OverviewOut>("/api/proxies/overview") });
const presetsQuery = useQuery({ queryKey: ["racer-presets"], queryFn: () => apiFetch<ListPresetsOutputBody>("/api/racer/presets") });
const tasksQuery = useQuery({ queryKey: ["racer-tasks"], queryFn: () => apiFetch<ListTasksOutputBody>("/api/racer/tasks?limit=40"), refetchInterval: 6_000 });

function resolveGpuTierId(raw: string): string | null {
  const norm = raw.trim().toLowerCase();
  if (!norm) return null;
  const matched = GPU_TIERS.find(
    (t) =>
      t.id.toLowerCase() === norm ||
      t.shortName.toLowerCase() === norm ||
      t.id.toLowerCase().startsWith(norm)
  );
  return matched ? matched.id : null;
}

function parseQueryList(raw: unknown): string[] {
  const items: string[] = [];
  const list = Array.isArray(raw) ? raw : [raw];
  for (const item of list) {
    if (typeof item !== "string") continue;
    for (const part of item.split(",")) {
      const clean = part.trim();
      if (clean) items.push(clean);
    }
  }
  return Array.from(new Set(items));
}

// 实时响应跨页及原地抢卡草稿（根治已在 /racer 页内打开算力换算器点击「去抢卡」草稿被静默吞没问题）
watch(
  () => draftStore.racerDraft,
  (pending) => {
    if (!pending) return;
    const draft = draftStore.consumeRacerDraft();
    if (!draft) return;
    const parts: string[] = [];
    const resolvedTiers = draft.gpuTiers
      .map((t) => resolveGpuTierId(t) || t.trim())
      .filter(Boolean);
    if (resolvedTiers.length > 0) {
      form.gpuPriority = Array.from(new Set(resolvedTiers));
      if (singleMode.value) singleGpu.value = form.gpuPriority[0];
      parts.push(`显卡档位 ${form.gpuPriority.join(" / ")}`);
    }
    if (draft.accountIds) {
      form.accountIds = Array.from(new Set(draft.accountIds));
      if (singleMode.value) singleAccount.value = form.accountIds[0] ?? "";
      parts.push(`预选 ${form.accountIds.length} 个参与账号`);
    }
    if (draft.regionCodes && draft.regionCodes.length > 0) {
      form.regionCodes = Array.from(new Set(draft.regionCodes.map((r) => r.toUpperCase())));
      form.multiRegionEnabled = true;
      parts.push(`探测区域 ${form.regionCodes.join(" / ")}`);
    }
    const baseLabel = draft.sourceLabel || "来源页面快捷直达";
    draftSourceBanner.value = parts.length > 0 ? `${baseLabel}（已预填：${parts.join(" · ")}）` : baseLabel;
  },
  { immediate: true }
);

// 支持通过路由查询参数（?gpu=&account=&accounts=&region=）直达预选，消费后清理 URL 避免刷新重复覆盖
watch(
  () => [route.query.gpu, route.query.account, route.query.accounts, route.query.region] as const,
  ([rawGpu, rawAccount, rawAccounts, rawRegion]) => {
    const gpuList = parseQueryList(rawGpu)
      .map((g) => resolveGpuTierId(g))
      .filter((g): g is string => Boolean(g));
    const accountList = Array.from(new Set([...parseQueryList(rawAccount), ...parseQueryList(rawAccounts)]));
    const regionList = parseQueryList(rawRegion).map((r) => r.toUpperCase());
    if (gpuList.length === 0 && accountList.length === 0 && regionList.length === 0) return;

    const parts: string[] = [];
    if (gpuList.length > 0) {
      form.gpuPriority = gpuList;
      if (singleMode.value) singleGpu.value = gpuList[0];
      parts.push(`显卡档位 ${gpuList.join(" / ")}`);
    }
    if (accountList.length > 0) {
      form.accountIds = accountList;
      if (singleMode.value) singleAccount.value = accountList[0];
      parts.push(`预选 ${accountList.length} 个参与账号`);
    }
    if (regionList.length > 0) {
      form.regionCodes = regionList;
      form.multiRegionEnabled = true;
      parts.push(`探测区域 ${regionList.join(" / ")}`);
    }
    draftSourceBanner.value = `快捷直达预填完成（${parts.join(" · ")}）`;

    const cleanQuery = { ...route.query };
    delete cleanQuery.gpu;
    delete cleanQuery.account;
    delete cleanQuery.accounts;
    delete cleanQuery.region;
    void router.replace({ query: cleanQuery });
  },
  { immediate: true }
);

const minVramGB = computed(() => form.minVramGB === "" ? 0 : form.minVramGB);
const numericInputError = computed(() => {
  if (!Number.isFinite(minVramGB.value) || minVramGB.value < 0 || minVramGB.value > 128) {
    return "最低显存须为 0 至 128 GB。";
  }
  if (!Number.isFinite(form.intervalSeconds) || form.intervalSeconds < 1 || form.intervalSeconds > 3600) {
    return "轮询间隔须为 1 至 3600 秒。";
  }
  if (!Number.isInteger(form.maxAttempts) || form.maxAttempts < 0 || form.maxAttempts > 100000) {
    return "最大轮数须为 0 至 100000 的整数，填 0 表示持续抢卡。";
  }
  return "";
});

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
  if (mixedPublicAccounts.value) throw new Error("请单独选择一个通过云端公开接口申请的账号");
  if (numericInputError.value) throw new Error(numericInputError.value);
  if (regionInputError.value) throw new Error(regionInputError.value);
  const useRegions = !directOnly.value && form.multiRegionEnabled && form.regionCodes.length > 0;
  return {
    name: form.name.trim() || "多区域并发抢卡",
    gpu_priority: [...form.gpuPriority],
    min_vram_gb: minVramGB.value,
    interval_seconds: form.intervalSeconds,
    max_attempts: form.maxAttempts,
    account_ids: selectedAccountIds.value ?? undefined,
    multi_region_enabled: useRegions,
    region_codes: useRegions ? [...form.regionCodes] : undefined,
    include_direct_region: !useRegions || form.includeDirectRegion,
    region_probe_concurrency: !useRegions ? 1 : Math.max(1, Math.min(6, Math.round(form.regionProbeConcurrency || 3))),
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
    suppressSeedLogs.value = false;
    selectedTaskId.value = task.id;
    ui.notify("success", request.zero_cu_t4 ? "已提交零余额 T4 申请" : "抢卡任务已启动", `任务号 ${task.id}`);
    void queryClient.invalidateQueries({ queryKey: ["racer-tasks"] });
  },
  onError: (err) => {
    ui.notify("error", "启动抢卡失败", err instanceof Error ? err.message : "");
    return refreshAfterRequestError(err);
  },
  onSettled: () => {
    startDispatchLocked = false;
  }
});

function triggerStartRacer(): void {
  if (zeroCUMode.value || !(singleMode.value ? canStartSingle.value : canStartRace.value)) return;
  dispatchStart(buildRequest());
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
  onSuccess: (res) => {
    ui.notify("info", res.message || `已停止 ${res.stopped_count} 个抢卡任务`);
    void queryClient.invalidateQueries({ queryKey: ["racer-tasks"] });
  },
  onError: (err) => ui.notify("error", "停止抢卡失败", err instanceof Error ? err.message : "")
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
    retryingTaskId.value = task.id;
    return apiFetch<RacerTaskOut>(`/api/racer/tasks/${encodeURIComponent(task.id)}/retry`, {
      method: "POST"
    });
  },
  onSuccess: (newTask) => {
    suppressSeedLogs.value = false;
    selectedTaskId.value = newTask.id;
    ui.notify("success", "已按原策略重新派发抢卡", `新任务号 ${newTask.id}`);
    void queryClient.invalidateQueries({ queryKey: ["racer-tasks"] });
  },
  onError: (err) => {
    ui.notify("error", "重试抢卡失败", err instanceof Error ? err.message : "");
    return refreshAfterRequestError(err);
  },
  onSettled: () => {
    retryingTaskId.value = null;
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
  suppressSeedLogs.value = false;
  selectedTaskId.value = taskId;
  terminalSection.value?.scrollIntoView({ block: "start" });
}

const accounts = computed(() => (accountsQuery.data.value?.items ?? []).filter((a) => a.role !== "storage"));
const freeAccounts = computed(() => accounts.value.filter((acc) => acc.active_gpu_count === 0));
const healthyAccounts = computed(() => freeAccounts.value.filter(canRaceNormally));
const zeroCUAccounts = computed(() => {
  const mode = requestMode.value;
  if (!mode) return [];
  const checkedAt = accountsQuery.dataUpdatedAt.value;
  return freeAccounts.value.filter((acc) =>
    acc.status === "active" && acc.cu_balance_reported && acc.cu_balance === 0 &&
    (!acc.cooldown_until || Date.parse(acc.cooldown_until) <= checkedAt) &&
    (mode === "simulation" || (acc.cli_managed && !acc.cli_web_oauth))
  );
});
const singleSelected = computed(() => accounts.value.find((acc) => acc.id === singleAccount.value));
const canStartSingle = computed(() => requestMode.value && singleSelected.value && canRaceNormally(singleSelected.value));

function canRaceNormally(acc: Account): boolean {
  return acc.active_gpu_count === 0 && acc.status === "active" && !(acc.cu_balance_reported && acc.cu_balance <= 0);
}

function publicBalanceUnreported(acc: Account): boolean {
  return acc.cu_balance_reported === false && (!acc.cli_managed || acc.cli_web_oauth);
}
function balanceLabel(acc: Account, single: boolean): string {
  if (acc.cu_balance_reported === false && acc.cli_web_oauth) return "余额未公开";
  if (acc.cu_balance_reported === false) return acc.cli_managed ? "待同步" : "未公开";
  return single ? `${acc.cu_balance.toFixed(1)} 计算单元` : `${acc.cu_balance.toFixed(0)} 计算单元`;
}
function accountChannelTag(acc: Account): string {
  if (acc.cli_managed && !acc.cli_web_oauth) return "CLI多区域";
  if (acc.cli_web_oauth) return "公开直连";
  return "多区域";
}

const participating = computed(() => {
  const ids = form.accountIds;
  return ids === null ? healthyAccounts.value : healthyAccounts.value.filter((acc) => ids.includes(acc.id));
});
const selectedAccountIds = computed(() =>
  form.accountIds === null ? null : participating.value.map((acc) => acc.id)
);
const skippedAccountCount = computed(() =>
  form.accountIds === null ? 0 : form.accountIds.length - participating.value.length
);
const participatingHealthy = computed(() => participating.value.filter((acc) => acc.status === "active"));
const hasNativeCLI = computed(() => accountsQuery.data.value?.mode === "live" &&
  participating.value.some((acc) => acc.cli_managed && !acc.cli_web_oauth));

const totalComputeCu = computed(() => participatingHealthy.value.reduce(
  (sum, acc) => sum + (acc.cu_balance_reported === false ? 0 : acc.cu_balance),
  0
));
const selectedPublicAccount = computed(() => form.accountIds !== null && participating.value.some(publicBalanceUnreported));
const directOnly = computed(() => selectedPublicAccount.value);
const mixedPublicAccounts = computed(() => selectedPublicAccount.value && participating.value.length > 1);
const regionInputError = computed(() =>
  !directOnly.value && form.multiRegionEnabled && !form.regionCodes.length && !form.includeDirectRegion
    ? "请选择至少一个地区，或允许本机直连。" : ""
);
const canStartRace = computed(() =>
  Boolean(requestMode.value) && participating.value.length > 0 && !mixedPublicAccounts.value && form.gpuPriority.length > 0 &&
  !numericInputError.value && !regionInputError.value
);

const regions = computed(() => proxiesQuery.data.value?.regions ?? []);
const healthyRegionsCount = computed(() => regions.value.filter((r) => r.healthy_nodes > 0).length);
const presets = computed(() => presetsQuery.data.value?.items ?? []);
const hasTaskList = computed(() => tasksQuery.data.value !== undefined);
const tasks = computed(() => tasksQuery.data.value?.items ?? []);
const runningTasks = computed(() => tasks.value.filter(isActiveRacerTask));
const runningTasksCount = computed(
  () => tasksQuery.data.value?.running_count ?? runningTasks.value.length
);
const activeRunningTask = computed(() => runningTasks.value[0] ?? null);

const wonTasks = computed(() =>
  tasks.value.filter((t) => {
    const st = (t.status || "").toLowerCase();
    return st === "won" || st === "succeeded" || st === "completed" || Boolean(t.winner_gpu_type);
  })
);
const totalWonCount = computed(() => tasksQuery.data.value?.won_count ?? wonTasks.value.length);
const latestWonTask = computed(() => wonTasks.value[0] ?? null);

function describeTask(t?: RacerTaskOut | null): string {
  if (!t) return "";
  const gpus = (t.gpu_priority ?? []).slice(0, 2).join(" / ");
  const regionsCount = t.region_codes?.length ?? 0;
  const channel = regionsCount > 0 ? `${regionsCount} 区域并发` : "服务器直连";
  return `${gpus || t.name} · ${channel}`;
}
const activeTerminalSummary = computed(() => describeTask(activeRunningTask.value));
const selectedTask = computed(() => tasks.value.find((task) => task.id === selectedTaskId.value));
// 运行中的细节可能早于 SSE 回放窗口，已结束任务的列表摘要最多 12 条。
const selectedTaskActive = computed(() => isActiveRacerTask(selectedTask.value));
const historyKey = computed(() => selectedTask.value && (selectedTaskActive.value || (selectedTask.value.logs?.length ?? 0) >= 12)
  ? selectedTask.value.id : "");
const taskLogsQuery = useQuery({
  queryKey: computed(() => ["racer-task-logs", historyKey.value, selectedTask.value?.mode, selectedTask.value?.status]),
  enabled: computed(() => Boolean(historyKey.value)),
  queryFn: ({ queryKey, signal }) => apiFetch<components["schemas"]["RacerTaskLogs"]>(
    `/api/racer/tasks/${encodeURIComponent(String(queryKey[1]))}/logs`, { signal }
  ),
  staleTime: computed(() => selectedTaskActive.value ? 0 : 60_000),
});
function refreshActiveTaskLogs(): void {
  if (selectedTaskActive.value) void taskLogsQuery.refetch({ cancelRefetch: false });
}
const taskListWithHistory = computed(() => {
  const full = taskLogsQuery.data.value?.logs;
  if (!full || !historyKey.value) return tasks.value;
  return tasks.value.map(task => task.id === historyKey.value
    ? { ...task, logs: [...full, ...(task.logs ?? [])] } : task);
});

const retryBlockReasons = computed(() => {
  const reasons: Record<string, string> = {};
  const occupied = accounts.value.filter((acc) => acc.active_gpu_count > 0);
  for (const task of tasks.value) {
    if (isActiveRacerTask(task)) continue;
    if (task.zero_cu_t4 && accountsQuery.data.value && !zeroCUAccounts.value.some((acc) => task.account_ids?.includes(acc.id))) {
      reasons[task.id] = "原账号当前不符合零余额 T4 的申请条件。";
    } else if (task.account_ids?.length) {
      const aliases = occupied.filter((acc) => task.account_ids?.includes(acc.id)).map((acc) => acc.alias);
      if (aliases.length) reasons[task.id] = `${aliases.join("、")} 已有显卡，请重新选择参与账号。`;
    } else if (accountsQuery.data.value && !healthyAccounts.value.length) {
      reasons[task.id] = "当前全池没有空闲账号。";
    }
    if (!reasons[task.id] && (!requestMode.value || (task.mode && task.mode !== requestMode.value))) {
      reasons[task.id] = "请先核对当前运行模式及对应的任务记录。";
    }
  }
  return reasons;
});

const terminalRunningTask = computed(() => {
  if (!selectedTaskId.value) return activeRunningTask.value;
  return runningTasks.value.find((task) => task.id === selectedTaskId.value);
});

const activeSeedLogs = computed<RacerLogEntry[]>(() => {
  if (suppressSeedLogs.value) return [];
  const picked = selectedTaskId.value
    ? taskListWithHistory.value.find(task => task.id === selectedTaskId.value) : tasks.value[0];
  return picked?.logs ?? [];
});

function gpuTierIndex(id: string): number {
  return form.gpuPriority.indexOf(id);
}

function toggleGpuTier(id: string): void {
  const idx = form.gpuPriority.indexOf(id);
  if (idx >= 0) form.gpuPriority.splice(idx, 1);
  else form.gpuPriority.push(id);
}

function moveGpuTier(id: string, delta: -1 | 1): void {
  const idx = form.gpuPriority.indexOf(id);
  const next = idx + delta;
  if (idx < 0 || next < 0 || next >= form.gpuPriority.length) return;
  const copy = [...form.gpuPriority];
  [copy[idx], copy[next]] = [copy[next], copy[idx]];
  form.gpuPriority = copy;
}

function toggleSelection(list: string[], id: string): void {
  const idx = list.indexOf(id);
  if (idx >= 0) list.splice(idx, 1);
  else list.push(id);
}

function toggleAccount(acc: Account): void {
  if (!canRaceNormally(acc)) return;
  const ids = [...(selectedAccountIds.value ?? [])];
  toggleSelection(ids, acc.id);
  form.accountIds = ids;
}

function selectRecommendedRegions(): void {
  const rec = regions.value
    .filter((r) => r.colab_recommended && r.enabled_nodes > 0)
    .map((r) => r.region_code);
  form.regionCodes = rec.length > 0 ? rec : regions.value.filter((r) => r.enabled_nodes > 0).map((r) => r.region_code);
}

// 首次加载代理池健康地区时自动预选推荐区域，避免小白默认状态静默退化回直连
watch(
  regions,
  (list) => {
    if (autoSelectedRegionsDone.value || list.length === 0) return;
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
  form.gpuPriority = [...(preset.gpu_tiers ?? [])];
  form.minVramGB = preset.min_vram_gb ?? 0;
  form.intervalSeconds = preset.poll_interval_seconds;
  form.maxAttempts = preset.continuous ? 0 : preset.max_rounds;
  form.accountIds = preset.account_ids?.length ? [...preset.account_ids] : null;
  ui.notify("info", `已套用预设「${preset.name}」`);
}

const TERMINAL_RACE_EVENTS = new Set([
  "won",
  "winner_locked",
  "failed",
  "task_failed",
  "stopped",
  "task_cancelled",
  "release_unconfirmed"
]);

function handleStreamEvent(ev: RacerLogEntry): void {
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
    gpuType: task.winner_gpu_type || undefined,
    vramTotalGb: task.winner_vram_gb || undefined,
    sourceLabel: `抢卡胜出任务 ${task.name}`
  });
  void router.push("/recipes");
}
</script>

<template>
  <div class="space-y-5">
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
    <div class="flex flex-wrap items-center gap-2">
      <nav aria-label="申请方式" class="flex flex-wrap gap-1 rounded-xl border border-nexus-border bg-nexus-surface p-1 text-xs sm:w-fit">
        <RouterLink
          v-for="link in modeLinks"
          :key="link.to"
          :to="link.to"
          custom
          v-slot="{ href, navigate }"
        >
          <a :href="href" :aria-current="currentModeLink === link.to ? 'page' : undefined"
             class="inline-flex min-h-9 items-center justify-center rounded-lg px-3 font-medium"
             :class="currentModeLink === link.to ? 'bg-sky-500/12 text-sky-700 dark:text-sky-300' : 'text-nexus-muted hover:bg-nexus-elevated'"
             @click="navigate">{{ link.name }}</a>
        </RouterLink>
      </nav>
      <span role="status" aria-label="本次申请运行模式" class="text-xs text-nexus-muted">
        {{ requestMode === "live" ? "真实云端申请" : requestMode === "simulation" ? "演练申请" : "尚未确认申请模式" }}
      </span>
    </div>
    <!-- 来源页预填提示横幅 -->
    <div
      v-if="draftSourceBanner"
      class="flex flex-wrap items-center justify-between gap-2 rounded-2xl border border-sky-500/35 bg-sky-500/10 px-4 py-2.5 text-xs text-sky-700 dark:text-sky-300"
    >
      <span>{{ draftSourceBanner }}</span>
      <button type="button" class="font-medium underline" @click="draftSourceBanner = ''">知道了</button>
    </div>

    <!-- 顶部 4 格调度态势概览 -->
    <div v-if="fullMode" class="grid grid-cols-1 gap-3.5 sm:grid-cols-2 xl:grid-cols-4">
      <MetricCard
        label="当前竞速状态"
        :value="!hasTaskList ? '状态未知' : runningTasksCount > 0 ? runningTasksCount : '待命'"
        :unit="runningTasksCount > 0 ? '个任务' : ''"
        :subtitle="!hasTaskList ? '' : runningTasksCount > 0 ? activeTerminalSummary : '配置好显卡与账号即可启动秒级探测'"
        :loading="tasksQuery.isLoading.value"
        :tone="runningTasksCount > 0 ? 'sky' : 'default'"
      >
        <template #icon><Activity class="h-4 w-4" /></template>
      </MetricCard>

      <MetricCard
        label="可用算力账号"
        :value="healthyAccounts.length"
        unit="个空闲"
        :subtitle="`可调度余额约 ${totalComputeCu.toFixed(1)} 计算单元 · 本轮参与 ${participatingHealthy.length} 个`"
        :loading="accountsQuery.isLoading.value"
        tone="emerald"
        clickable
        @click="router.push('/accounts')"
      >
        <template #icon><Users class="h-4 w-4" /></template>
      </MetricCard>

      <MetricCard
        label="探测加速通道"
        :value="directOnly ? '直连' : form.multiRegionEnabled ? form.regionCodes.length : '直连'"
        :unit="directOnly ? '公开接口' : form.multiRegionEnabled ? '个区域' : '单路'"
        :subtitle="directOnly ? '云端公开接口由平台自动分配运行区域' : `代理池健康区域 ${healthyRegionsCount} / ${regions.length} 个`"
        :loading="proxiesQuery.isLoading.value"
        tone="indigo"
        clickable
        @click="router.push('/proxies')"
      >
        <template #icon><Globe class="h-4 w-4" /></template>
      </MetricCard>

      <MetricCard
        label="近期抢卡战绩"
        :value="hasTaskList ? totalWonCount : '—'"
        :unit="hasTaskList ? '次胜出' : ''"
        :subtitle="!hasTaskList ? '' : latestWonTask?.winner_gpu_type ? `最近锁定 ${latestWonTask.winner_gpu_type}` : '首胜即自动取消冗余探测防双扣费'"
        :loading="tasksQuery.isLoading.value"
        tone="amber"
      >
        <template #icon><Trophy class="h-4 w-4" /></template>
      </MetricCard>
    </div>

    <!-- 快捷抢卡场景与自存策略预设条 -->
    <QueryErrorBanner
      v-if="fullMode && presetsQuery.isError.value"
      title="保存的策略预设读取失败"
      :message="presetsQuery.error.value instanceof Error ? presetsQuery.error.value.message : undefined"
      :retrying="presetsQuery.isFetching.value"
      @retry="presetsQuery.refetch()"
    />
    <div v-if="fullMode" class="nexus-card flex flex-wrap items-center justify-between gap-3 px-4 py-3 text-xs">
      <div class="flex flex-wrap items-center gap-2">
        <span class="inline-flex items-center gap-1.5 font-semibold text-nexus-text">
          <Flame class="h-3.5 w-3.5 text-amber-500" />
          {{ presets.length > 0 ? "我的策略预设" : "快捷抢卡场景" }}
        </span>

        <template v-if="presets.length === 0">
          <button
            v-for="scene in BUILTIN_QUICK_SCENES"
            :key="scene.id"
            type="button"
            class="inline-flex items-center gap-1.5 rounded-xl border px-3 py-1.5 text-[11px] transition-all"
            :class="
              isSceneMatched(scene)
                ? 'border-sky-500/55 bg-sky-500/14 font-semibold text-sky-700 shadow-sm dark:text-sky-300'
                : 'border-nexus-border bg-nexus-elevated/80 text-nexus-text hover:border-sky-500/40 hover:bg-sky-500/8'
            "
            @click="applyQuickScene(scene)"
          >
            <Sparkles class="h-3 w-3 shrink-0 text-sky-500" />
            <span>{{ scene.name }}</span>
            <span class="hidden text-[10px] font-normal text-nexus-muted sm:inline">· {{ scene.subtitle }}</span>
          </button>
        </template>

        <div
          v-for="preset in presets"
          :key="preset.id"
          class="inline-flex items-center gap-1 rounded-xl border border-nexus-border bg-nexus-elevated py-1 pl-3 pr-1.5 transition hover:border-sky-500/40"
        >
          <button
            type="button"
            class="font-medium text-nexus-text hover:text-sky-600 dark:hover:text-sky-400"
            :title="preset.description || (preset.gpu_tiers ?? []).join(' → ')"
            @click="applyPreset(preset)"
          >
            {{ preset.name }}
          </button>
          <button
            type="button"
            class="rounded-md p-0.5 text-nexus-muted transition hover:bg-rose-500/10 hover:text-rose-500"
            title="删除预设"
            @click="pendingDeletePreset = preset"
          >
            <Trash2 class="h-3 w-3" />
          </button>
        </div>
      </div>

      <button type="button" class="nexus-btn-secondary py-1.5" :disabled="Boolean(numericInputError) || !form.gpuPriority.length || selectedAccountIds?.length === 0" @click="presetModalOpen = true">
        <BookmarkPlus class="h-3.5 w-3.5 text-amber-500" />
        保存当前方案
      </button>
    </div>

    <!-- 主体双栏（宽屏 5:7 黄金比例，左右自然流畅随页滚动不截断） -->
    <div class="grid items-start gap-5 xl:grid-cols-12">
      <ZeroCUT4Form
        v-if="zeroCUMode"
        :accounts="zeroCUAccounts"
        :simulation="accountsQuery.data.value?.mode === 'simulation'"
        :loading="accountsQuery.isLoading.value"
        :unavailable="accountsQuery.isError.value"
        :pending="startMutation.isPending.value"
        class="xl:col-span-5"
        @submit="submitZeroCUT4"
      />
      <!-- 单账号单次申请精简视图 -->
      <section v-else-if="singleMode" class="nexus-card space-y-4 p-5 text-sm xl:col-span-5">
        <div>
          <h2 class="text-base font-semibold">申请一台显卡</h2>
          <p class="mt-1 text-xs leading-relaxed text-nexus-muted">选一个账号和显卡型号，仅尝试一轮。申请成功后可在「显卡池」查看或停止节点。</p>
        </div>
        <label class="block space-y-1.5">
          <span id="single-account-label">算力账号</span>
          <select v-model="singleAccount" aria-labelledby="single-account-label" class="nexus-input">
            <option value="" disabled>选择用于本次申请的账号</option>
            <option v-for="acc in accounts" :key="acc.id" :value="acc.id" :disabled="!canRaceNormally(acc)">
              {{ acc.alias }} · {{ acc.active_gpu_count > 0 ? `已有显卡 · ${acc.active_gpu_count} 张` : balanceLabel(acc, true) }}
            </option>
          </select>
        </label>
        <p v-if="singleSelected && singleSelected.active_gpu_count > 0" role="status" class="text-xs text-nexus-muted">
          此账号已有显卡，请选择其他账号或先到<RouterLink to="/gpu-pool" class="text-sky-600 underline">显卡池</RouterLink>释放。
        </p>
        <p v-else-if="accounts.length && !freeAccounts.length" role="status" class="text-xs text-nexus-muted">
          全部账号已有显卡，可到<RouterLink to="/gpu-pool" class="text-sky-600 underline">显卡池</RouterLink>查看和释放。
        </p>
        <p v-else-if="zeroCUAccounts.length && (!singleSelected || !canStartSingle)" role="status" class="text-xs text-nexus-muted">
          已同步为 0 CU 的账号可在<RouterLink to="/racer?zero_cu_t4=1" class="text-sky-600 underline">零余额档位</RouterLink>单次申请标准 T4。
        </p>
        <p v-else-if="singleSelected?.cli_web_oauth" class="text-xs leading-relaxed text-nexus-muted">云端未公开该账号的计算单元余额，控制台将通过云端公开接口申请显卡。</p>
        <p v-else-if="singleSelected?.cli_managed" class="text-xs leading-relaxed text-nexus-muted">原生命令行通道使用服务器直连。</p>
        <p v-else-if="singleSelected && publicBalanceUnreported(singleSelected)" class="text-xs leading-relaxed text-nexus-muted">云端未公开该账号的计算单元余额，提交时将先查询所选显卡是否可申请。</p>
        <RouterLink v-if="!accountsQuery.isLoading.value && !accounts.length" to="/accounts" class="text-sm text-sky-600 underline">连接首个算力账号</RouterLink>
        <label class="block space-y-1.5">
          <span id="single-gpu-label">显卡型号</span>
          <select v-model="singleGpu" aria-labelledby="single-gpu-label" class="nexus-input">
            <option v-for="gpu in GPU_TIERS" :key="gpu.id" :value="gpu.id">{{ gpu.shortName }} ({{ gpu.vram }})</option>
          </select>
        </label>
        <button type="button" class="nexus-btn-primary" :disabled="!canStartSingle || startMutation.isPending.value" @click="triggerStartRacer">
          {{ startMutation.isPending.value ? "提交中…" : "提交单次申请" }}
        </button>
      </section>

      <!-- 完整三步精雕竞速配置面板（随页面自然流畅滚动，绝不吸顶截断底部按钮） -->
      <section v-else class="nexus-card relative overflow-hidden p-5 text-xs xl:col-span-5">
        <span
          aria-hidden="true"
          class="pointer-events-none absolute inset-x-0 top-0 h-[2px] bg-gradient-to-r from-sky-500/75 via-indigo-500/60 to-transparent"
        />

        <!-- 标题头 -->
        <div class="mb-4 flex items-center justify-between gap-2">
          <div class="flex items-center gap-2.5">
            <div class="flex h-8 w-8 items-center justify-center rounded-xl bg-gradient-to-br from-amber-400/20 to-sky-500/20 text-amber-500">
              <Zap class="h-4 w-4" />
            </div>
            <div>
              <h2 class="text-sm font-semibold leading-tight text-nexus-text">竞速抢卡配置</h2>
              <p class="text-[11px] text-nexus-muted">多档位按优先级轮询 · 首胜自动释放冗余</p>
            </div>
          </div>
          <StatusBadge
            :label="!hasTaskList ? (tasksQuery.isLoading.value ? '读取中' : '状态未知') : runningTasksCount > 0 ? `${runningTasksCount} 任务竞速中` : '待命'"
            :tone="runningTasksCount > 0 ? 'info' : 'neutral'"
            :pulse="runningTasksCount > 0"
            dot
            size="xs"
          />
        </div>

        <div class="space-y-4">
          <!-- 步骤 01：显卡档位与显存门槛 -->
          <div class="space-y-2.5">
            <div class="flex items-center justify-between">
              <span class="inline-flex items-center gap-1.5 font-semibold text-nexus-text">
                <span class="inline-flex h-4 w-4 items-center justify-center rounded-md bg-sky-500/15 font-mono text-[10px] text-sky-600 dark:text-sky-400">01</span>
                显卡档位优先级
              </span>
              <span class="text-[11px] text-nexus-muted">点击勾选 · 可下方调序</span>
            </div>

            <div class="grid grid-cols-2 gap-2.5">
              <button
                v-for="tier in GPU_TIERS"
                :key="tier.id"
                type="button"
                :aria-pressed="gpuTierIndex(tier.id) >= 0"
                class="group relative flex min-w-0 flex-col items-start rounded-xl border px-3 py-2.5 text-left transition-all"
                :class="
                  gpuTierIndex(tier.id) >= 0
                    ? 'border-blue-500/60 bg-blue-500/10 shadow-sm ring-1 ring-blue-500/20'
                    : 'border-nexus-border bg-nexus-elevated/70 hover:border-blue-500/35 hover:bg-nexus-elevated'
                "
                @click="toggleGpuTier(tier.id)"
              >
                <div class="flex w-full items-center justify-between gap-2">
                  <span
                    class="whitespace-nowrap text-xs font-semibold"
                    :class="gpuTierIndex(tier.id) >= 0 ? 'text-blue-700 dark:text-blue-300' : 'text-nexus-text'"
                  >
                    {{ tier.shortName }}
                  </span>
                  <span
                    v-if="gpuTierIndex(tier.id) >= 0"
                    class="inline-flex h-4 shrink-0 min-w-[1.25rem] items-center justify-center rounded-full bg-gradient-to-b from-blue-600 to-indigo-600 px-1.5 font-mono text-[10px] font-bold text-white"
                  >
                    #{{ gpuTierIndex(tier.id) + 1 }}
                  </span>
                  <span
                    v-else
                    class="shrink-0 whitespace-nowrap rounded-md border border-nexus-border/70 bg-nexus-surface/80 px-1.5 py-0.5 text-[10px] font-medium text-nexus-muted"
                  >
                    {{ tier.badge }}
                  </span>
                </div>
                <span class="num-tabular mt-1 text-[11px] text-nexus-muted">显存 {{ tier.vram }}</span>
              </button>
            </div>

            <!-- 选中顺序微调条 -->
            <div v-if="form.gpuPriority.length > 0" class="flex flex-wrap items-center gap-1.5 rounded-xl border border-nexus-border/75 bg-nexus-elevated/50 px-2.5 py-2">
              <span class="text-[10px] font-medium text-nexus-muted">顺序：</span>
              <div
                v-for="(tid, idx) in form.gpuPriority"
                :key="tid"
                class="inline-flex items-center gap-1 rounded-lg border border-sky-500/30 bg-nexus-surface py-1 pl-2 pr-1 font-mono text-[11px] text-nexus-text shadow-sm num-tabular sm:py-0.5"
              >
                <span class="font-semibold text-sky-600 dark:text-sky-400">#{{ idx + 1 }}</span>
                <span>{{ tid }}</span>
                <button
                  type="button"
                  :disabled="idx === 0"
                  title="上移优先级"
                  aria-label="上移优先级"
                  class="inline-flex h-8 w-8 items-center justify-center rounded-lg text-nexus-muted transition hover:bg-nexus-elevated hover:text-sky-500 disabled:opacity-25 sm:h-6 sm:w-6"
                  @click="moveGpuTier(tid, -1)"
                >
                  <ArrowUp class="h-3.5 w-3.5 sm:h-3 sm:w-3" />
                </button>
                <button
                  type="button"
                  :disabled="idx === form.gpuPriority.length - 1"
                  title="下移优先级"
                  aria-label="下移优先级"
                  class="inline-flex h-8 w-8 items-center justify-center rounded-lg text-nexus-muted transition hover:bg-nexus-elevated hover:text-sky-500 disabled:opacity-25 sm:h-6 sm:w-6"
                  @click="moveGpuTier(tid, 1)"
                >
                  <ArrowDown class="h-3.5 w-3.5 sm:h-3 sm:w-3" />
                </button>
                <button
                  type="button"
                  title="移出队列"
                  aria-label="移出队列"
                  class="inline-flex h-8 w-8 items-center justify-center rounded-lg text-nexus-muted transition hover:bg-rose-500/10 hover:text-rose-500 sm:h-6 sm:w-6"
                  @click="toggleGpuTier(tid)"
                >
                  <X class="h-3.5 w-3.5 sm:h-3 sm:w-3" />
                </button>
              </div>
            </div>

            <div class="grid grid-cols-2 gap-3 pt-0.5 sm:grid-cols-3">
              <div>
                <label for="racer-min-vram" class="mb-1 block text-[11px] font-medium text-nexus-muted">最低显存</label>
                <div class="relative">
                  <input id="racer-min-vram" v-model.number="form.minVramGB" type="number" min="0" max="128" step="any"
                    aria-describedby="racer-min-vram-hint" class="nexus-input py-1.5 pl-3 pr-8 font-mono num-tabular" />
                  <span class="pointer-events-none absolute right-2.5 top-1/2 -translate-y-1/2 text-[10px] text-nexus-muted">GB</span>
                </div>
                <span id="racer-min-vram-hint" class="text-[10px] text-nexus-muted">0 或留空均不限</span>
              </div>
              <div>
                <label for="racer-interval" class="mb-1 block text-[11px] font-medium text-nexus-muted">轮询间隔</label>
                <div class="relative">
                  <input id="racer-interval" v-model.number="form.intervalSeconds" type="number" min="1" max="3600" step="any" class="nexus-input py-1.5 pl-3 pr-8 font-mono num-tabular" />
                  <span class="pointer-events-none absolute right-2.5 top-1/2 -translate-y-1/2 text-[10px] text-nexus-muted">秒</span>
                </div>
              </div>
              <div>
                <label for="racer-rounds" class="mb-1 block text-[11px] font-medium text-nexus-muted">最大轮数</label>
                <div class="relative">
                  <input id="racer-rounds" v-model.number="form.maxAttempts" type="number" min="0" max="100000" step="1" class="nexus-input py-1.5 pl-3 pr-12 font-mono" />
                  <span class="pointer-events-none absolute right-2.5 top-1/2 -translate-y-1/2 text-[10px] text-nexus-muted">0=持续</span>
                </div>
              </div>
            </div>
            <p v-if="numericInputError" role="alert" class="text-xs text-rose-600 dark:text-rose-400">{{ numericInputError }}</p>
          </div>

          <hr class="border-nexus-border/60" />

          <!-- 步骤 02：参与算力账号 -->
          <div class="space-y-2">
            <div class="flex flex-wrap items-center justify-between gap-2">
              <span class="inline-flex items-center gap-1.5 font-semibold text-nexus-text">
                <span class="inline-flex h-4 w-4 items-center justify-center rounded-md bg-emerald-500/15 font-mono text-[10px] text-emerald-600 dark:text-emerald-400">02</span>
                参与算力账号
              </span>
              <div class="flex items-center gap-2 text-[11px]">
                <span class="text-nexus-muted">
                  {{ selectedAccountIds === null ? `默认全池 ${healthyAccounts.length} 个` : `已指定 ${selectedAccountIds.length} 个` }}
                </span>
                <button
                  v-if="form.accountIds !== null"
                  type="button"
                  class="font-medium text-sky-600 hover:underline dark:text-sky-400"
                  @click="form.accountIds = null"
                >
                  恢复全池
                </button>
              </div>
            </div>

            <!-- 零账号引导卡片（消除空白洞，一步直达账号接入） -->
            <div
              v-if="isZeroAccounts"
              data-testid="racer-zero-account-guide"
              class="flex flex-col gap-2.5 rounded-xl border border-dashed border-amber-500/40 bg-amber-500/8 p-3.5 text-xs"
            >
              <div class="space-y-1">
                <div class="font-semibold text-nexus-text">尚未接入可用算力账号</div>
                <p class="text-[11px] leading-relaxed text-nexus-muted">
                  多区域抢卡需要至少 1 个算力账号发起探测；请先前往「账号」通过原生命令行授权接入，或在仿真演练模式下手动建档体验。
                </p>
              </div>
              <div class="flex flex-wrap items-center gap-2">
                <button
                  type="button"
                  class="nexus-btn-primary py-1.5 text-[11px]"
                  @click="router.push('/accounts')"
                >
                  前往接入首个账号 →
                </button>
              </div>
            </div>

            <div v-else class="flex flex-wrap gap-1.5">
              <button
                v-for="acc in accounts"
                :key="acc.id"
                type="button"
                :disabled="!canRaceNormally(acc)"
                :aria-pressed="selectedAccountIds?.includes(acc.id) ?? false"
                class="inline-flex items-center gap-1.5 rounded-xl border px-2.5 py-1.5 text-[11px] transition-all disabled:cursor-not-allowed disabled:border-dashed disabled:text-nexus-muted"
                :class="
                  selectedAccountIds?.includes(acc.id)
                    ? 'border-sky-500/55 bg-sky-500/12 font-medium text-sky-700 shadow-sm dark:text-sky-300'
                    : 'border-nexus-border bg-nexus-elevated/75 text-nexus-text hover:border-sky-500/35'
                "
                @click="toggleAccount(acc)"
              >
                <span
                  class="h-1.5 w-1.5 shrink-0 rounded-full"
                  :class="acc.active_gpu_count > 0 || acc.status !== 'active' ? 'bg-amber-400' : 'bg-emerald-500'"
                />
                <span class="font-semibold">{{ acc.alias }}</span>
                <span v-if="acc.active_gpu_count > 0" class="rounded-md bg-amber-500/12 px-1.5 py-0.5 font-medium text-amber-800 dark:text-amber-300">
                  已有显卡 · {{ acc.active_gpu_count }} 张
                </span>
                <span v-else class="font-mono text-[10px] text-nexus-muted">{{ balanceLabel(acc, false) }}</span>
                <span
                  class="rounded-md px-1.5 py-[2px] text-[9px] font-medium"
                  :class="
                    acc.cli_managed && !acc.cli_web_oauth
                      ? 'bg-sky-500/12 text-sky-700 dark:text-sky-300'
                      : 'bg-indigo-500/10 text-indigo-600 dark:text-indigo-300'
                  "
                >
                  {{ accountChannelTag(acc) }}
                </span>
                <Check v-if="selectedAccountIds?.includes(acc.id)" class="h-3 w-3 shrink-0 text-sky-500" />
              </button>
            </div>

            <p v-if="zeroCUAccounts.length && !participating.length" role="status" class="text-[11px] leading-relaxed text-nexus-muted">
              已同步为 0 CU 的账号可在<RouterLink to="/racer?zero_cu_t4=1" class="text-sky-600 underline">零余额档位</RouterLink>单次申请标准 T4。
            </p>
            <p v-else-if="accounts.length && !participating.length" role="status" class="text-[11px] leading-relaxed text-nexus-muted">
              {{ form.accountIds === null ? "当前没有可参与抢卡的空闲账号。" : "指定范围内没有可参与的空闲账号，请重新选择或恢复全池。" }}
              <RouterLink to="/gpu-pool" class="text-sky-600 underline dark:text-sky-400">查看显卡池</RouterLink>
            </p>
            <p v-else-if="skippedAccountCount" role="status" class="text-[11px] leading-relaxed text-nexus-muted">
              已跳过 {{ skippedAccountCount }} 个已占用或不可用的指定账号。
            </p>
            <p v-if="mixedPublicAccounts" role="alert" class="rounded-lg border border-amber-500/30 bg-amber-500/10 px-2.5 py-1.5 text-[11px] text-amber-700 dark:text-amber-300">
              请单独选择一个通过云端公开接口申请的账号。
            </p>
            <p v-else-if="accounts.some(publicBalanceUnreported)" class="text-[11px] leading-relaxed text-nexus-muted">
              通过云端公开接口直接申请的账号需单独选择，也可使用
              <RouterLink to="/racer?single=1" class="text-sky-600 underline dark:text-sky-400">单账号单次申请</RouterLink>。
            </p>
          </div>

          <hr class="border-nexus-border/60" />

          <!-- 步骤 03：调度通道与保活 -->
          <div class="space-y-2">
            <span class="inline-flex items-center gap-1.5 font-semibold text-nexus-text">
              <span class="inline-flex h-4 w-4 items-center justify-center rounded-md bg-indigo-500/15 font-mono text-[10px] text-indigo-600 dark:text-indigo-400">03</span>
              调度通道与保活策略
            </span>

            <div
              v-if="directOnly"
              class="space-y-2.5 rounded-2xl border border-sky-500/30 bg-gradient-to-br from-sky-500/8 via-nexus-elevated/70 to-indigo-500/8 p-3.5"
            >
              <div class="flex items-start gap-2.5">
                <div class="mt-0.5 flex h-6 w-6 shrink-0 items-center justify-center rounded-lg bg-sky-500/15 text-sky-600 dark:text-sky-400">
                  <Terminal class="h-3.5 w-3.5" />
                </div>
                <div class="space-y-0.5 leading-relaxed">
                  <div class="font-semibold text-nexus-text">云端公开接口直连通道</div>
                  <p class="text-[11px] text-nexus-muted">
                    通过云端公开接口直接查询显卡资格并申请，由平台自动分配运行区域。
                  </p>
                </div>
              </div>
              <label class="inline-flex cursor-pointer select-none items-center gap-1.5 border-t border-sky-500/15 pt-2 text-[11px] font-medium text-nexus-text">
                <input v-model="form.autoKeepAlive" type="checkbox" class="h-3.5 w-3.5 rounded accent-emerald-600" />
                <ShieldCheck class="h-3.5 w-3.5 text-emerald-500" />
                胜出自动开启保活守护
              </label>
            </div>

            <RacerRegionPicker
              v-else
              :regions="regions"
              :has-native-cli="hasNativeCLI"
              :input-error="regionInputError"
              :multi-region-enabled="form.multiRegionEnabled"
              :region-codes="form.regionCodes"
              :include-direct-region="form.includeDirectRegion"
              :region-probe-concurrency="form.regionProbeConcurrency"
              :auto-keep-alive="form.autoKeepAlive"
              @update:multi-region-enabled="(v) => (form.multiRegionEnabled = v)"
              @toggle-region="(code) => toggleSelection(form.regionCodes, code)"
              @select-recommended="selectRecommendedRegions"
              @update:include-direct-region="(v) => (form.includeDirectRegion = v)"
              @update:region-probe-concurrency="(v) => (form.regionProbeConcurrency = v)"
              @update:auto-keep-alive="(v) => (form.autoKeepAlive = v)"
              @manage-proxies="router.push('/proxies')"
            />
          </div>

          <!-- 竞速中快捷状态条 -->
          <div
            v-if="activeRunningTask"
            class="flex items-center justify-between gap-2 rounded-xl border border-sky-500/30 bg-sky-500/10 px-3 py-2 text-[11px] text-sky-700 dark:text-sky-300"
          >
            <span class="inline-flex min-w-0 items-center gap-1.5 font-medium">
              <span class="h-2 w-2 shrink-0 animate-pulse rounded-full bg-sky-500" />
              <span class="truncate">竞速中：{{ activeTerminalSummary }}</span>
            </span>
            <button
              type="button"
              class="shrink-0 font-semibold text-rose-600 hover:underline dark:text-rose-400"
              @click="stopMutation.mutate(activeRunningTask.id)"
            >
              立即停止
            </button>
          </div>

          <!-- 底部主行动栏（零账号禁用防撞报错 + 同步双击锁防重复派发） -->
          <div class="flex items-center gap-2.5 pt-0.5">
            <button
              type="button"
              :disabled="!canStartRace || startMutation.isPending.value"
              class="nexus-btn-primary flex-1 py-2.5 text-xs font-semibold shadow-md shadow-sky-500/20"
              @click="triggerStartRacer"
            >
              <Play class="h-4 w-4" />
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
              :disabled="stopMutation.isPending.value || (!tasksQuery.isError.value && runningTasksCount === 0)"
              class="nexus-btn-danger shrink-0 whitespace-nowrap py-2.5 font-semibold"
              @click="confirmStopAllOpen = true"
            >
              <Square class="h-3.5 w-3.5" />
              停止全部
            </button>
          </div>
        </div>
      </section>

      <!-- 右侧：深空实时事件流终端 + 近期竞速任务 -->
      <div class="min-w-0 space-y-5 xl:col-span-7">
        <div ref="terminalSection" class="scroll-mt-16">
          <div v-if="historyKey && taskLogsQuery.isError.value" role="alert" class="flex items-center gap-2 text-xs text-amber-700 dark:text-amber-300">
            <span>完整任务日志读取失败，当前显示已有记录。</span>
            <button type="button" class="nexus-btn-secondary" @click="taskLogsQuery.refetch()">重新加载</button>
          </div>
          <RacerLogTerminal
            :seed-logs="activeSeedLogs"
            :task-id="selectedTaskId"
            :task-name="selectedTask?.name"
            :running-count="selectedTaskId ? (terminalRunningTask ? 1 : 0) : runningTasksCount"
            :active-summary="describeTask(terminalRunningTask)"
            :queued="terminalRunningTask?.status === 'queued'"
            :active-started-at="terminalRunningTask?.created_at"
            :clearing="clearHistoryMutation.isPending.value"
            :clear-token="terminalClearToken"
            @task-event="handleStreamEvent"
            @stream-ready="refreshActiveTaskLogs"
            @show-all="selectedTaskId = null"
            @clear-events="clearHistoryMutation.mutate({ clear_events: true, clear_finished_tasks: false })"
          />
        </div>
        <RacerTaskList
          v-if="hasTaskList || tasksQuery.isLoading.value"
          :tasks="taskListWithHistory"
          :selected-task-id="selectedTaskId"
          :loading="tasksQuery.isLoading.value"
          :clearing="clearHistoryMutation.isPending.value"
          :retrying-task-id="retryingTaskId"
          :retry-block-reasons="retryBlockReasons"
          :deleting-task-id="deletingTaskId"
          @select="selectTaskForReplay"
          @stop="(id) => stopMutation.mutate(id)"
          @retry="(task) => retryTaskMutation.mutate(task)"
          @delete-task="(task) => (pendingDeleteTask = task)"
          @deploy="deployWonTask"
          @clear-history="confirmClearTasksOpen = true"
        />
      </div>
    </div>

    <RacerPresetsModal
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
      :open="confirmStopAllOpen"
      title="停止全部抢卡任务"
      :description="tasksQuery.isError.value ? '当前无法确认任务数量。确定停止当前模式下全部正在竞速的任务？' : `确定立即停止全部 ${runningTasksCount} 个正在竞速的任务？已分到的运行时会按规则释放。`"
      confirm-label="确认停止"
      :loading="stopMutation.isPending.value"
      @update:open="(v) => (confirmStopAllOpen = v)"
      @confirm="stopMutation.mutate(undefined); confirmStopAllOpen = false"
    />
    <ConfirmActionModal
      :open="pendingDeleteTask !== null"
      title="删除抢卡历史记录"
      :description="`确定删除任务「${pendingDeleteTask?.name || ''}」的历史记录？删除后不可恢复。`"
      confirm-label="确认删除"
      :loading="deleteTaskMutation.isPending.value"
      @update:open="(v) => { if (!v) pendingDeleteTask = null; }"
      @confirm="pendingDeleteTask && deleteTaskMutation.mutate(pendingDeleteTask); pendingDeleteTask = null"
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
