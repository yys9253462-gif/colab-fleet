import * as stopReceipts from "../src/shared/api/stopReceipts.ts";
// 本轮第一波高危前端链路真实行为级单元测试（覆盖 E-01~E-08、VER-E03、VER-E09、VER-E11 及核心 P2）
// 全程真实加载并执行源码模块、Vue 组合逻辑与编译后的真实模板渲染，不依赖源码文本正则扫字。
import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { runInNewContext } from "node:vm";
import ts from "typescript";
import * as vue from "vue";
import { parse as parseSfc, compileTemplate } from "vue/compiler-sfc";
import { renderToString } from "vue/server-renderer";
import * as formatUtil from "../src/shared/utils/format.ts";
import * as errorGuidance from "../src/features/playground/errorGuidance.ts";
import * as gpuEligibility from "../src/features/accounts/gpuEligibility.ts";
import * as safeStorageUtil from "../src/shared/utils/safeStorage.ts";
import * as racerAccounts from "../src/features/racer/racerAccounts.ts";
import * as taskStatus from "../src/features/racer/taskStatus.ts";
import * as tuningVoice from "../src/features/deployments/tuningVoice.ts";
import * as deploymentKeySync from "../src/features/deployments/deploymentKeySync.ts";
import * as gatewayKeyPolicy from "../src/features/playground/gatewayKeyPolicy.ts";

const readSrc = (rel) => readFileSync(new URL("../src/" + rel, import.meta.url), "utf8");

// 生成图标或未测子组件的通用只读占位代理，确保组件真实运行而不受图标库环境限制。
const iconStub = vue.defineComponent({ name: "IconStub", render: () => null });
const iconProxy = new Proxy({}, { get: () => iconStub });
const passthroughComponent = (name) =>
  vue.defineComponent({
    name,
    inheritAttrs: false,
    setup(_, { slots, attrs }) {
      return () => vue.h("div", { "data-stub": name, ...attrs }, slots.default ? slots.default() : []);
    }
  });

function runTranspiled(code, imports = {}, globals = {}) {
  const exports = {};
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
    Blob,
    DOMException,
    Event,
    EventTarget,
    AbortController,
    AbortSignal,
    performance,
    setTimeout,
    clearTimeout,
    setInterval,
    clearInterval,
    ...globals,
    exports,
    require(name) {
      if (Object.hasOwn(imports, name)) return imports[name];
      if (name === "@/shared/api/stopReceipts") return stopReceipts;
      if (name === "@/shared/lazyModule") return { lazyModule: (_n, load) => load };
      if (name === "@/shared/stores/authStore") return { useAuthStore: () => vue.reactive({ runtimeMode: "live" }) };
      if (name === "@/shared/utils/safeStorage") {
        if (globals.localStorage || globals.sessionStorage || globals.window) {
          const sandboxWin = globals.window ?? {
            localStorage: globals.localStorage,
            sessionStorage: globals.sessionStorage,
            addEventListener() {}
          };
          return loadTs("shared/utils/safeStorage.ts", {}, { window: sandboxWin });
        }
        return safeStorageUtil;
      }
      if (name === "lucide-vue-next") return iconProxy;
      if (name.endsWith(".css")) return {};
      if (name.endsWith(".vue")) return passthroughComponent(name.split("/").pop());
      throw new Error("行为测试未提供依赖：" + name);
    }
  });
  return exports;
}

function loadTs(rel, imports = {}, globals = {}) {
  return runTranspiled(readSrc(rel), imports, globals);
}

function loadSfcSetup(rel, extraExportNames, imports = {}, globals = {}) {
  const raw = readSrc(rel);
  const { descriptor } = parseSfc(raw, { filename: rel });
  const scriptContent = descriptor.scriptSetup?.content ?? descriptor.script?.content ?? "";
  const exportLine = extraExportNames.length ? `\nexport { ${extraExportNames.join(", ")} };\n` : "";
  return runTranspiled(scriptContent + exportLine, imports, globals);
}

async function renderSfcWithSetup(rel, setupBindings, propsData, components = {}) {
  const raw = readSrc(rel);
  const { descriptor } = parseSfc(raw, { filename: rel });
  const compiled = compileTemplate({
    source: descriptor.template.content,
    filename: rel,
    id: rel,
    ssr: false,
    compilerOptions: { mode: "function", expressionPlugins: ["typescript"] }
  });
  assert.equal(compiled.errors.length, 0, `模板编译失败(${rel}): ${compiled.errors.join("; ")}`);
  const { outputText: jsRenderCode } = ts.transpileModule(compiled.code, {
    compilerOptions: { target: ts.ScriptTarget.ES2022 }
  });
  const renderFn = new Function("Vue", jsRenderCode)(vue);
  const app = vue.createSSRApp(
    vue.defineComponent({
      components,
      props: Object.keys(propsData),
      setup() {
        return setupBindings;
      },
      render: renderFn
    }),
    propsData
  );
  return renderToString(app);
}

const flushMicrotasks = () => new Promise((resolve) => setImmediate(resolve));

test("在线同型号卡的可见名称和置顶按钮按节点区分，隐私关闭后恢复原名", async () => {
  const ui = vue.reactive({ privacyMask: true });
  const gpu = "G4-Blackwell-96GB";
  const props = {
    items: ["甲号", "乙号", "甲号"].map((alias, i) => ({
      node: { id: "node-private-" + i, name: `竞速胜出 ${gpu}（${alias}）`, gpu_type: gpu, mode: "simulation" },
      usedGb: 12, totalGb: 96, busyModels: ["演练模型"]
    })),
    idleCount: 0, nowMs: Date.now(), hasPinnedResults: false, deploymentsLoading: false,
    pinnedId: "", pinnedMode: ""
  };
  const rel = "features/deployments/OnlineNodesBanner.vue";
  const source = loadTs("features/recipes/nodeSource.ts");
  const setup = loadSfcSetup(rel, ["vramPct", "vramTone", "toggleFromCard", "emit"], {
    vue, "@/shared/stores/uiStore": { useUiStore: () => ui },
    "@/shared/utils/format": formatUtil, "@/features/accounts/remoteNode": {}, "../recipes/nodeSource": source
  }, { defineProps: () => props, defineEmits: () => () => {} });
  const render = () => renderSfcWithSetup(rel, { ...setup, ...source, ...formatUtil, ui }, props,
    { Cloud: iconStub, NodeChip: iconStub, Pin: iconStub, Server: iconStub, Terminal: iconStub, Thermometer: iconStub, NodeExpiryCountdown: iconStub });
  const html = await render();
  const labels = [...html.matchAll(/aria-label="置顶 (.*?) 的模型"/g)].map(m => m[1]);
  assert.equal(new Set(labels).size, 3);
  for (const label of labels) {
    assert.ok(label.includes(gpu));
    assert.ok(html.includes(">" + label + "</strong>"));
  }
  assert.doesNotMatch(html, /甲号|乙号|node-private-/);
  ui.privacyMask = false;
  assert.ok((await render()).includes(props.items[0].node.name));
});

for (const [rel, prefix] of [
  ["features/recipes/DeployProgressPanel.vue", "./"],
  ["features/deployments/DeploymentCard.vue", "../recipes/"]
]) {
  test(rel + " 实时与历史日志显示、诊断及复制跟随隐私开关", () => {
    const ui = vue.reactive({ privacyMask: true });
    const old = "竞速胜出 G4-96GB（历史别名）";
    const saved = ["选定目标显卡：" + old + "（G4-96GB，总显存 96 GB）", "CUDA out of memory " + old];
    const recent = ["CUDA out of memory 演练新节点 甲号 203.0.113.20 admin_user auser@example.invalid"];
    const props = vue.reactive({
      deployment: { id: "demo", node_id: "node-1", node_name: old, status: "starting", logs: saved },
      liveStatus: { stage: "starting", ready: false, recent_logs: [] },
      active: true
    });
    const scope = vue.effectScope();
    try {
      const setup = scope.run(() => loadSfcSetup(rel, ["logLines", "logsPlainText", "diagnosis"], {
        vue: { ...vue, onBeforeUnmount: () => {} },
        "@/shared/stores/uiStore": { useUiStore: () => ui },
        "@/shared/utils/format": formatUtil,
        "../playground/audioCapabilities": { deploymentAudioProtocol: () => "openai-chat" },
        ...Object.fromEntries(["deployProgress", "vramEstimate", "deployDiagnostics", "nodeSource"]
          .map(name => [prefix + name, loadTs("features/recipes/" + name + ".ts")]))
      }, { defineProps: () => props, defineEmits: () => () => {}, window: { setInterval: () => 1, clearInterval() {} } }));
      for (const lines of [saved, recent]) {
        if (lines === recent) {
          props.hostNode = { id: "node-1", name: "演练新节点", account_alias: "甲号", ssh_user: "admin_user" };
          props.liveStatus.recent_logs = recent;
        }
        assert.equal(setup.logsPlainText.value, setup.logLines.value.join("\n"));
        assert.match(setup.logsPlainText.value, /CUDA out of memory/);
        assert.doesNotMatch(setup.logsPlainText.value, /历史别名|演练新节点|甲号|203\.0\.113\.20|admin_user|auser@/);
        assert.equal(setup.diagnosis.value.matchedLine, setup.logLines.value.at(-1));
        ui.privacyMask = false;
        assert.equal(setup.logsPlainText.value, lines.join("\n"));
        ui.privacyMask = true;
      }
      assert.deepEqual(props.deployment.logs, saved);
      assert.deepEqual(props.liveStatus.recent_logs, recent);
    } finally {
      scope.stop();
    }
  });
}

function makeFakeMutation() {
  return (opts) => {
    const isPending = vue.ref(false);
    const data = vue.ref(undefined);
    const error = vue.ref(null);
    async function run(vars, callOpts = {}) {
      isPending.value = true;
      error.value = null;
      try {
        const res = await opts.mutationFn(vars);
        data.value = res;
        await opts.onSuccess?.(res, vars);
        await callOpts.onSuccess?.(res, vars);
        await opts.onSettled?.(res, null, vars);
        return res;
      } catch (err) {
        error.value = err;
        await opts.onError?.(err, vars);
        await callOpts.onError?.(err, vars);
        await opts.onSettled?.(undefined, err, vars);
        return undefined;
      } finally {
        isPending.value = false;
      }
    }
    return { isPending, data, error, mutate: run, mutateAsync: run };
  };
}

class FakeApiError extends Error {
  constructor(status, detail) {
    super(detail);
    this.name = "ApiError";
    this.status = status;
    this.detail = detail;
  }
}

// ============================================================================
// (a) E-01 & VER-E09：自有主机 SSH 指纹管理、凭据留空不覆写、异常态恢复、强制重置载荷
// ============================================================================

test("E-01：PoolNodeEditor 自有主机凭据留空绝不覆写，且完整对接 SSH 指纹读取与重置", async () => {
  const apiCalls = [];
  const notifies = [];
  const emitted = [];
  const mountedHooks = [];
  const ui = vue.reactive({
    privacyMask: true,
    notify: (tone, title, detail) => notifies.push({ tone, title, detail })
  });
  const node = {
    id: "ssh-node-01",
    name: "机房主力黑盒",
    note: "原备注",
    source_type: "ssh",
    ssh_host: "10.88.20.45",
    ssh_port: 2222,
    ssh_user: "gpuadmin",
    ssh_auth_type: "password",
    has_ssh_credential: true
  };
  const props = vue.reactive({ node, saving: false });

  let pinState = {
    host: "10.88.20.45:2222",
    pinned: true,
    key_type: "ssh-ed25519",
    fingerprint: "SHA256:abcdef1234567890fedcba0987654321",
    pinned_at: "2026-12-10T08:00:00Z"
  };

  const scope = vue.effectScope();
  try {
    const editor = scope.run(() =>
      loadSfcSetup(
        "features/accounts/PoolNodeEditor.vue",
        [
          "name", "note", "sshHost", "sshPort", "sshUser", "sshAuthType", "sshCredential",
          "fieldErrors", "pinData", "pinError", "resetConfirmOpen",
          "checkHostSafety", "loadHostPin", "confirmResetPin", "validateForm", "submit"
        ],
        {
          vue: { ...vue, onMounted: (fn) => mountedHooks.push(fn) },
          "@/shared/api/client": {
            apiFetch: async (url, opts = {}) => {
              apiCalls.push({ url, method: opts.method || "GET", body: opts.body });
              if ((opts.method || "GET") === "DELETE") {
                pinState = { host: "10.88.20.45:2222", pinned: false, key_type: "", fingerprint: "", pinned_at: "" };
                return { cleared: true, host: "10.88.20.45:2222", message: "已清除 10.88.20.45:2222 的主机指纹" };
              }
              return pinState;
            }
          },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil
        },
        {
          defineProps: () => props,
          defineEmits: () => (event, payload) => emitted.push({ event, payload })
        }
      )
    );

    // 1. 挂载自动读取已钉扎公钥指纹
    for (const fn of mountedHooks) fn();
    await flushMicrotasks();
    assert.equal(apiCalls.length, 1);
    assert.equal(apiCalls[0].url, "/api/pool/nodes/ssh-node-01/ssh-host-pin");
    assert.equal(apiCalls[0].method, "GET");
    assert.equal(editor.pinData.value?.pinned, true);
    assert.equal(editor.pinData.value?.key_type, "ssh-ed25519");

    // 2. 仅修改名称与备注、保持 sshCredential 为空时，提交补丁绝不含 ssh_credential 与未改字段
    editor.name.value = "机房主力黑盒-改名";
    editor.note.value = "更新备注";
    editor.submit();
    const saveEvt = emitted.find((e) => e.event === "save");
    assert.ok(saveEvt, "应触发 save 事件");
    assert.deepEqual(JSON.parse(JSON.stringify(saveEvt.payload)), {
      nodeId: "ssh-node-01",
      patch: { name: "机房主力黑盒-改名", note: "更新备注" }
    });
    assert.equal(Object.hasOwn(saveEvt.payload.patch, "ssh_credential"), false);
    assert.equal(Object.hasOwn(saveEvt.payload.patch, "ssh_auth_type"), false);

    // 3. 安全主机拦截回环与云元数据地址
    for (const badHost of ["127.0.0.1", "localhost", "::1", "169.254.169.254", "metadata.google.internal", "http://10.0.0.1"]) {
      assert.ok(editor.checkHostSafety(badHost).length > 0, `应拦截危险主机地址：${badHost}`);
    }
    assert.equal(editor.checkHostSafety("10.88.20.45"), "");

    // 4. 切为私钥认证但留空私钥或填加密私钥均被拦截，填合法无口令私钥才携带凭据提交
    emitted.length = 0;
    editor.sshAuthType.value = "key";
    editor.sshCredential.value = "";
    editor.submit();
    assert.equal(emitted.length, 0);
    assert.match(editor.fieldErrors.ssh_credential, /切换为私钥认证/);

    editor.sshCredential.value = "-----BEGIN OPENSSH PRIVATE KEY-----\nENCRYPTED\n-----END OPENSSH PRIVATE KEY-----";
    editor.submit();
    assert.equal(emitted.length, 0);
    assert.match(editor.fieldErrors.ssh_credential, /无口令私钥/);

    const validKey = "-----BEGIN OPENSSH PRIVATE KEY-----\nTEST-FAKE-KEY-BODY-ONLY\n-----END OPENSSH PRIVATE KEY-----";
    editor.sshCredential.value = validKey;
    editor.submit();
    assert.equal(emitted.length, 1);
    assert.equal(emitted[0].payload.patch.ssh_auth_type, "key");
    assert.equal(emitted[0].payload.patch.ssh_credential, validKey);

    // 5. 重置主机公钥指纹：发 DELETE、关闭确认窗、发 pin-reset、脱敏吐司并自动重拉 GET
    editor.resetConfirmOpen.value = true;
    await editor.confirmResetPin();
    assert.equal(editor.resetConfirmOpen.value, false);
    assert.equal(apiCalls[1].method, "DELETE");
    assert.equal(apiCalls[1].url, "/api/pool/nodes/ssh-node-01/ssh-host-pin");
    assert.equal(apiCalls[2].method, "GET");
    assert.equal(editor.pinData.value?.pinned, false);
    assert.ok(emitted.some((e) => e.event === "pin-reset"));
    const toast = notifies.at(-1);
    assert.equal(toast.tone, "success");
    assert.ok(!toast.detail.includes("10.88.20.45"), "隐私模式下重置指纹吐司不能泄露明文主机地址");
  } finally {
    scope.stop();
  }
});

test("VER-E09：NodeResetModal 首次提交不带 force，遇 409 训练冲突先拦截，勾选确认后再发送 force=true", async () => {
  const apiCalls = [];
  const notifies = [];
  const emitted = [];
  const ui = vue.reactive({
    privacyMask: true,
    notify: (tone, title, detail) => notifies.push({ tone, title, detail })
  });
  const node = { id: "gpu-train-01", name: "主力训练卡A100", source_type: "colab", gpu_type: "A100-80GB", mode: "live" };
  const props = vue.reactive({ open: true, node, deploymentNames: ["Qwen3-32B"] });

  let rejectConflict = true;
  const scope = vue.effectScope();
  try {
    const modal = scope.run(() =>
      loadSfcSetup(
        "features/accounts/NodeResetModal.vue",
        ["clearCache", "trainingConflict", "trainingConflictDetail", "forceResetConfirmed", "busy", "confirmReset"],
        {
          vue,
          "@/shared/api/client": {
            ApiError: FakeApiError,
            apiFetch: async (url, opts) => {
              apiCalls.push({ url, method: opts.method, body: JSON.parse(JSON.stringify(opts.body)) });
              if (rejectConflict && !opts.body.force) {
                throw new FakeApiError(409, "节点「主力训练卡A100」正在执行模型训练任务，请先停止训练或传入 force=true");
              }
              return { message: "主力训练卡A100 已重置完成", vram_used_gb: 0.4, vram_total_gb: 80 };
            }
          },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil,
          "./remoteNode": { isDiscoveredCloud: () => false },
          "../recipes/nodeSource": { isExclusivelyLocked: (n) => Boolean(n?.lock_holder?.trim()) }
        },
        {
          defineProps: () => props,
          defineEmits: () => (event, payload) => emitted.push({ event, payload })
        }
      )
    );

    // 1. 首次提交不传 force，收到 409 训练冲突后切入冲突态并脱敏明细，不弹通用报错
    await modal.confirmReset();
    assert.equal(apiCalls.length, 1);
    assert.deepEqual(apiCalls[0].body, { clear_cache: false });
    assert.equal(Object.hasOwn(apiCalls[0].body, "force"), false);
    assert.equal(modal.trainingConflict.value, true);
    assert.equal(modal.forceResetConfirmed.value, false);
    assert.ok(!modal.trainingConflictDetail.value.includes("主力训练卡A100"), "冲突说明须脱敏节点名");
    assert.equal(notifies.length, 0);

    // 2. 未勾选确认框时再次触发确认必须直接拦截，零网络请求
    await modal.confirmReset();
    assert.equal(apiCalls.length, 1);

    // 3. 勾选强制确认并附带清理缓存后提交，载荷必须携带 force: true 且成功关闭
    modal.clearCache.value = true;
    modal.forceResetConfirmed.value = true;
    rejectConflict = false;
    await modal.confirmReset();
    assert.equal(apiCalls.length, 2);
    assert.deepEqual(apiCalls[1].body, { clear_cache: true, force: true });
    assert.ok(emitted.some((e) => e.event === "done"));
    assert.ok(emitted.some((e) => e.event === "update:open" && e.payload === false));
    assert.equal(notifies.length, 1);
    assert.ok(!notifies[0].title.includes("主力训练卡A100"), "重置成功吐司须脱敏节点名");

    // 4. 切换节点重新打开弹窗时，冲突态与强制勾选必须清零
    props.open = false;
    await vue.nextTick();
    props.node = { ...node, id: "gpu-train-02" };
    props.open = true;
    await vue.nextTick();
    assert.equal(modal.trainingConflict.value, false);
    assert.equal(modal.forceResetConfirmed.value, false);
    assert.equal(modal.clearCache.value, false);
  } finally {
    scope.stop();
  }
});

// ============================================================================
// (b) E-02 & VER-E03：隐私脱敏管道、抢卡终端、吐司回执与代理订阅名绝不双重打码
// ============================================================================

test("E-02：maskPrivacyText 脱敏账号别名/邮箱/端点/网址/公网地址/用户名，并保留回环地址与幂等性", () => {
  const raw =
    "账号「星河主力号」用户 opsuser 通过 socks5://alice:secret@proxy.example.net:1080 申请 m-s-ab12cd34ef 失败，邮箱 lead.ops@example.com，宿主机 203.0.113.88，回环 127.0.0.1";
  const masked = formatUtil.maskPrivacyText(raw, true, [
    { value: "星河主力号", kind: "alias" },
    { value: "opsuser", kind: "user" },
    { value: "lead.ops@example.com", kind: "email" }
  ]);
  assert.ok(!masked.includes("星河主力号"));
  assert.ok(!masked.includes("opsuser"));
  assert.ok(!masked.includes("secret"));
  assert.ok(!masked.includes("proxy.example.net"));
  assert.ok(!masked.includes("m-s-ab12cd34ef"));
  assert.ok(!masked.includes("lead.ops@example.com"));
  assert.ok(!masked.includes("203.0.113.88"));
  assert.ok(masked.includes("127.0.0.1"), "回环地址用于本机排障不应误伤");
  assert.ok(masked.includes("***"), "ssh_user 应替换为 ***");
  assert.equal(formatUtil.maskPrivacyText(raw, false, [{ value: "星河主力号", kind: "alias" }]), raw);

  // 书名号实体若已打码，重复经过管道不应把星号再次吞成全星号
  const onceQuoted = formatUtil.maskPrivacyText("节点「东京高速节点」同步完成", true);
  assert.ok(!onceQuoted.includes("东京高速节点"));
  assert.equal(formatUtil.maskPrivacyText(onceQuoted, true), onceQuoted);
});

test("E-02：RacerLogTerminal 与 RacerTaskList 开启隐私模式后全面脱敏日志、标题、复制正文与检索过滤", async () => {
  const ui = vue.reactive({ privacyMask: true });
  const timers = [];
  const fakeWin = {
    setInterval: (fn, ms) => { timers.push({ fn, ms }); return timers.length; },
    clearInterval: () => {}
  };
  const props = vue.reactive({
    mode: "simulation",
    taskId: "task-9",
    taskName: "账号「深空主力A1」多区抢卡",
    winDurations: new Map([["task-9", "12 秒"]]),
    runningCount: 0,
    privacyTargets: [
      { value: "深空主力A1", kind: "alias" },
      { value: "deep.space@example.com", kind: "email" }
    ],
    seedLogs: [
      {
        task_id: "task-9",
        seq: 1,
        type: "gpu_receipt",
        region: "US",
        timestamp: "2026-12-14T08:00:00Z",
        message: "深空主力A1·CLI 命中 A100，端点 m-s-secret98765，关联 deep.space@example.com，旧别名X·公开 跳过，账号「已删号Z」"
      }
    ]
  });

  const scope = vue.effectScope();
  try {
    const term = scope.run(() =>
      loadSfcSetup(
        "features/racer/RacerLogTerminal.vue",
        ["visibleLines", "filterKeyword", "renderLogMessage", "displayTaskName", "copyableLogsText"],
        {
          vue: { ...vue, onBeforeUnmount: () => {} },
          "@/shared/api/client": { getStoredToken: () => "", handleUnauthorizedResponse: () => {} },
          "@/shared/api/useEventStream": {
            useEventStream: () => ({
              status: vue.ref("open"),
              retryCount: vue.ref(0),
              maxRetries: 5,
              errorMessage: vue.ref(""),
              reconnect: () => {}
            })
          },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil
        },
        {
          window: fakeWin,
          defineProps: () => props,
          defineEmits: () => () => {}
        }
      )
    );

    assert.equal(term.visibleLines.value.length, 1);
    const rendered = term.renderLogMessage(term.visibleLines.value[0], true);
    for (const secret of ["深空主力A1", "m-s-secret98765", "deep.space@example.com", "旧别名X", "已删号Z"]) {
      assert.ok(!rendered.includes(secret), `日志行泄露明文：${secret}`);
      assert.ok(!term.copyableLogsText.value.includes(secret), `复制文本泄露明文：${secret}`);
    }
    assert.ok(!term.displayTaskName.value.includes("深空主力A1"), "任务标题未脱敏");

    // 隐私模式下按明文别名搜索必须零命中，防止通过搜索反推明文
    term.filterKeyword.value = "深空主力A1";
    assert.equal(term.visibleLines.value.length, 0);
    term.filterKeyword.value = "A100";
    assert.equal(term.visibleLines.value.length, 1);

    // 关闭隐私模式后立刻恢复原文
    ui.privacyMask = false;
    const plain = term.renderLogMessage(term.visibleLines.value[0], true);
    assert.ok(plain.includes("深空主力A1"));
    assert.ok(plain.includes("m-s-secret98765"));

    // RacerTaskList 真实模板渲染验证任务名与零余额失败日志脱敏
    ui.privacyMask = true;
    const taskProps = vue.reactive({
      tasks: [
        {
          id: "t-zero",
          name: "账号「深空主力A1」零余额尝试",
          status: "failed",
          zero_cu_t4: true,
          gpu_priority: ["T4-16GB"],
          created_at: "2026-12-14T08:00:00Z",
          logs: [{ type: "task_failed", message: "深空主力A1 (deep.space@example.com) 分配端点 m-s-fail0001 被拒" }]
        }
      ],
      winDurations: new Map(),
      selectedTaskId: null,
      loading: false,
      clearing: false,
      retryingTaskId: null,
      deletingTaskId: null,
      retryBlockReasons: {},
      privacyTargets: props.privacyTargets
    });
    const listSetup = scope.run(() =>
      loadSfcSetup(
        "features/racer/RacerTaskList.vue",
        [
          "ui", "maskTaskText", "statusFilter", "expandedAll", "finishedCount", "unconfirmedTasks",
          "taskCounts", "filteredTasks", "visibleTasks", "hiddenCount", "taskStatusMeta", "taskRounds", "COLLAPSED_LIMIT"
        ],
        {
          vue,
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil,
          "./taskStatus": taskStatus
        },
        {
          withDefaults: (d) => d,
          defineProps: () => taskProps,
          defineEmits: () => () => {}
        }
      )
    );
    const html = await renderSfcWithSetup(
      "features/racer/RacerTaskList.vue",
      { ...listSetup, ...taskProps, ...formatUtil, ...taskStatus, emit: () => {} },
      taskProps,
      {
        EmptyState: passthroughComponent("EmptyState"),
        StatusBadge: passthroughComponent("StatusBadge"),
        RouterLink: passthroughComponent("RouterLink"),
        ArrowUpRight: iconStub, TriangleAlert: iconStub, ChevronDown: iconStub, ChevronUp: iconStub,
        Clock: iconStub, Cpu: iconStub, Eye: iconStub, History: iconStub, Layers: iconStub,
        RotateCcw: iconStub, Square: iconStub, Timer: iconStub, Trash2: iconStub
      }
    );
    assert.ok(!html.includes("深空主力A1"), "任务列表渲染泄露账号别名");
    assert.ok(!html.includes("deep.space@example.com"), "任务列表渲染泄露邮箱");
    assert.ok(!html.includes("m-s-fail0001"), "任务列表渲染泄露端点");
  } finally {
    scope.stop();
  }
});

test("E-02：GpuPoolPage、ProxySubscriptionModal 与 ProxiesPage 吐司回执在隐私模式下全量脱敏", async () => {
  const notifies = [];
  const ui = vue.reactive({
    privacyMask: true,
    notify: (tone, title, detail) => notifies.push({ tone, title, detail })
  });
  const scope = vue.effectScope();
  try {
    // 1. GpuPoolPage：停机/保活/删除/强删吐司回执脱敏节点名与主机地址
    const poolNode = {
      id: "n-priv-1",
      name: "秘境独占A100",
      source_type: "ssh",
      ssh_host: "198.51.100.77",
      ssh_user: "rootops",
      status: "running",
      mode: "live",
      keep_alive_enabled: true,
      keep_alive_interval_seconds: 300
    };
    const poolPage = scope.run(() =>
      loadSfcSetup(
        "features/accounts/GpuPoolPage.vue",
        ["stopNodeMutation", "keepAliveMutation", "deleteNodeMutation", "forceDeleteNodeMutation", "isActiveAccountMissing", "stoppedRetainedCount"],
        {
          vue,
          "vue-router": { useRoute: () => ({ query: {} }), useRouter: () => ({ push() {}, replace() {} }) },
          "@tanstack/vue-query": {
            useQuery: () => ({ data: vue.ref({ items: [] }), isLoading: vue.ref(false), isError: vue.ref(false), isSuccess: vue.ref(true), dataUpdatedAt: vue.ref(1) }),
            useMutation: makeFakeMutation(),
            useQueryClient: () => ({ invalidateQueries: () => {} })
          },
          "@/shared/lazyModule": { lazyModule: (_n, fn) => fn },
          "@/shared/api/deploymentList": { deploymentListQuery: () => ({}) },
          "@/shared/api/client": {
            ApiError: FakeApiError,
            apiFetch: async (url) => {
              if (url.endsWith("/stop")) return { ok: true, node_id: poolNode.id, status: "stopped", verified_stopped: true, message: "节点「秘境独占A100」(198.51.100.77) 已停机", settled_cu: 1.5, cascaded_deployments: 1 };
              if (url === "/api/pool/nodes") return { items: [{ ...poolNode, status: "stopped", verified_stopped: true }] };
              if (url.endsWith("/keep-alive")) return { message: "已关闭 秘境独占A100 自动保活" };
              return { message: "已删除 秘境独占A100 (rootops@198.51.100.77)" };
            }
          },
          "@/shared/stores/draftStore": { useDraftStore: () => ({ setDeployNodeDraft() {}, setWorkbenchNodeDraft() {} }) },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil,
          "./nodeRelease": { nodeStopCopy: () => ({ action: "停止", description: "" }) },
          "./stopPolicy": { stopConflict: () => null, stopPayload: () => ({}) },
          "./remoteNode": { isDiscoveredCloud: () => false, missingCloudReadings: () => false },
          "./poolQueries": {
            useAccountSummary: () => ({ data: vue.ref({ items: [], mode: "live" }), isError: vue.ref(false), isFetching: vue.ref(false), refetch() {} }),
            usePoolNodes: () => ({
              data: vue.ref({
                items: [
                  poolNode,
                  { id: "n-72h", name: "已停对账卡", source_type: "colab", status: "stopped", verified_stopped: true, account_missing: true, mode: "live" }
                ],
                stats: {}
              }),
              isLoading: vue.ref(false),
              isError: vue.ref(false),
              isFetching: vue.ref(false),
              refetch() {}
            }),
            useInvalidatePoolData: () => () => {}
          }
        }
      )
    );

    await poolPage.stopNodeMutation.mutate({ node: poolNode, intent: "normal" });
    await poolPage.keepAliveMutation.mutate(poolNode);
    await poolPage.deleteNodeMutation.mutate(poolNode);
    await poolPage.forceDeleteNodeMutation.mutate(poolNode);
    assert.equal(notifies.length, 4);
    for (const item of notifies) {
      const joined = `${item.title || ""} ${item.detail || ""}`;
      for (const secret of ["秘境独占A100", "198.51.100.77", "rootops"]) {
        assert.ok(!joined.includes(secret), `GpuPoolPage 吐司泄露 ${secret}: ${joined}`);
      }
    }
    // 顺带验证 E-05 在 GpuPoolPage 中的 72h 停机无主卡判定
    assert.equal(
      poolPage.isActiveAccountMissing({ source_type: "colab", status: "stopped", verified_stopped: true, account_missing: true }),
      false
    );
    assert.equal(
      poolPage.isActiveAccountMissing({ source_type: "colab", status: "running", verified_stopped: false, account_missing: true }),
      true
    );
    assert.equal(poolPage.stoppedRetainedCount.value, 1);

    // 2. ProxySubscriptionModal：导入成功与失败吐司绝不泄露订阅名与链接
    notifies.length = 0;
    const subProps = vue.reactive({ open: true, editingSubscription: null });
    let failImport = false;
    const subModal = scope.run(() =>
      loadSfcSetup(
        "features/proxies/ProxySubscriptionModal.vue",
        ["form", "submitMutation"],
        {
          vue: { ...vue, onBeforeUnmount: () => {} },
          "@tanstack/vue-query": { useMutation: makeFakeMutation() },
          "@/shared/api/client": {
            apiFetch: async () => {
              if (failImport) throw new Error("抓取订阅「绝密机场专线」 https://secret.airport.invalid/sub?t=abc 失败");
              return {
                message: "已导入订阅「绝密机场专线」",
                detected_format_label: "Clash YAML",
                imported_nodes: 12,
                skipped_total: 0,
                subscription: { id: "s1", name: "绝密机场专线" }
              };
            }
          },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil
        },
        {
          withDefaults: (d) => d,
          defineProps: () => subProps,
          defineEmits: () => () => {}
        }
      )
    );
    subModal.form.name = "绝密机场专线";
    subModal.form.url = "https://secret.airport.invalid/sub?t=abc";
    await subModal.submitMutation.mutate({
      version: 0,
      id: null,
      draft: { mode: "url", name: "绝密机场专线", url: "https://secret.airport.invalid/sub?t=abc", raw_content: "", auto_test: false }
    });
    assert.ok(!notifies[0].title.includes("绝密机场专线"), "订阅导入成功吐司泄露明文订阅名");

    failImport = true;
    await subModal.submitMutation.mutate({
      version: 0,
      id: null,
      draft: { mode: "url", name: "绝密机场专线", url: "https://secret.airport.invalid/sub?t=abc", raw_content: "", auto_test: false }
    });
    assert.ok(!notifies[1].detail.includes("secret.airport.invalid"), "订阅导入失败吐司泄露明文链接");
    assert.ok(!notifies[1].detail.includes("绝密机场专线"), "订阅导入失败吐司泄露订阅名");

    // 3. ProxiesPage：订阅同步失败与删订阅吐司在隐私模式下绝不泄露订阅名与底层错误明细
    notifies.length = 0;
    const proxiesPage = scope.run(() =>
      loadSfcSetup(
        "features/proxies/ProxiesPage.vue",
        ["syncSubMutation", "deleteSubMutation", "activeSubFilterId"],
        {
          vue,
          "vue-router": { useRoute: () => ({ query: {} }), useRouter: () => ({ push() {}, replace() {} }) },
          "@tanstack/vue-query": {
            useQuery: () => ({
              data: vue.ref({
                subscriptions: [{ id: "sub-x", name: "私有高速订阅", url_masked: "https://sub.secret.invalid/x" }],
                regions: [],
                nodes: []
              }),
              isLoading: vue.ref(false),
              isError: vue.ref(false),
              isFetching: vue.ref(false),
              refetch: async () => {}
            }),
            useMutation: makeFakeMutation(),
            useQueryClient: () => ({ invalidateQueries: () => {} })
          },
          "@/shared/lazyModule": { lazyModule: (_n, fn) => fn },
          "@/shared/api/client": {
            apiFetch: async (url, opts = {}) => {
              if (url.endsWith("/sync")) throw new Error("上游 https://sub.secret.invalid/x 返回 502（私有高速订阅）");
              if (opts.method === "DELETE") return { message: "已删除订阅「私有高速订阅」及 8 个节点" };
              return {};
            }
          },
          "@/shared/stores/draftStore": { useDraftStore: () => ({ setRacerDraft() {} }) },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil
        }
      )
    );
    proxiesPage.activeSubFilterId.value = "sub-x";
    await proxiesPage.syncSubMutation.mutate("sub-x");
    assert.ok(!notifies[0].detail.includes("sub.secret.invalid"), "订阅同步失败吐司泄露明文链接");
    assert.ok(!notifies[0].detail.includes("私有高速订阅"), "订阅同步失败吐司泄露明文订阅名");

    await proxiesPage.deleteSubMutation.mutate({ id: "sub-x", name: "私有高速订阅" });
    assert.equal(proxiesPage.activeSubFilterId.value, "ALL", "删除当前筛选订阅后须自动复位筛选状态");
    assert.ok(!notifies[1].title.includes("私有高速订阅"), "删订阅吐司泄露明文订阅名");
  } finally {
    scope.stop();
  }
});

test("VER-E03：ProxyNodesTable 渲染移动端卡片与桌面端表格时，订阅名只打码一次绝不双重打码", async () => {
  const ui = vue.reactive({ privacyMask: true });
  const subscriptions = [
    { id: "sub-short", name: "日本线", node_count: 1 },
    { id: "sub-long", name: "东京高速专线", node_count: 1 }
  ];
  const nodes = [
    {
      id: "pn-1",
      subscription_id: "sub-short",
      name: "节点甲",
      protocol: "hysteria2",
      region_code: "JP",
      region_label: "日本",
      server_masked: "jp01.example.invalid",
      port: 443,
      enabled: true,
      last_test_ok: true,
      latency_ms: 42
    },
    {
      id: "pn-2",
      subscription_id: "sub-long",
      name: "节点乙",
      protocol: "vless",
      region_code: "JP",
      region_label: "日本",
      server_masked: "jp02.example.invalid",
      port: 443,
      enabled: true,
      last_test_ok: true,
      latency_ms: 55
    }
  ];
  const propsData = vue.reactive({
    regions: [{ region_code: "JP", region_label: "日本", total_nodes: 2, enabled_nodes: 2, healthy_nodes: 2, colab_recommended: true, best_latency_ms: 42 }],
    nodes,
    subscriptions,
    selectedSubscriptionId: "ALL",
    testingScope: null,
    togglingNodeIds: new Set(),
    togglingRegionCode: null,
    batchBusy: false,
    initialStatus: "all",
    initialRegion: "ALL"
  });

  const scope = vue.effectScope();
  try {
    const setup = scope.run(() =>
      loadSfcSetup(
        "features/proxies/ProxyNodesTable.vue",
        [
          "ui", "selectedRegion", "statusFilter", "localSubId", "sortByLatency", "searchKeyword",
          "regionCardsExpanded", "showAllRegionsMobile", "pageSize", "page", "isDesktopViewport", "MOBILE_REGION_COLLAPSE_LIMIT",
          "subNameById", "tabFailedCount", "tabDisabledCount", "filteredNodes", "failedNodes",
          "failedEnabledNodes", "failedCount", "hasAnyFilter", "totalPages", "pagedNodes",
          "setSubFilter", "goPage", "resetAllFilters", "regionHealthPercent", "selectRegionCard", "protocolBadgeMeta"
        ],
        {
          vue: { ...vue, onBeforeUnmount: () => {} },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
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

    const expectedShort = formatUtil.maskAccountAlias("日本线", true);
    const doubleShort = formatUtil.maskAccountAlias(expectedShort, true);
    assert.notEqual(expectedShort, doubleShort, "测试夹具须能区分单次打码与双重打码");
    assert.equal(setup.subNameById.value["sub-short"], expectedShort);

    const html = await renderSfcWithSetup(
      "features/proxies/ProxyNodesTable.vue",
      { ...setup, ...propsData, ...formatUtil, ChevronUp: iconStub, ChevronDown: iconStub, emit: () => {} },
      propsData,
      {
        EmptyState: passthroughComponent("EmptyState"),
        RegionFlag: passthroughComponent("RegionFlag"),
        StatusBadge: passthroughComponent("StatusBadge"),
        ArrowUpDown: iconStub, ChevronDown: iconStub, ChevronLeft: iconStub, ChevronRight: iconStub,
        ChevronUp: iconStub, Globe2: iconStub, Server: iconStub, Timer: iconStub, X: iconStub,
        Power: iconStub, PowerOff: iconStub, Search: iconStub, Sparkles: iconStub, Trash2: iconStub, Wifi: iconStub
      }
    );

    assert.ok(!html.includes("日本线"), "不得泄露明文订阅名");
    assert.ok(!html.includes("东京高速专线"), "不得泄露长明文订阅名");
    assert.ok(!html.includes(doubleShort), `检测到双重打码回归：出现了 ${doubleShort}`);
    // 单轨渲染（桌面端）：下拉选项 + 桌面表格共 2 处，且不挂载重复移动端卡片
    const desktopMatches = html.split(expectedShort).length - 1;
    assert.equal(desktopMatches, 2, `桌面单轨应仅在下拉与表格展示单次打码订阅名 ${expectedShort}，实际 ${desktopMatches} 处`);
    assert.ok(!html.includes("node-mobile-card"), "桌面单轨不得同时渲染移动端卡片 DOM");

    // 切至移动端视口单轨渲染：下拉选项 + 移动端卡片共 2 处，且不挂载重复桌面表格
    setup.isDesktopViewport.value = false;
    const mobileHtml = await renderSfcWithSetup(
      "features/proxies/ProxyNodesTable.vue",
      { ...setup, ...propsData, ...formatUtil, ChevronUp: iconStub, ChevronDown: iconStub, emit: () => {} },
      propsData,
      {
        EmptyState: passthroughComponent("EmptyState"),
        RegionFlag: passthroughComponent("RegionFlag"),
        StatusBadge: passthroughComponent("StatusBadge"),
        ArrowUpDown: iconStub, ChevronDown: iconStub, ChevronLeft: iconStub, ChevronRight: iconStub,
        ChevronUp: iconStub, Globe2: iconStub, Server: iconStub, Timer: iconStub, X: iconStub,
        Power: iconStub, PowerOff: iconStub, Search: iconStub, Sparkles: iconStub, Trash2: iconStub, Wifi: iconStub
      }
    );
    assert.ok(!mobileHtml.includes("日本线"), "移动端不得泄露明文订阅名");
    assert.ok(!mobileHtml.includes(doubleShort), `移动端检测到双重打码回归：${doubleShort}`);
    const mobileMatches = mobileHtml.split(expectedShort).length - 1;
    assert.equal(mobileMatches, 2, `移动端单轨应仅在下拉与卡片展示单次打码订阅名 ${expectedShort}，实际 ${mobileMatches} 处`);
    assert.ok(!mobileHtml.includes("<table"), "移动端单轨不得同时渲染桌面端表格 DOM");
  } finally {
    scope.stop();
  }
});

// ============================================================================
// (c) E-03：抢卡脏地区清洗（含草稿与路由参数注入）+ 严禁静默改写 include_direct_region: true
// ============================================================================

async function withRacerPage(check) {
  const notifies = [];
  const ui = vue.reactive({
    privacyMask: false,
    notify: (tone, title, detail) => notifies.push({ tone, title, detail })
  });
  const route = vue.reactive({ query: {} });
  const draftState = vue.reactive({ racerDraft: null });
  const draftStore = {
    get racerDraft() { return draftState.racerDraft; },
    consumeRacerDraft() {
      const current = draftState.racerDraft;
      draftState.racerDraft = null;
      return current;
    },
    setDeployNodeDraft() {}
  };

  // 预先写入含失效地区（JP）和整区停用地区（SG）的历史草稿
  const memStore = new Map([[
    "nexus_v2_racer_region_prefs",
    JSON.stringify({ multiRegionEnabled: true, regionCodes: ["JP", "SG", "US"], includeDirectRegion: false })
  ]]);
  const fakeLocalStorage = {
    getItem: (k) => (memStore.has(k) ? memStore.get(k) : null),
    setItem: (k, v) => memStore.set(k, String(v))
  };

  const racerDraftMod = loadTs(
    "features/racer/useRacerDraft.ts",
    {
      vue,
      "vue-router": { useRoute: () => route, useRouter: () => ({ replace: async () => {}, push: async () => {} }) },
      "@/shared/stores/draftStore": { useDraftStore: () => draftStore }
    },
    { localStorage: fakeLocalStorage }
  );

  const accountsData = vue.ref({
    mode: "live",
    items: [
      { id: "acc-1", alias: "主力号", role: "compute", status: "active", active_gpu_count: 0, cu_balance: 100, cu_balance_reported: true, cli_managed: true, cli_web_oauth: false }
    ]
  });
  const proxiesData = vue.ref({
    regions: [
      { region_code: "US", enabled_nodes: 2, healthy_nodes: 2, colab_recommended: true },
      { region_code: "SG", enabled_nodes: 0, healthy_nodes: 0, colab_recommended: false }
    ]
  });

  const scope = vue.effectScope();
  try {
    const racer = scope.run(() =>
      loadSfcSetup(
        "features/racer/RacerPage.vue",
        ["form", "validRegionCodes", "regionInputError", "canStartRace", "buildRequest", "tasksQuery", "retryBlockReasons"],
        {
          vue,
          "vue-router": { useRoute: () => route, useRouter: () => ({ replace: async () => {}, push: async () => {} }) },
          "@tanstack/vue-query": {
            useQuery: (opts) => {
              const key = Array.isArray(opts.queryKey) ? opts.queryKey[0] : "";
              if (key === "accounts-summary") return { data: accountsData, isLoading: vue.ref(false), isError: vue.ref(false), isFetching: vue.ref(false), dataUpdatedAt: vue.ref(Date.now()), refetch: async () => {} };
              if (key === "proxies-overview") return { data: proxiesData, isLoading: vue.ref(false), isError: vue.ref(false), isFetching: vue.ref(false), refetch: async () => {} };
              return { data: vue.ref({ items: [] }), isLoading: vue.ref(false), isError: vue.ref(false), isFetching: vue.ref(false), refetch: async () => {} };
            },
            useMutation: makeFakeMutation(),
            useQueryClient: () => ({ invalidateQueries: () => {} })
          },
          "@/shared/api/client": { ApiError: FakeApiError, apiFetch: async () => ({}) },
          "@/shared/stores/draftStore": { useDraftStore: () => draftStore },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil,
          "./racerAccounts": racerAccounts,
          "../accounts/gpuEligibility": gpuEligibility,
          "../accounts/poolQueries": { useAccountSync: () => ({ syncingAccountIds: vue.ref(new Set()), syncAccount() {} }) },
          "./useRacerDraft": racerDraftMod,
          "./taskStatus": taskStatus,
          "./useRacerConcurrency": { useRacerConcurrency: () => ({ counts: () => ({ current: 0, peak: 0 }), recordLog() {}, recordTask() {} }) }
        }
      )
    );

    await vue.nextTick();
    await check({ racer, draftState, route, accountsData, ui });
  } finally {
    scope.stop();
  }
}

test("重试同时说明原账号的权限、授权和余额限制，隐私模式遮盖各账号别名", () =>
  withRacerPage(({ racer, accountsData, ui }) => {
    const account = accountsData.value.items[0];
    accountsData.value.items = [
      { ...account, alias: "受限主力账号", entitlements: { hardware_fresh: true, hardware_status: "ok", ineligible_gpus: ["H100"] } },
      { ...account, id: "expired", alias: "需授权备用账号", status: "expired" },
      { ...account, id: "zero", alias: "余额耗尽账号", cu_balance: 0 }
    ];
    const ids = accountsData.value.items.map(a => a.id);
    racer.tasksQuery.data.value.items = [
      { id: "mixed", status: "failed", mode: "live", account_ids: ids, gpu_priority: ["H100-80GB"] },
      { id: "pool", status: "failed", mode: "live", gpu_priority: ["H100-80GB"] }
    ];
    const reasons = racer.retryBlockReasons;
    for (const task of ["mixed", "pool"]) {
      assert.match(reasons.value[task], /受限主力账号.*无权限/);
      assert.match(reasons.value[task], /需授权备用账号.*需重新授权/);
      assert.match(reasons.value[task], /余额耗尽账号.*余额为 0/);
    }
    ui.privacyMask = true;
    for (const acc of accountsData.value.items) assert.ok(!reasons.value.mixed.includes(acc.alias));
    accountsData.value.items[0].entitlements.hardware_fresh = false;
    assert.equal(reasons.value.pool, undefined, "清单过期不阻止全池重试");
    assert.doesNotMatch(reasons.value.mixed, /无权限/);
  })
);

test("零余额 T4 允许合格原账号重试，普通任务仍拦截零余额账号", () =>
  withRacerPage(({ racer, accountsData }) => {
    const account = accountsData.value.items[0];
    const task = { status: "failed", mode: "live", account_ids: [account.id] };
    racer.tasksQuery.data.value.items = [
      { ...task, id: "normal" },
      { ...task, id: "zero", zero_cu_t4: true }
    ];
    const reasons = racer.retryBlockReasons;
    assert.equal(reasons.value.normal, undefined);
    assert.match(reasons.value.zero, /不符合零余额 T4/);
    account.cu_balance = 0;
    assert.match(reasons.value.normal, /余额为 0 CU/);
    assert.equal(reasons.value.zero, undefined, "已同步为零且空闲的原账号应可单次重试标准 T4");
    account.active_gpu_count = 1;
    assert.match(reasons.value.zero, /不符合零余额 T4/);
    account.active_gpu_count = 0;
    account.cu_balance_reported = false;
    assert.match(reasons.value.zero, /不符合零余额 T4/);
  })
);

test("E-03：RacerPage 监听草稿与路由注入自动清洗脏地区，关闭本机直连且无可用地区时绝不退化直连", () =>
  withRacerPage(async ({ racer, draftState, route }) => {
    // 1. 历史草稿中的 JP（不存在）和 SG（enabled_nodes=0）必须自动洗掉，仅保留 US
    assert.deepEqual(Array.from(racer.form.regionCodes), ["US"]);
    assert.deepEqual(Array.from(racer.validRegionCodes.value), ["US"]);
    assert.equal(racer.regionInputError.value, "");
    const reqWithRegion = racer.buildRequest();
    assert.equal(reqWithRegion.multi_region_enabled, true);
    assert.deepEqual(Array.from(reqWithRegion.region_codes), ["US"]);
    assert.equal(reqWithRegion.include_direct_region, false);

    // 2. 通过跨页草稿注入不存在地区 KR，watcher 监听 form.regionCodes 后立即洗空并拦截直连退化
    draftState.racerDraft = { gpuTiers: ["A100-40GB"], regionCodes: ["KR"], sourceLabel: "代理页" };
    await vue.nextTick();
    await vue.nextTick();
    assert.deepEqual(Array.from(racer.form.regionCodes), []);
    assert.deepEqual(Array.from(racer.validRegionCodes.value), []);
    assert.ok(racer.regionInputError.value.length > 0, "关闭本机直连且无有效地区时必须给出校验错误");
    assert.equal(racer.canStartRace.value, false);
    assert.throws(() => racer.buildRequest(), /可用代理地区|本机直连/, "严禁静默改写 include_direct_region: true");

    // 3. 通过 ?region= 路由参数注入停用地区 SG，同样立即清洗并拦截提交
    route.query = { region: "SG,JP" };
    await vue.nextTick();
    await vue.nextTick();
    assert.deepEqual(Array.from(racer.form.regionCodes), []);
    assert.equal(racer.canStartRace.value, false);
    assert.throws(() => racer.buildRequest(), /可用代理地区|本机直连/);

    // 4. 即使绕过前端异步清洗强行写入脏地区，buildRequest 仍基于 validRegionCodes 拒绝而不退化直连
    racer.form.regionCodes = ["DEAD_ZONE"];
    assert.deepEqual(Array.from(racer.validRegionCodes.value), []);
    assert.throws(() => racer.buildRequest(), /可用代理地区|本机直连/);
  })
);

// ============================================================================
// (d) E-04 & E-05：挂部署异常卡告警横幅不被吞没 + 72 小时已确认停机卡不标红警
// ============================================================================

test("E-01 & E-02 & E-04 & E-05：PoolNodesSection 真实渲染验证异常卡恢复按钮、部署与告警并列、ssh_user 脱敏及 72h 停机卡不标红警", async () => {
  const ui = vue.reactive({ privacyMask: true });
  const remoteNodeMod = loadTs("features/accounts/remoteNode.ts", {
    vue,
    "@/shared/utils/safeStorage": { safeLocal: { getItem: () => null, setItem() {}, removeByPrefix() {} } }
  });
  const nodeReleaseMod = loadTs("features/accounts/nodeRelease.ts", {
    "@/shared/utils/format": formatUtil,
    "./remoteNode": remoteNodeMod
  });

  const nodes = [
    // 1. 挂着在线模型的 error 态自有主机（验证 E-01 恢复按钮 + E-02 ssh_user 脱敏 + E-04 告警横幅不被模型区块吞没）
    {
      id: "ssh-err-1",
      name: "自有异常主机",
      source_type: "ssh",
      status: "error",
      mode: "live",
      gpu_type: "RTX 4090",
      vram_total_gb: 24,
      vram_used_gb: 12,
      disk_total_gb: 500,
      disk_used_gb: 120,
      ssh_host: "203.0.113.55",
      ssh_port: 2202,
      ssh_user: "secret_ops",
      last_keep_alive_error: "主机 203.0.113.55 用户 secret_ops 指纹冲突"
    },
    // 2. 挂着在线模型的未确认释放云卡（验证 E-04 needsReleaseCheck 告警不被吞没）
    {
      id: "colab-unconfirmed",
      name: "待复核云卡",
      source_type: "colab",
      status: "stopped",
      verified_stopped: false,
      mode: "live",
      gpu_type: "A100-40GB",
      vram_total_gb: 40,
      cu_per_hour: 13.08,
      idle_seconds: 10
    },
    // 3. 删号后 72 小时已确认停机留痕卡（验证 E-05 不标红警、不走强制移除、归入 stopped 筛选）
    {
      id: "colab-72h-stopped",
      name: "历史对账停机卡",
      source_type: "colab",
      status: "stopped",
      verified_stopped: true,
      account_missing: true,
      can_clear_stopped_gpu: true,
      mode: "live",
      gpu_type: "L4-24GB",
      vram_total_gb: 24,
      cu_per_hour: 4.82,
      idle_seconds: 0,
      updated_at: "2026-12-13T10:00:00Z"
    },
    // 4. 对照组：仍在运行的无主云卡（仍须标红「账号已删除」与高危横幅）
    {
      id: "colab-running-missing",
      name: "运行中无主卡",
      source_type: "colab",
      status: "running",
      verified_stopped: false,
      account_missing: true,
      mode: "live",
      gpu_type: "T4-16GB",
      vram_total_gb: 16,
      cu_per_hour: 1.96,
      idle_seconds: 60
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
    deploymentsByNode: {
      "ssh-err-1": [{ id: "dep-ssh", name: "Qwen3-32B-FP8", status: "running", protocol: "openai-chat" }],
      "colab-unconfirmed": [{ id: "dep-unconf", name: "FLUX.1-dev", status: "running", protocol: "openai-image" }]
    },
    deploymentsObservedAt: Date.now(),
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

  const scope = vue.effectScope();
  try {
    const setup = scope.run(() =>
      loadSfcSetup(
        "features/accounts/PoolNodesSection.vue",
        [
          "ui", "nowMs", "nodePoints", "runtimeByNode", "balanceRunsOutBeforeExpiry",
          "sourceFilter", "stateFilter", "editingNode", "saveMeta", "search", "hasFilters", "clearFilters",
          "isVerifiedStoppedCloud", "isAccountMissing", "isStoppedAccountMissing", "isAttentionNode",
          "canForceRemoveCloud", "stoppedNodesCount", "filteredNodes", "formatNodeErrorReason",
          "onlineFilteredNodes", "heartbeatCandidates", "onlineSummary", "nodeDeployments",
          "stoppedCloudIds", "nodeStatusMeta", "formatNodeMetaLine", "deploymentKindLabel", "isDeploymentOnline",
          "isExclusivelyLocked", "lockedBadgeLabel", "lockedBadgeTitle", "pendingLockedDeployNode", "requestDeployNode", "confirmLockedDeploy"
        ],
        {
          vue,
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil,
          "./nodeRelease": nodeReleaseMod,
          "./remoteNode": remoteNodeMod,
          "../recipes/nodeSource": { isExclusivelyLocked: (n) => Boolean(n?.lock_holder?.trim()) },
          "./useNodeAccountPoints": {
            useNodeAccountPoints: () => ({ nowMs: vue.ref(Date.now()), nodePoints: () => undefined })
          }
        },
        {
          withDefaults: (d) => d,
          defineProps: () => propsData,
          defineEmits: () => () => {}
        }
      )
    );

    const [sshErr, unconfirmed, stopped72h, runningMissing] = nodes;

    // 列表和二次确认使用同一卡号，避免同型号卡切换时误选。
    const copy = nodeReleaseMod.nodeStopCopy(unconfirmed, true);
    assert.ok(copy.description.includes(formatUtil.formatNodeLabel(unconfirmed, true)));
    assert.ok(!copy.description.includes(unconfirmed.name));
    assert.ok(nodeReleaseMod.nodeStopCopy(unconfirmed, false).description.includes(unconfirmed.name));

    // E-05 行为断言：72h 已确认停机留痕卡绝不标为 isAccountMissing 或 attention
    assert.equal(setup.isVerifiedStoppedCloud(stopped72h), true);
    assert.equal(setup.isAccountMissing(stopped72h), false);
    assert.equal(setup.isStoppedAccountMissing(stopped72h), true);
    assert.equal(setup.isAttentionNode(stopped72h), false);
    assert.equal(setup.canForceRemoveCloud(stopped72h), false);
    assert.deepEqual(
      JSON.parse(JSON.stringify(setup.nodeStatusMeta(stopped72h))),
      { label: "已停止", tone: "neutral", pulse: false }
    );

    // 对照组：在运无主卡必须保持红警
    assert.equal(setup.isAccountMissing(runningMissing), true);
    assert.equal(setup.isAttentionNode(runningMissing), true);
    assert.equal(setup.nodeStatusMeta(runningMissing).label, "账号已删除");
    assert.equal(setup.nodeStatusMeta(runningMissing).tone, "danger");

    // 筛选器验证：72h 停机卡不进 attention，进入 stopped
    setup.stateFilter.value = "attention";
    assert.deepEqual(
      setup.filteredNodes.value.map((n) => n.id),
      ["ssh-err-1", "colab-unconfirmed", "colab-running-missing"]
    );
    setup.stateFilter.value = "stopped";
    assert.deepEqual(setup.filteredNodes.value.map((n) => n.id), ["colab-72h-stopped"]);
    setup.stateFilter.value = "all";

    // E-02 行为断言：ssh_user 与 ssh_host 在隐私模式下脱敏
    const metaMasked = setup.formatNodeMetaLine(sshErr);
    assert.ok(metaMasked.includes("***@"), "ssh_user 须脱敏为 ***");
    assert.ok(!metaMasked.includes("secret_ops"));
    assert.ok(!metaMasked.includes("203.0.113.55"));

    // 真实模板渲染验证 E-01 恢复按钮 + E-04 挂部署告警并列 + E-05 72h 卡片温和渲染
    const StatusBadgeStub = vue.defineComponent({
      props: ["label", "tone", "pulse", "dot", "size"],
      setup(p) { return () => vue.h("span", { class: "status-badge", "data-tone": p.tone }, p.label); }
    });
    const NodeAccountPointsStub = vue.defineComponent({
      props: ["account", "label", "linked", "accountMissing", "stoppedAccountMissing", "simulation"],
      setup(p) {
        return () => vue.h("div", {
          class: "acct-points",
          "data-missing": String(Boolean(p.accountMissing)),
          "data-stopped-missing": String(Boolean(p.stoppedAccountMissing))
        });
      }
    });

    const html = await renderSfcWithSetup(
      "features/accounts/PoolNodesSection.vue",
      { ...setup, ...propsData, ...formatUtil, ...nodeReleaseMod, ...remoteNodeMod, emit: () => {} },
      propsData,
      {
        EmptyState: passthroughComponent("EmptyState"),
        PoolTelemetry: passthroughComponent("PoolTelemetry"),
        PoolNodeEditor: passthroughComponent("PoolNodeEditor"),
        GpuIllustration: passthroughComponent("GpuIllustration"),
        StatusBadge: StatusBadgeStub,
        NodeSnapshot: passthroughComponent("NodeSnapshot"),
        NodeAccountPoints: NodeAccountPointsStub,
        NodeExpiryCountdown: passthroughComponent("NodeExpiryCountdown"),
        Activity: iconStub, ArrowUpRight: iconStub, Boxes: iconStub, CalendarClock: iconStub,
        Clock3: iconStub, Fingerprint: iconStub, Globe2: iconStub, HardDrive: iconStub,
        HeartPulse: iconStub, Hourglass: iconStub, ListChecks: iconStub, LoaderCircle: iconStub,
        Pencil: iconStub, Play: iconStub, PowerOff: iconStub, Rocket: iconStub, RotateCcw: iconStub,
        Search: iconStub, Server: iconStub, Terminal: iconStub, Trash2: iconStub, X: iconStub
      }
    );

    const articles = html.split("<article ").slice(1);
    assert.equal(articles.length, 4);
    const [sshCard, unconfCard, stopped72hCard, runningMissingCard] = articles;

    // E-04：挂着 Qwen3-32B-FP8 的 error 自有主机同时渲染告警横幅与当前模型区
    assert.ok(sshCard.includes("node-warning"), "error 自有主机告警横幅被吞没");
    assert.ok(sshCard.includes("Qwen3-32B-FP8"), "error 自有主机当前模型区缺失");
    assert.ok(!sshCard.includes("secret_ops"), "渲染 HTML 泄露 ssh_user");
    // E-01：error 自有主机开放探活自检、重新启用 / 恢复、连接与指纹三个恢复入口
    assert.ok(sshCard.includes("探活自检"), "error 自有主机缺少探活自检按钮");
    assert.ok(sshCard.includes("重新启用 / 恢复"), "error 自有主机缺少重新启用/恢复按钮");
    assert.ok(sshCard.includes("连接与指纹"), "error 自有主机缺少连接与指纹按钮");

    // E-04：挂着 FLUX.1-dev 的待复核释放卡同时渲染计费警示横幅与当前模型区
    assert.ok(unconfCard.includes("云端尚未确认释放"), "待复核释放告警横幅被吞没");
    assert.ok(unconfCard.includes("FLUX.1-dev"), "待复核释放卡当前模型区缺失");

    // E-05：72 小时已确认停机卡无红警横幅、无强制移除、带对账提示与普通移除按钮
    assert.ok(!stopped72hCard.includes("所属账号已删除，无法联动云端探活或释放"));
    assert.ok(!stopped72hCard.includes("强制移除"));
    assert.ok(stopped72hCard.includes("72 小时对账保留"));
    assert.ok(stopped72hCard.includes('data-missing="false"'));
    assert.ok(stopped72hCard.includes('data-stopped-missing="true"'));
    assert.ok(!stopped72hCard.includes("移除本地记录"));
    assert.match(stopped72hCard, />\s*(?:<!--[^>]*-->\s*)*移除\s*<\/button>/);

    // 对照组：运行中无主卡必须保留红警横幅与移除本地记录
    assert.ok(runningMissingCard.includes("所属账号已删除，无法联动云端探活或释放"));
    assert.ok(runningMissingCard.includes("移除本地记录"));

    // 验证 NodeAccountPoints 真实模板对 stoppedAccountMissing 展示温和归属文案
    const napProps = vue.reactive({
      account: undefined,
      label: "",
      linked: false,
      accountMissing: false,
      stoppedAccountMissing: true,
      simulation: false
    });
    const napSetup = scope.run(() =>
      loadSfcSetup(
        "features/accounts/NodeAccountPoints.vue",
        ["ui", "formatPoints", "formatRunway"],
        {
          vue,
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil
        },
        { defineProps: () => napProps }
      )
    );
    const napHtml = await renderSfcWithSetup(
      "features/accounts/NodeAccountPoints.vue",
      { ...napSetup, ...napProps, ...formatUtil },
      napProps,
      { ChevronDown: iconStub }
    );
    assert.ok(napHtml.includes("原账号已删除（已确认停机）"));
    assert.ok(napHtml.includes("记录保留最多 72 小时用于对账"));
    assert.ok(!napHtml.includes("无法同步计算点或联动云端释放"));
  } finally {
    scope.stop();
  }
});

// ============================================================================
// (e) E-06 & E-07 & E-08：音频安全 Blob、自定义音色保留、部署页合并/探活/卸载
// ============================================================================

test("E-06：AudioPanel 对恶意 text/html 与 image/svg+xml 裸流响应经 sanitizeMediaMime 重建安全音频 Blob", async () => {
  const createdBlobs = [];
  const fakeURL = {
    createObjectURL: (blob) => {
      createdBlobs.push(blob);
      return `blob:safe-${createdBlobs.length}`;
    },
    revokeObjectURL: () => {}
  };
  class FakeOfflineAudioContext {
    async decodeAudioData() {
      return { length: 2400, numberOfChannels: 1 };
    }
  }
  const audioCapsMod = loadTs("features/playground/audioCapabilities.ts", {
    "./kokoroSpeakers": loadTs("features/playground/kokoroSpeakers.ts")
  });
  const ui = vue.reactive({ notify: () => {} });
  const props = vue.reactive({
    model: "hexgrad/Kokoro-82M",
    apiKey: "sk-test-fake-0000",
    protocol: "audio-speech",
    recipeId: "kokoro-82m"
  });

  let nextHeaderType = "text/html; charset=utf-8";
  const scope = vue.effectScope();
  try {
    const panel = scope.run(() =>
      loadSfcSetup(
        "features/playground/AudioPanel.vue",
        ["inputText", "responseFormat", "audios", "generateAudio"],
        {
          vue: { ...vue, onBeforeUnmount: () => {}, onDeactivated: () => {} },
          "./modelFetch": {
            modelFetch: async () => ({
              ok: true,
              status: 200,
              headers: new Headers({ "content-type": nextHeaderType }),
              blob: async () => new Blob([new Uint8Array([82, 73, 70, 70, 1, 2, 3, 4])], { type: nextHeaderType })
            })
          },
          "@/shared/api/client": { resolveApiUrl: (p) => p },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/friendlyErrors": { translateHttpError: () => "err", translateNetworkError: (e) => String(e) },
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
              select: () => {},
              loadVoices: () => {},
              updateVoices: () => {},
              resolve: (input) => ({ input, voice: "", params: {} }),
              restore: () => {}
            })
          },
          "./archiveResult": { archiveNodeId: () => undefined },
          "./downloadName": { buildReadableDownloadName: () => "audio.wav" },
          "./errorGuidance": errorGuidance
        },
        {
          URL: fakeURL,
          Headers,
          OfflineAudioContext: FakeOfflineAudioContext,
          window: { setInterval: () => 1, clearInterval: () => {} },
          defineProps: () => props,
          defineEmits: () => () => {}
        }
      )
    );

    // 1. 响应头伪造为 text/html 时，传给 createObjectURL 的 Blob 必须重建为 audio/wav
    panel.inputText.value = "你好世界";
    await panel.generateAudio();
    assert.equal(createdBlobs.length, 1);
    assert.equal(createdBlobs[0].type, "audio/wav");

    // 2. 响应头伪造为 image/svg+xml 且请求 mp3 格式时，重建为 audio/mpeg
    nextHeaderType = "image/svg+xml";
    panel.responseFormat.value = "mp3";
    await panel.generateAudio();
    assert.equal(createdBlobs.length, 2);
    assert.equal(createdBlobs[1].type, "audio/mpeg");
  } finally {
    scope.stop();
  }
});

test("E-07：TuningReconfigureModal 与 MediaTuningFields 加载音色库且打开不清空原音色，仅改语速保存不覆写抹除", async () => {
  const audioCapsMod = loadTs("features/playground/audioCapabilities.ts", {
    "./kokoroSpeakers": loadTs("features/playground/kokoroSpeakers.ts")
  });
  const requests = [];
  const props = vue.reactive({
    open: true,
    deployment: {
      id: "dep-voice-1",
      model_name: "openbmb/VoxCPM2",
      tuning_protocol: "audio-speech",
      runtime_tuning: { voice: "我的专属克隆音色", speed: 1.0 }
    }
  });
  const scope = vue.effectScope();
  try {
    // 1. 验证 MediaTuningFields 真实请求 /api/gateway/voices 并按模型家族过滤兼容音色、保留未列明音色
    const voiceQueryCalls = [];
    const voicesRef = vue.ref(undefined);
    const voxCaps = audioCapsMod.audioCapabilities("openbmb/VoxCPM2", "audio-speech");
    const fieldsProps = vue.reactive({
      protocol: "openai-audio",
      audioCaps: voxCaps,
      isMiniMaxH3: false,
      modelValue: {
        preset: "", frames: null, fps: null, steps: "", resolution: "",
        n: null, voice: "我的专属克隆音色", speed: "1.0", response_format: ""
      }
    });
    const fields = scope.run(() =>
      loadSfcSetup(
        "features/deployments/MediaTuningFields.vue",
        ["libraryEnabled", "compatibleVoices", "unlistedVoice"],
        {
          vue,
          "@tanstack/vue-query": {
            useQuery: (opts) => {
              voiceQueryCalls.push(opts);
              if (opts.enabled.value) {
                void Promise.resolve(opts.queryFn({ signal: new AbortController().signal })).then((res) => {
                  voicesRef.value = res;
                });
              }
              return { data: voicesRef, isLoading: vue.ref(false), isError: vue.ref(false) };
            }
          },
          "@/shared/api/client": {
            apiFetch: async (url) => {
              requests.push({ url, method: "GET" });
              return {
                items: [
                  { name: "我的专属克隆音色", kind: "clone" },
                  { name: "其他家族微调音色", kind: "lora", train_model: "qwen3tts" },
                  { name: "本家族微调音色", kind: "lora", train_model: "voxcpm2" }
                ]
              };
            }
          },
          "../playground/audioCapabilities": audioCapsMod,
          "./tuningVoice": tuningVoice
        },
        { defineProps: () => fieldsProps, defineEmits: () => () => {} }
      )
    );
    await flushMicrotasks();
    assert.equal(fields.libraryEnabled.value, true);
    assert.ok(requests.some((r) => r.url === "/api/gateway/voices"), "MediaTuningFields 应请求 /api/gateway/voices");
    assert.deepEqual(
      fields.compatibleVoices.value.map((v) => v.name),
      ["我的专属克隆音色", "本家族微调音色"],
      "应精确过滤掉不兼容模型家族的训练音色"
    );
    assert.equal(fields.unlistedVoice.value, false);

    // 2. 验证 TuningReconfigureModal 打开时不清空已有自定义音色，仅改语速保存仍原样提交该音色
    const modal = scope.run(() =>
      loadSfcSetup(
        "features/deployments/TuningReconfigureModal.vue",
        ["tuning", "handleSave"],
        {
          vue,
          "./tuningVoice": tuningVoice,
          "@/shared/utils/format": formatUtil,
          "../playground/audioCapabilities": audioCapsMod,
          "../recipes/nodeSource": { isSshNode: () => false },
          "../recipes/useVramMatrix": { useVramMatrix: () => ({}), describeEstimate: () => "" },
          "../recipes/vramEstimate": { CONTEXT_PRESETS: [], VRAM_SAFE_FRACTION: 0.9, formatQuantLabel: (v) => v, matchesContextPreset: () => false, nvfp4Unavailable: () => false },
          "@/shared/stores/uiStore": { useUiStore: () => ({ notify() {} }) },
          "@/shared/api/client": {
            apiFetch: async (url, opts = {}) => {
              requests.push({ url, method: opts.method || "GET", body: opts.body ? JSON.parse(JSON.stringify(opts.body)) : undefined });
              return { id: "dep-voice-1" };
            }
          }
        },
        {
          defineProps: () => props,
          defineEmits: () => () => {}
        }
      )
    );

    await vue.nextTick();
    assert.equal(modal.tuning.voice, "我的专属克隆音色", "打开弹窗不得清空自定义音色");

    modal.tuning.override_client = true;
    modal.tuning.response_format = "wav";
    await modal.handleSave();
    const saveReq = requests.find((r) => r.url.endsWith("/tuning"));
    assert.ok(saveReq);
    assert.equal(saveReq.body.voice, "我的专属克隆音色");
    assert.equal(saveReq.body.override_client, true);
    assert.equal(saveReq.body.response_format, "wav");
  } finally {
    scope.stop();
  }
});

test("E-08：DeploymentsPage 按服务端 updated_at 合并且终态不复活、按 ID 增量探活、冷启防归零且卸载不反向失效", async () => {
  let stopReceiptSent = false;
  const recentData = vue.ref({
    items: [
      { id: "dep-stopped", node_id: "node-1", mode: "live", status: "stopped", model_name: "ModelA", created_at: "2026-12-14T08:00:00Z", updated_at: "2026-12-14T08:10:00Z" },
      { id: "dep-live-1", node_id: "node-2", mode: "live", status: "starting", model_name: "ModelB", created_at: "2026-12-14T07:50:00Z", updated_at: "2026-12-14T08:01:00Z" }
    ],
    total: 120,
    running_count: 2,
    stopped_count: 118,
    failed_count: 0
  });
  const activeData = vue.ref(undefined);
  const activePending = vue.ref(true);
  const recentUpdatedAt = vue.ref(1000);
  const activeUpdatedAt = vue.ref(2000);

  const probedIds = [];
  const cancelledQueries = [];
  const invalidatedQueries = [];
  const cacheRecords = new Map([["recipe-deployments", recentData]]);
  const scheduledTimeouts = [];
  const clearedTimeouts = new Set();
  const unmountHooks = [];
  let nextTimerId = 10;

  const fakeWin = {
    location: { href: "http://127.0.0.1:8000/" },
    setTimeout: (fn, ms) => {
      const id = nextTimerId++;
      scheduledTimeouts.push({ id, fn, ms });
      return id;
    },
    clearTimeout: (id) => clearedTimeouts.add(id),
    setInterval: () => 999,
    clearInterval: () => {},
    addEventListener: () => {},
    removeEventListener: () => {}
  };
  const fakeDoc = {
    hidden: false,
    addEventListener: () => {},
    removeEventListener: () => {},
    querySelector: () => null
  };

  const scope = vue.effectScope();
  try {
    const page = scope.run(() =>
      loadSfcSetup(
        "features/deployments/DeploymentsPage.vue",
        [
          "deployments", "activeDeployments", "needsActiveSupplement", "deploymentsOverviewLoading",
          "pickNewerDeployment", "stopMutation", "autoProbedIds", "probeOne"
        ],
        {
          vue: {
            ...vue,
            onMounted: () => {},
            onBeforeUnmount: (fn) => unmountHooks.push(fn)
          },
          "vue-router": { useRouter: () => ({ push() {} }) },
          "@tanstack/vue-query": {
            useQuery: (opts) => {
              if (opts.status === "active") {
                return { data: activeData, isPending: activePending, isLoading: activePending, isError: vue.ref(false), dataUpdatedAt: activeUpdatedAt };
              }
              return { data: recentData, isPending: vue.ref(false), isLoading: vue.ref(false), isError: vue.ref(false), dataUpdatedAt: recentUpdatedAt };
            },
            useMutation: makeFakeMutation(),
            useQueryClient: () => ({
              cancelQueries: async (q) => cancelledQueries.push(q),
              setQueriesData: (_q, updater) => {
                recentData.value = updater(recentData.value);
              },
              invalidateQueries: async (q) => invalidatedQueries.push(q)
            })
          },
          "@/shared/lazyModule": { lazyModule: (_n, fn) => fn },
          "@/shared/api/deploymentList": { deploymentListQuery: (opts) => opts },
          "@/shared/api/client": {
            resolveApiUrl: (p) => p,
            apiFetch: async (url) => {
              if (url.endsWith("/live-status")) {
                const id = decodeURIComponent(url.split("/")[4]);
                probedIds.push(id);
                if (stopReceiptSent && id === "dep-live-1") return { deployment_id: id, stage: "stopped", ready: false, process_alive: false };
                return { stage: "ready", stage_label: "已就绪", ready: true };
              }
              if (url.endsWith("/stop")) {
                stopReceiptSent = true;
                return { ok: true, deployment_id: "dep-live-1", current_status: "stopped", already_stopped: false, message: "已下线" };
              }
              return {};
            }
          },
          "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false, notify() {} }) },
          "@/shared/stores/draftStore": { useDraftStore: () => ({}) },
          "@/shared/utils/format": formatUtil,
          "@/features/accounts/remoteNode": { isDiscoveredCloud: () => false, remoteNodeSummary: () => undefined },
          "../playground/audioCapabilities": { deploymentAudioProtocol: () => "openai-chat", playgroundModality: () => "chat", toCompatibleDraftModality: () => "chat" },
          "./deploymentHelpers": { buildParamBadges: () => [], resolveCardTelemetry: () => ({}) },
          "./deploymentKeySync": deploymentKeySync,
          "../recipes/nodeSource": { isSshNode: () => false },
          "../accounts/poolQueries": {
            useAccountSummary: () => ({ data: vue.ref({ items: [], mode: "live" }) }),
            usePoolNodes: () => ({ data: vue.ref({ items: [] }) })
          },
          "../accounts/useNodeAccountPoints": { useNodeAccountPoints: () => ({ nowMs: vue.ref(Date.now()), nodePoints: () => undefined }) }
        },
        { window: fakeWin, document: fakeDoc }
      )
    );

    // 1. 补充活跃查询尚未完成时，overview loading 必须保持 true 防运行数归零闪烁
    assert.equal(page.needsActiveSupplement.value, true);
    assert.equal(page.deploymentsOverviewLoading.value, true);
    await flushMicrotasks();
    await vue.nextTick();
    // 首屏自动探活 dep-live-1（并因 starting -> ready 挂起 150ms listRefreshTimer）
    assert.deepEqual(probedIds, ["dep-live-1"]);

    // 2. 迟到的 activeDepsQuery 返回：
    //    - 试图把已停服的 dep-stopped 覆写回 running（即使 activeUpdatedAt > recentUpdatedAt 且无更新 updated_at）
    //    - 给 dep-live-1 带来服务端 updated_at 更新的 running 状态
    //    - 补回百条外早期常驻运行中模型 dep-old-101
    activePending.value = false;
    activeData.value = {
      items: [
        { id: "dep-stopped", node_id: "node-1", mode: "live", status: "running", model_name: "ModelA", created_at: "2026-12-14T08:00:00Z", updated_at: "2026-12-14T08:05:00Z" },
        { id: "dep-live-1", node_id: "node-2", mode: "live", status: "running", model_name: "ModelB", created_at: "2026-12-14T07:50:00Z", updated_at: "2026-12-14T08:09:00Z" },
        { id: "dep-old-101", node_id: "node-3", mode: "live", status: "running", model_name: "ModelOld", created_at: "2026-12-01T00:00:00Z", updated_at: "2026-12-01T00:05:00Z" }
      ],
      running_count: 2
    };
    await vue.nextTick();
    await Promise.resolve();

    assert.equal(page.deploymentsOverviewLoading.value, false);
    const byId = new Map(page.deployments.value.map((d) => [d.id, d]));
    assert.equal(byId.get("dep-stopped").status, "stopped", "已停服终态绝不能被迟到活跃查询复活");
    assert.equal(byId.get("dep-live-1").status, "running", "updated_at 更新的活跃项应胜出");
    assert.ok(byId.has("dep-old-101"), "百条外早期常驻部署必须合并进列表");

    // 3. 按 ID 增量探活：只补探新到来的 dep-old-101，绝不重复探活 dep-live-1
    assert.deepEqual(probedIds, ["dep-live-1", "dep-old-101"]);

    // 验证即使缺 updated_at，终态 stopped 依然不被活跃查询复活
    const mergedWithoutTs = page.pickNewerDeployment(
      { id: "x", status: "stopped" },
      { id: "x", status: "running" },
      true
    );
    assert.equal(mergedWithoutTs.status, "stopped");

    // 4. 停服成功：先 cancelQueries，再同步收敛缓存状态与 running_count
    await page.stopMutation.mutate("dep-live-1");
    await Promise.resolve();
    assert.ok(cancelledQueries.some((q) => q.queryKey?.[0] === "recipe-deployments"));
    assert.equal(recentData.value.items.find((d) => d.id === "dep-live-1").status, "stopped");
    assert.equal(recentData.value.running_count, 1);

    // 5. 卸载瞬间存在挂起的 150ms listRefreshTimer 时，onBeforeUnmount 必须仅取消计时器而绝不反向触发 invalidateQueries
    invalidatedQueries.length = 0;
    const refreshTimers = scheduledTimeouts.filter((t) => t.ms === 150);
    assert.ok(refreshTimers.length >= 1, "探活状态跃迁应已调度 150ms 列表防抖刷新");
    for (const fn of unmountHooks) fn();
    for (const t of refreshTimers) {
      assert.ok(clearedTimeouts.has(t.id), "onBeforeUnmount 必须取消挂起的防抖刷新计时器");
      // 即使外部误触发已取消回调，isUnmounted 守卫也必须阻断 invalidateQueries
      t.fn();
    }
    assert.equal(invalidatedQueries.length, 0, "卸载时绝不能反向触发 invalidateQueries");
    assert.ok(cacheRecords.size > 0);
  } finally {
    scope.stop();
  }
});

// ============================================================================
// (f) VER-E11 & 核心前端 P2：账本门控/切口径清 gpu、safeStorage 跨页、过期密钥编辑、传输重启控制器
// ============================================================================

test("VER-E11：LedgerPage 与 LedgerRecordsTable 在口径未就绪时门控暂缓请求，切换口径/天数同步清空 drillGpuType", async () => {
  const ledgerRecords = loadTs("features/ledger/ledgerRecords.ts", { "@/shared/utils/format": formatUtil });
  const settingsData = vue.ref(undefined);
  const settingsSuccess = vue.ref(false);
  const settingsError = vue.ref(false);
  const summaryCalls = [];
  const route = vue.reactive({ query: { account: "acc-drill", gpu: "A100-80GB" } });

  const scope = vue.effectScope();
  try {
    const ledger = scope.run(() =>
      loadSfcSetup(
        "features/ledger/LedgerPage.vue",
        ["mode", "days", "modeResolved", "summaryPending", "drillAccountId", "drillGpuType", "selectMode"],
        {
          vue: { ...vue, onBeforeUnmount: () => {} },
          "vue-router": { useRoute: () => route, useRouter: () => ({ push() {} }) },
          "@tanstack/vue-query": {
            useQuery: (opts) => {
              const keyVal = vue.isRef(opts.queryKey) ? opts.queryKey.value : opts.queryKey;
              if (Array.isArray(keyVal) && keyVal[0] === "system-settings") {
                return { data: settingsData, isSuccess: settingsSuccess, isError: settingsError };
              }
              summaryCalls.push(opts);
              return { data: vue.ref(undefined), isLoading: vue.ref(false), isSuccess: vue.ref(false), isFetching: vue.ref(false) };
            },
            useMutation: makeFakeMutation(),
            useQueryClient: () => ({ invalidateQueries: () => {} })
          },
          "@/shared/api/client": { apiFetch: async () => ({}), getStoredToken: () => "", handleUnauthorizedResponse: () => {}, resolveApiUrl: (p) => p },
          "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false, notify() {} }) },
          "@/shared/utils/download": { triggerBlobDownload: () => {} },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/useTabKeyboard": { handleTabListKeydown: () => {} },
          "./ledgerRecords": ledgerRecords
        },
        { window: { setTimeout, clearTimeout } }
      )
    );

    // 1. settings 尚未返回时：modeResolved=false，且 summaryPending=true（杜绝冷启 0.0 -> 骨架屏双闪烁）
    assert.equal(ledger.modeResolved.value, false);
    assert.equal(ledger.summaryPending.value, true);
    assert.equal(summaryCalls[0].enabled.value, false);

    // 2. 子组件 LedgerRecordsTable 接入 enabled=modeResolved 门控，禁用态不发实盘请求且 recordsPending=true
    let recordsQueryOpts = null;
    const tableProps = vue.reactive({
      mode: "live",
      days: 30,
      accounts: [],
      gpuTypes: [],
      accountFilter: "acc-drill",
      gpuFilter: "A100-80GB",
      enabled: false
    });
    const table = scope.run(() =>
      loadSfcSetup(
        "features/ledger/LedgerRecordsTable.vue",
        ["recordsPending"],
        {
          vue,
          "@tanstack/vue-query": {
            keepPreviousData: (prev) => prev,
            useQuery: (opts) => {
              recordsQueryOpts = opts;
              return { data: vue.ref(undefined), isLoading: vue.ref(false), isFetching: vue.ref(false) };
            }
          },
          "@/shared/api/client": { apiFetch: async () => ({ items: [], total: 0 }) },
          "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false }) },
          "@/shared/utils/format": formatUtil,
          "./ledgerRecords": ledgerRecords
        },
        {
          withDefaults: (d) => d,
          defineProps: () => tableProps,
          defineEmits: () => () => {}
        }
      )
    );
    assert.equal(recordsQueryOpts.enabled.value, false, "口径未解析前明细表不得发请求");
    assert.equal(table.recordsPending.value, true, "门控禁用态须维持骨架屏防双闪烁");

    // 3. 系统设置对齐到 simulation 时，保留 URL 传入的账号与显卡钻取参数
    settingsData.value = { mode: "simulation" };
    settingsSuccess.value = true;
    await vue.nextTick();
    assert.equal(ledger.modeResolved.value, true);
    assert.equal(ledger.mode.value, "simulation");
    assert.equal(ledger.drillAccountId.value, "acc-drill");
    assert.equal(ledger.drillGpuType.value, "A100-80GB");

    tableProps.enabled = true;
    await vue.nextTick();
    assert.equal(recordsQueryOpts.enabled.value, true);

    // 4. 手动切换口径时，同时清空 drillAccountId 与 drillGpuType
    ledger.selectMode("live");
    await vue.nextTick();
    assert.equal(ledger.drillAccountId.value, "");
    assert.equal(ledger.drillGpuType.value, "");

    // 5. 重新设置显卡筛选后切换天数窗口，同样清空 drillGpuType
    ledger.drillGpuType.value = "L4-24GB";
    ledger.days.value = 7;
    await vue.nextTick();
    assert.equal(ledger.drillGpuType.value, "");
  } finally {
    scope.stop();
  }
});

test("13-P2-5：safeStorage 与 client 收到跨标签页 storage 登出事件后清除内存回退缓存，杜绝旧令牌劫持", () => {
  const win = new EventTarget();
  const backing = new Map();
  let failSetItem = true;
  const fakeLocalStorage = {
    getItem: (k) => (backing.has(k) ? backing.get(k) : null),
    setItem: (k, v) => {
      if (failSetItem) throw new DOMException("存储配额已满", "QuotaExceededError");
      backing.set(k, String(v));
    },
    removeItem: (k) => backing.delete(k)
  };
  Object.defineProperty(win, "localStorage", { value: fakeLocalStorage, configurable: true });
  Object.defineProperty(win, "sessionStorage", { value: fakeLocalStorage, configurable: true });

  const storageMod = loadTs("shared/utils/safeStorage.ts", {}, { window: win });
  const clientMod = loadTs(
    "shared/api/client.ts",
    {
      "@/shared/utils/friendlyErrors": { extractValidationErrors: () => [], translateHttpError: () => "", translateNetworkError: () => "" },
      "@/shared/utils/pendingOAuth": { changeLoginMarker: () => {}, clearPendingOAuth: () => {}, loginChangedEvent: "login-changed" },
      "@/shared/utils/safeStorage": storageMod
    },
    { window: win, Event }
  );

  // 1. 配额溢出使旧令牌落入 safeLocal 内存回退
  clientMod.setStoredToken("stale-memory-token");
  assert.equal(clientMod.getStoredToken(), "stale-memory-token");
  assert.equal(backing.get("nexus_v2_admin_token"), undefined);

  // 2. 另一标签页执行登出触发 storage 事件（真实存储中该键为空），必须清掉内存回退并通知已登出
  const events = [];
  const off = clientMod.onStoredSessionChange((hasSession) => events.push(hasSession));
  const ev = new Event("storage");
  Object.defineProperty(ev, "key", { value: "nexus_v2_admin_token" });
  Object.defineProperty(ev, "storageArea", { value: fakeLocalStorage });
  win.dispatchEvent(ev);
  off();

  assert.deepEqual(events, [false], "跨标签登出必须同步为无会话，不能被内存回退旧令牌劫持");
  assert.equal(clientMod.getStoredToken(), "");

  // 3. key=null（整库 clear）同样清掉内存回退
  storageMod.safeLocal.setItem("other_pref", "cached-in-mem");
  assert.equal(storageMod.safeLocal.getItem("other_pref"), "cached-in-mem");
  const clearEv = new Event("storage");
  Object.defineProperty(clearEv, "key", { value: null });
  Object.defineProperty(clearEv, "storageArea", { value: fakeLocalStorage });
  win.dispatchEvent(clearEv);
  assert.equal(storageMod.safeLocal.getItem("other_pref"), null);
});

test("14-P2-08：useGatewayKeyEditor 允许编辑已过期密钥的其他字段，仅主动修改到期时间时校验未来时刻", async () => {
  const apiCalls = [];
  const notifies = [];
  const ui = vue.reactive({ notify: (tone, title, detail) => notifies.push({ tone, title, detail }) });
  const { useGatewayKeyEditor } = loadTs("features/playground/useGatewayKeyEditor.ts", {
    vue,
    "@tanstack/vue-query": {
      useMutation: makeFakeMutation(),
      useQueryClient: () => ({ invalidateQueries: () => {} })
    },
    "@/shared/api/client": {
      apiFetch: async (url, opts) => {
        apiCalls.push({ url, method: opts.method, body: JSON.parse(JSON.stringify(opts.body)) });
        return { id: "key-exp-1", name: opts.body.name };
      }
    },
    "@/shared/stores/uiStore": { useUiStore: () => ui },
    "@/shared/utils/format": formatUtil,
    "./gatewayKeyPolicy": gatewayKeyPolicy
  });

  const scope = vue.effectScope();
  try {
    const editor = scope.run(() => useGatewayKeyEditor(() => true, () => 1));
    const expiredKey = {
      id: "key-exp-1",
      name: "已过期业务密钥",
      key_prefix: "nx_abc",
      rate_limit_rpm: 60,
      scopes: ["chat", "embeddings"],
      enabled: true,
      created_at: "2024-01-01T00:00:00Z",
      expires_at: "2024-06-01T12:00:00Z",
      is_expired: true,
      allowed_models: ["Qwen3-32B"]
    };

    // 1. 不改动原过期时间，仅改名称与限速即可正常提交 PATCH，且不覆写 expires_at
    editor.startEditKey(expiredKey);
    assert.match(editor.expiryPreviewText.value, /保持原到期时间.*可直接保存其他字段/);
    editor.form.name = "已过期业务密钥-改备注";
    editor.form.rate_limit_rpm = 120;
    editor.handlePolicySubmit();
    await Promise.resolve();
    assert.equal(editor.formError.value, "");
    assert.equal(apiCalls.length, 1);
    assert.equal(apiCalls[0].method, "PATCH");
    assert.equal(apiCalls[0].url, "/api/gateway/keys/key-exp-1?expected_binding=independent");
    for (const key of ["scopes", "allowed_models", "enabled"]) assert.equal(Object.hasOwn(apiCalls[0].body, key), false);
    assert.equal(apiCalls[0].body.name, "已过期业务密钥-改备注");
    assert.equal(apiCalls[0].body.rate_limit_rpm, 120);
    assert.equal(Object.hasOwn(apiCalls[0].body, "expires_at"), false, "未改到期时间时不应发送 expires_at");

    // 2. 主动将到期时间改为另一个过去时刻时必须拦截报错
    editor.startEditKey(expiredKey);
    editor.form.customExpiryLocal = "2023-01-01T00:00";
    editor.handlePolicySubmit();
    assert.match(editor.formError.value, /无效或早于当前时刻/);
    assert.equal(apiCalls.length, 1);

    // 3. 主动改为未来时刻时放行并携带新 expires_at
    editor.form.customExpiryLocal = "2099-12-31T23:59";
    editor.handlePolicySubmit();
    await Promise.resolve();
    assert.equal(editor.formError.value, "");
    assert.equal(apiCalls.length, 2);
    assert.ok(typeof apiCalls[1].body.expires_at === "string" && apiCalls[1].body.expires_at.startsWith("2099-"));
  } finally {
    scope.stop();
  }
});

test("14-P2-13：AccountTransferPanel 跨登录中止旧传输并重建 AbortController，新会话导出绝不死锁", async () => {
  const win = new EventTarget();
  let loginMarker = "session-A";
  const downloads = [];
  const notifies = [];
  const calls = [];
  let resolveFirstExport = null;

  const ui = vue.reactive({
    privacyMask: false,
    notify: (tone, title, detail) => notifies.push({ tone, title, detail })
  });

  const scope = vue.effectScope();
  try {
    const panel = scope.run(() =>
      loadSfcSetup(
        "features/settings/AccountTransferPanel.vue",
        ["doExport", "exporting", "lastExport"],
        {
          vue,
          "@tanstack/vue-query": { useQueryClient: () => ({ invalidateQueries: () => {} }) },
          "@/shared/utils/download": { triggerBlobDownload: (blob, name) => downloads.push({ blob, name }) },
          "@/shared/api/client": {
            apiFetch: (url, opts) => {
              const callRecord = { url, signal: opts.signal };
              calls.push(callRecord);
              if (calls.length === 1) {
                return new Promise((resolve) => {
                  resolveFirstExport = resolve;
                });
              }
              assert.equal(opts.signal.aborted, false, "新会话导出的 AbortSignal 必须处于未中止状态");
              return Promise.resolve({ accounts: 2, file_name: "new-session.json", bundle: "{}" });
            }
          },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/pendingOAuth": {
            currentLoginMarker: () => loginMarker,
            loginChangedEvent: "nexus-login-changed"
          }
        },
        { window: win }
      )
    );

    // 1. 会话 A 发起在途导出
    const firstPromise = panel.doExport();
    assert.equal(calls.length, 1);
    assert.equal(calls[0].signal.aborted, false);
    assert.equal(panel.exporting.value, true);

    // 2. 切换至会话 B 并派发 loginChangedEvent：旧信号立即中止、旧回执被丢弃、状态复位且控制器已重建
    loginMarker = "session-B";
    win.dispatchEvent(new Event("nexus-login-changed"));
    assert.equal(calls[0].signal.aborted, true, "旧会话在途传输信号必须立即中止");
    assert.equal(panel.exporting.value, false);

    resolveFirstExport({ accounts: 9, file_name: "stale.json", bundle: "{}" });
    await firstPromise;
    assert.equal(downloads.length, 0, "旧会话迟到回执绝不能触发下载");

    // 3. 在新会话 B 下立即发起新导出，必须使用重建后的全新控制器正常完成
    await panel.doExport();
    assert.equal(calls.length, 2);
    assert.notEqual(calls[1].signal, calls[0].signal);
    assert.equal(calls[1].signal.aborted, false);
    assert.equal(downloads.length, 1);
    assert.equal(downloads[0].name, "new-session.json");
    assert.equal(panel.lastExport.value?.accounts, 2);
  } finally {
    scope.stop();
  }
});

test("抢卡等待多次更新在回放和实时流中只显示一次", () => {
  const event = {
    task_id: "waiting", event_source: "local", type: "round_waiting", seq: 7,
    message: "等待核对，30 秒后复查。", timestamp: "2026-12-15T00:00:00Z"
  };
  const props = vue.reactive({ taskId: "waiting", mode: "simulation", seedLogs: [event], winDurations: new Map() });
  let receive;
  const scope = vue.effectScope();
  try {
    const term = scope.run(() => loadSfcSetup(
      "features/racer/RacerLogTerminal.vue",
      ["visibleLines", "copyableLogsText"],
      {
        vue: { ...vue, onBeforeUnmount: () => {} },
        "@/shared/api/client": { getStoredToken: () => "", handleUnauthorizedResponse: () => {} },
        "@/shared/api/useEventStream": { useEventStream: options => {
          receive = data => options.onMessage({ event: "racer", data });
          return { status: vue.ref("open"), errorMessage: vue.ref("") };
        } },
        "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false }) },
        "@/shared/utils/format": formatUtil
      },
      { window: { setInterval: () => 1, clearInterval: () => {} }, defineProps: () => props, defineEmits: () => () => {} }
    ));
    const merged = { ...event, seq: 44, first_seq: 7, repeat_count: 8, last_timestamp: "2026-12-15T06:00:00Z" };
    receive(merged);
    receive(event);
    assert.equal(term.visibleLines.value.length, 1);
    assert.match(term.copyableLogsText.value, /累计 8 次/);
    assert.equal(term.visibleLines.value[0].timestamp, merged.last_timestamp);
    props.seedLogs = [{ ...merged, seq: 45, repeat_count: 9 }];
    assert.match(term.copyableLogsText.value, /累计 9 次/);
  } finally {
    scope.stop();
  }
});
