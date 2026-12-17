// 第 54 轮 S53-P2-72 回归测试：显卡池扫描游离卡消费并渲染 OrphanScanResult.warnings 人工核对警告
import test from "node:test";
import assert from "node:assert/strict";
import * as vue from "vue";
import * as formatUtil from "../src/shared/utils/format.ts";
import { loadSfcSetup, makeFakeMutation, passthroughComponent, renderSfcWithSetup } from "./s54-setup.js";

test("S54 S53-P2-72：GpuPoolPage 扫描游离卡返回 warnings 时不误报纯绿成功且在横幅中展示警告（隐私模式脱敏）", async () => {
  const scope = vue.effectScope();
  try {
    const notices = [];
    const ui = vue.reactive({
      privacyMask: false,
      notify(type, title, detail) {
        notices.push({ type, title, detail });
      }
    });
    const scanResponse = {
      scanned_accounts: 3,
      orphans_found: 0,
      busy_accounts: 0,
      errors: [],
      warnings: ["账号「瑞典主力」存在未知显卡型号实例（RTX-Unknown），请前往 Colab 手动核对"],
      items: [],
      scanned_at: "2026-12-16T12:00:00Z"
    };
    const poolSetup = scope.run(() =>
      loadSfcSetup(
        "features/accounts/GpuPoolPage.vue",
        [
          "ui",
          "router",
          "orphanResult",
          "scanOrphansMutation",
          "nodesQuery",
          "accountsQuery",
          "activeDeploymentsQuery",
          "nodes",
          "accounts",
          "stats",
          "stoppedRetainedCount",
          "activeDeploymentsByNode",
          "togglingNodeId",
          "heartbeatingNodeId",
          "startingNodeId",
          "batchHeartbeating",
          "updateNodeMetaMutation",
          "clearStoppedMutation",
          "reconcilingIds",
          "failedCloudNodeIds",
          "accountFilterId",
          "accountFilterLabel",
          "initialStateFilter",
          "sshModalOpen",
          "pendingStopNode",
          "pendingStopDeployments",
          "stopConfirmBullets",
          "stopNodeMutation",
          "pendingDeleteNode",
          "deleteNodeMutation",
          "pendingForceDeleteNode",
          "forceDeleteNodeMutation",
          "pendingClearIds",
          "protectedStop",
          "pendingResetNode",
          "stopCopy",
          "displayNodeName",
          "isActiveAccountMissing",
          "missingCloudReadings"
        ],
        {
          vue: { ...vue, onBeforeUnmount: () => {} },
          "vue-router": { useRoute: () => ({ query: {} }), useRouter: () => ({ push() {}, replace() {} }) },
          "@tanstack/vue-query": {
            useMutation: makeFakeMutation(),
            useQuery: () => ({ data: vue.ref({ items: [] }), isSuccess: vue.ref(true), isLoading: vue.ref(false), isError: vue.ref(false), isFetching: vue.ref(false), dataUpdatedAt: vue.ref(Date.now()), refetch: async () => ({}) }),
            useQueryClient: () => ({ invalidateQueries() {} })
          },
          "@/shared/lazyModule": { lazyModule: (_n, fn) => fn },
          "@/shared/api/deploymentList": { deploymentListQuery: () => ({ queryKey: ["recipe-deployments"], queryFn: async () => ({ items: [] }) }) },
          "@/shared/api/client": {
            ApiError: Error,
            apiFetch: async (url) => {
              if (url === "/api/pool/scan-orphans") return scanResponse;
              return {};
            },
            getStoredToken: () => "tok"
          },
          "@/shared/stores/draftStore": { useDraftStore: () => ({}) },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil,
          "./nodeRelease": { nodeStopCopy: () => ({ action: "停机", title: "停机", confirm: "确认" }) },
          "./stopPolicy": { stopConflict: () => null, stopPayload: () => ({}) },
          "./remoteNode": { isDiscoveredCloud: () => false, missingCloudReadings: () => false },
          "./poolQueries": {
            useAccountSummary: () => ({ data: vue.ref({ mode: "live", items: [] }), isSuccess: vue.ref(true), isLoading: vue.ref(false), isError: vue.ref(false), isFetching: vue.ref(false), refetch: async () => ({}) }),
            usePoolNodes: () => ({ data: vue.ref({ items: [], unlocated_winners: [] }), isSuccess: vue.ref(true), isLoading: vue.ref(false), isError: vue.ref(false), isFetching: vue.ref(false), refetch: async () => ({}) }),
            useInvalidatePoolData: () => () => {}
          }
        }
      )
    );

    await poolSetup.scanOrphansMutation.mutate();
    assert.equal(notices.length, 1);
    assert.notEqual(notices[0].type, "success", "存在 warnings 未知型号人工核对警告时，吐司不得显示纯绿 success");
    assert.match(notices[0].title + (notices[0].detail || ""), /警告|核对/, "吐司必须提示存在待人工核对警告");

    const htmlNormal = await renderSfcWithSetup(
      "features/accounts/GpuPoolPage.vue",
      { ...poolSetup, ...formatUtil },
      {},
      {
        InventoryWarning: passthroughComponent("InventoryWarning"),
        PoolOverview: passthroughComponent("PoolOverview"),
        PoolNodesSection: passthroughComponent("PoolNodesSection"),
        QueryErrorBanner: passthroughComponent("QueryErrorBanner"),
        ConfirmActionModal: passthroughComponent("ConfirmActionModal"),
        NodeResetModal: passthroughComponent("NodeResetModal"),
        SshNodeModal: passthroughComponent("SshNodeModal")
      }
    );
    assert.match(htmlNormal, /scan-result warning/, "含 warnings 的巡检结果横幅必须带有 warning 警示样式");
    assert.match(htmlNormal, /RTX-Unknown/, "普通模式下必须渲染 warnings 的具体人工核对警告内容");

    ui.privacyMask = true;
    const htmlPrivate = await renderSfcWithSetup(
      "features/accounts/GpuPoolPage.vue",
      { ...poolSetup, ...formatUtil },
      {},
      {
        InventoryWarning: passthroughComponent("InventoryWarning"),
        PoolOverview: passthroughComponent("PoolOverview"),
        PoolNodesSection: passthroughComponent("PoolNodesSection"),
        QueryErrorBanner: passthroughComponent("QueryErrorBanner"),
        ConfirmActionModal: passthroughComponent("ConfirmActionModal"),
        NodeResetModal: passthroughComponent("NodeResetModal"),
        SshNodeModal: passthroughComponent("SshNodeModal")
      }
    );
    assert.doesNotMatch(htmlPrivate, /瑞典主力/, "隐私模式下 warnings 不得泄露账号明文");
    assert.match(htmlPrivate, /1 条/, "隐私模式下应告知存在 1 条待核对警告");
  } finally {
    scope.stop();
  }
});
