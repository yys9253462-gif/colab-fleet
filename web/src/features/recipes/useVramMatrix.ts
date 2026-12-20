import { ref, shallowRef, watch, type ComputedRef } from "vue";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";

type MatrixRequest = Partial<components["schemas"]["VRAMMatrixRequest"]>;
type MatrixResponse = components["schemas"]["VRAMMatrixResponse"];

export function describeEstimate(result: MatrixResponse): string {
  if (result.estimate_basis === "architecture") return "按模型结构估算";
  if (result.estimate_basis === "recipe_baseline") return "按配方基线估算";
  return "通用估算（实际占用可能有差异）";
}

export function useVramMatrix(request: ComputedRef<MatrixRequest | null>) {
  const result = shallowRef<MatrixResponse | null>(null);
  const updatedAt = ref(0);
  const requestedAt = ref(0);
  const error = ref("");
  const loading = ref(false);
  const revision = ref(0);

  watch([request, revision], ([body], _, onCleanup) => {
    result.value = null;
    error.value = "";
    loading.value = Boolean(body);
    if (!body) return;

    const controller = new AbortController();
    const timer = window.setTimeout(async () => {
      const reqStartedAt = Date.now();
      try {
        const response = await apiFetch<MatrixResponse>("/api/recipes/vram-matrix", {
          method: "POST", body, signal: controller.signal
        });
        if (!controller.signal.aborted) {
          result.value = response;
          requestedAt.value = reqStartedAt;
          updatedAt.value = Date.now();
        }
      } catch (err) {
        if (!controller.signal.aborted) error.value = err instanceof Error ? err.message : "显存估算失败";
      } finally {
        if (!controller.signal.aborted) loading.value = false;
      }
    }, 100);
    onCleanup(() => {
      window.clearTimeout(timer);
      controller.abort();
    });
  }, { immediate: true, flush: "sync" });

  function retry(): void {
    revision.value++;
  }
  return { result, updatedAt, requestedAt, error, loading, retry };
}
