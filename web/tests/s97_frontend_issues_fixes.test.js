// S97 前端控制台与试验场 7 项议题全量行为回归测试
// 覆盖：#71（全未知余额边界）/ #93 / #94 / #104 / #106 / #111 / #119
import test from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync, existsSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import * as vue from "vue";
import * as formatUtil from "../src/shared/utils/format.ts";
import * as safeUrlUtil from "../src/shared/utils/safeUrl.ts";
import * as downloadNameMod from "../src/features/playground/downloadName.ts";
import * as errorGuidanceMod from "../src/features/playground/errorGuidance.ts";
import * as videoCapsMod from "../src/features/playground/videoCapabilities.ts";
import { powerShellRequest } from "../src/features/deployments/powerShellRequest.ts";
import {
  iconProxy,
  loadSfcSetup,
  loadTs,
  passthroughComponent,
  renderSfcWithSetup
} from "./s54-setup.js";

const kokoroSpeakersMod = loadTs("features/playground/kokoroSpeakers.ts", {});
const audioCapsMod = loadTs("features/playground/audioCapabilities.ts", {
  "./kokoroSpeakers": kokoroSpeakersMod
});
const ledgerRecordsMod = loadTs("features/ledger/ledgerRecords.ts", {
  "@/shared/utils/format": formatUtil
});
const remoteNodeMod = loadTs("features/accounts/remoteNode.ts", {
  vue,
  "@/shared/utils/format": formatUtil
});
const nodeReleaseMod = loadTs("features/accounts/nodeRelease.ts", {
  "@/shared/utils/format": formatUtil,
  "./remoteNode": remoteNodeMod
});
const gatewayExamplesMod = loadTs("features/deployments/gatewayExamples.ts", {
  "./powerShellRequest": { powerShellRequest },
  "../playground/audioCapabilities": audioCapsMod
});

// 合成合法容器字节夹具（MP4 ftyp / WebM EBML / Ogg BOS），纯内存构造，不含外部素材
const SYNTHETIC_MP4_BYTES = Uint8Array.from([
  0x00, 0x00, 0x00, 0x18, // box size = 24
  0x66, 0x74, 0x79, 0x70, // "ftyp"
  0x69, 0x73, 0x6f, 0x6d, // "isom"
  0x00, 0x00, 0x02, 0x00, // minor_version
  0x69, 0x73, 0x6f, 0x6d, // compatible "isom"
  0x6d, 0x70, 0x34, 0x31, // compatible "mp41"
  0x00, 0x00, 0x00, 0x08, // free box
  0x66, 0x72, 0x65, 0x65
]);

const SYNTHETIC_WEBM_BYTES = Uint8Array.from([
  0x1a, 0x45, 0xdf, 0xa3, // EBML header
  0x9f, 0x42, 0x86, 0x81, 0x01,
  0x42, 0xf7, 0x81, 0x01,
  0x42, 0xf2, 0x81, 0x04,
  0x42, 0xf3, 0x81, 0x08,
  0x42, 0x82, 0x84, 0x77, 0x65, 0x62, 0x6d, // DocType = "webm"
  0x42, 0x87, 0x81, 0x02,
  0x42, 0x85, 0x81, 0x02
]);

const SYNTHETIC_OGG_BYTES = Uint8Array.from([
  0x4f, 0x67, 0x67, 0x53, // "OggS"
  0x00,                   // version = 0
  0x02,                   // BOS flag
  0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, // granule
  0x01, 0x00, 0x00, 0x00, // serial
  0x00, 0x00, 0x00, 0x00, // page seq
  0x00, 0x00, 0x00, 0x00, // checksum placeholder
  0x01,                   // 1 segment
  0x07,                   // segment length = 7
  0x80, 0x74, 0x68, 0x65, 0x6f, 0x72, 0x61 // "\x80theora"
]);

const SYNTHETIC_AVIF_BYTES = Uint8Array.from([
  0x00, 0x00, 0x00, 0x18,
  0x66, 0x74, 0x79, 0x70, // "ftyp"
  0x61, 0x76, 0x69, 0x66, // "avif"
  0x00, 0x00, 0x00, 0x00,
  0x6d, 0x69, 0x66, 0x31,
  0x61, 0x76, 0x69, 0x66
]);

function toB64(bytes) {
  return Buffer.from(bytes).toString("base64");
}

function createTesterModalFixture(initialProps = {}, apiFetchImpl = async () => ({ ok: true, latency_ms: 12, diagnostic: "正常" })) {
  const props = vue.reactive({
    open: true,
    initialModality: "chat",
    initialModel: "",
    initialBaseUrl: "https://gateway.example.invalid/v1",
    ...initialProps
  });
  const scope = vue.effectScope();
  const modal = scope.run(() =>
    loadSfcSetup(
      "features/playground/GatewayCurlTesterModal.vue",
      [
        "modality",
        "language",
        "baseUrlInput",
        "modelInput",
        "promptInput",
        "streamEnabled",
        "imageSize",
        "audioFormat",
        "asrResponseFormat",
        "wrapLines",
        "testingPing",
        "pingResult",
        "pingError",
        "pingTarget",
        "currentPingTarget",
        "currentMeta",
        "effectiveModel",
        "endpointUrl",
        "sanitizedUrlInfo",
        "transcriptionFileInfo",
        "requiresCloneVoice",
        "payloadObj",
        "generatedCode",
        "highlightLang",
        "runConnectivityPing",
        "selectModality",
        "resetDefaults",
        "MODALITY_LIST",
        "LANGUAGE_TABS",
        "SAFE_API_KEY_PLACEHOLDER",
        "CLONE_VOICE_PRECONDITION_HINT"
      ],
      {
        vue,
        "../deployments/powerShellRequest": { powerShellRequest },
        "./audioCapabilities": audioCapsMod,
        "@/shared/api/client": { apiFetch: apiFetchImpl, resolveApiUrl: (p) => p },
        "@/shared/utils/format": formatUtil
      },
      {
        defineProps: () => props,
        withDefaults: (p) => p,
        defineEmits: () => () => {}
      }
    )
  );
  return { modal, props, scope };
}

function resolvePythonBin() {
  for (const bin of ["python", "python3"]) {
    try {
      execFileSync(bin, ["--version"], { stdio: "pipe" });
      return bin;
    } catch {
      /* 尝试下一候选解释器 */
    }
  }
  return "";
}

// =========================================================================
// #71（评论 2 边界）：全部活跃计算账号余额未公开时优先判定 all_unknown，不被 balance_partial 压成 partial
// =========================================================================

test("S97-#71：全未公开余额（known=0 && unknown>0）即使后端带 balance_partial=true 仍判定 all_unknown，总览与账本一致", async () => {
  const allUnknownAccounts = [
    { id: "acc-u1", role: "compute", status: "active", cu_balance_reported: false },
    { id: "acc-u2", role: "compute", status: "active", cu_balance_reported: false },
    { id: "acc-st", role: "storage", status: "active", cu_balance_reported: true },
    { id: "acc-fr", role: "compute", status: "frozen", cu_balance_reported: true }
  ];

  // 1) 新版后端 meta：known=0, unknown=2, balance_partial=true（含列表未加载与已加载双场景）
  const backendAllUnknownUnloaded = ledgerRecordsMod.resolvePoolBalanceCoverage({
    mode: "live",
    summary: {
      balance_partial: true,
      known_balance_accounts: 0,
      unknown_balance_accounts: 2,
      total_cu_remaining: 0
    },
    accounts: [],
    accountsLoaded: false
  });
  assert.equal(backendAllUnknownUnloaded.state, "all_unknown");
  assert.equal(backendAllUnknownUnloaded.allUnknown, true);
  assert.equal(backendAllUnknownUnloaded.isPartial, false);
  assert.equal(backendAllUnknownUnloaded.cardTitle, "全池剩余计算单元");
  assert.equal(backendAllUnknownUnloaded.maskLabel, "未公开");
  assert.equal(backendAllUnknownUnloaded.knownCount, 0);
  assert.equal(backendAllUnknownUnloaded.unknownCount, 2);
  assert.match(backendAllUnknownUnloaded.coverageNote, /2 个活跃算力账号余额未公开/);

  const backendAllUnknownWithCli = ledgerRecordsMod.resolvePoolBalanceCoverage({
    mode: "live",
    summary: {
      balance_partial: true,
      known_balance_accounts: 0,
      unknown_balance_accounts: 2,
      total_cu_remaining: 0
    },
    accounts: [
      { id: "acc-cli", role: "compute", status: "active", cu_balance_reported: false, cli_managed: true, cli_web_oauth: false },
      { id: "acc-u2", role: "compute", status: "active", cu_balance_reported: false }
    ],
    accountsLoaded: true
  });
  assert.equal(backendAllUnknownWithCli.state, "all_unknown");
  assert.equal(backendAllUnknownWithCli.maskLabel, "待核实");

  // 2) 混合对照（known=1, unknown=1, balance_partial=true）仍准确返回 partial
  const backendMixedZero = ledgerRecordsMod.resolvePoolBalanceCoverage({
    mode: "live",
    summary: {
      balance_partial: true,
      known_balance_accounts: 1,
      unknown_balance_accounts: 1,
      total_cu_remaining: 0
    },
    accounts: [],
    accountsLoaded: false
  });
  assert.equal(backendMixedZero.state, "partial");
  assert.equal(backendMixedZero.allUnknown, false);
  assert.equal(backendMixedZero.isPartial, true);
  assert.equal(backendMixedZero.cardTitle, "已知余额合计");
  assert.match(backendMixedZero.coverageNote, /另有 1 个账号未公开.*不代表全池余额耗尽/);

  // 3) 仅有 balance_partial=true 布尔位而无 known_balance_accounts 且账号未加载时，不得臆断全未知
  const partialOnlyBeforeAccountsLoad = ledgerRecordsMod.resolvePoolBalanceCoverage({
    mode: "live",
    summary: { balance_partial: true, total_cu_remaining: 12 },
    accounts: [],
    accountsLoaded: false
  });
  assert.equal(partialOnlyBeforeAccountsLoad.state, "partial");
  assert.equal(partialOnlyBeforeAccountsLoad.allUnknown, false);

  // 4) 全已报与旧接口兜底全未公开对照
  const allKnown = ledgerRecordsMod.resolvePoolBalanceCoverage({
    mode: "live",
    summary: { balance_partial: false, known_balance_accounts: 2, unknown_balance_accounts: 0, total_cu_remaining: 0 },
    accountsLoaded: true
  });
  assert.equal(allKnown.state, "complete");
  assert.equal(allKnown.allUnknown, false);
  assert.equal(allKnown.isPartial, false);

  const legacyFallbackAllUnknown = ledgerRecordsMod.resolvePoolBalanceCoverage({
    mode: "live",
    summary: { total_cu_remaining: 0 },
    accounts: allUnknownAccounts,
    accountsLoaded: true
  });
  assert.equal(legacyFallbackAllUnknown.state, "all_unknown");
  assert.equal(legacyFallbackAllUnknown.allUnknown, true);
  assert.equal(legacyFallbackAllUnknown.unknownCount, 2);

  // 5) 真实 LedgerPage.vue + DashboardPage.vue 消费新版后端全未公开 meta 保持完全一致
  const summaryRef = vue.ref({
    total_cu_remaining: 0,
    dispatchable_cu_remaining: 0,
    active_burn_rate_per_hour: 2.73,
    balance_partial: true,
    known_balance_accounts: 0,
    unknown_balance_accounts: 2,
    by_account: [],
    by_gpu: [],
    daily_curve: []
  });
  const accountsRef = vue.ref({
    mode: "live",
    total: 4,
    total_cu_balance: 0,
    usable_cu_balance: 0,
    total_burn_rate_cu_per_hour: 2.73,
    balance_partial: true,
    known_balance_accounts: 0,
    unknown_balance_accounts: 2,
    items: allUnknownAccounts
  });

  const ledgerScope = vue.effectScope();
  const dashScope = vue.effectScope();
  try {
    const ledger = ledgerScope.run(() =>
      loadSfcSetup(
        "features/ledger/LedgerPage.vue",
        ["poolBalanceCoverage", "allUnreported", "unreportedMaskLabel", "runwaySubtitle"],
        {
          vue,
          "vue-router": { useRoute: () => ({ query: {} }), useRouter: () => ({ push() {} }) },
          "@tanstack/vue-query": {
            useQuery: (opts) => {
              const key = vue.unref(opts.queryKey);
              if (Array.isArray(key) && key[0] === "system-settings") {
                return { data: vue.ref({ mode: "live" }), isLoading: vue.ref(false), isSuccess: vue.ref(true), isError: vue.ref(false) };
              }
              if (Array.isArray(key) && key[0] === "accounts-summary") {
                return { data: accountsRef, isLoading: vue.ref(false), isSuccess: vue.ref(true), isError: vue.ref(false) };
              }
              return { data: summaryRef, isLoading: vue.ref(false), isFetching: vue.ref(false), isSuccess: vue.ref(true), isError: vue.ref(false), refetch: async () => {} };
            },
            useMutation: () => ({ isPending: vue.ref(false), mutate() {} }),
            useQueryClient: () => ({ invalidateQueries: async () => {} })
          },
          "@/shared/api/client": { apiFetch: async () => ({}), getStoredToken: () => "", handleUnauthorizedResponse() {}, resolveApiUrl: (u) => u },
          "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false, notify() {} }) },
          "@/shared/utils/download": { triggerBlobDownload() {} },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/useTabKeyboard": { handleTabListKeydown() {} },
          "./ledgerRecords": ledgerRecordsMod
        }
      )
    );
    const dash = dashScope.run(() =>
      loadSfcSetup(
        "features/dashboard/DashboardPage.vue",
        ["balanceCardLabel", "balanceCardSubtitle", "allUnreported", "poolBalanceCoverage"],
        {
          vue,
          "vue-router": { useRouter: () => ({ push() {} }) },
          "@tanstack/vue-query": {
            useQuery: (opts) => {
              const key = vue.unref(opts.queryKey);
              if (Array.isArray(key) && key[0] === "accounts-summary") {
                return { data: accountsRef, isLoading: vue.ref(false), isSuccess: vue.ref(true), isError: vue.ref(false), refetch: async () => {} };
              }
              if (Array.isArray(key) && key[0] === "ledger-summary") {
                return { data: summaryRef, isLoading: vue.ref(false), isSuccess: vue.ref(true), isError: vue.ref(false), refetch: async () => {} };
              }
              return { data: vue.ref({ items: [] }), isLoading: vue.ref(false), isSuccess: vue.ref(true), isError: vue.ref(false), refetch: async () => {} };
            },
            useMutation: () => ({ isPending: vue.ref(false), mutate() {} }),
            useQueryClient: () => ({ invalidateQueries: async () => {} })
          },
          "@/shared/api/client": { apiFetch: async () => ({}) },
          "@/shared/api/deploymentList": { deploymentListQuery: () => ({ queryKey: ["recipe-deployments"] }) },
          "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false, notify() {} }) },
          "@/shared/stores/draftStore": { useDraftStore: () => ({ setPlaygroundDraft() {} }) },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/preflightGrade": { gradePreflightScore: () => ({}) },
          "@/features/accounts/nodeRelease": nodeReleaseMod,
          "@/features/accounts/remoteNode": remoteNodeMod,
          "@/features/recipes/nodeSource": { isExclusivelyLocked: () => false, isSshNode: () => false },
          "@/features/playground/audioCapabilities": audioCapsMod,
          "@/features/ledger/ledgerRecords": ledgerRecordsMod
        }
      )
    );

    assert.equal(ledger.allUnreported.value, true);
    assert.equal(ledger.unreportedMaskLabel.value, "未公开");
    assert.equal(ledger.poolBalanceCoverage.value.state, "all_unknown");
    assert.equal(ledger.poolBalanceCoverage.value.cardTitle, "全池剩余计算单元");
    assert.match(ledger.runwaySubtitle.value, /2 个活跃算力账号余额未公开/);

    assert.equal(dash.allUnreported.value, true);
    assert.equal(dash.poolBalanceCoverage.value.state, "all_unknown");
    assert.equal(dash.poolBalanceCoverage.value.maskLabel, "未公开");
    assert.equal(dash.balanceCardLabel.value, "全池剩余计算单元");
    assert.match(dash.balanceCardSubtitle.value, /2 个活跃算力账号余额未公开/);

    // 即使账号列表尚未拉回、仅有账本后端全未知 meta，两页依然保持全未知一致
    accountsRef.value = { ...accountsRef.value, items: [] };
    await vue.nextTick();
    assert.equal(ledger.allUnreported.value, true);
    assert.equal(dash.allUnreported.value, true);
    assert.equal(dash.balanceCardLabel.value, "全池剩余计算单元");
  } finally {
    ledgerScope.stop();
    dashScope.stop();
  }
});

// =========================================================================
// #93：GatewayCurlTesterModal JS 流式示例复用同一 TextDecoder({stream:true}) + 尾块 flush
// =========================================================================

test("S97-#93：GatewayCurlTesterModal 生成的 JS 流式示例在任意 UTF-8 字节边界切分与逐字节输入下均无乱码", async () => {
  const { modal, scope } = createTesterModalFixture({
    initialModality: "chat",
    initialModel: "Qwen/Qwen3.6-27B"
  });
  try {
    modal.language.value = "javascript";
    modal.streamEnabled.value = true;
    const streamCode = modal.generatedCode.value;

    assert.match(streamCode, /const decoder = new TextDecoder\("utf-8"\);/);
    assert.match(streamCode, /decoder\.decode\(chunk,\s*\{\s*stream:\s*true\s*\}\)/);
    assert.match(streamCode, /decoder\.decode\(\)/);

    // 剥离静态 import（若无），直接用内存 fake fetch + stdout 真实执行生成的 JS 示例
    const runGeneratedJs = async (chunks) => {
      let stdout = "";
      const fakeProcess = { stdout: { write: (s) => { stdout += String(s); } } };
      const fakeFetch = async () => ({
        ok: true,
        status: 200,
        headers: new Headers({ "content-type": "text/event-stream" }),
        body: {
          async *[Symbol.asyncIterator]() {
            for (const c of chunks) yield c;
          }
        }
      });
      const fn = new Function("fetch", "process", "TextDecoder", `return (async () => {\n${streamCode}\n})();`);
      await fn(fakeFetch, fakeProcess, TextDecoder);
      return stdout;
    };

    const sampleSse = 'data: {"choices":[{"delta":{"content":"你好，éü 🐳🚀✨ 星穹算力台"}}]}\n\ndata: [DONE]\n\n';
    const rawBytes = new TextEncoder().encode(sampleSse);

    // 1) 单块对照
    const singleOut = await runGeneratedJs([rawBytes]);
    assert.equal(singleOut, sampleSse);
    assert.equal(singleOut.includes("\uFFFD"), false);

    // 2) 全量任意单切点（覆盖 2/3/4 字节 UTF-8 序列的所有中间边界）
    for (let cut = 1; cut < rawBytes.length; cut += 1) {
      const out = await runGeneratedJs([rawBytes.slice(0, cut), rawBytes.slice(cut)]);
      assert.equal(out, sampleSse, `在字节偏移 ${cut} 切分时不得产生 UTF-8 乱码`);
      assert.equal(out.includes("\uFFFD"), false);
    }

    // 3) 极端逐字节输入（每块 1 字节）
    const byteByByte = Array.from(rawBytes, (b) => Uint8Array.of(b));
    assert.equal(await runGeneratedJs(byteByByte), sampleSse);

    // 4) 尾块截断 flush 校验：不完整的多字节尾序列由 decoder.decode() 冲刷输出替换符，证明尾块 flush 生效
    const truncatedLead = Uint8Array.of(0xe4, 0xb8); // 「你」前两字节
    const flushedTail = await runGeneratedJs([truncatedLead]);
    assert.equal(flushedTail, "\uFFFD", "结束后的 decoder.decode() 必须冲刷残留不完整字节");

    // 5) 非流式对话对照：仍按 JSON 输出
    modal.streamEnabled.value = false;
    const nonStreamCode = modal.generatedCode.value;
    assert.match(nonStreamCode, /await res\.json\(\)/);
    assert.doesNotMatch(nonStreamCode, /TextDecoder/);
  } finally {
    scope.stop();
  }
});

// =========================================================================
// #94：GatewayCurlTesterModal 连通性探测目标快照与请求代次防陈旧覆写
// =========================================================================

test("S97-#94：GatewayCurlTesterModal 改模型/切模态/重置/关弹窗立即失效旧探测并屏蔽迟到竞态回执", async () => {
  const pendingCalls = [];
  const apiFetchMock = (path, opts = {}) =>
    new Promise((resolve, reject) => {
      pendingCalls.push({
        path,
        body: opts.body,
        signal: opts.signal,
        aborted: false,
        resolve,
        reject
      });
      opts.signal?.addEventListener("abort", () => {
        const entry = pendingCalls[pendingCalls.length - 1];
        if (entry) entry.aborted = true;
      });
    });

  const { modal, props, scope } = createTesterModalFixture(
    { initialModality: "chat", initialModel: "fixture/model-a" },
    apiFetchMock
  );

  const renderComponents = {
    ModalDialog: passthroughComponent("ModalDialog"),
    CopyButton: passthroughComponent("CopyButton"),
    StatusBadge: passthroughComponent("StatusBadge"),
    HighlightedCodeBlock: passthroughComponent("HighlightedCodeBlock"),
    ...iconProxy
  };

  try {
    // 1) 同对象成功对照
    const p1 = modal.runConnectivityPing();
    assert.equal(modal.testingPing.value, true);
    assert.equal(pendingCalls.length, 1);
    assert.equal(pendingCalls[0].body.model, "fixture/model-a");
    assert.equal(pendingCalls[0].body.protocol, "openai-chat");
    pendingCalls[0].resolve({ ok: true, latency_ms: 42, diagnostic: "模型 A 通道畅通" });
    await p1;
    assert.equal(modal.testingPing.value, false);
    assert.equal(modal.pingResult.value?.ok, true);
    assert.equal(modal.pingTarget.value?.model, "fixture/model-a");
    assert.equal(modal.pingTarget.value?.protocol, "openai-chat");

    const okHtml = await renderSfcWithSetup(
      "features/playground/GatewayCurlTesterModal.vue",
      { ...modal, formatLatencyMs: formatUtil.formatLatencyMs },
      props,
      renderComponents
    );
    assert.match(okHtml, /gateway-ping-target/);
    assert.match(okHtml, /fixture\/model-a/);
    assert.match(okHtml, /openai-chat/);

    // 2) 成功后仅编辑模型名为 B：立即失效旧 A 的绿灯结果
    modal.modelInput.value = "fixture/model-b";
    assert.equal(modal.pingResult.value, null, "修改模型名后必须立即清空旧模型 A 的连通结果");
    assert.equal(modal.pingTarget.value, null);

    // 3) 模型 B 探测等待中切到「绘图」：旧对话回执迟到绝不能写回绘图面板
    const p2 = modal.runConnectivityPing();
    assert.equal(pendingCalls.length, 2);
    modal.selectModality("image");
    assert.equal(pendingCalls[1].signal?.aborted, true, "切模态应中止旧在途探测信号");
    assert.equal(modal.testingPing.value, false);
    pendingCalls[1].resolve({ ok: true, latency_ms: 30, diagnostic: "迟到的对话成功回执" });
    await p2;
    assert.equal(modal.pingResult.value, null, "迟到的旧对话成功回执不得覆写绘图面板");
    assert.equal(modal.pingError.value, "");

    // 4) 绘图探测等待中切到「向量」，旧绘图失败迟到绝不能写回向量面板
    const p3 = modal.runConnectivityPing();
    assert.equal(pendingCalls.length, 3);
    assert.equal(pendingCalls[2].body.protocol, "openai-image");
    modal.selectModality("embeddings");
    pendingCalls[2].reject(new Error("合成旧绘图模态失败"));
    await p3;
    assert.equal(modal.pingError.value, "", "迟到的旧模态失败不得污染当前向量面板");
    assert.equal(modal.pingResult.value, null);

    // 5) 等待中点击「重置」：旧回执迟到必须丢弃
    modal.modelInput.value = "fixture/embed-custom";
    const p4 = modal.runConnectivityPing();
    modal.resetDefaults();
    pendingCalls[3].resolve({ ok: true, latency_ms: 19, diagnostic: "重置前迟到回执" });
    await p4;
    assert.equal(modal.pingResult.value, null);

    // 6) 等待中关闭弹窗再重开：旧回执迟到必须丢弃
    const p5 = modal.runConnectivityPing();
    props.open = false;
    await vue.nextTick();
    assert.equal(pendingCalls[4].signal?.aborted, true);
    props.open = true;
    await vue.nextTick();
    pendingCalls[4].resolve({ ok: true, latency_ms: 21, diagnostic: "关窗前迟到回执" });
    await p5;
    assert.equal(modal.pingResult.value, null);

    // 7) 再次对当前对象正常探测成功 + 失败各自展示准确目标
    modal.selectModality("embeddings");
    const p6 = modal.runConnectivityPing();
    pendingCalls[5].resolve({ ok: true, latency_ms: 55, diagnostic: "向量通道畅通" });
    await p6;
    assert.equal(modal.pingResult.value?.ok, true);
    assert.equal(modal.pingTarget.value?.protocol, "openai-embeddings");

    const p7 = modal.runConnectivityPing();
    pendingCalls[6].reject(new Error("当前向量模型尚未就绪"));
    await p7;
    assert.equal(modal.pingResult.value, null);
    assert.equal(modal.pingError.value, "当前向量模型尚未就绪");
    assert.equal(modal.pingTarget.value?.protocol, "openai-embeddings");
  } finally {
    scope.stop();
  }
});

// =========================================================================
// #104：必须参考录音的 TTS 模型接入示例（cURL/Python/PowerShell/JS 与抽屉 UI）补齐前置提示与音色占位
// =========================================================================

test("S97-#104：requiresClone 语音克隆模型三端接入示例与调试器一致包含前置说明与 voice 占位，普通/音乐/转写契约不变", async () => {
  const cloneRequiredModels = [
    "Qwen/Qwen3-TTS-12Hz-1.7B-Base",
    "Qwen/Qwen3-TTS-12Hz-0.6B-Base",
    "FunAudioLLM/Fun-CosyVoice3-0.5B-2512",
    "IndexTeam/IndexTTS-2.5"
  ];

  for (const model of cloneRequiredModels) {
    assert.equal(audioCapsMod.audioCapabilities(model, "openai-audio").requiresClone, true);
    const ex = gatewayExamplesMod.makeGatewayExample(
      "openai-audio",
      "https://gateway.example.invalid/v1",
      model,
      "YOUR_API_KEY"
    );

    // cURL / Python / PowerShell 三者均包含前置说明与可替换 voice 参数
    for (const [lang, snippet] of Object.entries(ex)) {
      assert.match(snippet, /我的音色/, `${model} (${lang}) 必须提示先在「我的音色」登记参考录音`);
      assert.match(snippet, /热调.*默认/, `${model} (${lang}) 应说明已配默认热调参考音色时可沿用默认`);
      assert.match(snippet, /YOUR_REGISTERED_VOICE/, `${model} (${lang}) 必须包含可替换音色占位符`);
    }

    // 解析三语言请求体确认 voice 字段遵循现有网关契约
    const curlBodyMatch = ex.curl.match(/--data '([^']+)'/);
    assert.ok(curlBodyMatch, `${model} cURL 应包含 JSON 请求体`);
    const curlPayload = JSON.parse(curlBodyMatch[1]);
    assert.equal(curlPayload.model, model);
    assert.equal(curlPayload.voice, audioCapsMod.CLONE_VOICE_PLACEHOLDER);
    assert.equal(curlPayload.response_format, "wav");

    const pyBodyMatch = ex.python.match(/payload = (\{[\s\S]*?\})\nrequest = Request/);
    assert.ok(pyBodyMatch, `${model} Python 应包含 JSON payload`);
    const pyPayload = JSON.parse(pyBodyMatch[1]);
    assert.equal(pyPayload.voice, audioCapsMod.CLONE_VOICE_PLACEHOLDER);

    const psBodyMatch = ex.powershell.match(/\$body = '([^']+)'/);
    assert.ok(psBodyMatch, `${model} PowerShell 应包含 JSON $body`);
    const psPayload = JSON.parse(psBodyMatch[1].replaceAll("''", "'"));
    assert.equal(psPayload.voice, audioCapsMod.CLONE_VOICE_PLACEHOLDER);

    // 替换为已登记合成音色夹具后请求体合法
    const resolvedPayload = JSON.parse(
      curlBodyMatch[1].replaceAll(audioCapsMod.CLONE_VOICE_PLACEHOLDER, "合成参考女声")
    );
    assert.equal(resolvedPayload.voice, "合成参考女声");
  }

  // 对照组 1：CustomVoice 非克隆必选 -> 保持默认 alloy 且无克隆前置警告
  const customVoiceEx = gatewayExamplesMod.makeGatewayExample(
    "openai-audio",
    "https://gateway.example.invalid/v1",
    "Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice",
    "YOUR_API_KEY"
  );
  assert.doesNotMatch(customVoiceEx.curl, /YOUR_REGISTERED_VOICE/);
  assert.match(customVoiceEx.curl, /"voice":"alloy"/);
  assert.doesNotMatch(customVoiceEx.python, /我的音色/);

  // 对照组 2：普通音乐模型 -> 保持曲风 voice 与歌词样例
  const musicEx = gatewayExamplesMod.makeGatewayExample(
    "openai-audio",
    "https://gateway.example.invalid/v1",
    "MiniMaxAI/MiniMax-Music3",
    "YOUR_API_KEY"
  );
  assert.doesNotMatch(musicEx.curl, /YOUR_REGISTERED_VOICE/);
  assert.match(musicEx.curl, /indie folk/);

  // 对照组 3：转写模型 -> 保持 /audio/transcriptions multipart 契约
  const asrEx = gatewayExamplesMod.makeGatewayExample(
    "openai-audio",
    "https://gateway.example.invalid/v1",
    "openai/whisper-large-v3-turbo",
    "YOUR_API_KEY"
  );
  assert.match(asrEx.curl, /\/audio\/transcriptions/);
  assert.doesNotMatch(asrEx.curl, /YOUR_REGISTERED_VOICE/);

  // ClientConnectDrawer.vue 渲染检查：Base 显示前置提示条，CustomVoice 不显示
  const renderDrawer = async (modelName) => {
    const props = vue.reactive({
      deployment: {
        id: "dep-tts-1",
        model_name: modelName,
        status: "running",
        gateway_access: {
          protocol: "openai-audio-speech",
          base_url: "https://gateway.example.invalid/v1",
          api_key: "sk-nexus-fake-tts"
        }
      },
      defaultBaseUrl: "https://gateway.example.invalid/v1"
    });
    const scope = vue.effectScope();
    try {
      const drawer = scope.run(() =>
        loadSfcSetup(
          "features/deployments/ClientConnectDrawer.vue",
          [
            "ui", "displayBaseUrl", "modelName", "chat", "audio", "audioCaps",
            "requiresCloneVoice", "transcription", "activeClient", "visibleTabs",
            "examples", "snippet", "displaySnippet", "ended", "keyUnavailable",
            "activeApiKey", "hasRealKey", "guideSteps", "CLONE_VOICE_PLACEHOLDER"
          ],
          {
            vue,
            "@/shared/stores/uiStore": { useUiStore: () => vue.reactive({ privacyMask: false }) },
            "@/shared/utils/format": formatUtil,
            "./gatewayExamples": gatewayExamplesMod,
            "../playground/audioCapabilities": audioCapsMod
          },
          { defineProps: () => props, defineEmits: () => () => {} }
        )
      );
      return await renderSfcWithSetup("features/deployments/ClientConnectDrawer.vue", drawer, props, {
        CopyButton: passthroughComponent("CopyButton"),
        HighlightedCodeBlock: passthroughComponent("HighlightedCodeBlock"),
        ...iconProxy
      });
    } finally {
      scope.stop();
    }
  };

  const baseDrawerHtml = await renderDrawer("Qwen/Qwen3-TTS-12Hz-1.7B-Base");
  assert.match(baseDrawerHtml, /clone-voice-prerequisite/);
  assert.match(baseDrawerHtml, /YOUR_REGISTERED_VOICE/);

  const customDrawerHtml = await renderDrawer("Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice");
  assert.doesNotMatch(customDrawerHtml, /clone-voice-prerequisite/);

  // GatewayCurlTesterModal.vue 语音模态四语言一致性检查
  const { modal, scope } = createTesterModalFixture({
    initialModality: "audio",
    initialModel: "FunAudioLLM/Fun-CosyVoice3-0.5B-2512"
  });
  try {
    assert.equal(modal.requiresCloneVoice.value, true);
    assert.equal(modal.payloadObj.value.voice, audioCapsMod.CLONE_VOICE_PLACEHOLDER);
    for (const lang of ["curl", "powershell", "python", "javascript"]) {
      modal.language.value = lang;
      assert.match(modal.generatedCode.value, /我的音色/, `调试器 ${lang} 应包含前置说明`);
      assert.match(modal.generatedCode.value, /YOUR_REGISTERED_VOICE/, `调试器 ${lang} 应包含 voice 占位`);
    }
    modal.modelInput.value = "Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice";
    assert.equal(modal.requiresCloneVoice.value, false);
    assert.equal(modal.payloadObj.value.voice, undefined);
  } finally {
    scope.stop();
  }
});

// =========================================================================
// #106：VideoPanel 600 轮查询耗尽后保留任务 ID 与继续轮询恢复，严禁误报已完成无视频
// =========================================================================

test("S97-#106：VideoPanel 600 轮非终态耗尽不误报已完成、保留任务 ID 且可原地恢复轮询加载成片", async () => {
  const createPanel = (modelFetchImpl, extras = {}) => {
    const props = vue.reactive({
      model: "Comfy-Org/Wan-2.2",
      apiKey: "sk-nexus-fake-video-106",
      prefillPrompt: null
    });
    const notices = [];
    const blobs = [];
    const scope = vue.effectScope();
    const panel = scope.run(() =>
      loadSfcSetup(
        "features/playground/VideoPanel.vue",
        [
          "promptText", "loading", "elapsedSec", "activeJobId", "jobStatusText",
          "jobProgress", "recoverableJob", "pollExhaustedNotice", "errorText",
          "errorGuide", "videos", "generateVideo", "resumePendingVideoJob",
          "cancelGenerate", "pollVideoJobUntilTerminal", "extractVideoOutputFromSnapshot",
          "MAX_VIDEOS", "SAMPLE_PROMPTS", "videoCaps", "isMiniMaxH3", "minSteps",
          "hasOverride", "frameOptions", "frameGridHint", "fpsOptions", "resolutionOptions",
          "promptHasChinese", "languageBadge", "showEnglishPromptNotice", "videoGenerationMode",
          "formatFrameSourceTag", "firstFrameImage", "lastFrameImage", "activeDropSlot",
          "imageError", "frames", "fps", "steps", "resolution", "enhancePromptEnabled"
        ],
        {
          vue: { ...vue, onBeforeUnmount: () => {}, onDeactivated: () => {} },
          "./modelFetch": { modelFetch: modelFetchImpl },
          "@/shared/api/client": { resolveApiUrl: (p) => p },
          "@/shared/stores/uiStore": { useUiStore: () => ({ notify: (...a) => notices.push(a) }) },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/safeUrl": safeUrlUtil,
          "@/shared/utils/friendlyErrors": {
            translateHttpError: (_s, _p, r) => r || "请求失败",
            translateNetworkError: (e) => (e instanceof Error ? e.message : String(e))
          },
          "./archiveResult": { archiveNodeId: () => "node-106" },
          "./downloadName": downloadNameMod,
          "./errorGuidance": errorGuidanceMod,
          "./videoCapabilities": videoCapsMod
        },
        {
          URL: {
            createObjectURL: (blob) => {
              blobs.push(blob);
              return `blob:vid-${blobs.length}`;
            },
            revokeObjectURL: () => {}
          },
          TextDecoder,
          Headers,
          ReadableStream,
          // 用即时调度替代 1500ms 轮询等待以高速实测完整 600 轮循环
          setTimeout: (fn) => {
            queueMicrotask(fn);
            return 1;
          },
          clearTimeout: () => {},
          window: { setInterval: () => 1, clearInterval: () => {} },
          defineProps: () => props,
          defineEmits: () => () => {},
          ...extras
        }
      )
    );
    return { panel, props, notices, scope };
  };

  // 1) 复现主场景：SSE 提前关闭 + 600 次 running -> 不误报已完成，保留 jobId，点击恢复轮询后 completed 加载成片
  let postCount = 0;
  let pollCount = 0;
  let phase = "exhaust";
  const fix = createPanel(async (url, opts = {}) => {
    if (url === "/v1/videos/jobs" && opts.method === "POST") {
      postCount += 1;
      return {
        ok: true,
        status: 202,
        headers: new Headers({ "content-type": "application/json" }),
        text: async () =>
          JSON.stringify({
            job_id: "vjob-long-600",
            status: "queued",
            status_url: "/v1/videos/jobs/vjob-long-600",
            events_url: "/v1/videos/jobs/vjob-long-600/events"
          })
      };
    }
    if (url === "/v1/videos/jobs/vjob-long-600/events") {
      // 模拟 SSE 提前正常闭合（未下发终态）
      const stream = new ReadableStream({
        start(ctrl) {
          ctrl.enqueue(new TextEncoder().encode(`data: ${JSON.stringify({ job_id: "vjob-long-600", status: "running", stage: "合成处理中", progress: 45 })}\n\n`));
          ctrl.close();
        }
      });
      return { ok: true, status: 200, headers: new Headers({ "content-type": "text/event-stream" }), body: stream };
    }
    if (url === "/v1/videos/jobs/vjob-long-600") {
      pollCount += 1;
      if (phase === "exhaust") {
        return {
          ok: true,
          status: 200,
          headers: new Headers({ "content-type": "application/json" }),
          json: async () => ({
            job_id: "vjob-long-600",
            status: "running",
            stage: "合成处理中",
            progress: 45
          })
        };
      }
      return {
        ok: true,
        status: 200,
        headers: new Headers({ "content-type": "application/json" }),
        json: async () => ({
          job_id: "vjob-long-600",
          status: "completed",
          progress: 100,
          video_url: "/v1/videos/files/resumed_clip.mp4"
        })
      };
    }
    throw new Error(`未预期请求：${url}`);
  });

  try {
    fix.panel.promptText.value = "海面航拍长镜头";
    await fix.panel.generateVideo();

    assert.equal(postCount, 1, "轮询耗尽后绝不可自动重发生成请求");
    assert.equal(pollCount, 600, "应完整执行 600 轮查询上限");
    assert.equal(fix.panel.loading.value, false);
    assert.equal(fix.panel.errorText.value, "", "轮询耗尽不是任务失败或已完成无视频，errorText 应为空");
    assert.doesNotMatch(fix.panel.pollExhaustedNotice.value, /已完成|已取消/);
    assert.match(fix.panel.pollExhaustedNotice.value, /本地轮询已达上限.*仍在处理中（未中断）/);
    assert.equal(fix.panel.activeJobId.value, "vjob-long-600", "必须保留当前异步任务 ID");
    assert.equal(fix.panel.recoverableJob.value?.jobId, "vjob-long-600");

    // 渲染模板核验恢复轮询条与按钮
    const html = await renderSfcWithSetup(
      "features/playground/VideoPanel.vue",
      {
        ...fix.panel,
        props: fix.props,
        formatBytes: formatUtil.formatBytes,
        buildReadableDownloadName: downloadNameMod.buildReadableDownloadName,
        shouldShowVideoRewriteDetails: videoCapsMod.shouldShowVideoRewriteDetails,
        videoRewriteModeTone: videoCapsMod.videoRewriteModeTone,
        formatVideoRewriteModeLabel: videoCapsMod.formatVideoRewriteModeLabel
      },
      fix.props,
      {
        ModelMark: passthroughComponent("ModelMark"),
        PreviewMark: passthroughComponent("PreviewMark"),
        StatusBadge: passthroughComponent("StatusBadge"),
        CopyButton: passthroughComponent("CopyButton"),
        ...iconProxy
      }
    );
    assert.match(html, /video-poll-exhausted-banner/);
    assert.match(html, /video-resume-poll-btn/);
    assert.match(html, /vjob-long-600/);

    // 恢复轮询后远端返回 completed：不重复提交 POST，正常加载成片并清理挂起态
    phase = "complete";
    await fix.panel.resumePendingVideoJob();
    assert.equal(postCount, 1, "恢复轮询不得重新提交 POST /v1/videos/jobs");
    assert.equal(fix.panel.videos.value.length, 1);
    assert.equal(fix.panel.videos.value[0].url, "/v1/videos/files/resumed_clip.mp4");
    assert.equal(fix.panel.recoverableJob.value, null);
    assert.equal(fix.panel.activeJobId.value, "");
  } finally {
    fix.scope.stop();
  }

  // 2) 真实 completed 但缺失产物 / failed / uncertain / cancelled 终态语义严格准确，不误留 recoverableJob
  for (const scenario of [
    { name: "completed_empty", snap: { job_id: "v-empty", status: "completed" }, expectErr: /已完成，但未返回有效的视频/, expectCancelNotice: false },
    { name: "failed_oom", snap: { job_id: "v-fail", status: "failed", error: "CUDA out of memory" }, expectErr: /CUDA out of memory/, expectCancelNotice: false },
    { name: "uncertain", snap: { job_id: "v-unc", status: "uncertain", message: "节点失联状态待核" }, expectErr: /节点失联状态待核/, expectCancelNotice: false },
    { name: "cancelled", snap: { job_id: "v-can", status: "cancelled" }, expectErr: null, expectCancelNotice: true }
  ]) {
    const f = createPanel(async (url) => {
      if (url === "/v1/videos/jobs") {
        return {
          ok: true,
          status: 200,
          headers: new Headers({ "content-type": "application/json" }),
          text: async () => JSON.stringify(scenario.snap)
        };
      }
      throw new Error(`未预期路径：${url}`);
    });
    try {
      f.panel.promptText.value = "终态验证";
      await f.panel.generateVideo();
      assert.equal(f.panel.recoverableJob.value, null, `${scenario.name} 终态不应残留 recoverableJob`);
      assert.equal(f.panel.activeJobId.value, "", `${scenario.name} 终态应清空 activeJobId`);
      if (scenario.expectErr) {
        assert.match(f.panel.errorText.value, scenario.expectErr, `${scenario.name} 错误文案不符`);
      } else {
        assert.equal(f.panel.errorText.value, "");
      }
      if (scenario.expectCancelNotice) {
        assert.ok(f.notices.some((n) => String(n[1]).includes("已取消")));
      }
    } finally {
      f.scope.stop();
    }
  }
});

// =========================================================================
// #111：WebM / Ogg / MP4 全 18 组响应形态保留真实 MIME、扩展名与原始字节，拦截伪装文档与未知容器
// =========================================================================

test("S97-#111：VideoPanel 与 errorGuidance 对 WebM/Ogg/MP4 全 18 组正常形态保留真实 MIME 与下载扩展名", async () => {
  // 1) errorGuidance 魔数与安全防线直测
  assert.equal(errorGuidanceMod.detectSafeVideoMimeFromBytes(SYNTHETIC_MP4_BYTES), "video/mp4");
  assert.equal(errorGuidanceMod.detectSafeVideoMimeFromBytes(SYNTHETIC_WEBM_BYTES), "video/webm");
  assert.equal(errorGuidanceMod.detectSafeVideoMimeFromBytes(SYNTHETIC_OGG_BYTES), "video/ogg");
  assert.equal(errorGuidanceMod.detectSafeVideoMimeFromBytes(SYNTHETIC_AVIF_BYTES), null, "AVIF 图像不可误判为 MP4");
  assert.equal(errorGuidanceMod.detectSafeVideoMimeFromBytes(new TextEncoder().encode("<html>bad</html>")), null);
  assert.equal(errorGuidanceMod.detectSafeVideoMimeFromBytes(Uint8Array.from([1, 2, 3, 4, 5, 6, 7, 8])), null);

  assert.throws(
    () => errorGuidanceMod.decodeBase64ToBlobUrl(toB64(new TextEncoder().encode("<svg></svg>")), "video/mp4", "video"),
    /不受支持的媒体类型/
  );

  // 2) 三容器 × 六种正常响应形态 = 18 组完整矩阵回归
  const containers = [
    { ext: "mp4", mime: "video/mp4", label: "MP4", bytes: SYNTHETIC_MP4_BYTES },
    { ext: "webm", mime: "video/webm", label: "WebM", bytes: SYNTHETIC_WEBM_BYTES },
    { ext: "ogg", mime: "video/ogg", label: "Ogg", bytes: SYNTHETIC_OGG_BYTES }
  ];

  const shapes = [
    "async_file_url",
    "sync_json_b64_with_mime",
    "sync_json_b64_without_mime",
    "sync_json_data_url",
    "sync_raw_octet_stream",
    "sync_raw_video_mime"
  ];

  for (const c of containers) {
    const b64 = toB64(c.bytes);
    for (const shape of shapes) {
      const capturedBlobs = [];
      const archived = [];
      const props = vue.reactive({ model: "Comfy-Org/Wan-2.2", apiKey: "sk-nexus-fake-111", prefillPrompt: null });
      const scope = vue.effectScope();
      try {
        const panel = scope.run(() =>
          loadSfcSetup(
            "features/playground/VideoPanel.vue",
            [
              "promptText", "videos", "errorText", "generateVideo", "loading", "elapsedSec",
              "activeJobId", "jobStatusText", "jobProgress", "recoverableJob", "pollExhaustedNotice",
              "errorGuide", "MAX_VIDEOS", "SAMPLE_PROMPTS", "videoCaps", "isMiniMaxH3", "minSteps",
              "hasOverride", "frameOptions", "frameGridHint", "fpsOptions", "resolutionOptions",
              "promptHasChinese", "languageBadge", "showEnglishPromptNotice", "videoGenerationMode",
              "formatFrameSourceTag", "firstFrameImage", "lastFrameImage", "activeDropSlot",
              "imageError", "frames", "fps", "steps", "resolution", "enhancePromptEnabled",
              "buildReadableDownloadName"
            ],
            {
              vue: { ...vue, onBeforeUnmount: () => {}, onDeactivated: () => {} },
              "./modelFetch": {
                modelFetch: async (url) => {
                  if (shape === "async_file_url") {
                    assert.equal(url, "/v1/videos/jobs");
                    return {
                      ok: true,
                      status: 200,
                      headers: new Headers({ "content-type": "application/json" }),
                      text: async () =>
                        JSON.stringify({
                          job_id: `job-${c.ext}`,
                          status: "completed",
                          video_url: `/v1/videos/files/clip_111.${c.ext}`,
                          data: [{ url: `/v1/videos/files/clip_111.${c.ext}`, mime_type: c.mime }]
                        })
                    };
                  }
                  // 其余 5 种均为同步路径（先 404 回退 /v1/videos/generations）
                  if (url === "/v1/videos/jobs") {
                    return { ok: false, status: 404, headers: new Headers(), text: async () => "Not Found" };
                  }
                  if (shape === "sync_json_b64_with_mime") {
                    return {
                      ok: true,
                      status: 200,
                      headers: new Headers({ "content-type": "application/json" }),
                      text: async () => JSON.stringify({ data: [{ b64_json: b64, mime_type: c.mime }] })
                    };
                  }
                  if (shape === "sync_json_b64_without_mime") {
                    return {
                      ok: true,
                      status: 200,
                      headers: new Headers({ "content-type": "application/json" }),
                      text: async () => JSON.stringify({ data: [{ b64_json: b64 }] })
                    };
                  }
                  if (shape === "sync_json_data_url") {
                    return {
                      ok: true,
                      status: 200,
                      headers: new Headers({ "content-type": "application/json" }),
                      text: async () => JSON.stringify({ data: [{ url: `data:${c.mime};base64,${b64}` }] })
                    };
                  }
                  if (shape === "sync_raw_octet_stream") {
                    return {
                      ok: true,
                      status: 200,
                      headers: new Headers({ "content-type": "application/octet-stream" }),
                      blob: async () => new Blob([c.bytes], { type: "application/octet-stream" })
                    };
                  }
                  return {
                    ok: true,
                    status: 200,
                    headers: new Headers({ "content-type": c.mime }),
                    blob: async () => new Blob([c.bytes], { type: c.mime })
                  };
                }
              },
              "@/shared/api/client": { resolveApiUrl: (p) => p },
              "@/shared/stores/uiStore": { useUiStore: () => ({ notify() {} }) },
              "@/shared/utils/format": formatUtil,
              "@/shared/utils/safeUrl": safeUrlUtil,
              "@/shared/utils/friendlyErrors": {
                translateHttpError: (_s, _p, r) => r || "err",
                translateNetworkError: (e) => (e instanceof Error ? e.message : String(e))
              },
              "./archiveResult": { archiveNodeId: () => "node-111" },
              "./downloadName": downloadNameMod,
              "./errorGuidance": errorGuidanceMod,
              "./videoCapabilities": videoCapsMod
            },
            {
              URL: {
                createObjectURL: (blob) => {
                  capturedBlobs.push(blob);
                  return `blob:111-${c.ext}-${shape}`;
                },
                revokeObjectURL: () => {}
              },
              Headers,
              window: { setInterval: () => 1, clearInterval: () => {} },
              defineProps: () => props,
              defineEmits: () => (ev, payload) => {
                if (ev === "archive") archived.push(payload);
              }
            }
          )
        );

        // 同时拦截全局 URL.createObjectURL 以捕获 errorGuidanceMod 内部创建的 Blob
        const origCreate = URL.createObjectURL;
        URL.createObjectURL = (blob) => {
          capturedBlobs.push(blob);
          return `blob:global-111-${c.ext}-${shape}`;
        };
        try {
          panel.promptText.value = "容器格式测试";
          await panel.generateVideo();
        } finally {
          URL.createObjectURL = origCreate;
        }

        assert.equal(panel.errorText.value, "", `${c.ext}/${shape} 不应报错：${panel.errorText.value}`);
        assert.equal(panel.videos.value.length, 1);
        const item = panel.videos.value[0];
        assert.equal(item.ext, c.ext, `${c.ext}/${shape} 扩展名应为 ${c.ext}`);
        assert.equal(item.mimeType, c.mime, `${c.ext}/${shape} MIME 应为 ${c.mime}`);
        assert.equal(item.formatLabel, c.label);

        if (shape === "async_file_url") {
          assert.equal(item.isBlob, false);
          assert.equal(item.url, `/v1/videos/files/clip_111.${c.ext}`);
        } else {
          assert.equal(item.isBlob, true);
          assert.ok(capturedBlobs.length >= 1, `${c.ext}/${shape} 应生成真实 Blob`);
          const blob = capturedBlobs[capturedBlobs.length - 1];
          assert.equal(blob.type, c.mime, `${c.ext}/${shape} Blob MIME 应为 ${c.mime}`);
          const actualBytes = new Uint8Array(await blob.arrayBuffer());
          assert.deepEqual(actualBytes, c.bytes, `${c.ext}/${shape} 原始字节应逐字节一致`);
        }

        if (c.ext !== "mp4") {
          assert.doesNotMatch(item.meta, /MP4/i, `${c.ext}/${shape} 元信息不得误标 MP4`);
          assert.doesNotMatch(archived[0]?.outputText || "", /MP4/i, `${c.ext}/${shape} 归档文案不得误标 MP4`);
        }

        // 模板渲染下载文件名与按钮文案验证
        const html = await renderSfcWithSetup(
          "features/playground/VideoPanel.vue",
          {
            ...panel,
            props,
            formatBytes: formatUtil.formatBytes,
            buildReadableDownloadName: downloadNameMod.buildReadableDownloadName,
            shouldShowVideoRewriteDetails: videoCapsMod.shouldShowVideoRewriteDetails,
            videoRewriteModeTone: videoCapsMod.videoRewriteModeTone,
            formatVideoRewriteModeLabel: videoCapsMod.formatVideoRewriteModeLabel
          },
          props,
          {
            ModelMark: passthroughComponent("ModelMark"),
            PreviewMark: passthroughComponent("PreviewMark"),
            StatusBadge: passthroughComponent("StatusBadge"),
            CopyButton: passthroughComponent("CopyButton"),
            ...iconProxy
          }
        );
        assert.match(html, new RegExp(`download="[^"]+\\.${c.ext}"`), `${c.ext}/${shape} 下载文件名必须以 .${c.ext} 结尾`);
        assert.match(html, new RegExp(`下载\\s*${c.label}`), `${c.ext}/${shape} 下载按钮应标注真实格式 ${c.label}`);
      } finally {
        scope.stop();
      }
    }
  }

  // 3) 反向安全验证：未知二进制流（application/octet-stream 非合法魔数）不得强标 MP4
  const badProps = vue.reactive({ model: "Comfy-Org/Wan-2.2", apiKey: "sk-nexus-fake-111", prefillPrompt: null });
  const badScope = vue.effectScope();
  try {
    const badPanel = badScope.run(() =>
      loadSfcSetup(
        "features/playground/VideoPanel.vue",
        ["promptText", "videos", "errorText", "generateVideo"],
        {
          vue: { ...vue, onBeforeUnmount: () => {}, onDeactivated: () => {} },
          "./modelFetch": {
            modelFetch: async (url) => {
              if (url === "/v1/videos/jobs") return { ok: false, status: 404, headers: new Headers(), text: async () => "" };
              return {
                ok: true,
                status: 200,
                headers: new Headers({ "content-type": "application/octet-stream" }),
                blob: async () => new Blob([Uint8Array.from([9, 8, 7, 6, 5, 4, 3, 2])], { type: "application/octet-stream" })
              };
            }
          },
          "@/shared/api/client": { resolveApiUrl: (p) => p },
          "@/shared/stores/uiStore": { useUiStore: () => ({ notify() {} }) },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/safeUrl": safeUrlUtil,
          "@/shared/utils/friendlyErrors": {
            translateHttpError: (_s, _p, r) => r || "err",
            translateNetworkError: (e) => (e instanceof Error ? e.message : String(e))
          },
          "./archiveResult": { archiveNodeId: () => undefined },
          "./downloadName": downloadNameMod,
          "./errorGuidance": errorGuidanceMod,
          "./videoCapabilities": videoCapsMod
        },
        {
          Headers,
          window: { setInterval: () => 1, clearInterval: () => {} },
          defineProps: () => badProps,
          defineEmits: () => () => {}
        }
      )
    );
    badPanel.promptText.value = "未知容器测试";
    await badPanel.generateVideo();
    assert.equal(badPanel.videos.value.length, 0);
    assert.match(badPanel.errorText.value, /无法识别.*容器格式/);
  } finally {
    badScope.stop();
  }
});

// =========================================================================
// #119：同步视频调用示例按 Content-Type 分支处理 JSON 与原始 MP4/WebM/Ogg 二进制，非 2xx 严格报错
// =========================================================================

test("S97-#119：接入指南 Python、调试器 Python/JS 与 cURL/PowerShell 同步视频示例均正确处理裸视频流与 JSON", async () => {
  // 1) 获取三个生成客户端（接入指南 Python urllib、调试器 Python httpx、调试器 JS fetch）及 cURL / PowerShell
  const drawerEx = gatewayExamplesMod.makeGatewayExample(
    "openai-video",
    "https://gateway.example.invalid/v1",
    "Wan-AI/Wan2.2-T2V-A14B",
    "YOUR_API_KEY"
  );
  const { modal, scope } = createTesterModalFixture({
    initialModality: "video",
    initialModel: "Wan-AI/Wan2.2-T2V-A14B"
  });
  let testerCurl = "";
  let testerPs = "";
  let testerPy = "";
  let testerJs = "";
  try {
    modal.language.value = "curl";
    testerCurl = modal.generatedCode.value;
    modal.language.value = "powershell";
    testerPs = modal.generatedCode.value;
    modal.language.value = "python";
    testerPy = modal.generatedCode.value;
    modal.language.value = "javascript";
    testerJs = modal.generatedCode.value;
  } finally {
    scope.stop();
  }

  // cURL 与 PowerShell 模板静态契约核查（双通道一致具备 Content-Type 分支与后缀映射）
  for (const [label, snippet] of [
    ["抽屉 cURL", drawerEx.curl],
    ["调试器 cURL", testerCurl]
  ]) {
    assert.match(snippet, /%\{content_type\}/, `${label} 必须检查响应 content_type`);
    assert.match(snippet, /video\/mp4\).*output\.mp4/, `${label} 应保存 video/mp4`);
    assert.match(snippet, /video\/webm\).*output\.webm/, `${label} 应保存 video/webm`);
    assert.match(snippet, /video\/ogg\).*output\.ogg/, `${label} 应保存 video/ogg`);
    assert.match(snippet, /--fail-with-body/, `${label} 非 2xx 必须失败`);
  }
  for (const [label, snippet] of [
    ["抽屉 PowerShell", drawerEx.powershell],
    ["调试器 PowerShell", testerPs]
  ]) {
    assert.match(snippet, /Invoke-WebRequest/, `${label} 应使用 Invoke-WebRequest 读取二进制与响应头`);
    assert.match(snippet, /video\/webm/, `${label} 应支持 video/webm`);
    assert.match(snippet, /video\/ogg/, `${label} 应支持 video/ogg`);
  }

  // 2) 实跑调试器生成的 JavaScript (fetch) 代码：JSON Base64 / JSON URL / 裸 MP4 / 裸 WebM / 裸 Ogg / HTTP 500
  const runTesterJs = async (fakeRes) => {
    const written = new Map();
    let stdout = "";
    const stripped = testerJs.replace(/^import\s+\{\s*writeFile\s*\}\s+from\s+"node:fs\/promises";\s*$/m, "");
    const fn = new Function(
      "fetch",
      "writeFile",
      "process",
      "Buffer",
      `return (async () => {\n${stripped}\n})();`
    );
    await fn(
      async () => fakeRes,
      async (file, data) => {
        written.set(file, Uint8Array.from(data));
      },
      { stdout: { write: (s) => { stdout += String(s); } } },
      Buffer
    );
    return { written, stdout };
  };

  // JS 裸 MP4
  const jsMp4 = await runTesterJs({
    ok: true,
    status: 200,
    headers: new Headers({ "content-type": "video/mp4" }),
    arrayBuffer: async () => SYNTHETIC_MP4_BYTES.buffer.slice(SYNTHETIC_MP4_BYTES.byteOffset, SYNTHETIC_MP4_BYTES.byteOffset + SYNTHETIC_MP4_BYTES.byteLength)
  });
  assert.deepEqual(jsMp4.written.get("output.mp4"), SYNTHETIC_MP4_BYTES);

  // JS 裸 WebM（保留 video/webm 与 .webm 后缀）
  const jsWebm = await runTesterJs({
    ok: true,
    status: 200,
    headers: new Headers({ "content-type": "video/webm" }),
    arrayBuffer: async () => SYNTHETIC_WEBM_BYTES.buffer.slice(SYNTHETIC_WEBM_BYTES.byteOffset, SYNTHETIC_WEBM_BYTES.byteOffset + SYNTHETIC_WEBM_BYTES.byteLength)
  });
  assert.deepEqual(jsWebm.written.get("output.webm"), SYNTHETIC_WEBM_BYTES);
  assert.match(jsWebm.stdout, /video\/webm/);

  // JS 裸 Ogg
  const jsOgg = await runTesterJs({
    ok: true,
    status: 200,
    headers: new Headers({ "content-type": "video/ogg" }),
    arrayBuffer: async () => SYNTHETIC_OGG_BYTES.buffer.slice(SYNTHETIC_OGG_BYTES.byteOffset, SYNTHETIC_OGG_BYTES.byteOffset + SYNTHETIC_OGG_BYTES.byteLength)
  });
  assert.deepEqual(jsOgg.written.get("output.ogg"), SYNTHETIC_OGG_BYTES);

  // JS JSON Base64 (WebM)
  const jsJsonB64 = await runTesterJs({
    ok: true,
    status: 200,
    headers: new Headers({ "content-type": "application/json" }),
    json: async () => ({ data: [{ b64_json: toB64(SYNTHETIC_WEBM_BYTES), mime_type: "video/webm" }] })
  });
  assert.deepEqual(jsJsonB64.written.get("output.webm"), SYNTHETIC_WEBM_BYTES);

  // JS JSON URL
  const jsJsonUrl = await runTesterJs({
    ok: true,
    status: 200,
    headers: new Headers({ "content-type": "application/json" }),
    json: async () => ({ data: [{ url: "https://gateway.example.invalid/v1/videos/files/demo.mp4" }] })
  });
  assert.equal(jsJsonUrl.written.size, 0);
  assert.match(jsJsonUrl.stdout, /demo\.mp4/);

  // JS 非 2xx 严格报错，不落盘错误 JSON
  await assert.rejects(
    () =>
      runTesterJs({
        ok: false,
        status: 500,
        headers: new Headers({ "content-type": "application/json" }),
        json: async () => ({ error: "boom" })
      }),
    /请求失败：500/
  );

  // 3) 若本机具备 Python，真实执行「接入指南 urllib」与「调试器 httpx」两份生成代码
  const pyBin = resolvePythonBin();
  assert.ok(pyBin, "测试环境应具备 Python 解释器以实跑生成的 Python 视频示例");

  const runPyInTempDir = (harnessCode) => {
    const dir = mkdtempSync(join(tmpdir(), "s97-119-"));
    try {
      const out = execFileSync(pyBin, ["-c", harnessCode], {
        cwd: dir,
        encoding: "utf8",
        stdio: ["pipe", "pipe", "pipe"]
      });
      return {
        stdout: out,
        mp4: existsSync(join(dir, "output.mp4")) ? new Uint8Array(readFileSync(join(dir, "output.mp4"))) : null,
        webm: existsSync(join(dir, "output.webm")) ? new Uint8Array(readFileSync(join(dir, "output.webm"))) : null,
        ogg: existsSync(join(dir, "output.ogg")) ? new Uint8Array(readFileSync(join(dir, "output.ogg"))) : null
      };
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  };

  // 3a) 接入指南 Python (urllib)：JSON b64 / JSON url / 裸 MP4 / 裸 WebM / 裸 Ogg / HTTP 500
  const urllibDriver = (status, ctype, rawBytesB64) => `
import base64, sys, types, urllib.request, urllib.error

class _FakeResp:
    def __init__(self):
        self.status = ${status}
        self.headers = {"Content-Type": ${JSON.stringify(ctype)}}
        self._data = base64.b64decode(${JSON.stringify(rawBytesB64)})
    def read(self):
        return self._data
    def __enter__(self):
        return self
    def __exit__(self, *a):
        return False

def _fake_urlopen(req, timeout=600):
    if ${status} >= 400:
        raise urllib.error.HTTPError(req.full_url, ${status}, "Server Error", {}, None)
    return _FakeResp()

urllib.request.urlopen = _fake_urlopen
code = ${JSON.stringify(drawerEx.python)}
exec(compile(code, "<drawer-urllib>", "exec"), {})
`;

  const uMp4 = runPyInTempDir(urllibDriver(200, "video/mp4", toB64(SYNTHETIC_MP4_BYTES)));
  assert.deepEqual(uMp4.mp4, SYNTHETIC_MP4_BYTES);

  const uWebm = runPyInTempDir(urllibDriver(200, "video/webm", toB64(SYNTHETIC_WEBM_BYTES)));
  assert.deepEqual(uWebm.webm, SYNTHETIC_WEBM_BYTES);
  assert.equal(uWebm.mp4, null);
  assert.match(uWebm.stdout, /video\/webm/);

  const uOgg = runPyInTempDir(urllibDriver(200, "video/ogg", toB64(SYNTHETIC_OGG_BYTES)));
  assert.deepEqual(uOgg.ogg, SYNTHETIC_OGG_BYTES);

  const uJsonB64 = runPyInTempDir(
    urllibDriver(200, "application/json", toB64(new TextEncoder().encode(JSON.stringify({ data: [{ b64_json: toB64(SYNTHETIC_MP4_BYTES) }] }))))
  );
  assert.deepEqual(uJsonB64.mp4, SYNTHETIC_MP4_BYTES);

  const uJsonUrl = runPyInTempDir(
    urllibDriver(200, "application/json", toB64(new TextEncoder().encode(JSON.stringify({ data: [{ url: "https://gateway.example.invalid/v1/videos/files/u.mp4" }] }))))
  );
  assert.equal(uJsonUrl.mp4, null);
  assert.match(uJsonUrl.stdout, /files\/u\.mp4/);

  assert.throws(() => runPyInTempDir(urllibDriver(502, "application/json", toB64(new TextEncoder().encode('{"error":"upstream"}')))));

  // 3b) 调试器 Python (httpx)：用假 httpx 模块执行原始生成代码
  const httpxDriver = (status, ctype, rawBytesB64) => `
import base64, json, sys, types

class _FakeHttpxResp:
    def __init__(self):
        self.status_code = ${status}
        self.headers = {"content-type": ${JSON.stringify(ctype)}}
        self.content = base64.b64decode(${JSON.stringify(rawBytesB64)})
    def raise_for_status(self):
        if self.status_code >= 400:
            raise RuntimeError(f"HTTP {self.status_code}")
    def json(self):
        return json.loads(self.content.decode("utf-8"))

fake_httpx = types.ModuleType("httpx")
fake_httpx.post = lambda *a, **kw: _FakeHttpxResp()
sys.modules["httpx"] = fake_httpx
code = ${JSON.stringify(testerPy)}
exec(compile(code, "<tester-httpx>", "exec"), {})
`;

  const hMp4 = runPyInTempDir(httpxDriver(200, "video/mp4", toB64(SYNTHETIC_MP4_BYTES)));
  assert.deepEqual(hMp4.mp4, SYNTHETIC_MP4_BYTES);

  const hWebm = runPyInTempDir(httpxDriver(200, "video/webm", toB64(SYNTHETIC_WEBM_BYTES)));
  assert.deepEqual(hWebm.webm, SYNTHETIC_WEBM_BYTES);
  assert.match(hWebm.stdout, /video\/webm/);

  const hOgg = runPyInTempDir(httpxDriver(200, "video/ogg", toB64(SYNTHETIC_OGG_BYTES)));
  assert.deepEqual(hOgg.ogg, SYNTHETIC_OGG_BYTES);

  const hJsonUrl = runPyInTempDir(
    httpxDriver(200, "application/json", toB64(new TextEncoder().encode(JSON.stringify({ data: [{ url: "https://gateway.example.invalid/v1/videos/files/h.mp4" }] }))))
  );
  assert.equal(hJsonUrl.mp4, null);
  assert.match(hJsonUrl.stdout, /files\/h\.mp4/);

  assert.throws(() => runPyInTempDir(httpxDriver(500, "application/json", toB64(new TextEncoder().encode('{"error":"bad"}')))));

  // 4) ClientConnectDrawer 对 openai-video 必须使用新版防崩溃模板，不受后端旧 JSON-only python_example 覆盖
  const drawerProps = vue.reactive({
    deployment: {
      id: "dep-vid-119",
      model_name: "Wan-AI/Wan2.2-T2V-A14B",
      status: "running",
      gateway_access: {
        protocol: "openai-video",
        base_url: "https://gateway.example.invalid/v1",
        api_key: "sk-nexus-fake-vid-119",
        python_example: 'print(json.loads(data)["data"][0])'
      }
    },
    defaultBaseUrl: "https://gateway.example.invalid/v1"
  });
  const drawerScope = vue.effectScope();
  try {
    const drawer = drawerScope.run(() =>
      loadSfcSetup(
        "features/deployments/ClientConnectDrawer.vue",
        ["examples"],
        {
          vue,
          "@/shared/stores/uiStore": { useUiStore: () => vue.reactive({ privacyMask: false }) },
          "@/shared/utils/format": formatUtil,
          "./gatewayExamples": gatewayExamplesMod,
          "../playground/audioCapabilities": audioCapsMod
        },
        { defineProps: () => drawerProps, defineEmits: () => () => {} }
      )
    );
    assert.match(drawer.examples.value.python, /content_type/);
    assert.match(drawer.examples.value.python, /video\/webm/);
  } finally {
    drawerScope.stop();
  }
});
