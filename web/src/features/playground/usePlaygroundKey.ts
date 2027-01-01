import { computed, ref, watch, type Ref, type ComputedRef } from "vue";
import type { components } from "@/shared/api/schema.generated";
import { safeSession } from "@/shared/utils/safeStorage";

type Deployment = components["schemas"]["RecipeDeploymentOut"];
const SESSION_KEY = "nexus_v2_playground_session_api_key";
const MANUAL = "nexus_v2_playground_manual_key";

// 页面只记住用户明确选择的会话密钥。部署专属密钥按当前模型及精确部署编号从内存取，切换时不沿用。
export function usePlaygroundKey(
  deployments: ComputedRef<Deployment[]>,
  compatible: ComputedRef<Deployment[]>,
  model: ComputedRef<string>,
  tab: Readonly<Ref<string>>,
  targetDeploymentId?: Readonly<Ref<string>>
) {
  const stored = safeSession.getItem(SESSION_KEY) || "";
  const manual = ref<string | null>(stored || (safeSession.getItem(MANUAL) === "empty" ? "" : null));
  const incoming = ref<{ id?: string; model: string; tab: string; key: string } | null>(null);

  function useDeploymentKey() {
    manual.value = null;
    safeSession.removeItem(SESSION_KEY);
    safeSession.removeItem(MANUAL);
  }

  function clearDeploymentKeyDraft() {
    incoming.value = null;
  }

  /** 运行模式切换时完整清理内存中的手填密钥、一次性入场密钥与已失效快照记录，杜绝跨模式串用 */
  function resetForModeSwitch() {
    useDeploymentKey();
    incoming.value = null;
    retired.value = new WeakMap<object, string>();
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
  }, { flush: "sync" });

  // 当同名模型切换精确部署实例或主动解除实例锁定时，立即清除旧的一次性入场草稿，杜绝继续沿用上一实例编号或密钥。
  if (targetDeploymentId) {
    watch(
      targetDeploymentId,
      (nextId, prevId) => {
        const cleanNext = (nextId || "").trim();
        const cleanPrev = (prevId || "").trim();
        if (cleanNext === cleanPrev) return;
        const draft = incoming.value;
        if (!draft) return;
        if (!cleanNext || draft.id !== cleanNext) {
          incoming.value = null;
        }
      },
      { flush: "sync" }
    );
  }
  // 一次性明文只覆盖跳转到列表首次拉回之间的空档。后续保留部署编号以跟随拆分，
  // 即使停服导致整条记录消失，也不能把旧密钥从草稿里恢复。
  watch(() => {
    const draft = incoming.value;
    if (!draft) return;
    return deployments.value.find(dep => draft.id ? dep.id === draft.id : dep.model_name.trim() === draft.model);
  }, (dep, previous) => {
    const draft = incoming.value;
    if (!draft) return;
    if (!dep) {
      if (previous && draft.id === previous.id) incoming.value = null;
      return;
    }
    const access = dep.gateway_access;
    // 兼容首屏只提供协议、没有任何密钥元数据的旧部署。
    if (access?.api_key || access?.api_key_id || access?.key_unavailable_reason || dep.model_name.trim() !== draft.model) {
      draft.key = "";
    }
  }, { flush: "sync" });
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
      if (access && (matches(access.api_key) || (!key.raw_key && !key.key_prefix && access.api_key_id === key.id))) {
        retired.value.set(access, access.api_key || "");
      }
    }
    if (matches(incoming.value?.key)) incoming.value = null;
    if (matches(manual.value?.trim())) useDeploymentKey();
  }
  const deploymentKey = computed(() => {
    const name = model.value;
    if (!name) return "";
    const explicitId = (targetDeploymentId?.value || "").trim();
    const rawDraft =
      incoming.value?.model === name && incoming.value.tab === tab.value
        ? incoming.value
        : null;
    // 明确当前用户指定的部署编号优先，旧一次性草稿仅在模型、模态及实例编号一致时才可补齐
    const draft =
      rawDraft && (!explicitId || rawDraft.id === explicitId)
        ? rawDraft
        : null;
    const pinnedId = explicitId || (draft?.id || "").trim();
    const current = compatible.value.find(dep => {
      if (dep.model_name.trim() !== name || (pinnedId && dep.id !== pinnedId)) return false;
      const access = dep.gateway_access;
      return !!access?.api_key?.trim() && retired.value.get(access) !== access.api_key;
    });
    return current?.gateway_access?.api_key?.trim() || draft?.key || "";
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
    clearDeploymentKeyDraft,
    invalidateKey,
    receiveDeploymentKey,
    resetForModeSwitch,
    syncDeploymentKeyTab,
    useDeploymentKey,
    usingDeploymentKey: computed(() => manual.value === null && !!deploymentKey.value),
    canUseDeploymentKey: computed(() => manual.value !== null && !!deploymentKey.value && manual.value.trim() !== deploymentKey.value)
  };
}
