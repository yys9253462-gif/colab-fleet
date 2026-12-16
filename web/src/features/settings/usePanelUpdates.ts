import { computed, inject, provide, ref, watch, type InjectionKey } from "vue";
import { useIsMutating, useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import { useRoute } from "vue-router";
import { apiFetch } from "@/shared/api/client";
import { panelUpdateQuery, updateEndpoint, type PanelUpdateStatus } from "@/shared/api/panelUpdates";
import { useUiStore } from "@/shared/stores/uiStore";

export const panelInstallKey = ["system-updates", "install"] as const;

interface InstallVerifyBaseline {
  state: string;
  tag: string;
  message: string;
}

function installing(state?: string) {
  return state === "queued" || state === "running";
}

function normalizeVersionTag(raw?: string): string {
  return (raw || "").trim().replace(/^v/i, "").split("+")[0];
}

/**
 * 核对服务端最新状态是否证明本次目标版本标签已实际入队、运行或完成，防止旧升级记录误终结复核并吞掉断连报错。
 */
export function isTargetInstallAccepted(
  data: PanelUpdateStatus | undefined,
  targetTag: string,
  baseline: InstallVerifyBaseline | null
): boolean {
  if (!data) return false;
  const state = data.install_state;
  const tag = (data.install_tag || "").trim();
  const target = targetTag.trim();
  if (installing(state) && (!target || tag === target)) return true;
  if (target && data.current_version && normalizeVersionTag(data.current_version) === normalizeVersionTag(target)) {
    return true;
  }
  if (!target) {
    return state === "succeeded" || state === "failed";
  }
  if (tag !== target) {
    return false;
  }
  if (state === "succeeded") {
    return !baseline || baseline.tag !== target || baseline.state !== "succeeded";
  }
  if (state === "failed") {
    return (
      !baseline ||
      baseline.tag !== target ||
      baseline.state !== "failed" ||
      (data.install_message || "") !== baseline.message
    );
  }
  return false;
}

// 控制台共用一个轮询器和一次手动检查。只有管理员点击按钮才会 POST。
function createPanelUpdates() {
  const client = useQueryClient();
  const ui = useUiStore();
  const route = useRoute();
  const verifyingRequest = ref(false);
  const verifyTargetTag = ref("");
  const verifyUnconfirmed = ref(false);
  const verifyBaselineUpdatedAt = ref(0);
  let verifyBaseline: InstallVerifyBaseline | null = null;
  let consecutiveUnconfirmedChecks = 0;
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

  function startInstallVerification(targetTag = "", baseline?: InstallVerifyBaseline | null): void {
    verifyBaselineUpdatedAt.value = query.dataUpdatedAt.value;
    verifyTargetTag.value = targetTag.trim();
    verifyBaseline = baseline ?? {
      state: status.value?.install_state || "idle",
      tag: (status.value?.install_tag || "").trim(),
      message: status.value?.install_message || ""
    };
    verifyUnconfirmed.value = false;
    consecutiveUnconfirmedChecks = 0;
    verifyingRequest.value = true;
  }

  function stopInstallVerification(clearUnconfirmed = false): void {
    verifyingRequest.value = false;
    consecutiveUnconfirmedChecks = 0;
    if (clearUnconfirmed) {
      verifyUnconfirmed.value = false;
      verifyTargetTag.value = "";
      verifyBaseline = null;
    }
  }

  watch(query.dataUpdatedAt, (updatedAt) => {
    if (!verifyingRequest.value) return;
    // 忽略进入断连复核态之前或同时刻返回的旧缓存刷新，避免提前熄灭复核态。
    if (updatedAt <= verifyBaselineUpdatedAt.value) return;
    if (isTargetInstallAccepted(status.value, verifyTargetTag.value, verifyBaseline)) {
      verifyUnconfirmed.value = false;
      stopInstallVerification();
      return;
    }
    // 仅在连续 2 次新查询均未确认目标版本入队或完成（跨越轮询间隔）后，才判定服务端未受理并显式报错。
    consecutiveUnconfirmedChecks += 1;
    if (consecutiveUnconfirmedChecks >= 2) {
      verifyUnconfirmed.value = true;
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
    verifyingRequest, verifyTargetTag, verifyUnconfirmed, startInstallVerification, stopInstallVerification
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
