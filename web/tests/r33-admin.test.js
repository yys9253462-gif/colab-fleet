import test from "node:test";
import assert from "node:assert/strict";
import { ref } from "vue";
import { section, source } from "./r33-setup.js";

const files = "RemoteFilesPanel.vue";
const sessions = "SecuritySessionsPanel.vue";
const shell = "InteractiveTerminalPanel.vue";

function fileEditor(props,version) {
  const requests = [];
  const { saveFileContent } = section(files,"async function saveFileContent","async function createDirectory",{
    props,editorVersion:ref(version),editorPath:ref("notes.txt"),editorContent:ref("草稿"),
    editorOrigPath:ref("notes.txt"),editorOrigContent:ref(""),editorIsNew:ref(!version),
    editorOpen:ref(true),editorDirty:ref(false),editorSaving:ref(false),editorLoading:ref(false),
    editorSession:ref(1),savingSession:ref(),currentPath:ref(""),items:ref([]),
    MAX_EDITABLE_BYTES:2*1024*1024,Blob,ui:{notify(){}},loadDir(){},
    apiFetch:async (_,opts)=>{ requests.push(opts.body); return {ok:true,etag:"fresh"}; }
  },"saveFileContent");
  return {saveFileContent,requests};
}

test("P1-63 文件编辑绑定原版本，新建排他写", async () => {
  for (const version of [{etag:"original",path:"notes.txt"},null]) {
    const editor=fileEditor({nodeId:"n",canAccess:true},version);
    await editor.saveFileContent();
    assert.equal(editor.requests[0].expected_etag,version?.etag ?? "new");
  }
});

test("P1-64 通道与地址联动防止后台刷新后覆盖，独立字段仍能合并", () => {
  const src = source("AlertsSettingsPanel.vue");
  assert.ok(src.includes("openedRevision"));
  const { conflicts } = section("AlertsSettingsPanel.vue","function changedFields","function rebaseEditor",{},"conflicts");
  const original = {name:"a",url:"one",channel:"generic",enabled:true};
  assert.equal(conflicts(original,{...original,channel:"ding"},{url:"two"}),true);
  assert.equal(conflicts(original,{...original,url:"three"},{url:"two"}),true);
  assert.equal(conflicts(original,{...original,name:"b"},{url:"two"}),false);
});

test("P1-65 设备倒计时优先用响应正文校准，休眠后重查", async () => {
  const { sessionsQuery } = section(sessions,"const sessionsQuery","const lockoutsQuery",{
    useQuery:o=>o,apiFetch:async()=>({server_time:"2026-01-01T00:00:00Z"})
  },"sessionsQuery");
  const data=await sessionsQuery.queryFn();
  assert.equal(data.serverTime,Date.UTC(2026,0,1));
  let refreshed=0;
  section(sessions,"watch(sessionsQuery.data","watch(sessions,",{
    sessionsQuery:{refetch:()=>refreshed++},nowMs:ref(),window:{clearTimeout(){},setTimeout(){}},document:{addEventListener(){}},
    watch:(_,cb)=>cb({...data,localTime:Date.now()-90_000},null,()=>{})
  },"");
  assert.equal(refreshed,1);
});

test("P1-66 吊销回执只关闭本设备确认窗", () => {
  const pendingRevokeSession=ref({token_prefix:"b"});
  const {revokeSingleMutation} = section(sessions,"const revokeSingleMutation","const revokeOthersMutation",{
    useMutation:o=>o,pendingRevokeSession,ui:{notify(){}},auth:{refreshStatus(){}},queryClient:{invalidateQueries(){}}
  },"revokeSingleMutation");
  revokeSingleMutation.onSuccess({},"a");
  assert.equal(pendingRevokeSession.value?.token_prefix,"b");
});

test("P1-67 终端先发心跳后等待宽限期", () => {
  let now=0, sent=0, closed=0, tick;
  const socket = {readyState:1,send(){sent++}};
  const {open} = section(shell,"let lastPacketAt", "socket.onmessage", {
    performance:{now:()=>now}, isUnmounted:false, ws:socket, socket, mySeq:1,connectSeq:1,
    WebSocket:{OPEN:1}, window:{setInterval:cb=>tick=cb}, heartbeatTimer:null,
    reconnectBanner:ref(),connState:ref(),cancelAutoReconnect(){},stopHeartbeat(){},nextTick(){},
    heartbeatExpired:(a,b)=>b-a>=45_000,disconnect:()=>closed++,appendLine(){},scheduleAutoReconnect(){}
  },"open:socket.onopen");
  open();
  now=60_000;
  tick();
  assert.equal(sent,1);
  assert.equal(closed,0);
  now=120_000;
  tick();
  assert.equal(closed,0);
  now=180_000;
  tick();
  assert.equal(closed,1);
});

test("F17 改密请求进行中回车不重发", () => {
  let submits=0;
  const {handleChangePassword}=section("PasswordSettingsPanel.vue","function handleChangePassword","</script>",{
    formError:ref(""),currentPassword:ref("fixture"),newPassword:ref("12345678"),confirmPassword:ref("12345678"),
    changePwdMutation:{isPending:ref(true),mutate:()=>submits++}
  },"handleChangePassword");
  handleChangePassword();
  assert.equal(submits,0);
});

test("F18 账本冷启动与清理时锁定操作", () => {
  const s=source("LedgerPage.vue");
  assert.ok(s.includes('!modeResolved || exportingCsv'));
  assert.ok(s.includes("watch(byGpuList"));
  assert.ok(s.includes("pruneMutation.mutate({"));
});

test("F19 启动训练按任务隔离，录音异常可清理", () => {
  const s=source("TrainingPage.vue");
  assert.ok(s.includes("startingIds.value.add(draft.id)"));
  assert.ok(s.includes("startingIds.value.delete(draft.id)"));
  assert.ok(s.includes("current.onerror"));
});

test("F20 正在运行时快捷诊断和书签不能覆盖原代码", () => {
  const codeText=ref("用户代码");
  const {handleRunSnippet} = section("WorkbenchPage.vue","function handleRunSnippet","function runQuickDiagnostic",{
    codeText,language:ref(""),switchWorkTab(){},runCurrentCode(){},decodeSnippet:()=>({command:"新命令"}),
    execMutation:{isPending:ref(true)}
  },"handleRunSnippet");
  handleRunSnippet({command:"新命令"});
  assert.equal(codeText.value,"用户代码");
  assert.match(source("WorkbenchPage.vue"), /function runQuickDiagnostic[^{]+\{\s*if \(execMutation/);
  assert.ok(source("SnippetLibraryPanel.vue").includes("expected_updated_at"));
});

test("F21 同节点离线禁保存且保留草稿及终端日志", async () => {
  const editor=fileEditor({nodeId:"n",canAccess:false},null);
  await editor.saveFileContent();
  assert.equal(editor.requests.length,0);
  assert.ok(source(shell).includes("previousNode"));
  assert.ok(source(files).includes("previousNode"));
});

test("F22 设置保留未完成的空输入，导入控制器独立于切页", () => {
  const form={site_title:""};
  section("useSettingsDraft.ts","watch(query.data,","function reset",{
    form,keys:["site_title"],query:{},editableFields:v=>v, normalizedFields:v=>({site_title:v.site_title||"星穹算力台"}),
    watch:(_,cb)=>cb({site_title:"更新"},{site_title:"星穹算力台"})
  },"");
  assert.equal(form.site_title,"");
  assert.ok(source("AccountTransferPanel.vue").includes("const importController"));
});
