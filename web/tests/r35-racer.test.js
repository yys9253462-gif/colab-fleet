import test from "node:test";
import assert from "node:assert/strict";
import { section } from "./r33-setup.js";

test("截断的待核对清单不能缩成单一账号与单一原因", () => {
  const {receiptNotice, recheckTarget} = section("RacerTaskList.vue","// 兼容历史任务","const taskCounts",{},"receiptNotice,recheckTarget");
  const warning = {type:"release_unconfirmed",account_id:"example-2",message:"代理连接中断，未收到分配回执"};
  const first = {type:"release_unconfirmed",account_id:"example-1",node_id:"released?"};
  for (const n of [12,60]) {
    const tail = [warning,...Array.from({length:n-1}, () => ({type:"gpu_skipped"}))];
    assert.equal(recheckTarget({logs:tail}),"/gpu-pool");
    assert.match(receiptNotice({logs:tail}),/尚未确认清理/);
    const both = {logs:[first,...tail], completeLogs:true};
    assert.equal(recheckTarget(both),"/gpu-pool");
    assert.match(receiptNotice(both),/尚未确认清理/);
    const all = {logs:tail,completeLogs:true};
    assert.equal(recheckTarget(all),"/gpu-pool?account=example-2");
    assert.match(receiptNotice(all),/代理中断/);
  }
  assert.equal(recheckTarget({logs:[warning]}),"/gpu-pool?account=example-2");
});
