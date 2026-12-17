// 第 54 轮 P2-77 回归测试：重启补查 review_alert 纳入日志待核对筛选、任务卡片横幅，以及显卡池告警账号归属与来源文案
import test from "node:test";
import assert from "node:assert/strict";
import * as vue from "vue";
import * as formatUtil from "../src/shared/utils/format.ts";
import * as taskStatus from "../src/features/racer/taskStatus.ts";
import { loadSfcSetup, makeFakeMutation, passthroughComponent, renderSfcWithSetup } from "./s54-setup.js";

test("S54 P2-77：RacerLogTerminal 将 review_alert 纳入「待核对」筛选分类", () => {
  const scope = vue.effectScope();
  try {
    const props = vue.reactive({
      mode: "live",
      taskId: "t-win-restart",
      winDurations: new Map(),
      seedLogs: [
        {
          task_id: "t-win-restart",
          seq: 10,
          timestamp: "2026-12-16T11:00:00Z",
          type: "review_alert",
          account_id: "acc-9",
          message: "重启后仍有 1 个账号的创建请求无法确认是否建出实例，可能仍在计费。"
        }
      ],
      privacyTargets: []
    });
    const terminal = scope.run(() =>
      loadSfcSetup(
        "features/racer/RacerLogTerminal.vue",
        ["outcomes", "outcomeFilter", "visibleLines", "toggleOutcome", "outcomeOf"],
        {
          vue,
          "@/shared/api/client": { getStoredToken: () => "tok", handleUnauthorizedResponse: () => {} },
          "@/shared/api/useEventStream": {
            useEventStream: () => ({
              status: vue.ref("open"),
              retryCount: vue.ref(0),
              maxRetries: 5,
              reconnect: async () => {},
              disconnect: () => {}
            })
          },
          "@/shared/stores/uiStore": { useUiStore: () => vue.reactive({ privacyMask: false }) },
          "@/shared/utils/format": formatUtil
        },
        {
          defineProps: () => props,
          defineEmits: () => () => {},
          window: { setInterval: () => 1, clearInterval: () => {} }
        }
      )
    );

    assert.equal(terminal.outcomes.value.pending, 1, "review_alert 必须计入「待核对」筛选计数");
    terminal.toggleOutcome("pending");
    assert.equal(terminal.visibleLines.value.length, 1, "切到「待核对」筛选后必须显示 review_alert 日志");
    assert.equal(terminal.visibleLines.value[0].type, "review_alert");
  } finally {
    scope.stop();
  }
});

test("S54 P2-77：RacerTaskList 对含 review_alert 的已结束胜出任务展示待核对横幅与显卡池入口", async () => {
  const wonWithReviewAlert = {
    id: "t-win-alert",
    name: "胜出但重启补查未定位",
    status: "succeeded",
    created_at: "2026-12-16T11:00:00Z",
    finished_at: "2026-12-16T11:02:00Z",
    winner_gpu_type: "A100-80GB",
    winner_vram_gb: 80,
    winner_node_id: "node-win",
    max_attempts: 0,
    zero_cu_t4: false,
    logs: [
      {
        task_id: "t-win-alert",
        seq: 1,
        timestamp: "2026-12-16T11:02:00Z",
        type: "review_alert",
        account_id: "acc-peer-1",
        message: "抢卡任务在胜卡入池后、补查其他创建请求前中断。重启后仍有 1 个账号的创建请求无法确认是否建出实例。"
      }
    ]
  };

  const scope = vue.effectScope();
  try {
    const props = vue.reactive({
      tasks: [{ ...wonWithReviewAlert, progress: taskStatus.racerProgress(wonWithReviewAlert) }],
      winDurations: new Map([["t-win-alert", "2 分 0 秒"]]),
      selectedTaskId: null,
      loading: false,
      clearing: false,
      stopping: false,
      retryingTaskIds: new Set(),
      retryBlockReasons: {},
      deletingTaskId: null,
      privacyTargets: []
    });
    const listSetup = scope.run(() =>
      loadSfcSetup(
        "features/racer/RacerTaskList.vue",
        [
          "unconfirmedTasks",
          "taskStatusMeta",
          "receiptNotice",
          "recheckTarget",
          "visibleTasks",
          "filteredTasks",
          "taskCounts",
          "finishedCount",
          "statusFilter",
          "expandedAll",
          "hiddenCount",
          "COLLAPSED_LIMIT",
          "taskRounds",
          "maskTaskText",
          "isActiveRacerTask",
          "isDrainingRacerTask",
          "isWonTask",
          "formatDateTime",
          "formatShortTime",
          "ui"
        ],
        {
          vue,
          "@/shared/stores/uiStore": { useUiStore: () => vue.reactive({ privacyMask: false }) },
          "@/shared/utils/format": formatUtil,
          "./taskStatus": taskStatus
        },
        {
          withDefaults: (d) => d,
          defineProps: () => props,
          defineEmits: () => () => {}
        }
      )
    );

    assert.equal(listSetup.recheckTarget(props.tasks[0]), "/gpu-pool?account=acc-peer-1", "单账号 review_alert 应定向跳转对应账号显卡池");
    const html = await renderSfcWithSetup(
      "features/racer/RacerTaskList.vue",
      { ...listSetup, ...props, emit: () => {} },
      props,
      {
        EmptyState: passthroughComponent("EmptyState"),
        StatusBadge: passthroughComponent("StatusBadge"),
        RouterLink: vue.defineComponent({
          props: ["to"],
          setup(p, { slots }) {
            return () => vue.h("a", { href: p.to }, slots.default?.());
          }
        })
      }
    );
    assert.match(html, /前往显卡池核对/, "含 review_alert 的胜出任务卡片必须展示待核对横幅和显卡池入口");
    assert.match(html, /href="\/gpu-pool\?account=acc-peer-1"/, "跳转链接必须附带未定位账号过滤参数");
  } finally {
    scope.stop();
  }
});

test("S54 P2-77：InventoryWarning 区分重启补查来源并展示脱敏可控的账号归属与线索说明", async () => {
  const scope = vue.effectScope();
  try {
    const ui = vue.reactive({ privacyMask: false });
    const props = vue.reactive({
      accounts: [{ id: "acc-peer-1", alias: "瑞典主号甲", inventory_warning: "" }],
      winners: [
        {
          notice_id: "aud-recheck-1",
          endpoint: "未定位的 A100 创建请求",
          endpoint_is_label: true,
          account_id: "acc-peer-1",
          account_alias: "瑞典主号甲",
          source_type: "restart_peer_recheck",
          phase: "restart_peer_recheck",
          created_at: "2026-12-16T11:05:00Z"
        }
      ]
    });
    const setup = scope.run(() =>
      loadSfcSetup(
        "features/accounts/InventoryWarning.vue",
        ["ui", "pending", "acknowledge"],
        {
          vue,
          "@tanstack/vue-query": {
            useMutation: makeFakeMutation(),
            useQueryClient: () => ({ invalidateQueries() {} })
          },
          "@/shared/api/client": { apiFetch: async () => ({}) },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil
        },
        {
          defineProps: () => props
        }
      )
    );

    const htmlNormal = await renderSfcWithSetup("features/accounts/InventoryWarning.vue", { ...setup, ...props, ...formatUtil }, props);
    assert.match(htmlNormal, /瑞典主号甲/, "必须展示待核对告警所属账号别名");
    assert.match(htmlNormal, /未定位的 A100 创建请求/, "空端点重启补查应展示线索说明而非空白端点");
    assert.doesNotMatch(htmlNormal, /以下胜卡未完成登记/, "重启补查同行创建请求告警不得误标为「以下胜卡未完成登记」");
    assert.match(htmlNormal, /重启补查/, "应清晰标明来源于重启补查核对");

    // 隐私模式开启时账号别名必须脱敏
    ui.privacyMask = true;
    const htmlPrivate = await renderSfcWithSetup("features/accounts/InventoryWarning.vue", { ...setup, ...props, ...formatUtil }, props);
    assert.doesNotMatch(htmlPrivate, /瑞典主号甲/, "隐私模式必须对账号别名打码");
    assert.match(htmlPrivate, /\*\*\*\*/, "隐私模式应显示脱敏占位");
  } finally {
    scope.stop();
  }
});
