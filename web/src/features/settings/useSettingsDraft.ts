import { clearSessionDrafts } from "@/shared/utils/sessionDrafts";
import { computed, inject, provide, reactive, ref, watch, type InjectionKey, type Ref } from "vue";
import { useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import { useAuthStore } from "@/shared/stores/authStore";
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

function normalizedFields(fields: Fields): Fields {
  return {
    ...fields,
    site_title: fields.site_title.trim() || "星穹算力台",
    keep_alive_default_interval_seconds: Math.max(60, Math.min(1800, Math.round(fields.keep_alive_default_interval_seconds || 300))),
    billing_reconcile_interval_seconds: Math.max(60, Math.min(86400, Math.round(fields.billing_reconcile_interval_seconds || 900)))
  };
}

function createSettingsDraft(enabled: Ref<boolean>) {
  const auth = useAuthStore();
  const ui = useUiStore();
  const queryClient = useQueryClient();
  const query = useQuery({
    queryKey,
    queryFn: () => apiFetch<Settings>("/api/settings"),
    enabled
  });
  const form = reactive(editableFields());
  const proxyInput = ref("");
  const hfTokenInput = ref("");

  // 告警或备份也会刷新配置。保留用户正在编辑的字段，其余字段跟随最新服务端值。
  watch(query.data, (saved, previous) => {
    if (!saved) return;
    const before = editableFields(previous);
    const draft = form;
    const after = editableFields(saved);
    function merge<K extends keyof Fields>(key: K) {
      if (!previous || draft[key] === before[key]) form[key] = after[key];
    }
    keys.forEach(merge);
  }, { immediate: true, flush: "sync" });

  function reset() {
    if (!query.data.value) return;
    Object.assign(form, editableFields(query.data.value));
    proxyInput.value = "";
    hfTokenInput.value = "";
  }

  const changes = computed(() => {
    if (!query.data.value) return {};
    const saved = normalizedFields(editableFields(query.data.value));
    const draft = normalizedFields(form);
    const patch: Record<string, unknown> = {};
    function includeChanged<K extends keyof Fields>(key: K) {
      if (draft[key] !== saved[key]) patch[key] = draft[key];
    }
    keys.forEach(includeChanged);
    const proxy = proxyInput.value.trim();
    if (proxy) patch.default_proxy_url = proxy;
    const hfTok = hfTokenInput.value.trim();
    if (hfTok) patch.hf_token = hfTok;
    return patch;
  });
  const dirty = computed(() => Object.keys(changes.value).length > 0);
  const changedSections = computed<string[]>(() => {
    const patch = changes.value;
    const sections: string[] = [];
    if ("mode" in patch || "site_title" in patch || "privacy_mask_default" in patch) {
      sections.push("站点设置");
    }
    if ("keep_alive_default_interval_seconds" in patch || "billing_reconcile_interval_seconds" in patch) {
      sections.push("显卡与保活");
    }
    if ("default_proxy_url" in patch) {
      sections.push("默认出口代理");
    }
    if ("hf_token" in patch) {
      sections.push("门禁访问令牌");
    }
    return sections;
  });

  const save = useMutation({
    mutationFn: async () => {
      if (!query.data.value) throw new Error("请先重新读取设置");
      const previousMode = query.data.value.mode;
      const submittedProxy = proxyInput.value;
      const submittedHF = hfTokenInput.value;
      const saved = dirty.value ? await apiFetch<Settings>("/api/settings", { method: "PATCH", body: changes.value }) : query.data.value;
      return { saved, previousMode, submittedProxy, submittedHF };
    },
    onSuccess: ({ saved, previousMode, submittedProxy, submittedHF }) => {
      const modeChanged = saved.mode !== previousMode;
      Object.assign(form, editableFields(saved));
      if (proxyInput.value === submittedProxy) proxyInput.value = "";
      if (hfTokenInput.value === submittedHF) hfTokenInput.value = "";
      queryClient.setQueryData(queryKey, saved);
      auth.syncRuntimeMode(saved.mode);
      ui.applySystemSettings({ siteTitle: saved.site_title, privacyMaskDefault: saved.privacy_mask_default });
      ui.notify("success", "系统设置已保存");
      if (modeChanged) {
        clearSessionDrafts();
        void queryClient.invalidateQueries();
      } else {
        void queryClient.invalidateQueries({ queryKey });
        void queryClient.invalidateQueries({ queryKey: ["system-preflight"] });
      }
    },
    onError: error => ui.notify("error", "保存系统设置失败", error.message)
  });

  const clearProxy = useMutation({
    mutationFn: async () => {
      const beforeProxy = proxyInput.value;
      const saved = await apiFetch<Settings>("/api/settings", { method: "PATCH", body: { default_proxy_url: "" } });
      return { saved, beforeProxy };
    },
    onSuccess: ({ saved, beforeProxy }) => {
      if (proxyInput.value === beforeProxy) proxyInput.value = "";
      queryClient.setQueryData(queryKey, saved);
      void queryClient.invalidateQueries({ queryKey });
      void queryClient.invalidateQueries({ queryKey: ["system-preflight"] });
      ui.notify("success", "已清空全局默认出口代理");
    },
    onError: error => ui.notify("error", "清空默认代理失败", error.message)
  });

  const clearHFToken = useMutation({
    mutationFn: async () => {
      const beforeHF = hfTokenInput.value;
      const saved = await apiFetch<Settings>("/api/settings", { method: "PATCH", body: { hf_token: "" } });
      return { saved, beforeHF };
    },
    onSuccess: ({ saved, beforeHF }) => {
      if (hfTokenInput.value === beforeHF) hfTokenInput.value = "";
      queryClient.setQueryData(queryKey, saved);
      void queryClient.invalidateQueries({ queryKey });
      void queryClient.invalidateQueries({ queryKey: ["system-preflight"] });
      ui.notify("success", "已清空 HuggingFace 门禁访问令牌");
    },
    onError: error => ui.notify("error", "清空 HuggingFace 令牌失败", error.message)
  });

  const busy = computed(() => save.isPending.value || clearProxy.isPending.value || clearHFToken.isPending.value);
  return { query, form, dirty, changedSections, proxyInput, hfTokenInput, save, reset, clearProxy, clearHFToken, busy };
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
