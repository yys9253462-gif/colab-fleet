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
  const deploymentKey = computed(() => {
    const name = model.value;
    if (!name) return "";
    const draft = incoming.value;
    const matches = compatible.value.filter(dep => dep.model_name.trim() === name);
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
    incoming.value = { id, model: name, tab: tab.value, key: key.trim() };
  }
  return {
    apiKeyInput,
    receiveDeploymentKey,
    useDeploymentKey,
    usingDeploymentKey: computed(() => manual.value === null && !!deploymentKey.value),
    canUseDeploymentKey: computed(() => manual.value !== null && !!deploymentKey.value && manual.value.trim() !== deploymentKey.value)
  };
}
