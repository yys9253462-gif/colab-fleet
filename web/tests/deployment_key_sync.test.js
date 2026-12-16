import assert from "node:assert/strict";
import test from "node:test";
import { QueryClient } from "@tanstack/vue-query";
import { syncDeploymentKeys } from "../src/features/deployments/deploymentKeySync.ts";

function deployment(id, model, mode, key) {
  return {
    id, model_name: model, mode, status: "running", fixed_model_key: false,
    gateway_access: {
      protocol: "openai-chat", base_url: "https://example.invalid/" + id,
      api_key: key, api_key_id: "id-" + key, api_key_prefix: "prefix-" + key,
      curl_example: "curl " + key, python_example: "python " + key, client_presets: [{ key }]
    }
  };
}

test("固定、重签与关闭立即更新近期和活跃列表，保留每张卡的地址，隔离模型及运行模式", async () => {
  const client = new QueryClient();
  const first = deployment("a", "demo/M", "live", "demo-one");
  const second = deployment("b", "demo/M", "live", "demo-two");
  const others = [deployment("c", "demo/Other", "live", "other"), deployment("d", "demo/M", "simulation", "sim")];
  const recent = ["recipe-deployments", { limit: 100 }];
  const active = ["recipe-deployments", { limit: 200, status: "active" }];
  const gateway = ["gateway-keys"];
  client.setQueryData(gateway, { items: [{ raw_key: "demo-two" }] });
  client.setQueryData(recent, { items: [first, ...others] });
  client.setQueryData(active, { items: [second, ...others] });
  const row = key => client.getQueryData(key).items[0];
  await syncDeploymentKeys(client, { ...first, fixed_model_key: true });
  assert.equal(row(recent).fixed_model_key, true);
  assert.equal(row(active).gateway_access.api_key, "demo-one");
  assert.equal(row(active).gateway_access.base_url, second.gateway_access.base_url);
  assert.equal(client.getQueryData(gateway), undefined);
  assert.ok(!JSON.stringify(row(active)).includes("demo-two"));
  const rotated = deployment("b", "demo/M", "live", "demo-rotated");
  await syncDeploymentKeys(client, { ...rotated, fixed_model_key: true });
  for (const key of [recent, active]) {
    assert.equal(row(key).gateway_access.api_key, "demo-rotated");
    assert.ok(!JSON.stringify(row(key)).includes("demo-one"));
    assert.deepEqual(client.getQueryData(key).items.slice(1), others);
  }
  await syncDeploymentKeys(client, rotated, true);
  assert.equal(row(active).fixed_model_key, false);
  assert.equal(row(active).gateway_access.api_key, "demo-rotated");
  assert.equal(row(recent).fixed_model_key, false);
  assert.ok(!JSON.stringify(row(recent)).includes("demo-rotated"));
  client.clear();
});

test("同步共享密钥的确认版本及不可用原因，关闭共享后清空其余显卡的旧版本", async () => {
  const client = new QueryClient();
  const list = ["recipe-deployments", { limit: 100 }];
  const source = deployment("first", "demo/M", "live", "shared");
  const other = deployment("second", "demo/M", "live", "unshared");
  other.gateway_access.key_version = "stale";
  other.gateway_access.key_unavailable_reason = "旧原因";
  source.gateway_access.key_version = "latest";
  client.setQueryData(list, { items: [other] });
  const access = () => client.getQueryData(list).items[0].gateway_access;
  await syncDeploymentKeys(client, { ...source, fixed_model_key: true });
  assert.equal(access().key_version, "latest");
  assert.equal(access().key_unavailable_reason, undefined);
  await syncDeploymentKeys(client, source, true);
  assert.equal(access().key_version, undefined);
  client.clear();
});

test("重配后在列表刷新前清除旧部署及网关缓存，禁止沿用旧模型密钥", async () => {
  const client = new QueryClient();
  const list = ["recipe-deployments", { limit: 100 }];
  const source = deployment("first", "demo/M", "live", "before");
  const other = deployment("second", "demo/M", "live", "before");
  const replacement = deployment("new", "demo/N", "live", "after");
  client.setQueryData(list, { items: [source, other], running_count: 2 });
  client.setQueryData(["gateway-keys"], { items: [{ raw_key: "before" }] });
  await syncDeploymentKeys(client, replacement, false, [source.id]);
  const [old, unaffected] = client.getQueryData(list).items;
  assert.equal(old.status, "stopped");
  assert.equal(old.gateway_access, undefined);
  assert.deepEqual(unaffected, other);
  assert.equal(client.getQueryData(["gateway-keys"]), undefined);
  client.clear();
});
