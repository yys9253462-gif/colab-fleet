import assert from "node:assert/strict";
import test from "node:test";
import { readFileSync } from "node:fs";

const read = (name) => readFileSync(new URL("../src/features/" + name, import.meta.url), "utf8");

import {isDeploymentFailure} from "../src/features/recipes/deployProgress.ts";
import * as estimate from "../src/features/recipes/vramEstimate.ts";
const list = read("deployments/DeploymentsPage.vue");
const receipt = read("recipes/DeploySuccessView.vue");
const banner = read("deployments/OnlineNodesBanner.vue");
const wizard = read("recipes/DeployWizardModal.vue");
const tuning = read("deployments/TuningReconfigureModal.vue");
test("正常停服不报错且不继续轮询",()=>{
  assert.equal(isDeploymentFailure("stopped"),false);
  assert.equal(isDeploymentFailure("running","stopped"),false);
  assert.equal(isDeploymentFailure("failed"),true);
  assert.match(receipt,/!isStopped.value/);
});
test("启动探活标识去抖且探测失败有限速",()=>{
  assert.match(list,/\.sort\(\)\.join\(","\)/);
  assert.match(list,/retryAfter/);
});
test("找回部署进度可诊断，跳转前先关弹窗，不复制残缺密钥",()=>{
  assert.match(list,/show-actions\s+@diagnose/);
  assert.match(receipt,/emit\("close"\)/);
  assert.doesNotMatch(receipt,/gw\.api_key \|\| gw\.api_key_prefix/);
});
test("显卡匹配和置顶校验模式，标题允许选择文本",()=>{
  assert.doesNotMatch(list,/nodeById\.value\.get\(dep\.node_id\)|nodeById\.get\(tuningTarget/);
  assert.match(banner,/pinnedMode/);
  assert.doesNotMatch(banner,/\.node-pin::after/);
});
test("显存硬件不匹配时不能使用覆盖功能",()=>{
  assert.match(wizard,/hardwareBlocked/);
  assert.match(tuning,/hardwareBlocked/);
  assert.equal(estimate.nvfp4Unavailable("bf16_nvfp4_kv","L4-24GB"),true);
  assert.equal(estimate.nvfp4Unavailable("bf16_nvfp4_kv","G4-Blackwell-96GB"),false);
  assert.equal(estimate.nvfp4Unavailable("bf16","T4"),false);
});
test("下载进度只取同一权重行，忽略 KV 缓存与其他百分比",()=>{
  assert.deepEqual(estimate.extractDownloadProgress(["model.safetensors: 35% 2GB/6GB 12 MB/s","KV cache usage: 0.0%"]), {percent:35,speedText:"12 MB/s",summaryText:"2GB/6GB"});
  assert.deepEqual(estimate.extractDownloadProgress(["model.safetensors: 35% 2GB/6GB 12 MB/s","Fetching 3 files: 66% 2/3"]),{percent:66,speedText:null,summaryText:"分片 2/3"});
  assert.equal(estimate.extractDownloadProgress(["KV cache usage: 0.0%"]).percent,null);
});
test("矩阵支持配方量化选项与 2000 GB 磁盘，模型对比用协议名",()=>{
  const matrix=read("recipes/VramMatrixModal.vue");
  assert.match(matrix,/max="2000"/);
  assert.match(matrix,/quantParam.value\?\.options/);
  assert.match(read("recipes/useVramMatrix.ts"),/controller.abort/);
  assert.match(read("recipes/ModelCompareDrawer.vue"),/resolveModalityMeta\(item\)\.protocolLabel/);
});
test("清空命令保留空字符串，新的社区请求取消旧检索",()=>{
  const modal=read("recipes/ImportRecipeModal.vue");
  assert.doesNotMatch(modal,/shortcutCommand && shortcutCommand !==/);
  assert.match(modal,/hubController\?\.abort/);
});
test("重新部署保留其他路由参数，能力标签清除二级筛选",()=>{
  assert.match(read("recipes/RecipesPage.vue"),/delete query.deployRecipe/);
  assert.match(read("recipes/useRecipeFilters.ts"),/handlePickCapability[^}]+resetAllFilters\(\)/);
});
test("媒体调优变更由父组件接收，推理单位中文化",()=>{
  assert.doesNotMatch(read("deployments/MediaTuningFields.vue"),/v-model="modelValue\.|@click="modelValue\./);
  assert.match(tuning,/@update:model-value/);
  assert.doesNotMatch(read("deployments/ModelSpeedReadout.vue"),/token\/s/);
});
