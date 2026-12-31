// S85 Strata 稀疏大专家三联账前端交互、内存硬拦截、禁混部与文案同步专项回归测试
import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import * as vue from "vue";
import * as formatUtil from "../src/shared/utils/format.ts";
import * as gpuTiers from "../src/shared/utils/gpuTiers.ts";
import * as vramEstimate from "../src/features/recipes/vramEstimate.ts";
import * as nodeSource from "../src/features/recipes/nodeSource.ts";
import * as deployDiagnostics from "../src/features/recipes/deployDiagnostics.ts";
import {
  iconProxy,
  iconStub,
  loadSfcSetup,
  loadTs,
  passthroughComponent,
  readSrc,
  renderSfcWithSetup
} from "./s54-setup.js";

const REPO_ROOT = new URL("../../", import.meta.url);
const readRepo = (rel) => readFileSync(new URL(rel, REPO_ROOT), "utf8");
const recipeGuide = loadTs("features/recipes/recipeGuide.ts", { "./vramEstimate": vramEstimate });

const NEMOCHONK_RECIPE = {
  id: "model-nemochonk-nano-95b-strata",
  name: "NemoChonk Nano 95B-A7B Strata（L4 实测 57~67 词元/秒 · 稀疏大专家）",
  category: "llm",
  builtin: true,
  description: "95B-A6.7B 稀疏大专家，常规需 34 GiB 内存、低内存 28 GiB，整卡独占。",
  default_gpu: "L4-24GB",
  estimated_vram_gb: 20.4,
  default_vram_gb: 20.4,
  estimated_disk_gb: 39,
  estimated_ram_gb: 34,
  min_ram_gb: 28,
  supports_low_ram: true,
  exclusive_gpu: true,
  model_repo: "ISTA-DASLab/NemoChonk-Nano-95B-A7B-Preview-GSQ-RCO-GGUF",
  license_name: "Mistral 5 Ecosystem Open-Weight License",
  params_b: 95.2,
  default_quant: "GSQ-RCO-IQ2_S",
  workflow_json: {
    engine: "strata",
    strata_family: "nemochonk",
    strata_variant: "GSQ-RCO-IQ2_S",
    min_ram_gb: 34,
    low_ram_min_gb: 28,
    low_ram_mode: "auto",
    l4_speed_source: "measured",
    l4_speed_label: "L4-24GB 真机实测 57～67 词元/秒",
    vram_ledger: "热专家池+常驻主干 18.6G + KV 0.8G + 开销 1.0G"
  },
  extracted_params: [
    { key: "ctx_size", label: "上下文窗口大小", type: "number", default: 32768 },
    { key: "kv_cache_type", label: "KV 缓存量化精度", type: "select", default: "q8_0", options: ["q8_0", "int8", "q4_0"] },
    { key: "low_ram_mode", label: "低内存专家映射模式", type: "select", default: "auto", options: ["auto", "on", "off"] },
    { key: "spec_mode", label: "投机解码模式", type: "select", default: "off", options: ["off", "auto", "dmtp5"] }
  ]
};

const QWEN38_RECIPE = {
  id: "model-qwen38-flash-next-125b-strata",
  name: "Qwen3.8-Flash-Next 125B Strata（GSQ-RCO IQ2_XS · 百亿稀疏旗舰）",
  category: "llm",
  builtin: true,
  description: "通义千问 3.8 Flash Next 125B 稀疏专家，常规需 46 GiB 内存、低内存 28 GiB。",
  default_gpu: "A100-40GB",
  estimated_vram_gb: 34.0,
  default_vram_gb: 34.0,
  estimated_disk_gb: 78,
  estimated_ram_gb: 46,
  min_ram_gb: 28,
  supports_low_ram: true,
  exclusive_gpu: true,
  model_repo: "ISTA-DASLab/Qwen3.8-Flash-Next-GSQ-RCO-GGUF",
  license_name: "Qwen Community License 1.0",
  params_b: 125.0,
  default_quant: "IQ2_XS",
  workflow_json: {
    engine: "strata",
    strata_family: "qwen38",
    strata_variant: "IQ2_XS",
    min_ram_gb: 46,
    low_ram_min_gb: 28,
    companion_disk_gb: 7.5,
    table_disk_gb: 28.8,
    low_ram_mode: "auto"
  },
  extracted_params: [
    { key: "ctx_size", label: "上下文窗口大小", type: "number", default: 32768 },
    { key: "low_ram_mode", label: "低内存专家映射模式", type: "select", default: "auto", options: ["auto", "on", "off"] }
  ]
};

const REGULAR_VLLM_RECIPE = {
  id: "model-qwen4-35b-fp8",
  name: "Qwen4-35B-A3B FP8（轻量对话主力）",
  category: "llm",
  builtin: true,
  description: "常规 vLLM 对话配方，无额外主机大内存门槛。",
  default_gpu: "A100-40GB",
  estimated_vram_gb: 35.0,
  default_vram_gb: 35.0,
  estimated_disk_gb: 38,
  model_repo: "Qwen/Qwen4-35B-A3B-FP8",
  license_name: "Apache-2.0",
  params_b: 35,
  default_quant: "fp8",
  workflow_json: { engine: "vllm", quantization: "fp8" },
  extracted_params: []
};

// =========================================================================
// 1. 估算、标签与筛选层（vramEstimate.ts & useRecipeFilters.ts & gpuTiers.ts）
// =========================================================================

test("S85-01：Strata 引擎判定、系统内存门禁、六档典型内存过滤与多关键词检索", () => {
  assert.equal(vramEstimate.isStrataRecipe(NEMOCHONK_RECIPE), true);
  assert.equal(vramEstimate.isStrataRecipe(REGULAR_VLLM_RECIPE), false);

  // 量化标签与短标对齐
  assert.match(vramEstimate.formatQuantLabel("GSQ-RCO-IQ2_S"), /Strata/);
  assert.match(vramEstimate.formatQuantLabel("CHiPS-Compact"), /Strata/);
  assert.match(vramEstimate.formatQuantLabel("IQ2_XS"), /Strata/);
  assert.equal(vramEstimate.formatCompactQuantTag("GSQ-RCO-IQ2_S"), "GSQ-RCO-IQ2_S");
  assert.equal(vramEstimate.formatCompactQuantTag("CHiPS-Compact"), "CHiPS-Compact");
  assert.equal(vramEstimate.formatCompactQuantTag("IQ2_XS"), "IQ2_XS");

  // 能力微标包含混合分层
  const badges = vramEstimate.extractRecipeCapabilityBadges(NEMOCHONK_RECIPE).map((b) => b.label);
  assert.ok(badges.includes("混合分层"), `应包含混合分层徽标，实际：${badges.join(",")}`);

  // 典型内存同源核对（与后端 specs.go 一致）
  const ramByTier = new Map(vramEstimate.CANONICAL_GPU_VRAM_TIERS.map((t) => [t.tier, t.typicalRamGb]));
  assert.equal(ramByTier.get("T4-16GB"), 12.0);
  assert.equal(ramByTier.get("L4-24GB"), 50.0);
  assert.equal(ramByTier.get("A100-40GB"), 80.0);
  assert.equal(ramByTier.get("A100-80GB"), 160.0);
  assert.equal(ramByTier.get("H100-80GB"), 160.0);
  assert.equal(ramByTier.get("G4-Blackwell-96GB"), 170.0);

  for (const spec of gpuTiers.GPU_TIER_SPECS) {
    assert.equal(spec.typicalRamGb, ramByTier.get(spec.tier), `${spec.tier} 典型内存必须与 vramEstimate 同源`);
  }

  // 绝不把需 34~46 GiB 内存的 Strata 配方推给 12 GiB 内存 T4（即使显存人为设低也不得推给 T4）
  assert.equal(vramEstimate.matchesRecipeGpuTier({ ...NEMOCHONK_RECIPE, estimated_vram_gb: 10, default_vram_gb: 10 }, "t4"), false);
  assert.equal(vramEstimate.matchesRecipeGpuTier(NEMOCHONK_RECIPE, "l4"), true);
  assert.equal(vramEstimate.matchesRecipeGpuTier(QWEN38_RECIPE, "a100"), true);

  // evaluateRamGuard 三态门禁
  const blocked = vramEstimate.evaluateRamGuard({
    availRamGb: 16,
    totalRamGb: 16,
    estimatedRamGb: 34,
    minRamGb: 28,
    supportsLowRam: true,
    lowRamMode: "auto"
  });
  assert.equal(blocked.blocked, true);
  assert.equal(blocked.level, "blocked");

  const autoSwitched = vramEstimate.evaluateRamGuard({
    availRamGb: 35, // 35 * 0.9 = 31.5 GiB，低于 34 但高于 28
    totalRamGb: 40,
    estimatedRamGb: 34,
    minRamGb: 28,
    supportsLowRam: true,
    lowRamMode: "auto"
  });
  assert.equal(autoSwitched.blocked, false);
  assert.equal(autoSwitched.autoSwitched, true);
  assert.equal(autoSwitched.ramModeUsed, "low_ram");
  assert.equal(autoSwitched.level, "tight");

  const strictOffBlocked = vramEstimate.evaluateRamGuard({
    availRamGb: 35,
    totalRamGb: 40,
    estimatedRamGb: 34,
    minRamGb: 28,
    supportsLowRam: true,
    lowRamMode: "off"
  });
  assert.equal(strictOffBlocked.blocked, true);

  // useRecipeFilters：系统内存不足阻断 + 搜索支持 strata / 95B / 125B / NemoChonk / Qwen3.8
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
    const recipesRef = vue.ref([NEMOCHONK_RECIPE, QWEN38_RECIPE, REGULAR_VLLM_RECIPE]);
    const lowRamL4Node = vue.ref({
      id: "node-low-ram",
      name: "低内存自有 L4",
      source_type: "ssh",
      gpu_type: "L4-24GB",
      vram_total_gb: 24,
      vram_used_gb: 0,
      ram_total_gb: 24,
      ram_avail_gb: 20,
      ram_observed: true
    });
    const selectedId = vue.ref("node-low-ram");
    const filters = scope.run(() => useRecipeFiltersMod.useRecipeFilters(recipesRef, lowRamL4Node, selectedId));

    // 显存 20.4 <= 24 * 0.92(22.08) 够用，但系统内存安全可用仅 18 GiB < 28 GiB，必须返回 blocked + 系统内存不足
    const fit = filters.getVramFit(NEMOCHONK_RECIPE);
    assert.equal(fit.fits, false);
    assert.equal(fit.level, "blocked");
    assert.match(fit.label, /系统内存不足/);

    // 换大内存节点后立即放行
    lowRamL4Node.value = { ...lowRamL4Node.value, ram_total_gb: 64, ram_avail_gb: 56 };
    const fitOk = filters.getVramFit(NEMOCHONK_RECIPE);
    assert.equal(fitOk.fits, true);

    // 搜索索引覆盖 strata / 95B / 125B / NemoChonk / Qwen3.8
    for (const [kw, expectIds] of [
      ["strata", ["model-nemochonk-nano-95b-strata", "model-qwen38-flash-next-125b-strata"]],
      ["95B", ["model-nemochonk-nano-95b-strata"]],
      ["125B", ["model-qwen38-flash-next-125b-strata"]],
      ["NemoChonk", ["model-nemochonk-nano-95b-strata"]],
      ["Qwen3.8", ["model-qwen38-flash-next-125b-strata"]]
    ]) {
      filters.controls.searchQuery.value = kw;
      // 直接触发同步搜索效果：绕过 120ms 防抖用 handlePickCapability 复用搜索路径
      filters.handlePickCapability(kw);
      const ids = filters.filteredRecipes.value.map((r) => r.id);
      for (const id of expectIds) {
        assert.ok(ids.includes(id), `搜索「${kw}」应命中 ${id}，实际：${ids.join(",")}`);
      }
    }
  } finally {
    scope.stop();
  }
});

// =========================================================================
// 2. RecipeCard.vue：Strata 三联读数与徽标 vs 普通老配方零打扰
// =========================================================================

test("S85-02：RecipeCard 针对 Strata 渲染混合分层徽标与显存/内存/磁盘三联读数，普通配方保持原样", async () => {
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
      referenceVramGb: 40,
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
          "titleParts", "capabilityBadges", "isAsrRecipe", "isFlagship", "isStrata",
          "ramBounds", "showRamTriple", "compactQuantTag", "l4Meta",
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

  const strataHtml = await renderCard(NEMOCHONK_RECIPE);
  assert.match(strataHtml, /Strata 混合分层/, "Strata 卡片必须展示混合分层徽标");
  assert.match(strataHtml, /data-testid="strata-triple-specs"/, "Strata 卡片必须渲染三联资源读数");
  assert.match(strataHtml, /<dt>显存<\/dt>/);
  assert.match(strataHtml, /<dt>内存<\/dt>/);
  assert.match(strataHtml, /<dt>磁盘<\/dt>/);
  assert.match(strataHtml, /34 GB/, "应展示常规系统内存门槛 34 GB");
  assert.match(strataHtml, /低至 28G/, "支持低内存时应提示最低门槛");

  const regularHtml = await renderCard(REGULAR_VLLM_RECIPE);
  assert.doesNotMatch(regularHtml, /Strata 混合分层/, "普通配方不得出现 Strata 徽标");
  assert.doesNotMatch(regularHtml, /data-testid="strata-triple-specs"/, "普通配方不得切为三联内存读数");
  assert.match(regularHtml, /<dt>精度<\/dt>/, "普通配方应保留原显存/磁盘/精度布局");
});

// =========================================================================
// 3. DeployWizardModal.vue：三联预检、系统内存硬拦截、禁 Strata 同卡混部与 low_ram_mode
// =========================================================================

test("S85-03：DeployWizardModal 节点内存下拉、系统内存硬拦截、强制禁 Strata 同卡混部与 low_ram_mode 透传", async () => {
  const submittedBodies = [];
  const estimateRef = vue.ref({
    required_vram_gb: 20.4,
    required_ram_gb: 34,
    low_ram_min_gb: 28,
    ram_mode_used: "resident",
    estimated_disk_gb: 78,
    disk_limit_gb: 195,
    disk_exceeded: false,
    estimate_basis: "architecture",
    breakdown: { weights_gb: 18.6, kv_cache_gb: 0.8, runtime_overhead_gb: 1.0 },
    disk_breakdown: { weights_gb: 40.5, table_gb: 28.8, companion_gb: 7.5, engine_gb: 1.2 },
    node_capacities: [
      {
        node_id: "node-l4-busy",
        total_vram_gb: 22.49,
        occupied_vram_gb: 6.0,
        replace_occupied_vram_gb: 0,
        active_deployments: 1,
        lock_holder: "",
        required_vram_gb: 20.4,
        disk_limit_gb: 160,
        allow_force_override: true,
        ram_total_gb: 52,
        ram_avail_gb: 48,
        ram_observed: true,
        required_ram_gb: 34,
        coexist_blocked_reason: "Strata 需整卡独占，禁止与已有活跃部署混部",
        exclusive_gpu: true
      },
      {
        node_id: "node-low-ram",
        total_vram_gb: 22.49,
        occupied_vram_gb: 0,
        replace_occupied_vram_gb: 0,
        active_deployments: 0,
        lock_holder: "",
        required_vram_gb: 20.4,
        disk_limit_gb: 160,
        allow_force_override: true,
        ram_total_gb: 16,
        ram_avail_gb: 14,
        ram_observed: true,
        required_ram_gb: 28,
        ram_block_reason: "主机系统内存不足：最低需 28.0 GiB，当前安全可用仅 12.6 GiB",
        exclusive_gpu: true
      }
    ]
  });

  const nodes = [
    {
      id: "node-l4-busy",
      name: "忙碌 L4 卡",
      source_type: "colab",
      status: "running",
      mode: "live",
      gpu_type: "L4-24GB",
      vram_total_gb: 22.49,
      ram_total_gb: 52,
      ram_avail_gb: 48,
      ram_observed: true,
      disk_total_gb: 195,
      disk_used_gb: 35
    },
    {
      id: "node-low-ram",
      name: "低内存卡",
      source_type: "ssh",
      status: "running",
      mode: "live",
      gpu_type: "L4-24GB",
      vram_total_gb: 22.49,
      ram_total_gb: 16,
      ram_avail_gb: 14,
      ram_observed: true,
      disk_total_gb: 500,
      disk_used_gb: 100
    }
  ];

  const props = vue.reactive({
    open: true,
    recipe: NEMOCHONK_RECIPE,
    nodes,
    nodesUpdatedAt: 100,
    nodesRequestedAt: 90,
    activeDeployments: [
      { id: "dep-old", node_id: "node-l4-busy", mode: "live", status: "running", model_name: "old-llm", recipe_name: "旧模型" }
    ],
    preferredNodeId: "node-l4-busy"
  });

  const scope = vue.effectScope();
  try {
    const wizard = scope.run(() => loadSfcSetup(
      "features/recipes/DeployWizardModal.vue",
      [
        "ui", "isStrata", "strataConfigParams", "formParams", "estimateRequest", "estimate",
        "onlineNodes", "selectedNodeId", "chosenNode", "chosenNodeBusyModel", "capacity",
        "capacityById", "coexistBlockedReason", "canCoexistOnBusyNode", "coexistBlockedByExclusive",
        "busyStrategy", "confirmReplaceBusy", "vramStatus", "vramSegments", "chosenVramGuard",
        "ramStatus", "ramBlocked", "diskBreakdown", "diskMeterPercent", "effectiveDiskGb",
        "effectiveTotalNeededGb", "dynamicVramGb", "chosenNodeIsSsh", "chosenNodeEndpoint",
        "chosenNodeDiskBudget", "blockedByVram", "vramOnlyBlocked", "diskBlocked",
        "allowForceOverrideForChosen", "hardwareBlocked", "chosenNodeLocked", "chosenNodeLockHolder",
        "confirmLockedNode", "needsLockedConfirm", "needsReplaceConfirm", "blockedByKey",
        "fixedState", "fixedUnavailable", "fixedModelName", "requestFixedKey", "confirmShare",
        "needsHfToken", "hasEffectiveHfToken", "savedHfTokenInfo", "hfTokenInput", "saveHfToken",
        "quantParam", "contextParam", "vllmAccelSummary", "vllmAccelParams", "uncensoredLoraInfo",
        "uncensoredLoraEnabled", "otherParams", "advancedOpen", "deploying", "deployError",
        "deployResult", "successHostNode", "mustReselectNode", "idleFitNode", "loading", "estimateError",
        "formatNodeOption", "chooseNode", "switchToLowRamMode", "handleSubmit", "goRacer", "retry", "forceOverride"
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
              return { id: "dep-new", recipe_name: NEMOCHONK_RECIPE.name, status: "starting", node_id: opts?.body?.node_id, mode: "live" };
            }
            return {};
          }
        },
        "@/shared/stores/uiStore": { useUiStore: () => vue.reactive({ privacyMask: false, notify() {} }) },
        "@/shared/stores/draftStore": { useDraftStore: () => ({ setRacerDraft() {}, setPlaygroundDraft() {} }) },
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

    // 等待固定密钥查询结束
    await new Promise((r) => setTimeout(r, 20));
    await vue.nextTick();

    // 1. 节点下拉项显示显存与内存读数
    const optText = wizard.formatNodeOption(wizard.onlineNodes.value.find((n) => n.id === "node-l4-busy"));
    assert.match(optText, /22\.5G显存 · 52G内存/, `下拉项应展示显存与内存，实际：${optText}`);

    // 2. low_ram_mode 传入估算矩阵
    assert.equal(wizard.estimateRequest.value.low_ram_mode, "auto");
    wizard.switchToLowRamMode();
    assert.equal(wizard.formParams.low_ram_mode, "on");
    assert.equal(wizard.estimateRequest.value.low_ram_mode, "on");
    wizard.formParams.low_ram_mode = "auto";

    // 3. Strata 忙碌卡强制禁止同卡混部（置灰禁用 + 原因 + 默认切替换）
    assert.equal(wizard.canCoexistOnBusyNode.value, false, "Strata 忙碌卡必须禁止同卡混部");
    assert.match(wizard.coexistBlockedReason.value, /整卡独占|禁止/, "必须给出清晰的禁混部中文原因");
    assert.equal(wizard.busyStrategy.value, "replace", "忙碌卡默认策略必须切到替换旧模型");

    // 即使手动篡改为 coexist，也必须继续拦截提交！
    wizard.busyStrategy.value = "coexist";
    assert.equal(wizard.coexistBlockedByExclusive.value, true);
    await wizard.handleSubmit();
    assert.equal(submittedBodies.length, 0, "Strata 处于禁混部态时严禁触发部署请求");

    // 真实渲染 HTML 检查三联进度条、禁混部 disabled 属性与磁盘查表明细
    wizard.busyStrategy.value = "replace";
    const busyHtml = await renderSfcWithSetup(
      "features/recipes/DeployWizardModal.vue",
      {
        ...wizard,
        ...props,
        ...formatUtil,
        ...vramEstimate,
        ...nodeSource,
        describeEstimate: () => "按模型结构估算",
        safeHref: (u) => u || "",
        emit: () => {}
      },
      props,
      {
        ModalDialog: passthroughComponent("ModalDialog"),
        DeploySuccessView: passthroughComponent("DeploySuccessView"),
        FixedKeySwitch: passthroughComponent("FixedKeySwitch"),
        RouterLink: passthroughComponent("RouterLink"),
        AlertTriangle: iconStub, ArrowRight: iconStub, CheckCircle2: iconStub, ChevronDown: iconStub,
        ChevronUp: iconStub, HardDrive: iconStub, Layers: iconStub, RefreshCw: iconStub,
        Rocket: iconStub, Server: iconStub, ShieldCheck: iconStub, SlidersHorizontal: iconStub, Zap: iconStub
      }
    );
    assert.match(busyHtml, /显存（热专家池）/, "Strata 向导应标出热专家池显存账");
    assert.match(busyHtml, /data-testid="strata-ram-budget"/, "Strata 向导必须渲染系统内存预检进度条");
    assert.match(busyHtml, /系统内存（冷专家池）/, "必须标出冷专家池系统内存账");
    assert.match(busyHtml, /外置查表 28\.8 GB/, "必须渲染磁盘查表明细");
    assert.match(busyHtml, /disabled=""[^>]*>[\s\S]{0,200}同卡混部（保留旧模型）|同卡混部（保留旧模型）[\s\S]{0,200}整卡独占/, "同卡混部按钮必须置灰并展示禁混部原因");

    // 4. 切换到低内存节点：触发系统内存硬拦截，严禁提交（即使勾选 forceOverride 也不得绕过）
    wizard.chooseNode("node-low-ram");
    await vue.nextTick();
    assert.equal(wizard.ramBlocked.value, true, "低内存节点必须触发系统内存硬拦截");
    assert.equal(wizard.blockedByVram.value, true, "系统内存硬拦截必须阻断提交");
    wizard.forceOverride.value = true;
    await wizard.handleSubmit();
    assert.equal(submittedBodies.length, 0, "系统内存不足硬拦截下严禁发出部署请求");

    // 5. 切回大内存 L4 勾选替换确认，提交应携带 low_ram_mode
    wizard.chooseNode("node-l4-busy");
    await vue.nextTick();
    wizard.busyStrategy.value = "replace";
    wizard.confirmReplaceBusy.value = true;
    wizard.formParams.low_ram_mode = "on";
    await wizard.handleSubmit();
    assert.equal(submittedBodies.length, 1);
    assert.equal(submittedBodies[0].params.low_ram_mode, "on");
    assert.equal(submittedBodies[0].replace_existing, true);
  } finally {
    scope.stop();
  }
});

// =========================================================================
// 4. VramMatrixModal.vue & ModelCompareDrawer.vue 真实渲染验证
// =========================================================================

test("S85-04：VramMatrixModal 与 ModelCompareDrawer 完整渲染 Strata 混合分层说明、逐卡内存拦截与 RAM 对照行", async () => {
  const StatusBadgeStub = vue.defineComponent({
    name: "StatusBadge",
    props: ["label", "tone", "dot", "size"],
    render() { return vue.h("span", { class: "badge-stub" }, this.label); }
  });

  // 4A. VramMatrixModal
  const fakeMatrixResult = vue.ref({
    estimate_basis: "architecture",
    required_vram_gb: 34.0,
    required_ram_gb: 46.0,
    low_ram_min_gb: 28.0,
    ram_mode_used: "resident",
    estimated_disk_gb: 78.0,
    disk_limit_gb: 195.0,
    disk_exceeded: false,
    recommended_gpu: "A100-40GB",
    advice: "推荐优先选用 A100-40GB",
    input: { quantization: "IQ2_XS" },
    breakdown: { weights_gb: 31.6, kv_cache_gb: 1.2, runtime_overhead_gb: 1.2 },
    disk_breakdown: { weights_gb: 40.5, table_gb: 28.8, companion_gb: 7.5, engine_gb: 1.2 },
    tiers: [
      {
        gpu_type: "T4-16GB",
        label: "NVIDIA T4",
        vram_gb: 16,
        usable_vram_gb: 15,
        cu_per_hour: 1.32,
        vram_percent: 112.0,
        headroom_gb: -1.8,
        status: "blocked",
        reason: "主机系统内存不足：最低需 28.0 GiB",
        typical_ram_gb: 12,
        ram_percent: 233.3,
        ram_blocked: true,
        ram_reason: "主机系统内存不足"
      },
      {
        gpu_type: "A100-40GB",
        label: "NVIDIA A100",
        vram_gb: 40,
        usable_vram_gb: 39.59,
        cu_per_hour: 11.77,
        vram_percent: 85.9,
        headroom_gb: 5.59,
        status: "safe",
        reason: "常规常驻就绪",
        typical_ram_gb: 80,
        ram_percent: 57.5,
        ram_blocked: false,
        ram_reason: "常规内存常驻模式就绪"
      }
    ]
  });

  const matrixProps = vue.reactive({ open: true, initial: QWEN38_RECIPE });
  const scope1 = vue.effectScope();
  try {
    const setup = scope1.run(() => loadSfcSetup(
      "features/recipes/VramMatrixModal.vue",
      [
        "QUICK_PRESETS", "form", "recipe", "quantParam", "contextParam", "lowRamParam",
        "isStrata", "quantOptions", "matrixRequest", "result", "loading", "errorText",
        "retry", "applyPreset", "tierStatusMeta", "formatTierShortTitle", "goRaceForTier"
      ],
      {
        vue,
        "vue-router": { useRouter: () => ({ push() {} }) },
        "@/shared/stores/draftStore": { useDraftStore: () => ({ setRacerDraft() {} }) },
        "./vramEstimate": vramEstimate,
        "./useVramMatrix": {
          useVramMatrix: () => ({ result: fakeMatrixResult, loading: vue.ref(false), error: vue.ref(""), retry() {} }),
          describeEstimate: () => "按模型结构估算"
        }
      },
      { withDefaults: (d) => d, defineProps: () => matrixProps, defineEmits: () => () => {} }
    ));
    const html = await renderSfcWithSetup(
      "features/recipes/VramMatrixModal.vue",
      { ...setup, ...matrixProps, ...vramEstimate, describeEstimate: () => "按模型结构估算", emit: () => {} },
      matrixProps,
      {
        ModalDialog: passthroughComponent("ModalDialog"),
        StatusBadge: StatusBadgeStub,
        AlertTriangle: iconStub, ArrowRight: iconStub, Calculator: iconStub,
        CheckCircle2: iconStub, Cpu: iconStub, HardDrive: iconStub, ShieldAlert: iconStub
      }
    );
    assert.match(html, /热专家驻留显存 \+ 冷专家常驻内存 \+ 查表放固态盘/, "矩阵顶部必须注明 Strata 三层架构说明");
    assert.match(html, /系统内存账（冷专家池）/, "矩阵总览必须呈现系统内存账");
    assert.match(html, /固态盘查表 28\.8G/, "矩阵磁盘卡片应展示固态盘查表明细");
    assert.match(html, /data-testid="tier-ram-meter"/, "六档卡片必须展示系统内存占用条");
    assert.match(html, /内存超限拦截/, "T4 内存不足卡片必须展示内存超限拦截态");
  } finally {
    scope1.stop();
  }

  // 4B. ModelCompareDrawer
  async function renderCompare(models) {
    const compareProps = vue.reactive({ open: true, models, maxActiveVramGb: 40, maxActiveRamGb: 50 });
    const scope2 = vue.effectScope();
    try {
      const setup = scope2.run(() => loadSfcSetup(
        "features/recipes/ModelCompareDrawer.vue",
        [
          "MAX_COLAB_DISK_GB", "hasAnyRamRequirement", "isRamExceededForCompare",
          "resolveModalityMeta", "evaluateFit", "compareTierBadgeClass", "compareCommercialBadgeClass",
          "minVramId", "maxParamId", "gridColsClass"
        ],
        { vue, "./vramEstimate": vramEstimate, "./recipeGuide": recipeGuide },
        { withDefaults: (d) => d, defineProps: () => compareProps, defineEmits: () => () => {} }
      ));
      return await renderSfcWithSetup(
        "features/recipes/ModelCompareDrawer.vue",
        { ...setup, ...compareProps, ...vramEstimate, ...recipeGuide, emit: () => {} },
        compareProps,
        {
          ModalDialog: passthroughComponent("ModalDialog"),
          StatusBadge: StatusBadgeStub,
          ArrowRight: iconStub, Cpu: iconStub, Flame: iconStub, HardDrive: iconStub,
          Layers: iconStub, Rocket: iconStub, Scale: iconStub, Trash2: iconStub, X: iconStub
        }
      );
    } finally {
      scope2.stop();
    }
  }

  const withStrataHtml = await renderCompare([QWEN38_RECIPE, REGULAR_VLLM_RECIPE]);
  assert.match(withStrataHtml, /data-testid="compare-ram-row"/, "含系统内存门槛模型时必须渲染 RAM 对照行");
  assert.match(withStrataHtml, /预计系统内存（RAM）/);
  assert.match(withStrataHtml, /46 GiB/);
  assert.match(withStrataHtml, /常规内存即可/);

  const withoutStrataHtml = await renderCompare([REGULAR_VLLM_RECIPE]);
  assert.doesNotMatch(withoutStrataHtml, /data-testid="compare-ram-row"/, "全部为常规模型时不应冗余展示 RAM 对照行");
});

// =========================================================================
// 5. PoolNodesSection.vue：全在线节点统一渲染系统内存 + 磁盘副遥测栏
// =========================================================================

test("S85-05：PoolNodesSection 云端协作卡与自有主机统一展示系统内存（含规格估算标识）与磁盘副遥测栏", async () => {
  const StatusBadgeStub = vue.defineComponent({
    name: "StatusBadge",
    props: ["label"],
    render() { return vue.h("span", this.label); }
  });
  const nodes = [
    {
      id: "colab-obs",
      name: "已观测 L4 云卡",
      source_type: "colab",
      status: "running",
      mode: "live",
      gpu_type: "L4-24GB",
      allocated_region: "JP",
      vram_total_gb: 22.49,
      vram_used_gb: 4.2,
      ram_total_gb: 53.0,
      ram_avail_gb: 42.5,
      ram_observed: true,
      disk_total_gb: 195.0,
      disk_used_gb: 65.0,
      cu_per_hour: 2.73,
      idle_seconds: 0
    },
    {
      id: "colab-est",
      name: "未观测 L4 云卡",
      source_type: "colab",
      status: "warm",
      mode: "live",
      gpu_type: "L4-24GB",
      allocated_region: "US",
      vram_total_gb: 22.49,
      vram_used_gb: 0,
      ram_total_gb: 0,
      ram_avail_gb: 0,
      ram_observed: false,
      disk_total_gb: 195.0,
      disk_used_gb: 20.0,
      cu_per_hour: 2.73,
      idle_seconds: 0
    },
    {
      id: "ssh-host",
      name: "自有大内存主机",
      source_type: "ssh",
      status: "running",
      mode: "live",
      gpu_type: "RTX-4090",
      vram_total_gb: 24.0,
      vram_used_gb: 1.5,
      ram_total_gb: 128.0,
      ram_avail_gb: 96.4,
      ram_observed: true,
      disk_total_gb: 500.0,
      disk_used_gb: 120.5,
      cu_per_hour: 0
    }
  ];
  const propsData = vue.reactive({
    nodes,
    loading: false,
    togglingNodeId: null,
    heartbeatingNodeId: null,
    startingNodeId: null,
    enableSshRestart: true,
    batchHeartbeating: false,
    deploymentsByNode: {},
    deploymentsObservedAt: 0,
    accountsReady: true,
    accounts: [],
    accountMode: "live",
    updatingMeta: false,
    clearingStopped: false,
    reconcilingIds: new Set(),
    failedCloudNodeIds: new Set(),
    accountFilterId: null,
    accountFilterLabel: "",
    initialStateFilter: "all"
  });

  const remoteNodeMod = loadTs("features/accounts/remoteNode.ts", { vue, "@/shared/utils/format": formatUtil });
  const nodeReleaseMod = loadTs("features/accounts/nodeRelease.ts", { vue, "./remoteNode": remoteNodeMod, "@/shared/utils/format": formatUtil });
  const scope = vue.effectScope();
  try {
    const setup = scope.run(() => loadSfcSetup(
      "features/accounts/PoolNodesSection.vue",
      [
        "ui", "nowMs", "nodePoints", "runtimeByNode", "balanceRunsOutBeforeExpiry",
        "sourceFilter", "stateFilter", "editingNode", "pendingLockedDeployNode", "saveMeta",
        "search", "hasFilters", "clearFilters", "isVerifiedStoppedCloud", "isAccountMissing",
        "isStoppedAccountMissing", "isAttentionNode", "canForceRemoveCloud", "stoppedNodesCount",
        "filteredNodes", "formatNodeErrorReason", "onlineFilteredNodes", "heartbeatCandidates",
        "onlineSummary", "nodeDeployments", "stoppedCloudIds", "nodeStatusMeta",
        "formatNodeMetaLine", "formatNodeRamLine", "formatNodeDiskLine", "deploymentKindLabel",
        "isDeploymentOnline", "lockedBadgeLabel", "lockedBadgeTitle", "requestDeployNode", "confirmLockedDeploy"
      ],
      {
        vue,
        "@/shared/stores/uiStore": { useUiStore: () => vue.reactive({ privacyMask: false }) },
        "@/shared/utils/format": formatUtil,
        "./nodeRelease": nodeReleaseMod,
        "./remoteNode": remoteNodeMod,
        "../recipes/nodeSource": nodeSource,
        "./useNodeAccountPoints": {
          useNodeAccountPoints: () => ({ nowMs: vue.ref(Date.now()), nodePoints: () => undefined })
        }
      },
      { withDefaults: (d) => d, defineProps: () => propsData, defineEmits: () => () => {} }
    ));

    const html = await renderSfcWithSetup(
      "features/accounts/PoolNodesSection.vue",
      { ...setup, ...propsData, ...formatUtil, ...nodeReleaseMod, ...remoteNodeMod, ...nodeSource, emit: () => {} },
      propsData,
      {
        EmptyState: passthroughComponent("EmptyState"),
        ConfirmActionModal: passthroughComponent("ConfirmActionModal"),
        PoolTelemetry: passthroughComponent("PoolTelemetry"),
        PoolNodeEditor: passthroughComponent("PoolNodeEditor"),
        GpuIllustration: passthroughComponent("GpuIllustration"),
        StatusBadge: StatusBadgeStub,
        NodeSnapshot: passthroughComponent("NodeSnapshot"),
        NodeAccountPoints: passthroughComponent("NodeAccountPoints"),
        NodeExpiryCountdown: passthroughComponent("NodeExpiryCountdown"),
        Activity: iconStub, ArrowUpRight: iconStub, Boxes: iconStub, CalendarClock: iconStub,
        Clock3: iconStub, Fingerprint: iconStub, Globe2: iconStub, HardDrive: iconStub,
        HeartPulse: iconStub, Hourglass: iconStub, ListChecks: iconStub, LoaderCircle: iconStub,
        Pencil: iconStub, Play: iconStub, PowerOff: iconStub, Rocket: iconStub, RotateCcw: iconStub,
        Search: iconStub, Server: iconStub, Terminal: iconStub, Trash2: iconStub, X: iconStub
      }
    );

    const bars = html.match(/data-testid="node-ram-disk-bar"/g) || [];
    assert.equal(bars.length, 3, "三张在线卡（2 云卡 + 1 自有主机）均必须渲染系统内存与磁盘副遥测栏");
    assert.match(html, /42\.5 \/ 53\.0 GiB/, "已观测云卡应展示实测可用/总系统内存");
    assert.match(html, /约 50 GiB（规格估算）/, "未观测云卡应按规格估算展示并标注（规格估算）");
    assert.match(html, /96\.4 \/ 128\.0 GiB/, "自有主机应展示实测系统内存");
    assert.match(html, /65\.0 \/ 195\.0 GB/, "云端协作卡应统一展示磁盘已用/总量");
  } finally {
    scope.stop();
  }
});

// =========================================================================
// 6. TuningReconfigureModal、ModelSpeedReadout、DashboardPage 与 deployDiagnostics
// =========================================================================

test("S85-06：调优弹窗 Strata 徽标与 low_ram_mode 重配、测速标签、仪表盘映射与 Strata 诊断规则", async () => {
  // 6A. TuningReconfigureModal
  const reconfigSubmissions = [];
  const fakeReconfigEst = vue.ref({
    estimate_basis: "architecture",
    required_vram_gb: 20.4,
    required_ram_gb: 34,
    ram_mode_used: "resident",
    estimated_disk_gb: 39,
    disk_limit_gb: 160,
    disk_exceeded: false,
    node_capacities: [
      {
        node_id: "node-1",
        total_vram_gb: 22.49,
        occupied_vram_gb: 0,
        required_vram_gb: 20.4,
        disk_limit_gb: 160,
        allow_force_override: true,
        ram_total_gb: 40,
        ram_avail_gb: 35,
        ram_observed: true,
        required_ram_gb: 34,
        ram_block_reason: "主机系统内存不足：常规常驻模式需 34.0 GiB（安全可用 31.5 GiB），请切 low_ram_mode=on"
      }
    ]
  });

  const scope = vue.effectScope();
  try {
    const props = vue.reactive({
      open: true,
      deployment: {
        id: "dep-strata-1",
        node_id: "node-1",
        recipe_id: NEMOCHONK_RECIPE.id,
        model_name: NEMOCHONK_RECIPE.model_repo,
        engine_type: "strata",
        tuning_protocol: "openai-chat",
        context_param_key: "ctx_size",
        params: { ctx_size: 32768, low_ram_mode: "off" }
      },
      hostNode: { id: "node-1", name: "L4 卡", source_type: "colab", gpu_type: "L4-24GB", ram_total_gb: 40, ram_avail_gb: 35, ram_observed: true }
    });
    const modal = scope.run(() => loadSfcSetup(
      "features/deployments/TuningReconfigureModal.vue",
      [
        "activeTab", "engineBadgeLabel", "isStrataDeployment", "lowRamModeOptions",
        "reconfigLowRamMode", "reconfigRamCheck", "reconfigRamBlocked", "reconfigBlocked",
        "reconfigDirty", "estimateRequest", "handleSave"
      ],
      {
        vue,
        "@/shared/api/client": {
          apiFetch: async (url, opts) => {
            if (String(url).includes("/reconfigure")) {
              reconfigSubmissions.push(opts?.body);
              return { message: "已重载", preserved_api_key: true, deployment: props.deployment };
            }
            return NEMOCHONK_RECIPE;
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
      { defineProps: () => props, defineEmits: () => () => {} }
    ));

    assert.equal(modal.engineBadgeLabel.value, "Strata 混合分层引擎");
    modal.activeTab.value = "reconfigure";
    await vue.nextTick();
    assert.deepEqual([...modal.lowRamModeOptions.value], ["auto", "on", "off"]);
    assert.equal(modal.reconfigRamBlocked.value, true, "原位重配系统内存不足必须阻断");
    assert.equal(modal.reconfigBlocked.value, true);

    // 切换 low_ram_mode=on 且后端放行后提交应带 low_ram_mode: "on"
    modal.reconfigLowRamMode.value = "on";
    assert.equal(modal.estimateRequest.value.low_ram_mode, "on");
    fakeReconfigEst.value = {
      ...fakeReconfigEst.value,
      required_ram_gb: 28,
      ram_mode_used: "low_ram",
      node_capacities: [
        { ...fakeReconfigEst.value.node_capacities[0], required_ram_gb: 28, ram_block_reason: "" }
      ]
    };
    await vue.nextTick();
    assert.equal(modal.reconfigRamBlocked.value, false);
    assert.equal(modal.reconfigBlocked.value, false);
    await modal.handleSave();
    assert.equal(reconfigSubmissions.length, 1);
    assert.equal(reconfigSubmissions[0].params.low_ram_mode, "on");
  } finally {
    scope.stop();
  }

  // 6B. ModelSpeedReadout：strata_metrics 与 strata_response 中文标签
  const speedScope = vue.effectScope();
  try {
    const speedProps = vue.reactive({
      liveStatus: {
        ready: true,
        deployment_id: "dep-strata-1",
        checked_at: "2026-12-28T03:00:00Z",
        inference_speed: {
          source: "strata_metrics",
          generation_tokens_per_second: 61.5,
          prompt_tokens_per_second: 820.2,
          sampled_at: "2026-12-28T03:00:00Z"
        }
      }
    });
    const speed = speedScope.run(() => loadSfcSetup(
      "features/deployments/ModelSpeedReadout.vue",
      ["sourceLabel", "fromResponse"],
      { vue, "@/shared/utils/format": formatUtil },
      { defineProps: () => speedProps }
    ));
    assert.equal(speed.sourceLabel.value, "Strata · 引擎累计均值");
    assert.equal(speed.fromResponse.value, false);

    speedProps.liveStatus = {
      ...speedProps.liveStatus,
      inference_speed: { ...speedProps.liveStatus.inference_speed, source: "strata_response" }
    };
    assert.equal(speed.sourceLabel.value, "Strata · 最近请求计时");
    assert.equal(speed.fromResponse.value, true);
  } finally {
    speedScope.stop();
  }

  // 6C. DashboardPage ENGINE_LABEL_MAP
  const dashSrc = readSrc("features/dashboard/DashboardPage.vue");
  assert.match(dashSrc, /strata:\s*["']Strata 混合分层["']/, "DashboardPage 必须映射 strata -> Strata 混合分层");

  // 6D. deployDiagnostics：Strata 三类报错识别与健康进展白名单防误报
  const hostOom = deployDiagnostics.diagnoseDeploymentLogs(
    ["FATAL: no host memory for the experts"],
    "failed"
  );
  assert.equal(hostOom?.code, "host_oom");
  assert.match(hostOom?.suggestions.join(" "), /low_ram_mode/);

  const driverOld = deployDiagnostics.diagnoseDeploymentLogs(
    ["ERROR: NVIDIA driver 535.104 is too old for Strata CUDA 12.8 runtime"],
    "failed"
  );
  assert.equal(driverOld?.code, "strata_driver_compat");

  const glibcOld = deployDiagnostics.diagnoseDeploymentLogs(
    ["strata-nemochonk: /lib/x86_64-linux-gnu/libc.so.6: version `GLIBC_2.38' not found"],
    "failed"
  );
  assert.equal(glibcOld?.code, "strata_driver_compat");

  const lutCorrupt = deployDiagnostics.diagnoseDeploymentLogs(
    ["ERROR: sha256 mismatch on engram LUT shard"],
    "failed"
  );
  assert.equal(lutCorrupt?.code, "strata_integrity");

  // 健康进展白名单：早期非致命提示后若出现 Strata 健康启动行，运行中不得误报
  const recovered = deployDiagnostics.diagnoseDeploymentLogs(
    [
      "WARNING: transient retry",
      "[Strata 配置] low_ram_mode=auto",
      "正在启动 strata-nemochonk 服务...",
      "strata-nemochonk listening on 127.0.0.1:8000"
    ],
    "starting"
  );
  assert.equal(recovered, null, "Strata 正常启动日志不得触发故障误报");
});

// =========================================================================
// 7. 141 款配方、60 份内嵌脚本与 0053 迁移文案/文档全仓一致性校验
// =========================================================================

test("S85-07：全站 141 款配方文案、分类分布、60 份脚本与 0053 迁移文档完整同步", () => {
  for (const rel of [
    "features/auth/LoginPage.vue",
    "features/onboarding/CommandPaletteModal.vue",
    "features/onboarding/KeyboardShortcutsModal.vue",
    "features/recipes/RecipesPage.vue",
    "features/settings/MigrationCommandPanel.vue"
  ]) {
    const content = readSrc(rel);
    assert.doesNotMatch(content, /116\s*款/, `${rel} 不得残留旧文案 116 款`);
    assert.doesNotMatch(content, /120\s*款/, `${rel} 不得残留旧文案 120 款`);
    assert.doesNotMatch(content, /125\s*款/, `${rel} 不得残留旧文案 125 款`);
    assert.doesNotMatch(content, /130\s*款/, `${rel} 不得残留旧文案 130 款`);
    assert.doesNotMatch(content, /136\s*款/, `${rel} 不得残留旧文案 136 款`);
    assert.match(content, /141\s*款/, `${rel} 必须更新为 141 款`);
  }

  const readme = readRepo("README.md");
  assert.doesNotMatch(readme, /130\s*款内置配方/);
  assert.doesNotMatch(readme, /136\s*款内置配方/);
  assert.match(readme, /141\s*款内置配方/);

  const addGuide = readRepo("docs/ADD_MODEL_GUIDE.md");
  assert.match(addGuide, /ExpectedBuiltinCount\s*=\s*141/);
  assert.match(addGuide, /llm=39/);
  assert.match(addGuide, /uncensored=36/);
  assert.match(addGuide, /image=25/);
  assert.match(addGuide, /video=11/);
  assert.match(addGuide, /audio=30/);
  assert.match(addGuide, /strata\.yaml/);
  assert.match(addGuide, /basalt\.yaml/);
  assert.match(addGuide, /image_l4_plus\.yaml/);
  assert.match(addGuide, /audio_l4_plus\.yaml/);

  const arch = readRepo("docs/ARCHITECTURE_V2.md");
  assert.match(arch, /141\s*款\s*YAML\s*配方/);
  assert.match(arch, /`llm`\s*39、`uncensored`\s*36、`image`\s*25、`video`\s*11、`audio`\s*30/);

  const handoff = readRepo("docs/DEVELOPER_HANDOFF.md");
  assert.match(handoff, /\*\*141 款\*\*/);
  assert.match(handoff, /共\s*60\s*份脚本/);
  assert.match(handoff, /共\s*14\s*份\s*YAML\s*清单/);
  assert.match(handoff, /basalt\.yaml/);
  assert.match(handoff, /audio_l4_plus\.yaml/);
  assert.match(handoff, /multimodal_image_quant\.py/);
  assert.match(handoff, /multimodal_comfy_graphs\.py/);
  assert.match(handoff, /multimodal_comfy_video\.py/);
  assert.match(handoff, /共\s*53\s*份迁移/);
  assert.match(handoff, /0053_node_ram_telemetry\.sql/);
  assert.match(handoff, /\*\*`0054`\*\*/);
});
