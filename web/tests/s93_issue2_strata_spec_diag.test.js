import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { createRequire } from "node:module";
import ts from "typescript";

const require = createRequire(import.meta.url);
const webRoot = path.resolve(import.meta.dirname, "..");

function loadTsModule(relPath, extraMocks = {}) {
  const full = path.join(webRoot, "src", relPath);
  const src = fs.readFileSync(full, "utf8");
  const { outputText } = ts.transpileModule(src, {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 }
  });
  const mod = { exports: {} };
  const fn = new Function("exports", "require", "module", outputText);
  fn(mod.exports, (id) => (id in extraMocks ? extraMocks[id] : require(id)), mod);
  return mod.exports;
}

test("S93-01：deployDiagnostics 精准识别 Strata native IQ 包参数契约报错、轮廓表报错与真实退出码（不把 137 武断归因 OOM）", () => {
  const diag = loadTsModule("features/recipes/deployDiagnostics.ts");

  const d1 = diag.diagnoseDeploymentLogs([
    "[阶段 4/4] 正在载入模型并启动 Strata 本地回环服务...",
    "--- 引擎日志末尾 ---",
    "strata generate: [native IQ pack] is a native (IQ) pack: it needs --native SHARD1, --spec T (T >= 2) and --prefill CHUNK",
    "[星穹退出] attempt_id=a1 stage=4_serve_load exit_code=2 signal=none ready=0 cgroup_oom=0 cgroup_oom_kill=0"
  ]);
  assert.equal(d1.code, "strata_native_spec_contract");

  const d2 = diag.diagnoseDeploymentLogs([
    "strata serve: verify: needs the profile-filled VRAM expert tier (--expert-profile and --expert-cache)"
  ]);
  assert.equal(d2.code, "strata_expert_profile_vram");

  const d3 = diag.diagnoseDeploymentLogs([
    "[星穹退出] attempt_id=a2 stage=4_serve_load exit_code=137 signal=SIG9 ready=0 cgroup_oom=0 cgroup_oom_kill=0"
  ]);
  assert.equal(d3.code, "strata_exit_status");
  assert.notEqual(d3.code, "host_ram_oom");
});

test("S93-02：DeployWizardModal 对 Strata native IQ 包隐藏 off 并阻止残留 spec_mode=off 提交（不静默篡改）", () => {
  const wizardSrc = fs.readFileSync(path.join(webRoot, "src/features/recipes/DeployWizardModal.vue"), "utf8");
  assert.match(wizardSrc, /isStrataNativeIQPack/);
  assert.match(wizardSrc, /String\(opt\)\.trim\(\)\.toLowerCase\(\) !== "off"/);
  assert.match(wizardSrc, /不支持将投机解码设为 off（不会静默开启）/);

  // 核实真实 strata.yaml 中 q4_lite 与 qwen38 均已移除 spec_mode 的 off 选项（且非 native 家族仍保留 off）
  const strataYaml = fs.readFileSync(path.resolve(webRoot, "..", "internal/catalog/models/strata.yaml"), "utf8");
  const blocks = strataYaml.split(/\n  - id: /);
  for (const b of blocks) {
    if (b.includes('strata_family: "q4_lite"') || b.includes('strata_family: "qwen38"')) {
      const m = b.match(/key:\s*"spec_mode"[^\n]*options:\s*\[([^\]]+)\]/);
      assert.ok(m, "native IQ 包配方必须声明 spec_mode options");
      assert.doesNotMatch(m[1], /"off"/, `native IQ 包不得暴露 off 选项: ${m[0]}`);
    }
  }
  assert.match(strataYaml, /options:\s*\["auto",\s*"mtp"\]/);
  assert.match(strataYaml, /options:\s*\["auto",\s*"on",\s*"mtp",\s*"dflash2"\]/);
});
