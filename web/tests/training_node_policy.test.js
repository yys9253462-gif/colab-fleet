import { readFileSync } from "node:fs";
import assert from "node:assert/strict";
import test from "node:test";
const page = readFileSync(new URL("../src/features/training/TrainingPage.vue",import.meta.url),"utf8");
test("不把下载、启动、混部、独占和正在训练的显卡标为可用", async()=>{
  assert.ok(!page.includes("ready: deps.some("),"训练页仅凭部署列表有记录就允许训练");
  const { trainingAvailability } = await import("../src/features/training/trainingAvailability.ts");
  const base = {id:"gpu",status:"running"};
  const target = {node_id:"gpu",model_name:"openbmb/VoxCPM2",status:"running"};
  const state=(ds,jobs=[],n=base)=>trainingAvailability(n,ds,jobs,/voxcpm2/i);
  assert.equal(state([target]).ready,true);
  assert.equal(state([{...target,status:"deployed"}]).ready,true);
  for(const status of ["starting","loading","downloading","deploying","failed","stopped"]){
    assert.equal(state([{...target,status}]).ready,false,status);
  }
  assert.equal(state([target,{...target,model_name:"org/other"}]).ready,false);
  assert.equal(state([target,{...target,status:"starting"}]).ready,false);
  assert.equal(state([target,{...target,status:"compiling"}]).ready,false);
  assert.equal(state([target,{...target,status:"failed"}]).ready,true);
  assert.equal(state([target],[],{...base,lock_holder:"other"}).ready,false);
  assert.equal(state([target,{...target,node_id:"second",model_name:"org/other"}]).ready,true);
  assert.equal(state([target],[{status:"done",node_id:"gpu"}]).ready,true);
  for(const status of ["preparing","training","saving"]){
    assert.equal(state([target],[{status,node_id:"gpu"}]).ready,false,status);
  }
  assert.match(page,/trainingAvailability\(/);
});
test("整理录音可取消，归档中的停止入口写明前提条件",()=>{
 const block=page.slice(page.indexOf('v-if="job.status === \'preparing\''), page.indexOf('v-if="job.status === \'review\''));
 assert.ok(block.includes('v-if="job.status === \'preparing\'"')&&block.includes('@click="cancelJob"'),"未提供取消整理按钮");
 assert.ok(block.includes("actionJobs.has(job.id)"));
 // 节点已停或已删时归档可以收回（P1-33），入口必须说明前提，避免用户误以为随时可停。
 assert.ok(block.includes('v-if="job.status === \'saving\'"')&&block.includes("确认停机或已删除后才能停止归档"),"归档中停止入口缺少前提说明");
});
