import assert from "node:assert/strict";
import test from "node:test";
import * as ui from "../src/features/recipes/vramEstimate.ts";
import { resolveDeployMilestoneIndex } from "../src/features/recipes/deployProgress.ts";

const download = "model.safetensors: 65% 2GB/3GB 12 MB/s";
const loading = "Loading safetensors checkpoint shards: 18%|██ | 6/33 [00:04<00:08]";
const compiling = "Compiling ...: 82%|████   |";
const resolve = (stage, startup_progress, logs = []) =>
  ui.resolveStartupProgress({ stage, startup_progress, recent_logs: logs });

test("在线模型探针暂时未就绪时不回放残留编译、加载或下载进度", () => {
  const ready_at = "2026-01-01T00:03:00Z";
  for (const status of ["running", "deployed"]) {
    for (const log of ["Compiling: 100%|████| 50/50", loading, download]) {
      const probe = { stage: "starting", ready: false, process_alive: true, recent_logs: [log] };
      assert.equal(ui.resolveStartupProgress(probe, { status }), null);
      assert.equal(ui.resolveStartupProgress({ ...probe, ready_at }, { status, ready_at }), null);
      assert.equal(ui.resolveStartupProgress({ ...probe, ready_at }), null);
    }
  }
});

test("旧就绪时间不能挡住真实重启，明确空进度不会退回日志", () => {
  const ready_at = "2026-01-01T00:03:00Z";
  const deployment = { status: "starting", ready_at };
  const legacy = { stage: "loading", ready_at, recent_logs: [loading] };
  assert.equal(ui.resolveStartupProgress(legacy, deployment).percent, 18.2);
  const current = { ...legacy, stage: "starting", startup_progress: null };
  assert.equal(ui.resolveStartupProgress(current, deployment), null);
  const report = { ...legacy, startup_progress: { phase: "compiling", percent: 36 } };
  assert.equal(ui.resolveStartupProgress(report, deployment).percent, 36);
  assert.equal(ui.resolveStartupProgress(report, { status: "running" }).percent, 36);
});

test("A2 的旧下载信息不能遮住新分片和编译进度", () => {
  assert.equal(ui.extractDownloadProgress([download, loading]).percent, null);
  const shard = resolve("downloading", undefined, [download, loading]);
  assert.equal(shard.title, "加载分片");
  assert.equal(shard.summaryText, "6/33 分片");
  assert.equal(shard.percent, 18.2);
  assert.equal(shard.speedText, null);
  const compile = resolve("loading", undefined, [download, loading + "\r" + compiling]);
  assert.equal(compile.title, "编译引擎");
  assert.equal(compile.percent, 82);
  assert.equal(compile.summaryText, null);
});

test("四步轨道按编译阶段推进，日志的旧启动字样不能提前标就绪", () => {
  assert.equal(resolveDeployMilestoneIndex("compiling", false, []), 2);
  assert.equal(resolveDeployMilestoneIndex("loading", false, ["Starting vLLM API server on port 8000"]), 2);
  assert.equal(resolveDeployMilestoneIndex("ready", true, [loading]), 3);
});

test("结构化进度优先于日志，保留 0%、实际字节与速度，分母不明时不显示旧数值", () => {
  const progress = resolve("downloading", {
    phase: "downloading", unit: "bytes", completed: 2.5 * 1024 ** 3, total: 8 * 1024 ** 3,
    speed_text: "12 MB/s"
  }, [compiling]);
  assert.equal(progress.title, "下载权重");
  assert.equal(progress.summaryText, "2.5/8 GiB");
  assert.equal(progress.speedText, "12 MB/s");
  assert.equal(progress.percent, 31.3);
  assert.equal(resolve("loading", { phase: "loading", percent: 0 }, [download]).percent, 0);
  assert.equal(resolve("compiling", { phase: "compiling" }, [loading]).percent, null);
  assert.equal(resolve("loading", { phase: "loading", completed: 5, total: 0 }, [download]).percent, null);
  assert.equal(resolve("compiling", { phase: "compiling", percent: 400 }).percent, null);
  assert.equal(resolve("compiling", { phase: "compiling", percent: 100, completed: 9999, total: 10000, unit: "steps" }).percent < 100, true);
});

test("分片和编译步骤显示当前阶段的计数，进入新阶段时不沿用百分比", () => {
  assert.equal(resolve("loading", { phase: "loading", unit: "shards", completed: 20, total: 33 }).summaryText, "20/33 分片");
  const graph = resolve("compiling", { phase: "compiling", unit: "graphs", completed: 7, total: 10 });
  assert.equal(graph.percent, 70);
  assert.match(graph.summaryText, /7\/10/);
  assert.equal(resolve("compiling", undefined, [loading]).percent, null);
  assert.equal(resolve("compiling", undefined, [compiling, "Capturing CUDA graphs ..."]).percent, null);
  assert.equal(resolve("loading", undefined, [download]).percent, null);
  assert.equal(resolve("downloading", undefined, ["[权重下载进度] files 1/33"]).percent, 3);
  assert.equal(resolve("downloading", undefined, ["weights 0% 12 MB/s"]).percent, 0);
});

test("安装包、KV 缓存和终态记录都不产生权重进度条", () => {
  assert.equal(resolve("starting", undefined, ["Downloading torch-1.0.whl 17% 35 MB/s", "KV cache usage: 31%"]), null);
  for (const stage of ["stopped", "failed", "ready", "unknown"]) {
    assert.equal(resolve(stage, { phase: "downloading", percent: 58 }, [download]), null);
  }
  assert.equal(ui.resolveStartupProgress({ ready: true, stage: "loading", recent_logs: [loading] }), null);
});

test("端口待核实时清掉已结束的编译进度，忽略安装和配置中的数字", () => {
  for (const line of ["Application startup complete.", "Started server process [557]", "Uvicorn running on http://localhost"]) {
    assert.equal(resolve("starting", undefined, ["Compiling: 100% | 8/8", line]), null);
  }
  assert.equal(resolve("starting", undefined, ["INFO download_dir=None, GPU memory 95% weights"]), null);
  assert.equal(resolve("starting", undefined, ["Compiling engine, GPU memory 90%"]).percent, null);
});

test("重开进度只显示本阶段提示，合法 0% 和缺总量无须复制密钥", () => {
  for (const phase of ["downloading","loading","compiling"]) {
    const report = resolve(phase, {phase, percent: 0});
    const text = ui.adaptLiveStatusTextForModality("openai-chat","demo",phase,undefined,undefined,report);
    assert.ok(text.stageLabel.includes(report.title));
    assert.doesNotMatch(text.hint,/密钥|分钟/);
  }
});
test("窗口中的单文件百分比不能覆盖已确认的下载总进度", () => {
  const detail = "model-00008-of-00033.safetensors: 99%|xxx| 3.2G/3.3G";
  const report = resolve("downloading", undefined, ["[权重下载进度] files 7/33",detail]);
  assert.equal(report.percent,21.2);
  assert.equal(report.summaryText, "7/33 文件");
  assert.notEqual(resolve("downloading", undefined, [detail]).percent,99);
});
