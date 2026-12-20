import test from "node:test";
import assert from "node:assert/strict";
import { ref,computed,nextTick } from "vue";
import { section } from "./r33-setup.js";

test("N34-P1-20 手动停止立刻冲刷思考末帧，旧请求不能覆盖新回复",async()=>{
  const messages=ref([]), streaming=ref(false),calls=[],frames=new Map(),archives=[];
  let frame=0;
  const {sendMessage,stopStreaming}=section("ChatPanel.vue","function stopStreaming","function regenerateLastAssistant",{
    props:{model:"fixture",apiKey:"sample"},missingKeyError:ref(),deniedKey:ref(),errorText:ref(),messages,abortCtrl:null,
    streaming,editingMsgId:ref(),inputEl:ref(),systemPrompt:ref(""),temperatureInput:ref(""),topPInput:ref(""),
    maxTokensInput:ref(""),scheduleScrollToBottom(){},resolveApiUrl:v=>v,ui:{notify(){}},isUnmounted:false,
    requestAnimationFrame:fn=>{frames.set(++frame,fn);return frame},cancelAnimationFrame:id=>frames.delete(id),
    modelFetch:async(_,options)=>{calls.push(JSON.parse(options.body));return {ok:true}},
    readChatReply:(_,buffer,started,update)=>new Promise(resolve=>{
      buffer.reasoning="已输出";buffer.isThinking=true;update();
      frames.get(frame)();
      buffer.reasoning+="末帧";update();
      calls.at(-1).end=()=>{buffer.reasoning="迟到";resolve()};
    }),emit:()=>archives.push("unexpected"),translateNetworkError:e=>e.message
  },"sendMessage,stopStreaming");
  const first=sendMessage("第一轮");
  await new Promise(resolve=>setImmediate(resolve));
  stopStreaming();
  assert.equal(messages.value[1].reasoning,"已输出末帧");
  assert.equal(messages.value[1].isThinking,false);
  const next=sendMessage("下一轮");
  await new Promise(resolve=>setImmediate(resolve));
  assert.ok(calls[1].messages.every(m=>m.content));
  calls[0].end();
  await first;
  assert.equal(streaming.value,true);
  assert.equal(messages.value[1].reasoning,"已输出末帧");
  stopStreaming();
  calls[1].end();
  await next;
  assert.deepEqual(archives,[]);
});

test("N34-P1-21 缓存同引用更新时解除直达锁，切回列表时恢复有效选项",async()=>{
  const onlineDeployments=ref([{model_name:"known"}]),activeTab=ref("chat"),customModelMode=ref(false);
  const depsQuery={isLoading:ref(false),isSuccess:ref(true),isFetching:ref(true)};
  const lockedLaunchModel=ref("absent"),selectedModel=ref("absent");
  section("PlaygroundPage.vue","watch(\n  [onlineDeployments","const quickIssueKeyMutation",{
    onlineDeployments,activeTab,customModelMode,depsQuery,lockedLaunchModel,lockedLaunchId:ref(""),selectedModel,currentTabOnlineDeps:onlineDeployments,
    unavailableModel:computed(()=>!customModelMode.value&&selectedModel.value==="absent"),modalityMismatchDep:ref(null),
    syncUrlQuery(){},ui:{notify(){}}
  },"");
  assert.equal(lockedLaunchModel.value,"absent");
  depsQuery.isFetching.value=false;await nextTick();
  assert.equal(lockedLaunchModel.value,"");
  assert.equal(customModelMode.value,true);
  assert.equal(selectedModel.value,"absent");
  customModelMode.value=false;await nextTick();
  assert.equal(selectedModel.value,"known");
});

test("106-07 全部停用时不派发批测，空结果与真实全败分别提示",()=>{
  let sent=0;
  const events=[], ui={notify:kind=>events.push(kind)};
  const {testMutation}=section("ProxiesPage.vue","const testMutation","const toggleRegionMutation",{
    testAbortCtrl:null,isUnmounted:false,useMutation:o=>({...o,mutate:()=>sent++}),ui,refreshOverview(){},maskProxyText:v=>v
  },"testMutation");
  const {runTestAll}=section("ProxiesPage.vue","function runTestAll","function runTestRegion",{
    testMutation,ui,allNodes:ref([{enabled:false}]),hasEnabledNodes:ref(false)
  },"runTestAll");
  runTestAll();
  assert.equal(sent,0);
  for(const tested of [0,2]) testMutation.onSuccess({tested,healthy:0,failed:tested});
  assert.deepEqual(events.slice(-2),["info","error"]);
});
