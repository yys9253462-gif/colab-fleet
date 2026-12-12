import assert from "node:assert/strict";
import test from "node:test";
import { readChatReply } from "../src/features/playground/chatReply.ts";

function event(delta) {
  return "data: " + JSON.stringify({ choices: [{ delta }] }) + "\r\n\r\n";
}

function stream(text) {
  const bytes = new TextEncoder().encode(text);
  let offset = 0;
  return new Response(new ReadableStream({
    pull(controller) {
      if (offset >= bytes.length) return controller.close();
      controller.enqueue(bytes.subarray(offset, offset + 5));
      offset += 5;
    }
  }), { headers: { "Content-Type": "text/event-stream" } });
}

test("跨分片中文与思考标签分离，末行无换行仍能识别完成标识", async () => {
  const msg = { content: "", reasoningOpen: true };
  const body = ["<thi", "nk>设", "想</th", "ink>结", "论"].map(content => event({ content })).join("");
  const updates = [];
  await readChatReply(stream(body + "data: [DONE]"), msg, performance.now(), () => updates.push(msg.content));
  assert.equal(msg.reasoning, "设想");
  assert.equal(msg.content, "结论");
  assert.equal(msg.isThinking, false);
  assert.equal(msg.reasoningOpen, false);
  assert.ok(updates.includes("结"));
  assert.equal(updates.at(-1), "结论");
});

test("工具调用按索引拼接，保留手动展开的推理内容", async () => {
  const msg = { content: "", reasoningOpen: true, userToggledReasoning: true };
  const body = event({ reasoning_content: "思考" }) +
    event({ content: "结果", tool_calls: [{ index: 0, id: "a", function: { name: "get", arguments: "{" } }] }) +
    event({ tool_calls: [
      { index: 1, id: "b", function: { name: "next", arguments: "{}" } },
      { index: 0, function: { name: "Item", arguments: "}" } }
    ] });
  await readChatReply(stream(body + "data: [DONE]\n"), msg, performance.now(), () => {});
  assert.equal(msg.reasoningOpen, true);
  assert.deepEqual(msg.toolCalls, [
    { id: "a", name: "getItem", argumentsText: "{}" },
    { id: "b", name: "next", argumentsText: "{}" }
  ]);
});

test("中断时保留未决文本并返回错误，不能归档为完整回答", async () => {
  const msg = { content: "" };
  const body = event({ content: "部分内容<th" });
  await assert.rejects(readChatReply(stream(body), msg, performance.now(), () => {}), /流式回复提前结束/);
  assert.equal(msg.content, "部分内容<th");
});

test("兼容 JSON 整体响应，JSON 与事件流都传递上游错误", async () => {
  const msg = { content: "" };
  const reply = Response.json({ choices: [{ message: { reasoning: "依据", content: "回答" } }] });
  await readChatReply(reply, msg, performance.now(), () => {});
  assert.equal(msg.reasoning, "依据");
  assert.equal(msg.content, "回答");
  const error = { error: { message: "合成错误" } };
  for (const response of [Response.json(error), stream("data: " + JSON.stringify(error))]) {
    await assert.rejects(readChatReply(response, { content: "" }, performance.now(), () => {}), /合成错误/);
  }
});
