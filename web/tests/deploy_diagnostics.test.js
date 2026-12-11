import assert from "node:assert/strict";
import test from "node:test";
import { classifyLogLineTone, diagnoseDeploymentLogs } from "../src/features/recipes/deployDiagnostics.ts";

const packages = ["- torch==2.11.0+cu130", "+ torch==2.11.0+cu132", "+ z3-solver==4.15.4.0"];

test("进程退出但只有安装清单时不展示命中日志", () => {
  const diagnosis = diagnoseDeploymentLogs(packages, "failed");
  assert.equal(diagnosis.code, "generic_fail");
  assert.equal(diagnosis.matchedLine, "");
  assert.equal(diagnoseDeploymentLogs(packages, "starting"), null);
  assert.equal(diagnoseDeploymentLogs(["INFO error rate: 0"], "failed").matchedLine, "");
});

test("依赖包名和来源地址中的错误字样不能触发诊断或标红", () => {
  for (const line of [
    "+ pip-error-handler==1.0",
    "- oomkilled==1.2.3",
    "+ adapter==2.0 (from https://example.invalid/releases/ModuleNotFoundError.whl)"
  ]) {
    assert.equal(diagnoseDeploymentLogs([line], "failed").matchedLine, "", line);
    assert.equal(diagnoseDeploymentLogs([line], "starting"), null, line);
    assert.equal(classifyLogLineTone(line), "text-slate-300", line);
  }
});

test("保留真实通用异常和具体故障，即使后面还有依赖变动行", () => {
  for (const [line, code] of [
    ["RuntimeError: worker startup aborted", "generic_fail"],
    ["ERROR 12-11 worker bootstrap aborted", "generic_fail"],
    ["ModuleNotFoundError: No module named 'torch'", "dep_missing"],
    ["torch.OutOfMemoryError: CUDA out of memory", "oom"]
  ]) {
    const diagnosis = diagnoseDeploymentLogs([line, "+ pip-error-handler==1.0"], "failed");
    assert.equal(diagnosis.code, code);
    assert.equal(diagnosis.matchedLine, line);
    assert.equal(classifyLogLineTone(line), "text-rose-300");
  }
});

test("Python 调用栈里的文件名不能覆盖抛出的异常", () => {
  const failure = "ValueError: invalid parameter";
  const diagnosis = diagnoseDeploymentLogs([
    "Traceback (most recent call last):",
    '  File "/app/transformers/multimodal.py", line 15, in parse_param',
    "    raise ValueError(message)",
    failure
  ], "failed");
  assert.equal(diagnosis.code, "generic_fail");
  assert.equal(diagnosis.matchedLine, failure);
});

test("架构自检成功、GPU 能力与可恢复的启动提示不构成失败", () => {
  for (const line of [
    "[自检通过] 当前 vLLM 已原生支持架构：Qwen4MoeForConditionalGeneration",
    "INFO GPU compute capability: 12.0",
    "Collecting pip-error-handler==1.0",
    "[自检警告] 拉取 config.json 遇网络或权限波动，不阻塞启动：ReadTimeoutError"
  ]) {
    assert.equal(diagnoseDeploymentLogs([line], "starting"), null, line);
    assert.equal(diagnoseDeploymentLogs([line], "failed").matchedLine, "", line);
  }
});

test("真实处理器方法缺失或架构不受支持保留原报错", () => {
  for (const [line, code] of [
    ["AttributeError: 'Qwen4VLProcessor' object has no attribute '_get_num_multimodal_tokens'", "multimodal_arch_compat"],
    ["ValueError: Model architectures ['Qwen4MoeForConditionalGeneration'] are not supported", "multimodal_arch_compat"],
    ["RuntimeError: Unsupported GPU compute capability 7.5", "cuda_arch"]
  ]) {
    const diagnosis = diagnoseDeploymentLogs([line], "failed");
    assert.equal(diagnosis.code, code);
    assert.equal(diagnosis.matchedLine, line);
  }
});
