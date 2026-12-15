import assert from "node:assert/strict";
import test from "node:test";
import * as taskStatus from "../src/features/racer/taskStatus.ts";

const task = { id: "r1", mode: "live", status: "running", max_attempts: 0 };
const log = (type, message, account_id, seq) => ({ task_id: "r1", type, message, account_id, seq });
const state = (logs, extra = {}) => taskStatus.racerProgress({ ...task, ...extra, logs });

test("等待日志保留具体原因，续跑后在新一轮恢复竞速", () => {
  const logs = [log("task_suspended", "升级后自动续跑")];
  assert.equal(state(logs, { status: "queued" }).label, "挂起中");
  logs.push(log("task_resumed", "服务重启，自动续跑"));
  for (const label of ["等待可用账号", "等待可用代理", "等待人工处理未定位实例", "等待核对", "等待数据库恢复", "等待重试入池"]) {
    const reason = `第 3 轮 · ${label}，30 秒后自动重试`;
    logs.push(log("round_waiting", reason));
    assert.equal(state(logs).label, label);
    assert.equal(state(logs).reason, reason);
  }
  logs.push(log("probe", "恢复派发"));
  assert.equal(state(logs).label, "");
  assert.equal(state(logs).resumed, true);
});

test("隔离与恢复逐账号核算，单个账号核对不阻断其余账号", () => {
  const logs = [
    log("account_isolated", "账号甲待确认", "a"),
    log("account_isolated", "账号乙待确认", "b"),
    log("account_resumed", "账号甲已恢复", "a"),
    log("probe", "另一出口继续"),
  ];
  assert.equal(state(logs).label, "");
  assert.deepEqual(state(logs).isolated, ["账号乙待确认"]);
  logs.push(log("account_resumed", "账号乙已恢复", "b"));
  assert.deepEqual(state(logs).isolated, []);
});

test("有限轮次、0 CU、已停止和已完成记录不得沿用旧等待状态", () => {
  const logs = [log("round_waiting", "等待核对"), log("account_isolated", "账号甲待确认", "a")];
  for (const extra of [{ max_attempts: 1 }, { zero_cu_t4: true }, { status: "succeeded" },
    { status: "cancelled" }, { status: "cancelled", finished_at: "2026-12-12T11:57:00Z" }]) {
    assert.equal(state(logs, extra).label, "");
    assert.deepEqual(state(logs, extra).isolated, []);
  }
});
