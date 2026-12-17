// 第 54 轮 S53-P2-71 回归测试：关闭固定密钥乐观拆分 key_version 为空时禁用重签与改绑，严禁漏传 expected_key_version
import test from "node:test";
import assert from "node:assert/strict";
import * as vue from "vue";
import * as formatUtil from "../src/shared/utils/format.ts";
import * as vramEstimate from "../src/features/recipes/vramEstimate.ts";
import * as deployProgress from "../src/features/recipes/deployProgress.ts";
import * as deploymentKeySync from "../src/features/deployments/deploymentKeySync.ts";
import { loadSfcSetup, makeFakeMutation, passthroughComponent, renderSfcWithSetup } from "./s54-setup.js";

test("S54 S53-P2-71：关闭固定密钥拆分后其他卡 key_version 为空，卡片禁用改绑与重签且页面拒绝无版本提交", async () => {
  const source = {
    id: "dep-1",
    mode: "live",
    model_name: "demo/M",
    recipe_name: "演示模型",
    status: "running",
    created_at: "2026-12-16T10:00:00Z",
    fixed_model_key: false,
    node_id: "node-1",
    node_name: "A100卡1",
    tuning_protocol: "openai-chat",
    gateway_access: {
      protocol: "openai-chat",
      base_url: "https://example.invalid/v1",
      api_key: "sk-new-1",
      api_key_id: "k1",
      api_key_prefix: "sk-new",
      key_version: "v2"
    }
  };
  const peerBefore = {
    ...source,
    id: "dep-2",
    node_id: "node-2",
    node_name: "A100卡2",
    fixed_model_key: true,
    gateway_access: { ...source.gateway_access, key_version: "v1" }
  };
  const peerSplit = deploymentKeySync.updateDeploymentKey(peerBefore, source, true);
  assert.equal(peerSplit.gateway_access?.key_version, undefined);
  assert.equal(typeof deploymentKeySync.isDeploymentKeyPending, "function", "deploymentKeySync 必须导出 isDeploymentKeyPending");
  assert.equal(deploymentKeySync.isDeploymentKeyPending(peerSplit), true, "乐观拆分后 key_version 为空必须识别为未同步版本");
  assert.equal(deploymentKeySync.isDeploymentKeyPending(source), false);

  const scope = vue.effectScope();
  try {
    const ui = vue.reactive({ privacyMask: false, notify() {} });
    const cardProps = vue.reactive({
      deployment: peerSplit,
      active: true,
      hostNode: null,
      accountPoints: undefined,
      accountNowMs: Date.now(),
      telemetry: { vramUsedGb: 8, vramTotalGb: 80, vramPercent: 10, gpuUtilPercent: 5, temperatureC: 40, live: true, sourceLabel: "实时" },
      paramBadges: [],
      defaultBaseUrl: "https://example.invalid/v1",
      rotating: false,
      heartbeating: false,
      togglingKeepAlive: false,
      freshKey: undefined
    });
    const fixedSwitchProps = [];
    const drawerProps = [];
    const fakeWin = { setInterval: () => 1, clearInterval() {}, setTimeout: () => 1, clearTimeout() {} };
    const cardSetup = scope.run(() =>
      loadSfcSetup(
        "features/deployments/DeploymentCard.vue",
        [
          "ui", "logsOpen", "guideOpen", "bundleCopied", "resolvedApiKey", "keyUnavailable",
          "isReadyNow", "waitingForProbe", "isStarting", "canViewProgress", "startupElapsedSeconds",
          "persistedReadySeconds", "modalityMeta", "displayText", "startupProgress", "adaptedStage",
          "modelIcons", "logLines", "logsPlainText", "diagnosis", "hostIsSsh", "hostSshEndpoint",
          "hostAccountMissing", "hostStoppedAccountMissing", "showKeepAliveBar", "keepAliveMinutes",
          "KEEP_ALIVE_PRESETS", "toggleLogs", "logLineClass", "handleDiagnosisAction", "copyBundleSafely",
          "scrollLogsToBottom", "nodeSourceBadgeClass", "nodeSourceShortLabel", "formatTimerClock",
          "formatHumanDuration"
        ],
        {
          vue: { ...vue, onBeforeUnmount: () => {} },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil,
          "../playground/audioCapabilities": { deploymentAudioProtocol: () => "openai-chat" },
          "../recipes/vramEstimate": vramEstimate,
          "../recipes/deployDiagnostics": { classifyLogLineTone: () => "", diagnoseDeploymentLogs: () => null },
          "../recipes/nodeSource": { formatSshEndpoint: () => "", isSshNode: () => false, nodeSourceBadgeClass: () => "", nodeSourceShortLabel: () => "云端卡" },
          "../recipes/deployProgress": deployProgress
        },
        { window: fakeWin, defineProps: () => cardProps, defineEmits: () => () => {} }
      )
    );
    cardSetup.guideOpen.value = true;
    const html = await renderSfcWithSetup(
      "features/deployments/DeploymentCard.vue",
      { ...cardSetup, ...cardProps, ...formatUtil, emit: () => {} },
      cardProps,
      {
        FixedKeySwitch: vue.defineComponent({
          props: ["checked", "disabled", "title"],
          setup(p) {
            fixedSwitchProps.push({ checked: p.checked, disabled: p.disabled, title: p.title });
            return () => vue.h("button", { "data-fixed-switch": String(p.disabled), disabled: p.disabled });
          }
        }),
        ClientConnectDrawer: vue.defineComponent({
          props: ["canRotateKey"],
          setup(p) {
            drawerProps.push({ canRotateKey: p.canRotateKey });
            return () => vue.h("div", { "data-drawer-rotate": String(p.canRotateKey) });
          }
        }),
        CopyButton: passthroughComponent("CopyButton"),
        StatusBadge: passthroughComponent("StatusBadge"),
        GpuTelemetryBar: passthroughComponent("GpuTelemetryBar"),
        ModelSpeedReadout: passthroughComponent("ModelSpeedReadout"),
        NodeAccountPoints: passthroughComponent("NodeAccountPoints"),
        NodeExpiryCountdown: passthroughComponent("NodeExpiryCountdown"),
        DeploymentStartupProgress: passthroughComponent("DeploymentStartupProgress")
      }
    );
    assert.equal(fixedSwitchProps[0]?.disabled, true, "乐观拆分 key_version 为空时固定密钥开关必须禁用");
    assert.equal(drawerProps[0]?.canRotateKey, false, "乐观拆分 key_version 为空时 ClientConnectDrawer 必须禁止重签");
    assert.match(html, /<button[^>]*disabled[^>]*>[\s\S]*?重签/, "乐观拆分 key_version 为空时卡片上的「重签」按钮必须禁用");

    // 2. 验证 DeploymentsPage 拦截无版本乐观拆分态改绑/重签
    const notices = [];
    const fakeDoc = { hidden: true, addEventListener() {}, removeEventListener() {}, querySelector: () => null };
    const pageSetup = scope.run(() =>
      loadSfcSetup(
        "features/deployments/DeploymentsPage.vue",
        ["keyActionPath", "keyTarget", "requestRotateKey", "requestFixedKey", "rotateTarget", "fixedTarget"],
        {
          vue: { ...vue, onMounted: () => {}, onBeforeUnmount: () => {} },
          "vue-router": { useRouter: () => ({ push() {} }) },
          "@tanstack/vue-query": {
            useQuery: () => ({ data: vue.ref({ items: [peerSplit] }), isLoading: vue.ref(false), isError: vue.ref(false), isFetching: vue.ref(false), dataUpdatedAt: vue.ref(Date.now()), refetch: async () => ({}) }),
            useMutation: makeFakeMutation(),
            useQueryClient: () => ({ invalidateQueries() {}, cancelQueries: async () => {}, removeQueries() {}, setQueriesData() {} })
          },
          "@/shared/lazyModule": { lazyModule: (_n, fn) => fn },
          "@/shared/api/deploymentList": { deploymentListQuery: () => ({ queryKey: ["recipe-deployments"], queryFn: async () => ({ items: [] }) }) },
          "@/shared/api/client": { ApiError: Error, apiFetch: async () => ({}), resolveApiUrl: (u) => u },
          "@/shared/stores/uiStore": { useUiStore: () => vue.reactive({ privacyMask: false, notify(t, m) { notices.push({ t, m }); } }) },
          "@/shared/stores/draftStore": { useDraftStore: () => ({}) },
          "@/shared/utils/format": formatUtil,
          "@/features/accounts/remoteNode": { isDiscoveredCloud: () => false, remoteNodeSummary: () => null },
          "../playground/audioCapabilities": { deploymentAudioProtocol: () => "", playgroundModality: () => "chat", toCompatibleDraftModality: () => "chat" },
          "./deploymentHelpers": { buildParamBadges: () => [], resolveCardTelemetry: () => ({}) },
          "./deploymentKeySync": deploymentKeySync,
          "../recipes/nodeSource": { isExclusivelyLocked: () => false, isSshNode: () => false },
          "../accounts/poolQueries": {
            useAccountSummary: () => ({ data: vue.ref({ items: [], mode: "live" }), isSuccess: vue.ref(true) }),
            usePoolNodes: () => ({ data: vue.ref({ items: [] }) })
          },
          "../accounts/useNodeAccountPoints": { useNodeAccountPoints: () => ({ nowMs: vue.ref(Date.now()), nodePoints: () => undefined }) }
        },
        { window: { ...fakeWin, addEventListener() {}, removeEventListener() {} }, document: fakeDoc }
      )
    );
    pageSetup.requestRotateKey(peerSplit);
    assert.equal(pageSetup.rotateTarget.value, null, "乐观拆分期间点击重签不得打开确认弹窗");
    pageSetup.requestFixedKey(peerSplit);
    assert.equal(pageSetup.fixedTarget.value, null, "乐观拆分期间点击改绑不得打开确认弹窗");
    assert.throws(
      () => pageSetup.keyActionPath(pageSetup.keyTarget(peerSplit), "rotate-key"),
      /版本|刷新/,
      "乐观拆分态缺少 key_version 时 keyActionPath 必须拒绝构造绕过版本冲突保护的请求地址"
    );
    assert.match(
      pageSetup.keyActionPath(pageSetup.keyTarget(source), "rotate-key"),
      /expected_key_version=v2/,
      "具备 key_version 时必须携带 expected_key_version"
    );
  } finally {
    scope.stop();
  }
});
