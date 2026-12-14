import test from "node:test";
import assert from "node:assert/strict";
import { ref } from "vue";
import * as format from "../src/shared/utils/format.ts";
import { execute, source, section } from "./r33-setup.js";

test("P1-48 活跃节点不重复扣留痕", () => {
  const props = { stats: { total_nodes: 2 }, stoppedRetainedCount: 3 };
  const { metrics } = section("PoolOverview.vue", "const metrics", "const usage", { props, Cpu: 1, MemoryStick: 1, Flame: 1 }, "metrics");
  assert.match(metrics.value[0].note, /在池活跃 2 台.*另保留 3 台/);
});

test("P1-49 已停机的删号判定等待账号列表并兼容真实响应", () => {
  const props = { accounts: [], accountsReady: false };
  const { isStoppedAccountMissing: missing } = section("PoolNodesSection.vue", "function isVerifiedStoppedCloud", "function isAttentionNode", { props }, "isStoppedAccountMissing");
  const node = { source_type: "colab", status: "stopped", verified_stopped: true, account_id: "x", account_missing: false };
  assert.equal(missing(node), false);
  props.accountsReady = true;
  assert.equal(missing(node), true);
  props.accounts.push({id:"x"});
  assert.equal(missing(node), false);
});

test("P1-50 会话切换后中止在途响应和时间回调", async () => {
  for (const switchAt of ["headers", "body"]) {
    let token = "first", times = 0;
    const client = execute(source("client.ts"), {
      require: () => ({ safeLocal: { getItem: () => token } }),
      fetch: async () => {
        if (switchAt === "headers") token = "second";
        return { ok: true, headers: new Headers({Date: new Date().toUTCString()}), text: async () => { token = "second"; return "{}"; } };
      }
    }, "apiFetch");
    await assert.rejects(client.apiFetch("/local", { method: "POST", onServerDate: () => times++ }), { name: "AbortError" });
    assert.equal(times, 0);
  }
});

test("P1-51 恢复授权时直接启动过期和轮询侦听", () => {
  const immediate = [];
  const watch = (_, cb, options) => immediate.push(options?.immediate);
  section("OAuthPkceModal.vue", "watch(() => step.value", "watch(proxyChoice", { watch }, "");
  section("CLIAccountModal.vue", "watch([() => props.open", "onMounted(", { watch }, "");
  assert.deepEqual(immediate, [true, true]);
});

test("P1-52 切换会话关闭抽屉及工具窗", () => {
  let changed, closed = 0;
  const ui = { mobileNavOpen: true, closeAllUtilityModals: () => closed++ };
  section("App.vue", "function redirectToLogin", "watch(", {
    ui, onScopeDispose() {}, onStoredSessionChange: cb => changed = cb, clearSessionDrafts() {}, reconnect() {}, queryClient:{ clear() {} }
  }, "");
  changed(true);
  assert.equal(ui.mobileNavOpen, false);
  assert.equal(closed, 1);
  assert.match(source("MobileNavigationDrawer.vue"), /immediate: true/);
});

test("P1-53 隐私短名遇端口隐藏且不误伤诊断词", () => {
  const raw = "A5:8000 CUDA 12.1 10/31 1%";
  const host = { account_alias: "A5", name: "1", ssh_user:"A" };
  assert.equal(format.maskDeploymentText(raw, true, host), "***:8000 CUDA 12.1 10/31 1%");
  const hidden = format.maskPrivacyText(raw, true, Object.values(host).map(value => ({ value })));
  assert.doesNotMatch(hidden, /A5/);
  assert.match(hidden, /CUDA 12\.1 10\/31 1%/);
});

test("F01 重授权忽略其他账号的草稿", () => {
  const alias = ref("");
  let reads = 0;
  const { restore } = section("CLIAccountModal.vue", "function restore(", "async function resumeActiveLink", {
    alias, props:{ reauthorizeAccount:{alias:"目标"} }, safeLocal:{getItem:()=>{reads++;return null}}, draftKey:"x",
    environment:ref(), setMessage(){}, authCode:ref(), showTerminalFallback:ref(), window:{ clearTimeout(){} }, expiryTimer:0,
    statusError:ref(), webLogin:ref(), stopWaiting(){}, loginUrl:ref(), authUrl:ref()
  }, "restore");
  restore();
  assert.equal(alias.value, "目标");
  assert.equal(reads, 0);
});

test("F02 指纹慢响应不能覆盖新节点", async () => {
  const queue = [], props = {node:{id:"a"}}, pinData = ref();
  const { loadHostPin, pinData: shown } = section("PoolNodeEditor.vue", "const pinData", "async function confirmResetPin", {
    props, isSsh: ref(true), apiFetch: (_, options) => new Promise(resolve => queue.push({resolve,options})),
    onBeforeUnmount(){}, onMounted(){}, watch(){}, syncFromNode(){}, pinData
  }, "loadHostPin,pinData");
  const old = loadHostPin();
  props.node = {id:"b"};
  const latest = loadHostPin();
  queue[1].resolve({host:"b"});
  await latest;
  queue[0].resolve({host:"a"});
  await old;
  assert.equal(shown.value.host, "b");
  assert.equal(queue[0].options?.signal.aborted, true);
});

test("F03 总览无主云卡不显示为正常运行", () => {
  const { nodeStatusMeta } = section("DashboardPage.vue", "function nodeStatusMeta", "function deployOnNode", {}, "nodeStatusMeta");
  assert.equal(nodeStatusMeta({status:"running",source_type:"colab",account_missing:true}).label, "账号已删除");
});

test("F04 字号弹层消费退出键", () => {
  let stopped = false;
  const open = ref(true);
  const { handleKeydown } = section("FontScaleControl.vue","function handleKeydown", "onMounted(", {open,overlayId:Symbol(),isTopOverlay:()=>true}, "handleKeydown");
  handleKeydown({ key:"Escape", preventDefault(){}, stopPropagation(){stopped=true}, stopImmediatePropagation(){stopped=true} });
  assert.equal(open.value, false);
  assert.equal(stopped, true);
});

test("F05 清空草稿同时重置节点编号", () => {
  const label = id => format.formatNodeLabel({id,gpu_type:"G4"},true);
  const original = label("a");
  const { clearSessionDrafts } = execute(source("sessionDrafts.ts"), {
    require: () => ({...format, clearNodeSnapshots(){}, clearPendingOAuth(){}, useDraftStore:()=>({clearAllDrafts(){}}),
      safeSession:{removeItem(){}}, safeLocal:{removeItem(){}}})
  }, "clearSessionDrafts");
  clearSessionDrafts();
  assert.equal(label("b"), original);
});

test("S04 代理、网关及账本的隐私遮罩覆盖导出复制与标题", () => {
  assert.match(source("ProxySettingsPanel.vue"), /privacyMask/);
  assert.doesNotMatch(source("GatewayRequestsTab.vue"), /:title="row.error_message"|[r.]+error_message \|\| "正常"/);
  assert.doesNotMatch(source("LedgerRecordsTable.vue"), /:title="row.note"|row.note \|\| "/);
});

test("P1-25 网页托管的 CLI 账号走网页定向授权", () => {
  let target;
  const { handleReauthorize } = section("AccountsPage.vue","function handleReauthorize","watch(cliAccountOpen", {
    openCLIModal(){}, openOAuth: acc => target = acc
  },"handleReauthorize");
  const acc = {cli_managed:true, cli_web_oauth:true};
  handleReauthorize(acc);
  assert.equal(target,acc);
});
