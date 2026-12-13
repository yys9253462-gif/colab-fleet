import type { components } from "@/shared/api/schema.generated";

type Account = components["schemas"]["AccountOut"];

export function canRaceNormally(acc: Account): boolean {
  return acc.active_gpu_count === 0 && acc.status === "active" && !(acc.cu_balance_reported && acc.cu_balance <= 0);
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
