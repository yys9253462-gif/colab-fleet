// 第 54 轮 S53-P2-74 回归测试：CLI 重授权草稿绑定目标账号归属，重开不丢环境且不污染新建或其他账号弹窗
import test from "node:test";
import assert from "node:assert/strict";
import * as vue from "vue";
import * as formatUtil from "../src/shared/utils/format.ts";
import { flushMicrotasks, loadSfcSetup, loadTs, makeFakeMutation } from "./s54-setup.js";

function makeMemoryStorage() {
  const map = new Map();
  return {
    getItem: (k) => (map.has(k) ? map.get(k) : null),
    setItem: (k, v) => map.set(k, String(v)),
    removeItem: (k) => map.delete(k),
    invalidateMemoryKey: () => {}
  };
}

test("S54 S53-P2-74：重授权写入带目标账号归属的草稿，重开恢复同账号在途环境且绝不污染新建弹窗", async () => {
  const safeLocal = makeMemoryStorage();
  const safeSession = makeMemoryStorage();
  const pendingMod = loadTs("shared/utils/pendingOAuth.ts", {
    "./safeStorage": { safeLocal, safeSession }
  });
  const envId = "cli-0123456789abcdef0123456789abcdef";
  const expiresAt = new Date(Date.now() + 10 * 60_000).toISOString();
  const validAuthUrl =
    "https://accounts.google.com/o/oauth2/v2/auth?response_type=code&client_id=cid&scope=email&redirect_uri=http%3A%2F%2F127.0.0.1%3A8080%2Fcb";

  const mountModal = (reauthorizeAccount) => {
    const props = vue.reactive({ open: true, autoResume: false, reauthorizeAccount });
    const ui = vue.reactive({ privacyMask: false, notify() {} });
    const modal = loadSfcSetup(
      "features/accounts/CLIAccountModal.vue",
      ["alias", "environment", "authUrl", "submit", "restore"],
      {
        vue: { ...vue, onMounted: () => {}, onBeforeUnmount: () => {} },
        "@/shared/utils/safeStorage": { safeLocal, safeSession },
        "@/shared/api/client": {
          ApiError: Error,
          apiFetch: async (url) => {
            if (url === "/api/accounts/cli/environments") {
              return {
                environment_id: envId,
                expires_at: expiresAt,
                terminal_command: `colab-nexus cli-login --environment ${envId}`
              };
            }
            if (String(url).endsWith("/login/start")) {
              return { status: "waiting", auth_url: validAuthUrl };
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
        defineEmits: () => () => {},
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
    return { modal, props };
  };

  const scope = vue.effectScope();
  try {
    // 1. 为账号 A 发起重新授权，创建在途环境
    const accA = { id: "acc-a", alias: "瑞典A号", email: "a@example.invalid", cli_managed: true };
    const accB = { id: "acc-b", alias: "瑞典B号", email: "b@example.invalid", cli_managed: true };
    const { modal: m1 } = scope.run(() => mountModal(accA));
    await m1.submit();

    const stored = JSON.parse(safeLocal.getItem("nexus_v2_pending_cli_environment") || "null");
    assert.ok(stored, "重授权创建环境后应保存草稿");
    assert.equal(stored.reauthorize_account_id, "acc-a", "重授权草稿必须记录目标账号归属 reauthorize_account_id");

    // 2. hasPendingCLI 不应把定向重授权草稿误判为无归属新建账号草稿
    assert.equal(pendingMod.hasPendingCLI(), false, "重授权草稿不应触发新建账号弹窗自动恢复");

    // 3. 打开新建账号弹窗（reauthorizeAccount=null）-> 绝不恢复账号 A 的重授权环境，也不误删草稿
    const { modal: mCreate } = scope.run(() => mountModal(null));
    assert.equal(mCreate.environment.value, null, "新建账号弹窗不得被重授权草稿污染");
    assert.equal(mCreate.alias.value, "", "新建账号弹窗别名应保持空白");
    assert.ok(safeLocal.getItem("nexus_v2_pending_cli_environment"), "打开新建弹窗不得误删账号 A 的在途重授权草稿");

    // 4. 打开账号 B 的重新授权弹窗 -> 不得错用账号 A 的在途环境
    const { modal: mB } = scope.run(() => mountModal(accB));
    assert.equal(mB.environment.value, null, "账号 B 的重授权弹窗不得误恢复账号 A 的环境");
    assert.equal(mB.alias.value, "瑞典B号");

    // 5. 重新打开账号 A 的重新授权弹窗 -> 必须恢复在途环境
    const { modal: mAReopen } = scope.run(() => mountModal(accA));
    assert.equal(mAReopen.environment.value?.environment_id, envId, "关闭重开同一账号重授权弹窗必须恢复在途环境");
  } finally {
    scope.stop();
  }
});

test("S54 REV4-05：AccountsPage 自动恢复命令行授权弹窗具备一次性防重，手动关闭后列表刷新不重弹，草稿变更或登出后重置", async () => {
  const safeLocal = makeMemoryStorage();
  const safeSession = makeMemoryStorage();
  const pendingMod = loadTs("shared/utils/pendingOAuth.ts", {
    "./safeStorage": { safeLocal, safeSession }
  });
  const loginMarker = pendingMod.currentLoginMarker();
  const writeDraft = (envId, reauthId = "") => {
    const payload = {
      environment_id: envId,
      expires_at: new Date(Date.now() + 10 * 60_000).toISOString(),
      alias: "测试原生号",
      login: loginMarker,
      commandStyle: "path"
    };
    if (reauthId) payload.reauthorize_account_id = reauthId;
    safeLocal.setItem("nexus_v2_pending_cli_environment", JSON.stringify(payload));
  };

  const accA = { id: "acc-a", alias: "瑞典A号", email: "a@example.invalid", cli_managed: true, cli_web_oauth: false };
  const accountsData = vue.ref({ mode: "live", items: [] });
  const listeners = new Map();
  const fakeWindow = {
    addEventListener(name, fn) {
      listeners.set(name, fn);
    },
    removeEventListener(name) {
      listeners.delete(name);
    }
  };
  const mountedHooks = [];
  const ui = vue.reactive({ privacyMask: false, notify() {}, openQuotaCalc() {} });

  // 预先存在定向重授权草稿，但账号列表尚未拉回
  const env1 = "cli-11111111111111111111111111111111";
  writeDraft(env1, "acc-a");

  const scope = vue.effectScope();
  try {
    const page = scope.run(() =>
      loadSfcSetup(
        "features/accounts/AccountsPage.vue",
        ["cliAccountOpen", "cliReauthorizeAccount", "openCLIModal"],
        {
          vue: {
            ...vue,
            onMounted: (fn) => mountedHooks.push(fn),
            onUnmounted: () => {}
          },
          "vue-router": {
            useRoute: () => ({ query: {}, path: "/accounts", hash: "" }),
            useRouter: () => ({ push() {}, replace() {} })
          },
          "@tanstack/vue-query": { useMutation: makeFakeMutation() },
          "@/shared/lazyModule": { lazyModule: (_n, fn) => fn },
          "@/shared/api/client": { apiFetch: async () => ({}) },
          "@/shared/stores/draftStore": { useDraftStore: () => ({ setRacerDraft() {} }) },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/pendingOAuth": pendingMod,
          "../racer/racerAccounts": { isAccountCooling: () => false },
          "./gpuEligibility": { gpuEligibility: () => ({}), preferredRaceTier: () => "" },
          "./manualSync": { setSyncDeadline() {}, syncWaitSeconds: () => 0 },
          "./poolQueries": {
            syncAllKey: ["sync-all"],
            useAccountSync: () => ({ syncingAccountIds: vue.ref(new Set()), syncAccount() {}, syncingAll: vue.ref(false) }),
            useAccountSummary: () => ({ data: accountsData, isLoading: vue.ref(false), isError: vue.ref(false), isFetching: vue.ref(false), refetch() {} }),
            useInvalidatePoolData: () => () => {}
          }
        },
        { window: fakeWindow }
      )
    );
    mountedHooks.forEach((fn) => fn());

    // 1. 列表为空时尚未找到目标账号，不应弹出
    assert.equal(page.cliAccountOpen.value, false, "未加载到重授权目标账号前不应提前弹出");

    // 2. 首次加载含 acc-a 的列表 -> 自动弹出一次
    accountsData.value = { mode: "live", items: [{ ...accA }] };
    await vue.nextTick();
    assert.equal(page.cliAccountOpen.value, true, "首次加载匹配账号时应自动恢复重授权弹窗");
    assert.equal(page.cliReauthorizeAccount.value?.id, "acc-a");

    // 3. 管理员手动关闭弹窗后，账号列表多次刷新（新数组引用）不得反复重弹
    page.cliAccountOpen.value = false;
    await vue.nextTick();
    accountsData.value = { mode: "live", items: [{ ...accA }] };
    await vue.nextTick();
    assert.equal(page.cliAccountOpen.value, false, "手动关闭定向重授权弹窗后，列表刷新不得反复强行弹回");

    accountsData.value = { mode: "live", items: [{ ...accA }] };
    await vue.nextTick();
    assert.equal(page.cliAccountOpen.value, false, "再次刷新列表仍须保持关闭");

    // 4. 清除草稿后再手动打开新建弹窗并生成新草稿 env2，随后手动关闭 -> 刷新列表同样不得重弹
    safeLocal.removeItem("nexus_v2_pending_cli_environment");
    accountsData.value = { mode: "live", items: [{ ...accA }] };
    await vue.nextTick();

    page.openCLIModal(null);
    await vue.nextTick();
    const env2 = "cli-22222222222222222222222222222222";
    writeDraft(env2);
    page.cliAccountOpen.value = false;
    await vue.nextTick();

    accountsData.value = { mode: "live", items: [{ ...accA }] };
    await vue.nextTick();
    assert.equal(page.cliAccountOpen.value, false, "手动打开生成新建草稿并关闭后，列表刷新不得强行弹回");

    // 5. 产生全新草稿环境 env3 后，防重自动失效并允许恢复一次，关闭后不再重弹
    const env3 = "cli-33333333333333333333333333333333";
    writeDraft(env3);
    accountsData.value = { mode: "live", items: [{ ...accA }] };
    await vue.nextTick();
    assert.equal(page.cliAccountOpen.value, true, "草稿切换为全新环境编号后应重新允许自动恢复一次");
    page.cliAccountOpen.value = false;
    await vue.nextTick();
    accountsData.value = { mode: "live", items: [{ ...accA }] };
    await vue.nextTick();
    assert.equal(page.cliAccountOpen.value, false, "新草稿关闭后列表刷新不得重弹");

    // 6. 登出/切换登录事件触发后应重置防重标志
    listeners.get(pendingMod.loginChangedEvent)?.();
    await flushMicrotasks();
    accountsData.value = { mode: "live", items: [{ ...accA }] };
    await vue.nextTick();
    assert.equal(page.cliAccountOpen.value, true, "登录会话切换重置防重后，同草稿若仍有效可重新恢复一次");
  } finally {
    scope.stop();
  }
});

test("S54 REV4-06：跨标签 StorageEvent 触发 syncPending 时归属不同不得清空当前活跃授权状态，同归属才同步覆盖或清理", async () => {
  const safeLocal = makeMemoryStorage();
  const safeSession = makeMemoryStorage();
  const pendingMod = loadTs("shared/utils/pendingOAuth.ts", {
    "./safeStorage": { safeLocal, safeSession }
  });
  const loginMarker = pendingMod.currentLoginMarker();
  const expiresAt = new Date(Date.now() + 10 * 60_000).toISOString();
  const validAuthUrl =
    "https://accounts.google.com/o/oauth2/v2/auth?response_type=code&client_id=cid&scope=email&redirect_uri=http%3A%2F%2F127.0.0.1%3A8080%2Fcb";
  const fakeLocalStorage = {};

  const mountTabModal = (reauthorizeAccount, envIdToCreate) => {
    const props = vue.reactive({ open: true, autoResume: false, reauthorizeAccount });
    const ui = vue.reactive({ privacyMask: false, notify() {} });
    const modal = loadSfcSetup(
      "features/accounts/CLIAccountModal.vue",
      ["alias", "environment", "authUrl", "authCode", "showTerminalFallback", "submit", "syncPending"],
      {
        vue: { ...vue, onMounted: () => {}, onBeforeUnmount: () => {} },
        "@/shared/utils/safeStorage": { safeLocal, safeSession },
        "@/shared/api/client": {
          ApiError: Error,
          apiFetch: async (url) => {
            if (url === "/api/accounts/cli/environments") {
              return {
                environment_id: envIdToCreate,
                expires_at: expiresAt,
                terminal_command: `colab-nexus cli-login --environment ${envIdToCreate}`
              };
            }
            if (String(url).endsWith("/login/start")) {
              return { status: "waiting", auth_url: validAuthUrl };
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
        defineEmits: () => () => {},
        window: {
          localStorage: fakeLocalStorage,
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
    return { modal, props };
  };

  const makeDraftJson = (envId, alias, reauthId = "") => {
    const payload = {
      environment_id: envId,
      expires_at: expiresAt,
      alias,
      login: loginMarker,
      commandStyle: "path"
    };
    if (reauthId) payload.reauthorize_account_id = reauthId;
    return JSON.stringify(payload);
  };

  const scope = vue.effectScope();
  try {
    const envCreate = "cli-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
    const envReauthB = "cli-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";
    const envReauthA1 = "cli-cccccccccccccccccccccccccccccccc";
    const envReauthA2 = "cli-dddddddddddddddddddddddddddddddd";

    // 1. 标签页 A 打开「新建原生命令行账号」并处于等待粘贴授权码状态
    const { modal: tabCreate } = scope.run(() => mountTabModal(null, envCreate));
    tabCreate.alias.value = "新建主号";
    await tabCreate.submit();
    tabCreate.authCode.value = "4/0A-user-typing-code";
    tabCreate.showTerminalFallback.value = true;
    assert.equal(tabCreate.environment.value?.environment_id, envCreate);
    assert.equal(tabCreate.authUrl.value, validAuthUrl);

    // 2. 标签页 B 发起重授权账号 B 写入草稿 -> 触发标签页 A 的 StorageEvent
    const draftB = makeDraftJson(envReauthB, "账号B", "acc-b");
    const prevDraft = safeLocal.getItem("nexus_v2_pending_cli_environment");
    safeLocal.setItem("nexus_v2_pending_cli_environment", draftB);
    tabCreate.syncPending({
      key: "nexus_v2_pending_cli_environment",
      oldValue: prevDraft,
      newValue: draftB,
      storageArea: fakeLocalStorage
    });

    assert.equal(tabCreate.environment.value?.environment_id, envCreate, "异归属草稿写入不得清空当前新建弹窗的在途环境");
    assert.equal(tabCreate.alias.value, "新建主号", "异归属草稿写入不得清空当前别名");
    assert.equal(tabCreate.authUrl.value, validAuthUrl, "异归属草稿写入不得清空当前官方授权链接");
    assert.equal(tabCreate.authCode.value, "4/0A-user-typing-code", "异归属草稿写入不得清空用户已输入授权码");
    assert.equal(tabCreate.showTerminalFallback.value, true, "异归属草稿写入不得重置备用终端展开状态");

    // 3. 标签页 B 完成/取消账号 B 草稿并清空 localStorage -> 同样不得误清空标签页 A 的新建会话
    safeLocal.removeItem("nexus_v2_pending_cli_environment");
    tabCreate.syncPending({
      key: "nexus_v2_pending_cli_environment",
      oldValue: draftB,
      newValue: null,
      storageArea: fakeLocalStorage
    });
    assert.equal(tabCreate.environment.value?.environment_id, envCreate, "他号草稿清空不得误清本页新建环境");
    assert.equal(tabCreate.authCode.value, "4/0A-user-typing-code", "他号草稿清空不得误清本页已输入授权码");

    // 4. 标签页 C 正在重授权账号 A：先遇到新建草稿（异归属）应保留；再遇到同账号 A 新草稿应同步；最后清同账号 A 草稿应清空
    const accA = { id: "acc-a", alias: "瑞典A号", email: "a@example.invalid", cli_managed: true };
    const { modal: tabReauthA } = scope.run(() => mountTabModal(accA, envReauthA1));
    await tabReauthA.submit();
    tabReauthA.authCode.value = "4/0A-reauth-a";

    const draftOtherNew = makeDraftJson(envCreate, "别页新建", "");
    safeLocal.setItem("nexus_v2_pending_cli_environment", draftOtherNew);
    tabReauthA.syncPending({
      key: "nexus_v2_pending_cli_environment",
      oldValue: null,
      newValue: draftOtherNew,
      storageArea: fakeLocalStorage
    });
    assert.equal(tabReauthA.environment.value?.environment_id, envReauthA1, "新建草稿写入不得破坏重授权账号 A 的在途环境");
    assert.equal(tabReauthA.authCode.value, "4/0A-reauth-a", "新建草稿写入不得清空重授权账号 A 已输入授权码");

    // 同归属账号 A 切换为新环境 envReauthA2 -> 应同步覆盖
    const draftA2 = makeDraftJson(envReauthA2, "瑞典A号", "acc-a");
    safeLocal.setItem("nexus_v2_pending_cli_environment", draftA2);
    tabReauthA.syncPending({
      key: "nexus_v2_pending_cli_environment",
      oldValue: draftOtherNew,
      newValue: draftA2,
      storageArea: fakeLocalStorage
    });
    await flushMicrotasks();
    assert.equal(tabReauthA.environment.value?.environment_id, envReauthA2, "同归属账号新草稿应正常同步覆盖");

    // 同归属同环境 envReauthA2 被另一标签页清除 -> 应同步清空
    safeLocal.removeItem("nexus_v2_pending_cli_environment");
    tabReauthA.syncPending({
      key: "nexus_v2_pending_cli_environment",
      oldValue: draftA2,
      newValue: null,
      storageArea: fakeLocalStorage
    });
    assert.equal(tabReauthA.environment.value, null, "同归属同环境草稿被清除时应同步清空当前环境");
  } finally {
    scope.stop();
  }
});
