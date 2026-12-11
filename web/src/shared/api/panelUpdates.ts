import { queryOptions } from "@tanstack/vue-query";
import { apiFetch } from "./client";
import type { components } from "./schema.generated";

export type PanelUpdateStatus = components["schemas"]["PanelUpdateStatus"];
export const updateEndpoint = "/api/system/updates";
export const panelUpdateQuery = queryOptions({
  queryKey: ["system-updates"],
  queryFn: ({ signal }) => apiFetch<PanelUpdateStatus>(updateEndpoint, { signal, timeoutMs: 8_000 }),
  staleTime: 60_000,
  retry: false
});
