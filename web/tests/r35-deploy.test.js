import test from "node:test";
import assert from "node:assert/strict";
import { ref } from "vue";
import { section } from "./r33-setup.js";
import * as estimate from "../src/features/recipes/vramEstimate.ts";

const previous="Loading safetensors checkpoint shards: 18%|██ | 6/33";
const ready_at="2026-01-01T00:00:00Z";

test("N34-P1-19 等待模型确认仍显示启动进度，降级后禁止回放残留分片",()=>{
  for (const timestamp of ["",ready_at]) {
    const live={stage:"starting",ready_at:timestamp,stage_label:"等待模型确认",recent_logs:[previous]};
    const dep={status:"starting",ready_at:timestamp};
    assert.equal(estimate.awaitingOnlineProbe(live,dep),false);
    assert.equal(estimate.resolveStartupProgress(live,dep),null);
  }
  const dep={status:"starting",ready_at};
  assert.equal(estimate.resolveStartupProgress({stage:"starting",ready_at,stage_label:"启动中",recent_logs:[previous]},dep),null);
  assert.equal(estimate.resolveStartupProgress({stage:"starting",recent_logs:[previous,"Server is listening on 127.0.0.1"]},dep),null);
});

test("35-P1-3 向导随实时探活更新就绪与降级状态",()=>{
  const {liveStatus,progressDeployment}=section("DeploySuccessView.vue","const liveStatus =","let pollTimer", {
    isDeploymentStopped:()=>false,isDeploymentFailure:()=>false,props:{deployment:{id:"d",status:"starting"}}
  },"liveStatus,progressDeployment");
  liveStatus.value={stage:"ready",ready:true,ready_at};
  assert.equal(progressDeployment.value.status,"running");
  assert.equal(progressDeployment.value.ready_at,ready_at);
  liveStatus.value={stage:"starting",ready:false,ready_at,stage_label:"等待模型确认"};
  assert.equal(progressDeployment.value.status,"starting");
});

test("106-03 估算缺失不显示虚构的显存条",()=>{
  const {vramStatus}=section("DeployWizardModal.vue","const vramStatus =", "const blockedByVram",{
    hardwareBlocked:ref("不兼容"),capacity:ref(null)
  },"vramStatus");
  assert.equal(vramStatus.value,null);
});

test("106-04 未填写量化选项时沿用估算返回的有效精度",()=>{
  const data={required_vram_gb:20,input:{quantization:"bf16_nvfp4_kv"}};
  assert.ok(estimate.nodeBudget(data,"A100-80GB").block);
  assert.ok(estimate.nodeBudget(data,"H100-80GB"," ").block);
  assert.equal(estimate.nodeBudget(data,"A100-80GB","bf16").block,"");
});

test("106-05 断线清理旧采样时间，混部仍读取其他部署的有效遥测",async()=>{
  const liveMap={a:{stage:"loading",checked_at:ready_at,vram_used_gb:7},b:{vram_used_gb:12,gpu_temperature_c:34}};
  const {readProbe}=section("DeploymentsPage.vue","async function readProbe","function probeOne",{
    liveMap,isUnmounted:false,probeErrors:{},deferProbe(){},deployments:ref([{id:"a",status:"starting"}]),
    apiFetch:async()=>({stage:"unknown",hint:"超时"})
  },"readProbe");
  await readProbe("a",new AbortController().signal);
  assert.ok(!liveMap.a.checked_at);
  const {mergedNodeItems}=section("DeploymentsPage.vue","const mergedNodeItems","const hasRemoteNodes",{
    liveMap,onlineNodes:ref([{mode:"m",id:"node",vram_total_gb:24,vram_used_gb:3}]),
    busyDepsByNode:ref(new Map([["m:node",[{id:"a"},{id:"b"}]]]))
  },"mergedNodeItems");
  assert.equal(mergedNodeItems.value[0].usedGb,12);
  assert.equal(mergedNodeItems.value[0].tempC,34);
});
