import assert from "node:assert/strict";
import test from "node:test";
import { readFileSync } from "node:fs";
import * as nodeSource from "../src/features/recipes/nodeSource.ts";

const wizard = readFileSync(new URL("../src/features/recipes/DeployWizardModal.vue", import.meta.url), "utf8");
const page = readFileSync(new URL("../src/features/recipes/RecipesPage.vue", import.meta.url), "utf8");

test("S53 P1-37：自动预选跳过被独占锁定的显卡，没有未加锁的可用卡时保持未选中", () => {
  const { pickDefaultDeployNode, isExclusivelyLocked } = nodeSource;
  assert.equal(typeof pickDefaultDeployNode, "function", "缺少统一的自动选卡函数");
  const locked = { id: "locked", lock_holder: "agent-1" };
  const blank = { id: "blank", lock_holder: "  " };
  const free = { id: "free" };
  assert.equal(isExclusivelyLocked(locked), true);
  assert.equal(isExclusivelyLocked(blank), false);
  assert.equal(pickDefaultDeployNode([locked, free], () => true)?.id, "free");
  assert.equal(pickDefaultDeployNode([locked], () => true), undefined);
  assert.equal(pickDefaultDeployNode([blank, free], n => n.id === "free")?.id, "free");
});

test("S53 P1-37：部署向导与模型广场的自动选卡、标签和手动强选都识别独占锁", () => {
  const idleFit = wizard.match(/const idleFitNode = computed\(\(\) => onlineNodes\.value\.find\(n =>[\s\S]*?\)\);/);
  assert.ok(idleFit && idleFit[0].includes("isExclusivelyLocked(n)"), "空闲适配卡未排除独占锁节点");
  assert.match(wizard, /pickDefaultDeployNode\(nodes,/, "兜底自动选卡未走统一函数");
  assert.match(wizard, /\[已独占\]/, "下拉选项未标注独占锁");
  assert.match(wizard, /v-model="confirmLockedNode"/, "手动强选独占锁显卡缺少二次确认");
  assert.match(page, /\[已独占\]/, "模型广场显卡标签未标注独占锁");
  assert.match(page, /isExclusivelyLocked\(node\)/, "模型广场参考卡排序未考虑独占锁");
});
