import test from "node:test";
import assert from "node:assert/strict";
import { ref } from "vue";
import { section, source, execute } from "./r33-setup.js";

const files = "RemoteFilesPanel.vue";
const sessions = "SecuritySessionsPanel.vue";
const shell = "InteractiveTerminalPanel.vue";

function fileEditor(props,version,initialPath="notes.txt") {
  const requests=[], notices=[],reads=[];
  const state={
    props,editorVersion:ref(version),editorPath:ref(initialPath),editorContent:ref("草稿"),
    editorOrigPath:ref("notes.txt"),editorOrigContent:ref(""),editorIsNew:ref(!version),
    editorOpen:ref(true),editorDirty:ref(false),editorSaving:ref(false),editorLoading:ref(false),
    editorSession:ref(1),savingSession:ref(),currentPath:ref(""),items:ref([]),
    editorMode:ref("edit"),conflict:ref(null),readingConflict:ref(),conflictLoading:ref(false),
    MAX_EDITABLE_BYTES:2*1024*1024,Blob,ui:{notify(...args){notices.push(args)}},loadDir(){},
    apiFetch:async (path,opts)=>{
      if (opts?.method==="PUT") {
        requests.push(opts.body);
        if (state.failWrite) throw Object.assign(Error("冲突"),{status:409});
        return {ok:true,path:opts.body.path,etag:"fresh"};
      }
      reads.push(path);
      if (state.readError) throw state.readError;
      if (state.pause) await state.pause;
      return {node_id:"n",path:"notes.txt",content:"新版",size:6,etag:"remote"};
    }
  };
  const read=section(files,"function joinRelPath","async function openItem",state,"readTextFile,editorFilePath");
  const methods=section(files,"async function saveFileContent","async function createDirectory",{
    ...state,...read
  },"saveFileContent,confirmOverwrite,readLatest");
  return Object.assign(state,methods,{requests,reads,notices});
}

test("N34-P1-22 非规范路径冲突以服务端版本确认并拒绝目录上溯",async()=>{
  for(const path of ["./notes.txt","/notes.txt","./.\\notes.txt"]){
    const editor=fileEditor({nodeId:"n",canAccess:true},null,path);
    editor.failWrite=true;
    await editor.saveFileContent();
    assert.equal(editor.requests[0].path,"notes.txt");
    assert.equal(editor.requests[0].expected_etag,"new");
    assert.equal(editor.conflict.value?.etag,"remote");
    assert.equal(editor.editorContent.value,"草稿");
    editor.failWrite=false;
    await editor.confirmOverwrite();
    assert.equal(editor.requests[1].expected_etag,"remote");
    assert.equal(editor.editorVersion.value.etag,"fresh");
  }
  for(const path of ["../notes.txt","a/../notes.txt","bad\nname"]){
    const editor=fileEditor({nodeId:"n",canAccess:true},null,path);
    await editor.saveFileContent();
    assert.equal(editor.requests.length,0);
  }
});

test("32-P1-1 冲突后可重读新版，删除后只能排他新建",async()=>{
  const editor=fileEditor({nodeId:"n",canAccess:true},{path:"notes.txt",etag:"old"});
  editor.failWrite=true;
  await editor.saveFileContent();
  assert.equal(editor.editorContent.value,"草稿");
  await editor.readLatest();
  assert.equal(editor.editorContent.value,"新版");
  assert.equal(editor.editorOrigContent.value,"新版");
  assert.equal(editor.editorVersion.value.etag,"remote");
  editor.editorContent.value="新草稿";
  editor.readError=Object.assign(Error("文件不存在"),{status:400});
  await editor.saveFileContent();
  assert.equal(editor.editorContent.value,"新草稿");
  assert.equal(editor.editorIsNew.value,true);
  editor.failWrite=false;
  await editor.saveFileContent();
  assert.equal(editor.requests.at(-1).expected_etag,"new");
});

test("32-P1-1 实机读取回执 FILE_NOT_FOUND 允许保留草稿并另存",async()=>{
  const editor=fileEditor({nodeId:"n",canAccess:true},{path:"notes.txt",etag:"old"});
  editor.failWrite=true;
  editor.readError=Object.assign(Error("读取远端文件失败：FILE_NOT_FOUND"),{status:400});
  await editor.saveFileContent();
  assert.equal(editor.editorContent.value,"草稿");
  assert.equal(editor.editorIsNew.value,true);
  assert.equal(editor.editorVersion.value,null);
});

test("106-09 读盘期间锁住路径，离线时保留冲突与草稿并给出提示",async()=>{
  const editor=fileEditor({nodeId:"n",canAccess:true},null);
  editor.failWrite=true;
  const gate=Promise.withResolvers();
  editor.pause=gate.promise;
  const pending=editor.saveFileContent();
  await new Promise(resolve=>setImmediate(resolve));
  assert.equal(editor.readingConflict.value,1);
  gate.resolve();
  await pending;
  assert.equal(editor.readingConflict.value,undefined);
  editor.props.canAccess=false;
  await editor.confirmOverwrite();
  assert.ok(editor.conflict.value);
  assert.equal(editor.requests.length,1);
  assert.equal(editor.editorContent.value,"草稿");
  assert.match(editor.notices.at(-1).join(" "),/离线/);
});

test("106-08 书签同字段冲突与提交后冲突都刷新列表且不关闭草稿",async()=>{
  for(const changedBefore of [true,false]){
    const original={id:"a",title:"原始",updated_at:"t1"};
    const editorOpen=ref(true),events=[], writes=[];
    const {saveMutation}=section("SnippetLibraryPanel.vue","const saveMutation","const deleteMutation",{
      editorOpen,useMutation:o=>o,ui:{notify(){}},
      queryClient:{invalidateQueries:({queryKey})=>events.push(queryKey[0]),setQueryData:([key])=>events.push(key)},
      apiFetch:async(_,options)=>{
        if(!options)return {items:[{...original,title:changedBefore?"远端":"原始",updated_at:"t2"}]};
        writes.push(options.body);
        throw Object.assign(Error("冲突"),{status:409});
      }
    },"saveMutation");
    const request={id:"a",original,body:{title:"本地"}};
    await assert.rejects(async()=>{try{await saveMutation.mutationFn(request)}catch(e){await saveMutation.onError(e,request);throw e}},/冲突|同一字段/);
    assert.equal(editorOpen.value,true);
    assert.ok(events.includes("workbench-snippets"));
    assert.equal(writes.length,changedBefore?0:1);
    if(!changedBefore)assert.equal(writes[0].expected_updated_at,"t2");
  }
});

test("P1-63 文件编辑绑定原版本，新建排他写", async () => {
  for (const version of [{etag:"original",path:"notes.txt"},null]) {
    const editor=fileEditor({nodeId:"n",canAccess:true},version);
    await editor.saveFileContent();
    assert.equal(editor.requests[0].expected_etag,version?.etag ?? "new");
  }
});

test("P1-64 通道与地址联动防止后台刷新后覆盖，独立字段仍能合并", () => {
  const { conflicts } = section("AlertsSettingsPanel.vue","function changedFields","function rebaseEditor",{},"conflicts");
  const original = {name:"a",url:"one",channel:"generic",enabled:true};
  assert.equal(conflicts(original,{...original,channel:"ding"},{url:"two"}),true);
  assert.equal(conflicts(original,{...original,url:"three"},{url:"two"}),true);
  assert.equal(conflicts(original,{...original,name:"b"},{url:"two"}),false);
});

test("同一通道后台换地址后不允许旧编辑窗静默覆盖",()=>{
  const original={id:"t",name:"A",channel:"generic",url:"https://one.invalid",enabled:true};
  const webhookForm={...original,url:"https://local.invalid"},webhookFormError=ref("");
  const settingsQuery={data:ref({webhooks:[{...original,url:"https://remote.invalid"}],webhooks_revision:"after"})};
  const sent=[];
  const helpers=section("AlertsSettingsPanel.vue","function fieldsOf","interface WebhookChange",{
    webhookForm,settingsQuery,editingWebhookTarget:ref(original),openedRevision:"before"
  },"sameWebhook,fieldsOf,changedFields,conflicts,rebaseEditor,snapshotForWrite");
  const {submitWebhookForm}=section("AlertsSettingsPanel.vue","function submitWebhookForm","function toggleWebhookEnabled",{
    ...helpers,webhookForm,webhookFormError,unresolvedTarget:ref(false),editingWebhookTarget:ref(original),
    openedRevision:"before",updateWebhooksMutation:{isPending:ref(false),mutate:r=>sent.push(r)},formSession:1,formRevision:1
  },"submitWebhookForm");
  submitWebhookForm();
  assert.equal(sent.length,0);
  assert.equal(webhookForm.url,"https://local.invalid");
  assert.match(webhookFormError.value,/核对/);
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

test("F18 账本冷启动与清理时锁定操作",async()=>{
  const modeResolved=ref(false),exportingCsv=ref(false),drillGpuType=ref("T4");
  const {exportLedgerCsv}=section("LedgerPage.vue","async function exportLedgerCsv","async function exportSanitizedAudit",{
    modeResolved,exportingCsv,window:{setTimeout:()=>assert.fail("口径未解析不应启动下载")}
  },"exportLedgerCsv");
  await exportLedgerCsv();
  assert.equal(exportingCsv.value,false);
  let refresh;
  section("LedgerPage.vue","watch(byGpuList,","const maxGpuSpend",{
    byGpuList:ref([]),modeResolved,drillGpuType,summaryQuery:{isSuccess:ref(true),isFetching:ref(false)},
    watch:(_,cb)=>refresh=cb
  },"");
  refresh([]);
  assert.equal(drillGpuType.value,"T4");
  modeResolved.value=true;
  refresh([{gpu_type:"L4"}]);
  assert.equal(drillGpuType.value,"");
  const calls=[];
  const {pruneMutation}=section("LedgerPage.vue","const pruneMutation","</script>",{
    useMutation:o=>o,apiFetch:(_,opts)=>calls.push(opts.body),pruneDays:ref(180),mode:ref("live")
  },"pruneMutation");
  const action=source("LedgerPage.vue").match(/@click="([^"]*pruneMutation[^"]*)"/)[1];
  for(const ready of [false,true]) {
    execute(action,{modeResolved:ready,pruneDays:30,mode:"simulation",pruneMutation:{mutate:pruneMutation.mutationFn}},"");
  }
  assert.deepEqual(JSON.parse(JSON.stringify(calls)),[{older_than_days:30,mode:"simulation"}]);
});

test("F19 启动训练按任务隔离，录音异常可清理",async()=>{
  const selectedId=ref("one"),review=ref({id:"one",segments:[]}),requests=[];
  const {startingIds,starting}=section("TrainingPage.vue","const startingIds","let driveRequest",{selectedId},"startingIds,starting");
  const {start}=section("TrainingPage.vue","async function start()","async function refreshAll",{
    review,selectedId,startingIds,starting,actionJobs:ref(new Set()),reviewDrafts:new Map(),ui:{notify(){}},
    apiFetch:()=>{const pending=Promise.withResolvers();requests.push(pending);return pending.promise},refreshAll(){}
  },"start");
  const a=start();
  assert.equal(starting.value,true);
  await start();
  assert.equal(requests.length,1);
  selectedId.value="two";review.value={id:"two",segments:[]};
  assert.equal(starting.value,false);
  const b=start();
  requests[0].resolve();await a;
  assert.equal(starting.value,true);
  requests[1].resolve();await b;
  assert.equal(startingIds.value.size,0);
  let instance,stopped=0,cleared=0;
  const recording=ref(false);
  const {toggleRecord}=section("TrainingPage.vue","async function toggleRecord","const nameProblem",{
    recording,recorder:null,recTimer:undefined,requestingMic:ref(false),recordSec:ref(0),audioSelection:1,
    clearAudio:()=>1,navigator:{mediaDevices:{getUserMedia:async()=>({getTracks:()=>[{stop:()=>stopped++}]})}},
    MediaRecorder:class{constructor(stream){instance=this;this.stream=stream}start(){}},
    window:{setInterval:()=>42,clearInterval:id=>cleared=id},ui:{notify(){}}
  },"toggleRecord");
  await toggleRecord();
  assert.equal(recording.value,true);
  instance.onerror();
  assert.equal(stopped,1);
  assert.equal(cleared,42);
  assert.equal(recording.value,false);
  assert.equal(instance.onstop,null);
});

test("F20 正在运行时快捷诊断和书签不能覆盖原代码", () => {
  const codeText=ref("用户代码");
  const {handleRunSnippet} = section("WorkbenchPage.vue","function handleRunSnippet","function runQuickDiagnostic",{
    codeText,language:ref(""),switchWorkTab(){},runCurrentCode(){},decodeSnippet:()=>({command:"新命令"}),
    execMutation:{isPending:ref(true)}
  },"handleRunSnippet");
  handleRunSnippet({command:"新命令"});
  assert.equal(codeText.value,"用户代码");
  const {runQuickDiagnostic}=section("WorkbenchPage.vue","function runQuickDiagnostic","function selectHistoryRecord",{
    execMutation:{isPending:ref(true)},codeText,language:ref(""),switchWorkTab(){},canExecute:ref(true),
    runCurrentCode:()=>assert.fail("不得偷跑诊断")
  },"runQuickDiagnostic");
  runQuickDiagnostic("新命令","诊断");
  assert.equal(codeText.value,"用户代码");
});

test("F21 同节点离线禁保存且保留草稿及终端日志", async () => {
  const editor=fileEditor({nodeId:"n",canAccess:false},null);
  await editor.saveFileContent();
  assert.equal(editor.requests.length,0);
  let watchNode,watchTerminal;
  const lines=ref(["历史"]);
  section(shell,"watch(\n  [() => props.nodeId, isNodeStopped]", "onBeforeUnmount",{
    isNodeStopped:ref(false),disconnect(){},lines,userNearBottom:ref(false),watch:(_,cb)=>watchTerminal=cb
  },"");
  section(files,"watch(\n  () => [props.nodeId, props.canAccess]", "function openPathJump",{
    ...editor,loading:ref(),dirReqSeq:1,nodeViewRevision:1,discardConfirmOpen:ref(),deleteTarget:ref(),
    deleting:ref(),mkdirOpen:ref(),mkdirName:ref(),mkdirSaving:ref(),filterKeyword:ref(),recentDirs:ref(),pathJumpOpen:ref(),
    watch:(_,cb)=>watchNode=cb
  },"");
  watchNode(["n",false],["n",true]);
  watchTerminal(["n",true],["n",false]);
  assert.equal(editor.editorOpen.value,true);
  assert.equal(editor.editorContent.value,"草稿");
  assert.equal(lines.value[0],"历史");
  watchNode(["next",true],["n",false]);
  watchTerminal(["next",false],["n",true]);
  assert.equal(editor.editorOpen.value,false);
  assert.equal(lines.value.length,0);
});

test("F22 设置保留未完成的空输入，导入控制器独立于切页", async () => {
  const form={site_title:""};
  section("useSettingsDraft.ts","watch(query.data,","function reset",{
    form,keys:["site_title"],query:{},editableFields:v=>v, normalizedFields:v=>({site_title:v.site_title||"星穹算力台"}),
    watch:(_,cb)=>cb({site_title:"更新"},{site_title:"星穹算力台"})
  },"");
  assert.equal(form.site_title,"");
  for(const logout of [false,true]){
    let dispose,login="first",request;
    const effects=[],receipt=Promise.withResolvers();
    const {doImport}=section("AccountTransferPanel.vue","let login = currentLoginMarker()","const resultLabel",{
      currentLoginMarker:()=>login,loginChangedEvent:"login",window:{addEventListener(){},removeEventListener(){}},
      onScopeDispose:fn=>dispose=fn,importText:ref("fixture"),importName:ref(),importPass:ref(),importEncrypted:ref(false),
      exporting:ref(false),importing:ref(false),importResult:ref(),lastExport:ref(),qc:{invalidateQueries:({queryKey})=>effects.push(queryKey[0])},
      apiFetch:(_,opts)=>{request=opts;return receipt.promise},ui:{notify:()=>effects.push("通知")}
    },"doImport");
    const pending=doImport();
    dispose();
    assert.equal(request.signal.aborted,false);
    if(logout)login="next";
    receipt.resolve({created:1,skipped:0,failed:0});
    await pending;
    assert.equal(effects.includes("accounts-summary"),!logout);
    assert.equal(effects.includes("通知"),!logout);
  }
});
