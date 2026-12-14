import test from "node:test";
import assert from "node:assert/strict";
import { ref } from "vue";
import { section, source } from "./r33-setup.js";
import * as vram from "../src/features/recipes/vramEstimate.ts";
import { resolveDeployMilestoneIndex } from "../src/features/recipes/deployProgress.ts";

const page = "DeploymentsPage.vue";
const isActiveStatus = status => !["failed", "stopped"].includes(status);

test("P1-54 未知探测保留进度和日志", async () => {
  const liveMap = { a:{stage:"loading", recent_logs:["6/33"], vram_total_gb:24, vram_used_gb:12} }, probeErrors = {};
  const { readProbe } = section(page,"async function readProbe", "function probeOne", {
    liveMap, probeErrors, isUnmounted:false, deferProbe(){}, deployments:ref([{id:"a",status:"starting"}]),
    apiFetch:async () => ({stage:"unknown",hint:"超时"})
  },"readProbe");
  assert.equal(await readProbe("a",new AbortController().signal),false);
  assert.equal(probeErrors.a,"超时");
  assert.equal(liveMap.a.recent_logs?.[0],"6/33");
  assert.equal(liveMap.a.stage,"loading");
  assert.equal(liveMap.a.vram_total_gb,undefined);
  assert.equal(liveMap.a.vram_used_gb,undefined);
});

test("P1-55 启动态可覆盖旧在线快照并触发列表刷新", async () => {
  const { pickNewerDeployment: pick } = section(page,"function serverRevisionMs","const activeSupplementPending",{isActiveStatus},"pickNewerDeployment");
  const old = {status:"running"}, next = {status:"starting"};
  assert.equal(pick(old,next,true),next);
  assert.equal(pick(next,old,false),next);
  let refresh = 0;
  const { readProbe } = section(page,"async function readProbe", "function probeOne", {
    liveMap:{}, probeErrors:{}, isUnmounted:false, deployments:ref([{id:"a",...old}]),probeBackoff:new Map(),
    apiFetch:async () => ({stage:"starting",ready:false}), flushListRefresh(){}, listRefreshTimer:null,
    window:{setTimeout: () => ++refresh}
  },"readProbe");
  await readProbe("a",new AbortController().signal);
  assert.equal(refresh,1);
});

test("P1-56 等待模型确认及已就绪快照不再回放旧日志", () => {
  for (const extra of [{stage_label:"等待模型确认"}, {ready_at:"2026-01-01T00:00:00Z"}]) {
    assert.equal(vram.resolveStartupProgress({stage:"starting", ...extra, recent_logs:["Loading safetensors checkpoint shards: 18%|██ | 6/33"]}, {status:"starting"}), null);
  }
});

test("P1-57 切卡清除旧错误并按架构选取有效显存", () => {
  const deployError = ref("旧卡名称");
  section("DeployWizardModal.vue","let strategyInitializedNodeId", "function chooseNode", {
    selectedNodeId:ref("b"), estimate:ref(), deployError, forceOverride:ref(true), confirmReplaceBusy:ref(), capacity:ref(null),
    watch: (_,cb) => cb(["b"],["a"])
  },"");
  assert.equal(deployError.value,"");
  const estimate = { required_vram_gb: 20, tiers:[{gpu_type:"T4",vram_gb:16,headroom_gb:4,status:"safe",reason:"动态 FP8"}] };
  assert.equal(vram.nodeBudget(estimate, "T4", "fp8").required, 12);
  estimate.tiers[0] = {gpu_type:"T4",status:"blocked",reason:"硬件不支持原生 FP8 模型"};
  assert.ok(vram.nodeBudget(estimate,"T4","fp8").block);
  assert.ok(vram.nodeBudget(estimate,"A100","bf16_nvfp4_kv").block);
  estimate.tiers[0] = {gpu_type:"G4",status:"blocked",reason:"NVFP4 缓存档仅支持本款 Qwen4"};
  assert.ok(vram.nodeBudget(estimate,"G4","bf16_nvfp4_kv").block);
});

test("F06 状态回退重新首探，启动阶段推进保留在途探针", () => {
  const autoProbedIds = new Set(["a","b"]), discarded=[];
  section(page,"watch(deployments,", "async function refreshAfterTuningError", {
    autoProbedIds, deployments:ref(), progressId:ref(""), isActiveStatus, discardProbe:id=>discarded.push(id),
    watch: (_,cb)=>cb([{id:"a",status:"starting"},{id:"b",status:"starting"}],[{id:"a",status:"running"},{id:"b",status:"deploying"}])
  },"");
  assert.deepEqual([...autoProbedIds],["b"]);
  assert.deepEqual(discarded,["a"]);
});

test("F07 调优回调废弃旧探针并更新两组缓存", () => {
  assert.match(source(page), /@updated="refreshAfterTuning"/);
  const section = source(page).split("async function refreshAfterTuning(")[1]?.split("async function")[0];
  for (const action of ["discardProbe","cancelQueries","recipe-deployments","pool-nodes"]) assert.ok(section?.includes(action));
});

test("F08 在线状态未确认端口时不显示已就绪", () => {
  assert.notEqual(resolveDeployMilestoneIndex("running",false,[]),3);
});

test("F09 向导轮询隐藏暂停且连续失败增加重试间隔", async () => {
  const document = {hidden:true}, delays=[];
  let calls = 0;
  const { pollLiveStatus } = section("DeploySuccessView.vue","function clearPollTimer", "watch(", {
    document, polling:ref(false), pollError:ref(), liveStatus:ref(), pollTimer:null, pollAbortCtrl:null, pollSeq:0, stoppedPolling:false,
    props:{deployment:{id:"a"}},isStopped:ref(false),isFailed:ref(false),
    apiFetch:async()=>{calls++;throw Error("离线")}, window:{setTimeout:(_,delay)=>delays.push(delay),clearTimeout(){}}
  },"pollLiveStatus");
  await pollLiveStatus();
  assert.equal(calls,0);
  document.hidden=false;
  await pollLiveStatus();
  await pollLiveStatus();
  assert.ok(delays[1] > delays[0]);
});
