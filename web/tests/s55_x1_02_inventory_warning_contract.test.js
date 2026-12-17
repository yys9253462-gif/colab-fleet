// 第 55 轮 X1-02 回归测试：InventoryWarning 直接使用 schema.generated.ts 的 UnlocatedWinner，彻底移除后端永不返回的幻影字段 claim_label
import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import * as vue from "vue";
import * as formatUtil from "../src/shared/utils/format.ts";
import { loadSfcSetup, makeFakeMutation, readSrc, renderSfcWithSetup } from "./s54-setup.js";

test("S55 X1-02：InventoryWarning 源码与测试夹具不得残留后端永不返回的 claim_label 字段，直接使用真实 UnlocatedWinner 契约", async () => {
  const compSrc = readSrc("features/accounts/InventoryWarning.vue");
  assert.doesNotMatch(compSrc, /claim_label/, "InventoryWarning.vue 不得残留后端 UnlocatedWinner 永不返回的 claim_label 引用");
  assert.doesNotMatch(compSrc, /type UnlocatedWinnerItem\s*=/, "InventoryWarning.vue 应直接使用 schema.generated.ts 的 UnlocatedWinner 类型");

  const s54TestSrc = readFileSync(new URL("./s54_p2_77_restart_review_alert.test.js", import.meta.url), "utf8");
  assert.doesNotMatch(s54TestSrc, /claim_label/, "s54_p2_77_restart_review_alert.test.js 夹具不得伪造后端绝不返回的 claim_label 字段");

  const scope = vue.effectScope();
  try {
    const ui = vue.reactive({ privacyMask: false });
    const props = vue.reactive({
      accounts: [{ id: "acc-peer-1", alias: "瑞典主号甲", inventory_warning: "" }],
      winners: [
        // 真实后端 owner_evidence.go:104-116 归一后的响应：endpoint 存线索说明、endpoint_is_label=true，无 claim_label
        {
          notice_id: "aud-recheck-real-1",
          endpoint: "未定位的 A100 创建请求",
          endpoint_is_label: true,
          account_id: "acc-peer-1",
          account_alias: "瑞典主号甲",
          source_type: "restart_peer_recheck",
          phase: "restart_peer_recheck",
          created_at: "2026-12-16T11:05:00Z"
        },
        // 真实端点场景：endpoint_is_label 为 false，按 <code> 展示真实端点且支持隐私模式隐藏
        {
          notice_id: "aud-recheck-real-2",
          endpoint: "m-s-real-ep-99",
          endpoint_is_label: false,
          account_id: "acc-peer-1",
          account_alias: "瑞典主号甲",
          source_type: "restart_stop_recheck",
          phase: "restart_stop_recheck",
          created_at: "2026-12-16T11:06:00Z"
        },
        // 空 endpoint 时即使混入未知多余字段 claim_label，也不得消费它，而是降级为「未定位到实例端点」
        {
          notice_id: "aud-recheck-empty",
          endpoint: "",
          endpoint_is_label: true,
          claim_label: "不应被消费的幻影字段",
          account_id: "acc-peer-1",
          account_alias: "瑞典主号甲",
          source_type: "restart_peer_recheck",
          created_at: "2026-12-16T11:07:00Z"
        }
      ]
    });
    const setup = scope.run(() =>
      loadSfcSetup(
        "features/accounts/InventoryWarning.vue",
        ["ui", "pending", "acknowledge"],
        {
          vue,
          "@tanstack/vue-query": {
            useMutation: makeFakeMutation(),
            useQueryClient: () => ({ invalidateQueries() {} })
          },
          "@/shared/api/client": { apiFetch: async () => ({}) },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil
        },
        {
          defineProps: () => props
        }
      )
    );

    const html = await renderSfcWithSetup("features/accounts/InventoryWarning.vue", { ...setup, ...props, ...formatUtil }, props);
    assert.match(html, /未定位的 A100 创建请求/, "真实 endpoint 线索说明必须正确展示");
    assert.match(html, /<code>m-s-real-ep-99<\/code>/, "真实端点必须以代码标签渲染");
    assert.doesNotMatch(html, /不应被消费的幻影字段/, "不得再消费后端永不返回的幻影字段 claim_label");
    assert.match(html, /未定位到实例端点/, "空 endpoint 应稳妥展示默认兜底说明");
  } finally {
    scope.stop();
  }
});
