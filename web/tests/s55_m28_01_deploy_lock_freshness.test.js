// 第 55 轮 M28-01 回归测试：部署向导 mergeCapacityLock 不得以陈旧显存矩阵快照覆盖较新节点列表中的独占锁变化
import test from "node:test";
import assert from "node:assert/strict";
import * as vue from "vue";
import * as formatUtil from "../src/shared/utils/format.ts";
import * as vramEstimate from "../src/features/recipes/vramEstimate.ts";
import * as nodeSource from "../src/features/recipes/nodeSource.ts";
import { FakeApiError, flushMicrotasks, loadSfcSetup, readSrc } from "./s54-setup.js";

function mountWizard({ nodes, nodesUpdatedAt = 0, initialEstimate = null, initialEstimateUpdatedAt = 0 }) {
  const estimateRef = vue.ref(initialEstimate);
  const estimateUpdatedAtRef = vue.ref(initialEstimateUpdatedAt);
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
    nodesUpdatedAt,
    activeDeployments: [],
    preferredNodeId: ""
  });
  const ui = vue.reactive({ privacyMask: false, notify() {} });

  const wizard = loadSfcSetup(
    "features/recipes/DeployWizardModal.vue",
    ["onlineNodes", "selectedNodeId", "chosenNode", "chosenNodeLocked", "formatNodeOption"],
    {
      vue,
      "vue-router": { useRouter: () => ({ push() {} }) },
      "@/features/accounts/remoteNode": { isDiscoveredCloud: () => false },
      "@/shared/api/client": {
        ApiError: FakeApiError,
        apiFetch: async (url) => {
          if (String(url).startsWith("/api/recipes/fixed-key")) return { enabled: false };
          return {};
        }
      },
      "@/shared/stores/uiStore": { useUiStore: () => ui },
      "@/shared/stores/draftStore": { useDraftStore: () => ({ setRacerDraft() {}, setPlaygroundDraft() {} }) },
      "@/shared/utils/format": formatUtil,
      "../playground/audioCapabilities": { playgroundModality: () => "chat", toCompatibleDraftModality: () => "chat" },
      "./useVramMatrix": {
        useVramMatrix: () => ({
          result: estimateRef,
          updatedAt: estimateUpdatedAtRef,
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
  );
  return { wizard, props, estimateRef, estimateUpdatedAtRef };
}

test("S55 M28-01：节点列表较矩阵快照更新后（外部解锁或新上锁），旧显存矩阵不得覆盖较新 lock_holder", async () => {
  const scope = vue.effectScope();
  try {
    const { wizard, props, estimateRef, estimateUpdatedAtRef } = scope.run(() =>
      mountWizard({
        nodes: [
          { id: "node-a100", name: "主力A100", status: "running", mode: "live", source_type: "colab", gpu_type: "A100-80GB", vram_total_gb: 80, lock_holder: "mcp-old" },
          { id: "node-l4", name: "备用L4", status: "running", mode: "live", source_type: "colab", gpu_type: "L4-24GB", vram_total_gb: 24, lock_holder: "" }
        ],
        nodesUpdatedAt: 1000,
        initialEstimate: null,
        initialEstimateUpdatedAt: 0
      })
    );

    // 1. 显存矩阵于 1500ms 返回，与旧列表一致认为 node-a100 已被锁定
    estimateRef.value = {
      required_vram_gb: 14,
      node_capacities: [
        { node_id: "node-a100", total_vram_gb: 80, occupied_vram_gb: 0, active_deployments: 0, lock_holder: "mcp-old" },
        { node_id: "node-l4", total_vram_gb: 24, occupied_vram_gb: 0, active_deployments: 0, lock_holder: "" }
      ]
    };
    estimateUpdatedAtRef.value = 1500;
    await vue.nextTick();
    await flushMicrotasks();
    assert.equal(wizard.onlineNodes.value.find((n) => n.id === "node-a100")?.lock_holder, "mcp-old");

    // 2. 窗口重聚焦或 nodesQuery.refetch() 于 2000ms 返回最新列表：外部已释放 node-a100 的独占锁
    props.nodes = [
      { id: "node-a100", name: "主力A100", status: "running", mode: "live", source_type: "colab", gpu_type: "A100-80GB", vram_total_gb: 80, lock_holder: "" },
      { id: "node-l4", name: "备用L4", status: "running", mode: "live", source_type: "colab", gpu_type: "L4-24GB", vram_total_gb: 24, lock_holder: "" }
    ];
    props.nodesUpdatedAt = 2000;
    await vue.nextTick();
    assert.equal(
      wizard.onlineNodes.value.find((n) => n.id === "node-a100")?.lock_holder,
      "",
      "节点列表较矩阵快照更新后，外部解锁必须生效，绝不能被旧矩阵中的 lock_holder 锁死"
    );
    assert.doesNotMatch(
      wizard.formatNodeOption(wizard.onlineNodes.value.find((n) => n.id === "node-a100")),
      /\[已独占\]/,
      "已解锁的节点选项不得继续显示 [已独占]"
    );

    // 3. 节点列表继续更新（2500ms）：node-l4 被外部新上锁，旧矩阵仍为空字符串，必须呈现新锁并触发自动预选撤离
    props.nodes = [
      { id: "node-a100", name: "主力A100", status: "running", mode: "live", source_type: "colab", gpu_type: "A100-80GB", vram_total_gb: 80, lock_holder: "" },
      { id: "node-l4", name: "备用L4", status: "running", mode: "live", source_type: "colab", gpu_type: "L4-24GB", vram_total_gb: 24, lock_holder: "mcp-fresh-lock" }
    ];
    props.nodesUpdatedAt = 2500;
    await vue.nextTick();
    assert.equal(
      wizard.onlineNodes.value.find((n) => n.id === "node-l4")?.lock_holder,
      "mcp-fresh-lock",
      "较新节点列表中出现的新独占锁不得被旧矩阵中的空 lock_holder 抹掉"
    );
    assert.equal(wizard.selectedNodeId.value, "node-a100", "原预选卡被最新列表标记独占后应自动改选空闲卡");

    // 4. 若随后矩阵在 3000ms 返回更新快照（不早于节点列表），仍应以最新矩阵为准覆盖旧列表
    estimateRef.value = {
      required_vram_gb: 14,
      node_capacities: [
        { node_id: "node-a100", total_vram_gb: 80, occupied_vram_gb: 0, active_deployments: 0, lock_holder: "mcp-latest-matrix" },
        { node_id: "node-l4", total_vram_gb: 24, occupied_vram_gb: 0, active_deployments: 0, lock_holder: "" }
      ]
    };
    estimateUpdatedAtRef.value = 3000;
    await vue.nextTick();
    assert.equal(wizard.onlineNodes.value.find((n) => n.id === "node-a100")?.lock_holder, "mcp-latest-matrix");
    assert.equal(wizard.onlineNodes.value.find((n) => n.id === "node-l4")?.lock_holder, "");
  } finally {
    scope.stop();
  }
});

test("S55 M28-01：无显式时间戳时亦按快照到达顺序判新旧，且 RecipesPage 透传 nodesUpdatedAt", async () => {
  const scope = vue.effectScope();
  try {
    const { wizard, props, estimateRef } = scope.run(() =>
      mountWizard({
        nodes: [
          { id: "node-1", name: "A100", status: "running", mode: "live", source_type: "colab", gpu_type: "A100-80GB", vram_total_gb: 80, lock_holder: "" }
        ],
        nodesUpdatedAt: 0,
        initialEstimate: {
          required_vram_gb: 12,
          node_capacities: [
            { node_id: "node-1", total_vram_gb: 80, occupied_vram_gb: 0, active_deployments: 0, lock_holder: "mcp-lock" }
          ]
        },
        initialEstimateUpdatedAt: 0
      })
    );
    await vue.nextTick();
    assert.equal(wizard.onlineNodes.value[0].lock_holder, "mcp-lock");

    // 随后节点列表更新解锁（未提供时间戳时依靠单调到达顺序）
    props.nodes = [
      { id: "node-1", name: "A100", status: "running", mode: "live", source_type: "colab", gpu_type: "A100-80GB", vram_total_gb: 80, lock_holder: "" }
    ];
    await vue.nextTick();
    assert.equal(wizard.onlineNodes.value[0].lock_holder, "", "无显式时间戳时，后到达的节点列表快照仍应优先生效");

    // 矩阵再次刷新加锁
    estimateRef.value = {
      required_vram_gb: 12,
      node_capacities: [
        { node_id: "node-1", total_vram_gb: 80, occupied_vram_gb: 0, active_deployments: 0, lock_holder: "mcp-relock" }
      ]
    };
    await vue.nextTick();
    assert.equal(wizard.onlineNodes.value[0].lock_holder, "mcp-relock");

    const vramModSrc = readSrc("features/recipes/useVramMatrix.ts");
    assert.match(vramModSrc, /updatedAt/, "useVramMatrix 必须维护并暴露最新响应完成时间戳 updatedAt");
    const recipesSrc = readSrc("features/recipes/RecipesPage.vue");
    assert.match(recipesSrc, /nodes-updated-at="nodesQuery\.dataUpdatedAt/, "RecipesPage 必须将 nodesQuery.dataUpdatedAt 传给 DeployWizardModal");
  } finally {
    scope.stop();
  }
});
