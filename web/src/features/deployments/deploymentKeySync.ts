import type { QueryClient } from "@tanstack/vue-query";
import type { components } from "@/shared/api/schema.generated";

type Deployment = components["schemas"]["RecipeDeploymentOut"];
type DeploymentList = components["schemas"]["DeploymentListResponse"];

export function sameModel(dep: Deployment, changed: Deployment): boolean {
  return dep.mode === changed.mode && dep.model_name === changed.model_name;
}

/** 活跃部署是否处于关闭固定密钥后的乐观拆分同步期（尚未从服务端拉回该卡最新独立密钥与 key_version）。 */
export function isDeploymentKeyPending(dep?: Pick<Deployment, "gateway_access"> | null): boolean {
  const access = dep?.gateway_access as (Deployment["gateway_access"] & { key_sync_pending?: boolean }) | undefined;
  if (!access) return false;
  if (access.key_sync_pending) return true;
  return (
    !access.key_version?.trim() &&
    !access.api_key &&
    !access.api_key_id &&
    !access.api_key_prefix &&
    !access.key_unavailable_reason
  );
}

// 保留每台卡各自的路由与协议。关闭固定时，回执只含当前卡密钥，
// 其他卡在列表重新拉取前清空凭据和含旧凭据的示例。
export function updateDeploymentKey(dep: Deployment, changed: Deployment, split: boolean): Deployment {
  if (!sameModel(dep, changed) || ["failed", "stopped"].includes(dep.status)) return dep;
  if (dep.id === changed.id) return { ...dep, fixed_model_key: changed.fixed_model_key, gateway_access: changed.gateway_access };
  if (!changed.fixed_model_key && !split) return dep;
  const shared = changed.fixed_model_key ? changed.gateway_access : undefined;
  const splitPending = !changed.fixed_model_key && split;
  return {
    ...dep,
    fixed_model_key: changed.fixed_model_key,
    gateway_access: dep.gateway_access && {
      ...dep.gateway_access,
      api_key: shared?.api_key,
      api_key_id: shared?.api_key_id,
      api_key_prefix: shared?.api_key_prefix || "",
      key_version: shared?.key_version,
      key_unavailable_reason: shared?.key_unavailable_reason,
      curl_example: "",
      python_example: "",
      client_presets: null,
      key_notice: shared?.key_notice || "",
      ...(splitPending ? { key_sync_pending: true } : { key_sync_pending: undefined })
    }
  };
}

export async function syncDeploymentKeys(client: QueryClient, changed: Deployment, split = false, replacedIds: string[] = []): Promise<void> {
  const lists = { queryKey: ["recipe-deployments"] };
  const keys = { queryKey: ["gateway-keys"] };
  await Promise.all([client.cancelQueries(lists), client.cancelQueries(keys)]);
  client.setQueriesData<DeploymentList>(lists, old => old?.items ? {
    ...old,
    items: old.items.map(dep => replacedIds.includes(dep.id)
      ? { ...dep, status: "stopped", fixed_model_key: false, gateway_access: undefined }
      : updateDeploymentKey(dep, changed, split))
  } : old);
  client.removeQueries({ ...keys, type: "inactive" });
  void client.invalidateQueries(keys);
  void client.invalidateQueries(lists);
}
