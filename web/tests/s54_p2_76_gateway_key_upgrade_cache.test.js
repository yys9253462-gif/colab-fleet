// 第 54 轮 S53-P2-76 回归测试：受限独立密钥放宽升级为普通密钥后必须失效 recipe-deployments 缓存
import test from "node:test";
import assert from "node:assert/strict";
import * as vue from "vue";
import * as formatUtil from "../src/shared/utils/format.ts";
import * as policyUtil from "../src/features/playground/gatewayKeyPolicy.ts";
import { flushMicrotasks, loadTs, makeFakeMutation } from "./s54-setup.js";

test("S54 S53-P2-76：带 fixed_mode 的独立密钥放宽升级为普通密钥（updated.fixed_mode 为空）后必须失效 recipe-deployments 缓存", async () => {
  const scope = vue.effectScope();
  try {
    const invalidated = [];
    const editorMod = loadTs("features/playground/useGatewayKeyEditor.ts", {
      vue,
      "@tanstack/vue-query": {
        useMutation: makeFakeMutation(),
        useQueryClient: () => ({
          invalidateQueries(opts) {
            invalidated.push(opts?.queryKey?.[0]);
          }
        })
      },
      "@/shared/api/client": {
        ApiError: Error,
        apiFetch: async () => ({
          id: "k-restricted",
          name: "已放宽的独立密钥",
          fixed_mode: "",
          fixed_model: "",
          allowed_models: [],
          scopes: ["inference"],
          rate_limit_rpm: 120
        })
      },
      "@/shared/stores/uiStore": { useUiStore: () => vue.reactive({ notify() {} }) },
      "@/shared/utils/format": formatUtil,
      "./gatewayKeyPolicy": policyUtil
    });

    const openRef = vue.ref(true);
    const editor = scope.run(() => editorMod.useGatewayKeyEditor(() => openRef.value, () => 1));

    // 开始编辑一把带有 fixed_mode="live" 和单模型限制的独立密钥
    editor.startEditKey({
      id: "k-restricted",
      name: "原受限独立密钥",
      enabled: true,
      fixed_mode: "live",
      fixed_model: "",
      allowed_models: ["qwen-32b"],
      scopes: ["inference"],
      rate_limit_rpm: 60,
      key_version: "v1"
    });
    // 管理员放宽模型限制升级为普通密钥
    editor.form.restrictModels = false;
    editor.form.allowedModels = [];
    editor.handlePolicySubmit();
    await flushMicrotasks();

    assert.ok(invalidated.includes("gateway-keys"), "必须失效 gateway-keys 缓存");
    assert.ok(
      invalidated.includes("recipe-deployments"),
      "带 fixed_mode 的独立密钥放宽升级为普通密钥后，即使后端返回 fixed_mode 为空也必须失效 recipe-deployments 缓存"
    );
  } finally {
    scope.stop();
  }
});
