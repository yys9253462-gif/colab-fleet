import { computed } from "vue";
import { useMutation, useMutationState, useQuery, useQueryClient } from "@tanstack/vue-query";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import { useUiStore } from "@/shared/stores/uiStore";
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
    return Promise.all([
      "accounts-summary", "pool-nodes", "ledger-summary", "ledger-summary-30d",
      "ledger-records", "recipe-deployments"
    ].map(key => client.invalidateQueries({ queryKey: [key] })));
  };
}

type Account = components["schemas"]["AccountOut"];
export function useAccountSync(maskMessage: (message?: string | null, account?: Account) => string) {
  const client = useQueryClient();
  const ui = useUiStore();
  const invalidateAll = useInvalidatePoolData();
  // 两个页面和详情弹窗共用单号同步，切换页面也保留进行中的状态。
  const mutationKey = ["sync-account"];
  const pending = useMutationState({
    filters: { mutationKey, status: "pending" },
    select: mutation => mutation.state.variables as string
  });
  const syncingAccountIds = computed(() => new Set(pending.value));
  const mutation = useMutation({
    mutationKey,
    mutationFn: (id: string) => apiFetch<components["schemas"]["SyncAccountResult"]>(
      `/api/accounts/${encodeURIComponent(id)}/sync`, { method: "POST" }
    ),
    onSuccess: (res) => {
      const safeMsg = maskMessage(res.message, res.account);
      if (res.ccu_info?.balance_unavailable) {
        ui.notify("info", safeMsg || (res.account.cli_managed && !res.account.cli_web_oauth
          ? "命令行账本余额待同步。"
          : "已同步云端实例，云端公开接口未提供计算单元余额。"));
      } else {
        ui.notify("success", safeMsg || "账号余额与节点已同步");
      }
    },
    onError: err => {
      if (err?.name === "AbortError") return;
      ui.notify("error", "单号同步失败", maskMessage(err instanceof Error ? err.message : ""));
    },
    onSettled: invalidateAll
  });
  function syncAccount(id: string) {
    if (client.isMutating({ mutationKey, predicate: m => m.state.variables === id })) return;
    mutation.mutate(id);
  }
  return { syncingAccountIds, syncAccount };
}
