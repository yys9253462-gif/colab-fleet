// v2.2.69 前端热调思考强度/预算与试验场双首字耗时（首响 vs 正文首字）回归单测。
import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import vm from "node:vm";
import { fileURLToPath } from "node:url";
import * as vue from "vue";
import { createRequire } from "node:module";

const require = createRequire(import.meta.url);
const ts = require("typescript");

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const SRC = path.resolve(__dirname, "../src");

function readSrc(rel) {
  return fs.readFileSync(path.join(SRC, rel), "utf8");
}

function loadTs(rel, mocks = {}) {
  const source = readSrc(rel);
  const transpiled = ts.transpileModule(source, {
    compilerOptions: {
      module: ts.ModuleKind.CommonJS,
      target: ts.ScriptTarget.ES2022,
      esModuleInterop: true
    },
    fileName: rel
  }).outputText;
  const mod = { exports: {} };
  const localRequire = (spec) => {
    if (Object.prototype.hasOwnProperty.call(mocks, spec)) return mocks[spec];
    throw new Error(`测试桩缺少依赖：${spec}`);
  };
  vm.runInNewContext(transpiled, {
    exports: mod.exports,
    module: mod,
    require: localRequire,
    console,
    performance: globalThis.performance,
    TextDecoder,
    TextEncoder,
    setTimeout,
    clearTimeout,
    URLSearchParams,
    URL
  });
  return mod.exports;
}

function loadSfcSetup(rel, exposedNames, mocks = {}, macroStubs = {}) {
  const raw = readSrc(rel);
  const m = raw.match(/<script\s+setup\s+lang="ts">([\s\S]*?)<\/script>/);
  assert.ok(m, `${rel} 缺少 <script setup lang="ts">`);
  const body = `${m[1]}\nexport const __exposed = { ${exposedNames.join(", ")} };\n`;
  const transpiled = ts.transpileModule(body, {
    compilerOptions: {
      module: ts.ModuleKind.CommonJS,
      target: ts.ScriptTarget.ES2022,
      esModuleInterop: true
    },
    fileName: rel
  }).outputText;
  const mod = { exports: {} };
  const localRequire = (spec) => {
    if (Object.prototype.hasOwnProperty.call(mocks, spec)) return mocks[spec];
    if (spec === "lucide-vue-next") return new Proxy({}, { get: () => ({}) });
    if (spec.endsWith(".vue")) return {};
    throw new Error(`SFC 测试桩缺少依赖：${spec}`);
  };
  vm.runInNewContext(transpiled, {
    exports: mod.exports,
    module: mod,
    require: localRequire,
    console,
    defineProps: macroStubs.defineProps || (() => ({})),
    defineEmits: macroStubs.defineEmits || (() => () => {}),
    setTimeout,
    clearTimeout
  });
  return mod.exports.__exposed;
}

test("S69-WEB-01：热调弹窗回填/提交/校验 reasoning_effort 与 reasoning_budget 并在关闭思考时避免矛盾载荷", async () => {
  const requests = [];
  const scope = vue.effectScope();
  try {
    const props = vue.reactive({
      open: true,
      deployment: {
        id: "dep-muse-1",
        recipe_id: "model-muse-glimmer-15-30b-uncensored-gguf",
        model_name: "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF",
        tuning_protocol: "openai-chat",
        runtime_tuning: {
          thinking_mode: "on",
          reasoning_effort: "medium",
          reasoning_budget: 256
        }
      },
      hostNode: null
    });
    const modal = scope.run(() =>
      loadSfcSetup(
        "features/deployments/TuningReconfigureModal.vue",
        ["tuning", "errorText", "applyChatPreset", "handleSave"],
        {
          vue,
          "./tuningVoice": { canUseVoiceLibrary: () => false, persistedVoice: () => undefined },
          "@/shared/utils/format": { formatDeploymentNode: () => "", maskDeploymentText: (v) => v || "" },
          "../playground/audioCapabilities": {
            audioCapabilities: () => ({ speech: false, builtin: false, speed: false, steps: false, seed: false }),
            deploymentAudioProtocol: () => "openai-chat",
            validSpeaker: () => true
          },
          "../recipes/nodeSource": { CLOUD_DISK_SAFE_LIMIT_GB: 80, evaluateDiskBudget: () => ({ exceeds: false, referenceLimitGb: 80, message: "" }), isSshNode: () => false },
          "../recipes/useVramMatrix": { useVramMatrix: () => ({ result: vue.ref(null), loading: vue.ref(false), error: vue.ref(""), retry() {} }), describeEstimate: () => "" },
          "../recipes/vramEstimate": { CONTEXT_PRESETS: [], VRAM_SAFE_FRACTION: 0.92, formatQuantLabel: (v) => v, matchesContextPreset: () => false, nodeBudget: () => ({ required: 0, block: "" }) },
          "@/shared/stores/uiStore": { useUiStore: () => ({ notify() {}, privacyMask: false }) },
          "@/shared/api/client": {
            apiFetch: async (_url, opts) => {
              requests.push(opts.body);
              return { id: "dep-muse-1" };
            }
          }
        },
        { defineProps: () => props, defineEmits: () => () => {} }
      )
    );

    // 1. 回填已有思考强度与词元预算
    assert.equal(modal.tuning.reasoning_effort, "medium");
    assert.equal(modal.tuning.reasoning_budget, "256");

    // 2. 修改并保存合法值
    modal.tuning.reasoning_effort = "high";
    modal.tuning.reasoning_budget = "512";
    await modal.handleSave();
    assert.equal(requests.length, 1);
    assert.equal(requests[0].reasoning_effort, "high");
    assert.equal(requests[0].reasoning_budget, 512);

    // 3. 手改思考强度/预算必须清除预设高亮
    modal.applyChatPreset("coding");
    assert.equal(modal.tuning.preset, "coding");
    assert.equal(modal.tuning.reasoning_effort, "");
    assert.equal(modal.tuning.reasoning_budget, "");
    modal.tuning.reasoning_effort = "low";
    assert.equal(modal.tuning.preset, "");

    // 4. 非法词元预算拦截（-2 / 小数 / 超上限）
    modal.tuning.reasoning_budget = "-2";
    await modal.handleSave();
    assert.equal(requests.length, 1, "非法预算 -2 不得发出请求");
    assert.match(modal.errorText.value, /思考词元预算/);

    // 5. 关闭思考（thinking_mode=off）时不得发送矛盾的 reasoning_effort / reasoning_budget
    modal.tuning.thinking_mode = "off";
    modal.tuning.reasoning_effort = "high";
    modal.tuning.reasoning_budget = "512";
    await modal.handleSave();
    assert.equal(requests.length, 2);
    assert.equal(requests[1].thinking_mode, "off");
    assert.equal(requests[1].reasoning_effort, undefined);
    assert.equal(requests[1].reasoning_budget, undefined);
  } finally {
    scope.stop();
  }
});

test("S69-WEB-02：试验场流式解析区分首响（首个思考词元）与正文首字，无思考场景保持单一首字耗时", async () => {
  const { readChatReply } = loadTs("features/playground/chatReply.ts");
  const enc = new TextEncoder();

  // 1. 思考先行 + 350ms 后出正文
  const stream = new ReadableStream({
    async start(controller) {
      controller.enqueue(enc.encode('data: {"choices":[{"delta":{"reasoning_content":"先梳理题意"}}]}\n\n'));
      await new Promise((r) => setTimeout(r, 350));
      controller.enqueue(enc.encode('data: {"choices":[{"delta":{"content":"你好，我是模型。"},"finish_reason":"stop"}]}\n\n'));
      controller.enqueue(enc.encode("data: [DONE]\n\n"));
      controller.close();
    }
  });
  const res = new Response(stream, { headers: { "content-type": "text/event-stream" } });
  const msg = { id: "m1", role: "assistant", content: "" };
  const started = performance.now();
  await readChatReply(res, msg, started, () => {});
  assert.ok(typeof msg.firstEventMs === "number" && msg.firstEventMs >= 0, "应记录首个思考词元首响时间");
  assert.ok(typeof msg.firstTokenMs === "number" && msg.firstTokenMs - msg.firstEventMs >= 250, "正文首字应明显晚于思考首响");

  // 2. 无思考直出正文：firstEventMs 与 firstTokenMs 同步记录且相等
  const fastStream = new ReadableStream({
    start(controller) {
      controller.enqueue(enc.encode('data: {"choices":[{"delta":{"content":"秒回！"},"finish_reason":"stop"}]}\n\n'));
      controller.enqueue(enc.encode("data: [DONE]\n\n"));
      controller.close();
    }
  });
  const fastMsg = { id: "m2", role: "assistant", content: "" };
  await readChatReply(new Response(fastStream, { headers: { "content-type": "text/event-stream" } }), fastMsg, performance.now(), () => {});
  assert.equal(fastMsg.firstEventMs, fastMsg.firstTokenMs);

  // 3. ChatPanel.vue 模板包含双首字遥测（首响 + 正文首字）
  const panelSrc = readSrc("features/playground/ChatPanel.vue");
  assert.match(panelSrc, /首响 \{\{ \(msg\.firstEventMs \/ 1000\)\.toFixed\(2\) \} 秒|首响 \{\{ \(msg\.firstEventMs \/ 1000\)\.toFixed\(2\) \}\} 秒/);
  assert.match(panelSrc, /正文首字 \{\{ \(msg\.firstTokenMs \/ 1000\)\.toFixed\(2\) \}\} 秒/);
});
