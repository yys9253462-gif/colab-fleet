// 第 54 轮 P1-46 回归测试：停机自动核对失败无 release_unconfirmed 时展示待核对横幅，且徽章不被「已停止」覆盖
import test from "node:test";
import assert from "node:assert/strict";
import * as vue from "vue";
import * as formatUtil from "../src/shared/utils/format.ts";
import * as taskStatus from "../src/features/racer/taskStatus.ts";
import { loadSfcSetup, passthroughComponent, renderSfcWithSetup } from "./s54-setup.js";

test("S54 P1-46：无 release_unconfirmed 的停机核对失败任务必显待核对横幅且徽章不被已停止覆盖", async () => {
  const stopFailedNoEventTask = {
    id: "t-stop-unconfirmed-no-evt",
    name: "不限轮抢卡-代理中断停机核对失败",
    status: "cancelled",
    created_at: "2026-12-16T08:00:00Z",
    finished_at: "2026-12-16T08:05:00Z",
    max_attempts: 0,
    zero_cu_t4: false,
    gpu_priority: ["A100-80GB"],
    logs: [
      {
        task_id: "t-stop-unconfirmed-no-evt",
        event_source: "s1",
        seq: 1,
        timestamp: "2026-12-16T08:01:00Z",
        type: "account_isolated",
        account_id: "acc-1",
        message: "账号「测试甲」代理中断，已连续三次核对未见新增实例或计费，后台再复查一轮后自动恢复。"
      },
      {
        task_id: "t-stop-unconfirmed-no-evt",
        event_source: "s1",
        seq: 2,
        timestamp: "2026-12-16T08:05:00Z",
        type: "task_cancelled",
        message: "抢卡任务「不限轮抢卡-代理中断停机核对失败」已停止。仍有 1 个账号的回执自动核对未能确认，请查看账号和显卡池。"
      }
    ]
  };

  const stopFailedWithEventTask = {
    id: "t-stop-with-evt",
    name: "已停止且有未确认释放事件",
    status: "cancelled",
    created_at: "2026-12-16T08:10:00Z",
    finished_at: "2026-12-16T08:12:00Z",
    max_attempts: 0,
    zero_cu_t4: false,
    gpu_priority: ["L4-24GB"],
    logs: [
      {
        task_id: "t-stop-with-evt",
        event_source: "s1",
        seq: 1,
        timestamp: "2026-12-16T08:11:00Z",
        type: "release_unconfirmed",
        account_id: "acc-2",
        message: "账号「测试乙」：未能确认实例释放"
      },
      {
        task_id: "t-stop-with-evt",
        event_source: "s1",
        seq: 2,
        timestamp: "2026-12-16T08:12:00Z",
        type: "task_cancelled",
        message: "抢卡任务「已停止且有未确认释放事件」已停止。仍有 1 个账号的回执自动核对未能确认，请查看账号和显卡池。"
      }
    ]
  };

  const cleanStoppedTask = {
    id: "t-stop-clean",
    name: "干净停止的任务",
    status: "cancelled",
    created_at: "2026-12-16T08:20:00Z",
    finished_at: "2026-12-16T08:21:00Z",
    max_attempts: 0,
    zero_cu_t4: false,
    gpu_priority: ["L4-24GB"],
    logs: [
      {
        task_id: "t-stop-clean",
        event_source: "s1",
        seq: 1,
        timestamp: "2026-12-16T08:21:00Z",
        type: "task_cancelled",
        message: "抢卡任务「干净停止的任务」已停止。"
      }
    ]
  };

  assert.ok(
    taskStatus.unresolvedReleaseUnconfirmed(stopFailedNoEventTask).length > 0,
    "停机日志含「回执自动核对未能确认」时，即使零 release_unconfirmed 事件也必须识别为待核对"
  );
  assert.equal(taskStatus.racerProgress(stopFailedNoEventTask).hasUnconfirmedRelease, true);
  assert.equal(taskStatus.racerProgress(cleanStoppedTask).hasUnconfirmedRelease, false);

  const scope = vue.effectScope();
  try {
    const tasksWithProgress = [stopFailedNoEventTask, stopFailedWithEventTask, cleanStoppedTask].map((t) => ({
      ...t,
      progress: taskStatus.racerProgress(t)
    }));
    const props = vue.reactive({
      tasks: tasksWithProgress,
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

    assert.equal(listSetup.unconfirmedTasks.value.has(stopFailedNoEventTask.id), true);
    const metaNoEvt = listSetup.taskStatusMeta(tasksWithProgress[0]);
    assert.equal(metaNoEvt.label, "待核对云端实例", "停机核对失败的已停止任务徽章不得被中性灰「已停止」覆盖");
    assert.equal(metaNoEvt.tone, "warning");
    assert.equal(metaNoEvt.barClass, "bg-amber-500");

    const metaWithEvt = listSetup.taskStatusMeta(tasksWithProgress[1]);
    assert.equal(metaWithEvt.label, "待核对云端实例", "含未确认释放事件的已停止任务徽章必须展示「待核对云端实例」");
    assert.equal(metaWithEvt.tone, "warning");

    const metaClean = listSetup.taskStatusMeta(tasksWithProgress[2]);
    assert.equal(metaClean.label, "已停止", "干净停止任务仍应展示中性灰「已停止」");
    assert.equal(metaClean.tone, "neutral");

    const html = await renderSfcWithSetup(
      "features/racer/RacerTaskList.vue",
      { ...listSetup, ...props, emit: () => {} },
      props,
      {
        EmptyState: passthroughComponent("EmptyState"),
        StatusBadge: vue.defineComponent({
          props: ["label", "tone"],
          render() {
            return vue.h("span", { class: "badge", "data-tone": this.tone }, this.label);
          }
        }),
        RouterLink: vue.defineComponent({
          props: ["to"],
          setup(p, { slots }) {
            return () => vue.h("a", { href: p.to }, slots.default?.());
          }
        })
      }
    );
    assert.match(html, /前往显卡池核对/, "停机核对失败任务必须渲染橙色待核对横幅与显卡池跳转入口");
  } finally {
    scope.stop();
  }
});
