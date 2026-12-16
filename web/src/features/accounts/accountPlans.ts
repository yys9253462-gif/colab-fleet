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
  const selected = googlePlans.find(item => item.value === (verified ? rights?.google_ai_plan : rights?.suggested_plan));
  if (!selected) return { label: "套餐待确认", source: "", filter: "unknown", monthly: 0 };
  return {
    label: selected.label,
    source: !verified ? "推测" : rights?.google_ai_source === "official" ? "官方" : "手动",
    filter: verified ? selected.value : "suggested",
    monthly: verified ? rights?.monthly_cu ?? selected.monthly : 0
  };
}

export function monthlyLabel(amount: number): string {
  return amount.toLocaleString("zh-CN") + " CU/月";
}
