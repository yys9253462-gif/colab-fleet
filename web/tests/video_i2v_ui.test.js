// 视频图生首尾帧参考图、内置中文改写与改写对比区专项前端回归测试
import test from "node:test";
import assert from "node:assert/strict";
import * as vue from "vue";
import * as formatUtil from "../src/shared/utils/format.ts";
import * as safeUrlUtil from "../src/shared/utils/safeUrl.ts";
import * as errorGuidance from "../src/features/playground/errorGuidance.ts";
import {
  iconProxy,
  loadSfcSetup,
  loadTs,
  passthroughComponent,
  readSrc,
  renderSfcWithSetup
} from "./s54-setup.js";

const videoCapsMod = loadTs("features/playground/videoCapabilities.ts");
const audioCapsMod = loadTs("features/playground/audioCapabilities.ts", {
  "./kokoroSpeakers": loadTs("features/playground/kokoroSpeakers.ts")
});

const TINY_PNG_BYTES = new Uint8Array([
  0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
  0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
  0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01
]);

function makeFakeImageFile(name, type, bytes = TINY_PNG_BYTES) {
  const blob = new Blob([bytes], { type });
  Object.defineProperty(blob, "name", { value: name });
  return blob;
}

function createVideoPanelFixture(overrides = {}) {
  const props = vue.reactive({
    model: "MiniMaxAI/MiniMax-H3",
    recipeId: "model-minimax-h3",
    pipelineKind: undefined,
    apiKey: "sk-nexus-fake-video-test",
    issuingKey: false,
    prefillPrompt: null,
    ...(overrides.props || {})
  });
  const captured = { requests: [], archives: [], notices: [] };
  const scope = vue.effectScope();
  const panel = scope.run(() =>
    loadSfcSetup(
      "features/playground/VideoPanel.vue",
      [
        "promptText",
        "frames",
        "fps",
        "steps",
        "resolution",
        "enhancePromptEnabled",
        "firstFrameImage",
        "lastFrameImage",
        "activeDropSlot",
        "imageError",
        "loading",
        "elapsedSec",
        "activeJobId",
        "jobStatusText",
        "jobProgress",
        "errorText",
        "errorGuide",
        "videos",
        "videoCaps",
        "isMiniMaxH3",
        "minSteps",
        "hasOverride",
        "frameOptions",
        "frameGridHint",
        "fpsOptions",
        "resolutionOptions",
        "promptHasChinese",
        "languageBadge",
        "showEnglishPromptNotice",
        "videoGenerationMode",
        "SAMPLE_PROMPTS",
        "MAX_VIDEOS",
        "applyFrameImage",
        "clearFrameImage",
        "swapFrameImages",
        "handlePasteImage",
        "resetNeutral",
        "generateVideo",
        "cancelGenerate",
        "formatFrameSourceTag"
      ],
      {
        vue: { ...vue, onBeforeUnmount: () => {}, onDeactivated: () => {} },
        "./modelFetch": {
          modelFetch:
            overrides.modelFetch ||
            (async (url, opts = {}) => {
              if (url === "/v1/videos/jobs") {
                captured.requests.push({ url, body: JSON.parse(String(opts.body)) });
                return {
                  ok: true,
                  status: 200,
                  headers: new Headers({ "content-type": "application/json" }),
                  text: async () =>
                    JSON.stringify({
                      job_id: "vjob-i2v-1",
                      status: "completed",
                      video_url: "/v1/videos/files/clip_001.mp4",
                      original_prompt: "海边日落慢镜头",
                      enhanced_prompt:
                        "integrated_multimodal_description: Golden sunset waves rolling onto rocky shore.\noverall_soundscape: Ocean waves.\nnon_diegetic_music: None.",
                      prompt_rewrite_mode: "builtin_h3_qwen3vl"
                    })
                };
              }
              throw new Error(`未预期的请求路径：${url}`);
            })
        },
        "@/shared/api/client": { resolveApiUrl: (p) => p },
        "@/shared/stores/uiStore": { useUiStore: () => ({ notify: (...args) => captured.notices.push(args) }) },
        "@/shared/utils/format": formatUtil,
        "@/shared/utils/safeUrl": safeUrlUtil,
        "@/shared/utils/friendlyErrors": {
          translateHttpError: (_s, _p, r) => r || "请求失败",
          translateNetworkError: (e) => (e instanceof Error ? e.message : String(e))
        },
        "./archiveResult": { archiveNodeId: () => "node-gpu-1" },
        "./downloadName": { buildReadableDownloadName: () => "星穹视频.mp4" },
        "./errorGuidance": errorGuidance,
        "./videoCapabilities": videoCapsMod
      },
      {
        URL: { createObjectURL: () => "blob:video-test", revokeObjectURL: () => {} },
        TextDecoder,
        Headers,
        ReadableStream,
        window: { setInterval: () => 1, clearInterval: () => {} },
        defineProps: () => props,
        defineEmits: () => (ev, payload) => {
          if (ev === "archive") captured.archives.push(payload);
        },
        ...(overrides.globals || {})
      }
    )
  );
  return { panel, props, captured, scope };
}

// =========================================================================
// 1. 能力矩阵全量 11 款内置模型 + 同仓多配方消歧 + 中文检测
// =========================================================================

test("VID-01：videoCapabilities 精确覆盖全部 11 款内置视频模型及 Comfy-Org/Wan-2.2 同仓消歧", () => {
  const matrix = [
    ["MiniMaxAI/MiniMax-H3", "model-minimax-h3", "modular_minimax_h3", true, true, true, true, "builtin_h3_qwen3vl", 124],
    ["unsloth/LTX-2.5-FP8", "model-ltx25-diffusers", "", true, false, false, false, "", 1],
    ["Wan-AI/Wan2.2-T2V-A14B-Diffusers", "model-wan22-t2v-a14b", "", false, false, true, false, "", 1],
    ["BestWishYsh/Helios-Distilled", "model-helios-distilled", "", false, false, true, false, "", 1],
    ["Comfy-Org/Wan-2.2", "model-wan22-ti2v-5b", "comfy_wan22_5b", true, false, true, false, "", 1],
    ["kandinskylab/Kandinsky-5.0-T2V-Lite-distilled16steps-5s", "model-kandinsky5-t2v-lite", "comfy_kandinsky5_lite", false, false, true, false, "", 1],
    ["Lightricks/LTX-Video", "model-ltx-video-2b", "comfy_ltx_video_2b", true, false, false, false, "", 1],
    ["Comfy-Org/Wan-2.1", "model-wan21-t2v-13b", "comfy_wan21_13b", false, false, true, false, "", 1],
    ["Comfy-Org/Wan-2.2", "model-wan22-t2v-a14b-l4-4step", "comfy_wan22_a14b_4step", false, false, true, false, "", 1],
    ["Comfy-Org/Hunyuan-Video-1.5", "model-hunyuan-video-15-l4", "comfy_hunyuan15_4step", false, false, true, false, "", 1],
    ["Lightricks/LTX-Video", "model-ltx-video-13b-distilled", "comfy_ltx_video_13b", true, false, false, false, "", 1]
  ];

  for (const [model, recipeId, pipelineKind, first, last, nativeZh, rewrite, rewriteMode, minFrames] of matrix) {
    const cap = videoCapsMod.videoCapabilities(model, recipeId, pipelineKind);
    assert.equal(cap.known, true, `${recipeId} 必须命中内置能力表`);
    assert.equal(cap.supportsFirstFrame, first, `${recipeId} supportsFirstFrame 不符`);
    assert.equal(cap.supportsLastFrame, last, `${recipeId} supportsLastFrame 不符`);
    assert.equal(cap.nativeChinese, nativeZh, `${recipeId} nativeChinese 不符`);
    assert.equal(cap.builtinPromptRewrite, rewrite, `${recipeId} builtinPromptRewrite 不符`);
    assert.equal(cap.rewriteMode, rewriteMode, `${recipeId} rewriteMode 不符`);
    assert.equal(cap.minFrames, minFrames, `${recipeId} minFrames 不符`);
  }

  // 同仓 Comfy-Org/Wan-2.2 消歧：仅按 pipelineKind 或 recipeId 可开启 5B 首帧，无消歧/传 null 时保守关闭防 A14B 误放行
  assert.equal(videoCapsMod.videoCapabilities("Comfy-Org/Wan-2.2").supportsFirstFrame, false);
  assert.equal(videoCapsMod.videoCapabilities("Comfy-Org/Wan-2.2", null).supportsFirstFrame, false);
  assert.equal(videoCapsMod.videoCapabilities("Comfy-Org/Wan-2.2", "model-wan22-ti2v-5b").supportsFirstFrame, true);
  assert.equal(videoCapsMod.videoCapabilities("Comfy-Org/Wan-2.2", undefined, "comfy_wan22_5b").supportsFirstFrame, true);
  assert.equal(videoCapsMod.videoCapabilities("Comfy-Org/Wan-2.2", "model-wan22-t2v-a14b-l4-4step").supportsFirstFrame, false);
  assert.equal(videoCapsMod.videoCapabilities("Comfy-Org/Wan-2.2", undefined, "comfy_wan22_a14b_4step").supportsFirstFrame, false);

  // bf16 回退仓 Wan-AI/Wan2.2-TI2V-5B-Diffusers 无需 recipeId 也可识别支持首帧
  const wan5bDiffusers = videoCapsMod.videoCapabilities("Wan-AI/Wan2.2-TI2V-5B-Diffusers");
  assert.equal(wan5bDiffusers.known, true);
  assert.equal(wan5bDiffusers.supportsFirstFrame, true);
  assert.equal(wan5bDiffusers.supportsLastFrame, false);
  assert.equal(wan5bDiffusers.nativeChinese, true);

  // 自定义配方与未知模型
  const customCap = videoCapsMod.videoCapabilities("MiniMaxAI/MiniMax-H3", "recipe-custom-video");
  assert.equal(customCap.known, false);
  assert.equal(customCap.supportsFirstFrame, false);
  assert.equal(customCap.builtinPromptRewrite, false);

  // hasChinesePrompt 判定
  assert.equal(videoCapsMod.hasChinesePrompt("航拍日落海面"), true);
  assert.equal(videoCapsMod.hasChinesePrompt("cinematic sunset aerial shot 4k"), false);
  assert.equal(videoCapsMod.hasChinesePrompt(""), false);

  // formatVideoRewriteModeLabel / videoRewriteModeTone / shouldShowVideoRewriteDetails 全枚举校验（严禁裸露英文枚举键）
  assert.equal(videoCapsMod.formatVideoRewriteModeLabel("builtin_h3_qwen3vl"), "同卡 Qwen3-VL 已自动改写");
  assert.equal(videoCapsMod.formatVideoRewriteModeLabel("fallback"), "改写回退原提示词");
  assert.equal(videoCapsMod.formatVideoRewriteModeLabel("off"), "已关闭自动改写");
  assert.equal(videoCapsMod.formatVideoRewriteModeLabel("skipped_english"), "英文直出未改写");
  assert.equal(videoCapsMod.formatVideoRewriteModeLabel("skipped"), "未触发改写");
  assert.equal(videoCapsMod.formatVideoRewriteModeLabel("unexpected_future_enum"), "提示词改写");
  assert.equal(videoCapsMod.videoRewriteModeTone("builtin_h3_qwen3vl"), "success");
  assert.equal(videoCapsMod.videoRewriteModeTone("fallback"), "warning");
  assert.equal(videoCapsMod.videoRewriteModeTone("off"), "neutral");
  assert.equal(videoCapsMod.videoRewriteModeTone("skipped_english"), "neutral");
  assert.equal(videoCapsMod.videoRewriteModeTone("skipped"), "neutral");
  assert.equal(videoCapsMod.videoRewriteModeTone("unexpected_future_enum"), "neutral");
  assert.equal(videoCapsMod.shouldShowVideoRewriteDetails({ promptRewriteMode: "skipped" }), false);
  assert.equal(videoCapsMod.shouldShowVideoRewriteDetails({ promptRewriteMode: "off" }), true);
  assert.equal(videoCapsMod.shouldShowVideoRewriteDetails({ promptRewriteMode: "skipped_english" }), true);
  assert.equal(videoCapsMod.shouldShowVideoRewriteDetails({ promptRewriteMode: "fallback" }), true);
  assert.equal(videoCapsMod.shouldShowVideoRewriteDetails({ enhancedPrompt: "rewritten", promptRewriteMode: "skipped" }), true);
});

// =========================================================================
// 2. 首/尾帧发包字段、互换、粘贴与前端安全校验/压缩
// =========================================================================

test("VID-02：首/尾帧发包精确携带 image_url/last_image_url，拒收非法类型并支持自动缩放压缩与互换", async () => {
  let canvasDraws = 0;
  const fakeDoc = {
    createElement(tag) {
      if (tag !== "canvas") return {};
      return {
        width: 0,
        height: 0,
        getContext() {
          return {
            clearRect() {},
            drawImage() {
              canvasDraws += 1;
            }
          };
        },
        toDataURL(mime) {
          return `data:${mime};base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAAB`;
        }
      };
    }
  };
  class FakeBigImage {
    set src(_v) {
      this.naturalWidth = 3840;
      this.naturalHeight = 2160;
      if (typeof this.onload === "function") this.onload();
    }
  }

  const { panel, captured, scope } = createVideoPanelFixture({
    globals: {
      document: fakeDoc,
      Image: FakeBigImage
    }
  });

  try {
    // 1) 非白名单 SVG / GIF 必须被前端拦截，不得写入状态
    await panel.applyFrameImage("first", makeFakeImageFile("xss.svg", "image/svg+xml"));
    assert.equal(panel.firstFrameImage.value, null);
    assert.match(panel.imageError.value, /仅支持 PNG \/ JPEG \/ WebP/);

    await panel.applyFrameImage("first", makeFakeImageFile("anim.gif", "image/gif"));
    assert.equal(panel.firstFrameImage.value, null);
    assert.match(panel.imageError.value, /仅支持 PNG \/ JPEG \/ WebP/);

    // 2) 4K 大图（3840x2160）自动缩放至长边 <= 1920px 并标记 compressed
    await panel.applyFrameImage("first", makeFakeImageFile("frame_a.png", "image/png"));
    assert.ok(panel.firstFrameImage.value);
    assert.equal(panel.firstFrameImage.value.width, 1920);
    assert.equal(panel.firstFrameImage.value.height, 1080);
    assert.equal(panel.firstFrameImage.value.compressed, true);
    assert.ok(canvasDraws >= 1);
    assert.equal(panel.videoGenerationMode.value, "首帧图生");

    // 3) 剪贴板粘贴图片：首帧已有且支持尾帧时自动填入尾帧；纯文本粘贴不阻断
    let preventedText = false;
    panel.handlePasteImage({
      clipboardData: { files: [], items: [{ kind: "string", type: "text/plain" }] },
      preventDefault() {
        preventedText = true;
      }
    });
    assert.equal(preventedText, false, "粘贴纯文本不得被图片粘贴处理器拦截");

    let preventedImg = false;
    panel.handlePasteImage({
      clipboardData: {
        files: [makeFakeImageFile("frame_b.webp", "image/webp")],
        items: []
      },
      preventDefault() {
        preventedImg = true;
      }
    });
    await new Promise((r) => setTimeout(r, 20));
    assert.equal(preventedImg, true);
    assert.ok(panel.lastFrameImage.value);
    assert.equal(panel.videoGenerationMode.value, "首尾帧过渡");

    // 4) 互换首尾帧并验证发包携带 image_url 与 last_image_url
    const beforeFirstName = panel.firstFrameImage.value.name;
    const beforeLastName = panel.lastFrameImage.value.name;
    panel.swapFrameImages();
    assert.equal(panel.firstFrameImage.value.name, beforeLastName);
    assert.equal(panel.lastFrameImage.value.name, beforeFirstName);

    panel.promptText.value = "海边日落慢镜头";
    await panel.generateVideo();
    assert.equal(captured.requests.length, 1);
    const sent = captured.requests[0].body;
    assert.match(sent.image_url, /^data:image\/(png|jpeg|webp);base64,/);
    assert.match(sent.last_image_url, /^data:image\/(png|jpeg|webp);base64,/);
    assert.equal("image" in sent, false, "应统一发标准 image_url 而非别名 image");
    assert.equal("last_image" in sent, false, "应统一发标准 last_image_url 而非别名 last_image");

    // 5) 清空首帧仅留尾帧 -> 尾帧图生，仅发 last_image_url
    panel.clearFrameImage("first");
    assert.equal(panel.videoGenerationMode.value, "尾帧图生");
    await panel.generateVideo();
    const sentLastOnly = captured.requests[1].body;
    assert.equal("image_url" in sentLastOnly, false);
    assert.match(sentLastOnly.last_image_url, /^data:image\/(png|jpeg|webp);base64,/);
  } finally {
    scope.stop();
  }
});

// =========================================================================
// 3. enhance_prompt 默认省略 / false / 不支持模型绝不携带 + archive 零 Base64 泄漏
// =========================================================================

test("VID-03：enhance_prompt 遵守默认省略、关闭传 false、不支持模型零字段，且 archive 零 Base64 泄漏", async () => {
  const { panel, props, captured, scope } = createVideoPanelFixture();
  try {
    // 1) MiniMax-H3 默认开启改写 + 中文 + 带首尾帧：发包省略 enhance_prompt，archive 严禁含 Base64
    await panel.applyFrameImage("first", makeFakeImageFile("start.png", "image/png"));
    await panel.applyFrameImage("last", makeFakeImageFile("end.png", "image/png"));
    panel.promptText.value = "晨雾中的山间列车驶过铁桥";
    await panel.generateVideo();

    const body1 = captured.requests[0].body;
    assert.equal("enhance_prompt" in body1, false, "支持改写且开关默认开启时应省略 enhance_prompt 交由后端默认自动改写");
    assert.ok(body1.image_url.startsWith("data:image/png;base64,"));
    assert.ok(body1.last_image_url.startsWith("data:image/png;base64,"));

    const arch1 = captured.archives[0];
    assert.ok(arch1, "必须派发 archive 归档事件");
    assert.equal(arch1.params.has_first_frame, true);
    assert.equal(arch1.params.has_last_frame, true);
    assert.equal("image_url" in arch1.params, false, "archive.params 严禁携带 image_url");
    assert.equal("last_image_url" in arch1.params, false, "archive.params 严禁携带 last_image_url");
    assert.equal(JSON.stringify(arch1).includes("data:image/"), false, "archive 载荷任何位置均严禁泄漏图片 Base64");

    // 2) MiniMax-H3 关闭改写开关：显式发送 enhance_prompt: false
    panel.enhancePromptEnabled.value = false;
    await panel.generateVideo();
    const body2 = captured.requests[1].body;
    assert.equal(body2.enhance_prompt, false, "关闭改写开关时必须显式发送 enhance_prompt: false");

    // 3) 切到不支持改写且仅支持首帧的 LTX-2.5 FP8：即使开关曾为 false，发包绝不携带 enhance_prompt！
    props.model = "unsloth/LTX-2.5-FP8";
    props.recipeId = "model-ltx25-diffusers";
    await vue.nextTick();
    // 切换模型必须自动清空不兼容的尾帧，保留首帧
    assert.ok(panel.firstFrameImage.value, "切至支持首帧的模型时应保留首帧");
    assert.equal(panel.lastFrameImage.value, null, "切至不支持尾帧的模型时必须自动清空尾帧");
    assert.ok(captured.notices.some((n) => /尾帧/.test(String(n[1] || ""))), "清空尾帧时应给出通知");

    await panel.generateVideo();
    const body3 = captured.requests[2].body;
    assert.equal("enhance_prompt" in body3, false, "不支持改写的模型发包严禁携带 enhance_prompt 字段");
    assert.ok(body3.image_url.startsWith("data:image/png;base64,"));
    assert.equal("last_image_url" in body3, false);

    // 4) 切到纯文生模型 HunyuanVideo-1.5：自动清空首帧，纯文生归档 params 不夹带多余布尔键（兼容视觉归档断言）
    props.model = "Comfy-Org/Hunyuan-Video-1.5";
    props.recipeId = "model-hunyuan-video-15-l4";
    await vue.nextTick();
    assert.equal(panel.firstFrameImage.value, null, "切至纯文生模型必须自动清空首帧");
    assert.ok(captured.notices.some((n) => /纯文生/.test(String(n[1] || ""))), "清空首帧时应给出通知");

    await panel.generateVideo();
    const body4 = captured.requests[3].body;
    assert.equal("image_url" in body4, false);
    assert.equal("last_image_url" in body4, false);
    assert.equal("enhance_prompt" in body4, false);
    assert.deepEqual(Object.keys(captured.archives[3].params), [], "纯文生无覆盖参数时归档 params 应保持洁净空对象");
  } finally {
    scope.stop();
  }
});

// =========================================================================
// 4. 真实模板渲染：语言徽标、推荐英文提醒、纯文生单行提示、改写对比折叠区与回退态
// =========================================================================

test("VID-04：VideoPanel 模板真实渲染首尾帧槽、语言徽标、英文提醒条、改写对比折叠区与回退说明", async () => {
  const CopyButtonStub = vue.defineComponent({
    name: "CopyButton",
    props: ["text", "label", "toastTarget", "size"],
    render() {
      return vue.h("button", { type: "button", "data-copy-text": this.text }, this.label || "复制");
    }
  });
  const StatusBadgeStub = vue.defineComponent({
    name: "StatusBadge",
    props: ["label", "tone", "size"],
    render() {
      return vue.h("span", this.label);
    }
  });

  async function renderPanel(panel, props) {
    return renderSfcWithSetup(
      "features/playground/VideoPanel.vue",
      {
        ...panel,
        props,
        ...formatUtil,
        buildReadableDownloadName: () => "星穹视频.mp4",
        formatVideoRewriteModeLabel: videoCapsMod.formatVideoRewriteModeLabel,
        videoRewriteModeTone: videoCapsMod.videoRewriteModeTone,
        shouldShowVideoRewriteDetails: videoCapsMod.shouldShowVideoRewriteDetails
      },
      {},
      {
        ModelMark: passthroughComponent("ModelMark"),
        PreviewMark: passthroughComponent("PreviewMark"),
        StatusBadge: StatusBadgeStub,
        CopyButton: CopyButtonStub,
        ...iconProxy
      }
    );
  }

  // 场景 A：MiniMax-H3（双槽 + 内置改写徽标与开关 + 成功改写对比区 + 回退/关闭/英文直出说明）
  const fixA = createVideoPanelFixture();
  try {
    fixA.panel.promptText.value = "海边日落慢镜头";
    await fixA.panel.generateVideo();
    // 再塞入回退、关闭改写与英文直出结果，验证全部 5 种跨层模式的中文化与语义色系
    fixA.panel.videos.value.push(
      {
        id: "vid-fallback",
        url: "/v1/videos/files/fallback.mp4",
        isBlob: false,
        model: "MiniMaxAI/MiniMax-H3",
        prompt: "雨夜霓虹",
        originalPrompt: "雨夜霓虹",
        promptRewriteMode: "fallback",
        meta: "直链 MP4 · 耗时 5 秒"
      },
      {
        id: "vid-off",
        url: "/v1/videos/files/off.mp4",
        isBlob: false,
        model: "MiniMaxAI/MiniMax-H3",
        prompt: "湖面清晨微风",
        originalPrompt: "湖面清晨微风",
        promptRewriteMode: "off",
        meta: "直链 MP4 · 耗时 6 秒"
      },
      {
        id: "vid-en",
        url: "/v1/videos/files/en.mp4",
        isBlob: false,
        model: "MiniMaxAI/MiniMax-H3",
        prompt: "cinematic drone shot over golden valley",
        originalPrompt: "cinematic drone shot over golden valley",
        promptRewriteMode: "skipped_english",
        meta: "直链 MP4 · 耗时 7 秒"
      }
    );
    const htmlH3 = await renderPanel(fixA.panel, fixA.props);
    assert.match(htmlH3, /data-testid="first-frame-slot"/, "MiniMax-H3 必须渲染首帧槽");
    assert.match(htmlH3, /data-testid="last-frame-slot"/, "MiniMax-H3 必须渲染尾帧槽");
    assert.match(htmlH3, /内置中文自动改写（零额外显卡）/, "MiniMax-H3 必须展示内置改写徽标");
    assert.match(htmlH3, /智能改写中文提示词/, "MiniMax-H3 必须展示智能改写开关");
    assert.match(htmlH3, /<details[^>]*data-testid="video-rewrite-details"/, "存在改写结果时必须使用原生 details 折叠对比区");
    assert.match(htmlH3, /<summary>[\s\S]*提示词改写对比[\s\S]*bg-emerald-500\/15[\s\S]*同卡 Qwen3-VL 已自动改写[\s\S]*<\/summary>/);
    assert.match(htmlH3, /integrated_multimodal_description:/);
    assert.match(htmlH3, /复制改写词/);
    assert.match(htmlH3, /bg-amber-500\/15[^>]*>改写回退原提示词<\/span>/);
    assert.match(htmlH3, /已温和回退并直接使用原始提示词直出视频/);
    assert.match(htmlH3, /bg-slate-500\/15[^>]*>已关闭自动改写<\/span>/, "off 模式必须使用中性灰徽标并中文化");
    assert.match(htmlH3, /已按您的设置关闭内置中文自动改写/);
    assert.match(htmlH3, /bg-slate-500\/15[^>]*>英文直出未改写<\/span>/, "skipped_english 模式必须使用中性灰徽标并中文化");
    assert.match(htmlH3, /检测到提示词为英文，已直接按英文原词生成/);
    assert.doesNotMatch(htmlH3, /改写模式：|skipped_english/, "界面严禁裸露原始英文改写枚举键");

    // 场景 B：LTX-2.5 FP8（仅首帧槽 + 推荐英文提示词 + 中文输入触发温和提醒）
    fixA.props.model = "unsloth/LTX-2.5-FP8";
    fixA.props.recipeId = "model-ltx25-diffusers";
    await vue.nextTick();
    const htmlLtx25 = await renderPanel(fixA.panel, fixA.props);
    assert.match(htmlLtx25, /data-testid="first-frame-slot"/);
    assert.doesNotMatch(htmlLtx25, /data-testid="last-frame-slot"/, "LTX-2.5 不得渲染尾帧槽");
    assert.match(htmlLtx25, /推荐英文提示词/);
    assert.match(htmlLtx25, /data-testid="video-english-prompt-notice"/, "输入中文时必须展示温和英文提醒条");
    assert.doesNotMatch(htmlLtx25, /data-testid="video-rewrite-toggle-box"/, "不支持内置改写时不得展示改写开关");

    // 场景 C：纯文生模型 Wan2.1 1.3B（无上传槽 + 单行纯文生说明 + 原生支持中英文 + 仅返 skipped 不渲染空改写折叠区）
    fixA.props.model = "Comfy-Org/Wan-2.1";
    fixA.props.recipeId = "model-wan21-t2v-13b";
    fixA.panel.videos.value = [
      {
        id: "vid-plain-skipped",
        url: "/v1/videos/files/plain.mp4",
        isBlob: false,
        model: "Comfy-Org/Wan-2.1",
        prompt: "晨雾竹林",
        originalPrompt: "晨雾竹林",
        promptRewriteMode: "skipped",
        meta: "直链 MP4 · 耗时 4 秒"
      }
    ];
    await vue.nextTick();
    const htmlT2v = await renderPanel(fixA.panel, fixA.props);
    assert.doesNotMatch(htmlT2v, /data-testid="video-ref-section"/, "纯文生模型不得展示参考图上传区");
    assert.match(htmlT2v, /当前模型为纯文生视频，不支持参考图输入/);
    assert.match(htmlT2v, /原生支持中英文/);
    assert.doesNotMatch(htmlT2v, /data-testid="video-english-prompt-notice"/);
    assert.doesNotMatch(htmlT2v, /data-testid="video-rewrite-details"/, "普通无改写模型仅返回 skipped 且无改写词时不得渲染空折叠区");
  } finally {
    fixA.scope.stop();
  }
});

// =========================================================================
// 5. 同步接口回退 JSON 改写字段回传 + PlaygroundPage.vue videoDeployment 消歧
// =========================================================================

test("VID-05：同步 JSON 回退路径完整提取改写字段，PlaygroundPage.videoDeployment 正确传递与冲突消歧", async () => {
  // 1) 同步回退 /v1/videos/generations 返回 JSON 带 enhanced_prompt 与 prompt_rewrite_mode
  const syncFix = createVideoPanelFixture({
    modelFetch: async (url) => {
      if (url === "/v1/videos/jobs") {
        return { ok: false, status: 404, headers: new Headers(), text: async () => "Not Found" };
      }
      if (url === "/v1/videos/generations") {
        return {
          ok: true,
          status: 200,
          headers: new Headers({ "content-type": "application/json" }),
          text: async () =>
            JSON.stringify({
              data: [{ url: "/v1/videos/files/sync_out.mp4", frames: 124, fps: 24 }],
              original_prompt: "古风少女在竹林抚琴",
              enhanced_prompt: "integrated_multimodal_description: Woman in traditional attire playing guqin in bamboo grove.",
              prompt_rewrite_mode: "builtin_h3_qwen3vl"
            })
        };
      }
      throw new Error(`未预期路径：${url}`);
    }
  });
  try {
    syncFix.panel.promptText.value = "古风少女在竹林抚琴";
    await syncFix.panel.generateVideo();
    assert.equal(syncFix.panel.videos.value.length, 1);
    assert.equal(syncFix.panel.videos.value[0].promptRewriteMode, "builtin_h3_qwen3vl");
    assert.match(syncFix.panel.videos.value[0].enhancedPrompt, /guqin in bamboo grove/);
  } finally {
    syncFix.scope.stop();
  }

  // 2) PlaygroundPage.vue videoDeployment 消歧：唯一部署透传 recipe_id，同仓双配方并存返回 null
  const depsData = vue.ref({
    items: [
      {
        id: "dep-wan5b",
        model_name: "Comfy-Org/Wan-2.2",
        recipe_id: "model-wan22-ti2v-5b",
        status: "running",
        gateway_access: { protocol: "openai-video" }
      }
    ]
  });
  const pgScope = vue.effectScope();
  try {
    const page = pgScope.run(() =>
      loadSfcSetup(
        "features/playground/PlaygroundPage.vue",
        ["activeTab", "selectedModel", "videoDeployment"],
        {
          vue: { ...vue, onMounted: () => {}, defineAsyncComponent: () => passthroughComponent("AsyncStub") },
          "vue-router": { useRoute: () => vue.reactive({ query: {} }), useRouter: () => ({ replace() {}, push() {} }) },
          "@tanstack/vue-query": {
            useQuery: (opts) =>
              opts?.queryKey?.[0] === "playground-tasks"
                ? { data: vue.ref({ items: [] }), isFetching: vue.ref(false), error: vue.ref(null), refetch() {} }
                : { data: depsData, isLoading: vue.ref(false), isFetching: vue.ref(false), isSuccess: vue.ref(true), refetch() {} },
            useMutation: (o) => ({ ...o, isPending: vue.ref(false), mutate() {} }),
            useQueryClient: () => ({ invalidateQueries() {} })
          },
          "@/shared/api/deploymentList": { deploymentListQuery: () => ({ queryKey: ["recipe-deployments"] }) },
          "@/shared/api/client": { apiFetch: async () => ({}) },
          "@/shared/stores/uiStore": { useUiStore: () => ({ notify() {}, toasts: [], privacyMask: false }) },
          "@/shared/stores/draftStore": { useDraftStore: () => ({ consumePlaygroundDraft: () => null, setDeployNodeDraft() {} }) },
          "@/shared/utils/format": formatUtil,
          "./usePlaygroundKey": {
            usePlaygroundKey: () => ({
              apiKeyInput: vue.ref("sk-fake"),
              invalidateKey() {},
              receiveDeploymentKey() {},
              resetForModeSwitch() {},
              syncDeploymentKeyTab() {},
              usingDeploymentKey: vue.ref(false),
              canUseDeploymentKey: vue.ref(false),
              useDeploymentKey() {}
            })
          },
          "./audioCapabilities": audioCapsMod
        },
        { window: { scrollTo() {} } }
      )
    );
    page.activeTab.value = "video";
    page.selectedModel.value = "Comfy-Org/Wan-2.2";
    await vue.nextTick();
    assert.equal(page.videoDeployment.value?.recipe_id, "model-wan22-ti2v-5b", "单配方部署必须精确透传 model-wan22-ti2v-5b");

    // 同仓同时在线 5B 与 A14B -> videoDeployment 必须返 null，防止误开放首帧给 A14B
    depsData.value = {
      items: [
        ...depsData.value.items,
        {
          id: "dep-wana14b",
          model_name: "Comfy-Org/Wan-2.2",
          recipe_id: "model-wan22-t2v-a14b-l4-4step",
          status: "running",
          gateway_access: { protocol: "openai-video" }
        }
      ]
    };
    await vue.nextTick();
    assert.equal(page.videoDeployment.value, null, "同仓多配方并存时必须返回 null 走保守纯文生");
  } finally {
    pgScope.stop();
  }

  // 3) 静态防线核查：既有测试定位符完好保留
  const videoSrc = readSrc("features/playground/VideoPanel.vue");
  assert.match(videoSrc, /isSafeMediaMime\(declaredMime,\s*"video"\)/);
  assert.match(videoSrc, /buildReadableDownloadName\('星穹视频',\s*v\.model,\s*v\.prompt,\s*(?:v\.ext\s*\|\|\s*)?'mp4'\)/);
  assert.match(videoSrc, /watch\(\s*\(\)\s*=>\s*props\.model/);
  assert.doesNotMatch(videoSrc, /\|\|\s*parsed\.task_id\s*\|\|\s*parsed\.id/);
  assert.match(videoSrc, /描述画面主体/);
  assert.match(videoSrc, /立即生成短视频/);
  assert.match(videoSrc, /视频已进入异步渲染队列/);
});
