import * as stopReceipts from "../src/shared/api/stopReceipts.ts";
// 波次 2A（16/18）前端抢卡、账号、代理、显卡池、在线模型部署与配方模块全量 20 项修复专属行为回归测试
import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { runInNewContext } from "node:vm";
import ts from "typescript";
import * as vue from "vue";
import { parse as parseSfc, compileTemplate } from "vue/compiler-sfc";
import { renderToString } from "vue/server-renderer";
import * as formatUtil from "../src/shared/utils/format.ts";
import * as manualSync from "../src/features/accounts/manualSync.ts";
import * as accountPlans from "../src/features/accounts/accountPlans.ts";
import * as gpuEligibility from "../src/features/accounts/gpuEligibility.ts";
import * as safeStorageUtil from "../src/shared/utils/safeStorage.ts";
import * as racerAccounts from "../src/features/racer/racerAccounts.ts";
import * as taskStatus from "../src/features/racer/taskStatus.ts";
import * as deployProgress from "../src/features/recipes/deployProgress.ts";
import * as vramEstimate from "../src/features/recipes/vramEstimate.ts";
import * as deploymentKeySync from "../src/features/deployments/deploymentKeySync.ts";

const readSrc = (rel) => readFileSync(new URL("../src/" + rel, import.meta.url), "utf8");

const iconStub = vue.defineComponent({ name: "IconStub", render: () => null });
const iconProxy = new Proxy({}, { get: () => iconStub });
const passthroughComponent = (name) =>
  vue.defineComponent({
    name,
    inheritAttrs: false,
    setup(_, { slots, attrs }) {
      return () => vue.h("div", { "data-stub": name, ...attrs }, slots.default ? slots.default() : []);
    }
  });

function makeFakeMutation() {
  return (opts) => {
    const isPending = vue.ref(false);
    const data = vue.ref(undefined);
    const variables = vue.ref(undefined);
    return {
      isPending,
      data,
      variables,
      mutationFn: opts.mutationFn,
      onSuccess: opts.onSuccess,
      onError: opts.onError,
      onSettled: opts.onSettled,
      async mutate(vars) {
        variables.value = vars;
        isPending.value = true;
        try {
          const res = await opts.mutationFn(vars);
          data.value = res;
          opts.onSuccess?.(res, vars);
          opts.onSettled?.(res, null, vars);
          return res;
        } catch (err) {
          opts.onError?.(err, vars);
          opts.onSettled?.(undefined, err, vars);
          return undefined;
        } finally {
          isPending.value = false;
        }
      }
    };
  };
}

function runTranspiled(code, imports = {}, globals = {}) {
  const exports = {};
  const { outputText } = ts.transpileModule(code, {
    compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.CommonJS }
  });
  runInNewContext(outputText, {
    console,
    Date,
    Math,
    Number,
    String,
    Array,
    Object,
    Set,
    Map,
    RegExp,
    Error,
    Promise,
    URL,
    URLSearchParams,
    Blob,
    DOMException,
    Event,
    EventTarget,
    AbortController,
    AbortSignal,
    TextEncoder,
    Uint8Array,
    crypto: globalThis.crypto,
    performance,
    setTimeout,
    clearTimeout,
    setInterval,
    clearInterval,
    ...globals,
    exports,
    require(name) {
      if (Object.hasOwn(imports, name)) return imports[name];
      if (name === "@/shared/api/stopReceipts") return stopReceipts;
      if (name === "@/shared/lazyModule") return { lazyModule: (_n, load) => load };
      if (name === "@/shared/stores/authStore") return { useAuthStore: () => vue.reactive({ runtimeMode: "live" }) };
      if (name === "./manualSync") return manualSync;
      if (name === "./accountPlans") return accountPlans;
      if (name === "./gpuEligibility" || name === "../accounts/gpuEligibility") return gpuEligibility;
      if (name === "@/shared/utils/safeStorage") return safeStorageUtil;
      if (name === "lucide-vue-next") return iconProxy;
      if (name.endsWith(".css")) return {};
      if (name.endsWith(".vue")) return passthroughComponent(name.split("/").pop());
      throw new Error("行为测试未提供依赖：" + name);
    }
  });
  return exports;
}

function loadTs(rel, imports = {}, globals = {}) {
  return runTranspiled(readSrc(rel), imports, globals);
}

function loadSfcSetup(rel, extraExportNames, imports = {}, globals = {}) {
  const raw = readSrc(rel);
  const { descriptor } = parseSfc(raw, { filename: rel });
  const scriptContent = descriptor.scriptSetup?.content ?? descriptor.script?.content ?? "";
  const exportLine = extraExportNames.length ? `\nexport { ${extraExportNames.join(", ")} };\n` : "";
  return runTranspiled(scriptContent + exportLine, imports, globals);
}

async function renderSfcWithSetup(rel, setupBindings, propsData, components = {}) {
  const raw = readSrc(rel);
  const { descriptor } = parseSfc(raw, { filename: rel });
  const compiled = compileTemplate({
    source: descriptor.template.content,
    filename: rel,
    id: rel,
    ssr: false,
    compilerOptions: { mode: "function", expressionPlugins: ["typescript"] }
  });
  assert.equal(compiled.errors.length, 0, `模板编译失败(${rel}): ${compiled.errors.join("; ")}`);
  const { outputText: jsRenderCode } = ts.transpileModule(compiled.code, {
    compilerOptions: { target: ts.ScriptTarget.ES2022 }
  });
  const renderFn = new Function("Vue", jsRenderCode)(vue);
  const app = vue.createSSRApp(
    vue.defineComponent({
      components,
      props: Object.keys(propsData),
      setup() {
        return setupBindings;
      },
      render: renderFn
    }),
    propsData
  );
  app.config.warnHandler = () => {};
  return renderToString(app);
}

const { useRacerConcurrency } = loadTs("features/racer/useRacerConcurrency.ts", { vue, "./taskStatus": taskStatus });

class FakeApiError extends Error {
  constructor(status, message) {
    super(message);
    this.status = status;
    this.detail = message;
  }
}

const flushMicrotasks = () => new Promise((resolve) => setImmediate(resolve));

// ============================================================================
// 1. #1651 P1-1：共用 isAccountCooling 全链路接入与编辑切回 active 自动清冷却
// ============================================================================
test("1651-P1-1：isAccountCooling 识别冷却截止时间并贯通账号页、编辑弹窗与抢卡页准入校验", async () => {
  const now = Date.parse("2026-12-15T12:00:00Z");
  const futureISO = "2026-12-15T12:30:00Z";
  const futureSqlite = "2026-12-15 12:30:00";
  const pastISO = "2026-12-15T11:30:00Z";

  assert.equal(racerAccounts.isAccountCooling({ status: "cooldown" }, now), true);
  assert.equal(racerAccounts.isAccountCooling({ status: "active", cooldown_until: futureISO }, now), true);
  assert.equal(racerAccounts.isAccountCooling({ status: "active", cooldown_until: futureSqlite }, now), true);
  assert.equal(racerAccounts.isAccountCooling({ status: "active", cooldown_until: pastISO }, now), false);
  assert.equal(racerAccounts.isAccountCooling({ status: "active" }, now), false);

  const coolingAcc = {
    id: "acc-cool",
    alias: "限流号",
    email: "cool@example.com",
    tier: "pro",
    role: "compute",
    status: "active",
    cooldown_until: new Date(Date.now() + 300_000).toISOString(),
    active_gpu_count: 0,
    cu_balance: 80,
    cu_balance_reported: true,
    expiring_soon_cu: 20,
    cli_managed: true,
    cli_web_oauth: false,
    has_credentials: true
  };
  const healthyAcc = {
    ...coolingAcc,
    id: "acc-ok",
    alias: "健康号",
    email: "ok@example.com",
    cooldown_until: undefined
  };

  assert.equal(racerAccounts.canRaceNormally(coolingAcc), false, "冷却中账号不得通过常规抢卡准入");
  assert.equal(racerAccounts.canRaceNormally(healthyAcc), true);

  // 验证账号卡片区计数、筛选、徽章文案与解冷按钮
  const ui = vue.reactive({ privacyMask: false, notify() {} });
  const cardProps = vue.reactive({
    accounts: [coolingAcc, healthyAcc],
    loading: false,
    simulationMode: false,
    syncingAccountIds: new Set(),
    clearingCooldownId: null,
    initialFilter: "all",
    initialKeyword: ""
  });
  const scope = vue.effectScope();
  try {
    const cardsSetup = scope.run(() =>
      loadSfcSetup(
        "features/accounts/AccountCardsSection.vue",
        [
          "ui", "displayAlias", "statusCounts", "statusFilter", "filteredAccounts", "cards",
          "canQuickRaceAccount", "quickRaceDisabledTitle", "hasActiveFilter", "searchKeyword",
          "sortBy", "maxBalanceRef", "balancePercent", "balanceBarTone", "formatRunwayHours",
          "formatAccountLastError", "TIER_LABEL", "resetFilters", "syncWaitSeconds"
        ],
        {
          vue: { ...vue, onBeforeUnmount: () => {} },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/gpuTiers": {
            ACCOUNT_RUNWAY_TIERS: [{ tier: "L4-24GB", shortName: "L4", cuPerHour: 4.82 }],
            GPU_TIER_SPECS: [{ tier: "L4-24GB", shortName: "L4", cuPerHour: 4.82 }]
          },
          "../racer/racerAccounts": racerAccounts
        },
        {
          window: { setTimeout, clearTimeout },
          withDefaults: (d) => d,
          defineProps: () => cardProps,
          defineEmits: () => () => {}
        }
      )
    );
    assert.equal(cardsSetup.statusCounts.value.cooldown, 1, "仅写入 cooldown_until 的账号必须计入冷却数");
    assert.equal(cardsSetup.statusCounts.value.active, 1, "冷却中账号不能重复计入健康数");
    assert.equal(cardsSetup.canQuickRaceAccount(coolingAcc), false, "冷却中账号必须禁用续航快选");
    cardsSetup.statusFilter.value = "cooldown";
    assert.deepEqual(cardsSetup.filteredAccounts.value.map((a) => a.id), ["acc-cool"]);
    const html = await renderSfcWithSetup(
      "features/accounts/AccountCardsSection.vue",
      { ...cardsSetup, ...cardProps, ...formatUtil, emit: () => {} },
      cardProps,
      {
        EmptyState: passthroughComponent("EmptyState"),
        StatusBadge: vue.defineComponent({ props: ["label"], template: "<span>{{ label }}</span>" }),
        AccountOrbit: passthroughComponent("AccountOrbit"),
        AccountMoreActions: passthroughComponent("AccountMoreActions")
      }
    );
    assert.match(html, /限流冷却/);
    assert.match(html, /解除冷却/);
    assert.doesNotMatch(html, /去抢卡/);

    // 验证编辑表单：冷却态初始化、切回 active 自动提交 clear_cooldown: true
    const patches = [];
    const formProps = vue.reactive({ open: true, editing: coolingAcc, storageInUse: false });
    const formSetup = scope.run(() =>
      loadSfcSetup(
        "features/accounts/AccountFormModal.vue",
        ["form", "editingCooling", "saveMutation"],
        {
          vue,
          "@tanstack/vue-query": { useMutation: makeFakeMutation() },
          "@/shared/api/client": {
            apiFetch: async (url, opts) => {
              patches.push({ url, body: opts.body });
              return { ...coolingAcc, cooldown_until: undefined };
            }
          },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil,
          "../racer/racerAccounts": racerAccounts
        },
        {
          defineProps: () => formProps,
          defineEmits: () => () => {}
        }
      )
    );
    assert.equal(formSetup.editingCooling.value, true);
    assert.equal(formSetup.form.status, "cooldown", "冷却期账号打开编辑应展示限流冷却");

    // 仅改备注不改动状态时，不把数据库 status 错改成 cooldown
    formSetup.form.note = "新备注";
    await formSetup.saveMutation.mutate();
    assert.equal(patches.length, 1);
    assert.equal(patches[0].body.status, undefined);
    assert.equal(patches[0].body.clear_cooldown, undefined);

    // 将状态切回 active 必须自动附带 clear_cooldown: true
    formSetup.form.status = "active";
    await formSetup.saveMutation.mutate();
    assert.equal(patches.length, 2);
    assert.equal(patches[1].body.clear_cooldown, true);
  } finally {
    scope.stop();
  }
});

// ============================================================================
// 2. #1651 P1-2：useRacerConcurrency 跨重启按 eventSource + 时间戳隔离序号
// ============================================================================
test("1651-P1-2：服务重启后新纪元随机序号更小时仍正常更新在途并发与全周期峰值", () => {
  const scope = vue.effectScope();
  try {
    const tasks = vue.computed(() => [
      {
        id: "task-restart",
        status: "running",
        created_at: "2026-12-15T10:00:00Z",
        in_flight: 2,
        peak_concurrency: 3,
        concurrency_seq: 120,
        logs: [
          {
            task_id: "task-restart",
            event_source: "epoch-old",
            seq: 9_000_000,
            timestamp: "2026-12-15T10:00:00Z",
            in_flight: 4,
            peak_concurrency: 5
          },
          {
            task_id: "task-restart",
            event_source: "epoch-new",
            seq: 120,
            timestamp: "2026-12-15T10:05:00Z",
            in_flight: 2,
            peak_concurrency: 3
          }
        ]
      }
    ]);
    const meter = scope.run(() => useRacerConcurrency(tasks));
    assert.deepEqual({ ...meter.counts(tasks.value[0]) }, { current: 2, peak: 5 }, "新纪元时间戳更晚应更新在途并发并保留历史更高峰值");

    // 实时流推送新纪元更高并发与更高峰值（序号依然远小于旧纪元 9000000）
    meter.recordLog({
      task_id: "task-restart",
      event_source: "epoch-new",
      seq: 121,
      timestamp: "2026-12-15T10:05:01Z",
      in_flight: 7,
      peak_concurrency: 7
    });
    assert.deepEqual({ ...meter.counts(tasks.value[0]) }, { current: 7, peak: 7 });

    // 同一来源的旧快照不应把最新确认的并发峰值从 7 改成 9。
    meter.recordLog({
      task_id: "task-restart",
      event_source: "epoch-new",
      seq: 119,
      timestamp: "2026-12-15T10:04:59Z",
      in_flight: 9,
      peak_concurrency: 9
    });
    assert.deepEqual({ ...meter.counts(tasks.value[0]) }, { current: 7, peak: 7 });

    // 旧纪元迟到事件即便序号更大也不得覆写新纪元读数
    meter.recordLog({
      task_id: "task-restart",
      event_source: "epoch-old",
      seq: 9_000_050,
      timestamp: "2026-12-15T10:00:05Z",
      in_flight: 1,
      peak_concurrency: 4
    });
    assert.deepEqual({ ...meter.counts(tasks.value[0]) }, { current: 7, peak: 7 });
  } finally {
    scope.stop();
  }
});

// ============================================================================
// 3. #1651 P1-3：无限轮询已结案告警结束不复活 + 停机排水超时告警不被旧隔离屏蔽
// ============================================================================
test("1651-P1-3：未确认释放按账号与时序逐条核销，结案不复活且无账号停机超时永不屏蔽", () => {
  // 路径一：无限轮询核清结案后任务结束，告警不得复活
  const clearedEndedTask = {
    id: "t-cleared",
    status: "cancelled",
    finished_at: "2026-12-15T10:10:00Z",
    max_attempts: 0,
    logs: [
      { task_id: "t-cleared", event_source: "s1", seq: 10, timestamp: "2026-12-15T10:01:00Z", type: "release_unconfirmed", account_id: "a1", message: "回执待核对" },
      { task_id: "t-cleared", event_source: "s1", seq: 11, timestamp: "2026-12-15T10:01:01Z", type: "account_isolated", account_id: "a1", message: "账号等待核对" },
      { task_id: "t-cleared", event_source: "s1", seq: 20, timestamp: "2026-12-15T10:03:00Z", type: "account_resumed", account_id: "a1", message: "已确认无新增" }
    ]
  };
  assert.equal(taskStatus.unresolvedReleaseUnconfirmed(clearedEndedTask).length, 0);
  assert.equal(taskStatus.racerProgress(clearedEndedTask).hasUnconfirmedRelease, false);

  // 路径二：历史曾有隔离恢复，之后停机排水超时产生无账号归属 release_unconfirmed 并挂起为 queued，不得被旧隔离屏蔽
  const shutdownTimeoutTask = {
    id: "t-drain",
    status: "queued",
    max_attempts: 0,
    logs: [
      { task_id: "t-drain", event_source: "s1", seq: 10, timestamp: "2026-12-15T10:01:00Z", type: "account_isolated", account_id: "a1", message: "旧隔离" },
      { task_id: "t-drain", event_source: "s1", seq: 15, timestamp: "2026-12-15T10:02:00Z", type: "account_resumed", account_id: "a1", message: "旧恢复" },
      { task_id: "t-drain", event_source: "s1", seq: 30, timestamp: "2026-12-15T10:05:00Z", type: "release_unconfirmed", message: "服务停机排水超时，抢卡任务已强制终止" }
    ]
  };
  assert.equal(taskStatus.unresolvedReleaseUnconfirmed(shutdownTimeoutTask).length, 1);
  assert.equal(taskStatus.racerProgress(shutdownTimeoutTask).hasUnconfirmedRelease, true);

  // 路径三：同账号旧恢复之后再发生新的 release_unconfirmed，不得被更早的恢复记录误核销
  const laterUnconfirmedTask = {
    id: "t-later",
    status: "queued",
    max_attempts: 0,
    logs: [
      { task_id: "t-later", event_source: "s1", seq: 15, timestamp: "2026-12-15T10:02:00Z", type: "account_resumed", account_id: "a1", message: "旧恢复" },
      { task_id: "t-later", event_source: "s1", seq: 35, timestamp: "2026-12-15T10:06:00Z", type: "release_unconfirmed", account_id: "a1", message: "新的排水超时未确认" }
    ]
  };
  assert.equal(taskStatus.unresolvedReleaseUnconfirmed(laterUnconfirmedTask).length, 1);
  assert.equal(taskStatus.racerProgress(laterUnconfirmedTask).hasUnconfirmedRelease, true);

  // 验证 RacerTaskList 的 unconfirmedTasks 集合准确匹配上述三类任务
  const scope = vue.effectScope();
  try {
    const taskProps = vue.reactive({
      tasks: [
        { ...clearedEndedTask, progress: taskStatus.racerProgress(clearedEndedTask) },
        { ...shutdownTimeoutTask, progress: taskStatus.racerProgress(shutdownTimeoutTask) },
        { ...laterUnconfirmedTask, progress: taskStatus.racerProgress(laterUnconfirmedTask) }
      ],
      winDurations: new Map(),
      selectedTaskId: null,
      retryBlockReasons: {},
      privacyTargets: []
    });
    const listSetup = scope.run(() =>
      loadSfcSetup(
        "features/racer/RacerTaskList.vue",
        ["unconfirmedTasks"],
        {
          vue,
          "@/shared/stores/uiStore": { useUiStore: () => vue.reactive({ privacyMask: false }) },
          "@/shared/utils/format": formatUtil,
          "./taskStatus": taskStatus
        },
        {
          withDefaults: (d) => d,
          defineProps: () => taskProps,
          defineEmits: () => () => {}
        }
      )
    );
    assert.equal(listSetup.unconfirmedTasks.value.has("t-cleared"), false);
    assert.equal(listSetup.unconfirmedTasks.value.has("t-drain"), true);
    assert.equal(listSetup.unconfirmedTasks.value.has("t-later"), true);
  } finally {
    scope.stop();
  }
});

// ============================================================================
// 4~5, 8~10. RacerPage 综合行为回归（#1651 P1-4, P1-5, P2-3b, P2-4, P2-5）
// ============================================================================
async function mountRacerPage(options = {}) {
  const invalidated = [];
  const notifies = [];
  const ui = vue.reactive({
    privacyMask: false,
    notify: (tone, title, detail) => notifies.push({ tone, title, detail })
  });
  const route = vue.reactive({ query: {} });
  const draftState = vue.reactive({ racerDraft: null });
  const draftStore = {
    get racerDraft() { return draftState.racerDraft; },
    consumeRacerDraft() {
      const c = draftState.racerDraft;
      draftState.racerDraft = null;
      return c;
    },
    setDeployNodeDraft() {}
  };
  const accountsData = vue.ref(options.accountsData ?? {
    mode: "live",
    items: [
      {
        id: "acc-cli-busy",
        alias: "原生忙碌号",
        email: "cli@example.com",
        role: "compute",
        status: "active",
        active_gpu_count: 1,
        cu_balance: 50,
        cu_balance_reported: true,
        cli_managed: true,
        cli_web_oauth: false
      },
      {
        id: "acc-cool",
        alias: "冷却号",
        email: "cool@example.com",
        role: "compute",
        status: "active",
        cooldown_until: new Date(Date.now() + 600_000).toISOString(),
        active_gpu_count: 0,
        cu_balance: 60,
        cu_balance_reported: true,
        cli_managed: true,
        cli_web_oauth: false
      },
      {
        id: "acc-web-busy",
        alias: "网页忙碌号",
        email: "web@example.com",
        role: "compute",
        status: "active",
        active_gpu_count: 1,
        cu_balance: 50,
        cu_balance_reported: true,
        cli_managed: true,
        cli_web_oauth: true
      },
      {
        id: "acc-free",
        alias: "健康空闲号",
        email: "free@example.com",
        role: "compute",
        status: "active",
        active_gpu_count: 0,
        cu_balance: 80,
        cu_balance_reported: true,
        cli_managed: true,
        cli_web_oauth: false
      }
    ]
  });
  const proxiesData = vue.ref(options.proxiesData ?? {
    regions: [{ region_code: "US", enabled_nodes: 2, healthy_nodes: 2, colab_recommended: true }]
  });
  const proxiesIsError = vue.ref(Boolean(options.proxiesIsError));
  const proxiesIsLoading = vue.ref(Boolean(options.proxiesIsLoading));
  const tasksData = vue.ref(options.tasksData ?? { items: [], running_count: 0, won_count: 0 });
  const tasksUpdatedAt = vue.ref(Date.now());
  const tasksRefetch = options.tasksRefetch ?? (async () => ({ isError: false }));

  const fakeStorage = new Map();
  const racerDraftMod = loadTs("features/racer/useRacerDraft.ts", {
    vue,
    "vue-router": { useRoute: () => route, useRouter: () => ({ replace: async () => {} }) },
    "@/shared/stores/draftStore": { useDraftStore: () => draftStore },
    "@/shared/utils/safeStorage": {
      safeLocal: {
        getItem: (k) => fakeStorage.get(k) ?? null,
        setItem: (k, v) => fakeStorage.set(k, v),
        removeItem: (k) => fakeStorage.delete(k)
      }
    }
  });

  const scope = vue.effectScope();
  const racer = scope.run(() =>
    loadSfcSetup(
      "features/racer/RacerPage.vue",
      [
        "form", "validRegionCodes", "regionInputError", "canStartRace", "buildRequest",
        "tasksQuery", "retryBlockReasons", "recheckIds", "activeSeedLogs",
        "clearHistoryMutation", "recoverStreamGap", "handleStreamEvent",
        "raceStatusLabel", "overviewSummary", "pendingWinnerDraining",
        "runningTasksCount", "totalWonCount", "taskListModeMismatch"
      ],
      {
        vue,
        "vue-router": { useRoute: () => route, useRouter: () => ({ replace: async () => {}, push: async () => {} }) },
        "@tanstack/vue-query": {
          useQuery: (opts) => {
            const key = Array.isArray(opts.queryKey) ? opts.queryKey[0] : "";
            if (key === "accounts-summary") {
              return { data: accountsData, isLoading: vue.ref(false), isError: vue.ref(false), isFetching: vue.ref(false), dataUpdatedAt: vue.ref(Date.now()), refetch: async () => ({ isError: false }) };
            }
            if (key === "proxies-overview") {
              return { data: proxiesData, isLoading: proxiesIsLoading, isError: proxiesIsError, isFetching: vue.ref(false), error: vue.ref(new Error("代理池接口异常")), refetch: async () => ({ isError: proxiesIsError.value }) };
            }
            if (key === "racer-tasks") {
              return { data: tasksData, isLoading: vue.ref(false), isError: vue.ref(false), isFetching: vue.ref(false), dataUpdatedAt: tasksUpdatedAt, refetch: tasksRefetch };
            }
            return { data: vue.ref(undefined), isLoading: vue.ref(false), isError: vue.ref(false), isFetching: vue.ref(false), refetch: async () => ({ isError: false }) };
          },
          useMutation: makeFakeMutation(),
          useQueryClient: () => ({
            invalidateQueries: (q) => invalidated.push(q.queryKey[0]),
            fetchQuery: options.fetchQuery ?? (async () => ({ logs: [] }))
          })
        },
        "@/shared/api/client": { ApiError: FakeApiError, apiFetch: options.apiFetch ?? (async () => ({ ok: true })) },
        "@/shared/stores/draftStore": { useDraftStore: () => draftStore },
        "@/shared/stores/uiStore": { useUiStore: () => ui },
        "@/shared/utils/format": formatUtil,
        "./racerAccounts": racerAccounts,
        "../accounts/poolQueries": { useAccountSync: () => ({ syncingAccountIds: vue.ref(new Set()), syncAccount() {} }) },
        "./useRacerDraft": racerDraftMod,
        "./taskStatus": taskStatus,
        "./useRacerConcurrency": { useRacerConcurrency }
      }
    )
  );
  await vue.nextTick();
  return { scope, racer, accountsData, proxiesData, proxiesIsError, proxiesIsLoading, tasksData, tasksUpdatedAt, invalidated, notifies };
}

test("1651-P1-4：清屏后发生断档，recoverStreamGap 仅补拉清屏后的新日志且不被抑制标志吞没", async () => {
  const oldLogs = [
    { task_id: "t-gap", mode: "live", event_source: "src-1", seq: 10, timestamp: "2026-12-15T10:00:00Z", type: "probe", message: "旧日志10" },
    { task_id: "t-gap", mode: "live", event_source: "src-1", seq: 11, timestamp: "2026-12-15T10:00:01Z", type: "probe", message: "旧日志11" }
  ];
  const gapLogs = [
    ...oldLogs,
    { task_id: "t-gap", mode: "live", event_source: "src-1", seq: 12, timestamp: "2026-12-15T10:00:05Z", type: "probe", message: "断档新日志12" },
    { task_id: "t-gap", mode: "live", event_source: "src-1", seq: 13, timestamp: "2026-12-15T10:00:06Z", type: "release_unconfirmed", message: "断档告警13" }
  ];
  const ctx = await mountRacerPage({
    tasksData: {
      items: [{ id: "t-gap", name: "持续任务", mode: "live", status: "running", max_attempts: 0, logs: oldLogs }],
      running_count: 1,
      won_count: 0
    },
    fetchQuery: async () => ({ logs: gapLogs })
  });
  try {
    assert.equal(ctx.racer.activeSeedLogs.value.length, 2);
    // 触发终端「一键清空」
    await ctx.racer.clearHistoryMutation.mutate({ clear_events: true, clear_finished_tasks: false });
    await vue.nextTick();
    assert.deepEqual(Array.from(ctx.racer.activeSeedLogs.value), [], "清屏后清屏前旧种子日志应隐藏");

    // 发生断档触发 recoverStreamGap
    await ctx.racer.recoverStreamGap();
    await vue.nextTick();
    assert.deepEqual(
      Array.from(ctx.racer.activeSeedLogs.value, (e) => e.seq),
      [12, 13],
      "清屏后断档补拉必须透传清屏后的新事件，同时继续屏蔽清屏前旧日志"
    );
  } finally {
    ctx.scope.stop();
  }
});

test("1651-P1-5：winner_pending 与 review_alert 触发失效刷新，且胜卡待登记收尾态文案全处统一", async () => {
  const ctx = await mountRacerPage({
    tasksData: {
      items: [
        {
          id: "t-pw",
          name: "胜卡任务",
          mode: "live",
          status: "cancelled",
          finished_at: undefined,
          pending_winner: true,
          max_attempts: 0,
          gpu_priority: ["A100-80GB"],
          logs: []
        }
      ],
      running_count: 1,
      won_count: 0
    }
  });
  try {
    ctx.racer.handleStreamEvent({ type: "winner_pending", task_id: "t-pw" });
    assert.ok(ctx.invalidated.includes("racer-tasks"));
    assert.ok(ctx.invalidated.includes("pool-nodes"));
    ctx.invalidated.length = 0;

    ctx.racer.handleStreamEvent({ type: "review_alert", task_id: "t-pw" });
    assert.ok(ctx.invalidated.includes("racer-tasks"));
    assert.ok(ctx.invalidated.includes("pool-nodes"));

    assert.equal(ctx.racer.pendingWinnerDraining.value, true);
    assert.match(ctx.racer.raceStatusLabel.value, /胜卡待登记/);
    assert.match(ctx.racer.overviewSummary.value, /胜卡补登记/);

    // 同步核验终端底栏在 pendingWinner=true 与 false 时的文案区分
    const termProps = vue.reactive({
      mode: "live",
      taskId: null,
      winDurations: new Map(),
      runningCount: 1,
      draining: true,
      pendingWinner: true,
      activeSummary: "A100-80GB · 服务器直连"
    });
    const fakeWin = { setInterval: () => 1, clearInterval() {} };
    const termSetup = ctx.scope.run(() =>
      loadSfcSetup(
        "features/racer/RacerLogTerminal.vue",
        [
          "stream", "streamBadge", "displayTaskName", "visibleLines", "filterKeyword",
          "autoScroll", "copyableLogsText", "regionOptions", "selectedRegion", "outcomes",
          "outcomeLabels", "outcomeFilter", "toggleOutcome", "cardEventLabels", "lineMeta",
          "shortClock", "renderLogMessage", "pauseWhenScrolledUp", "elapsedText"
        ],
        {
          vue: { ...vue, onBeforeUnmount: () => {} },
          "@/shared/api/client": { getStoredToken: () => "", handleUnauthorizedResponse: () => {} },
          "@/shared/api/useEventStream": {
            useEventStream: () => ({
              status: vue.ref("open"),
              retryCount: vue.ref(0),
              maxRetries: 5,
              errorMessage: vue.ref(""),
              reconnect: () => {}
            })
          },
          "@/shared/stores/uiStore": { useUiStore: () => vue.reactive({ privacyMask: false }) },
          "@/shared/utils/format": formatUtil
        },
        { window: fakeWin, defineProps: () => termProps, defineEmits: () => () => {} }
      )
    );
    const pendingHtml = await renderSfcWithSetup(
      "features/racer/RacerLogTerminal.vue",
      { ...termSetup, ...termProps, emit: () => {} },
      termProps,
      { CopyButton: passthroughComponent("CopyButton") }
    );
    assert.match(pendingHtml, /胜卡待登记/);
    assert.doesNotMatch(pendingHtml, /收尾中/);
  } finally {
    ctx.scope.stop();
  }
});

test("1651-P2-3 & P2-4 & P2-5：重试放行原生核对占用、代理未就绪阻断旧缓存提交、切模式过滤跨模式任务计数", async () => {
  const ctx = await mountRacerPage({
    proxiesData: undefined,
    proxiesIsError: true,
    tasksData: {
      items: [
        { id: "retry-inf-cli", mode: "live", status: "failed", max_attempts: 0, account_ids: ["acc-cli-busy"] },
        { id: "retry-fin-cli", mode: "live", status: "failed", max_attempts: 1, account_ids: ["acc-cli-busy"] },
        { id: "retry-inf-web", mode: "live", status: "failed", max_attempts: 0, account_ids: ["acc-web-busy"] },
        { id: "retry-cool", mode: "live", status: "failed", max_attempts: 0, account_ids: ["acc-cool"] }
      ],
      running_count: 3,
      won_count: 9
    }
  });
  try {
    // 1. P2-3：retryBlockReasons 与原生核对占用规则及冷却态对齐
    ctx.racer.form.maxAttempts = 1; // 即使当前表单为有限轮次，历史无限轮次原生账号仍须按任务自身 max_attempts=0 放行
    assert.equal(ctx.racer.retryBlockReasons.value["retry-inf-cli"], undefined, "真实模式无限轮次原生账号应允许重试核对占用");
    assert.match(ctx.racer.retryBlockReasons.value["retry-fin-cli"], /已有显卡/);
    assert.match(ctx.racer.retryBlockReasons.value["retry-inf-web"], /已有显卡/);
    assert.match(ctx.racer.retryBlockReasons.value["retry-cool"], /冷却/);

    // 2. P2-4：代理概览失败/未就绪时，即使表单残留本地缓存地区码也不得放行提交
    ctx.racer.form.multiRegionEnabled = true;
    ctx.racer.form.includeDirectRegion = true;
    ctx.racer.form.regionCodes = ["US", "JP"];
    assert.deepEqual(Array.from(ctx.racer.validRegionCodes.value), [], "代理未就绪时不得透传本地缓存地区码");
    assert.match(ctx.racer.regionInputError.value, /加载失败/);
    assert.equal(ctx.racer.canStartRace.value, false);
    assert.throws(() => ctx.racer.buildRequest(), /代理池地区列表加载失败/);

    // 3. P2-5：切换运行模式后在刷新完成前不得透传旧模式 running_count / won_count
    assert.equal(ctx.racer.runningTasksCount.value, 3);
    assert.equal(ctx.racer.totalWonCount.value, 9);
    ctx.accountsData.value = { ...ctx.accountsData.value, mode: "simulation" };
    await vue.nextTick();
    assert.equal(ctx.racer.taskListModeMismatch.value, true);
    assert.equal(ctx.racer.runningTasksCount.value, 0, "切模式过渡期不得展示旧模式运行中数量");
    assert.equal(ctx.racer.totalWonCount.value, 0, "切模式过渡期不得展示旧模式累计胜出数");
  } finally {
    ctx.scope.stop();
  }
});

// ============================================================================
// 6. #1651 P2-1：演练模式隐藏原生 CLI 授权与 CLIAccountModal 异常草稿清理
// ============================================================================
test("1651-P2-1：演练模式隐藏原生命令行授权；CLIAccountModal 首步拉链失败与不足 60 秒过期清草稿", async () => {
  const scope = vue.effectScope();
  try {
    // 验证演练模式下 AccountsPage 隐藏原生命令行授权按钮
    const notices = [];
    const ui = vue.reactive({ privacyMask: false, notify: (t, m) => notices.push({ t, m }), openQuotaCalc() {} });
    const accountsData = vue.ref({ mode: "simulation", items: [] });
    const pageSetup = scope.run(() =>
      loadSfcSetup(
        "features/accounts/AccountsPage.vue",
        [
          "accountsQuery", "isSimulationMode", "cooldownCount", "expiringAccounts",
          "expiringRaceAccounts", "expiringTotalCu", "failedSyncItems", "accounts",
          "syncAllMutation", "clearAllCooldownsMutation", "deleteAccountMutation",
          "syncingAccountIds", "clearingCooldownId", "initialAccountFilter", "initialAccountKeyword",
          "accountFormOpen", "cliAccountOpen", "cliReauthorizeAccount", "editingAccount",
          "oauthOpen", "oauthAccount", "resumedStep", "batchesOpen", "batchesAccount",
          "pendingDeleteAccount", "ui", "openCLIModal", "openCreateAccount", "raceWithAccount",
          "focusExpiringAccounts", "consumeExpiringAccounts", "openBatches", "openEditAccount",
          "handleReauthorize", "viewNodesForAccount", "openOAuth", "invalidateAll",
          "syncAccount", "clearCooldownMutation"
        ],
        {
          vue: { ...vue, onMounted: () => {}, onUnmounted: () => {} },
          "vue-router": { useRoute: () => ({ query: {}, path: "/accounts", hash: "" }), useRouter: () => ({ push() {}, replace() {} }) },
          "@tanstack/vue-query": { useMutation: makeFakeMutation() },
          "@/shared/lazyModule": { lazyModule: (_n, fn) => fn },
          "@/shared/api/client": { apiFetch: async () => ({}) },
          "@/shared/stores/draftStore": { useDraftStore: () => ({ setRacerDraft() {} }) },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/pendingOAuth": {
            clearPendingOAuth() {},
            hasPendingCLI: () => false,
            loginChangedEvent: "login-changed",
            readPendingOAuth: () => null
          },
          "../racer/racerAccounts": racerAccounts,
          "./poolQueries": {
            useAccountSync: () => ({ syncingAccountIds: vue.ref(new Set()), syncAccount() {} }),
            useAccountSummary: () => ({ data: accountsData, isLoading: vue.ref(false), isError: vue.ref(false), isFetching: vue.ref(false), refetch() {} }),
            useInvalidatePoolData: () => () => {}
          }
        }
      )
    );
    const simHtml = await renderSfcWithSetup(
      "features/accounts/AccountsPage.vue",
      { ...pageSetup, ...formatUtil },
      {},
      {
        QueryErrorBanner: passthroughComponent("QueryErrorBanner"),
        InventoryWarning: passthroughComponent("InventoryWarning"),
        AccountOverview: passthroughComponent("AccountOverview"),
        BeginnerTipBanner: passthroughComponent("BeginnerTipBanner"),
        AccountCardsSection: passthroughComponent("AccountCardsSection"),
        ConfirmActionModal: passthroughComponent("ConfirmActionModal")
      }
    );
    assert.match(simHtml, /手动建档（演练）/);
    assert.doesNotMatch(simHtml, /原生命令行授权/);
    pageSetup.openCLIModal();
    assert.equal(pageSetup.cliAccountOpen.value, false, "演练模式调用 openCLIModal 必须拦截");

    // 验证 CLIAccountModal 首步建完环境后 startWebLogin 抛 409「剩余有效期不足 60 秒」清理草稿
    const storage = new Map();
    const envId = "cli-0123456789abcdef0123456789abcdef";
    const modalProps = vue.reactive({ open: true, autoResume: false, reauthorizeAccount: null });
    const modalSetup = scope.run(() =>
      loadSfcSetup(
        "features/accounts/CLIAccountModal.vue",
        ["alias", "environment", "feedback", "submit", "resumeActiveLink"],
        {
          vue: { ...vue, onMounted: () => {}, onBeforeUnmount: () => {} },
          "@/shared/utils/safeStorage": {
            safeLocal: {
              getItem: (k) => storage.get(k) ?? null,
              setItem: (k, v) => storage.set(k, v),
              removeItem: (k) => storage.delete(k),
              invalidateMemoryKey() {}
            },
            safeSession: { getItem: () => null, setItem() {}, removeItem() {} }
          },
          "@/shared/api/client": {
            ApiError: FakeApiError,
            apiFetch: async (url) => {
              if (url === "/api/accounts/cli/environments") {
                return {
                  environment_id: envId,
                  expires_at: new Date(Date.now() + 120_000).toISOString(),
                  terminal_command: `colab-nexus cli-login --environment ${envId}`
                };
              }
              if (url.endsWith("/login/start")) {
                throw new FakeApiError(409, "CLI 登录环境剩余有效期不足 60 秒，请重新创建登录环境");
              }
              return { status: "expired" };
            }
          },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/pendingOAuth": { currentLoginMarker: () => "tok-1", loginChangedEvent: "login-changed" }
        },
        {
          window: { setTimeout, clearTimeout, setInterval: () => 1, clearInterval() {}, addEventListener() {}, removeEventListener() {} },
          document: { hidden: true, addEventListener() {}, removeEventListener() {} },
          defineProps: () => modalProps,
          defineEmits: () => () => {}
        }
      )
    );
    modalSetup.alias.value = "测试原生号";
    await modalSetup.submit();
    assert.equal(modalSetup.environment.value, null, "首步拉链遇 409 剩余有效期不足必须清空当前环境");
    assert.equal(storage.has("nexus_v2_pending_cli_environment"), false, "必须同步清理失效本地草稿");
    assert.match(modalSetup.feedback.value, /剩余有效期不足 60 秒/);
  } finally {
    scope.stop();
  }
});

// ============================================================================
// 7 & 8a. #1651 P2-2（OAuth 已绑定账号锁定邮箱只读）& P2-3a（批次去消纳非活跃/冷却校验）
// ============================================================================
test("1651-P2-2 & P2-3a：已托管凭据账号锁定邮箱只读，批次弹窗非活跃或冷却账号禁用去消纳", async () => {
  const scope = vue.effectScope();
  try {
    const patches = [];
    const ui = vue.reactive({ privacyMask: false, notify() {} });
    const oauthBoundAcc = {
      id: "acc-oauth",
      alias: "网页绑定号",
      email: "oauth@example.com",
      tier: "pro",
      role: "compute",
      status: "paused",
      active_gpu_count: 0,
      cu_balance: 50,
      cli_managed: false,
      cli_web_oauth: false,
      has_credentials: true
    };
    const formProps = vue.reactive({ open: true, editing: oauthBoundAcc, storageInUse: false });
    const formSetup = scope.run(() =>
      loadSfcSetup(
        "features/accounts/AccountFormModal.vue",
        ["form", "emailLocked", "changingEmail", "saveMutation"],
        {
          vue,
          "@tanstack/vue-query": { useMutation: makeFakeMutation() },
          "@/shared/api/client": {
            apiFetch: async (_url, opts) => {
              patches.push(opts.body);
              return oauthBoundAcc;
            }
          },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil,
          "../racer/racerAccounts": racerAccounts
        },
        { defineProps: () => formProps, defineEmits: () => () => {} }
      )
    );
    assert.equal(formSetup.emailLocked.value, true, "已绑定凭据账号必须锁定邮箱只读");
    formSetup.form.email = "other@example.com";
    formSetup.form.alias = "新别名";
    assert.equal(formSetup.changingEmail.value, false, "锁定账号不得弹出换绑确认框");
    await formSetup.saveMutation.mutate();
    assert.equal(patches.length, 1);
    assert.equal(patches[0].email, undefined, "提交补丁不得携带邮箱修改字段");
    assert.equal(patches[0].alias, "新别名");

    // 批次弹窗「去消纳」对暂停与冷却账号必须阻断
    let pushed = 0;
    const batchProps = vue.reactive({ open: true, account: oauthBoundAcc });
    const batchSetup = scope.run(() =>
      loadSfcSetup(
        "features/accounts/AccountBatchesModal.vue",
        ["canConsumeInRacer", "consumeButtonLabel", "goConsumeInRacer"],
        {
          vue: { ...vue, onBeforeUnmount: () => {} },
          "vue-router": { useRouter: () => ({ push: () => pushed++ }) },
          "@tanstack/vue-query": {
            useQuery: () => ({ data: vue.ref({ items: [], active_balance: 50, expiring_soon_cu: 20 }), isLoading: vue.ref(false), isError: vue.ref(false), isFetching: vue.ref(false), dataUpdatedAt: vue.ref(Date.now()) }),
            useMutation: makeFakeMutation(),
            useQueryClient: () => ({ invalidateQueries() {} })
          },
          "@/shared/api/client": { apiFetch: async () => ({}) },
          "@/shared/stores/draftStore": { useDraftStore: () => ({ setRacerDraft() {} }) },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil,
          "../racer/racerAccounts": racerAccounts
        },
        { window: { setTimeout, clearTimeout }, defineProps: () => batchProps, defineEmits: () => () => {} }
      )
    );
    assert.equal(batchSetup.canConsumeInRacer.value, false);
    assert.equal(batchSetup.consumeButtonLabel.value, "不可调度");
    batchSetup.goConsumeInRacer();
    assert.equal(pushed, 0, "暂停状态账号点击去消纳不得跳转抢卡页");

    batchProps.account = { ...oauthBoundAcc, status: "active", cooldown_until: new Date(Date.now() + 60_000).toISOString() };
    assert.equal(batchSetup.canConsumeInRacer.value, false);
    assert.equal(batchSetup.consumeButtonLabel.value, "冷却中");
    batchSetup.goConsumeInRacer();
    assert.equal(pushed, 0, "冷却中账号点击去消纳不得跳转抢卡页");
  } finally {
    scope.stop();
  }
});

// ============================================================================
// 11. #1651 P2-6：隐私模式代理搜索防明文反查 + 未定位胜卡展示登记时间
// ============================================================================
test("1651-P2-6：隐私模式禁止按节点明文反查，未定位胜卡告警展示登记时间", async () => {
  const scope = vue.effectScope();
  try {
    const ui = vue.reactive({ privacyMask: true, notify() {} });
    const proxyProps = vue.reactive({
      regions: [],
      nodes: [
        {
          id: "p1",
          name: "香港秘境专线VIP01",
          protocol: "hysteria2",
          region_code: "HK",
          region_label: "中国香港",
          enabled: true,
          last_test_ok: true,
          latency_ms: 88,
          subscription_id: "sub1"
        }
      ],
      subscriptions: [],
      selectedSubscriptionId: "ALL",
      testingScope: null,
      togglingNodeIds: new Set(),
      togglingRegionCodes: new Set()
    });
    const proxySetup = scope.run(() =>
      loadSfcSetup(
        "features/proxies/ProxyNodesTable.vue",
        ["debouncedKeyword", "filteredNodes"],
        {
          vue: { ...vue, onBeforeUnmount: () => {} },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil
        },
        { window: { setTimeout, clearTimeout }, withDefaults: (d) => d, defineProps: () => proxyProps, defineEmits: () => () => {} }
      )
    );
    proxySetup.debouncedKeyword.value = "秘境专线";
    assert.equal(proxySetup.filteredNodes.value.length, 0, "隐私模式下不得通过被隐藏的明文片段反查出节点");
    proxySetup.debouncedKeyword.value = "香港****1";
    assert.equal(proxySetup.filteredNodes.value.length, 1, "脱敏后显示名仍应可检索");
    ui.privacyMask = false;
    proxySetup.debouncedKeyword.value = "秘境专线";
    assert.equal(proxySetup.filteredNodes.value.length, 1, "关闭隐私模式后恢复明文检索");

    // 验证未定位胜卡告警展示登记时间
    ui.privacyMask = true;
    const warnProps = vue.reactive({
      accounts: [],
      winners: [
        { notice_id: "n1", endpoint: "ep-alpha", created_at: "2026-12-15T08:15:30Z" },
        { notice_id: "", endpoint: "ep-beta", created_at: "2026-12-15T09:40:12Z" }
      ]
    });
    const warnSetup = scope.run(() =>
      loadSfcSetup(
        "features/accounts/InventoryWarning.vue",
        ["ui", "acknowledge", "pending"],
        {
          vue,
          "@tanstack/vue-query": { useMutation: makeFakeMutation(), useQueryClient: () => ({ invalidateQueries() {} }) },
          "@/shared/api/client": { apiFetch: async () => ({}) },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil
        },
        { defineProps: () => warnProps }
      )
    );
    const html = await renderSfcWithSetup(
      "features/accounts/InventoryWarning.vue",
      { ...warnSetup, ...warnProps, ...formatUtil },
      warnProps
    );
    assert.match(html, /端点已隐藏/);
    assert.match(html, new RegExp(`登记于 ${formatUtil.formatDateTime("2026-12-15T08:15:30Z")}`));
    assert.match(html, new RegExp(`登记于 ${formatUtil.formatDateTime("2026-12-15T09:40:12Z")}`));
  } finally {
    scope.stop();
  }
});

// ============================================================================
// 12. #1645 P1-1：对话快捷预设非创意分支重置 presence_penalty + 手改清空选中态
// ============================================================================
test("1645-P1-1：切换对话快捷预设清除残留 presence_penalty，手改参数清空预设选中态", async () => {
  const scope = vue.effectScope();
  try {
    const requests = [];
    const props = vue.reactive({
      open: true,
      deployment: {
        id: "dep-chat-1",
        model_name: "Qwen3-32B",
        tuning_protocol: "openai-chat",
        gateway_access: { protocol: "openai-chat" },
        runtime_tuning: {}
      },
      hostNode: null
    });
    const modal = scope.run(() =>
      loadSfcSetup(
        "features/deployments/TuningReconfigureModal.vue",
        ["tuning", "applyChatPreset", "handleSave"],
        {
          vue,
          "./tuningVoice": { canUseVoiceLibrary: () => false, persistedVoice: () => undefined },
          "@/shared/utils/format": formatUtil,
          "../playground/audioCapabilities": {
            audioCapabilities: () => ({ speech: false, builtin: false, speed: false, steps: false, seed: false }),
            deploymentAudioProtocol: () => "openai-chat",
            validSpeaker: () => true
          },
          "../recipes/nodeSource": { isSshNode: () => false },
          "../recipes/useVramMatrix": { useVramMatrix: () => ({ result: vue.ref(null), loading: vue.ref(false), error: vue.ref(""), retry() {} }), describeEstimate: () => "" },
          "../recipes/vramEstimate": { CONTEXT_PRESETS: [], VRAM_SAFE_FRACTION: 0.92, formatQuantLabel: (v) => v, matchesContextPreset: () => false, nodeBudget: () => ({ required: 0, block: "" }) },
          "@/shared/stores/uiStore": { useUiStore: () => ({ notify() {}, privacyMask: false }) },
          "@/shared/api/client": {
            apiFetch: async (_url, opts) => {
              requests.push(opts.body);
              return { id: "dep-chat-1" };
            }
          }
        },
        { defineProps: () => props, defineEmits: () => () => {} }
      )
    );

    modal.applyChatPreset("creative");
    assert.equal(modal.tuning.preset, "creative");
    assert.equal(modal.tuning.presence_penalty, "0.4");

    // 切回精准写代码必须清空存在惩罚
    modal.applyChatPreset("coding");
    assert.equal(modal.tuning.preset, "coding");
    assert.equal(modal.tuning.presence_penalty, "");
    assert.equal(modal.tuning.temperature, "0.2");
    assert.equal(modal.tuning.thinking_mode, "on");

    await modal.handleSave();
    assert.equal(requests.length, 1);
    assert.equal(requests[0].presence_penalty, undefined, "提交精准写代码预设时不得残留 presence_penalty=0.4");

    // 手动修改温度或思考模式必须同步清空 preset 选中态
    modal.tuning.temperature = "0.65";
    assert.equal(modal.tuning.preset, "", "手改温度后应清空预设选中态");

    modal.applyChatPreset("balanced");
    assert.equal(modal.tuning.preset, "balanced");
    modal.tuning.thinking_mode = "off";
    assert.equal(modal.tuning.preset, "", "手改思考模式后应清空预设选中态");
  } finally {
    scope.stop();
  }
});

// ============================================================================
// 13 & 14. #1645 P1-2（余额归零仍触发耗尽红警）& P1-3（无时区建档时间按 UTC 补齐）
// ============================================================================
test("1645-P1-2 & P1-3：账号余额归零仍触及耗尽红警，旧版无时区建档时间按 UTC 解析一致", async () => {
  const remoteNodeMod = loadTs("features/accounts/remoteNode.ts", {
    vue,
    "@/shared/utils/safeStorage": { safeSession: { getItem: () => null, setItem() {}, removeItem() {}, removeByPrefix() {} } }
  });
  const nodeReleaseMod = loadTs("features/accounts/nodeRelease.ts", {
    "@/shared/utils/format": formatUtil,
    "./remoteNode": remoteNodeMod
  });
  const poolAccountPointsMod = loadTs("features/accounts/poolAccountPoints.ts", {
    "./nodeRelease": nodeReleaseMod
  });

  // 1. P1-3：无时区 SQLite 建档时间必须按 UTC 解析，且合法快照不因东八区偏移 8 小时被误拒
  const legacyUtcStr = "2026-12-15 02:00:00";
  const expectedUtcMs = Date.parse("2026-12-15T02:00:00Z");
  assert.equal(remoteNodeMod.parseNodeCreatedAt(legacyUtcStr), expectedUtcMs);

  const legacyNode = {
    id: "node-colab-legacy",
    mode: "live",
    source_type: "colab",
    status: "running",
    colab_endpoint: "m-s-legacy",
    created_at: legacyUtcStr
  };
  const nowMs = Date.parse("2026-12-15T04:00:00Z");
  // 快照开卡时间在 UTC 01:55（早于 UTC 建档时间 02:00 五分钟，但比东八区 02:00+08:00 晚近 8 小时）
  const validStartedAt = Date.parse("2026-12-15T01:55:00Z");
  const realNow = Date.now;
  Date.now = () => nowMs;
  try {
    const exported = await remoteNodeMod.exportSnapshot(legacyNode, ["Qwen3-8B"], validStartedAt, nowMs - 10_000);
    assert.equal(exported.startedAt, validStartedAt, "按 UTC 归一化后合法快照必须通过校验");
  } finally {
    Date.now = realNow;
  }

  // 验证 NodeExpiryCountdown 纳管时间与按 UTC 解析的结果一致
  const scope = vue.effectScope();
  try {
    const countdownProps = vue.reactive({ node: legacyNode, nowMs, showHostStart: true });
    const countdownSetup = scope.run(() =>
      loadSfcSetup(
        "features/accounts/NodeExpiryCountdown.vue",
        ["expiry", "recordedStartTime"],
        {
          vue,
          "@/shared/utils/format": formatUtil,
          "./nodeRelease": nodeReleaseMod
        },
        { defineProps: () => countdownProps }
      )
    );
    assert.equal(countdownSetup.recordedStartTime.value, formatUtil.formatShortTime(expectedUtcMs));

    // 2. P1-2：余额为 0 且早于自动销卡时 balanceRunsOutBeforeExpiry 必须返回 true
    const zeroBalanceAccount = {
      id: "acc-zero",
      alias: "归零号",
      cu_balance: 0,
      cu_balance_observed: 0,
      cu_balance_observed_at: "2026-12-15T03:50:00Z",
      cu_balance_reported: true,
      batches: []
    };
    const runningCard = {
      id: "node-race-zero",
      name: "归零测试卡",
      mode: "live",
      source_type: "colab",
      status: "running",
      account_id: "acc-zero",
      cu_per_hour: 4.82,
      created_at: "2026-12-15T00:00:00Z"
    };
    const ptsMap = poolAccountPointsMod.poolAccountPoints([zeroBalanceAccount], [runningCard], "live", nowMs);
    assert.equal(ptsMap.get("acc-zero").runwayHours, 0);

    const poolSectionProps = vue.reactive({
      nodes: [runningCard],
      loading: false,
      togglingNodeId: null,
      accounts: [zeroBalanceAccount],
      accountMode: "live",
      clearingStopped: false,
      reconcilingIds: new Set()
    });
    const nowRef = vue.ref(nowMs);
    const sectionSetup = scope.run(() =>
      loadSfcSetup(
        "features/accounts/PoolNodesSection.vue",
        ["balanceRunsOutBeforeExpiry"],
        {
          vue,
          "@/shared/stores/uiStore": { useUiStore: () => vue.reactive({ privacyMask: false }) },
          "@/shared/utils/format": formatUtil,
          "./nodeRelease": nodeReleaseMod,
          "./remoteNode": remoteNodeMod,
          "../recipes/nodeSource": { isExclusivelyLocked: (n) => Boolean(n?.lock_holder?.trim()) },
          "./useNodeAccountPoints": {
            useNodeAccountPoints: () => ({
              nowMs: nowRef,
              nodePoints: (n) => ptsMap.get(n.account_id)
            })
          }
        },
        { withDefaults: (d) => d, defineProps: () => poolSectionProps, defineEmits: () => () => {} }
      )
    );
    assert.equal(sectionSetup.balanceRunsOutBeforeExpiry(runningCard), true, "余额归零且尚早于 24 小时自动销卡必须显示高危告警");

    // 超过 24 小时自动销卡时刻后不再误报
    nowRef.value = Date.parse("2026-12-16T01:00:00Z");
    assert.equal(sectionSetup.balanceRunsOutBeforeExpiry(runningCard), false);
  } finally {
    scope.stop();
  }
});

// ============================================================================
// 15 & 20b. #1645 P1-4（显卡池活跃部署定时轮询）& P2-4b（批量心跳卸载中止）
// ============================================================================
test("1645-P1-4 & P2-4b：显卡池活跃部署启用 60 秒轮询，且组件卸载中止批量心跳后续批次与通知", async () => {
  const scope = vue.effectScope();
  try {
    const queryOpts = [];
    const unmountHooks = [];
    const notices = [];
    const hbCalls = [];
    let releaseFirstBatch;
    const firstBatchGate = new Promise((resolve) => { releaseFirstBatch = resolve; });

    const pageSetup = scope.run(() =>
      loadSfcSetup(
        "features/accounts/GpuPoolPage.vue",
        ["runBatchHeartbeat", "batchHeartbeating"],
        {
          vue: { ...vue, onBeforeUnmount: (fn) => unmountHooks.push(fn) },
          "vue-router": { useRoute: () => ({ query: {} }), useRouter: () => ({ push() {}, replace() {} }) },
          "@tanstack/vue-query": {
            useQuery: (opts) => {
              queryOpts.push(opts);
              return { data: vue.ref({ items: [] }), isLoading: vue.ref(false), isError: vue.ref(false), isSuccess: vue.ref(true), dataUpdatedAt: vue.ref(Date.now()), refetch: async () => {} };
            },
            useMutation: makeFakeMutation(),
            useQueryClient: () => ({ invalidateQueries() {} })
          },
          "@/shared/lazyModule": { lazyModule: (_n, fn) => fn },
          "@/shared/api/deploymentList": { deploymentListQuery: (params) => ({ queryKey: ["recipe-deployments", params] }) },
          "@/shared/api/client": {
            ApiError: FakeApiError,
            getStoredToken: () => "token-a",
            apiFetch: async (url, opts) => {
              hbCalls.push({ url, signal: opts?.signal });
              await firstBatchGate;
              if (opts?.signal?.aborted) throw new DOMException("已中止", "AbortError");
              return { ok: true };
            }
          },
          "@/shared/stores/draftStore": { useDraftStore: () => ({ setDeployNodeDraft() {}, setWorkbenchNodeDraft() {} }) },
          "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false, notify: (...a) => notices.push(a) }) },
          "@/shared/utils/format": formatUtil,
          "./nodeRelease": { nodeStopCopy: () => ({ action: "释放", description: "" }) },
          "./stopPolicy": { stopConflict: () => null, stopPayload: () => ({}) },
          "./remoteNode": { isDiscoveredCloud: () => false, missingCloudReadings: () => false },
          "./poolQueries": {
            useAccountSummary: () => ({ data: vue.ref({ items: [], mode: "live" }), isError: vue.ref(false), isFetching: vue.ref(false), refetch() {} }),
            usePoolNodes: () => ({ data: vue.ref({ items: [], stats: {} }), isLoading: vue.ref(false), isError: vue.ref(false), isFetching: vue.ref(false), refetch() {} }),
            useInvalidatePoolData: () => () => {}
          }
        }
      )
    );

    // 验证 activeDeploymentsQuery 已配置 60 秒轮询
    assert.equal(queryOpts.length, 1);
    assert.equal(queryOpts[0].refetchInterval, 60_000, "活跃部署查询必须与节点列表一致启用 60 秒轮询");
    assert.equal(unmountHooks.length, 1);

    // 发起 6 台节点批量心跳（每批 3 台），第一批在途时触发组件卸载
    const sixNodes = Array.from({ length: 6 }, (_, i) => ({ id: `n-${i + 1}`, status: "running" }));
    const runPromise = pageSetup.runBatchHeartbeat(sixNodes);
    await flushMicrotasks();
    assert.equal(hbCalls.length, 3, "首批仅应发起前 3 台请求");

    unmountHooks[0]();
    assert.equal(hbCalls.every((c) => c.signal?.aborted), true, "组件卸载必须中止第一批在途心跳请求");
    releaseFirstBatch();
    await runPromise;

    assert.equal(hbCalls.length, 3, "卸载后严禁继续发起第二批心跳请求");
    assert.equal(notices.length, 0, "卸载中止后不得弹出迟滞完成通知");
    assert.equal(pageSetup.batchHeartbeating.value, false);
  } finally {
    scope.stop();
  }
});

// ============================================================================
// 16. #1645 P1-5：DeploymentsPage freshKeyMap 按版本与时间戳不覆盖服务端新重签密钥
// ============================================================================
test("1645-P1-5：跨端重签后刷新列表自动清理过期 freshKeyMap，避免覆盖最新服务端密钥", async () => {
  const scope = vue.effectScope();
  try {
    const recentUpdatedAt = vue.ref(1000);
    const activeUpdatedAt = vue.ref(0);
    const recentData = vue.ref({
      items: [
        {
          id: "dep-1",
          model_name: "Qwen3-8B",
          status: "running",
          mode: "live",
          node_id: "n1",
          gateway_access: { api_key: "sk-nexus-K0-old", api_key_id: "gwk-0", api_key_prefix: "sk-nexus-K0...old", protocol: "openai-chat" }
        }
      ],
      total: 1,
      running_count: 1
    });
    const drafts = [];
    const fakeWin = { setTimeout: () => 1, clearTimeout() {}, setInterval: () => 1, clearInterval() {}, addEventListener() {}, removeEventListener() {} };
    const fakeDoc = { hidden: true, addEventListener() {}, removeEventListener() {}, querySelector: () => null };

    const page = scope.run(() =>
      loadSfcSetup(
        "features/deployments/DeploymentsPage.vue",
        ["freshKeyMap", "rotateKeyMutation", "goPlayground", "refreshAfterTuning", "tuningTarget", "deployments"],
        {
          vue: { ...vue, onMounted: () => {}, onBeforeUnmount: () => {} },
          "vue-router": { useRouter: () => ({ push() {} }) },
          "@tanstack/vue-query": {
            useQuery: (opts) => {
              if (opts.status === "active") {
                return { data: vue.ref(undefined), isPending: vue.ref(false), isLoading: vue.ref(false), isError: vue.ref(false), dataUpdatedAt: activeUpdatedAt };
              }
              return { data: recentData, isPending: vue.ref(false), isLoading: vue.ref(false), isError: vue.ref(false), dataUpdatedAt: recentUpdatedAt };
            },
            useMutation: makeFakeMutation(),
            useQueryClient: () => ({
              cancelQueries: async () => {},
              setQueriesData() {},
              removeQueries() {},
              invalidateQueries: async () => {}
            })
          },
          "@/shared/lazyModule": { lazyModule: (_n, fn) => fn },
          "@/shared/api/deploymentList": { deploymentListQuery: (opts) => opts },
          "@/shared/api/client": {
            resolveApiUrl: (p) => p,
            apiFetch: async (url) => {
              if (url.endsWith("/rotate-key?expected_binding=independent")) {
                return {
                  id: "dep-1",
                  model_name: "Qwen3-8B",
                  status: "running",
                  gateway_access: { api_key: "sk-nexus-K1-local", api_key_id: "gwk-1", api_key_prefix: "sk-nexus-K1...loc" }
                };
              }
              return { stage: "ready", ready: true };
            }
          },
          "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false, notify() {} }) },
          "@/shared/stores/draftStore": { useDraftStore: () => ({ setPlaygroundDraft: (d) => drafts.push(d) }) },
          "@/shared/utils/format": formatUtil,
          "@/features/accounts/remoteNode": { isDiscoveredCloud: () => false, remoteNodeSummary: () => undefined },
          "../playground/audioCapabilities": { deploymentAudioProtocol: () => "openai-chat", playgroundModality: () => "chat", toCompatibleDraftModality: () => "chat" },
          "./deploymentHelpers": { buildParamBadges: () => [], resolveCardTelemetry: () => ({}) },
          "./deploymentKeySync": deploymentKeySync,
          "../recipes/nodeSource": { isSshNode: () => false },
          "../accounts/poolQueries": {
            useAccountSummary: () => ({ data: vue.ref({ items: [], mode: "live" }) }),
            usePoolNodes: () => ({ data: vue.ref({ items: [] }) })
          },
          "../accounts/useNodeAccountPoints": { useNodeAccountPoints: () => ({ nowMs: vue.ref(Date.now()), nodePoints: () => undefined }) }
        },
        { window: fakeWin, document: fakeDoc }
      )
    );

    // 1. 本页重签得到 K1：在列表尚未刷新完成前，freshKeyMap 生效展示 K1
    await page.rotateKeyMutation.mutate(page.deployments.value[0]);
    assert.equal(page.freshKeyMap["dep-1"], "sk-nexus-K1-local");
    page.goPlayground(page.deployments.value[0]);
    assert.equal(drafts.at(-1).apiKey, "sk-nexus-K1-local");

    // 2. 跨标签页再次轮换为 K2 后本页刷新：服务端带回更新的 K2 与新前缀，freshKeyMap 必须自动清理，直达使用 K2
    recentUpdatedAt.value = Date.now() + 5000;
    recentData.value = {
      items: [
        {
          id: "dep-1",
          model_name: "Qwen3-8B",
          status: "running",
          mode: "live",
          node_id: "n1",
          gateway_access: { api_key: "sk-nexus-K2-remote", api_key_id: "gwk-2", api_key_prefix: "sk-nexus-K2...rem", protocol: "openai-chat" }
        }
      ],
      total: 1,
      running_count: 1
    };
    assert.equal(page.freshKeyMap["dep-1"], undefined, "服务端返回更新版本密钥后必须清理本地旧 freshKeyMap");
    page.goPlayground(page.deployments.value[0]);
    assert.equal(drafts.at(-1).apiKey, "sk-nexus-K2-remote", "直达试验场必须使用服务端最新密钥 K2");

    // 3. 原位重配更换部署编号时，refreshAfterTuning 清理旧部署的 freshKeyMap
    page.freshKeyMap["dep-old"] = "sk-nexus-stale";
    page.tuningTarget.value = { id: "dep-old" };
    await page.refreshAfterTuning({ id: "dep-new", gateway_access: { api_key: "sk-nexus-new" } });
    assert.equal(page.freshKeyMap["dep-old"], undefined);
  } finally {
    scope.stop();
  }
});

// ============================================================================
// 17. #1645 P2-1：自定义配方与显存矩阵磁盘上限对齐后端 2000 GB
// ============================================================================
test("1645-P2-1：自定义配方与显存矩阵磁盘上限对齐后端 2000 GB 且超限提示明确", () => {
  const scope = vue.effectScope();
  try {
    const importProps = vue.reactive({ open: true, editingRecipe: null, initialTab: "manual" });
    const importSetup = scope.run(() =>
      loadSfcSetup(
        "features/recipes/ImportRecipeModal.vue",
        ["form", "validateBasicFields"],
        {
          vue: { ...vue, onBeforeUnmount: () => {} },
          "./recipeName": { RECIPE_NAME_LIMIT: 100 },
          "@/shared/utils/safeUrl": { safeHref: (v) => v },
          "@/shared/api/client": { apiFetch: async () => ({}) },
          "@/shared/stores/uiStore": { useUiStore: () => ({ notify() {} }) },
          "@/shared/utils/format": formatUtil
        },
        { FileReader: { LOADING: 1 }, withDefaults: (d) => d, defineProps: () => importProps, defineEmits: () => () => {} }
      )
    );
    importSetup.form.name = "大盘配方";
    importSetup.form.estimated_disk_gb = 2001;
    assert.match(importSetup.validateBasicFields(), /不超过 2000 GB/);
    importSetup.form.estimated_disk_gb = 2000;
    assert.equal(importSetup.validateBasicFields(), "");

    const matrixProps = vue.reactive({ open: true, initial: null });
    const matrixSetup = scope.run(() =>
      loadSfcSetup(
        "features/recipes/VramMatrixModal.vue",
        ["form", "matrixRequest"],
        {
          vue,
          "vue-router": { useRouter: () => ({ push() {} }) },
          "./vramEstimate": vramEstimate,
          "./useVramMatrix": { useVramMatrix: () => ({ result: vue.ref(null), loading: vue.ref(false), error: vue.ref(""), retry() {} }), describeEstimate: () => "" },
          "@/shared/stores/draftStore": { useDraftStore: () => ({ setRacerDraft() {} }) }
        },
        { withDefaults: (d) => d, defineProps: () => matrixProps, defineEmits: () => () => {} }
      )
    );
    matrixSetup.form.estimated_disk_gb = 3500;
    assert.equal(matrixSetup.matrixRequest.value.estimated_disk_gb, 2000, "显存矩阵磁盘请求值应与后端 2000 GB 上限对齐");
    assert.match(readSrc("features/recipes/VramMatrixModal.vue"), /max="2000"/);
  } finally {
    scope.stop();
  }
});

// ============================================================================
// 18. #1645 P2-2：DeployProgressPanel 补充 isStopped 耗时文案与中性灰样式
// ============================================================================
test("1645-P2-2：部署进度面板已停服状态展示中性灰与停服/持久化耗时文案，不落入进行中蓝标", async () => {
  const scope = vue.effectScope();
  try {
    const baseImports = {
      vue: { ...vue, onBeforeUnmount: () => {} },
      "@/shared/stores/uiStore": { useUiStore: () => vue.reactive({ privacyMask: false }) },
      "@/shared/utils/format": formatUtil,
      "./vramEstimate": vramEstimate,
      "./deployDiagnostics": { classifyLogLineTone: () => "", diagnoseDeploymentLogs: () => null },
      "./nodeSource": { formatSshEndpoint: () => "", isSshNode: () => false, nodeSourceBadgeClass: () => "", nodeSourceShortLabel: () => "云端卡" },
      "./deployProgress": deployProgress
    };
    const fakeWin = { setInterval: () => 1, clearInterval() {} };

    // 情况一：未曾就绪即被停服 -> 显示「已停服」且采用中性灰，不显示「已耗时 mm:ss」
    const stoppedUnreadyProps = vue.reactive({
      deployment: { id: "d-stop-1", status: "stopped", created_at: "2026-12-15T00:00:00Z", elapsed_seconds: 0, model_name: "Qwen3-8B", logs: [], mode: "live", node_id: "n1", node_name: "A100" },
      protocol: "openai-chat",
      polling: false
    });
    const setup1 = scope.run(() =>
      loadSfcSetup(
        "features/recipes/DeployProgressPanel.vue",
        [
          "isStopped", "isReady", "isFailed", "diagnosis", "stageTone", "stageText",
          "elapsedBadgeText", "waitingForProbe", "startupProgress", "adaptedStatus",
          "activeMilestoneIdx", "hostIsSsh", "hostEndpoint", "logsExpanded", "logLines",
          "logsPlainText", "scrollLogsToBottom", "displayText", "DEPLOY_MILESTONES",
          "classifyLogLineTone", "nodeSourceBadgeClass", "nodeSourceShortLabel"
        ],
        baseImports,
        { window: fakeWin, defineProps: () => stoppedUnreadyProps, defineEmits: () => () => {} }
      )
    );
    assert.equal(setup1.isStopped.value, true);
    assert.equal(setup1.elapsedBadgeText.value, "已停服");
    const html1 = await renderSfcWithSetup(
      "features/recipes/DeployProgressPanel.vue",
      { ...setup1, ...stoppedUnreadyProps, emit: () => {} },
      stoppedUnreadyProps,
      { StatusBadge: passthroughComponent("StatusBadge"), CopyButton: passthroughComponent("CopyButton"), DeploymentStartupProgress: passthroughComponent("DeploymentStartupProgress") }
    );
    assert.doesNotMatch(html1, /已耗时/);
    assert.match(html1, /border-nexus-border bg-nexus-surface text-nexus-muted/);

    // 情况二：曾经就绪（带持久化启动耗时）后停服 -> 显示「启动耗时 1 分 35 秒」
    stoppedUnreadyProps.deployment = {
      ...stoppedUnreadyProps.deployment,
      ready_at: "2026-12-15T00:01:35Z",
      elapsed_seconds: 95
    };
    assert.equal(setup1.elapsedBadgeText.value, "启动耗时 1 分 35 秒");
  } finally {
    scope.stop();
  }
});

// ============================================================================
// 19. #1645 P2-3：DeployWizardModal 重试部署重置替换确认 + 布尔型参数勾选开关
// ============================================================================
test("1645-P2-3：返回调参重部署重置替换旧模型确认，布尔高级参数渲染复选开关并保持严格布尔值", async () => {
  const scope = vue.effectScope();
  try {
    const props = vue.reactive({
      open: true,
      recipe: {
        id: "custom-bool",
        name: "自定义布尔配方",
        estimated_disk_gb: 20,
        default_gpu: "L4",
        extracted_params: [
          { key: "enable_prefix_caching", label: "启用前缀缓存", type: "boolean", default: true },
          { key: "trust_remote_code", label: "信任远端代码", type: "boolean", default: false }
        ]
      },
      nodes: [{ id: "n1", name: "L4卡", status: "running", mode: "live", source_type: "colab", gpu_type: "L4-24GB", vram_total_gb: 24 }],
      activeDeployments: [],
      preferredNodeId: "n1"
    });
    const ui = vue.reactive({ privacyMask: false, notify() {} });
    const wizard = scope.run(() =>
      loadSfcSetup(
        "features/recipes/DeployWizardModal.vue",
        [
          "deployResult", "deployError", "confirmReplaceBusy", "forceOverride",
          "handleRetryDeploy", "formParams", "otherParams", "advancedOpen",
          "onlineNodes", "chosenNode", "chosenNodeBusyModel", "busyStrategy",
          "vramStatus", "vramSegments", "effectiveTotalNeededGb", "hardwareBlocked",
          "blockedByVram", "needsReplaceConfirm", "mustReselectNode", "selectedNodeId",
          "chosenNodeIsSsh", "chosenNodeEndpoint", "chosenNodeDiskBudget", "quantParam",
          "contextParam", "estimate", "loading", "estimateError", "deploying", "ui",
          "formatNodeOption", "chooseNode", "handleSubmit", "goRacer", "goPlayground",
          "retry", "describeEstimate", "dynamicVramGb", "canCoexistOnBusyNode", "idleFitNode",
          "capacityById", "CONTEXT_PRESETS", "formatQuantLabel", "matchesContextPreset",
          "nodeSourceBadgeClass", "nodeSourceShortLabel", "nodeBillingHint"
        ],
        {
          vue,
          "vue-router": { useRouter: () => ({ push() {} }) },
          "@/features/accounts/remoteNode": { isDiscoveredCloud: () => false },
          "@/shared/api/client": { apiFetch: async () => ({}) },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/stores/draftStore": { useDraftStore: () => ({ setRacerDraft() {}, setPlaygroundDraft() {} }) },
          "@/shared/utils/format": formatUtil,
          "../playground/audioCapabilities": { playgroundModality: () => "chat", toCompatibleDraftModality: () => "chat" },
          "./useVramMatrix": { useVramMatrix: () => ({ result: vue.ref({ required_vram_gb: 10, node_capacities: [{ node_id: "n1", total_vram_gb: 24, occupied_vram_gb: 0, active_deployments: 0 }] }), loading: vue.ref(false), error: vue.ref(""), retry() {} }), describeEstimate: () => "预计显存" },
          "./vramEstimate": vramEstimate,
          "./nodeSource": {
            evaluateDiskBudget: () => ({ exceeds: false, message: "磁盘安全" }),
            formatSshEndpoint: () => "",
            isExclusivelyLocked: () => false,
            isSshNode: () => false,
            nodeBillingHint: () => "云端计费",
            pickDefaultDeployNode: (nodes, usable) => nodes.find(usable),
            nodeSourceBadgeClass: () => "",
            nodeSourcePrefix: () => "",
            nodeSourceShortLabel: () => "云端卡"
          }
        },
        { withDefaults: (d) => d, defineProps: () => props, defineEmits: () => () => {} }
      )
    );

    // 1. 验证重试部署重置 confirmReplaceBusy 与 forceOverride
    wizard.deployResult.value = { id: "dep-done", recipe_name: "自定义布尔配方" };
    wizard.confirmReplaceBusy.value = true;
    wizard.forceOverride.value = true;
    wizard.deployError.value = "上次错误";
    wizard.handleRetryDeploy();
    assert.equal(wizard.deployResult.value, null);
    assert.equal(wizard.deployError.value, "");
    assert.equal(wizard.confirmReplaceBusy.value, false, "返回调参重部署必须清空替换旧模型确认勾选");
    assert.equal(wizard.forceOverride.value, false, "返回调参重部署必须清空强制覆盖勾选");

    // 2. 验证布尔参数默认值为严格布尔且模板渲染为 checkbox
    assert.strictEqual(wizard.formParams.enable_prefix_caching, true);
    assert.strictEqual(wizard.formParams.trust_remote_code, false);
    wizard.advancedOpen.value = true;
    const html = await renderSfcWithSetup(
      "features/recipes/DeployWizardModal.vue",
      { ...wizard, ...props, ...formatUtil, emit: () => {} },
      props,
      { ModalDialog: passthroughComponent("ModalDialog"), DeploySuccessView: passthroughComponent("DeploySuccessView"), RouterLink: passthroughComponent("RouterLink") }
    );
    assert.match(html, /启用前缀缓存/);
    assert.match(html, /type="checkbox"/);
    assert.match(html, /开启/);
    assert.match(html, /关闭/);
  } finally {
    scope.stop();
  }
});

// ============================================================================
// 20a. #1645 P2-4a：DeploymentCard 向 NodeAccountPoints 补传无主显卡标识
// ============================================================================
test("1645-P2-4a：在线模型卡片向 NodeAccountPoints 正确透传无主卡与停机无主卡标识", async () => {
  const scope = vue.effectScope();
  try {
    const ui = vue.reactive({ privacyMask: false, notify() {} });
    const receivedProps = [];
    const probeNodeAccountPoints = vue.defineComponent({
      name: "NodeAccountPoints",
      props: ["account", "label", "linked", "accountMissing", "stoppedAccountMissing", "simulation"],
      setup(p) {
        receivedProps.push({ accountMissing: p.accountMissing, stoppedAccountMissing: p.stoppedAccountMissing });
        return () => vue.h("div", p.stoppedAccountMissing ? "原账号已删除（已确认停机）" : p.accountMissing ? "所属账号已删除" : "所属账号待核对");
      }
    });

    const cardProps = vue.reactive({
      deployment: { id: "dep-orphan", model_name: "Qwen3-8B", recipe_name: "Qwen3-8B", status: "running", created_at: "2026-12-15T00:00:00Z", node_id: "n-miss", node_name: "无主卡", mode: "live", tuning_protocol: "openai-chat" },
      active: true,
      hostNode: { id: "n-miss", name: "无主卡", source_type: "colab", status: "running", mode: "live", account_id: "gone-acc", account_alias: "", account_missing: true, verified_stopped: false },
      accountPoints: undefined,
      accountNowMs: Date.parse("2026-12-15T01:00:00Z"),
      telemetry: { vramUsedGb: 8, vramTotalGb: 24, vramPercent: 33, gpuUtilPercent: 20, temperatureC: 55, live: true, sourceLabel: "实时" },
      paramBadges: [],
      defaultBaseUrl: "http://localhost/v1"
    });
    const fakeWin = { setInterval: () => 1, clearInterval() {}, setTimeout, clearTimeout };
    const cardSetup = scope.run(() =>
      loadSfcSetup(
        "features/deployments/DeploymentCard.vue",
        [
          "ui", "logsOpen", "guideOpen", "bundleCopied", "resolvedApiKey", "isReadyNow",
          "waitingForProbe", "isStarting", "canViewProgress", "startupElapsedSeconds",
          "persistedReadySeconds", "modalityMeta", "displayText", "startupProgress",
          "adaptedStage", "modelIcons", "logLines", "logsPlainText", "diagnosis",
          "hostIsSsh", "hostSshEndpoint", "hostAccountMissing", "hostStoppedAccountMissing",
          "showKeepAliveBar", "keepAliveMinutes", "KEEP_ALIVE_PRESETS",
          "toggleLogs", "logLineClass", "handleDiagnosisAction", "copyBundleSafely",
          "scrollLogsToBottom", "nodeSourceBadgeClass", "nodeSourceShortLabel",
          "formatTimerClock", "formatHumanDuration"
        ],
        {
          vue: { ...vue, onBeforeUnmount: () => {} },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil,
          "../playground/audioCapabilities": { deploymentAudioProtocol: () => "openai-chat" },
          "../recipes/vramEstimate": vramEstimate,
          "../recipes/deployDiagnostics": { classifyLogLineTone: () => "", diagnoseDeploymentLogs: () => null },
          "../recipes/nodeSource": { formatSshEndpoint: () => "", isSshNode: () => false, nodeSourceBadgeClass: () => "", nodeSourceShortLabel: () => "云端卡" },
          "../recipes/deployProgress": deployProgress
        },
        { window: fakeWin, defineProps: () => cardProps, defineEmits: () => () => {} }
      )
    );

    const htmlRunning = await renderSfcWithSetup(
      "features/deployments/DeploymentCard.vue",
      { ...cardSetup, ...cardProps, ...formatUtil, emit: () => {} },
      cardProps,
      {
        StatusBadge: passthroughComponent("StatusBadge"),
        GpuTelemetryBar: passthroughComponent("GpuTelemetryBar"),
        CopyButton: passthroughComponent("CopyButton"),
        ClientConnectDrawer: passthroughComponent("ClientConnectDrawer"),
        ModelSpeedReadout: passthroughComponent("ModelSpeedReadout"),
        NodeAccountPoints: probeNodeAccountPoints,
        NodeExpiryCountdown: passthroughComponent("NodeExpiryCountdown"),
        DeploymentStartupProgress: passthroughComponent("DeploymentStartupProgress")
      }
    );
    assert.equal(receivedProps.at(-1).accountMissing, true);
    assert.equal(receivedProps.at(-1).stoppedAccountMissing, false);
    assert.match(htmlRunning, /所属账号已删除/);

    // 72 小时已确认停机无主卡应透传 stoppedAccountMissing=true
    cardProps.active = false;
    cardProps.hostNode = { ...cardProps.hostNode, status: "stopped", verified_stopped: true };
    const htmlStopped = await renderSfcWithSetup(
      "features/deployments/DeploymentCard.vue",
      { ...cardSetup, ...cardProps, ...formatUtil, emit: () => {} },
      cardProps,
      {
        StatusBadge: passthroughComponent("StatusBadge"),
        GpuTelemetryBar: passthroughComponent("GpuTelemetryBar"),
        CopyButton: passthroughComponent("CopyButton"),
        ClientConnectDrawer: passthroughComponent("ClientConnectDrawer"),
        ModelSpeedReadout: passthroughComponent("ModelSpeedReadout"),
        NodeAccountPoints: probeNodeAccountPoints,
        NodeExpiryCountdown: passthroughComponent("NodeExpiryCountdown"),
        DeploymentStartupProgress: passthroughComponent("DeploymentStartupProgress")
      }
    );
    assert.equal(receivedProps.at(-1).accountMissing, false);
    assert.equal(receivedProps.at(-1).stoppedAccountMissing, true);
    assert.match(htmlStopped, /原账号已删除（已确认停机）/);
  } finally {
    scope.stop();
  }
});
