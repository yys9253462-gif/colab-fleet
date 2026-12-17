// 第 54 轮 P2-10 回归测试：返回调参、409 冲突与同卡独占持有人变更重置确认勾选，并展示持有人名
import test from "node:test";
import assert from "node:assert/strict";
import * as vue from "vue";
import * as formatUtil from "../src/shared/utils/format.ts";
import * as vramEstimate from "../src/features/recipes/vramEstimate.ts";
import * as nodeSource from "../src/features/recipes/nodeSource.ts";
import { FakeApiError, loadSfcSetup, passthroughComponent, renderSfcWithSetup } from "./s54-setup.js";

test("S54 P2-10：返回调参、409 冲突与同卡独占持有人变更均重置 confirmLockedNode 并展示具体持有人", async () => {
  const scope = vue.effectScope();
  try {
    const estimateRef = vue.ref({
      required_vram_gb: 12,
      node_capacities: [
        { node_id: "node-1", total_vram_gb: 80, occupied_vram_gb: 0, active_deployments: 0, lock_holder: "mcp-agent-1" }
      ]
    });
    const props = vue.reactive({
      open: true,
      recipe: {
        id: "qwen-32b",
        name: "通义千问 32B",
        estimated_disk_gb: 20,
        default_gpu: "A100-80GB",
        extracted_params: []
      },
      nodes: [
        { id: "node-1", name: "A100独占卡", status: "running", mode: "live", source_type: "colab", gpu_type: "A100-80GB", vram_total_gb: 80, lock_holder: "mcp-agent-1" }
      ],
      activeDeployments: [],
      preferredNodeId: "node-1"
    });
    const ui = vue.reactive({ privacyMask: false, notify() {} });

    const wizard = scope.run(() =>
      loadSfcSetup(
        "features/recipes/DeployWizardModal.vue",
        [
          "onlineNodes",
          "selectedNodeId",
          "chosenNode",
          "chosenNodeLocked",
          "chosenNodeLockHolder",
          "confirmLockedNode",
          "needsLockedConfirm",
          "confirmReplaceBusy",
          "forceOverride",
          "fixedState",
          "deployResult",
          "deployError",
          "deploying",
          "vramStatus",
          "vramSegments",
          "effectiveTotalNeededGb",
          "hardwareBlocked",
          "blockedByVram",
          "blockedByKey",
          "needsReplaceConfirm",
          "mustReselectNode",
          "chosenNodeBusyModel",
          "busyStrategy",
          "canCoexistOnBusyNode",
          "idleFitNode",
          "capacityById",
          "chosenNodeIsSsh",
          "chosenNodeEndpoint",
          "chosenNodeDiskBudget",
          "quantParam",
          "contextParam",
          "otherParams",
          "advancedOpen",
          "formParams",
          "estimate",
          "loading",
          "estimateError",
          "fixedModelName",
          "fixedUnavailable",
          "fixedRetry",
          "requestFixedKey",
          "confirmShare",
          "ui",
          "handleSubmit",
          "handleRetryDeploy",
          "chooseNode",
          "formatNodeOption",
          "retry",
          "goRacer",
          "goPlayground",
          "describeEstimate",
          "dynamicVramGb",
          "CONTEXT_PRESETS",
          "formatQuantLabel",
          "matchesContextPreset",
          "nodeSourceBadgeClass",
          "nodeSourceShortLabel",
          "nodeBillingHint"
        ],
        {
          vue,
          "vue-router": { useRouter: () => ({ push() {} }) },
          "@/features/accounts/remoteNode": { isDiscoveredCloud: () => false },
          "@/shared/api/client": {
            ApiError: FakeApiError,
            apiFetch: async (url) => {
              if (String(url).startsWith("/api/recipes/fixed-key")) return { enabled: false };
              throw new FakeApiError(409, "独占持有人已变更");
            }
          },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/stores/draftStore": { useDraftStore: () => ({ setRacerDraft() {}, setPlaygroundDraft() {} }) },
          "@/shared/utils/format": formatUtil,
          "../playground/audioCapabilities": { playgroundModality: () => "chat", toCompatibleDraftModality: () => "chat" },
          "./useVramMatrix": {
            useVramMatrix: () => ({
              result: estimateRef,
              loading: vue.ref(false),
              error: vue.ref(""),
              retry() {}
            }),
            describeEstimate: () => "按结构估算"
          },
          "./vramEstimate": vramEstimate,
          "./nodeSource": nodeSource
        },
        {
          withDefaults: (d) => d,
          defineProps: () => props,
          defineEmits: () => () => {}
        }
      )
    );
    await vue.nextTick();
    wizard.fixedState.value = "independent";

    // 1. 返回调参重部署必须重置 confirmLockedNode
    wizard.deployResult.value = { id: "dep-1", recipe_name: "通义千问 32B" };
    wizard.confirmLockedNode.value = true;
    wizard.handleRetryDeploy();
    assert.equal(wizard.confirmLockedNode.value, false, "返回调参重部署必须重置独占卡二次确认勾选");

    // 2. 提交遇到 409 冲突必须重置 confirmLockedNode
    wizard.fixedState.value = "independent";
    wizard.confirmLockedNode.value = true;
    await wizard.handleSubmit();
    assert.equal(wizard.confirmLockedNode.value, false, "409 冲突重试时必须重置独占卡二次确认勾选");

    // 3. 同卡独占持有人变更时自动清零 confirmLockedNode
    wizard.confirmLockedNode.value = true;
    estimateRef.value = {
      required_vram_gb: 12,
      node_capacities: [
        { node_id: "node-1", total_vram_gb: 80, occupied_vram_gb: 0, active_deployments: 0, lock_holder: "mcp-agent-new-owner" }
      ]
    };
    await vue.nextTick();
    assert.equal(wizard.confirmLockedNode.value, false, "同卡独占持有人变更后必须自动清空确认勾选");

    // 4. 确认提示条渲染当前独占持有人名称
    const html = await renderSfcWithSetup(
      "features/recipes/DeployWizardModal.vue",
      { ...wizard, ...props, ...formatUtil, emit: () => {} },
      props,
      {
        ModalDialog: passthroughComponent("ModalDialog"),
        DeploySuccessView: passthroughComponent("DeploySuccessView"),
        FixedKeySwitch: passthroughComponent("FixedKeySwitch"),
        RouterLink: passthroughComponent("RouterLink")
      }
    );
    assert.match(html, /mcp-agent-new-owner/, "独占卡确认提示文案必须明确展示当前持有人名称");
  } finally {
    scope.stop();
  }
});
