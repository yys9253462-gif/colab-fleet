import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync, existsSync } from "node:fs";
import { runInNewContext } from "node:vm";
import ts from "typescript";
import { translateHttpError, translateNetworkError } from "../src/shared/utils/friendlyErrors.ts";
import { decodeBase64ToBlobUrl, isSafeMediaMime, sanitizeMediaMime } from "../src/features/playground/errorGuidance.ts";
import { isPublicGrantAccount } from "../src/features/racer/racerAccounts.ts";
import { commandLanguage } from "../src/features/workbench/consoleState.ts";

const path = name => new URL("../src/" + name,import.meta.url);
const source = name => readFileSync(path(name),"utf8");
const feature = name => source("features/" + name + ".vue");
const shell = () => source("app/layout/AppShell.vue");
const match = (s,r) => assert.ok(r.test(s),String(r));

test("抢卡草稿传递最低显存",()=>match(source("features/racer/useRacerDraft.ts"),/draft\.minVramGb/));
test("退登和切模式都清理草稿",()=>{
  for(const name of ["app/App.vue","features/settings/useSettingsDraft.ts","app/layout/ShellDialogs.vue"])match(source(name),/clearSessionDrafts/);
});
test("告警通道支持企业微信",()=>match(feature("settings/AlertsSettingsPanel"),/value="wecom"/));
test("跳过导航不改变哈希，刷新失败不提示成功",()=>{
  match(shell(),/href="#main-content"[\s\S]{0,160}@click\.prevent/);match(shell(),/throwOnError:\s*true/);
});
test("隐私模式不显示明文邮箱或两字短别名",()=>{
  match(feature("settings/AccountTransferPanel"),/maskEmail\(item.email/);
  match(feature("ledger/LedgerPage"),/maskAccountAlias\(alias/);
});
test("网关配置异常时拦截误写，后台刷新保留草稿",()=>{
  const s=feature("settings/GatewayRoutingPanel");
  for(const r of [/QueryErrorBanner/,/dirty/,/Number.isFinite/,/isError/])match(s,r);
});
test("授权草稿能触发懒加载",()=>match(feature("accounts/AccountsPage"),/hasPendingCLI/));
test("实时流只在等待重连时响应网络恢复",()=>match(source("shared/api/useEventStream.ts"),/status.value !== "reconnecting"/));
test("错误翻译区分模型名与熔断，识别超时",()=>{
  for(const name of ["openai","OpenRouter"]) assert.doesNotMatch(translateHttpError(500,{message:name+" unavailable"}),/熔断/);
  assert.match(translateHttpError(500,{message:"circuit breaker open"}),/熔断/);
  assert.match(translateNetworkError(new DOMException("operation timed out","TimeoutError")),/超时/);
});
test("保存节点、停止和删除确认等待成功再关窗",()=>{
  assert.equal(feature("accounts/PoolNodeEditor").includes('emit("close");'),false);
  assert.equal(feature("racer/RacerPage").includes("mutate(undefined); confirmStopAllOpen = false"),false);
});
test("默认代理清空操作需要确认并防重复",()=>{
  const s=feature("settings/ProxySettingsPanel");
  match(s,/ConfirmActionModal/);match(s,/clearProxy.isPending.value/);
});
test("带中文校验的表单关闭系统气泡",()=>{
  for(const name of ["settings/AlertsSettingsPanel","accounts/PoolNodeEditor","racer/RacerPresetsModal"]) match(feature(name),/<form[^>]*novalidate/);
});
test("禁用存储不会中断登录或授权",()=>{
  for(const part of [
    shell(),
    feature("accounts/CLIAccountModal"),
    source("shared/utils/pendingOAuth.ts"),
    source("shared/api/client.ts"),
    source("shared/stores/authStore.ts")
  ]) {
    assert.ok(!/\b(?:localStorage|sessionStorage)\.(?:getItem|setItem|removeItem)/.test(part));
  }
  match(source("shared/api/client.ts"),/safeLocal/);
  assert.doesNotMatch(source("shared/api/client.ts"),/event\.storageArea\s*!==\s*localStorage/);
  // 在模拟禁用 localStorage 抛出 SecurityError 的沙箱中实测 client.ts 鉴权读写与跨标签监听零崩溃
  const win = new EventTarget();
  Object.defineProperty(win, "localStorage", {
    get() { throw new DOMException("存储已禁用", "SecurityError"); }
  });
  const loadIsolated = (rel, imports = {}, globals = {}) => {
    const exportsObj = {};
    const { outputText } = ts.transpileModule(source(rel), {
      compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.CommonJS }
    });
    runInNewContext(outputText, {
      ...globals,
      exports: exportsObj,
      require(name) {
        if (!Object.hasOwn(imports, name)) throw new Error("未提供依赖 " + name);
        return imports[name];
      }
    });
    return exportsObj;
  };
  const storageMod = loadIsolated("shared/utils/safeStorage.ts", {}, { window: win });
  let markerChanged = 0;
  const clientMod = loadIsolated(
    "shared/api/client.ts",
    {
      "@/shared/utils/friendlyErrors": { extractValidationErrors: () => [], translateHttpError, translateNetworkError },
      "@/shared/utils/pendingOAuth": {
        changeLoginMarker: () => { markerChanged += 1; },
        clearPendingOAuth: () => {},
        loginChangedEvent: "login-changed"
      },
      "@/shared/utils/safeStorage": storageMod
    },
    { window: win, Event }
  );
  assert.equal(clientMod.getStoredToken(), "");
  clientMod.setStoredToken("token-disabled-storage");
  assert.equal(clientMod.getStoredToken(), "token-disabled-storage");
  assert.ok(markerChanged >= 1);
  let notified = 0;
  const off = clientMod.onStoredSessionChange(() => { notified += 1; });
  const ev = new Event("storage");
  win.dispatchEvent(ev);
  off();
  assert.equal(notified, 0);
  clientMod.setStoredToken("");
  assert.equal(clientMod.getStoredToken(), "");
});
test("体检所有接口不可用不计分",()=>{const s=feature("onboarding/HealthCheckModal");match(s,/14 天临期/);match(s,/!health && !accs && !nodes && !lockouts/);});
test("账本筛选及导出处理过期登录",()=>{const s=feature("ledger/LedgerPage");match(s,/handleUnauthorizedResponse\(res.status/);match(s,/watch\(\[mode, days\]/);});
test("批量处置仅限筛选结果",()=>match(feature("proxies/ProxyNodesTable"),/failedNodes = computed\(\(\) => filteredNodes.value.filter/));
test("切换设置页不会保留软件更新定位",()=>match(feature("settings/SettingsPage"),/hash: ""/));
test("总览显示聚合查询错误",()=>match(feature("dashboard/DashboardPage"),/summaryError/));
test("下载共用挂载与清理，命令面板让位二级窗口",()=>{
  for(const s of ["settings/AccountTransferPanel","accounts/NodeSnapshot"]) match(feature(s),/triggerBlobDownload\(/);
  match(feature("onboarding/CommandPaletteModal"),/target.isConnected && !ui.hasTopModalOpen/);
});
test("移除未使用的授权按钮",()=>assert.ok(!existsSync(path("features/accounts/CLIOAuthButton.vue"))));
test("手机抽屉提供字号设置",()=>match(source("app/layout/MobileNavigationDrawer.vue"),/<FontScaleControl/));
test("快捷键包括显卡池和模型训练",()=>{for(const route of ["/gpu-pool","/training"])match(source("app/layout/navigation.ts"),new RegExp("to: \""+route+"\"[^\\n]+shortcutDigit"))});
test("反代生成器兼容无尾斜杠前缀",()=>match(feature("onboarding/VpsReverseProxyBuilder"),/redir/));
test("SVG 渐变按实例命名，图表换周期时取消锁定",()=>{match(source("shared/components/RegionFlag.vue"),/useId\(/);match(source("shared/components/MiniLineChart.vue"),/watch\(/);});
test("温度读数按仪表而非进度展示",()=>match(feature("accounts/PoolTelemetry"),/'meter'/));
test("会话显示不依赖本机时钟，体积格式共用",()=>{assert.equal(feature("settings/SecuritySessionsPanel").includes("reportedSessions.value.filter"),false);assert.equal(feature("settings/GeneralSettingsPanel").includes("function formatBytes"),false);});
test("终端历史反搜直发在 Python 模式沿用当前语言，仅快捷芯片强切 Bash",()=>{
  assert.equal(commandLanguage("python", false), "python");
  assert.equal(commandLanguage("python", true), "bash");
  const term = feature("workbench/InteractiveTerminalPanel");
  assert.doesNotMatch(term, /commandLanguage\(language\.value,\s*rawCmd !== undefined\)/);
  match(term, /sendCommand\(item\.cmd,\s*\{\s*forceBash:\s*true\s*\}\)/);
  match(term, /sendCommand\(cmd,\s*\{\s*forceBash:\s*false\s*\}\)/);
});
test("显卡池完整处理 error 异常态的徽章、高亮与筛选",()=>{
  const pool = feature("accounts/PoolNodesSection");
  match(pool, /status === "error"[\s\S]{0,80}label:\s*"异常"[\s\S]{0,40}tone:\s*"danger"/);
  match(pool, /function isAttentionNode[\s\S]{0,120}node\.status === "error"/);
  match(pool, /stateFilter\.value === "attention" && !isAttentionNode\(n\)/);
  match(pool, /:class="\{\s*attention:\s*isAttentionNode\(node\)\s*\}"/);
});
test("抢卡自动清洗脏地区码并对齐公开网页授权账号单选限制",()=>{
  assert.equal(isPublicGrantAccount({ cli_managed: true, cli_web_oauth: true, cu_balance_reported: false }), true);
  assert.equal(isPublicGrantAccount({ cli_managed: false, cli_web_oauth: false, cu_balance_reported: false }), true);
  assert.equal(isPublicGrantAccount({ cli_managed: true, cli_web_oauth: false, cu_balance_reported: true }), false);
  assert.equal(isPublicGrantAccount({ cli_managed: false, cli_web_oauth: false, cu_balance_reported: true }), false);
  const exportsObj = {};
  const { outputText } = ts.transpileModule(source("features/racer/useRacerDraft.ts"), {
    compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.CommonJS }
  });
  runInNewContext(outputText, {
    exports: exportsObj,
    require(name) {
      if (name === "vue") return {};
      if (name === "vue-router") return {};
      if (name === "@/shared/stores/draftStore") return {};
      throw new Error("未提供依赖 " + name);
    }
  });
  assert.deepEqual([...exportsObj.pruneUnavailableRegions(["jp", "US", "us", "kr"], ["us", "sg"])], ["US"]);
  assert.deepEqual([...exportsObj.pruneUnavailableRegions(["JP", "KR"], [])], []);
  const racer = feature("racer/RacerPage");
  match(racer, /pruneUnavailableRegions/);
  match(racer, /poolEligibleAccounts/);
  match(racer, /solePublicAccount/);
});
test("五大核心页面录屏隐私打码覆盖齐全",()=>{
  match(feature("dashboard/DashboardPage"), /maskAccountAlias\(node\.account_alias,\s*ui\.privacyMask\)/);
  match(feature("dashboard/DashboardPage"), /displayNodeName\(dep\.node_name\)/);
  match(feature("accounts/AccountBatchesModal"), /maskAccountAlias\(props\.account\.alias,\s*ui\.privacyMask\)/);
  match(feature("accounts/GpuPoolPage"), /displayNodeName\(pendingDeleteNode\?\.name\)/);
  match(feature("accounts/GpuPoolPage"), /displayNodeName\(pendingForceDeleteNode\?\.name\)/);
  match(feature("racer/RacerAccountPicker"), /maskAccountAlias\(acc\.alias,\s*ui\.privacyMask\)/);
  match(feature("racer/RacerPage"), /maskAccountAlias\(acc\.alias,\s*ui\.privacyMask\)/);
  match(feature("racer/ZeroCUT4Form"), /maskAccountAlias\(account\.alias,\s*ui\.privacyMask\)/);
  match(feature("proxies/ProxiesPage"), /ui\.privacyMask \? "订阅同步异常，详情已隐藏" : sub\.last_error/);
});
test("语音试验场异步部署元数据水合不清空预填音色",()=>{
  match(feature("playground/AudioPanel"), /sameModelHydrating/);
  match(feature("playground/AudioPanel"), /pendingHydrationPrefill/);
  match(feature("playground/PlaygroundPage"), /:deployment-pending=/);
});
test("媒体 Base64 解码严格执行安全白名单，严禁生成 HTML 或 SVG 同源 Blob",()=>{
  for (const ok of ["image/png", "image/jpeg", "image/webp", "image/gif"]) assert.equal(isSafeMediaMime(ok, "image"), true);
  for (const ok of ["video/mp4", "video/webm", "video/ogg"]) assert.equal(isSafeMediaMime(ok, "video"), true);
  for (const ok of ["audio/mpeg", "audio/wav", "audio/ogg"]) assert.equal(isSafeMediaMime(ok, "audio"), true);
  for (const bad of ["text/html", "image/svg+xml", "application/javascript", "text/xml"]) {
    assert.equal(isSafeMediaMime(bad), false);
    assert.throws(() => decodeBase64ToBlobUrl(`data:${bad};base64,QQ==`, "image/png", "image"), /不受支持的媒体类型/);
    assert.throws(() => decodeBase64ToBlobUrl("QQ==", bad, "video"), /不受支持的媒体类型/);
  }
  assert.throws(() => decodeBase64ToBlobUrl("data:image/png;base64,QQ==", "video/mp4", "video"), /不受支持的媒体类型/);
  assert.equal(sanitizeMediaMime("text/html", "video/mp4", "video"), "video/mp4");
  const created = decodeBase64ToBlobUrl("data:image/png;base64,QQ==", "image/png", "image");
  assert.ok(created.startsWith("blob:"));
  URL.revokeObjectURL(created);
  match(feature("playground/VideoPanel"), /isSafeMediaMime\(declaredMime,\s*"video"\)/);
  match(feature("playground/ImagePanel"), /decodeBase64ToBlobUrl\(entry\.b64_json,\s*"image\/png",\s*"image"\)/);
});
test("网关遗留策略允许保存、账本演练模式保留钻取、部署页合并活跃模型",()=>{
  match(feature("settings/GatewayRoutingPanel"), /canSave = computed\(\(\) => dirty\.value \|\| Boolean\(normalizedLegacyStrategy\.value\)\)/);
  match(feature("ledger/LedgerPage"), /syncingServerMode/);
  match(feature("ledger/LedgerPage"), /enabled:\s*modeResolved/);
  match(feature("deployments/DeploymentsPage"), /needsActiveSupplement/);
  match(feature("deployments/DeploymentsPage"), /status:\s*"active"/);
});
