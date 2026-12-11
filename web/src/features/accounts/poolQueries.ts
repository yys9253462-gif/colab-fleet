import { useQuery, useQueryClient } from "@tanstack/vue-query";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";

export function useAccountSummary(refetchInterval: number | false = false) {
  return useQuery({
    refetchInterval,
    queryKey: ["accounts-summary"],
    queryFn: () => apiFetch<components["schemas"]["AccountListSummary"]>("/api/accounts")
  });
}

export function usePoolNodes(refetchInterval: number | false = false) {
  return useQuery({
    refetchInterval,
    queryKey: ["pool-nodes"],
    queryFn: () => apiFetch<components["schemas"]["ListNodesOutputBody"]>("/api/pool/nodes")
  });
}

export function useInvalidatePoolData() {
  const client = useQueryClient();
  return () => {
    // 同步或释放显卡后，账号余额、账本和关联部署也可能发生变化。
    for (const key of [
      "accounts-summary", "pool-nodes", "ledger-summary", "ledger-summary-30d",
      "ledger-records", "recipe-deployments-active", "recipe-deployments"
    ]) {
      void client.invalidateQueries({ queryKey: [key] });
    }
  };
}
