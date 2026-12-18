// v2.2.58 全自动异步抢卡引擎前端单元测试：
// 1) 异步配额接口封装与校验；2) 账号卡片 ready / tos_required / unavailable 渲染与交互；
// 3) 抢卡页多账号多区域全面放行公开异步接口账号；4) 实时事件流异步/同步通道柔和徽章与脱敏。
import test from "node:test";
import assert from "node:assert/strict";
import * as vue from "vue";
import * as formatUtil from "../src/shared/utils/format.ts";
import * as gpuEligibility from "../src/features/accounts/gpuEligibility.ts";
import * as racerAccounts from "../src/features/racer/racerAccounts.ts";
import * as taskStatus from "../src/features/racer/taskStatus.ts";

const plain = (v) => JSON.parse(JSON.stringify(v));
import {
  FakeApiError,
  loadSfcSetup,
  loadTs,
  makeFakeMutation,
  passthroughComponent,
  readSrc,
  renderSfcWithSetup
} from "./s54-setup.js";

function loadAsyncQuotaModule(apiFetchImpl = async () => ({})) {
  return loadTs("shared/api/asyncQuota.ts", {
    "./client": { apiFetch: apiFetchImpl }
  });
}

function makeAccount(overrides = {}) {
  return {
    id: "acc-cli-1",
    alias: "东京主力号",
    email: "tokyo@example.invalid",
    tier: "pro",
    role: "compute",
    status: "active",
    active_gpu_count: 0,
    cu_balance: 120,
    cu_balance_reported: true,
    expiring_soon_cu: 0,
    cli_managed: true,
    cli_web_oauth: false,
    has_credentials: true,
    ...overrides
  };
}

// ============================================================================
// 1. 异步配额辅助模块：类型兼容、项目编号校验、外链安全与接口调用契约
// ============================================================================
test("S58-01：asyncQuota 模块严格校验项目编号、安全兜底控制台外链并规范调用 async-quota 接口", async () => {
  const calls = [];
  const mod = loadAsyncQuotaModule(async (path, opts) => {
    calls.push({ path, opts });
    return {
      account_id: "acc/1",
      async_quota_project: "colab-nexus-1234abcd",
      async_quota_source: "auto",
      async_api_status: "ready",
      async_api_message: "已自动创建并启用配额项目",
      async_checked_at: "2026-12-18T06:00:00Z",
      console_url: "https://console.cloud.google.com/"
    };
  });

  // 仅真实官方命令行算力账号展示引导
  assert.equal(mod.isOfficialCliAccount(makeAccount(), false), true);
  assert.equal(mod.isOfficialCliAccount(makeAccount(), true), false, "演练模式不得展示异步配额引导");
  assert.equal(mod.isOfficialCliAccount(makeAccount({ cli_web_oauth: true }), false), false, "网页授权公开号本身已走异步通道");
  assert.equal(mod.isOfficialCliAccount(makeAccount({ cli_managed: false }), false), false);
  assert.equal(mod.isOfficialCliAccount(makeAccount({ role: "storage" }), false), false, "纯存储号不参与抢卡");

  // 兼容旧数据（entitlements 为空或新字段缺失）
  assert.deepEqual(plain(mod.readAccountAsyncQuota(makeAccount({ entitlements: undefined }))), {
    status: "",
    projectId: "",
    source: "",
    message: "",
    checkedAt: ""
  });
  assert.equal(mod.formatAsyncQuotaSource("auto"), "自动隔离项目");
  assert.equal(mod.formatAsyncQuotaSource("manual"), "手动指定");
  assert.equal(mod.formatAsyncQuotaSource("global"), "全局默认项目");
  assert.equal(mod.formatAsyncQuotaSource(""), "");

  // 项目编号合法性与头注入防护校验（与后端正则 ^[a-z][a-z0-9-]{4,28}[a-z0-9]$ 完全一致）
  assert.deepEqual(plain(mod.validateAsyncQuotaProjectId("  colab-nexus-a1b2c3d4  ")), {
    valid: true,
    normalized: "colab-nexus-a1b2c3d4",
    error: ""
  });
  assert.equal(mod.validateAsyncQuotaProjectId("abcde").valid, false, "少于 6 位必须拒绝");
  assert.equal(mod.validateAsyncQuotaProjectId("a".repeat(31)).valid, false, "超过 30 位必须拒绝");
  assert.equal(mod.validateAsyncQuotaProjectId("Colab-Upper-1").valid, false, "大写字母必须拒绝");
  assert.equal(mod.validateAsyncQuotaProjectId("1abc-proj").valid, false, "数字开头必须拒绝");
  assert.equal(mod.validateAsyncQuotaProjectId("abc-proj-").valid, false, "连字符结尾必须拒绝");
  assert.equal(mod.validateAsyncQuotaProjectId("abc-proj\r\nX-Evil: 1").valid, false, "换行注入必须拒绝");
  assert.equal(mod.validateAsyncQuotaProjectId("   ").valid, false, "空串必须拒绝");

  // 控制台外链安全兜底
  assert.equal(mod.resolveSafeConsoleUrl("https://console.cloud.google.com/terms"), "https://console.cloud.google.com/terms");
  assert.equal(mod.resolveSafeConsoleUrl("javascript:alert(1)"), "https://console.cloud.google.com/");
  assert.equal(mod.resolveSafeConsoleUrl("http://evil.example/"), "https://console.cloud.google.com/");
  assert.equal(mod.resolveSafeConsoleUrl(""), "https://console.cloud.google.com/");

  // 接口路径与载荷契约校验
  await mod.setupAccountAsyncQuota("acc/1", { action: "auto" });
  await mod.setupAccountAsyncQuota("acc-2", { action: "set", quota_project_id: "  my-gcp-proj-01 " });
  await mod.setupAccountAsyncQuota("acc-2", { action: "clear", quota_project_id: "   " });

  assert.equal(calls.length, 3);
  assert.equal(calls[0].path, "/api/accounts/acc%2F1/async-quota");
  assert.deepEqual(plain(calls[0].opts), { method: "POST", body: { action: "auto" } });
  assert.equal(calls[1].path, "/api/accounts/acc-2/async-quota");
  assert.deepEqual(plain(calls[1].opts), { method: "POST", body: { action: "set", quota_project_id: "my-gcp-proj-01" } });
  assert.deepEqual(plain(calls[2].opts), { method: "POST", body: { action: "clear" } });
});

// ============================================================================
// 2. 账号卡片异步通道渲染：ready / tos_required / unavailable / 空态 / 非命令行号过滤
// ============================================================================
async function mountAsyncQuotaBar(account, options = {}) {
  const apiCalls = [];
  const notifies = [];
  const updatedEvents = [];
  const ui = vue.reactive({
    privacyMask: Boolean(options.privacyMask),
    notify: (tone, title, detail) => notifies.push({ tone, title, detail })
  });
  const asyncQuotaMod = loadAsyncQuotaModule(
    options.apiFetch ??
      (async (path, opts) => {
        apiCalls.push({ path, opts });
        return options.response ?? {
          account_id: account.id,
          async_quota_project: "colab-nexus-88aa99bb",
          async_quota_source: "auto",
          async_api_status: "ready",
          async_api_message: "已自动启用异步抢卡加速通道",
          async_checked_at: "2026-12-18T06:30:00Z",
          console_url: "https://console.cloud.google.com/"
        };
      })
  );
  const propsData = vue.reactive({
    account,
    simulationMode: Boolean(options.simulationMode)
  });
  const scope = vue.effectScope();
  const setup = scope.run(() =>
    loadSfcSetup(
      "features/accounts/AccountAsyncQuotaBar.vue",
      [
        "visible", "asyncState", "consoleUrl", "isPending", "pendingAction", "editorOpen",
        "projectInput", "validationError", "readySummary", "readyTooltip", "displayMessage",
        "toggleEditor", "handleProjectInput", "runAction", "submitManualProject"
      ],
      {
        vue,
        "@/shared/api/asyncQuota": asyncQuotaMod,
        "@/shared/stores/uiStore": { useUiStore: () => ui },
        "@/shared/utils/format": formatUtil
      },
      {
        withDefaults: (d) => d,
        defineProps: () => propsData,
        defineEmits: () => (ev, payload) => {
          if (ev === "updated") updatedEvents.push(payload);
        }
      }
    )
  );
  const renderHtml = () =>
    renderSfcWithSetup(
      "features/accounts/AccountAsyncQuotaBar.vue",
      { ...setup, ...propsData },
      propsData
    );
  return { scope, setup, propsData, ui, apiCalls, notifies, updatedEvents, renderHtml };
}

test("S58-02：账号卡片按 async_api_status 精准渲染 ready、tos_required、unavailable 与空态，且仅对官方命令行号显示", async () => {
  // 1) ready 态：绿色徽章「异步抢卡已就绪」+ 来源与项目号 + 「调整」入口 + 隐私模式脱敏
  const readyCtx = await mountAsyncQuotaBar(
    makeAccount({
      entitlements: {
        async_api_status: "ready",
        async_quota_project: "colab-nexus-a1b2c3d4",
        async_quota_source: "auto",
        async_api_message: "异步通道已通过验证",
        async_checked_at: "2026-12-18T06:00:00Z"
      }
    })
  );
  try {
    const html = await readyCtx.renderHtml();
    assert.match(html, /data-async-status="ready"/);
    assert.match(html, /异步抢卡已就绪/);
    assert.match(html, /自动隔离项目/);
    assert.match(html, /colab-nexus-a1b2c3d4/);
    assert.match(html, /调整/);

    // 隐私模式开启后项目编号必须脱敏，不泄露明文
    readyCtx.ui.privacyMask = true;
    const maskedHtml = await readyCtx.renderHtml();
    assert.doesNotMatch(maskedHtml, /colab-nexus-a1b2c3d4/, "隐私模式下不得泄露明文配额项目编号");
    assert.match(maskedHtml, /\*\*\*\*/);
  } finally {
    readyCtx.scope.stop();
  }

  // 2) tos_required 态：温和琥珀提示条 + 外链「打开谷歌云同意条款」+「同意后一键启用」
  const tosCtx = await mountAsyncQuotaBar(
    makeAccount({
      id: "acc-tos",
      entitlements: {
        async_api_status: "tos_required",
        async_api_message: "请先在谷歌云控制台接受服务条款"
      }
    })
  );
  try {
    const html = await tosCtx.renderHtml();
    assert.match(html, /data-async-status="tos_required"/);
    assert.match(html, /需同意谷歌云服务条款以解锁异步抢卡（未同意前自动走同步接口）/);
    assert.match(html, /打开谷歌云同意条款/);
    assert.match(html, /href="https:\/\/console\.cloud\.google\.com\/"/);
    assert.match(html, /target="_blank"/);
    assert.match(html, /rel="noopener noreferrer"/);
    assert.match(html, /同意后一键启用/);
  } finally {
    tosCtx.scope.stop();
  }

  // 3) unavailable 与空态：渲染清爽小按钮「检测并启用异步抢卡」
  for (const entitlements of [{ async_api_status: "unavailable", async_api_message: "配额项目暂未启用接口" }, undefined]) {
    const idleCtx = await mountAsyncQuotaBar(makeAccount({ entitlements }));
    try {
      const html = await idleCtx.renderHtml();
      assert.match(html, /检测并启用异步抢卡/);
      assert.match(html, /高级配额项目/);
      if (entitlements) {
        assert.match(html, /异步抢卡暂不可用/);
        assert.match(html, /配额项目暂未启用接口/);
      }
    } finally {
      idleCtx.scope.stop();
    }
  }

  // 4) 网页授权公开账号、纯存储号与演练模式账号不显示引导条
  for (const [label, acc, sim] of [
    ["网页授权公开号", makeAccount({ cli_web_oauth: true }), false],
    ["纯存储号", makeAccount({ role: "storage" }), false],
    ["演练模式", makeAccount(), true]
  ]) {
    const hiddenCtx = await mountAsyncQuotaBar(acc, { simulationMode: sim });
    try {
      const html = await hiddenCtx.renderHtml();
      assert.equal(hiddenCtx.setup.visible.value, false, `${label} 不得展示异步通道引导条`);
      assert.doesNotMatch(html, /async-quota-bar/);
    } finally {
      hiddenCtx.scope.stop();
    }
  }

  // 5) 核实 AccountCardsSection 挂载了 AccountAsyncQuotaBar 且 AccountsPage 监听 async-quota-updated 触发刷新
  assert.match(readSrc("features/accounts/AccountCardsSection.vue"), /<AccountAsyncQuotaBar[\s\S]*@updated="emit\('async-quota-updated'/);
  assert.match(readSrc("features/accounts/AccountsPage.vue"), /@async-quota-updated="invalidateAll"/);
});

// ============================================================================
// 3. 账号卡片异步通道交互流：一键启用、手动指定保存与校验、恢复自动、报错恢复
// ============================================================================
test("S58-03：一键启用、手动指定保存并验证、格式校验拦截与恢复自动全流程正确调用接口并刷新", async () => {
  const requests = [];
  let nextResponse = null;
  let shouldThrow = null;

  const ctx = await mountAsyncQuotaBar(
    makeAccount({
      id: "acc-flow-1",
      alias: "瑞典加速号",
      entitlements: { async_api_status: "tos_required" }
    }),
    {
      apiFetch: async (path, opts) => {
        requests.push({ path, opts });
        if (shouldThrow) throw shouldThrow;
        return nextResponse;
      }
    }
  );

  try {
    // 1) 「同意后一键启用」调用 action: "auto"，成功后即时更新态、弹中文成功 Toast 并派发 updated 事件
    nextResponse = {
      account_id: "acc-flow-1",
      async_quota_project: "colab-nexus-auto01",
      async_quota_source: "auto",
      async_api_status: "ready",
      async_api_message: "已自动建项并验证通过",
      async_checked_at: "2026-12-18T06:40:00Z"
    };
    await ctx.setup.runAction("auto");
    assert.equal(requests.length, 1);
    assert.equal(requests[0].path, "/api/accounts/acc-flow-1/async-quota");
    assert.deepEqual(plain(requests[0].opts.body), { action: "auto" });
    assert.equal(ctx.setup.asyncState.value.status, "ready");
    assert.equal(ctx.setup.asyncState.value.projectId, "colab-nexus-auto01");
    assert.equal(ctx.updatedEvents.length, 1);
    assert.equal(ctx.notifies.at(-1).tone, "success");
    assert.match(ctx.notifies.at(-1).title, /异步抢卡已就绪/);

    // 2) 展开内联配置面板：先输入非法项目号，必须本地校验拦截而不发请求
    ctx.setup.toggleEditor();
    assert.equal(ctx.setup.editorOpen.value, true);
    assert.equal(ctx.setup.projectInput.value, "colab-nexus-auto01");
    const editorHtml = await ctx.renderHtml();
    assert.match(editorHtml, /保存并验证/);
    assert.match(editorHtml, /恢复自动/);

    ctx.setup.projectInput.value = "INVALID_UPPER";
    await ctx.setup.submitManualProject();
    assert.equal(requests.length, 1, "非法项目号不得发起接口请求");
    assert.match(ctx.setup.validationError.value, /小写字母/);

    // 3) 输入合法手动项目编号并保存验证（action: "set"）
    nextResponse = {
      account_id: "acc-flow-1",
      async_quota_project: "my-custom-quota-01",
      async_quota_source: "manual",
      async_api_status: "ready",
      async_api_message: "手动项目验证成功"
    };
    ctx.setup.projectInput.value = "my-custom-quota-01";
    await ctx.setup.submitManualProject();
    assert.equal(requests.length, 2);
    assert.deepEqual(plain(requests[1].opts.body), { action: "set", quota_project_id: "my-custom-quota-01" });
    assert.equal(ctx.setup.editorOpen.value, false, "保存成功后应自动收起内联面板");
    assert.equal(ctx.setup.asyncState.value.source, "manual");
    assert.match(ctx.setup.readySummary.value, /手动指定 · my-custom-quota-01/);
    assert.equal(ctx.updatedEvents.length, 2);

    // 4) 恢复自动（action: "clear"）
    ctx.setup.toggleEditor();
    nextResponse = {
      account_id: "acc-flow-1",
      async_quota_project: "colab-nexus-auto02",
      async_quota_source: "auto",
      async_api_status: "ready",
      async_api_message: "已清除手动覆盖并恢复自动项目"
    };
    await ctx.setup.runAction("clear");
    assert.equal(requests.length, 3);
    assert.deepEqual(plain(requests[2].opts.body), { action: "clear" });
    assert.equal(ctx.setup.editorOpen.value, false);
    assert.equal(ctx.setup.projectInput.value, "");
    assert.equal(ctx.setup.asyncState.value.source, "auto");

    // 5) 后端报错时弹错误 Toast 且释放 loading 锁
    shouldThrow = new FakeApiError(500, "谷歌云接口临时超时");
    await ctx.setup.runAction("auto");
    assert.equal(ctx.setup.isPending.value, false);
    assert.equal(ctx.notifies.at(-1).tone, "error");
    assert.match(ctx.notifies.at(-1).detail, /谷歌云接口临时超时/);
  } finally {
    ctx.scope.stop();
  }
});

// ============================================================================
// 4. 抢卡页多账号多区域放行：公开异步接口账号与原生命令行账号统一并发
// ============================================================================
async function mountRacerPageForS58(options = {}) {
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
  const accountsData = vue.ref(
    options.accountsData ?? {
      mode: "live",
      items: [
        makeAccount({
          id: "acc-public-1",
          alias: "公开异步甲",
          email: "pub1@example.invalid",
          cli_managed: true,
          cli_web_oauth: true,
          cu_balance: 0,
          cu_balance_reported: false
        }),
        makeAccount({
          id: "acc-public-2",
          alias: "公开异步乙",
          email: "pub2@example.invalid",
          cli_managed: false,
          cli_web_oauth: false,
          cu_balance: 0,
          cu_balance_reported: false
        }),
        makeAccount({
          id: "acc-cli-ready",
          alias: "原生异步丙",
          email: "cli3@example.invalid",
          cli_managed: true,
          cli_web_oauth: false,
          cu_balance: 150,
          cu_balance_reported: true,
          entitlements: {
            async_api_status: "ready",
            async_quota_project: "colab-nexus-11223344",
            async_quota_source: "auto"
          }
        })
      ]
    }
  );
  const proxiesData = vue.ref(
    options.proxiesData ?? {
      regions: [
        { region_code: "US", region_label: "美国", enabled_nodes: 2, healthy_nodes: 2, best_latency_ms: 120, colab_recommended: true },
        { region_code: "JP", region_label: "日本", enabled_nodes: 2, healthy_nodes: 2, best_latency_ms: 95, colab_recommended: true },
        { region_code: "KR", region_label: "韩国", enabled_nodes: 1, healthy_nodes: 1, best_latency_ms: 110, colab_recommended: true }
      ]
    }
  );
  const tasksData = vue.ref(options.tasksData ?? { items: [], running_count: 0, won_count: 0 });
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
  const { useRacerConcurrency } = loadTs("features/racer/useRacerConcurrency.ts", { vue, "./taskStatus": taskStatus });

  const scope = vue.effectScope();
  const racer = scope.run(() =>
    loadSfcSetup(
      "features/racer/RacerPage.vue",
      [
        "form", "accounts", "healthyAccounts", "participating", "permitted",
        "selectedAccountIds", "validRegionCodes", "regionInputError",
        "canStartRace", "buildRequest", "retryBlockReasons", "toggleAccount", "resetAccountPool"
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
              return { data: proxiesData, isLoading: vue.ref(false), isError: vue.ref(false), isFetching: vue.ref(false), refetch: async () => ({ isError: false }) };
            }
            if (key === "racer-tasks") {
              return { data: tasksData, isLoading: vue.ref(false), isError: vue.ref(false), isFetching: vue.ref(false), dataUpdatedAt: vue.ref(Date.now()), refetch: async () => ({ isError: false }) };
            }
            return { data: vue.ref({ items: [] }), isLoading: vue.ref(false), isError: vue.ref(false), isFetching: vue.ref(false), refetch: async () => ({ isError: false }) };
          },
          useMutation: makeFakeMutation(),
          useQueryClient: () => ({ invalidateQueries: () => {}, fetchQuery: async () => ({ logs: [] }) })
        },
        "@/shared/api/client": { ApiError: FakeApiError, apiFetch: async () => ({ ok: true }) },
        "@/shared/stores/draftStore": { useDraftStore: () => draftStore },
        "@/shared/stores/uiStore": { useUiStore: () => ui },
        "@/shared/utils/format": formatUtil,
        "../accounts/gpuEligibility": gpuEligibility,
        "../accounts/poolQueries": { useAccountSync: () => ({ syncingAccountIds: vue.ref(new Set()), syncAccount() {} }) },
        "./racerAccounts": racerAccounts,
        "./useRacerDraft": racerDraftMod,
        "./taskStatus": taskStatus,
        "./useRacerConcurrency": { useRacerConcurrency }
      }
    )
  );
  await vue.nextTick();
  return { scope, racer, accountsData, proxiesData, tasksData, notifies };
}

test("S58-04：抢卡页全面放行公开异步接口账号参与默认全池、多账号混选错峰发车与多区域代理并发", async () => {
  const ctx = await mountRacerPageForS58({
    tasksData: {
      items: [
        {
          id: "t-pub-multi",
          name: "公开异步多区域历史任务",
          mode: "live",
          status: "failed",
          max_attempts: 0,
          account_ids: ["acc-public-1", "acc-cli-ready"],
          gpu_priority: ["G4-Blackwell-96GB"],
          region_codes: ["US", "JP"]
        }
      ],
      running_count: 0,
      won_count: 0
    }
  });
  try {
    // 1) 默认全池包含全部 3 个健康账号（含 2 个公开异步号 + 1 个原生命令行号）
    assert.equal(ctx.racer.form.accountIds, null);
    assert.deepEqual(
      ctx.racer.participating.value.map((a) => a.id),
      ["acc-public-1", "acc-public-2", "acc-cli-ready"],
      "默认全池必须纳入公开异步接口账号"
    );
    assert.equal(ctx.racer.canStartRace.value, true);

    // 2) 全池请求启用多区域并发 + 错峰发车
    ctx.racer.form.multiRegionEnabled = true;
    ctx.racer.form.regionCodes = ["US", "JP", "KR"];
    ctx.racer.form.includeDirectRegion = false;
    ctx.racer.form.staggerAccounts = true;
    const poolReq = plain(ctx.racer.buildRequest());
    assert.equal(poolReq.multi_region_enabled, true);
    assert.deepEqual(poolReq.region_codes, ["US", "JP", "KR"]);
    assert.equal(poolReq.include_direct_region, false);
    assert.equal(poolReq.stagger_accounts, true);

    // 3) 显式混选公开账号与原生账号不再报 mixedPublicAccounts 错误，且允许关闭本机直连纯走多区域代理
    ctx.racer.form.accountIds = ["acc-public-1", "acc-public-2", "acc-cli-ready"];
    await vue.nextTick();
    assert.equal(ctx.racer.canStartRace.value, true);
    const mixedReq = plain(ctx.racer.buildRequest());
    assert.deepEqual(mixedReq.account_ids, ["acc-public-1", "acc-public-2", "acc-cli-ready"]);
    assert.equal(mixedReq.multi_region_enabled, true);
    assert.deepEqual(mixedReq.region_codes, ["US", "JP", "KR"]);
    assert.equal(mixedReq.include_direct_region, false);

    // 4) 单选公开账号同样走多区域代理，不再被锁死直连
    ctx.racer.form.accountIds = ["acc-public-1"];
    await vue.nextTick();
    assert.equal(ctx.racer.canStartRace.value, true);
    const singlePublicReq = plain(ctx.racer.buildRequest());
    assert.deepEqual(singlePublicReq.account_ids, ["acc-public-1"]);
    assert.equal(singlePublicReq.multi_region_enabled, true);
    assert.deepEqual(singlePublicReq.region_codes, ["US", "JP", "KR"]);
    assert.equal(singlePublicReq.include_direct_region, false);

    // 5) 历史多账号+多区域公开任务重试不再被旧限制阻断
    assert.equal(ctx.racer.retryBlockReasons.value["t-pub-multi"], undefined, "公开异步多账号多区域任务应允许原参数重试");

    // 6) 安全红线仍在：公开账号在关闭本机直连且未选有效地区时依然拦截，绝不静默退化直连
    ctx.racer.form.regionCodes = [];
    ctx.racer.form.includeDirectRegion = false;
    await vue.nextTick();
    assert.equal(ctx.racer.canStartRace.value, false);
    assert.throws(() => ctx.racer.buildRequest(), /可用代理地区|本机直连/);
  } finally {
    ctx.scope.stop();
  }
});

test("S58-05：RacerAccountPicker 与 RacerOverview 正确呈现公开异步多区域通道且移除旧警告", async () => {
  const scope = vue.effectScope();
  try {
    const accounts = [
      makeAccount({ id: "acc-pub", alias: "公开号", cli_managed: true, cli_web_oauth: true, cu_balance_reported: false }),
      makeAccount({ id: "acc-cli-ok", alias: "异步命令行号", cli_managed: true, cli_web_oauth: false, entitlements: { async_api_status: "ready" } }),
      makeAccount({ id: "acc-cli-sync", alias: "同步命令行号", cli_managed: true, cli_web_oauth: false })
    ];
    const pickerProps = vue.reactive({
      checkedAt: Date.now(),
      gpuTargets: ["G4-Blackwell-96GB"],
      accounts,
      recheckIds: new Set(),
      syncingAccountIds: new Set(),
      selectedAccountIds: null,
      healthyCount: 3,
      hasZeroBalance: false,
      participatingCount: 3,
      skippedAccountCount: 0,
      isZeroAccounts: false
    });
    const pickerSetup = scope.run(() =>
      loadSfcSetup(
        "features/racer/RacerAccountPicker.vue",
        ["ui", "router", "choices", "showSingleAccountPoolHint", "accountChannelTag", "isAsyncChannelAccount"],
        {
          vue,
          "vue-router": { useRouter: () => ({ push() {} }) },
          "@/shared/stores/uiStore": { useUiStore: () => vue.reactive({ privacyMask: false }) },
          "@/shared/utils/format": formatUtil,
          "../accounts/gpuEligibility": gpuEligibility,
          "./racerAccounts": racerAccounts
        },
        {
          defineProps: () => pickerProps,
          defineEmits: () => () => {}
        }
      )
    );
    const pickerHtml = await renderSfcWithSetup(
      "features/racer/RacerAccountPicker.vue",
      { ...pickerSetup, ...pickerProps, ...formatUtil, ...racerAccounts, emit: () => {} },
      pickerProps,
      {
        AccountOrbit: passthroughComponent("AccountOrbit"),
        HardwareRecheck: passthroughComponent("HardwareRecheck"),
        RouterLink: passthroughComponent("RouterLink")
      }
    );
    assert.match(pickerHtml, /默认全池 3 个/);
    assert.match(pickerHtml, /公开异步/);
    assert.match(pickerHtml, /命令行·异步/);
    assert.match(pickerHtml, /命令行多区域/);
    assert.doesNotMatch(pickerHtml, /公开直连/);
    assert.doesNotMatch(pickerHtml, /请单独选择一个通过云端公开接口申请的账号/);

    // RacerOverview 正常显示多区域数量而非锁死直连
    const overviewProps = vue.reactive({
      hasTasks: true,
      running: 1,
      activeSummary: "G4 · 已选 3 个区域",
      wins: 2,
      winner: "G4-Blackwell-96GB",
      accounts: 3,
      participating: 3,
      balance: 200,
      multiRegion: true,
      selectedRegions: 3,
      healthyRegions: 4,
      regions: 5,
      tasksLoading: false,
      accountsLoading: false,
      regionsLoading: false,
      accountsFailed: false,
      regionsFailed: false
    });
    const overviewSetup = scope.run(() =>
      loadSfcSetup(
        "features/racer/RacerOverview.vue",
        ["metrics"],
        { vue },
        { defineProps: () => overviewProps }
      )
    );
    const overviewHtml = await renderSfcWithSetup(
      "features/racer/RacerOverview.vue",
      { ...overviewSetup, ...overviewProps },
      overviewProps,
      { BalanceOrbit: passthroughComponent("BalanceOrbit") }
    );
    assert.match(overviewHtml, /3<\/span><span[^>]*>个区域/);
    assert.doesNotMatch(overviewHtml, /平台自动分配运行区域/);
  } finally {
    scope.stop();
  }
});

// ============================================================================
// 5. 抢卡实时事件流：柔和突出「异步通道 / 同步回退 / 同步通道」且隐私脱敏兼容
// ============================================================================
test("S58-06：RacerLogTerminal 柔和标注异步通道与同步回退状态、支持筛选且隐私模式不泄露别名", async () => {
  const scope = vue.effectScope();
  try {
    const ui = vue.reactive({ privacyMask: false });
    const termProps = vue.reactive({
      mode: "live",
      taskId: "t-async-1",
      taskName: "全自动异步抢卡",
      winDurations: new Map(),
      runningCount: 1,
      privacyTargets: [{ value: "东京主力甲", kind: "alias" }],
      seedLogs: [
        {
          task_id: "t-async-1",
          seq: 1,
          type: "gpu_attempt",
          region: "JP",
          attempt: 1,
          timestamp: "2026-12-18T06:50:00Z",
          message: "东京主力甲·异步通道 经日本代理发起 G4-Blackwell-96GB 申请（跨过 30 秒截断）"
        },
        {
          task_id: "t-async-1",
          seq: 2,
          type: "warn",
          region: "US",
          attempt: 1,
          timestamp: "2026-12-18T06:50:05Z",
          message: "备用号乙·异步 配额接口返回 403，已当场无缝降级至同步通道继续尝试"
        },
        {
          task_id: "t-async-1",
          seq: 3,
          type: "gpu_attempt",
          region: "KR",
          attempt: 1,
          timestamp: "2026-12-18T06:50:08Z",
          message: "备用号乙·同步通道 经韩国代理发起 L4-24GB 申请"
        }
      ]
    });
    const termSetup = scope.run(() =>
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
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil
        },
        {
          window: { setInterval: () => 1, clearInterval: () => {} },
          defineProps: () => termProps,
          defineEmits: () => () => {}
        }
      )
    );

    assert.equal(termSetup.visibleLines.value.length, 3);
    assert.deepEqual(plain(termSetup.visibleLines.value[0].channelBadge), { kind: "async", label: "异步通道" });
    assert.deepEqual(plain(termSetup.visibleLines.value[1].channelBadge), { kind: "fallback", label: "同步回退" });
    assert.deepEqual(plain(termSetup.visibleLines.value[2].channelBadge), { kind: "sync", label: "同步通道" });

    const html = await renderSfcWithSetup(
      "features/racer/RacerLogTerminal.vue",
      { ...termSetup, ...termProps, emit: () => {} },
      termProps,
      { CopyButton: passthroughComponent("CopyButton") }
    );
    assert.match(html, /data-channel="async"[^>]*>异步通道/);
    assert.match(html, /data-channel="fallback"[^>]*>同步回退/);
    assert.match(html, /data-channel="sync"[^>]*>同步通道/);
    assert.match(html, /跨过 30 秒截断/, "完整日志正文不得被截断");
    assert.doesNotMatch(html, /log-channel[^"]*animate-pulse/, "通道徽章应柔和展示，不得闪烁");

    // 隐私模式下新增「·异步通道 / ·同步通道 / ·异步」复合前缀正确脱敏
    ui.privacyMask = true;
    const masked0 = termSetup.renderLogMessage(termSetup.visibleLines.value[0], false);
    const masked1 = termSetup.renderLogMessage(termSetup.visibleLines.value[1], false);
    const masked2 = termSetup.renderLogMessage(termSetup.visibleLines.value[2], false);
    assert.ok(!masked0.includes("东京主力甲"), "已知别名在异步通道前缀下不得泄露");
    assert.ok(!masked1.includes("备用号乙"), "未知别名在 ·异步 复合前缀下必须兜底脱敏");
    assert.ok(!masked2.includes("备用号乙"), "未知别名在 ·同步通道 复合前缀下必须兜底脱敏");
    assert.match(masked0, /异步通道/);

    // 关键词筛选支持按通道名称快速定位
    ui.privacyMask = false;
    termSetup.filterKeyword.value = "同步回退";
    assert.equal(termSetup.visibleLines.value.length, 1);
    assert.equal(termSetup.visibleLines.value[0].seq, 2);
  } finally {
    scope.stop();
  }
});

// ============================================================================
// 6. 审查加固（P2-5）：全量 ASCII 控制字符拦截、谷歌云控制台域名白名单、吐司历史项目号与代理脱敏
// ============================================================================
test("S58-07a：P2-5 拦截全量 ASCII 控制字符（含首尾 \\x0b/\\x0c 及 \\x00/\\x07/\\x1b/\\x7f）", () => {
  const mod = loadAsyncQuotaModule();

  for (const [label, sample] of [
    ["首部垂直制表 \\x0b", "\x0bcolab-nexus-123456"],
    ["尾部换页符 \\x0c", "colab-nexus-123456\x0c"],
    ["空字节 \\x00", "colab-nexus\x00-123456"],
    ["转义符 \\x1b", "colab-nexus-\x1b123456"],
    ["删除符 \\x7f", "colab-nexus-123456\x7f"],
    ["响铃符 \\x07", "colab-\x07nexus-1234"]
  ]) {
    const check = mod.validateAsyncQuotaProjectId(sample);
    assert.equal(check.valid, false, `${label} 必须被拦截`);
    assert.match(check.error, /控制字符/, `${label} 应明确提示不可包含控制字符`);
  }
});

test("S58-07b：P2-5 resolveSafeConsoleUrl 严格收紧谷歌云控制台域名白名单", () => {
  const mod = loadAsyncQuotaModule();

  assert.equal(
    mod.resolveSafeConsoleUrl("https://console.cloud.google.com/"),
    "https://console.cloud.google.com/"
  );
  assert.equal(
    mod.resolveSafeConsoleUrl("https://console.cloud.google.com/terms?hl=zh-CN"),
    "https://console.cloud.google.com/terms?hl=zh-CN"
  );
  assert.equal(
    mod.resolveSafeConsoleUrl("https://CONSOLE.CLOUD.GOOGLE.COM/welcome#tos"),
    "https://console.cloud.google.com/welcome#tos"
  );
  for (const [label, badUrl] of [
    ["第三方 HTTPS 钓鱼域", "https://evil.example/terms"],
    ["前缀伪造域名", "https://console.cloud.google.com.evil.com/terms"],
    ["未授权子域", "https://sub.console.cloud.google.com/terms"],
    ["带凭据用户信息", "https://user:pass@console.cloud.google.com/terms"],
    ["非标准端口", "https://console.cloud.google.com:8443/terms"],
    ["含控制字符", "https://console.cloud.google.com/terms\x00evil"],
    ["含反斜杠混淆", "https://console.cloud.google.com\\@evil.example/terms"],
    ["明文 HTTP", "http://console.cloud.google.com/terms"]
  ]) {
    assert.equal(
      mod.resolveSafeConsoleUrl(badUrl),
      "https://console.cloud.google.com/",
      `${label} 必须回退至官方固定地址`
    );
  }
});

test("S58-07c：P2-5 notifyResult 隐私模式完整脱敏 proxy_url_masked 与历史 asyncState.value.projectId", async () => {
  let step = 0;
  const ctx = await mountAsyncQuotaBar(
    makeAccount({
      id: "acc-mask-1",
      alias: "机密主力号",
      email: "secret@example.invalid",
      proxy_url_masked: "socks5://proxy-tokyo.internal:10808",
      entitlements: {
        async_api_status: "ready",
        async_quota_project: "legacy-proj-alpha01",
        async_quota_source: "manual"
      }
    }),
    {
      privacyMask: true,
      apiFetch: async () => {
        step += 1;
        if (step === 1) {
          return {
            account_id: "acc-mask-1",
            async_quota_project: "mid-proj-beta02",
            async_quota_source: "manual",
            async_api_status: "ready",
            async_api_message:
              "已替换旧项目 legacy-proj-alpha01，经代理 socks5://proxy-tokyo.internal:10808 启用 mid-proj-beta02"
          };
        }
        return {
          account_id: "acc-mask-1",
          async_quota_project: "colab-nexus-next03",
          async_quota_source: "auto",
          async_api_status: "ready",
          async_api_message:
            "已清除旧项目 mid-proj-beta02，经代理 socks5://proxy-tokyo.internal:10808 启用 colab-nexus-next03"
        };
      }
    }
  );
  try {
    await ctx.setup.runAction("set", "mid-proj-beta02");
    const notice1 = ctx.notifies.at(-1);
    assert.ok(notice1, "第一次操作应触发通知吐司");
    assert.ok(!notice1.detail.includes("socks5://proxy-tokyo.internal:10808"), `不得泄露代理地址：${notice1.detail}`);
    assert.ok(!notice1.detail.includes("proxy-tokyo.internal"), `不得泄露代理主机名：${notice1.detail}`);
    assert.ok(!notice1.detail.includes("legacy-proj-alpha01"), `不得泄露原始历史项目号：${notice1.detail}`);
    assert.ok(!notice1.detail.includes("mid-proj-beta02"), `不得泄露新项目号：${notice1.detail}`);

    // 连续二次操作（列表尚未刷新，历史值来自 localResult 中的 asyncState.value.projectId）
    await ctx.setup.runAction("clear");
    const notice2 = ctx.notifies.at(-1);
    assert.ok(notice2, "第二次操作应触发通知吐司");
    assert.ok(!notice2.detail.includes("socks5://proxy-tokyo.internal:10808"), `不得泄露代理地址：${notice2.detail}`);
    assert.ok(!notice2.detail.includes("proxy-tokyo.internal"), `不得泄露代理主机名：${notice2.detail}`);
    assert.ok(!notice2.detail.includes("mid-proj-beta02"), `不得泄露上次操作后的历史项目号：${notice2.detail}`);
    assert.ok(!notice2.detail.includes("colab-nexus-next03"), `不得泄露新自动项目号：${notice2.detail}`);
    assert.match(notice2.detail, /\*\*\*\*/);
  } finally {
    ctx.scope.stop();
  }
});
