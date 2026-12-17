// 第 54 轮 P2-04 回归测试：网关密钥抽屉批量清理排除仍被活跃部署引用的停用普通密钥，并说明跳过原因
import test from "node:test";
import assert from "node:assert/strict";
import * as vue from "vue";
import * as formatUtil from "../src/shared/utils/format.ts";
import { loadSfcSetup, makeFakeMutation } from "./s54-setup.js";

test("S54 P2-04：GatewayKeysDrawer 批量清理计数排除活跃部署引用密钥，且删除 0 条跳过时给出原因提示", async () => {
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
        // 1. 已停用普通密钥，但仍被在线部署引用（通过 deploymentsQuery.gateway_access.api_key_id 匹配）
        { id: "key-active-ref", name: "在线模型独占密钥", enabled: false, fixed_model: "", key_prefix: "sk-act" },
        // 2. 已停用普通密钥，后端直接标记 referenced_by_active_deployment: true
        { id: "key-flag-ref", name: "后端标记活跃引用密钥", enabled: false, fixed_model: "", key_prefix: "sk-flg", referenced_by_active_deployment: true },
        // 3. 已停用普通密钥，无任何活跃部署引用 -> 唯一真正可清理的密钥
        { id: "key-purgeable", name: "可安全清理的旧密钥", enabled: false, fixed_model: "", key_prefix: "sk-old" },
        // 4. 固定密钥 -> 不可清理
        { id: "key-fixed", name: "固定密钥", enabled: false, fixed_model: "qwen-32b", key_prefix: "sk-fix" }
      ]
    });
    const depsData = vue.ref({
      items: [
        { id: "dep-1", status: "running", model_name: "qwen-32b", gateway_access: { api_key_id: "key-active-ref" } }
      ]
    });
    let deleteRes = { ok: true, deleted_count: 0, skipped_active_count: 2, message: "已安全清理 0 条已停用网关密钥" };

    const props = vue.reactive({ open: true });
    const drawer = scope.run(() =>
      loadSfcSetup(
        "features/playground/GatewayKeysDrawer.vue",
        ["purgeableKeys", "disabledKeysCount", "cleanDisabledMutation"],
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
              if (url === "/api/gateway/keys/disabled" && opts?.method === "DELETE") return deleteRes;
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

    // 1. 计数必须排除两把仍被活跃部署引用的停用普通密钥，仅统计真正可清理的 1 条
    assert.equal(drawer.disabledKeysCount.value, 1, "批量清理计数必须排除被活跃部署引用的已停用普通密钥");
    assert.deepEqual(drawer.purgeableKeys.value.map((k) => k.id), ["key-purgeable"]);

    // 2. 若后端返回 deleted_count=0 且存在跳过（skipped_active_count > 0），不得弹绿色 success
    await drawer.cleanDisabledMutation.mutate();
    assert.equal(notices.length, 1);
    assert.notEqual(notices[0].type, "success", "实际清理 0 条且存在活跃部署跳过时不得弹出绿色成功提示");
    assert.match(notices[0].title + (notices[0].detail || ""), /活跃部署|在线部署|跳过/, "应向管理员解释跳过清理的原因");
  } finally {
    scope.stop();
  }
});

test("S54 REV4-08：部分清理时优先使用后端 skipped_active_count，缺省时回退 mutate 前捕获的跳过计数且抗刷新竞态", async () => {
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
        { id: "key-active-ref", name: "在线模型独占密钥", enabled: false, fixed_model: "", key_prefix: "sk-act" },
        { id: "key-purgeable", name: "可安全清理的旧密钥", enabled: false, fixed_model: "", key_prefix: "sk-old" }
      ]
    });
    const depsData = vue.ref({
      items: [
        { id: "dep-1", status: "running", model_name: "qwen-32b", gateway_access: { api_key_id: "key-active-ref" } }
      ]
    });
    let nextDeleteHandler = async () => ({ ok: true, deleted_count: 1, message: "已清理 1 条已停用密钥" });

    const props = vue.reactive({ open: true });
    const drawer = scope.run(() =>
      loadSfcSetup(
        "features/playground/GatewayKeysDrawer.vue",
        ["skippedActiveDisabledCount", "cleanDisabledMutation", "handleConfirmCleanDisabled"],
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
              if (url === "/api/gateway/keys/disabled" && opts?.method === "DELETE") return nextDeleteHandler();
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

    // 1. 场景一：后端未返回 skipped_active_count 且请求在途期间列表缓存刷新清空，仍应按 mutate 前捕获的 1 条跳过走提示分支
    assert.equal(drawer.skippedActiveDisabledCount.value, 1);
    nextDeleteHandler = async () => {
      // 模拟在途刷新导致列表暂时变化，验证 mutate 前已捕获跳过数
      depsData.value = { items: [] };
      return { ok: true, deleted_count: 1, message: "已清理 1 条已停用密钥" };
    };
    await drawer.cleanDisabledMutation.mutate();
    assert.equal(notices.length, 1);
    assert.equal(notices[0].type, "info", "部分清理+部分跳过必须给出提示而非纯成功");
    assert.match(notices[0].detail || "", /另有 1 条.*跳过保留/, "未返回 skipped_active_count 时必须回退 mutate 前捕获计数");

    // 2. 场景二：后端显式返回 skipped_active_count=2（覆盖跨模式引用），优先采用后端权威计数
    notices.length = 0;
    nextDeleteHandler = async () => ({
      ok: true,
      deleted_count: 1,
      skipped_active_count: 2,
      message: "已清理 1 条已停用密钥"
    });
    await drawer.cleanDisabledMutation.mutate();
    assert.equal(notices.length, 1);
    assert.equal(notices[0].type, "info");
    assert.match(notices[0].detail || "", /另有 2 条.*跳过保留/, "应优先采用后端权威 skipped_active_count");

    // 3. 场景三：当前模式前端可见跳过数为 0，但跨模式后端返回 deleted_count=0 且 skipped_active_count=1
    notices.length = 0;
    assert.equal(drawer.skippedActiveDisabledCount.value, 0);
    nextDeleteHandler = async () => ({
      ok: true,
      deleted_count: 0,
      skipped_active_count: 1,
      message: "已清理 0 条已停用密钥"
    });
    await drawer.cleanDisabledMutation.mutate();
    assert.equal(notices.length, 1);
    assert.equal(notices[0].type, "info");
    assert.match(notices[0].detail || "", /已跳过 1 条/, "跨模式活跃引用跳过 1 条时必须解释跳过原因");

    // 4. 场景四：前端旧缓存曾显示 1 条跳过，但后端权威返回 skipped_active_count=0（部署刚停服且已全部清理）-> 应信任后端弹绿色成功
    notices.length = 0;
    depsData.value = {
      items: [{ id: "dep-1", status: "running", model_name: "qwen-32b", gateway_access: { api_key_id: "key-active-ref" } }]
    };
    assert.equal(drawer.skippedActiveDisabledCount.value, 1);
    nextDeleteHandler = async () => ({
      ok: true,
      deleted_count: 2,
      skipped_active_count: 0,
      message: "已清理 2 条已停用密钥"
    });
    await drawer.cleanDisabledMutation.mutate();
    assert.equal(notices.length, 1);
    assert.equal(notices[0].type, "success", "后端权威返回 skipped_active_count=0 时不应误报存在跳过");

    // 5. 场景五：确认按钮触发 handleConfirmCleanDisabled 同步在 mutate 前捕获快照，无 skipped_active_count 时同样命中部分跳过提示
    notices.length = 0;
    nextDeleteHandler = async () => {
      depsData.value = { items: [] };
      return { ok: true, deleted_count: 1, message: "已清理 1 条已停用密钥" };
    };
    drawer.handleConfirmCleanDisabled();
    await new Promise((r) => setImmediate(r));
    assert.equal(notices.length, 1);
    assert.equal(notices[0].type, "info");
    assert.match(notices[0].detail || "", /另有 1 条.*跳过保留/);
  } finally {
    scope.stop();
  }
});
