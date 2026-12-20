import { computed, reactive, ref, watch } from "vue";
import { useMutation, useQueryClient } from "@tanstack/vue-query";
import { ApiError, apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatShortTime } from "@/shared/utils/format";
import {
  computeExpiryIso,
  gatewayKeyPath,
  normalizeAllowedModels,
  toggleScopeWithMcpRule,
  toLocalDatetimeInput,
  type ExpiryPreset
} from "./gatewayKeyPolicy";

type GatewayKey = components["schemas"]["GatewayKey"];
type GatewayKeyCreateResult = components["schemas"]["GatewayKeyCreateResult"];
export type PolicyGatewayKey = GatewayKey & {
  allowed_models?: string[] | null;
  expires_at?: string | null;
  is_expired?: boolean;
};

// 与抽屉共享生命周期，切到请求记录页时保留未提交的编辑和在途请求。
export function useGatewayKeyEditor(isOpen: () => boolean, keyCount: () => number) {
  const ui = useUiStore();
  const queryClient = useQueryClient();
  const policyFormExpanded = ref(true);
  const editingKey = ref<PolicyGatewayKey | null>(null);
  const formError = ref("");
  const customModelInput = ref("");

  const form = reactive({
    name: "",
    rate_limit_rpm: 60,
    scopes: ["chat", "messages", "images", "videos", "audio", "embeddings", "mcp_read"] as string[],
    expiryPreset: "never" as ExpiryPreset,
    customExpiryLocal: "",
    restrictModels: false,
    allowedModels: [] as string[]
  });

  const latestIssuedKey = ref<GatewayKeyCreateResult | null>(null);
  const origExpiryLocal = ref("");
  const origExpiryIso = ref("");

  const isEditMode = computed(() => Boolean(editingKey.value));
  const hasScopeSelected = computed(() => form.scopes.length > 0);
  const hasMcpRead = computed(() => form.scopes.includes("mcp_read"));
  const hasMcpFull = computed(() => form.scopes.includes("mcp"));

  // 编辑既有密钥时，若未改动原始自定义到期时间（含已过期密钥），允许直接保存备注/限速/白名单等字段
  const isUnchangedOriginalExpiry = computed(() =>
    Boolean(
      editingKey.value &&
      origExpiryIso.value &&
      form.expiryPreset === "custom" &&
      form.customExpiryLocal.trim() === origExpiryLocal.value
    )
  );

  const expiryPreviewText = computed(() => {
    if (form.expiryPreset === "never") return "长期有效（永不过期）";
    if (isUnchangedOriginalExpiry.value) {
      const origMs = new Date(origExpiryIso.value).getTime();
      if (Number.isFinite(origMs) && origMs <= Date.now()) {
        return `保持原到期时间（已于 ${formatShortTime(origExpiryIso.value)} 过期，可直接保存其他字段）`;
      }
      return `将于 ${formatShortTime(origExpiryIso.value)} 自动失效`;
    }
    const iso = computeExpiryIso(form.expiryPreset, form.customExpiryLocal);
    if (!iso) return "请选择晚于当前时刻的有效到期时间";
    return `将于 ${formatShortTime(iso)} 自动失效`;
  });

  // 已有 >= 2 把密钥且刚打开抽屉时默认折叠新建区，释放首屏空间给密钥治理列表
  watch(
    () => [isOpen(), keyCount()] as const,
    ([open, count], prev) => {
      if (open && (!prev || !prev[0])) {
        editingKey.value = null;
        formError.value = "";
        policyFormExpanded.value = count < 2;
      }
    },
    { immediate: true }
  );

  function resetCreateForm(): void {
    editingKey.value = null;
    form.name = "";
    form.rate_limit_rpm = 60;
    form.scopes = ["chat", "messages", "images", "videos", "audio", "embeddings", "mcp_read"];
    form.expiryPreset = "never";
    form.customExpiryLocal = "";
    origExpiryLocal.value = "";
    origExpiryIso.value = "";
    form.restrictModels = false;
    form.allowedModels = [];
    customModelInput.value = "";
    formError.value = "";
  }

  function startEditKey(k: PolicyGatewayKey): void {
    editingKey.value = k;
    policyFormExpanded.value = true;
    formError.value = "";
    form.name = k.name;
    form.rate_limit_rpm = k.rate_limit_rpm || 60;
    form.scopes = Array.isArray(k.scopes) && k.scopes.length > 0 ? [...k.scopes] : ["chat"];
    if (k.expires_at) {
      const localVal = toLocalDatetimeInput(k.expires_at);
      form.expiryPreset = "custom";
      form.customExpiryLocal = localVal;
      origExpiryLocal.value = localVal;
      origExpiryIso.value = k.expires_at;
    } else {
      form.expiryPreset = "never";
      form.customExpiryLocal = "";
      origExpiryLocal.value = "";
      origExpiryIso.value = "";
    }
    const existingModels = normalizeAllowedModels(k.allowed_models || []);
    form.restrictModels = existingModels.length > 0;
    form.allowedModels = existingModels;
    customModelInput.value = "";
  }

  function cancelEdit(): void {
    resetCreateForm();
    if (keyCount() >= 2) {
      policyFormExpanded.value = false;
    }
  }

  function toggleScope(val: string): void {
    formError.value = "";
    form.scopes = toggleScopeWithMcpRule(form.scopes, val);
  }

  function applyScopePreset(scopes: readonly string[]): void {
    formError.value = "";
    form.scopes = [...scopes];
  }

  function toggleAllowedModel(model: string): void {
    const clean = model.trim();
    if (!clean) return;
    if (form.allowedModels.some((m) => m.toLowerCase() === clean.toLowerCase())) {
      form.allowedModels = form.allowedModels.filter((m) => m.toLowerCase() !== clean.toLowerCase());
    } else {
      form.allowedModels = normalizeAllowedModels([...form.allowedModels, clean]);
    }
  }

  function addCustomAllowedModel(): void {
    const raw = customModelInput.value.trim();
    if (!raw) return;
    const parts = raw.split(/[,，\s]+/).map((s) => s.trim()).filter(Boolean);
    form.allowedModels = normalizeAllowedModels([...form.allowedModels, ...parts]);
    customModelInput.value = "";
  }

  const createMutation = useMutation({
    mutationFn: (payload: {
      name: string;
      rate_limit_rpm: number;
      scopes: string[];
      expires_at?: string;
      allowed_models?: string[];
    }) =>
      apiFetch<GatewayKeyCreateResult>("/api/gateway/keys", {
        method: "POST",
        body: payload
      }),
    onSuccess: (res) => {
      // 先取消在途旧列表查询并立即将新签密钥写入缓存，杜绝旧 GET 响应晚到触发 watch(keys) 清空新签明文横幅
      void queryClient.cancelQueries?.({ queryKey: ["gateway-keys"] });
      queryClient.setQueryData?.<{ items: PolicyGatewayKey[] | null; total: number }>(["gateway-keys"], (old) => {
        if (!old?.items) return old;
        const createdKey: PolicyGatewayKey = { ...(res.key as PolicyGatewayKey), raw_key: res.raw_key };
        const existed = old.items.some((item) => item.id === createdKey.id);
        const items = existed
          ? old.items.map((item) => (item.id === createdKey.id ? createdKey : item))
          : [createdKey, ...old.items];
        return { ...old, items, total: existed ? old.total : old.total + 1 };
      });
      latestIssuedKey.value = res;
      resetCreateForm();
      policyFormExpanded.value = true;
      ui.notify("success", `新网关密钥「${res.key.name}」已签发`, "密钥已加密存档，可从列表复制或填入试验场");
      void queryClient.invalidateQueries({ queryKey: ["gateway-keys"] });
    },
    onError: (err) => {
      formError.value = err instanceof Error ? err.message : "签发密钥失败";
    }
  });

  const patchPolicyMutation = useMutation({
    mutationFn: (payload: {
      path: string;
      hadFixedMode?: boolean;
      body: {
        name?: string;
        rate_limit_rpm?: number;
        scopes?: string[];
        expires_at?: string;
        allowed_models?: string[];
      };
    }) =>
      apiFetch<PolicyGatewayKey>(payload.path, {
        method: "PATCH",
        body: payload.body
      }),
    onSuccess: (updated, variables) => {
      const hadFixedMode = Boolean(variables?.hadFixedMode || editingKey.value?.fixed_mode);
      ui.notify("success", `密钥「${updated.name}」策略已热更新`, "新权限与限速已实时生效，无需更换密钥明文");
      cancelEdit();
      void queryClient.invalidateQueries({ queryKey: ["gateway-keys"] });
      // 原先绑定运行模式的独立密钥放宽升级为普通密钥后，后端返回的 fixed_mode 会清空，必须同样失效部署快照
      if (hadFixedMode || updated.fixed_mode) {
        void queryClient.invalidateQueries({ queryKey: ["recipe-deployments"] });
      }
    },
    onError: (err) => {
      formError.value = err instanceof Error ? err.message : "保存密钥策略失败";
      if (err instanceof ApiError && err.status === 409) {
        void queryClient.invalidateQueries({ queryKey: ["gateway-keys"] });
        void queryClient.invalidateQueries({ queryKey: ["recipe-deployments"] });
      }
    }
  });

  function handlePolicySubmit(): void {
    formError.value = "";
    if (form.scopes.length === 0) {
      formError.value = "请至少勾选 1 项授权作用域（禁止空作用域提交）";
      return;
    }
    if (form.restrictModels && customModelInput.value.trim()) {
      addCustomAllowedModel();
    }
    const cleanModels = form.restrictModels ? normalizeAllowedModels(form.allowedModels) : [];
    if (form.restrictModels && cleanModels.length === 0) {
      formError.value = "已启用模型白名单模式，请至少选择或输入 1 款允许调用的模型，或切回「不限模型」";
      return;
    }
    const preserveOrigExpiry = isUnchangedOriginalExpiry.value;
    const expiresIso = preserveOrigExpiry
      ? origExpiryIso.value
      : computeExpiryIso(form.expiryPreset, form.customExpiryLocal);
    if (expiresIso === null) {
      formError.value = "自定义过期时间无效或早于当前时刻，请重新选择";
      return;
    }
    const cleanName = form.name.trim() || "试验场与外部客户端密钥";
    const rpm = Math.max(1, Math.min(100000, Math.round(Number(form.rate_limit_rpm) || 60)));

    if (editingKey.value) {
      // 改备注或续期时不得把旧授权、原有有效期等字段覆盖回服务器。
      const original = editingKey.value;
      patchPolicyMutation.mutate({
        path: gatewayKeyPath(original),
        hadFixedMode: Boolean(original.fixed_mode),
        body: {
          ...(cleanName === original.name ? {} : { name: cleanName }),
          ...(rpm === original.rate_limit_rpm ? {} : { rate_limit_rpm: rpm }),
          ...(JSON.stringify(form.scopes) === JSON.stringify(original.scopes || []) ? {} : { scopes: [...form.scopes] }),
          ...(preserveOrigExpiry || expiresIso === (original.expires_at || "") ? {} : { expires_at: expiresIso }),
          ...(JSON.stringify(cleanModels) === JSON.stringify(original.allowed_models || []) ? {} : { allowed_models: cleanModels })
        }
      });
    } else {
      createMutation.mutate({
        name: cleanName,
        rate_limit_rpm: rpm,
        scopes: [...form.scopes],
        ...(expiresIso ? { expires_at: expiresIso } : {}),
        ...(cleanModels.length > 0 ? { allowed_models: cleanModels } : {})
      });
    }
  }

  return {
    form, formError, editingKey, latestIssuedKey, policyFormExpanded, customModelInput,
    isEditMode, hasScopeSelected, hasMcpRead, hasMcpFull, expiryPreviewText,
    creating: createMutation.isPending, saving: patchPolicyMutation.isPending,
    resetCreateForm, startEditKey, cancelEdit, handlePolicySubmit,
    toggleScope, applyScopePreset, toggleAllowedModel, addCustomAllowedModel
  };
}
