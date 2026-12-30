// 第 89 轮（S89）前端回归测试：
// 1）验证 InventoryWarning 五态自动核对卡片（in_flight / verifying / found_running / resolved_* / verify_error / needs_attention）与隐私打码、一键操作调用；
// 2）验证 poolQueries.usePoolNodes 在存在 in_flight / verifying 时自动切 5 秒短轮询，收敛为终态后回落 60 秒。
import test from "node:test";
import assert from "node:assert/strict";
import * as vue from "vue";
import * as formatUtil from "../src/shared/utils/format.ts";
import { loadSfcSetup, loadTs, makeFakeMutation, renderSfcWithSetup } from "./s54-setup.js";

const INVENTORY_EXPORTS = [
  "ui",
  "pending",
  "acknowledge",
  "recheck",
  "stopInstance",
  "adoptInstance",
  "visibleVerifications",
  "uncoveredPending",
  "resolveAccountAlias",
  "formatRetryCountdown",
  "resolvedTitle",
  "isResolvedStatus",
  "maskGroupText",
  "maskCloudIdentifiers",
  "dismissReceipt"
];

function mountInventoryWarning(props, ui, apiCalls, invalidatedKeys) {
  return loadSfcSetup(
    "features/accounts/InventoryWarning.vue",
    INVENTORY_EXPORTS,
    {
      vue,
      "@tanstack/vue-query": {
        useMutation: makeFakeMutation(),
        useQueryClient: () => ({
          invalidateQueries: (arg) => {
            invalidatedKeys.push(arg?.queryKey);
            return Promise.resolve();
          }
        })
      },
      "@/shared/api/client": {
        apiFetch: async (url, init) => {
          apiCalls.push({ url, init });
          if (url.includes("/stop-instance")) {
            return { ok: true, verified_stopped: true, endpoint: "gpu-g4-s-use5a3-99", message: "已对定位到的云端实例（gpu-g4-s-use5a3-99）执行双查停机止费", group: { status: "resolved_stopped" } };
          }
          if (url.includes("/adopt-instance")) {
            return { ok: true, node_id: "node-adopt-1", endpoint: "gpu-g4-s-use5a3-99", message: "已将实例（gpu-g4-s-use5a3-99）纳管进显卡池", group: { status: "resolved_adopted" } };
          }
          return { account_id: "acc-a9", status: "verifying", summary: "正在核对中" };
        }
      },
      "@/shared/stores/uiStore": { useUiStore: () => ui },
      "@/shared/utils/format": formatUtil
    },
    {
      defineProps: () => props
    }
  );
}

test("S89 前端-6：InventoryWarning 五态卡片展示、隐私打码与一键操作契约", async () => {
  const scope = vue.effectScope();
  try {
    const notifications = [];
    const ui = vue.reactive({
      privacyMask: false,
      notify: (level, title, detail) => notifications.push({ level, title, detail })
    });
    const apiCalls = [];
    const invalidatedKeys = [];

    // 1) in_flight：柔和在途跟踪，绝不出现「可能仍在扣费 / 打开 Colab」
    const inFlightProps = vue.reactive({
      accounts: [{ id: "acc-b3", alias: "B3", inventory_warning: "" }],
      verifications: [
        {
          account_id: "acc-b3",
          account_alias: "B3",
          status: "in_flight",
          notice_count: 1,
          checks_completed: 0,
          checks_required: 2,
          summary: "正在建卡/等待云端回执（自动跟踪中），完成后将自动核对更新"
        }
      ]
    });
    const inFlightSetup = scope.run(() => mountInventoryWarning(inFlightProps, ui, apiCalls, invalidatedKeys));
    const htmlInFlight = await renderSfcWithSetup(
      "features/accounts/InventoryWarning.vue",
      { ...inFlightSetup, ...inFlightProps, ...formatUtil },
      inFlightProps
    );
    assert.match(htmlInFlight, /B3/, "in_flight 应显示账号别名");
    assert.match(htmlInFlight, /正在建卡\/等待云端回执（自动跟踪中）/, "in_flight 应展示中性跟踪文案");
    assert.doesNotMatch(htmlInFlight, /可能仍在扣费/, "in_flight 绝不可出现恐吓扣费文案");
    assert.doesNotMatch(htmlInFlight, /打开 Colab/, "in_flight 绝不可出现外链兜底");
    assert.doesNotMatch(htmlInFlight, /已核对，关闭提示/, "in_flight 不应要求手工关闭");

    // 2) verifying：A9 合并 4 条并发会话线索 + 1/3 进度 + 下次复核倒计时 + 立即复核
    const nextRetry = new Date(Date.now() + 25_000).toISOString();
    const verifyingProps = vue.reactive({
      accounts: [{ id: "acc-a9", alias: "A9", inventory_warning: "" }],
      verifications: [
        {
          account_id: "acc-a9",
          account_alias: "A9",
          status: "verifying",
          notice_count: 4,
          checks_completed: 1,
          checks_required: 3,
          last_verified_at: "2026-12-29T09:48:22Z",
          next_retry_at: nextRetry,
          summary: "后台自动核对中（1/3），确认无扣费后将自动消除提示",
          items: [
            { notice_id: "n1", endpoint: "CLI 会话 nexus-1", endpoint_is_label: true, created_at: "2026-12-29T09:48:07Z" },
            { notice_id: "n2", endpoint: "CLI 会话 nexus-2", endpoint_is_label: true, created_at: "2026-12-29T09:48:07Z" },
            { notice_id: "n3", endpoint: "CLI 会话 nexus-3", endpoint_is_label: true, created_at: "2026-12-29T09:48:07Z" },
            { notice_id: "n4", endpoint: "CLI 会话 nexus-4", endpoint_is_label: true, created_at: "2026-12-29T09:48:07Z" }
          ]
        }
      ]
    });
    const verifyingSetup = scope.run(() => mountInventoryWarning(verifyingProps, ui, apiCalls, invalidatedKeys));
    const htmlVerifying = await renderSfcWithSetup(
      "features/accounts/InventoryWarning.vue",
      { ...verifyingSetup, ...verifyingProps, ...formatUtil },
      verifyingProps
    );
    assert.match(htmlVerifying, /A9/, "verifying 应显示账号别名");
    assert.match(htmlVerifying, /自动核对中（1\/3）/, "verifying 应显示 1/3 核对进度");
    assert.match(htmlVerifying, /合并 4 条并发会话线索/, "verifying 应显示合并 4 条线索徽章");
    assert.match(htmlVerifying, /立即复核/, "verifying 应提供立即复核按钮");
    assert.match(htmlVerifying, /秒后自动复核/, "verifying 应展示下次复核倒计时");
    assert.doesNotMatch(htmlVerifying, /打开 Colab/, "verifying 阶段不应甩锅给用户打开 Colab");

    // 3) found_running：展示真实端点、卡型/地区/燃速与「一键停机止费」「纳管进显卡池」，且隐私模式自动脱敏
    const foundProps = vue.reactive({
      accounts: [{ id: "acc-f1", alias: "东京主力号", inventory_warning: "" }],
      verifications: [
        {
          account_id: "acc-f1",
          account_alias: "东京主力号",
          status: "found_running",
          notice_count: 1,
          checks_completed: 0,
          checks_required: 1,
          summary: "已自动定位到 1 台未入池云端实例（L4-24GB · 1.79 计算单元/时），请选择停机止费或纳管进显卡池",
          discovered_instances: [
            {
              endpoint: "gpu-g4-s-use5a3-99",
              gpu_type: "L4-24GB",
              vram_total_gb: 24,
              cu_per_hour: 1.79,
              region: "🇺🇸 美国",
              cli_session_name: "nexus-real-99"
            }
          ]
        }
      ]
    });
    const foundSetup = scope.run(() => mountInventoryWarning(foundProps, ui, apiCalls, invalidatedKeys));
    const htmlFoundPublic = await renderSfcWithSetup(
      "features/accounts/InventoryWarning.vue",
      { ...foundSetup, ...foundProps, ...formatUtil },
      foundProps
    );
    assert.match(htmlFoundPublic, /gpu-g4-s-use5a3-99/, "found_running 应展示查明的真实端点");
    assert.match(htmlFoundPublic, /L4-24GB/, "found_running 应展示卡型");
    assert.match(htmlFoundPublic, /1\.79 计算单元\/时/, "found_running 应展示小时燃速");
    assert.match(htmlFoundPublic, /一键停机止费/, "found_running 必须提供一键停机止费按钮");
    assert.match(htmlFoundPublic, /纳管进显卡池/, "found_running 必须提供纳管进显卡池按钮");

    // 开启隐私打码：真实端点与账号别名全部脱敏
    ui.privacyMask = true;
    const htmlFoundPrivate = await renderSfcWithSetup(
      "features/accounts/InventoryWarning.vue",
      { ...foundSetup, ...foundProps, ...formatUtil },
      foundProps
    );
    assert.doesNotMatch(htmlFoundPrivate, /gpu-g4-s-use5a3-99/, "隐私模式下真实端点绝不可泄露");
    assert.match(htmlFoundPrivate, /端点已隐藏/, "隐私模式下应显示端点已隐藏");
    assert.doesNotMatch(htmlFoundPrivate, /东京主力号/, "隐私模式下账号别名必须打码");
    ui.privacyMask = false;

    // 触发一键停机与一键纳管 mutation，核验接口路径、双缓存失效与隐私模式下吐司脱敏（P2-8）
    ui.privacyMask = true;
    notifications.length = 0;
    await foundSetup.stopInstance.mutate({ accountId: "acc-f1", endpoint: "gpu-g4-s-use5a3-99", cliSessionName: "nexus-real-99" });
    await foundSetup.adoptInstance.mutate({ accountId: "acc-f1", endpoint: "gpu-g4-s-use5a3-99" });
    assert.ok(apiCalls.some((c) => c.url === "/api/pool/cloud-verifications/acc-f1/stop-instance"), "应调用 stop-instance 接口");
    assert.ok(apiCalls.some((c) => c.url === "/api/pool/cloud-verifications/acc-f1/adopt-instance"), "应调用 adopt-instance 接口");
    assert.ok(invalidatedKeys.some((k) => k?.[0] === "pool-nodes"), "操作后应失效 pool-nodes 缓存");
    assert.ok(invalidatedKeys.some((k) => k?.[0] === "accounts-summary"), "操作后应失效 accounts-summary 缓存");
    for (const toast of notifications) {
      assert.doesNotMatch(toast.detail || "", /gpu-g4-s-use5a3-99/, "隐私模式下停机/纳管吐司绝不可泄露 gpu-* 端点");
      assert.doesNotMatch(toast.detail || "", /nexus-real-99/, "隐私模式下吐司绝不可泄露 nexus-* 会话");
    }

    // 额外验证隐私模式下 verifying 明细中的 nexus-* 与 resolved_stopped 摘要中的 gpu-* 均完整脱敏（P2-8）
    const htmlVerifyingPrivate = await renderSfcWithSetup(
      "features/accounts/InventoryWarning.vue",
      { ...verifyingSetup, ...verifyingProps, ...formatUtil },
      verifyingProps
    );
    assert.doesNotMatch(htmlVerifyingPrivate, /nexus-1/, "隐私模式下 verifying 线索明细不得明文露出 nexus-* 会话名");
    assert.match(htmlVerifyingPrivate, /会话已隐藏/, "隐私模式下应将 nexus-* 会话名脱敏为会话已隐藏");

    const stoppedReceiptProps = vue.reactive({
      accounts: [{ id: "acc-a9", alias: "A9", inventory_warning: "存在 1 条未定位库存观测" }],
      verifications: [
        {
          account_id: "acc-a9",
          account_alias: "A9",
          status: "resolved_stopped",
          notice_count: 1,
          checks_completed: 1,
          checks_required: 1,
          last_verified_at: "2026-12-29T09:49:38Z",
          summary: "已对定位到的云端实例（gpu-g4-s-use5a3-99）执行双查停机止费"
        }
      ]
    });
    const stoppedReceiptSetup = scope.run(() => mountInventoryWarning(stoppedReceiptProps, ui, apiCalls, invalidatedKeys));
    const htmlStoppedPrivate = await renderSfcWithSetup(
      "features/accounts/InventoryWarning.vue",
      { ...stoppedReceiptSetup, ...stoppedReceiptProps, ...formatUtil },
      stoppedReceiptProps
    );
    assert.doesNotMatch(htmlStoppedPrivate, /gpu-g4-s-use5a3-99/, "隐私模式下 resolved_stopped 摘要不得明文露出 gpu-* 端点");
    ui.privacyMask = false;

    // 收起全部绿色回执后：若无库存观测告警则不渲染空容器；若有库存观测告警则重新透出 uncoveredPending（P2-8）
    stoppedReceiptSetup.dismissReceipt(stoppedReceiptProps.verifications[0]);
    const htmlAfterDismissWithPending = await renderSfcWithSetup(
      "features/accounts/InventoryWarning.vue",
      { ...stoppedReceiptSetup, ...stoppedReceiptProps, ...formatUtil },
      stoppedReceiptProps
    );
    assert.match(htmlAfterDismissWithPending, /存在 1 条未定位库存观测/, "收起绿色回执后该账号残留的库存观测告警必须重新透出");

    stoppedReceiptProps.accounts[0].inventory_warning = "";
    const htmlAfterDismissEmpty = await renderSfcWithSetup(
      "features/accounts/InventoryWarning.vue",
      { ...stoppedReceiptSetup, ...stoppedReceiptProps, ...formatUtil },
      stoppedReceiptProps
    );
    assert.doesNotMatch(htmlAfterDismissEmpty, /verify-stack/, "全部绿色回执收起且无残留告警时不得渲染空容器");

    // 4) resolved_clear：绿色安心回执，无需手工确认
    const resolvedProps = vue.reactive({
      accounts: [{ id: "acc-a9", alias: "A9", inventory_warning: "" }],
      verifications: [
        {
          account_id: "acc-a9",
          account_alias: "A9",
          status: "resolved_clear",
          notice_count: 4,
          checks_completed: 3,
          checks_required: 3,
          last_verified_at: "2026-12-29T09:49:38Z",
          summary: "已自动核对（3/3）：云端无对应运行中实例，确认未扣费"
        }
      ]
    });
    const resolvedSetup = scope.run(() => mountInventoryWarning(resolvedProps, ui, apiCalls, invalidatedKeys));
    const htmlResolved = await renderSfcWithSetup(
      "features/accounts/InventoryWarning.vue",
      { ...resolvedSetup, ...resolvedProps, ...formatUtil },
      resolvedProps
    );
    assert.match(htmlResolved, /已自动核对：确认未扣费/, "resolved_clear 应展示明确中文安心回执");
    assert.doesNotMatch(htmlResolved, /打开 Colab/, "resolved_clear 不应再出现外链");

    // 5) verify_error（无外链）vs needs_attention（仅此态保留外链与手动归档兜底）
    const errProps = vue.reactive({
      accounts: [
        { id: "acc-e1", alias: "E1", inventory_warning: "" },
        { id: "acc-e2", alias: "E2", inventory_warning: "" }
      ],
      verifications: [
        {
          account_id: "acc-e1",
          account_alias: "E1",
          status: "verify_error",
          notice_count: 1,
          checks_completed: 0,
          checks_required: 1,
          verify_error: "上游接口限流 429",
          summary: "自动核对暂时受阻（第 1 次）",
          next_retry_at: nextRetry
        }
      ]
    });
    const errSetup = scope.run(() => mountInventoryWarning(errProps, ui, apiCalls, invalidatedKeys));
    const htmlErrOnly = await renderSfcWithSetup(
      "features/accounts/InventoryWarning.vue",
      { ...errSetup, ...errProps, ...formatUtil },
      errProps
    );
    assert.match(htmlErrOnly, /上游接口限流 429/, "verify_error 应展示脱敏原因");
    assert.match(htmlErrOnly, /立即自动复核/, "verify_error 应提供立即自动复核按钮");
    assert.doesNotMatch(htmlErrOnly, /打开 Colab/, "verify_error 阶段不应过早展示 Colab 外链");

    const needProps = vue.reactive({
      accounts: [{ id: "acc-e2", alias: "E2", inventory_warning: "" }],
      verifications: [
        {
          account_id: "acc-e2",
          account_alias: "E2",
          status: "needs_attention",
          notice_count: 1,
          checks_completed: 0,
          checks_required: 1,
          verify_error: "连续 3 次 401 令牌失效",
          summary: "连续 3 次自动核对失败，需人工核对",
          items: [{ notice_id: "aud-need-1", endpoint: "m-s-need-1", created_at: "2026-12-29T09:50:00Z" }]
        }
      ]
    });
    const needSetup = scope.run(() => mountInventoryWarning(needProps, ui, apiCalls, invalidatedKeys));
    const htmlNeed = await renderSfcWithSetup(
      "features/accounts/InventoryWarning.vue",
      { ...needSetup, ...needProps, ...formatUtil },
      needProps
    );
    assert.match(htmlNeed, /打开 Colab 核对会话/, "仅 needs_attention 保留打开 Colab 外链兜底");
    assert.match(htmlNeed, /手动归档/, "仅 needs_attention 保留手动归档兜底按钮");
  } finally {
    scope.stop();
  }
});

test("S89 前端-7：usePoolNodes 动态短轮询（in_flight/verifying 切 5 秒，收敛终态回落 60 秒）", () => {
  let capturedOpts = null;
  const mod = loadTs("features/accounts/poolQueries.ts", {
    vue,
    "@tanstack/vue-query": {
      useQuery: (opts) => {
        capturedOpts = opts;
        return { data: vue.ref(null) };
      },
      useMutation: makeFakeMutation(),
      useMutationState: () => vue.ref([]),
      useQueryClient: () => ({ invalidateQueries: () => Promise.resolve(), isMutating: () => false })
    },
    "@/shared/api/client": { ApiError: Error, apiFetch: async () => ({}) },
    "@/shared/stores/uiStore": { useUiStore: () => ({ notify() {} }) },
    "./remoteNode": { isDiscoveredCloud: () => false },
    "./manualSync": { setSyncDeadline() {}, syncWaitSeconds: () => 0 }
  });

  mod.usePoolNodes(60_000, true);
  assert.equal(typeof capturedOpts?.refetchInterval, "function", "usePoolNodes 应注册动态 refetchInterval 函数");

  const evalInterval = (verifications, status = "success") =>
    capturedOpts.refetchInterval({
      state: {
        status,
        dataUpdateCount: 1,
        data: { items: [], cloud_verifications: verifications }
      }
    });

  assert.equal(evalInterval([{ account_id: "acc-b3", status: "in_flight" }]), 5000, "存在 in_flight 必须切 5 秒短轮询");
  assert.equal(evalInterval([{ account_id: "acc-a9", status: "verifying" }]), 5000, "存在 verifying 必须切 5 秒短轮询");
  assert.equal(evalInterval([{ account_id: "acc-a9", status: "resolved_clear" }]), 60_000, "收敛为 resolved_clear 后必须回落 60 秒");
  assert.equal(evalInterval([{ account_id: "acc-b3", status: "resolved_adopted" }]), 60_000, "收敛为 resolved_adopted 后必须回落 60 秒");
  assert.equal(evalInterval([{ account_id: "acc-f1", status: "found_running" }]), 60_000, "进入 found_running 等待用户拍板时回落 60 秒");
  assert.equal(evalInterval([]), 60_000, "无活跃核对时回落 60 秒");
  assert.equal(evalInterval([{ account_id: "acc-a9", status: "verifying" }], "error"), 60_000, "请求异常时回落 60 秒防止风暴");
});
