// CL64 前端 B11 + B12 全量补修回归测试（真实逻辑执行 + 响应式状态与模板守卫）
import test from "node:test";
import assert from "node:assert/strict";
import { existsSync, readFileSync } from "node:fs";
import { dirname, posix } from "node:path";
import { runInNewContext } from "node:vm";
import ts from "typescript";
import * as vue from "vue";
import { parse as parseSfc } from "vue/compiler-sfc";
import { FakeApiError, flushMicrotasks } from "./s54-setup.js";

const SRC_ROOT = new URL("../src/", import.meta.url);
const readSrc = (rel) => readFileSync(new URL(rel, SRC_ROOT), "utf8");
const stubIcon = new Proxy({}, { get: () => ({}) });

function resolveSrcRel(fromRel, spec) {
  let base = "";
  if (spec.startsWith("@/")) {
    base = spec.slice(2);
  } else if (spec.startsWith("./") || spec.startsWith("../")) {
    base = posix.normalize(posix.join(dirname(fromRel), spec));
  } else {
    return null;
  }
  for (const cand of [base, `${base}.ts`, `${base}/index.ts`]) {
    if (existsSync(new URL(cand, SRC_ROOT))) return cand;
  }
  return null;
}

function execModule(code, imports = {}, globals = {}, currentRel = "index.ts", cache = new Map()) {
  const exportsObj = {};
  const { outputText } = ts.transpileModule(code, {
    compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.CommonJS }
  });
  runInNewContext(outputText, {
    console, Date, Math, Number, String, Array, Object, Set, Map, RegExp, Error, Promise,
    URL, URLSearchParams, DOMException, Event, EventTarget, AbortController, AbortSignal,
    Blob, Uint8Array, Float32Array, DataView, ArrayBuffer, Response, Headers, TextEncoder,
    setTimeout, clearTimeout, setInterval, clearInterval,
    ...globals,
    exports: exportsObj,
    require(name) {
      if (Object.hasOwn(imports, name)) return imports[name];
      if (name === "vue") return vue;
      if (name === "lucide-vue-next") return stubIcon;
      if (name.endsWith(".css") || name.endsWith(".vue")) return {};
      const rel = resolveSrcRel(currentRel, name);
      if (rel) {
        if (cache.has(rel)) return cache.get(rel);
        const mod = execModule(readSrc(rel), imports, globals, rel, cache);
        cache.set(rel, mod);
        return mod;
      }
      throw new Error(`测试未提供依赖：${name}（来自 ${currentRel}）`);
    }
  });
  return exportsObj;
}

function loadTsModule(rel, imports = {}, globals = {}) {
  return execModule(readSrc(rel), imports, globals, rel, new Map());
}

function execSfcSetup(rel, exportNames, imports = {}, globals = {}) {
  const { descriptor } = parseSfc(readSrc(rel), { filename: rel });
  const body =
    (descriptor.scriptSetup?.content ?? "") +
    (exportNames.length ? `\nexport { ${exportNames.join(", ")} };\n` : "");
  return execModule(body, imports, globals, rel, new Map());
}

// =========================================================================
// B11 组：抢卡、显卡池/总览独占锁、错误翻译层与部署/账号细节
// =========================================================================

test("CL64 B11-02：RacerAccountPicker 不再向 G4 目标硬塞 H100，专业版账号不再误报无 H100 权限", () => {
  const src = readSrc("features/racer/RacerAccountPicker.vue");
  assert.doesNotMatch(src, /targetsWithH100Hint/);

  const gpuEligibility = loadTsModule("features/accounts/gpuEligibility.ts");
  const props = vue.reactive({
    checkedAt: Date.now(),
    accounts: [
      {
        id: "pro-1",
        alias: "主力专业号",
        status: "active",
        tier: "pro",
        role: "compute",
        cu_balance: 80,
        cu_balance_reported: true,
        active_gpu_count: 0,
        entitlements: {
          eligible_gpus: ["G4", "A100", "L4", "T4"],
          ineligible_gpus: ["H100"]
        }
      }
    ],
    gpuTargets: ["G4-Blackwell-96GB", "A100-40GB", "L4-24GB"],
    recheckIds: new Set(),
    syncingAccountIds: new Set(),
    selectedAccountIds: null,
    healthyCount: 1,
    hasZeroBalance: false,
    participatingCount: 1,
    skippedAccountCount: 0,
    isZeroAccounts: false
  });

  const scope = vue.effectScope();
  try {
    const picker = scope.run(() =>
      execSfcSetup(
        "features/racer/RacerAccountPicker.vue",
        ["choices"],
        {
          vue,
          "vue-router": { useRouter: () => ({ push() {} }) },
          "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false }) },
          "../accounts/gpuEligibility": gpuEligibility
        },
        { defineProps: () => props, defineEmits: () => () => {} }
      )
    );
    assert.deepEqual([...picker.choices.value[0].denied], [], "目标不含 H100 时不得将无 H100 权限误报到专业版账号上");
    assert.equal(picker.choices.value[0].selectable, true);
  } finally {
    scope.stop();
  }
});

test("CL64 B11-03：显卡池与总览页呈现独占锁徽章（含隐私脱敏）并对独占卡搭模型/重置加二次确认守卫", async () => {
  const emitted = [];
  const ui = vue.reactive({ privacyMask: false, notify() {} });
  const lockedNode = {
    id: "gpu-lock-1",
    name: "核心A100",
    source_type: "colab",
    status: "running",
    mode: "live",
    gpu_type: "A100-80GB",
    lock_holder: "mcp-agent-secret-run"
  };
  const propsData = vue.reactive({
    nodes: [lockedNode],
    loading: false,
    togglingNodeId: null,
    clearingStopped: false,
    reconcilingIds: new Set(),
    accounts: [],
    deploymentsByNode: {},
    initialStateFilter: "all"
  });

  const scope = vue.effectScope();
  try {
    const sec = scope.run(() =>
      execSfcSetup(
        "features/accounts/PoolNodesSection.vue",
        ["lockedBadgeLabel", "lockedBadgeTitle", "pendingLockedDeployNode", "requestDeployNode", "confirmLockedDeploy"],
        {
          vue,
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "./useNodeAccountPoints": { useNodeAccountPoints: () => ({ nowMs: vue.ref(Date.now()), nodePoints: () => undefined }) }
        },
        {
          withDefaults: (d) => d,
          defineProps: () => propsData,
          defineEmits: () => (ev, payload) => emitted.push({ ev, payload })
        }
      )
    );

    assert.match(sec.lockedBadgeLabel(lockedNode), /已独占/);
    assert.match(sec.lockedBadgeTitle(lockedNode), /mcp-agent-secret-run/);

    // 开启隐私模式后持有者名必须脱敏
    ui.privacyMask = true;
    assert.equal(sec.lockedBadgeLabel(lockedNode), "已独占");
    assert.doesNotMatch(sec.lockedBadgeTitle(lockedNode), /mcp-agent-secret-run/);

    // 独占卡点击搭模型先进入二次确认，不直接派发 deploy
    sec.requestDeployNode(lockedNode);
    assert.equal(emitted.length, 0, "独占卡未确认前不得直接触发搭模型跳转");
    assert.equal(sec.pendingLockedDeployNode.value?.id, "gpu-lock-1");
    sec.confirmLockedDeploy();
    assert.equal(emitted.length, 1);
    assert.equal(emitted[0].ev, "deploy");
  } finally {
    scope.stop();
  }

  // DashboardPage 与 NodeResetModal 亦完整接入独占锁徽章与守卫
  const dashSrc = readSrc("features/dashboard/DashboardPage.vue");
  assert.match(dashSrc, /isExclusivelyLocked/);
  assert.match(dashSrc, /pendingLockedDeployNode/);
  const resetSrc = readSrc("features/accounts/NodeResetModal.vue");
  assert.match(resetSrc, /isExclusivelyLocked/);
  assert.match(resetSrc, /lockedResetConfirmed/);
});

test("CL64 B11-04：friendlyErrors 保留简短安全英文上游线索、区分数据面与管理面 403、不误译宽泛占用词", () => {
  const { translateHttpError } = loadTsModule("shared/utils/friendlyErrors.ts");

  // 1. 未匹配的安全英文原因必须保留排障线索，不整句吞掉
  const gated = translateHttpError(403, { detail: "GatedRepoError: access to model repository is restricted" }, "", "/api/recipes/deploy");
  assert.match(gated, /GatedRepoError/, "必须保留简短安全的上游英文线索");
  assert.doesNotMatch(gated, /密钥权限作用域设置/, "管理面 /api/* 403 不得误拼网关密钥作用域提示");

  const oauthErr = translateHttpError(400, { detail: "invalid_client: OAuth client rejected" }, "", "/api/accounts/oauth");
  assert.match(oauthErr, /invalid_client/);

  // 2. 数据面 /v1/* 403 仍准确追加密钥作用域建议
  const dataPlane403 = translateHttpError(403, { detail: "当前请求被拒绝" }, "", "/v1/images/generations");
  assert.match(dataPlane403, /密钥权限作用域设置/);

  // 3. 含堆栈/SQL 的危险长英文仍须拦截过滤，不暴露堆栈或 SQL
  const sqlErr = translateHttpError(500, { detail: "SELECT * FROM accounts WHERE id=1\nTraceback (most recent call last):" }, "", "/api/accounts");
  assert.doesNotMatch(sqlErr, /SELECT \* FROM|Traceback/);

  // 4. 宽泛英文 locked / in use（非显卡节点上下文）绝不误译为「目标显卡正被其他任务占用」
  const aliasInUse = translateHttpError(409, { detail: "alias already in use" }, "", "/api/accounts");
  assert.doesNotMatch(aliasInUse, /目标显卡正被其他任务占用/);
  assert.match(aliasInUse, /alias already in use/);

  const acctLocked = translateHttpError(423, { detail: "account locked due to policy" }, "", "/api/auth/login");
  assert.doesNotMatch(acctLocked, /目标显卡正被其他任务占用/);

  // 5. 带明确 GPU/node/lock_holder 上下文的占用词仍精准翻译为显卡被占用
  const gpuLocked = translateHttpError(409, { detail: "node gpu-1 is locked by lock_holder=mcp-train" }, "", "/api/recipes/deploy");
  assert.match(gpuLocked, /目标显卡正被其他任务占用/);

  // 6. api/client.ts 必须向 translateHttpError 传递请求路径上下文
  assert.match(readSrc("shared/api/client.ts"), /translateHttpError\(res\.status,\s*parsed,\s*rawText,\s*path\)/);
});

test("CL64 B11-05~B11-12：代理 24h 口径、抢卡样式与波次计数、横幅脱敏截断、隐私动态清空、探活 20 次上限与重授权监听", async () => {
  const regionSrc = readSrc("features/racer/RacerRegionPicker.vue");
  assert.doesNotMatch(regionSrc, /超过 6 小时/);
  assert.match(regionSrc, /超过 24 小时/);

  const racerSrc = readSrc("features/racer/RacerPage.vue");
  assert.doesNotMatch(racerSrc, /bg-nexus-surface-secondary/);
  assert.match(racerSrc, /:stagger-eligible-count="permitted\.length"/);

  assert.match(readSrc("features/accounts/AccountFormModal.vue"), /:disabled="editing\?\.status !== 'expired'"/);

  const bannerSrc = readSrc("features/deployments/OnlineNodesBanner.vue");
  assert.match(bannerSrc, /ui\.privacyMask\s*\?\s*"已独占"/);
  assert.match(bannerSrc, /text-overflow:\s*ellipsis/);

  // B11-09：真实响应式验证展开后开启隐私模式自动清除已预填的已保存项目编号
  const ui = vue.reactive({ privacyMask: false, notify() {} });
  const propsData = vue.reactive({
    account: {
      id: "acc-1",
      alias: "测试号",
      role: "compute",
      cli_managed: true,
      cli_web_oauth: false,
      entitlements: {
        async_api_status: "ready",
        async_quota_project: "colab-nexus-secret99",
        async_quota_source: "auto"
      }
    },
    simulationMode: false
  });
  const scope = vue.effectScope();
  try {
    const bar = scope.run(() =>
      execSfcSetup(
        "features/accounts/AccountAsyncQuotaBar.vue",
        ["projectInput", "editorOpen", "toggleEditor"],
        {
          vue,
          "@/shared/api/asyncQuota": {
            readAccountAsyncQuota: () => ({ status: "ready", projectId: "colab-nexus-secret99", source: "auto", message: "", checkedAt: "" }),
            readAsyncQuotaFields: () => ({}),
            formatAsyncQuotaSource: () => "自动隔离项目",
            isOfficialCliAccount: () => true,
            resolveSafeConsoleUrl: () => "https://console.cloud.google.com/",
            validateAsyncQuotaProjectId: () => ({ ok: true, value: "" }),
            setupAccountAsyncQuota: async () => ({})
          },
          "@/shared/stores/uiStore": { useUiStore: () => ui }
        },
        { withDefaults: (d) => d, defineProps: () => propsData, defineEmits: () => () => {} }
      )
    );
    bar.toggleEditor();
    assert.equal(bar.projectInput.value, "colab-nexus-secret99");
    ui.privacyMask = true;
    await vue.nextTick();
    assert.equal(bar.projectInput.value, "", "展开输入框后切换隐私模式必须立即清空已预填的明文项目编号");
  } finally {
    scope.stop();
  }

  const depSrc = readSrc("features/deployments/DeploymentsPage.vue");
  assert.match(depSrc, /MAX_AUTO_PROBE_FAILURES\s*=\s*20/);
  assert.match(depSrc, /totalFailures/);

  const cliSrc = readSrc("features/accounts/CLIAccountModal.vue");
  assert.match(cliSrc, /watch\(\s*\[\(\)\s*=>\s*props\.open,\s*\(\)\s*=>\s*props\.reauthorizeAccount\?\.id/);
});

// =========================================================================
// B12 组：部署向导在途冻结与锁快照、指令面板直达、语音旗舰、WAV、终端、诊断、代理、设置与切换模型
// =========================================================================

test("CL64 B12-02：DeployWizardModal 在途冻结选卡、固化成功宿主机、不吞报错且交叠请求窗口保守保留独占锁", async () => {
  const estimateRef = vue.ref(null);
  const estimateUpdatedAtRef = vue.ref(0);
  const estimateRequestedAtRef = vue.ref(0);
  const notices = [];
  let resolveDeploy;
  let rejectDeploy;
  const props = vue.reactive({
    open: true,
    recipe: {
      id: "qwen-32b",
      name: "通义千问 32B",
      estimated_disk_gb: 24,
      default_gpu: "A100-80GB",
      extracted_params: []
    },
    nodes: [
      { id: "node-a100", name: "主力A100", status: "running", mode: "live", source_type: "colab", gpu_type: "A100-80GB", vram_total_gb: 80, lock_holder: "" },
      { id: "node-l4", name: "备用L4", status: "running", mode: "live", source_type: "colab", gpu_type: "L4-24GB", vram_total_gb: 24, lock_holder: "" }
    ],
    nodesUpdatedAt: 1000,
    nodesRequestedAt: 900,
    activeDeployments: [],
    preferredNodeId: ""
  });
  const ui = vue.reactive({
    privacyMask: false,
    notify(type, title, detail) {
      notices.push({ type, title, detail });
    }
  });

  const scope = vue.effectScope();
  try {
    const wizard = scope.run(() =>
      execSfcSetup(
        "features/recipes/DeployWizardModal.vue",
        ["onlineNodes", "selectedNodeId", "chosenNode", "successHostNode", "deploying", "deployError", "handleSubmit"],
        {
          vue,
          "vue-router": { useRouter: () => ({ push() {} }) },
          "@/features/accounts/remoteNode": { isDiscoveredCloud: () => false },
          "@/shared/api/client": {
            ApiError: FakeApiError,
            apiFetch: (url) => {
              if (String(url).startsWith("/api/recipes/fixed-key")) return Promise.resolve({ enabled: false });
              if (String(url) === "/api/recipes/deploy") {
                return new Promise((res, rej) => {
                  resolveDeploy = res;
                  rejectDeploy = rej;
                });
              }
              return Promise.resolve({});
            }
          },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/stores/draftStore": { useDraftStore: () => ({ setRacerDraft() {}, setPlaygroundDraft() {} }) },
          "./useVramMatrix": {
            useVramMatrix: () => ({
              result: estimateRef,
              updatedAt: estimateUpdatedAtRef,
              requestedAt: estimateRequestedAtRef,
              loading: vue.ref(false),
              error: vue.ref(""),
              retry() {}
            }),
            describeEstimate: () => "按结构估算"
          }
        },
        {
          withDefaults: (d) => d,
          defineProps: () => props,
          defineEmits: () => () => {}
        }
      )
    );

    // 1. 交叠时间窗口网络抖动测试：
    // nodes 请求发起于 t=1000（当时空锁），网络抖动晚到于 t=2200；
    // vram-matrix 请求发起于 t=1500（读到最新独占锁 mcp-busy），较快返回于 t=1800。
    props.nodesRequestedAt = 1000;
    props.nodesUpdatedAt = 2200;
    estimateRequestedAtRef.value = 1500;
    estimateUpdatedAtRef.value = 1800;
    estimateRef.value = {
      required_vram_gb: 14,
      node_capacities: [
        { node_id: "node-a100", total_vram_gb: 80, occupied_vram_gb: 0, active_deployments: 0, lock_holder: "mcp-busy" },
        { node_id: "node-l4", total_vram_gb: 24, occupied_vram_gb: 0, active_deployments: 0, lock_holder: "" }
      ]
    };
    await vue.nextTick();
    await flushMicrotasks();
    assert.equal(
      wizard.onlineNodes.value.find((n) => n.id === "node-a100")?.lock_holder,
      "mcp-busy",
      "晚到的旧节点池响应不得抹掉较晚发起的显存矩阵里的独占锁"
    );

    // 2. 严格不交叠的后续新节点列表刷新（t=2500 发起、t=2600 抵达，显示外部已解锁）必须正常解除锁定
    props.nodesRequestedAt = 2500;
    props.nodesUpdatedAt = 2600;
    props.nodes = [
      { id: "node-a100", name: "主力A100", status: "running", mode: "live", source_type: "colab", gpu_type: "A100-80GB", vram_total_gb: 80, lock_holder: "" },
      { id: "node-l4", name: "备用L4", status: "running", mode: "live", source_type: "colab", gpu_type: "L4-24GB", vram_total_gb: 24, lock_holder: "" }
    ];
    await vue.nextTick();
    await flushMicrotasks();
    assert.equal(wizard.onlineNodes.value.find((n) => n.id === "node-a100")?.lock_holder, "");
    // 自动预选此前已切至 node-l4，保持稳定不无故跳卡；显式切回 node-a100 验证在途冻结
    assert.equal(wizard.selectedNodeId.value, "node-l4");
    wizard.selectedNodeId.value = "node-a100";
    await vue.nextTick();

    // 3. 部署请求在途期间（deploying=true），后台刷新导致原选卡变为锁定，不得静默改选 selectedNodeId
    const submitPromise = wizard.handleSubmit();
    assert.equal(wizard.deploying.value, true);
    props.nodesRequestedAt = 3000;
    props.nodesUpdatedAt = 3100;
    props.nodes = [
      { id: "node-a100", name: "主力A100", status: "running", mode: "live", source_type: "colab", gpu_type: "A100-80GB", vram_total_gb: 80, lock_holder: "other-job" },
      { id: "node-l4", name: "备用L4", status: "running", mode: "live", source_type: "colab", gpu_type: "L4-24GB", vram_total_gb: 24, lock_holder: "" }
    ];
    await vue.nextTick();
    assert.equal(wizard.selectedNodeId.value, "node-a100", "请求在途必须冻结自动选卡监听，不得中途切换 selectedNodeId");

    // 4. 若在途失败且原卡已离线消失，后端精准 err.message 绝不能被吞掉
    props.nodesRequestedAt = 3200;
    props.nodesUpdatedAt = 3300;
    props.nodes = [
      { id: "node-l4", name: "备用L4", status: "running", mode: "live", source_type: "colab", gpu_type: "L4-24GB", vram_total_gb: 24, lock_holder: "" }
    ];
    await vue.nextTick();
    rejectDeploy(new FakeApiError(409, "远端精准冲突：节点正在被训练作业独占"));
    await submitPromise;
    assert.match(wizard.deployError.value, /远端精准冲突/);
    assert.ok(
      notices.some((n) => n.type === "error" && String(n.detail || "").includes("远端精准冲突")),
      "所选显卡切走时吐司必须携带真实后端报错原因"
    );

    // 5. 等待 409 触发的 fixed-key 复检完成后再次部署，成功后固化 deployedHostNode，后续列表变更不影响成功页宿主机展示
    wizard.selectedNodeId.value = "node-l4";
    await vue.nextTick();
    await new Promise((r) => setTimeout(r, 20));
    await flushMicrotasks();
    const okPromise = wizard.handleSubmit();
    assert.equal(wizard.deploying.value, true, "fixed-key 就绪后第二次部署必须真正发出请求");
    resolveDeploy({ id: "dep-1", recipe_name: "通义千问 32B", model_name: "Qwen/Qwen3-32B", node_id: "node-l4", status: "starting" });
    await okPromise;
    assert.equal(wizard.successHostNode.value?.id, "node-l4");
    props.nodes = [];
    await vue.nextTick();
    assert.equal(wizard.successHostNode.value?.id, "node-l4", "成功页宿主机快照不得因节点列表变化而丢失或串位");
  } finally {
    scope.stop();
  }
});

test("CL64 B12-03 & B12-11：CommandPaletteModal 通过路由参数直达配方且 useRecipeFilters 切分类即时重置残留场景", async () => {
  const pushedRoutes = [];
  const paletteScope = vue.effectScope();
  try {
    const palette = paletteScope.run(() =>
      execSfcSetup(
        "features/onboarding/CommandPaletteModal.vue",
        ["allItems", "cachedRecipes"],
        {
          vue,
          "vue-router": {
            useRouter: () => ({
              push: (target) => pushedRoutes.push(target),
              resolve: () => ({ meta: {} })
            })
          },
          "@tanstack/vue-query": { useQueryClient: () => ({ fetchQuery: async () => null }) },
          "@/shared/api/client": { apiFetch: async () => ({ items: [] }) },
          "@/shared/stores/authStore": { useAuthStore: () => ({ refreshStatus: async () => true }) },
          "@/shared/stores/uiStore": {
            useUiStore: () => ({
              commandPaletteOpen: true,
              hasBlockingBusinessModal: false,
              darkMode: false,
              density: "comfortable",
              privacyMask: false,
              registerModalOpen() {},
              registerModalClose() {},
              notify() {}
            })
          },
          "@/shared/stores/draftStore": { useDraftStore: () => ({ setWorkbenchNodeDraft() {} }) },
          "@/app/navigation": { navItems: [] },
          "../recipes/vramEstimate": { defaultVramGb: () => 24 },
          "../accounts/remoteNode": { missingCloudReadings: () => false }
        },
        {
          withDefaults: (d) => d,
          defineProps: () => ({ open: true }),
          defineEmits: () => () => {},
          document: { body: { style: {} }, activeElement: null },
          window: { addEventListener() {}, removeEventListener() {} },
          HTMLElement: class {}
        }
      )
    );
    palette.cachedRecipes.value = [
      { id: "model-flux-3", name: "FLUX.3 图像", category: "image", model_repo: "black-forest-labs/FLUX-3-image-klein", default_gpu: "L4-24GB" }
    ];
    await vue.nextTick();
    const item = palette.allItems.value.find((i) => i.id === "recipe-model-flux-3");
    assert.ok(item, "指令面板应索引模型配方条目");
    item.run();
    assert.equal(pushedRoutes.length, 1);
    assert.deepEqual(JSON.parse(JSON.stringify(pushedRoutes[0])), {
      path: "/recipes",
      query: { category: "image", search: "black-forest-labs/FLUX-3-image-klein", deployRecipe: "model-flux-3" }
    });
  } finally {
    paletteScope.stop();
  }

  // B12-11：useRecipeFilters 路由从 ?category=audio&scene=asr 跳 ?category=image 时重置 sceneFilter="all"
  const route = vue.reactive({ query: { category: "audio", scene: "asr", search: "" } });
  const filterScope = vue.effectScope();
  try {
    let mountedCb = null;
    const { useRecipeFilters } = loadTsModule(
      "features/recipes/useRecipeFilters.ts",
      {
        vue: { ...vue, onMounted: (cb) => { mountedCb = cb; }, onBeforeUnmount() {} },
        "vue-router": { useRoute: () => route },
        "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false, notify() {} }) },
        "@/shared/stores/draftStore": { useDraftStore: () => ({ consumeDeployNodeDraft: () => null }) },
        "@/shared/utils/safeStorage": { safeLocal: { getItem: () => null, setItem() {} } }
      },
      { window: { setTimeout, clearTimeout } }
    );
    const recipes = vue.ref([]);
    const guideNode = vue.computed(() => null);
    const guideId = vue.ref("");
    const state = filterScope.run(() => useRecipeFilters(recipes, guideNode, guideId));
    mountedCb?.();
    assert.equal(state.controls.activeCategory.value, "audio");
    assert.equal(state.controls.sceneFilter.value, "asr");

    route.query = { category: "image", search: "FLUX" };
    await vue.nextTick();
    assert.equal(state.controls.activeCategory.value, "image");
    assert.equal(state.controls.sceneFilter.value, "all", "不带 scene 切分类时必须重置残留的 asr 场景筛选");
    assert.equal(state.controls.searchQuery.value, "FLUX");
  } finally {
    filterScope.stop();
  }
});

test("CL64 B12-04 & B12-12：强制参考录音语音旗舰前置拦截、steps/seed 校验透传、模型切换中止与下载归属", async () => {
  const audioCapsMod = loadTsModule("features/playground/audioCapabilities.ts");
  for (const id of [
    "qwen/qwen3-tts-12hz-1.7b-base",
    "funaudiollm/fun-cosyvoice3-0.5b-2512",
    "indexteam/indextts-2.5"
  ]) {
    assert.equal(audioCapsMod.audioCapabilities(id, "openai-audio-speech").requiresClone, true, `${id} 必须标记 requiresClone=true`);
  }
  assert.equal(audioCapsMod.audioCapabilities("openbmb/voxcpm2", "openai-audio-speech").requiresClone, false);
  assert.equal(audioCapsMod.audioCapabilities("openbmb/voxcpm2", "openai-audio-speech").steps, true);
  assert.equal(audioCapsMod.audioCapabilities("ace-step/ace-step1.5", "openai-audio-speech").seed, true);

  // VoiceLibraryModal 必须包含 2026 新增克隆旗舰清单
  const voiceModalSrc = readSrc("features/playground/VoiceLibraryModal.vue");
  assert.match(voiceModalSrc, /Qwen3-TTS Base/);
  assert.match(voiceModalSrc, /Fun-CosyVoice3/);
  assert.match(voiceModalSrc, /IndexTTS-2\.5/);

  // AudioPanel 真实逻辑：拦截未选参考录音的强制克隆旗舰 + 校验并透传 steps/seed + 切模型中止在途请求
  const sentBodies = [];
  const emittedArchives = [];
  const abortedSignals = [];
  let holdRequest = false;
  const props = vue.reactive({
    model: "Qwen/Qwen3-TTS-12Hz-1.7B-Base",
    apiKey: "sk-test-audio",
    protocol: "openai-audio-speech",
    recipeId: "model-qwen3-tts-base",
    prefillPrompt: null
  });
  const scope = vue.effectScope();
  try {
    const panel = scope.run(() =>
      execSfcSetup(
        "features/playground/AudioPanel.vue",
        ["inputText", "stepsInput", "seedInput", "errorText", "loading", "audios", "generateAudio"],
        {
          vue: { ...vue, onBeforeUnmount() {}, onDeactivated() {} },
          "./audioCapabilities": audioCapsMod,
          "./useSpeechVoice": {
            useSpeechVoice: () => ({
              selection: vue.ref(""),
              editorText: vue.ref(""),
              speakerGroups: vue.computed(() => []),
              designs: vue.computed(() => []),
              customAllowed: vue.computed(() => false),
              customLabel: vue.computed(() => ""),
              compatible: vue.computed(() => []),
              libraryEnabled: vue.computed(() => true),
              libraryState: vue.ref("ready"),
              savedVoice: vue.computed(() => null),
              select() {},
              loadVoices() {},
              updateVoices() {},
              resolve: (t) => ({ input: t, voice: "", params: {} }),
              restore() {}
            })
          },
          "./modelFetch": {
            modelFetch: async (_url, init) => {
              sentBodies.push(JSON.parse(String(init.body)));
              if (holdRequest) {
                return new Promise((_, reject) => {
                  init.signal.addEventListener("abort", () => {
                    abortedSignals.push(true);
                    reject(new DOMException("aborted", "AbortError"));
                  });
                });
              }
              return new Response(new Uint8Array([1, 2, 3, 4]), {
                status: 200,
                headers: { "Content-Type": "audio/wav" }
              });
            }
          },
          "@/shared/api/client": { resolveApiUrl: (p) => p },
          "@/shared/stores/uiStore": { useUiStore: () => ({ notify() {} }) },
          "./archiveResult": { archiveNodeId: () => undefined },
          "./downloadName": { buildReadableDownloadName: (_p, m) => `${m}.wav` },
          "./errorGuidance": { classifyPlaygroundError: () => null, sanitizeMediaMime: () => "audio/wav" }
        },
        {
          URL: { createObjectURL: () => "blob:aud-1", revokeObjectURL() {} },
          OfflineAudioContext: class {
            async decodeAudioData() { return { length: 100, numberOfChannels: 1 }; }
          },
          window: { setInterval: () => 1, clearInterval() {} },
          performance: { now: () => 1000 },
          defineProps: () => props,
          defineEmits: () => (ev, payload) => { if (ev === "archive") emittedArchives.push(payload); }
        }
      )
    );

    // 1. Qwen3-TTS Base 未选个人音色直接前置拦截，0 网络请求
    panel.inputText.value = "你好世界";
    await panel.generateAudio();
    assert.equal(sentBodies.length, 0, "强制参考录音旗舰未选音色时不得发出 /v1/audio/speech");
    assert.match(panel.errorText.value, /参考录音/);

    // 2. 切到 ACE-Step-1.5（支持 steps + seed）：越界步数与越界种子均前置报错拦截
    props.model = "ACE-Step/ACE-Step1.5";
    props.recipeId = "model-ace-step-1.5";
    await vue.nextTick();
    panel.stepsInput.value = 300;
    await panel.generateAudio();
    assert.equal(sentBodies.length, 0);
    assert.match(panel.errorText.value, /采样步数/);

    panel.stepsInput.value = 24;
    panel.seedInput.value = "99999999999";
    await panel.generateAudio();
    assert.equal(sentBodies.length, 0);
    assert.match(panel.errorText.value, /随机种子/);

    // 3. 合法 steps/seed 透传至请求体与 archive，并且输出项锁定来源 model
    panel.seedInput.value = "42";
    await panel.generateAudio();
    assert.equal(sentBodies.length, 1);
    assert.equal(sentBodies[0].steps, 24);
    assert.equal(sentBodies[0].seed, 42);
    assert.equal(emittedArchives[0].params.steps, 24);
    assert.equal(emittedArchives[0].params.seed, 42);
    assert.equal(panel.audios.value[0].model, "ACE-Step/ACE-Step1.5");
    assert.equal(panel.audios.value[0].isMusic, true);

    // 4. 在途合成期间切换 props.model 必须中止旧请求
    holdRequest = true;
    const inflight = panel.generateAudio();
    assert.equal(panel.loading.value, true);
    props.model = "OpenBMB/VoxCPM2";
    props.recipeId = "model-voxcpm2";
    await vue.nextTick();
    await inflight;
    assert.equal(abortedSignals.length, 1, "切换模型时必须中止旧模型在途音频合成请求");
    assert.equal(panel.loading.value, false);
  } finally {
    scope.stop();
  }
});

test("CL64 B12-08 & B12-12：ImagePanel 拦截越界 CFG/Seed 不静默丢弃，切换模型中止并固化下载归属", async () => {
  const sentBodies = [];
  const aborted = [];
  let hold = false;
  const props = vue.reactive({
    model: "black-forest-labs/FLUX-3-image-klein",
    apiKey: "sk-img-test",
    onlineChatModels: ["Qwen/Qwen3-8B"],
    nodeVramGb: 24,
    nodeGpuType: "L4-24GB",
    prefillPrompt: null
  });
  const scope = vue.effectScope();
  try {
    const panel = scope.run(() =>
      execSfcSetup(
        "features/playground/ImagePanel.vue",
        ["promptText", "guidanceScale", "seed", "errorText", "loading", "gallery", "generateImage"],
        {
          vue: { ...vue, onBeforeUnmount() {} },
          "./modelFetch": {
            modelFetch: async (_url, init) => {
              sentBodies.push(JSON.parse(String(init.body)));
              if (hold) {
                return new Promise((_, reject) => {
                  init.signal.addEventListener("abort", () => {
                    aborted.push(true);
                    reject(new DOMException("aborted", "AbortError"));
                  });
                });
              }
              return new Response(JSON.stringify({ data: [{ b64_json: "QQ==" }] }), {
                status: 200,
                headers: { "Content-Type": "application/json" }
              });
            },
            isRasterData: () => false
          },
          "@/shared/api/client": { resolveApiUrl: (p) => p },
          "@/shared/stores/uiStore": { useUiStore: () => ({ notify() {} }) },
          "./archiveResult": { archiveNodeId: () => undefined },
          "./downloadName": { buildReadableDownloadName: (_p, m) => `${m}.png` },
          "./errorGuidance": { classifyPlaygroundError: () => null, decodeBase64ToBlobUrl: () => "blob:img-1" }
        },
        {
          URL: { revokeObjectURL() {} },
          window: { setInterval: () => 1, clearInterval() {} },
          performance: { now: () => 1000 },
          defineProps: () => props,
          defineEmits: () => () => {}
        }
      )
    );

    panel.promptText.value = "海边灯塔";
    panel.guidanceScale.value = "35";
    await panel.generateImage();
    assert.equal(sentBodies.length, 0, "越界 CFG 必须前置报错拦截，不得静默忽略继续出图");
    assert.match(panel.errorText.value, /引导系数/);

    panel.guidanceScale.value = "4.5";
    panel.seed.value = "2147483648";
    await panel.generateImage();
    assert.equal(sentBodies.length, 0, "超过 Int32 上限的种子必须前置报错拦截");
    assert.match(panel.errorText.value, /随机种子/);

    panel.seed.value = "12345";
    await panel.generateImage();
    assert.equal(sentBodies.length, 1);
    assert.equal(sentBodies[0].guidance_scale, 4.5);
    assert.equal(sentBodies[0].seed, 12345);
    assert.equal(panel.gallery.value[0].model, "black-forest-labs/FLUX-3-image-klein");

    // 切换模型中止在途出图
    hold = true;
    const inflight = panel.generateImage();
    props.model = "Qwen/Qwen-Image-2.1-Turbo";
    await vue.nextTick();
    await inflight;
    assert.equal(aborted.length, 1, "切换生图模型时必须中止旧模型在途出图");
    assert.equal(panel.loading.value, false);
  } finally {
    scope.stop();
  }

  // VideoPanel 同样固化来源 model 并监听模型切换中止
  const videoSrc = readSrc("features/playground/VideoPanel.vue");
  assert.match(videoSrc, /buildReadableDownloadName\('星穹视频',\s*v\.model,\s*v\.prompt,\s*(?:v\.ext\s*\|\|\s*)?'mp4'\)/);
  assert.match(videoSrc, /watch\(\s*\(\)\s*=>\s*props\.model/);
});

test("CL64 B12-05：audioPrep.pcmChunks 兼容流式 WAV（0xFFFFFFFF/0）及尾部少 1 字节的 PCM 文件", async () => {
  const { pcmChunks } = loadTsModule("features/training/audioPrep.ts");
  function makeWav(declaredDataSize, actualPcmBytes) {
    const totalSize = 44 + actualPcmBytes;
    const buf = new ArrayBuffer(totalSize);
    const view = new DataView(buf);
    const writeAscii = (off, str) => {
      for (let i = 0; i < str.length; i++) view.setUint8(off + i, str.charCodeAt(i));
    };
    writeAscii(0, "RIFF");
    view.setUint32(4, 0xffffffff, true);
    writeAscii(8, "WAVE");
    writeAscii(12, "fmt ");
    view.setUint32(16, 16, true);
    view.setUint16(20, 1, true); // PCM
    view.setUint16(22, 1, true); // 单声道
    view.setUint32(24, 16000, true); // 16kHz
    view.setUint32(28, 32000, true);
    view.setUint16(32, 2, true); // frameSize=2
    view.setUint16(34, 16, true);
    writeAscii(36, "data");
    view.setUint32(40, declaredDataSize, true);
    return new Blob([buf], { type: "audio/wav" });
  }

  // 1. 流式录制头 dataSize = 0xFFFFFFFF，实际 16001 字节（多 1 字节不对齐尾巴）-> 向下对齐 16000 字节 = 0.5 秒
  const streamChunks = await pcmChunks(makeWav(0xffffffff, 16001), 60);
  assert.ok(streamChunks, "流式 0xFFFFFFFF 头 PCM WAV 必须可切片");
  assert.equal(streamChunks.seconds, 0.5);
  assert.equal(streamChunks.files[0].size, 44 + 16000);

  // 2. 流式录制头 dataSize = 0，实际 32000 字节 = 1 秒
  const zeroChunks = await pcmChunks(makeWav(0, 32000), 60);
  assert.ok(zeroChunks);
  assert.equal(zeroChunks.seconds, 1);

  // 3. 尾部少 1 字节（声明 32000，实际 31999）-> 对齐至 31998 字节
  const truncChunks = await pcmChunks(makeWav(32000, 31999), 60);
  assert.ok(truncChunks);
  assert.equal(truncChunks.files[0].size, 44 + 31998);
});

test("CL64 B12-06 & B12-07：终端心跳超时落入 error 态且 system 帧按 done 解锁；部署诊断不被早期分词器告警遮蔽真实死因", () => {
  const termSrc = readSrc("features/workbench/InteractiveTerminalPanel.vue");
  assert.match(termSrc, /const wasRunning = runningCmd\.value/);
  assert.match(termSrc, /connState\.value = "error"/);
  assert.match(termSrc, /frame\.done === true/);

  // B12-07：真实执行 diagnoseDeploymentLogs
  const { diagnoseDeploymentLogs } = loadTsModule("features/recipes/deployDiagnostics.ts");
  const logsWithLaterOom = [
    "[部署任务] 启动模型推理引擎",
    "ValueError: Couldn't instantiate the backend tokenizer",
    "[阶段 3/4] 正在启动 vLLM",
    "RuntimeError: CUDA out of memory. Tried to allocate 12.00 GiB"
  ];
  const diag = diagnoseDeploymentLogs(logsWithLaterOom, "failed");
  assert.ok(diag);
  assert.equal(diag.code, "oom", "分词器提示后已恢复进展并最终 OOM 时，必须优先返回真实 OOM 死因而非分词器警告");

  // 对照：若分词器后有进展但失败且后续无更明确致命规则，仍回退分词器诊断
  const logsOnlyTok = [
    "ValueError: Couldn't instantiate the backend tokenizer",
    "[阶段 3/4] 正在启动 vLLM",
    "process exited unexpectedly"
  ];
  const fallbackDiag = diagnoseDeploymentLogs(logsOnlyTok, "failed");
  assert.ok(fallbackDiag);
  assert.equal(fallbackDiag.code, "tokenizer");
});

test("CL64 B12-09 & B12-10：代理池取消测活与同步防重入、分页器防锁死、设置提交禁用与快照防误清、迁移根节点校验", async () => {
  let syncCalls = 0;
  let regionCalls = 0;
  let capturedSignal = null;
  const pageScope = vue.effectScope();
  try {
    const page = pageScope.run(() =>
      execSfcSetup(
        "features/proxies/ProxiesPage.vue",
        ["syncSub", "toggleRegion", "runTestAll", "cancelTest", "testingScope", "hasEnabledNodes"],
        {
          vue: { ...vue, onBeforeUnmount() {} },
          "vue-router": { useRoute: () => ({ query: {} }), useRouter: () => ({ push() {}, replace() {} }) },
          "@tanstack/vue-query": {
            useQuery: () => ({
              data: vue.ref({ nodes: [{ id: "n1", enabled: true }], subscriptions: [], regions: [] }),
              isLoading: vue.ref(false),
              isFetching: vue.ref(false),
              isError: vue.ref(false),
              error: vue.ref(null),
              refetch: async () => ({})
            }),
            useMutation: (opts) => ({
              isPending: vue.ref(false),
              mutate(v) {
                return opts.mutationFn(v);
              }
            }),
            useQueryClient: () => ({ invalidateQueries() {} })
          },
          "@/shared/api/client": {
            apiFetch: (path, opts) => {
              if (String(path).includes("/sync")) syncCalls++;
              if (String(path).includes("/toggle")) regionCalls++;
              if (String(path).includes("/nodes/test")) capturedSignal = opts?.signal;
              return new Promise(() => {});
            }
          },
          "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false, notify() {} }) }
        }
      )
    );

    // 同步双击防重入
    page.syncSub("sub-1");
    page.syncSub("sub-1");
    assert.equal(syncCalls, 1, "连续双击同一订阅同步不得双发");

    page.toggleRegion({ regionCode: "US", enabled: false });
    page.toggleRegion({ regionCode: "US", enabled: false });
    assert.equal(regionCalls, 1, "连续双击同一地区切换不得双发");

    // 测活挂载 AbortController 且可随时取消
    page.runTestAll();
    assert.ok(capturedSignal instanceof AbortSignal);
    assert.equal(capturedSignal.aborted, false);
    page.cancelTest();
    assert.equal(capturedSignal.aborted, true, "点击取消测活必须立即中止在途请求");
    assert.equal(page.testingScope.value, null);
  } finally {
    pageScope.stop();
  }

  assert.match(readSrc("features/proxies/ProxyNodesTable.vue"), /filteredNodes\.length > 25 \|\| pageSize !== 25/);

  const proxySettingsSrc = readSrc("features/settings/ProxySettingsPanel.vue");
  const disabledMatches = proxySettingsSrc.match(/:disabled="busy"/g) || [];
  assert.ok(disabledMatches.length >= 4, "代理与门禁令牌输入框及清空按钮在提交期均须禁用");

  const draftSrc = readSrc("features/settings/useSettingsDraft.ts");
  assert.match(draftSrc, /if \(proxyInput\.value === submittedProxy\) proxyInput\.value = ""/);
  assert.match(draftSrc, /if \(hfTokenInput\.value === submittedHF\) hfTokenInput\.value = ""/);

  const transferSrc = readSrc("features/settings/AccountTransferPanel.vue");
  assert.match(transferSrc, /typeof parsed !== "object" \|\| Array\.isArray\(parsed\)/);
});
