import assert from "node:assert/strict";
import test from "node:test";
import { readFileSync } from "node:fs";

const read = (name) => readFileSync(new URL("../src/features/" + name, import.meta.url), "utf8");

import { readChatReply } from "../src/features/playground/chatReply.ts";
const audio = read("playground/AudioPanel.vue");
const library = read("playground/VoiceLibraryModal.vue");
const main = read("playground/PlaygroundPage.vue");
test("音频取消后重发，过期请求不能写入结果或清理新任务", () => {
  assert.match(audio,/abortCtrl !== controller/);
  assert.match(audio,/finally \{\s+if \(abortCtrl === controller\)/);
});
test("试听被新请求或关闭打断会释放资源", () => {
  assert.match(library,/previewController\?\.abort/);
  assert.match(library,/URL.revokeObjectURL\(playingUrl\)/);
  assert.match(library,/clearTimeout\(deleteTimer\)/);
});
test("生图拒绝外部非 HTTP 链接以及伪装数据", async () => {
  assert.match(read("playground/ImagePanel.vue"), /isSafeHttpUrl\(entry.url\)/);
  const { isRasterData } = await import("../src/features/playground/modelFetch.ts");
  assert.equal(isRasterData("data:image/png;base64,QQ=="),true);
  assert.equal(isRasterData("data:text/html;base64,QQ=="),false);
  assert.equal(isRasterData("data:image/svg+xml;base64,QQ=="),false);
});
test("切换工坊保留任务与对话，提示词按模态隔离",()=>{
  assert.match(main, /<KeepAlive>/);
  assert.match(main,/watch\(activeTab,[\s\S]{0,110}prefillPrompt.value = null/);
  assert.match(audio,/onDeactivated\(/);
});
test("相同模型后台刷新不重置用户输入，音色列表变更只请求一次",()=>{
  assert.doesNotMatch(audio,/=> \[props.model, props.protocol, props.recipeId\]/);
  assert.doesNotMatch(audio,/@changed="loadVoices"/);
});
test("兼容有 finish_reason 的正常末尾，同时识别提前断流",async()=>{
  const head = 'data: {"choices":[{"delta":{"content":"完成"}}]}\n\n';
  const finish = 'data: {"choices":[{"delta":{},"finish_reason":"stop"}]}\n\n';
  const msg = {content:""};
  await readChatReply(new Response(head+finish),msg,0,()=>{});
  assert.equal(msg.content,"完成");
  await assert.rejects(readChatReply(new Response(head),{content:""},0,()=>{}),/提前结束/);
});
test("五类请求均启用空闲超时，进入响应后仍防卡死",async()=>{
  for(const panel of ["Chat","Audio","Transcription","Video","Image"]) assert.match(read("playground/"+panel+"Panel.vue"),/await modelFetch\(/);
  const { modelFetch } = await import("../src/features/playground/modelFetch.ts");
  const res = await modelFetch("/test", {}, 50, async(_url, opts) => new Response(new ReadableStream({
    start(c){ c.enqueue(new Uint8Array([1])); opts.signal.addEventListener("abort",()=>c.error(opts.signal.reason)); }
  })));
  await assert.rejects(res.text(),/超时/);
});
test("对话流按帧更新并在高亮之前截断",()=>{
  assert.match(read("playground/ChatPanel.vue"),/requestAnimationFrame\(paint/);
  assert.doesNotMatch(read("playground/HighlightedCodeBlock.vue"),/highlightCodeLines\(props.code/);
});
test("跨模态纠偏同步路由，历史与在线页码随列表缩小",()=>{
  assert.doesNotMatch(main,/@click="activeTab = getDepTab/);
  for(const page of ["playground/PlaygroundHistory","deployments/DeploymentsPage"]) assert.match(read(page+".vue"),/watch\(totalPages/);
});
