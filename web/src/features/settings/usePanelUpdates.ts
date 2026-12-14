import { computed, inject, provide, ref, watch, type InjectionKey } from "vue";
import { useIsMutating, useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import { useRoute } from "vue-router";
import { apiFetch } from "@/shared/api/client";
import { panelUpdateQuery, updateEndpoint, type PanelUpdateStatus } from "@/shared/api/panelUpdates";
import { useUiStore } from "@/shared/stores/uiStore";

export const panelInstallKey = ["system-updates", "install"] as const;

function installing(state?: string) {
  return state === "queued" || state === "running";
}

// 控制台共用一个轮询器和一次手动检查。只有管理员点击按钮才会 POST。
function createPanelUpdates() {
  const client = useQueryClient();
  const ui = useUiStore();
  const route = useRoute();
  const verifyingRequest = ref(false);
  const verifyBaselineUpdatedAt = ref(0);
  let consecutiveIdleChecks = 0;
  const installPending = useIsMutating({ mutationKey: panelInstallKey });
  const query = useQuery({
    ...panelUpdateQuery,
    refetchInterval: ({ state }) => {
      const data = state.data;
      if (verifyingRequest.value || installing(data?.install_state) || data?.checking) return 2_500;
      // 初次启动时面板会先就绪，随后才开始检查发行。短暂重读缓存，不反复请求 GitHub。
      if (data && !data.latest && !data.check_error && state.dataUpdateCount < 4) return 2_500;
      return route.path === "/settings" || !data?.latest || state.error ? 60_000 : 600_000;
    }
  });
  const status = query.data;
  const activeInstall = computed(() => installing(status.value?.install_state));
  const waiting = computed(() => activeInstall.value || verifyingRequest.value || installPending.value > 0);
  const requestError = ref("");

  function startInstallVerification(): void {
    verifyBaselineUpdatedAt.value = query.dataUpdatedAt.value;
    consecutiveIdleChecks = 0;
    verifyingRequest.value = true;
  }

  function stopInstallVerification(): void {
    verifyingRequest.value = false;
    consecutiveIdleChecks = 0;
  }

  watch(query.dataUpdatedAt, (updatedAt) => {
    if (!verifyingRequest.value) return;
    // 忽略进入断连复核态之前或同时刻返回的旧缓存刷新，避免提前熄灭复核态。
    if (updatedAt <= verifyBaselineUpdatedAt.value) return;
    const state = status.value?.install_state;
    if (installing(state) || state === "succeeded" || state === "failed") {
      stopInstallVerification();
      return;
    }
    // 仅在连续 2 次新查询均返回空闲态（跨越轮询间隔）后，才确认服务端未受理并结束复核。
    consecutiveIdleChecks += 1;
    if (consecutiveIdleChecks >= 2) {
      stopInstallVerification();
    }
  });
  watch(() => status.value?.checked_at, () => { requestError.value = ""; });

  const check = useMutation({
    mutationKey: ["system-updates", "check"],
    mutationFn: () => apiFetch<PanelUpdateStatus>(updateEndpoint + "/check", { method: "POST" }),
    onSuccess: async (result) => {
      await client.cancelQueries({ queryKey: panelUpdateQuery.queryKey });
      requestError.value = "";
      client.setQueryData(panelUpdateQuery.queryKey, result);
      const tag = result.latest?.tag;
      if (result.check_error) {
        ui.notify("error", "检查更新失败", result.check_error);
      } else if (result.checking || !tag) {
        ui.notify("info", result.checking ? "正在检查更新" : "暂未获取到正式版本");
      } else if (result.comparison === "available") {
        ui.notify("info", `发现新版本 ${tag}`, "点击最新版本号查看更新说明");
      } else if (result.comparison === "current") {
        ui.notify("success", `已是最新版 ${tag}`);
      } else {
        ui.notify("info", `最新正式版为 ${tag}`, result.comparison === "ahead" ? "当前版本较新" : "当前构建无法自动比较版本");
      }
    },
    onError: (error) => {
      requestError.value = error.message || "请稍后重试";
      ui.notify("error", "检查更新失败", requestError.value);
    }
  });
  const checking = computed(() => check.isPending.value || !!status.value?.checking);
  const checkError = computed(() => requestError.value || status.value?.check_error);
  const stale = computed(() => !!checkError.value || query.isError.value);
  const available = computed(() => !stale.value && !waiting.value &&
    status.value?.comparison === "available" && !!status.value.latest?.tag);

  function checkNow() {
    if (checking.value || waiting.value) return;
    check.mutate();
  }
  return {
    query, status, checking, checkError, stale, available, checkNow, activeInstall, waiting,
    verifyingRequest, startInstallVerification, stopInstallVerification
  };
}

const updatesKey: InjectionKey<ReturnType<typeof createPanelUpdates>> = Symbol("控制台版本");

export function providePanelUpdates() {
  const updates = createPanelUpdates();
  provide(updatesKey, updates);
  return updates;
}

export function usePanelUpdates() {
  const updates = inject(updatesKey);
  if (!updates) throw new Error("版本检查需要控制台布局");
  return updates;
}
