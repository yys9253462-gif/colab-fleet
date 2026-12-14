import assert from "node:assert/strict";
import test from "node:test";
import { readFileSync } from "node:fs";
const page = readFileSync(new URL("../src/features/accounts/GpuPoolPage.vue", import.meta.url), "utf8");

test("普通停止必须保留训练和独占锁校验，强制释放需独立确认", async () => {
  const stop = page.slice(page.indexOf("const stopNodeMutation"), page.indexOf("const keepAliveMutation"));
  assert.ok(!stop.includes('force: true, reason: "用户主动一键停机结算"'),"普通停止不应发送强制标志");
  const { stopPayload, stopConflict } = await import("../src/features/accounts/stopPolicy.ts");
  assert.equal(stopPayload("normal").force, false);
  assert.equal(stopPayload("normal").enforce_double_check,true);
  assert.equal(stopPayload("confirmed-force").force,true);
  assert.equal(stopPayload("confirmed-force").enforce_double_check,true);
  assert.equal(stopConflict(409, "节点当前正在执行模型训练任务，请先停止训练任务后再操作，或显式强制释放"),"training");
  assert.equal(stopConflict(409, "节点当前被「示例」独占锁定，请先解锁或传入 force=true 强制释放"),"locked");
  assert.equal(stopConflict(409,"节点状态已变更"),null);
  assert.equal(stopConflict(502,"正在执行模型训练任务"),null);
  assert.match(stop, /stopPayload\(/);
  assert.match(page, /require-check-text="[^"]*训练/);
  assert.match(page, /confirm-label="强制[^"]*"/);
});
