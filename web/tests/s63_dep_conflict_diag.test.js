import test from "node:test";
import assert from "node:assert/strict";
import { diagnoseDeploymentLogs } from "../src/features/recipes/deployDiagnostics.ts";

test("S63：前端精准诊断 pip ResolutionImpossible 依赖冲突与 Python 版本不兼容", () => {
  const conflictDiag = diagnoseDeploymentLogs(
    [
      "Additionally, some packages in these conflicts have no matching distributions available for your environment:",
      "protobuf",
      "ERROR: ResolutionImpossible: for help visit https://pip.pypa.io/en/latest/topics/dependency-resolution/#dealing-with-dependency-conflicts",
    ],
    "failed"
  );
  assert.ok(conflictDiag, "ResolutionImpossible 应返回结构化诊断");
  assert.equal(conflictDiag.code, "dep_conflict");
  assert.match(conflictDiag.title, /依赖版本冲突/);

  const pyDiag = diagnoseDeploymentLogs(
    ["ERROR: Package 'sglang-omni' requires a different Python: 3.13.18 not in '<3.13,>=3.11'"],
    "failed"
  );
  assert.ok(pyDiag, "Python 版本不兼容应返回结构化诊断");
  assert.equal(pyDiag.code, "python_version");
  assert.match(pyDiag.title, /Python 版本/);
});
