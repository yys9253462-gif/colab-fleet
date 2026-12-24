import assert from "node:assert/strict";
import test from "node:test";
import * as vue from "vue";
import * as format from "../src/shared/utils/format.ts";
import * as friendlyErrors from "../src/shared/utils/friendlyErrors.ts";
import { stopAndVerifyNode, stopAndVerifyDeployment, UnconfirmedStopError } from "../src/shared/api/stopReceipts.ts";
import { loadTs, loadSfcSetup, makeFakeMutation, readSrc } from "./s54-setup.js";

const node = { id: "fixture-node", mode: "live", source_type: "colab" };
const nodeReceipt = { ok: true, node_id: node.id, status: "stopped", verified_stopped: true, settled_cu: 0, cascaded_deployments: 0 };
const stoppedNode = { ...node, status: "stopped", verified_stopped: true };
const depReceipt = { ok: true, deployment_id: "fixture-dep", current_status: "stopped", already_stopped: false };
const stoppedDep = { deployment_id: "fixture-dep", stage: "stopped", ready: false, process_alive: false };

test("Dot: malformed, mismatched and unverified stop receipts cannot produce success", async () => {
  for (const bad of [null, {}, [], { ...nodeReceipt, node_id: "other" }, { ...nodeReceipt, verified_stopped: false }, { ...nodeReceipt, settled_cu: "0" }]) {
    await assert.rejects(stopAndVerifyNode(async () => bad, node, {}), UnconfirmedStopError);
  }
  for (const bad of [null, {}, [], { ...depReceipt, deployment_id: "other" }, { ...depReceipt, ok: false }, { ...depReceipt, current_status: "running" }]) {
    await assert.rejects(stopAndVerifyDeployment(async () => bad, "fixture-dep"), UnconfirmedStopError);
  }
});

test("Dot: successful stop requires fresh independent target state, except simulated auto-clear", async () => {
  const calls = [];
  const request = async (url, options) => { calls.push([url, options]); return options.method === "POST" ? nodeReceipt : { items: [stoppedNode] }; };
  assert.equal((await stopAndVerifyNode(request, node, {})).verified_stopped, true);
  assert.deepEqual(calls.map(x => x[1].method || "GET"), ["POST","GET"]);
  for (const latest of [{}, { items: [] }, { items: [{ ...stoppedNode, status:"running" }] }, { items: [{ ...stoppedNode, verified_stopped:false }] }]) {
    await assert.rejects(stopAndVerifyNode(async (_, opt) => opt.method === "POST" ? nodeReceipt : latest, node, {}), UnconfirmedStopError);
  }
  const sim = {...node, mode:"simulation"};
  assert.equal((await stopAndVerifyNode(async (_, opt) => opt.method === "POST" ? nodeReceipt : {items:[]}, sim, {})).ok,true);
  assert.equal((await stopAndVerifyDeployment(async (_,opt) => opt.method === "POST" ? depReceipt : stoppedDep, "fixture-dep")).current_status,"stopped");
  await assert.rejects(stopAndVerifyDeployment(async (_,opt) => opt.method === "POST" ? depReceipt : {...stoppedDep,process_alive:true}, "fixture-dep"), UnconfirmedStopError);
  await assert.rejects(stopAndVerifyDeployment(async (_,opt) => { if (opt.method === "POST") return depReceipt; throw Error("read error"); }, "fixture-dep"), UnconfirmedStopError);
  assert.equal((await stopAndVerifyDeployment(async (_,opt) => opt.method === "POST" ? {...depReceipt,current_status:"failed",already_stopped:true} : {...stoppedDep,stage:"failed"}, "fixture-dep")).current_status,"failed");
});

test("Dot: original request client rejects the four previously accepted empty admin write bodies", async () => {
  let response;
  const storage = new Map();
  const client = loadTs("shared/api/client.ts",{
    "@/shared/utils/friendlyErrors": friendlyErrors,
    "@/shared/utils/pendingOAuth": {changeLoginMarker(){},clearPendingOAuth(){},loginChangedEvent:"login"},
    "@/shared/utils/safeStorage": {safeLocal:{getItem:k=>storage.get(k)??null,setItem:(k,v)=>storage.set(k,v),removeItem:k=>storage.delete(k)}}
  },{fetch:async()=>response});
  client.setStoredToken("synthetic-admin");
  for(const [body,type] of [["null","application/json"],["{}","application/json"],["[]","application/json"],["","text/plain"]]) {
    response = new Response(body,{status:200,headers:{"Content-Type":type}});
    await assert.rejects(client.apiFetch("/api/pool/nodes/fixture/stop",{method:"POST",body:{}}),e=>e.status===200 && /回执|数据不完整/.test(e.message));
  }
  response=new Response(JSON.stringify(nodeReceipt),{status:200,headers:{"Content-Type":"application/json"}});
  assert.equal((await client.apiFetch("/api/pool/nodes/fixture/stop",{method:"POST",body:{}})).verified_stopped,true);
});

test("Dot: final global toast redacts secrets always, reacts to recording privacy, preserves ordinary time", () => {
  const raw="合成报错 2001:db8::1234，synth@example.invalid，token=fixture-token-123456，12:34:56";
  const ui=vue.reactive({ privacyMask:false, toasts:[{id:"a",type:"error",title:raw,detail:raw,action:{label:raw}}], mobileNavOpen:false, closeAllUtilityModals(){}, dismissToast(id){this.toasts=this.toasts.filter(t=>t.id!==id);} });
  const scope=vue.effectScope();
  try {
    const app=scope.run(()=>loadSfcSetup("app/App.vue",["visibleToasts","resetSessionUi"],{
      vue:{...vue,onErrorCaptured(){},onScopeDispose(){}},
      "@/shared/lazyModule":{isLoadFailure(){},moduleProblem:vue.ref(null),reloadModulePage(){},reportModuleProblem(){}},
      "@tanstack/vue-query":{useQueryClient:()=>({clear(){}})},
      "@/shared/api/client":{onStoredSessionChange:()=>()=>{}},
      "vue-router":{useRoute:()=>({meta:{}}),useRouter:()=>({replace(){}})},
      "@/app/router":{sanitizeRedirectPath:()=>null},
      "@/shared/stores/authStore":{useAuthStore:()=>vue.reactive({authenticated:true})},
      "@/shared/utils/sessionDrafts":{clearSessionDrafts(){}},
      "@/shared/utils/format":format,
      "@/shared/stores/uiStore":{useUiStore:()=>ui}
    }));
    assert.doesNotMatch(JSON.stringify(app.visibleToasts.value),/fixture-token-123456/);
    assert.match(app.visibleToasts.value[0].title,/2001:db8::1234/);
    ui.privacyMask=true;
    const shown=JSON.stringify(app.visibleToasts.value);
    assert.doesNotMatch(shown,/2001:db8::1234|synth@example\.invalid|fixture-token-123456/);
    assert.match(shown,/12:34:56/);
    assert.doesNotMatch(format.safeToastText('失败 {"refresh_token":"synthetic-secret"}',false),/synthetic-secret/);
    const callback="https://example.invalid/callback?code=fixture-OAuth%2Fcode&state=fake";
    assert.doesNotMatch(format.redactOAuthCode("回调失败 fixture-OAuth/code " + callback, callback),/fixture-OAuth/);
    app.resetSessionUi();
    assert.equal(ui.toasts.length,0);
  } finally { scope.stop(); }
});

test("Dot: backup file is validated before preview and its name stays hidden in recording mode", () => {
  class FakeReader {
    static LOADING=1;
    readyState=0;
    readAsText(file){this.result=file.text;this.onload();}
    abort(){}
  }
  const ui=vue.reactive({ privacyMask:true, notify(){} });
  const scope=vue.effectScope();
  try {
    const panel=scope.run(()=>loadSfcSetup("features/settings/BackupMigrationPanel.vue",
      ["loadBackupFile","importRawText","importFileName","parsedSnapshot","parseError","sensitiveWarning","requestRestore","restoreSelection","restorePreviewBullets","pastePrivateBackup"],{
        vue:{...vue,onBeforeUnmount(){}},
        "vue-router":{useRouter:()=>({})},
        "@tanstack/vue-query":{useMutation:makeFakeMutation(),useQueryClient:()=>({})},
        "@/shared/api/client":{apiFetch:async()=>{throw Error("no network")}},
        "@/shared/stores/authStore":{useAuthStore:()=>({})},
        "@/shared/stores/uiStore":{useUiStore:()=>ui},
        "@/shared/utils/download":{triggerBlobDownload(){}},
        "@/shared/utils/format":format,
        "@/shared/utils/sessionDrafts":{clearSessionDrafts(){}}
      },{FileReader:FakeReader,window:{clearTimeout(){}}}));
    const bad=JSON.stringify({schema_version:1,redacted:true,refresh_token:"synthetic-secret-123"});
    panel.loadBackupFile({name:"private-name.json",size:bad.length,text:bad});
    assert.equal(panel.importRawText.value,"");
    assert.equal(panel.parsedSnapshot.value,null);
    assert.ok(panel.parseError.value);
    panel.requestRestore();
    assert.equal(panel.restoreSelection.value,null);
    const good=JSON.stringify({schema_version:1,redacted:true,exported_at:"2026-01-01T00:00:00Z"});
    panel.loadBackupFile({name:"private-name.json",size:good.length,text:good});
    assert.ok(panel.parsedSnapshot.value);
    panel.requestRestore();
    assert.doesNotMatch(JSON.stringify(panel.restorePreviewBullets.value),/private-name\.json/);
    panel.pastePrivateBackup({clipboardData:{getData:()=>bad}});
    assert.equal(panel.importRawText.value,"");
    assert.equal(panel.parsedSnapshot.value,null);
    const source=readSrc("features/settings/BackupMigrationPanel.vue");
    assert.match(source,/<textarea\s+v-if="!ui\.privacyMask"\s+:value="importRawText"/);
    assert.match(source,/@paste\.prevent="pastePrivateBackup"/);
  } finally { scope.stop(); }
});
