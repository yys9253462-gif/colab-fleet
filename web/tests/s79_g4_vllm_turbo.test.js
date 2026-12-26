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

test("S79-01 G4 Blackwell NVFP4 标签、加速徽章汇总与中文选项映射完整生效", () => {
  const est = loadTsModule("features/recipes/vramEstimate.ts");

  assert.equal(est.formatCompactQuantTag("nvfp4"), "NVFP4");
  assert.match(est.formatQuantLabel("nvfp4"), /Blackwell/);
  assert.match(est.formatAdvancedOptionLabel("kv_cache_dtype", "nvfp4"), /G4 Blackwell/);
  assert.match(est.formatAdvancedOptionLabel("spec_mode", "mtp"), /MTP/);
  assert.match(est.formatAdvancedOptionLabel("flashinfer_autotune", "max_throughput"), /极限吞吐/);
  assert.match(est.formatAdvancedOptionLabel("moe_backend", "b12x"), /b12x/);

  // G4 原生配方在卡片上分别准确显示「G4 估算」与「G4 实测」（绝不错标成 L4 实测）
  const g4EstMeta = est.extractL4RecipeMeta({
    default_gpu: "G4-Blackwell-96GB",
    workflow_json: {
      l4_speed_source: "estimated",
      l4_speed_label: "G4 估算 180–280 tok/s",
      l4_tier_status: "large_gpu_only",
      vram_ledger: "NVFP4 GPU权重 23.09G + FP8 KV(200K 2.76G) + 开销 3.40G"
    }
  });
  assert.equal(g4EstMeta.speedSourceTag, "G4 估算");

  const g4MeasMeta = est.extractL4RecipeMeta({
    default_gpu: "G4-Blackwell-96GB",
    workflow_json: {
      l4_speed_source: "measured",
      l4_speed_label: "G4 实测 231–242 tok/s",
      l4_tier_status: "large_gpu_only",
      vram_ledger: "实测 GPU 权重 23.33G + FP8 KV"
    }
  });
  assert.equal(g4MeasMeta.speedSourceTag, "G4 实测");

  // describeVllmAcceleration 汇总 G4 原生 NVFP4 + FP8 KV + MTP 投机 + b12x 内核 + 极限吞吐
  const summary = est.describeVllmAcceleration(
    {
      default_quant: "nvfp4",
      model_repo: "satellitedown/Qwen4-35B-A3B-NVFP4-Abliterated",
      workflow_json: { engine: "vllm", quantization: "nvfp4", kv_cache_dtype: "fp8", spec_mode: "mtp", spec_draft_n_max: 2 }
    },
    { kv_cache_dtype: "nvfp4", spec_mode: "mtp", spec_draft_n_max: 3, flashinfer_autotune: "max_throughput", moe_backend: "b12x" },
    "G4-Blackwell-96GB"
  );
  assert.ok(summary);
  const labels = summary.badges.map((b) => b.label);
  assert.ok(labels.some((l) => l.includes("原生 NVFP4")));
  assert.ok(labels.some((l) => l.includes("NVFP4 键值缓存")));
  assert.ok(labels.some((l) => l.includes("MTP 投机解码 ×3")));
  assert.ok(labels.some((l) => l.includes("前缀缓存")));
  assert.ok(labels.some((l) => l.includes("Blackwell b12x")));
  assert.ok(labels.some((l) => l.includes("极限吞吐")));

  // G4 上使用默认 BF16 + auto 缓存时给出明确中文提速建议
  const bf16Summary = est.describeVllmAcceleration(
    { default_quant: "bf16", workflow_json: { engine: "vllm", quantization: "bf16" } },
    { quantization: "bf16", kv_cache_dtype: "auto", spec_mode: "mtp" },
    "G4-Blackwell-96GB"
  );
  assert.match(bf16Summary.g4Tip, /FP8|NVFP4/);
  assert.equal(est.describeVllmAcceleration({ workflow_json: { engine: "llama-server" } }, {}, "L4-24GB"), null);
});

test("S79-02 DeployWizardModal 将 vLLM/G4 加速面板显式呈现并把 kv_cache_dtype 透传到显存估算", () => {
  const wizard = readSrc("features/recipes/DeployWizardModal.vue");
  const card = readSrc("features/recipes/RecipeCard.vue");
  assert.match(wizard, /G4 \/ vLLM 推理加速引擎/);
  assert.match(wizard, /kv_cache_dtype:\s*kvCacheDtypeRaw/);
  assert.match(wizard, /formatAdvancedOptionLabel/);
  assert.match(card, /G4 原生 NVFP4/);
  assert.match(wizard, /explicitVllmMemUtil/);
  assert.match(wizard, /vLLM 混部显存池不足/);
});
