// 第 54 轮 S53-P2-70 回归测试：停止核清总结结论消除截断误报，且三次核清的代理中断不误标「等待核对」
import test from "node:test";
import assert from "node:assert/strict";
import * as vue from "vue";
import * as formatUtil from "../src/shared/utils/format.ts";
import * as taskStatus from "../src/features/racer/taskStatus.ts";
import { loadSfcSetup, passthroughComponent, readSrc, renderSfcWithSetup } from "./s54-setup.js";

test("S54 S53-P2-70：12 条截断下 task_cancelled 宣告已自动核对全部待核对回执时消除误报警告", async () => {
  const truncatedClearedTask = {
    id: "t-trunc-cleared",
    name: "截断后已自动核清任务",
    status: "cancelled",
    created_at: "2026-12-16T09:00:00Z",
    finished_at: "2026-12-16T09:05:00Z",
    max_attempts: 0,
    zero_cu_t4: false,
    truncated: true,
    logs: [
      {
        task_id: "t-trunc-cleared",
        event_source: "s1",
        seq: 10,
        timestamp: "2026-12-16T09:01:00Z",
        type: "release_unconfirmed",
        account_id: "acc-1",
        message: "账号「测试一」：回执未确认"
      },
      ...Array.from({ length: 10 }, (_, idx) => ({
        task_id: "t-trunc-cleared",
        event_source: "s1",
        seq: 11 + idx,
        timestamp: `2026-12-16T09:02:${String(idx).padStart(2, "0")}Z`,
        type: "gpu_no_capacity",
        message: "暂无库存"
      })),
      {
        task_id: "t-trunc-cleared",
        event_source: "s1",
        seq: 30,
        timestamp: "2026-12-16T09:05:00Z",
        type: "task_cancelled",
        message: "抢卡任务「截断后已自动核清任务」已停止。已自动核对全部待核对回执，没有新增计费。"
      }
    ]
  };

  assert.equal(
    taskStatus.unresolvedReleaseUnconfirmed(truncatedClearedTask).length,
    0,
    "更晚的 task_cancelled 已声明自动核对全部待核对回执时，不得再保留先前的待核对告警"
  );
  assert.equal(taskStatus.racerProgress(truncatedClearedTask).hasUnconfirmedRelease, false);
});

test("S54 S53-P2-70：三次核对干净的代理中断不误标为「等待核对」，仅标为后台复查中", async () => {
  const activeTask = {
    id: "t-proxy-clean-3x",
    name: "不限轮抢卡",
    status: "running",
    created_at: "2026-12-16T10:00:00Z",
    max_attempts: 0,
    zero_cu_t4: false,
    gpu_priority: ["A100-80GB"],
    logs: [
      {
        task_id: "t-proxy-clean-3x",
        event_source: "s1",
        seq: 5,
        timestamp: "2026-12-16T10:01:00Z",
        type: "account_isolated",
        account_id: "acc-proxy",
        message: "账号「主力甲」代理中断，已连续三次核对未见新增实例或计费，后台再复查一轮后自动恢复。"
      }
    ]
  };

  const progress = taskStatus.racerProgress(activeTask);
  assert.deepEqual(progress.isolated, [], "三次核对干净后的代理中断不算待核对，不得计入 isolated");
  assert.equal(progress.rechecking?.length, 1, "三次核对干净后的代理中断应单独计入 rechecking（后台复查中）");
  assert.match(progress.rechecking[0], /连续三次核对未见新增实例或计费/);

  // 若同时存在真正待核对账号，则分别归类
  const mixedTask = {
    ...activeTask,
    id: "t-mixed",
    logs: [
      ...activeTask.logs.map((entry) => ({ ...entry, task_id: "t-mixed" })),
      {
        task_id: "t-mixed",
        event_source: "s1",
        seq: 6,
        timestamp: "2026-12-16T10:01:05Z",
        type: "account_isolated",
        account_id: "acc-real",
        message: "账号「主力乙」释放未确认，等待核对。"
      }
    ]
  };
  const mixedProgress = taskStatus.racerProgress(mixedTask);
  assert.equal(mixedProgress.isolated.length, 1, "真正待核对账号应保留在 isolated");
  assert.equal(mixedProgress.rechecking?.length, 1, "三次核清后台复查账号应归入 rechecking");

  // 验证 RacerTaskList 渲染文案不把三次核清标为「等待核对」
  const scope = vue.effectScope();
  try {
    const props = vue.reactive({
      tasks: [{ ...activeTask, progress }],
      winDurations: new Map(),
      selectedTaskId: null,
      loading: false,
      clearing: false,
      stopping: false,
      retryingTaskIds: new Set(),
      retryBlockReasons: {},
      deletingTaskId: null,
      privacyTargets: []
    });
    const ui = vue.reactive({ privacyMask: false });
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
          "@/shared/stores/uiStore": { useUiStore: () => ui },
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
    const html = await renderSfcWithSetup(
      "features/racer/RacerTaskList.vue",
      { ...listSetup, ...props, emit: () => {} },
      props,
      {
        EmptyState: passthroughComponent("EmptyState"),
        StatusBadge: passthroughComponent("StatusBadge"),
        RouterLink: passthroughComponent("RouterLink")
      }
    );
    assert.doesNotMatch(html, /等待核对\s*·/, "三次核清后台复查不得渲染为「等待核对 ·」");
    assert.match(html, /后台复查中\s*·/, "三次核清后台复查应展示「后台复查中 ·」");
  } finally {
    scope.stop();
  }

  // 检查 RacerPage 总览摘要区分 isolated 与 rechecking
  const racerPage = readSrc("features/racer/RacerPage.vue");
  assert.match(racerPage, /rechecking/, "RacerPage 总览摘要需单独展示后台复查中计数，不与等待核对混为一谈");
});
