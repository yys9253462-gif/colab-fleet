import { computed, inject, provide, reactive, ref, watch, type InjectionKey, type Ref } from "vue";
import { useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import { useUiStore } from "@/shared/stores/uiStore";

type Settings = components["schemas"]["SystemSettingsOut"];
const queryKey = ["system-settings"];

function editableFields(saved?: Settings) {
  return {
    mode: saved?.mode === "simulation" ? "simulation" as const : "live" as const,
    site_title: saved?.site_title || "星穹算力台",
    privacy_mask_default: Boolean(saved?.privacy_mask_default),
    keep_alive_default_interval_seconds: saved?.keep_alive_default_interval_seconds || 300,
    billing_reconcile_interval_seconds: saved?.billing_reconcile_interval_seconds || 900
  };
}

type Fields = ReturnType<typeof editableFields>;
const keys = Object.keys(editableFields()) as (keyof Fields)[];

function createSettingsDraft(enabled: Ref<boolean>) {
  const ui = useUiStore();
  const queryClient = useQueryClient();
  const query = useQuery({
    queryKey,
    queryFn: () => apiFetch<Settings>("/api/settings"),
    enabled
  });
  const form = reactive(editableFields());
  const proxyInput = ref("");

  // 告警或备份也会刷新配置。保留用户正在编辑的字段，其余字段跟随最新服务端值。
  watch(query.data, (saved, previous) => {
    if (!saved) return;
    const before = editableFields(previous);
    const after = editableFields(saved);
    function merge<K extends keyof Fields>(key: K) {
      if (!previous || form[key] === before[key]) form[key] = after[key];
    }
    keys.forEach(merge);
  }, { immediate: true, flush: "sync" });

  function reset() {
    if (!query.data.value) return;
    Object.assign(form, editableFields(query.data.value));
    proxyInput.value = "";
  }

  const dirty = computed(() => {
    if (!query.data.value) return false;
    const saved = editableFields(query.data.value);
    return Boolean(proxyInput.value.trim()) || keys.some(key => form[key] !== saved[key]);
  });

  const save = useMutation({
    mutationFn: () => {
      if (!query.data.value) throw new Error("请先重新读取设置");
      const body = {
        ...form,
        site_title: form.site_title.trim() || "星穹算力台",
        keep_alive_default_interval_seconds: Math.max(60, Math.min(1800, Math.round(form.keep_alive_default_interval_seconds || 300))),
        billing_reconcile_interval_seconds: Math.max(60, Math.min(86400, Math.round(form.billing_reconcile_interval_seconds || 900))),
        ...(proxyInput.value.trim() ? { default_proxy_url: proxyInput.value.trim() } : {})
      };
      return apiFetch<Settings>("/api/settings", { method: "PATCH", body });
    },
    onSuccess: saved => {
      const modeChanged = saved.mode !== query.data.value?.mode;
      Object.assign(form, editableFields(saved));
      proxyInput.value = "";
      queryClient.setQueryData(queryKey, saved);
      ui.applySystemSettings({ siteTitle: saved.site_title, privacyMaskDefault: saved.privacy_mask_default });
      ui.notify("success", "系统设置已保存");
      if (modeChanged) {
        void queryClient.invalidateQueries();
      } else {
        void queryClient.invalidateQueries({ queryKey });
        void queryClient.invalidateQueries({ queryKey: ["system-preflight"] });
      }
    },
    onError: error => ui.notify("error", "保存系统设置失败", error.message)
  });

  const clearProxy = useMutation({
    mutationFn: () => apiFetch<Settings>("/api/settings", { method: "PATCH", body: { default_proxy_url: "" } }),
    onSuccess: saved => {
      proxyInput.value = "";
      queryClient.setQueryData(queryKey, saved);
      void queryClient.invalidateQueries({ queryKey });
      ui.notify("success", "已清空全局默认出口代理");
    },
    onError: error => ui.notify("error", "清空默认代理失败", error.message)
  });

  const busy = computed(() => save.isPending.value || clearProxy.isPending.value);
  return { query, form, dirty, proxyInput, save, reset, clearProxy, busy };
}

const draftKey: InjectionKey<ReturnType<typeof createSettingsDraft>> = Symbol("设置草稿");

export function provideSettingsDraft(enabled: Ref<boolean>) {
  provide(draftKey, createSettingsDraft(enabled));
}

export function useSettingsDraft() {
  const draft = inject(draftKey);
  if (!draft) throw new Error("设置表单需要在系统设置页面中使用");
  return draft;
}
