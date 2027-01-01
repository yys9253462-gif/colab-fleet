// S92 Qwen4-35B-A3B UD v3.5 / Strata q4_lite / Basalt Blackwell G4 前端全链路回归测试
import test from "node:test";
import assert from "node:assert/strict";
import * as vue from "vue";
import * as formatUtil from "../src/shared/utils/format.ts";
import * as gpuTiers from "../src/shared/utils/gpuTiers.ts";
import * as vramEstimate from "../src/features/recipes/vramEstimate.ts";
import * as nodeSource from "../src/features/recipes/nodeSource.ts";
import * as deployDiagnostics from "../src/features/recipes/deployDiagnostics.ts";
import {
  iconStub,
  loadSfcSetup,
  loadTs,
  passthroughComponent,
  readSrc,
  renderSfcWithSetup
} from "./s54-setup.js";

const recipeGuide = loadTs("features/recipes/recipeGuide.ts", { "./vramEstimate": vramEstimate });

const QWEN4_BASALT_RECIPE = {
  id: "model-qwen4-35b-a3b-basalt",
  name: "Qwen4-35B-A3B Basalt（G4 Blackwell 原生极速旗舰）",
  category: "llm",
  builtin: true,
  description: "Basalt v0.12.0 原生 Blackwell 引擎，内置 PLE + 视觉 + MTP + DFlash2 投机草稿。",
  default_gpu: "G4-Blackwell-96GB",
  default_quant: "nvfp4",
  estimated_vram_gb: 36.0,
  default_vram_gb: 36.0,
  estimated_disk_gb: 36,
  model_repo: "jesdga/Qwen4-35B-A3B-Basalt",
  license_name: "Apache-2.0",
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
    { key: "basalt_drafter", label: "投机草稿", type: "select", default: "dflash2", options: ["dflash2", "dmtp", "mtp", "off"] },
    { key: "basalt_ple_io", label: "PLE 挂载策略", type: "select", default: "ram", options: ["ram", "direct"] },
    { key: "ctx_size", label: "上下文长度窗口", type: "number", default: 131072 },
    { key: "kv_cache_type", label: "键值缓存精度", type: "select", default: "int8", options: ["int8", "fp16", "nvfp4"] },
    { key: "parallel_slots", label: "最大并发槽位", type: "select", default: "4", options: ["1", "2", "4", "8"] }
  ]
};

const QWEN4_STRATA_Q4_LITE_RECIPE = {
  id: "model-qwen4-35b-a3b-strata",
  name: "Qwen4-35B-A3B Strata q4_lite（L4 高保真六比特混合分层）",
  category: "llm",
  builtin: true,
  description: "Strata v0.2.47 q4_lite 专属核，默认 UD-Q6_K 近无损档，PLE 驻留主机内存。",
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
  license_name: "Apache-2.0",
  params_b: 35,
  workflow_json: {
    engine: "strata",
    strata_family: "q4_lite",
    strata_variant: "UD-Q6_K",
    min_ram_gb: 34,
    low_ram_min_gb: 24,
    low_ram_mode: "auto"
  },
  extracted_params: []
};

const QWEN4_UD35_L4_RECIPE = {
  id: "model-qwen4-35b-a3b-uncensored-l4-ud35",
  name: "Qwen4-35B-A3B 去审查版 L4（Unsloth UD v3.5）",
  category: "uncensored",
  builtin: true,
  description: "Unsloth Dynamic v3.5 动态三比特量化，分片 2 PLE 卸载至内存仅占 19.6 GiB 显存。",
  default_gpu: "L4-24GB",
  default_quant: "UD-Q3_K_XL",
  estimated_vram_gb: 19.6,
  default_vram_gb: 19.6,
  estimated_disk_gb: 33,
  model_repo: "SC117/Qwen4-35B-A3B-abliterated-UD-GGUF",
  license_name: "Apache-2.0",
  params_b: 35,
  workflow_json: {
    engine: "llama-server",
    ctx_size: 32768,
    kv_cache_type: "q8_0_q4_0",
    spec_mode: "mtp"
  },
  extracted_params: []
};

// =========================================================================
// 1. vramEstimate.ts：isBasaltRecipe、Blackwell 硬拦截、精确字节表与 PLE 扣减
// =========================================================================

test("S92-01：Basalt 识别、非 Blackwell 节点硬拦截且不可强制覆盖、精确权重与 Qwen4 分档 PLE 扣减", () => {
  // 1A. isBasaltRecipe
  assert.equal(vramEstimate.isBasaltRecipe(QWEN4_BASALT_RECIPE), true);
  assert.equal(vramEstimate.isBasaltRecipe(QWEN4_STRATA_Q4_LITE_RECIPE), false);
  assert.equal(vramEstimate.isBasaltRecipe(QWEN4_UD35_L4_RECIPE), false);
  assert.equal(vramEstimate.isBasaltRecipe(null), false);

  // 1B. isBlackwellGpu：Blackwell 家族放行，L4 / T4 / A100 / H100 / RTX 4090 一律拒绝
  for (const okGpu of ["G4-Blackwell-96GB", "G4", "NVIDIA B200", "RTX 5090", "NVIDIA RTX 50", "sm_120"]) {
    assert.equal(vramEstimate.isBlackwellGpu(okGpu), true, `${okGpu} 应识别为 Blackwell 架构`);
  }
  for (const badGpu of ["L4-24GB", "T4-16GB", "A100-40GB", "A100-80GB", "H100-80GB", "RTX 4090"]) {
    assert.equal(vramEstimate.isBlackwellGpu(badGpu), false, `${badGpu} 不得误判为 Blackwell 架构`);
  }

  // 1C. nodeBudget：针对 L4 / T4 / A100 / H100 硬拦截且 allowForceOverride === false（即使后端误返回 allow_force_override: true）
  for (const badGpu of ["L4-24GB", "T4-16GB", "A100-40GB", "H100-80GB"]) {
    const budgetNoCap = vramEstimate.nodeBudget(
      { required_vram_gb: 36.0, input: { quantization: "NVFP4", recipe_id: QWEN4_BASALT_RECIPE.id } },
      badGpu,
      "NVFP4",
      null,
      QWEN4_BASALT_RECIPE
    );
    assert.equal(budgetNoCap.allowForceOverride, false, `${badGpu} 上 Basalt 必须禁止强制覆盖`);
    assert.equal(
      budgetNoCap.block,
      "Basalt 引擎依赖 NVIDIA Blackwell 架构（sm_120），仅支持 G4-Blackwell-96GB，当前显卡不兼容且不可强制覆盖"
    );

    const budgetWithCap = vramEstimate.nodeBudget(
      { required_vram_gb: 36.0 },
      badGpu,
      "MXFP8",
      { required_vram_gb: 62.0, allow_force_override: true, hardware_block_reason: "" },
      QWEN4_BASALT_RECIPE
    );
    assert.equal(budgetWithCap.allowForceOverride, false, `即使 nodeCapacity 传 true，${badGpu} 上 Basalt 也必须硬锁不可强制覆盖`);
    assert.match(budgetWithCap.block, /NVIDIA Blackwell 架构（sm_120）/);
  }

  // G4-Blackwell-96GB 正常放行
  const g4Budget = vramEstimate.nodeBudget(
    { required_vram_gb: 36.0 },
    "G4-Blackwell-96GB",
    "NVFP4",
    { required_vram_gb: 36.0, allow_force_override: true, hardware_block_reason: "" },
    QWEN4_BASALT_RECIPE
  );
  assert.equal(g4Budget.block, "");
  assert.equal(g4Budget.allowForceOverride, true);
  assert.equal(g4Budget.required, 36.0);

  // 1D. matchesRecipeGpuTier：Basalt 仅匹配 g4 与 all
  assert.equal(vramEstimate.matchesRecipeGpuTier(QWEN4_BASALT_RECIPE, "all"), true);
  assert.equal(vramEstimate.matchesRecipeGpuTier(QWEN4_BASALT_RECIPE, "g4"), true);
  assert.equal(vramEstimate.matchesRecipeGpuTier(QWEN4_BASALT_RECIPE, "t4"), false);
  assert.equal(vramEstimate.matchesRecipeGpuTier(QWEN4_BASALT_RECIPE, "l4"), false);
  assert.equal(vramEstimate.matchesRecipeGpuTier(QWEN4_BASALT_RECIPE, "a100"), false);

  // 1E. 量化中文标签补齐校验
  for (const quant of [
    "UD-Q2_K_XL", "UD-Q3_K_XL", "UD-Q4_K_XL", "UD-Q5_K_XL",
    "UD-Q6_K", "UD-Q6_K_XL", "UD-Q8_K_XL", "NVFP4", "MXFP8"
  ]) {
    const label = vramEstimate.formatQuantLabel(quant);
    assert.doesNotMatch(label, /自定义精度档位/, `${quant} 必须具备内置精确中文标签，实际：${label}`);
  }
  assert.equal(vramEstimate.formatCompactQuantTag("MXFP8"), "MXFP8");
  assert.equal(vramEstimate.formatCompactQuantTag("UD-Q3_K_XL"), "UD-Q3_K_XL");
  assert.equal(vramEstimate.formatCompactQuantTag("UD-Q6_K"), "UD-Q6_K");
  assert.equal(vramEstimate.formatCompactQuantTag("UD-Q8_K_XL"), "UD-Q8_K_XL");

  // 1F. Qwen4-35B-A3B 分档 PLE 内存卸载量扣减（严格对齐规范第三节）
  assert.equal(vramEstimate.lookupQwen4PleOffloadGb("UD-Q2_K_XL"), 10.73);
  assert.equal(vramEstimate.lookupQwen4PleOffloadGb("UD-Q3_K_XL"), 10.73);
  assert.equal(vramEstimate.lookupQwen4PleOffloadGb("UD-IQ4_XS"), 10.73);
  assert.equal(vramEstimate.lookupQwen4PleOffloadGb("UD-Q4_K_XL"), 10.73);
  assert.equal(vramEstimate.lookupQwen4PleOffloadGb("UD-Q5_K_XL"), 14.31);
  assert.equal(vramEstimate.lookupQwen4PleOffloadGb("UD-Q6_K"), 20.27);
  assert.equal(vramEstimate.lookupQwen4PleOffloadGb("UD-Q6_K_XL"), 20.27);
  assert.equal(vramEstimate.lookupQwen4PleOffloadGb("UD-Q8_K_XL"), 20.27);
  assert.equal(vramEstimate.lookupQwen4PleOffloadGb("Q8_0"), 20.27);

  const udQ3 = vramEstimate.estimateQwen4Ud35Vram("UD-Q3_K_XL");
  assert.equal(udQ3.totalFileGb, 28.76);
  assert.equal(udQ3.pleOffloadGb, 10.73);
  assert.equal(udQ3.weightsVramGb, 18.03);

  const udQ6 = vramEstimate.estimateQwen4Ud35Vram("UD-Q6_K");
  assert.equal(udQ6.totalFileGb, 47.45);
  assert.equal(udQ6.pleOffloadGb, 20.27);
  assert.equal(udQ6.weightsVramGb, 27.18);

  const udQ8 = vramEstimate.estimateQwen4Ud35Vram("UD-Q8_K_XL");
  assert.equal(udQ8.totalFileGb, 59.06);
  assert.equal(udQ8.pleOffloadGb, 20.27);
  assert.equal(udQ8.weightsVramGb, 38.79);

  // 1G. Basalt NVFP4（32.02 GiB）与 MXFP8（57.62 GiB）精确字节与显存预算
  const nvfp4Spec = vramEstimate.lookupBasaltVariantSpec("NVFP4");
  assert.equal(nvfp4Spec.bytes, 34384266513);
  assert.equal(nvfp4Spec.weightsGb, 32.02);
  const mxfp8Spec = vramEstimate.lookupBasaltVariantSpec("MXFP8");
  assert.equal(mxfp8Spec.bytes, 61871688510);
  assert.equal(mxfp8Spec.weightsGb, 57.62);

  const nvfp4Budget = vramEstimate.estimateBasaltVramBudget("NVFP4", { ctxSize: 131072, parallelSlots: 4, pleIo: "ram" });
  assert.equal(nvfp4Budget.weightsGb, 32.02);
  assert.equal(nvfp4Budget.pleVramGb, 0);
  assert.equal(nvfp4Budget.totalVramGb, 36.0);

  const mxfp8Budget = vramEstimate.estimateBasaltVramBudget("MXFP8", { ctxSize: 131072, parallelSlots: 4, pleIo: "ram" });
  assert.equal(mxfp8Budget.weightsGb, 57.62);
  assert.equal(mxfp8Budget.pleVramGb, 0);
  assert.equal(mxfp8Budget.totalVramGb, 62.0);
});

// =========================================================================
// 2. 配方卡片、引擎筛选与导购视角（RecipeCard / useRecipeFilters / recipeGuide）
// =========================================================================

test("S92-02：RecipeCard 渲染 Basalt/q4_lite/UD v3.5 徽标，useRecipeFilters 支持引擎筛选与非 G4 拦截", async () => {
  const StatusBadgeStub = vue.defineComponent({
    name: "StatusBadge",
    props: ["label", "tone", "dot", "size"],
    render() { return vue.h("span", { class: "badge-stub" }, this.label); }
  });

  async function renderCard(recipe) {
    const props = vue.reactive({
      recipe,
      categoryLabel: "大语言模型",
      fitLevel: "safe",
      fitTone: "success",
      fitLabel: "空卡余量充足",
      referenceVramGb: 96,
      runningCount: 0,
      starred: false,
      compared: false,
      compareFull: false,
      cloning: false
    });
    const scope = vue.effectScope();
    try {
      const setup = scope.run(() => loadSfcSetup(
        "features/recipes/RecipeCard.vue",
        [
          "titleParts", "capabilityBadges", "isAsrRecipe", "isFlagship", "isStrata", "isBasalt",
          "strataFamily", "isUd35", "ramBounds", "showRamTriple", "compactQuantTag", "l4Meta",
          "guideTierMeta", "guideTier", "guideBadge", "commercialMeta", "guideSpeedMeta",
          "guideWhyChoose", "guideAvoidWhen", "hasGuideSummary", "displaySceneChips",
          "isL4LargeGpuOnly", "displayCategoryLabel", "vramPercent", "vramBarClass"
        ],
        {
          vue,
          "@/shared/utils/safeUrl": { safeHref: (u) => u || "" },
          "./vramEstimate": vramEstimate,
          "./recipeGuide": recipeGuide
        },
        { defineProps: () => props, defineEmits: () => () => {} }
      ));
      return await renderSfcWithSetup(
        "features/recipes/RecipeCard.vue",
        { ...setup, ...props, defaultVramGb: vramEstimate.defaultVramGb, safeHref: (u) => u || "", emit: () => {} },
        props,
        {
          ModelMark: passthroughComponent("ModelMark"),
          StatusBadge: StatusBadgeStub,
          ArrowRight: iconStub, Check: iconStub, Copy: iconStub, Cpu: iconStub, Download: iconStub,
          Edit3: iconStub, ExternalLink: iconStub, Rocket: iconStub, Scale: iconStub,
          SlidersHorizontal: iconStub, Sparkles: iconStub, Star: iconStub, Trash2: iconStub
        }
      );
    } finally {
      scope.stop();
    }
  }

  const basaltHtml = await renderCard(QWEN4_BASALT_RECIPE);
  assert.match(basaltHtml, /data-testid="basalt-engine-badge"/);
  assert.match(basaltHtml, /Basalt Blackwell 引擎/);

  const q4LiteHtml = await renderCard(QWEN4_STRATA_Q4_LITE_RECIPE);
  assert.match(q4LiteHtml, /Strata 混合分层 · q4_lite/);

  const ud35Html = await renderCard(QWEN4_UD35_L4_RECIPE);
  assert.match(ud35Html, /data-testid="ud35-badge"/);
  assert.match(ud35Html, /UD v3\.5/);

  // useRecipeFilters：引擎筛选 + 非 G4 拦截 + 关键词检索
  const useRecipeFiltersMod = loadTs("features/recipes/useRecipeFilters.ts", {
    vue,
    "vue-router": { useRoute: () => vue.reactive({ query: {} }) },
    "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false, notify() {} }) },
    "@/shared/stores/draftStore": { useDraftStore: () => ({ consumeDeployNodeDraft: () => null }) },
    "@/shared/utils/format": formatUtil,
    "@/shared/utils/gpuTiers": gpuTiers,
    "./vramEstimate": vramEstimate
  }, { window: { addEventListener() {}, removeEventListener() {}, setTimeout, clearTimeout } });

  const scope = vue.effectScope();
  try {
    const recipesRef = vue.ref([QWEN4_BASALT_RECIPE, QWEN4_STRATA_Q4_LITE_RECIPE, QWEN4_UD35_L4_RECIPE]);
    const h100Node = vue.ref({
      id: "node-h100",
      name: "H100 节点",
      source_type: "colab",
      gpu_type: "H100-80GB",
      vram_total_gb: 79.15,
      vram_used_gb: 0
    });
    const selectedId = vue.ref("node-h100");
    const filters = scope.run(() => useRecipeFiltersMod.useRecipeFilters(recipesRef, h100Node, selectedId));

    // H100 虽有 80G 显存，但非 Blackwell，getVramFit 必须拦截 Basalt
    const fitH100 = filters.getVramFit(QWEN4_BASALT_RECIPE);
    assert.equal(fitH100.fits, false);
    assert.equal(fitH100.level, "blocked");
    assert.match(fitH100.label, /Blackwell 架构（sm_120）/);

    // 引擎筛选 basalt 精准仅命中 Basalt 配方
    filters.controls.engineFilter.value = "basalt";
    assert.deepEqual([...filters.filteredRecipes.value.map((r) => r.id)], ["model-qwen4-35b-a3b-basalt"]);
    assert.equal(filters.controls.engineCounts.value.basalt, 1);
    assert.equal(filters.controls.engineCounts.value.strata, 1);
    assert.equal(filters.controls.activeAdvancedFilterCount.value, 1);

    filters.resetAllFilters();
    assert.equal(filters.controls.engineFilter.value, "all");
    assert.equal(filters.filteredRecipes.value.length, 3);
  } finally {
    scope.stop();
  }

  // recipeGuide：非 G4 视角不透出 Basalt 模型
  const list = [QWEN4_BASALT_RECIPE];
  assert.equal(recipeGuide.pickRecommendedDeck(list, "llm", "t4").length, 0);
  assert.equal(recipeGuide.pickRecommendedDeck(list, "llm", "l4").length, 0);
  assert.equal(recipeGuide.pickRecommendedDeck(list, "llm", "a100").length, 0);
  assert.equal(recipeGuide.pickRecommendedDeck(list, "llm", "g4").length, 1);
});

// =========================================================================
// 3. DeployWizardModal.vue：Basalt 专属部署区、非 Blackwell 禁强覆、payload 与限定 G4 抢卡
// =========================================================================

test("S92-03：DeployWizardModal 展示 Basalt 参数、非 Blackwell 硬拦截禁强覆、透传字段并限定抢 G4", async () => {
  const submittedBodies = [];
  const racerDrafts = [];
  const estimateRef = vue.ref({
    required_vram_gb: 36.0,
    estimated_disk_gb: 36,
    disk_limit_gb: 195,
    disk_exceeded: false,
    estimate_basis: "architecture",
    breakdown: { weights_gb: 32.02, kv_cache_gb: 2.58, runtime_overhead_gb: 1.4 },
    node_capacities: [
      {
        node_id: "node-h100",
        total_vram_gb: 79.15,
        occupied_vram_gb: 0,
        replace_occupied_vram_gb: 0,
        active_deployments: 0,
        lock_holder: "",
        required_vram_gb: 36.0,
        disk_limit_gb: 195,
        allow_force_override: true,
        hardware_block_reason: ""
      },
      {
        node_id: "node-g4",
        total_vram_gb: 95.59,
        occupied_vram_gb: 0,
        replace_occupied_vram_gb: 0,
        active_deployments: 0,
        lock_holder: "",
        required_vram_gb: 36.0,
        disk_limit_gb: 195,
        allow_force_override: true,
        hardware_block_reason: ""
      }
    ]
  });

  const nodes = [
    { id: "node-h100", name: "H100 卡", source_type: "colab", status: "running", mode: "live", gpu_type: "H100-80GB", vram_total_gb: 79.15 },
    { id: "node-g4", name: "G4 卡", source_type: "colab", status: "running", mode: "live", gpu_type: "G4-Blackwell-96GB", vram_total_gb: 95.59 }
  ];

  const props = vue.reactive({
    open: true,
    recipe: QWEN4_BASALT_RECIPE,
    nodes,
    nodesUpdatedAt: 100,
    nodesRequestedAt: 90,
    activeDeployments: [],
    preferredNodeId: "node-h100"
  });

  const scope = vue.effectScope();
  try {
    const wizard = scope.run(() => loadSfcSetup(
      "features/recipes/DeployWizardModal.vue",
      [
        "ui", "isStrata", "isBasalt", "basaltConfigParams", "basaltBudgetPreview",
        "formParams", "estimateRequest", "estimate", "onlineNodes", "selectedNodeId",
        "chosenNode", "chosenNodeBusyModel", "capacity", "capacityById",
        "coexistBlockedReason", "canCoexistOnBusyNode", "coexistBlockedByExclusive",
        "busyStrategy", "confirmReplaceBusy", "vramStatus", "vramSegments", "chosenVramGuard",
        "ramStatus", "ramBlocked", "diskBreakdown", "diskMeterPercent", "effectiveDiskGb",
        "effectiveTotalNeededGb", "dynamicVramGb", "chosenNodeIsSsh", "chosenNodeEndpoint",
        "chosenNodeDiskBudget", "blockedByVram", "vramOnlyBlocked", "diskBlocked",
        "allowForceOverrideForChosen", "hardwareBlocked", "chosenNodeLocked", "chosenNodeLockHolder",
        "confirmLockedNode", "needsLockedConfirm", "needsReplaceConfirm", "blockedByKey",
        "fixedState", "fixedUnavailable", "fixedModelName", "requestFixedKey", "confirmShare",
        "needsHfToken", "hasEffectiveHfToken", "savedHfTokenInfo", "hfTokenInput", "saveHfToken",
        "showTopQuantParam", "quantParam", "contextParam", "vllmAccelSummary", "vllmAccelParams",
        "imageAccelSummary", "imageAccelParams", "videoAccelSummary", "videoAccelParams",
        "audioAccelSummary", "audioAccelParams", "strataConfigParams", "uncensoredLoraInfo",
        "uncensoredLoraEnabled", "otherParams", "advancedOpen", "deploying", "deployError",
        "deployResult", "successHostNode", "mustReselectNode", "idleFitNode", "loading", "estimateError",
        "autoPortAvoidance", "portParamKey", "formatNodeOption", "chooseNode", "handleSubmit",
        "goRacer", "retry", "forceOverride"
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
              return { id: "dep-basalt-1", recipe_name: QWEN4_BASALT_RECIPE.name, status: "starting", node_id: opts?.body?.node_id, mode: "live" };
            }
            return {};
          }
        },
        "@/shared/stores/uiStore": { useUiStore: () => vue.reactive({ privacyMask: false, notify() {} }) },
        "@/shared/stores/draftStore": {
          useDraftStore: () => ({
            setRacerDraft(d) { racerDrafts.push(d); },
            setPlaygroundDraft() {}
          })
        },
        "@/shared/utils/format": formatUtil,
        "@/shared/utils/safeUrl": { safeHref: (u) => u || "" },
        "../playground/audioCapabilities": { playgroundModality: () => "chat", toCompatibleDraftModality: (v) => v },
        "./useVramMatrix": {
          useVramMatrix: () => ({
            result: estimateRef,
            updatedAt: vue.ref(100),
            requestedAt: vue.ref(90),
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
    ));

    await new Promise((r) => setTimeout(r, 20));
    await vue.nextTick();

    // 3A. 非 Blackwell（H100）节点：硬拦截 + allowForceOverrideForChosen === false + 强行设 forceOverride 也无法提交
    assert.equal(wizard.isBasalt.value, true);
    assert.match(wizard.hardwareBlocked.value, /NVIDIA Blackwell 架构（sm_120）/);
    assert.equal(wizard.allowForceOverrideForChosen.value, false);
    assert.equal(wizard.blockedByVram.value, true);

    wizard.forceOverride.value = true;
    await wizard.handleSubmit();
    assert.equal(submittedBodies.length, 0, "非 Blackwell 节点严禁提交 Basalt 部署");

    // 3B. 渲染 DOM：展示 Basalt 参数区且不渲染强制覆盖勾选框
    wizard.deployError.value = "显存超上限";
    const h100Html = await renderSfcWithSetup(
      "features/recipes/DeployWizardModal.vue",
      {
        ...wizard,
        ...props,
        ...vramEstimate,
        ...nodeSource,
        ...formatUtil,
        safeHref: (u) => u || "",
        describeEstimate: () => "按模型结构估算",
        emit: () => {}
      },
      props,
      {
        ModalDialog: passthroughComponent("ModalDialog"),
        DeploySuccessView: passthroughComponent("DeploySuccessView"),
        FixedKeySwitch: passthroughComponent("FixedKeySwitch"),
        RouterLink: passthroughComponent("RouterLink"),
        AlertTriangle: iconStub, ArrowRight: iconStub, CheckCircle2: iconStub,
        ChevronDown: iconStub, ChevronUp: iconStub, HardDrive: iconStub, Layers: iconStub,
        RefreshCw: iconStub, Rocket: iconStub, Server: iconStub, ShieldCheck: iconStub,
        SlidersHorizontal: iconStub, Zap: iconStub
      }
    );
    assert.match(h100Html, /data-testid="basalt-config-section"/);
    assert.match(h100Html, /data-testid="basalt-param-basalt_variant"/);
    assert.match(h100Html, /data-testid="basalt-param-basalt_drafter"/);
    assert.match(h100Html, /data-testid="basalt-param-basalt_ple_io"/);
    assert.match(h100Html, /32\.02 GiB/);
    assert.doesNotMatch(h100Html, /我已知晓爆显存或爆盘风险，强制覆盖安全红线部署/, "非 Blackwell 硬拦截必须隐藏强制覆盖勾选框");
    assert.doesNotMatch(h100Html, /我已知晓可能爆显存/, "非 Blackwell 硬拦截不得显示显存强覆勾选框");

    // 3C. 切换至 G4-Blackwell-96GB，修改变体/草稿/PLE 策略后成功提交且 payload 完整携带
    wizard.deployError.value = "";
    wizard.chooseNode("node-g4");
    await vue.nextTick();
    assert.equal(Boolean(wizard.hardwareBlocked.value), false);
    assert.equal(wizard.blockedByVram.value, false);

    wizard.formParams.basalt_variant = "MXFP8";
    wizard.formParams.basalt_drafter = "dmtp";
    wizard.formParams.basalt_ple_io = "direct";
    await vue.nextTick();
    assert.equal(wizard.basaltBudgetPreview.value.weightsGb, 57.62);

    await wizard.handleSubmit();
    assert.equal(submittedBodies.length, 1);
    assert.equal(submittedBodies[0].basalt_variant, "MXFP8");
    assert.equal(submittedBodies[0].basalt_drafter, "dmtp");
    assert.equal(submittedBodies[0].basalt_ple_io, "direct");
    assert.equal(submittedBodies[0].params.basalt_variant, "MXFP8");
    assert.equal(submittedBodies[0].params.basalt_drafter, "dmtp");
    assert.equal(submittedBodies[0].params.basalt_ple_io, "direct");

    // 3D. 抢卡引导严格限定 ["G4-Blackwell-96GB"]
    wizard.goRacer();
    assert.equal(racerDrafts.length, 1);
    assert.deepEqual([...racerDrafts[0].gpuTiers], ["G4-Blackwell-96GB"]);
  } finally {
    scope.stop();
  }
});

// =========================================================================
// 4. VramMatrixModal.vue：Basalt 仅 G4 兼容，其他卡标灰「架构不支持（需 Blackwell）」
// =========================================================================

test("S92-04：VramMatrixModal 针对 Basalt 仅 G4 放行，L4/A100/H100/T4 标灰架构不支持（需 Blackwell）", async () => {
  const StatusBadgeStub = vue.defineComponent({
    name: "StatusBadge",
    props: ["label", "tone", "dot", "size"],
    render() { return vue.h("span", { class: "badge-stub" }, this.label); }
  });
  const fakeMatrix = vue.ref({
    required_vram_gb: 36.0,
    estimated_disk_gb: 36,
    disk_limit_gb: 195,
    disk_exceeded: false,
    recommended_gpu: "G4-Blackwell-96GB",
    advice: "仅支持 G4-Blackwell-96GB",
    estimate_basis: "architecture",
    input: { quantization: "NVFP4" },
    breakdown: { weights_gb: 32.02, kv_cache_gb: 2.58, runtime_overhead_gb: 1.4 },
    tiers: [
      { gpu_type: "L4-24GB", vram_gb: 24, usable_vram_gb: 22.49, cu_per_hour: 2.73, vram_percent: 160, status: "blocked", reason: "显存不足" },
      { gpu_type: "H100-80GB", vram_gb: 80, usable_vram_gb: 79.15, cu_per_hour: 19.6, vram_percent: 45.5, status: "safe", reason: "空卡余量充足" },
      { gpu_type: "G4-Blackwell-96GB", vram_gb: 96, usable_vram_gb: 95.59, cu_per_hour: 12.35, vram_percent: 37.7, status: "safe", reason: "空卡余量充足" }
    ]
  });
  const props = vue.reactive({ open: true, initial: QWEN4_BASALT_RECIPE });
  const scope = vue.effectScope();
  try {
    const setup = scope.run(() => loadSfcSetup(
      "features/recipes/VramMatrixModal.vue",
      [
        "QUICK_PRESETS", "form", "recipe", "quantParam", "contextParam", "lowRamParam",
        "isStrata", "isBasalt", "quantOptions", "result", "loading", "errorText",
        "retry", "applyPreset", "tierStatusMeta",
        "formatTierShortTitle", "goRaceForTier"
      ],
      {
        vue,
        "vue-router": { useRouter: () => ({ push() {} }) },
        "@/shared/stores/draftStore": { useDraftStore: () => ({ setRacerDraft() {} }) },
        "./vramEstimate": vramEstimate,
        "./useVramMatrix": {
          useVramMatrix: () => ({ result: fakeMatrix, loading: vue.ref(false), error: vue.ref(""), retry() {} }),
          describeEstimate: () => "按模型结构估算"
        }
      },
      { withDefaults: (d) => d, defineProps: () => props, defineEmits: () => () => {} }
    ));

    const html = await renderSfcWithSetup(
      "features/recipes/VramMatrixModal.vue",
      {
        ...setup,
        ...props,
        ...vramEstimate,
        describeEstimate: () => "按模型结构估算",
        emit: () => {}
      },
      props,
      {
        ModalDialog: passthroughComponent("ModalDialog"),
        StatusBadge: StatusBadgeStub,
        AlertTriangle: iconStub, ArrowRight: iconStub, Calculator: iconStub,
        CheckCircle2: iconStub, Cpu: iconStub, HardDrive: iconStub, ShieldAlert: iconStub
      }
    );

    assert.match(html, /data-testid="basalt-matrix-banner"/);
    assert.match(html, /data-testid="matrix-tier-H100-80GB" data-arch-unsupported="true"/);
    assert.match(html, /架构不支持（需 Blackwell）/);
    // 只有 G4-Blackwell-96GB 一张卡允许渲染抢卡按钮
    const raceButtons = html.match(/按此档位去并发抢卡/g) || [];
    assert.equal(raceButtons.length, 1, "Basalt 显存矩阵仅 G4 档位可点击去抢卡");
  } finally {
    scope.stop();
  }
});

// =========================================================================
// 5. deployDiagnostics、TuningReconfigureModal、ModelSpeedReadout、Dashboard 与 144 款同步
// =========================================================================

test("S92-05：Basalt 诊断规则（78/非SM120/驱动580.95.05/libcublas13/503等待）、调优测速总览与 144 款同步", async () => {
  // 5A. 退出码 78 / 非 SM120 Blackwell 架构拒绝
  const diagExit78 = deployDiagnostics.diagnoseDeploymentLogs(
    ["[Basalt 预检] GPU compute capability 8.9 < 12.0，退出码 78 拒绝启动"],
    "failed"
  );
  assert.equal(diagExit78?.code, "basalt_arch_compat");

  const diagNonSm120 = deployDiagnostics.diagnoseDeploymentLogs(
    ["ERROR: Basalt requires NVIDIA Blackwell sm_120 architecture (exit code 78)"],
    "failed"
  );
  assert.equal(diagNonSm120?.code, "basalt_arch_compat");

  // 5B. 驱动低于 580.95.05
  const diagDriver = deployDiagnostics.diagnoseDeploymentLogs(
    ["ERROR: NVIDIA driver 575.51.03 is below 580.95.05 required by Basalt"],
    "failed"
  );
  assert.equal(diagDriver?.code, "basalt_driver_compat");

  // 5C. 缺少 libcublas.so.13
  const diagCublas = deployDiagnostics.diagnoseDeploymentLogs(
    ["basalt: error while loading shared libraries: libcublas.so.13: cannot open shared object file: No such file or directory"],
    "failed"
  );
  assert.equal(diagCublas?.code, "basalt_cublas_missing");

  // 5D. 权重加载阶段 HTTP 503 健康探针等待提示
  const diag503 = deployDiagnostics.diagnoseDeploymentLogs(
    ["[探针] GET /health -> HTTP 503 Service Unavailable (basalt health-loading weights)"],
    "starting"
  );
  assert.equal(diag503?.code, "basalt_loading_wait");
  assert.match(diag503?.title || "", /HTTP 503/);

  // 5E. Basalt 健康就绪后不再误报早期 503
  const diagReady = deployDiagnostics.diagnoseDeploymentLogs(
    [
      "[探针] GET /health -> HTTP 503 Service Unavailable (basalt health-loading)",
      "[Basalt 就绪] basalt server listening on 127.0.0.1:8000 (health 200)"
    ],
    "starting"
  );
  assert.equal(diagReady, null, "Basalt 已就绪时不得再把历史 503 误报为阻塞");

  // 5F. ModelSpeedReadout：Basalt 来源标签
  const speedScope = vue.effectScope();
  try {
    const speedProps = vue.reactive({
      liveStatus: {
        ready: true,
        deployment_id: "dep-basalt-1",
        checked_at: "2026-12-31T08:00:00Z",
        inference_speed: {
          source: "basalt_metrics",
          generation_tokens_per_second: 192.4,
          prompt_tokens_per_second: 2800.0,
          sampled_at: "2026-12-31T08:00:00Z"
        }
      }
    });
    const speed = speedScope.run(() => loadSfcSetup(
      "features/deployments/ModelSpeedReadout.vue",
      ["sourceLabel", "fromResponse"],
      { vue, "@/shared/utils/format": formatUtil },
      { defineProps: () => speedProps }
    ));
    assert.equal(speed.sourceLabel.value, "Basalt · 引擎累计均值");
    assert.equal(speed.fromResponse.value, false);

    speedProps.liveStatus = {
      ...speedProps.liveStatus,
      inference_speed: { ...speedProps.liveStatus.inference_speed, source: "basalt_response" }
    };
    assert.equal(speed.sourceLabel.value, "Basalt · 最近请求计时");
    assert.equal(speed.fromResponse.value, true);
  } finally {
    speedScope.stop();
  }

  // 5G. TuningReconfigureModal 实际 setup 校验：Basalt 徽标、非 Blackwell 拦截与 G4 参数透传
  const tuningSrc = readSrc("features/deployments/TuningReconfigureModal.vue");
  assert.match(tuningSrc, /Basalt Blackwell 引擎/);
  const reconfigSubmissions = [];
  const fakeReconfigEst = vue.ref({
    estimate_basis: "architecture",
    required_vram_gb: 36.0,
    estimated_disk_gb: 36,
    disk_limit_gb: 195,
    disk_exceeded: false,
    node_capacities: [
      {
        node_id: "node-g4",
        total_vram_gb: 95.59,
        occupied_vram_gb: 0,
        required_vram_gb: 62.0,
        disk_limit_gb: 195,
        allow_force_override: true
      }
    ]
  });
  const tuningScope = vue.effectScope();
  try {
    const tProps = vue.reactive({
      open: true,
      deployment: {
        id: "dep-basalt-1",
        node_id: "node-g4",
        recipe_id: QWEN4_BASALT_RECIPE.id,
        model_name: QWEN4_BASALT_RECIPE.model_repo,
        engine_type: "basalt",
        tuning_protocol: "openai-chat",
        context_param_key: "ctx_size",
        params: { ctx_size: 131072, basalt_variant: "NVFP4", basalt_drafter: "dflash2", basalt_ple_io: "ram" }
      },
      hostNode: { id: "node-g4", name: "G4 卡", source_type: "colab", gpu_type: "G4-Blackwell-96GB" }
    });
    const modal = tuningScope.run(() => loadSfcSetup(
      "features/deployments/TuningReconfigureModal.vue",
      [
        "activeTab", "engineBadgeLabel", "isBasaltDeployment", "basaltVariantOptions",
        "reconfigBasaltVariant", "reconfigBasaltDrafter", "reconfigBasaltPleIo",
        "reconfigDirty", "reconfigBlocked", "handleSave"
      ],
      {
        vue,
        "@/shared/api/client": {
          apiFetch: async (url, opts) => {
            if (String(url).includes("/reconfigure")) {
              reconfigSubmissions.push(opts?.body);
              return { message: "已重载", preserved_api_key: true, deployment: tProps.deployment };
            }
            return QWEN4_BASALT_RECIPE;
          }
        },
        "@/shared/stores/uiStore": { useUiStore: () => vue.reactive({ privacyMask: false, notify() {} }) },
        "@/shared/utils/format": formatUtil,
        "./tuningVoice": { canUseVoiceLibrary: () => false, persistedVoice: () => undefined },
        "../playground/audioCapabilities": {
          audioCapabilities: () => ({}),
          deploymentAudioProtocol: () => "openai-chat",
          validSpeaker: () => true
        },
        "../recipes/vramEstimate": vramEstimate,
        "../recipes/useVramMatrix": {
          useVramMatrix: () => ({ result: fakeReconfigEst, loading: vue.ref(false), error: vue.ref(""), retry() {} }),
          describeEstimate: () => "按模型结构估算"
        },
        "../recipes/nodeSource": nodeSource
      },
      { defineProps: () => tProps, defineEmits: () => () => {} }
    ));
    assert.equal(modal.engineBadgeLabel.value, "Basalt Blackwell 引擎");
    assert.equal(modal.isBasaltDeployment.value, true);
    modal.activeTab.value = "reconfigure";
    modal.reconfigBasaltVariant.value = "MXFP8";
    modal.reconfigBasaltDrafter.value = "off";
    modal.reconfigBasaltPleIo.value = "direct";
    assert.equal(modal.reconfigDirty.value, true);
    assert.equal(modal.reconfigBlocked.value, false);
    await modal.handleSave();
    assert.equal(reconfigSubmissions.length, 1);
    assert.equal(reconfigSubmissions[0].params.basalt_variant, "MXFP8");
    assert.equal(reconfigSubmissions[0].params.basalt_drafter, "off");
    assert.equal(reconfigSubmissions[0].params.basalt_ple_io, "direct");
  } finally {
    tuningScope.stop();
  }

  const dashSrc = readSrc("features/dashboard/DashboardPage.vue");
  assert.match(dashSrc, /basalt:\s*["']Basalt Blackwell 引擎["']/);

  // 5H. 前端 6 处写死配方总数全部同步为 144 款（零 136 款残留）
  for (const rel of [
    "features/auth/LoginPage.vue",
    "features/onboarding/CommandPaletteModal.vue",
    "features/onboarding/KeyboardShortcutsModal.vue",
    "features/recipes/RecipesPage.vue",
    "features/recipes/recipeGuide.ts",
    "features/settings/MigrationCommandPanel.vue"
  ]) {
    const content = readSrc(rel);
    assert.doesNotMatch(content, /136\s*款/, `${rel} 不得残留 136 款`);
    assert.match(content, /144\s*款/, `${rel} 必须同步为 144 款`);
  }
});
