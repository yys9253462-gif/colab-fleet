// 第 54 轮 P1-47 回归测试：错误翻译保留中文业务警示（如工作台未确认远端退出码）并局部清洗英文尾串，消除死代码
import test from "node:test";
import assert from "node:assert/strict";
import { formatFriendlyError, translateHttpError } from "../src/shared/utils/friendlyErrors.ts";

test("S54 P1-47：工作台 503 超时与断连保留「未确认远端退出码」中文警示且不误译为网关模型推理超时", () => {
  const timeoutDetail =
    "远端节点连接中断或执行超时，命令可能仍在云端运行（命令超过 60 秒未返回，未确认远端退出码：context deadline exceeded）";
  const translatedTimeout = translateHttpError(503, { detail: timeoutDetail });
  assert.match(translatedTimeout, /未确认远端退出码/, "绝不能吞掉「未确认远端退出码」核心警示");
  assert.match(translatedTimeout, /命令超过 60 秒未返回/, "必须保留原有中文业务超时原因");
  assert.doesNotMatch(translatedTimeout, /上游模型推理响应超时|网关与智能体/, "绝不能将工作台命令超时错译为网关模型推理超时");
  assert.doesNotMatch(translatedTimeout, /context deadline exceeded/i, "尾部底层英文原因应局部清洗为中文");

  const resetDetail =
    "远端节点连接中断或执行超时，命令可能仍在云端运行（远端连接中断，未确认远端退出码：read tcp 10.0.0.1:12345->10.0.0.2:443: connection reset by peer）";
  const translatedReset = translateHttpError(503, { detail: resetDetail });
  assert.match(translatedReset, /未确认远端退出码/, "连接重置场景绝不能吞掉「未确认远端退出码」警示");
  assert.match(translatedReset, /远端连接中断/, "必须保留远端连接中断说明");
  assert.doesNotMatch(translatedReset, /read tcp|connection reset/i, "底层 TCP 英文堆栈必须被局部清洗");

  // formatFriendlyError 同样保留中文警示
  const viaFriendly = formatFriendlyError(new Error(timeoutDetail));
  assert.match(viaFriendly, /未确认远端退出码/);
  assert.doesNotMatch(viaFriendly, /context deadline exceeded/i);
});

test("S54 P1-47：context deadline exceeded 与 i/o timeout 不再被 deadline exceeded 死代码遮蔽", () => {
  const ctxTimeout = translateHttpError(503, { detail: "context deadline exceeded" });
  assert.match(ctxTimeout, /与云端实例或上游接口通信超时/, "context deadline exceeded 应命中精确通信超时分支，不再是死代码");
  assert.doesNotMatch(ctxTimeout, /上游模型推理响应超时/);

  const ioTimeout = translateHttpError(503, { detail: "i/o timeout" });
  assert.match(ioTimeout, /与云端实例或上游接口通信超时/, "i/o timeout 应命中精确通信超时分支");

  // 纯数据库裸错与通用推理超时仍保持原有翻译语义
  const dbBusy = translateHttpError(500, { detail: "保存失败: sqlite_busy: database is locked" });
  assert.match(dbBusy, /本地数据库正忙/);

  const llmTimeout = translateHttpError(504, { detail: "upstream model request timed out" });
  assert.match(llmTimeout, /上游模型推理响应超时/);
});
