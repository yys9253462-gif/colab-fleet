import assert from "node:assert/strict";
import test from "node:test";
import { readFileSync } from "node:fs";

const read = (name) => readFileSync(new URL("../src/features/" + name, import.meta.url), "utf8");

const drawer = read("playground/GatewayKeysDrawer.vue");
const form = read("playground/GatewayKeyPolicyForm.vue");
test("模型白名单移除图标已注册，签发说明与密钥存档一致", () => {
  assert.match(form, /import \{[^}]*\bX\b[^}]*\} from "lucide-vue-next"/);
});
test("签发说明与密钥存档一致", () => {
  assert.doesNotMatch(form + read("playground/useGatewayKeyEditor.ts"), /仅本次可见|仅存储不可逆/);
});
test("网关成功率为百分数，保留 0.5% 和 1%", () => {
  const expression = drawer.match(/{{ ([^{}]*m\.success_rate[^{}]*) }}%/)?.[1];
  assert.ok(expression);
  for (const rate of [0,0.5,1,99.9,100])
    assert.equal(Function("m", "return "+expression)({success_rate:rate}),rate.toFixed(1));
});
test("活跃部署由服务端筛选，避免最近 50 条全为历史", () => {
  for (const name of ["playground/GatewayKeysDrawer","training/TrainingPage","playground/PlaygroundPage","recipes/RecipesPage"])
    assert.match(read(name+".vue"), /deploymentListQuery\(\{ status: "active", limit: 200 \}\)/);
});
test("隐私开关保护可见密钥，复制仍使用原值", () => {
  for (const name of ["playground/GatewayKeysDrawer","playground/GatewayKeyPolicyForm","playground/PlaygroundPage","recipes/DeploySuccessView","deployments/ClientConnectDrawer","deployments/DeploymentCard"]) {
    const source = read(name+".vue");
    assert.match(source, /privacyMask/);
    assert.doesNotMatch(source, /:title="(?:k.raw_key|editingKey.raw_key|resolvedApiKey|activeApiKey|plainKeyChip)|{{ (?:latestIssuedKey.raw_key|editingKey.raw_key|k.raw_key|activeApiKey|deployment.gateway_access.api_key|plainKeyChip)/);
  }
  assert.match(drawer, /:text="k.raw_key"/);
});
test("直达使用部署专属密钥，最新重签结果优先", () => {
  assert.match(read("deployments/DeploymentsPage.vue"), /apiKey: freshKeyMap\[dep.id\] \|\| dep.gateway_access\?\.api_key/);
  assert.match(read("recipes/RecipesPage.vue"), /apiKey: first.gateway_access\?\.api_key/);
});
test("调用明细由后端按密钥筛选后分页", () => {
  assert.match(read("playground/GatewayRequestsTab.vue"), /qs.set\("key_id", keyIdFilter.value\)/);
});
