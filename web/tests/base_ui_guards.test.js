import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync, existsSync } from "node:fs";
import { runInNewContext } from "node:vm";
import ts from "typescript";
import * as vue from "vue";
import { parse as parseSfc } from "vue/compiler-sfc";
import * as formatUtil from "../src/shared/utils/format.ts";
import { translateHttpError, translateNetworkError } from "../src/shared/utils/friendlyErrors.ts";
import { decodeBase64ToBlobUrl, isSafeMediaMime, sanitizeMediaMime } from "../src/features/playground/errorGuidance.ts";
import { isPublicGrantAccount } from "../src/features/racer/racerAccounts.ts";
import { commandLanguage } from "../src/features/workbench/consoleState.ts";

const path = name => new URL("../src/" + name,import.meta.url);
const source = name => readFileSync(path(name),"utf8");
const feature = name => source("features/" + name + ".vue");
const shell = () => source("app/layout/AppShell.vue");
const match = (s,r) => assert.ok(r.test(s),String(r));
const stubIcon = new Proxy({}, { get: () => ({}) });

function execModule(code, imports = {}, globals = {}) {
  const exportsObj = {};
  const { outputText } = ts.transpileModule(code, {
    compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.CommonJS }
  });
  runInNewContext(outputText, {
    console, Date, Math, Number, String, Array, Object, Set, Map, RegExp, Error, Promise, URL, URLSearchParams,
    DOMException, Event, EventTarget, AbortController, setTimeout, clearTimeout, setInterval, clearInterval,
    ...globals,
    exports: exportsObj,
    require(name) {
      if (Object.hasOwn(imports, name)) return imports[name];
      if (name === "lucide-vue-next") return stubIcon;
      if (name.endsWith(".css") || name.endsWith(".vue")) return {};
      throw new Error("未提供依赖 " + name);
    }
  });
  return exportsObj;
}

function execSfcSetup(rel, exportNames, imports = {}, globals = {}) {
  const { descriptor } = parseSfc(source(rel), { filename: rel });
  const body = (descriptor.scriptSetup?.content ?? "") + (exportNames.length ? `\nexport { ${exportNames.join(", ")} };\n` : "");
  return execModule(body, imports, globals);
}

test("抢卡草稿传递最低显存",()=>{
  const pending = { minVramGb: 48, gpuTiers: ["A100-80GB"] };
  const draftMod = execModule(source("features/racer/useRacerDraft.ts"), {
    vue,
    "vue-router": { useRoute: () => ({ query: {} }), useRouter: () => ({ replace: async () => {} }) },
    "@/shared/stores/draftStore": { useDraftStore: () => ({ racerDraft: pending, consumeRacerDraft: () => pending }) },
    "@/shared/utils/safeStorage": { safeLocal: { getItem: () => null, setItem: () => true, removeItem() {} } }
  });
  const scope = vue.effectScope();
  try {
    const { form } = scope.run(() => draftMod.useRacerDraft(vue.ref(false)));
    assert.equal(form.minVramGB, 48);
  } finally {
    scope.stop();
  }
});
test("退登和切模式都清理草稿",()=>{
  for(const name of ["app/App.vue","features/settings/useSettingsDraft.ts","app/layout/ShellDialogs.vue"])match(source(name),/clearSessionDrafts/);
});
test("告警通道支持企业微信",()=>match(feature("settings/AlertsSettingsPanel"),/value="wecom"/));
test("跳过导航不改变哈希，刷新失败不提示成功",()=>{
  match(shell(),/href="#main-content"[\s\S]{0,160}@click\.prevent/);match(shell(),/throwOnError:\s*true/);
});
test("隐私模式不显示明文邮箱或两字短别名",()=>{
  assert.ok(!formatUtil.maskEmail("alice.ops@example.com", true).includes("alice.ops"));
  assert.ok(!formatUtil.maskAccountAlias("主卡", true).includes("主卡"));
  match(feature("settings/AccountTransferPanel"),/maskEmail\(item.email/);
  match(feature("ledger/LedgerPage"),/maskAccountAlias\(alias/);
});
test("网关配置异常时拦截误写，后台刷新保留草稿", async ()=>{
  const gwData = vue.ref({ routing_strategy: "round_robin", circuit_breaker_threshold: 3, circuit_breaker_cooldown_seconds: 60, max_retries: 2, timeout_seconds: 300 });
  const gwError = vue.ref(false);
  let mutFn = null;
  const scope = vue.effectScope();
  try {
    const panel = scope.run(() => execSfcSetup(
      "features/settings/GatewayRoutingPanel.vue",
      ["routingStrategy", "dirty", "threshold", "validation", "canSave"],
      {
        vue,
        "@tanstack/vue-query": {
          useQuery: () => ({ data: gwData, isError: gwError, isLoading: vue.ref(false), isFetching: vue.ref(false), refetch() {} }),
          useMutation: (opts) => { mutFn = opts.mutationFn; return { isPending: vue.ref(false), mutate() {} }; },
          useQueryClient: () => ({ setQueryData() {}, invalidateQueries() {} })
        },
        "@/shared/api/client": { apiFetch: async () => ({}) },
        "@/shared/stores/uiStore": { useUiStore: () => ({ notify() {} }) },
        "@/shared/utils/format": formatUtil
      }
    ));
    // 用户编辑后标 dirty，后台刷新返回新配置不得冲掉用户未保存草稿
    panel.routingStrategy.value = "failover";
    panel.dirty.value = true;
    gwData.value = { routing_strategy: "lowest_cost", circuit_breaker_threshold: 5, circuit_breaker_cooldown_seconds: 90, max_retries: 1, timeout_seconds: 200 };
    await vue.nextTick();
    assert.equal(panel.routingStrategy.value, "failover");
    // 参数非法或查询异常时保存入口拦截误写
    panel.threshold.value = NaN;
    assert.ok(panel.validation.value.length > 0);
    assert.throws(() => mutFn(), /整数|重试/);
    panel.threshold.value = 3;
    gwError.value = true;
    assert.throws(() => mutFn(), /尚未成功加载/);
  } finally {
    scope.stop();
  }
});
test("授权草稿能触发懒加载",()=>match(feature("accounts/AccountsPage"),/hasPendingCLI/));
test("实时流在等待重连或非鉴权 error 终态时响应网络恢复，已打开/已关闭/401 不误连", async () => {
  const listeners = new Map();
  const fakeWindow = {
    addEventListener(type, fn) { if (!listeners.has(type)) listeners.set(type, []); listeners.get(type).push(fn); },
    removeEventListener() {},
    setTimeout,
    clearTimeout,
    location: { href: "http://127.0.0.1:8765/#/racer" }
  };
  let ticketCalls = 0;
  let mode = "net-fail";
  class FakeApiError extends Error {
    constructor(status, msg) { super(msg); this.status = status; }
  }
  let lastSource = null;
  const mod = execModule(source("shared/api/useEventStream.ts"), {
    vue: { ...vue, onBeforeUnmount: () => {} },
    "./client": {
      ApiError: FakeApiError,
      resolveApiUrl: (p) => "./" + p.replace(/^\//, ""),
      apiFetch: async () => {
        ticketCalls += 1;
        if (mode === "401") throw new FakeApiError(401, "未登录");
        if (mode === "net-fail") throw new Error("网络断开");
        return { ticket: "tk-" + ticketCalls };
      }
    }
  }, {
    window: fakeWindow,
    navigator: { onLine: true },
    EventSource: class {
      constructor() { lastSource = this; }
      close() {}
      addEventListener() {}
    }
  });
  const stream = mod.useEventStream({ url: "/api/racer/events", maxRetries: 0 });
  // 1) 重试耗尽进入 error 终态后，online 触发续连
  await stream.connect();
  assert.equal(stream.status.value, "error");
  mode = "ok";
  for (const fn of listeners.get("online") || []) fn();
  await new Promise((r) => setTimeout(r, 15));
  assert.equal(ticketCalls, 2);
  // 2) open 状态不响应 online
  lastSource?.onopen?.();
  assert.equal(stream.status.value, "open");
  for (const fn of listeners.get("online") || []) fn();
  await new Promise((r) => setTimeout(r, 15));
  assert.equal(ticketCalls, 2);
  // 3) 401 鉴权失效终态不响应 online
  mode = "401";
  await stream.connect();
  assert.equal(stream.status.value, "error");
  const at401 = ticketCalls;
  for (const fn of listeners.get("online") || []) fn();
  await new Promise((r) => setTimeout(r, 15));
  assert.equal(ticketCalls, at401);
  // 4) 手动关闭后不响应 online
  stream.disconnect();
  mode = "ok";
  for (const fn of listeners.get("online") || []) fn();
  await new Promise((r) => setTimeout(r, 15));
  assert.equal(ticketCalls, at401);
});
test("错误翻译区分模型名与熔断，识别超时",()=>{
  for(const name of ["openai","OpenRouter"]) assert.doesNotMatch(translateHttpError(500,{message:name+" unavailable"}),/熔断/);
  assert.match(translateHttpError(500,{message:"circuit breaker open"}),/熔断/);
  assert.match(translateNetworkError(new DOMException("operation timed out","TimeoutError")),/超时/);
});
test("保存节点、停止和删除确认等待成功再关窗",()=>{
  assert.equal(feature("accounts/PoolNodeEditor").includes('emit("close");'),false);
  assert.equal(feature("racer/RacerPage").includes("mutate(undefined); confirmStopAllOpen = false"),false);
});
test("默认代理清空操作需要确认并防重复",()=>{
  const s=feature("settings/ProxySettingsPanel");
  match(s,/ConfirmActionModal/);match(s,/clearProxy.isPending.value/);
});
test("带中文校验的表单关闭系统气泡",()=>{
  for(const name of ["settings/AlertsSettingsPanel","accounts/PoolNodeEditor","racer/RacerPresetsModal"]) match(feature(name),/<form[^>]*novalidate/);
});
test("禁用存储不会中断登录或授权",()=>{
  for(const part of [
    shell(),
    feature("accounts/CLIAccountModal"),
    feature("onboarding/BeginnerTipBanner"),
    feature("playground/PlaygroundHistory"),
    source("features/racer/useRacerDraft.ts"),
    source("features/recipes/useRecipeFilters.ts"),
    feature("settings/GatewayMcpPanel"),
    feature("workbench/InteractiveTerminalPanel"),
    source("shared/utils/pendingOAuth.ts"),
    source("shared/api/client.ts"),
    source("shared/stores/authStore.ts")
  ]) {
    assert.ok(!/\b(?:localStorage|sessionStorage)\.(?:getItem|setItem|removeItem)/.test(part));
  }
  match(source("shared/api/client.ts"),/safeLocal/);
  assert.doesNotMatch(source("shared/api/client.ts"),/event\.storageArea\s*!==\s*localStorage/);
  // 在模拟禁用 localStorage 抛出 SecurityError 的沙箱中实测 client.ts 鉴权读写与跨标签监听零崩溃
  const win = new EventTarget();
  Object.defineProperty(win, "localStorage", {
    get() { throw new DOMException("存储已禁用", "SecurityError"); }
  });
  const loadIsolated = (rel, imports = {}, globals = {}) => {
    const exportsObj = {};
    const { outputText } = ts.transpileModule(source(rel), {
      compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.CommonJS }
    });
    runInNewContext(outputText, {
      ...globals,
      exports: exportsObj,
      require(name) {
        if (!Object.hasOwn(imports, name)) throw new Error("未提供依赖 " + name);
        return imports[name];
      }
    });
    return exportsObj;
  };
  const storageMod = loadIsolated("shared/utils/safeStorage.ts", {}, { window: win });
  let markerChanged = 0;
  const clientMod = loadIsolated(
    "shared/api/client.ts",
    {
      "@/shared/utils/friendlyErrors": { extractValidationErrors: () => [], translateHttpError, translateNetworkError },
      "@/shared/utils/pendingOAuth": {
        changeLoginMarker: () => { markerChanged += 1; },
        clearPendingOAuth: () => {},
        loginChangedEvent: "login-changed"
      },
      "@/shared/utils/safeStorage": storageMod
    },
    { window: win, Event }
  );
  assert.equal(clientMod.getStoredToken(), "");
  clientMod.setStoredToken("token-disabled-storage");
  assert.equal(clientMod.getStoredToken(), "token-disabled-storage");
  assert.ok(markerChanged >= 1);
  let notified = 0;
  const off = clientMod.onStoredSessionChange(() => { notified += 1; });
  const ev = new Event("storage");
  win.dispatchEvent(ev);
  off();
  assert.equal(notified, 0);
  clientMod.setStoredToken("");
  assert.equal(clientMod.getStoredToken(), "");
});
test("体检所有接口不可用不计分",()=>{const s=feature("onboarding/HealthCheckModal");match(s,/14 天临期/);match(s,/!health && !accs && !nodes && !lockouts/);});
test("账本筛选及导出处理过期登录",()=>{const s=feature("ledger/LedgerPage");match(s,/handleUnauthorizedResponse\(res.status/);match(s,/watch\(\[mode, days\]/);});
test("批量处置仅限筛选结果",()=>match(feature("proxies/ProxyNodesTable"),/failedNodes = computed\(\(\) => filteredNodes.value.filter/));
test("切换设置页不会保留软件更新定位",()=>match(feature("settings/SettingsPage"),/hash: ""/));
test("总览显示聚合查询错误",()=>match(feature("dashboard/DashboardPage"),/summaryError/));
test("下载共用挂载与清理，命令面板让位二级窗口",()=>{
  for(const s of ["settings/AccountTransferPanel","accounts/NodeSnapshot"]) match(feature(s),/triggerBlobDownload\(/);
  match(feature("onboarding/CommandPaletteModal"),/target.isConnected && !ui.hasTopModalOpen/);
});
test("移除未使用的授权按钮",()=>assert.ok(!existsSync(path("features/accounts/CLIOAuthButton.vue"))));
test("手机抽屉提供字号设置",()=>match(source("app/layout/MobileNavigationDrawer.vue"),/<FontScaleControl/));
test("快捷键包括显卡池和模型训练",()=>{for(const route of ["/gpu-pool","/training"])match(source("app/layout/navigation.ts"),new RegExp("to: \""+route+"\"[^\\n]+shortcutDigit"))});
test("反代生成器兼容无尾斜杠前缀",()=>match(feature("onboarding/VpsReverseProxyBuilder"),/redir/));
test("SVG 渐变按实例命名，图表换周期时取消锁定",()=>{match(source("shared/components/RegionFlag.vue"),/useId\(/);match(source("shared/components/MiniLineChart.vue"),/watch\(/);});
test("温度读数按仪表而非进度展示",()=>match(feature("accounts/PoolTelemetry"),/'meter'/));
test("会话显示不依赖本机时钟，体积格式共用",()=>{assert.equal(feature("settings/SecuritySessionsPanel").includes("reportedSessions.value.filter"),false);assert.equal(feature("settings/GeneralSettingsPanel").includes("function formatBytes"),false);});
test("终端历史反搜直发在 Python 模式沿用当前语言，仅快捷芯片强切 Bash",()=>{
  assert.equal(commandLanguage("python", false), "python");
  assert.equal(commandLanguage("python", true), "bash");
  const term = feature("workbench/InteractiveTerminalPanel");
  assert.doesNotMatch(term, /commandLanguage\(language\.value,\s*rawCmd !== undefined\)/);
  match(term, /sendCommand\(item\.cmd,\s*\{\s*forceBash:\s*true\s*\}\)/);
  match(term, /sendCommand\(cmd,\s*\{\s*forceBash:\s*false\s*\}\)/);
});
test("显卡池完整处理 error 异常态的徽章、高亮与筛选",()=>{
  const remoteNodeMod = execModule(source("features/accounts/remoteNode.ts"), {
    vue,
    "@/shared/utils/safeStorage": { safeLocal: { getItem: () => null, setItem() {}, removeByPrefix() {} } }
  });
  const nodeReleaseMod = execModule(source("features/accounts/nodeRelease.ts"), {
    "@/shared/utils/format": formatUtil,
    "./remoteNode": remoteNodeMod
  });
  const errNode = { id: "n-err", name: "异常显卡", source_type: "ssh", status: "error", mode: "live", gpu_type: "T4-16GB" };
  const okNode = { id: "n-ok", name: "正常显卡", source_type: "ssh", status: "running", mode: "live", gpu_type: "T4-16GB" };
  const propsData = vue.reactive({
    nodes: [errNode, okNode], loading: false, togglingNodeId: null, clearingStopped: false,
    reconcilingIds: new Set(), accounts: [], deploymentsByNode: {}, initialStateFilter: "attention"
  });
  const scope = vue.effectScope();
  try {
    const sec = scope.run(() => execSfcSetup(
      "features/accounts/PoolNodesSection.vue",
      ["nodeStatusMeta", "isAttentionNode", "filteredNodes"],
      {
        vue,
        "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false }) },
        "@/shared/utils/format": formatUtil,
        "./nodeRelease": nodeReleaseMod,
        "./remoteNode": remoteNodeMod,
        "../recipes/nodeSource": { isExclusivelyLocked: (n) => Boolean(n?.lock_holder?.trim()) },
        "./useNodeAccountPoints": { useNodeAccountPoints: () => ({ nowMs: vue.ref(Date.now()), nodePoints: () => undefined }) }
      },
      { withDefaults: (d) => d, defineProps: () => propsData, defineEmits: () => () => {} }
    ));
    assert.deepEqual(JSON.parse(JSON.stringify(sec.nodeStatusMeta(errNode))), { label: "异常", tone: "danger", pulse: false });
    assert.equal(sec.isAttentionNode(errNode), true);
    assert.equal(sec.isAttentionNode(okNode), false);
    assert.deepEqual(sec.filteredNodes.value.map((n) => n.id), ["n-err"]);
  } finally {
    scope.stop();
  }
});
test("抢卡自动清洗脏地区码并解除公开异步接口账号单选与强制直连限制",()=>{
  assert.equal(isPublicGrantAccount({ cli_managed: true, cli_web_oauth: true, cu_balance_reported: false }), true);
  assert.equal(isPublicGrantAccount({ cli_managed: false, cli_web_oauth: false, cu_balance_reported: false }), true);
  assert.equal(isPublicGrantAccount({ cli_managed: true, cli_web_oauth: false, cu_balance_reported: true }), false);
  assert.equal(isPublicGrantAccount({ cli_managed: false, cli_web_oauth: false, cu_balance_reported: true }), false);
  const exportsObj = {};
  const { outputText } = ts.transpileModule(source("features/racer/useRacerDraft.ts"), {
    compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.CommonJS }
  });
  runInNewContext(outputText, {
    exports: exportsObj,
    require(name) {
      if (name === "vue") return {};
      if (name === "vue-router") return {};
      if (name === "@/shared/stores/draftStore") return {};
      if (name === "@/shared/utils/safeStorage") return { safeLocal: { getItem: () => null, setItem: () => true, removeItem: () => true } };
      throw new Error("未提供依赖 " + name);
    }
  });
  assert.deepEqual([...exportsObj.pruneUnavailableRegions(["jp", "US", "us", "kr"], ["us", "sg"])], ["US"]);
  assert.deepEqual([...exportsObj.pruneUnavailableRegions(["JP", "KR"], [])], []);
  const racer = feature("racer/RacerPage");
  match(racer, /pruneUnavailableRegions/);
  assert.equal(racer.includes("mixedPublicAccounts"), false, "已放行公开异步接口多账号并发，不得残留混选拦截");
  assert.equal(racer.includes("directOnly"), false, "已放行公开异步接口多区域代理，不得残留强制直连锁定");
  assert.equal(racer.includes("poolEligibleAccounts"), false, "公开异步接口账号应纳入默认全池");
  assert.equal(racer.includes("solePublicAccount"), false, "不应再强制单选唯一公开接口账号");
});
test("五大核心页面录屏隐私打码覆盖齐全",()=>{
  assert.ok(!formatUtil.maskPrivacyText("节点「美西A100」通过 m-s-abcd1234 失败", true, [{ value: "美西A100", kind: "alias" }]).includes("美西A100"));
  assert.ok(!formatUtil.maskPrivacyText("节点「美西A100」通过 m-s-abcd1234 失败", true).includes("m-s-abcd1234"));
  match(feature("dashboard/DashboardPage"), /maskAccountAlias\(node\.account_alias,\s*ui\.privacyMask\)/);
  match(feature("dashboard/DashboardPage"), /formatDeploymentNode\(dep, host, ui\.privacyMask\)/);
  match(feature("accounts/AccountBatchesModal"), /maskAccountAlias\(props\.account\.alias,\s*ui\.privacyMask\)/);
  match(feature("accounts/GpuPoolPage"), /formatNodeLabel\(node, ui\.privacyMask\)/);
  match(feature("accounts/GpuPoolPage"), /displayNodeName\(pendingDeleteNode\)/);
  match(feature("accounts/GpuPoolPage"), /displayNodeName\(pendingForceDeleteNode\)/);
  match(feature("racer/RacerAccountPicker"), /maskAccountAlias\(acc\.alias,\s*ui\.privacyMask\)/);
  match(feature("racer/RacerPage"), /maskAccountAlias\(acc\.alias,\s*ui\.privacyMask\)/);
  match(feature("racer/ZeroCUT4Form"), /maskAccountAlias\(account\.alias,\s*ui\.privacyMask\)/);
  match(feature("proxies/ProxiesPage"), /ui\.privacyMask \? "订阅同步异常，详情已隐藏" : sub\.last_error/);
});
test("语音试验场异步部署元数据水合不清空预填音色，用户手动编辑后不再覆写", async ()=>{
  const audioCapsMod = execModule(source("features/playground/audioCapabilities.ts"), {
    "./kokoroSpeakers": execModule(source("features/playground/kokoroSpeakers.ts"))
  });
  const selectedVoice = vue.ref("");
  const propsData = vue.reactive({
    model: "Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice",
    apiKey: "sk-test-fake",
    protocol: "audio-speech",
    recipeId: undefined,
    deploymentPending: true,
    prefillPrompt: { id: 1, text: "水合预填台词", params: { voice: "Vivian", speed: 1.25, response_format: "wav" } }
  });
  const scope = vue.effectScope();
  try {
    const panel = scope.run(() => execSfcSetup(
      "features/playground/AudioPanel.vue",
      ["inputText", "speedInput", "responseFormat"],
      {
        vue: { ...vue, onBeforeUnmount: () => {}, onDeactivated: () => {} },
        "./modelFetch": { modelFetch: async () => ({}) },
        "@/shared/api/client": { resolveApiUrl: (p) => p },
        "@/shared/stores/uiStore": { useUiStore: () => ({ notify() {} }) },
        "@/shared/utils/format": formatUtil,
        "@/shared/utils/friendlyErrors": { translateHttpError: () => "", translateNetworkError: () => "" },
        "./audioCapabilities": audioCapsMod,
        "./useSpeechVoice": {
          useSpeechVoice: () => ({
            selection: selectedVoice, editorText: vue.ref(""), speakerGroups: vue.ref([]), designs: vue.ref([]),
            customAllowed: vue.ref(false), customLabel: vue.ref(""), compatible: vue.ref([]),
            libraryEnabled: vue.ref(false), libraryState: vue.ref("idle"), savedVoice: vue.ref(null),
            select: (v) => { selectedVoice.value = v; },
            loadVoices() {}, updateVoices() {}, resolve: (t) => ({ input: t, voice: selectedVoice.value, params: {} }),
            restore: (p) => { if (p?.voice) selectedVoice.value = String(p.voice); }
          })
        },
        "./archiveResult": { archiveNodeId: () => undefined },
        "./downloadName": { buildReadableDownloadName: () => "out.wav" },
        "./errorGuidance": { classifyPlaygroundError: () => null, sanitizeMediaMime }
      },
      { defineProps: () => propsData, defineEmits: () => () => {} }
    ));
    await vue.nextTick();
    assert.equal(panel.inputText.value, "水合预填台词");
    assert.equal(selectedVoice.value, "Vivian");
    assert.equal(panel.speedInput.value, 1.25);

    // 异步水合返回 recipeId：不得清空已预填的音色与语速
    propsData.recipeId = "qwen3-tts-custom";
    propsData.deploymentPending = false;
    await vue.nextTick();
    assert.equal(selectedVoice.value, "Vivian");
    assert.equal(panel.speedInput.value, 1.25);

    // 新的待水合预填到来后，用户主动改写台词必须撤销待水合预填，避免随后水合覆盖用户草稿
    propsData.recipeId = undefined;
    propsData.deploymentPending = true;
    await vue.nextTick();
    propsData.prefillPrompt = { id: 2, text: "第二次预填", params: { voice: "Serena", speed: 1.5 } };
    await vue.nextTick();
    panel.inputText.value = "用户刚改的台词";
    propsData.recipeId = "qwen3-tts-custom";
    propsData.deploymentPending = false;
    await vue.nextTick();
    assert.equal(panel.inputText.value, "用户刚改的台词");
  } finally {
    scope.stop();
  }
  match(feature("playground/PlaygroundPage"), /:deployment-pending=/);
});
test("媒体 Base64 解码严格执行安全白名单，严禁生成 HTML 或 SVG 同源 Blob",()=>{
  for (const ok of ["image/png", "image/jpeg", "image/webp", "image/gif"]) assert.equal(isSafeMediaMime(ok, "image"), true);
  for (const ok of ["video/mp4", "video/webm", "video/ogg"]) assert.equal(isSafeMediaMime(ok, "video"), true);
  for (const ok of ["audio/mpeg", "audio/wav", "audio/ogg"]) assert.equal(isSafeMediaMime(ok, "audio"), true);
  for (const bad of ["text/html", "image/svg+xml", "application/javascript", "text/xml"]) {
    assert.equal(isSafeMediaMime(bad), false);
    assert.throws(() => decodeBase64ToBlobUrl(`data:${bad};base64,QQ==`, "image/png", "image"), /不受支持的媒体类型/);
    assert.throws(() => decodeBase64ToBlobUrl("QQ==", bad, "video"), /不受支持的媒体类型/);
  }
  assert.throws(() => decodeBase64ToBlobUrl("data:image/png;base64,QQ==", "video/mp4", "video"), /不受支持的媒体类型/);
  assert.equal(sanitizeMediaMime("text/html", "video/mp4", "video"), "video/mp4");
  assert.equal(sanitizeMediaMime("text/html", "audio/wav", "audio"), "audio/wav");
  assert.equal(sanitizeMediaMime("image/svg+xml", "audio/mpeg", "audio"), "audio/mpeg");
  const created = decodeBase64ToBlobUrl("data:image/png;base64,QQ==", "image/png", "image");
  assert.ok(created.startsWith("blob:"));
  URL.revokeObjectURL(created);
  match(feature("playground/VideoPanel"), /isSafeMediaMime\(declaredMime,\s*"video"\)/);
  match(feature("playground/ImagePanel"), /decodeBase64ToBlobUrl\(entry\.b64_json,\s*"image\/png",\s*"image"\)/);
});
test("网关遗留策略允许保存、账本演练模式保留钻取、部署页合并活跃模型", async ()=>{
  const gwData = vue.ref({ routing_strategy: "", circuit_breaker_threshold: 3, circuit_breaker_cooldown_seconds: 60, max_retries: 2, timeout_seconds: 300 });
  const scope = vue.effectScope();
  try {
    const gw = scope.run(() => execSfcSetup(
      "features/settings/GatewayRoutingPanel.vue",
      ["routingStrategy", "normalizedLegacyStrategy", "canSave"],
      {
        vue,
        "@tanstack/vue-query": {
          useQuery: () => ({ data: gwData, isError: vue.ref(false), isLoading: vue.ref(false), isFetching: vue.ref(false), refetch() {} }),
          useMutation: () => ({ isPending: vue.ref(false), mutate() {} }),
          useQueryClient: () => ({ setQueryData() {}, invalidateQueries() {} })
        },
        "@/shared/api/client": { apiFetch: async () => ({}) },
        "@/shared/stores/uiStore": { useUiStore: () => ({ notify() {} }) },
        "@/shared/utils/format": formatUtil
      }
    ));
    assert.equal(gw.routingStrategy.value, "cache_aware");
    assert.equal(gw.normalizedLegacyStrategy.value, "（空配置）");
    assert.equal(gw.canSave.value, true);
  } finally {
    scope.stop();
  }
  match(feature("ledger/LedgerPage"), /syncingServerMode/);
  match(feature("ledger/LedgerPage"), /enabled:\s*modeResolved/);
  match(feature("deployments/DeploymentsPage"), /needsActiveSupplement/);
  match(feature("deployments/DeploymentsPage"), /status:\s*"active"/);
});
