// 第 55 轮 X1-03 回归测试：移除 taskStatus.ts 与单测中后端 RacerTaskOut 永不返回的幻影字段 unconfirmed_count
import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import * as taskStatus from "../src/features/racer/taskStatus.ts";
import { readSrc } from "./s54-setup.js";

test("S55 X1-03：taskStatus.ts 与 s54_p1_46_stop_recheck.test.js 不得残留后端未实现的幻影字段 unconfirmed_count", () => {
  const src = readSrc("features/racer/taskStatus.ts");
  assert.doesNotMatch(src, /unconfirmed_count/, "taskStatus.ts 不得残留后端 RacerTaskOut 未实现的 unconfirmed_count 字段");

  const s54TestSrc = readFileSync(new URL("./s54_p1_46_stop_recheck.test.js", import.meta.url), "utf8");
  assert.doesNotMatch(s54TestSrc, /unconfirmed_count:\s*\d+/, "单测不得针对后端绝不返回的幻影字段 unconfirmed_count 编写正向断言");

  // 即使对象混入未知多余字段 unconfirmed_count，干净停止且无未确认释放日志的任务也不应被误判为待核对
  const cleanStopped = {
    id: "t-clean-x103",
    status: "cancelled",
    finished_at: "2026-12-16T08:21:00Z",
    max_attempts: 0,
    zero_cu_t4: false,
    logs: [
      {
        task_id: "t-clean-x103",
        event_source: "s1",
        seq: 1,
        timestamp: "2026-12-16T08:21:00Z",
        type: "task_cancelled",
        message: "抢卡任务「干净停止」已停止。"
      }
    ],
    unconfirmed_count: 3
  };
  assert.equal(
    taskStatus.racerProgress(cleanStopped).hasUnconfirmedRelease,
    false,
    "hasUnconfirmedRelease 必须仅依据真实事件与终态日志判定，不受未落地幻影字段干扰"
  );

  // 真实事件 release_unconfirmed 与停机未确认终态总结日志仍可准确触发待核对
  const realUnconfirmedByLog = {
    ...cleanStopped,
    id: "t-real-log-x103",
    logs: [
      {
        task_id: "t-real-log-x103",
        event_source: "s1",
        seq: 1,
        timestamp: "2026-12-16T08:22:00Z",
        type: "task_cancelled",
        message: "抢卡任务已停止。仍有 1 个账号的回执自动核对未能确认，请查看账号和显卡池。"
      }
    ]
  };
  assert.equal(taskStatus.racerProgress(realUnconfirmedByLog).hasUnconfirmedRelease, true);
});
