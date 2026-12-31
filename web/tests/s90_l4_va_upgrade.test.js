// S90 L4 视频与语音前端体验、试验场异步/流式/字幕导出升级与全站 141 款计数同步专项测试
import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import * as vue from "vue";
import * as formatUtil from "../src/shared/utils/format.ts";
import * as safeUrlUtil from "../src/shared/utils/safeUrl.ts";
import * as vramEstimate from "../src/features/recipes/vramEstimate.ts";
import * as nodeSource from "../src/features/recipes/nodeSource.ts";
import * as errorGuidance from "../src/features/playground/errorGuidance.ts";
import {
  iconProxy,
  loadSfcSetup,
  loadTs,
  passthroughComponent,
  readSrc,
  renderSfcWithSetup
} from "./s54-setup.js";

const audioCaps = loadTs("features/playground/audioCapabilities.ts", {
  "./kokoroSpeakers": loadTs("features/playground/kokoroSpeakers.ts")
});
const videoCaps = loadTs("features/playground/videoCapabilities.ts");

const readRepo = (rel) => readFileSync(new URL("../../" + rel, import.meta.url), "utf8");

// =========================================================================
// 1. describeVideoAcceleration 视频量化/蒸馏路线、护栏与帧数网格实测
// =========================================================================

test("S90-01：describeVideoAcceleration 精准映射视频量化路线、SageAttention、3D-VAE 分块、低步数禁 TeaCache 与帧数网格", () => {
  // 非视频引擎返回 null
  assert.equal(vramEstimate.describeVideoAcceleration({ workflow_json: { engine: "vllm" } }, {}, "L4-24GB"), null);
  assert.equal(vramEstimate.describeVideoAcceleration({ workflow_json: { engine: "diffusers-image" } }, {}, "L4-24GB"), null);
  assert.equal(vramEstimate.describeVideoAcceleration({ workflow_json: { engine: "tts-server" } }, {}, "L4-24GB"), null);

  // 核心视频量化/蒸馏路线中文映射
  const routeCases = [
    ["fp8_4step", "FP8 + 4步闪电", 4],
    ["fp16_4step", "4步闪电直出", 4],
    ["bf16_4step", "BF16 + 4步闪电", 4],
    ["bf16_distilled_8step", "8步蒸馏", 8],
    ["fp8_distilled_8step", "FP8 + 8步蒸馏", 8],
    ["bf16_16step", "16步蒸馏", 16]
  ];
  for (const [quantTag, expectedLabel, expectedSteps] of routeCases) {
    const summary = vramEstimate.describeVideoAcceleration(
      {
        id: "model-wan22-t2v-a14b-l4-4step",
        model_repo: "Comfy-Org/Wan-2.2",
        default_quant: quantTag,
        workflow_json: { engine: "diffusers-video", quant_tag: quantTag, steps: expectedSteps, sage_attention: "on", vae_tiling: "on", teacache: "off" }
      },
      { quant_tag: quantTag },
      "L4-24GB"
    );
    assert.ok(summary, `视频路线 ${quantTag} 必须返回加速摘要`);
    assert.equal(summary.routeLabel, expectedLabel, `视频路线 ${quantTag} 应映射为「${expectedLabel}」`);
    assert.equal(summary.recommendedSteps, expectedSteps, `视频路线 ${quantTag} 建议步数应为 ${expectedSteps}`);
    assert.ok(summary.badges.some((b) => b.label === expectedLabel));
  }

  // Wan/混元/Kandinsky 4k+1 网格 + 低步数强开 TeaCache 警示 + 3D-VAE 分块防尾帧爆显存
  const wan4Step = vramEstimate.describeVideoAcceleration(
    {
      id: "model-wan22-t2v-a14b-l4-4step",
      model_repo: "Comfy-Org/Wan-2.2",
      workflow_json: { engine: "diffusers-video", quant_tag: "fp8_4step", steps: 4, sage_attention: "on", vae_tiling: "on" }
    },
    { quant_tag: "fp8_4step", sage_attention: "on", vae_tiling: "on", teacache: "on" },
    "L4-24GB"
  );
  assert.ok(wan4Step.badges.some((b) => b.label.includes("SageAttention 加速已开启")));
  assert.ok(wan4Step.badges.some((b) => b.label.includes("3D-VAE 分块防尾帧爆显存")));
  assert.ok(wan4Step.badges.some((b) => b.label.includes("低步数蒸馏禁 TeaCache")));
  assert.ok(wan4Step.warnings.some((w) => /TeaCache/.test(w)), "4 步蒸馏视频开启 TeaCache 必须输出警示");
  assert.match(wan4Step.frameGridHint, /4k\+1/, "Wan/混元/Kandinsky 必须提示 4k+1 帧数网格");

  // LTX 8k+1 网格 + T4 算力跳过 SageAttention 与 FP8 拦截警示
  const ltxOnT4 = vramEstimate.describeVideoAcceleration(
    {
      id: "model-ltx-video-13b-distilled",
      model_repo: "Lightricks/LTX-Video",
      workflow_json: { engine: "diffusers-video", quant_tag: "fp8_distilled_8step", steps: 8 }
    },
    { quant_tag: "fp8_distilled_8step", sage_attention: "on", vae_tiling: "off" },
    "T4-16GB"
  );
  assert.match(ltxOnT4.frameGridHint, /8k\+1/, "LTX 系列必须提示 8k+1 帧数网格");
  assert.ok(ltxOnT4.warnings.some((w) => /SM80/.test(w)), "T4 必须提示跳过 SageAttention");
  assert.ok(ltxOnT4.warnings.some((w) => /不支持 FP8/.test(w)), "T4 选 FP8 视频必须警示");
  assert.ok(ltxOnT4.warnings.some((w) => /尾帧爆显存/.test(w)), "关闭 3D-VAE 分块必须提示尾帧爆显存风险");

  // MiniMax-H3 >=124 帧网格
  const h3 = vramEstimate.describeVideoAcceleration(
    {
      id: "model-minimax-h3",
      model_repo: "MiniMaxAI/MiniMax-H3",
      workflow_json: { engine: "diffusers-video", pipeline_kind: "modular_minimax_h3", steps: 30 }
    },
    {},
    "G4-Blackwell-96GB"
  );
  assert.match(h3.frameGridHint, />=124/, "MiniMax-H3 必须提示 >=124 帧网格");
});

// =========================================================================
// 2. describeAudioAcceleration 推理引擎、并发路数、流式首包、共卡与中文枚举实测
// =========================================================================

test("S90-02：describeAudioAcceleration 准确区分四类音频引擎、并发路数、共卡/音乐独占警示且全量枚举无裸露英文", () => {
  // 非音频引擎返回 null
  assert.equal(vramEstimate.describeAudioAcceleration({ workflow_json: { engine: "vllm" } }, {}, "L4-24GB"), null);
  assert.equal(vramEstimate.describeAudioAcceleration({ workflow_json: { engine: "diffusers-video" } }, {}, "L4-24GB"), null);

  // 1) SGLang Omni 高并发真流式 + 支持 ASR+TTS 同卡常驻
  const sglangTts = vramEstimate.describeAudioAcceleration(
    {
      id: "model-qwen3-tts-l4",
      model_repo: "Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice",
      estimated_vram_gb: 12.0,
      workflow_json: {
        engine: "tts-server",
        pipeline_kind: "qwen3_tts_sglang_omni",
        audio_backend: "sglang-omni",
        max_num_seqs: 12,
        stream_chunked: "on",
        co_resident_group: "tts"
      }
    },
    { max_num_seqs: 12, stream_chunked: "on" },
    "L4-24GB"
  );
  assert.equal(sglangTts.engineLabel, "SGLang Omni 高并发真流式");
  assert.match(sglangTts.concurrencyLabel, /12 路/);
  assert.match(sglangTts.streamingLabel, /真流式/);
  assert.equal(sglangTts.supportsCoResident, true);
  assert.ok(sglangTts.badges.some((b) => b.label.includes("支持 ASR+TTS 同卡常驻")));

  // 2) CTranslate2 批处理转写
  const ct2Asr = vramEstimate.describeAudioAcceleration(
    {
      id: "model-faster-whisper-large-v3-turbo",
      model_repo: "mobiuslabsgmbh/faster-whisper-large-v3-turbo",
      default_quant: "faster-whisper",
      estimated_vram_gb: 3.0,
      workflow_json: {
        engine: "transformers-audio",
        pipeline_kind: "faster_whisper_asr",
        audio_backend: "faster-whisper",
        co_resident_group: "asr"
      }
    },
    { compute_type: "int8_float16" },
    "L4-24GB"
  );
  assert.equal(ct2Asr.engineLabel, "CTranslate2 批处理转写");
  assert.equal(ct2Asr.supportsCoResident, true);
  assert.ok(ct2Asr.badges.some((b) => b.label.includes("INT8+FP16")));

  // 3) Diffusers BF16 音乐直驻：明确提示「建议独占单卡、勿与语音共卡」
  const musicAce = vramEstimate.describeAudioAcceleration(
    {
      id: "model-acestep-1.5-xl-turbo",
      model_repo: "ACE-Music/acestep-v15-xl-turbo-diffusers",
      default_quant: "bf16",
      estimated_vram_gb: 15.0,
      workflow_json: {
        engine: "tts-server",
        pipeline_kind: "acestep15_xl_turbo_diffusers",
        co_resident_group: "music"
      }
    },
    { quant_tag: "bf16" },
    "L4-24GB"
  );
  assert.equal(musicAce.engineLabel, "Diffusers BF16 音乐直驻");
  assert.equal(musicAce.isMusic, true);
  assert.equal(musicAce.supportsCoResident, false);
  assert.match(musicAce.coResidentHint, /建议独占单卡、勿与语音共卡/);
  assert.ok(musicAce.warnings.some((w) => w.includes("建议独占单卡、勿与语音共卡")));

  // 4) 原生单路 TTS
  const nativeTts = vramEstimate.describeAudioAcceleration(
    {
      id: "model-voxcpm2",
      model_repo: "openbmb/VoxCPM2",
      estimated_vram_gb: 7.5,
      workflow_json: { engine: "tts-server", co_resident_group: "tts" }
    },
    {},
    "T4-16GB"
  );
  assert.equal(nativeTts.engineLabel, "原生单路");

  // 5) 全量新增视频/语音枚举中文化，严禁裸露英文键
  const enumPairs = [
    ["quant_tag", "fp8_4step"],
    ["quant_tag", "fp16_4step"],
    ["quant_tag", "bf16_4step"],
    ["quant_tag", "bf16_16step"],
    ["quant_tag", "bf16_distilled_8step"],
    ["quant_tag", "fp8_distilled_8step"],
    ["quant_tag", "bf16_offload"],
    ["max_num_seqs", "8"],
    ["max_num_seqs", "12"],
    ["max_num_seqs", "16"],
    ["compute_type", "float16"],
    ["compute_type", "int8_float16"],
    ["stream_chunked", "on"],
    ["stream_chunked", "off"]
  ];
  for (const [key, opt] of enumPairs) {
    const label = vramEstimate.formatAdvancedOptionLabel(key, opt);
    assert.notEqual(label, opt, `${key}=${opt} 不得裸露原始英文/数字键值`);
    assert.match(label, /[\u4e00-\u9fa5]/, `${key}=${opt} 必须返回简体中文标签，实际：${label}`);
  }
});

// =========================================================================
// 3. DeployWizardModal.vue 视频/语音加速卡片渲染与 estimateRequest 动态透传实测
// =========================================================================

test("S90-03：DeployWizardModal 渲染视频与语音加速卡，切换 quant_tag 或 max_num_seqs 实时重算显存", async () => {
  const wanVideoRecipe = {
    id: "model-wan22-ti2v-5b",
    name: "Wan2.2 TI2V 5B（L4 4步闪电）",
    category: "video",
    default_gpu: "L4-24GB",
    default_quant: "fp16_4step",
    estimated_vram_gb: 16.0,
    estimated_disk_gb: 20,
    model_repo: "Comfy-Org/Wan-2.2",
    workflow_json: {
      engine: "diffusers-video",
      pipeline_kind: "comfy_wan22_5b",
      quant_tag: "fp16_4step",
      steps: 4,
      sage_attention: "on",
      vae_tiling: "on",
      teacache: "off"
    },
    extracted_params: [
      { key: "quant_tag", label: "视频加速路线", type: "string", default: "fp16_4step", options: ["fp16_4step", "diffusers_bf16"] },
      { key: "steps", label: "去噪步数", type: "number", default: 4 },
      { key: "sage_attention", label: "注意力加速", type: "string", default: "on", options: ["on", "off"] },
      { key: "vae_tiling", label: "3D-VAE 分块", type: "string", default: "on", options: ["on", "off"] }
    ]
  };

  const sglangAudioRecipe = {
    id: "model-voxcpm2-l4",
    name: "VoxCPM2 L4 并发真流式",
    category: "audio",
    default_gpu: "L4-24GB",
    default_quant: "bf16",
    estimated_vram_gb: 13.0,
    estimated_disk_gb: 8,
    model_repo: "openbmb/VoxCPM2",
    workflow_json: {
      engine: "tts-server",
      pipeline_kind: "voxcpm2_sglang_omni",
      audio_backend: "sglang-omni",
      quantization: "bf16",
      max_num_seqs: 8,
      stream_chunked: "on",
      co_resident_group: "tts"
    },
    extracted_params: [
      { key: "quantization", label: "推理精度", type: "string", default: "bf16", options: ["bf16"] },
      { key: "max_num_seqs", label: "最大并发路数", type: "number", default: 8, options: ["4", "8", "12"] },
      { key: "stream_chunked", label: "分块流式", type: "string", default: "on", options: ["on", "off"] }
    ]
  };

  const observedRequests = [];
  const estimateRef = vue.ref({
    estimate_basis: "recipe_baseline",
    required_vram_gb: 16.0,
    estimated_disk_gb: 20.0,
    tiers: [{ gpu_type: "L4-24GB", vram_gb: 24, usable_vram_gb: 22.49, headroom_gb: 6.49, status: "safe", reason: "就绪" }],
    node_capacities: [
      { node_id: "node-l4", total_vram_gb: 22.49, occupied_vram_gb: 0, required_vram_gb: 16.0, active_deployments: 0, allow_force_override: true }
    ]
  });

  const props = vue.reactive({
    open: true,
    recipe: wanVideoRecipe,
    nodes: [
      { id: "node-l4", name: "L4 主力卡", source_type: "colab", status: "running", mode: "live", gpu_type: "L4-24GB", vram_total_gb: 22.49 }
    ],
    nodesUpdatedAt: 100,
    nodesRequestedAt: 90,
    activeDeployments: [],
    preferredNodeId: "node-l4"
  });

  const scope = vue.effectScope();
  try {
    const wizard = scope.run(() =>
      loadSfcSetup(
        "features/recipes/DeployWizardModal.vue",
        [
          "ui", "isStrata", "isDiffusersImage", "isDiffusersVideo", "isAudio",
          "strataConfigParams", "imageAccelParams", "imageAccelSummary",
          "videoAccelParams", "videoAccelSummary", "audioAccelParams", "audioAccelSummary",
          "showTopQuantParam", "imageParamLabel", "applyRecommendedImageSteps", "applyRecommendedVideoSteps",
          "formParams", "estimateRequest", "estimate", "onlineNodes", "selectedNodeId", "chosenNode",
          "chosenNodeBusyModel", "capacity", "capacityById", "coexistBlockedReason", "canCoexistOnBusyNode",
          "coexistBlockedByExclusive", "busyStrategy", "confirmReplaceBusy", "vramStatus", "vramSegments",
          "chosenVramGuard", "ramStatus", "ramBlocked", "diskBreakdown", "diskMeterPercent", "effectiveDiskGb",
          "effectiveTotalNeededGb", "dynamicVramGb", "chosenNodeIsSsh", "chosenNodeEndpoint",
          "chosenNodeDiskBudget", "blockedByVram", "vramOnlyBlocked", "diskBlocked",
          "allowForceOverrideForChosen", "hardwareBlocked", "chosenNodeLocked", "chosenNodeLockHolder",
          "confirmLockedNode", "needsLockedConfirm", "needsReplaceConfirm", "blockedByKey",
          "fixedState", "fixedUnavailable", "fixedModelName", "requestFixedKey", "confirmShare",
          "needsHfToken", "hasEffectiveHfToken", "savedHfTokenInfo", "hfTokenInput", "saveHfToken",
          "quantParam", "contextParam", "vllmAccelSummary", "vllmAccelParams", "uncensoredLoraInfo",
          "uncensoredLoraEnabled", "otherParams", "advancedOpen", "deploying", "deployError",
          "deployResult", "successHostNode", "mustReselectNode", "idleFitNode", "loading", "estimateError",
          "formatNodeOption", "chooseNode", "switchToLowRamMode", "handleSubmit", "goRacer", "retry",
          "forceOverride", "extractedParams"
        ],
        {
          vue,
          "vue-router": { useRouter: () => ({ push() {} }) },
          "@/features/accounts/remoteNode": { isDiscoveredCloud: () => false },
          "@/shared/api/client": {
            ApiError: Error,
            apiFetch: async (url) => (String(url).startsWith("/api/recipes/fixed-key") ? { enabled: false } : {})
          },
          "@/shared/stores/uiStore": { useUiStore: () => vue.reactive({ privacyMask: false, notify() {} }) },
          "@/shared/stores/draftStore": { useDraftStore: () => ({ setRacerDraft() {}, setPlaygroundDraft() {} }) },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/safeUrl": { safeHref: (u) => u || "" },
          "../playground/audioCapabilities": audioCaps,
          "./useVramMatrix": {
            useVramMatrix: (reqRef) => {
              vue.watch(reqRef, (val) => { if (val) observedRequests.push({ ...val }); }, { immediate: true, flush: "sync" });
              return { result: estimateRef, updatedAt: vue.ref(100), requestedAt: vue.ref(90), loading: vue.ref(false), error: vue.ref(""), retry() {} };
            },
            describeEstimate: () => "按配方基线估算"
          },
          "./vramEstimate": vramEstimate,
          "./nodeSource": nodeSource
        },
        { withDefaults: (d) => d, defineProps: () => props, defineEmits: () => () => {} }
      )
    );

    // 1) 视频配方：渲染「L4 视频加速引擎」卡片并透传 quant_tag
    assert.equal(wizard.isDiffusersVideo.value, true);
    assert.equal(wizard.estimateRequest.value.quant_tag, "fp16_4step");
    assert.equal(wizard.estimateRequest.value.quantization, "fp16_4step");
    const videoHtml = await renderSfcWithSetup(
      "features/recipes/DeployWizardModal.vue",
      {
        ...wizard, props, open: props.open, recipe: props.recipe,
        ...vramEstimate, ...nodeSource, ...formatUtil,
        describeEstimate: () => "按配方基线估算", safeHref: (u) => u || "", emit: () => {}, router: { push() {} }
      },
      {},
      {
        ModalDialog: passthroughComponent("ModalDialog"),
        DeploySuccessView: passthroughComponent("DeploySuccessView"),
        FixedKeySwitch: passthroughComponent("FixedKeySwitch"),
        RouterLink: passthroughComponent("RouterLink"),
        ...iconProxy
      }
    );
    assert.match(videoHtml, /data-testid="video-accel-section"/);
    assert.match(videoHtml, /L4 视频加速引擎/);
    assert.match(videoHtml, /4步闪电直出/);
    assert.match(videoHtml, /3D-VAE 分块防尾帧爆显存/);
    assert.match(videoHtml, /4k\+1/);

    // 切换视频 quant_tag 立即重算并联动步数 4 -> 30
    const beforeVideoSwitch = observedRequests.length;
    wizard.formParams.quant_tag = "diffusers_bf16";
    await vue.nextTick();
    assert.ok(observedRequests.length > beforeVideoSwitch, "切换视频 quant_tag 必须立即触发显存重算");
    assert.equal(observedRequests.at(-1).quant_tag, "diffusers_bf16");
    assert.equal(wizard.formParams.steps, 30, "切至 diffusers_bf16 应自动联动为 30 步");

    // 2) 语音配方：渲染「L4 语音并发与流式引擎」卡片并透传 max_num_seqs
    props.recipe = sglangAudioRecipe;
    await vue.nextTick();
    assert.equal(wizard.isAudio.value, true);
    assert.equal(wizard.estimateRequest.value.max_num_seqs, 8, "estimateRequest 必须透传初始 max_num_seqs=8");

    const beforeSeqSwitch = observedRequests.length;
    wizard.formParams.max_num_seqs = 12;
    await vue.nextTick();
    assert.ok(observedRequests.length > beforeSeqSwitch, "切换 max_num_seqs 必须实时重算显存");
    assert.equal(observedRequests.at(-1).max_num_seqs, 12, "切换后 estimateRequest 必须透传 max_num_seqs=12");

    const audioHtml = await renderSfcWithSetup(
      "features/recipes/DeployWizardModal.vue",
      {
        ...wizard, props, open: props.open, recipe: props.recipe,
        ...vramEstimate, ...nodeSource, ...formatUtil,
        describeEstimate: () => "按配方基线估算", safeHref: (u) => u || "", emit: () => {}, router: { push() {} }
      },
      {},
      {
        ModalDialog: passthroughComponent("ModalDialog"),
        DeploySuccessView: passthroughComponent("DeploySuccessView"),
        FixedKeySwitch: passthroughComponent("FixedKeySwitch"),
        RouterLink: passthroughComponent("RouterLink"),
        ...iconProxy
      }
    );
    assert.match(audioHtml, /data-testid="audio-accel-section"/);
    assert.match(audioHtml, /L4 语音并发与流式引擎/);
    assert.match(audioHtml, /SGLang Omni 高并发真流式/);
    assert.match(audioHtml, /并发 12 路/);
  } finally {
    scope.stop();
  }
});

// =========================================================================
// 4. audioCapabilities.ts 补齐 8 款 L4 仓库与 SGLang Omni 禁训练音色实测
// =========================================================================

test("S90-04：audioCapabilities 完整覆盖 8 款新增/补齐 L4 仓库，区分音乐控件、克隆与 SGLang Omni 禁 lora_id", () => {
  // 3 款音乐仓库：music=true, lyrics=true, duration=true, voice=style
  for (const repo of [
    "ace-music/ace-step1.5",
    "ace-music/acestep-v15-xl-turbo",
    "ace-music/acestep-v15-xl-turbo-diffusers"
  ]) {
    const cap = audioCaps.audioCapabilities(repo, "audio-speech", "model-acestep-1.5-xl-turbo");
    assert.equal(cap.builtin, true, `${repo} 必须命中内置能力表`);
    assert.equal(cap.music, true, `${repo} 必须识别为音乐模型`);
    assert.equal(cap.lyrics, true, `${repo} 必须开启歌词控件`);
    assert.equal(cap.duration, true, `${repo} 必须开启歌曲时长控件`);
    assert.equal(cap.voice, "style");
    assert.equal(cap.steps, true);
    assert.equal(cap.seed, true);
  }

  // 4 款 SGLang Omni 参考音克隆 TTS：clone=true, sglangOmni=true, trainFamily=""
  for (const [repo, recipeId] of [
    ["zyphra/zonos3-mini", "model-zonos3-mini"],
    ["inclusionai/ming-3.0-tts-0.5b", "model-ming-30-tts"],
    ["fishaudio/s2-pro", "model-fish-s2-pro"],
    ["dots-studio/dots.tts-mf", "model-dots-tts-mf"]
  ]) {
    const cap = audioCaps.audioCapabilities(repo, "audio-speech", recipeId);
    assert.equal(cap.builtin, true, `${repo} 必须命中内置能力表`);
    assert.equal(cap.music, false);
    assert.equal(cap.clone, true, `${repo} 必须支持参考音克隆`);
    assert.equal(cap.sglangOmni, true);
    assert.equal(cap.trainFamily, "", `${repo} 走 SGLang Omni 必须禁用训练音色 lora_id`);
  }

  // Qwen3-TTS 0.6B Base L4：强制参考音克隆且禁用训练音色
  const qwen06b = audioCaps.audioCapabilities("Qwen/Qwen3-TTS-12Hz-0.6B-Base", "audio-speech", "model-qwen3-tts-06b-l4");
  assert.equal(qwen06b.builtin, true);
  assert.equal(qwen06b.clone, true);
  assert.equal(qwen06b.requiresClone, true);
  assert.equal(qwen06b.sglangOmni, true);
  assert.equal(qwen06b.trainFamily, "", "SGLang Omni 0.6B 档必须禁用训练音色");

  // 同仓库不同配方：VoxCPM2 原生档保留 trainFamily，SGLang L4 档禁用 trainFamily 与非法 steps
  const voxNative = audioCaps.audioCapabilities("openbmb/VoxCPM2", "audio-speech", "model-voxcpm2");
  assert.equal(voxNative.trainFamily, "voxcpm2");
  assert.equal(voxNative.steps, true);
  const voxL4 = audioCaps.audioCapabilities("openbmb/VoxCPM2", "audio-speech", "model-voxcpm2-l4");
  assert.equal(voxL4.sglangOmni, true);
  assert.equal(voxL4.trainFamily, "", "model-voxcpm2-l4 走 SGLang Omni 必须禁用训练音色");
  assert.equal(voxL4.steps, false, "model-voxcpm2-l4 走 SGLang Omni 不应暴露原生 steps");

  // Fun-ASR-Nano 归属转写页签
  assert.equal(audioCaps.isTranscriptionModelName("FunAudioLLM/Fun-ASR-Nano-2512-hf"), true);
  assert.equal(audioCaps.playgroundModality("audio-transcriptions", "", "FunAudioLLM/Fun-ASR-Nano-2512-hf"), "transcription");
});

// =========================================================================
// 5. VideoPanel.vue 异步作业 SSE/轮询、MP4 直链、远端取消、404 同步回退与帧数网格实测
// =========================================================================

test("S90-05：VideoPanel 优先异步建单+SSE 进度+直连 MP4、支持远端取消、404 回退同步且仅 H3 显 124 帧", async () => {
  const calls = [];
  let mode = "sse";
  let pendingSseReject = null;

  const props = vue.reactive({
    model: "Comfy-Org/Wan-2.2",
    apiKey: "sk-nexus-fake-video",
    prefillPrompt: null
  });

  const scope = vue.effectScope();
  try {
    const panel = scope.run(() =>
      loadSfcSetup(
        "features/playground/VideoPanel.vue",
        [
          "promptText", "frames", "frameOptions", "frameGridHint", "loading",
          "activeJobId", "jobStatusText", "jobProgress", "videos", "errorText",
          "generateVideo", "cancelGenerate"
        ],
        {
          vue: { ...vue, onBeforeUnmount: () => {}, onDeactivated: () => {} },
          "./modelFetch": {
            modelFetch: async (url, opts = {}) => {
              calls.push({ url, method: opts.method || "GET", body: opts.body });
              if (url === "/v1/videos/jobs" && mode === "sse") {
                return {
                  ok: true,
                  status: 202,
                  headers: new Headers({ "content-type": "application/json" }),
                  text: async () => JSON.stringify({
                    job_id: "vjob-001",
                    status: "queued",
                    queue_position: 1,
                    status_url: "/v1/videos/jobs/vjob-001",
                    events_url: "/v1/videos/jobs/vjob-001/events",
                    cancel_url: "/v1/videos/jobs/vjob-001/cancel"
                  })
                };
              }
              if (url === "/v1/videos/jobs/vjob-001/events" && mode === "sse") {
                const enc = new TextEncoder();
                const stream = new ReadableStream({
                  start(ctrl) {
                    ctrl.enqueue(enc.encode(`event: progress\ndata: ${JSON.stringify({ job_id: "vjob-001", status: "running", stage: "DiT 4步去噪", progress: 65 })}\n\n`));
                    ctrl.enqueue(enc.encode(`event: progress\ndata: ${JSON.stringify({ job_id: "vjob-001", status: "completed", progress: 100, video_url: "/v1/videos/files/abcd1234.mp4" })}\n\n`));
                    ctrl.close();
                  }
                });
                return { ok: true, status: 200, headers: new Headers({ "content-type": "text/event-stream" }), body: stream };
              }
              if (url === "/v1/videos/jobs" && mode === "cancel") {
                return {
                  ok: true,
                  status: 202,
                  headers: new Headers({ "content-type": "application/json" }),
                  text: async () => JSON.stringify({ job_id: "vjob-cancel-9", status: "running", stage: "推理中", progress: 20 })
                };
              }
              if (url === "/v1/videos/jobs/vjob-cancel-9/events" && mode === "cancel") {
                return new Promise((_resolve, reject) => {
                  pendingSseReject = reject;
                  opts.signal?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError")));
                });
              }
              if (url === "/v1/videos/jobs/vjob-cancel-9/cancel") {
                return { ok: true, status: 200, headers: new Headers(), text: async () => "{}" };
              }
              if (url === "/v1/videos/jobs" && mode === "fallback404") {
                return { ok: false, status: 404, headers: new Headers(), text: async () => "Not Found" };
              }
              if (url === "/v1/videos/generations" && mode === "fallback404") {
                return {
                  ok: true,
                  status: 200,
                  headers: new Headers({ "content-type": "video/mp4" }),
                  blob: async () => new Blob([new Uint8Array([0, 0, 0, 24, 102, 116, 121, 112])], { type: "video/mp4" })
                };
              }
              throw new Error(`未预期的请求地址：${url}`);
            }
          },
          "@/shared/api/client": { resolveApiUrl: (p) => p },
          "@/shared/stores/uiStore": { useUiStore: () => ({ notify() {} }) },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/safeUrl": safeUrlUtil,
          "@/shared/utils/friendlyErrors": { translateHttpError: (_s, _p, r) => r, translateNetworkError: (e) => String(e) },
          "./archiveResult": { archiveNodeId: () => undefined },
          "./downloadName": { buildReadableDownloadName: () => "video.mp4" },
          "./errorGuidance": errorGuidance,
          "./videoCapabilities": videoCaps
        },
        {
          URL: { createObjectURL: () => "blob:sync-mp4", revokeObjectURL() {} },
          TextDecoder,
          Headers,
          ReadableStream,
          window: { setInterval: () => 1, clearInterval() {} },
          defineProps: () => props,
          defineEmits: () => () => {}
        }
      )
    );

    // 1) 帧数选项校验：非 H3 为 [49, 81, 97, 121]（不含 124），仅 H3 显示 124
    assert.deepEqual([...panel.frameOptions.value], [49, 81, 97, 121]);
    assert.match(panel.frameGridHint.value, /4k\+1/);
    props.model = "Lightricks/LTX-Video";
    await vue.nextTick();
    assert.deepEqual([...panel.frameOptions.value], [49, 81, 97, 121]);
    assert.match(panel.frameGridHint.value, /8k\+1/);
    props.model = "MiniMaxAI/MiniMax-H3";
    await vue.nextTick();
    assert.deepEqual([...panel.frameOptions.value], [124, 192]);
    assert.match(panel.frameGridHint.value, /124/);

    // 2) 异步建单 + SSE 进度 + 直连 /v1/videos/files/abcd1234.mp4（零 Base64 Blob）
    props.model = "Comfy-Org/Wan-2.2";
    await vue.nextTick();
    panel.promptText.value = "海面日落航拍";
    await panel.generateVideo();
    assert.equal(panel.errorText.value, "");
    assert.equal(panel.videos.value.length, 1);
    assert.equal(panel.videos.value[0].url, "/v1/videos/files/abcd1234.mp4");
    assert.equal(panel.videos.value[0].isBlob, false, "直链 MP4 不应转成内存 Blob");
    assert.ok(calls.some((c) => c.url === "/v1/videos/jobs" && c.method === "POST"));
    assert.ok(calls.some((c) => c.url === "/v1/videos/jobs/vjob-001/events" && c.method === "GET"));

    // 3) 取消时真实调用 POST /v1/videos/jobs/{id}/cancel 中断远端显卡推理
    mode = "cancel";
    const runningPromise = panel.generateVideo();
    await new Promise((r) => setTimeout(r, 20));
    assert.equal(panel.activeJobId.value, "vjob-cancel-9");
    panel.cancelGenerate();
    await runningPromise;
    assert.ok(
      calls.some((c) => c.url === "/v1/videos/jobs/vjob-cancel-9/cancel" && c.method === "POST"),
      "点击取消必须真实调用 POST /v1/videos/jobs/{id}/cancel 中断远端显卡推理"
    );
    assert.ok(pendingSseReject !== null);

    // 4) 旧后端 404 平滑回退 /v1/videos/generations 同步接口
    mode = "fallback404";
    await panel.generateVideo();
    assert.equal(panel.errorText.value, "");
    assert.ok(calls.some((c) => c.url === "/v1/videos/generations" && c.method === "POST"), "404 后必须自动回退同步接口");
    assert.equal(panel.videos.value[0].url, "blob:sync-mp4");
  } finally {
    scope.stop();
  }
});

// =========================================================================
// 6. AudioPanel.vue 实时流式边收边播、TTFB 首包耗时与音乐整曲保护实测
// =========================================================================

test("S90-06：AudioPanel 语音合成默认开启流式发送 stream=true 并展示首包 TTFB，音乐模型不受流式干扰", async () => {
  const sentBodies = [];
  let nowTick = 1000;

  // 构造带 0xFFFFFFFF 占位头的流式 WAV 两段分块
  const wavHeader = new Uint8Array(44);
  const hv = new DataView(wavHeader.buffer);
  hv.setUint32(0, 0x52494646, false); // RIFF
  hv.setUint32(4, 0xffffffff, true);  // 流式占位总长
  hv.setUint32(8, 0x57415645, false); // WAVE
  hv.setUint32(12, 0x666d7420, false); // fmt
  hv.setUint32(16, 16, true);
  hv.setUint16(20, 1, true); // PCM
  hv.setUint16(22, 1, true); // 单声道
  hv.setUint32(24, 24000, true);
  hv.setUint32(28, 48000, true);
  hv.setUint16(32, 2, true);
  hv.setUint16(34, 16, true);
  hv.setUint32(36, 0x64617461, false); // data
  hv.setUint32(40, 0xffffffff, true); // 流式占位数据长
  const pcmPayload = new Uint8Array([0x10, 0x00, 0x20, 0x00, 0x30, 0x00, 0x40, 0x00]);

  let decodedBytes = null;
  const props = vue.reactive({
    model: "openbmb/VoxCPM2",
    apiKey: "sk-nexus-fake-audio",
    protocol: "audio-speech",
    recipeId: "model-voxcpm2-l4",
    prefillPrompt: null
  });

  const scope = vue.effectScope();
  try {
    const panel = scope.run(() =>
      loadSfcSetup(
        "features/playground/AudioPanel.vue",
        ["inputText", "streamEnabled", "durationInput", "audios", "errorText", "generateAudio"],
        {
          vue: { ...vue, onBeforeUnmount: () => {}, onDeactivated: () => {} },
          "./modelFetch": {
            modelFetch: async (_url, opts) => {
              const parsed = JSON.parse(String(opts.body));
              sentBodies.push(parsed);
              if (parsed.stream) {
                const stream = new ReadableStream({
                  start(ctrl) {
                    nowTick += 240; // 首包 240ms
                    ctrl.enqueue(wavHeader);
                    nowTick += 600;
                    ctrl.enqueue(pcmPayload);
                    ctrl.close();
                  }
                });
                return {
                  ok: true,
                  status: 200,
                  headers: new Headers({ "content-type": "audio/wav" }),
                  body: stream
                };
              }
              return {
                ok: true,
                status: 200,
                headers: new Headers({ "content-type": "audio/wav" }),
                blob: async () => new Blob([wavHeader, pcmPayload], { type: "audio/wav" })
              };
            }
          },
          "@/shared/api/client": { resolveApiUrl: (p) => p },
          "@/shared/stores/uiStore": { useUiStore: () => ({ notify() {} }) },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/friendlyErrors": { translateHttpError: (_s, _p, r) => r, translateNetworkError: (e) => String(e) },
          "./audioCapabilities": audioCaps,
          "./useSpeechVoice": {
            useSpeechVoice: () => ({
              selection: vue.ref(""),
              editorText: vue.ref(""),
              speakerGroups: vue.ref([]),
              designs: vue.ref([]),
              customAllowed: vue.ref(false),
              customLabel: vue.ref(""),
              compatible: vue.ref([]),
              libraryEnabled: vue.ref(true),
              libraryState: vue.ref("ready"),
              savedVoice: vue.ref(null),
              select() {},
              loadVoices() {},
              updateVoices() {},
              resolve: (t) => ({ input: t, voice: "", params: {} }),
              restore() {}
            })
          },
          "./archiveResult": { archiveNodeId: () => undefined },
          "./downloadName": { buildReadableDownloadName: () => "speech.wav" },
          "./errorGuidance": errorGuidance
        },
        {
          URL: { createObjectURL: () => "blob:stream-wav", revokeObjectURL() {} },
          DataView,
          Headers,
          ReadableStream,
          OfflineAudioContext: class {
            async decodeAudioData(buf) {
              decodedBytes = new Uint8Array(buf);
              return { length: 1200, numberOfChannels: 1 };
            }
          },
          performance: { now: () => nowTick },
          window: { setInterval: () => 1, clearInterval() {} },
          defineProps: () => props,
          defineEmits: () => () => {}
        }
      )
    );

    // 1) 语音合成默认开启 stream=true，修正 0xFFFFFFFF 头并记录 TTFB
    assert.equal(panel.streamEnabled.value, true, "语音合成流式开关必须默认开启");
    panel.inputText.value = "欢迎使用星穹算力台真流式语音。";
    await panel.generateAudio();
    assert.equal(panel.errorText.value, "");
    assert.equal(sentBodies[0].stream, true, "语音合成请求体必须发送 stream: true");
    assert.equal(panel.audios.value.length, 1);
    assert.match(panel.audios.value[0].meta, /首包 TTFB/, "成品元数据必须展示首包响应耗时 TTFB");
    assert.match(panel.audios.value[0].meta, /总耗时/, "成品元数据必须展示总耗时");
    // 验证 0xFFFFFFFF 流式占位头已被修正为精确长度（44 + 8 - 8 = 44，data 长 = 8）
    const fixedView = new DataView(decodedBytes.buffer);
    assert.equal(fixedView.getUint32(4, true), 44, "RIFF 块总长必须修正为 44");
    assert.equal(fixedView.getUint32(40, true), 8, "data 块长度必须修正为 8");

    // 2) 切换为音乐模型（ACE-Step XL Turbo Diffusers）：不发 stream: true，支持时长与整曲下载
    props.model = "ACE-Music/acestep-v15-xl-turbo-diffusers";
    props.recipeId = "model-acestep-1.5-xl-turbo";
    await vue.nextTick();
    panel.inputText.value = "[verse]\n星光洒满夜海";
    panel.durationInput.value = 30;
    await panel.generateAudio();
    assert.equal(sentBodies[1].stream, undefined, "音乐模型不得发送 stream: true 破坏整曲下载");
    assert.equal(sentBodies[1].audio_duration, 30, "音乐模型应透传歌曲时长 audio_duration");
    assert.equal(panel.audios.value[0].isMusic, true);
  } finally {
    scope.stop();
  }
});

// =========================================================================
// 7. TranscriptionPanel.vue 四格式输出与 SRT/VTT 字幕一键下载实测
// =========================================================================

test("S90-07：TranscriptionPanel 支持 JSON/SRT/VTT/verbose_json 四格式切换并可一键下载 .srt/.vtt 字幕", async () => {
  const appendedForms = [];
  const downloads = [];
  const revokedUrls = [];

  const props = vue.reactive({
    model: "FunAudioLLM/Fun-ASR-Nano-2512-hf",
    apiKey: "sk-nexus-fake-asr",
    prefillLanguage: null
  });

  const scope = vue.effectScope();
  try {
    const panel = scope.run(() =>
      loadSfcSetup(
        "features/playground/TranscriptionPanel.vue",
        [
          "file", "responseFormat", "resultFormat", "text", "error",
          "canDownloadSubtitle", "downloadButtonLabel", "transcribe", "downloadTranscript"
        ],
        {
          vue: { ...vue, onBeforeUnmount: () => {}, onDeactivated: () => {} },
          "./modelFetch": {
            modelFetch: async (_url, opts) => {
              const fmt = opts.body.entries.get("response_format");
              appendedForms.push(fmt);
              if (fmt === "srt") {
                return {
                  ok: true,
                  status: 200,
                  headers: new Headers({ "content-type": "text/plain; charset=utf-8" }),
                  text: async () => "1\n00:00:00,000 --> 00:00:02,500\n你好，星穹算力台。\n"
                };
              }
              if (fmt === "vtt") {
                return {
                  ok: true,
                  status: 200,
                  headers: new Headers({ "content-type": "text/vtt; charset=utf-8" }),
                  text: async () => "WEBVTT\n\n00:00:00.000 --> 00:00:02.500\n你好，星穹算力台。\n"
                };
              }
              if (fmt === "verbose_json") {
                return {
                  ok: true,
                  status: 200,
                  headers: new Headers({ "content-type": "application/json" }),
                  text: async () => JSON.stringify({
                    text: "第一句第二句",
                    segments: [
                      { start: 0, end: 1.5, text: "第一句" },
                      { start: 1.5, end: 3.25, text: "第二句" }
                    ]
                  })
                };
              }
              return {
                ok: true,
                status: 200,
                headers: new Headers({ "content-type": "application/json" }),
                text: async () => JSON.stringify({ text: "默认文本" })
              };
            }
          },
          "@/shared/api/client": { resolveApiUrl: (p) => p },
          "@/shared/stores/uiStore": { useUiStore: () => ({ notify() {} }) },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/friendlyErrors": { translateHttpError: (_s, _p, r) => r, translateNetworkError: (e) => String(e) },
          "./errorGuidance": errorGuidance,
          "./archiveResult": { archiveNodeId: () => undefined }
        },
        {
          FormData: class FakeFormData {
            constructor() { this.entries = new Map(); }
            append(k, v) { this.entries.set(k, v); }
          },
          URL: {
            createObjectURL: () => "blob:subtitle-dl",
            revokeObjectURL: (u) => revokedUrls.push(u)
          },
          document: {
            createElement: () => ({
              href: "",
              download: "",
              click() { downloads.push({ href: this.href, download: this.download }); }
            }),
            body: { appendChild() {}, removeChild() {} }
          },
          window: { setInterval: () => 1, clearInterval() {} },
          defineProps: () => props,
          defineEmits: () => () => {}
        }
      )
    );

    const fakeFile = new Blob(["wav-bytes"], { type: "audio/wav" });
    fakeFile.name = "interview_demo.wav";
    panel.file.value = fakeFile;

    // 1) SRT 字幕导出与下载
    panel.responseFormat.value = "srt";
    await panel.transcribe();
    assert.equal(panel.error.value, "");
    assert.equal(panel.resultFormat.value, "srt");
    assert.match(panel.text.value, /00:00:00,000 --> 00:00:02,500/);
    assert.equal(panel.canDownloadSubtitle.value, true);
    assert.equal(panel.downloadButtonLabel.value, "下载 .srt 字幕");
    panel.downloadTranscript();
    assert.equal(downloads.at(-1).download, "interview_demo.srt");

    // 2) VTT 字幕导出与下载
    panel.responseFormat.value = "vtt";
    await panel.transcribe();
    assert.equal(panel.resultFormat.value, "vtt");
    assert.match(panel.text.value, /^WEBVTT/);
    assert.equal(panel.downloadButtonLabel.value, "下载 .vtt 字幕");
    panel.downloadTranscript();
    assert.equal(downloads.at(-1).download, "interview_demo.vtt");

    // 3) verbose_json 详细时间戳展示与下载
    panel.responseFormat.value = "verbose_json";
    await panel.transcribe();
    assert.equal(panel.resultFormat.value, "verbose_json");
    assert.match(panel.text.value, /\[00:00\.00 → 00:01\.50\] 第一句/);
    panel.downloadTranscript();
    assert.equal(downloads.at(-1).download, "interview_demo.json");

    assert.deepEqual(appendedForms, ["srt", "vtt", "verbose_json"]);
    assert.equal(revokedUrls.length, 3, "每次下载后必须立即释放临时 ObjectURL 防泄漏");
  } finally {
    scope.stop();
  }
});

// =========================================================================
// 8. 全站 141 款 / 14 份清单 / 60 份脚本计数一致性守卫（含防 130/136 款旧文案回退）
// =========================================================================

test("S90-08：全站 5 份界面、4 份核心文档与测试全面同步 141 款 / 14 份清单 / 60 份脚本且零残留 136 款", () => {
  for (const rel of [
    "features/auth/LoginPage.vue",
    "features/onboarding/CommandPaletteModal.vue",
    "features/onboarding/KeyboardShortcutsModal.vue",
    "features/recipes/RecipesPage.vue",
    "features/settings/MigrationCommandPanel.vue"
  ]) {
    const content = readSrc(rel);
    assert.doesNotMatch(content, /130\s*款/, `${rel} 不得残留旧文案 130 款`);
    assert.doesNotMatch(content, /136\s*款/, `${rel} 不得残留旧文案 136 款`);
    assert.match(content, /141\s*款/, `${rel} 必须同步为 141 款`);
  }

  const readme = readRepo("README.md");
  assert.doesNotMatch(readme, /130\s*款/);
  assert.doesNotMatch(readme, /136\s*款/);
  assert.match(readme, /141\s*款内置配方/);
  assert.match(readme, /11\s*款视频/);
  assert.match(readme, /30\s*款语音/);

  const addGuide = readRepo("docs/ADD_MODEL_GUIDE.md");
  assert.doesNotMatch(addGuide, /ExpectedBuiltinCount\s*=\s*130/);
  assert.doesNotMatch(addGuide, /ExpectedBuiltinCount\s*=\s*136/);
  assert.match(addGuide, /ExpectedBuiltinCount\s*=\s*141/);
  assert.match(addGuide, /llm=39/);
  assert.match(addGuide, /uncensored=36/);
  assert.match(addGuide, /video=11/);
  assert.match(addGuide, /audio=30/);
  assert.match(addGuide, /basalt\.yaml/);
  assert.match(addGuide, /audio_l4_plus\.yaml/);

  const arch = readRepo("docs/ARCHITECTURE_V2.md");
  assert.doesNotMatch(arch, /130\s*款/);
  assert.doesNotMatch(arch, /136\s*款/);
  assert.match(arch, /141\s*款\s*YAML\s*配方/);
  assert.match(arch, /`llm`\s*39、`uncensored`\s*36、`image`\s*25、`video`\s*11、`audio`\s*30/);

  const handoff = readRepo("docs/DEVELOPER_HANDOFF.md");
  assert.match(handoff, /共\s*60\s*份脚本/);
  assert.match(handoff, /\*\*141 款\*\*/);
  assert.match(handoff, /共\s*14\s*份\s*YAML\s*清单/);
  assert.match(handoff, /basalt\.yaml/);
  assert.match(handoff, /audio_l4_plus\.yaml/);
  assert.match(handoff, /multimodal_video_infer\.py/);
  assert.match(handoff, /multimodal_audio_stream\.py/);
  assert.match(handoff, /transcription_opts\.py/);
});

// =========================================================================
// 9. DeployWizardModal.vue 同卡混部自动递增避让已占端口（防 409 且尊重手工改写）
// =========================================================================

test("S90-09：DeployWizardModal 同卡混部自动递增避让已占端口（8090→8091→8092）、展示中文提示且绝不覆盖用户手动输入", async () => {
  const voxRecipe = {
    id: "model-voxcpm2-l4",
    name: "VoxCPM2 L4 并发档（SGLang Omni 流式高吞吐）",
    category: "audio",
    default_gpu: "L4-24GB",
    default_quant: "bf16",
    estimated_vram_gb: 13.0,
    estimated_disk_gb: 8,
    model_repo: "openbmb/VoxCPM2",
    workflow_json: {
      engine: "tts-server",
      pipeline_kind: "voxcpm2_sglang_omni",
      audio_backend: "sglang-omni",
      port: 8090,
      max_num_seqs: 8,
      stream_chunked: "on",
      co_resident_group: "tts"
    },
    extracted_params: [
      { key: "model_id", label: "开源模型仓库标识", type: "string", default: "openbmb/VoxCPM2" },
      { key: "max_num_seqs", label: "最大并发流式路数", type: "number", default: 8 },
      { key: "port", label: "语音服务端口", type: "number", default: 8090 }
    ]
  };

  const submittedBodies = [];
  const estimateRef = vue.ref({
    estimate_basis: "recipe_baseline",
    required_vram_gb: 13.0,
    estimated_disk_gb: 8.0,
    tiers: [{ gpu_type: "L4-24GB", vram_gb: 24, usable_vram_gb: 22.49, headroom_gb: 9.49, status: "safe", reason: "就绪" }],
    node_capacities: [
      { node_id: "node-l4-a5", total_vram_gb: 22.49, occupied_vram_gb: 4.5, replace_occupied_vram_gb: 0, required_vram_gb: 13.0, active_deployments: 1, allow_force_override: true },
      { node_id: "node-l4-a6", total_vram_gb: 22.49, occupied_vram_gb: 6.5, replace_occupied_vram_gb: 0, required_vram_gb: 13.0, active_deployments: 2, allow_force_override: true },
      { node_id: "node-l4-idle", total_vram_gb: 22.49, occupied_vram_gb: 0, replace_occupied_vram_gb: 0, required_vram_gb: 13.0, active_deployments: 0, allow_force_override: true }
    ]
  });

  const props = vue.reactive({
    open: true,
    recipe: voxRecipe,
    nodes: [
      { id: "node-l4-a5", name: "L4-A5", source_type: "colab", status: "running", mode: "live", gpu_type: "L4-24GB", vram_total_gb: 22.49 },
      { id: "node-l4-a6", name: "L4-A6", source_type: "colab", status: "running", mode: "live", gpu_type: "L4-24GB", vram_total_gb: 22.49 },
      { id: "node-l4-idle", name: "L4-空闲", source_type: "colab", status: "running", mode: "live", gpu_type: "L4-24GB", vram_total_gb: 22.49 }
    ],
    nodesUpdatedAt: 100,
    nodesRequestedAt: 90,
    activeDeployments: [
      // A5 已运行 faster-whisper（8090）
      {
        id: "dep-fw-a5",
        node_id: "node-l4-a5",
        mode: "live",
        status: "running",
        model_name: "mobiuslabsgmbh/faster-whisper-large-v3-turbo",
        recipe_name: "faster-whisper",
        access_url: "http://127.0.0.1:8090",
        params: { port: 8090 }
      },
      // A6 已连续占用 8090 与 8091（其中第二条仅通过 access_url 暴露端口）
      {
        id: "dep-fw-a6",
        node_id: "node-l4-a6",
        mode: "live",
        status: "running",
        model_name: "mobiuslabsgmbh/faster-whisper-large-v3-turbo",
        recipe_name: "faster-whisper",
        params: { port: 8090 }
      },
      {
        id: "dep-qwen-a6",
        node_id: "node-l4-a6",
        mode: "live",
        status: "starting",
        model_name: "Qwen/Qwen3-TTS-12Hz-0.6B-Base",
        recipe_name: "Qwen3-TTS 0.6B",
        access_url: "http://127.0.0.1:8091",
        params: {}
      },
      // 空闲节点仅存在已停服历史部署，不得误触发避让
      {
        id: "dep-stopped-idle",
        node_id: "node-l4-idle",
        mode: "live",
        status: "stopped",
        model_name: "old-model",
        recipe_name: "旧停服模型",
        params: { port: 8090 }
      }
    ],
    preferredNodeId: "node-l4-a5"
  });

  const scope = vue.effectScope();
  try {
    const wizard = scope.run(() =>
      loadSfcSetup(
        "features/recipes/DeployWizardModal.vue",
        [
          "ui", "isStrata", "isDiffusersImage", "isDiffusersVideo", "isAudio",
          "strataConfigParams", "imageAccelParams", "imageAccelSummary",
          "videoAccelParams", "videoAccelSummary", "audioAccelParams", "audioAccelSummary",
          "showTopQuantParam", "imageParamLabel", "applyRecommendedImageSteps", "applyRecommendedVideoSteps",
          "formParams", "estimateRequest", "estimate", "onlineNodes", "selectedNodeId", "chosenNode",
          "chosenNodeBusyModel", "capacity", "capacityById", "coexistBlockedReason", "canCoexistOnBusyNode",
          "coexistBlockedByExclusive", "busyStrategy", "confirmReplaceBusy", "vramStatus", "vramSegments",
          "chosenVramGuard", "ramStatus", "ramBlocked", "diskBreakdown", "diskMeterPercent", "effectiveDiskGb",
          "effectiveTotalNeededGb", "dynamicVramGb", "chosenNodeIsSsh", "chosenNodeEndpoint",
          "chosenNodeDiskBudget", "blockedByVram", "vramOnlyBlocked", "diskBlocked",
          "allowForceOverrideForChosen", "hardwareBlocked", "chosenNodeLocked", "chosenNodeLockHolder",
          "confirmLockedNode", "needsLockedConfirm", "needsReplaceConfirm", "blockedByKey",
          "fixedState", "fixedUnavailable", "fixedModelName", "requestFixedKey", "confirmShare",
          "needsHfToken", "hasEffectiveHfToken", "savedHfTokenInfo", "hfTokenInput", "saveHfToken",
          "quantParam", "contextParam", "vllmAccelSummary", "vllmAccelParams", "uncensoredLoraInfo",
          "uncensoredLoraEnabled", "otherParams", "advancedOpen", "deploying", "deployError",
          "deployResult", "successHostNode", "mustReselectNode", "idleFitNode", "loading", "estimateError",
          "formatNodeOption", "chooseNode", "switchToLowRamMode", "handleSubmit", "goRacer", "retry",
          "forceOverride", "extractedParams", "autoPortAvoidance", "portParamKey", "portManuallyEdited"
        ],
        {
          vue,
          "vue-router": { useRouter: () => ({ push() {} }) },
          "@/features/accounts/remoteNode": { isDiscoveredCloud: () => false },
          "@/shared/api/client": {
            ApiError: Error,
            apiFetch: async (url, opts) => {
              if (String(url).startsWith("/api/recipes/fixed-key")) return { enabled: false };
              if (url === "/api/recipes/deploy") {
                submittedBodies.push(opts?.body);
                return {
                  id: "dep-vox-new",
                  recipe_name: voxRecipe.name,
                  status: "starting",
                  node_id: opts?.body?.node_id,
                  mode: "live"
                };
              }
              return {};
            }
          },
          "@/shared/stores/uiStore": { useUiStore: () => vue.reactive({ privacyMask: false, notify() {} }) },
          "@/shared/stores/draftStore": { useDraftStore: () => ({ setRacerDraft() {}, setPlaygroundDraft() {} }) },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/safeUrl": { safeHref: (u) => u || "" },
          "../playground/audioCapabilities": audioCaps,
          "./useVramMatrix": {
            useVramMatrix: () => ({
              result: estimateRef,
              updatedAt: vue.ref(100),
              requestedAt: vue.ref(90),
              loading: vue.ref(false),
              error: vue.ref(""),
              retry() {}
            }),
            describeEstimate: () => "按配方基线估算"
          },
          "./vramEstimate": vramEstimate,
          "./nodeSource": nodeSource
        },
        { withDefaults: (d) => d, defineProps: () => props, defineEmits: () => () => {} }
      )
    );

    // 等待固定密钥查询结束
    await new Promise((r) => setTimeout(r, 20));
    await vue.nextTick();

    // 1) 打开向导即选中 A5（8090 已占）→ 自动分配 8091 并渲染中文避让徽章
    assert.equal(wizard.selectedNodeId.value, "node-l4-a5");
    assert.equal(wizard.busyStrategy.value, "coexist");
    assert.equal(wizard.formParams.port, 8091, "A5 已占 8090，同卡混部打开弹窗应自动递增分配 8091");
    assert.equal(wizard.autoPortAvoidance.value?.assignedPort, 8091);

    const htmlA5 = await renderSfcWithSetup(
      "features/recipes/DeployWizardModal.vue",
      {
        ...wizard, props, open: props.open, recipe: props.recipe,
        ...vramEstimate, ...nodeSource, ...formatUtil,
        describeEstimate: () => "按配方基线估算", safeHref: (u) => u || "", emit: () => {}, router: { push() {} }
      },
      {},
      {
        ModalDialog: passthroughComponent("ModalDialog"),
        DeploySuccessView: passthroughComponent("DeploySuccessView"),
        FixedKeySwitch: passthroughComponent("FixedKeySwitch"),
        RouterLink: passthroughComponent("RouterLink"),
        ...iconProxy
      }
    );
    assert.match(htmlA5, /data-testid="auto-port-avoidance-notice"/);
    assert.match(htmlA5, /同卡混部已自动避让已占端口，当前分配端口/);
    assert.match(htmlA5, /8091/);

    // 2) 切换至 A6（8090、8091 均占）→ 自动递增至 8092
    wizard.chooseNode("node-l4-a6");
    await vue.nextTick();
    assert.equal(wizard.formParams.port, 8092, "A6 已占 8090 与 8091，切卡应自动递增至 8092");
    assert.equal(wizard.autoPortAvoidance.value?.assignedPort, 8092);

    // 3) 切换至空闲节点（仅存在已停服历史记录）→ 恢复默认 8090 且隐藏避让提示
    wizard.chooseNode("node-l4-idle");
    await vue.nextTick();
    assert.equal(wizard.formParams.port, 8090, "空闲节点应恢复默认端口 8090");
    assert.equal(wizard.autoPortAvoidance.value, null);

    // 4) 切回 A5 并切换「替换旧模型」→ 恢复 8090；切回「同卡混部」→ 再次自动分配 8091
    wizard.chooseNode("node-l4-a5");
    await vue.nextTick();
    assert.equal(wizard.formParams.port, 8091);
    wizard.busyStrategy.value = "replace";
    await vue.nextTick();
    assert.equal(wizard.formParams.port, 8090, "替换模式将释放旧端口，未手改时应恢复默认端口 8090");
    assert.equal(wizard.autoPortAvoidance.value, null);
    wizard.busyStrategy.value = "coexist";
    await vue.nextTick();
    assert.equal(wizard.formParams.port, 8091, "切回同卡混部应自动分配 8091");

    // 5) 直接一键提交时真实下发避让后的端口 8091（规避 409）
    await wizard.handleSubmit();
    assert.equal(submittedBodies.length, 1);
    assert.equal(submittedBodies[0].params.port, 8091, "一键同卡混部提交必须透传自动避让后的端口 8091");
    wizard.deployResult.value = null;

    // 6) 用户手动输入自定义端口 8095 后，无论切卡或切策略都绝不覆盖用户意图
    wizard.formParams.port = 8095;
    await vue.nextTick();
    assert.equal(wizard.portManuallyEdited.value, true);
    assert.equal(wizard.autoPortAvoidance.value, null, "手动改端口后应清除自动避让提示");
    wizard.chooseNode("node-l4-a6");
    await vue.nextTick();
    assert.equal(wizard.formParams.port, 8095, "切卡绝不可覆盖用户手动输入的端口 8095");
    wizard.chooseNode("node-l4-idle");
    await vue.nextTick();
    assert.equal(wizard.formParams.port, 8095, "切至空闲卡同样不可覆盖用户手动输入的端口 8095");
  } finally {
    scope.stop();
  }
});
