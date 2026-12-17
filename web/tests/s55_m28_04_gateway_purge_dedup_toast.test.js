// 第 55 轮 M28-04 / X1-01 回归测试：网关密钥部分清理时不重复拼接跳过文案，且兼容后端跨模式 referenced_by_active_deployment 计数排除
import test from "node:test";
import assert from "node:assert/strict";
import * as vue from "vue";
import * as formatUtil from "../src/shared/utils/format.ts";
import { loadSfcSetup, makeFakeMutation } from "./s54-setup.js";

test("S55 M28-04：部分清理时后端 res.message 已含跳过说明，吐司标题与副标题不得重复拼接相同跳过文案", async () => {
  const scope = vue.effectScope();
  try {
    const notices = [];
    const ui = vue.reactive({
      privacyMask: false,
      notify(type, title, detail) {
        notices.push({ type, title, detail });
      }
    });
    const keysData = vue.ref({
      items: [
        // 跨模式活跃部署引用的停用普通密钥（后端 s55-gateway 实时填充 referenced_by_active_deployment: true）
        { id: "key-cross-mode-ref", name: "演练模式在线引用密钥", enabled: false, fixed_model: "", key_prefix: "sk-xmode", referenced_by_active_deployment: true },
        // 真正可清理的已停用普通密钥
        { id: "key-purgeable-1", name: "闲置旧密钥1", enabled: false, fixed_model: "", key_prefix: "sk-old1", referenced_by_active_deployment: false },
        { id: "key-purgeable-2", name: "闲置旧密钥2", enabled: false, fixed_model: "", key_prefix: "sk-old2", referenced_by_active_deployment: false }
      ]
    });
    const depsData = vue.ref({ items: [] });

    const props = vue.reactive({ open: true });
    const drawer = scope.run(() =>
      loadSfcSetup(
        "features/playground/GatewayKeysDrawer.vue",
        ["purgeableKeys", "disabledKeysCount", "skippedActiveDisabledCount", "cleanDisabledMutation"],
        {
          vue,
          "@tanstack/vue-query": {
            useMutation: makeFakeMutation(),
            useQuery: (opts) => {
              const key = vue.isRef(opts.queryKey) ? opts.queryKey.value : opts.queryKey;
              const k0 = Array.isArray(key) ? key[0] : key;
              if (k0 === "gateway-keys") {
                return { data: keysData, isLoading: vue.ref(false), isError: vue.ref(false), isFetching: vue.ref(false), refetch: async () => ({}) };
              }
              if (k0 === "recipe-deployments") {
                return { data: depsData, isLoading: vue.ref(false), isError: vue.ref(false), isFetching: vue.ref(false), refetch: async () => ({}) };
              }
              return { data: vue.ref(null), isLoading: vue.ref(false), isError: vue.ref(false), isFetching: vue.ref(false), refetch: async () => ({}) };
            },
            useQueryClient: () => ({
              invalidateQueries() {},
              setQueryData() {},
              cancelQueries: async () => {},
              removeQueries() {}
            })
          },
          "@/shared/api/deploymentList": { deploymentListQuery: () => ({ queryKey: ["recipe-deployments"], queryFn: async () => ({ items: [] }) }) },
          "@/shared/api/client": {
            ApiError: Error,
            apiFetch: async (url, opts) => {
              if (url === "/api/gateway/keys/disabled" && opts?.method === "DELETE") {
                // 真实后端 internal/domain/gateway/handler.go:259 的部分清理响应格式
                return {
                  ok: true,
                  deleted_count: 2,
                  skipped_active_count: 1,
                  message: "已安全清理 2 条已停用网关密钥，另有 1 条仍被在线部署引用已跳过保留"
                };
              }
              return {};
            }
          },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil,
          "./gatewayKeyPolicy": {
            normalizeAllowedModels: (v) => v,
            keyAllowedModels: () => [],
            keyScopes: () => [],
            formatKeyExpiry: () => "",
            isKeyExpired: () => false
          },
          "./useGatewayKeyEditor": {
            useGatewayKeyEditor: () => ({
              editingKey: vue.ref(null),
              latestIssuedKey: vue.ref(null),
              policyFormExpanded: vue.ref(false),
              startEditKey() {},
              resetCreateForm() {},
              cancelEdit() {}
            })
          }
        },
        {
          defineProps: () => props,
          defineEmits: () => () => {}
        }
      )
    );

    // 1. 当前模式 depsData 为空，但后端 referenced_by_active_deployment=true 仍须排除跨模式引用密钥，不残留假清理计数
    assert.equal(drawer.disabledKeysCount.value, 2);
    assert.equal(drawer.skippedActiveDisabledCount.value, 1);

    // 2. 清理完毕后只剩跨模式引用密钥时，清理按钮计数归零
    await drawer.cleanDisabledMutation.mutate();
    assert.equal(notices.length, 1);
    assert.equal(notices[0].type, "info");
    const combined = `${notices[0].title}\n${notices[0].detail || ""}`;
    const skipMatches = combined.match(/另有\s*1\s*条.*跳过保留/g) || [];
    assert.equal(
      skipMatches.length,
      1,
      `部分清理通知的标题与副标题不得重复出现相同的跳过说明，实际标题=「${notices[0].title}」副标题=「${notices[0].detail}」`
    );
    assert.doesNotMatch(notices[0].title, /跳过保留/, "部分清理吐司标题应简洁聚焦已清理条数，将跳过详情置于副标题避免重复");
    assert.match(notices[0].detail || "", /另有 1 条.*跳过保留/);

    // 模拟刷新后只剩跨模式引用停用密钥 -> disabledKeysCount 必须为 0
    keysData.value = {
      items: [
        { id: "key-cross-mode-ref", name: "演练模式在线引用密钥", enabled: false, fixed_model: "", key_prefix: "sk-xmode", referenced_by_active_deployment: true }
      ]
    };
    await vue.nextTick();
    assert.equal(drawer.disabledKeysCount.value, 0, "全部已停用普通密钥均被跨模式活跃部署引用时，可清理计数必须为 0 隐藏清理按钮");
  } finally {
    scope.stop();
  }
});
