import type { components } from "@/shared/api/schema.generated";

type Account = components["schemas"]["AccountOut"];

/** 判断账号是否处于限流冷却期（兼容显式冷却状态与仅写入冷却截止时间的后端限流记录）。 */
export function isAccountCooling(
  acc: Pick<Account, "status" | "cooldown_until"> | null | undefined,
  nowMs = Date.now()
): boolean {
  if (!acc) return false;
  if (acc.status === "cooldown") return true;
  const raw = acc.cooldown_until?.trim();
  if (!raw) return false;
  // 兼容旧版无时区空格时间戳与标准时区时间戳，统一按协调世界时解析
  const normalized = /^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(?:\.\d{1,9})?$/.test(raw)
    ? raw.replace(" ", "T") + "Z"
    : raw;
  const untilMs = Date.parse(normalized);
  return Number.isFinite(untilMs) && untilMs > nowMs;
}

export function canRaceNormally(acc: Account, nowMs = Date.now()): boolean {
  return (
    acc.active_gpu_count === 0 &&
    acc.status === "active" &&
    !isAccountCooling(acc, nowMs) &&
    !(acc.cu_balance_reported && acc.cu_balance <= 0)
  );
}

/** 判断已占用显卡的原生命令行账号是否满足官方清单核对放行条件（仅真实模式无限轮次）。 */
export function canRecheckOccupiedCLI(
  acc: Account,
  mode?: string,
  maxAttempts?: number,
  zeroCuT4?: boolean,
  nowMs = Date.now()
): boolean {
  return (
    mode === "live" &&
    maxAttempts === 0 &&
    !zeroCuT4 &&
    acc.cli_managed &&
    !acc.cli_web_oauth &&
    acc.active_gpu_count > 0 &&
    acc.status === "active" &&
    !isAccountCooling(acc, nowMs) &&
    !(acc.cu_balance_reported && acc.cu_balance <= 0)
  );
}

export function publicBalanceUnreported(acc: Account): boolean {
  return acc.cu_balance_reported === false && (!acc.cli_managed || acc.cli_web_oauth);
}

/** 判断账号是否通过云端公开异步接口申请（网页授权或未公开计算单元余额），现已支持默认全池、多账号并发与多区域代理。 */
export function isPublicGrantAccount(acc: Account): boolean {
  return Boolean(acc.cli_web_oauth) || publicBalanceUnreported(acc);
}
export function balanceLabel(acc: Account, single: boolean): string {
  if (acc.cu_balance_reported === false && acc.cli_web_oauth) return "余额未公开";
  if (acc.cu_balance_reported === false) return acc.cli_managed ? "待同步" : "未公开";
  return single ? `${acc.cu_balance.toFixed(1)} 计算单元` : `${acc.cu_balance.toFixed(0)} 计算单元`;
}

/** 同一账号可以同时受占用、授权和余额限制，硬件清单由调用方按选中档位另行核对。 */
export function accountRestrictions(acc: Account, nowMs: number, zeroCuT4 = false): string[] {
  const reasons: string[] = [];
  if (acc.active_gpu_count > 0) reasons.push(`已有显卡 · ${acc.active_gpu_count} 张`);
  if (acc.status === "expired") reasons.push("需重新授权");
  else if (acc.status === "paused") reasons.push("暂停调度");
  else if (acc.status === "frozen") reasons.push("账号冻结");
  else if (acc.status !== "active" && acc.status !== "cooldown") reasons.push("账号不可用");
  if (isAccountCooling(acc, nowMs)) reasons.push("限流冷却中");
  if (!zeroCuT4 && acc.cu_balance_reported && acc.cu_balance <= 0) reasons.push("余额为 0 CU");
  return reasons;
}
