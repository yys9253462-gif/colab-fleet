import type { components } from "@/shared/api/schema.generated";

type AccountOut = components["schemas"]["AccountOut"];

export const googlePlans = [
  { value: "plus", label: "Google AI Plus", monthly: 50 },
  { value: "pro", label: "Google AI Pro", monthly: 200 },
  { value: "ultra_5x", label: "Google AI Ultra 5x", monthly: 1000 },
  { value: "ultra_20x", label: "Google AI Ultra 20x", monthly: 2000 },
  { value: "none", label: "未订阅 Google AI", monthly: 0 }
] as const;

export function manualPlan(account: AccountOut) {
  const rights = account.entitlements;
  if (rights?.google_ai_source !== "manual") return "auto";
  return googlePlans.find(plan => plan.value === rights.google_ai_plan)?.value ?? "auto";
}

export function accountPlan(account: AccountOut) {
  const rights = account.entitlements;
  const verified = rights?.google_ai_source === "official" || rights?.google_ai_source === "manual";
  if (!verified) {
    const review = reviewLabels[rights?.plan_status ?? ""];
    if (review) return { label: "套餐待核对", source: review, filter: "review", monthly: 0 };
  }
  const selected = googlePlans.find(item => item.value === (verified ? rights?.google_ai_plan : rights?.suggested_plan));
  if (!selected) return { label: "套餐待确认", source: "", filter: "unknown", monthly: 0 };
  if (!verified) {
    const confidence = rights?.plan_confidence;
    const source = confidence === "high" ? "高可信推测" : confidence === "initial" ? "初步推测" : "推测";
    return { label: selected.label, source, filter: "suggested", monthly: 0, confidence };
  }
  return {
    label: selected.label,
    source: rights?.google_ai_source === "official" ? "官方" : "手动",
    filter: selected.value,
    monthly: rights?.monthly_cu ?? selected.monthly
  };
}

const reviewLabels: Record<string, string> = {
  overdue: "未见到账",
  stale: "记录过旧",
  ambiguous: "记录有歧义"
};

export function matchesPlanFilter(account: AccountOut, filter: string): boolean {
  if (account.role === "storage") return false;
  const plan = accountPlan(account);
  if (filter === "high" || filter === "initial") return plan.confidence === filter;
  return plan.filter === filter;
}

export function monthlyLabel(amount: number): string {
  return amount.toLocaleString("zh-CN") + " 计算单元/月";
}
