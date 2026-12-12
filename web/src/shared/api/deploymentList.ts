import type { components } from "./schema.generated";
import { apiFetch } from "./client";

type DeploymentList = components["schemas"]["DeploymentListResponse"];

// 总览读默认页，在线模型读 100 条，显卡池只读活跃部署。刷新时仍可按公共前缀覆盖这些视图。
export function deploymentListQuery({ limit = 50, status }: { limit?: number; status?: "active" } = {}) {
  const params = new URLSearchParams();
  if (status) params.set("status", status);
  if (limit !== 50) params.set("limit", String(limit));
  const path = "/api/recipes/deployments" + (params.size ? `?${params}` : "");
  return {
    queryKey: ["recipe-deployments", { limit, status }] as const,
    queryFn: ({ signal }: { signal: AbortSignal }) => apiFetch<DeploymentList>(path, { signal })
  };
}
