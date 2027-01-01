// S96 Muse Glimmer 1.5 30B 方案 1（Basalt 18G 单包）+ 方案 2（vLLM DFlash-2 + L4 GGUF 视觉投影）前端专项回归
import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import * as vramEstimate from "../src/features/recipes/vramEstimate.ts";

const REPO_ROOT = path.resolve(import.meta.dirname, "../..");

test("S96-01：Muse Glimmer Basalt 多档规格表与 Qwen4 零串扰、矩阵请求透传 spec_mode/mmproj 且剥离非 PLE 模型的 basalt_ple_io", () => {
  // 1. Qwen4 既有规格不受影响
  const q4 = vramEstimate.lookupBasaltVariantSpec("NVFP4");
  assert.ok(q4);
  assert.equal(q4.weightsGb, 32.02);
  assert.equal(q4.estimatedVramGb, 36.0);

  // 2. Muse Glimmer 1.5 30B 专属 17.98 GiB NVFP4 与 STQ 分档
  const mgNvfp4 = vramEstimate.lookupBasaltVariantSpec("NVFP4", "nokeepai/Muse-Glimmer-1.5-30B-Unbound-Basalt");
  assert.ok(mgNvfp4);
  assert.equal(mgNvfp4.weightsGb, 17.98);
  assert.equal(mgNvfp4.estimatedVramGb, 24.5);

  const mgStq35 = vramEstimate.lookupBasaltVariantSpec("STQ-3.50BPW", "nokeepai/Muse-Glimmer-1.5-30B-Unbound-Basalt");
  assert.ok(mgStq35);
  assert.equal(mgStq35.weightsGb, 15.33);

  const budgetMg = vramEstimate.estimateBasaltVramBudget("NVFP4", {
    modelHint: "nokeepai/Muse-Glimmer-1.5-30B-Unbound-Basalt",
    visionMode: "dynamic"
  });
  assert.ok(budgetMg.totalVramGb < 26, `Muse Glimmer Basalt 估算应远小于 Qwen4 36G，实际=${budgetMg.totalVramGb}`);

  // 3. buildDeployMatrixRequest：Muse Glimmer Basalt 不得塞入 basalt_ple_io
  const mgReq = vramEstimate.buildDeployMatrixRequest({
    recipe: {
      id: "model-muse-glimmer-15-30b-uncensored-basalt",
      model_repo: "nokeepai/Muse-Glimmer-1.5-30B-Unbound-Basalt",
      default_quant: "nvfp4",
      workflow_json: {
        engine: "basalt",
        model_id: "nokeepai/Muse-Glimmer-1.5-30B-Unbound-Basalt",
        basalt_variant: "NVFP4",
        basalt_drafter: "dflash2",
        vision_mode: "dynamic"
      }
    },
    formParams: { basalt_variant: "STQ-3.50BPW", basalt_drafter: "dflash2", vision_mode: "dynamic" }
  });
  assert.equal(mgReq.basalt_variant, "STQ-3.50BPW");
  assert.equal(mgReq.vision_mode, "dynamic");
  assert.equal(mgReq.basalt_ple_io, undefined);

  // 4. buildDeployMatrixRequest：vLLM 正确透传 spec_mode=dflash，GGUF 正确透传 mmproj=on
  const vllmReq = vramEstimate.buildDeployMatrixRequest({
    recipe: {
      id: "model-muse-glimmer-15-30b-nvfp4",
      default_quant: "nvfp4",
      workflow_json: { engine: "vllm", quantization: "nvfp4", spec_mode: "off" }
    },
    formParams: { spec_mode: "dflash", max_model_len: 409600 }
  });
  assert.equal(vllmReq.spec_mode, "dflash");

  const ggufReq = vramEstimate.buildDeployMatrixRequest({
    recipe: {
      id: "model-muse-glimmer-15-30b-uncensored-gguf",
      default_quant: "Q4_K_M",
      workflow_json: { engine: "llama-server", quant_tag: "Q4_K_M", mmproj: "off" }
    },
    formParams: { quant_tag: "IQ4_XS", mmproj: "on" }
  });
  assert.equal(ggufReq.mmproj, "on");
  assert.equal(ggufReq.quant_tag, "IQ4_XS");

  // 5. 高级参数中文标签覆盖 STQ 与 dynamic 视觉
  assert.match(vramEstimate.formatAdvancedOptionLabel("basalt_variant", "STQ-3.50BPW"), /15\.33 GiB/);
  assert.match(vramEstimate.formatAdvancedOptionLabel("vision_mode", "dynamic"), /0 GiB/);
});

test("S96-02：3 款新增 Muse Glimmer 1.5 配方在导购清单中齐全且诚实标注未实测", () => {
  const llmGuide = fs.readFileSync(path.join(REPO_ROOT, "internal/catalog/guidance/llm.yaml"), "utf8");
  const uncGuide = fs.readFileSync(path.join(REPO_ROOT, "internal/catalog/guidance/uncensored.yaml"), "utf8");
  assert.match(llmGuide, /id:\s*"model-muse-glimmer-15-30b-basalt"[\s\S]{0,260}speed_verified:\s*false/);
  assert.match(uncGuide, /id:\s*"model-muse-glimmer-15-30b-uncensored-basalt"[\s\S]{0,260}speed_verified:\s*false/);
  assert.match(uncGuide, /id:\s*"model-muse-glimmer-15-30b-uncensored-vllm"[\s\S]{0,260}speed_verified:\s*false/);
});
