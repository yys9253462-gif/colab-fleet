// 波次 2A（15/18）前端核心与运维模块 21 项修复专属行为回归测试
import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { runInNewContext } from "node:vm";
import ts from "typescript";
import * as vue from "vue";
import { parse as parseSfc } from "vue/compiler-sfc";
import * as formatUtil from "../src/shared/utils/format.ts";
import { normalizePreflightScore, resolvePreflightGrade } from "../src/shared/utils/preflightGrade.ts";
import { section } from "./r33-setup.js";

const srcUrl = (rel) => new URL("../src/" + rel, import.meta.url);
const readSrc = (rel) => readFileSync(srcUrl(rel), "utf8");
const stubIcon = new Proxy({}, { get: () => ({}) });

function execModule(code, imports = {}, globals = {}) {
  const exportsObj = {};
  const { outputText } = ts.transpileModule(code, {
    compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.CommonJS }
  });
  runInNewContext(outputText, {
    console,
    Date,
    Math,
    Number,
    String,
    Array,
    Object,
    Set,
    Map,
    RegExp,
    Error,
    Promise,
    URL,
    URLSearchParams,
    Headers,
    Response,
    DOMException,
    Event,
    EventTarget,
    AbortController,
    performance,
    setTimeout,
    clearTimeout,
    setInterval,
    clearInterval,
    ...globals,
    exports: exportsObj,
    require(name) {
      if (Object.hasOwn(imports, name)) return imports[name];
      if (name === "@/shared/utils/format") {
        return execModule(readSrc("shared/utils/format.ts"), imports, globals);
      }
      if (name === "@/shared/lazyModule") return { lazyModule: (_n, load) => load };
      if (name === "lucide-vue-next") return stubIcon;
      if (name.endsWith(".css") || name.endsWith(".vue")) return {};
      throw new Error("测试未提供模块依赖: " + name);
    }
  });
  return exportsObj;
}

function execSfcSetup(rel, exportNames, imports = {}, globals = {}) {
  const { descriptor } = parseSfc(readSrc(rel), { filename: rel });
  const tail = exportNames.length ? `\nexport { ${exportNames.join(", ")} };\n` : "";
  return execModule((descriptor.scriptSetup?.content ?? "") + tail, imports, globals);
}

const navigationMod = execModule(readSrc("app/layout/navigation.ts"));
const { resolveShortcutRoute } = navigationMod;
const deploymentListMod = execModule(readSrc("shared/api/deploymentList.ts"), {
  "./client": { apiFetch: async () => ({}) }
});
const { deploymentListQuery } = deploymentListMod;

class FakeApiError extends Error {
  constructor(status, detail) {
    super(detail);
    this.name = "ApiError";
    this.status = status;
    this.detail = detail;
  }
}

test("1648-1 & 1648-5: authStore 区分冷启首检与后台刷新不卸载路由树，登录中止旧请求且校验令牌非空", async () => {
  let token = "tok-initial";
  let statusCalls = [];
  const notices = [];
  const uiStub = {
    applySystemSettings() {},
    notify(type, title, detail) {
      notices.push({ type, title, detail });
    }
  };
  let nextStatusAction = async () => ({
    authenticated: true,
    initialized: true,
    version: "2.2.45",
    mode: "live",
    session_count: 2
  });
  let loginResponse = { access_token: "tok-new", expires_at: "2026-12-31T00:00:00Z", mode: "live" };

  const authMod = execModule(readSrc("shared/stores/authStore.ts"), {
    pinia: { defineStore: (_id, factory) => factory },
    vue,
    "./uiStore": { useUiStore: () => uiStub },
    "../api/client": {
      ApiError: FakeApiError,
      getStoredToken: () => token,
      setStoredToken: (v) => { token = v; },
      onUnauthorized: () => {},
      apiFetch: async (path, opts = {}) => {
        if (path === "/api/auth/status") {
          statusCalls.push(opts.signal);
          return nextStatusAction(opts.signal);
        }
        if (path === "/api/auth/login" || path === "/api/auth/setup") {
          return loginResponse;
        }
        return { ok: true };
      }
    }
  });

  const store = authMod.useAuthStore();
  assert.equal(store.loading.value, true);
  assert.equal(store.bootChecked.value, false);

  // 冷启动首检成功
  const ok1 = await store.refreshStatus();
  assert.equal(ok1, true);
  assert.equal(store.loading.value, false);
  assert.equal(store.bootChecked.value, true);
  assert.equal(store.authenticated.value, true);

  // 已登录态后台刷新：loading 绝不再次置真；网络瞬断时仅轻提示不写 statusError
  const gate = Promise.withResolvers();
  nextStatusAction = () => gate.promise;
  const bgPromise = store.refreshStatus();
  assert.equal(store.loading.value, false);
  assert.equal(store.refreshing.value, true);
  gate.reject(new FakeApiError(0, "网络波动"));
  const ok2 = await bgPromise;
  assert.equal(ok2, false);
  assert.equal(store.loading.value, false);
  assert.equal(store.statusError.value, "");
  assert.equal(store.authenticated.value, true);
  assert.equal(notices.length, 1);
  assert.equal(notices[0].type, "error");

  // 登录/设密写入新令牌时立即中止旧 inFlightStatus，防止慢失败覆盖刚登录的工作台
  const staleGate = Promise.withResolvers();
  nextStatusAction = () => staleGate.promise;
  const slowStatus = store.refreshStatus(true);
  const staleSignal = statusCalls.at(-1);
  assert.equal(staleSignal.aborted, false);
  await store.login("Pass1234!");
  assert.equal(staleSignal.aborted, true);
  staleGate.reject(new FakeApiError(0, "延迟报错"));
  await slowStatus;
  assert.equal(store.statusError.value, "");
  assert.equal(store.authenticated.value, true);

  // 空 access_token 拒绝置登录态
  token = "";
  store.markSignedOut();
  loginResponse = { access_token: "   ", expires_at: "" };
  await assert.rejects(() => store.login("Pass1234!"), (err) => err instanceof FakeApiError && err.status === 500);
  assert.equal(store.authenticated.value, false);
  assert.equal(token, "");

  // App.vue 根视图在已登录态也绝不因 statusError 卸载路由树
  assert.match(readSrc("app/App.vue"), /v-else-if="auth\.statusError && !auth\.authenticated"/);
});

test("1726-1: authStore 未登录态跨标签重新核验遇 503 进入可重试全屏错误页，且不误弹当前会话保持不变", async () => {
  let token = "";
  const notices = [];
  const uiStub = {
    applySystemSettings() {},
    notify(type, title, detail) {
      notices.push({ type, title, detail });
    }
  };
  let nextStatusAction = async () => ({
    authenticated: false,
    initialized: true,
    version: "2.2.45",
    mode: "live",
    session_count: 0
  });

  const authMod = execModule(readSrc("shared/stores/authStore.ts"), {
    pinia: { defineStore: (_id, factory) => factory },
    vue,
    "./uiStore": { useUiStore: () => uiStub },
    "../api/client": {
      ApiError: FakeApiError,
      getStoredToken: () => token,
      setStoredToken: (v) => { token = v; },
      onUnauthorized: () => {},
      apiFetch: async (path, opts = {}) => {
        if (path === "/api/auth/status") {
          return nextStatusAction(opts.signal);
        }
        return { ok: true };
      }
    }
  });

  const store = authMod.useAuthStore();

  // 1. 首次冷启动停在未登录页：bootChecked=true 且 authenticated=false
  const initOk = await store.refreshStatus();
  assert.equal(initOk, true);
  assert.equal(store.bootChecked.value, true);
  assert.equal(store.authenticated.value, false);
  assert.equal(store.loading.value, false);
  assert.equal(store.statusError.value, "");

  // 2. 另一标签页登录写入新令牌，本标签触发强制重检但服务返回 503：
  // 必须走阻塞核验写入 statusError 以呈现「重新连接」按钮，不得误弹「当前会话保持不变」
  token = "tok-from-other-tab";
  const failGate = Promise.withResolvers();
  nextStatusAction = () => failGate.promise;
  const retryPromise = store.refreshStatus(true);
  assert.equal(store.loading.value, true, "未登录态重新核验应进入阻塞核验分支");
  failGate.reject(new FakeApiError(503, "演练服务暂时不可用"));
  const failedOk = await retryPromise;
  assert.equal(failedOk, false);
  assert.equal(store.loading.value, false);
  assert.equal(store.authenticated.value, false);
  assert.match(store.statusError.value, /暂时无法连接管理服务/);
  assert.equal(notices.length, 0, "未登录态核验失败不得弹出保活错误提示");

  // 3. 点击「重新连接」再次强制重检成功：清空错误并进入已登录态
  const recoverGate = Promise.withResolvers();
  nextStatusAction = () => recoverGate.promise;
  const recoverPromise = store.refreshStatus(true);
  assert.equal(store.loading.value, true);
  recoverGate.resolve({
    authenticated: true,
    initialized: true,
    version: "2.2.45",
    mode: "live",
    session_count: 1
  });
  const recoveredOk = await recoverPromise;
  assert.equal(recoveredOk, true);
  assert.equal(store.loading.value, false);
  assert.equal(store.statusError.value, "");
  assert.equal(store.authenticated.value, true);

  // 4. 恢复已登录态后的强制刷新遇 503：仍保持后台静默不卸载路由树，仅轻提示保活
  const bgGate = Promise.withResolvers();
  nextStatusAction = () => bgGate.promise;
  const bgPromise = store.refreshStatus(true);
  assert.equal(store.loading.value, false, "已登录态后台刷新不得再次置真 loading");
  bgGate.reject(new FakeApiError(503, "演练瞬断"));
  const bgOk = await bgPromise;
  assert.equal(bgOk, false);
  assert.equal(store.statusError.value, "");
  assert.equal(store.authenticated.value, true);
  assert.equal(notices.length, 1);
  assert.equal(notices[0].title, "刷新会话状态失败");
});

test("1648-5: apiFetch 对 200 非 JSON HTML/文本正文显式抛错，拒绝静默空对象", async () => {
  const mkClient = (resp) =>
    execModule(
      readSrc("shared/api/client.ts"),
      {
        "@/shared/utils/friendlyErrors": {
          extractValidationErrors: () => [],
          translateHttpError: (_s, _p, raw) => raw || "错误",
          translateNetworkError: () => "网络失败"
        },
        "@/shared/utils/pendingOAuth": {
          changeLoginMarker() {},
          clearPendingOAuth() {},
          loginChangedEvent: "login-changed"
        },
        "@/shared/utils/safeStorage": {
          safeLocal: { getItem: () => "tok", setItem() {}, removeItem() {}, clearMemory() {}, invalidateMemoryKey() {} }
        }
      },
      { fetch: async () => resp }
    );

  // 200 text/html 反代回落首页 -> 必须报 ApiError
  const htmlClient = mkClient(
    new Response("<!doctype html><html><body>首页</body></html>", {
      status: 200,
      headers: { "Content-Type": "text/html; charset=utf-8" }
    })
  );
  await assert.rejects(
    () => htmlClient.apiFetch("/api/accounts"),
    (err) => err instanceof htmlClient.ApiError && err.status === 200 && /网页内容/.test(err.message)
  );

  // 200 text/plain 非法 JSON -> 必须报 ApiError
  const textClient = mkClient(
    new Response("gateway ok", {
      status: 200,
      headers: { "Content-Type": "text/plain" }
    })
  );
  await assert.rejects(
    () => textClient.apiFetch("/api/accounts"),
    (err) => err instanceof textClient.ApiError && /格式有误/.test(err.message)
  );

  // 204 无内容 -> 允许返回空对象
  const noContentClient = mkClient(new Response(null, { status: 204 }));
  assert.deepEqual(JSON.parse(JSON.stringify(await noContentClient.apiFetch("/api/noop", { method: "DELETE" }))), {});
});

test("1648-2: useEventStream 连接稳定超过窗口后再清 retryCount，并向换票请求透传 AbortSignal", async () => {
  const timers = [];
  let nextTimerId = 1;
  const win = Object.assign(new EventTarget(), {
    setTimeout(fn, ms) {
      const id = nextTimerId++;
      timers.push({ id, fn, ms, cleared: false });
      return id;
    },
    clearTimeout(id) {
      const t = timers.find((item) => item.id === id);
      if (t) t.cleared = true;
    }
  });

  const sources = [];
  class FakeEventSource {
    constructor(url) {
      this.url = url;
      this.closed = false;
      sources.push(this);
    }
    addEventListener() {}
    close() {
      this.closed = true;
    }
  }

  const ticketSignals = [];
  let ticketResponder = async () => ({ ticket: "nxt-1" });
  const mod = execModule(
    readSrc("shared/api/useEventStream.ts"),
    {
      vue: { ...vue, onBeforeUnmount() {} },
      "./client": {
        ApiError: FakeApiError,
        resolveApiUrl: (p) => p,
        apiFetch: async (_path, opts = {}) => {
          ticketSignals.push(opts.signal);
          return ticketResponder(opts.signal);
        }
      }
    },
    { window: win, EventSource: FakeEventSource, navigator: { onLine: true } }
  );

  // 场景 A：每次 onopen 后未满 10 秒就 onerror -> retryCount 严格累加直至触达 maxRetries 停在 error
  const stream = mod.useEventStream({
    url: "/api/racer/stream?mode=live",
    maxRetries: 2,
    stableResetMs: 10_000
  });
  await stream.connect();
  assert.equal(sources.length, 1);

  // 模拟建连瞬间后立即断流（不触发 10s 稳定定时器）
  sources[0].onopen();
  assert.equal(stream.status.value, "open");
  sources[0].onerror();
  assert.equal(stream.retryCount.value, 1);
  assert.equal(stream.status.value, "reconnecting");

  // 触发第 1 次退避重连，再次建连后立即断流
  const retry1 = timers.filter((t) => !t.cleared).at(-1);
  assert.ok(retry1);
  retry1.fn();
  await new Promise((r) => setImmediate(r));
  assert.equal(sources.length, 2);
  sources[1].onopen();
  assert.equal(stream.retryCount.value, 1, "未过稳定窗口前不得清零 retryCount");
  sources[1].onerror();
  assert.equal(stream.retryCount.value, 2);

  // 触发第 2 次退避重连，再次立即断流 -> 触达 maxRetries=2，进入终态 error
  const retry2 = timers.filter((t) => !t.cleared).at(-1);
  retry2.fn();
  await new Promise((r) => setImmediate(r));
  sources[2].onopen();
  sources[2].onerror();
  assert.equal(stream.status.value, "error");
  assert.equal(stream.retryCount.value, 2);

  // 场景 B：连接持续存活超过 10s 稳定窗口后，retryCount 清零
  const stream2 = mod.useEventStream({
    url: "/api/racer/stream?mode=live",
    maxRetries: 3,
    stableResetMs: 10_000
  });
  await stream2.connect();
  sources.at(-1).onerror();
  assert.equal(stream2.retryCount.value, 1);
  const tReconnect = timers.filter((t) => !t.cleared).at(-1);
  tReconnect.fn();
  await new Promise((r) => setImmediate(r));
  sources.at(-1).onopen();
  assert.equal(stream2.retryCount.value, 1);
  const stableTimer = timers.find((t) => !t.cleared && t.ms === 10_000);
  assert.ok(stableTimer, "应注册 10 秒稳定窗口定时器");
  stableTimer.fn();
  assert.equal(stream2.retryCount.value, 0);

  // 场景 C：换票在途调用 disconnect() 必须中止传给 apiFetch 的 AbortSignal
  const pendingTicket = Promise.withResolvers();
  ticketResponder = () => pendingTicket.promise;
  const connectPromise = stream2.connect();
  const inFlightSignal = ticketSignals.at(-1);
  assert.ok(inFlightSignal instanceof AbortSignal);
  assert.equal(inFlightSignal.aborted, false);
  stream2.disconnect();
  assert.equal(inFlightSignal.aborted, true);
  pendingTicket.reject(new DOMException("aborted", "AbortError"));
  await connectPromise;
});

test("1648-3/4/6/8/9: DashboardPage 演练与混合未公开口径、活跃部署直查、临期去穿透、显存排待核实与 signal 透传", async () => {
  const accountsData = vue.ref({
    mode: "simulation",
    total: 0,
    total_cu_balance: 0,
    usable_cu_balance: 0,
    total_burn_rate_cu_per_hour: 2.5,
    active_billing_nodes_count: 1,
    pool_runway_hours_at_current_burn: 0,
    burn_forecast_text: "余额已耗尽，请及时充值或停机",
    items: []
  });
  const nodesData = vue.ref({
    items: [
      { id: "node-live-1", name: "正常卡", source_type: "colab", status: "running", vram_used_gb: 12, vram_total_gb: 24, gpu_temperature_c: 60, gpu_util_percent: 45 },
      { id: "node-adopt-2", name: "待核实认领卡", source_type: "colab", status: "running", vram_used_gb: 0, vram_total_gb: 40, gpu_temperature_c: null, gpu_util_percent: 0 }
    ]
  });
  const preflightData = vue.ref({
    ready_score: 78,
    expiring_soon_cu: 99,
    expiring_accounts_count: 3,
    recent_failed_logins: 0
  });
  const deploymentsData = vue.ref({
    items: [],
    total: 52,
    running_count: 1
  });

  const registeredQueries = [];
  const fetchCalls = [];
  const remoteNodeMod = execModule(readSrc("features/accounts/remoteNode.ts"), {
    vue,
    "@/shared/utils/safeStorage": { safeSession: { getItem: () => null, setItem() {}, removeByPrefix() {} } }
  });

  const scope = vue.effectScope();
  try {
    const page = scope.run(() =>
      execSfcSetup(
        "features/dashboard/DashboardPage.vue",
        [
          "runwayLabel",
          "burnWarning",
          "fleetPanelSubtitle",
          "fleetVramUsed",
          "fleetVramTotal",
          "fleetVramPct",
          "expiringSoonTotal",
          "expiringAccountsCount",
          "isBrandNewWorkspace",
          "readyGrade"
        ],
        {
          vue,
          "vue-router": { useRouter: () => ({ push() {} }) },
          "@tanstack/vue-query": {
            useQuery: (opts) => {
              registeredQueries.push(opts);
              const key0 = opts.queryKey[0];
              const map = {
                "accounts-summary": accountsData,
                "pool-nodes": nodesData,
                "system-preflight": preflightData,
                "recipe-deployments": deploymentsData
              };
              return {
                data: map[key0] || vue.ref(null),
                isLoading: vue.ref(false),
                isFetching: vue.ref(false),
                isError: vue.ref(false),
                refetch: async () => ({})
              };
            },
            useMutation: () => ({ isPending: vue.ref(false), mutate() {} }),
            useQueryClient: () => ({ invalidateQueries() {} })
          },
          "@/shared/api/client": {
            apiFetch: async (path, opts) => {
              fetchCalls.push({ path, signal: opts?.signal });
              return {};
            }
          },
          "@/features/ledger/ledgerRecords": execModule(readSrc("features/ledger/ledgerRecords.ts"), { "@/shared/utils/format": formatUtil }),
          "@/shared/api/deploymentList": {
            deploymentListQuery: (params = {}) => {
              const q = deploymentListQuery(params);
              return {
                ...q,
                queryFn: ({ signal }) => {
                  fetchCalls.push({ path: `/api/recipes/deployments?status=${params.status || ""}`, signal });
                  return Promise.resolve({});
                }
              };
            }
          },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/preflightGrade": { normalizePreflightScore, resolvePreflightGrade },
          "@/shared/stores/draftStore": { useDraftStore: () => ({}) },
          "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false, notify() {}, openHealthCheck() {}, openQuotaCalc() {} }) },
          "@/features/accounts/nodeRelease": { needsReleaseCheck: () => false },
          "@/features/accounts/remoteNode": remoteNodeMod,
          "@/features/recipes/nodeSource": { isExclusivelyLocked: (n) => Boolean(n?.lock_holder?.trim()) }
        }
      )
    );

    // 1648-4: 定向拉取活跃部署，且有历史 total=52 时不误判空库
    const deployQ = registeredQueries.find((q) => q.queryKey[0] === "recipe-deployments");
    assert.deepEqual(JSON.parse(JSON.stringify(deployQ.queryKey[1])), { limit: 50, status: "active" });
    assert.equal(page.isBrandNewWorkspace.value, false);

    // 1648-9: 全部 4 处共享轮询查询均透传 signal
    for (const key of ["accounts-summary", "ledger-summary-30d", "pool-nodes", "system-preflight"]) {
      const q = registeredQueries.find((item) => item.queryKey[0] === key);
      const ctrl = new AbortController();
      await q.queryFn({ signal: ctrl.signal });
      assert.equal(fetchCalls.at(-1).signal, ctrl.signal, `${key} 必须透传 signal`);
    }

    // 1648-3 场景 A: 仿真演练模式不误报「余额已耗尽」红警，副标题不出现「请及时充值或停机」
    assert.doesNotMatch(page.runwayLabel.value, /余额已耗尽/);
    assert.equal(page.burnWarning.value, false);
    assert.doesNotMatch(page.fleetPanelSubtitle.value, /请及时充值|耗尽/);

    // 1648-3 场景 B: 真实模式混合 0 余额公开号 + 未公开余额号 -> 提示待核对而非红警
    accountsData.value = {
      mode: "live",
      total: 2,
      total_cu_balance: 0,
      usable_cu_balance: 0,
      total_burn_rate_cu_per_hour: 1.8,
      active_billing_nodes_count: 1,
      pool_runway_hours_at_current_burn: 0,
      burn_forecast_text: "余额已耗尽",
      items: [
        { id: "a1", status: "active", cu_balance: 0, cu_balance_reported: true, expiring_soon_cu: 0 },
        { id: "a2", status: "active", cu_balance: 0, cu_balance_reported: false, expiring_soon_cu: 50 }
      ]
    };
    assert.equal(page.runwayLabel.value, "含未公开余额账号，待核对");
    assert.equal(page.burnWarning.value, false);
    assert.match(page.fleetPanelSubtitle.value, /未公开余额/);

    // 1648-6: preflight 残留 99 且仅有未公开/冻结/禁用账号含临期 -> 统一归零，不受脏缓存与禁用号穿透污染
    accountsData.value = {
      ...accountsData.value,
      items: [
        { id: "a-frozen", status: "frozen", cu_balance: 20, cu_balance_reported: true, expiring_soon_cu: 20 },
        { id: "a-disabled", status: "disabled", cu_balance: 15, cu_balance_reported: true, expiring_soon_cu: 15 },
        { id: "a-unreported", status: "active", cu_balance: 0, cu_balance_reported: false, expiring_soon_cu: 30 }
      ]
    };
    assert.equal(page.expiringSoonTotal.value, 0);
    assert.equal(page.expiringAccountsCount.value, 0);

    // 真实正常临期账号精确累加
    accountsData.value = {
      ...accountsData.value,
      items: [
        ...accountsData.value.items,
        { id: "a-ok", status: "active", cu_balance: 12.5, cu_balance_reported: true, expiring_soon_cu: 12.5 }
      ]
    };
    assert.equal(page.expiringSoonTotal.value, 12.5);
    assert.equal(page.expiringAccountsCount.value, 1);

    // 1648-8: 总显存水位排除遥测待核实节点（仅算 12 / 24 GB = 50%）
    assert.equal(page.fleetVramUsed.value, 12);
    assert.equal(page.fleetVramTotal.value, 24);
    assert.equal(page.fleetVramPct.value, 50);

    // 1642-8: 78 分统一为 B 级
    assert.equal(page.readyGrade.value.level, "B");
  } finally {
    scope.stop();
  }
});

test("1648-7 & 1642-5: MiniLineChart 保留跨日净冲回负值且不误判全零；LedgerPage 账号分布与显卡分布统一净冲回", () => {
  const scope = vue.effectScope();
  try {
    const propsData = vue.reactive({
      data: [
        { label: "12-01", value: -3.5, detail: "停机冲回" },
        { label: "12-02", value: 0, detail: "无运行" }
      ],
      height: 176,
      tone: "sky",
      variant: "bar",
      unit: "计算单元",
      digits: 2,
      showArea: true,
      showGrid: true,
      emptyText: "",
      zeroText: ""
    });
    const chart = scope.run(() =>
      execSfcSetup(
        "shared/components/MiniLineChart.vue",
        ["sanitizedPoints", "allZero", "hasNegative", "domainMin", "domainMax", "zeroY", "coords", "yTicks"],
        { vue: { ...vue, onMounted() {}, onBeforeUnmount() {} } },
        { withDefaults: () => propsData, defineProps: () => propsData }
      )
    );

    assert.equal(chart.sanitizedPoints.value[0].value, -3.5, "负值不得被截断为 0");
    assert.equal(chart.allZero.value, false, "仅含负冲回的窗口不得误判全零");
    assert.equal(chart.hasNegative.value, true);
    assert.ok(chart.domainMin.value < 0);
    assert.ok(chart.coords.value[0].y > chart.zeroY.value, "负值点应绘制在零基线之下");

    // 正负混合数据：零基线在纵轴刻度中存在
    propsData.data = [
      { label: "12-01", value: 10 },
      { label: "12-02", value: -4 }
    ];
    assert.ok(chart.domainMax.value > 0 && chart.domainMin.value < 0);
    assert.ok(chart.yTicks.value.some((t) => t.isZero));

    // 全零数据：allZero 仍准确为 true
    propsData.data = [{ label: "12-01", value: 0 }];
    assert.equal(chart.allZero.value, true);
  } finally {
    scope.stop();
  }

  // LedgerPage 账号分布按绝对值比例与绿色净冲回标记对齐显卡分布
  const ledgerSrc = readSrc("features/ledger/LedgerPage.vue");
  const { maxAccountSpend } = section(
    "LedgerPage.vue",
    "const maxGpuSpend",
    "const runwaySubtitle",
    {
      byGpuList: vue.ref([{ consumed_cu: -8 }]),
      byAccountList: vue.ref([{ consumed_cu: -12 }, { consumed_cu: -3 }])
    },
    "maxAccountSpend"
  );
  assert.equal(maxAccountSpend.value, 12);
  assert.match(ledgerSrc, /Math\.abs\(item\.consumed_cu\)\s*\/\s*maxAccountSpend/);
  assert.match(ledgerSrc, /background:\s*item\.consumed_cu\s*<\s*0\s*\?\s*'#10b981'\s*:\s*undefined,\s*width:\s*`\$\{Math\.max\(4,\s*\(Math\.abs\(item\.consumed_cu\)\s*\/\s*maxAccountSpend\)/);
});

test("1648-8: CommandPaletteModal 使用 formatNodeLabel 脱敏、待核实文案并过滤无主云卡", async () => {
  formatUtil.resetNodeLabels();
  const remoteNodeMod = execModule(readSrc("features/accounts/remoteNode.ts"), {
    vue,
    "@/shared/utils/safeStorage": { safeSession: { getItem: () => null, setItem() {}, removeByPrefix() {} } }
  });
  const scope = vue.effectScope();
  try {
    const palette = scope.run(() =>
      execSfcSetup(
        "features/onboarding/CommandPaletteModal.vue",
        ["cachedNodes", "allItems"],
        {
          vue: { ...vue, onMounted() {}, onBeforeUnmount() {} },
          "vue-router": { useRouter: () => ({ push() {}, resolve: () => ({ meta: {} }) }) },
          "@tanstack/vue-query": { useQueryClient: () => ({ fetchQuery: async () => null }) },
          "@/app/layout/navigation": { navItems: [] },
          "@/shared/api/client": { apiFetch: async () => ({}) },
          "@/shared/stores/authStore": { useAuthStore: () => ({ refreshStatus: async () => true }) },
          "@/shared/stores/draftStore": { useDraftStore: () => ({ setWorkbenchNodeDraft() {}, setDeployNodeDraft() {} }) },
          "@/shared/stores/uiStore": {
            useUiStore: () => ({
              privacyMask: true,
              darkMode: true,
              density: "comfortable",
              commandPaletteOpen: false,
              hasTopModalOpen: false,
              registerModalOpen() {},
              registerModalClose() {},
              notify() {}
            })
          },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/overlayStack": { isTopOverlay: () => false, pushOverlay() {}, removeOverlay: () => false, trapTabKeyInContainer() {} },
          "@/features/accounts/remoteNode": remoteNodeMod,
          "../recipes/vramEstimate": { defaultVramGb: () => 16 }
        },
        { withDefaults: () => ({ open: false }), defineProps: () => ({ open: false }), defineEmits: () => () => {} }
      )
    );

    palette.cachedNodes.value = [
      { id: "node-adopt-1", mode: "live", name: "机密真名节点A", gpu_type: "A100-40GB", source_type: "colab", status: "running", vram_used_gb: 0, vram_total_gb: 40, gpu_temperature_c: null, gpu_util_percent: 0, account_missing: false },
      { id: "node-orphan-2", mode: "live", name: "已删账号节点B", gpu_type: "L4-24GB", source_type: "colab", status: "running", vram_used_gb: 4, vram_total_gb: 24, gpu_temperature_c: 55, gpu_util_percent: 20, account_missing: true }
    ];

    const nodes = palette.allItems.value.filter((item) => item.group === "直达在线显卡工作台");
    assert.equal(nodes.length, 1, "必须过滤掉 account_missing 云端节点");
    assert.doesNotMatch(nodes[0].title, /机密|真名/);
    assert.match(nodes[0].title, /A100-40GB #01/);
    assert.match(nodes[0].subtitle, /显存遥测待核实/);
  } finally {
    scope.stop();
  }
});

test("1648-10 & 1642-8: HealthCheckModal 仅 404 降级、并发取消防乱序、回写缓存且统一四级评分", async () => {
  const calls = [];
  const cachedWrites = [];
  let handler = async () => ({ ready_score: 78, checks: [], expiring_soon_cu: 0, expiring_accounts_count: 0, recent_failed_logins: 0, locked_sources_count: 0, active_sessions_count: 1, db_size_bytes: 1024 });

  const scope = vue.effectScope();
  try {
    const propsData = vue.reactive({ open: false });
    const modal = scope.run(() =>
      execSfcSetup(
        "features/onboarding/HealthCheckModal.vue",
        ["runCheck", "report", "checkError", "fallbackNotice", "grade"],
        {
          vue: { ...vue, onBeforeUnmount() {} },
          "vue-router": { useRouter: () => ({ push() {} }) },
          "@tanstack/vue-query": {
            useQueryClient: () => ({
              setQueryData: (key, val) => cachedWrites.push({ key, val })
            })
          },
          "@/shared/api/client": {
            ApiError: FakeApiError,
            apiFetch: async (path, opts = {}) => {
              calls.push({ path, signal: opts.signal });
              return handler(path, opts.signal);
            }
          },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/preflightGrade": { normalizePreflightScore, resolvePreflightGrade }
        },
        { defineProps: () => propsData, defineEmits: () => () => {} }
      )
    );

    // 401 鉴权过期：绝不发 4 路降级请求，直接报错
    calls.length = 0;
    handler = async () => { throw new FakeApiError(401, "登录会话已失效"); };
    await modal.runCheck();
    assert.deepEqual(calls.map((c) => c.path), ["/api/system/preflight"]);
    assert.equal(modal.report.value, null);
    assert.match(modal.checkError.value, /登录会话已失效/);

    // 404 旧版后端：允许走 4 路降级且全部透传 signal
    calls.length = 0;
    handler = async (path) => {
      if (path === "/api/system/preflight") throw new FakeApiError(404, "未实现");
      if (path === "/api/health") return { status: "ok", version: "2.0.0", mode: "live" };
      if (path === "/api/accounts") return { total: 1 };
      if (path === "/api/pool/nodes") return { items: [{ status: "running" }] };
      if (path === "/api/auth/lockouts") return { items: [] };
      return null;
    };
    await modal.runCheck();
    assert.equal(calls.length, 5);
    assert.ok(calls.every((c) => c.signal instanceof AbortSignal));
    assert.equal(modal.report.value.ready_score, 100);
    assert.ok(modal.fallbackNotice.value.length > 0);

    // 并发重检：第二次立即中止第一次，旧响应迟到不覆盖新结果，且成功回写 ["system-preflight"]
    calls.length = 0;
    const first = Promise.withResolvers();
    const second = Promise.withResolvers();
    let idx = 0;
    handler = () => (++idx === 1 ? first.promise : second.promise);
    const p1 = modal.runCheck();
    const sig1 = calls[0].signal;
    const p2 = modal.runCheck();
    assert.equal(sig1.aborted, true, "新体检请求必须中止旧请求");
    second.resolve({ ready_score: 78, checks: [], expiring_soon_cu: 0, expiring_accounts_count: 0, recent_failed_logins: 0, locked_sources_count: 0, active_sessions_count: 1, db_size_bytes: 512 });
    await p2;
    first.resolve({ ready_score: 20, checks: [], expiring_soon_cu: 0, expiring_accounts_count: 0, recent_failed_logins: 0, locked_sources_count: 0, active_sessions_count: 1, db_size_bytes: 512 });
    await p1;
    assert.equal(modal.report.value.ready_score, 78);
    assert.equal(modal.grade.value.level, "B");
    assert.deepEqual(JSON.parse(JSON.stringify(cachedWrites.at(-1).key)), ["system-preflight"]);
  } finally {
    scope.stop();
  }
});

test("1648-9 & 1648-11 & 1648-12: AppShell 5 处 query 透传 signal、活跃部署查询、模式同步、macOS 物理键位与跨标签外观同步", async () => {
  // 1. macOS Option 组合键产出特殊字符时，物理键位 ev.code 仍精准命中 12 个切页路由
  assert.equal(resolveShortcutRoute({ code: "Digit1", key: "¡" }), "/dashboard");
  assert.equal(resolveShortcutRoute({ code: "Digit0", key: "º" }), "/settings");
  assert.equal(resolveShortcutRoute({ code: "Minus", key: "–" }), "/gpu-pool");
  assert.equal(resolveShortcutRoute({ code: "Equal", key: "≠" }), "/training");
  assert.equal(resolveShortcutRoute({ code: "", key: "6" }), "/deployments");

  // 2. uiStore 跨标签同步主题、字号、密度与隐私开关
  const storeMap = new Map();
  const fakeLocalStorage = {
    getItem: (k) => (storeMap.has(k) ? storeMap.get(k) : null),
    setItem: (k, v) => { storeMap.set(k, String(v)); },
    removeItem: (k) => { storeMap.delete(k); }
  };
  const win = Object.assign(new EventTarget(), { localStorage: fakeLocalStorage });
  const attrs = new Map();
  const classes = new Set();
  const cssProps = new Map();
  const fakeDoc = {
    title: "",
    documentElement: {
      dataset: {},
      style: { setProperty: (k, v) => cssProps.set(k, v) },
      classList: { toggle: (name, flag) => (flag ? classes.add(name) : classes.delete(name)) },
      setAttribute: (k, v) => attrs.set(k, v),
      removeAttribute: (k) => attrs.delete(k)
    }
  };
  const safeStorageMod = execModule(readSrc("shared/utils/safeStorage.ts"), {}, { window: win });
  const uiMod = execModule(
    readSrc("shared/stores/uiStore.ts"),
    {
      pinia: { defineStore: (_id, factory) => factory },
      vue: { ...vue, onScopeDispose() {} },
      "@/shared/utils/safeStorage": safeStorageMod
    },
    { window: win, document: fakeDoc }
  );
  const ui = uiMod.useUiStore();
  assert.equal(ui.darkMode.value, true);
  assert.equal(ui.fontScale.value, 100);
  assert.equal(ui.density.value, "comfortable");

  const dispatchStorage = (key, value) => {
    if (value === null) fakeLocalStorage.removeItem(key);
    else fakeLocalStorage.setItem(key, value);
    const ev = new Event("storage");
    Object.defineProperty(ev, "key", { value: key });
    Object.defineProperty(ev, "storageArea", { value: fakeLocalStorage });
    win.dispatchEvent(ev);
  };
  dispatchStorage(uiMod.THEME_STORAGE_KEY, "light");
  assert.equal(ui.darkMode.value, false);
  assert.equal(classes.has("dark"), false);

  dispatchStorage(uiMod.FONT_SCALE_STORAGE_KEY, "125");
  assert.equal(ui.fontScale.value, 125);
  assert.equal(cssProps.get("--nexus-font-scale"), "1.25");

  dispatchStorage(uiMod.DENSITY_STORAGE_KEY, "compact");
  assert.equal(ui.density.value, "compact");
  assert.equal(attrs.get("data-density"), "compact");

  // 3. AppShell 5 处 queryFn 均透传 signal、使用 status=active，并同步 auth.runtimeMode
  const queries = [];
  const syncedModes = [];
  const fetchSignals = [];
  const settingsData = vue.ref({ mode: "simulation", site_title: "测试台", privacy_mask_default: true });
  const scope = vue.effectScope();
  try {
    scope.run(() =>
      execSfcSetup(
        "app/layout/AppShell.vue",
        [],
        {
          vue: { ...vue, onMounted() {}, onBeforeUnmount() {} },
          "vue-router": { useRoute: () => ({ path: "/dashboard", meta: {}, query: {} }), useRouter: () => ({ push() {}, replace() {} }) },
          "@tanstack/vue-query": {
            useQuery: (opts) => {
              queries.push(opts);
              return { data: opts.queryKey[0] === "system-settings" ? settingsData : vue.ref(null) };
            },
            useQueryClient: () => ({ invalidateQueries() {}, refetchQueries: async () => {} })
          },
          "@/shared/utils/safeStorage": { safeLocal: { getItem: () => null, setItem() {} } },
          "@/features/ledger/ledgerRecords": execModule(readSrc("features/ledger/ledgerRecords.ts"), { "@/shared/utils/format": formatUtil }),
          "@/shared/api/deploymentList": { deploymentListQuery },
          "@/shared/api/client": {
            apiFetch: async (path, opts) => {
              fetchSignals.push({ path, signal: opts?.signal });
              return {};
            }
          },
          "@/features/settings/usePanelUpdates": { providePanelUpdates: () => ({ status: vue.ref(null), available: vue.ref(false) }) },
          "@/features/onboarding/progress": { onboardingStepCount: 4, resolveOnboardingProgress: () => [] },
          "@/shared/stores/authStore": {
            useAuthStore: () => ({ version: "2.2.45", syncRuntimeMode: (m) => syncedModes.push(m), logout: async () => true })
          },
          "@/shared/stores/uiStore": {
            useUiStore: () => ({ siteTitle: "星穹算力台", applySystemSettings() {}, hasTopModalOpen: false, toasts: [] })
          },
          "./navigation": { mobilePrimaryNav: [], navGroups: [], overviewItem: { to: "/dashboard" }, resolveShortcutRoute }
        },
        { navigator: { onLine: true, platform: "MacIntel" } }
      )
    );
    assert.equal(syncedModes.at(-1), "simulation");
    const deployQ = queries.find((q) => q.queryKey[0] === "recipe-deployments");
    assert.deepEqual(JSON.parse(JSON.stringify(deployQ.queryKey[1])), { limit: 50, status: "active" });
    for (const key of ["system-settings", "accounts-summary", "pool-nodes", "proxies-overview", "settings-onboarding"]) {
      const q = queries.find((item) => item.queryKey[0] === key);
      const ctrl = new AbortController();
      await q.queryFn({ signal: ctrl.signal });
      assert.equal(fetchSignals.at(-1).signal, ctrl.signal, `AppShell ${key} 必须透传 signal`);
    }
  } finally {
    scope.stop();
  }

  // 4. 固定字号已改为语义字阶或跟随 --nexus-font-scale
  assert.doesNotMatch(readSrc("app/layout/AppShell.vue"), /text-\[16px\]|text-\[18px\]|text-\[20px\]/);
  assert.match(readSrc("app/layout/NavigationMenu.vue"), /\.rail-hint[\s\S]*?calc\(\.75rem \* var\(--nexus-font-scale/);
  assert.match(readSrc("shared/components/MetricCard.vue"), /\.metric-value\s*\{\s*font-size:\s*calc\(1\.5rem \* var\(--nexus-font-scale/);
  assert.match(readSrc("features/auth/LoginPage.vue"), /\.entry-form h2\s*\{\s*font-size:\s*calc\(clamp\(/);
});

test("1642-1: InteractiveTerminalPanel 收到 help 系统回执自动解锁且 ws.send 抛错立即复位", () => {
  const runningCmd = vue.ref(false);
  const commandInput = vue.ref("help");
  const historyCursor = vue.ref(-1);
  const lines = vue.ref([]);
  const notices = [];
  let stopCount = 0;
  let shouldThrow = false;
  const socket = {
    readyState: 1,
    send() {
      if (shouldThrow) throw new Error("socket closed");
    }
  };

  // 测试 sendCommand 与 cancelCommand 捕错复位
  const cmds = section(
    "InteractiveTerminalPanel.vue",
    "function cancelCommand()",
    "function handleInputKeydown",
    {
      runningCmd,
      commandInput,
      historyCursor,
      language: vue.ref("bash"),
      ws: socket,
      WebSocket: { OPEN: 1 },
      ui: { notify: (...args) => notices.push(args) },
      commandLanguage: (l) => l,
      appendLine: (type, text) => lines.value.push({ type, text }),
      startCmdTimer: () => { runningCmd.value = true; },
      stopCmdTimer: () => { runningCmd.value = false; stopCount += 1; },
      recordHistory() {}
    },
    "sendCommand,cancelCommand"
  );

  // 发送 help 进入 runningCmd=true
  assert.equal(cmds.sendCommand(), true);
  assert.equal(runningCmd.value, true);

  // 测试 onmessage 收到 type: "system" 时立即调用 stopCmdTimer(true) 解锁
  const onMsg = section(
    "InteractiveTerminalPanel.vue",
    "socket.onmessage = (event) =>",
    "socket.onerror =",
    {
      socket,
      ws: socket,
      isUnmounted: false,
      mySeq: 1,
      connectSeq: 1,
      lastPacketAt: 0,
      allowedWakeRetry: true,
      pendingPingAt: null,
      runningCmd,
      lines,
      stopCmdTimer: () => { runningCmd.value = false; stopCount += 1; },
      appendLine: (type, text) => lines.value.push({ type, text })
    },
    "onmessage:socket.onmessage"
  );
  onMsg.onmessage({ data: JSON.stringify({ type: "system", message: "内置快捷指令：help" }) });
  assert.equal(runningCmd.value, false, "收到 help 的 system 帧后必须解锁输入");
  assert.equal(stopCount, 1);

  // ws.send 抛错时必须立即复位 runningCmd、保留输入草稿并给出错误反馈
  commandInput.value = "nvidia-smi";
  shouldThrow = true;
  assert.equal(cmds.sendCommand(), false);
  assert.equal(runningCmd.value, false);
  assert.equal(commandInput.value, "nvidia-smi");
  assert.equal(notices.at(-1)[0], "error");
});

test("1642-2: 软件升级 500/503 直接展示后端报错，断连复核校验目标标签防止历史状态吞错", async () => {
  const statusRef = vue.ref({
    current_version: "2.2.44",
    install_state: "succeeded",
    install_tag: "v2.2.44",
    install_message: "上次升级成功",
    comparison: "available",
    install_supported: true,
    latest: { tag: "v2.2.45" }
  });
  const dataUpdatedAt = vue.ref(100);
  const updatesMod = execModule(readSrc("features/settings/usePanelUpdates.ts"), {
    vue,
    "vue-router": { useRoute: () => ({ path: "/settings" }) },
    "@tanstack/vue-query": {
      useIsMutating: () => vue.ref(0),
      useMutation: (opts) => ({ isPending: vue.ref(false), mutate: opts.mutationFn }),
      useQuery: () => ({ data: statusRef, dataUpdatedAt, isError: vue.ref(false), refetch: async () => ({}) }),
      useQueryClient: () => ({ cancelQueries: async () => {}, setQueryData() {} })
    },
    "@/shared/api/client": { apiFetch: async () => ({}) },
    "@/shared/api/panelUpdates": { panelUpdateQuery: { queryKey: ["system-updates"] }, updateEndpoint: "/api/system/updates" },
    "@/shared/stores/uiStore": { useUiStore: () => ({ notify() {} }) }
  });

  // 1. 目标标签校验：旧 v2.2.44 的 succeeded 记录绝不代表 v2.2.45 已受理
  assert.equal(
    updatesMod.isTargetInstallAccepted(statusRef.value, "v2.2.45", { state: "succeeded", tag: "v2.2.44", message: "上次升级成功" }),
    false
  );
  // 同一版本重试失败任务时，未发生变更的旧 failed 记录也不代表新请求已受理
  assert.equal(
    updatesMod.isTargetInstallAccepted(
      { current_version: "2.2.44", install_state: "failed", install_tag: "v2.2.45", install_message: "旧失败" },
      "v2.2.45",
      { state: "failed", tag: "v2.2.45", message: "旧失败" }
    ),
    false
  );
  // 服务端真正受理新标签或已重启到新版本 -> 判定受理
  assert.equal(
    updatesMod.isTargetInstallAccepted(
      { current_version: "2.2.44", install_state: "queued", install_tag: "v2.2.45", install_message: "" },
      "v2.2.45",
      { state: "succeeded", tag: "v2.2.44", message: "" }
    ),
    true
  );
  assert.equal(
    updatesMod.isTargetInstallAccepted(
      { current_version: "2.2.45", install_state: "idle", install_tag: "", install_message: "" },
      "v2.2.45",
      { state: "succeeded", tag: "v2.2.44", message: "" }
    ),
    true
  );

  // 2. SoftwareUpdatePanel 对 500/503 直接展示后端原因，对 0/502/504 复核未受理后即便原态为 succeeded 也显式报错
  const verifyTargetTag = vue.ref("");
  const verifyUnconfirmed = vue.ref(false);
  const verifyingRequest = vue.ref(false);
  const installErrorRef = vue.ref(null);
  let verifyStartedTag = "";
  let installMutOpts;
  const scope = vue.effectScope();
  try {
    const panel = scope.run(() =>
      execSfcSetup(
        "features/settings/SoftwareUpdatePanel.vue",
        ["installError"],
        {
          vue: { ...vue, onMounted() {} },
          "vue-router": { useRoute: () => ({ hash: "" }) },
          "@tanstack/vue-query": {
            useMutation: (opts) => {
              installMutOpts = opts;
              return { error: installErrorRef, isPending: vue.ref(false), mutate() {}, reset() { installErrorRef.value = null; } };
            },
            useQueryClient: () => ({ cancelQueries: async () => {}, setQueryData() {} })
          },
          "@/shared/api/client": { ApiError: FakeApiError, apiFetch: async () => ({}) },
          "@/shared/api/panelUpdates": { panelUpdateQuery: { queryKey: ["system-updates"] }, updateEndpoint: "/api/system/updates" },
          "@/shared/stores/authStore": { useAuthStore: () => ({ version: "2.2.44" }) },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/safeUrl": { safeHref: (u) => u },
          "./usePanelUpdates": {
            panelInstallKey: ["system-updates", "install"],
            usePanelUpdates: () => ({
              query: { isError: vue.ref(false), isStale: vue.ref(false), isFetching: vue.ref(false), refetch: async () => ({}) },
              status: statusRef,
              activeInstall: vue.ref(false),
              verifyingRequest,
              verifyTargetTag,
              verifyUnconfirmed,
              checking: vue.ref(false),
              checkError: vue.ref(""),
              waiting: vue.computed(() => verifyingRequest.value),
              checkNow() {},
              startInstallVerification: (tag) => { verifyStartedTag = tag; verifyTargetTag.value = tag; verifyingRequest.value = true; },
              stopInstallVerification: (clear) => { verifyingRequest.value = false; if (clear) verifyUnconfirmed.value = false; }
            })
          }
        }
      )
    );

    // 503 实时复核失败：不进断连复核，直接展示后端中文原因
    const err503 = new FakeApiError(503, "无法确认 GitHub 正式发行版本，请稍后重试");
    installErrorRef.value = err503;
    await installMutOpts.onError(err503, "v2.2.45");
    assert.equal(verifyStartedTag, "");
    assert.equal(panel.installError.value, "无法确认 GitHub 正式发行版本，请稍后重试");

    // 500 目录无写权限：直接展示真实原因
    const err500 = new FakeApiError(500, "安装目录无写权限");
    installErrorRef.value = err500;
    await installMutOpts.onError(err500, "v2.2.45");
    assert.equal(verifyStartedTag, "");
    assert.equal(panel.installError.value, "安装目录无写权限");

    // 502 网关断连且复核确认未受理（此时旧记录 install_state 仍为 succeeded）：必须显式报错绝不吞错
    const err502 = new FakeApiError(502, "网关无响应");
    installErrorRef.value = err502;
    await installMutOpts.onError(err502, "v2.2.45");
    assert.equal(verifyStartedTag, "v2.2.45");
    verifyingRequest.value = false;
    verifyUnconfirmed.value = true;
    assert.match(panel.installError.value, /连接曾中断.*v2\.2\.45/);
  } finally {
    scope.stop();
  }
});

test("1642-3: LedgerPage 汇总刷新不重置「未关联显卡」(null)、零净耗命名显卡与余额校准账号筛选", () => {
  // S65 P2-117(S64-A40-08)：后端 by_account 与 by_gpu 均排除余额校准或窗口净耗为 0 的档位，
  // 汇总刷新不得通过 watch(filterableAccounts) 或 watch(byGpuList) 静默抹除已选/深链筛选，由明细表提供兜底选项
  const ledgerPageSrc = readSrc("features/ledger/LedgerPage.vue");
  const ledgerTableSrc = readSrc("features/ledger/LedgerRecordsTable.vue");
  assert.doesNotMatch(ledgerPageSrc, /watch\(filterableAccounts/);
  assert.doesNotMatch(ledgerPageSrc, /watch\(byGpuList/);
  assert.match(ledgerTableSrc, /hasUnlistedSelectedAccount/);
  assert.match(ledgerTableSrc, /hasUnlistedSelectedGpu/);
});

test("1642-4: BackupMigrationPanel 恢复含模式快照时清空草稿、同步 auth.runtimeMode 并全量失效缓存", async () => {
  let clearedDrafts = 0;
  const syncedModes = [];
  const cancelArgs = [];
  const invalidateArgs = [];
  const scope = vue.effectScope();
  try {
    const panel = scope.run(() =>
      execSfcSetup(
        "features/settings/BackupMigrationPanel.vue",
        ["restoreMutation"],
        {
          vue: { ...vue, onBeforeUnmount() {} },
          "vue-router": { useRouter: () => ({ push() {} }) },
          "@tanstack/vue-query": {
            useMutation: (opts) => ({ ...opts, isPending: vue.ref(false) }),
            useQueryClient: () => ({
              getQueryData: () => ({ mode: "live" }),
              cancelQueries: async (arg) => cancelArgs.push(arg),
              invalidateQueries: async (arg) => invalidateArgs.push(arg)
            })
          },
          "@/shared/api/client": { apiFetch: async () => ({}) },
          "@/shared/stores/authStore": {
            useAuthStore: () => ({ runtimeMode: "live", syncRuntimeMode: (m) => syncedModes.push(m) })
          },
          "@/shared/stores/uiStore": { useUiStore: () => ({ notify() {} }) },
          "@/shared/utils/download": { triggerBlobDownload() {} },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/sessionDrafts": { clearSessionDrafts: () => { clearedDrafts += 1; } }
        }
      )
    );

    // 恢复包含演练模式的快照：全量清空草稿与全量失效所有缓存
    await panel.restoreMutation.onSuccess(
      { message: "已恢复" },
      { filename: "sim.json", snapshot: { settings: { mode: "simulation" } } }
    );
    assert.equal(clearedDrafts, 1);
    assert.deepEqual(syncedModes, ["simulation"]);
    assert.equal(cancelArgs.at(-1), undefined, "切换模式必须无过滤全量 cancelQueries()");
    assert.equal(invalidateArgs.at(-1), undefined, "切换模式必须无过滤全量 invalidateQueries()");

    // 恢复不含 settings.mode 的快照：定向失效集合须包含 pool-nodes/recipe-deployments/training-jobs/workbench-history
    await panel.restoreMutation.onSuccess({ message: "已恢复" }, { filename: "part.json", snapshot: {} });
    const pred = invalidateArgs.at(-1).predicate;
    for (const key of ["pool-nodes", "recipe-deployments", "training-jobs", "training-job", "workbench-history"]) {
      assert.equal(pred({ queryKey: [key] }), true, `定向失效集必须包含 ${key}`);
    }
  } finally {
    scope.stop();
  }
});

test("1642-6: TrainingPage watch(jobs) 立即执行并在命中缓存返回时自动选中首条任务", () => {
  const jobs = vue.ref([{ id: "job-cached-1" }, { id: "job-cached-2" }]);
  let capturedOptions;
  const res = section(
    "TrainingPage.vue",
    "const selectedId = ref(\"\");",
    "const detailQ =",
    {
      jobs,
      watch: (src, cb, opts) => {
        capturedOptions = opts;
        if (opts?.immediate) cb(src.value);
      }
    },
    "selectedId"
  );
  assert.equal(capturedOptions?.immediate, true);
  assert.equal(res.selectedId.value, "job-cached-1");
});

test("1642-7: GatewayMcpPanel 浏览器端接入地址经 resolveApiUrl 兼容子路径反代", () => {
  const scope = vue.effectScope();
  try {
    const panel = scope.run(() =>
      execSfcSetup(
        "features/settings/GatewayMcpPanel.vue",
        ["browserOriginEndpoint", "effectiveEndpoint"],
        {
          vue,
          "vue-router": { useRouter: () => ({ push() {} }) },
          "@tanstack/vue-query": {
            useQuery: () => ({ data: vue.ref(null), isError: vue.ref(false), isFetching: vue.ref(false), refetch() {} })
          },
          "@/shared/api/client": {
            apiFetch: async () => ({}),
            resolveApiUrl: (p) => `./${p.startsWith("/") ? p.slice(1) : p}`
          },
          "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false, notify() {} }) },
          "@/shared/utils/safeStorage": { safeLocal: { getItem: () => null, setItem: () => true, removeItem() {} }, safeSession: { getItem: () => null, setItem: () => true, removeItem() {} } }
        },
        {
          window: {
            location: {
              origin: "https://panel.example.invalid",
              href: "https://panel.example.invalid/nexus/#/settings?tab=gateway"
            }
          }
        }
      )
    );
    assert.equal(panel.browserOriginEndpoint.value, "https://panel.example.invalid/nexus/mcp");
    assert.equal(panel.effectiveEndpoint.value, "https://panel.example.invalid/nexus/mcp");
  } finally {
    scope.stop();
  }
});

test("1642-8: 改密与吊销会话均失效 system-preflight 缓存，且体检评分分级全站阈值统一并含失败重试钮", () => {
  // 统一四级阈值：90 / 75 / 55
  assert.equal(resolvePreflightGrade(90).level, "A");
  assert.equal(resolvePreflightGrade(89).level, "B");
  assert.equal(resolvePreflightGrade(78).badgeTone, "info");
  assert.equal(resolvePreflightGrade(75).level, "B");
  assert.equal(resolvePreflightGrade(74).level, "C");
  assert.equal(resolvePreflightGrade(58).badgeTone, "warning");
  assert.equal(resolvePreflightGrade(55).level, "C");
  assert.equal(resolvePreflightGrade(54).level, "D");

  // 改密成功失效 ["system-preflight"]
  const pwdInvalidated = [];
  const { changePwdMutation } = section(
    "PasswordSettingsPanel.vue",
    "const changePwdMutation =",
    "function handleChangePassword",
    {
      useMutation: (o) => o,
      ui: { notify() {} },
      auth: { refreshStatus() {} },
      currentPassword: vue.ref("old"),
      newPassword: vue.ref("newpass123"),
      confirmPassword: vue.ref("newpass123"),
      showCurrentPwd: vue.ref(true),
      showNewPwd: vue.ref(true),
      showConfirmPwd: vue.ref(true),
      formError: vue.ref(""),
      queryClient: { invalidateQueries: ({ queryKey }) => pwdInvalidated.push(queryKey[0]) }
    },
    "changePwdMutation"
  );
  changePwdMutation.onSuccess({ message: "ok" });
  assert.ok(pwdInvalidated.includes("system-preflight"));

  // 单设备吊销与踢出其余设备成功均失效 ["system-preflight"]
  const sessInvalidated = [];
  const sessMut = section(
    "SecuritySessionsPanel.vue",
    "const revokeSingleMutation =",
    "const revocationBusy =",
    {
      useMutation: (o) => o,
      ui: { notify() {} },
      auth: { refreshStatus() {} },
      pendingRevokeSession: vue.ref(null),
      revokeConfirmOpen: vue.ref(true),
      revokingPrefix: vue.ref(null),
      ApiError: FakeApiError,
      sessionsQuery: { refetch: async () => ({ isSuccess: true, data: { items: [] } }) },
      queryClient: { invalidateQueries: ({ queryKey }) => sessInvalidated.push(queryKey[0]) }
    },
    "revokeSingleMutation,revokeOthersMutation"
  );
  sessMut.revokeSingleMutation.onSuccess({ message: "ok" }, "pref-1");
  sessMut.revokeOthersMutation.onSuccess({ message: "ok", revoked_count: 2 });
  assert.equal(sessInvalidated.filter((k) => k === "system-preflight").length, 2);

  // 设置页复用共享评分分级并在报错态提供重试按钮
  const genSrc = readSrc("features/settings/GeneralSettingsPanel.vue");
  assert.match(genSrc, /resolvePreflightGrade/);
  assert.match(genSrc, /preflightQuery\.isError\.value[\s\S]*?重试体检/);
  assert.match(genSrc, /@click="void preflightQuery\.refetch\(\)"/);
});

test("1657-5: SnippetLibraryPanel 编辑书签预检不携带未声明查询参数 check=edit", async () => {
  const requestedPaths = [];
  const { saveMutation } = section(
    "SnippetLibraryPanel.vue",
    "const saveMutation =",
    "const deleteMutation =",
    {
      useMutation: (o) => o,
      editorOpen: vue.ref(true),
      editorRevision: 1,
      ui: { notify() {} },
      queryClient: { setQueryData() {}, invalidateQueries() {} },
      apiFetch: async (path, opts) => {
        requestedPaths.push({ path, method: opts?.method || "GET" });
        if (!opts) {
          return { items: [{ id: "s1", title: "旧标题", category: "general", command: "ls", description: "", updated_at: "t1" }] };
        }
        return { id: "s1" };
      }
    },
    "saveMutation"
  );
  await saveMutation.mutationFn({
    id: "s1",
    revision: 1,
    title: "新标题",
    original: { id: "s1", title: "旧标题", category: "general", command: "ls", description: "", updated_at: "t1" },
    body: { title: "新标题" }
  });
  assert.equal(requestedPaths[0].path, "/api/workbench/snippets");
  assert.doesNotMatch(readSrc("features/workbench/SnippetLibraryPanel.vue"), /check=edit/);
});
