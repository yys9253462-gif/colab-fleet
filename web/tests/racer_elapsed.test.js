import assert from "node:assert/strict";
import test from "node:test";
import { racerWinDuration } from "../src/features/racer/taskStatus.ts";

const win = {
  status: "succeeded",
  created_at: "2026-12-12T11:56:35Z",
  finished_at: "2026-12-12T12:02:33Z"
};

test("使用任务起止时间，跨轮、跨日和跨时区保留秒数", () => {
  assert.equal(racerWinDuration(win), "5 分 58 秒");
  assert.equal(racerWinDuration({ ...win, status: "won", finished_at: "2026-12-13T00:00:01+08:00" }), "4 小时 3 分 26 秒");
  assert.equal(racerWinDuration({ ...win, status: "completed", finished_at: "2026-12-12T11:56:43Z" }), "8 秒");
  assert.equal(racerWinDuration({ ...win, finished_at: win.created_at }), "不到 1 秒");
});

test("进行中、取消、失败或时间不完整的记录不生成胜出耗时", () => {
  for (const status of ["pending", "queued", "running", "failed", "cancelled", "stopped"]) {
    assert.equal(racerWinDuration({ ...win, status, winner_gpu_type: "T4" }), "");
  }
  for (const finished_at of [undefined, "", "bad time", "2026-12-11T11:57:00Z"]) {
    assert.equal(racerWinDuration({ ...win, finished_at }), "");
  }
  assert.equal(racerWinDuration({ ...win, created_at: "" }), "");
});
