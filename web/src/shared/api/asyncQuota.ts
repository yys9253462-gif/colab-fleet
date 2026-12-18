// 异步抢卡加速通道配额项目类型定义、校验工具与管理员接口封装（与后端约定字段严格一致）
import { apiFetch } from "./client";
import type { components } from "./schema.generated";

type AccountOut = components["schemas"]["AccountOut"];
type BaseAccountEntitlements = components["schemas"]["AccountEntitlements"];

/** 谷歌云控制台默认地址与域名白名单，用于服务条款确认外链安全校验与兜底。 */
export const GOOGLE_CLOUD_CONSOLE_URL = "https://console.cloud.google.com/";
const GOOGLE_CLOUD_CONSOLE_HOST = "console.cloud.google.com";

/** 全量 ASCII 控制字符（0x00～0x1F 与 0x7F），与后端控制字符防注入校验保持一致。 */
// eslint-disable-next-line no-control-regex
const ASCII_CONTROL_CHAR_RE = /[\x00-\x1f\x7f]/;

/** 谷歌云项目编号合法性正则（6～30 位小写字母、数字或连字符，以小写字母开头、字母或数字结尾，防请求头注入）。 */
export const ASYNC_QUOTA_PROJECT_ID_RE = /^[a-z][a-z0-9-]{4,28}[a-z0-9]$/;

export type AsyncQuotaSource = "auto" | "manual" | "global";
export type AsyncApiStatus = "ready" | "tos_required" | "unavailable" | "disabled";
export type AsyncQuotaAction = "auto" | "set" | "clear";

/** 账号权益对象上新增的异步抢卡配额可选字段（兼容未生成最新接口类型前的旧结构）。 */
export interface AsyncQuotaEntitlementFields {
  async_quota_project?: string;
  async_quota_source?: string;
  async_api_status?: string;
  async_api_message?: string;
  async_checked_at?: string;
}

export type AccountEntitlementsWithAsync = BaseAccountEntitlements & AsyncQuotaEntitlementFields;

export interface AsyncQuotaSetupRequest {
  action: AsyncQuotaAction;
  quota_project_id?: string;
}

export interface AsyncQuotaSetupResponse extends AsyncQuotaEntitlementFields {
  account_id: string;
  console_url?: string;
}

export interface NormalizedAsyncQuotaState {
  status: AsyncApiStatus | "";
  projectId: string;
  source: AsyncQuotaSource | "";
  message: string;
  checkedAt: string;
}

/** 仅对真实官方命令行算力账号展示异步抢卡加速通道引导（网页授权公开接口账号本身已走异步通道）。 */
export function isOfficialCliAccount(
  acc: Pick<AccountOut, "cli_managed" | "cli_web_oauth" | "role"> | null | undefined,
  simulationMode = false
): boolean {
  if (!acc || simulationMode) return false;
  return Boolean(acc.cli_managed && !acc.cli_web_oauth && acc.role !== "storage");
}

function normalizeStatus(raw: unknown): AsyncApiStatus | "" {
  if (typeof raw !== "string") return "";
  const clean = raw.trim().toLowerCase();
  if (clean === "ready" || clean === "tos_required" || clean === "unavailable" || clean === "disabled") {
    return clean;
  }
  return "";
}

function normalizeSource(raw: unknown): AsyncQuotaSource | "" {
  if (typeof raw !== "string") return "";
  const clean = raw.trim().toLowerCase();
  if (clean === "auto" || clean === "manual" || clean === "global") {
    return clean;
  }
  return "";
}

function trimOptional(raw: unknown): string {
  return typeof raw === "string" ? raw.trim() : "";
}

/** 从账号权益字段或接口返回体安全提取异步抢卡通道状态（兼容缺省与空串旧数据）。 */
export function readAsyncQuotaFields(raw: AsyncQuotaEntitlementFields | null | undefined): NormalizedAsyncQuotaState {
  return {
    status: normalizeStatus(raw?.async_api_status),
    projectId: trimOptional(raw?.async_quota_project),
    source: normalizeSource(raw?.async_quota_source),
    message: trimOptional(raw?.async_api_message),
    checkedAt: trimOptional(raw?.async_checked_at)
  };
}

/** 从账号对象读取异步抢卡通道状态。 */
export function readAccountAsyncQuota(acc: Pick<AccountOut, "entitlements"> | null | undefined): NormalizedAsyncQuotaState {
  const entitlements = acc?.entitlements as AsyncQuotaEntitlementFields | undefined;
  return readAsyncQuotaFields(entitlements);
}

/** 将后端配额项目来源编码翻译为简洁中文说明。 */
export function formatAsyncQuotaSource(source: string | null | undefined): string {
  switch (normalizeSource(source)) {
    case "auto":
      return "自动隔离项目";
    case "manual":
      return "手动指定";
    case "global":
      return "全局默认项目";
    default:
      return "";
  }
}

/** 校验用户输入的谷歌云配额项目编号，禁止全量 ASCII 控制字符、非法字符与超长输入。 */
export function validateAsyncQuotaProjectId(raw: string): { valid: boolean; normalized: string; error: string } {
  if (ASCII_CONTROL_CHAR_RE.test(raw)) {
    return { valid: false, normalized: "", error: "项目编号不可包含换行或控制字符" };
  }
  const normalized = raw.trim();
  if (!normalized) {
    return { valid: false, normalized: "", error: "请输入谷歌云配额项目编号" };
  }
  if (normalized.length < 6 || normalized.length > 30) {
    return { valid: false, normalized, error: "项目编号长度须为 6～30 位（仅小写字母、数字和连字符）" };
  }
  if (!ASYNC_QUOTA_PROJECT_ID_RE.test(normalized)) {
    return { valid: false, normalized, error: "仅支持小写字母、数字和连字符，须以小写字母开头、字母或数字结尾" };
  }
  return { valid: true, normalized, error: "" };
}

/** 校验谷歌云控制台外链仅允许官方域名白名单（https://console.cloud.google.com 及其安全子路径），防钓鱼与协议注入。 */
export function resolveSafeConsoleUrl(raw?: string | null): string {
  if (typeof raw !== "string") return GOOGLE_CLOUD_CONSOLE_URL;
  if (ASCII_CONTROL_CHAR_RE.test(raw) || raw.includes("\\")) return GOOGLE_CLOUD_CONSOLE_URL;
  const candidate = raw.trim();
  if (!candidate) return GOOGLE_CLOUD_CONSOLE_URL;
  try {
    const parsed = new URL(candidate);
    if (
      parsed.protocol === "https:" &&
      parsed.hostname.toLowerCase() === GOOGLE_CLOUD_CONSOLE_HOST &&
      parsed.port === "" &&
      parsed.username === "" &&
      parsed.password === "" &&
      parsed.pathname.startsWith("/")
    ) {
      return parsed.toString();
    }
  } catch {
    // 忽略非法链接并回退到官方控制台地址
  }
  return GOOGLE_CLOUD_CONSOLE_URL;
}

/** 调用管理员接口检测、指定或重置指定账号的异步抢卡配额项目。 */
export function setupAccountAsyncQuota(
  accountId: string,
  body: AsyncQuotaSetupRequest
): Promise<AsyncQuotaSetupResponse> {
  const payload: AsyncQuotaSetupRequest = { action: body.action };
  if (body.quota_project_id !== undefined && body.quota_project_id.trim() !== "") {
    payload.quota_project_id = body.quota_project_id.trim();
  }
  return apiFetch<AsyncQuotaSetupResponse>(
    `/api/accounts/${encodeURIComponent(accountId)}/async-quota`,
    { method: "POST", body: payload }
  );
}
