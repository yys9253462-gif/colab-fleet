import test from "node:test";
import assert from "node:assert/strict";
import { ref } from "vue";
import { section, source } from "./r33-setup.js";

function chat(modelFetch) {
  const messages = ref([]), deniedKey = ref(false), errorText = ref("");
  const setup = section("ChatPanel.vue", "function stopStreaming", "function regenerateLastAssistant", {
    props:{ model:"m", apiKey:"manual" }, missingKeyError:ref(), deniedKey, errorText,
    messages, abortCtrl:null, streaming:ref(false), editingMsgId:ref(), inputEl:ref(), systemPrompt:ref(""),
    temperatureInput:ref(""),topPInput:ref(""),maxTokensInput:ref(""), scheduleScrollToBottom(){},
    modelFetch, resolveApiUrl:v=>v, ui:{ notify(){} }, isUnmounted:false,
    translateHttpError:()=>"拒绝",translateNetworkError:e=>e.message
  },"sendMessage,stopStreaming");
  return {...setup, messages, deniedKey, errorText};
}

test("P1-59 失效或白名单拒绝均可换钥", async () => {
  for (const status of [401,403]) {
    const f = chat(async () => ({status,ok:false,text:async()=>"model_not_allowed"}));
    await f.sendMessage("测试");
    assert.equal(f.deniedKey.value,true);
  }
});

test("P1-60 仅选健康和延迟靠前的二十区", () => {
  const form = {};
  const regions = ref(Array.from({length:25},(_,i)=>({region_code:String(i),enabled_nodes:1,colab_recommended:true,healthy_nodes:1,best_latency_ms:25-i})));
  const { selectRecommendedRegions } = section("RacerPage.vue","function selectRecommendedRegions", "// 同步监听代理池", { regions,form }, "selectRecommendedRegions");
  selectRecommendedRegions();
  assert.equal(form.regionCodes.length,20);
  assert.equal(form.regionCodes[0],"24");
});

test("P1-61 测活长超时并在失败时重读", async () => {
  let timeout,refresh=0;
  const {testMutation} = section("ProxiesPage.vue","const testMutation","const toggleRegionMutation", {
    testingScope:ref(),testAbortCtrl:null,isUnmounted:false,useMutation:o=>o,apiFetch:(_,opts)=>timeout=opts.timeoutMs,
    ui:{notify(){}},refreshOverview:()=>refresh++
  },"testMutation");
  await testMutation.mutationFn({});
  await testMutation.onError(Error());
  assert.equal(refresh,1);
  assert.ok(timeout>120000);
  assert.match(source("ProxySubscriptionModal.vue"), /timeoutMs:/);
});

test("P1-62 首字前中断移除空助手气泡", async () => {
  const f = chat(async (_, {signal})=>new Promise((_,reject)=>signal.addEventListener("abort",()=>reject(signal.reason))));
  const result = f.sendMessage("测试");
  f.stopStreaming();
  await result;
  assert.equal(f.messages.value.length,1);
  assert.equal(f.messages.value[0].role,"user");
});

test("F10 选中项从活跃列表移除后显示下线", () => {
  const customModelMode = ref(false);
  const {unavailableModel} = section("PlaygroundPage.vue","const unavailableModel","const modalityMismatchDep", {
    customModelMode, selectedModel:ref("m"),selectedDep:ref(null),lockedLaunchModel:ref(""),
    depsQuery:{data:ref({items:[]}),isSuccess:ref(true)}
  },"unavailableModel");
  assert.equal(unavailableModel.value,true);
  customModelMode.value=true;
  assert.equal(unavailableModel.value,false);
});

test("F11 纯语音合成模型不能作为转写目标", () => {
  const {currentTabOnlineDeps} = section("PlaygroundPage.vue","const currentTabOnlineDeps","const selectedDep", {
    onlineDeployments:ref([{model_name:"tts"}]),activeTab:ref("transcription"),getDepTab:()=>"audio",supportsTranscription:()=>false
  },"currentTabOnlineDeps");
  assert.equal(currentTabOnlineDeps.value.length,0);
});

test("F12 地址栏回写不覆盖同一音色的归档参数", () => {
  const prefillPrompt = ref({params:{voice_selection:"saved:one",speed:1.5}});
  section("PlaygroundPage.vue","    const cleanVoiceId =","  }\n);", {
    nextVoiceId:"one", prev:[],resolvedTab:"audio",prefillPrompt,prefillSeq:4
  },"");
  assert.equal(prefillPrompt.value.params.speed,1.5);
});

test("F13 预设上限在发请求前验证", async () => {
  const {saveMutation} = section("RacerPresetsModal.vue","const saveMutation","</script>", {
    useMutation:o=>o, form:{name:"示例",description:""},props:{gpuTiers:["T4"],pollIntervalSeconds:601,maxRounds:10001},apiFetch:async()=>({})
  },"saveMutation");
  await assert.rejects(async()=>saveMutation.mutationFn(),/600|10000/);
});

test("F14 日志支持上滚暂停和重新跟随", () => {
  const src = source("RacerLogTerminal.vue");
  assert.match(src, /@scroll=/);
  const autoScroll=ref(true);
  const {pauseWhenScrolledUp}=section("RacerLogTerminal.vue","function pauseWhenScrolledUp","watch(", {
    autoScroll,logViewport:ref({scrollHeight:700,clientHeight:300,scrollTop:110})
  },"pauseWhenScrolledUp");
  pauseWhenScrolledUp();
  assert.equal(autoScroll.value,false);
});

test("F15 地区启停和重试按标识独立解锁", () => {
  for (const [file, key] of [["ProxiesPage.vue","togglingRegionCodes"],["RacerPage.vue","retryingTaskIds"]]) {
    assert.ok(source(file).includes(key+".value.add("));
    assert.ok(source(file).includes(key+".value.delete("));
  }
});

test("F16 含空格的订阅地址不能提交并保留合法录音容器", () => {
  const re = source("ProxySubscriptionModal.vue").match(/if \(!\/(.*)\/i\.test\(trimmedUrl\)/);
  assert.equal(new RegExp(re[1],"i").test("https://example.test/a b"),false);
  const {previewMime} = section("TranscriptionPanel.vue","const ALLOWED_AUDIO_EXT_RE","function applyFile",{},"previewMime");
  assert.equal(previewMime({type:"video/mp4",name:"a.mp4"}),"video/mp4");
  assert.equal(previewMime({type:"",name:"a.webm"}),"audio/webm");
});
