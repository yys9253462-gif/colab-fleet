import assert from "node:assert/strict";
import test from "node:test";
import { classifyLogLineTone, diagnoseDeploymentLogs } from "../src/features/recipes/deployDiagnostics.ts";
import { resolveDeployMilestoneIndex } from "../src/features/recipes/deployProgress.ts";

const packages = ["- torch==2.11.0+cu130", "+ torch==2.11.0+cu132", "+ z3-solver==4.15.4.0"];
const tokenizerRoot = "Value error, Couldn't instantiate the backend tokenizer from one of:";
const conversionHint = "You need to have sentencepiece or tiktoken installed to convert a slow tokenizer to a fast one.";
const validationWrapper = "pydantic_core._pydantic_core.ValidationError: 1 validation error for VllmConfig";

test("分词器初始化失败优先显示内层原因，不能把通用转换提示误报为缺包", () => {
  const lines = [
    "[自检通过] 当前 vLLM 已原生支持架构：Qwen4MoeForConditionalGeneration",
    validationWrapper, tokenizerRoot,
    "(1) a tokenizers library serialization file,",
    "(2) a slow tokenizer instance to convert or",
    "(3) an equivalent slow tokenizer class to instantiate and convert.",
    conversionHint + " [type=value_error, input_value=private_detail]",
    "RuntimeError: Engine core initialization failed"
  ];
  const d = diagnoseDeploymentLogs(lines, "failed");
  assert.equal(d.code, "tokenizer");
  assert.match(d.title, /分词器/);
  assert.match(d.matchedLine, /instantiate the backend tokenizer/);
  assert.doesNotMatch(d.matchedLine, /private_detail|ValidationError/);
  assert.doesNotMatch(d.summary, /缺少.*tiktoken|未安装.*sentencepiece|显存不足/i);
  assert.equal(classifyLogLineTone(tokenizerRoot), "text-rose-300");
  assert.equal(diagnoseDeploymentLogs([validationWrapper], "failed").code, "generic_fail");
  assert.equal(diagnoseDeploymentLogs([validationWrapper, "CUDA out of memory"], "failed").code, "oom");
});

test("分词器失败支持历史摘要、截断日志和新版启动前置检查", () => {
  for (const line of [
    "[部署诊断] 分词器初始化失败。请检查分词器文件及依赖。",
    "[分词器检查失败] private_detail",
    "[分词器预检失败] private_detail",
    tokenizerRoot + " private_detail", conversionHint + " private_detail"
  ]) {
    const d = diagnoseDeploymentLogs([line], "failed");
    assert.equal(d.code, "tokenizer", line);
    assert.doesNotMatch(d.matchedLine, /private_detail/);
    assert.equal(resolveDeployMilestoneIndex("failed", false, [line]), 1, line);
  }
  for (const line of ["[分词器检查通过] 正常", "Collecting tiktoken", "Successfully installed sentencepiece", "INFO Loading tokenizer.json"]) {
    assert.equal(diagnoseDeploymentLogs([line], "starting"), null);
  }
  assert.equal(resolveDeployMilestoneIndex("failed", false, ["Downloading tokenizer.json", "[分词器预检失败] 兼容分词器加载失败"]), 1);
});

test("前置检查区分兼容分词器下载、校验和加载，不展示额外日志内容", () => {
  for (const [reason, stage] of [["无法下载兼容分词器", "下载"], ["兼容分词器文件校验失败", "校验"], ["兼容分词器加载失败", "加载"]]) {
    for (const line of ["[分词器预检失败] " + reason + " private_detail", "[部署诊断] 分词器初始化失败。" + reason + "。"]) {
      const d = diagnoseDeploymentLogs([validationWrapper, line], "failed");
      assert.equal(d.code, "tokenizer");
      assert.ok(d.title.includes(stage), d.title);
      assert.doesNotMatch(JSON.stringify(d), /private_detail|trust_remote_code/);
    }
  }
});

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

test("vLLM 上下文超限优先于通用引擎异常并保留实际数字", () => {
  const raw = "ValueError: To serve at least one request with the model's max seq len (1048576), (23.97 GiB KV cache is needed, which is larger than the available KV cache memory (20.91 GiB). Based on the available memory, the estimated maximum model length is 887808.";
  const snapshot = "[部署诊断] KV 缓存不足。请求 1048576 个词元，需 23.97 GiB，可用 20.91 GiB，预计上限 887808 个词元。";
  for (const line of [raw, snapshot]) {
    const d = diagnoseDeploymentLogs([line, "RuntimeError: Engine core initialization failed"], "failed");
    assert.equal(d.code, "kv_capacity");
    assert.match(d.summary, /1048576.*23\.97.*20\.91.*887808/);
    assert.match(d.suggestions.join(" "), /调低上下文/);
  }
  assert.equal(diagnoseDeploymentLogs(["INFO GPU KV cache size: 890000 tokens"], "starting"), null);
});

test("模型身份不匹配和只有下发回执的历史记录不能归因为进程崩溃", () => {
  const mismatch = diagnoseDeploymentLogs(["[部署诊断] 模型不匹配，端口返回的模型与部署目标不一致。"], "failed");
  assert.equal(mismatch.code, "model_mismatch");
  const old = diagnoseDeploymentLogs(["远端启动脚本下发成功，后台正拉取权重并加载显存"], "failed");
  assert.match(old.summary, /没有保存|未保存/);
  assert.doesNotMatch(old.summary, /进程已退出/);
});

test("只有强制终止信号不能确定是系统内存耗尽", () => {
  for (const signal of ["exit code 137", "SIGKILL", "Killed"]) {
    const d = diagnoseDeploymentLogs([signal], "failed");
    assert.equal(d.code, "terminated");
    assert.doesNotMatch(d.title, /内存不足|OOM/);
  }
  assert.equal(diagnoseDeploymentLogs(["OOMKilled"], "failed").code, "host_oom");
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

test("vLLM 正常启动 INFO 参数字典回显（含 tool_call_parser/reasoning_parser 与其他字段）绝不误判为解析器不兼容", () => {
  const startupArgsLine =
    "(APIServer pid=1599) INFO 12-18 05:10:15 [startup.py:96] non-default args: " +
    "{'chat_template': '/root/.cache/colab-nexus/run/qwen4-tokenizer-0b86787a/chat_template.jinja', " +
    "'enable_auto_tool_choice': True, 'reasoning_parser': 'qwen3', 'tool_call_parser': 'qwen3_coder', " +
    "'trust_remote_code': True, 'other_option': 'ignore_invalid_token', 'note': 'unsupported_extra'}";
  const healthyFollowUp = [
    startupArgsLine,
    "(APIServer pid=1599) INFO 12-18 05:10:27 [vllm.py:992] Auto-enabling VLLM_USE_BREAKABLE_CUDAGRAPH=1.",
    "(APIServer pid=1599) INFO 12-18 05:10:27 [kernel.py:766] Final IR op priority after setting platform defaults"
  ];
  assert.equal(diagnoseDeploymentLogs(healthyFollowUp, "starting"), null);
  assert.equal(diagnoseDeploymentLogs(healthyFollowUp, "failed").code, "generic_fail");
  assert.equal(diagnoseDeploymentLogs(healthyFollowUp, "failed").matchedLine, "");
  assert.equal(classifyLogLineTone(startupArgsLine), "text-slate-300");

  // 即使去掉 INFO 前缀，跨字典逗号字段也不得把 tool_call_parser 误拼接到无关字段的 invalid/unsupported 上。
  const bareDictLine = "{'tool_call_parser': 'qwen3_coder', 'other_option': 'invalid', 'chat_template': '/tmp/a.jinja', 'x': 'not supported'}";
  assert.equal(diagnoseDeploymentLogs([bareDictLine], "starting"), null);
  assert.equal(diagnoseDeploymentLogs([bareDictLine], "failed").code, "generic_fail");

  // 平台脚本探测附加参数回显与正在存活进程的既往已自愈报错也不得染红当前启动进度。
  assert.equal(
    diagnoseDeploymentLogs([
      "[解析器探测] 最终生效附加参数：--enable-auto-tool-choice --tool-call-parser qwen3_coder --reasoning-parser qwen3"
    ], "starting"),
    null
  );
  assert.equal(
    diagnoseDeploymentLogs([
      "ValueError: Tool call parser 'old_bad' is not registered",
      "[阶段 3/4 启动引擎拉取权重与加载显存] 引擎准备完成，正在启动 vLLM 服务...",
      "(APIServer pid=1599) INFO 12-18 05:10:27 [vllm.py:992] Auto-enabling VLLM_USE_BREAKABLE_CUDAGRAPH=1."
    ], "starting"),
    null
  );

  // 真实解析器/模板报错仍必须精准命中。
  for (const [line, code] of [
    ["api_server.py: error: argument --tool-call-parser: invalid choice: 'bad_parser' (choose from 'hermes')", "tool_parser"],
    ["api_server.py: error: unrecognized arguments: --enable-auto-tool-choice --tool-call-parser hermes", "tool_parser"],
    ["ValueError: Tool call parser 'foo' is not registered", "tool_parser"],
    ["ValueError: Invalid reasoning parser: 'bar'", "tool_parser"],
    ["Failed to parse chat template: unexpected token", "chat_template"]
  ]) {
    const d = diagnoseDeploymentLogs([line], "failed");
    assert.equal(d.code, code, line);
    assert.equal(d.matchedLine, line, line);
  }
});
