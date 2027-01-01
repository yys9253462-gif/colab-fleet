// S95 v2.2.90 试验场与流式媒体十条议题全量离线回归测试（#36/#44/#73/#75/#78/#82/#83/#87/#89/#91 及 #57 资源回收）
import test from "node:test";
import assert from "node:assert/strict";
import * as vue from "vue";
import * as formatUtil from "../src/shared/utils/format.ts";
import * as safeUrlUtil from "../src/shared/utils/safeUrl.ts";
import * as downloadNameMod from "../src/features/playground/downloadName.ts";
import * as errorGuidanceMod from "../src/features/playground/errorGuidance.ts";
import * as chatMarkdownMod from "../src/features/playground/chatMarkdown.ts";
import * as codeHighlightMod from "../src/features/playground/codeHighlight.ts";
import * as videoCapsMod from "../src/features/playground/videoCapabilities.ts";
import { powerShellRequest } from "../src/features/deployments/powerShellRequest.ts";
import {
  iconProxy,
  loadSfcSetup,
  loadTs,
  passthroughComponent,
  readSrc,
  renderSfcWithSetup
} from "./s54-setup.js";

const kokoroSpeakersMod = loadTs("features/playground/kokoroSpeakers.ts", {});
const audioCapsMod = loadTs("features/playground/audioCapabilities.ts", {
  "./kokoroSpeakers": kokoroSpeakersMod
});
const usePlaygroundKeyMod = loadTs("features/playground/usePlaygroundKey.ts", { vue });
const modelFetchMod = loadTs("features/playground/modelFetch.ts", {});

// 标准合法 1×1 合成栅格图像字节夹具（PNG / GIF89a / WebP / JPEG，全部为合成单像素，无真实外部素材）
const VALID_PNG_BYTES = Uint8Array.from(
  Buffer.from(
    "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGP4z8AAAAMBAQDJ/pLvAAAAAElFTkSuQmCC",
    "base64"
  )
);
const VALID_GIF_BYTES = Uint8Array.from(
  Buffer.from("R0lGODlhAQABAIAAAAAAAP///yH5BAEAAAAALAAAAAABAAEAAAIBRAA7", "base64")
);
const VALID_WEBP_BYTES = Uint8Array.from(
  Buffer.from("UklGRh4AAABXRUJQVlA4TBEAAAAvAAAAAAfQ//73v/+BiOh/AAA=", "base64")
);
const VALID_JPEG_BYTES = Uint8Array.from(
  Buffer.from(
    "/9j/4AAQSkZJRgABAQAAAQABAAD/2wBDAP//////////////////////////////////////////////////////////////////////////////////////wgALCAABAAEBAREA/8QAFBABAAAAAAAAAAAAAAAAAAAAAP/aAAgBAQABPxA=",
    "base64"
  )
);

function bytesToBase64(bytes) {
  return Buffer.from(bytes).toString("base64");
}

function writeAscii(buf, offset, text) {
  for (let i = 0; i < text.length; i += 1) {
    buf[offset + i] = text.charCodeAt(i);
  }
}

/** 构造标准合成 PCM16 单声道 WAV 字节数组，支持自定义 RIFF/data 长度字段与前置/后置 JUNK 元数据块 */
function buildSyntheticWav({
  sampleRate = 24000,
  channels = 1,
  samples = [100, 200],
  riffSizeOverride = null,
  dataSizeOverride = null,
  preJunkBytes = null,
  postJunkBytes = null
} = {}) {
  const pcmLen = samples.length * 2;
  const preChunk = preJunkBytes
    ? (() => {
        const pad = preJunkBytes.byteLength % 2;
        const c = new Uint8Array(8 + preJunkBytes.byteLength + pad);
        writeAscii(c, 0, "JUNK");
        new DataView(c.buffer).setUint32(4, preJunkBytes.byteLength, true);
        c.set(preJunkBytes, 8);
        return c;
      })()
    : new Uint8Array(0);

  const postChunk = postJunkBytes
    ? (() => {
        const pad = postJunkBytes.byteLength % 2;
        const c = new Uint8Array(8 + postJunkBytes.byteLength + pad);
        writeAscii(c, 0, "JUNK");
        new DataView(c.buffer).setUint32(4, postJunkBytes.byteLength, true);
        c.set(postJunkBytes, 8);
        return c;
      })()
    : new Uint8Array(0);

  const totalLen = 12 + 24 + preChunk.byteLength + 8 + pcmLen + postChunk.byteLength;
  const out = new Uint8Array(totalLen);
  const view = new DataView(out.buffer);
  writeAscii(out, 0, "RIFF");
  view.setUint32(4, riffSizeOverride !== null ? riffSizeOverride : totalLen - 8, true);
  writeAscii(out, 8, "WAVE");

  let off = 12;
  writeAscii(out, off, "fmt ");
  view.setUint32(off + 4, 16, true);
  view.setUint16(off + 8, 1, true); // PCM
  view.setUint16(off + 10, channels, true);
  view.setUint32(off + 12, sampleRate, true);
  view.setUint32(off + 16, sampleRate * channels * 2, true);
  view.setUint16(off + 20, channels * 2, true);
  view.setUint16(off + 22, 16, true);
  off += 24;

  if (preChunk.byteLength > 0) {
    out.set(preChunk, off);
    off += preChunk.byteLength;
  }

  writeAscii(out, off, "data");
  view.setUint32(off + 4, dataSizeOverride !== null ? dataSizeOverride : pcmLen, true);
  off += 8;
  for (let i = 0; i < samples.length; i += 1) {
    view.setInt16(off + i * 2, samples[i], true);
  }
  off += pcmLen;

  if (postChunk.byteLength > 0) {
    out.set(postChunk, off);
  }
  return out;
}

/** 独立标准 WAV 解码器（按 RIFF/fmt/data 块头严格校验并读取 PCM16 采样值，不信任多余尾块） */
function decodeStandardWavPcm16(wavBytes) {
  const view = new DataView(wavBytes.buffer, wavBytes.byteOffset, wavBytes.byteLength);
  assert.equal(String.fromCharCode(...wavBytes.slice(0, 4)), "RIFF");
  assert.equal(String.fromCharCode(...wavBytes.slice(8, 12)), "WAVE");
  const riffSize = view.getUint32(4, true);
  let off = 12;
  let dataSize = -1;
  const samples = [];
  const trailingChunks = [];
  let seenData = false;
  while (off + 8 <= wavBytes.byteLength) {
    const id = String.fromCharCode(...wavBytes.slice(off, off + 4));
    const sz = view.getUint32(off + 4, true);
    assert.ok(off + 8 + sz <= wavBytes.byteLength, `WAV 子块 ${id} 长度 ${sz} 越界`);
    if (id === "data") {
      seenData = true;
      dataSize = sz;
      for (let i = 0; i + 2 <= sz; i += 2) {
        samples.push(view.getInt16(off + 8 + i, true));
      }
    } else if (seenData) {
      trailingChunks.push({ id, size: sz, bytes: Array.from(wavBytes.slice(off + 8, off + 8 + sz)) });
    }
    off += 8 + sz + (sz % 2);
  }
  return { riffSize, dataSize, samples, trailingChunks };
}

// =========================================================================
// #36：同名模型多部署精确试聊重选后立即切换至新实例专属密钥
// =========================================================================

test("S95-#36：同名部署精确试聊不刷新切换实例立即使用新实例专属密钥，解除锁定与手填密钥语义一致", async () => {
  const sameModelDeps = [
    {
      id: "dep-a",
      model_name: "fixture/model",
      node_id: "node-a",
      node_name: "L4-A",
      status: "running",
      engine_type: "llama-server",
      quant_param_key: "gguf_quant",
      params: { gguf_quant: "UD-Q4_K_XL" },
      gateway_access: { protocol: "openai-chat", api_key: "sk-nexus-fake-A-0000" }
    },
    {
      id: "dep-b",
      model_name: "fixture/model",
      node_id: "node-b",
      node_name: "L4-B",
      status: "running",
      engine_type: "strata",
      quant_param_key: "strata_variant",
      params: { strata_variant: "UD-Q6_K" },
      gateway_access: { protocol: "openai-chat", api_key: "sk-nexus-fake-B-0000" }
    }
  ];

  // 1) 原 usePlaygroundKey 组合式直测：A 直达 -> 不刷新切 B -> 切回 A -> 解除锁定 -> 原实例下线 -> 手填保留
  const keyScope = vue.effectScope();
  try {
    const all = vue.ref([]);
    const compat = vue.computed(() => all.value);
    const model = vue.computed(() => "fixture/model");
    const tab = vue.ref("chat");
    const targetDepId = vue.ref("dep-a");
    const keyApi = keyScope.run(() =>
      usePlaygroundKeyMod.usePlaygroundKey(all, compat, model, tab, targetDepId)
    );

    // 首屏尚未拉回部署列表：入场一次性草稿先补齐 A 的密钥
    keyApi.receiveDeploymentKey("dep-a", "fixture/model", "sk-nexus-fake-A-0000");
    assert.equal(keyApi.apiKeyInput.value, "sk-nexus-fake-A-0000");

    // 部署列表到达：旧草稿 key 已清但原本遗留 draft.id="dep-a"
    all.value = [...sameModelDeps];
    assert.equal(keyApi.apiKeyInput.value, "sk-nexus-fake-A-0000");

    // 关键复现：不刷新直接切换到同名实例 B，必须立即得到 B 的专属密钥
    targetDepId.value = "dep-b";
    assert.equal(keyApi.apiKeyInput.value, "sk-nexus-fake-B-0000", "同名切换 B 后必须立即绑定 B 的专属密钥");

    // 再从 B 切回 A
    targetDepId.value = "dep-a";
    assert.equal(keyApi.apiKeyInput.value, "sk-nexus-fake-A-0000");

    // 主动解除锁定切回自动路由：应清除旧锁定并匹配在线模型密钥
    targetDepId.value = "";
    assert.equal(keyApi.apiKeyInput.value, "sk-nexus-fake-A-0000");

    // 锁定 B 后 B 下线：必须返回空串，绝不静默串用 A 的密钥
    targetDepId.value = "dep-b";
    assert.equal(keyApi.apiKeyInput.value, "sk-nexus-fake-B-0000");
    all.value = [sameModelDeps[0]];
    assert.equal(keyApi.apiKeyInput.value, "");

    // 恢复双部署并测试手填密钥优先级与 canUseDeploymentKey
    all.value = [...sameModelDeps];
    keyApi.apiKeyInput.value = "sk-nexus-fake-manual-0000";
    assert.equal(keyApi.apiKeyInput.value, "sk-nexus-fake-manual-0000");
    assert.equal(keyApi.canUseDeploymentKey.value, true);
    targetDepId.value = "dep-a";
    assert.equal(keyApi.apiKeyInput.value, "sk-nexus-fake-manual-0000", "手填密钥切换实例时不静默覆写");
    keyApi.useDeploymentKey();
    assert.equal(keyApi.apiKeyInput.value, "sk-nexus-fake-A-0000");
  } finally {
    keyScope.stop();
  }

  // 2) 原 PlaygroundPage.vue 全流程：A 卡片直达 -> 下拉框切 B -> B 切 A -> 解除锁定 -> URL/持久化零明文密钥
  const persisted = new Map();
  const mountPlayground = (initialQuery, initialDraft, depsListRef) => {
    const route = vue.reactive({ path: "/playground", query: { ...initialQuery } });
    let pendingDraft = initialDraft;
    const pinnedRef = vue.ref(persisted.get("pinned") ? JSON.parse(persisted.get("pinned")) : null);
    const draftStore = {
      consumePlaygroundDraft: () => {
        const cur = pendingDraft;
        pendingDraft = null;
        return cur;
      },
      setPinnedPlaygroundDeployment: (p) => {
        pinnedRef.value = p;
        if (p) persisted.set("pinned", JSON.stringify(p));
        else persisted.delete("pinned");
      },
      getPinnedPlaygroundDeployment: () => pinnedRef.value
    };
    const depsQueryData = vue.computed(() => ({ items: depsListRef.value }));
    const mountedHooks = [];
    const page = loadSfcSetup(
      "features/playground/PlaygroundPage.vue",
      [
        "selectedModel",
        "selectedDeploymentId",
        "selectedDep",
        "apiKeyInput",
        "handlePinnedDeploymentChange",
        "clearPinnedDeployment",
        "missingPinnedDeployment"
      ],
      {
        vue: { ...vue, onMounted: (fn) => mountedHooks.push(fn) },
        "vue-router": {
          useRoute: () => route,
          useRouter: () => ({
            replace: async (loc) => {
              route.query = { ...(loc.query || {}) };
            },
            push: async () => {}
          })
        },
        "@tanstack/vue-query": {
          useQuery: (opts) => {
            const key = vue.unref(opts.queryKey);
            if (Array.isArray(key) && key[0] === "recipe-deployments") {
              return {
                data: depsQueryData,
                isLoading: vue.ref(false),
                isFetching: vue.ref(false),
                isSuccess: vue.ref(true),
                refetch: async () => {}
              };
            }
            return {
              data: vue.ref({ items: [] }),
              isLoading: vue.ref(false),
              isFetching: vue.ref(false),
              isSuccess: vue.ref(true),
              refetch: async () => {}
            };
          },
          useMutation: () => ({ isPending: vue.ref(false), mutate: () => {} }),
          useQueryClient: () => ({ invalidateQueries: async () => {} })
        },
        "@/shared/api/client": { apiFetch: async () => ({}) },
        "@/shared/api/deploymentList": { deploymentListQuery: () => ({ queryKey: ["recipe-deployments"] }) },
        "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false, toasts: [], notify: () => {} }) },
        "@/shared/stores/draftStore": { useDraftStore: () => draftStore },
        "@/shared/utils/format": formatUtil,
        "./usePlaygroundKey": usePlaygroundKeyMod,
        "./audioCapabilities": audioCapsMod
      }
    );
    for (const fn of mountedHooks) fn();
    return { page, route };
  };

  const depsRef = vue.ref([...sameModelDeps]);
  const s1 = vue.effectScope();
  try {
    const { page, route } = s1.run(() =>
      mountPlayground(
        { tab: "chat", model: "fixture/model", deploymentId: "dep-a" },
        { model: "fixture/model", modality: "chat", deploymentId: "dep-a", apiKey: "sk-nexus-fake-A-0000" },
        depsRef
      )
    );
    await vue.nextTick();
    assert.equal(page.selectedDeploymentId.value, "dep-a");
    assert.equal(page.apiKeyInput.value, "sk-nexus-fake-A-0000");

    // 不刷新直接通过同名下拉框重选实例 B
    page.handlePinnedDeploymentChange({ target: { value: "dep-b" } });
    await vue.nextTick();
    assert.equal(page.selectedDeploymentId.value, "dep-b");
    assert.equal(page.selectedDep.value?.id, "dep-b");
    assert.equal(page.apiKeyInput.value, "sk-nexus-fake-B-0000", "PlaygroundPage 重选 B 后必须立即切换为 B 的专属密钥");
    assert.equal(route.query.deploymentId, "dep-b");
    assert.doesNotMatch(JSON.stringify(route.query), /sk-nexus-fake/);
    assert.doesNotMatch(persisted.get("pinned") || "", /sk-nexus-fake/);

    // B -> A 往返重选
    page.handlePinnedDeploymentChange({ target: { value: "dep-a" } });
    await vue.nextTick();
    assert.equal(page.apiKeyInput.value, "sk-nexus-fake-A-0000");

    // 主动解除锁定
    page.clearPinnedDeployment();
    await vue.nextTick();
    assert.equal(page.selectedDeploymentId.value, "");
    assert.equal(route.query.deploymentId, undefined);
  } finally {
    s1.stop();
  }
});

// =========================================================================
// #44：精确试聊透传 X-Nexus-Deployment-ID，未锁定时省略该头保留负载均衡
// =========================================================================

test("S95-#44：五模态试验场锁定精确实例时携带 X-Nexus-Deployment-ID，自动路由模式绝不传该头", async () => {
  // 1) 模板绑定检查：PlaygroundPage 将 selectedDeploymentId 透传给全部五模态，AudioPanel 透传给内嵌 TranscriptionPanel
  const pgSrc = readSrc("features/playground/PlaygroundPage.vue");
  const bindings = pgSrc.match(/:deployment-id="selectedDeploymentId\.trim\(\)"/g) || [];
  assert.equal(bindings.length, 5, "PlaygroundPage 必须向全部 5 个模态面板透传 deployment-id");
  assert.match(readSrc("features/playground/AudioPanel.vue"), /:deployment-id="deploymentId"/);

  // 2) ChatPanel.vue 真实请求头断言（锁定 dep-b vs 未锁定）
  const chatHeaders = [];
  const chatProps = vue.reactive({
    model: "fixture/model",
    apiKey: "sk-nexus-fake-B-0000",
    deploymentId: "dep-b"
  });
  const chatScope = vue.effectScope();
  try {
    const chat = chatScope.run(() =>
      loadSfcSetup(
        "features/playground/ChatPanel.vue",
        ["inputText", "sendMessage"],
        {
          vue: { ...vue, onMounted: () => {}, onActivated: () => {}, onDeactivated: () => {}, onBeforeUnmount: () => {} },
          "./modelFetch": {
            modelFetch: async (_url, opts) => {
              chatHeaders.push({ ...(opts.headers || {}) });
              return new Response('data: {"choices":[{"delta":{"content":"收到"},"finish_reason":"stop"}]}\n\n', {
                status: 200,
                headers: { "Content-Type": "text/event-stream" }
              });
            }
          },
          "@/shared/api/client": { resolveApiUrl: (p) => p },
          "@/shared/stores/uiStore": { useUiStore: () => ({ notify: () => {} }) },
          "@/shared/utils/friendlyErrors": { translateHttpError: (_s, _p, r) => r, translateNetworkError: (e) => String(e) },
          "./archiveResult": { archiveNodeId: () => undefined },
          "./chatReply": loadTs("features/playground/chatReply.ts", {}),
          "./useChatExport": { formatToolArgs: () => "", useChatExport: () => ({ copiedAll: vue.ref(false), copyAllMarkdown: () => {}, exportMarkdown: () => {} }) }
        },
        {
          window: {
            requestAnimationFrame: (fn) => { fn(); return 1; },
            cancelAnimationFrame: () => {}
          },
          requestAnimationFrame: (fn) => { fn(); return 1; },
          cancelAnimationFrame: () => {},
          defineProps: () => chatProps,
          defineEmits: () => () => {}
        }
      )
    );
    chat.inputText.value = "测试精确部署路由";
    await chat.sendMessage();
    assert.equal(chatHeaders[0]["X-Nexus-Deployment-ID"], "dep-b");
    assert.equal(chatHeaders[0].Authorization, "Bearer sk-nexus-fake-B-0000");

    // 解除锁定切回自动路由：请求头不得包含 X-Nexus-Deployment-ID
    chatProps.deploymentId = "";
    chat.inputText.value = "测试自动负载均衡";
    await chat.sendMessage();
    assert.equal(Object.hasOwn(chatHeaders[1], "X-Nexus-Deployment-ID"), false);
  } finally {
    chatScope.stop();
  }

  // 3) ImagePanel.vue 真实请求头断言
  const imgHeaders = [];
  const imgProps = vue.reactive({ model: "fixture/image", apiKey: "sk-nexus-fake-img", deploymentId: "dep-img-2" });
  const imgScope = vue.effectScope();
  try {
    const img = imgScope.run(() =>
      loadSfcSetup(
        "features/playground/ImagePanel.vue",
        ["promptText", "generateImage"],
        {
          vue: { ...vue, onBeforeUnmount: () => {} },
          "./modelFetch": {
            isRasterData: modelFetchMod.isRasterData,
            modelFetch: async (_url, opts) => {
              imgHeaders.push({ ...(opts.headers || {}) });
              return new Response(VALID_PNG_BYTES, { status: 200, headers: { "Content-Type": "image/png" } });
            }
          },
          "@/shared/utils/safeUrl": safeUrlUtil,
          "@/shared/api/client": { resolveApiUrl: (p) => p },
          "@/shared/stores/uiStore": { useUiStore: () => ({ notify: () => {} }) },
          "@/shared/utils/friendlyErrors": { translateHttpError: (_s, _p, r) => r, translateNetworkError: (e) => String(e) },
          "./archiveResult": { archiveNodeId: () => undefined },
          "./downloadName": downloadNameMod,
          "./errorGuidance": errorGuidanceMod
        },
        {
          URL: { createObjectURL: () => "blob:img-route", revokeObjectURL: () => {} },
          window: { setInterval: () => 1, clearInterval: () => {} },
          defineProps: () => imgProps,
          defineEmits: () => () => {}
        }
      )
    );
    img.promptText.value = "星穹算力";
    await img.generateImage();
    assert.equal(imgHeaders[0]["X-Nexus-Deployment-ID"], "dep-img-2");
    imgProps.deploymentId = "";
    await img.generateImage();
    assert.equal(Object.hasOwn(imgHeaders[1], "X-Nexus-Deployment-ID"), false);
  } finally {
    imgScope.stop();
  }

  // 4) VideoPanel.vue 异步任务 + 同步回退两条路径的请求头断言
  const vidCalls = [];
  const vidProps = vue.reactive({ model: "Wan-AI/Wan2.2-T2V-A14B", apiKey: "sk-nexus-fake-vid", deploymentId: "dep-vid-9" });
  const vidScope = vue.effectScope();
  try {
    const vid = vidScope.run(() =>
      loadSfcSetup(
        "features/playground/VideoPanel.vue",
        ["promptText", "generateVideo"],
        {
          vue: { ...vue, onBeforeUnmount: () => {}, onDeactivated: () => {} },
          "./modelFetch": {
            modelFetch: async (url, opts) => {
              vidCalls.push({ url, headers: { ...(opts.headers || {}) } });
              if (url.includes("/v1/videos/jobs")) {
                return new Response("not found", { status: 404 });
              }
              return new Response(new Uint8Array([0, 0, 0, 24]), {
                status: 200,
                headers: { "Content-Type": "video/mp4" }
              });
            }
          },
          "@/shared/api/client": { resolveApiUrl: (p) => p },
          "@/shared/stores/uiStore": { useUiStore: () => ({ notify: () => {} }) },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/safeUrl": safeUrlUtil,
          "@/shared/utils/friendlyErrors": { translateHttpError: (_s, _p, r) => r, translateNetworkError: (e) => String(e) },
          "./archiveResult": { archiveNodeId: () => undefined },
          "./downloadName": downloadNameMod,
          "./errorGuidance": errorGuidanceMod,
          "./videoCapabilities": videoCapsMod
        },
        {
          URL: { createObjectURL: () => "blob:vid-route", revokeObjectURL: () => {} },
          window: { setInterval: () => 1, clearInterval: () => {} },
          defineProps: () => vidProps,
          defineEmits: () => () => {}
        }
      )
    );
    vid.promptText.value = "金色海浪";
    await vid.generateVideo();
    assert.equal(vidCalls.length, 2);
    assert.equal(vidCalls[0].headers["X-Nexus-Deployment-ID"], "dep-vid-9");
    assert.equal(vidCalls[1].headers["X-Nexus-Deployment-ID"], "dep-vid-9");
    vidProps.deploymentId = "";
    await vid.generateVideo();
    assert.equal(Object.hasOwn(vidCalls[2].headers, "X-Nexus-Deployment-ID"), false);
    assert.equal(Object.hasOwn(vidCalls[3].headers, "X-Nexus-Deployment-ID"), false);
  } finally {
    vidScope.stop();
  }

  // 5) AudioPanel.vue 与 TranscriptionPanel.vue 真实请求头断言
  const audHeaders = [];
  const audProps = vue.reactive({
    model: "Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice",
    apiKey: "sk-nexus-fake-aud",
    deploymentId: "dep-aud-3",
    protocol: "openai-audio"
  });
  const audScope = vue.effectScope();
  try {
    const aud = audScope.run(() =>
      loadSfcSetup(
        "features/playground/AudioPanel.vue",
        ["inputText", "streamEnabled", "generateAudio"],
        {
          vue: { ...vue, onBeforeUnmount: () => {}, onDeactivated: () => {} },
          "./modelFetch": {
            modelFetch: async (_url, opts) => {
              audHeaders.push({ ...(opts.headers || {}) });
              return new Response(buildSyntheticWav(), { status: 200, headers: { "Content-Type": "audio/wav" } });
            }
          },
          "@/shared/api/client": { resolveApiUrl: (p) => p },
          "@/shared/stores/uiStore": { useUiStore: () => ({ notify: () => {} }) },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/friendlyErrors": { translateHttpError: (_s, _p, r) => r, translateNetworkError: (e) => String(e) },
          "./audioCapabilities": audioCapsMod,
          "./useSpeechVoice": {
            useSpeechVoice: () => ({
              selection: vue.ref(""),
              editorText: vue.ref(""),
              speakerGroups: vue.computed(() => []),
              designs: vue.computed(() => []),
              customAllowed: vue.computed(() => false),
              customLabel: vue.computed(() => ""),
              compatible: vue.computed(() => true),
              libraryEnabled: vue.computed(() => false),
              libraryState: vue.ref("idle"),
              savedVoice: vue.computed(() => null),
              select: () => {},
              loadVoices: () => {},
              updateVoices: () => {},
              resolve: (text) => ({ input: text, voice: "", params: {} }),
              restore: () => {}
            })
          },
          "./archiveResult": { archiveNodeId: () => undefined },
          "./downloadName": downloadNameMod,
          "./errorGuidance": errorGuidanceMod
        },
        {
          URL: { createObjectURL: () => "blob:aud-route", revokeObjectURL: () => {} },
          OfflineAudioContext: class {
            async decodeAudioData() {
              return { length: 2, numberOfChannels: 1 };
            }
          },
          window: { setInterval: () => 1, clearInterval: () => {} },
          defineProps: () => audProps,
          defineEmits: () => () => {}
        }
      )
    );
    aud.streamEnabled.value = false;
    aud.inputText.value = "测试语音精确路由";
    await aud.generateAudio();
    assert.equal(audHeaders[0]["X-Nexus-Deployment-ID"], "dep-aud-3");
    audProps.deploymentId = "";
    await aud.generateAudio();
    assert.equal(Object.hasOwn(audHeaders[1], "X-Nexus-Deployment-ID"), false);
  } finally {
    audScope.stop();
  }

  const asrHeaders = [];
  const asrProps = vue.reactive({
    model: "openai/whisper-large-v3-turbo",
    apiKey: "sk-nexus-fake-asr",
    deploymentId: "dep-asr-7"
  });
  const asrScope = vue.effectScope();
  try {
    const asr = asrScope.run(() =>
      loadSfcSetup(
        "features/playground/TranscriptionPanel.vue",
        ["file", "transcribe"],
        {
          vue: { ...vue, onBeforeUnmount: () => {}, onDeactivated: () => {} },
          "./modelFetch": {
            modelFetch: async (_url, opts) => {
              asrHeaders.push({ ...(opts.headers || {}) });
              return new Response(JSON.stringify({ text: "你好" }), {
                status: 200,
                headers: { "Content-Type": "application/json" }
              });
            }
          },
          "@/shared/api/client": { resolveApiUrl: (p) => p },
          "@/shared/stores/uiStore": { useUiStore: () => ({ notify: () => {} }) },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/friendlyErrors": { translateHttpError: (_s, _p, r) => r, translateNetworkError: (e) => String(e) },
          "./errorGuidance": errorGuidanceMod,
          "./archiveResult": { archiveNodeId: () => undefined }
        },
        {
          FormData: class { append() {} },
          window: { setInterval: () => 1, clearInterval: () => {} },
          defineProps: () => asrProps,
          defineEmits: () => () => {}
        }
      )
    );
    const fakeWav = new Blob([buildSyntheticWav()], { type: "audio/wav" });
    fakeWav.name = "sample.wav";
    asr.file.value = fakeWav;
    await asr.transcribe();
    assert.equal(asrHeaders[0]["X-Nexus-Deployment-ID"], "dep-asr-7");
    asrProps.deploymentId = "";
    await asr.transcribe();
    assert.equal(Object.hasOwn(asrHeaders[1], "X-Nexus-Deployment-ID"), false);
  } finally {
    asrScope.stop();
  }
});

// =========================================================================
// #73：图片试验场按真实 MIME/魔数标记与下载非 PNG 合法栅格图（JPEG/WebP/GIF/PNG）
// =========================================================================

test("S95-#73：图片试验场保留 PNG/GIF/WebP/JPEG 真实 Blob 类型、原字节与对应下载扩展名，多图与灯箱一致", async () => {
  const createdBlobs = new Map();
  const revokedUrls = [];
  const downloads = [];
  let blobSeq = 0;

  let nextResponseFactory = null;
  const props = vue.reactive({ model: "black-forest-labs/FLUX.2-dev", apiKey: "sk-nexus-fake-img" });
  const fakeDoc = {
    createElement(tag) {
      assert.equal(tag, "a");
      const anchor = {
        href: "",
        download: "",
        click() {
          downloads.push({ href: this.href, download: this.download });
        },
        remove() {}
      };
      return anchor;
    },
    body: { appendChild() {} }
  };

  const scope = vue.effectScope();
  try {
    const panel = scope.run(() =>
      loadSfcSetup(
        "features/playground/ImagePanel.vue",
        ["promptText", "gallery", "previewItem", "errorText", "generateImage", "downloadImage"],
        {
          vue: { ...vue, onBeforeUnmount: () => {} },
          "./modelFetch": {
            isRasterData: modelFetchMod.isRasterData,
            modelFetch: async () => nextResponseFactory()
          },
          "@/shared/utils/safeUrl": safeUrlUtil,
          "@/shared/api/client": { resolveApiUrl: (p) => p },
          "@/shared/stores/uiStore": { useUiStore: () => ({ notify: () => {} }) },
          "@/shared/utils/friendlyErrors": { translateHttpError: (_s, _p, r) => r, translateNetworkError: (e) => String(e) },
          "./archiveResult": { archiveNodeId: () => undefined },
          "./downloadName": downloadNameMod,
          "./errorGuidance": loadTs("features/playground/errorGuidance.ts", {}, {
            atob: globalThis.atob,
            URL: {
              createObjectURL: (blob) => {
                const u = `blob:img-${++blobSeq}`;
                createdBlobs.set(u, blob);
                return u;
              },
              revokeObjectURL: (u) => revokedUrls.push(u)
            }
          })
        },
        {
          URL: {
            createObjectURL: (blob) => {
              const u = `blob:img-${++blobSeq}`;
              createdBlobs.set(u, blob);
              return u;
            },
            revokeObjectURL: (u) => revokedUrls.push(u)
          },
          document: fakeDoc,
          window: { setInterval: () => 1, clearInterval: () => {} },
          defineProps: () => props,
          defineEmits: () => () => {}
        }
      )
    );

    // 单批返回 5 项：PNG Base64、GIF Base64(+mime_type)、GIF data URL、WebP Base64(无 mime_type 靠魔数)、JPEG Base64(+mime_type)
    const batchData = [
      { b64_json: bytesToBase64(VALID_PNG_BYTES) },
      { b64_json: bytesToBase64(VALID_GIF_BYTES), mime_type: "image/gif" },
      { url: `data:image/gif;base64,${bytesToBase64(VALID_GIF_BYTES)}` },
      { b64_json: bytesToBase64(VALID_WEBP_BYTES) },
      { b64_json: bytesToBase64(VALID_JPEG_BYTES), mime_type: "image/jpeg" }
    ];
    nextResponseFactory = () =>
      new Response(JSON.stringify({ data: batchData }), {
        status: 200,
        headers: { "Content-Type": "application/json" }
      });

    panel.promptText.value = "多格式栅格图回归";
    await panel.generateImage();
    assert.equal(panel.errorText.value, "");
    assert.equal(panel.gallery.value.length, 5);

    const expected = [
      { mime: "image/png", ext: "png", bytes: VALID_PNG_BYTES },
      { mime: "image/gif", ext: "gif", bytes: VALID_GIF_BYTES },
      { mime: "image/gif", ext: "gif", bytes: VALID_GIF_BYTES },
      { mime: "image/webp", ext: "webp", bytes: VALID_WEBP_BYTES },
      { mime: "image/jpeg", ext: "jpg", bytes: VALID_JPEG_BYTES }
    ];

    for (let i = 0; i < expected.length; i += 1) {
      const item = panel.gallery.value[i];
      const blob = createdBlobs.get(item.src);
      assert.ok(blob, `第 ${i} 项必须生成合法 Blob`);
      assert.equal(blob.type, expected[i].mime, `第 ${i} 项 Blob MIME 必须等于 ${expected[i].mime}`);
      assert.equal(item.mimeType, expected[i].mime);
      assert.equal(item.ext, expected[i].ext);
      const actualBytes = new Uint8Array(await blob.arrayBuffer());
      assert.deepEqual(actualBytes, expected[i].bytes, `第 ${i} 项原始字节必须原样保留未损坏`);

      // 验证卡片与灯箱下载名扩展名均与真实格式一致
      panel.previewItem.value = item;
      panel.downloadImage(panel.previewItem.value);
      const dl = downloads.at(-1);
      assert.equal(dl.href, item.src);
      assert.ok(dl.download.endsWith(`.${expected[i].ext}`), `下载文件名 ${dl.download} 必须以 .${expected[i].ext} 结尾`);
    }

    // 校验非法 SVG 仍被拦截，且中途失败时释放前序已创建的 Blob URL
    const beforeCount = panel.gallery.value.length;
    const beforeBlobSeq = blobSeq;
    nextResponseFactory = () =>
      new Response(
        JSON.stringify({
          data: [
            { b64_json: bytesToBase64(VALID_WEBP_BYTES), mime_type: "image/webp" },
            { b64_json: Buffer.from("<svg xmlns='http://www.w3.org/2000/svg'/>").toString("base64"), mime_type: "image/svg+xml" }
          ]
        }),
        { status: 200, headers: { "Content-Type": "application/json" } }
      );
    await panel.generateImage();
    assert.match(panel.errorText.value, /不受支持的媒体类型/);
    assert.equal(panel.gallery.value.length, beforeCount);
    assert.ok(revokedUrls.includes(`blob:img-${beforeBlobSeq + 1}`), "批次中途失败必须释放前序对象链接");
  } finally {
    scope.stop();
  }
});

// =========================================================================
// #75：无语音的合法详细时间戳转写保留完整 JSON 且保持下载按钮可见可用
// =========================================================================

test("S95-#75：无语音 verbose_json（空 text + 空 segments + 合法 duration）保持下载按钮可见并导出原结构 JSON", async () => {
  const downloads = [];
  const blobPayloads = new Map();
  let seq = 0;
  let nextResponse = null;

  const props = vue.reactive({ model: "openai/whisper-large-v3-turbo", apiKey: "sk-nexus-fake-asr" });
  const scope = vue.effectScope();
  try {
    const panel = scope.run(() =>
      loadSfcSetup(
        "features/playground/TranscriptionPanel.vue",
        [
          "file",
          "responseFormat",
          "resultFormat",
          "text",
          "rawResultPayload",
          "loading",
          "elapsedSec",
          "simulated",
          "error",
          "errorGuide",
          "dragging",
          "language",
          "previewUrl",
          "canDownloadSubtitle",
          "downloadButtonLabel",
          "copyButtonLabel",
          "RESPONSE_FORMAT_OPTIONS",
          "formatBytes",
          "transcribe",
          "downloadTranscript",
          "clearFile"
        ],
        {
          vue: { ...vue, onBeforeUnmount: () => {}, onDeactivated: () => {} },
          "./modelFetch": { modelFetch: async () => nextResponse() },
          "@/shared/api/client": { resolveApiUrl: (p) => p },
          "@/shared/stores/uiStore": { useUiStore: () => ({ notify: () => {} }) },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/friendlyErrors": { translateHttpError: (_s, _p, r) => r, translateNetworkError: (e) => String(e) },
          "./errorGuidance": errorGuidanceMod,
          "./archiveResult": { archiveNodeId: () => undefined }
        },
        {
          FormData: class { append() {} },
          URL: {
            createObjectURL: (blob) => {
              const u = `blob:asr-${++seq}`;
              blobPayloads.set(u, blob);
              return u;
            },
            revokeObjectURL: () => {}
          },
          document: {
            createElement() {
              return {
                href: "",
                download: "",
                click() {
                  downloads.push({ href: this.href, download: this.download });
                }
              };
            },
            body: { appendChild() {}, removeChild() {} }
          },
          window: { setInterval: () => 1, clearInterval: () => {} },
          defineProps: () => props,
          defineEmits: () => () => {}
        }
      )
    );

    const commonComponents = {
      ModelMark: passthroughComponent("ModelMark"),
      PreviewMark: passthroughComponent("PreviewMark"),
      CopyButton: passthroughComponent("CopyButton"),
      Download: iconProxy.Download,
      FileAudio2: iconProxy.FileAudio2,
      KeyRound: iconProxy.KeyRound,
      Mic: iconProxy.Mic,
      RefreshCw: iconProxy.RefreshCw,
      Rocket: iconProxy.Rocket,
      Square: iconProxy.Square,
      UploadCloud: iconProxy.UploadCloud,
      X: iconProxy.X
    };

    // 1) 未开始时：下载按钮不可见
    assert.equal(panel.canDownloadSubtitle.value, false);
    const idleHtml = await renderSfcWithSetup("features/playground/TranscriptionPanel.vue", panel, props, commonComponents);
    assert.doesNotMatch(idleHtml, /download-subtitle-btn/);

    // 2) 无语音合法详细时间戳 JSON：展示空文本提示，但下载 .json 按钮必须可见且内容与原结构一致
    const fakeFile = new Blob([buildSyntheticWav()], { type: "audio/wav" });
    fakeFile.name = "silence.wav";
    panel.file.value = fakeFile;
    panel.responseFormat.value = "verbose_json";
    const silentPayload = { text: "", segments: [], duration: 1.25 };
    nextResponse = () =>
      new Response(JSON.stringify(silentPayload), {
        status: 200,
        headers: { "Content-Type": "application/json" }
      });

    await panel.transcribe();
    assert.equal(panel.text.value, "");
    assert.equal(panel.canDownloadSubtitle.value, true, "无语音 verbose_json 必须保持下载按钮可用");
    const silentHtml = await renderSfcWithSetup("features/playground/TranscriptionPanel.vue", panel, props, commonComponents);
    assert.match(silentHtml, /download-subtitle-btn/);
    assert.match(silentHtml, /下载 \.json 时间戳/);
    assert.match(silentHtml, /未识别到有效语音内容。/);

    panel.downloadTranscript();
    assert.equal(downloads.length, 1);
    assert.equal(downloads[0].download, "silence.json");
    const downloadedJson = JSON.parse(await blobPayloads.get(downloads[0].href).text());
    assert.deepEqual(downloadedJson, silentPayload);

    // 3) 有语音详细时间戳对照：正常可见且导出一致
    const spokenPayload = { text: "sample", segments: [{ start: 0.25, end: 0.75, text: "sample" }], duration: 1.0 };
    nextResponse = () =>
      new Response(JSON.stringify(spokenPayload), {
        status: 200,
        headers: { "Content-Type": "application/json" }
      });
    await panel.transcribe();
    assert.equal(panel.text.value, "[00:00.25 → 00:00.75] sample");
    assert.equal(panel.canDownloadSubtitle.value, true);

    // 4) 失败状态与清空文件后不得提供错误结果下载
    nextResponse = () => new Response("internal error", { status: 500 });
    await panel.transcribe();
    assert.equal(panel.text.value, null);
    assert.equal(panel.canDownloadSubtitle.value, false);

    panel.clearFile();
    assert.equal(panel.canDownloadSubtitle.value, false);
  } finally {
    scope.stop();
  }
});

// =========================================================================
// #78：转写代码示例不再静默改写不支持的本地录音文件名，并给出明确中文提示
// =========================================================================

test("S95-#78：GatewayCurlTesterModal 对不支持的本地录音文件名明确提示且绝不静默改写，合法文件名准确保留", async () => {
  const props = vue.reactive({
    open: true,
    initialModality: "transcription",
    initialModel: "openai/whisper-large-v3-turbo",
    initialBaseUrl: "https://gateway.example.test/v1"
  });
  const scope = vue.effectScope();
  try {
    const modal = scope.run(() =>
      loadSfcSetup(
        "features/playground/GatewayCurlTesterModal.vue",
        [
          "modality",
          "language",
          "baseUrlInput",
          "modelInput",
          "promptInput",
          "asrResponseFormat",
          "wrapLines",
          "testingPing",
          "pingResult",
          "pingError",
          "currentMeta",
          "sanitizedUrlInfo",
          "transcriptionFileInfo",
          "generatedCode",
          "highlightLang",
          "MODALITY_LIST",
          "LANGUAGE_TABS",
          "SAFE_API_KEY_PLACEHOLDER"
        ],
        {
          vue,
          "../deployments/powerShellRequest": { powerShellRequest },
          "./audioCapabilities": audioCapsMod,
          "@/shared/api/client": { apiFetch: async () => ({}), resolveApiUrl: (p) => p },
          "@/shared/utils/format": formatUtil
        },
        {
          defineProps: () => props,
          withDefaults: (p) => p,
          defineEmits: () => () => {}
        }
      )
    );

    const renderComponents = {
      ModalDialog: passthroughComponent("ModalDialog"),
      CopyButton: passthroughComponent("CopyButton"),
      StatusBadge: passthroughComponent("StatusBadge"),
      HighlightedCodeBlock: passthroughComponent("HighlightedCodeBlock"),
      ...iconProxy
    };

    // 1) 合法含空格文件名：准确保留于全部 4 种语言
    modal.promptInput.value = "DOT synthetic recording.wav";
    assert.equal(modal.transcriptionFileInfo.value.unsupported, false);
    assert.equal(modal.transcriptionFileInfo.value.warning, "");
    for (const lang of ["curl", "powershell", "python", "javascript"]) {
      modal.language.value = lang;
      assert.ok(
        modal.generatedCode.value.includes("DOT synthetic recording.wav"),
        `${lang} 模板必须准确保留合法文件名`
      );
    }

    // 2) 含撇号文件名 DOT Alice's recording.wav：明确报错提示，Python/JS/cURL/PS 绝不静默改成 DOT Alices recording.wav
    modal.promptInput.value = "DOT Alice's recording.wav";
    assert.equal(modal.transcriptionFileInfo.value.unsupported, true);
    assert.match(modal.transcriptionFileInfo.value.warning, /'/);
    for (const lang of ["python", "javascript", "curl", "powershell"]) {
      modal.language.value = lang;
      assert.doesNotMatch(modal.generatedCode.value, /DOT Alices recording\.wav/, `${lang} 不得静默改写文件名`);
      assert.match(modal.generatedCode.value, /不支持/);
    }
    const apostropheHtml = await renderSfcWithSetup(
      "features/playground/GatewayCurlTesterModal.vue",
      modal,
      props,
      renderComponents
    );
    assert.match(apostropheHtml, /asr-filename-warning/);
    assert.match(apostropheHtml, /未静默改写文件名/);
    assert.match(apostropheHtml, /请先修正文件名/);

    // 3) 含逗号文件名 DOT sample, take 2.wav：明确报错提示，绝不静默改成 DOT sample take 2.wav
    modal.promptInput.value = "DOT sample, take 2.wav";
    assert.equal(modal.transcriptionFileInfo.value.unsupported, true);
    assert.match(modal.transcriptionFileInfo.value.warning, /,/);
    for (const lang of ["python", "javascript", "curl", "powershell"]) {
      modal.language.value = lang;
      assert.doesNotMatch(modal.generatedCode.value, /DOT sample take 2\.wav/, `${lang} 不得静默删掉逗号`);
    }
  } finally {
    scope.stop();
  }
});

// =========================================================================
// #82：同步图片试验场支持合法裸栅格二进制响应（PNG/WebP/JPEG/GIF）与 JSON 并存
// =========================================================================

test("S95-#82：同步 ImagePanel 正确读取裸二进制栅格图与缓存命中，兼容 JSON 信封，拦截非法类型与错误响应", async () => {
  const blobs = new Map();
  let seq = 0;
  let nextResp = null;
  const props = vue.reactive({ model: "black-forest-labs/FLUX.2-dev", apiKey: "sk-nexus-fake-img" });

  const scope = vue.effectScope();
  try {
    const panel = scope.run(() =>
      loadSfcSetup(
        "features/playground/ImagePanel.vue",
        ["promptText", "gallery", "errorText", "generateImage"],
        {
          vue: { ...vue, onBeforeUnmount: () => {} },
          "./modelFetch": {
            isRasterData: modelFetchMod.isRasterData,
            modelFetch: async () => nextResp()
          },
          "@/shared/utils/safeUrl": safeUrlUtil,
          "@/shared/api/client": { resolveApiUrl: (p) => p },
          "@/shared/stores/uiStore": { useUiStore: () => ({ notify: () => {} }) },
          "@/shared/utils/friendlyErrors": { translateHttpError: (_s, _p, r) => `HTTP错误:${r}`, translateNetworkError: (e) => String(e) },
          "./archiveResult": { archiveNodeId: () => undefined },
          "./downloadName": downloadNameMod,
          "./errorGuidance": loadTs("features/playground/errorGuidance.ts", {}, {
            atob: globalThis.atob,
            URL: {
              createObjectURL: (blob) => {
                const u = `blob:sync-${++seq}`;
                blobs.set(u, blob);
                return u;
              },
              revokeObjectURL: () => {}
            }
          })
        },
        {
          URL: {
            createObjectURL: (blob) => {
              const u = `blob:sync-${++seq}`;
              blobs.set(u, blob);
              return u;
            },
            revokeObjectURL: () => {}
          },
          window: { setInterval: () => 1, clearInterval: () => {} },
          defineProps: () => props,
          defineEmits: () => () => {}
        }
      )
    );

    panel.promptText.value = "同步裸图回归";

    // 1) 合法 69 B 裸 PNG（Content-Type: image/png）
    nextResp = () => new Response(VALID_PNG_BYTES, { status: 200, headers: { "Content-Type": "image/png" } });
    await panel.generateImage();
    assert.equal(panel.errorText.value, "");
    assert.equal(panel.gallery.value.length, 1);
    assert.equal(panel.gallery.value[0].mimeType, "image/png");
    assert.equal(panel.gallery.value[0].ext, "png");
    assert.deepEqual(new Uint8Array(await blobs.get(panel.gallery.value[0].src).arrayBuffer()), VALID_PNG_BYTES);

    // 2) 合法裸 WebP + 缓存命中响应头
    nextResp = () =>
      new Response(VALID_WEBP_BYTES, {
        status: 200,
        headers: { "Content-Type": "image/webp", "X-Nexus-Cache": "HIT" }
      });
    await panel.generateImage();
    assert.equal(panel.errorText.value, "");
    assert.equal(panel.gallery.value[0].mimeType, "image/webp");
    assert.equal(panel.gallery.value[0].ext, "webp");
    assert.deepEqual(new Uint8Array(await blobs.get(panel.gallery.value[0].src).arrayBuffer()), VALID_WEBP_BYTES);

    // 3) 合法裸 JPEG
    nextResp = () => new Response(VALID_JPEG_BYTES, { status: 200, headers: { "Content-Type": "image/jpeg" } });
    await panel.generateImage();
    assert.equal(panel.gallery.value[0].mimeType, "image/jpeg");
    assert.equal(panel.gallery.value[0].ext, "jpg");

    // 4) 同一 PNG 封装在标准 JSON b64_json 信封中仍正常解析
    nextResp = () =>
      new Response(JSON.stringify({ data: [{ b64_json: bytesToBase64(VALID_PNG_BYTES) }] }), {
        status: 200,
        headers: { "Content-Type": "application/json" }
      });
    await panel.generateImage();
    assert.equal(panel.errorText.value, "");
    assert.equal(panel.gallery.value.length, 4);
    assert.deepEqual(new Uint8Array(await blobs.get(panel.gallery.value[0].src).arrayBuffer()), VALID_PNG_BYTES);

    // 5) 拒绝裸 SVG 与伪装为 PNG 的 HTML 响应
    nextResp = () => new Response("<svg></svg>", { status: 200, headers: { "Content-Type": "image/svg+xml" } });
    await panel.generateImage();
    assert.match(panel.errorText.value, /不受支持的图像媒体类型/);
    assert.equal(panel.gallery.value.length, 4);

    nextResp = () => new Response("<!DOCTYPE html><script>1</script>", { status: 200, headers: { "Content-Type": "image/png" } });
    await panel.generateImage();
    assert.match(panel.errorText.value, /不受支持的图像媒体类型/);
    assert.equal(panel.gallery.value.length, 4);

    // 6) 普通 HTTP 500 错误响应绝不误报成功
    nextResp = () => new Response(JSON.stringify({ error: { message: "上游推理失败" } }), { status: 500 });
    await panel.generateImage();
    assert.match(panel.errorText.value, /上游推理失败/);
    assert.equal(panel.gallery.value.length, 4);
  } finally {
    scope.stop();
  }
});

// =========================================================================
// #83：流式 WAV 收尾仅 RIFF 占位时保留合法有限 data 长度与尾部元数据块
// =========================================================================

test("S95-#83：fixStreamingWavHeader 独立判定 RIFF/data 占位，保留合法有限 data 长度与尾部 JUNK 块", () => {
  const scope = vue.effectScope();
  try {
    const audio = scope.run(() =>
      loadSfcSetup(
        "features/playground/AudioPanel.vue",
        ["fixStreamingWavHeader"],
        {
          vue: { ...vue, onBeforeUnmount: () => {}, onDeactivated: () => {} },
          "./modelFetch": { modelFetch: async () => new Response() },
          "@/shared/api/client": { resolveApiUrl: (p) => p },
          "@/shared/stores/uiStore": { useUiStore: () => ({ notify: () => {} }) },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/friendlyErrors": { translateHttpError: (_s, _p, r) => r, translateNetworkError: (e) => String(e) },
          "./audioCapabilities": audioCapsMod,
          "./useSpeechVoice": {
            useSpeechVoice: () => ({
              selection: vue.ref(""),
              editorText: vue.ref(""),
              speakerGroups: vue.computed(() => []),
              designs: vue.computed(() => []),
              customAllowed: vue.computed(() => false),
              customLabel: vue.computed(() => ""),
              compatible: vue.computed(() => true),
              libraryEnabled: vue.computed(() => false),
              libraryState: vue.ref("idle"),
              savedVoice: vue.computed(() => null),
              select: () => {},
              loadVoices: () => {},
              updateVoices: () => {},
              resolve: (text) => ({ input: text, voice: "", params: {} }),
              restore: () => {}
            })
          },
          "./archiveResult": { archiveNodeId: () => undefined },
          "./downloadName": downloadNameMod,
          "./errorGuidance": errorGuidanceMod
        },
        {
          defineProps: () => ({ model: "Qwen/Qwen3-TTS", apiKey: "sk-fake", protocol: "openai-audio" }),
          defineEmits: () => () => {}
        }
      )
    );

    const postJunk = Uint8Array.from([1, 2, 3, 4]);

    // 1) 关键复现：仅 RIFF=0xFFFFFFFF 占位、data=4 有效有限长度、后带 12 字节 JUNK 块（总长 60B）
    const riffOnlyPlaceholder = buildSyntheticWav({
      samples: [100, 200],
      riffSizeOverride: 0xffffffff,
      dataSizeOverride: 4,
      postJunkBytes: postJunk
    });
    const fixed1 = audio.fixStreamingWavHeader(riffOnlyPlaceholder);
    const decoded1 = decodeStandardWavPcm16(fixed1);
    assert.equal(decoded1.riffSize, 52);
    assert.equal(decoded1.dataSize, 4, "已有合法有限 data 长度绝对不能被覆写成 16");
    assert.deepEqual(decoded1.samples, [100, 200]);
    assert.deepEqual(decoded1.trailingChunks, [{ id: "JUNK", size: 4, bytes: [1, 2, 3, 4] }]);

    // 2) RIFF=0 占位 + 有限 data=4 + 尾部 JUNK 块
    const riffZeroPlaceholder = buildSyntheticWav({
      samples: [100, 200],
      riffSizeOverride: 0,
      dataSizeOverride: 4,
      postJunkBytes: postJunk
    });
    const decoded2 = decodeStandardWavPcm16(audio.fixStreamingWavHeader(riffZeroPlaceholder));
    assert.equal(decoded2.riffSize, 52);
    assert.equal(decoded2.dataSize, 4);
    assert.deepEqual(decoded2.samples, [100, 200]);

    // 3) RIFF 与 data 均为占位值、无尾部块（总长 48B）
    const bothPlaceholders = buildSyntheticWav({
      samples: [100, 200],
      riffSizeOverride: 0xffffffff,
      dataSizeOverride: 0xffffffff
    });
    const decoded3 = decodeStandardWavPcm16(audio.fixStreamingWavHeader(bothPlaceholders));
    assert.equal(decoded3.riffSize, 40);
    assert.equal(decoded3.dataSize, 4);
    assert.deepEqual(decoded3.samples, [100, 200]);

    // 4) 两者均已为有效有限长度：原样返回不改动
    const alreadyValid = buildSyntheticWav({ samples: [100, 200], postJunkBytes: postJunk });
    const fixed4 = audio.fixStreamingWavHeader(alreadyValid);
    assert.equal(fixed4, alreadyValid);
    assert.deepEqual(decodeStandardWavPcm16(fixed4).samples, [100, 200]);

    // 5) 非法未对齐帧长度（PCM16 data=3 字节）：保留原样让下游报错，绝不盲目覆写
    const misaligned = buildSyntheticWav({
      samples: [100, 200],
      riffSizeOverride: 0xffffffff,
      dataSizeOverride: 3,
      postJunkBytes: postJunk
    });
    assert.equal(audio.fixStreamingWavHeader(misaligned), misaligned);
  } finally {
    scope.stop();
  }
});

// =========================================================================
// #87：Markdown 表格正确拆分转义竖线（\|）与行内代码内竖线（全量 + 增量 + 渲染）
// =========================================================================

test("S95-#87：chatMarkdown 表格支持转义竖线与行内代码竖线，不发生列错位或内容截断", async () => {
  const mkTable = (row) => `| 运算符 | 含义 |\n| --- | --- |\n${row}`;

  // 1) 普通对照
  const plainBlocks = chatMarkdownMod.parseMarkdown(mkTable("| PLUS | 加法 |"));
  assert.equal(plainBlocks[0].kind, "table");
  assert.deepEqual(plainBlocks[0].rows[0], [
    [{ kind: "text", text: "PLUS" }],
    [{ kind: "text", text: "加法" }]
  ]);

  // 2) 转义竖线 A\|B：必须解析为两个单元格 [A|B, 并列选项]
  const escapedDoc = mkTable("| A\\|B | 并列选项 |");
  const escapedBlocks = chatMarkdownMod.parseMarkdown(escapedDoc);
  assert.equal(escapedBlocks[0].kind, "table");
  assert.deepEqual(escapedBlocks[0].rows[0], [
    [{ kind: "text", text: "A|B" }],
    [{ kind: "text", text: "并列选项" }]
  ]);

  // 3) 行内代码中转义竖线 `a\|b` 与未转义竖线 `a|b`
  const codeEscapedDoc = mkTable("| `a\\|b` | 命令选项 |");
  const codeEscapedBlocks = chatMarkdownMod.parseMarkdown(codeEscapedDoc);
  assert.deepEqual(codeEscapedBlocks[0].rows[0], [
    [{ kind: "code", text: "a|b" }],
    [{ kind: "text", text: "命令选项" }]
  ]);

  const codeRawPipeDoc = mkTable("| `a|b` | 管道符选项 |");
  const codeRawPipeBlocks = chatMarkdownMod.parseMarkdown(codeRawPipeDoc);
  assert.deepEqual(codeRawPipeBlocks[0].rows[0], [
    [{ kind: "code", text: "a|b" }],
    [{ kind: "text", text: "管道符选项" }]
  ]);

  // 4) 行尾无尾竖线且以转义竖线结尾 | A | B\|
  const trailingEscaped = chatMarkdownMod.parseMarkdown(mkTable("| A | B\\|"));
  assert.deepEqual(trailingEscaped[0].rows[0], [
    [{ kind: "text", text: "A" }],
    [{ kind: "text", text: "B|" }]
  ]);

  // 5) 流式增量解析：先到达未完成行 `| A\`，再追加剩余合法内容，结果必须与全量解析完全一致
  const combinedDoc = [
    "| 运算符 | 含义 |",
    "| --- | --- |",
    "| PLUS | 加法 |",
    "| A\\|B | 并列选项 |",
    "| `a\\|b` | 命令选项 |",
    "| `c|d` | 管道组合 |"
  ].join("\n");
  const fullParsed = chatMarkdownMod.parseMarkdown(combinedDoc);
  let inc = null;
  const splitPoint = combinedDoc.indexOf("| A\\") + 4;
  inc = chatMarkdownMod.parseMarkdownIncremental(combinedDoc.slice(0, splitPoint), inc);
  inc = chatMarkdownMod.parseMarkdownIncremental(combinedDoc, inc);
  assert.deepEqual(inc.blocks, fullParsed);

  // 6) 原 ChatMarkdownView.vue 模板渲染验证：不丢列、保留行内代码、安全外链校验不变
  const props = vue.reactive({
    content: combinedDoc + "\n| [危险](javascript:alert(1)) | 拦截对照 |",
    streaming: false
  });
  const viewScope = vue.effectScope();
  try {
    const setup = viewScope.run(() =>
      loadSfcSetup(
        "features/playground/ChatMarkdownView.vue",
        ["blocks", "isLineNumbersShown", "toggleLineNumbers", "isCodeCollapsed", "toggleCodeExpand", "normalizeCodeLang"],
        {
          vue,
          "./chatMarkdown": chatMarkdownMod,
          "./codeHighlight": codeHighlightMod
        },
        {
          defineProps: () => props,
          withDefaults: (p) => p
        }
      )
    );
    const InlineStub = vue.defineComponent({
      props: ["nodes", "codeClass", "strongClass"],
      setup(p) {
        return () =>
          (p.nodes || []).map((n) =>
            n.kind === "code" ? vue.h("code", n.text) : n.kind === "link" ? vue.h("a", { href: n.href }, n.text) : n.text
          );
      }
    });
    const html = await renderSfcWithSetup(
      "features/playground/ChatMarkdownView.vue",
      { ...setup, props },
      props,
      {
        ChatMarkdownInline: InlineStub,
        HighlightedCodeBlock: passthroughComponent("HighlightedCodeBlock"),
        CopyButton: passthroughComponent("CopyButton"),
        ...iconProxy
      }
    );
    assert.match(html, /<td[^>]*>(?:<!--\[-->)?A\|B(?:<!--\]-->)?<\/td>\s*<td[^>]*>(?:<!--\[-->)?并列选项(?:<!--\]-->)?<\/td>/);
    assert.match(html, /<td[^>]*>(?:<!--\[-->)?<code>a\|b<\/code>(?:<!--\]-->)?<\/td>\s*<td[^>]*>(?:<!--\[-->)?命令选项(?:<!--\]-->)?<\/td>/);
    assert.match(html, /<td[^>]*>(?:<!--\[-->)?<code>c\|d<\/code>(?:<!--\]-->)?<\/td>\s*<td[^>]*>(?:<!--\[-->)?管道组合(?:<!--\]-->)?<\/td>/);
    assert.doesNotMatch(html, /href="javascript:/i);
  } finally {
    viewScope.stop();
  }
});

// =========================================================================
// #89 & #57：流式 WAV 实时播放器严格等待完整头后排播，且提前取消完整回收资源
// =========================================================================

test("S95-#89 & #57：createLiveWavStreamer 跨分片元数据头不误排播为 PCM，且提前中止完整回收 Reader 与 AudioContext", async () => {
  const scheduledSamples = [];
  let ctxCreateCount = 0;
  let ctxCloseCount = 0;
  let sourceStopCount = 0;

  class FakeAudioContext {
    constructor() {
      ctxCreateCount += 1;
      this.currentTime = 0;
      this.destination = {};
      this.closed = false;
    }
    createBuffer(channels, frameCount, sampleRate) {
      const channelData = Array.from({ length: channels }, () => new Float32Array(frameCount));
      return {
        duration: frameCount / sampleRate,
        getChannelData: (ch) => channelData[ch],
        _channelData: channelData
      };
    }
    createBufferSource() {
      return {
        buffer: null,
        onended: null,
        connect() {},
        start() {
          const ch0 = this.buffer._channelData[0];
          for (let i = 0; i < ch0.length; i += 1) {
            scheduledSamples.push(Math.round(ch0[i] * 32768));
          }
        },
        stop() {
          sourceStopCount += 1;
        },
        disconnect() {}
      };
    }
    async close() {
      if (!this.closed) {
        this.closed = true;
        ctxCloseCount += 1;
      }
    }
  }

  let fetchImpl = async () => new Response();
  const deactivatedHooks = [];
  const scope = vue.effectScope();
  try {
    const audio = scope.run(() =>
      loadSfcSetup(
        "features/playground/AudioPanel.vue",
        ["createLiveWavStreamer", "fixStreamingWavHeader", "inputText", "streamEnabled", "generateAudio", "cancelGenerate", "loading"],
        {
          vue: { ...vue, onBeforeUnmount: () => {}, onDeactivated: (fn) => deactivatedHooks.push(fn) },
          "./modelFetch": { modelFetch: (...args) => fetchImpl(...args) },
          "@/shared/api/client": { resolveApiUrl: (p) => p },
          "@/shared/stores/uiStore": { useUiStore: () => ({ notify: () => {} }) },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/friendlyErrors": { translateHttpError: (_s, _p, r) => r, translateNetworkError: (e) => String(e) },
          "./audioCapabilities": audioCapsMod,
          "./useSpeechVoice": {
            useSpeechVoice: () => ({
              selection: vue.ref(""),
              editorText: vue.ref(""),
              speakerGroups: vue.computed(() => []),
              designs: vue.computed(() => []),
              customAllowed: vue.computed(() => false),
              customLabel: vue.computed(() => ""),
              compatible: vue.computed(() => true),
              libraryEnabled: vue.computed(() => false),
              libraryState: vue.ref("idle"),
              savedVoice: vue.computed(() => null),
              select: () => {},
              loadVoices: () => {},
              updateVoices: () => {},
              resolve: (text) => ({ input: text, voice: "", params: {} }),
              restore: () => {}
            })
          },
          "./archiveResult": { archiveNodeId: () => undefined },
          "./downloadName": downloadNameMod,
          "./errorGuidance": errorGuidanceMod
        },
        {
          AudioContext: FakeAudioContext,
          OfflineAudioContext: class {
            async decodeAudioData() {
              return { length: 2, numberOfChannels: 1 };
            }
          },
          URL: { createObjectURL: () => "blob:aud-live", revokeObjectURL: () => {} },
          window: { setInterval: () => 1, clearInterval: () => {} },
          defineProps: () => ({ model: "Qwen/Qwen3-TTS", apiKey: "sk-nexus-fake-aud", protocol: "openai-audio" }),
          defineEmits: () => () => {}
        }
      )
    );

    const preJunk = Uint8Array.from([1, 2, 3, 4]);
    const wavWithPreJunk = buildSyntheticWav({ samples: [100, 200], preJunkBytes: preJunk });
    assert.equal(wavWithPreJunk.byteLength, 60);

    // 1) 核心复现：60 字节含前置 JUNK 的合法 WAV 按 44/16 分两段喂入
    scheduledSamples.length = 0;
    const p1 = audio.createLiveWavStreamer();
    p1.feed(wavWithPreJunk.subarray(0, 44));
    assert.deepEqual(scheduledSamples, [], "头与前置 JUNK 未收齐前绝不得排播任何字节");
    p1.feed(wavWithPreJunk.subarray(44));
    assert.deepEqual(scheduledSamples, [100, 200], "收齐 data 块后仅排播真实 PCM 采样 [100, 200]");
    p1.stop();

    // 2) 逐字节喂入（跨越 RIFF/fmt/JUNK/data 头及 16 位采样字节边界）
    scheduledSamples.length = 0;
    const p2 = audio.createLiveWavStreamer();
    for (let i = 0; i < wavWithPreJunk.byteLength; i += 1) {
      p2.feed(wavWithPreJunk.subarray(i, i + 1));
    }
    assert.deepEqual(scheduledSamples, [100, 200]);
    p2.stop();

    // 3) 整包一次喂入
    scheduledSamples.length = 0;
    const p3 = audio.createLiveWavStreamer();
    p3.feed(wavWithPreJunk);
    assert.deepEqual(scheduledSamples, [100, 200]);
    p3.stop();

    // 4) 无元数据标准 WAV 按 44 字节头边界拆分
    const stdWav = buildSyntheticWav({ samples: [100, 200] });
    scheduledSamples.length = 0;
    const p4 = audio.createLiveWavStreamer();
    p4.feed(stdWav.subarray(0, 44));
    assert.deepEqual(scheduledSamples, []);
    p4.feed(stdWav.subarray(44));
    assert.deepEqual(scheduledSamples, [100, 200]);
    p4.stop();

    // 5) data 后带尾部 JUNK：按有限 data 边界止播，绝不将尾块误排播为 PCM
    const wavWithPostJunk = buildSyntheticWav({ samples: [100, 200], postJunkBytes: Uint8Array.from([9, 8, 7, 6]) });
    scheduledSamples.length = 0;
    const p5 = audio.createLiveWavStreamer();
    p5.feed(wavWithPostJunk.subarray(0, 46));
    p5.feed(wavWithPostJunk.subarray(46));
    assert.deepEqual(scheduledSamples, [100, 200]);
    assert.equal(audio.fixStreamingWavHeader(wavWithPostJunk), wavWithPostJunk);
    p5.stop();

    // 6) #57 提前停止播放：取消流读取器、中止 AbortController、停止音源并关闭 AudioContext，后续分片不再重建上下文
    let readerCancelled = false;
    let signalAborted = false;
    let streamController = null;
    const beforeCreates = ctxCreateCount;
    const beforeCloses = ctxCloseCount;
    const beforeStops = sourceStopCount;

    fetchImpl = async (_url, opts) => {
      opts.signal.addEventListener("abort", () => {
        signalAborted = true;
      });
      const stream = new ReadableStream({
        start(ctrl) {
          streamController = ctrl;
          ctrl.enqueue(stdWav);
        },
        cancel() {
          readerCancelled = true;
        }
      });
      return new Response(stream, { status: 200, headers: { "Content-Type": "audio/wav" } });
    };

    audio.streamEnabled.value = true;
    audio.inputText.value = "测试中途取消流式音频资源回收";
    const runPromise = audio.generateAudio();
    await new Promise((resolve) => setTimeout(resolve, 20));
    assert.equal(ctxCreateCount, beforeCreates + 1, "首包 PCM 到达应创建实时 AudioContext");

    audio.cancelGenerate();
    await runPromise;
    assert.equal(signalAborted, true, "cancelGenerate 必须中止 AbortController");
    assert.equal(readerCancelled, true, "cancelGenerate 必须取消底层流读取器");
    assert.ok(sourceStopCount > beforeStops, "cancelGenerate 必须停止已排播的音源节点");
    assert.equal(ctxCloseCount, beforeCloses + 1, "cancelGenerate 必须关闭实时 AudioContext");
    assert.equal(audio.loading.value, false);
    assert.ok(streamController !== null);
  } finally {
    scope.stop();
  }
});

// =========================================================================
// #91：转写详细时间戳跨分钟舍入统一按整数厘秒进位（59.999 -> 01:00.00）
// =========================================================================

test("S95-#91：formatSegmentTime 跨分钟正确进位，展示/复制/归档一致且原始 JSON 毫秒值完整保留", async () => {
  const archived = [];
  let nextResp = null;
  const props = vue.reactive({ model: "openai/whisper-large-v3-turbo", apiKey: "sk-nexus-fake-asr" });
  const scope = vue.effectScope();
  try {
    const panel = scope.run(() =>
      loadSfcSetup(
        "features/playground/TranscriptionPanel.vue",
        ["formatSegmentTime", "file", "responseFormat", "text", "rawResultPayload", "transcribe"],
        {
          vue: { ...vue, onBeforeUnmount: () => {}, onDeactivated: () => {} },
          "./modelFetch": { modelFetch: async () => nextResp() },
          "@/shared/api/client": { resolveApiUrl: (p) => p },
          "@/shared/stores/uiStore": { useUiStore: () => ({ notify: () => {} }) },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/friendlyErrors": { translateHttpError: (_s, _p, r) => r, translateNetworkError: (e) => String(e) },
          "./errorGuidance": errorGuidanceMod,
          "./archiveResult": { archiveNodeId: () => undefined }
        },
        {
          FormData: class { append() {} },
          window: { setInterval: () => 1, clearInterval: () => {} },
          defineProps: () => props,
          defineEmits: () => (ev, payload) => {
            if (ev === "archive") archived.push(payload);
          }
        }
      )
    );

    // 1) 边界表全量断言：绝不出现 00:60.00 或 01:60.00
    const cases = [
      [0, "00:00.00"],
      [59.994, "00:59.99"],
      [59.995, "01:00.00"],
      [59.999, "01:00.00"],
      [60, "01:00.00"],
      [119.999, "02:00.00"],
      [120, "02:00.00"],
      [3599.999, "60:00.00"],
      [-1, "00:00.00"],
      [Number.NaN, "00:00.00"]
    ];
    for (const [sec, expected] of cases) {
      const out = panel.formatSegmentTime(sec);
      assert.equal(out, expected, `秒数 ${sec} 期望显示 ${expected}`);
      const secPart = Number(out.split(":")[1]);
      assert.ok(secPart < 60, `格式化结果 ${out} 的秒数部分必须严格小于 60`);
    }

    // 2) 完整转写展示、归档文本与原始详细 JSON 一致性验证
    const payload = {
      text: "第一句第二句",
      segments: [
        { start: 59.999, end: 60.14, text: "第一句" },
        { start: 119.999, end: 120.05, text: "第二句" }
      ],
      duration: 120.05
    };
    const fakeWav = new Blob([buildSyntheticWav()], { type: "audio/wav" });
    fakeWav.name = "minute-boundary.wav";
    panel.file.value = fakeWav;
    panel.responseFormat.value = "verbose_json";
    nextResp = () =>
      new Response(JSON.stringify(payload), {
        status: 200,
        headers: { "Content-Type": "application/json" }
      });

    await panel.transcribe();
    const expectedDisplay = "[01:00.00 → 01:00.14] 第一句\n[02:00.00 → 02:00.05] 第二句";
    assert.equal(panel.text.value, expectedDisplay);
    assert.doesNotMatch(panel.text.value, /:60\./);
    assert.equal(archived[0]?.outputText, expectedDisplay, "归档文本必须与展示/复制文本严格一致");

    // 原始详细 JSON 必须原样保留毫秒浮点值
    const rawJson = JSON.parse(panel.rawResultPayload.value);
    assert.equal(rawJson.segments[0].start, 59.999);
    assert.equal(rawJson.segments[1].start, 119.999);
  } finally {
    scope.stop();
  }
});
