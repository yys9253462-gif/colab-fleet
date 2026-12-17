// 第 54 轮 S53-P2-78 回归测试：双能力音频模型停在转写子视图时复用同模型语音合成任务，自动切回语音合成并完整预填
import test from "node:test";
import assert from "node:assert/strict";
import * as vue from "vue";
import * as formatUtil from "../src/shared/utils/format.ts";
import { loadSfcSetup, loadTs } from "./s54-setup.js";

const kokoroMod = loadTs("features/playground/kokoroSpeakers.ts");
const audioCaps = loadTs("features/playground/audioCapabilities.ts", { "./kokoroSpeakers": kokoroMod });

test("S54 S53-P2-78：双能力音频模型在转写子视图时复用同模型语音合成归档，必须切回 speech 并回填全部提示词与参数", async () => {
  const scope = vue.effectScope();
  try {
    const props = vue.reactive({
      model: "custom/omni-audio-dual",
      apiKey: "sk-test",
      protocol: "openai-audio",
      recipeId: "recipe-custom-dual",
      deploymentPending: false,
      prefillPrompt: null
    });
    const restoredCalls = [];
    const panel = scope.run(() =>
      loadSfcSetup(
        "features/playground/AudioPanel.vue",
        ["capabilities", "operation", "inputText", "speedInput", "responseFormat"],
        {
          vue: { ...vue, onDeactivated: () => {}, onBeforeUnmount: () => {} },
          "./modelFetch": { modelFetch: async () => new Response() },
          "@/shared/api/client": { resolveApiUrl: (u) => u },
          "@/shared/stores/uiStore": { useUiStore: () => vue.reactive({ notify() {} }) },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/friendlyErrors": { translateHttpError: (s) => String(s), translateNetworkError: () => "网络错误" },
          "./audioCapabilities": audioCaps,
          "./useSpeechVoice": {
            useSpeechVoice: () => ({
              selection: vue.ref(""),
              editorText: vue.ref(""),
              speakerGroups: vue.ref([]),
              designs: vue.ref([]),
              customAllowed: vue.ref(true),
              customLabel: vue.ref("音色"),
              compatible: vue.ref(true),
              libraryEnabled: vue.ref(false),
              libraryState: vue.ref("idle"),
              savedVoice: vue.ref(null),
              select: () => {},
              loadVoices: async () => {},
              updateVoices: () => {},
              resolve: () => ({}),
              restore: (params) => restoredCalls.push(params)
            })
          },
          "./archiveResult": { archiveNodeId: () => "" },
          "./downloadName": { buildReadableDownloadName: () => "audio.wav" },
          "./errorGuidance": { classifyPlaygroundError: () => null, sanitizeMediaMime: () => "audio/wav" }
        },
        {
          defineProps: () => props,
          defineEmits: () => () => {}
        }
      )
    );

    // 确认模型为双能力模型（同时支持语音合成与转写）
    assert.equal(panel.capabilities.value.speech, true);
    assert.equal(panel.capabilities.value.transcription, true);

    // 用户先在面板内部切换到「转写音频」子视图
    panel.operation.value = "transcription";
    await vue.nextTick();
    assert.equal(panel.operation.value, "transcription");

    // 点击复用同模型的语音合成归档任务（props.model/protocol/recipeId 不变，仅 prefillPrompt 变更）
    props.prefillPrompt = {
      id: 7,
      text: "清晨微风拂过海面，请用温柔语速朗读。",
      params: { speed: 1.25, response_format: "mp3", voice: "nova" }
    };
    await vue.nextTick();

    assert.equal(panel.operation.value, "speech", "复用语音合成归档任务时，必须从转写子视图自动切回语音合成子视图");
    assert.equal(panel.inputText.value, "清晨微风拂过海面，请用温柔语速朗读。", "必须完整回填语音合成提示词，不得静默丢弃");
    assert.equal(panel.speedInput.value, 1.25, "必须完整回填语速参数");
    assert.equal(panel.responseFormat.value, "mp3", "必须完整回填音频格式参数");
    assert.equal(restoredCalls.length, 1, "必须调用音色恢复逻辑");
    assert.equal(restoredCalls[0].voice, "nova");

    // 边界：纯转写模型（不支持 speech）不得被误切到 speech
    props.model = "openai/whisper-large-v3";
    props.protocol = "audio-transcriptions";
    await vue.nextTick();
    assert.equal(panel.capabilities.value.speech, false);
    assert.equal(panel.operation.value, "transcription");
    props.prefillPrompt = { id: 8, text: "不应生效", params: { speed: 1.5 } };
    await vue.nextTick();
    assert.equal(panel.operation.value, "transcription", "纯转写模型不得被强切到不支持的 speech 视图");
  } finally {
    scope.stop();
  }
});
