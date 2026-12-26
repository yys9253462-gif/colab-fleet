import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import vm from "node:vm";
import ts from "typescript";

const webRoot = path.resolve(import.meta.dirname, "..");

function readSrc(rel) {
  return fs.readFileSync(path.join(webRoot, "src", rel), "utf8");
}

function loadTsModule(rel) {
  const src = readSrc(rel);
  const { outputText } = ts.transpileModule(src, {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 }
  });
  const mod = { exports: {} };
  vm.runInNewContext(outputText, { module: mod, exports: mod.exports, URL, Blob, document: undefined, window: undefined });
  return mod.exports;
}

test("S82-01 Qwen4 原生视觉看图开关中文选项与加速徽章完整联动", () => {
  const est = loadTsModule("features/recipes/vramEstimate.ts");

  assert.match(est.formatAdvancedOptionLabel("vision_mode", "off"), /纯文本极速/);
  assert.match(est.formatAdvancedOptionLabel("vision_mode", "on"), /原生视觉看图.*\+2\.64 GiB/);

  const onSummary = est.describeVllmAcceleration(
    {
      default_quant: "bf16",
      model_repo: "OpenUncensored/Qwen4-35B-A3B-Uncensored",
      workflow_json: { engine: "vllm", quantization: "bf16", vision_mode: "off" }
    },
    { vision_mode: "on", kv_cache_dtype: "fp8", spec_mode: "mtp" },
    "G4-Blackwell-96GB"
  );
  assert.ok(onSummary);
  assert.ok(onSummary.badges.some((b) => b.label.includes("原生视觉看图") && b.tone === "emerald"));

  const offSummary = est.describeVllmAcceleration(
    {
      default_quant: "bf16",
      model_repo: "OpenUncensored/Qwen4-35B-A3B-Uncensored",
      workflow_json: { engine: "vllm", quantization: "bf16", vision_mode: "off" }
    },
    { vision_mode: "off" },
    "G4-Blackwell-96GB"
  );
  assert.ok(offSummary);
  assert.ok(offSummary.badges.some((b) => b.label.includes("纯文本极速（可切视觉）") && b.tone === "neutral"));
});

test("S82-02 DeployWizardModal 将 vision_mode 暴露在加速面板并透传至实时显存矩阵", () => {
  const wizard = readSrc("features/recipes/DeployWizardModal.vue");
  assert.match(wizard, /VLLM_ACCEL_PARAM_KEYS\s*=\s*new Set\([^)]*"vision_mode"/);
  assert.match(wizard, /vision_mode:\s*visionModeRaw/);
});
