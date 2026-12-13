import assert from "node:assert/strict";
import test from "node:test";
import { readFileSync } from "node:fs";

const read = (name) => readFileSync(new URL("../src/features/" + name, import.meta.url), "utf8");

const terminal=read("workbench/InteractiveTerminalPanel.vue");
const workbench=read("workbench/WorkbenchPage.vue");
const library=read("workbench/SnippetLibraryPanel.vue");
test("终端超过 45 秒无包重连，拒绝越权重试，快捷命令固定 Bash", async()=>{
  assert.match(terminal,/lastPacketAt/);
  const {heartbeatExpired,canReconnect,commandLanguage} = await import("../src/features/workbench/consoleState.ts");
  assert.equal(heartbeatExpired(100,45099),false);
  assert.equal(heartbeatExpired(100,45100),true);
  for(const code of [401,403,4401,4403,1008]) assert.equal(canReconnect(code),false);
  assert.equal(canReconnect(1006),true);
  assert.equal(commandLanguage("python",true),"bash");
  assert.equal(commandLanguage("python",false),"python");
});
test("工作台执行只允许已确认的在线态，书签保留语言",async()=>{
  assert.doesNotMatch(workbench,/selectedNode.value.status !== "stopped"/);
  const {isOnline,decodeSnippet,encodeSnippet} = await import("../src/features/workbench/consoleState.ts");
  assert.equal(isOnline("warm"),true);
  assert.equal(isOnline("unknown"),false);
  for(const language of ["bash","python"]){
    const command="x = 7";
    assert.deepEqual(decodeSnippet(encodeSnippet(command,language)),{command,language});
  }
  assert.equal(decodeSnippet("from math import ceil").language,"python");
  assert.match(library,/:disabled="saveMutation.isPending.value" @click="editorOpen = false"/);
  assert.match(workbench,/timeoutMs: \(payload.timeout/);
});
test("编辑器字节数防抖计算，保存快捷键和创建目录操作去重",()=>{
  const panel=read("workbench/RemoteFilesPanel.vue");
  assert.doesNotMatch(panel,/new Blob\(\[editorContent|@keydown\.(ctrl|meta)\.s/);
  assert.match(panel,/TextEncoder/);
  assert.match(panel,/:disabled="mkdirSaving" @click="mkdirOpen = false"/);
});
