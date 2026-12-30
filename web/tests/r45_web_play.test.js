// 统一修复波次 2A（审查报告 #1640）：前端试验场模块全部 13 项（5 项 P1 + 8 项 P2）真实行为回归测试
import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { runInNewContext } from "node:vm";
import ts from "typescript";
import * as vue from "vue";
import { parse as parseSfc, compileTemplate } from "vue/compiler-sfc";
import { renderToString } from "vue/server-renderer";
import { readChatReply, mergeToolCalls } from "../src/features/playground/chatReply.ts";
import { modelFetch } from "../src/features/playground/modelFetch.ts";
import { classifyPlaygroundError } from "../src/features/playground/errorGuidance.ts";
import { parseMarkdown, parseMarkdownIncremental } from "../src/features/playground/chatMarkdown.ts";
import * as codeHighlightMod from "../src/features/playground/codeHighlight.ts";
import * as errorGuidanceMod from "../src/features/playground/errorGuidance.ts";
import * as formatUtil from "../src/shared/utils/format.ts";
import * as safeUrlUtil from "../src/shared/utils/safeUrl.ts";
import { gatewayKeyPath } from "../src/features/playground/gatewayKeyPolicy.ts";

const readSrc = (rel) => readFileSync(new URL("../src/" + rel, import.meta.url), "utf8");

const iconStub = vue.defineComponent({ name: "IconStub", render: () => null });
const iconProxy = new Proxy({}, { get: () => iconStub });
const passthroughComponent = (name) =>
  vue.defineComponent({
    name,
    inheritAttrs: false,
    setup(_, { slots, attrs }) {
      return () => vue.h("div", { "data-stub": name, ...attrs }, slots.default ? slots.default() : []);
    }
  });

function runTranspiled(code, imports = {}, globals = {}) {
  const exports = {};
  const { outputText } = ts.transpileModule(code, {
    compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.CommonJS }
  });
  runInNewContext(outputText, {
    console,
    Date,
    Math,
    Number,
    String,
    Array,
    Object,
    Set,
    Map,
    WeakMap,
    RegExp,
    Error,
    Promise,
    URL,
    URLSearchParams,
    Blob,
    Headers,
    Response,
    ReadableStream,
    TextEncoder,
    TextDecoder,
    DOMException,
    Event,
    EventTarget,
    AbortController,
    AbortSignal,
    performance,
    setTimeout,
    clearTimeout,
    setInterval,
    clearInterval,
    ...globals,
    exports,
    require(name) {
      if (Object.hasOwn(imports, name)) return imports[name];
      if (name === "@/shared/lazyModule") return { lazyModule: (_n, load) => load };
      if (name === "@/shared/stores/authStore") return { useAuthStore: () => vue.reactive({ runtimeMode: "live" }) };
      if (name === "lucide-vue-next") return iconProxy;
      if (name.endsWith(".css")) return {};
      if (name.endsWith(".vue")) return passthroughComponent(name.split("/").pop());
      throw new Error("行为测试缺少依赖：" + name);
    }
  });
  return exports;
}

function loadTs(rel, imports = {}, globals = {}) {
  return runTranspiled(readSrc(rel), imports, globals);
}

const audioCapsMod = loadTs("features/playground/audioCapabilities.ts", {
  "./kokoroSpeakers": loadTs("features/playground/kokoroSpeakers.ts")
});
const videoCapsMod = loadTs("features/playground/videoCapabilities.ts");

function loadSfcSetup(rel, extraExportNames, imports = {}, globals = {}) {
  const raw = readSrc(rel);
  const { descriptor } = parseSfc(raw, { filename: rel });
  const scriptContent = descriptor.scriptSetup?.content ?? descriptor.script?.content ?? "";
  const exportLine = extraExportNames.length ? `\nexport { ${extraExportNames.join(", ")} };\n` : "";
  return runTranspiled(scriptContent + exportLine, imports, globals);
}

function compileSfcComponent(rel, imports = {}, components = {}, extraBindings = {}) {
  const raw = readSrc(rel);
  const { descriptor } = parseSfc(raw, { filename: rel });
  const compiled = compileTemplate({
    source: descriptor.template?.content || "",
    filename: rel,
    id: rel.replace(/[^a-zA-Z0-9]/g, "_")
  });
  if (compiled.errors.length > 0) {
    throw new Error(`模板编译失败(${rel})：${compiled.errors.join("; ")}`);
  }
  const tplExports = runTranspiled(compiled.code, { vue });
  const scriptContent = descriptor.scriptSetup?.content ?? "";
  return vue.defineComponent({
    name: rel.split("/").pop()?.replace(/\.vue$/, "") || "TestSfc",
    components: {
      ChevronDown: iconStub,
      ChevronUp: iconStub,
      ListOrdered: iconStub,
      ...components
    },
    props: Object.keys(components.__propDefs || {}),
    setup(props, ctx) {
      const resolvedProps = new Proxy(props, {
        get(target, key) {
          return Reflect.get(target, key);
        }
      });
      const localNames = Array.from(scriptContent.matchAll(/^(?:const|let|function)\s+([A-Za-z0-9_]+)/gm))
        .map((m) => m[1])
        .filter((n, idx, arr) => arr.indexOf(n) === idx && !["props", "emit"].includes(n));
      const bound = runTranspiled(
        scriptContent + `\nexport const __bindings = { ${localNames.join(", ")} };`,
        { vue, ...imports },
        {
          defineProps: () => resolvedProps,
          withDefaults: (_d, defaults) =>
            new Proxy(resolvedProps, {
              get(target, key) {
                const v = Reflect.get(target, key);
                return v === undefined && Object.hasOwn(defaults, key) ? defaults[key] : v;
              }
            }),
          defineEmits: () => ctx.emit
        }
      );
      return { props: resolvedProps, ...extraBindings, ...bound.__bindings };
    },
    render: tplExports.render
  });
}

function sseFrame(payload) {
  return `data: ${typeof payload === "string" ? payload : JSON.stringify(payload)}\n\n`;
}

function createChatPanelFixture(overrides = {}) {
  const props = vue.reactive({
    model: "test-llm",
    apiKey: "sk-nexus-fake-0000",
    issuingKey: false,
    canUseDeploymentKey: false,
    prefillPrompt: null,
    ...(overrides.props || {})
  });
  const captured = { requests: [], archives: [], notices: [], signals: [] };
  const frames = new Map();
  let nextFrame = 0;

  const scope = vue.effectScope();
  const panel = scope.run(() =>
    loadSfcSetup(
      "features/playground/ChatPanel.vue",
      [
        "messages",
        "inputText",
        "systemPrompt",
        "temperatureInput",
        "topPInput",
        "maxTokensInput",
        "streaming",
        "errorText",
        "missingKeyError",
        "editingMsgId",
        "editingDraft",
        "contextStats",
        "settledHistoryStats",
        "validateSendPreconditions",
        "sendMessage",
        "stopStreaming",
        "regenerateLastAssistant",
        "commitEditAndResend"
      ],
      {
        vue: { ...vue, onMounted: () => {}, onActivated: () => {}, onDeactivated: () => {}, onBeforeUnmount: () => {} },
        "./modelFetch": {
          modelFetch:
            overrides.modelFetch ||
            (async (_url, options) => {
              captured.signals.push(options.signal);
              captured.requests.push(JSON.parse(String(options.body)));
              return new Response(
                sseFrame({ choices: [{ delta: { content: "正常回答" }, finish_reason: "stop" }] }) + "data: [DONE]\n\n",
                { headers: { "Content-Type": "text/event-stream" } }
              );
            })
        },
        "@/shared/api/client": { resolveApiUrl: (p) => p },
        "@/shared/stores/uiStore": { useUiStore: () => ({ notify: (...args) => captured.notices.push(args) }) },
        "@/shared/utils/friendlyErrors": {
          translateHttpError: (_status, _parsed, raw) => raw || "请求失败",
          translateNetworkError: (err) => (err instanceof Error ? err.message : String(err))
        },
        "./archiveResult": { archiveNodeId: () => undefined },
        "./chatReply": overrides.chatReplyMod || { readChatReply },
        "./useChatExport": {
          formatToolArgs: (t) => t,
          useChatExport: () => ({ copiedAll: vue.ref(false), copyAllMarkdown: async () => {}, exportMarkdown: () => {} })
        }
      },
      {
        window: {
          requestAnimationFrame: (fn) => {
            const id = ++nextFrame;
            frames.set(id, fn);
            return id;
          },
          cancelAnimationFrame: (id) => frames.delete(id),
          addEventListener: () => {},
          removeEventListener: () => {}
        },
        requestAnimationFrame: (fn) => {
          const id = ++nextFrame;
          frames.set(id, fn);
          return id;
        },
        cancelAnimationFrame: (id) => frames.delete(id),
        defineProps: () => props,
        defineEmits: () => (ev, payload) => {
          if (ev === "archive") captured.archives.push(payload);
        }
      }
    )
  );
  const flushFrames = () => {
    for (const [id, fn] of Array.from(frames.entries())) {
      frames.delete(id);
      fn();
    }
  };
  return { panel, props, captured, scope, flushFrames };
}

test("P1-1：流内错误在 finally 取消未读完读取器释放锁、清除空闲定时器，ChatPanel 异常分支主动中止连接", async () => {
  // 1) 验证 readChatReply + modelFetch：流内 chunk.error 立即取消底层流、释放锁并清除空闲超时定时器
  let upstreamCanceled = false;
  let idleTimeoutAborted = false;
  const externalCtrl = new AbortController();
  const res = await modelFetch(
    "/v1/chat/completions",
    { method: "POST", signal: externalCtrl.signal },
    80,
    async (_url, opts) => {
      opts.signal.addEventListener("abort", () => {
        if (opts.signal.reason?.name === "TimeoutError") idleTimeoutAborted = true;
      });
      return new Response(
        new ReadableStream({
          start(controller) {
            const enc = new TextEncoder();
            controller.enqueue(enc.encode(sseFrame({ error: { message: "上游流内报错" } })));
            // 刻意不关闭底层流，模拟长连接悬空场景
          },
          cancel() {
            upstreamCanceled = true;
          }
        }),
        { headers: { "Content-Type": "text/event-stream" } }
      );
    }
  );

  const msg = { content: "" };
  await assert.rejects(readChatReply(res, msg, performance.now(), () => {}), /上游流内报错/);
  assert.equal(upstreamCanceled, true, "流内错误必须取消底层流读取器");
  assert.equal(res.body.locked, false, "异常退出后必须释放读取器锁");
  // 等待超过空闲超时阈值 80ms，确认 modelFetch 定时器已被 release 清理
  await new Promise((resolve) => setTimeout(resolve, 130));
  assert.equal(idleTimeoutAborted, false, "空闲定时器必须已清理，不得在流取消后再次触发超时");

  // 2) 验证 ChatPanel.vue 异常分支主动调用 myCtrl.abort()
  const { panel, captured, scope } = createChatPanelFixture({
    modelFetch: async (_url, options) => {
      captured.signals.push(options.signal);
      return new Response(
        new ReadableStream({
          start(controller) {
            controller.enqueue(new TextEncoder().encode(sseFrame({ error: { message: "流内故障" } })));
          }
        }),
        { headers: { "Content-Type": "text/event-stream" } }
      );
    }
  });
  try {
    await panel.sendMessage("触发流内错误");
    assert.equal(captured.signals.length, 1);
    assert.equal(captured.signals[0].aborted, true, "ChatPanel 异常分支必须调用 myCtrl.abort() 断开底层连接");
    assert.match(panel.errorText.value, /流内故障/);
  } finally {
    scope.stop();
  }
});

test("P1-2：mergeToolCalls 拒绝非整数与越界索引，省略索引按编号复用或追加至末尾槽位", () => {
  // 1) 非法索引绝不崩溃、绝不扩容卡死，且全非法时不留下空数组
  const invalidMsg = { content: "" };
  mergeToolCalls(invalidMsg, [
    { index: 1.5, id: "bad-float", function: { name: "x", arguments: "{}" } },
    { index: -1, id: "bad-neg", function: { name: "y", arguments: "{}" } },
    { index: Number.NaN, id: "bad-nan", function: { name: "z", arguments: "{}" } },
    { index: Number.POSITIVE_INFINITY, id: "bad-inf", function: { name: "w", arguments: "{}" } },
    { index: 64, id: "bad-64", function: { name: "cap", arguments: "{}" } },
    { index: 1_000_000, id: "bad-huge", function: { name: "huge", arguments: "{}" } }
  ]);
  assert.equal(invalidMsg.toolCalls, undefined);

  // 2) 省略 index：有 id 优先复用或新建，无 id 合并至末尾已有槽位
  const omitMsg = { content: "" };
  mergeToolCalls(omitMsg, [
    { id: "call_alpha", function: { name: "search", arguments: '{"q":' } },
    { function: { arguments: '"星穹"' } },
    { function: { arguments: "}" } },
    { id: "call_beta", function: { name: "calc", arguments: '{"n":' } },
    { function: { arguments: "2}" } },
    { id: "call_alpha", function: { arguments: "/*end*/" } }
  ]);
  assert.deepEqual(omitMsg.toolCalls, [
    { id: "call_alpha", name: "search", argumentsText: '{"q":"星穹"}/*end*/' },
    { id: "call_beta", name: "calc", argumentsText: '{"n":2}' }
  ]);

  // 3) 合法索引 0 和 63 均可正常写入
  const edgeMsg = { content: "" };
  mergeToolCalls(edgeMsg, [{ index: 63, id: "edge", function: { name: "ok", arguments: "{}" } }]);
  assert.equal(edgeMsg.toolCalls.length, 64);
  assert.equal(edgeMsg.toolCalls[63].id, "edge");
});

test("P1-3：重生成与原位编辑重发先执行前置校验，校验不通过绝不销毁历史对话", async () => {
  const { panel, props, captured, scope } = createChatPanelFixture();
  try {
    panel.messages.value = [
      { id: "u-1", role: "user", content: "第一问" },
      { id: "a-1", role: "assistant", content: "第一答" },
      { id: "u-2", role: "user", content: "第二问" },
      { id: "a-2", role: "assistant", content: "第二答" }
    ];

    // 密钥清空时触发重生成：必须被拦截且历史 4 条完整无损
    props.apiKey = "";
    panel.regenerateLastAssistant();
    assert.equal(captured.requests.length, 0);
    assert.equal(panel.messages.value.length, 4);
    assert.equal(panel.messages.value[3].content, "第二答");
    assert.equal(panel.missingKeyError.value, true);

    // 采样温度越界时触发原位编辑重发：必须保留后续多轮与编辑态
    props.apiKey = "sk-nexus-fake-0000";
    panel.temperatureInput.value = 3.5;
    panel.editingMsgId.value = "u-1";
    panel.editingDraft.value = "修改后的第一问";
    panel.commitEditAndResend(0);
    assert.equal(captured.requests.length, 0);
    assert.equal(panel.messages.value.length, 4);
    assert.equal(panel.messages.value[0].content, "第一问");
    assert.equal(panel.editingMsgId.value, "u-1");
    assert.match(panel.errorText.value, /采样温度/);

    // 恢复合法参数后：重生成与原位编辑均能正常发包
    panel.temperatureInput.value = "";
    panel.regenerateLastAssistant();
    await new Promise((resolve) => setTimeout(resolve, 20));
    assert.equal(captured.requests.length, 1);
    assert.equal(panel.messages.value[3].content, "正常回答");

    panel.editingMsgId.value = "u-1";
    panel.editingDraft.value = "修改后的第一问";
    panel.commitEditAndResend(0);
    await new Promise((resolve) => setTimeout(resolve, 20));
    assert.equal(captured.requests.length, 2);
    assert.equal(panel.messages.value.length, 2);
    assert.equal(panel.messages.value[0].content, "修改后的第一问");
  } finally {
    scope.stop();
  }
});

test("P1-4 & P2-12：首屏自动校正模态保留预填/音色/一次性密钥；切页重置手输态、双模计数、多卡去重与历史复用一致", async () => {
  const sessionMap = new Map();
  const usePlaygroundKeyMod = loadTs("features/playground/usePlaygroundKey.ts", {
    vue,
    "@/shared/utils/safeStorage": {
      safeSession: {
        getItem: (k) => sessionMap.get(k) ?? null,
        setItem: (k, v) => sessionMap.set(k, v),
        removeItem: (k) => sessionMap.delete(k)
      }
    }
  });

  const route = vue.reactive({ query: {} });
  const replacedQueries = [];
  const depsData = vue.ref(undefined);
  const depsLoading = vue.ref(true);
  const depsFetching = vue.ref(true);
  const depsSuccess = vue.ref(false);
  let draftPayload = {
    deploymentId: "dep-vox-1",
    model: "openbmb/VoxCPM2",
    prompt: "保留的预填台词",
    voiceId: "voice-42",
    apiKey: "sk-once-deploy-key"
    // 刻意不传 modality，模拟首屏先落默认 chat 后异步校正为 audio
  };

  let mountedHook = null;
  const scope = vue.effectScope();
  const page = scope.run(() =>
    loadSfcSetup(
      "features/playground/PlaygroundPage.vue",
      [
        "activeTab",
        "selectedModel",
        "customModelMode",
        "prefillPrompt",
        "prefillLang",
        "apiKeyInput",
        "countsByTab",
        "onlineModelOptions",
        "selectedDep",
        "switchTab",
        "handleReuseTask"
      ],
      {
        vue: {
          ...vue,
          onMounted: (fn) => {
            mountedHook = fn;
          },
          defineAsyncComponent: () => passthroughComponent("AsyncStub")
        },
        "vue-router": {
          useRoute: () => route,
          useRouter: () => ({
            replace: ({ query }) => {
              replacedQueries.push({ ...query });
              route.query = { ...query };
            },
            push: () => {}
          })
        },
        "@tanstack/vue-query": {
          useQuery: (opts) => {
            if (opts?.queryKey?.[0] === "playground-tasks") {
              return { data: vue.ref({ items: [] }), isFetching: vue.ref(false), error: vue.ref(null), refetch: () => {} };
            }
            return {
              data: depsData,
              isLoading: depsLoading,
              isFetching: depsFetching,
              isSuccess: depsSuccess,
              refetch: () => {}
            };
          },
          useMutation: (o) => ({ ...o, isPending: vue.ref(false), mutate: () => {} }),
          useQueryClient: () => ({ invalidateQueries: () => {} })
        },
        "@/shared/lazyModule": { lazyModule: (_n, fn) => fn },
        "@/shared/api/deploymentList": { deploymentListQuery: () => ({ queryKey: ["recipe-deployments"] }) },
        "@/shared/api/client": { apiFetch: async () => ({}) },
        "@/shared/stores/uiStore": { useUiStore: () => ({ notify: () => {}, toasts: [], privacyMask: false }) },
        "@/shared/stores/draftStore": {
          useDraftStore: () => ({
            consumePlaygroundDraft: () => {
              const d = draftPayload;
              draftPayload = null;
              return d;
            },
            setDeployNodeDraft: () => {}
          })
        },
        "@/shared/utils/format": formatUtil,
        "./usePlaygroundKey": usePlaygroundKeyMod,
        "./audioCapabilities": audioCapsMod
      },
      { window: { scrollTo: () => {} } }
    )
  );

  try {
    mountedHook();
    await vue.nextTick();
    assert.equal(page.activeTab.value, "chat");
    // 等待部署校正期间，地址栏不得提前擦除 voiceId
    assert.equal(route.query.voiceId, "voice-42");
    assert.equal(page.prefillPrompt.value?.text, "保留的预填台词");
    assert.equal(page.apiKeyInput.value, "sk-once-deploy-key");

    // 异步拉回部署列表：含 VoxCPM2（audio）、2 张同名对话卡、1 张支持转写的双模自定义音频卡
    depsData.value = {
      items: [
        {
          id: "dep-vox-1",
          model_name: "openbmb/VoxCPM2",
          status: "running",
          gateway_access: { protocol: "openai-audio-speech", api_key: "" }
        },
        {
          id: "dep-chat-1",
          model_name: "qwen/Qwen3-32B",
          status: "running",
          gateway_access: { protocol: "openai-chat", api_key: "sk-chat-1" }
        },
        {
          id: "dep-chat-2",
          model_name: "qwen/Qwen3-32B",
          status: "running",
          gateway_access: { protocol: "openai-chat", api_key: "sk-chat-2" }
        },
        {
          id: "dep-dual-audio",
          model_name: "custom/omni-audio",
          recipe_id: "recipe-custom-audio",
          status: "running",
          gateway_access: { protocol: "openai-audio", api_key: "sk-omni" }
        }
      ]
    };
    depsLoading.value = false;
    depsFetching.value = false;
    depsSuccess.value = true;
    await vue.nextTick();

    // P1-4 校验：自动校正到 audio 后，预填提示词、音色、地址栏 voiceId 与一次性部署密钥全部完好保留
    assert.equal(page.activeTab.value, "audio");
    assert.equal(page.prefillPrompt.value?.text, "保留的预填台词");
    assert.equal(page.prefillPrompt.value?.params?.voice_selection, "saved:voice-42");
    assert.equal(route.query.voiceId, "voice-42");
    assert.equal(page.apiKeyInput.value, "sk-once-deploy-key");

    // P2-12 ② 双模音频计数同时计入 audio 与 transcription
    assert.equal(page.countsByTab.value.audio, 2);
    assert.equal(page.countsByTab.value.transcription, 1);

    // P2-12 ③ 多卡同名去重并记录实例数；带前后空格仍能匹配 selectedDep
    const chatOpt = page.onlineModelOptions.value.find((o) => o.modelName === "qwen/Qwen3-32B");
    assert.equal(chatOpt?.count, 2);
    assert.equal(page.onlineModelOptions.value.length, 3);
    page.selectedModel.value = "  qwen/Qwen3-32B  ";
    assert.equal(page.selectedDep.value?.model_name, "qwen/Qwen3-32B");

    // P2-12 ① 用户主动切页时清空预填并重置 customModelMode
    page.customModelMode.value = true;
    page.switchTab("chat");
    await vue.nextTick();
    assert.equal(page.activeTab.value, "chat");
    assert.equal(page.customModelMode.value, false);
    assert.equal(page.prefillPrompt.value, null);
    assert.equal(page.apiKeyInput.value, "sk-chat-1");

    // P2-12 ④ 历史复用仅对 rawType === "audio" 按模型名判为转写，含 whisper 词根的 chat 记录仍回对话页并保留提示词
    page.handleReuseTask({
      id: "task-chat-whisper",
      task_type: "chat",
      model: "whisper-assistant-chat",
      prompt: "帮我总结这段会议纪要",
      params: { temperature: 0.3 }
    });
    assert.equal(page.activeTab.value, "chat");
    assert.equal(page.prefillPrompt.value?.text, "帮我总结这段会议纪要");

    page.handleReuseTask({
      id: "task-audio-whisper",
      task_type: "audio",
      model: "openai/whisper-large-v3",
      prompt: "录音文件",
      params: { language: "zh" }
    });
    assert.equal(page.activeTab.value, "transcription");
    assert.equal(page.prefillLang.value?.language, "zh");
  } finally {
    scope.stop();
  }
});

test("P1-5：contextStats 剔除不随请求发送的思考链，且按键与流式更新末条不重算已定稿历史", () => {
  const { panel, scope } = createChatPanelFixture();
  try {
    const longReasoning = "深度推演过程".repeat(800);
    panel.messages.value = [
      { id: "u-1", role: "user", content: "你好世界" },
      { id: "a-1", role: "assistant", content: "测试回答", reasoning: longReasoning }
    ];
    const baseStats = panel.contextStats.value;
    // 不应把 4800 字 reasoning 算入上下文字符数
    assert.equal(baseStats.chars, "你好世界".length + "测试回答".length);
    assert.ok(baseStats.tokens < 30, `思考链不应抬高词元估算，实际=${baseStats.tokens}`);

    // 按键修改 inputText 时，已定稿历史统计对象引用保持完全不变（未重新遍历历史）
    const settledBeforeKey = panel.settledHistoryStats.value;
    panel.inputText.value = "新增输入内容";
    assert.equal(panel.settledHistoryStats.value, settledBeforeKey);
    assert.equal(panel.contextStats.value.chars, baseStats.chars + "新增输入内容".length);

    // 流式更新末条回复时，已定稿历史统计对象引用保持完全不变
    const tail = vue.reactive({ id: "a-2", role: "assistant", content: "首", reasoning: "正在想" });
    panel.streaming.value = true;
    panel.messages.value.push(tail);
    const settledDuringStream = panel.settledHistoryStats.value;
    tail.content += "字不断增长";
    tail.reasoning += "更多思考链";
    assert.equal(panel.settledHistoryStats.value, settledDuringStream);
    assert.equal(
      panel.contextStats.value.chars,
      baseStats.chars + "新增输入内容".length + "首字不断增长".length
    );
  } finally {
    scope.stop();
  }
});

test("P2-6：多轮续聊保留仅含工具调用的助手消息结构与非空摘要，过滤无正文无工具的空助手气泡", async () => {
  const { panel, captured, scope } = createChatPanelFixture();
  try {
    panel.messages.value = [
      { id: "u-1", role: "user", content: "查北京天气" },
      {
        id: "a-1",
        role: "assistant",
        content: "",
        toolCalls: [{ id: "call_weather_1", name: "getWeather", argumentsText: '{"city":"北京"}' }]
      },
      { id: "a-empty", role: "assistant", content: "", reasoning: "中断的思考" }
    ];
    await panel.sendMessage("明天呢");
    assert.equal(captured.requests.length, 1);
    const sent = captured.requests[0].messages;
    assert.equal(sent.length, 3);
    assert.equal(sent[0].content, "查北京天气");
    assert.equal(sent[1].role, "assistant");
    assert.ok(sent[1].content.includes("getWeather"), "仅含工具调用的助手消息需补齐非空结构化摘要");
    assert.deepEqual(sent[1].tool_calls, [
      { id: "call_weather_1", type: "function", function: { name: "getWeather", arguments: '{"city":"北京"}' } }
    ]);
    assert.equal(sent[2].content, "明天呢");
  } finally {
    scope.stop();
  }
});

test("P2-7：纯空白正文不冻结思考耗时与折叠，异常中断标 interrupted，主动停止同步冲刷挂起前缀并补算思考耗时", async () => {
  // 1) 纯空白正文分片不提前结束思考
  let releaseSecond = null;
  const gate = new Promise((resolve) => {
    releaseSecond = resolve;
  });
  const enc = new TextEncoder();
  const msg = { content: "", reasoningOpen: true };
  let stage = 0;
  const res = new Response(
    new ReadableStream({
      async pull(controller) {
        stage += 1;
        if (stage === 1) {
          controller.enqueue(
            enc.encode(
              sseFrame({ choices: [{ delta: { reasoning_content: "第一步推导" } }] }) +
                sseFrame({ choices: [{ delta: { content: "\n   \t" } }] })
            )
          );
          return;
        }
        if (stage === 2) {
          await gate;
          controller.enqueue(
            enc.encode(
              sseFrame({ choices: [{ delta: { reasoning_content: "第二步推导" } }] }) +
                sseFrame({ choices: [{ delta: { content: "最终结论" }, finish_reason: "stop" }] }) +
                "data: [DONE]\n\n"
            )
          );
          controller.close();
        }
      }
    }),
    { headers: { "Content-Type": "text/event-stream" } }
  );
  const donePromise = readChatReply(res, msg, performance.now(), () => {});
  await new Promise((resolve) => setTimeout(resolve, 20));
  assert.equal(msg.isThinking, true, "纯空白正文不得提前结束思考态");
  assert.equal(msg.reasoningOpen, true, "纯空白正文不得提前折叠思考块");
  assert.equal(msg.thinkingMs, undefined, "纯空白正文不得提前冻结思考耗时");
  releaseSecond();
  await donePromise;
  assert.equal(msg.isThinking, false);
  assert.equal(msg.reasoningOpen, false);
  assert.ok(msg.thinkingMs >= 100);
  assert.equal(msg.reasoning, "第一步推导第二步推导");

  // 2) 异常中断同样标记 interrupted = true
  const errFix = createChatPanelFixture({
    modelFetch: async () =>
      new Response(
        sseFrame({ choices: [{ delta: { reasoning_content: "思考一半" } }] }) +
          sseFrame({ error: { message: "连接断开" } }),
        { headers: { "Content-Type": "text/event-stream" } }
      )
  });
  try {
    await errFix.panel.sendMessage("测异常中断");
    const assistant = errFix.panel.messages.value[1];
    assert.equal(assistant.isThinking, false);
    assert.equal(assistant.interrupted, true, "流异常中断后必须标记 interrupted=true，避免显示已完成");
  } finally {
    errFix.scope.stop();
  }

  // 3) 主动停止同步冲刷挂起前缀并补算 thinkingMs
  let releaseHold = null;
  const stopFix = createChatPanelFixture({
    modelFetch: async (_url, opts) =>
      new Response(
        new ReadableStream({
          start(controller) {
            controller.enqueue(enc.encode(sseFrame({ choices: [{ delta: { content: "<think>正在推演</th" } }] })));
            opts.signal.addEventListener("abort", () => {
              controller.error(opts.signal.reason || new DOMException("aborted", "AbortError"));
            });
          },
          pull() {
            return new Promise((resolve) => {
              releaseHold = resolve;
            });
          }
        }),
        { headers: { "Content-Type": "text/event-stream" } }
      )
  });
  try {
    const req = stopFix.panel.sendMessage("测主动停止");
    await new Promise((resolve) => setTimeout(resolve, 25));
    stopFix.panel.stopStreaming();
    const assistant = stopFix.panel.messages.value[1];
    assert.equal(assistant.reasoning, "正在推演</th", "主动停止必须同步冲刷尾部挂起前缀");
    assert.ok(typeof assistant.thinkingMs === "number" && assistant.thinkingMs >= 100, "主动停止必须补算 thinkingMs");
    assert.equal(assistant.interrupted, true);
    assert.equal(assistant.isThinking, false);
    if (releaseHold) releaseHold();
    await req;
  } finally {
    stopFix.scope.stop();
  }
});

test("P2-8：非流式响应媒体类型不区分大小写，非结构化事件流错误帧被保留呈现", async () => {
  const upperJson = new Response(JSON.stringify({ choices: [{ message: { content: "大写媒体类型响应" } }] }), {
    headers: { "Content-Type": "Application/JSON; Charset=UTF-8" }
  });
  const msg1 = { content: "" };
  await readChatReply(upperJson, msg1, performance.now(), () => {});
  assert.equal(msg1.content, "大写媒体类型响应");

  const rawErrStream = new Response("event: error\ndata: 上游推理节点内存不足\n\n", {
    headers: { "Content-Type": "text/event-stream" }
  });
  await assert.rejects(readChatReply(rawErrStream, { content: "" }, performance.now(), () => {}), /上游推理节点内存不足/);

  const plainErrStream = new Response("data: 502 Bad Gateway: upstream reset\n\n", {
    headers: { "Content-Type": "text/event-stream" }
  });
  await assert.rejects(readChatReply(plainErrStream, { content: "" }, performance.now(), () => {}), /502 Bad Gateway/);
});

test("P2-9：parseMarkdown 预计算行数与增量块复用，表格表头与单元格支持全量内联格式渲染", async () => {
  // 1) 预计算 lineCount 与 closed，且 ChatMarkdownView 不再保留重复 countCodeLines 调用
  const fullDoc = [
    "# 标题一",
    "",
    "```python",
    "a = 1",
    "b = 2",
    "print(a + b)",
    "```",
    "",
    "| **表头** *斜* ~~删~~ `代码` [链接](https://example.test/h) | 第二列 |",
    "| --- | --- |",
    "| ~~已废弃~~ *斜体* **粗体** `cfg` [文档](https://example.test/d) | 普通文本 |",
    "",
    "结尾段落"
  ].join("\n");

  const parsed = parseMarkdown(fullDoc);
  const codeBlock = parsed.find((b) => b.kind === "code");
  assert.equal(codeBlock?.lineCount, 3);
  assert.equal(codeBlock?.closed, true);
  assert.doesNotMatch(readSrc("features/playground/ChatMarkdownView.vue"), /countCodeLines\(/);

  // 2) 流式增量解析：已闭合稳定块复用同一引用，最终结果与全量解析严格一致
  let state = null;
  let stableCodeRef = null;
  for (let i = 1; i <= fullDoc.length; i += 7) {
    const slice = fullDoc.slice(0, i);
    state = parseMarkdownIncremental(slice, state);
    if (!stableCodeRef && state.blocks.length >= 3 && state.blocks[1]?.kind === "code" && state.blocks[1].closed) {
      stableCodeRef = state.blocks[1];
    }
  }
  state = parseMarkdownIncremental(fullDoc, state);
  assert.deepEqual(state.blocks, parsed);
  assert.equal(state.blocks[1], stableCodeRef, "已闭合前序块在流式追加时必须复用对象引用");

  // 3) 真实渲染表格表头与单元格，验证 em / del / link / code / strong 全部落地
  const InlineComp = compileSfcComponent(
    "features/playground/ChatMarkdownInline.vue",
    {},
    { __propDefs: { nodes: {}, codeClass: {}, strongClass: {} } }
  );
  const HighlightComp = compileSfcComponent(
    "features/playground/HighlightedCodeBlock.vue",
    { "./codeHighlight": codeHighlightMod },
    { __propDefs: { code: {}, lang: {}, showLineNumbers: {}, wrapLines: {}, maxLines: {}, plain: {} } },
    { TOKEN_COLOR_CLASS: codeHighlightMod.TOKEN_COLOR_CLASS }
  );
  const MarkdownComp = compileSfcComponent(
    "features/playground/ChatMarkdownView.vue",
    {
      "./chatMarkdown": { parseMarkdownIncremental },
      "./codeHighlight": codeHighlightMod,
      "./HighlightedCodeBlock.vue": HighlightComp,
      "./ChatMarkdownInline.vue": InlineComp,
      "@/shared/components/CopyButton.vue": passthroughComponent("CopyButton")
    },
    {
      HighlightedCodeBlock: HighlightComp,
      ChatMarkdownInline: InlineComp,
      CopyButton: passthroughComponent("CopyButton"),
      __propDefs: { content: {}, streaming: {} }
    },
    { normalizeCodeLang: codeHighlightMod.normalizeCodeLang }
  );
  const html = await renderToString(vue.h(MarkdownComp, { content: fullDoc, streaming: false }));
  const theadHtml = html.match(/<thead[\s\S]*?<\/thead>/)?.[0] || "";
  const tbodyHtml = html.match(/<tbody[\s\S]*?<\/tbody>/)?.[0] || "";
  for (const seg of [theadHtml, tbodyHtml]) {
    assert.match(seg, /<code\b/);
    assert.match(seg, /<strong\b/);
    assert.match(seg, /<em\b/);
    assert.match(seg, /<del\b/);
    assert.match(seg, /<a\b[^>]*href="https:\/\/example\.test\//);
  }

  // 4) 流式未闭合代码块在 streaming=true 时以纯文本模式跳过语法着色，闭合后恢复着色
  const streamingHtml = await renderToString(vue.h(MarkdownComp, { content: "```python\ndef foo():\n  return 1", streaming: true }));
  assert.doesNotMatch(streamingHtml, /text-violet-300/, "流式未闭合代码块应跳过语法着色");
  const closedHtml = await renderToString(vue.h(MarkdownComp, { content: "```python\ndef foo():\n  return 1\n```", streaming: true }));
  assert.match(closedHtml, /text-violet-300/, "闭合后的代码块应恢复语法着色");
});

test("P2-10 & P2-11（生图）：超限淘汰同步关闭匹配灯箱，且回填自定义步数与张数动态补齐选项", async () => {
  const revoked = [];
  const props = vue.reactive({
    model: "flux-dev",
    apiKey: "sk-nexus-fake-0000",
    prefillPrompt: { id: 1, text: "水墨山川", params: { size: "512x512", steps: 12, n: 3 } }
  });
  let seq = 0;
  const scope = vue.effectScope();
  const panel = scope.run(() =>
    loadSfcSetup(
      "features/playground/ImagePanel.vue",
      ["promptText", "size", "steps", "count", "stepOptions", "countOptions", "gallery", "previewItem", "generateImage"],
      {
        vue: { ...vue, onBeforeUnmount: () => {} },
        "./modelFetch": {
          modelFetch: async () =>
            new Response(JSON.stringify({ data: [{ b64_json: "QQ==" }] }), {
              status: 200,
              headers: { "Content-Type": "application/json" }
            }),
          isRasterData: () => false
        },
        "@/shared/utils/safeUrl": safeUrlUtil,
        "@/shared/api/client": { resolveApiUrl: (p) => p },
        "@/shared/stores/uiStore": { useUiStore: () => ({ notify: () => {} }) },
        "@/shared/utils/friendlyErrors": { translateHttpError: () => "err", translateNetworkError: (e) => String(e) },
        "./archiveResult": { archiveNodeId: () => undefined },
        "./downloadName": { buildReadableDownloadName: () => "img.png" },
        "./errorGuidance": {
          classifyPlaygroundError,
          decodeBase64ToBlobUrl: () => `blob:img-${++seq}`
        }
      },
      {
        URL: { revokeObjectURL: (u) => revoked.push(u) },
        window: { setInterval: () => 1, clearInterval: () => {} },
        defineProps: () => props,
        defineEmits: () => () => {}
      }
    )
  );
  try {
    await vue.nextTick();
    // P2-11：回填 12 步与 3 张时，控件选项同步包含对应复用项
    assert.equal(panel.steps.value, 12);
    assert.equal(panel.count.value, 3);
    assert.ok(panel.stepOptions.value.some((o) => o.v === 12));
    assert.ok(panel.countOptions.value.some((o) => o.value === 3));

    // 填满 16 张并将灯箱指向末尾即将被淘汰的第 16 张
    panel.gallery.value = Array.from({ length: 16 }, (_, i) => ({
      id: `old-${i + 1}`,
      src: `blob:old-${i + 1}`,
      isBlob: true,
      prompt: `p-${i + 1}`,
      size: "512x512",
      latencySec: "1.00",
      simulated: false
    }));
    panel.previewItem.value = panel.gallery.value[15];

    await panel.generateImage();
    assert.ok(revoked.includes("blob:old-16"), "第 16 张旧图对象链接必须被释放");
    assert.equal(panel.previewItem.value, null, "被淘汰项正在灯箱预览时必须同步关闭灯箱");

    // 若灯箱预览的是首张（保留项），再次生成不应误关灯箱
    panel.previewItem.value = panel.gallery.value[0];
    await panel.generateImage();
    assert.equal(panel.previewItem.value?.id, panel.gallery.value[1].id);
  } finally {
    scope.stop();
  }
});

test("P2-11（音频与视频）：音频内置模型忽略回填与发送 response_format，视频回填约束并动态补全选项", async () => {
  // 1) AudioPanel：内置模型拒绝回填与发包 response_format，非内置模型正常回填与发包
  const audioBodies = [];
  const audioProps = vue.reactive({
    model: "hexgrad/Kokoro-82M",
    apiKey: "sk-nexus-fake-0000",
    protocol: "audio-speech",
    recipeId: "kokoro-82m",
    prefillPrompt: { id: 1, text: "测试台词", params: { response_format: "mp3" } }
  });
  class FakeOfflineAudioContext {
    async decodeAudioData() {
      return { length: 1200, numberOfChannels: 1 };
    }
  }
  const audioScope = vue.effectScope();
  const audioPanel = audioScope.run(() =>
    loadSfcSetup(
      "features/playground/AudioPanel.vue",
      ["inputText", "responseFormat", "generateAudio"],
      {
        vue: { ...vue, onBeforeUnmount: () => {}, onDeactivated: () => {} },
        "./modelFetch": {
          modelFetch: async (_url, opts) => {
            audioBodies.push(JSON.parse(String(opts.body)));
            return {
              ok: true,
              status: 200,
              headers: new Headers({ "content-type": "audio/wav" }),
              blob: async () => new Blob([new Uint8Array([1, 2, 3, 4])], { type: "audio/wav" })
            };
          }
        },
        "@/shared/api/client": { resolveApiUrl: (p) => p },
        "@/shared/stores/uiStore": { useUiStore: () => ({ notify: () => {} }) },
        "@/shared/utils/format": formatUtil,
        "@/shared/utils/friendlyErrors": { translateHttpError: () => "err", translateNetworkError: (e) => String(e) },
        "./audioCapabilities": audioCapsMod,
        "./useSpeechVoice": {
          useSpeechVoice: () => ({
            selection: vue.ref(""),
            editorText: vue.ref(""),
            speakerGroups: vue.ref([]),
            designs: vue.ref([]),
            customAllowed: vue.ref(false),
            customLabel: vue.ref(""),
            compatible: vue.ref([]),
            libraryEnabled: vue.ref(false),
            libraryState: vue.ref("idle"),
            savedVoice: vue.ref(null),
            select: () => {},
            loadVoices: () => {},
            updateVoices: () => {},
            resolve: (t) => ({ input: t, voice: "", params: {} }),
            restore: () => {}
          })
        },
        "./archiveResult": { archiveNodeId: () => undefined },
        "./downloadName": { buildReadableDownloadName: () => "a.wav" },
        "./errorGuidance": errorGuidanceMod
      },
      {
        URL: { createObjectURL: () => "blob:a", revokeObjectURL: () => {} },
        OfflineAudioContext: FakeOfflineAudioContext,
        window: { setInterval: () => 1, clearInterval: () => {} },
        defineProps: () => audioProps,
        defineEmits: () => () => {}
      }
    )
  );
  try {
    await vue.nextTick();
    assert.equal(audioPanel.responseFormat.value, "", "内置模型不得回填 responseFormat");
    await audioPanel.generateAudio();
    assert.equal("response_format" in audioBodies[0], false, "内置模型发包不得携带 response_format");

    // 切换为非内置自定义配方后再回填 mp3，应当允许回填与发包
    audioProps.model = "custom/my-tts";
    audioProps.recipeId = "recipe-custom-1";
    await vue.nextTick();
    audioProps.prefillPrompt = { id: 2, text: "自定义台词", params: { response_format: "mp3" } };
    await vue.nextTick();
    assert.equal(audioPanel.responseFormat.value, "mp3");
    await audioPanel.generateAudio();
    assert.equal(audioBodies[1].response_format, "mp3");
  } finally {
    audioScope.stop();
  }

  // 2) VideoPanel：回填非预设帧数/帧率/分辨率动态补充选项，非法分辨率过滤，MiniMax-H3 帧数夹紧
  const videoProps = vue.reactive({
    model: "ltx-video",
    apiKey: "sk-nexus-fake-0000",
    prefillPrompt: { id: 1, text: "海浪", params: { frames: 65, fps: 30, resolution: "640x360", steps: 12 } }
  });
  const videoScope = vue.effectScope();
  const videoPanel = videoScope.run(() =>
    loadSfcSetup(
      "features/playground/VideoPanel.vue",
      ["frames", "fps", "resolution", "steps", "frameOptions", "fpsOptions", "resolutionOptions"],
      {
        vue: { ...vue, onBeforeUnmount: () => {}, onDeactivated: () => {} },
        "./modelFetch": { modelFetch: async () => new Response("") },
        "@/shared/api/client": { resolveApiUrl: (p) => p },
        "@/shared/stores/uiStore": { useUiStore: () => ({ notify: () => {} }) },
        "@/shared/utils/format": formatUtil,
        "@/shared/utils/safeUrl": safeUrlUtil,
        "@/shared/utils/friendlyErrors": { translateHttpError: () => "err", translateNetworkError: (e) => String(e) },
        "./archiveResult": { archiveNodeId: () => undefined },
        "./downloadName": { buildReadableDownloadName: () => "v.mp4" },
        "./errorGuidance": errorGuidanceMod,
        "./videoCapabilities": videoCapsMod
      },
      {
        window: { setInterval: () => 1, clearInterval: () => {} },
        defineProps: () => videoProps,
        defineEmits: () => () => {}
      }
    )
  );
  try {
    await vue.nextTick();
    assert.equal(videoPanel.frames.value, 65);
    assert.ok(videoPanel.frameOptions.value.includes(65));
    assert.equal(videoPanel.fps.value, 30);
    assert.ok(videoPanel.fpsOptions.value.some((o) => o.value === 30));
    assert.equal(videoPanel.resolution.value, "640x360");
    assert.ok(videoPanel.resolutionOptions.value.some((o) => o.value === "640x360"));

    // 非法分辨率与 MiniMax-H3 帧数下限校验
    videoProps.model = "MiniMax-H3";
    videoProps.prefillPrompt = { id: 2, text: "夜景", params: { frames: 49, fps: 999, resolution: "invalid-res" } };
    await vue.nextTick();
    assert.equal(videoPanel.frames.value, 124);
    assert.equal(videoPanel.fps.value, null);
    assert.equal(videoPanel.resolution.value, "");
  } finally {
    videoScope.stop();
  }
});

test("P2-13：排障助手将 503 繁忙与熔断归入重试类，密钥抽屉行操作按 ID 集合防重且按 ID 清理编辑态", async () => {
  // 1) errorGuidance 分类校验
  for (const [status, msg] of [
    [503, "上游节点已触发临时熔断保护，请稍候冷却完成或刷新检查节点状态"],
    [503, "服务繁忙或上游算力暂时缺货：请稍后重试，或切换其他国家区域与显卡档位"],
    [503, ""],
    [0, "上游节点已触发临时熔断保护"]
  ]) {
    const guide = classifyPlaygroundError(status, msg);
    assert.equal(guide.kind, "timeout_or_busy", `状态 ${status} / ${msg} 应归入 timeout_or_busy`);
    assert.equal(guide.action, "retry");
  }
  assert.equal(classifyPlaygroundError(404, "model not found").kind, "no_model");
  assert.equal(classifyPlaygroundError(503, "未找到该模型的健康在线实例").kind, "no_model");

  // 2) GatewayKeysDrawer 并发续期/启停按 ID 集合独立加锁，且关窗后删除仍按 id 清编辑态
  const keyA = { id: "k-a", name: "密钥甲", enabled: true, key_prefix: "sk-a" };
  const keyB = { id: "k-b", name: "密钥乙", enabled: true, key_prefix: "sk-b" };
  const pendingCalls = new Map();
  let toggleRequests = 0;
  let resetCalls = 0;
  const editingKey = vue.ref(keyA);

  const scope = vue.effectScope();
  const drawer = scope.run(() =>
    loadSfcSetup(
      "features/playground/GatewayKeysDrawer.vue",
      [
        "renewingKeyIds",
        "togglingKeyIds",
        "deleteTarget",
        "handleQuickRenew",
        "handleToggleKey",
        "deleteMutation"
      ],
      {
        vue,
        "@tanstack/vue-query": {
          useQuery: () => ({
            data: vue.ref({ items: [keyA, keyB], total: 2 }),
            isFetching: vue.ref(false),
            refetch: async () => {}
          }),
          useMutation: (opts) => ({
            isPending: vue.ref(false),
            mutate: (arg) => {
              const p = Promise.resolve(opts.mutationFn(arg));
              p.then(
                (res) => {
                  opts.onSuccess?.(res, arg);
                  opts.onSettled?.(res, null, arg);
                },
                (err) => {
                  opts.onError?.(err, arg);
                  opts.onSettled?.(undefined, err, arg);
                }
              );
              return p;
            }
          }),
          useQueryClient: () => ({ cancelQueries: () => {}, invalidateQueries: () => {}, setQueryData() {}, removeQueries() {} })
        },
        "@/shared/api/deploymentList": { deploymentListQuery: () => ({ queryKey: ["recipe-deployments"] }) },
        "@/shared/api/client": {
          apiFetch: (url, opts) => {
            if (opts?.method === "PATCH" && "expires_at" in (opts.body || {})) {
              const id = url.split("?")[0].split("/").pop();
              assert.equal("enabled" in opts.body, false, "续期不能一并启用已停用密钥");
              return new Promise((resolve) => pendingCalls.set(`renew:${id}`, resolve));
            }
            if (opts?.method === "PATCH" && "enabled" in (opts.body || {})) {
              toggleRequests += 1;
              const id = url.split("?")[0].split("/").pop();
              return new Promise((resolve) => pendingCalls.set(`toggle:${id}`, resolve));
            }
            if (opts?.method === "DELETE") {
              const id = url.split("?")[0].split("/").pop();
              return new Promise((resolve) => pendingCalls.set(`del:${id}`, resolve));
            }
            return Promise.resolve({});
          }
        },
        "@/shared/stores/uiStore": { useUiStore: () => ({ notify: () => {}, privacyMask: false }) },
        "@/shared/utils/format": formatUtil,
        "./useGatewayKeyEditor": {
          useGatewayKeyEditor: () => ({
            editingKey,
            latestIssuedKey: vue.ref(null),
            policyFormExpanded: vue.ref(false),
            startEditKey: () => {},
            resetCreateForm: () => {
              resetCalls += 1;
              editingKey.value = null;
            }
          })
        },
        "./gatewayKeyPolicy": {
          gatewayKeyPath,
          normalizeAllowedModels: (l) => l,
          resolveKeyLifecycle: () => ({ kind: "expiring", tone: "warning", label: "临期", detail: "" }),
          scopeShortLabel: (s) => s
        }
      },
      {
        defineProps: () => ({ open: true }),
        defineEmits: () => () => {}
      }
    )
  );

  try {
    // 并发续期 A 和 B：A 先结束不能解锁 B
    drawer.handleQuickRenew(keyA);
    drawer.handleQuickRenew(keyB);
    assert.equal(drawer.renewingKeyIds.value.has("k-a"), true);
    assert.equal(drawer.renewingKeyIds.value.has("k-b"), true);
    pendingCalls.get("renew:k-a")(keyA);
    await new Promise((resolve) => setTimeout(resolve, 10));
    assert.equal(drawer.renewingKeyIds.value.has("k-a"), false);
    assert.equal(drawer.renewingKeyIds.value.has("k-b"), true, "A 完成时绝不能提前解锁仍在续期的 B");
    pendingCalls.get("renew:k-b")(keyB);
    await new Promise((resolve) => setTimeout(resolve, 10));
    assert.equal(drawer.renewingKeyIds.value.has("k-b"), false);

    // 停用/启用连点防重：同一 ID 未完成前第二次点击不发请求
    drawer.handleToggleKey(keyA);
    drawer.handleToggleKey(keyA);
    assert.equal(toggleRequests, 1);
    assert.equal(drawer.togglingKeyIds.value.has("k-a"), true);
    pendingCalls.get("toggle:k-a")({ ...keyA, enabled: false });
    await new Promise((resolve) => setTimeout(resolve, 10));
    assert.equal(drawer.togglingKeyIds.value.has("k-a"), false);

    // 删除进行中先关闭确认窗置空 deleteTarget，删除完成后仍按 id 清理编辑态
    drawer.deleteTarget.value = keyA;
    drawer.deleteMutation.mutate(keyA);
    drawer.deleteTarget.value = null;
    pendingCalls.get("del:k-a")({ message: "已删除" });
    await new Promise((resolve) => setTimeout(resolve, 10));
    assert.equal(resetCalls, 1, "关窗置空 deleteTarget 后仍须按 id 清理编辑态");
    assert.equal(editingKey.value, null);
  } finally {
    scope.stop();
  }
});
