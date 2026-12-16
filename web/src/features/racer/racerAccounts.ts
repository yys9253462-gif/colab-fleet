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

/** 公开网页授权账号受后端单选限制（persistence.go），不能参与默认全池或多号混跑。 */
export function isPublicGrantAccount(acc: Account): boolean {
  return Boolean(acc.cli_web_oauth) || publicBalanceUnreported(acc);
}
export function balanceLabel(acc: Account, single: boolean): string {
  if (acc.cu_balance_reported === false && acc.cli_web_oauth) return "余额未公开";
  if (acc.cu_balance_reported === false) return acc.cli_managed ? "待同步" : "未公开";
  return single ? `${acc.cu_balance.toFixed(1)} 计算单元` : `${acc.cu_balance.toFixed(0)} 计算单元`;
}
