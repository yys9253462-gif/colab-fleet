// 第 55 轮 M28-02 回归测试：自动预选卡遭遇 409 独占锁冲突后异步撤离换卡/置空时，必须转为明确吐司通知而不得静默丢失错误
import test from "node:test";
import assert from "node:assert/strict";
import * as vue from "vue";
import * as formatUtil from "../src/shared/utils/format.ts";
import * as vramEstimate from "../src/features/recipes/vramEstimate.ts";
import * as nodeSource from "../src/features/recipes/nodeSource.ts";
import { FakeApiError, flushMicrotasks, loadSfcSetup } from "./s54-setup.js";

function mountWizard({ nodes, initialEstimate, deployErr }) {
  const estimateRef = vue.ref(initialEstimate);
  const estimateUpdatedAtRef = vue.ref(1000);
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
    nodesUpdatedAt: 500,
    activeDeployments: [],
    preferredNodeId: ""
  });
  const notices = [];
  const ui = vue.reactive({
    privacyMask: false,
    notify(type, title, detail) {
      notices.push({ type, title, detail });
    }
  });

  const wizard = loadSfcSetup(
    "features/recipes/DeployWizardModal.vue",
    ["onlineNodes", "selectedNodeId", "chosenNode", "fixedState", "deployError", "chooseNode", "handleSubmit"],
    {
      vue,
      "vue-router": { useRouter: () => ({ push() {} }) },
      "@/features/accounts/remoteNode": { isDiscoveredCloud: () => false },
      "@/shared/api/client": {
        ApiError: FakeApiError,
        apiFetch: async (url) => {
          if (String(url).startsWith("/api/recipes/fixed-key")) return { enabled: false };
          throw deployErr;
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
  return { wizard, props, estimateRef, estimateUpdatedAtRef, notices };
}

test("S55 M28-02：自动预选卡 409 冲突后异步改选其他空闲卡，不得静默吞掉 deployError 必须发吐司提示", async () => {
  const scope = vue.effectScope();
  try {
    const { wizard, estimateRef, estimateUpdatedAtRef, notices } = scope.run(() =>
      mountWizard({
        nodes: [
          { id: "node-a100", name: "主力A100", status: "running", mode: "live", source_type: "colab", gpu_type: "A100-80GB", vram_total_gb: 80, lock_holder: "" },
          { id: "node-l4", name: "空闲L4", status: "running", mode: "live", source_type: "colab", gpu_type: "L4-24GB", vram_total_gb: 24, lock_holder: "" }
        ],
        initialEstimate: null,
        deployErr: new FakeApiError(409, "目标显卡已被智能体独占锁定")
      })
    );
    estimateRef.value = {
      required_vram_gb: 14,
      node_capacities: [
        { node_id: "node-a100", total_vram_gb: 80, occupied_vram_gb: 0, active_deployments: 0, lock_holder: "" },
        { node_id: "node-l4", total_vram_gb: 24, occupied_vram_gb: 0, active_deployments: 0, lock_holder: "" }
      ]
    };
    estimateUpdatedAtRef.value = 1000;
    await vue.nextTick();
    await flushMicrotasks();
    assert.equal(wizard.selectedNodeId.value, "node-a100", "应自动预选主力 A100");
    wizard.fixedState.value = "independent";

    // 提交遭遇 409 冲突
    await wizard.handleSubmit();
    assert.match(wizard.deployError.value, /独占锁定/, "提交 409 后应先写入 deployError");
    assert.equal(notices.length, 0);

    // 约 100ms 后新矩阵返回：node-a100 已带上 lock_holder，触发自动撤离换卡至 node-l4
    estimateRef.value = {
      required_vram_gb: 14,
      node_capacities: [
        { node_id: "node-a100", total_vram_gb: 80, occupied_vram_gb: 0, active_deployments: 0, lock_holder: "mcp-agent-9" },
        { node_id: "node-l4", total_vram_gb: 24, occupied_vram_gb: 0, active_deployments: 0, lock_holder: "" }
      ]
    };
    estimateUpdatedAtRef.value = 2000;
    await vue.nextTick();

    assert.equal(wizard.selectedNodeId.value, "node-l4", "应自动改选空闲 L4");
    assert.equal(notices.length, 1, "异步撤离换卡清空 deployError 前必须弹出吐司通知，严禁静默丢失 409 报错");
    assert.match(notices[0].title, /独占|已自动/, "吐司标题应说明原预选显卡已被独占并已自动撤离");
    assert.match(notices[0].detail || "", /目标显卡已被智能体独占锁定/, "吐司详情应保留原始 409 错误原因");
  } finally {
    scope.stop();
  }
});

test("S55 M28-02：自动预选卡 409 冲突后全部显卡均被锁导致置空时，同样必须转为吐司通知且不误弹常规场景", async () => {
  const scope = vue.effectScope();
  try {
    const { wizard, estimateRef, estimateUpdatedAtRef, notices } = scope.run(() =>
      mountWizard({
        nodes: [
          { id: "node-a100", name: "主力A100", status: "running", mode: "live", source_type: "colab", gpu_type: "A100-80GB", vram_total_gb: 80, lock_holder: "" }
        ],
        initialEstimate: null,
        deployErr: new FakeApiError(409, "显卡正在执行其他独占作业")
      })
    );
    estimateRef.value = {
      required_vram_gb: 14,
      node_capacities: [
        { node_id: "node-a100", total_vram_gb: 80, occupied_vram_gb: 0, active_deployments: 0, lock_holder: "" }
      ]
    };
    estimateUpdatedAtRef.value = 1000;
    await vue.nextTick();
    await flushMicrotasks();
    assert.equal(wizard.selectedNodeId.value, "node-a100");
    wizard.fixedState.value = "independent";

    await wizard.handleSubmit();
    assert.match(wizard.deployError.value, /独占作业/);

    estimateRef.value = {
      required_vram_gb: 14,
      node_capacities: [
        { node_id: "node-a100", total_vram_gb: 80, occupied_vram_gb: 0, active_deployments: 0, lock_holder: "mcp-agent-busy" }
      ]
    };
    estimateUpdatedAtRef.value = 2000;
    await vue.nextTick();

    assert.equal(wizard.selectedNodeId.value, "", "无其他空闲卡时自动预选应置空");
    assert.equal(notices.length, 1, "异步置空预选卡时不得静默丢失 409 报错");
    assert.equal(notices[0].type, "error");
    assert.match(notices[0].title, /独占/, "吐司标题应明确提示原预选显卡已被独占");
    assert.match(notices[0].detail || "", /显卡正在执行其他独占作业/);
  } finally {
    scope.stop();
  }
});
