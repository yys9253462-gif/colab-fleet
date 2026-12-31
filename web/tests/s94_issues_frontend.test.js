// S94 全量 13 条前端控制台、预检与隐私议题回归测试（#04/#05/#07/#11/#13/#14/#15/#17/#20/#22/#23/#24/#29）
import test from "node:test";
import assert from "node:assert/strict";
import * as vue from "vue";
import * as deployDiagnostics from "../src/features/recipes/deployDiagnostics.ts";
import * as vramEstimate from "../src/features/recipes/vramEstimate.ts";
import * as nodeSource from "../src/features/recipes/nodeSource.ts";
import * as formatUtil from "../src/shared/utils/format.ts";
import * as chatReply from "../src/features/playground/chatReply.ts";
import {
  iconProxy,
  iconStub,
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
const deploymentHelpers = loadTs("features/deployments/deploymentHelpers.ts", {
  "../playground/audioCapabilities": audioCapsMod
});
const remoteNodeMod = loadTs("features/accounts/remoteNode.ts", {
  vue,
  "@/shared/utils/format": formatUtil
});
const nodeReleaseMod = loadTs("features/accounts/nodeRelease.ts", {
  "@/shared/utils/format": formatUtil,
  "./remoteNode": remoteNodeMod
});
const poolAccountPointsMod = loadTs("features/accounts/poolAccountPoints.ts", {
  "./nodeRelease": nodeReleaseMod
});
const ledgerRecordsMod = loadTs("features/ledger/ledgerRecords.ts", {
  "@/shared/utils/format": formatUtil
});
const usePlaygroundKeyMod = loadTs("features/playground/usePlaygroundKey.ts", { vue });
const recipeGuideMod = loadTs("features/recipes/recipeGuide.ts", { "./vramEstimate": vramEstimate });

const BASALT_RECIPE = {
  id: "model-qwen4-35b-a3b-basalt",
  name: "Qwen4-35B-A3B Basalt（G4 原生）",
  category: "llm",
  builtin: true,
  description: "Basalt v0.12.0 原生 Blackwell SM120 引擎",
  default_gpu: "G4-Blackwell-96GB",
  default_quant: "NVFP4",
  estimated_vram_gb: 36.0,
  default_vram_gb: 36.0,
  estimated_disk_gb: 36,
  model_repo: "jesdga/Qwen4-35B-A3B-Basalt",
  params_b: 35,
  basalt_variant: "NVFP4",
  basalt_drafter: "dflash2",
  basalt_ple_io: "ram",
  workflow_json: {
    engine: "basalt",
    basalt_variant: "NVFP4",
    basalt_drafter: "dflash2",
    basalt_ple_io: "ram",
    ctx_size: 131072,
    kv_cache_type: "int8",
    vision_mode: "off",
    parallel_slots: "4"
  },
  extracted_params: [
    { key: "basalt_variant", label: "Basalt 权重变体", type: "select", default: "NVFP4", options: ["NVFP4", "MXFP8"] },
    { key: "ctx_size", label: "上下文长度", type: "number", default: 131072 },
    { key: "kv_cache_type", label: "键值缓存类型", type: "select", default: "int8", options: ["int8", "fp16", "nvfp4"] },
    { key: "parallel_slots", label: "最大并发槽位", type: "select", default: "4", options: ["1", "2", "4", "8"] },
    { key: "vision_mode", label: "视觉开关", type: "select", default: "off", options: ["off", "dynamic"] }
  ]
};

const STRATA_RECIPE = {
  id: "model-qwen4-35b-a3b-strata",
  name: "Qwen4-35B-A3B Strata（q4_lite）",
  category: "llm",
  builtin: true,
  description: "Strata 混合分层引擎",
  default_gpu: "L4-24GB",
  default_quant: "UD-Q6_K",
  estimated_vram_gb: 20.4,
  default_vram_gb: 20.4,
  estimated_disk_gb: 54,
  estimated_ram_gb: 34,
  min_ram_gb: 24,
  supports_low_ram: true,
  exclusive_gpu: true,
  model_repo: "unsloth/Qwen4-35B-A3B-GGUF",
  params_b: 35,
  workflow_json: {
    engine: "strata",
    strata_family: "q4_lite",
    strata_variant: "UD-Q6_K",
    kv_cache_type: "int8",
    low_ram_mode: "auto",
    ctx_size: 32768
  },
  extracted_params: [
    { key: "strata_variant", label: "Strata 档位", type: "select", default: "UD-Q6_K", options: ["UD-Q6_K", "UD-Q8_K_XL"] },
    { key: "kv_cache_type", label: "键值缓存类型", type: "select", default: "int8", options: ["int8", "fp16"] },
    { key: "low_ram_mode", label: "低内存模式", type: "select", default: "auto", options: ["auto", "on", "off"] },
    { key: "ctx_size", label: "上下文长度", type: "number", default: 32768 }
  ]
};

// =========================================================================
// #04：部署诊断 Basalt 规则严格限定作用域与失败/加载语境
// =========================================================================

test("S94-#04：Basalt 诊断不误判 llama-server/vLLM/健康库加载/能力说明/陈旧 503，保留真实 Basalt 诊断", () => {
  // 1) 非 Basalt 引擎 503 不得触发 basalt_loading_wait
  assert.equal(
    deployDiagnostics.diagnoseDeploymentLogs(
      ["llama-server: GET /health HTTP 503 Service Unavailable"],
      "starting"
    ),
    null
  );
  assert.equal(
    deployDiagnostics.diagnoseDeploymentLogs(
      ["[探针] GET /health -> HTTP 503 Service Unavailable"],
      "starting",
      [],
      { engineType: "llama-server" }
    ),
    null
  );

  // 2) 非 Basalt 引擎退出码 78 不得误判为 basalt_arch_compat
  const vllmExit78 = deployDiagnostics.diagnoseDeploymentLogs(
    ["ERROR: vllm wrapper exit code 78"],
    "failed"
  );
  assert.notEqual(vllmExit78?.code, "basalt_arch_compat");
  assert.equal(vllmExit78?.code, "generic_fail");

  // 3) 纯架构能力描述 "Basalt supports Blackwell" 不得误判为架构不兼容
  assert.equal(
    deployDiagnostics.diagnoseDeploymentLogs(["Basalt supports Blackwell"], "starting"),
    null
  );
  assert.equal(
    deployDiagnostics.diagnoseDeploymentLogs(["Basalt supports Blackwell"], "starting", [], { engineType: "basalt" }),
    null
  );

  // 4) failed 态下早期 Basalt 503 -> 启动完成 -> 后续真实 ImportError：必须报 dep_missing 而非陈旧 basalt_loading_wait
  const stale503ThenImportErr = deployDiagnostics.diagnoseDeploymentLogs(
    [
      "Basalt /health HTTP 503",
      "INFO: Application startup complete.",
      "ERROR: ImportError: cannot import name foo"
    ],
    "failed",
    [],
    { engineType: "basalt" }
  );
  assert.equal(stale503ThenImportErr?.code, "dep_missing");
  assert.notEqual(stale503ThenImportErr?.code, "basalt_loading_wait");

  // 5) 正常动态库加载 "llama-server: loaded libcublas.so.13" 不得误判为缺库
  assert.equal(
    deployDiagnostics.diagnoseDeploymentLogs(["llama-server: loaded libcublas.so.13"], "running"),
    null
  );
  assert.equal(
    deployDiagnostics.diagnoseDeploymentLogs(["INFO: loaded libcublas.so.13 successfully"], "starting", [], { engineType: "basalt" }),
    null
  );

  // 6) 正向对照：真实 Basalt 活跃加载阶段 503、架构拒绝、驱动过低、缺 libcublas.so.13 均精准命中
  const trueLoading = deployDiagnostics.diagnoseDeploymentLogs(
    ["[探针] GET /health -> HTTP 503 Service Unavailable (basalt health-loading weights)"],
    "starting",
    [],
    { engineType: "basalt" }
  );
  assert.equal(trueLoading?.code, "basalt_loading_wait");

  // 同一条 503 若状态已是 failed，绝不提示“继续等待”
  const failedWithOnly503 = deployDiagnostics.diagnoseDeploymentLogs(
    ["[探针] GET /health -> HTTP 503 Service Unavailable (basalt health-loading weights)"],
    "failed",
    [],
    { engineType: "basalt" }
  );
  assert.notEqual(failedWithOnly503?.code, "basalt_loading_wait");

  assert.equal(
    deployDiagnostics.diagnoseDeploymentLogs(
      ["[Basalt 预检] GPU compute capability 10.0 < 12.0，退出码 78 拒绝启动"],
      "failed",
      [],
      { engineType: "basalt" }
    )?.code,
    "basalt_arch_compat"
  );
  assert.equal(
    deployDiagnostics.diagnoseDeploymentLogs(
      ["ERROR: NVIDIA driver 575.51.03 is below 580.95.05 required by Basalt"],
      "failed",
      [],
      { engineType: "basalt" }
    )?.code,
    "basalt_driver_compat"
  );
  assert.equal(
    deployDiagnostics.diagnoseDeploymentLogs(
      ["basalt: error while loading shared libraries: libcublas.so.13: cannot open shared object file"],
      "failed",
      [],
      { engineType: "basalt" }
    )?.code,
    "basalt_cublas_missing"
  );
});

// =========================================================================
// #05：部署向导 + 重配弹窗统一矩阵参数映射 + Basalt 单一权威量化状态
// =========================================================================

test("S94-#05：公共矩阵参数映射完整透传 Basalt/Strata/GGUF/vLLM 字段，并根治 Basalt 重配双重量化冲突", async () => {
  // 5A. Basalt 向导独立切换 kv_cache_type / parallel_slots / vision_mode=dynamic
  const baseBasaltReq = vramEstimate.buildDeployMatrixRequest({
    recipe: BASALT_RECIPE,
    formParams: {
      basalt_variant: "NVFP4",
      ctx_size: 131072,
      kv_cache_type: "int8",
      parallel_slots: "4",
      vision_mode: "off"
    },
    quantParamKey: "basalt_variant",
    contextParamKey: "ctx_size"
  });
  assert.equal(baseBasaltReq.quantization, "NVFP4");
  assert.equal(baseBasaltReq.kv_cache_type, "int8");
  assert.equal(baseBasaltReq.parallel_slots, "4");
  assert.equal(baseBasaltReq.vision_mode, "off");

  const fp16DynamicReq = vramEstimate.buildDeployMatrixRequest({
    recipe: BASALT_RECIPE,
    formParams: {
      basalt_variant: "NVFP4",
      ctx_size: 131072,
      kv_cache_type: "fp16",
      parallel_slots: "8",
      vision_mode: "dynamic"
    },
    quantParamKey: "basalt_variant",
    contextParamKey: "ctx_size"
  });
  assert.equal(fp16DynamicReq.kv_cache_type, "fp16");
  assert.equal(fp16DynamicReq.parallel_slots, "8");
  assert.equal(fp16DynamicReq.vision_mode, "dynamic", "必须保留 dynamic 视觉模式，绝不裁掉");
  assert.notDeepEqual(fp16DynamicReq, baseBasaltReq);

  // 本地 Basalt 预算徽标同步反映 kv_cache_type / parallel_slots / dynamic 视觉增量
  const bBase = vramEstimate.estimateBasaltVramBudget("NVFP4", { ctxSize: 131072, parallelSlots: 4, kvCacheType: "int8", visionMode: "off" });
  const bFp16 = vramEstimate.estimateBasaltVramBudget("NVFP4", { ctxSize: 131072, parallelSlots: 4, kvCacheType: "fp16", visionMode: "off" });
  const bDynamic = vramEstimate.estimateBasaltVramBudget("NVFP4", { ctxSize: 131072, parallelSlots: 4, kvCacheType: "int8", visionMode: "dynamic" });
  assert.equal(bBase.totalVramGb, 36.0);
  assert.ok(bFp16.totalVramGb > bBase.totalVramGb, "fp16 KV 显存预算必须高于 int8");
  assert.ok(bDynamic.totalVramGb > bBase.totalVramGb, "dynamic 视觉预算必须高于 off");

  // 5B. Strata 配方正确识别 strata_variant 与 kv_cache_type / low_ram_mode（评论 2）
  const strataQuant = vramEstimate.findRecipeQuantParam(STRATA_RECIPE.extracted_params, STRATA_RECIPE);
  assert.equal(strataQuant?.key, "strata_variant");
  const strataQ6 = vramEstimate.buildDeployMatrixRequest({
    recipe: STRATA_RECIPE,
    formParams: { strata_variant: "UD-Q6_K", kv_cache_type: "int8", low_ram_mode: "auto", ctx_size: 32768 },
    quantParamKey: strataQuant?.key,
    contextParamKey: "ctx_size"
  });
  const strataQ8 = vramEstimate.buildDeployMatrixRequest({
    recipe: STRATA_RECIPE,
    formParams: { strata_variant: "UD-Q8_K_XL", kv_cache_type: "fp16", low_ram_mode: "on", ctx_size: 32768 },
    quantParamKey: strataQuant?.key,
    contextParamKey: "ctx_size"
  });
  assert.equal(strataQ6.quantization, "UD-Q6_K");
  assert.equal(strataQ6.strata_variant, "UD-Q6_K");
  assert.equal(strataQ8.quantization, "UD-Q8_K_XL");
  assert.equal(strataQ8.strata_variant, "UD-Q8_K_XL");
  assert.equal(strataQ8.kv_cache_type, "fp16");
  assert.equal(strataQ8.low_ram_mode, "on");

  // 5C. GGUF 既有非默认 KV（q8_0）+ 并发槽位 1 原位重配，仅改上下文为 128K 时仍继承 q8_0 与 slots=1（评论 4）
  const ggufDep = {
    id: "dep-gguf-q3",
    recipe_id: "model-qwen4-35b-a3b-uncensored-l4-ud35",
    model_name: "SC117/Qwen4-35B-A3B-abliterated-UD-GGUF",
    engine_type: "llama-server",
    quant_param_key: "gguf_quant",
    context_param_key: "ctx_size",
    params: {
      gguf_quant: "UD-Q3_K_XL",
      ctx_size: 32768,
      kv_cache_type: "q8_0",
      parallel_slots: "1"
    }
  };
  const ggufInit = vramEstimate.extractReconfigureInitialState(ggufDep);
  assert.equal(ggufInit.quant, "UD-Q3_K_XL");
  assert.equal(ggufInit.kvCacheType, "q8_0");
  assert.equal(ggufInit.parallelSlots, "1");
  const ggufMatrix128k = vramEstimate.buildReconfigureMatrixRequest({
    deployment: ggufDep,
    state: { ...ggufInit, ctx: 131072 },
    effectiveMemUtil: null
  });
  assert.equal(ggufMatrix128k.reconfigure_deployment_id, "dep-gguf-q3");
  assert.equal(ggufMatrix128k.quantization, "UD-Q3_K_XL");
  assert.equal(ggufMatrix128k.context_length, 131072);
  assert.equal(ggufMatrix128k.kv_cache_type, "q8_0");
  assert.equal(ggufMatrix128k.parallel_slots, "1");

  // 5D. 真实加载 TuningReconfigureModal.vue：验证 Basalt 点击通用量化 NVFP4 -> MXFP8 后 dirty、矩阵请求与保存 payload 100% 一致（评论 3）
  const capturedPayloads = [];
  const scope = vue.effectScope();
  try {
    const props = vue.reactive({
      open: true,
      deployment: {
        id: "dep-basalt-1",
        recipe_id: BASALT_RECIPE.id,
        model_name: BASALT_RECIPE.model_repo,
        node_id: "node-g4-1",
        node_name: "G4-Blackwell-96GB",
        engine_type: "basalt",
        tuning_protocol: "openai-chat",
        quant_param_key: "basalt_variant",
        context_param_key: "ctx_size",
        available_quant_options: ["NVFP4", "MXFP8"],
        params: {
          basalt_variant: "NVFP4",
          basalt_drafter: "dflash2",
          basalt_ple_io: "ram",
          ctx_size: 131072,
          kv_cache_type: "fp16",
          parallel_slots: "8",
          vision_mode: "dynamic"
        }
      },
      hostNode: {
        id: "node-g4-1",
        name: "G4-Blackwell-96GB",
        gpu_type: "G4-Blackwell-96GB",
        source_type: "colab",
        vram_total_gb: 95.59,
        disk_total_gb: 235
      }
    });
    const fakeMatrix = vue.ref({
      required_vram_gb: 64.5,
      estimated_disk_gb: 62,
      estimate_basis: "architecture",
      node_capacities: [
        {
          node_id: "node-g4-1",
          total_vram_gb: 95.59,
          effective_vram_gb: 95.59,
          occupied_vram_gb: 0,
          required_vram_gb: 64.5,
          disk_limit_gb: 195,
          allow_force_override: true,
          hardware_block_reason: ""
        }
      ]
    });
    const tuning = scope.run(() =>
      loadSfcSetup(
        "features/deployments/TuningReconfigureModal.vue",
        [
          "activeTab",
          "reconfigQuant",
          "reconfigBasaltVariant",
          "reconfigKvCacheType",
          "reconfigParallelSlots",
          "reconfigVisionMode",
          "reconfigDirty",
          "basaltVariantOptions",
          "estimateRequest",
          "handleSave"
        ],
        {
          vue,
          "@/shared/api/client": {
            apiFetch: async (url, opts) => {
              if (url.includes("/reconfigure")) {
                capturedPayloads.push(opts.body);
                return { deployment: props.deployment, message: "ok", preserved_api_key: true };
              }
              return BASALT_RECIPE;
            }
          },
          "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false, notify: () => {} }) },
          "@/shared/utils/format": formatUtil,
          "./tuningVoice": { canUseVoiceLibrary: () => false, persistedVoice: (_c, v) => v },
          "../playground/audioCapabilities": audioCapsMod,
          "../recipes/vramEstimate": vramEstimate,
          "../recipes/useVramMatrix": {
            describeEstimate: () => "模型架构精准核算",
            useVramMatrix: () => ({ result: fakeMatrix, loading: vue.ref(false), error: vue.ref(""), retry: () => {} })
          },
          "../recipes/nodeSource": nodeSource
        },
        { defineProps: () => props, defineEmits: () => () => {} }
      )
    );
    tuning.activeTab.value = "reconfigure";
    await vue.nextTick();

    // 初始化继承真实运行值（fp16 / 8 / dynamic），不回落默认
    assert.equal(tuning.reconfigKvCacheType.value, "fp16");
    assert.equal(tuning.reconfigParallelSlots.value, "8");
    assert.equal(tuning.reconfigVisionMode.value, "dynamic");
    assert.equal(tuning.basaltVariantOptions.value.length, 0, "已有顶部通用量化按钮时隐藏重复 basalt_variant 下拉框");
    assert.equal(tuning.reconfigDirty.value, false);

    // 模拟真实点击通用量化按钮 NVFP4 -> MXFP8
    tuning.reconfigQuant.value = "MXFP8";
    await vue.nextTick();
    assert.equal(tuning.reconfigBasaltVariant.value, "MXFP8", "双状态统一指向同一权威值");
    assert.equal(tuning.reconfigDirty.value, true);
    assert.equal(tuning.estimateRequest.value?.quantization, "MXFP8");
    assert.equal(tuning.estimateRequest.value?.basalt_variant, "MXFP8");
    assert.equal(tuning.estimateRequest.value?.kv_cache_type, "fp16");
    assert.equal(tuning.estimateRequest.value?.parallel_slots, "8");
    assert.equal(tuning.estimateRequest.value?.vision_mode, "dynamic");

    await tuning.handleSave();
    assert.equal(capturedPayloads.length, 1);
    assert.equal(capturedPayloads[0].params.basalt_variant, "MXFP8", "保存 payload 不得被旧 NVFP4 覆盖");
    assert.equal(capturedPayloads[0].params.kv_cache_type, "fp16");
    assert.equal(capturedPayloads[0].params.parallel_slots, "8");
    assert.equal(capturedPayloads[0].params.vision_mode, "dynamic");
  } finally {
    scope.stop();
  }
});

// =========================================================================
// #07：Basalt 硬件预检严格区分 SM120 与数据中心 SM100/103（B100/B200/B300/GB200/GB300/B40）
// =========================================================================

test("S94-#07：checkBasaltNodeCompatibility 拒绝 B200/B300/GB200/GB300/B100/B40、裸 Blackwell 与未知卡，仅放行 SM120", () => {
  // 四个数据中心反例 + B100/B40 + 裸 Blackwell + 空字符串 + L4
  for (const rejected of [
    "B100",
    "NVIDIA B200",
    "B200-192GB",
    "GB200",
    "NVIDIA GB200 Blackwell",
    "B300",
    "GB300",
    "B40",
    "Blackwell",
    "L4-24GB",
    ""
  ]) {
    const res = vramEstimate.checkBasaltNodeCompatibility(BASALT_RECIPE, rejected);
    assert.equal(res.compatible, false, `${rejected || "<空>"} 不得通过 Basalt SM120 校验`);
    assert.equal(res.allowForceOverride, false, `${rejected || "<空>"} 不得允许强制覆盖`);
    assert.ok(res.blockReason.length > 0);
  }

  // 显式探测计算能力优先裁决（10.0/10.3 拒绝，12.0/12.1 放行）
  assert.equal(vramEstimate.checkBasaltNodeCompatibility(BASALT_RECIPE, "NVIDIA B200", 10.0).compatible, false);
  assert.equal(vramEstimate.checkBasaltNodeCompatibility(BASALT_RECIPE, "NVIDIA B300", 10.3).compatible, false);
  assert.equal(vramEstimate.checkBasaltNodeCompatibility(BASALT_RECIPE, "Custom GPU", 12.0).compatible, true);

  // SM120 正例放行
  for (const okGpu of ["G4-Blackwell-96GB", "G4", "NVIDIA RTX PRO 6000 Blackwell Server Edition", "RTX 5090", "RTX 5080", "RTX 5070", "sm_120"]) {
    const res = vramEstimate.checkBasaltNodeCompatibility(BASALT_RECIPE, okGpu);
    assert.equal(res.compatible, true, `${okGpu} 应通过 Basalt SM120 校验`);
    assert.equal(res.allowForceOverride, true);
  }

  // nodeBudget 对 B200 同样硬锁不可强覆（即便后端误给 allow_force_override: true）
  const b200Budget = vramEstimate.nodeBudget(
    { required_vram_gb: 36 },
    "NVIDIA B200",
    "NVFP4",
    { required_vram_gb: 36, allow_force_override: true, hardware_block_reason: "" },
    BASALT_RECIPE
  );
  assert.equal(b200Budget.allowForceOverride, false);
  assert.match(b200Budget.block, /SM100\/SM103|sm_120/);
});

// =========================================================================
// #11：账号页预填抢卡来源条 + 账单导出回执实时响应录屏隐私开关
// =========================================================================

test("S94-#11：抢卡来源提示条随隐私开关实时重算掩码，且 format.ts 支持掩码「账号筛选『…』」", async () => {
  const draftState = vue.ref(null);
  const fakeDraftStore = {
    get racerDraft() {
      return draftState.value;
    },
    setRacerDraft(d) {
      draftState.value = { ...d, createdAt: Date.now() };
    },
    consumeRacerDraft() {
      const cur = draftState.value;
      draftState.value = null;
      return cur;
    }
  };
  const useRacerDraftMod = loadTs("features/racer/useRacerDraft.ts", {
    vue,
    "vue-router": {
      useRouter: () => ({ replace: async () => {} }),
      useRoute: () => ({ query: {} })
    },
    "@/shared/stores/draftStore": { useDraftStore: () => fakeDraftStore },
    "@/shared/utils/safeStorage": {
      safeLocal: { getItem: () => null, setItem: () => true }
    }
  });

  const privacyMask = vue.ref(false);
  const scope = vue.effectScope();
  try {
    // 1) 隐私关闭时从账号页写入结构化草稿
    fakeDraftStore.setRacerDraft({
      gpuTiers: ["L4-24GB"],
      accountIds: ["acc-synth-1"],
      sourceAccountId: "acc-synth-1",
      sourceAccountAlias: "SYNTHETIC-PRIVATE-ALIAS",
      sourceGpuTier: "L4-24GB"
    });
    const draft = scope.run(() => useRacerDraftMod.useRacerDraft(vue.ref(false), privacyMask));
    assert.match(draft.draftSourceBanner.value, /SYNTHETIC-PRIVATE-ALIAS/);

    // 2) 在抢卡页开启录屏隐私：旧提示条必须实时脱敏，绝不残留原别名
    privacyMask.value = true;
    await vue.nextTick();
    assert.doesNotMatch(draft.draftSourceBanner.value, /SYNTHETIC-PRIVATE-ALIAS/);
    assert.match(draft.draftSourceBanner.value, /SY\*\*\*\*S/);

    // 3) 关闭隐私再切回开启，往返一致
    privacyMask.value = false;
    await vue.nextTick();
    assert.match(draft.draftSourceBanner.value, /SYNTHETIC-PRIVATE-ALIAS/);
    privacyMask.value = true;
    await vue.nextTick();
    assert.doesNotMatch(draft.draftSourceBanner.value, /SYNTHETIC-PRIVATE-ALIAS/);
  } finally {
    scope.stop();
  }

  // 4) 评论 1：带账号筛选的账单导出回执在 safeToastText(privacy=true) 下必须掩码「账号筛选「…」」
  const toastLine = "真实云端（本地净记账，含待核对估算） · 近 30 天 · 账号筛选「SyntheticPrivateAlias」。匹配 1 条，已导出 1 条。";
  const maskedToast = formatUtil.safeToastText(toastLine, true);
  assert.doesNotMatch(maskedToast, /SyntheticPrivateAlias/);
  assert.match(maskedToast, /账号筛选「Sy\*\*\*\*s」/);
});

// =========================================================================
// #13：在线模型页搜索无匹配时不误报“当前没有运行中的在线模型”
// =========================================================================

test("S94-#13：在线模型搜索无匹配明确区分筛选空态并提供清空筛选操作，无搜索时保持全局空态", () => {
  // 存在 3 个运行中模型但搜索无匹配
  const filteredEmpty = deploymentHelpers.resolveDeploymentsEmptyState({
    statusFilter: "active",
    searchQuery: "__no_such_model_test__",
    hasRemoteNodes: false,
    runningCount: 3,
    currentTabUnfilteredCount: 3
  });
  assert.equal(filteredEmpty.isFilteredEmpty, true);
  assert.equal(filteredEmpty.title, "没有匹配的在线模型");
  assert.doesNotMatch(filteredEmpty.title, /当前没有运行中的在线模型/);
  assert.match(filteredEmpty.description, /全部 3 个运行中模型/);
  assert.equal(filteredEmpty.primaryAction, "clear-search");
  assert.equal(filteredEmpty.primaryLabel, "清空筛选条件");

  // 失败/已结束标签有搜索无匹配同样优先清空筛选
  const failedSearchEmpty = deploymentHelpers.resolveDeploymentsEmptyState({
    statusFilter: "failed",
    searchQuery: "nonexistent",
    hasRemoteNodes: false,
    runningCount: 2,
    currentTabUnfilteredCount: 1
  });
  assert.equal(failedSearchEmpty.primaryAction, "clear-search");
  assert.match(failedSearchEmpty.description, /全部 1 条记录/);

  // 无搜索且真没有运行中模型：仍显示全局空态
  const trulyEmpty = deploymentHelpers.resolveDeploymentsEmptyState({
    statusFilter: "active",
    searchQuery: "",
    hasRemoteNodes: false,
    runningCount: 0,
    currentTabUnfilteredCount: 0
  });
  assert.equal(trulyEmpty.isFilteredEmpty, false);
  assert.equal(trulyEmpty.title, "当前没有运行中的在线模型");
  assert.equal(trulyEmpty.primaryAction, "go-recipes");
});

// =========================================================================
// #14：部署级“立即试聊”持久化精确 deploymentId，刷新不丢失、停用不静默串卡
// =========================================================================

test("S94-#14：同名双量化部署直达试聊写入 deploymentId，刷新后锁定原实例且原实例下线不静默回退", async () => {
  const persistedStorage = new Map();
  const fakeSession = {
    getItem: (k) => persistedStorage.get(k) ?? null,
    setItem: (k, v) => persistedStorage.set(k, v),
    removeItem: (k) => persistedStorage.delete(k)
  };
  const sameModelDeps = [
    {
      id: "dep-q3",
      model_name: "SC117/Qwen4-35B-A3B",
      node_id: "node-l4-a",
      node_name: "L4-A",
      status: "running",
      engine_type: "llama-server",
      quant_param_key: "gguf_quant",
      params: { gguf_quant: "UD-Q3_K_XL" },
      gateway_access: { protocol: "openai-chat", api_key: "sk-dep-q3" }
    },
    {
      id: "dep-q6",
      model_name: "SC117/Qwen4-35B-A3B",
      node_id: "node-l4-b",
      node_name: "L4-B",
      status: "running",
      engine_type: "strata",
      quant_param_key: "strata_variant",
      params: { strata_variant: "UD-Q6_K" },
      gateway_access: { protocol: "openai-chat", api_key: "sk-dep-q6" }
    }
  ];

  // 1) usePlaygroundKey 接收 targetDeploymentId：刷新后无内存 draft 时仍精准选定 dep-q6 的专属密钥
  const keyScope = vue.effectScope();
  try {
    const all = vue.ref(sameModelDeps);
    const compat = vue.computed(() => all.value);
    const model = vue.computed(() => "SC117/Qwen4-35B-A3B");
    const tab = vue.ref("chat");
    const pinnedId = vue.ref("dep-q6");
    const keyApi = keyScope.run(() =>
      usePlaygroundKeyMod.usePlaygroundKey(all, compat, model, tab, pinnedId)
    );
    assert.equal(keyApi.apiKeyInput.value, "sk-dep-q6", "锁定 dep-q6 时必须匹配其专属密钥而非首个同名 dep-q3");

    // 停用 dep-q6 后不静默串用 dep-q3 密钥
    all.value = [sameModelDeps[0]];
    assert.equal(keyApi.apiKeyInput.value, "", "指定实例下线后绝不静默切换到同名其他部署密钥");
  } finally {
    keyScope.stop();
  }

  // 2) PlaygroundPage 首次直达 + 模拟刷新（URL 带 deploymentId / sessionStorage 回填）+ 原实例下线提示
  const mountPlayground = (initialQuery, initialDraft, depsListRef) => {
    const route = vue.reactive({ path: "/playground", query: { ...initialQuery } });
    let pendingDraft = initialDraft;
    const pinnedRef = vue.ref(
      fakeSession.getItem("pinned") ? JSON.parse(fakeSession.getItem("pinned")) : null
    );
    const draftStore = {
      consumePlaygroundDraft: () => {
        const cur = pendingDraft;
        pendingDraft = null;
        return cur;
      },
      setPinnedPlaygroundDeployment: (p) => {
        pinnedRef.value = p;
        if (p) fakeSession.setItem("pinned", JSON.stringify(p));
        else fakeSession.removeItem("pinned");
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
        "selectedDepInstanceLabel",
        "missingPinnedDeployment",
        "apiKeyInput",
        "clearPinnedDeployment"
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
              return { data: depsQueryData, isLoading: vue.ref(false), isFetching: vue.ref(false), isSuccess: vue.ref(true), refetch: async () => {} };
            }
            return { data: vue.ref({ items: [] }), isLoading: vue.ref(false), isFetching: vue.ref(false), isSuccess: vue.ref(true), refetch: async () => {} };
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
  let refreshedQuery = {};
  try {
    const { page, route } = s1.run(() =>
      mountPlayground(
        { tab: "chat", model: "SC117/Qwen4-35B-A3B", deploymentId: "dep-q6" },
        { model: "SC117/Qwen4-35B-A3B", modality: "chat", deploymentId: "dep-q6", apiKey: "sk-dep-q6" },
        depsRef
      )
    );
    await vue.nextTick();
    assert.equal(route.query.deploymentId, "dep-q6", "URL 必须同步持久化精确 deploymentId");
    assert.equal(page.selectedDep.value?.id, "dep-q6");
    assert.match(page.selectedDepInstanceLabel.value, /UD-Q6_K/);
    refreshedQuery = { ...route.query };
  } finally {
    s1.stop();
  }

  // 模拟整页刷新（draft 已消费清空，仅靠 URL 与非敏感持久化）
  const s2 = vue.effectScope();
  try {
    const { page } = s2.run(() => mountPlayground(refreshedQuery, null, depsRef));
    await vue.nextTick();
    assert.equal(page.selectedDeploymentId.value, "dep-q6");
    assert.equal(page.selectedDep.value?.id, "dep-q6", "刷新后仍必须精确锁定 Q6 实例");
    assert.equal(page.apiKeyInput.value, "sk-dep-q6");
    assert.equal(page.missingPinnedDeployment.value, false);

    // 停用 Q6 实例：必须明确进入 missingPinnedDeployment，绝不静默跳回 dep-q3
    depsRef.value = [sameModelDeps[0]];
    await vue.nextTick();
    assert.equal(page.missingPinnedDeployment.value, true);
    assert.equal(page.selectedDep.value, null);
  } finally {
    s2.stop();
  }
});

// =========================================================================
// #15：录屏打码开启时，部署向导同卡混部禁用原因绝不泄露未掩码节点名
// =========================================================================

test("S94-#15：DeployWizardModal 在隐私开启时对同卡混部禁用原因实时掩码节点名与别名", async () => {
  formatUtil.resetNodeLabels();
  const node = {
    id: "node-l4-secret",
    mode: "live",
    name: "SYNTHETIC-NODE-ALIAS-L4",
    gpu_type: "L4-24GB",
    source_type: "colab",
    status: "running",
    vram_total_gb: 22.49,
    account_alias: "SYNTHETIC-PRIVATE-OWNER"
  };
  const backendReason =
    "节点 SYNTHETIC-NODE-ALIAS-L4 当前正运行整卡独占 Strata 模型，禁止混部其他模型，请勾选「替换已有部署」或更换空闲显卡";

  const masked = formatUtil.maskNodeGuardReason(backendReason, true, node, [node]);
  assert.doesNotMatch(masked, /SYNTHETIC-NODE-ALIAS-L4/);
  assert.match(masked, /L4-24GB #01/);
  assert.match(masked, /整卡独占 Strata 模型，禁止混部其他模型/);

  // 即使后端字串中出现未知旧节点名，也必须被兜底替换为匿名节点名
  const unknownOldReason = "节点 LEGACY-SECRET-NODE 当前正运行整卡独占 Strata 模型，禁止混部其他模型";
  const maskedUnknown = formatUtil.maskNodeGuardReason(unknownOldReason, true, node, [node]);
  assert.doesNotMatch(maskedUnknown, /LEGACY-SECRET-NODE/);
  assert.match(maskedUnknown, /L4-24GB #01/);

  // 隐私关闭时保留原节点名
  const unmasked = formatUtil.maskNodeGuardReason(backendReason, false, node, [node]);
  assert.match(unmasked, /SYNTHETIC-NODE-ALIAS-L4/);
});

// =========================================================================
// #17：刚开卡 10 分钟、观测 4 小时前：预计可用 CU 与预计续航算术自洽
// =========================================================================

test("S94-#17：poolAccountPoints 在新开卡场景下修正旧观测窗导致的 0 小时续航矛盾，保持预计可用 CU 与续航一致", () => {
  const nowIso = "2026-12-31T12:00:00Z";
  const nowMs = Date.parse(nowIso);
  const fourHoursAgo = new Date(nowMs - 4 * 3_600_000).toISOString();
  const tenMinsAgo = new Date(nowMs - 10 * 60_000).toISOString();

  const accounts = [
    {
      id: "acc-new-card",
      alias: "新卡账号",
      status: "active",
      role: "compute",
      cu_balance: 5,
      cu_balance_observed: 5,
      cu_balance_observed_at: fourHoursAgo,
      cu_balance_reported: true,
      // 模拟旧版后端按 4h 观测窗封顶 2h 扣成 0 的矛盾续航
      current_runway_hours: 0
    }
  ];
  const nodes = [
    {
      id: "node-race-l4",
      account_id: "acc-new-card",
      mode: "live",
      source_type: "colab",
      status: "running",
      gpu_type: "L4-24GB",
      cu_per_hour: 2.73,
      estimated_runway_hours: 0,
      server_now: nowIso,
      runtime_started_at: tenMinsAgo,
      created_at: tenMinsAgo
    }
  ];

  const map = poolAccountPointsMod.poolAccountPoints(accounts, nodes, "live", nowMs, 0);
  const pts = map.get("acc-new-card");
  assert.ok(pts);
  assert.equal(pts.remaining, 5);
  assert.equal(Number(pts.estimated.toFixed(3)), 4.545, "开卡 10 分钟预计可用 CU 应为 4.545");
  assert.equal(pts.rate, 2.73);
  assert.ok(
    Math.abs((pts.runwayHours ?? 0) - 4.545 / 2.73) < 0.001,
    `预计续航必须与 4.545 / 2.73 ≈ 1.665h 自洽，实际得到 ${pts.runwayHours}`
  );
});

// =========================================================================
// #20：同一 L4 同参数在名义 24.0 GB 与实测 22.49 GB 往返下门禁口径恒定一致
// =========================================================================

test("S94-#20：resolveAuthoritativeNodeVram 统一云端 L4 有效容量为 22.49 GB，消除 24.0↔22.49 绿灯翻红灯", () => {
  const nominalL4 = { gpu_type: "L4-24GB", source_type: "colab", vram_total_gb: 24.0 };
  const observedL4 = { gpu_type: "L4-24GB", source_type: "colab", vram_total_gb: 22.49 };

  // 1) 未实测名义 24.0 GB：收敛至保守有效容量 22.49 GB 且标注 observed=false（待实测确认）
  const rNominal = vramEstimate.resolveAuthoritativeNodeVram(nominalL4, { total_vram_gb: 24.0 });
  assert.equal(rNominal.effectiveVramGb, 22.49);
  assert.equal(rNominal.observed, false);

  // 2) 实测 22.49 GB：同样为 22.49 GB 且 observed=true
  const rObserved = vramEstimate.resolveAuthoritativeNodeVram(observedL4, { total_vram_gb: 22.49 });
  assert.equal(rObserved.effectiveVramGb, 22.49);
  assert.equal(rObserved.observed, true);

  // 3) 同一 20.78 GiB 需求：无论节点处于名义 24.0 还是实测 22.49，安全红线恒为 20.69 GB，始终拦截不翻车
  const gNominal = vramEstimate.evaluateVramGuard({ totalVramGb: rNominal.effectiveVramGb, requiredVramGb: 20.78 });
  const gObserved = vramEstimate.evaluateVramGuard({ totalVramGb: rObserved.effectiveVramGb, requiredVramGb: 20.78 });
  assert.equal(gNominal.ok, false);
  assert.equal(gObserved.ok, false);
  assert.equal(Number(gNominal.effectiveLimitGb.toFixed(2)), 20.69);
  assert.equal(Number(gObserved.effectiveLimitGb.toFixed(2)), 20.69);

  // 4) 优先消费后端新增 effective_vram_gb 与 vram_measured，且实测值更低时取更保守值
  const rBackendEffective = vramEstimate.resolveAuthoritativeNodeVram(nominalL4, {
    total_vram_gb: 22.49,
    effective_vram_gb: 22.49,
    nominal_vram_gb: 24.0,
    vram_measured: false
  });
  assert.equal(rBackendEffective.effectiveVramGb, 22.49);
  assert.equal(rBackendEffective.observed, false, "后端返回 vram_measured=false 时前端须保留待实测确认标记");
  const rLowerObserved = vramEstimate.resolveAuthoritativeNodeVram(
    { gpu_type: "L4-24GB", source_type: "colab", vram_total_gb: 21.8 },
    { total_vram_gb: 21.8, effective_vram_gb: 22.49, vram_measured: true }
  );
  assert.equal(rLowerObserved.effectiveVramGb, 21.8);
  assert.equal(rLowerObserved.observed, true);
});

// =========================================================================
// #22：账本今日已耗算力区分本地停机暂估与官方已确认，绝不把估算标成“真实云端实扣”
// =========================================================================

test("S94-#22：resolveLedgerTodaySummaryMeta 正确识别官方确认/停机估算/仿真模式与拆解展示", () => {
  // 1) 当天仅有 1 CU 停机估算（无官方确认）
  const estOnly = ledgerRecordsMod.resolveLedgerTodaySummaryMeta(
    {
      today_consumed_cu: 1,
      today_official_consumed_cu: 0,
      today_estimated_consumed_cu: 1,
      today_includes_estimate: true
    },
    "live"
  );
  assert.equal(estOnly.includesEstimate, true);
  assert.match(estOnly.caption, /本地净记账（含待官方核对的停机估算）/);
  assert.doesNotMatch(estOnly.caption, /真实云端实扣/);
  assert.match(estOnly.breakdownText, /官方已确认 0\.00 · 停机暂估 1\.00/);

  // 2) 当天混合官方 2.5 CU + 停机暂估 0.5 CU
  const mixed = ledgerRecordsMod.resolveLedgerTodaySummaryMeta(
    {
      today_consumed_cu: 3,
      today_official_consumed_cu: 2.5,
      today_estimated_consumed_cu: 0.5,
      today_includes_estimate: true
    },
    "live"
  );
  assert.match(mixed.breakdownText, /官方已确认 2\.50 · 停机暂估 0\.50/);

  // 3) 纯官方确认（today_includes_estimate=false 且暂估为 0）
  const officialOnly = ledgerRecordsMod.resolveLedgerTodaySummaryMeta(
    {
      today_consumed_cu: 4.2,
      today_official_consumed_cu: 4.2,
      today_estimated_consumed_cu: 0,
      today_includes_estimate: false
    },
    "live"
  );
  assert.equal(officialOnly.includesEstimate, false);
  assert.match(officialOnly.caption, /官方已确认/);

  // 4) 仿真演练模式保持独立语义
  const sim = ledgerRecordsMod.resolveLedgerTodaySummaryMeta({ today_consumed_cu: 9 }, "simulation");
  assert.equal(sim.caption, "仿真演练 · 按 UTC 统计");

  // 5) LedgerPage.vue 源码不得再出现将 live 固定写死为“真实云端实扣”
  const ledgerSrc = readSrc("features/ledger/LedgerPage.vue");
  assert.doesNotMatch(ledgerSrc, /'真实云端实扣'/);
  assert.match(ledgerSrc, /todaySummaryMeta\.caption/);
  assert.match(ledgerSrc, /todaySummaryMeta\.breakdownText/);
});

// =========================================================================
// #23：对话试聊 max_tokens 校验与输入框范围严格统一，拒绝超上限与小数
// =========================================================================

test("S94-#23：validateMaxTokensInput 拒绝 131073/0/-1/1.5/1.0/NaN，放行空值与 1..131072 正整数", () => {
  assert.deepEqual(chatReply.validateMaxTokensInput(""), { ok: true, value: undefined });
  assert.deepEqual(chatReply.validateMaxTokensInput(null), { ok: true, value: undefined });
  assert.deepEqual(chatReply.validateMaxTokensInput("1"), { ok: true, value: 1 });
  assert.deepEqual(chatReply.validateMaxTokensInput("131072"), { ok: true, value: 131072 });
  assert.deepEqual(chatReply.validateMaxTokensInput(4096), { ok: true, value: 4096 });

  for (const bad of ["131073", 131073, "0", 0, "-5", "1.5", 1.5, "2.0", "1e4", "NaN", "Infinity"]) {
    const res = chatReply.validateMaxTokensInput(bad);
    assert.equal(res.ok, false, `非法最大输出词元 ${String(bad)} 必须被拒绝`);
    assert.ok(res.error.length > 0);
  }

  // ChatSamplingPanel.vue 显式声明 step="1" 及统一常量上下限
  const samplingSrc = readSrc("features/playground/ChatSamplingPanel.vue");
  assert.match(samplingSrc, /step="1"/);
  assert.match(samplingSrc, /CHAT_MAX_TOKENS_MAX/);
  assert.match(samplingSrc, /maxTokensError/);
});

// =========================================================================
// #24：模型配方广场严格区分就绪可体验与启动中/加载中
// =========================================================================

test("S94-#24：配方广场仅把已就绪实例标为「运行中 · 去体验」，加载中显示「启动中 / 加载中 · 查看进度」", async () => {
  const deps = [
    { id: "dep-loading", status: "loading", ready_at: "", mode: "live" },
    { id: "dep-starting", status: "starting", ready_at: "", mode: "live" },
    { id: "dep-running-no-ready", status: "running", ready_at: "", mode: "live" },
    { id: "dep-ready", status: "ready", ready_at: "2026-12-31T10:00:00Z", mode: "live" },
    { id: "dep-running-ready", status: "running", ready_at: "2026-12-31T10:05:00Z", mode: "live" },
    { id: "dep-failed", status: "failed", ready_at: "", mode: "live" },
    { id: "dep-stopped", status: "stopped", ready_at: "2026-12-31T09:00:00Z", mode: "live" }
  ];
  const parted = vramEstimate.partitionRecipeDeployments(deps);
  assert.deepEqual(parted.ready.map((d) => d.id), ["dep-ready", "dep-running-ready"]);
  assert.deepEqual(parted.starting.map((d) => d.id), ["dep-loading", "dep-starting", "dep-running-no-ready"]);

  // 真实渲染 RecipeCard：仅 startingCount=1、runningCount=0 时只显示「启动中 / 加载中 · 查看进度」，绝不误导「去体验」
  const renderCard = async (runningCount, startingCount) => {
    const scope = vue.effectScope();
    try {
      const cardProps = vue.reactive({
        recipe: STRATA_RECIPE,
        categoryLabel: "对话模型",
        fitLevel: "safe",
        fitTone: "success",
        fitLabel: "可运行",
        referenceVramGb: 22.49,
        runningCount,
        startingCount
      });
      const setup = scope.run(() =>
        loadSfcSetup(
          "features/recipes/RecipeCard.vue",
          ["titleParts", "displaySceneChips", "displayCategoryLabel", "isAsrRecipe", "isBasalt", "isStrata", "isUd35", "showRamTriple", "ramBounds", "compactQuantTag", "l4Meta", "guideTierMeta", "guideTier", "guideBadge", "commercialMeta", "guideSpeedMeta", "guideWhyChoose", "guideAvoidWhen", "hasGuideSummary", "isL4LargeGpuOnly", "vramPercent", "vramBarClass"],
          {
            vue,
            "@/shared/utils/safeUrl": { safeHref: (u) => u },
            "./vramEstimate": vramEstimate,
            "./recipeGuide": recipeGuideMod
          },
          { defineProps: () => cardProps, defineEmits: () => () => {} }
        )
      );
      return await renderSfcWithSetup(
        "features/recipes/RecipeCard.vue",
        {
          ...setup,
          emit: () => {},
          safeHref: (u) => u,
          defaultVramGb: vramEstimate.defaultVramGb,
          ...iconProxy
        },
        cardProps,
        {
          ModelMark: passthroughComponent("ModelMark"),
          StatusBadge: passthroughComponent("StatusBadge"),
          ArrowRight: iconStub,
          Check: iconStub,
          Copy: iconStub,
          Cpu: iconStub,
          Download: iconStub,
          Edit3: iconStub,
          ExternalLink: iconStub,
          Rocket: iconStub,
          Scale: iconStub,
          SlidersHorizontal: iconStub,
          Sparkles: iconStub,
          Star: iconStub,
          Trash2: iconStub
        }
      );
    } finally {
      scope.stop();
    }
  };

  const startingOnlyHtml = await renderCard(0, 1);
  assert.match(startingOnlyHtml, /启动中 \/ 加载中 · 查看进度/);
  assert.doesNotMatch(startingOnlyHtml, /运行中.*去体验/);

  const readyHtml = await renderCard(1, 0);
  assert.match(readyHtml, /运行中 · 去体验/);
  assert.doesNotMatch(readyHtml, /启动中 \/ 加载中 · 查看进度/);

  const mixedHtml = await renderCard(1, 2);
  assert.match(mixedHtml, /运行中 · 去体验/);
  assert.match(mixedHtml, /另有 2 个启动中/);
});

// =========================================================================
// #29：原 0CU T4 经官方校准变为正费率后不再显示“免费 T4（零计算单元）”
// =========================================================================

test("S94-#29：isFreeZeroCuT4Node 仅在 zero_cu_t4 且费率 <= 0 时判为免费，0 -> 1.5 -> 0 全流程与文案自洽", () => {
  // 1) 官方校准费率 0 -> 1.5 -> 0
  const nodeAt0 = { source_type: "colab", gpu_type: "T4-16GB", zero_cu_t4: true, cu_per_hour: 0 };
  const nodeAt15 = { source_type: "colab", gpu_type: "T4-16GB", zero_cu_t4: true, cu_per_hour: 1.5 };
  const nodeUnknownRate = { source_type: "colab", gpu_type: "T4-16GB", zero_cu_t4: true, cu_per_hour: undefined };
  const paidT4 = { source_type: "colab", gpu_type: "T4-16GB", zero_cu_t4: false, cu_per_hour: 1.5 };

  assert.equal(nodeReleaseMod.isFreeZeroCuT4Node(nodeAt0), true);
  assert.equal(nodeReleaseMod.isFreeZeroCuT4Node(nodeAt15), false, "费率已校准为 1.5 CU/h 时绝不可再判为免费 0CU T4");
  assert.equal(nodeReleaseMod.isFreeZeroCuT4Node(nodeUnknownRate), false, "费率未知时不可擅自判为免费");
  assert.equal(nodeReleaseMod.isFreeZeroCuT4Node(paidT4), false);

  // 2) nodeBillingHint 与正费率一致，不输出“免费 T4”
  assert.match(nodeSource.nodeBillingHint(nodeAt0), /免费 T4/);
  assert.match(nodeSource.nodeBillingHint(nodeAt15), /1\.50 计算单元\/时/);
  assert.doesNotMatch(nodeSource.nodeBillingHint(nodeAt15), /免费 T4/);

  // 3) cloudNodeExpiryAt：原 0CU T4 即使转正费率也不擅自承诺付费 24 小时保障
  const nowMs = Date.parse("2026-12-31T12:00:00Z");
  assert.equal(
    nodeReleaseMod.cloudNodeExpiryAt(
      { ...nodeAt15, id: "node-race-t4", status: "running", mode: "live", created_at: "2026-12-31T11:00:00Z" },
      nowMs
    ),
    null
  );

  // 4) poolAccountPoints：校准为 1.5 CU/h 后必须正常计入账号合计费率与预计消耗
  const oneHourAgo = new Date(nowMs - 3_600_000).toISOString();
  const pointsMap = poolAccountPointsMod.poolAccountPoints(
    [
      {
        id: "acc-t4",
        alias: "校准测试号",
        status: "active",
        role: "compute",
        cu_balance: 10,
        cu_balance_observed: 10,
        cu_balance_observed_at: oneHourAgo,
        cu_balance_reported: true
      }
    ],
    [
      {
        id: "node-race-t4",
        account_id: "acc-t4",
        mode: "live",
        source_type: "colab",
        status: "running",
        gpu_type: "T4-16GB",
        zero_cu_t4: true,
        cu_per_hour: 1.5,
        server_now: new Date(nowMs).toISOString(),
        runtime_started_at: oneHourAgo,
        created_at: oneHourAgo
      }
    ],
    "live",
    nowMs,
    0
  );
  const t4Pts = pointsMap.get("acc-t4");
  assert.equal(t4Pts?.rate, 1.5, "校准为 1.5 CU/h 后账号燃速必须计入 1.5");
  assert.equal(Number(t4Pts?.estimated?.toFixed(2)), 8.5, "运行 1 小时后预计余额应扣减 1.5 CU");
});
