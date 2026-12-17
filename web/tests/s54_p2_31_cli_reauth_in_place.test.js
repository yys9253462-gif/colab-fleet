// 第 54 轮 S53-P2-31 回归测试：CLI 重授权透传 reauthorize_account_id、支持原地刷新并处理 409 邮箱不匹配
import test from "node:test";
import assert from "node:assert/strict";
import * as vue from "vue";
import * as formatUtil from "../src/shared/utils/format.ts";
import { FakeApiError, loadSfcSetup, loadTs, readSrc } from "./s54-setup.js";

function makeMemoryStorage() {
  const map = new Map();
  return {
    getItem: (k) => (map.has(k) ? map.get(k) : null),
    setItem: (k, v) => map.set(k, String(v)),
    removeItem: (k) => map.delete(k),
    invalidateMemoryKey: () => {}
  };
}

test("S54 S53-P2-31：CLIAccountModal 重授权创建环境时透传 reauthorize_account_id，409 邮箱不匹配时清草稿", async () => {
  const safeLocal = makeMemoryStorage();
  const safeSession = makeMemoryStorage();
  const pendingMod = loadTs("shared/utils/pendingOAuth.ts", {
    "./safeStorage": { safeLocal, safeSession }
  });
  const envId = "cli-abcdef0123456789abcdef0123456789";
  const expiresAt = new Date(Date.now() + 10 * 60_000).toISOString();
  const validAuthUrl =
    "https://accounts.google.com/o/oauth2/v2/auth?response_type=code&client_id=cid&scope=email&redirect_uri=http%3A%2F%2F127.0.0.1%3A8080%2Fcb";

  const createBodies = [];
  let failCodeWithMismatch = false;
  const mountModal = (reauthorizeAccount) => {
    const props = vue.reactive({ open: true, autoResume: false, reauthorizeAccount });
    const ui = vue.reactive({ privacyMask: false, notices: [], notify(t, m) { this.notices.push({ t, m }); } });
    const emitted = [];
    const modal = loadSfcSetup(
      "features/accounts/CLIAccountModal.vue",
      ["alias", "environment", "authUrl", "authCode", "feedback", "submit"],
      {
        vue: { ...vue, onMounted: () => {}, onBeforeUnmount: () => {} },
        "@/shared/utils/safeStorage": { safeLocal, safeSession },
        "@/shared/api/client": {
          ApiError: FakeApiError,
          apiFetch: async (url, opts) => {
            if (url === "/api/accounts/cli/environments") {
              createBodies.push(opts?.body);
              return {
                environment_id: envId,
                expires_at: expiresAt,
                terminal_command: `colab-nexus cli-login --environment ${envId}`
              };
            }
            if (String(url).endsWith("/login/start")) {
              return { status: "waiting", auth_url: validAuthUrl };
            }
            if (String(url).endsWith("/login/code")) {
              if (failCodeWithMismatch) {
                throw new FakeApiError(409, "登录邮箱与目标账号不一致，已清理临时环境，请重新创建");
              }
              return {
                status: "registered",
                account_id: reauthorizeAccount?.id || "acc-new",
                message: "已原地重新授权，保留余额与在线显卡"
              };
            }
            return { status: "pending", login_revision: 0 };
          }
        },
        "@/shared/stores/uiStore": { useUiStore: () => ui },
        "@/shared/utils/format": formatUtil,
        "@/shared/utils/pendingOAuth": pendingMod
      },
      {
        defineProps: () => props,
        defineEmits: () => (e, ...a) => emitted.push([e, ...a]),
        window: {
          setTimeout: () => 1,
          clearTimeout: () => {},
          setInterval: () => 1,
          clearInterval: () => {},
          addEventListener: () => {},
          removeEventListener: () => {}
        },
        document: { hidden: true, addEventListener: () => {}, removeEventListener: () => {} }
      }
    );
    return { modal, ui, emitted };
  };

  const scope = vue.effectScope();
  try {
    // 1. 重授权模式透传 reauthorize_account_id
    const acc = { id: "acc-live-1", alias: "持卡主号", email: "main@example.invalid", cli_managed: true };
    const { modal, emitted } = scope.run(() => mountModal(acc));
    await modal.submit();
    assert.equal(createBodies.length, 1);
    assert.equal(createBodies[0].reauthorize_account_id, "acc-live-1", "重授权创建 CLI 环境必须按契约透传 reauthorize_account_id");

    // 2. 邮箱不匹配 409 时必须清空旧环境与草稿
    failCodeWithMismatch = true;
    modal.authCode.value = "4/0A-wrong-email-code";
    await modal.submit();
    assert.equal(modal.environment.value, null, "遇 409「请重新创建」错误必须清空在途环境");
    assert.equal(safeLocal.getItem("nexus_v2_pending_cli_environment"), null, "遇 409「请重新创建」必须清除旧草稿");

    // 3. 重新发起并成功原地完成重授权
    failCodeWithMismatch = false;
    await modal.submit();
    modal.authCode.value = "4/0A-valid-code";
    await modal.submit();
    assert.ok(emitted.some(([e]) => e === "completed"), "原地重授权返回 registered 后必须触发 completed 刷新账号列表");
    assert.ok(emitted.some(([e, v]) => e === "update:open" && v === false), "原地重授权完成后必须关闭弹窗");

    // 4. 新建账号不携带 reauthorize_account_id
    const { modal: mNew } = scope.run(() => mountModal(null));
    mNew.alias.value = "全新账号";
    await mNew.submit();
    assert.equal(createBodies[createBodies.length - 1].reauthorize_account_id, undefined, "新建账号不得误传 reauthorize_account_id");
  } finally {
    scope.stop();
  }

  // 5. 重授权说明文案反映支持原地刷新，不再引导删号重绑
  const modalSrc = readSrc("features/accounts/CLIAccountModal.vue");
  assert.doesNotMatch(modalSrc, /删除旧条目再完成重新绑定/, "支持原地刷新后不得再误导用户删除旧账号重绑");
  assert.match(modalSrc, /原地刷新|原地重新授权/, "重授权指引需明确告知支持原地刷新凭据");
});
