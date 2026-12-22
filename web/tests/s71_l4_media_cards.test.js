// S71 L4 生图/语音配方卡片徽章、大卡专属灰显、非商用警告与 LLM 通用无审查 LoRA 开关单测
import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import vm from "node:vm";
import { createRequire } from "node:module";
import { fileURLToPath } from "node:url";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const webDir = path.resolve(__dirname, "..");
const srcDir = path.join(webDir, "src");
const require = createRequire(import.meta.url);
const ts = require(path.join(webDir, "node_modules", "typescript"));

function readSrc(rel) {
  return fs.readFileSync(path.join(srcDir, rel), "utf8");
}

function loadTsModule(rel) {
  const code = readSrc(rel);
  const transpiled = ts.transpileModule(code, {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 }
  }).outputText;
  const mod = { exports: {} };
  vm.runInNewContext(transpiled, {
    exports: mod.exports,
    module: mod,
    console,
    URL,
    Blob,
    window: { setTimeout },
    document: { createElement: () => ({ click() {} }), body: { appendChild() {}, removeChild() {} } }
  });
  return mod.exports;
}

test("S71-01 前端 NVFP4 全引擎 L4 拦截、大卡专属与非商用警示元数据解析", () => {
  const est = loadTsModule("features/recipes/vramEstimate.ts");

  // L4 拦截任意 NVFP4（含生图 int8/nvfp4 文件），G4 放行
  assert.equal(est.nvfp4Unavailable("nvfp4", "L4-24GB", "black-forest-labs/flux-3-image-klein-comfy"), true);
  assert.equal(est.nvfp4Unavailable("int8", "L4-24GB", "foo/model-nvfp4"), true);
  assert.equal(est.nvfp4Unavailable("nvfp4", "G4-Blackwell-96GB", "black-forest-labs/flux-3-image-klein-comfy"), false);

  // Ming-Image 实测口径与大卡专属/非商用警示提取
  const mingMeta = est.extractL4RecipeMeta({
    workflow_json: {
      l4_speed_source: "measured",
      l4_speed_label: "Colab L4 实测：2K 12步约 50~55s（峰值 21.8 GB）",
      l4_tier_status: "ready",
      vram_ledger: "DiT INT8 5.75 GiB + W4A8 11.93 GiB + VAE 0.24 GiB"
    }
  });
  assert.equal(mingMeta.speedSource, "measured");
  assert.equal(mingMeta.speedSourceTag, "L4 实测");

  const largeMeta = est.extractL4RecipeMeta({
    workflow_json: {
      l4_speed_source: "estimated",
      l4_tier_status: "large_gpu_only",
      license_warning: "非商用研究许可（Qwen-Research）"
    }
  });
  assert.equal(largeMeta.speedSourceTag, "大卡估算");
  assert.equal(largeMeta.l4TierStatus, "large_gpu_only");
  assert.equal(largeMeta.licenseWarning, "非商用研究许可（Qwen-Research）");
});

test("S71-02 LLM 通用无审查 LoRA 开关：同底座可开、无可用灰掉、已有整模型版注明路线", () => {
  const est = loadTsModule("features/recipes/vramEstimate.ts");

  // 同底座 GGUF 可开并带显存增量
  const qwen4 = est.resolveUncensoredLoRAInfo({
    category: "llm",
    model_repo: "unsloth/Qwen4-35B-A3B-GGUF",
    workflow_json: { engine: "llama-server", model_id: "unsloth/Qwen4-35B-A3B-GGUF" }
  });
  assert.equal(qwen4.available, true);
  assert.equal(qwen4.repo, "ZeroWw/Qwen4-35B-A3B-Uncensored-LoRA-GGUF");
  assert.equal(qwen4.vramDeltaGb, 0.25);

  const glimmer = est.resolveUncensoredLoRAInfo({
    category: "llm",
    model_repo: "meta-models/Muse-Glimmer-1.5-30B-GGUF",
    workflow_json: { engine: "llama-server", model_id: "meta-models/Muse-Glimmer-1.5-30B-GGUF" }
  });
  assert.equal(glimmer.available, true);
  assert.equal(glimmer.vramDeltaGb, 0.15);

  // 已有去审查整模型版（如 Qwen3-Coder-Next）：灰掉并注明走整模型路线
  const coder = est.resolveUncensoredLoRAInfo({
    category: "llm",
    model_repo: "unsloth/Qwen3-Coder-Next-GGUF",
    workflow_json: { engine: "llama-server", model_id: "unsloth/Qwen3-Coder-Next-GGUF" }
  });
  assert.equal(coder.available, false);
  assert.match(coder.disabledReason, /整模型路线/);

  // 无可用同底座 LoRA（如 Nemotron Cascade 3 / Gemma 4 31B）：灰掉并注明无可用 LoRA
  const cascade = est.resolveUncensoredLoRAInfo({
    category: "llm",
    model_repo: "netprojects/Nemotron-Labs-Cascade-3-30B-A3B-GGUF",
    workflow_json: { engine: "llama-server", model_id: "netprojects/Nemotron-Labs-Cascade-3-30B-A3B-GGUF" }
  });
  assert.equal(cascade.available, false);
  assert.match(cascade.disabledReason, /无可用 LoRA/);

  // 非 LLM（如 image/audio/uncensored）不显示该开关
  assert.equal(est.resolveUncensoredLoRAInfo({ category: "image", model_repo: "Tongyi-MAI/Z-Image-Turbo" }), null);
  assert.equal(est.resolveUncensoredLoRAInfo({ category: "uncensored", model_repo: "AtomicChat/Qwen4-35B-A3B-Uncensored-GGUF" }), null);

  // 组件源码渲染核验
  const card = readSrc("features/recipes/RecipeCard.vue");
  assert.match(card, /l4Meta\?\.licenseWarning/);
  assert.match(card, /大卡专属 · L4 不可用/);
  assert.match(card, /is-l4-large-only/);

  const wizard = readSrc("features/recipes/DeployWizardModal.vue");
  assert.match(wizard, /resolveUncensoredLoRAInfo/);
  assert.match(wizard, /无审查 LoRA 开关/);
  assert.match(wizard, /无可用 LoRA/);
  assert.match(wizard, /走整模型路线/);
  assert.match(wizard, /coresident_audio_reserve_gb/);
});
