// 第 54 轮 S53-P2-75 回归测试：总览页快捷扫描游离卡消费 errors/busy_accounts/warnings 且同步失效 accounts-summary
import test from "node:test";
import assert from "node:assert/strict";
import * as vue from "vue";
import * as formatUtil from "../src/shared/utils/format.ts";
import { loadSfcSetup, makeFakeMutation } from "./s54-setup.js";

test("S54 S53-P2-75：DashboardPage 游离卡扫描正确处理 errors/busy_accounts/warnings 并同时刷新 accounts-summary", async () => {
  const scope = vue.effectScope();
  try {
    const notices = [];
    const invalidatedKeys = [];
    let mockRes = {};
    const ui = vue.reactive({
      privacyMask: false,
      notify(type, title, detail) {
        notices.push({ type, title, detail });
      }
    });
    const dashboard = scope.run(() =>
      loadSfcSetup(
        "features/dashboard/DashboardPage.vue",
        ["scanOrphansMutation"],
        {
          vue,
          "vue-router": { useRouter: () => ({ push() {} }) },
          "@tanstack/vue-query": {
            useQuery: () => ({ data: vue.ref(undefined), isLoading: vue.ref(false), isError: vue.ref(false), isFetching: vue.ref(false), refetch: async () => ({}) }),
            useMutation: makeFakeMutation(),
            useQueryClient: () => ({
              invalidateQueries(opts) {
                invalidatedKeys.push(opts?.queryKey?.[0]);
              }
            })
          },
          "@/features/ledger/ledgerRecords": { resolvePoolBalanceCoverage: () => ({ partial: false, knownCount: 0, unknownCount: 0, label: "", detail: "" }) },
          "@/shared/api/deploymentList": { deploymentListQuery: () => ({ queryKey: ["recipe-deployments"], queryFn: async () => ({ items: [] }) }) },
          "@/shared/api/client": { apiFetch: async () => mockRes },
          "@/features/accounts/nodeRelease": { needsReleaseCheck: () => false },
          "@/features/accounts/remoteNode": { missingCloudReadings: () => false },
          "@/features/recipes/nodeSource": { isExclusivelyLocked: (n) => Boolean(n?.lock_holder?.trim()) },
          "@/shared/stores/draftStore": { useDraftStore: () => ({}) },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/preflightGrade": { normalizePreflightScore: () => 100, resolvePreflightGrade: () => ({}) }
        }
      )
    );

    // 1. 存在扫描错误 -> 必弹 error 且不报未发现游离计费实例
    notices.length = 0;
    invalidatedKeys.length = 0;
    mockRes = { scanned_accounts: 2, orphans_found: 0, busy_accounts: 0, errors: ["账号 A 接口超时"], warnings: [] };
    await dashboard.scanOrphansMutation.mutate();
    assert.equal(notices[0].type, "error", "扫描返回 errors 时必须弹出 error 通知");
    assert.doesNotMatch(notices[0].detail || "", /未发现游离计费实例/, "存在错误时不得误报未发现游离计费实例");
    assert.ok(invalidatedKeys.includes("pool-nodes"), "必须失效 pool-nodes 缓存");
    assert.ok(invalidatedKeys.includes("accounts-summary"), "必须同步失效 accounts-summary 账号计费缓存");

    // 2. 存在忙碌账号暂缓巡检 -> 必弹 info 且不报未发现游离计费实例
    notices.length = 0;
    mockRes = { scanned_accounts: 0, orphans_found: 0, busy_accounts: 2, errors: [], warnings: [] };
    await dashboard.scanOrphansMutation.mutate();
    assert.equal(notices[0].type, "info", "存在 busy_accounts 时必须弹出 info 通知");
    assert.match(notices[0].title + (notices[0].detail || ""), /暂缓|抢卡复核/, "必须明确告知有账号正在抢卡复核暂缓巡检");
    assert.doesNotMatch(notices[0].detail || "", /未发现游离计费实例/);

    // 3. 存在 warnings 未知型号人工核对警告 -> 必弹 info 且提示人工核对
    notices.length = 0;
    mockRes = { scanned_accounts: 2, orphans_found: 0, busy_accounts: 0, errors: [], warnings: ["存在未知显卡型号，请人工核对"] };
    await dashboard.scanOrphansMutation.mutate();
    assert.equal(notices[0].type, "info", "存在 warnings 时不得弹绿色 success");
    assert.match(notices[0].title + (notices[0].detail || ""), /警告|核对/, "必须提示存在待人工核对警告");

    // 4. 全部干净 -> 弹 success 未发现游离计费实例
    notices.length = 0;
    mockRes = { scanned_accounts: 3, orphans_found: 0, busy_accounts: 0, errors: [], warnings: [] };
    await dashboard.scanOrphansMutation.mutate();
    assert.equal(notices[0].type, "success");
    assert.match(notices[0].detail || "", /未发现游离计费实例/);
  } finally {
    scope.stop();
  }
});
