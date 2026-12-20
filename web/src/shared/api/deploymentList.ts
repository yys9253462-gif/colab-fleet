import type { components } from "./schema.generated";
import { apiFetch } from "./client";

type DeploymentList = components["schemas"]["DeploymentListResponse"];

export type DeploymentListStatus = "active" | "failed" | "ended" | "stopped" | "all";

// 总览读默认页，在线模型读 100 条（超 100 条时按页签按需补充活跃/失败/已结束与历史页），显卡池只读活跃部署。刷新时仍可按公共前缀覆盖这些视图。
export function deploymentListQuery({
  limit = 50,
  status,
  offset = 0
}: { limit?: number; status?: DeploymentListStatus; offset?: number } = {}) {
  const params = new URLSearchParams();
  if (status) params.set("status", status);
  if (limit !== 50) params.set("limit", String(limit));
  if (offset > 0) params.set("offset", String(offset));
  const path = "/api/recipes/deployments" + (params.size ? `?${params}` : "");
  const key = offset > 0 ? { limit, status, offset } : { limit, status };
  return {
    queryKey: ["recipe-deployments", key] as const,
    queryFn: ({ signal }: { signal: AbortSignal }) => apiFetch<DeploymentList>(path, { signal })
  };
}
