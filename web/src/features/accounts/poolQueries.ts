import { useQuery, useQueryClient } from "@tanstack/vue-query";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import { isDiscoveredCloud } from "./remoteNode";

export function useAccountSummary(refetchInterval: number | false = false) {
  return useQuery({
    refetchInterval,
    queryKey: ["accounts-summary"],
    queryFn: () => apiFetch<components["schemas"]["AccountListSummary"]>("/api/accounts")
  });
}

export function usePoolNodes(refetchInterval: number | false = false, followDiscovery = false) {
  // 新发现的云卡由后端异步探测。只短暂加快列表查询，切页由查询订阅自动停止定时器。
  const delays = [3000, 6000, 10000];
  let pending = "";
  let firstRead = 0;
  return useQuery<components["schemas"]["ListNodesOutputBody"]>({
    refetchInterval: ({ state }) => {
      if (!followDiscovery || !refetchInterval) return refetchInterval;
      if (state.status === "error") {
        firstRead = state.dataUpdateCount - delays.length;
        return refetchInterval;
      }
      const ids = (state.data?.items ?? [])
        .filter(n => isDiscoveredCloud(n) && n.mode === "live" && n.colab_endpoint && !n.remote_observed_at)
        .map(n => n.id).sort().join(",");
      if (pending !== ids) {
        pending = ids;
        firstRead = state.dataUpdateCount;
      }
      return ids ? delays[state.dataUpdateCount - firstRead] ?? refetchInterval : refetchInterval;
    },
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
      "ledger-records", "recipe-deployments"
    ]) {
      void client.invalidateQueries({ queryKey: [key] });
    }
  };
}
