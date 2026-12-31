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

test("S70-01 配方页支持 L4 实测与估算来源区分、显存分项账解析及实际量化短标显示", () => {
  const est = loadTsModule("features/recipes/vramEstimate.ts");

  assert.equal(est.formatCompactQuantTag("IQ4_NL"), "IQ4_NL");
  assert.equal(est.formatCompactQuantTag("INT4-Q4_K"), "INT4-Q4_K");
  assert.equal(est.formatCompactQuantTag("UD-Q4_K_XL"), "UD-Q4_K_XL");
  assert.equal(est.formatCompactQuantTag("Q5_K_M"), "Q5_K_M");
  assert.match(est.formatQuantLabel("IQ4_NL"), /IQ4_NL/);
  assert.match(est.formatQuantLabel("INT4-Q4_K"), /INT4-Q4_K/);

  const measured = est.extractL4RecipeMeta({
    workflow_json: {
      l4_speed_source: "measured",
      l4_speed_label: "33.6–46.2 tok/s（DFlash2）",
      l4_ttft_label: "关思考首字 1.24s",
      vram_ledger: "权重 15.77G + DFlash 1.47G + KV(32K 0.20G / 64K 0.37G / 128K 0.70G)"
    }
  });
  assert.deepEqual({ ...measured }, {
    speedSource: "measured",
    speedSourceTag: "L4 实测",
    speedLabel: "33.6–46.2 tok/s（DFlash2）",
    ttftLabel: "关思考首字 1.24s",
    vramLedger: "权重 15.77G + DFlash 1.47G + KV(32K 0.20G / 64K 0.37G / 128K 0.70G)",
    l4TierStatus: "",
    licenseWarning: ""
  });

  const estimated = est.extractL4RecipeMeta({
    workflow_json: {
      l4_speed_source: "estimated",
      l4_speed_label: "估算 45–65 tok/s",
      vram_ledger: "权重 16.74G(IQ4_NL) + KV(32K 0.46G / 64K 0.53G / 128K 0.68G)"
    }
  });
  assert.equal(estimated.speedSource, "estimated");
  assert.equal(estimated.speedSourceTag, "L4 估算");
  const g4Measured = est.extractL4RecipeMeta({
    default_gpu: "A100-40GB",
    workflow_json: { engine: "strata", l4_speed_source: "measured", l4_speed_label: "G4-96GB 真机实测 255～256 词元/秒" }
  });
  assert.equal(g4Measured.speedSourceTag, "G4 实测");
  assert.equal(est.extractL4RecipeMeta({ workflow_json: { engine: "vllm" } }), null);
});

test("S70-02 RecipeCard 与 ModelCompareDrawer 渲染 L4 实测/估算标签与显存账且同步 141 款文案", () => {
  const card = readSrc("features/recipes/RecipeCard.vue");
  const drawer = readSrc("features/recipes/ModelCompareDrawer.vue");
  assert.match(card, /extractL4RecipeMeta/);
  assert.match(card, /l4-source-pill/);
  assert.match(card, /显存账：/);
  assert.match(drawer, /extractL4RecipeMeta/);
  assert.match(drawer, /显存账：/);

  for (const rel of [
    "features/auth/LoginPage.vue",
    "features/onboarding/KeyboardShortcutsModal.vue",
    "features/settings/MigrationCommandPanel.vue"
  ]) {
    const src = readSrc(rel);
    assert.doesNotMatch(src, /130\s*款/, `${rel} 不得残留旧文案 130 款`);
    assert.doesNotMatch(src, /136\s*款/, `${rel} 不得残留旧文案 136 款`);
    assert.match(src, /141\s*款/, `${rel} 必须同步为 141 款内置配方`);
  }
});
