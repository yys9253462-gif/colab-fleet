import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { runInNewContext } from "node:vm";
import ts from "typescript";
import * as vue from "vue";

const source = readFileSync(new URL("../src/features/playground/usePlaygroundKey.ts", import.meta.url), "utf8");
const compiled = ts.transpileModule(source, {
  compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 }
}).outputText;
const keySlot = "nexus_v2_playground_session_api_key";
const row = (id, model, value) => ({ id, model_name: model, gateway_access: { api_key: value } });

function fixture(saved = new Map()) {
  const api = {};
  const storage = {
    getItem: k => saved.get(k) ?? null,
    setItem: (k, v) => saved.set(k, v),
    removeItem: k => saved.delete(k)
  };
  runInNewContext(compiled, { exports: api, require: name => name === "vue" ? vue : { safeSession: storage } });
  const model = vue.ref("example/speech");
  const tab = vue.ref("audio");
  const all = vue.ref([row("voice", "example/speech", "audio-only"), row("qa", "example/chat", "chat-only")]);
  const current = vue.computed(() => all.value.filter(d => (d.id === "voice") === (tab.value === "audio")));
  return { ...api.usePlaygroundKey(all, current, model, tab), saved, model, tab, all };
}

test("部署自动匹配跟随重签和模型，空选项不复用上一把，也不落入手动会话槽", () => {
  const f = fixture();
  assert.equal(f.apiKeyInput.value, "audio-only");
  f.all.value[0].gateway_access.api_key = "rotated";
  assert.equal(f.apiKeyInput.value, "rotated");
  f.model.value = "example/chat";
  assert.equal(f.apiKeyInput.value, "");
  f.tab.value = "chat";
  assert.equal(f.apiKeyInput.value, "chat-only");
  f.model.value = "unknown";
  assert.equal(f.apiKeyInput.value, "");
  assert.equal(f.saved.size, 0);
});

test("重复部署先按入口指定的部署匹配，草稿不能跨协议或跨模型使用", () => {
  const f = fixture();
  f.tab.value = "chat";
  f.model.value = "example/chat";
  f.all.value.push(row("second", "example/chat", "newer"));
  f.receiveDeploymentKey("second", "example/chat", "stale");
  assert.equal(f.apiKeyInput.value, "newer");
  f.tab.value = "audio";
  assert.equal(f.apiKeyInput.value, "");
});

test("已看到入口部署后，停用、过期、重签再停服均不回退到跳转前的密钥", () => {
  const f = fixture();
  f.receiveDeploymentKey("voice", "example/speech", "audio-only");
  assert.equal(f.apiKeyInput.value, "audio-only");
  f.all.value = [row("voice", "example/speech", undefined)];
  assert.equal(f.apiKeyInput.value, "");
  f.all.value = [row("voice", "example/speech", "rotated")];
  assert.equal(f.apiKeyInput.value, "rotated");
  f.all.value = [];
  assert.equal(f.apiKeyInput.value, "");
  assert.equal(f.saved.size, 0);
});

test("首次跳转尚未看到指定部署时只用随附密钥，列表到达后按指定卡跟随拆分", () => {
  const f = fixture();
  f.tab.value = "chat";
  f.model.value = "example/chat";
  f.receiveDeploymentKey("other", "example/chat", "shared");
  assert.equal(f.apiKeyInput.value, "shared");
  f.all.value.push(row("other", "example/chat", "split"));
  assert.equal(f.apiKeyInput.value, "split");
  f.all.value = [row("qa", "example/chat", "shared"), row("other", "example/chat", undefined)];
  assert.equal(f.apiKeyInput.value, "");
});

test("旧会话中可识别的部署值自动迁移，用户手选的值即使相同也保留", () => {
  const saved = new Map([[keySlot, "chat-only"]]);
  const f = fixture(saved);
  assert.equal(f.apiKeyInput.value, "audio-only");
  assert.equal(saved.size, 0);
  f.apiKeyInput.value = "chat-only";
  const reload = fixture(saved);
  assert.equal(reload.apiKeyInput.value, "chat-only");
  assert.ok(reload.canUseDeploymentKey.value);
  reload.useDeploymentKey();
  assert.equal(reload.apiKeyInput.value, "audio-only");
  assert.equal(saved.size, 0);
});

test("手动清除后刷新仍保持空白，选择跟随模型后再自动恢复", () => {
  const f = fixture();
  f.apiKeyInput.value = "";
  const reload = fixture(f.saved);
  assert.equal(reload.apiKeyInput.value, "");
  assert.ok(reload.canUseDeploymentKey.value);
  reload.useDeploymentKey();
  assert.equal(reload.apiKeyInput.value, "audio-only");
});

test("P1-58 吊销后部署缓存及手动槽均不得再选中旧密钥", () => {
  const f = fixture();
  f.apiKeyInput.value = "audio-only";
  f.receiveDeploymentKey("voice","example/speech","audio-only");
  f.invalidateKey({id:"a",raw_key:"audio-only"});
  assert.equal(f.apiKeyInput.value,"");
  assert.equal(f.saved.has(keySlot),false);
  f.all.value[0].gateway_access.api_key = "fresh";
  assert.equal(f.apiKeyInput.value,"fresh");
  f.invalidateKey({id:"b",raw_key:"chat-only"});
  assert.equal(f.apiKeyInput.value,"fresh");
});

test("34-P1-1 无明文的历史前后缀同时清理手动槽与一次性草稿",()=>{
  const f=fixture();
  const value="fixture-prefixLONG-MIDDLEtail";
  f.all.value=[];
  f.receiveDeploymentKey("voice","example/speech",value);
  f.apiKeyInput.value=value;
  f.invalidateKey({id:"a",key_prefix:"fixture-prefix...else"});
  assert.equal(f.saved.get(keySlot),value);
  f.invalidateKey({id:"a",key_prefix:"fixture-prefix...tail"});
  assert.equal(f.saved.has(keySlot),false);
  assert.equal(f.apiKeyInput.value,"");
});
