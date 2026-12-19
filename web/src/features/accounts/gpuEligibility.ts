import type { components } from "@/shared/api/schema.generated";

type AccountOut = components["schemas"]["AccountOut"];
type Eligibility = "allowed" | "denied" | "unknown";

export const gpuFamilies = ["T4", "L4", "A100", "G4", "H100"] as const;

function family(label: string): string {
  // Google 只给出系列。A100 的 40 GB / 80 GB 要等实际分配后再测。
  return label.trim().toUpperCase().split(/[-\s]/, 1)[0];
}

export function gpuEligibility(acc: AccountOut, tier: string): Eligibility {
  const rights = acc.entitlements;
  if (!rights?.hardware_fresh || rights.hardware_status !== "ok") return "unknown";
  if (/A100\/H100|H100\/A100/i.test(tier)) {
    const a = gpuEligibility(acc, "A100");
    const h = gpuEligibility(acc, "H100");
    if (a === "allowed" || h === "allowed") return "allowed";
    return a === "denied" && h === "denied" ? "denied" : "unknown";
  }
  const target = family(tier);
  if (!gpuFamilies.some(name => name === target)) return "unknown";
  if (rights.ineligible_gpus?.some(name => family(name) === target)) return "denied";
  // 允许清单可能只返回部分型号。没列出的系列仍可尝试申请。
  return rights.eligible_gpus?.some(name => family(name) === target) ? "allowed" : "unknown";
}

export function deniedFamilies(acc: AccountOut, tiers: readonly string[] = gpuFamilies): string[] {
  return [...new Set(tiers.filter(tier => gpuEligibility(acc, tier) === "denied").map(family))];
}

// 优先使用后端推荐，失效时先选有资格的型号。未知权限仍允许用户尝试。
const fallbackTiers = ["L4-24GB", "T4-16GB", "A100-40GB", "G4-Blackwell-96GB", "H100-80GB"];

export function preferredRaceTier(acc: AccountOut): string | undefined {
  const preferred = acc.recommended_gpu?.trim();
  if (preferred && gpuEligibility(acc, preferred) !== "denied") return preferred;
  return fallbackTiers.find(tier => gpuEligibility(acc, tier) === "allowed")
    ?? fallbackTiers.find(tier => gpuEligibility(acc, tier) === "unknown");
}

/**
 * 判断账号是否属于 Pro 档或 H100 受限档位（Google 当前对 G4 优先放卡给 Pro+/Ultra，此类账号单选 G4 易排队或返回无库存）。
 */
export function isProG4RiskAccount(acc: AccountOut | null | undefined): boolean {
  if (!acc || gpuEligibility(acc, "G4") === "denied") return false;
  const subTier = (acc.entitlements?.subscription_tier || "").trim().toLowerCase();
  const h100Denied = gpuEligibility(acc, "H100") === "denied";
  if (h100Denied) return true;
  if (subTier === "pro") return true;
  return false;
}

/**
 * 在仅单选 G4 目标档位时，找出参与账号中属于 Pro 档或无 H100 权限的高排队风险账号（仅用于非阻断提示）。
 */
export function findProG4RiskAccounts(accounts: readonly AccountOut[], gpuTargets: readonly string[]): AccountOut[] {
  if (!gpuTargets.length || !gpuTargets.every((tier) => family(tier) === "G4")) return [];
  return accounts.filter((acc) => isProG4RiskAccount(acc));
}
