// S88 L4 生图加速体验、量化路线联动、防黑图/防崩图护栏与全站配方同步专项测试（已随 S92 升级至 141 款）
import test from "node:test";
import assert from "node:assert/strict";
import * as vue from "vue";
import * as formatUtil from "../src/shared/utils/format.ts";
import * as vramEstimate from "../src/features/recipes/vramEstimate.ts";
import * as nodeSource from "../src/features/recipes/nodeSource.ts";
import {
  iconProxy,
  loadSfcSetup,
  passthroughComponent,
  readSrc,
  renderSfcWithSetup
} from "./s54-setup.js";

// =========================================================================
// 1. describeImageAcceleration 量化路线、Qwen 防黑图、T4 跳过、TeaCache 与预热提示
// =========================================================================

test("S88-01：describeImageAcceleration 精准映射全部生图量化路线、防黑图/T4/低步数蒸馏护栏与编译预热提示", () => {
  // 非生图引擎必须返回 null，绝不误触发
  assert.equal(
    vramEstimate.describeImageAcceleration({ workflow_json: { engine: "vllm" } }, {}, "L4-24GB"),
    null
  );
  assert.equal(
    vramEstimate.describeImageAcceleration({ workflow_json: { engine: "strata" } }, {}, "L4-24GB"),
    null
  );

  // 全量化/引擎路线中文短标逐一校验
  const routeCases = [
    ["comfy_int8_w4a8", "ComfyUI INT8+W4A8 直驻"],
    ["int8_convrot", "INT8-ConvRot 核"],
    ["w4a8_int8", "W4A8+INT8 精简核"],
    ["fp8", "FP8 低精度"],
    ["fp8_mixed", "FP8 低精度"],
    ["Q4_K_M_4step", "GGUF Q4 + 4步闪电"],
    ["int8_dmd_8step", "INT8 + 8步 DMD 极速"],
    ["bf16", "原版 BF16"]
  ];
  for (const [quantTag, expectedLabel] of routeCases) {
    const summary = vramEstimate.describeImageAcceleration(
      {
        id: "model-test-image",
        default_quant: quantTag,
        workflow_json: { engine: "diffusers-image", quant_tag: quantTag, steps: 16 }
      },
      { quant_tag: quantTag },
      "L4-24GB"
    );
    assert.ok(summary, `生图量化路线 ${quantTag} 必须返回加速摘要`);
    assert.equal(summary.routeLabel, expectedLabel, `量化路线 ${quantTag} 应映射为「${expectedLabel}」`);
    assert.ok(
      summary.badges.some((b) => b.label === expectedLabel),
      `徽章列表应包含量化路线「${expectedLabel}」`
    );
  }

  // Qwen-Image 防黑图护栏：未强开（off 或普通 on）时显示「Qwen 防黑图已默认关闭」保护徽章
  const qwenSafe = vramEstimate.describeImageAcceleration(
    {
      id: "model-qwen-image-21-turbo",
      model_repo: "Comfy-Org/Qwen-Image-2.1",
      default_quant: "comfy_int8_w4a8",
      workflow_json: {
        engine: "diffusers-image",
        quant_tag: "comfy_int8_w4a8",
        steps: 8,
        sage_attention: "off",
        teacache: "off",
        vae_tiling: "on",
        encoder_offload: "off",
        torch_compile: "off"
      }
    },
    { quant_tag: "comfy_int8_w4a8", sage_attention: "off", teacache: "off", vae_tiling: "on", encoder_offload: "off" },
    "L4-24GB"
  );
  assert.ok(qwenSafe);
  assert.ok(qwenSafe.badges.some((b) => b.label.includes("Qwen 防黑图已默认关闭")), "Qwen-Image 必须展示防黑图默认关闭徽章");
  assert.ok(qwenSafe.warnings.some((w) => /Qwen-Image.*黑图/.test(w)), "Qwen-Image 必须展示中文防黑图警示");
  assert.ok(qwenSafe.badges.some((b) => b.label.includes("低步数蒸馏禁用防崩图")), "8 步蒸馏模型必须展示低步数蒸馏禁用 TeaCache 徽章");
  assert.ok(qwenSafe.badges.some((b) => b.label.includes("VAE 分块")), "应展示 VAE 分块状态");
  assert.ok(qwenSafe.badges.some((b) => b.label.includes("编码器全常驻")), "encoder_offload=off 应展示全常驻状态");

  // Qwen-Image 强制开启 SageAttention 时给出高风险警示
  const qwenForce = vramEstimate.describeImageAcceleration(
    {
      id: "model-qwen-image-2512-l4-gguf",
      model_repo: "unsloth/Qwen-Image-2512-GGUF",
      workflow_json: { engine: "diffusers-image", steps: 4, sage_attention: "off" }
    },
    { quant_tag: "Q4_K_M_4step", sage_attention: "force", teacache: "on" },
    "L4-24GB"
  );
  assert.ok(qwenForce.badges.some((b) => b.label.includes("黑图风险")));
  assert.ok(qwenForce.warnings.some((w) => /TeaCache|崩图/.test(w)), "低步数强选 TeaCache 应触发防崩图警示");

  // Z-Image 原版防黑图保护徽章（sage_attention=off 展示保护徽章并保留快速 FP8 矩阵乘；force 给风险警示；Z-Image-Turbo 正常开启不误拦）
  const zBaseSafe = vramEstimate.describeImageAcceleration(
    {
      id: "model-z-image-base",
      model_repo: "Comfy-Org/Z-Image",
      default_quant: "int8_convrot",
      workflow_json: {
        engine: "diffusers-image",
        pipeline_kind: "comfy_z_image",
        quant_tag: "int8_convrot",
        steps: 25,
        sage_attention: "off",
        fast_fp8_matmul: "on",
        encoder_offload: "off"
      }
    },
    { quant_tag: "int8_convrot", sage_attention: "off", fast_fp8_matmul: "on", encoder_offload: "off" },
    "L4-24GB"
  );
  assert.ok(zBaseSafe);
  assert.ok(
    zBaseSafe.badges.some((b) => b.label.includes("Z-Image 原版防黑图已默认关闭")),
    "model-z-image-base 在 sage_attention=off 时必须显示防黑图默认关闭保护徽章"
  );
  assert.ok(zBaseSafe.badges.some((b) => b.label.includes("快速 FP8 矩阵乘")), "Z-Image 原版应保留快速 FP8 矩阵乘徽章");
  assert.ok(zBaseSafe.warnings.some((w) => /Z-Image 原版.*黑图/.test(w)), "Z-Image 原版必须输出防黑图中文说明");

  const zBaseForce = vramEstimate.describeImageAcceleration(
    {
      id: "model-z-image-base",
      model_repo: "Comfy-Org/Z-Image",
      workflow_json: { engine: "diffusers-image", pipeline_kind: "comfy_z_image", steps: 25, sage_attention: "off" }
    },
    { quant_tag: "int8_convrot", sage_attention: "force" },
    "L4-24GB"
  );
  assert.ok(zBaseForce.badges.some((b) => b.label.includes("黑图风险")), "Z-Image 原版强制开启 SageAttention 应给高风险徽章");

  const zTurboOn = vramEstimate.describeImageAcceleration(
    {
      id: "model-z-image-turbo",
      model_repo: "Comfy-Org/Z-Image-Turbo",
      workflow_json: { engine: "diffusers-image", pipeline_kind: "comfy_z_image_turbo", steps: 8, sage_attention: "on", fast_fp8_matmul: "on" }
    },
    { quant_tag: "int8_convrot", sage_attention: "on", fast_fp8_matmul: "on" },
    "L4-24GB"
  );
  assert.ok(zTurboOn.badges.some((b) => b.label.includes("SageAttention 加速已开启")), "Z-Image-Turbo 绝不可被 Z-Image 原版防黑图护栏误拦");

  // T4 显卡（SM75）：提示 SM75 自动跳过 SageAttention，选 fp8 时同时给出算力警示
  const t4Summary = vramEstimate.describeImageAcceleration(
    {
      id: "model-flux2-klein-4b",
      model_repo: "black-forest-labs/FLUX.2-klein-4B",
      workflow_json: { engine: "diffusers-image", steps: 4, sage_attention: "auto", quant_tag: "fp8" }
    },
    { quant_tag: "fp8", sage_attention: "auto" },
    "T4-16GB"
  );
  assert.ok(t4Summary.badges.some((b) => /SM75.*自动跳过/.test(b.label)), "T4 卡必须提示 SM75 自动跳过 SageAttention");
  assert.ok(t4Summary.warnings.some((w) => /T4.*SM75|低于 SM80/.test(w)), "T4 卡必须包含中文 SM75 自动跳过警示");
  assert.ok(t4Summary.warnings.some((w) => /不支持 FP8/.test(w)), "T4 选 FP8 应给出低于 SM80 不支持警示");

  // 20+ 步非蒸馏模型 + 开启 torch_compile：展示可选缓存提速、编码器分时卸载与首次预热提示
  const nonDistilled = vramEstimate.describeImageAcceleration(
    {
      id: "model-ernie-image",
      model_repo: "baidu/ERNIE-Image",
      workflow_json: {
        engine: "diffusers-image",
        steps: 28,
        sage_attention: "on",
        teacache: "off",
        vae_tiling: "on",
        encoder_offload: "on",
        torch_compile: "on"
      }
    },
    { quant_tag: "fp8", sage_attention: "on", teacache: "off", vae_tiling: "on", encoder_offload: "on", torch_compile: "on" },
    "L4-24GB"
  );
  assert.ok(nonDistilled.badges.some((b) => b.label.includes("TeaCache 可选缓存提速")), "20+ 步非蒸馏应提示 TeaCache 可选缓存提速");
  assert.ok(nonDistilled.badges.some((b) => b.label.includes("编码器分时卸载")), "应展示编码器分时卸载徽章");
  assert.ok(nonDistilled.badges.some((b) => b.label.includes("首次预热")), "开启 torch_compile 应展示首次预热徽章");
  assert.ok(nonDistilled.tips.some((t) => /首次.*预热/.test(t)), "开启 torch_compile 必须输出首次预热耗时中文提示");
});

// =========================================================================
// 2. 生图中文枚举标签覆盖 + 通用非 Blackwell NVFP4 兜底拦截文案（禁误含 Qwen4）
// =========================================================================

test("S88-02：生图高级选项全量中文化不裸露英文键，非 Blackwell NVFP4 报错不再误含 Qwen4 字样", () => {
  const enumPairs = [
    ["quant_tag", "comfy_int8_w4a8"],
    ["quant_tag", "int8_convrot"],
    ["quant_tag", "w4a8_int8"],
    ["quant_tag", "fp8_mixed"],
    ["quant_tag", "Q4_K_M_4step"],
    ["quant_tag", "int8_dmd_8step"],
    ["sage_attention", "off"],
    ["sage_attention", "on"],
    ["sage_attention", "auto"],
    ["sage_attention", "force"],
    ["fast_fp8_matmul", "on"],
    ["fast_fp8_matmul", "off"],
    ["torch_compile", "on"],
    ["torch_compile", "off"],
    ["teacache", "on"],
    ["teacache", "off"],
    ["vae_tiling", "on"],
    ["vae_tiling", "off"],
    ["encoder_offload", "on"],
    ["encoder_offload", "off"],
    ["prompt_upsampler", "w4a8_required"],
    ["prompt_upsampler", "auto"],
    ["guidance_scale", "0.0"],
    ["guidance_scale", "1.0"],
    ["guidance_scale", "4.0"]
  ];
  for (const [key, opt] of enumPairs) {
    const label = vramEstimate.formatAdvancedOptionLabel(key, opt);
    assert.notEqual(label, opt, `${key}=${opt} 不得裸露原始英文键值`);
    assert.match(label, /[\u4e00-\u9fa5]/, `${key}=${opt} 必须返回简体中文可读标签，实际：${label}`);
  }

  // 非 Blackwell 显卡（L4 / A100 / T4）跑 NVFP4 生图或通用模型，绝不能误显「Qwen4」字样
  for (const gpu of ["L4-24GB", "A100-40GB", "T4-16GB"]) {
    const budget = vramEstimate.nodeBudget(
      {
        required_vram_gb: 15,
        input: { quantization: "nvfp4", model_id: "black-forest-labs/flux-3-image-klein-comfy" },
        tiers: []
      },
      gpu,
      "nvfp4"
    );
    assert.equal(
      budget.block,
      "当前显卡非 Blackwell 架构，严禁使用 NVFP4 精度，请切换 INT8-ConvRot / FP8 / GGUF 档位",
      `${gpu} 非 Blackwell 兜底拦截文案必须准确`
    );
    assert.doesNotMatch(budget.block, /Qwen4/i, `${gpu} 通用 NVFP4 拦截不得再误含 Qwen4 字样`);
    assert.equal(budget.allowForceOverride, false, "硬件架构拦截严禁允许强覆");
  }
});

// =========================================================================
// 3. DeployWizardModal.vue 生图加速卡片源码接线、仅渲染声明项与 quant_tag 联动实测
// =========================================================================

test("S88-03：DeployWizardModal 接线 L4 生图加速引擎卡片，切 quant_tag 立即重算显存并联动步数建议", async () => {
  const wizardSrc = readSrc("features/recipes/DeployWizardModal.vue");
  assert.match(wizardSrc, /describeImageAcceleration/, "DeployWizardModal 必须引入并调用 describeImageAcceleration");
  assert.match(wizardSrc, /isDiffusersImageRecipe/, "DeployWizardModal 必须引入并调用 isDiffusersImageRecipe");
  assert.match(wizardSrc, /data-testid="image-accel-section"/, "必须渲染专属生图加速卡片标记");
  assert.match(wizardSrc, /L4 生图加速引擎/, "必须展示「L4 生图加速引擎」中文标题");
  assert.match(wizardSrc, /formatAdvancedOptionLabel/, "生图加速选项必须使用中文枚举格式化");

  const zImageRecipe = {
    id: "model-z-image-turbo",
    name: "Z-Image-Turbo（Apache-2.0 极速写实）",
    category: "image",
    default_gpu: "L4-24GB",
    default_quant: "int8_convrot",
    estimated_vram_gb: 14.0,
    estimated_disk_gb: 14,
    model_repo: "Comfy-Org/Z-Image-Turbo",
    workflow_json: {
      engine: "diffusers-image",
      pipeline_kind: "comfy_z_image_turbo",
      quant_tag: "int8_convrot",
      steps: 8,
      sage_attention: "on",
      teacache: "off",
      torch_compile: "off",
      vae_tiling: "on",
      encoder_offload: "off"
    },
    extracted_params: [
      { key: "model_id", label: "开源模型仓库标识", type: "string", default: "Comfy-Org/Z-Image-Turbo" },
      { key: "quant_tag", label: "量化路线", type: "string", default: "int8_convrot", options: ["int8_convrot", "fp8", "bf16"] },
      { key: "steps", label: "采样步数", type: "number", default: 8 },
      { key: "sage_attention", label: "注意力加速", type: "string", default: "on", options: ["on", "off"] },
      { key: "torch_compile", label: "计算图编译", type: "string", default: "off", options: ["off", "on"] },
      { key: "teacache", label: "步间缓存", type: "string", default: "off", options: ["off", "on"] }
    ]
  };

  const qwen2512Recipe = {
    id: "model-qwen-image-2512-l4-gguf",
    name: "Qwen-Image 2512 L4 极速档",
    category: "image",
    default_gpu: "L4-24GB",
    default_quant: "Q4_K_M_4step",
    estimated_vram_gb: 18.5,
    estimated_disk_gb: 34,
    model_repo: "unsloth/Qwen-Image-2512-GGUF",
    workflow_json: {
      engine: "diffusers-image",
      quant_tag: "Q4_K_M_4step",
      steps: 4,
      sage_attention: "off",
      teacache: "off",
      vae_tiling: "on",
      encoder_offload: "on"
    },
    extracted_params: [
      { key: "quant_tag", label: "量化路线", type: "string", default: "Q4_K_M_4step", options: ["Q4_K_M_4step", "Q4_K_M_8step"] },
      { key: "steps", label: "采样步数", type: "number", default: 4 },
      { key: "sage_attention", label: "注意力加速", type: "string", default: "off", options: ["off", "force"] }
    ]
  };

  const mossRecipe = {
    id: "model-moss-image-kromoss",
    name: "MOSS-Image Kromoss（Apache-2.0 8步 DMD）",
    category: "image",
    default_gpu: "L4-24GB",
    default_quant: "int8_dmd_8step",
    estimated_vram_gb: 15.5,
    estimated_disk_gb: 16,
    model_repo: "Comfy-Org/MOSS-Image",
    workflow_json: {
      engine: "diffusers-image",
      quant_tag: "int8_dmd_8step",
      steps: 8,
      sage_attention: "on",
      teacache: "off",
      encoder_offload: "off"
    },
    extracted_params: [
      { key: "quant_tag", label: "量化路线", type: "string", default: "int8_dmd_8step", options: ["int8_dmd_8step", "int8_sft_25step"] },
      { key: "steps", label: "采样步数", type: "number", default: 8 },
      { key: "teacache", label: "步间缓存", type: "string", default: "off", options: ["off", "on"] }
    ]
  };

  const observedRequests = [];
  const estimateRef = vue.ref({
    estimate_basis: "recipe_baseline",
    required_vram_gb: 14.0,
    estimated_disk_gb: 14.0,
    tiers: [{ gpu_type: "L4-24GB", vram_gb: 24, usable_vram_gb: 22.49, headroom_gb: 8.49, status: "safe", reason: "就绪" }],
    node_capacities: [
      { node_id: "node-l4", total_vram_gb: 22.49, occupied_vram_gb: 0, required_vram_gb: 14.0, active_deployments: 0, allow_force_override: true }
    ]
  });

  const props = vue.reactive({
    open: true,
    recipe: zImageRecipe,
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
          "ui", "isStrata", "isDiffusersImage", "strataConfigParams", "imageAccelParams", "imageAccelSummary",
          "showTopQuantParam", "imageParamLabel", "applyRecommendedImageSteps",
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
          "../playground/audioCapabilities": { playgroundModality: () => "image", toCompatibleDraftModality: (v) => v },
          "./useVramMatrix": {
            useVramMatrix: (reqRef) => {
              vue.watch(
                reqRef,
                (val) => {
                  if (val) observedRequests.push({ ...val });
                },
                { immediate: true, flush: "sync" }
              );
              return {
                result: estimateRef,
                updatedAt: vue.ref(100),
                requestedAt: vue.ref(90),
                loading: vue.ref(false),
                error: vue.ref(""),
                retry() {}
              };
            },
            describeEstimate: () => "按配方基线估算"
          },
          "./vramEstimate": vramEstimate,
          "./nodeSource": nodeSource
        },
        { withDefaults: (d) => d, defineProps: () => props, defineEmits: () => () => {} }
      )
    );

    // 1. Z-Image-Turbo：仅渲染配方实际声明的核心加速字段（不含未声明的 vae_tiling/encoder_offload），且已从高级区提升
    assert.equal(wizard.isDiffusersImage.value, true);
    assert.equal(wizard.showTopQuantParam.value, false, "生图 quant_tag 应聚合在生图加速卡片内，不重复渲染");
    const accelKeys = [...wizard.imageAccelParams.value.map((p) => p.key)];
    assert.deepEqual(accelKeys, ["quant_tag", "sage_attention", "teacache", "torch_compile"]);
    const hiddenKeys = wizard.otherParams.value.map((p) => p.key);
    for (const k of accelKeys) {
      assert.equal(hiddenKeys.includes(k), false, `核心加速字段 ${k} 不得重复藏在折叠高级区`);
    }
    assert.equal(wizard.estimateRequest.value.quantization, "int8_convrot");
    assert.equal(wizard.imageAccelSummary.value.routeLabel, "INT8-ConvRot 核");
    assert.equal(wizard.formParams.steps, 8);

    // 2. 切换 Z-Image-Turbo quant_tag: int8_convrot -> bf16，立即触发估算重算并联动 8 步 -> 9 步
    const beforeCount = observedRequests.length;
    wizard.formParams.quant_tag = "bf16";
    await vue.nextTick();
    assert.ok(observedRequests.length > beforeCount, "切换 quant_tag 必须立即触发矩阵/显存估算重算");
    assert.equal(observedRequests.at(-1).quantization, "bf16");
    assert.equal(wizard.formParams.steps, 9, "Z-Image-Turbo 切换 bf16 应自动联动为 9 步");
    assert.equal(wizard.imageAccelSummary.value.routeLabel, "原版 BF16");
    assert.match(wizard.imageAccelSummary.value.stepHint, /9 步/);

    // 3. 真实渲染 HTML 验证卡片与中文标签可见
    const html = await renderSfcWithSetup(
      "features/recipes/DeployWizardModal.vue",
      {
        ...wizard,
        props,
        open: props.open,
        recipe: props.recipe,
        ...vramEstimate,
        ...nodeSource,
        ...formatUtil,
        describeEstimate: () => "按配方基线估算",
        safeHref: (u) => u || "",
        emit: () => {},
        router: { push() {} }
      },
      {
        ModalDialog: passthroughComponent("ModalDialog"),
        DeploySuccessView: passthroughComponent("DeploySuccessView"),
        FixedKeySwitch: passthroughComponent("FixedKeySwitch"),
        RouterLink: passthroughComponent("RouterLink"),
        ...iconProxy
      }
    );
    assert.match(html, /data-testid="image-accel-section"/);
    assert.match(html, /L4 生图加速引擎/);
    assert.match(html, /原版 BF16/);
    assert.match(html, /低步数蒸馏禁用防崩图/);

    // 4. 切至 Qwen-Image-2512 L4 GGUF：4步闪电 <-> 8步闪电联动 + 防黑图护栏
    props.recipe = qwen2512Recipe;
    await vue.nextTick();
    assert.equal(wizard.formParams.quant_tag, "Q4_K_M_4step");
    assert.equal(wizard.formParams.steps, 4);
    assert.ok(wizard.imageAccelSummary.value.badges.some((b) => b.label.includes("Qwen 防黑图已默认关闭")));
    wizard.formParams.quant_tag = "Q4_K_M_8step";
    await vue.nextTick();
    assert.equal(wizard.estimateRequest.value.quantization, "Q4_K_M_8step");
    assert.equal(wizard.formParams.steps, 8, "Qwen-Image-2512 切换 Q4_K_M_8step 应联动为 8 步");
    assert.match(wizard.imageAccelSummary.value.stepHint, /8 步/);

    // 5. 切至 MOSS-Image Kromoss：8步 DMD <-> 25步 SFT 联动，且 TeaCache 护栏同步切为可选缓存提速
    props.recipe = mossRecipe;
    await vue.nextTick();
    assert.equal(wizard.formParams.steps, 8);
    assert.ok(wizard.imageAccelSummary.value.badges.some((b) => b.label.includes("低步数蒸馏禁用防崩图")));
    wizard.formParams.quant_tag = "int8_sft_25step";
    await vue.nextTick();
    assert.equal(wizard.estimateRequest.value.quantization, "int8_sft_25step");
    assert.equal(wizard.formParams.steps, 25, "MOSS 切换 int8_sft_25step 应联动为 25 步");
    assert.ok(
      wizard.imageAccelSummary.value.badges.some((b) => b.label.includes("TeaCache 可选缓存提速")),
      "切至 25 步非蒸馏后 TeaCache 状态应实时切换为可选缓存提速"
    );

    // 6. 用户手动自定义步数时切路线不霸道覆盖，但点击一键套用后可准确恢复建议步数
    wizard.formParams.steps = 30;
    wizard.formParams.quant_tag = "int8_dmd_8step";
    await vue.nextTick();
    assert.equal(wizard.formParams.steps, 30, "用户手填自定义步数不得被静默覆盖");
    wizard.applyRecommendedImageSteps();
    assert.equal(wizard.formParams.steps, 8, "点击套用建议步数应准确同步为 8 步");
  } finally {
    scope.stop();
  }
});

test("S88-04：resolveImageQuantStepSuggestion 完整覆盖 Z-Image 原版（25↔30步）与 Chroma1-HD（26↔28步）步数联动", () => {
  const zBase = {
    id: "model-z-image-base",
    model_repo: "Comfy-Org/Z-Image",
    default_quant: "int8_convrot",
    workflow_json: { engine: "diffusers-image", pipeline_kind: "comfy_z_image", quant_tag: "int8_convrot", steps: 25 }
  };
  const zBaseInt8 = vramEstimate.resolveImageQuantStepSuggestion(zBase, "int8_convrot");
  assert.equal(zBaseInt8?.recommendedSteps, 25, "Z-Image 原版 int8_convrot 应建议 25 步");
  const zBaseBf16 = vramEstimate.resolveImageQuantStepSuggestion(zBase, "bf16");
  assert.equal(zBaseBf16?.recommendedSteps, 30, "Z-Image 原版 bf16 应建议 30 步");

  const chroma = {
    id: "model-chroma1-hd",
    model_repo: "Comfy-Org/Chroma1-HD",
    default_quant: "fp8_mixed",
    workflow_json: { engine: "diffusers-image", pipeline_kind: "comfy_chroma1_hd", quant_tag: "fp8_mixed", steps: 26 }
  };
  const chromaFp8 = vramEstimate.resolveImageQuantStepSuggestion(chroma, "fp8_mixed");
  assert.equal(chromaFp8?.recommendedSteps, 26, "Chroma1-HD fp8_mixed 应建议 26 步");
  const chromaBf16 = vramEstimate.resolveImageQuantStepSuggestion(chroma, "bf16");
  assert.equal(chromaBf16?.recommendedSteps, 28, "Chroma1-HD bf16 应建议 28 步");
});
