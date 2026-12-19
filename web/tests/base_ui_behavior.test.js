import test from "node:test";
import { readFileSync } from "node:fs";
import { runInNewContext } from "node:vm";
import assert from "node:assert/strict";
import ts from "typescript";
import * as vue from "vue";
import { resetNodeLabels, formatDeploymentNode, formatNodeLabel, maskAccountAlias, maskDeploymentText } from "../src/shared/utils/format.ts";

test("部署日志遮盖独立短别名，同时保留引擎名、阶段计数和小数", () => {
  const message = "账号 A 主机 1 CUDA out of memory，分片 10/31，12.1 GB，1%";
  const host = { account_alias: "A", name: "1" };
  const safe = maskDeploymentText(message, true, host);
  assert.match(safe, /CUDA out of memory，分片 10\/31，12\.1 GB，1%/);
  assert.doesNotMatch(safe, /账号 A|主机 1/);
  assert.equal(maskDeploymentText(message, false, host), message);
});

test("显卡编号不随名称和顺序变动，异模式或缺失的节点不会复用其他卡的型号", () => {
  const card = { id: "same", name: "演练卡", mode: "simulation", gpu_type: "L4" };
  const dep = { node_id: card.id, node_name: "旧卡名", mode: card.mode };
  const label = formatNodeLabel(card, true);
  assert.equal(formatDeploymentNode(dep, card, true), label);
  assert.notEqual(formatNodeLabel({ ...card, mode: "live" }, true), label);
  assert.equal(formatNodeLabel({ ...card, name: "改名" }, true), label);
  assert.equal(formatDeploymentNode(dep, card, false), dep.node_name);
  assert.doesNotMatch(formatDeploymentNode(dep, { ...card, mode: "live" }, true), /L4|演练卡|旧卡名/);
  assert.doesNotMatch(formatDeploymentNode(dep, undefined, true), /L4|演练卡|旧卡名/);
});

// 在独立上下文加载真实组合函数，窗口、请求和路由替身均不接触系统或真实账号。
function isolated(source, imports = {}, globals = {}) {
  const exports = {};
  const text = readFileSync(new URL("../src/" + source,import.meta.url), "utf8");
  const { outputText } = ts.transpileModule(text, { compilerOptions: {
    target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.CommonJS
  } });
  runInNewContext(outputText, { ...globals, exports, require(name) {
    if (name === "vue") return { ...vue, onBeforeUnmount() {} };
    if (!Object.hasOwn(imports,name)) throw new Error("测试未提供依赖 " + name);
    return imports[name];
  }});
  return exports;
}

test("真实表单只回填有效的最低显存，保留显卡档位", () => {
  for (const value of [48, 40.5, NaN, -2, null, undefined, Infinity]) {
    const pending = { minVramGb: value, gpuTiers: ["A100-80GB"] };
    const { useRacerDraft } = isolated("features/racer/useRacerDraft.ts", {
      "vue-router": {useRoute: () => ({query:{}}),useRouter: () => ({})},
      "@/shared/stores/draftStore": {useDraftStore: () => ({racerDraft:pending,consumeRacerDraft:()=>pending})},
      "@/shared/utils/safeStorage": { safeLocal: { getItem: () => null, setItem: () => true, removeItem() {} } }
    });
    const scope = vue.effectScope();
    try {
      const { form, draftSourceBanner } = scope.run(() => useRacerDraft(vue.ref(false)));
      const expected = Number.isFinite(value) && value > 0 ? value : 0;
      assert.equal(form.minVramGB, expected);
      assert.equal(form.gpuPriority[0], "A100-80GB");
      assert.equal(draftSourceBanner.value.includes("最低显存"), !!expected);
    } finally { scope.stop(); }
  }
});

test("网络恢复不自动连接闲置、401 或已关闭的事件流", async () => {
  const win = new EventTarget();
  let calls = 0;
  class ApiError extends Error { status = 401; }
  const { useEventStream } = isolated("shared/api/useEventStream.ts", {
    "./client": { ApiError, apiFetch: async () => { calls++; throw new ApiError(); } }
  }, { window: win });
  const stream = useEventStream({url:"/fixture"});
  const networkChanged = () => {
    win.dispatchEvent(new Event("offline"));
    win.dispatchEvent(new Event("online"));
  };
  networkChanged();
  assert.equal(calls,0);
  await stream.connect();
  assert.equal(stream.status.value,"error");
  networkChanged();
  assert.equal(calls,1);
  stream.disconnect();
  networkChanged();
  assert.equal(calls,1);
});

test("存储禁用时授权只在内存保持，过期或跨登录不恢复，登出清理", () => {
  const win = new EventTarget();
  for (const name of ["localStorage","sessionStorage"]) Object.defineProperty(win,name,{get(){
    throw new DOMException("禁用", "SecurityError");
  }});
  const storage = isolated("shared/utils/safeStorage.ts",{}, {window:win});
  const pending = isolated("shared/utils/pendingOAuth.ts", {"./safeStorage": storage}, {window:win, crypto, Event});
  const key = "nexus_v2_pending_cli_environment";
  const marker = pending.currentLoginMarker();
  assert.equal(marker,pending.currentLoginMarker());
  const envId = "cli-" + "a".repeat(32);
  const serviceCmd = `cd /opt/colab-nexus-v2 && sudo -u colab-nexus-svc env COLAB_NEXUS_DATA_DIR=/var/lib/colab-nexus-v2 COLAB_NEXUS_CLI_BIN=/opt/colab-nexus-v2/cli/bin/colab HOME=/var/lib/colab-nexus-v2 ./colab-nexus cli-login --environment ${envId}`;
  const put = (login, time) => storage.safeLocal.setItem(key,JSON.stringify({
    login, expires_at:new Date(time).toISOString(), commandStyle:"service", terminal_command: serviceCmd, alias:"测试", environment_id: envId
  }));
  put("其他",Date.now()+60000);
  assert.equal(pending.hasPendingCLI(),false);
  put(marker,Date.now()-2000);
  assert.equal(pending.hasPendingCLI(),false);
  put(marker,Date.now()+60000);
  assert.equal(pending.hasPendingCLI(),true);
  let drafts=0, snapshots=0;
  const { clearSessionDrafts } = isolated("shared/utils/sessionDrafts.ts", {
    "@/features/accounts/remoteNode": {clearNodeSnapshots:()=>snapshots++},
    "@/shared/stores/draftStore": {useDraftStore:()=>({clearAllDrafts:()=>drafts++})},
    "./format": { resetNodeLabels }, "./pendingOAuth": pending, "./safeStorage":storage
  });
  const sessionKey="nexus_v2_playground_session_api_key";
  storage.safeSession.setItem(sessionKey,"仅测试");
  clearSessionDrafts();
  assert.equal(storage.safeSession.getItem(sessionKey),null);
  assert.equal(drafts,1);
  assert.equal(snapshots,1);
  assert.equal(pending.hasPendingCLI(),false);
});

test("隐私模式对短别名按字符处理",()=>{
  for (const s of ["东","A1","🍃西","abcd"]) {
    assert.ok(!maskAccountAlias(s,true).includes(s));
    assert.equal(maskAccountAlias(s,false),s);
  }
});

test("抢卡换票重连携带上次游标，切换模式后不带旧游标", async () => {
  const created = [];
  const win = { addEventListener(){}, removeEventListener(){}, clearTimeout(){} };
  class FakeSource {
    constructor(url){this.url=new URL(url,"http://local.invalid");created.push(this)}
    addEventListener(n,fn){this[n]=fn}
    close(){}
  }
  let count=0;
  const {useEventStream}=isolated("shared/api/useEventStream.ts",{
    "./client":{apiFetch:async()=>({ticket:"example-"+(++count)}),resolveApiUrl:path=>path}
  },{window:win,EventSource:FakeSource,navigator:{onLine:true},URL});
  const path=vue.ref("/api/racer/stream?mode=simulation&replay=30");
  const s=useEventStream({url:path,purpose:"racer_sse",events:["racer"]});
  await s.connect();
  assert.equal(created[0].url.searchParams.has("last_event_id"),false);
  created[0].racer({lastEventId:"9912",data:"{}"});
  await s.reconnect();
  assert.equal(created[1].url.searchParams.get("ticket"),"example-2");
  assert.equal(created[1].url.searchParams.get("last_event_id"),"9912");
  path.value="/api/racer/stream?mode=live&replay=30";
  await s.reconnect();
  assert.equal(created[2].url.searchParams.has("last_event_id"),false);
  s.disconnect();
});
