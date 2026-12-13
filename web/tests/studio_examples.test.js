import assert from "node:assert/strict";
import test from "node:test";
import { readFileSync } from "node:fs";

const read = (name) => readFileSync(new URL("../src/features/" + name, import.meta.url), "utf8");

const tester = read("playground/GatewayCurlTesterModal.vue");
test("调试器使用已选模型公网基址，生成 Python 可读的 JSON 字面量",()=>{
  assert.match(read("playground/PlaygroundPage.vue"), /:initial-base-url="selectedDep/);
  assert.match(tester,/payload = json.loads\(/);
  assert.match(read("deployments/ClientConnectDrawer.vue"),/activeApiKey.value \? "可从/);
});
test("PowerShell 单引号与换行不改变请求体或命令，未知协议不用路径库",async()=>{
  assert.match(tester,/lang === "powershell"/);
  const {powerShellRequest} = await import("../src/features/deployments/powerShellRequest.ts");
  const script = powerShellRequest("https://example.org/v1/chat/completions","SAMPLE", { text:"It's easy\n下一行", stream:false });
  assert.ok(script.includes("It''s easy\\n下一行"));
  assert.ok(script.includes("Invoke-RestMethod"));
  assert.doesNotMatch(read("deployments/gatewayExamples.ts"), /protocol !== "openai-chat" \? \["from pathlib/);
});
