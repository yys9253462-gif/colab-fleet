// S68 计算单元费率、四层续航与全量显存/磁盘门禁前端收口专项回归测试（真实逻辑执行 + SFC 响应式校验）
import test from "node:test";
import assert from "node:assert/strict";
import { existsSync, readFileSync } from "node:fs";
import { dirname, posix } from "node:path";
import { runInNewContext } from "node:vm";
import ts from "typescript";
import * as vue from "vue";
import { parse as parseSfc } from "vue/compiler-sfc";

const SRC_ROOT = new URL("../src/", import.meta.url);
const readSrc = (rel) => readFileSync(new URL(rel, SRC_ROOT), "utf8");
const stubIcon = new Proxy({}, { get: () => ({}) });

function resolveSrcRel(fromRel, spec) {
  let base = "";
  if (spec.startsWith("@/")) {
    base = spec.slice(2);
  } else if (spec.startsWith("./") || spec.startsWith("../")) {
    base = posix.normalize(posix.join(dirname(fromRel), spec));
  } else {
    return null;
  }
  for (const cand of [base, `${base}.ts`, `${base}/index.ts`]) {
    if (existsSync(new URL(cand, SRC_ROOT))) return cand;
  }
  return null;
}

function execModule(code, imports = {}, globals = {}, currentRel = "index.ts", cache = new Map()) {
  const exportsObj = {};
  const { outputText } = ts.transpileModule(code, {
    compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.CommonJS }
  });
  runInNewContext(outputText, {
    console, Date, Math, Number, String, Array, Object, Set, Map, RegExp, Error, Promise,
    URL, URLSearchParams, setTimeout, clearTimeout, setInterval, clearInterval,
    ...globals,
    exports: exportsObj,
    require(name) {
      if (Object.hasOwn(imports, name)) return imports[name];
      if (name === "vue") return vue;
      if (name === "@/shared/lazyModule") return { lazyModule: (_n, load) => load };
      if (name === "lucide-vue-next") return stubIcon;
      if (name.endsWith(".css") || name.endsWith(".vue")) return {};
      const rel = resolveSrcRel(currentRel, name);
      if (rel) {
        if (cache.has(rel)) return cache.get(rel);
        const mod = execModule(readSrc(rel), imports, globals, rel, cache);
        cache.set(rel, mod);
        return mod;
      }
      throw new Error(`测试未提供依赖：${name}（来自 ${currentRel}）`);
    }
  });
  return exportsObj;
}

function loadTsModule(rel, imports = {}, globals = {}) {
  return execModule(readSrc(rel), imports, globals, rel, new Map());
}

function execSfcSetup(rel, exportNames, imports = {}, globals = {}) {
  const { descriptor } = parseSfc(readSrc(rel), { filename: rel });
  const body =
    (descriptor.scriptSetup?.content ?? "") +
    (exportNames.length ? `\nexport { ${exportNames.join(", ")} };\n` : "");
  return execModule(body, imports, globals, rel, new Map());
}

// =========================================================================
// 1. 包 A 唯一权威硬件规格、真机可用显存与中文单位对齐（CU-P0-01, CU-P2-04）
// =========================================================================

test("S68-01：gpuTiers、TPU 费率与 vramEstimate 规范常量 100% 对齐包 A 真机规格", () => {
  const { GPU_TIER_SPECS, TPU_TIER_SPECS } = loadTsModule("shared/utils/gpuTiers.ts");
  const { CANONICAL_GPU_VRAM_TIERS } = loadTsModule("features/recipes/vramEstimate.ts");

  const expectedGpu = {
    "T4-16GB": { usable: 15.0, safe: 13.8, rate: 1.32 },
    "L4-24GB": { usable: 22.49, safe: 20.69, rate: 2.73 },
    "A100-40GB": { usable: 39.59, safe: 36.42, rate: 11.77 },
    "A100-80GB": { usable: 79.15, safe: 72.82, rate: 14.5 },
    "H100-80GB": { usable: 79.15, safe: 72.82, rate: 19.6 },
    "G4-Blackwell-96GB": { usable: 95.59, safe: 87.94, rate: 12.35 }
  };
  for (const spec of GPU_TIER_SPECS) {
    const exp = expectedGpu[spec.tier];
    assert.ok(exp, `未预期的显卡档位：${spec.tier}`);
    assert.equal(spec.usableVramGb, exp.usable, `${spec.tier} 真机可用显存不匹配`);
    assert.equal(spec.safeVramGb, exp.safe, `${spec.tier} 92% 安全显存不匹配`);
    assert.equal(spec.cuPerHour, exp.rate, `${spec.tier} 权威费率不匹配`);
  }

  const tpuByTier = new Map(TPU_TIER_SPECS.map((s) => [s.tier, s.cuPerHour]));
  assert.equal(tpuByTier.get("V5E1"), 2.0);
  assert.equal(tpuByTier.get("V6E1"), 3.5);

  // 确保 vramEstimate 零依赖副本与 gpuTiers 数值零漂移
  assert.equal(CANONICAL_GPU_VRAM_TIERS.length, GPU_TIER_SPECS.length);
  for (const c of CANONICAL_GPU_VRAM_TIERS) {
    const match = GPU_TIER_SPECS.find((g) => g.tier === c.tier);
    assert.ok(match);
    assert.equal(c.usableVramGb, match.usableVramGb);
    assert.equal(c.cuPerHour, match.cuPerHour);
  }

  // 预算换算器：21 GB 模型超过真机 L4 92% 红线（20.69 GiB），应自动跳过 L4 推荐 A100-40GB，且使用简体中文单位
  const scope = vue.effectScope();
  try {
    const calc = scope.run(() =>
      execSfcSetup(
        "features/onboarding/AccountQuotaCalculatorModal.vue",
        ["targetVramNeedGb", "modelMatchRows", "bestFitTier", "runwayRows"],
        {
          "vue-router": { useRouter: () => ({ push() {} }) },
          "@/shared/stores/draftStore": { useDraftStore: () => ({ setRacerDraft() {} }) }
        },
        {
          defineProps: () => vue.reactive({ open: true, initialCu: 100 }),
          defineEmits: () => () => {}
        }
      )
    );
    calc.targetVramNeedGb.value = 21;
    const l4Row = calc.modelMatchRows.value.find((r) => r.tier === "L4-24GB");
    assert.equal(l4Row.fits, false, "21 GB 超过 L4 真机 20.69 GiB 安全线，不得标为可稳跑");
    assert.equal(calc.bestFitTier.value?.tier, "A100-40GB", "21 GB 最省推荐应落到 A100-40GB");
    const t4Runway = calc.runwayRows.value.find((r) => r.tier === "T4-16GB");
    assert.match(t4Runway.hoursText, /小时$/, "换算器续航单位必须为中文小时");
  } finally {
    scope.stop();
  }

  const calcSrc = readSrc("features/onboarding/AccountQuotaCalculatorModal.vue");
  assert.doesNotMatch(calcSrc, /toFixed\(1\)\}h/, "换算器不得再混用英文 h 单位");
  assert.doesNotMatch(readSrc("features/recipes/VramMatrixModal.vue"), /算力单元\/时/, "显存矩阵应统一为计算单元/时");
  assert.doesNotMatch(readSrc("features/racer/RacerOverview.vue"), /\bCU\b/, "抢卡概览应统一为中文计算单元");
  assert.equal(loadTsModule("features/accounts/accountPlans.ts").monthlyLabel(200), "200 计算单元/月");
});

// =========================================================================
// 2. 账号卡双键名兼容、纯存储防分裂与未确认到期日提示（CU-P0-05）
// =========================================================================

test("S68-02：AccountCardsSection 兼容 T4/L4 规范与简写键、阻止纯存储号分裂、消费实时续航与未确认到期日", () => {
  const accounts = [
    {
      id: "acc-alias",
      alias: "简写键号",
      email: "a@example.com",
      status: "active",
      role: "compute",
      cu_balance: 100,
      cu_balance_reported: true,
      active_gpu_count: 1,
      burn_rate_per_hour: 12.35,
      current_runway_hours: 0.03,
      has_unconfirmed_expiry: true,
      expiring_soon_cu: 0,
      estimated_hours_by_gpu: { T4: 75.8, L4: 36.6, "A100-40GB": 8.5, "G4-Blackwell-96GB": 8.1 }
    },
    {
      id: "acc-canonical",
      alias: "规范键号",
      email: "b@example.com",
      status: "active",
      role: "compute",
      cu_balance: 100,
      cu_balance_reported: true,
      active_gpu_count: 0,
      burn_rate_per_hour: 0,
      has_unconfirmed_expiry: false,
      expiring_soon_cu: 30,
      estimated_hours_by_gpu: { "T4-16GB": 60.0, "L4-24GB": 30.0 }
    },
    {
      id: "acc-storage",
      alias: "纯存储号",
      email: "s@example.com",
      status: "active",
      role: "storage",
      cu_balance: 120,
      cu_balance_reported: true,
      active_gpu_count: 0,
      burn_rate_per_hour: 0,
      has_unconfirmed_expiry: false,
      expiring_soon_cu: 50,
      estimated_hours_by_gpu: { "A100-40GB": 0, "G4-Blackwell-96GB": 0 }
    },
    {
      id: "acc-frozen",
      alias: "已冻结号",
      email: "f@example.com",
      status: "frozen",
      role: "compute",
      cu_balance: 80,
      cu_balance_reported: true,
      active_gpu_count: 0,
      expiring_soon_cu: 40
    }
  ];

  const scope = vue.effectScope();
  try {
    const sec = scope.run(() =>
      execSfcSetup(
        "features/accounts/AccountCardsSection.vue",
        ["cards", "statusCounts", "formatRunwayHours", "lookupEstimatedHoursByGpu"],
        {
          "@/shared/stores/uiStore": { useUiStore: () => vue.reactive({ privacyMask: false }) },
          "./manualSync": { syncWaitSeconds: () => 0 },
          "./gpuEligibility": {
            deniedFamilies: () => [],
            gpuEligibility: () => "allowed",
            gpuFamilies: ["T4", "L4", "A100", "H100", "G4"],
            preferredRaceTier: () => "L4-24GB"
          },
          "../racer/racerAccounts": { isAccountCooling: () => false }
        },
        {
          withDefaults: (_p, _d) => vue.reactive({
            accounts,
            loading: false,
            simulationMode: false,
            syncingAccountIds: new Set(),
            clearingCooldownId: null,
            initialFilter: "all",
            initialKeyword: ""
          }),
          defineProps: () => ({}),
          defineEmits: () => () => {},
          window: { setTimeout, clearTimeout }
        }
      )
    );

    const aliasCard = sec.cards.value.find((c) => c.acc.id === "acc-alias");
    const canonCard = sec.cards.value.find((c) => c.acc.id === "acc-canonical");
    const storageCard = sec.cards.value.find((c) => c.acc.id === "acc-storage");

    // 简写键 T4/L4 必须命中后端 75.8 / 36.6，不再掉回前端除法
    const aliasT4 = aliasCard.tiers.find((t) => t.tier === "T4-16GB");
    const aliasL4 = aliasCard.tiers.find((t) => t.tier === "L4-24GB");
    assert.equal(aliasT4.backendHours, 75.8);
    assert.equal(aliasL4.backendHours, 36.6);
    assert.equal(sec.formatRunwayHours(100, 1.32, aliasT4.backendHours, "compute"), "75.8 小时");

    // 规范键优先命中 60.0 / 30.0
    assert.equal(canonCard.tiers.find((t) => t.tier === "T4-16GB").backendHours, 60.0);
    assert.equal(canonCard.tiers.find((t) => t.tier === "L4-24GB").backendHours, 30.0);

    // 实时续航微额 0.03h 必须渲染“不足 0.1 小时”而非 0.0 小时
    assert.match(aliasCard.currentRunwaySummary, /不足 0\.1 小时/);
    assert.doesNotMatch(aliasCard.currentRunwaySummary, /0\.0 小时/);

    // 纯存储号所有档位续航统一为 0 小时，彻底消除同卡分裂
    for (const t of storageCard.tiers) {
      assert.equal(t.backendHours, 0, `纯存储号 ${t.tier} 必须为 0`);
      assert.equal(sec.formatRunwayHours(120, t.rate, t.backendHours, "storage"), "0 小时");
    }

    // 临期计数排除纯存储号和冻结号，只剩 acc-canonical（1 个）
    assert.equal(sec.statusCounts.value.expiring, 1);
  } finally {
    scope.stop();
  }
});

// =========================================================================
// 3. 决策 2 方案 A 四层主续航、微额 <0.05h 防抹零与跨页口径统一（CU-P1-05, CU-P2-02）
// =========================================================================

test("S68-03：DashboardPage / AccountOverview / AccountsPage / LedgerPage / PoolNodesSection 四层续航与边界口径一致", () => {
  const accountsSummary = vue.ref({
    mode: "live",
    total: 3,
    total_cu_balance: 1200.5,
    usable_cu_balance: 1200.5,
    active_billing_nodes_count: 2,
    total_burn_rate_cu_per_hour: 15.08,
    runway_burn_rate_cu_per_hour: 15.08,
    pool_runway_hours_at_current_burn: 0.03,
    min_active_account_runway_hours: 0.03,
    active_pool_runway_hours: 187.4,
    idle_standby_cu_balance: 1132.25,
    burn_forecast_text: "",
    items: [
      { id: "a1", alias: "在跑号", status: "active", role: "compute", cu_balance_reported: true, cu_balance: 10, expiring_soon_cu: 10 },
      { id: "a2", alias: "纯存储号", status: "active", role: "storage", cu_balance_reported: true, cu_balance: 50, expiring_soon_cu: 50 },
      { id: "a3", alias: "已冻结号", status: "frozen", role: "compute", cu_balance_reported: true, cu_balance: 60, expiring_soon_cu: 60 }
    ]
  });

  const ledgerSummary = vue.ref({
    mode: "live",
    total_cu_remaining: 1200.5,
    total_cu_balance: 1200.5,
    dispatchable_cu_remaining: 1200.5,
    active_burn_rate_per_hour: 15.08,
    runway_burn_rate_cu_per_hour: 15.08,
    estimated_runway_hours: 0.03,
    min_active_account_runway_hours: 0.03,
    active_pool_runway_hours: 187.4,
    idle_standby_cu_balance: 1132.25,
    today_consumed_cu: 12,
    window_consumed_cu: 80,
    total_consumed_cu: 80,
    live_total_cu: 80,
    simulation_total_cu: 0,
    daily_curve: [],
    by_gpu: [],
    by_account: []
  });

  const scope = vue.effectScope();
  try {
    // 3A. DashboardPage
    const dash = scope.run(() =>
      execSfcSetup(
        "features/dashboard/DashboardPage.vue",
        ["runwayLabel", "allUnreported", "eligibleExpiringAccounts"],
        {
          "vue-router": { useRouter: () => ({ push() {} }) },
          "@tanstack/vue-query": {
            useQuery: (opts) => {
              const k = Array.isArray(opts.queryKey) ? opts.queryKey[0] : opts.queryKey.value?.[0];
              return {
                data: k === "accounts-summary" ? accountsSummary : k === "ledger-summary-30d" ? ledgerSummary : vue.ref(null),
                isLoading: vue.ref(false),
                isFetching: vue.ref(false),
                isError: vue.ref(false),
                refetch: async () => ({})
              };
            },
            useMutation: () => ({ isPending: vue.ref(false), mutate() {} }),
            useQueryClient: () => ({ invalidateQueries() {} })
          },
          "@/shared/api/client": { apiFetch: async () => ({}) },
          "@/shared/api/deploymentList": { deploymentListQuery: () => ({ queryKey: ["recipe-deployments"], queryFn: async () => ({}) }) },
          "@/shared/stores/draftStore": { useDraftStore: () => ({}) },
          "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false, notify() {}, openHealthCheck() {}, openQuotaCalc() {} }) },
          "@/features/accounts/remoteNode": { missingCloudReadings: () => false }
        }
      )
    );
    assert.match(dash.runwayLabel.value, /最快断卡 不足 0\.1 小时/, "总览主续航微额 <0.05h 不得四舍五入为 0.0 小时");
    assert.doesNotMatch(dash.runwayLabel.value, /0\.0 小时/);
    assert.match(dash.runwayLabel.value, /在跑账号池可续 187\.4 小时/);
    assert.match(dash.runwayLabel.value, /闲置备用 1,132\.3 计算单元/);
    assert.equal(dash.eligibleExpiringAccounts.value.length, 1, "总览临期必须排除纯存储与冻结号");

    // 全部活跃算力号均未公开时，即使存在已公开的纯存储号与冻结号，仍须保持 allUnreported=true 掩码
    accountsSummary.value = {
      ...accountsSummary.value,
      items: [
        { id: "a1", alias: "未公开算力号", status: "active", role: "compute", cu_balance_reported: false, cu_balance: 0, cli_managed: true, cli_web_oauth: false },
        { id: "a2", alias: "已公开纯存储号", status: "active", role: "storage", cu_balance_reported: true, cu_balance: 50 },
        { id: "a3", alias: "已公开冻结号", status: "frozen", role: "compute", cu_balance_reported: true, cu_balance: 60 }
      ]
    };
    assert.equal(dash.allUnreported.value, true, "总览 allUnreported 不得被存储号或冻结号破坏");

    // 3B. AccountOverview
    const overviewProps = vue.reactive({ summary: accountsSummary.value, loading: false });
    const overview = scope.run(() =>
      execSfcSetup("features/accounts/AccountOverview.vue", ["metrics"], {}, { defineProps: () => overviewProps })
    );
    const balMetricMasked = overview.metrics.value.find((m) => m.key === "balance");
    assert.equal(balMetricMasked.value, "待核实", "AccountOverview 全部活跃算力号未公开时必须显示掩码");

    overviewProps.summary = {
      ...accountsSummary.value,
      items: [{ id: "a1", alias: "在跑号", status: "active", role: "compute", cu_balance_reported: true, cu_balance: 10 }]
    };
    const rateMetric = overview.metrics.value.find((m) => m.key === "rate");
    assert.match(rateMetric.note, /最快断卡 不足 0\.1 小时/);
    assert.match(rateMetric.note, /在跑账号池可续 187\.4 小时/);
    assert.match(rateMetric.note, /闲置备用 1,132\.3 计算单元/);

    // 3C. LedgerPage（主副续航 + 未公开掩码 + 演练模式提示）
    const ledger = scope.run(() =>
      execSfcSetup(
        "features/ledger/LedgerPage.vue",
        ["mode", "allUnreported", "unreportedMaskLabel", "runwaySubtitle", "selectMode"],
        {
          "vue-router": { useRoute: () => vue.reactive({ query: {} }), useRouter: () => ({ push() {} }) },
          "@tanstack/vue-query": {
            useQuery: (opts) => {
              const k = vue.isRef(opts.queryKey) ? opts.queryKey.value[0] : opts.queryKey[0];
              if (k === "system-settings") return { data: vue.ref({ mode: "live" }), isSuccess: vue.ref(true), isError: vue.ref(false) };
              if (k === "accounts-summary") return { data: accountsSummary, isLoading: vue.ref(false), isFetching: vue.ref(false) };
              return { data: ledgerSummary, isLoading: vue.ref(false), isFetching: vue.ref(false), isError: vue.ref(false), refetch: async () => ({}) };
            },
            useMutation: () => ({ isPending: vue.ref(false), mutate() {} }),
            useQueryClient: () => ({ invalidateQueries() {} })
          },
          "@/shared/api/client": { apiFetch: async () => ({}), getStoredToken: () => "", handleUnauthorizedResponse() {}, resolveApiUrl: (p) => p },
          "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false, notify() {} }) },
          "@/shared/utils/download": { triggerBlobDownload() {} }
        },
        { window: { setTimeout, clearTimeout } }
      )
    );
    assert.equal(ledger.allUnreported.value, true, "账本页全池活跃算力号未公开时必须启用掩码");
    assert.equal(ledger.unreportedMaskLabel.value, "待核实");
    accountsSummary.value = {
      ...accountsSummary.value,
      items: [{ id: "a1", alias: "在跑号", status: "active", role: "compute", cu_balance_reported: true, cu_balance: 10 }]
    };
    assert.match(ledger.runwaySubtitle.value, /最快断卡 不足 0\.1 小时/);
    assert.doesNotMatch(ledger.runwaySubtitle.value, /0\.0 小时/);
    assert.match(ledger.runwaySubtitle.value, /在跑账号池可续 187\.4 小时/);
    assert.match(ledger.runwaySubtitle.value, /闲置备用 1,132\.3 计算单元/);
    ledger.selectMode("simulation");
    assert.match(ledger.runwaySubtitle.value, /仿真演练模式/);

    // 3D. PoolNodesSection 补算 orphan 游离实例燃速
    const pool = scope.run(() =>
      execSfcSetup(
        "features/accounts/PoolNodesSection.vue",
        ["onlineSummary"],
        {
          "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false }) },
          "./remoteNode": { isDiscoveredCloud: () => false, remoteNodeSummary: () => null },
          "./useNodeAccountPoints": { useNodeAccountPoints: () => ({ nowMs: vue.ref(Date.now()), nodePoints: () => undefined }) }
        },
        {
          withDefaults: () => vue.reactive({
            nodes: [
              { id: "n1", name: "运行卡", source_type: "colab", status: "running", gpu_type: "L4-24GB", vram_total_gb: 22.49, cu_per_hour: 2.73 },
              { id: "n2", name: "游离卡", source_type: "colab", status: "orphan", gpu_type: "G4-Blackwell-96GB", vram_total_gb: 95.59, cu_per_hour: 12.35 }
            ],
            loading: false,
            togglingNodeId: null,
            accounts: [],
            accountMode: "live",
            clearingStopped: false,
            reconcilingIds: new Set(),
            failedCloudNodeIds: new Set(),
            deploymentsByNode: {},
            initialStateFilter: "all"
          }),
          defineProps: () => ({}),
          defineEmits: () => () => {}
        }
      )
    );
    assert.equal(Number(pool.onlineSummary.value.totalBurnPerHour.toFixed(2)), 15.08, "显卡池筛选摘要栏必须补算 orphan 游离实例燃速");
    assert.equal(pool.onlineSummary.value.orphanBillingCount, 1);

    // 3E. DashboardPage 自有主机隐藏 0.00 计算单元/时 · 闲置 & AccountsPage 临期过滤
    assert.match(readSrc("features/dashboard/DashboardPage.vue"), /node\.source_type === 'ssh'.*自有主机不消耗计算单元/);
    const accPageSrc = readSrc("features/accounts/AccountsPage.vue");
    assert.match(accPageSrc, /acc\.role !== "storage"[\s\S]{0,200}cu_balance_reported !== false/);
  } finally {
    scope.stop();
  }
});

// =========================================================================
// 4. poolAccountPoints 免费 CPU 隔离、server_now 校准、最后 1 分钟步进与模型卡耗尽预警
// =========================================================================

test("S68-04：poolAccountPoints 隔离免费 CPU 会话并消费 server_now/后端续航，倒计时末分钟 1 秒步进，模型卡补齐提前耗尽预警", () => {
  const { poolAccountPoints } = loadTsModule("features/accounts/poolAccountPoints.ts");
  const { cloudNodeExpiryAt } = loadTsModule("features/accounts/nodeRelease.ts");
  const { resolveNextTickDelayMs } = loadTsModule("features/accounts/useNodeAccountPoints.ts");
  const { nodeBillingHint } = loadTsModule("features/recipes/nodeSource.ts");

  const serverNowIso = "2026-12-21T10:00:00Z";
  const serverNowMs = Date.parse(serverNowIso);
  const oneHourAgoIso = "2026-12-21T09:00:00Z";
  // 模拟浏览器本地时钟偏快 3 小时
  const skewedLocalNowMs = serverNowMs + 3 * 3_600_000;

  const accounts = [
    {
      id: "acc-mix",
      alias: "混跑号",
      status: "active",
      role: "compute",
      cu_balance: 100,
      cu_balance_observed: 100,
      cu_balance_observed_at: oneHourAgoIso,
      cu_balance_reported: true,
      current_runway_hours: 6.5,
      has_unconfirmed_expiry: true
    }
  ];
  const nodes = [
    {
      id: "node-race-g4",
      account_id: "acc-mix",
      mode: "live",
      source_type: "colab",
      status: "running",
      gpu_type: "G4-Blackwell-96GB",
      cu_per_hour: 12.35,
      estimated_runway_hours: 6.5,
      server_now: serverNowIso,
      runtime_started_at: oneHourAgoIso,
      created_at: oneHourAgoIso
    },
    {
      id: "node-race-cpu",
      account_id: "acc-mix",
      mode: "live",
      source_type: "colab",
      status: "running",
      gpu_type: "CPU",
      cu_per_hour: 0,
      server_now: serverNowIso,
      created_at: oneHourAgoIso
    }
  ];

  const map = poolAccountPoints(accounts, nodes, "live", skewedLocalNowMs, 0);
  const pts = map.get("acc-mix");
  assert.ok(pts);
  assert.equal(pts.rate, 12.35, "同账号挂免费 CPU 会话绝不可一票否决 G4 计费燃速");
  assert.notEqual(pts.estimateNote, "待核对费率");
  assert.equal(pts.runwayHours, 6.5, "必须优先消费后端权威 estimated_runway_hours");
  // 若按漂移本地时钟 +3h 会扣 4h*12.35=49.4，而按 server_now 只扣 1h*12.35=12.35 → 剩 87.65
  assert.equal(Number(pts.estimated.toFixed(2)), 87.65, "必须以 server_now 消除浏览器本地时钟漂移");
  assert.equal(pts.hasUnconfirmedExpiry, true);

  // 免费 T4 不硬套付费 24 小时销卡与按时计费
  const freeT4 = {
    id: "node-race-free-t4",
    source_type: "colab",
    status: "running",
    gpu_type: "T4-16GB",
    zero_cu_t4: true,
    cu_per_hour: 0,
    runtime_started_at: oneHourAgoIso,
    created_at: oneHourAgoIso
  };
  assert.equal(cloudNodeExpiryAt(freeT4, serverNowMs), null, "免费 T4 不得硬套付费 24 小时销卡倒计时");
  assert.match(nodeBillingHint(freeT4), /免费 T4/, "免费 T4 不得误标云端按时计费");

  // 倒计时进入最后 1 分钟自动切 1 秒步进
  const almostExpired = {
    id: "node-race-ending",
    source_type: "colab",
    status: "running",
    gpu_type: "L4-24GB",
    cu_per_hour: 2.73,
    runtime_started_at: new Date(serverNowMs - 24 * 3_600_000 + 45_000).toISOString(),
    created_at: new Date(serverNowMs - 24 * 3_600_000 + 45_000).toISOString()
  };
  assert.equal(resolveNextTickDelayMs([almostExpired], serverNowMs), 1_000, "距自动销卡不足 1 分钟时须切 1 秒步进消除 30 秒卡顿");

  // 在线模型卡提前耗尽联动预警
  const scope = vue.effectScope();
  try {
    const depCard = scope.run(() =>
      execSfcSetup(
        "features/deployments/DeploymentCard.vue",
        ["balanceRunsOutBeforeExpiry"],
        {
          "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false, notify() {} }) },
          "../playground/audioCapabilities": { deploymentAudioProtocol: () => "openai-chat" }
        },
        {
          defineProps: () => vue.reactive({
            deployment: { id: "d1", node_id: "node-race-g4", model_name: "m", recipe_name: "r", status: "running", created_at: oneHourAgoIso },
            active: true,
            hostNode: nodes[0],
            accountPoints: pts, // 续航 6.5h < 距 24h 销卡剩余 23h
            accountNowMs: serverNowMs,
            telemetry: { vramUsedGb: 10, vramTotalGb: 95.59, vramPercent: 10, gpuUtilPercent: 5, temperatureC: 40, live: true, sourceLabel: "" },
            paramBadges: [],
            defaultBaseUrl: ""
          }),
          defineEmits: () => () => {}
        }
      )
    );
    assert.equal(depCard.balanceRunsOutBeforeExpiry.value, true, "在线模型卡必须触发余额早于 24 小时销卡耗尽预警");
  } finally {
    scope.stop();
  }
});

// =========================================================================
// 5. 配方快筛 92%/90% 真机对齐 + 跳抢卡 minVramGb / 0.92 终结死循环（VR-P1-03）
// =========================================================================

test("S68-05：matchesRecipeGpuTier 对齐真机 92%/90% 上限，去抢大卡 minVramGb 除以 0.92 终结 23 GB→L4 死循环", () => {
  const {
    matchesRecipeGpuTier,
    calcMinVramGbForRacer,
    recommendedRacerTiersForVram
  } = loadTsModule("features/recipes/vramEstimate.ts");

  // 21.5 GB 多模态模型超过 L4 真机 92% 线（20.69 GiB），不得再命中 L4 快筛
  assert.equal(matchesRecipeGpuTier({ estimated_vram_gb: 21.5, default_gpu: "A100-40GB" }, "l4"), false);
  // 20.5 GB 常规模型与空卡 vLLM 均对齐后端与向导统一的 92% 安全线（20.69 GiB），20.8 GB 则超线拦截
  assert.equal(matchesRecipeGpuTier({ estimated_vram_gb: 20.5, default_gpu: "L4-24GB" }, "l4"), true);
  assert.equal(matchesRecipeGpuTier({ estimated_vram_gb: 20.5, default_gpu: "L4-24GB", workflow_json: { engine: "vllm" } }, "l4"), true);
  assert.equal(matchesRecipeGpuTier({ estimated_vram_gb: 20.8, default_gpu: "L4-24GB", workflow_json: { engine: "vllm" } }, "l4"), false);
  // 14.5 GB 超过 T4 真机 92%（13.80 GiB），不得命中 T4 快筛
  assert.equal(matchesRecipeGpuTier({ estimated_vram_gb: 14.5, default_gpu: "L4-24GB" }, "t4"), false);
  assert.equal(matchesRecipeGpuTier({ estimated_vram_gb: 13.5, default_gpu: "T4-16GB" }, "t4"), true);

  // 23 GB 模型跳抢卡：23 / 0.92 = 25，严格跨过 L4-24GB 锁定 A100-40GB 起步
  assert.equal(calcMinVramGbForRacer(23), 25);
  const tiers23 = recommendedRacerTiersForVram(23, "L4-24GB", false);
  assert.ok(!tiers23.includes("L4-24GB"), `23 GB 推荐档位不得包含 L4-24GB，实际：${tiers23.join(",")}`);
  assert.ok(tiers23.includes("A100-40GB"));

  // 验证 RecipesPage.goRaceForRecipe 真实写入的草稿
  let capturedDraft = null;
  const scope = vue.effectScope();
  try {
    const page = scope.run(() =>
      execSfcSetup(
        "features/recipes/RecipesPage.vue",
        ["goRaceForRecipe"],
        {
          "vue-router": { useRoute: () => vue.reactive({ query: {} }), useRouter: () => ({ push() {}, replace() {} }) },
          "@tanstack/vue-query": {
            useQuery: () => ({ data: vue.ref({ items: [], total: 0 }), isLoading: vue.ref(false), isFetching: vue.ref(false), isError: vue.ref(false), dataUpdatedAt: vue.ref(0), refetch: async () => ({}) }),
            useMutation: () => ({ isPending: vue.ref(false), mutate() {} }),
            useQueryClient: () => ({ invalidateQueries() {} })
          },
          "@/shared/api/client": { apiFetch: async () => ({}) },
          "@/shared/api/deploymentList": { deploymentListQuery: () => ({ queryKey: ["deps"], queryFn: async () => ({}) }) },
          "@/shared/lazyModule": { lazyModule: (_n, f) => f },
          "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false, notify() {} }) },
          "@/shared/stores/draftStore": { useDraftStore: () => ({ setRacerDraft: (d) => { capturedDraft = d; }, consumeDeployNodeDraft: () => null }) },
          "@/features/accounts/remoteNode": { isDiscoveredCloud: () => false },
          "../deployments/deploymentKeySync": { syncDeploymentKeys: async () => {} },
          "../playground/audioCapabilities": { playgroundModality: () => "chat", toCompatibleDraftModality: (v) => v }
        }
      )
    );
    page.goRaceForRecipe({ id: "m-23g", name: "23G 模型", estimated_vram_gb: 23, default_vram_gb: 23, default_gpu: "L4-24GB" });
    assert.ok(capturedDraft);
    assert.equal(capturedDraft.minVramGb, 25);
    assert.ok(!capturedDraft.gpuTiers.includes("L4-24GB"));
  } finally {
    scope.stop();
  }
});

// =========================================================================
// 6. V100/P100 拦截 Drama-3、后端 VRAMNodeCapacity 权威消费、磁盘超限阻断文案与矩阵去重
// =========================================================================

test("S68-06：消费后端 VRAMNodeCapacity 拦截 V100/P100 跑 Drama-3，双弹窗提前阻断磁盘超限并区分显存/磁盘文案", () => {
  const { nodeBudget } = loadTsModule("features/recipes/vramEstimate.ts");
  const { evaluateDiskBudget } = loadTsModule("features/recipes/nodeSource.ts");

  // 6A. 后端权威 VRAMNodeCapacity 拦截 V100 跑 Drama-3
  const v100Cap = {
    node_id: "ssh-v100",
    total_vram_gb: 32,
    occupied_vram_gb: 0,
    replace_occupied_vram_gb: 0,
    active_deployments: 0,
    lock_holder: "",
    required_vram_gb: 64,
    disk_limit_gb: 80,
    hardware_block_reason: "显卡架构不兼容拦截：Drama 3 需要算力 >= 8.0（V100 不支持）",
    allow_force_override: false
  };
  const v100Res = nodeBudget({ required_vram_gb: 64, tiers: [] }, "Tesla V100-SXM2-32GB", "int4", v100Cap);
  assert.match(v100Res.block, /V100|算力|不兼容/);
  assert.equal(v100Res.allowForceOverride, false);
  assert.equal(v100Res.diskLimitGb, 80);

  // 6B. 即使无 nodeCapacity 仅凭 tiers（兜底模式），P100/V100 也必须继承 SM80 硬件架构拦截
  const fallbackEstimate = {
    required_vram_gb: 64,
    tiers: [{ gpu_type: "T4-16GB", vram_gb: 16, usable_vram_gb: 15, headroom_gb: -49, status: "blocked", reason: "显卡架构不兼容拦截：Compute Capability 低于 8.0" }]
  };
  assert.ok(nodeBudget(fallbackEstimate, "Tesla P100-PCIE-16GB", "int4").block, "P100 兜底也必须拦截 Drama-3");
  assert.ok(nodeBudget(fallbackEstimate, "Tesla V100-SXM2-16GB", "int4").block, "V100 兜底也必须拦截 Drama-3");

  // 6C. evaluateDiskBudget 优先消费后端 disk_limit_gb
  const diskOver = evaluateDiskBudget(95, { source_type: "ssh", disk_total_gb: 500, disk_used_gb: 100 }, 195, 80);
  assert.equal(diskOver.exceeds, true);
  assert.equal(diskOver.referenceLimitGb, 80);

  // 6D. DeployWizardModal：显存绿灯但磁盘超后端 disk_limit_gb 时提前阻断并支持 forceOverride 解锁
  const scope = vue.effectScope();
  try {
    const fakeEstimate = vue.ref({
      required_vram_gb: 10,
      estimated_disk_gb: 120,
      disk_limit_gb: 195,
      disk_exceeded: false,
      estimate_basis: "recipe_baseline",
      tiers: [],
      node_capacities: [
        {
          node_id: "ssh-1",
          total_vram_gb: 24,
          occupied_vram_gb: 0,
          replace_occupied_vram_gb: 0,
          active_deployments: 0,
          lock_holder: "",
          required_vram_gb: 10,
          disk_limit_gb: 60,
          hardware_block_reason: "",
          allow_force_override: true
        }
      ]
    });
    const wiz = scope.run(() =>
      execSfcSetup(
        "features/recipes/DeployWizardModal.vue",
        ["selectedNodeId", "vramStatus", "vramOnlyBlocked", "diskBlocked", "blockedByVram", "forceOverride"],
        {
          "vue-router": { useRouter: () => ({ push() {} }) },
          "@/shared/api/client": { ApiError: Error, apiFetch: async () => ({ enabled: false }) },
          "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false, notify() {} }) },
          "@/shared/stores/draftStore": { useDraftStore: () => ({ setRacerDraft() {} }) },
          "@/features/accounts/remoteNode": { isDiscoveredCloud: () => false },
          "./useVramMatrix": {
            useVramMatrix: () => ({ result: fakeEstimate, updatedAt: vue.ref(10), requestedAt: vue.ref(5), loading: vue.ref(false), error: vue.ref(""), retry() {} }),
            describeEstimate: () => "按配方基线估算"
          },
          "../playground/audioCapabilities": { playgroundModality: () => "chat", toCompatibleDraftModality: (v) => v }
        },
        {
          withDefaults: () => vue.reactive({
            open: true,
            recipe: { id: "r1", name: "测试模型", estimated_vram_gb: 10, estimated_disk_gb: 120, default_gpu: "L4-24GB", extracted_params: [] },
            nodes: [{ id: "ssh-1", name: "自有主机", source_type: "ssh", status: "running", gpu_type: "RTX-4090", vram_total_gb: 24, disk_total_gb: 500, disk_used_gb: 430 }],
            activeDeployments: [],
            preferredNodeId: "ssh-1"
          }),
          defineProps: () => ({}),
          defineEmits: () => () => {}
        }
      )
    );
    assert.equal(wiz.vramStatus.value?.level, "safe", "显存处于绿灯");
    assert.equal(wiz.vramOnlyBlocked.value, false);
    assert.equal(wiz.diskBlocked.value, true, "磁盘超后端 disk_limit_gb 必须检出超限");
    assert.equal(wiz.blockedByVram.value, true, "磁盘超限时部署向导必须提前阻断提交按钮");
    wiz.forceOverride.value = true;
    assert.equal(wiz.blockedByVram.value, false, "勾选强制覆盖后磁盘超限应解除阻断");

    // 6E. TuningReconfigureModal：仅磁盘超限时区分文案，不误写成“显存超红线”
    const tun = scope.run(() =>
      execSfcSetup(
        "features/deployments/TuningReconfigureModal.vue",
        ["activeTab", "reconfigVramCheck", "reconfigDiskCheck", "reconfigVramExceeded", "reconfigDiskExceeded", "reconfigBlocked", "forceOverrideReconfig"],
        {
          "@/shared/api/client": { apiFetch: async () => ({}) },
          "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false, notify() {} }) },
          "./tuningVoice": { canUseVoiceLibrary: () => false, persistedVoice: () => "" },
          "../playground/audioCapabilities": { audioCapabilities: () => ({}), deploymentAudioProtocol: () => "openai-chat", validSpeaker: () => true },
          "../recipes/useVramMatrix": {
            useVramMatrix: () => ({ result: fakeEstimate, loading: vue.ref(false), error: vue.ref(""), retry() {} }),
            describeEstimate: () => "按配方基线估算"
          }
        },
        {
          defineProps: () => vue.reactive({
            open: true,
            deployment: { id: "dep-1", node_id: "ssh-1", recipe_id: "r1", model_name: "m", context_param_key: "ctx", params: { ctx: 16384 } },
            hostNode: { id: "ssh-1", name: "自有主机", source_type: "ssh", status: "running", gpu_type: "RTX-4090", vram_total_gb: 24, disk_total_gb: 500, disk_used_gb: 430 }
          }),
          defineEmits: () => () => {}
        }
      )
    );
    tun.activeTab.value = "reconfigure";
    assert.equal(tun.reconfigVramExceeded.value, false);
    assert.equal(tun.reconfigDiskExceeded.value, true);
    assert.equal(tun.reconfigBlocked.value, true);
    tun.forceOverrideReconfig.value = true;
    assert.equal(tun.reconfigBlocked.value, false);
  } finally {
    scope.stop();
  }

  // 验证模板按钮文案区分磁盘超上限 vs 显存超红线，且 VramMatrixModal 去重并清理冗余手写类型补丁
  assert.match(readSrc("features/recipes/DeployWizardModal.vue"), /磁盘超上限（请降档、清盘或勾选覆盖）/);
  assert.match(readSrc("features/deployments/TuningReconfigureModal.vue"), /磁盘超上限（请降档、清盘或勾选覆盖）/);
  assert.match(readSrc("features/recipes/VramMatrixModal.vue"), /matchesContextPreset\(form\.context_length/);
  assert.match(readSrc("features/recipes/VramMatrixModal.vue"), /tier\.usable_vram_gb/);
  assert.doesNotMatch(readSrc("features/accounts/poolAccountPoints.ts"), /PoolNodeOut"\].*&/);
  assert.doesNotMatch(readSrc("features/racer/RacerPage.vue"), /ListTasksOutputBody"\].*&/);
  assert.doesNotMatch(readSrc("features/recipes/DeployWizardModal.vue"), /VRAMNodeCapacityWithLock/);
});
