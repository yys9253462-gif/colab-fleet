// S95 V90 前端控制台、账本与隐私全量 12 条议题回归测试
// 覆盖：#35 / #37 / #50 / #58 / #62 / #64 / #67 / #68 / #71 / #77 / #84 / #86
import test from "node:test";
import assert from "node:assert/strict";
import * as vue from "vue";
import * as formatUtil from "../src/shared/utils/format.ts";
import * as trainingAvailabilityMod from "../src/features/training/trainingAvailability.ts";
import {
  iconProxy,
  iconStub,
  loadSfcSetup,
  loadTs,
  passthroughComponent,
  readSrc,
  renderSfcWithSetup
} from "./s54-setup.js";

const kokoroSpeakersMod = loadTs("features/playground/kokoroSpeakers.ts", {});
const audioCapsMod = loadTs("features/playground/audioCapabilities.ts", {
  "./kokoroSpeakers": kokoroSpeakersMod
});
const deploymentHelpers = loadTs("features/deployments/deploymentHelpers.ts", {
  "../playground/audioCapabilities": audioCapsMod
});
const remoteNodeMod = loadTs("features/accounts/remoteNode.ts", {
  vue,
  "@/shared/utils/format": formatUtil
});
const nodeReleaseMod = loadTs("features/accounts/nodeRelease.ts", {
  "@/shared/utils/format": formatUtil,
  "./remoteNode": remoteNodeMod
});
const poolAccountPointsMod = loadTs("features/accounts/poolAccountPoints.ts", {
  "./nodeRelease": nodeReleaseMod
});
const ledgerRecordsMod = loadTs("features/ledger/ledgerRecords.ts", {
  "@/shared/utils/format": formatUtil
});
const vramEstimateMod = loadTs("features/recipes/vramEstimate.ts", {});
const recipeGuideMod = loadTs("features/recipes/recipeGuide.ts", {
  "./vramEstimate": vramEstimateMod
});

// =========================================================================
// #35：显卡池预计可用 CU 启用 2 小时在途封顶并纳入待复核停机卡
// =========================================================================

test("S95-#35：poolAccountPoints 统一 2 小时在途窗口上限与待复核停机卡计费，消除预计可用 CU 与续航矛盾", async () => {
  const now = Date.parse("2026-12-31T12:00:00Z");
  const nowIso = new Date(now).toISOString();

  // 1) 主复现场景：观测 08:00、开卡 08:00、余额 10 CU、L4 2.73 CU/h，后端 2h 封顶续航 1.7h
  const acc4h = {
    id: "acc-fixture-4h",
    alias: "合成四小时号",
    status: "active",
    role: "compute",
    cu_balance: 10,
    cu_balance_observed: 10,
    cu_balance_reported: true,
    cu_balance_observed_at: "2026-12-31T08:00:00Z",
    current_runway_hours: 1.7
  };
  const node4h = {
    id: "node-race-fixture-4h",
    account_id: acc4h.id,
    mode: "live",
    source_type: "colab",
    status: "running",
    gpu_type: "L4-24GB",
    cu_per_hour: 2.73,
    created_at: "2026-12-31T08:00:00Z",
    runtime_started_at: "2026-12-31T08:00:00Z",
    server_now: nowIso,
    estimated_runway_hours: 1.7
  };
  const v4h = poolAccountPointsMod.poolAccountPoints([acc4h], [node4h], "live", now, 0).get(acc4h.id);
  assert.ok(v4h);
  assert.equal(v4h.remaining, 10);
  assert.equal(Number(v4h.estimated.toFixed(2)), 4.54, "超过 2 小时观测窗必须按 2 小时封顶扣减 5.46 CU，预计可用 4.54 CU");
  assert.equal(v4h.rate, 2.73);
  assert.ok(Math.abs((v4h.runwayHours ?? 0) - 1.7) <= 0.1, `续航与 4.54/2.73≈1.66h 一致，实际为 ${v4h.runwayHours}`);

  // 滚动 30 分钟后：由于处于 2h 封顶窗口，预计可用仍为 4.54 CU，续航不得因后端线性扣减 0.5h 掉到 1.2h 产生矛盾
  const v4hRolled = poolAccountPointsMod.poolAccountPoints([acc4h], [node4h], "live", now, 30 * 60_000).get(acc4h.id);
  assert.equal(Number(v4hRolled.estimated.toFixed(2)), 4.54);
  assert.ok(
    Math.abs((v4hRolled.runwayHours ?? 0) - 4.54 / 2.73) < 0.05,
    `封顶滚动时点续航应保持与 4.54/2.73 一致，实际为 ${v4hRolled.runwayHours}`
  );

  // 2) 控制组（原 #17）：余额 5 CU、4h 前观测但仅开卡 10 分钟
  const acc10m = {
    ...acc4h,
    id: "acc-fixture-10m",
    cu_balance: 5,
    cu_balance_observed: 5,
    current_runway_hours: 1.7
  };
  const node10m = {
    ...node4h,
    id: "node-race-10m",
    account_id: acc10m.id,
    created_at: "2026-12-31T11:50:00Z",
    runtime_started_at: "2026-12-31T11:50:00Z",
    estimated_runway_hours: 1.7
  };
  const v10m = poolAccountPointsMod.poolAccountPoints([acc10m], [node10m], "live", now, 0).get(acc10m.id);
  assert.equal(Number(v10m.estimated.toFixed(3)), 4.545);
  assert.ok(Math.abs((v10m.runwayHours ?? 0) - 1.7) <= 0.1);

  // 3) 独立边界：仅一张待复核停机卡（status=stopped 且 verified_stopped=false）必须纳入在途消耗与燃速
  const accUnverified = {
    ...acc4h,
    id: "acc-unverified-stop",
    cu_balance: 10,
    cu_balance_observed: 10,
    cu_balance_observed_at: "2026-12-31T11:00:00Z",
    current_runway_hours: 2.7
  };
  const nodeUnverified = {
    ...node4h,
    id: "node-race-unverified",
    account_id: accUnverified.id,
    status: "stopped",
    verified_stopped: false,
    created_at: "2026-12-31T11:00:00Z",
    runtime_started_at: "2026-12-31T11:00:00Z",
    estimated_runway_hours: undefined
  };
  const vUnverified = poolAccountPointsMod
    .poolAccountPoints([accUnverified], [nodeUnverified], "live", now, 0)
    .get(accUnverified.id);
  assert.equal(vUnverified.unverifiedStoppedCount, 1);
  assert.equal(vUnverified.rate, 2.73, "待复核停机云卡必须计入账号当前燃速");
  assert.equal(Number(vUnverified.estimated.toFixed(2)), 7.27, "待复核停机云卡运行 1 小时应扣减 2.73，预计可用 7.27 CU");
  assert.ok(Math.abs((vUnverified.runwayHours ?? 0) - 2.7) <= 0.1, `待复核停机卡续航应与 7.27/2.73 一致，实际为 ${vUnverified.runwayHours}`);

  // 4) 待复核停机卡 + 在线卡错峰混合
  const nodeOnlineMix = {
    ...node4h,
    id: "node-race-mix-online",
    account_id: accUnverified.id,
    status: "running",
    created_at: "2026-12-31T11:30:00Z",
    runtime_started_at: "2026-12-31T11:30:00Z",
    estimated_runway_hours: undefined
  };
  const accMix = { ...accUnverified, current_runway_hours: undefined };
  const vMix = poolAccountPointsMod
    .poolAccountPoints([accMix], [nodeUnverified, nodeOnlineMix], "live", now, 0)
    .get(accMix.id);
  assert.equal(Number(vMix.rate.toFixed(2)), 5.46);
  // 1h * 2.73 + 0.5h * 2.73 = 4.095 -> 10 - 4.095 = 5.905
  assert.equal(Number(vMix.estimated.toFixed(3)), 5.905);
  assert.ok(Math.abs((vMix.runwayHours ?? 0) - 5.905 / 5.46) < 0.005);

  // 5) 已确认停机卡（verified_stopped=true）必须彻底排除
  const nodeVerifiedStopped = {
    ...nodeUnverified,
    id: "node-race-verified",
    verified_stopped: true
  };
  const vVerified = poolAccountPointsMod
    .poolAccountPoints([accMix], [nodeVerifiedStopped], "live", now, 0)
    .get(accMix.id);
  assert.equal(vVerified.unverifiedStoppedCount, 0);
  assert.equal(vVerified.rate, 0);
  assert.equal(vVerified.estimated, 10);
  assert.equal(vVerified.runwayHours, null);

  // 6) 免费 0CU T4 与仿真模式保持正确语义
  const freeT4Unverified = {
    ...nodeUnverified,
    id: "node-race-free-t4",
    gpu_type: "T4-16GB",
    zero_cu_t4: true,
    cu_per_hour: 0
  };
  const vFree = poolAccountPointsMod
    .poolAccountPoints([accMix], [freeT4Unverified], "live", now, 0)
    .get(accMix.id);
  assert.equal(vFree.rate, 0);
  assert.equal(vFree.estimated, 10);

  const vSim = poolAccountPointsMod
    .poolAccountPoints([acc4h], [{ ...node4h, mode: "simulation" }], "simulation", now, 0)
    .get(acc4h.id);
  assert.equal(vSim.remaining, 10);
  assert.equal(vSim.estimated, null);

  // 7) 未知开卡起点（观测后发现且无精确开卡时间）仍要求同步
  const unknownStartNode = {
    ...nodeUnverified,
    id: "node-colab-unknown",
    status: "running",
    created_at: "2026-12-31T11:20:00Z",
    runtime_started_at: ""
  };
  const vUnknown = poolAccountPointsMod
    .poolAccountPoints([accMix], [unknownStartNode], "live", now, 0)
    .get(accMix.id);
  assert.equal(vUnknown.estimated, null);
  assert.equal(vUnknown.estimateNote, "待同步");

  // 8) 真实渲染 NodeAccountPoints.vue，确认 2 小时上限与待复核停机计费说明已呈现
  const pointsProps = {
    account: vUnverified,
    linked: true,
    simulation: false
  };
  const scope = vue.effectScope();
  try {
    const setup = scope.run(() =>
      loadSfcSetup(
        "features/accounts/NodeAccountPoints.vue",
        ["ui", "formatPoints", "formatRunway"],
        {
          vue,
          "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false }) },
          "@/shared/utils/format": formatUtil
        },
        { defineProps: () => pointsProps }
      )
    );
    const html = await renderSfcWithSetup(
      "features/accounts/NodeAccountPoints.vue",
      { ...setup, ...pointsProps, ...formatUtil, ChevronDown: iconStub },
      pointsProps,
      { ChevronDown: iconStub }
    );
    assert.match(html, /7\.27 计算单元/);
    assert.match(html, /单卡在途估算上限 2 小时/);
    assert.match(html, /其中含 1 张待复核停机云卡，已按可能继续计费纳入当前燃速与预计可用计算点/);
  } finally {
    scope.stop();
  }
});

// =========================================================================
// #37：跨 UTC 日停机估算冲回带符号净额严禁钳零，拆解加总严格等于总计
// =========================================================================

test("S95-#37：resolveLedgerTodaySummaryMeta 保留负冲回净额符号，确保官方+估算冲回严格等于今日总计", () => {
  // 1) 核心复现：今日官方 1.2 + 跨日冲回 -1.0 = 今日总计 0.2
  const crossDayMixed = ledgerRecordsMod.resolveLedgerTodaySummaryMeta(
    {
      today_consumed_cu: 0.2,
      today_official_consumed_cu: 1.2,
      today_estimated_consumed_cu: -1,
      today_includes_estimate: true
    },
    "live"
  );
  assert.equal(crossDayMixed.includesEstimate, true);
  assert.equal(crossDayMixed.officialCu, 1.2);
  assert.equal(crossDayMixed.estimatedCu, -1);
  assert.ok(Math.abs(crossDayMixed.officialCu + crossDayMixed.estimatedCu - 0.2) < 1e-9);
  assert.match(crossDayMixed.caption, /跨日停机估算冲回净额/);
  assert.match(crossDayMixed.breakdownText, /官方已确认 1\.20 · 停机估算冲回 -1\.00/);
  assert.doesNotMatch(crossDayMixed.breakdownText, /停机暂估 0\.00/);

  // 2) 今日仅有负冲回（无官方实扣）：total=-1, official=0, estimated=-1
  const offsetOnly = ledgerRecordsMod.resolveLedgerTodaySummaryMeta(
    {
      today_consumed_cu: -1,
      today_official_consumed_cu: 0,
      today_estimated_consumed_cu: -1,
      today_includes_estimate: true
    },
    "live"
  );
  assert.equal(offsetOnly.includesEstimate, true);
  assert.equal(offsetOnly.estimatedCu, -1);
  assert.match(offsetOnly.breakdownText, /官方已确认 0\.00 · 停机估算冲回 -1\.00/);

  // 3) 即使 today_includes_estimate 缺省，只要 Math.abs(today_estimated_consumed_cu) > 1e-9 也必须识别
  const inferredOffset = ledgerRecordsMod.resolveLedgerTodaySummaryMeta(
    {
      today_consumed_cu: 0.5,
      today_estimated_consumed_cu: -0.5
    },
    "live"
  );
  assert.equal(inferredOffset.includesEstimate, true);
  assert.equal(inferredOffset.officialCu, 1);
  assert.equal(inferredOffset.estimatedCu, -0.5);
  assert.match(inferredOffset.breakdownText, /官方已确认 1\.00 · 停机估算冲回 -0\.50/);

  // 4) 控制组：纯正暂估、纯官方与仿真模式继续保持原语义
  const positiveEst = ledgerRecordsMod.resolveLedgerTodaySummaryMeta(
    {
      today_consumed_cu: 1,
      today_official_consumed_cu: 0,
      today_estimated_consumed_cu: 1,
      today_includes_estimate: true
    },
    "live"
  );
  assert.match(positiveEst.breakdownText, /官方已确认 0\.00 · 停机暂估 1\.00/);
  assert.equal(
    ledgerRecordsMod.resolveLedgerTodaySummaryMeta({ today_consumed_cu: -1 }, "simulation").caption,
    "仿真演练 · 按 UTC 统计"
  );
});

// =========================================================================
// #50：录屏隐私模式下训练页节点下拉与历史列表使用全站同源唯一匿名标签
// =========================================================================

test("S95-#50：TrainingPage 在隐私模式下为同型同前后缀 L4 渲染不同唯一匿名标签，排序/刷新/历史均稳定可区分", async () => {
  formatUtil.resetNodeLabels();
  const ui = vue.reactive({ privacyMask: true, notify() {} });
  const nodesRef = vue.ref([
    { id: "node-l4-jp", mode: "live", name: "竞速日本卡（东京）", gpu_type: "L4-24GB", status: "running", lock_holder: "" },
    { id: "node-l4-kr", mode: "live", name: "竞速韩国卡（首尔）", gpu_type: "L4-24GB", status: "running", lock_holder: "" }
  ]);
  const depsRef = vue.ref([
    { id: "dep-jp", node_id: "node-l4-jp", status: "running", model_name: "VoxCPM2-0.5B" },
    { id: "dep-kr", node_id: "node-l4-kr", status: "running", model_name: "VoxCPM2-0.5B" }
  ]);
  const jobsRef = vue.ref([
    {
      id: "job-1",
      name: "主播音色A",
      model: "voxcpm2",
      node_id: "node-l4-jp",
      node_name: "竞速日本卡（东京）",
      status: "done",
      source_seconds: 320,
      segment_count: 18
    },
    {
      id: "job-2",
      name: "主播音色B",
      model: "voxcpm2",
      node_id: "node-l4-kr",
      node_name: "竞速韩国卡（首尔）",
      status: "done",
      source_seconds: 410,
      segment_count: 22
    }
  ]);

  const scope = vue.effectScope();
  try {
    const setup = scope.run(() =>
      loadSfcSetup(
        "features/training/TrainingPage.vue",
        ["voxNodes", "formatTrainingNodeOptionText", "formatTrainingJobNode", "nodeId"],
        {
          vue,
          "vue-router": { useRouter: () => ({ push() {} }) },
          "@tanstack/vue-query": {
            useQuery: (opts) => {
              const key = vue.unref(opts.queryKey);
              if (Array.isArray(key) && key[0] === "pool-nodes") {
                return { data: vue.computed(() => ({ items: nodesRef.value })), isLoading: vue.ref(false), isError: vue.ref(false), isFetching: vue.ref(false), error: vue.ref(null), refetch: async () => {} };
              }
              if (Array.isArray(key) && key[0] === "recipe-deployments") {
                return { data: vue.computed(() => ({ items: depsRef.value })), isLoading: vue.ref(false), isError: vue.ref(false), isFetching: vue.ref(false), error: vue.ref(null), refetch: async () => {} };
              }
              if (Array.isArray(key) && key[0] === "training-jobs") {
                return { data: vue.computed(() => ({ items: jobsRef.value })), isLoading: vue.ref(false), isError: vue.ref(false), isFetching: vue.ref(false), error: vue.ref(null), refetch: async () => {} };
              }
              return { data: vue.ref(null), isLoading: vue.ref(false), isError: vue.ref(false), isFetching: vue.ref(false), error: vue.ref(null), refetch: async () => {} };
            },
            useQueryClient: () => ({ invalidateQueries: async () => {} })
          },
          "@/shared/api/deploymentList": { deploymentListQuery: () => ({ queryKey: ["recipe-deployments"] }) },
          "@/shared/stores/draftStore": { useDraftStore: () => ({ setPlaygroundDraft() {} }) },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/safeUrl": { safeHref: (u) => u },
          "@/shared/utils/download": { triggerBlobDownload() {} },
          "@/shared/utils/friendlyErrors": { translateHttpError: () => "", translateNetworkError: () => "" },
          "@/shared/api/client": { ApiError: Error, apiFetch: async () => ({}), getStoredToken: () => "", resolveApiUrl: (u) => u, handleUnauthorizedResponse() {} },
          "./trainingAvailability": trainingAvailabilityMod,
          "./trainingFiles": { archiveName: () => "", progressPercent: () => 0, voiceNameError: () => "", selectWeightTarget: () => null, writeWeights: async () => {} },
          "./audioPrep": { AudioPrepError: Error, base64ToBlobUrl: () => "", blobToMonoWav: async () => ({}), wavToBase64: async () => "" }
        }
      )
    );

    await vue.nextTick();
    const list1 = setup.voxNodes.value;
    assert.equal(list1.length, 2);
    assert.equal(list1[0].ready, true);
    assert.equal(list1[1].ready, true);

    const optA = setup.formatTrainingNodeOptionText(list1[0]);
    const optB = setup.formatTrainingNodeOptionText(list1[1]);
    assert.notEqual(optA, optB, "隐私模式下不同 L4 节点绝不能渲染成完全相同的文案");
    assert.equal(optA, "L4-24GB #01");
    assert.equal(optB, "L4-24GB #02");
    assert.doesNotMatch(optA, /日本|东京|竞速/);
    assert.doesNotMatch(optB, /韩国|首尔|竞速/);

    // 列表倒序重排与刷新：各自编号保持稳定不变
    nodesRef.value = [nodesRef.value[1], nodesRef.value[0]];
    await vue.nextTick();
    const reordered = setup.voxNodes.value;
    assert.equal(setup.formatTrainingNodeOptionText(reordered.find((n) => n.id === "node-l4-jp")), "L4-24GB #01");
    assert.equal(setup.formatTrainingNodeOptionText(reordered.find((n) => n.id === "node-l4-kr")), "L4-24GB #02");

    // 其中一张卡变忙（切换为其他在线模型）：编号稳定且标注原因
    depsRef.value = [
      depsRef.value[0],
      { id: "dep-other", node_id: "node-l4-kr", status: "running", model_name: "Qwen3-32B" }
    ];
    await vue.nextTick();
    const busyKr = setup.voxNodes.value.find((n) => n.id === "node-l4-kr");
    assert.equal(busyKr.ready, false);
    assert.equal(setup.formatTrainingNodeOptionText(busyKr), "L4-24GB #02（有其他在线模型）");

    // 训练历史列表与详情：同源复用 #01 / #02，不碰撞、不泄露原名
    assert.equal(setup.formatTrainingJobNode(jobsRef.value[0]), "L4-24GB #01");
    assert.equal(setup.formatTrainingJobNode(jobsRef.value[1]), "L4-24GB #02");

    // 关闭隐私模式：恢复原始名称与型号
    ui.privacyMask = false;
    assert.match(setup.formatTrainingNodeOptionText(setup.voxNodes.value.find((n) => n.id === "node-l4-jp")), /竞速日本卡（东京） · L4-24GB/);
    assert.equal(setup.formatTrainingJobNode(jobsRef.value[0]), "竞速日本卡（东京）");
  } finally {
    scope.stop();
  }
});

// =========================================================================
// #58：账本流水展示 accounting_category 口径徽标，隐私隐藏备注后仍可区分官扣与暂估
// =========================================================================

test("S95-#58：LedgerRecordsTable 渲染统计口径徽标且复制含分类，隐私打码开启后官扣与暂估一目了然", async () => {
  const base = {
    account_id: "fixture-account",
    account_alias: "合成账本账号",
    created_at: "2026-12-31T12:00:00Z",
    mode: "live",
    gpu_type: "L4-24GB",
    cu_consumed: 1,
    balance_adjustment_cu: 0,
    duration_minutes: 22
  };
  const official = {
    ...base,
    id: "fixture-o",
    accounting_category: "official_confirmed",
    note: "谷歌官方账单余额同步实扣：合成隐私备注"
  };
  const estimate = {
    ...base,
    id: "fixture-e",
    accounting_category: "local_stop_estimate",
    note: "节点停机估算补记：合成隐私备注"
  };
  const offset = {
    ...base,
    id: "fixture-offset",
    cu_consumed: -1,
    accounting_category: "estimate_offset",
    note: "停机估算冲回：跨日对账"
  };
  const adjust = {
    ...base,
    id: "fixture-adj",
    cu_consumed: 0,
    balance_adjustment_cu: -2,
    accounting_category: "balance_adjustment",
    note: "人工核对调整"
  };
  const sim = {
    ...base,
    id: "fixture-sim",
    mode: "simulation",
    accounting_category: "simulation",
    note: "仿真测试"
  };
  // 旧接口缺 accounting_category 且无已知前缀：绝不默认标成官方实扣
  const legacyUnknown = {
    ...base,
    id: "fixture-legacy-unknown",
    accounting_category: "",
    note: ""
  };
  const legacyEstimatePrefix = {
    ...base,
    id: "fixture-legacy-est",
    accounting_category: undefined,
    note: "节点停机估算：旧版记录"
  };

  assert.equal(ledgerRecordsMod.resolveLedgerRecordCategory(official).badgeLabel, "官方实扣");
  assert.equal(ledgerRecordsMod.resolveLedgerRecordCategory(estimate).badgeLabel, "本地暂估");
  assert.equal(ledgerRecordsMod.resolveLedgerRecordCategory(offset).badgeLabel, "冲回对账");
  assert.equal(ledgerRecordsMod.resolveLedgerRecordCategory(adjust).badgeLabel, "余额调整");
  assert.equal(ledgerRecordsMod.resolveLedgerRecordCategory(sim).badgeLabel, "仿真记账");
  assert.equal(ledgerRecordsMod.resolveLedgerRecordCategory(legacyUnknown).code, "unknown");
  assert.equal(ledgerRecordsMod.resolveLedgerRecordCategory(legacyUnknown).badgeLabel, "口径待确认");
  assert.equal(ledgerRecordsMod.resolveLedgerRecordCategory(legacyEstimatePrefix).code, "local_stop_estimate");

  // 真实组件 setup + 模板渲染（录屏隐私开启 ui.privacyMask = true）
  const ui = vue.reactive({ privacyMask: true });
  const propsData = vue.reactive({
    mode: "live",
    days: 30,
    accounts: [{ account_id: "fixture-account", account_alias: "合成账本账号", consumed_cu: 2, records_count: 2 }],
    gpuTypes: [{ gpu_type: "L4-24GB", consumed_cu: 2, duration_minutes: 44, records_count: 2 }],
    accountFilter: "",
    gpuFilter: "",
    enabled: true
  });
  const rowsRef = vue.ref([official, estimate, offset, adjust]);

  const scope = vue.effectScope();
  try {
    const setup = scope.run(() =>
      loadSfcSetup(
        "features/ledger/LedgerRecordsTable.vue",
        [
          "ui", "displayNote", "items", "total", "totalPages", "page", "pageSize", "jumpPageInput",
          "selectedAccountId", "selectedGpuType", "gpuSelection", "unassignedOption", "namedGpuTypes",
          "mergedAccountOptions", "hasUnlistedSelectedAccount", "hasUnlistedSelectedGpu", "hasActiveFilter",
          "expandedRowId", "recordsPending", "recordsQuery", "formatAccountOptionLabel",
          "buildCopyText", "goPage", "submitJumpPage", "resetFilters", "toggleExpand"
        ],
        {
          vue,
          "@tanstack/vue-query": {
            keepPreviousData: (x) => x,
            useQuery: () => ({
              data: vue.computed(() => ({ items: rowsRef.value, total: rowsRef.value.length })),
              isLoading: vue.ref(false),
              isFetching: vue.ref(false),
              isError: vue.ref(false),
              isPlaceholderData: vue.ref(false),
              error: vue.ref(null),
              refetch: async () => {}
            })
          },
          "@/shared/api/client": { apiFetch: async () => ({ items: [], total: 0 }) },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil,
          "./ledgerRecords": ledgerRecordsMod,
          "./ledgerTable.css": {}
        },
        { withDefaults: (d) => d, defineProps: () => propsData, defineEmits: () => () => {} }
      )
    );

    const [rowO, rowE] = setup.items.value;
    const copyO = setup.buildCopyText(rowO);
    const copyE = setup.buildCopyText(rowE);
    assert.notEqual(copyO, copyE, "隐私开启后复制两条同金额流水必须通过统计口径分类清晰区分");
    assert.match(copyO, /谷歌官方已确认实扣/);
    assert.match(copyE, /本地停机估算（待官方对账）/);
    assert.match(copyO, /已隐藏/);
    assert.match(copyE, /已隐藏/);
    assert.doesNotMatch(copyO, /合成隐私备注|合成账本账号/);
    assert.doesNotMatch(copyE, /合成隐私备注|合成账本账号/);

    // 真实渲染 HTML（含窄屏卡片 + 宽屏表格 + 展开详情）
    setup.expandedRowId.value = "fixture-e";
    const StatusBadgeStub = vue.defineComponent({
      props: ["label", "tone", "size", "title"],
      setup(p) {
        return () => vue.h("span", { class: "badge", "data-tone": p.tone, title: p.title }, p.label);
      }
    });
    const html = await renderSfcWithSetup(
      "features/ledger/LedgerRecordsTable.vue",
      { ...setup, ...propsData, ...formatUtil, ...ledgerRecordsMod, emit: () => {} },
      propsData,
      {
        StatusBadge: StatusBadgeStub,
        CopyButton: passthroughComponent("CopyButton"),
        EmptyState: passthroughComponent("EmptyState"),
        QueryErrorBanner: passthroughComponent("QueryErrorBanner"),
        ChevronDown: iconStub,
        ChevronLeft: iconStub,
        ChevronRight: iconStub,
        RotateCcw: iconStub,
        RefreshCw: iconStub
      }
    );
    assert.match(html, /官方实扣/);
    assert.match(html, /本地暂估/);
    assert.match(html, /冲回对账/);
    assert.match(html, /余额调整/);
    assert.match(html, /统计口径：本地停机估算（待官方对账）/);
    assert.doesNotMatch(html, /合成隐私备注/, "隐私开启后绝不泄露原始备注");
  } finally {
    scope.stop();
  }
});

// =========================================================================
// #62：账本移除账号深链查询参数后同步清空旧账号筛选，明细与导出一致
// =========================================================================

test("S95-#62：LedgerPage 清除账号深链后同步清空 drillAccountId，不误伤仅切 tab 时的手选筛选", async () => {
  const route = vue.reactive({
    path: "/ledger",
    query: { tab: "records", account: "acc-fixture", gpu: "L4-24GB" }
  });
  const scope = vue.effectScope();
  try {
    const page = scope.run(() =>
      loadSfcSetup(
        "features/ledger/LedgerPage.vue",
        ["detailTab", "drillAccountId", "drillGpuType", "mode", "days"],
        {
          vue,
          "vue-router": { useRoute: () => route, useRouter: () => ({ push() {} }) },
          "@tanstack/vue-query": {
            useQuery: (opts) => {
              const key = vue.unref(opts.queryKey);
              if (Array.isArray(key) && key[0] === "system-settings") {
                return { data: vue.ref({ mode: "live" }), isLoading: vue.ref(false), isSuccess: vue.ref(true), isError: vue.ref(false) };
              }
              return { data: vue.ref({ items: [], by_account: [], by_gpu: [], daily_curve: [] }), isLoading: vue.ref(false), isFetching: vue.ref(false), isSuccess: vue.ref(true), isError: vue.ref(false), refetch: async () => {} };
            },
            useMutation: () => ({ isPending: vue.ref(false), mutate() {} }),
            useQueryClient: () => ({ invalidateQueries: async () => {} })
          },
          "@/shared/api/client": { apiFetch: async () => ({}), getStoredToken: () => "", handleUnauthorizedResponse() {}, resolveApiUrl: (u) => u },
          "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false, notify() {} }) },
          "@/shared/utils/download": { triggerBlobDownload() {} },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/useTabKeyboard": { handleTabListKeydown() {} },
          "./ledgerRecords": ledgerRecordsMod
        }
      )
    );

    // 1) 深链初始状态
    assert.equal(page.drillAccountId.value, "acc-fixture");
    assert.equal(page.drillGpuType.value, "L4-24GB");
    assert.equal(
      ledgerRecordsMod.ledgerRecordParams(page.mode.value, page.days.value, page.drillAccountId.value, page.drillGpuType.value).toString(),
      "mode=live&days=30&account_id=acc-fixture&gpu_type=L4-24GB"
    );

    // 2) 点击侧栏回到普通无参数 /ledger：账号与显卡筛选必须同时清空
    route.query = {};
    await vue.nextTick();
    assert.equal(page.drillAccountId.value, "", "移除 URL account 参数后必须清空旧账号筛选");
    assert.equal(page.drillGpuType.value, "", "移除 URL gpu 参数后必须清空旧显卡筛选");
    assert.equal(
      ledgerRecordsMod.ledgerRecordParams(page.mode.value, page.days.value, page.drillAccountId.value, page.drillGpuType.value).toString(),
      "mode=live&days=30"
    );

    // 3) 显式切至下一账号 -> 再回无参数：同样清空
    route.query = { account: "acc-next" };
    await vue.nextTick();
    assert.equal(page.drillAccountId.value, "acc-next");
    route.query = {};
    await vue.nextTick();
    assert.equal(page.drillAccountId.value, "");

    // 4) 仅移除 account 但保留 gpu；以及仅移除 gpu 但保留 account
    route.query = { account: "acc-a", gpu: "A100-80GB" };
    await vue.nextTick();
    assert.equal(page.drillAccountId.value, "acc-a");
    assert.equal(page.drillGpuType.value, "A100-80GB");

    route.query = { gpu: "A100-80GB" };
    await vue.nextTick();
    assert.equal(page.drillAccountId.value, "");
    assert.equal(page.drillGpuType.value, "A100-80GB");

    route.query = { account: "acc-a", gpu: "A100-80GB" };
    await vue.nextTick();
    route.query = { account: "acc-a" };
    await vue.nextTick();
    assert.equal(page.drillAccountId.value, "acc-a");
    assert.equal(page.drillGpuType.value, "");

    // 5) 在普通无 account 参数页面手选账号后，仅切换 tab=audit 不得误清手选筛选
    route.query = {};
    await vue.nextTick();
    page.drillAccountId.value = "acc-manual";
    route.query = { tab: "audit" };
    await vue.nextTick();
    assert.equal(page.detailTab.value, "audit");
    assert.equal(page.drillAccountId.value, "acc-manual", "仅切换无关 tab 时须保留用户手动筛选");
  } finally {
    scope.stop();
  }
});

// =========================================================================
// #64：显卡池在模型部署查询加载中/失败时绝不误标空闲
// =========================================================================

test("S95-#64：GpuPoolPage 与 PoolNodesSection 区分加载中/查询失败/已确认空闲，加载中绝不误标空闲", async () => {
  // 1) GpuPoolPage 观测状态计算
  const depsDataRef = vue.ref(undefined);
  const depsLoadingRef = vue.ref(true);
  const depsErrorRef = vue.ref(false);
  const gpScope = vue.effectScope();
  try {
    const gp = gpScope.run(() =>
      loadSfcSetup(
        "features/accounts/GpuPoolPage.vue",
        ["deploymentsLoadState", "deploymentsStaleError", "activeDeploymentsByNode"],
        {
          vue,
          "vue-router": { useRoute: () => ({ query: {} }), useRouter: () => ({ push() {}, replace() {} }) },
          "@tanstack/vue-query": {
            useQuery: () => ({
              data: depsDataRef,
              isLoading: depsLoadingRef,
              isError: depsErrorRef,
              isSuccess: vue.computed(() => depsDataRef.value !== undefined && !depsErrorRef.value),
              isFetching: depsLoadingRef,
              dataUpdatedAt: vue.computed(() => (depsDataRef.value ? Date.now() : 0)),
              error: vue.ref(null),
              refetch: async () => ({ isError: false })
            }),
            useMutation: () => ({ isPending: vue.ref(false), mutate() {} }),
            useQueryClient: () => ({ invalidateQueries: async () => {} })
          },
          "@/shared/api/client": { ApiError: Error, apiFetch: async () => ({}), getStoredToken: () => "" },
          "@/shared/lazyModule": { lazyModule: (_n, fn) => fn },
          "@/shared/api/deploymentList": { deploymentListQuery: () => ({ queryKey: ["recipe-deployments"] }) },
          "@/shared/api/stopReceipts": { stopAndVerifyNode: async () => ({}), UnconfirmedStopError: Error },
          "@/shared/stores/draftStore": { useDraftStore: () => ({ setDeployNodeDraft() {}, setWorkbenchNodeDraft() {} }) },
          "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false, notify() {} }) },
          "@/shared/utils/format": formatUtil,
          "./stopPolicy": { stopConflict: () => null, stopPayload: () => ({}) },
          "./poolQueries": {
            useAccountSummary: () => ({ data: vue.ref({ items: [], mode: "live" }), isSuccess: vue.ref(true), isError: vue.ref(false), isFetching: vue.ref(false), error: vue.ref(null), refetch: async () => {} }),
            usePoolNodes: () => ({ data: vue.ref({ items: [] }), isLoading: vue.ref(false), isError: vue.ref(false), isFetching: vue.ref(false), error: vue.ref(null), refetch: async () => {} }),
            useInvalidatePoolData: () => () => {}
          },
          "./nodeRelease": nodeReleaseMod,
          "./remoteNode": remoteNodeMod
        }
      )
    );

    assert.equal(gp.deploymentsLoadState.value, "loading", "活跃部署未返回时必须处于 loading 态");
    assert.equal(gp.deploymentsStaleError.value, false);

    // 模拟首次加载失败
    depsLoadingRef.value = false;
    depsErrorRef.value = true;
    assert.equal(gp.deploymentsLoadState.value, "error", "首次查询失败时必须处于 error 态");

    // 模拟重试成功后返回 4 张运行卡的模型
    depsErrorRef.value = false;
    depsDataRef.value = {
      items: [
        { id: "d1", node_id: "n1", status: "running", model_name: "Qwen4-35B" }
      ]
    };
    assert.equal(gp.deploymentsLoadState.value, "ready");
    assert.equal(gp.activeDeploymentsByNode.value.n1.length, 1);

    // 已有可信观测后，后台刷新失败保留旧模型列表并标 staleError
    depsErrorRef.value = true;
    assert.equal(gp.deploymentsLoadState.value, "ready");
    assert.equal(gp.deploymentsStaleError.value, true);
    assert.equal(gp.activeDeploymentsByNode.value.n1.length, 1);
  } finally {
    gpScope.stop();
  }

  // 2) PoolNodesSection 真实模板渲染（loading / error / ready-idle / ready-with-models-stale）
  const runningNode = {
    id: "node-race-1",
    name: "合成 L4 卡",
    mode: "live",
    source_type: "colab",
    status: "running",
    gpu_type: "L4-24GB",
    vram_used_gb: 18.2,
    vram_total_gb: 22.49,
    cu_per_hour: 2.73,
    created_at: "2026-12-31T10:00:00Z",
    ram_total_gb: 50,
    ram_avail_gb: 30,
    ram_observed: true,
    disk_total_gb: 100,
    disk_used_gb: 40
  };
  const renderPoolSection = async (overrides) => {
    const propsData = vue.reactive({
      nodes: [runningNode],
      loading: false,
      togglingNodeId: null,
      heartbeatingNodeId: null,
      startingNodeId: null,
      enableSshRestart: true,
      batchHeartbeating: false,
      deploymentsByNode: {},
      deploymentsObservedAt: 0,
      deploymentsState: "loading",
      deploymentsStaleError: false,
      accounts: [],
      accountMode: "live",
      updatingMeta: false,
      clearingStopped: false,
      reconcilingIds: new Set(),
      failedCloudNodeIds: new Set(),
      accountFilterId: null,
      accountFilterLabel: "",
      initialStateFilter: "all",
      ...overrides
    });
    const scope = vue.effectScope();
    try {
      const setup = scope.run(() =>
        loadSfcSetup(
          "features/accounts/PoolNodesSection.vue",
          [
            "ui", "nowMs", "nodePoints", "runtimeByNode", "balanceRunsOutBeforeExpiry",
            "sourceFilter", "stateFilter", "editingNode", "saveMeta", "search", "hasFilters", "clearFilters",
            "isVerifiedStoppedCloud", "isAccountMissing", "isStoppedAccountMissing", "isAttentionNode",
            "canForceRemoveCloud", "stoppedNodesCount", "filteredNodes", "formatNodeErrorReason",
            "onlineFilteredNodes", "heartbeatCandidates", "onlineSummary", "nodeDeployments",
            "stoppedCloudIds", "nodeStatusMeta", "formatNodeMetaLine", "deploymentKindLabel", "isDeploymentOnline",
            "isExclusivelyLocked", "lockedBadgeLabel", "lockedBadgeTitle", "pendingLockedDeployNode",
            "requestDeployNode", "confirmLockedDeploy", "formatNodeRamLine", "formatNodeDiskLine"
          ],
          {
            vue,
            "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false }) },
            "@/shared/utils/format": formatUtil,
            "./nodeRelease": nodeReleaseMod,
            "./remoteNode": remoteNodeMod,
            "../recipes/nodeSource": { isExclusivelyLocked: () => false },
            "./useNodeAccountPoints": {
              useNodeAccountPoints: () => ({ nowMs: vue.ref(Date.parse("2026-12-31T12:00:00Z")), nodePoints: () => undefined })
            }
          },
          { withDefaults: (d) => d, defineProps: () => propsData, defineEmits: () => () => {} }
        )
      );
      return await renderSfcWithSetup(
        "features/accounts/PoolNodesSection.vue",
        { ...setup, ...propsData, ...formatUtil, ...nodeReleaseMod, ...remoteNodeMod, emit: () => {} },
        propsData,
        {
          EmptyState: passthroughComponent("EmptyState"),
          ConfirmActionModal: passthroughComponent("ConfirmActionModal"),
          PoolTelemetry: passthroughComponent("PoolTelemetry"),
          PoolNodeEditor: passthroughComponent("PoolNodeEditor"),
          GpuIllustration: passthroughComponent("GpuIllustration"),
          StatusBadge: passthroughComponent("StatusBadge"),
          NodeSnapshot: passthroughComponent("NodeSnapshot"),
          NodeAccountPoints: passthroughComponent("NodeAccountPoints"),
          NodeExpiryCountdown: passthroughComponent("NodeExpiryCountdown"),
          ...iconProxy
        }
      );
    } finally {
      scope.stop();
    }
  };

  const loadingHtml = await renderPoolSection({ deploymentsState: "loading", deploymentsByNode: {} });
  assert.match(loadingHtml, /部署状态加载中/);
  assert.doesNotMatch(loadingHtml, /未搭建模型（显卡空闲）/, "部署列表加载中绝不能误标显卡空闲");

  const errorHtml = await renderPoolSection({ deploymentsState: "error", deploymentsByNode: {} });
  assert.match(errorHtml, /部署状态待核对/);
  assert.doesNotMatch(errorHtml, /未搭建模型（显卡空闲）/, "部署列表加载失败绝不能误标显卡空闲");

  const staleWithModelHtml = await renderPoolSection({
    deploymentsState: "ready",
    deploymentsStaleError: true,
    deploymentsObservedAt: Date.now(),
    deploymentsByNode: { "node-race-1": [{ id: "dep-1", name: "Qwen4-35B", status: "running", protocol: "openai-chat" }] }
  });
  assert.match(staleWithModelHtml, /Qwen4-35B/);
  assert.match(staleWithModelHtml, /刷新失败 · 显示上次观测/);
  assert.doesNotMatch(staleWithModelHtml, /未搭建模型（显卡空闲）/);

  const trulyIdleHtml = await renderPoolSection({
    deploymentsState: "ready",
    deploymentsStaleError: false,
    deploymentsObservedAt: Date.now(),
    deploymentsByNode: {}
  });
  assert.match(trulyIdleHtml, /未搭建模型（显卡空闲）/);
});

// =========================================================================
// #67：无时区历史 SQLite UTC 时间（含 T/空格/逗号小数/偏移）按 UTC 严格解析
// =========================================================================

test("S95-#67：parseUtcTimestamp 与 formatRecordTime 统一按 UTC 解析全部合法历史时间并拒绝非法日历", () => {
  const expectedUtcMs = Date.UTC(2026, 11, 31, 23, 30, 0, 0);
  const sameInstantVariants = [
    "2026-12-31T23:30:00",
    "2026-12-31 23:30:00",
    "2026-12-31t23:30:00",
    "2026-12-31T23:30:00Z",
    "2026-12-31T23:30:00z",
    "2026-12-31T23:30:00+00:00",
    "2026-12-31T23:30:00-00:00",
    "2026-12-31T23:30:00,123Z",
    "2026-12-31T23:30:00.123Z",
    "2026-12-31 23:30:00,456",
    "2027-01-01T07:30:00+08:00",
    "2027-01-01T07:30:00+0800",
    "2027-01-01T07:30:00+08",
    "2026-12-31T18:30:00-05:00"
  ];

  const expectedFormatted = formatUtil.formatDateTime(new Date(expectedUtcMs));
  assert.notEqual(expectedFormatted, "--");

  for (const raw of sameInstantVariants) {
    const parsed = formatUtil.parseUtcTimestamp(raw);
    assert.ok(parsed instanceof Date, `合法时间「${raw}」必须成功解析`);
    assert.ok(
      Math.abs(parsed.getTime() - expectedUtcMs) < 1000,
      `「${raw}」应解析到同一 UTC 瞬时 ${expectedUtcMs}，实际为 ${parsed.getTime()}`
    );
    assert.equal(
      ledgerRecordsMod.formatRecordTime(raw),
      expectedFormatted,
      `「${raw}」的本地展示必须与其他同瞬时表示 100% 一致`
    );
  }

  // 非法日历与截断小数必须严格拒绝，绝不静默顺延
  for (const invalid of [
    "2026-02-29T12:00:00Z",
    "2026-04-31 12:00:00",
    "2026-12-31T23:30:00.",
    "2026-12-31T23:30:00,",
    "2026-13-01T00:00:00Z",
    "2026-12-31T25:00:00Z",
    "not-a-timestamp"
  ]) {
    assert.equal(formatUtil.parseUtcTimestamp(invalid), null, `非法日期「${invalid}」必须返回 null`);
    assert.equal(ledgerRecordsMod.formatRecordTime(invalid), "--", `非法日期「${invalid}」必须显示为 --`);
  }

  // 闰年 2 月 29 日合法
  const leap = formatUtil.parseUtcTimestamp("2024-02-29 12:00:00");
  assert.ok(leap instanceof Date);
  assert.equal(leap.getTime(), Date.UTC(2024, 1, 29, 12, 0, 0));
});

// =========================================================================
// #68：全部历史仅加载部分记录时，搜索无命中绝不误报全库无匹配，且支持继续加载更多
// =========================================================================

test("S95-#68：DeploymentsPage 局部历史搜索明示已加载范围并提供继续加载更多历史入口", async () => {
  // 1) 纯函数验证：已加载 300 / 全库 306 条时搜索无命中
  const partialEmpty = deploymentHelpers.resolveDeploymentsEmptyState({
    statusFilter: "all",
    searchQuery: "OLDER-ONLY-SYNTHETIC",
    hasRemoteNodes: false,
    runningCount: 0,
    currentTabUnfilteredCount: 306,
    loadedCurrentTabCount: 300,
    canLoadMoreHistory: true
  });
  assert.equal(partialEmpty.isFilteredEmpty, true);
  assert.equal(partialEmpty.isPartialHistoryScope, true);
  assert.match(partialEmpty.title, /当前已加载的 300 条历史中无匹配/);
  assert.match(partialEmpty.description, /全库共 306 条/);
  assert.match(partialEmpty.description, /另有 6 条更早历史尚未加载/);
  assert.equal(partialEmpty.primaryAction, "load-more");
  assert.equal(partialEmpty.secondaryAction, "clear-search");

  // 2) 真实挂载 DeploymentsPage.vue，合成 306 条（前 100 + offset100 的 200 + 更早 6 条含唯一目标）
  const makeDep = (idx, modelName) => ({
    id: `dep-${String(idx).padStart(4, "0")}`,
    model_name: modelName,
    recipe_name: modelName,
    node_id: "n-1",
    node_name: "节点1",
    mode: "live",
    status: "stopped",
    created_at: new Date(Date.UTC(2026, 11, 31, 0, 0, 0) - idx * 60_000).toISOString()
  });
  const recent100 = Array.from({ length: 100 }, (_, i) =>
    makeDep(i, i === 10 ? "RECENT-CONTROL-SYNTHETIC" : `MODEL-RECENT-${i}`)
  );
  const middle200 = Array.from({ length: 200 }, (_, i) => makeDep(100 + i, `MODEL-MID-${i}`));
  const older6 = Array.from({ length: 6 }, (_, i) =>
    makeDep(300 + i, i === 3 ? "OLDER-ONLY-SYNTHETIC" : `MODEL-OLD-${i}`)
  );

  const apiCalls = [];
  const scope = vue.effectScope();
  try {
    const page = scope.run(() =>
      loadSfcSetup(
        "features/deployments/DeploymentsPage.vue",
        [
          "statusFilter", "searchQuery", "debouncedSearch", "filteredDeployments",
          "deploymentsEmptyState", "loadedCurrentTabLocalCount", "unfilteredCurrentTabLocalTotal",
          "hasMoreUnloadedHistory", "unloadedHistoryCount", "canLoadMoreHistory", "loadMoreHistory"
        ],
        {
          vue: { ...vue, onMounted() {}, onBeforeUnmount() {} },
          "vue-router": { useRouter: () => ({ push() {} }) },
          "@tanstack/vue-query": {
            useQuery: (opts) => {
              const key = vue.unref(opts.queryKey);
              const meta = Array.isArray(key) ? key[1] : undefined;
              if (Array.isArray(key) && key[0] === "recipe-deployments") {
                if (meta?.offset === 100) {
                  return { data: vue.ref({ items: middle200, total: 306, running_count: 0, failed_count: 0, stopped_count: 306 }), isLoading: vue.ref(false), isPending: vue.ref(false), isError: vue.ref(false), dataUpdatedAt: vue.ref(Date.now()), refetch: async () => {} };
                }
                if (meta?.status === "active") {
                  return { data: vue.ref({ items: [], total: 306, running_count: 0, failed_count: 0, stopped_count: 306 }), isLoading: vue.ref(false), isPending: vue.ref(false), isError: vue.ref(false), dataUpdatedAt: vue.ref(Date.now()), refetch: async () => {} };
                }
                return { data: vue.ref({ items: recent100, total: 306, running_count: 0, failed_count: 0, stopped_count: 306 }), isLoading: vue.ref(false), isPending: vue.ref(false), isError: vue.ref(false), dataUpdatedAt: vue.ref(Date.now()), refetch: async () => {} };
              }
              return { data: vue.ref({ items: [] }), isLoading: vue.ref(false), isPending: vue.ref(false), isError: vue.ref(false), dataUpdatedAt: vue.ref(Date.now()), refetch: async () => {} };
            },
            useMutation: () => ({ isPending: vue.ref(false), mutate() {} }),
            useQueryClient: () => ({ invalidateQueries: async () => {} })
          },
          "@/shared/lazyModule": { lazyModule: (_n, fn) => fn },
          "@/shared/api/deploymentList": { deploymentListQuery: (p) => ({ queryKey: ["recipe-deployments", p] }) },
          "@/shared/api/client": {
            ApiError: Error,
            resolveApiUrl: (u) => u,
            apiFetch: async (url) => {
              apiCalls.push(url);
              if (url.includes("offset=300")) {
                return { items: older6, total: 306, running_count: 0, failed_count: 0, stopped_count: 306 };
              }
              return { items: [], total: 306 };
            }
          },
          "@/shared/api/stopReceipts": { stopAndVerifyDeployment: async () => ({}), UnconfirmedStopError: Error },
          "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false, notify() {} }) },
          "@/shared/stores/draftStore": { useDraftStore: () => ({ setPlaygroundDraft() {} }) },
          "@/shared/utils/format": formatUtil,
          "../playground/audioCapabilities": audioCapsMod,
          "./deploymentHelpers": deploymentHelpers,
          "./deploymentKeySync": { isDeploymentKeyPending: () => false, sameModel: () => false, syncDeploymentKeys: async () => {} },
          "../recipes/nodeSource": { isExclusivelyLocked: () => false, isSshNode: () => false },
          "../accounts/poolQueries": {
            useAccountSummary: () => ({ data: vue.ref({ items: [], mode: "live" }), isLoading: vue.ref(false), refetch: async () => {} }),
            usePoolNodes: () => ({ data: vue.ref({ items: [] }), isLoading: vue.ref(false), refetch: async () => {} })
          },
          "../accounts/useNodeAccountPoints": {
            useNodeAccountPoints: () => ({ nowMs: vue.ref(Date.now()), nodePoints: () => undefined })
          },
          "@/features/accounts/remoteNode": remoteNodeMod
        }
      )
    );

    page.statusFilter.value = "all";
    await vue.nextTick();
    assert.equal(page.loadedCurrentTabLocalCount.value, 300);
    assert.equal(page.unfilteredCurrentTabLocalTotal.value, 306);
    assert.equal(page.hasMoreUnloadedHistory.value, true);
    assert.equal(page.unloadedHistoryCount.value, 6);

    // 搜前 300 条中的对照项：命中 1 条，但 hasMoreUnloadedHistory 仍为 true 提醒范围未全量
    page.debouncedSearch.value = "RECENT-CONTROL-SYNTHETIC";
    await vue.nextTick();
    assert.equal(page.filteredDeployments.value.length, 1);
    assert.equal(page.hasMoreUnloadedHistory.value, true);

    // 搜落在未加载 6 条中的目标项：空态明确指出仅搜已加载的 300 条，绝不宣称全库无匹配
    page.debouncedSearch.value = "OLDER-ONLY-SYNTHETIC";
    await vue.nextTick();
    assert.equal(page.filteredDeployments.value.length, 0);
    assert.equal(page.deploymentsEmptyState.value.isPartialHistoryScope, true);
    assert.match(page.deploymentsEmptyState.value.title, /当前已加载的 300 条历史中无匹配/);
    assert.equal(page.deploymentsEmptyState.value.primaryAction, "load-more");

    // 点击「继续加载更多历史」拉回第 301-306 条：立刻命中 OLDER-ONLY-SYNTHETIC！
    await page.loadMoreHistory();
    await vue.nextTick();
    assert.ok(apiCalls.some((u) => u.includes("offset=300")));
    assert.equal(page.loadedCurrentTabLocalCount.value, 306);
    assert.equal(page.hasMoreUnloadedHistory.value, false);
    assert.equal(page.filteredDeployments.value.length, 1);
    assert.equal(page.filteredDeployments.value[0].model_name, "OLDER-ONLY-SYNTHETIC");

    // 全量 306 条均已加载后，搜真正不存在的关键词才转为普通全库无匹配空态
    page.debouncedSearch.value = "TRULY-NO-MATCH";
    await vue.nextTick();
    assert.equal(page.deploymentsEmptyState.value.isPartialHistoryScope, false);
    assert.equal(page.deploymentsEmptyState.value.title, "没有匹配的模型部署记录");
    assert.equal(page.deploymentsEmptyState.value.primaryAction, "clear-search");
  } finally {
    scope.stop();
  }
});

// =========================================================================
// #71：混合已公开与未公开余额时，账本与总览统一标注「已知余额合计（另有 N 个未公开）」
// =========================================================================

test("S95-#71：LedgerPage 与 DashboardPage 消费后端部分余额字段并本地兜底，绝不把部分和呈现为全池总余额", async () => {
  // 1) 优先消费后端新字段（即使本地账号列表尚未加载）
  const backendPartialZero = ledgerRecordsMod.resolvePoolBalanceCoverage({
    mode: "live",
    summary: {
      total_cu_remaining: 0,
      balance_partial: true,
      known_balance_accounts: 1,
      unknown_balance_accounts: 1
    },
    accounts: [],
    accountsLoaded: false
  });
  assert.equal(backendPartialZero.state, "partial");
  assert.equal(backendPartialZero.cardTitle, "已知余额合计");
  assert.match(backendPartialZero.coverageNote, /另有 1 个账号未公开，非完整全池总额，不代表全池余额耗尽/);

  // 2) 本地兜底：A 已公开(0 / 5) + B 未公开，纯存储与冻结账号不干扰判定
  const mixedAccounts = [
    { id: "a", role: "compute", status: "active", cu_balance_reported: true },
    { id: "b", role: "compute", status: "active", cu_balance_reported: false },
    { id: "s", role: "storage", status: "active", cu_balance_reported: false },
    { id: "f", role: "compute", status: "frozen", cu_balance_reported: false }
  ];
  const localPartialPos = ledgerRecordsMod.resolvePoolBalanceCoverage({
    mode: "live",
    summary: { total_cu_remaining: 5 },
    accounts: mixedAccounts,
    accountsLoaded: true
  });
  assert.equal(localPartialPos.state, "partial");
  assert.equal(localPartialPos.cardTitle, "已知余额合计");
  assert.equal(localPartialPos.knownCount, 1);
  assert.equal(localPartialPos.unknownCount, 1);
  assert.match(localPartialPos.coverageNote, /另有 1 个账号未公开，非完整全池总额/);

  // 3) 真实 LedgerPage + DashboardPage 同源对照验证
  const summaryRef = vue.ref({
    total_cu_remaining: 0,
    dispatchable_cu_remaining: 0,
    active_burn_rate_per_hour: 2.73,
    by_account: [],
    by_gpu: [],
    daily_curve: []
  });
  const accountsRef = vue.ref({
    mode: "live",
    total: 2,
    total_cu_balance: 0,
    usable_cu_balance: 0,
    total_burn_rate_cu_per_hour: 2.73,
    items: mixedAccounts
  });

  const ledgerScope = vue.effectScope();
  const dashScope = vue.effectScope();
  try {
    const ledger = ledgerScope.run(() =>
      loadSfcSetup(
        "features/ledger/LedgerPage.vue",
        ["poolBalanceCoverage", "allUnreported", "runwaySubtitle"],
        {
          vue,
          "vue-router": { useRoute: () => ({ query: {} }), useRouter: () => ({ push() {} }) },
          "@tanstack/vue-query": {
            useQuery: (opts) => {
              const key = vue.unref(opts.queryKey);
              if (Array.isArray(key) && key[0] === "system-settings") {
                return { data: vue.ref({ mode: "live" }), isLoading: vue.ref(false), isSuccess: vue.ref(true), isError: vue.ref(false) };
              }
              if (Array.isArray(key) && key[0] === "accounts-summary") {
                return { data: accountsRef, isLoading: vue.ref(false), isSuccess: vue.ref(true), isError: vue.ref(false) };
              }
              return { data: summaryRef, isLoading: vue.ref(false), isFetching: vue.ref(false), isSuccess: vue.ref(true), isError: vue.ref(false), refetch: async () => {} };
            },
            useMutation: () => ({ isPending: vue.ref(false), mutate() {} }),
            useQueryClient: () => ({ invalidateQueries: async () => {} })
          },
          "@/shared/api/client": { apiFetch: async () => ({}), getStoredToken: () => "", handleUnauthorizedResponse() {}, resolveApiUrl: (u) => u },
          "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false, notify() {} }) },
          "@/shared/utils/download": { triggerBlobDownload() {} },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/useTabKeyboard": { handleTabListKeydown() {} },
          "./ledgerRecords": ledgerRecordsMod
        }
      )
    );
    const dash = dashScope.run(() =>
      loadSfcSetup(
        "features/dashboard/DashboardPage.vue",
        ["balanceCardLabel", "balanceCardSubtitle", "allUnreported", "poolBalanceCoverage"],
        {
          vue,
          "vue-router": { useRouter: () => ({ push() {} }) },
          "@tanstack/vue-query": {
            useQuery: (opts) => {
              const key = vue.unref(opts.queryKey);
              if (Array.isArray(key) && key[0] === "accounts-summary") {
                return { data: accountsRef, isLoading: vue.ref(false), isSuccess: vue.ref(true), isError: vue.ref(false), refetch: async () => {} };
              }
              if (Array.isArray(key) && key[0] === "ledger-summary") {
                return { data: summaryRef, isLoading: vue.ref(false), isSuccess: vue.ref(true), isError: vue.ref(false), refetch: async () => {} };
              }
              return { data: vue.ref({ items: [] }), isLoading: vue.ref(false), isSuccess: vue.ref(true), isError: vue.ref(false), refetch: async () => {} };
            },
            useMutation: () => ({ isPending: vue.ref(false), mutate() {} }),
            useQueryClient: () => ({ invalidateQueries: async () => {} })
          },
          "@/shared/api/client": { apiFetch: async () => ({}) },
          "@/shared/api/deploymentList": { deploymentListQuery: () => ({ queryKey: ["recipe-deployments"] }) },
          "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false, notify() {} }) },
          "@/shared/stores/draftStore": { useDraftStore: () => ({ setPlaygroundDraft() {} }) },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/preflightGrade": { gradePreflightScore: () => ({}) },
          "@/features/accounts/nodeRelease": nodeReleaseMod,
          "@/features/accounts/remoteNode": remoteNodeMod,
          "@/features/recipes/nodeSource": { isExclusivelyLocked: () => false, isSshNode: () => false },
          "@/features/playground/audioCapabilities": audioCapsMod,
          "@/features/ledger/ledgerRecords": ledgerRecordsMod
        }
      )
    );

    // 混合 0 + 未公开：两页标题均切换为「已知余额合计」，均明确提示未公开且不代表全池耗尽，账本保留燃速
    assert.equal(ledger.allUnreported.value, false);
    assert.equal(ledger.poolBalanceCoverage.value.cardTitle, "已知余额合计");
    assert.match(ledger.runwaySubtitle.value, /另有 1 个账号未公开，非完整全池总额，不代表全池余额耗尽/);
    assert.match(ledger.runwaySubtitle.value, /2\.73 计算单元\/时/);
    assert.equal(dash.balanceCardLabel.value, "已知余额合计");
    assert.match(dash.balanceCardSubtitle.value, /1 个账号已公开余额 · 另有 1 个未公开（非完整全池总额，不代表全池余额耗尽）/);

    // 全未公开时两页均切为全未公开
    accountsRef.value = {
      ...accountsRef.value,
      items: [
        { id: "a", role: "compute", status: "active", cu_balance_reported: false },
        { id: "b", role: "compute", status: "active", cu_balance_reported: false }
      ]
    };
    await vue.nextTick();
    assert.equal(ledger.allUnreported.value, true);
    assert.equal(dash.allUnreported.value, true);
  } finally {
    ledgerScope.stop();
    dashScope.stop();
  }
});

// =========================================================================
// #77：合并筛选账号清单，仅有余额调整流水的账号可直接从正常下拉选中
// =========================================================================

test("S95-#77：mergeLedgerFilterAccounts 与 LedgerRecordsTable 纳入仅余额调整及已删除历史账号，消费统计不混入调账", async () => {
  const byAccount = [
    { account_id: "fixture-a", account_alias: "消费账号A", consumed_cu: 1, records_count: 1 }
  ];
  const observedRecords = [
    { id: "r1", account_id: "fixture-a", account_alias: "消费账号A", cu_consumed: 1, balance_adjustment_cu: 0, mode: "live", gpu_type: "L4-24GB", duration_minutes: 22, created_at: "2026-12-31T12:00:00Z", note: "" },
    { id: "r2", account_id: "fixture-b", account_alias: "仅调账账号B", cu_consumed: 0, balance_adjustment_cu: -2, mode: "live", gpu_type: "", duration_minutes: 0, created_at: "2026-12-31T12:05:00Z", note: "余额校准" },
    { id: "r3", account_id: "fixture-deleted-c", account_alias: "已删历史号C", cu_consumed: 0, balance_adjustment_cu: 5, mode: "live", gpu_type: "", duration_minutes: 0, created_at: "2026-12-31T12:06:00Z", note: "历史补录" }
  ];
  const directoryAccounts = [
    { id: "fixture-a", alias: "消费账号A" },
    { id: "fixture-b", alias: "仅调账账号B" },
    { id: "fixture-idle-d", alias: "无记录账号D" }
  ];

  // 1) 纯函数合并验证
  const merged = ledgerRecordsMod.mergeLedgerFilterAccounts({
    byAccount,
    observedRecords,
    observedRecordsComplete: true,
    directoryAccounts
  });
  const ids = merged.map((m) => m.account_id);
  assert.deepEqual(ids, ["fixture-a", "fixture-b", "fixture-deleted-c", "fixture-idle-d"]);
  assert.equal(merged.find((m) => m.account_id === "fixture-b").records_count, 1);
  assert.equal(merged.find((m) => m.account_id === "fixture-b").count_known, true);
  // 消费汇总 byAccount 未被污染
  assert.equal(byAccount.length, 1);

  // 2) 真实挂载 LedgerRecordsTable：初始“全部账号”时正常下拉包含 B 和已删 C，选中 B 后 hasUnlistedSelectedAccount=false
  const propsData = vue.reactive({
    mode: "live",
    days: 30,
    accounts: byAccount,
    gpuTypes: [],
    accountFilter: "",
    gpuFilter: "",
    enabled: true
  });
  const scope = vue.effectScope();
  try {
    const setup = scope.run(() =>
      loadSfcSetup(
        "features/ledger/LedgerRecordsTable.vue",
        ["mergedAccountOptions", "selectedAccountId", "hasUnlistedSelectedAccount", "formatAccountOptionLabel"],
        {
          vue,
          "@tanstack/vue-query": {
            keepPreviousData: (x) => x,
            useQuery: () => ({
              data: vue.ref({ items: observedRecords, total: observedRecords.length }),
              isLoading: vue.ref(false),
              isFetching: vue.ref(false),
              isError: vue.ref(false),
              isPlaceholderData: vue.ref(false),
              error: vue.ref(null),
              refetch: async () => {}
            })
          },
          "@/shared/api/client": { apiFetch: async () => ({ items: [], total: 0 }) },
          "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false }) },
          "@/shared/utils/format": formatUtil,
          "./ledgerRecords": ledgerRecordsMod,
          "./ledgerTable.css": {}
        },
        { withDefaults: (d) => d, defineProps: () => propsData, defineEmits: () => () => {} }
      )
    );

    const optIds = setup.mergedAccountOptions.value.map((x) => x.account_id);
    assert.ok(optIds.includes("fixture-a"));
    assert.ok(optIds.includes("fixture-b"), "仅有余额调整流水的账号 B 必须进入正常筛选下拉");
    assert.ok(optIds.includes("fixture-deleted-c"), "仍有历史流水的已删除账号 C 必须进入正常筛选下拉");

    // 选中仅调账账号 B：不再被误归入 unlisted 兜底项
    setup.selectedAccountId.value = "fixture-b";
    assert.equal(setup.hasUnlistedSelectedAccount.value, false);

    // 真正不存在于任何来源的深链幽灵账号仍保留兜底项
    setup.selectedAccountId.value = "fixture-ghost-unknown";
    assert.equal(setup.hasUnlistedSelectedAccount.value, true);
  } finally {
    scope.stop();
  }
});

// =========================================================================
// #84：快捷跳转进入配方深链后，浏览器后退至普通目录同步重置分类与搜索词
// =========================================================================

test("S95-#84：useRecipeFilters 在浏览器后退/前进切换深链与普通目录时准确重置与恢复分类和搜索词", async () => {
  const route = vue.reactive({ query: {} });
  let mountedCb = null;
  const useRecipeFiltersMod = loadTs(
    "features/recipes/useRecipeFilters.ts",
    {
      vue: { ...vue, onMounted: (cb) => { mountedCb = cb; }, onBeforeUnmount() {} },
      "vue-router": { useRoute: () => route },
      "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false, notify() {} }) },
      "@/shared/stores/draftStore": { useDraftStore: () => ({ consumeDeployNodeDraft: () => null }) },
      "@/shared/utils/format": formatUtil,
      "@/shared/utils/safeStorage": { safeLocal: { getItem: () => null, setItem() {} } },
      "@/shared/utils/gpuTiers": { resolveEffectiveNodeVramGb: () => 24, resolveNodeRamTelemetry: () => ({ availGb: 50, totalGb: 50, observed: true }) },
      "./vramEstimate": vramEstimateMod,
      "./recipeGuide": recipeGuideMod
    },
    { window: { setTimeout, clearTimeout, addEventListener() {}, removeEventListener() {} } }
  );

  const sampleRecipes = vue.ref([
    { id: "kokoro", name: "Kokoro-82M", category: "audio", model_repo: "hexgrad/Kokoro-82M", builtin: true, description: "语音合成", default_gpu: "T4-16GB", default_vram_gb: 2 },
    { id: "qwen", name: "Qwen4-35B", category: "llm", model_repo: "Qwen/Qwen4-35B", builtin: true, description: "大语言模型", default_gpu: "L4-24GB", default_vram_gb: 20 }
  ]);
  const guideNode = vue.computed(() => null);
  const guideId = vue.ref("");

  const scope = vue.effectScope();
  try {
    const state = scope.run(() => useRecipeFiltersMod.useRecipeFilters(sampleRecipes, guideNode, guideId));
    mountedCb?.();

    // 1) 普通目录初始态：全部分类、搜索为空、可见全部 2 款
    assert.equal(state.controls.activeCategory.value, "all");
    assert.equal(state.controls.searchQuery.value, "");
    assert.equal(state.filteredRecipes.value.length, 2);

    // 2) 快捷跳转深链：category=audio & search=hexgrad/Kokoro-82M
    route.query = { category: "audio", search: "hexgrad/Kokoro-82M" };
    await vue.nextTick();
    assert.equal(state.controls.activeCategory.value, "audio");
    assert.equal(state.controls.searchQuery.value, "hexgrad/Kokoro-82M");
    assert.equal(state.filteredRecipes.value.length, 1);
    assert.equal(state.filteredRecipes.value[0].id, "kokoro");

    // 3) 浏览器后退回无查询参数的普通目录 #/recipes：必须同步重置分类和搜索词
    route.query = {};
    await vue.nextTick();
    assert.equal(state.controls.activeCategory.value, "all", "后退回普通目录必须重置分类为 all");
    assert.equal(state.controls.searchQuery.value, "", "后退回普通目录必须清空搜索框");
    assert.equal(state.filteredRecipes.value.length, 2, "后退回普通目录必须恢复全部配方可见");

    // 4) 浏览器前进再次进入深链 -> 再后退：保持严格对称
    route.query = { category: "audio", search: "hexgrad/Kokoro-82M" };
    await vue.nextTick();
    assert.equal(state.controls.activeCategory.value, "audio");
    assert.equal(state.filteredRecipes.value.length, 1);

    route.query = {};
    await vue.nextTick();
    assert.equal(state.controls.activeCategory.value, "all");
    assert.equal(state.controls.searchQuery.value, "");
    assert.equal(state.filteredRecipes.value.length, 2);

    // 5) 不影响普通手动筛选：无筛选 query 时手选分类与搜索词后，若仅变化无关 query 字段不被误清
    state.controls.activeCategory.value = "llm";
    state.controls.searchQuery.value = "Qwen4";
    route.query = { deployRecipe: "qwen" };
    await vue.nextTick();
    assert.equal(state.controls.activeCategory.value, "llm");
    assert.equal(state.controls.searchQuery.value, "Qwen4");
  } finally {
    scope.stop();
  }
});

// =========================================================================
// #86：批次确认真实到期日弹窗必须显示完整四位年份、时区与过期/未来提示
// =========================================================================

test("S95-#86：buildBatchExpiryConfirmDescription 与 AccountBatchesModal 显示完整四位年份、时区与过期提示", async () => {
  const refNowMs = Date.parse("2027-01-01T00:00:00Z");
  const pastIso = new Date("2026-01-07T09:00").toISOString();
  const futureIso = new Date("2027-01-07T09:00").toISOString();

  const descPast = formatUtil.buildBatchExpiryConfirmDescription(pastIso, refNowMs);
  const descFuture = formatUtil.buildBatchExpiryConfirmDescription(futureIso, refNowMs);

  // 相同月日时分但不同年份：确认文案必须清晰可区分，且各自含完整四位年份与明确时区
  assert.notEqual(descPast, descFuture, "2026-01-07 与 2027-01-07 确认文案绝不能相同");
  assert.match(descPast, /2026-01-07/);
  assert.match(descFuture, /2027-01-07/);
  assert.match(descPast, /UTC[+-]\d{2}:\d{2}/);
  assert.match(descFuture, /UTC[+-]\d{2}:\d{2}/);
  assert.match(descPast, /已过期/);
  assert.match(descPast, /清零剩余额度/);
  assert.match(descFuture, /未来日期/);
  assert.doesNotMatch(descFuture, /已过期/);

  // 真实加载 AccountBatchesModal.vue 验证 requestExpiryConfirmation 保真 ISO 并生成含四位年份确认文案
  const mutatedCalls = [];
  const propsData = vue.reactive({
    open: true,
    account: { id: "acc-batch-1", alias: "批次测试号" }
  });
  const scope = vue.effectScope();
  try {
    const modal = scope.run(() =>
      loadSfcSetup(
        "features/accounts/AccountBatchesModal.vue",
        [
          "expiryEditBatchId", "expiryLocalDate", "expiryConfirmOpen",
          "expiryRequest", "expiryConfirmDescription", "beginExpiryEdit",
          "requestExpiryConfirmation", "submitConfirmedExpiry"
        ],
        {
          vue,
          "vue-router": { useRouter: () => ({ push() {} }) },
          "@tanstack/vue-query": {
            useQuery: () => ({ data: vue.ref({ items: [] }), dataUpdatedAt: vue.ref(Date.now()), isLoading: vue.ref(false), isFetching: vue.ref(false), isError: vue.ref(false), error: vue.ref(null), refetch: async () => {} }),
            useMutation: (opts) => ({
              isPending: vue.ref(false),
              mutate: (vars) => {
                mutatedCalls.push(vars);
                return opts.mutationFn?.(vars);
              }
            }),
            useQueryClient: () => ({ invalidateQueries: async () => {} })
          },
          "@/shared/api/client": { apiFetch: async () => ({ ok: true }) },
          "@/shared/stores/draftStore": { useDraftStore: () => ({ setRacerAccountDraft() {} }) },
          "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false, notify() {} }) },
          "@/shared/utils/format": formatUtil,
          "../racer/racerAccounts": { isAccountCooling: () => false },
          "./gpuEligibility": { gpuEligibility: () => ({}), preferredRaceTier: () => "L4" }
        },
        {
          defineProps: () => propsData,
          defineEmits: () => () => {},
          window: { setTimeout, clearTimeout }
        }
      )
    );

    modal.beginExpiryEdit("batch-1");
    modal.expiryLocalDate.value = "2026-01-07T09:00";
    modal.requestExpiryConfirmation();
    assert.equal(modal.expiryConfirmOpen.value, true);
    assert.equal(modal.expiryRequest.value.expires, pastIso, "ISO payload 必须原样保真");
    assert.match(modal.expiryConfirmDescription.value, /2026-01-07/);
    assert.match(modal.expiryConfirmDescription.value, /UTC[+-]\d{2}:\d{2}/);

    // 取消弹窗不触发确认提交
    modal.expiryConfirmOpen.value = false;
    modal.expiryRequest.value = null;
    modal.submitConfirmedExpiry();
    assert.equal(mutatedCalls.length, 0, "取消弹窗后绝不触发后端到期确认提交");

    // 切换为 2027 同月日时分，弹窗文案明确展示 2027 年份
    modal.expiryLocalDate.value = "2027-01-07T09:00";
    modal.requestExpiryConfirmation();
    assert.equal(modal.expiryRequest.value.expires, futureIso);
    assert.match(modal.expiryConfirmDescription.value, /2027-01-07/);

    // 核对 AccountBatchesModal.vue 模板不再使用省略年份的 formatShortTime 展示到期日
    const modalSrc = readSrc("features/accounts/AccountBatchesModal.vue");
    assert.doesNotMatch(modalSrc, /formatShortTime\(expiryRequest\.expires\)/);
    assert.match(modalSrc, /buildBatchExpiryConfirmDescription/);
    assert.match(modalSrc, /formatFullMinute\(item\.expires_at\)/);
  } finally {
    scope.stop();
  }
});
