// 第 84 轮第 4 路（Vue 3 前端与交互体验）12 条确证缺陷与 4 项高价值优化全量行为回归测试
import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import * as vue from "vue";
import * as formatUtil from "../src/shared/utils/format.ts";
import * as gpuTiersUtil from "../src/shared/utils/gpuTiers.ts";
import * as vramEstimate from "../src/features/recipes/vramEstimate.ts";
import * as nodeSource from "../src/features/recipes/nodeSource.ts";
import {
  flushMicrotasks,
  iconStub,
  loadSfcSetup,
  loadTs,
  passthroughComponent,
  readSrc,
  renderSfcWithSetup
} from "./s54-setup.js";

const audioCapsMod = loadTs("features/playground/audioCapabilities.ts", {
  "./kokoroSpeakers": loadTs("features/playground/kokoroSpeakers.ts")
});

const gatewayExamplesMod = loadTs("features/deployments/gatewayExamples.ts", {
  "./powerShellRequest": loadTs("features/deployments/powerShellRequest.ts"),
  "../playground/audioCapabilities": audioCapsMod
});

// =========================================================================
// BUG-01 [P0]：ImagePanel 数字输入（guidanceScale / seed）防 TypeError 崩溃
// =========================================================================
test("S84-BUG-01：ImagePanel 引导系数与随机种子为 number 类型时不抛 TypeError 且正确校验提交", async () => {
  const sentBodies = [];
  const props = vue.reactive({
    model: "black-forest-labs/FLUX.3-image",
    apiKey: "sk-nexus-test-img",
    onlineChatModels: []
  });
  const scope = vue.effectScope();
  try {
    const panel = scope.run(() =>
      loadSfcSetup(
        "features/playground/ImagePanel.vue",
        ["promptText", "guidanceScale", "seed", "hasOverride", "errorText", "generateImage"],
        {
          vue: { ...vue, onBeforeUnmount: () => {}, onDeactivated: () => {} },
          "./modelFetch": {
            isRasterData: () => true,
            modelFetch: async (_url, opts) => {
              sentBodies.push(JSON.parse(opts.body));
              return {
                ok: true,
                status: 200,
                headers: new Headers(),
                text: async () => JSON.stringify({ data: [{ url: "https://example.invalid/out.png" }] })
              };
            }
          },
          "@/shared/api/client": { resolveApiUrl: (p) => p },
          "@/shared/stores/uiStore": { useUiStore: () => vue.reactive({ notify() {} }) },
          "@/shared/utils/safeUrl": { safeHref: (u) => u },
          "./downloadName": { buildDownloadFilename: () => "img.png", triggerBlobDownload() {} },
          "@/shared/utils/friendlyErrors": {
            translateHttpError: (_s, _p, r) => r,
            translateNetworkError: (e) => String(e)
          },
          "./errorGuidance": {
            classifyPlaygroundError: () => null,
            dataUrlToSafeBlobUrl: () => null,
            decodeBase64ToBlobUrl: () => "blob:fake-img",
            isSafeExternalHttpUrl: () => true
          },
          "./archiveResult": { archiveNodeId: () => undefined }
        },
        {
          window: { setInterval: () => 1, clearInterval() {} },
          defineProps: () => props,
          defineEmits: () => () => {}
        }
      )
    );

    // 模拟 Vue 3 <input type="number"> 自动将绑定值转为 number 类型
    panel.promptText.value = "一只蓝鲸在星空下遨游";
    panel.guidanceScale.value = 4.5;
    panel.seed.value = 42;
    assert.equal(panel.hasOverride.value, true, "number 类型参数应正确触发 hasOverride 且不得抛 TypeError");

    await panel.generateImage();
    assert.equal(panel.errorText.value, "");
    assert.equal(sentBodies.length, 1);
    assert.equal(sentBodies[0].guidance_scale, 4.5);
    assert.equal(sentBodies[0].seed, 42);

    // 越界数字应给出中文提示而非崩溃
    panel.guidanceScale.value = 99;
    await panel.generateImage();
    assert.match(panel.errorText.value, /0 ~ 30/);
    assert.equal(sentBodies.length, 1);

    panel.guidanceScale.value = 4;
    panel.seed.value = 12.5;
    await panel.generateImage();
    assert.match(panel.errorText.value, /随机种子/);
    assert.equal(sentBodies.length, 1);
  } finally {
    scope.stop();
  }
});

// =========================================================================
// BUG-02 [P1]：AudioPanel 随机种子数字输入防 TypeError 崩溃
// =========================================================================
test("S84-BUG-02：AudioPanel 随机种子为 number 类型时不抛 TypeError 且正确透传", async () => {
  const sentBodies = [];
  const props = vue.reactive({
    model: "ACE-Step/ACE-Step-v1-3.5B",
    apiKey: "sk-nexus-test-audio",
    protocol: "openai-audio",
    recipeId: "model-ace-step-v1-5"
  });
  const scope = vue.effectScope();
  try {
    const panel = scope.run(() =>
      loadSfcSetup(
        "features/playground/AudioPanel.vue",
        ["inputText", "seedInput", "hasOverride", "errorText", "generateAudio"],
        {
          vue: { ...vue, onBeforeUnmount: () => {}, onDeactivated: () => {} },
          "./modelFetch": {
            isRasterData: () => true,
            modelFetch: async (_url, opts) => {
              sentBodies.push(JSON.parse(opts.body));
              // 构造合法最小 48 字节 PCM WAV 二进制流
              const wav = new Uint8Array(48);
              wav.set([0x52, 0x49, 0x46, 0x46, 40, 0, 0, 0, 0x57, 0x41, 0x56, 0x45], 0);
              wav.set([0x66, 0x6d, 0x74, 0x20, 16, 0, 0, 0, 1, 0, 1, 0, 0x80, 0x3e, 0, 0, 0x00, 0x7d, 0, 0, 2, 0, 16, 0], 12);
              wav.set([0x64, 0x61, 0x74, 0x61, 4, 0, 0, 0, 0x10, 0x00, 0x20, 0x00], 36);
              return {
                ok: true,
                status: 200,
                headers: new Headers({ "Content-Type": "audio/wav" }),
                blob: async () => new Blob([wav], { type: "audio/wav" })
              };
            }
          },
          "@/shared/api/client": { resolveApiUrl: (p) => p },
          "@/shared/stores/uiStore": { useUiStore: () => vue.reactive({ notify() {} }) },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/friendlyErrors": {
            translateHttpError: (_s, _p, r) => r,
            translateNetworkError: (e) => String(e)
          },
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
              select() {},
              loadVoices: async () => {},
              updateVoices() {},
              resolve: () => ({ ok: true, voice: "" }),
              restore() {}
            })
          },
          "./errorGuidance": {
            classifyPlaygroundError: () => null,
            sanitizeMediaMime: (m) => m
          },
          "./archiveResult": { archiveNodeId: () => undefined }
        },
        {
          window: { setInterval: () => 1, clearInterval() {} },
          OfflineAudioContext: class FakeOfflineAudioContext {
            async decodeAudioData() { return { length: 1200, numberOfChannels: 1 }; }
          },
          URL: { createObjectURL: () => "blob:fake-audio", revokeObjectURL() {} },
          defineProps: () => props,
          defineEmits: () => () => {}
        }
      )
    );

    panel.inputText.value = "轻快钢琴伴奏，阳光午后";
    panel.seedInput.value = 12345;
    assert.equal(panel.hasOverride.value, true, "number 类型 seedInput 不得抛出 TypeError");

    await panel.generateAudio();
    assert.equal(panel.errorText.value, "");
    assert.equal(sentBodies.length, 1);
    assert.equal(sentBodies[0].seed, 12345);
  } finally {
    scope.stop();
  }
});

// =========================================================================
// BUG-03 & BUG-04 [P1]：TuningReconfigureModal 预检参数同步与 vLLM 显存池门禁
// =========================================================================
test("S84-BUG-03 & BUG-04：TuningReconfigureModal 同步既有重配参数、透传 auto 缓存并按 vLLM 池与混部规则校验", async () => {
  const estimateRef = vue.ref(null);
  const postedReconfigs = [];
  let lastRequest = null;

  const props = vue.reactive({
    open: true,
    deployment: {
      id: "dep-vllm-1",
      node_id: "node-g4",
      recipe_id: "rec-qwen4-g4",
      model_name: "RadixArk/Qwen4-35B-A3B-NVFP4",
      engine_type: "vllm",
      tuning_protocol: "openai-chat",
      quant_param_key: "quantization",
      context_param_key: "max_model_len",
      available_quant_options: ["nvfp4", "fp8"],
      params: {
        quantization: "nvfp4",
        max_model_len: 131072,
        vision_mode: "on",
        kv_cache_dtype: "fp8",
        uncensored_lora: "on",
        gpu_memory_utilization: 0.75,
        gpu_layers: 48
      }
    },
    hostNode: {
      id: "node-g4",
      name: "G4 主节点",
      source_type: "cloud",
      status: "running",
      gpu_type: "G4-Blackwell-96GB",
      vram_total_gb: 96
    }
  });

  const scope = vue.effectScope();
  try {
    const modal = scope.run(() =>
      loadSfcSetup(
        "features/deployments/TuningReconfigureModal.vue",
        [
          "activeTab", "estimateRequest", "reconfigVisionMode", "reconfigKvCacheDtype",
          "reconfigGpuMemUtil", "reconfigVramCheck", "reconfigDirty", "reconfigBlocked",
          "visionModeOptions", "kvCacheDtypeOptions", "handleSave"
        ],
        {
          vue: { ...vue, onBeforeUnmount: () => {} },
          "@/shared/api/client": {
            apiFetch: async (url, opts = {}) => {
              if (url.startsWith("/api/recipes/rec-qwen4-g4")) {
                return {
                  id: "rec-qwen4-g4",
                  workflow_json: { engine: "vllm", kv_cache_dtype: "fp8", vision_mode: "off" },
                  extracted_params: [
                    { key: "vision_mode", options: ["off", "on"] },
                    { key: "kv_cache_dtype", options: ["fp8", "nvfp4", "auto"] }
                  ]
                };
              }
              postedReconfigs.push({ url, body: opts.body });
              return { deployment: props.deployment, preserved_api_key: true, message: "原位重载已下发" };
            }
          },
          "@/shared/stores/uiStore": { useUiStore: () => vue.reactive({ privacyMask: false, notify() {} }) },
          "@/shared/utils/format": formatUtil,
          "./tuningVoice": { canUseVoiceLibrary: () => false, persistedVoice: () => undefined },
          "../playground/audioCapabilities": audioCapsMod,
          "../recipes/nodeSource": nodeSource,
          "../recipes/vramEstimate": vramEstimate,
          "../recipes/useVramMatrix": {
            useVramMatrix: (reqComputed) => {
              vue.watch(reqComputed, (val) => { lastRequest = val; }, { immediate: true, flush: "sync" });
              return { result: estimateRef, loading: vue.ref(false), error: vue.ref(""), retry() {} };
            },
            describeEstimate: () => "按模型结构估算"
          }
        },
        { defineProps: () => props, defineEmits: () => () => {} }
      )
    );

    modal.activeTab.value = "reconfigure";
    await flushMicrotasks();

    // BUG-03：验证 5 个既有部署参数全部同步进 estimateRequest
    assert.equal(lastRequest.vision_mode, "on");
    assert.equal(lastRequest.kv_cache_dtype, "fp8");
    assert.equal(lastRequest.uncensored_lora, "on");
    assert.equal(lastRequest.gpu_memory_utilization, 0.75);
    assert.equal(lastRequest.gpu_layers, 48);
    assert.deepEqual(modal.visionModeOptions.value, ["off", "on"]);
    assert.deepEqual(modal.kvCacheDtypeOptions.value, ["fp8", "nvfp4", "auto"]);

    // BUG-04 场景 A：空卡 + 显式 gpu_memory_utilization=0.75（池上限 72 GB），需求 75 GB 必须拦截并动态标注 75% 红线
    estimateRef.value = {
      required_vram_gb: 75,
      estimated_disk_gb: 40,
      node_capacities: [{ node_id: "node-g4", total_vram_gb: 96, occupied_vram_gb: 0, required_vram_gb: 75, allow_force_override: true }]
    };
    assert.equal(modal.reconfigVramCheck.value.level, "blocked");
    assert.equal(modal.reconfigVramCheck.value.safeLinePercent, 75);
    assert.match(modal.reconfigVramCheck.value.safeLineLabel, /75%/);
    assert.equal(modal.reconfigBlocked.value, true);

    // BUG-04 场景 B：同卡混部（已有 20 GB），清空显式利用率按默认 90% 池（86.4 GB > 剩余 76 GB）必须阻断；
    // 调低至 0.50（池 48 GB <= 76 GB，且模型 35 GB <= 48 GB）立即放行！
    estimateRef.value = {
      required_vram_gb: 35,
      estimated_disk_gb: 40,
      node_capacities: [{ node_id: "node-g4", total_vram_gb: 96, occupied_vram_gb: 20, required_vram_gb: 35, allow_force_override: true }]
    };
    modal.reconfigGpuMemUtil.value = "";
    assert.equal(modal.reconfigVramCheck.value.level, "blocked");
    assert.match(modal.reconfigVramCheck.value.text, /vLLM 混部显存池不足/);

    modal.reconfigGpuMemUtil.value = 0.5;
    assert.equal(modal.reconfigVramCheck.value.level, "safe");
    assert.equal(modal.reconfigBlocked.value, false);

    // 切换视觉模式与 kv_cache_dtype=auto 时，预检显式传 auto 且提交载荷带全
    modal.reconfigVisionMode.value = "off";
    modal.reconfigKvCacheDtype.value = "auto";
    assert.equal(modal.estimateRequest.value.kv_cache_dtype, "auto");
    assert.equal(modal.reconfigDirty.value, true);

    await modal.handleSave();
    assert.equal(postedReconfigs.length, 1);
    assert.equal(postedReconfigs[0].body.params.vision_mode, "off");
    assert.equal(postedReconfigs[0].body.params.kv_cache_dtype, "auto");
    assert.equal(postedReconfigs[0].body.params.gpu_memory_utilization, 0.5);
  } finally {
    scope.stop();
  }
});

// =========================================================================
// BUG-05 & BUG-06 [P1]：DeployWizardModal 同卡混部防二次误杀 + kv_cache_dtype=auto 显式透传
// =========================================================================
test("S84-BUG-05 & BUG-06：DeployWizardModal 混部低利用率不二次误杀、红线动态化，且 kv_cache_dtype=auto 不被剥离", () => {
  const estimateRef = vue.ref({
    required_vram_gb: 35,
    estimated_disk_gb: 40,
    node_capacities: [
      { node_id: "g4-busy", total_vram_gb: 96, occupied_vram_gb: 20, active_deployments: 1, required_vram_gb: 35, allow_force_override: true }
    ]
  });

  const props = vue.reactive({
    open: true,
    recipe: {
      id: "rec-g4-vllm",
      name: "G4 旗舰大语言模型",
      category: "llm",
      default_gpu: "G4-Blackwell-96GB",
      default_quant: "nvfp4",
      estimated_vram_gb: 35,
      estimated_disk_gb: 40,
      workflow_json: { engine: "vllm", kv_cache_dtype: "fp8" },
      extracted_params: [
        { key: "kv_cache_dtype", label: "键值缓存精度", type: "select", default: "fp8", options: ["fp8", "nvfp4", "auto"] },
        { key: "gpu_memory_utilization", label: "显存池利用率", type: "number", default: "" }
      ]
    },
    nodes: [
      { id: "g4-busy", name: "G4 混部卡", status: "running", source_type: "cloud", gpu_type: "G4-Blackwell-96GB", vram_total_gb: 96 }
    ],
    activeDeployments: [
      { id: "dep-exist", node_id: "g4-busy", status: "running", model_name: "已有轻量模型" }
    ]
  });

  const scope = vue.effectScope();
  try {
    const wiz = scope.run(() =>
      loadSfcSetup(
        "features/recipes/DeployWizardModal.vue",
        [
          "formParams", "estimateRequest", "selectedNodeId", "busyStrategy",
          "fitsWithExisting", "vramStatus", "chosenVramGuard", "blockedByVram"
        ],
        {
          vue,
          "vue-router": { useRouter: () => ({ push() {} }) },
          "@/features/accounts/remoteNode": { isDiscoveredCloud: () => false },
          "@/shared/api/client": { ApiError: Error, apiFetch: async () => ({}) },
          "@/shared/stores/uiStore": { useUiStore: () => vue.reactive({ privacyMask: false, notify() {} }) },
          "@/shared/stores/draftStore": { useDraftStore: () => ({ setRacerDraft() {}, setPlaygroundDraft() {} }) },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/safeUrl": { safeHref: (u) => u },
          "../playground/audioCapabilities": audioCapsMod,
          "./useVramMatrix": {
            useVramMatrix: () => ({
              result: estimateRef,
              updatedAt: vue.ref(Date.now()),
              requestedAt: vue.ref(Date.now()),
              loading: vue.ref(false),
              error: vue.ref(""),
              retry() {}
            }),
            describeEstimate: () => "按模型结构估算"
          },
          "./vramEstimate": vramEstimate,
          "./nodeSource": nodeSource
        },
        { withDefaults: (d) => d, defineProps: () => props, defineEmits: () => () => {} }
      )
    );

    wiz.selectedNodeId.value = "g4-busy";
    wiz.busyStrategy.value = "coexist";

    // 1. 调低 gpu_memory_utilization = 0.50（池 48 GB），已有 20 GB + 新模型 35 GB = 55 GB <= 88.32 GB（92%）
    wiz.formParams.gpu_memory_utilization = 0.5;
    assert.equal(wiz.fitsWithExisting("g4-busy"), true);
    assert.equal(wiz.vramStatus.value.level, "safe", "同卡混部低利用率通过池检查后不得被单进程池二次误杀");
    assert.equal(wiz.blockedByVram.value, false);

    // 2. 切到空卡（或替换模式）+ 显式利用率 0.75 时，显存条红线刻度同步至 75%
    wiz.busyStrategy.value = "replace";
    wiz.formParams.gpu_memory_utilization = 0.75;
    assert.equal(wiz.chosenVramGuard.value.safeLinePercent, 75);
    assert.match(wiz.chosenVramGuard.value.safeLineLabel, /75%/);

    // 3. BUG-06：将 kv_cache_dtype 切为 auto 时，estimateRequest 必须原样透传 kv_cache_dtype: "auto"
    wiz.formParams.kv_cache_dtype = "auto";
    assert.equal(wiz.estimateRequest.value.kv_cache_dtype, "auto");
  } finally {
    scope.stop();
  }
});

// =========================================================================
// BUG-07 [P1]：vramEstimate 92% 空卡对齐 & useRecipeFilters 拦截非 Blackwell 跑 NVFP4
// =========================================================================
test("S84-BUG-07：空卡 vLLM 统一对齐 92% 安全线，且广场筛选器对非 Blackwell 显卡拦截原生 NVFP4", () => {
  // 1. L4 可用 22.49 GB × 90% = 20.24 GB，× 92% = 20.69 GB；20.5 GB 的 vLLM 模型空卡必须放行
  const fitEmpty = vramEstimate.emptyCardFit(20.5, 22.49, { isVllm: true });
  assert.equal(fitEmpty.fits, true);
  assert.equal(fitEmpty.level, "tight");

  // 同卡已有占用（即使仅占 3 GB，剩余 19.49 < 22.49*0.90=20.24）仍按 vLLM 90% 池规则提示需替换
  const fitBusy = vramEstimate.emptyCardFit(16, 22.49, { isVllm: true, usedVramGb: 3 });
  assert.equal(fitBusy.fits, true);
  assert.match(fitBusy.label, /需替换/);

  assert.equal(vramEstimate.calcMinVramGbForRacer(20.5, true), Math.ceil(20.5 / 0.92));
  assert.ok(vramEstimate.recommendedRacerTiersForVram(20.5, null, true).includes("L4-24GB"));

  // 2. useRecipeFilters 拦截 A100/H100/L4 运行原生 NVFP4，仅 G4 Blackwell 放行
  const nvfp4Recipe = {
    id: "rec-qwen4-nvfp4",
    name: "Qwen4-35B NVFP4",
    category: "llm",
    builtin: true,
    default_gpu: "G4-Blackwell-96GB",
    default_quant: "nvfp4",
    model_repo: "RadixArk/Qwen4-35B-A3B-NVFP4",
    estimated_vram_gb: 29,
    default_vram_gb: 29,
    params_b: 35,
    description: "原生四比特加速",
    workflow_json: { engine: "vllm", quantization: "nvfp4" }
  };
  const guideNode = vue.ref({
    id: "n-h100",
    name: "H100 节点",
    source_type: "cloud",
    gpu_type: "H100-80GB",
    vram_total_gb: 80,
    vram_used_gb: 0
  });
  const scope = vue.effectScope();
  try {
    const filtersMod = loadTs("features/recipes/useRecipeFilters.ts", {
      vue: { ...vue, onMounted: () => {}, onBeforeUnmount: () => {} },
      "vue-router": { useRoute: () => vue.reactive({ query: {} }) },
      "@/shared/stores/uiStore": { useUiStore: () => vue.reactive({ privacyMask: false, notify() {} }) },
      "@/shared/stores/draftStore": { useDraftStore: () => ({ consumeDeployNodeDraft: () => null }) },
      "@/shared/utils/format": formatUtil,
      "@/shared/utils/gpuTiers": gpuTiersUtil,
      "./vramEstimate": vramEstimate
    });
    const filters = scope.run(() => filtersMod.useRecipeFilters(vue.ref([nvfp4Recipe]), guideNode, vue.ref("n-h100")));

    const h100Fit = filters.getVramFit(nvfp4Recipe);
    assert.equal(h100Fit.fits, false, "H100 非 Blackwell 显卡必须拦截原生 NVFP4");
    assert.equal(h100Fit.level, "blocked");
    assert.match(h100Fit.label, /Blackwell|NVFP4/);

    filters.onlyFitCurrentGpu.value = true;
    assert.equal(filters.filteredRecipes.value.length, 0, "勾选仅看符合空卡容量时须过滤不兼容的 NVFP4 配方");

    // 切换参考卡为 G4 Blackwell 后恢复绿灯放行
    guideNode.value = { id: "n-g4", name: "G4 节点", source_type: "cloud", gpu_type: "G4-Blackwell-96GB", vram_total_gb: 96, vram_used_gb: 0 };
    assert.equal(filters.getVramFit(nvfp4Recipe).fits, true);
    assert.equal(filters.filteredRecipes.value.length, 1);
  } finally {
    scope.stop();
  }
});

// =========================================================================
// BUG-08 [P2]：PlaygroundPage 原地切运行模式清空内存密钥并重建 KeepAlive 容器
// =========================================================================
test("S84-BUG-08：PlaygroundPage 切运行模式清理内存会话密钥与瞬态状态，并按 runtimeMode 重建工作区", async () => {
  const auth = vue.reactive({ runtimeMode: "live" });
  const pgSrc = readSrc("features/playground/PlaygroundPage.vue");
  assert.match(pgSrc, /<div\s+:key="auth\.runtimeMode">\s*<KeepAlive>/, "工作区外层必须按 auth.runtimeMode 绑定 key 以销毁 KeepAlive 缓存");

  const scope = vue.effectScope();
  try {
    const useKeyMod = loadTs("features/playground/usePlaygroundKey.ts", { vue });
    const page = scope.run(() =>
      loadSfcSetup(
        "features/playground/PlaygroundPage.vue",
        ["apiKeyInput", "pingResult", "selectedModel", "keyEditorOpen"],
        {
          vue: { ...vue, onMounted: () => {}, defineAsyncComponent: () => passthroughComponent("AsyncStub") },
          "vue-router": { useRoute: () => vue.reactive({ query: {} }), useRouter: () => ({ replace() {}, push() {} }) },
          "@tanstack/vue-query": {
            useQuery: () => ({ data: vue.ref({ items: [] }), isLoading: vue.ref(false), isFetching: vue.ref(false), isSuccess: vue.ref(true), error: vue.ref(null), refetch() {} }),
            useMutation: () => ({ isPending: vue.ref(false), mutate() {} }),
            useQueryClient: () => ({ invalidateQueries() {} })
          },
          "@/shared/api/client": { apiFetch: async () => ({}) },
          "@/shared/api/deploymentList": { deploymentListQuery: () => ({ queryKey: ["deps"], queryFn: async () => ({ items: [] }) }) },
          "@/shared/stores/authStore": { useAuthStore: () => auth },
          "@/shared/stores/uiStore": { useUiStore: () => vue.reactive({ privacyMask: false, notify() {} }) },
          "@/shared/stores/draftStore": { useDraftStore: () => ({ consumePlaygroundDraft: () => null }) },
          "@/shared/utils/format": formatUtil,
          "./usePlaygroundKey": useKeyMod,
          "./audioCapabilities": audioCapsMod
        }
      )
    );

    page.apiKeyInput.value = "sk-live-secret-key-999";
    page.selectedModel.value = "live-model-1";
    page.pingResult.value = { ok: true, latency_ms: 12, diagnostic: "ok" };
    assert.equal(page.apiKeyInput.value, "sk-live-secret-key-999");

    // 原地切运行模式：真实云端 -> 仿真演练
    auth.runtimeMode = "simulation";
    await vue.nextTick();

    assert.equal(page.apiKeyInput.value, "", "切运行模式后必须立即清空内存中的旧模式密钥");
    assert.equal(page.pingResult.value, null);
    assert.equal(page.selectedModel.value, "");
  } finally {
    scope.stop();
  }
});

// =========================================================================
// BUG-09 [P2]：TranscriptionPanel 切换顶部模型中止在途请求防止乱序覆写
// =========================================================================
test("S84-BUG-09：TranscriptionPanel 切模型立即中止在途转写请求，延迟旧响应不得写入新模型视图", async () => {
  let aborted = false;
  let resolveFetch = null;
  const props = vue.reactive({
    model: "whisper-large-v3",
    apiKey: "sk-nexus-asr"
  });
  const scope = vue.effectScope();
  try {
    const panel = scope.run(() =>
      loadSfcSetup(
        "features/playground/TranscriptionPanel.vue",
        ["file", "loading", "text", "elapsedSec", "transcribe"],
        {
          vue: { ...vue, onBeforeUnmount: () => {}, onDeactivated: () => {} },
          "./modelFetch": {
            modelFetch: (_url, opts) =>
              new Promise((resolve) => {
                opts.signal.addEventListener("abort", () => { aborted = true; });
                resolveFetch = resolve;
              })
          },
          "@/shared/api/client": { resolveApiUrl: (p) => p },
          "@/shared/stores/uiStore": { useUiStore: () => vue.reactive({ notify() {} }) },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/friendlyErrors": {
            translateHttpError: (_s, _p, r) => r,
            translateNetworkError: (e) => String(e)
          },
          "./errorGuidance": {
            classifyPlaygroundError: () => null,
            isSafeMediaMime: () => true,
            sanitizeMediaMime: (m) => m
          },
          "./archiveResult": { archiveNodeId: () => undefined }
        },
        {
          FormData: class FakeFormData { append() {} },
          window: { setInterval: () => 1, clearInterval() {} },
          defineProps: () => props,
          defineEmits: () => () => {}
        }
      )
    );

    panel.file.value = new Blob(["wav-bytes"], { type: "audio/wav" });
    panel.file.value.name = "sample.wav";
    const reqPromise = panel.transcribe();
    assert.equal(panel.loading.value, true);

    // 在途请求尚未返回时切换顶部转写模型
    props.model = "sensevoice-small";
    await vue.nextTick();

    assert.equal(aborted, true, "切换模型时必须中止在途转写请求的 AbortController");
    assert.equal(panel.loading.value, false);
    assert.equal(panel.elapsedSec.value, 0);

    // 模拟旧响应延迟到达：绝不得把旧文本写入新模型视图
    resolveFetch({
      ok: true,
      status: 200,
      headers: new Headers(),
      text: async () => JSON.stringify({ text: "旧模型串台转写结果" })
    });
    await reqPromise;
    assert.equal(panel.text.value, null, "已中止的旧模型延迟结果不得覆写当前视图");
  } finally {
    scope.stop();
  }
});

// =========================================================================
// BUG-10 [P2]：录屏隐私打码全面覆盖公网端点与编辑表单输入
// =========================================================================
test("S84-BUG-10：隐私打码模式遮罩接入指引公网地址并隐藏账号/主机/代理编辑输入框明文", async () => {
  const ui = vue.reactive({ privacyMask: true, notify() {} });
  const secretOrigin = "https://secret-panel.example.org/v1";
  const secretMcp = "https://secret-panel.example.org/mcp";

  const scope = vue.effectScope();
  try {
    // 1. ClientConnectDrawer：隐藏公网域名与 title，保留 CopyButton 真实地址
    const drawerProps = vue.reactive({
      deployment: {
        id: "d1",
        model_name: "Qwen4-35B",
        status: "running",
        tuning_protocol: "openai-chat",
        gateway_access: { base_url: secretOrigin, api_key: "sk-nexus-real-secret", protocol: "openai-chat" }
      },
      defaultBaseUrl: secretOrigin
    });
    const drawerSetup = scope.run(() =>
      loadSfcSetup(
        "features/deployments/ClientConnectDrawer.vue",
        ["ui", "baseUrl", "displayBaseUrl", "modelName", "chat", "audio", "audioCaps", "transcription", "activeClient", "visibleTabs", "snippet", "displaySnippet", "ended", "keyUnavailable", "activeApiKey", "hasRealKey", "guideSteps"],
        {
          vue,
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil,
          "./gatewayExamples": gatewayExamplesMod,
          "../playground/audioCapabilities": audioCapsMod
        },
        { defineProps: () => drawerProps, defineEmits: () => () => {} }
      )
    );
    const copiedTexts = [];
    const copySpy = vue.defineComponent({
      props: ["text", "label"],
      setup(p) {
        copiedTexts.push(p.text);
        return () => vue.h("button", p.label || "复制");
      }
    });
    const drawerHtml = await renderSfcWithSetup(
      "features/deployments/ClientConnectDrawer.vue",
      { ...drawerSetup, ...drawerProps, emit: () => {} },
      drawerProps,
      { CopyButton: copySpy, HighlightedCodeBlock: passthroughComponent("Code"), BookOpen: iconStub, Code2: iconStub, Info: iconStub, KeyRound: iconStub, Terminal: iconStub }
    );
    assert.ok(!drawerHtml.includes("secret-panel.example.org"), "ClientConnectDrawer 隐私模式不得明文暴露公网域名");
    assert.ok(copiedTexts.includes(secretOrigin), "复制按钮仍须复制真实可用公网地址");
    assert.ok(!drawerSetup.displaySnippet.value.includes("secret-panel.example.org"), "示例代码块在隐私模式下必须打码公网地址");

    // 2. GatewayMcpPanel：隐藏 MCP 端点域名且配置代码脱敏，mcpConfigJson 保持真实可复制
    const mcpSetup = scope.run(() =>
      loadSfcSetup(
        "features/settings/GatewayMcpPanel.vue",
        ["ui", "effectiveEndpoint", "displayEndpoint", "displayConfig", "mcpConfigJson", "customApiKey"],
        {
          vue,
          "vue-router": { useRouter: () => ({ push() {} }) },
          "@tanstack/vue-query": {
            useQuery: () => ({ data: vue.ref({ endpoint: secretMcp, tools: [] }), isLoading: vue.ref(false), isError: vue.ref(false), refetch() {} })
          },
          "@/shared/api/client": { apiFetch: async () => ({}), resolveApiUrl: (p) => p },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil
        },
        { window: { location: { href: "https://secret-panel.example.org/#/settings", origin: "https://secret-panel.example.org" } } }
      )
    );
    assert.ok(!mcpSetup.displayEndpoint.value.includes("secret-panel.example.org"));
    assert.ok(!mcpSetup.displayConfig.value.includes("secret-panel.example.org"));
    assert.ok(mcpSetup.mcpConfigJson.value.includes(secretMcp), "复制配置 JSON 仍保持真实地址");

    // 3. DeploySuccessView / AccountFormModal / PoolNodeEditor / ProxySettingsPanel 关键隐私保护核验
    const successSrc = readSrc("features/recipes/DeploySuccessView.vue");
    assert.match(successSrc, /maskSensitive\(deployment\.gateway_access\.base_url,\s*ui\.privacyMask/);

    const accModalSrc = readSrc("features/accounts/AccountFormModal.vue");
    assert.match(accModalSrc, /:type="maskEmailInput \? 'password' : 'email'"/);
    assert.match(accModalSrc, /:type="maskProxyInput \? 'password' : 'text'"/);

    const nodeEdSrc = readSrc("features/accounts/PoolNodeEditor.vue");
    assert.match(nodeEdSrc, /:type="maskHostInput \? 'password' : 'text'"/);
    assert.match(nodeEdSrc, /:type="maskUserInput \? 'password' : 'text'"/);

    const proxySetSrc = readSrc("features/settings/ProxySettingsPanel.vue");
    assert.match(proxySetSrc, /:type="maskProxyInput \? 'password' : 'text'"/);
  } finally {
    scope.stop();
  }
});

// =========================================================================
// BUG-11 [P2]：零额度试开 T4 深链不覆写多区域抢卡账号草稿
// =========================================================================
test("S84-BUG-11：?zero_cu_t4=1&account=acc-zero 深链绝不覆写多区域 form.accountIds 且不弹串扰横幅", async () => {
  const replaced = [];
  const route = vue.reactive({ query: { zero_cu_t4: "1", account: "acc-zero-01" } });
  const router = {
    replace: ({ query }) => {
      replaced.push({ ...query });
      route.query = { ...query };
    }
  };
  const scope = vue.effectScope();
  try {
    const draftMod = loadTs("features/racer/useRacerDraft.ts", {
      vue,
      "vue-router": { useRoute: () => route, useRouter: () => router },
      "@/shared/stores/draftStore": { useDraftStore: () => vue.reactive({ racerDraft: null, consumeRacerDraft: () => null }) }
    });
    const draft = scope.run(() => draftMod.useRacerDraft(vue.ref(false)));
    assert.equal(draft.form.accountIds, null, "zero_cu_t4=1 深链不得将 account 写入多区域抢卡账号草稿");
    assert.equal(draft.draftSourceBanner.value, "", "不得弹出多区域快捷直达预填横幅");
    assert.equal(replaced.length, 0, "useRacerDraft 不得抢先删掉留给零额度表单的 account 参数");

    // 随后普通深链（无 zero_cu_t4=1）仍正常预填多区域账号
    route.query = { account: "acc-multi-02" };
    await vue.nextTick();
    assert.deepEqual(Array.from(draft.form.accountIds ?? []), ["acc-multi-02"]);
    assert.match(draft.draftSourceBanner.value, /快捷直达预填完成/);
  } finally {
    scope.stop();
  }
});

// =========================================================================
// BUG-12 [P2]：web/embed.go 压缩实体弱 ETag + 根路径静态资源缓存头
// =========================================================================
test("S84-BUG-12：web/embed.go 为 gzip 实体生成弱 ETag（W/\"...-gz\"）并补全根路径资源缓存头", () => {
  const embedGo = readFileSync(new URL("../embed.go", import.meta.url), "utf8");
  assert.match(embedGo, /gzEtag\s*:=\s*`W\/"`|gzEtag\s*=\s*`W\/"`/, "gzip 实体必须使用 RFC 9110 弱 ETag");
  assert.match(embedGo, /-gz"`/, "gzip 弱 ETag 应携带 -gz 后缀区分未压缩表示");
  assert.match(embedGo, /public, max-age=3600/, "dist 根目录非 index/assets 静态资源必须显式下发缓存头");
  assert.match(embedGo, /strings\.TrimPrefix\(strings\.TrimSpace\(etag\), "W\/"\)/, "If-None-Match 必须按弱比较语义匹配双方弱/强标签");
});

// =========================================================================
// OPT-01：RacerLogTerminal 帧批处理、索引追加与脱敏正文缓存
// =========================================================================
test("S84-OPT-01：RacerLogTerminal 合并高频帧批处理、保持乱序正确重排且隐私切换即时失效缓存", () => {
  const ui = vue.reactive({ privacyMask: true });
  const rafQueue = [];
  let onMsg = null;
  const props = vue.reactive({
    mode: "simulation",
    taskId: null,
    winDurations: new Map(),
    privacyTargets: [{ value: "秘密账号甲", kind: "alias" }],
    seedLogs: []
  });
  const scope = vue.effectScope();
  try {
    const term = scope.run(() =>
      loadSfcSetup(
        "features/racer/RacerLogTerminal.vue",
        ["visibleLines", "renderLogMessage"],
        {
          vue: { ...vue, onBeforeUnmount: () => {} },
          "@/shared/api/client": { getStoredToken: () => "", handleUnauthorizedResponse: () => {} },
          "@/shared/api/useEventStream": {
            useEventStream: (opts) => {
              onMsg = opts.onMessage;
              return { status: vue.ref("open"), retryCount: vue.ref(0), maxRetries: 5, errorMessage: vue.ref(""), reconnect() {} };
            }
          },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil
        },
        {
          window: {
            setInterval: () => 1,
            clearInterval() {},
            requestAnimationFrame: (cb) => { rafQueue.push(cb); return rafQueue.length; },
            cancelAnimationFrame() {}
          },
          defineProps: () => props,
          defineEmits: () => () => {}
        }
      )
    );

    // 单帧内连续到达 3 条日志（含乱序 seq），应合并进同一个 RAF 回调
    onMsg({ event: "racer", data: { seq: 3, type: "probe", timestamp: "2026-12-26T10:00:03Z", message: "秘密账号甲·异步 尝试第3条" } });
    onMsg({ event: "racer", data: { seq: 1, type: "probe", timestamp: "2026-12-26T10:00:01Z", message: "秘密账号甲·异步 尝试第1条" } });
    onMsg({ event: "racer", data: { seq: 2, type: "probe", timestamp: "2026-12-26T10:00:02Z", message: "秘密账号甲·异步 尝试第2条" } });
    assert.equal(rafQueue.length, 1, "单帧高频到达的多条 SSE 事件应合并为 1 次帧提交");
    assert.equal(term.visibleLines.value.length, 0, "帧回调触发前不反复触发大数组响应式重算");

    rafQueue.shift()();
    assert.deepEqual(Array.from(term.visibleLines.value, (l) => l.seq), [1, 2, 3], "合并提交后须保持时间戳与序号稳定升序");

    const maskedText = term.renderLogMessage(term.visibleLines.value[0], false);
    assert.ok(!maskedText.includes("秘密账号甲"), "隐私模式下缓存结果必须已脱敏");

    // 关闭隐私模式后脱敏缓存必须立即失效并恢复明文
    ui.privacyMask = false;
    const plainText = term.renderLogMessage(term.visibleLines.value[0], false);
    assert.ok(plainText.includes("秘密账号甲"), "切换隐私开关后脱敏缓存须即时失效不脏读");
  } finally {
    scope.stop();
  }
});

// =========================================================================
// OPT-02：重型页面低频弹窗/抽屉异步拆分
// =========================================================================
test("S84-OPT-02：RacerPage、DeploymentCard 与 PlaygroundPage 将低频弹窗与抽屉改为异步分包加载", () => {
  const racerSrc = readSrc("features/racer/RacerPage.vue");
  const cardSrc = readSrc("features/deployments/DeploymentCard.vue");
  const playSrc = readSrc("features/playground/PlaygroundPage.vue");

  assert.match(racerSrc, /const RacerPresetsModal = defineAsyncComponent\(lazyModule\(/);
  assert.match(racerSrc, /const ZeroCUT4Form = defineAsyncComponent\(lazyModule\(/);
  assert.match(racerSrc, /const HardwareRecheck = defineAsyncComponent\(lazyModule\(/);
  assert.match(cardSrc, /const ClientConnectDrawer = defineAsyncComponent\(\s*lazyModule\(/);
  assert.match(playSrc, /const PlaygroundHistory = defineAsyncComponent\(lazyModule\(/);
});

// =========================================================================
// OPT-03：ProxyNodesTable 单轨条件渲染与 200 条/页上限
// =========================================================================
test("S84-OPT-03：ProxyNodesTable 取消显示全部改 200 条/页封顶，并按视口断点单轨渲染", () => {
  const tableSrc = readSrc("features/proxies/ProxyNodesTable.vue");
  assert.doesNotMatch(tableSrc, /<option[^>]*:value="0"[^>]*>\s*显示全部\s*<\/option>/, "分页器不得再提供无上限显示全部选项导致大订阅主线程卡顿");
  assert.match(tableSrc, /<option :value="200">200 条\/页<\/option>/);
  assert.match(tableSrc, /v-if="!isDesktopViewport"/);

  const manyNodes = Array.from({ length: 260 }, (_, idx) => ({
    id: `n-${idx}`,
    subscription_id: "sub-1",
    name: `节点 ${idx}`,
    protocol: "vless",
    region_code: "US",
    region_label: "美国",
    server_masked: "us.example.invalid",
    port: 443,
    enabled: true,
    last_test_ok: true,
    latency_ms: 40 + idx
  }));
  const propsData = vue.reactive({
    regions: [],
    nodes: manyNodes,
    subscriptions: [],
    selectedSubscriptionId: "ALL",
    testingScope: null,
    togglingNodeIds: new Set(),
    batchBusy: false
  });
  const scope = vue.effectScope();
  try {
    const setup = scope.run(() =>
      loadSfcSetup(
        "features/proxies/ProxyNodesTable.vue",
        ["pageSize", "pagedNodes", "totalPages"],
        {
          vue: { ...vue, onBeforeUnmount: () => {} },
          "@/shared/stores/uiStore": { useUiStore: () => vue.reactive({ privacyMask: false }) },
          "@/shared/utils/format": formatUtil
        },
        {
          window: { setTimeout, clearTimeout },
          withDefaults: (d) => d,
          defineProps: () => propsData,
          defineEmits: () => () => {}
        }
      )
    );
    setup.pageSize.value = 0; // 即使历史状态传入 0 也须封顶 200 条/页
    assert.equal(setup.pagedNodes.value.length, 200);
    assert.equal(setup.totalPages.value, 2);
  } finally {
    scope.stop();
  }
});

// =========================================================================
// OPT-04：SettingsDraftForm 跨页签未保存改动分组明细提示
// =========================================================================
test("S84-OPT-04：useSettingsDraft 与 SettingsDraftForm 动态列出所有待提交改动所属分组名", async () => {
  const savedSettings = {
    mode: "live",
    site_title: "星穹算力台",
    privacy_mask_default: false,
    keep_alive_default_interval_seconds: 300,
    billing_reconcile_interval_seconds: 900,
    updated_at: "2026-12-26T10:00:00Z"
  };
  let providedDraft = null;
  const scope = vue.effectScope();
  try {
    const draftMod = loadTs("features/settings/useSettingsDraft.ts", {
      vue: {
        ...vue,
        provide: (_k, val) => { providedDraft = val; },
        inject: () => providedDraft
      },
      "@tanstack/vue-query": {
        useQuery: () => ({ data: vue.ref(savedSettings), isError: vue.ref(false), error: vue.ref(null), refetch() {} }),
        useMutation: () => ({ isPending: vue.ref(false), mutate() {} }),
        useQueryClient: () => ({ setQueryData() {}, invalidateQueries() {} })
      },
      "@/shared/api/client": { apiFetch: async () => savedSettings },
      "@/shared/stores/authStore": { useAuthStore: () => ({ syncRuntimeMode() {} }) },
      "@/shared/stores/uiStore": { useUiStore: () => ({ applySystemSettings() {}, notify() {} }) },
      "@/shared/utils/sessionDrafts": { clearSessionDrafts() {} }
    });

    scope.run(() => draftMod.provideSettingsDraft(vue.ref(true)));
    assert.deepEqual(Array.from(providedDraft.changedSections.value), []);

    providedDraft.form.site_title = "星穹新名称";
    providedDraft.proxyInput.value = "http://127.0.0.1:7890";
    assert.deepEqual(Array.from(providedDraft.changedSections.value), ["站点设置", "默认出口代理"]);

    const formSetup = scope.run(() =>
      loadSfcSetup(
        "features/settings/SettingsDraftForm.vue",
        ["query", "dirty", "changedSections", "save", "reset", "busy"],
        {
          vue,
          "./useSettingsDraft": { useSettingsDraft: () => providedDraft },
          "@/shared/utils/format": formatUtil
        },
        { defineProps: () => ({ title: "默认出口代理", kind: "proxy" }) }
      )
    );
    const html = await renderSfcWithSetup(
      "features/settings/SettingsDraftForm.vue",
      { ...formSetup, ...formatUtil, title: "默认出口代理", kind: "proxy" },
      { title: "默认出口代理", kind: "proxy" },
      { Clock3: iconStub, Cpu: iconStub, Globe: iconStub, RotateCcw: iconStub, Save: iconStub, Settings: iconStub }
    );
    assert.match(html, /有未保存改动（含：站点设置、默认出口代理）/, "跨页签未保存改动必须明确提示涉及的所有分组名");
  } finally {
    scope.stop();
  }
});
