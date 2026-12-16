import { computed, ref, watch, type Ref, type ComputedRef } from "vue";
import type { components } from "@/shared/api/schema.generated";
import { safeSession } from "@/shared/utils/safeStorage";

type Deployment = components["schemas"]["RecipeDeploymentOut"];
const SESSION_KEY = "nexus_v2_playground_session_api_key";
const MANUAL = "nexus_v2_playground_manual_key";

// 页面只记住用户明确选择的会话密钥。部署专属密钥按当前模型从内存取，切换时不沿用。
export function usePlaygroundKey(
  deployments: ComputedRef<Deployment[]>,
  compatible: ComputedRef<Deployment[]>,
  model: ComputedRef<string>,
  tab: Readonly<Ref<string>>
) {
  const stored = safeSession.getItem(SESSION_KEY) || "";
  const manual = ref<string | null>(stored || (safeSession.getItem(MANUAL) === "empty" ? "" : null));
  const incoming = ref<{ id?: string; model: string; tab: string; key: string } | null>(null);

  function useDeploymentKey() {
    manual.value = null;
    safeSession.removeItem(SESSION_KEY);
    safeSession.removeItem(MANUAL);
  }

  // 旧版把专属密钥和手填值写入同一个槽。只在精确匹配已知专属密钥时迁移。
  if (stored && !safeSession.getItem(MANUAL)) {
    watch(deployments, list => {
      if (manual.value === stored && !safeSession.getItem(MANUAL) &&
          list.some(dep => dep.gateway_access?.api_key === stored)) {
        useDeploymentKey();
      }
    }, { immediate: true, flush: "sync" });
  }

  watch([model, tab], ([name, active]) => {
    const draft = incoming.value;
    if (draft && (draft.model !== name || draft.tab !== active)) incoming.value = null;
  });
  // 只有旧快照需要屏蔽。刷新后新对象可携带轮换后的同 ID 新密钥。
  const retired = ref(new WeakMap<object, string>());
  function invalidateKey(key: { id: string; raw_key?: string; key_prefix?: string }) {
    const matches = (value?: string | null) => {
      if (!value) return false;
      if (key.raw_key) return value === key.raw_key;
      const [head, tail, extra] = (key.key_prefix || "").split("...");
      if (!head || extra !== undefined) return false;
      if (tail === undefined) return value.startsWith(head);
      return tail.length > 0 && value.length >= head.length + tail.length &&
        value.startsWith(head) && value.endsWith(tail);
    };
    for (const dep of deployments.value) {
      const access = dep.gateway_access;
      if (access && (access.api_key_id === key.id || matches(access.api_key))) retired.value.set(access, access.api_key || "");
    }
    if (matches(incoming.value?.key)) incoming.value = null;
    if (matches(manual.value?.trim())) useDeploymentKey();
  }
  const deploymentKey = computed(() => {
    const name = model.value;
    if (!name) return "";
    const draft = incoming.value;
    const matches = compatible.value.filter(dep => dep.model_name.trim() === name &&
      (!dep.gateway_access || retired.value.get(dep.gateway_access) !== dep.gateway_access.api_key));
    const exact = draft?.id && draft.model === name ? matches.find(d => d.id === draft.id) : null;
    const current = exact || matches.find(dep => dep.gateway_access?.api_key?.trim());
    if (current?.gateway_access?.api_key) return current.gateway_access.api_key.trim();
    if (draft?.model !== name || draft.tab !== tab.value) return "";
    // 首次下发时部署列表可能尚未刷新。只允许本次跳转指定的模型和部署使用一次性密钥。
    if (draft.id && !matches.some(d => d.id === draft.id) && deployments.value.some(d => d.id === draft.id)) return "";
    return draft.key;
  });
  const apiKeyInput = computed({
    get: () => manual.value ?? deploymentKey.value,
    set: (value: string) => {
      manual.value = value;
      const clean = value.trim();
      if (clean) {
        safeSession.setItem(SESSION_KEY, clean);
        safeSession.setItem(MANUAL, "1");
      } else {
        safeSession.removeItem(SESSION_KEY);
        safeSession.setItem(MANUAL, "empty");
      }
    }
  });
  function receiveDeploymentKey(id: string | undefined, name: string, key: string) {
    incoming.value = { id, model: name.trim(), tab: tab.value, key: key.trim() };
  }
  // 首屏部署拉回后自动校正同模型的真实模态页签时，同步迁移一次性密钥的目标页签，避免误清。
  function syncDeploymentKeyTab(name: string, nextTab: string) {
    const draft = incoming.value;
    if (draft && draft.model === name.trim()) {
      incoming.value = { ...draft, tab: nextTab };
    }
  }
  return {
    apiKeyInput,
    invalidateKey,
    receiveDeploymentKey,
    syncDeploymentKeyTab,
    useDeploymentKey,
    usingDeploymentKey: computed(() => manual.value === null && !!deploymentKey.value),
    canUseDeploymentKey: computed(() => manual.value !== null && !!deploymentKey.value && manual.value.trim() !== deploymentKey.value)
  };
}
