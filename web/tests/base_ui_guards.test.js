import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync, existsSync } from "node:fs";
import { translateHttpError, translateNetworkError } from "../src/shared/utils/friendlyErrors.ts";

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
  for(const part of [shell(),feature("accounts/CLIAccountModal"),source("shared/utils/pendingOAuth.ts")])assert.ok(!/\b(?:localStorage|sessionStorage)\.(?:getItem|setItem|removeItem)/.test(part));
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
