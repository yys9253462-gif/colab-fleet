// 第 54 轮 P2-24 回归测试：在线模型页识别独占锁显卡，不计入空闲卡、显示已独占徽标并隐藏去挑模型按钮
import test from "node:test";
import assert from "node:assert/strict";
import * as vue from "vue";
import * as formatUtil from "../src/shared/utils/format.ts";
import * as nodeSource from "../src/features/recipes/nodeSource.ts";
import { loadSfcSetup, passthroughComponent, readSrc, renderSfcWithSetup } from "./s54-setup.js";

test("S54 P2-24：OnlineNodesBanner 独占锁无部署显卡显示已独占持有人且隐藏去挑模型按钮", async () => {
  const scope = vue.effectScope();
  try {
    const ui = vue.reactive({ privacyMask: false });
    const props = vue.reactive({
      items: [
        {
          node: {
            id: "node-locked",
            name: "A100独占卡",
            mode: "live",
            status: "running",
            source_type: "colab",
            gpu_type: "A100-80GB",
            vram_total_gb: 80,
            vram_used_gb: 2,
            lock_holder: "mcp-agent-9"
          },
          usedGb: 2,
          totalGb: 80,
          tempC: 42,
          busyModels: [],
          remote: undefined
        },
        {
          node: {
            id: "node-free",
            name: "L4空闲卡",
            mode: "live",
            status: "running",
            source_type: "colab",
            gpu_type: "L4-24GB",
            vram_total_gb: 24,
            vram_used_gb: 0,
            lock_holder: ""
          },
          usedGb: 0,
          totalGb: 24,
          tempC: 35,
          busyModels: [],
          remote: undefined
        }
      ],
      nowMs: Date.now(),
      idleCount: 1,
      deploymentsLoading: false,
      pinnedId: "",
      pinnedMode: "live",
      hasPinnedResults: false
    });

    const setup = scope.run(() =>
      loadSfcSetup(
        "features/deployments/OnlineNodesBanner.vue",
        [
          "ui",
          "vramPct",
          "vramTone",
          "toggleFromCard",
          "isSshNode",
          "isExclusivelyLocked",
          "nodeSourceShortLabel",
          "formatSshEndpoint",
          "formatNodeLabel",
          "formatShortTime",
          "missingCloudReadings"
        ],
        {
          vue,
          "@/features/accounts/remoteNode": { missingCloudReadings: () => false },
          "@/shared/utils/format": formatUtil,
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "../recipes/nodeSource": nodeSource
        },
        {
          defineProps: () => props,
          defineEmits: () => () => {}
        }
      )
    );

    const html = await renderSfcWithSetup(
      "features/deployments/OnlineNodesBanner.vue",
      { ...setup, ...props, emit: () => {} },
      props,
      {
        NodeChip: passthroughComponent("NodeChip"),
        NodeExpiryCountdown: passthroughComponent("NodeExpiryCountdown")
      }
    );

    // 独占卡区块与空闲卡区块分别核对
    const cards = html.split('<div class="node-summary nexus-card"').slice(1);
    assert.equal(cards.length, 2, "应渲染两张在线显卡卡片");
    const [lockedCard, freeCard] = cards;

    assert.match(lockedCard, /已独占/, "独占锁无部署显卡必须展示「已独占」状态徽标");
    assert.match(lockedCard, /mcp-agent-9/, "独占锁显卡状态必须展示当前持有人名称");
    assert.doesNotMatch(lockedCard, /空闲待命|空闲常驻/, "独占锁显卡不得展示「空闲待命」或「空闲常驻」");
    assert.doesNotMatch(lockedCard, /去挑模型/, "独占锁显卡必须隐藏「去挑模型 →」引导按钮");

    assert.match(freeCard, /空闲待命/, "普通空闲卡应保持展示「空闲待命」");
    assert.match(freeCard, /去挑模型/, "普通空闲卡应保留「去挑模型 →」入口");
  } finally {
    scope.stop();
  }
});

test("S54 P2-24：DeploymentsPage 的 idleOnlineCount 必须排除独占锁节点", () => {
  const pageSrc = readSrc("features/deployments/DeploymentsPage.vue");
  const idleMatch = pageSrc.match(/const idleOnlineCount = computed\(\(\) =>[\s\S]*?\);/);
  assert.ok(idleMatch, "未找到 idleOnlineCount 计算属性");
  assert.match(idleMatch[0], /isExclusivelyLocked\(item\.node\)/, "idleOnlineCount 必须通过 isExclusivelyLocked 排除独占锁节点");
});
