// 第 54 轮 P1-15 回归测试：部署向导合并实时 lock_holder、不盲传被锁节点并按契约提交 confirm_locked_node
import test from "node:test";
import assert from "node:assert/strict";
import * as vue from "vue";
import * as formatUtil from "../src/shared/utils/format.ts";
import * as vramEstimate from "../src/features/recipes/vramEstimate.ts";
import * as nodeSource from "../src/features/recipes/nodeSource.ts";
import { FakeApiError, flushMicrotasks, loadSfcSetup, readSrc } from "./s54-setup.js";

function mountWizard({ nodes, preferredNodeId = "", initialEstimate, apiFetchImpl, onEmit }) {
  const estimateRef = vue.ref(initialEstimate);
  let retryCount = 0;
  const props = vue.reactive({
    open: true,
    recipe: {
      id: "qwen-32b",
      name: "通义千问 32B",
      estimated_disk_gb: 24,
      default_gpu: "A100-80GB",
      extracted_params: []
    },
    nodes,
    activeDeployments: [],
    preferredNodeId
  });
  const ui = vue.reactive({ privacyMask: false, notify() {} });
  const emitCalls = [];
  const emit = (name, ...args) => {
    emitCalls.push([name, ...args]);
    onEmit?.(name, ...args);
  };

  const wizard = loadSfcSetup(
    "features/recipes/DeployWizardModal.vue",
    [
      "onlineNodes",
      "selectedNodeId",
      "chosenNode",
      "chosenNodeLocked",
      "confirmLockedNode",
      "needsLockedConfirm",
      "fixedState",
      "deployResult",
      "deployError",
      "chooseNode",
      "handleSubmit",
      "formatNodeOption"
    ],
    {
      vue,
      "vue-router": { useRouter: () => ({ push() {} }) },
      "@/features/accounts/remoteNode": { isDiscoveredCloud: () => false },
      "@/shared/api/client": { ApiError: FakeApiError, apiFetch: apiFetchImpl },
      "@/shared/stores/uiStore": { useUiStore: () => ui },
      "@/shared/stores/draftStore": { useDraftStore: () => ({ setRacerDraft() {}, setPlaygroundDraft() {} }) },
      "@/shared/utils/format": formatUtil,
      "../playground/audioCapabilities": { playgroundModality: () => "chat", toCompatibleDraftModality: () => "chat" },
      "./useVramMatrix": {
        useVramMatrix: () => ({
          result: estimateRef,
          loading: vue.ref(false),
          error: vue.ref(""),
          retry() {
            retryCount++;
          }
        }),
        describeEstimate: () => "按结构估算"
      },
      "./vramEstimate": vramEstimate,
      "./nodeSource": nodeSource
    },
    {
      withDefaults: (d) => d,
      defineProps: () => props,
      defineEmits: () => emit
    }
  );
  return { wizard, props, estimateRef, emitCalls, getRetryCount: () => retryCount };
}

test("S54 P1-15：容量快照返回最新 lock_holder 时自动跳过被锁卡，不盲传被锁 node_id", async () => {
  const scope = vue.effectScope();
  try {
    const requests = [];
    const { wizard, estimateRef } = scope.run(() =>
      mountWizard({
        // 模拟模型广场旧缓存：nodes 中两张卡均未带 lock_holder
        nodes: [
          { id: "node-a100-locked", name: "A100大卡", status: "running", mode: "live", source_type: "colab", gpu_type: "A100-80GB", vram_total_gb: 80, lock_holder: "" },
          { id: "node-l4-free", name: "L4空闲卡", status: "running", mode: "live", source_type: "colab", gpu_type: "L4-24GB", vram_total_gb: 24, lock_holder: "" }
        ],
        initialEstimate: null,
        apiFetchImpl: async (url, opts) => {
          if (String(url).startsWith("/api/recipes/fixed-key")) return { enabled: false };
          requests.push({ url, body: opts?.body });
          return { id: "dep-1", recipe_name: "通义千问 32B", node_id: opts?.body?.node_id, mode: "live", model_name: "qwen-32b" };
        }
      })
    );

    // 显存矩阵返回实时 lock_holder，大卡已被智能体独占锁定
    estimateRef.value = {
      required_vram_gb: 14,
      node_capacities: [
        { node_id: "node-a100-locked", total_vram_gb: 80, occupied_vram_gb: 0, active_deployments: 0, lock_holder: "mcp-agent-alpha" },
        { node_id: "node-l4-free", total_vram_gb: 24, occupied_vram_gb: 0, active_deployments: 0, lock_holder: "" }
      ]
    };
    await vue.nextTick();
    await flushMicrotasks();

    assert.equal(wizard.selectedNodeId.value, "node-l4-free", "自动预选必须识别容量快照中的 lock_holder 并跳过被锁大卡");
    const lockedOption = wizard.formatNodeOption(wizard.onlineNodes.value.find((n) => n.id === "node-a100-locked"));
    assert.match(lockedOption, /\[已独占\]/, "下拉选项必须反映容量快照中的实时独占锁状态");

    // 仅存在被锁卡且原本自动预选命中时，实时加锁后必须清空预选避免盲传
    estimateRef.value = {
      required_vram_gb: 14,
      node_capacities: [
        { node_id: "node-a100-locked", total_vram_gb: 80, occupied_vram_gb: 0, active_deployments: 0, lock_holder: "mcp-agent-alpha" },
        { node_id: "node-l4-free", total_vram_gb: 24, occupied_vram_gb: 0, active_deployments: 0, lock_holder: "mcp-agent-beta" }
      ]
    };
    await vue.nextTick();
    assert.equal(wizard.selectedNodeId.value, "", "全部在线卡均为实时独占锁时，自动选卡必须置空而非继续停留在被锁卡上");
  } finally {
    scope.stop();
  }
});

test("S54 P1-15：提交独占锁显卡前必须勾选确认并携带 confirm_locked_node: true，未锁卡不携带", async () => {
  const scope = vue.effectScope();
  try {
    const deployBodies = [];
    const { wizard, estimateRef, emitCalls, getRetryCount } = scope.run(() =>
      mountWizard({
        nodes: [
          { id: "node-locked", name: "独占A100", status: "running", mode: "live", source_type: "colab", gpu_type: "A100-80GB", vram_total_gb: 80, lock_holder: "" },
          { id: "node-free", name: "空闲A100", status: "running", mode: "live", source_type: "colab", gpu_type: "A100-80GB", vram_total_gb: 80, lock_holder: "" }
        ],
        initialEstimate: {
          required_vram_gb: 16,
          node_capacities: [
            { node_id: "node-locked", total_vram_gb: 80, occupied_vram_gb: 0, active_deployments: 0, lock_holder: "mcp-agent-1" },
            { node_id: "node-free", total_vram_gb: 80, occupied_vram_gb: 0, active_deployments: 0, lock_holder: "" }
          ]
        },
        apiFetchImpl: async (url, opts) => {
          if (String(url).startsWith("/api/recipes/fixed-key")) return { enabled: false };
          deployBodies.push(opts?.body);
          if (deployBodies.length === 3) {
            throw new FakeApiError(409, "目标节点已被智能体独占锁定");
          }
          return { id: "dep-ok", recipe_name: "通义千问 32B", node_id: opts?.body?.node_id, mode: "live", model_name: "qwen-32b" };
        }
      })
    );
    await vue.nextTick();
    wizard.fixedState.value = "independent";

    // 1. 手动选择被实时锁定的卡，但未勾选确认 -> 拦截且不发送请求
    wizard.chooseNode("node-locked");
    await vue.nextTick();
    assert.equal(wizard.chosenNodeLocked.value, true, "手动选中的实时加锁节点必须被识别为独占锁定");
    assert.equal(wizard.needsLockedConfirm.value, true);
    await wizard.handleSubmit();
    assert.equal(deployBodies.length, 0, "未勾选独占确认时严禁向后端盲发被锁 node_id");

    // 2. 勾选确认后提交 -> 请求体必须包含 confirm_locked_node: true
    wizard.confirmLockedNode.value = true;
    await wizard.handleSubmit();
    assert.equal(deployBodies.length, 1);
    assert.equal(deployBodies[0].node_id, "node-locked");
    assert.equal(deployBodies[0].confirm_locked_node, true, "确认部署独占卡时必须按契约携带 confirm_locked_node: true");

    // 3. 切回未锁定节点提交 -> 不应携带 confirm_locked_node: true
    wizard.deployResult.value = null;
    await vue.nextTick();
    wizard.fixedState.value = "independent";
    wizard.chooseNode("node-free");
    await vue.nextTick();
    await wizard.handleSubmit();
    assert.equal(deployBodies.length, 2);
    assert.equal(deployBodies[1].node_id, "node-free");
    assert.notEqual(deployBodies[1].confirm_locked_node, true, "普通未锁显卡部署不得误传 confirm_locked_node: true");

    // 4. 收到 409 冲突时刷新容量快照并通知父页刷新节点缓存
    wizard.deployResult.value = null;
    await vue.nextTick();
    wizard.fixedState.value = "independent";
    const beforeRetry = getRetryCount();
    await wizard.handleSubmit();
    assert.ok(getRetryCount() > beforeRetry, "收到 409 冲突后必须刷新显存容量与最新独占锁状态");
    assert.ok(emitCalls.some(([name]) => name === "refresh-nodes"), "收到 409 冲突后必须通知父组件刷新 pool-nodes");
    // 防止未使用的 estimateRef 警告
    assert.ok(estimateRef.value);
  } finally {
    scope.stop();
  }
});

test("S54 P1-15：模型广场打开部署向导时主动刷新 pool-nodes 缓存并响应 refresh-nodes 事件", () => {
  const recipesPage = readSrc("features/recipes/RecipesPage.vue");
  assert.match(recipesPage, /function openDeployWizard|watch\(deployOpen/, "模型广场打开部署向导时应主动刷新在线节点列表");
  assert.match(recipesPage, /@refresh-nodes=/, "模型广场需监听部署向导的 refresh-nodes 事件以同步最新节点独占状态");
});
