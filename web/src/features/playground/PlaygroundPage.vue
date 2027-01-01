<script setup lang="ts">
import { usePlaygroundKey } from "./usePlaygroundKey";
import { lazyModule } from "@/shared/lazyModule";
import { deploymentListQuery } from "@/shared/api/deploymentList";
// 统一网关五模态试验场主壳（五模态含语音转写一等公民、可刷新地址栏深链、会话密钥保活、按需懒加载骨架与零碰撞顶栏）
import { computed, defineAsyncComponent, h, onMounted, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import {
  Activity,
  ArrowRight,
  CheckCircle2,
  Code2,
  Film,
  Image as ImageIcon,
  KeyRound,
  MessageSquare,
  Mic,
  Music,
  Plus,
  RefreshCw,
  Rocket,
  X
} from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import { useAuthStore } from "@/shared/stores/authStore";
import { useUiStore } from "@/shared/stores/uiStore";
import { useDraftStore } from "@/shared/stores/draftStore";
import { formatDeploymentNode, formatLatencyMs, formatShortTime } from "@/shared/utils/format";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import ChatPanel from "./ChatPanel.vue";
import type { PlaygroundArchiveResult } from "./archiveResult";
import {
  audioCapabilities,
  deploymentAudioProtocol,
  isTranscriptionModelName,
  playgroundModality,
  type PlaygroundTabKey
} from "./audioCapabilities";

const PanelLoadingStub = () =>
  h(
    "div",
    {
      class:
        "nexus-card flex min-h-[340px] items-center justify-center rounded-2xl p-6 text-xs text-nexus-muted"
    },
    "正在载入多模态工作区..."
  );

const ImagePanel = defineAsyncComponent({
  loader: lazyModule("ImagePanel", () => import("./ImagePanel.vue")),
  loadingComponent: PanelLoadingStub,
  delay: 80
});
const VideoPanel = defineAsyncComponent({
  loader: lazyModule("VideoPanel", () => import("./VideoPanel.vue")),
  loadingComponent: PanelLoadingStub,
  delay: 80
});
const AudioPanel = defineAsyncComponent({
  loader: lazyModule("AudioPanel", () => import("./AudioPanel.vue")),
  loadingComponent: PanelLoadingStub,
  delay: 80
});
const TranscriptionPanel = defineAsyncComponent({
  loader: lazyModule("TranscriptionPanel", () => import("./TranscriptionPanel.vue")),
  loadingComponent: PanelLoadingStub,
  delay: 80
});
const GatewayKeysDrawer = defineAsyncComponent(lazyModule("GatewayKeysDrawer", () => import("./GatewayKeysDrawer.vue")));
const GatewayCurlTesterModal = defineAsyncComponent(lazyModule("GatewayCurlTesterModal", () => import("./GatewayCurlTesterModal.vue")));
const PlaygroundHistory = defineAsyncComponent(lazyModule("PlaygroundHistory", () => import("./PlaygroundHistory.vue")));

type RecipeDeploymentOut = components["schemas"]["RecipeDeploymentOut"];
type PlaygroundTask = components["schemas"]["PlaygroundTask"];
type GatewayPingResult = components["schemas"]["GatewayPingResult"];
type GatewayKeyCreateResult = components["schemas"]["GatewayKeyCreateResult"];
type ListNodesOutputBody = components["schemas"]["ListNodesOutputBody"];

type ActiveTab = PlaygroundTabKey;

const VALID_TABS = new Set<ActiveTab>(["chat", "image", "video", "audio", "transcription"]);

const MODALITY_TABS: Array<{ key: ActiveTab; label: string; protocol: string }> = [
  { key: "chat", label: "对话", protocol: "openai-chat" },
  { key: "image", label: "生图", protocol: "openai-image" },
  { key: "video", label: "视频", protocol: "openai-video" },
  { key: "audio", label: "音频", protocol: "openai-audio" },
  { key: "transcription", label: "转写", protocol: "audio-transcriptions" }
];

const TAB_LABEL_MAP: Record<ActiveTab, string> = {
  chat: "对话",
  image: "生图",
  video: "视频",
  audio: "音频",
  transcription: "转写"
};

const route = useRoute();
const router = useRouter();
const auth = useAuthStore();
const ui = useUiStore();
const draftStore = useDraftStore();
const queryClient = useQueryClient();

const activeTab = ref<ActiveTab>("chat");
const selectedModel = ref("");
const customModelMode = ref(false);
const keyEditorOpen = ref(false);
const keysDrawerOpen = ref(false);
const curlTesterOpen = ref(false);
const pingResult = ref<GatewayPingResult | null>(null);
const prefillPrompt = ref<{ id: number; text: string; params?: Record<string, unknown> } | null>(null);
const prefillLang = ref<{ id: number; language: string } | null>(null);
const pendingLaunchVoiceId = ref("");
let preservingTabCorrection = false;
watch(activeTab, () => {
  if (preservingTabCorrection) return;
  prefillPrompt.value = null;
  prefillLang.value = null;
}, { flush: "sync" });
const lockedLaunchModel = ref("");
const lockedLaunchId = ref("");
// 精确部署实例绑定（与 URL ?deploymentId= 及轻量非敏感会话草稿同步，刷新不丢失，且绝不持久化密钥）
const PLAYGROUND_PINNED_DEP_KEY = "nexus_v2_playground_pinned_deployment";
const selectedDeploymentId = ref("");
const pinnedDeploymentModel = ref("");
let prefillSeq = 0;

// 当 selectedModel 改为与已锁实例不同的模型时，自动解除旧实例锁定（避免测试或外部改模型后仍卡在旧 deploymentId）
watch(
  () => selectedModel.value.trim(),
  (nextModel) => {
    if (
      selectedDeploymentId.value &&
      pinnedDeploymentModel.value &&
      nextModel &&
      nextModel !== pinnedDeploymentModel.value
    ) {
      selectedDeploymentId.value = "";
      pinnedDeploymentModel.value = "";
      persistPinnedDeployment("", "", activeTab.value);
    }
  },
  { flush: "sync" }
);

function persistPinnedDeployment(depId: string, model: string, tab: ActiveTab): void {
  const cleanId = depId.trim();
  const cleanModel = model.trim();
  const payload = cleanId && cleanModel ? { deploymentId: cleanId, model: cleanModel, tab } : null;
  if (typeof draftStore.setPinnedPlaygroundDeployment === "function") {
    draftStore.setPinnedPlaygroundDeployment(payload);
    return;
  }
  try {
    if (typeof globalThis !== "undefined" && "sessionStorage" in globalThis && globalThis.sessionStorage) {
      if (!payload) globalThis.sessionStorage.removeItem(PLAYGROUND_PINNED_DEP_KEY);
      else globalThis.sessionStorage.setItem(PLAYGROUND_PINNED_DEP_KEY, JSON.stringify(payload));
    }
  } catch { /* 存储不可用时忽略 */ }
}

function readPersistedPinnedDeployment(): { deploymentId: string; model: string; tab: string } | null {
  if (typeof draftStore.getPinnedPlaygroundDeployment === "function") {
    return draftStore.getPinnedPlaygroundDeployment();
  }
  try {
    if (typeof globalThis === "undefined" || !("sessionStorage" in globalThis) || !globalThis.sessionStorage) {
      return null;
    }
    const raw = globalThis.sessionStorage.getItem(PLAYGROUND_PINNED_DEP_KEY);
    if (!raw) return null;
    const parsed = JSON.parse(raw) as Record<string, unknown> | null;
    if (!parsed || typeof parsed !== "object") return null;
    const deploymentId = typeof parsed.deploymentId === "string" ? parsed.deploymentId.trim() : "";
    const model = typeof parsed.model === "string" ? parsed.model.trim() : "";
    const tab = typeof parsed.tab === "string" ? parsed.tab.trim() : "";
    return deploymentId && model ? { deploymentId, model, tab } : null;
  } catch {
    return null;
  }
}

const depsQuery = useQuery({ ...deploymentListQuery({ status: "active", limit: 200 }), staleTime: 0 });

const tasksQuery = useQuery({
  queryKey: ["playground-tasks"],
  queryFn: () =>
    apiFetch<{ items: PlaygroundTask[] | null; total: number }>("/api/gateway/playground/tasks?limit=100")
});
const poolNodesQuery = useQuery({
  queryKey: ["pool-nodes"],
  queryFn: ({ signal }) => apiFetch<ListNodesOutputBody>("/api/pool/nodes", { signal }),
  enabled: computed(() => activeTab.value === "image")
});

// 严格仅保留当前活跃（运行中/就绪/拉起中）的模型，杜绝停服死模型混排误导
const onlineDeployments = computed(() =>
  (depsQuery.data.value?.items || []).filter((d) => {
    const st = (d.status || "").toLowerCase();
    return (
      st !== "stopped" &&
      st !== "failed" &&
      st !== "error" &&
      Boolean(d.model_name?.trim())
    );
  })
);

function getDepTab(dep: RecipeDeploymentOut): ActiveTab {
  return playgroundModality(dep.gateway_access?.protocol, dep.tuning_protocol, dep.model_name);
}

function normalizeTabParam(raw: unknown, modelName = ""): ActiveTab | null {
  const clean = typeof raw === "string" ? raw.trim().toLowerCase() : "";
  if (clean === "transcription" || clean === "asr") return "transcription";
  if (clean === "audio" && isTranscriptionModelName(modelName)) return "transcription";
  if (clean === "embedding") return "chat";
  if (VALID_TABS.has(clean as ActiveTab)) return clean as ActiveTab;
  return null;
}

function syncUrlQuery(tab: ActiveTab, model: string, voiceId?: string, deploymentId?: string): void {
  const curTab = typeof route.query.tab === "string" ? route.query.tab : "";
  const curModel = typeof route.query.model === "string" ? route.query.model : "";
  const curVoiceId = typeof route.query.voiceId === "string" ? route.query.voiceId.trim() : "";
  const curDeploymentId = typeof route.query.deploymentId === "string" ? route.query.deploymentId.trim() : "";
  const cleanModel = model.trim();
  const keepVoiceId = tab === "audio" || Boolean(lockedLaunchModel.value);
  const nextVoiceId = keepVoiceId ? (voiceId !== undefined ? voiceId.trim() : curVoiceId) : "";
  const nextDeploymentId = cleanModel
    ? (deploymentId !== undefined ? deploymentId.trim() : selectedDeploymentId.value.trim())
    : "";
  persistPinnedDeployment(nextDeploymentId, cleanModel, tab);
  if (
    curTab === tab &&
    curModel === cleanModel &&
    curVoiceId === nextVoiceId &&
    curDeploymentId === nextDeploymentId &&
    !route.query.openKeys
  ) {
    return;
  }
  const nextQuery: Record<string, string> = { tab };
  if (cleanModel) nextQuery.model = cleanModel;
  if (nextDeploymentId) nextQuery.deploymentId = nextDeploymentId;
  if (nextVoiceId) nextQuery.voiceId = nextVoiceId;
  void router.replace({ path: "/playground", query: nextQuery });
}

function supportsTranscription(dep: RecipeDeploymentOut) {
  return audioCapabilities(dep.model_name,
    deploymentAudioProtocol(dep.gateway_access?.protocol, dep.tuning_protocol), dep.recipe_id).transcription;
}

const countsByTab = computed<Record<ActiveTab, number>>(() => {
  const c: Record<ActiveTab, number> = { chat: 0, image: 0, video: 0, audio: 0, transcription: 0 };
  for (const d of onlineDeployments.value) {
    const tab = getDepTab(d);
    c[tab] += 1;
    if (tab === "audio" && supportsTranscription(d)) {
      c.transcription += 1;
    }
  }
  return c;
});

const onlineModelOptions = computed(() => {
  const grouped = new Map<string, { modelName: string; tab: ActiveTab; count: number }>();
  for (const dep of onlineDeployments.value) {
    const modelName = dep.model_name.trim();
    if (!modelName) continue;
    const existing = grouped.get(modelName);
    if (existing) {
      existing.count += 1;
    } else {
      grouped.set(modelName, { modelName, tab: getDepTab(dep), count: 1 });
    }
  }
  return Array.from(grouped.values());
});

function isEmbeddingOrRerankDeployment(dep: RecipeDeploymentOut): boolean {
  const proto = `${dep.gateway_access?.protocol || ""} ${dep.tuning_protocol || ""}`.toLowerCase();
  if (proto.includes("embed") || proto.includes("rerank")) return true;
  const name = `${dep.model_name || ""} ${dep.recipe_id || ""}`.toLowerCase();
  return /(embed|embedding|rerank|reranker|\bbge[-_/]|e5-large|gte-)/i.test(name);
}

const onlineChatModels = computed(() => {
  const seen = new Set<string>();
  const models: string[] = [];
  for (const dep of onlineDeployments.value) {
    const modelName = dep.model_name.trim();
    if (!modelName || seen.has(modelName)) continue;
    if (getDepTab(dep) !== "chat" || isEmbeddingOrRerankDeployment(dep)) continue;
    seen.add(modelName);
    models.push(modelName);
  }
  return models;
});

const currentTabOnlineDeps = computed(() =>
  onlineDeployments.value.filter((d) => {
    const tab = getDepTab(d);
    if (activeTab.value === "transcription") {
      return tab === "transcription" || (tab === "audio" && supportsTranscription(d));
    }
    return tab === activeTab.value;
  })
);

const selectedDep = computed(() => {
  const cleanModel = selectedModel.value.trim();
  if (!cleanModel) return null;
  const pinnedId = selectedDeploymentId.value.trim();
  if (pinnedId) {
    const pinnedMatch = onlineDeployments.value.find((d) => d.id === pinnedId);
    if (pinnedMatch) {
      // 若精确部署仍在且与当前选定模型一致，严格锁定该实例；若用户或程序把 selectedModel 改成了别的模型，按新模型匹配
      if (pinnedMatch.model_name.trim() === cleanModel) return pinnedMatch;
    } else if (!pinnedDeploymentModel.value || pinnedDeploymentModel.value === cleanModel) {
      // 精确部署已下线且当前仍停留在原锁定模型，返回 null（绝不静默切换至同名其他实例）
      return null;
    }
  }
  return (
    currentTabOnlineDeps.value.find((d) => d.model_name.trim() === cleanModel) ??
    onlineDeployments.value.find((d) => d.model_name.trim() === cleanModel) ??
    null
  );
});

const sameModelOnlineDeps = computed(() => {
  const cleanModel = selectedModel.value.trim();
  if (!cleanModel) return [];
  return onlineDeployments.value.filter((d) => d.model_name.trim() === cleanModel);
});

function formatDeploymentInstanceLabel(dep: RecipeDeploymentOut): string {
  const params = (dep.params || {}) as Record<string, unknown>;
  const quant = dep.quant_param_key && params[dep.quant_param_key]
    ? String(params[dep.quant_param_key]).trim()
    : "";
  const nodeLabel =
    typeof formatDeploymentNode === "function"
      ? formatDeploymentNode(dep, null, ui.privacyMask)
      : dep.node_name || dep.node_id || "";
  const parts = [quant, dep.engine_type?.trim(), nodeLabel].filter(Boolean);
  return parts.length > 0 ? parts.join(" · ") : dep.id;
}

const selectedDepInstanceLabel = computed(() =>
  selectedDep.value && selectedDeploymentId.value.trim()
    ? formatDeploymentInstanceLabel(selectedDep.value)
    : ""
);
const audioDeployment = computed(() => {
  if (selectedDeploymentId.value.trim() && selectedDep.value) {
    const depTab = getDepTab(selectedDep.value);
    if (depTab === "audio") return selectedDep.value;
  }
  const model = selectedModel.value.trim().toLowerCase();
  const available = currentTabOnlineDeps.value;
  const exact = available.filter(dep => dep.model_name.trim().toLowerCase() === model);
  const matches = exact.length || model.includes("/") || !model
    ? exact
    : available.filter(dep => dep.model_name.trim().toLowerCase().endsWith("/" + model));
  const first = matches[0];
  if (!first) return undefined;
  // 多张卡可以部署同一配方；只有不同模型或配方共享标识时才无法确定音色能力。
  const unique = matches.every(dep =>
    dep.recipe_id === first.recipe_id && dep.model_name.trim().toLowerCase() === first.model_name.trim().toLowerCase()
  );
  return unique ? first : null;
});
const videoDeployment = computed(() => {
  if (activeTab.value !== "video") return undefined;
  if (selectedDeploymentId.value.trim() && selectedDep.value && getDepTab(selectedDep.value) === "video") {
    return selectedDep.value;
  }
  const model = selectedModel.value.trim().toLowerCase();
  const available = currentTabOnlineDeps.value;
  const exact = available.filter((dep) => dep.model_name.trim().toLowerCase() === model);
  const matches =
    exact.length || model.includes("/") || !model
      ? exact
      : available.filter((dep) => dep.model_name.trim().toLowerCase().endsWith("/" + model));
  const first = matches[0];
  if (!first) return undefined;
  // 多张卡部署同一视频配方可唯一确定图生/尾帧能力；同名不同配方（如 Comfy-Org/Wan-2.2 同挂 5B 与 A14B）返回 null 走保守策略。
  const unique = matches.every(
    (dep) => dep.recipe_id === first.recipe_id && dep.model_name.trim().toLowerCase() === first.model_name.trim().toLowerCase()
  );
  return unique ? first : null;
});
const unavailableModel = computed(
  () =>
    !selectedDep.value &&
    Boolean(selectedModel.value.trim()) &&
    depsQuery.isSuccess.value && !customModelMode.value && !lockedLaunchModel.value
);

const modalityMismatchDep = computed(() => {
  if (!selectedDep.value) return null;
  const depTab = getDepTab(selectedDep.value);
  if (activeTab.value === "transcription" && (depTab === "transcription" || (depTab === "audio" && supportsTranscription(selectedDep.value)))) return null;
  return depTab !== activeTab.value ? selectedDep.value : null;
});

// 当用户指定了精确部署实例但该实例已停用/下线时，明确提示重新选择，绝不静默切换到同名其他部署
const missingPinnedDeployment = computed(() => {
  const pinnedId = selectedDeploymentId.value.trim();
  if (!pinnedId || !depsQuery.isSuccess.value || depsQuery.isFetching.value) return false;
  return !onlineDeployments.value.some((d) => d.id === pinnedId);
});

function clearPinnedDeployment(): void {
  selectedDeploymentId.value = "";
  pinnedDeploymentModel.value = "";
  lockedLaunchId.value = "";
  lockedLaunchModel.value = "";
  customModelMode.value = false;
  clearDeploymentKeyDraft?.();
  syncUrlQuery(activeTab.value, selectedModel.value, undefined, "");
}

function selectSpecificDeployment(dep: RecipeDeploymentOut): void {
  const cleanModel = dep.model_name.trim();
  clearDeploymentKeyDraft?.();
  lockedLaunchId.value = "";
  lockedLaunchModel.value = "";
  selectedDeploymentId.value = dep.id;
  pinnedDeploymentModel.value = cleanModel;
  selectedModel.value = cleanModel;
  customModelMode.value = false;
  const depTab = getDepTab(dep);
  if (!(activeTab.value === "transcription" && depTab === "audio" && supportsTranscription(dep))) {
    activeTab.value = depTab;
  }
  syncUrlQuery(activeTab.value, cleanModel, undefined, dep.id);
}

function handlePinnedDeploymentChange(event: Event): void {
  const id = (event.target as HTMLSelectElement | null)?.value ?? "";
  const target = sameModelOnlineDeps.value.find((d) => d.id === id);
  if (target) selectSpecificDeployment(target);
}

function inferVramFromGpuLabel(label?: string | null): number | null {
  const m = String(label || "").match(/(?:^|[^0-9])(16|24|40|48|80|96)\s*GB\b/i);
  if (m) return Number(m[1]);
  if (/\bL4\b/i.test(String(label || ""))) return 24;
  if (/\bT4\b/i.test(String(label || ""))) return 16;
  return null;
}

const selectedImageNodeInfo = computed<{ vramGb: number | null; gpuType: string | null }>(() => {
  const dep = selectedDep.value;
  if (!dep || activeTab.value !== "image") return { vramGb: null, gpuType: null };
  const rawNodes = (poolNodesQuery.data.value as { items?: Array<Record<string, unknown>> } | undefined)?.items ?? [];
  const matched = rawNodes.find((item) => item?.id === dep.node_id && typeof item?.vram_total_gb === "number");
  if (matched) {
    return {
      vramGb: Number(matched.vram_total_gb) || null,
      gpuType: typeof matched.gpu_type === "string" ? matched.gpu_type : null
    };
  }
  return { vramGb: inferVramFromGpuLabel(dep.node_name), gpuType: null };
});

const { apiKeyInput, clearDeploymentKeyDraft, invalidateKey, receiveDeploymentKey, resetForModeSwitch, syncDeploymentKeyTab, usingDeploymentKey, canUseDeploymentKey, useDeploymentKey } =
  usePlaygroundKey(
    onlineDeployments,
    currentTabOnlineDeps,
    computed(() => selectedModel.value.trim()),
    activeTab,
    selectedDeploymentId
  );

// 原地切换真实云端 ↔ 仿真演练运行模式时，立即清空内存密钥与瞬态上下文，并由工作区容器 key 重建销毁五模态 KeepAlive 缓存与对象链接
watch(
  () => auth.runtimeMode,
  (nextMode, prevMode) => {
    if (!prevMode || nextMode === prevMode) return;
    if (typeof resetForModeSwitch === "function") {
      resetForModeSwitch();
    } else {
      useDeploymentKey();
    }
    pingResult.value = null;
    keyEditorOpen.value = false;
    prefillPrompt.value = null;
    prefillLang.value = null;
    lockedLaunchModel.value = "";
    lockedLaunchId.value = "";
    selectedDeploymentId.value = "";
    persistPinnedDeployment("", "", activeTab.value);
    customModelMode.value = false;
    selectedModel.value = "";
  }
);

function followSelectedModel() {
  useDeploymentKey();
  keyEditorOpen.value = false;
}

const hasKey = computed(() => apiKeyInput.value.trim().length > 0);
const plainKeyChip = computed(() => apiKeyInput.value.trim());
const testerInitialModality = computed<ActiveTab>(() => activeTab.value);

function applyLaunchContext(): void {
  const draft = draftStore.consumePlaygroundDraft();
  const queryModel = typeof route.query.model === "string" ? route.query.model.trim() : "";
  const queryTabRaw = typeof route.query.tab === "string" ? route.query.tab.trim() : "";
  const queryVoiceId = typeof route.query.voiceId === "string" ? route.query.voiceId.trim() : "";
  const queryDeploymentId = typeof route.query.deploymentId === "string" ? route.query.deploymentId.trim() : "";
  const persistedPinned = readPersistedPinnedDeployment();

  if (draft) {
    const targetModel = (draft.model || queryModel).trim();
    const targetDeploymentId = (draft.deploymentId || queryDeploymentId).trim();
    const resolvedTab =
      normalizeTabParam(queryTabRaw, targetModel) ??
      normalizeTabParam(draft.modality, targetModel) ??
      (isTranscriptionModelName(targetModel) ? "transcription" : "chat");
    activeTab.value = resolvedTab;
    if (targetModel) {
      selectedModel.value = targetModel;
      lockedLaunchModel.value = targetModel;
      lockedLaunchId.value = targetDeploymentId;
      selectedDeploymentId.value = targetDeploymentId;
      pinnedDeploymentModel.value = targetDeploymentId ? targetModel : "";
    }
    const resolvedVoiceId = (draft.voiceId || queryVoiceId).trim();
    pendingLaunchVoiceId.value = resolvedVoiceId;
    if ((draft.prompt || resolvedVoiceId) && resolvedTab !== "transcription") {
      prefillSeq += 1;
      prefillPrompt.value = { id: prefillSeq, text: draft.prompt || "", params: resolvedVoiceId ? { voice_selection: "saved:" + resolvedVoiceId } : undefined };
    }
    if (draft.apiKey && targetModel) {
      receiveDeploymentKey(targetDeploymentId || undefined, targetModel, draft.apiKey);
      keyEditorOpen.value = false;
    }
    if (targetModel) {
      ui.notify("info", `已选择「${TAB_LABEL_MAP[resolvedTab]}」模型「${targetModel}」`,
        usingDeploymentKey.value ? "已使用该部署的专属密钥" : hasKey.value ? "保留当前标签页手动选择的密钥" : "可在上方选择网关密钥");
    }
    syncUrlQuery(resolvedTab, targetModel, resolvedVoiceId, targetDeploymentId);
  } else if (queryTabRaw || queryModel || queryVoiceId || queryDeploymentId) {
    const resolvedTab =
      normalizeTabParam(queryTabRaw, queryModel) ??
      (isTranscriptionModelName(queryModel) ? "transcription" : activeTab.value);
    activeTab.value = resolvedTab;
    const restoredDepId =
      queryDeploymentId ||
      (persistedPinned && (!queryModel || persistedPinned.model === queryModel) && (!queryTabRaw || persistedPinned.tab === resolvedTab)
        ? persistedPinned.deploymentId
        : "");
    if (queryModel) {
      selectedModel.value = queryModel;
      lockedLaunchModel.value = queryModel;
      lockedLaunchId.value = restoredDepId;
      selectedDeploymentId.value = restoredDepId;
      pinnedDeploymentModel.value = restoredDepId ? queryModel : "";
    } else if (restoredDepId) {
      lockedLaunchId.value = restoredDepId;
      selectedDeploymentId.value = restoredDepId;
      pinnedDeploymentModel.value = persistedPinned?.model || "";
    }
    pendingLaunchVoiceId.value = queryVoiceId;
    if (queryVoiceId && resolvedTab === "audio") {
      prefillSeq += 1;
      prefillPrompt.value = { id: prefillSeq, text: "", params: { voice_selection: "saved:" + queryVoiceId } };
    }
    if (restoredDepId && !queryDeploymentId) {
      syncUrlQuery(resolvedTab, selectedModel.value, queryVoiceId, restoredDepId);
    }
  }

  if (route.query.openKeys === "1") {
    keysDrawerOpen.value = true;
    syncUrlQuery(activeTab.value, selectedModel.value);
  }
}

onMounted(() => {
  applyLaunchContext();
});

watch(
  () => [route.query.tab, route.query.model, route.query.voiceId, route.query.openKeys, route.query.deploymentId] as const,
  ([nextTab, nextModel, nextVoiceId, openKeys, nextDeploymentId], prev) => {
    if (openKeys === "1") {
      keysDrawerOpen.value = true;
      syncUrlQuery(activeTab.value, selectedModel.value);
    }
    const cleanModel = typeof nextModel === "string" ? nextModel.trim() : "";
    const cleanDepId = typeof nextDeploymentId === "string" ? nextDeploymentId.trim() : "";
    const resolvedTab = normalizeTabParam(nextTab, cleanModel);
    if (resolvedTab && resolvedTab !== activeTab.value) {
      activeTab.value = resolvedTab;
    }
    if (cleanDepId !== selectedDeploymentId.value) {
      clearDeploymentKeyDraft?.();
      selectedDeploymentId.value = cleanDepId;
      pinnedDeploymentModel.value = cleanDepId ? (cleanModel || selectedModel.value.trim()) : "";
      if (cleanDepId) lockedLaunchId.value = cleanDepId;
    }
    if (cleanModel && cleanModel !== selectedModel.value) {
      selectedModel.value = cleanModel;
      lockedLaunchModel.value = cleanModel;
    }
    const cleanVoiceId = typeof nextVoiceId === "string" ? nextVoiceId.trim() : "";
    const prevVoiceId = typeof prev?.[2] === "string" ? prev[2].trim() : "";
    const targetTab = resolvedTab ?? activeTab.value;
    if (cleanVoiceId && cleanVoiceId !== prevVoiceId && targetTab === "audio" &&
        prefillPrompt.value?.params?.voice_selection !== "saved:" + cleanVoiceId) {
      prefillSeq += 1;
      prefillPrompt.value = {
        id: prefillSeq,
        text: "",
        params: { voice_selection: "saved:" + cleanVoiceId }
      };
    }
  }
);

watch(
  [onlineDeployments, activeTab, lockedLaunchModel, customModelMode, depsQuery.isFetching, depsQuery.isSuccess],
  () => {
    // 首次拉取部署列表尚未就绪时保护刚直达锁定的模型，绝不误清空
    if (depsQuery.isLoading.value && onlineDeployments.value.length === 0) return;

    if (lockedLaunchModel.value) {
      const lockedName = lockedLaunchModel.value.trim();
      const targetDep = onlineDeployments.value.find(d =>
        d.model_name.trim() === lockedName && (!lockedLaunchId.value || d.id === lockedLaunchId.value)
      );
      if (targetDep) {
        const realTab = getDepTab(targetDep);
        selectedModel.value = targetDep.model_name.trim();
        customModelMode.value = false;
        lockedLaunchModel.value = "";
        lockedLaunchId.value = "";
        const carriedVoiceId =
          pendingLaunchVoiceId.value ||
          (typeof prefillPrompt.value?.params?.voice_selection === "string" &&
          prefillPrompt.value.params.voice_selection.startsWith("saved:")
            ? prefillPrompt.value.params.voice_selection.slice(6).trim()
            : "");
        if (realTab !== activeTab.value && !(activeTab.value === "transcription" && realTab === "audio" && supportsTranscription(targetDep))) {
          syncDeploymentKeyTab(targetDep.model_name, realTab);
          preservingTabCorrection = true;
          try {
            activeTab.value = realTab;
          } finally {
            preservingTabCorrection = false;
          }
          if (realTab === "audio" && carriedVoiceId) {
            const curParams = prefillPrompt.value?.params ?? {};
            if (curParams.voice_selection !== "saved:" + carriedVoiceId) {
              prefillSeq += 1;
              prefillPrompt.value = {
                id: prefillSeq,
                text: prefillPrompt.value?.text || "",
                params: { ...curParams, voice_selection: "saved:" + carriedVoiceId }
              };
            }
          } else if (realTab === "transcription") {
            prefillPrompt.value = null;
          }
          syncUrlQuery(realTab, targetDep.model_name, realTab === "audio" ? carriedVoiceId : "");
        } else if (realTab === "audio" && carriedVoiceId) {
          const curParams = prefillPrompt.value?.params ?? {};
          if (curParams.voice_selection !== "saved:" + carriedVoiceId) {
            prefillSeq += 1;
            prefillPrompt.value = {
              id: prefillSeq,
              text: prefillPrompt.value?.text || "",
              params: { ...curParams, voice_selection: "saved:" + carriedVoiceId }
            };
          }
        }
        pendingLaunchVoiceId.value = "";
        return;
      }
      if (!depsQuery.isSuccess.value || depsQuery.isFetching.value) return;
      // 指定精确部署实例下线时保持当前锁定态以明确提示用户重选，绝不静默切换到同名其他实例
      if (typeof selectedDeploymentId !== "undefined" && selectedDeploymentId.value.trim()) {
        lockedLaunchModel.value = "";
        lockedLaunchId.value = "";
        return;
      }
      // 链接也可直达未列入本页的模型。首次未匹配时保留输入，已匹配后下线才切换。
      customModelMode.value = true;
      lockedLaunchModel.value = "";
      lockedLaunchId.value = "";
      return;
    }

    if (typeof selectedDeploymentId !== "undefined" && selectedDeploymentId.value.trim()) {
      const stillAlive = onlineDeployments.value.some((d) => d.id === selectedDeploymentId.value.trim());
      if (!stillAlive && depsQuery.isSuccess.value && !depsQuery.isFetching.value) {
        // 精确实例已下线，交由页面提示条引导用户主动重选，严禁静默切到同名他卡
        return;
      }
    }

    if (customModelMode.value) return;
    const matched = currentTabOnlineDeps.value;
    if (!selectedModel.value && matched.length > 0) {
      selectedModel.value = matched[0].model_name;
    } else if (unavailableModel.value || modalityMismatchDep.value) {
      if (unavailableModel.value) ui.notify("info", "原模型已下线", matched.length ? "已切换到当前工坊的在线模型" : "请重新选择模型");
      selectedModel.value = matched.length > 0 ? matched[0].model_name : "";
      syncUrlQuery(activeTab.value, selectedModel.value, "");
    }
  },
  { immediate: true }
);

const quickIssueKeyMutation = useMutation({
  mutationFn: () =>
    apiFetch<GatewayKeyCreateResult>("/api/gateway/keys", {
      method: "POST",
      body: {
        name: `试验场快捷密钥 ${formatShortTime(new Date())}`,
        rate_limit_rpm: 120,
        scopes: ["chat", "messages", "images", "videos", "audio", "embeddings", "mcp"]
      }
    }),
  onSuccess: (res) => {
    // 若请求飞行期间用户已手动填写或选中其他密钥，不静默覆盖当前选中密钥。
    if (!apiKeyInput.value.trim()) {
      apiKeyInput.value = res.raw_key;
      keyEditorOpen.value = false;
      ui.notify("success", "已签发试验场会话密钥并自动保活", "当前标签页切页与刷新均保留，避免重复签发");
    } else {
      ui.notify("info", "新临时密钥已签发并存入密钥库", "已保留您当前手选的密钥，可随时在密钥抽屉切换");
    }
    void queryClient.invalidateQueries({ queryKey: ["gateway-keys"] });
  },
  onError: (err) => {
    ui.notify("error", "一键签发试验场密钥失败", err instanceof Error ? err.message : undefined);
  }
});

function handleRequestQuickKey(): void {
  if (hasKey.value) {
    ui.notify("info", "当前标签页已持有效会话密钥，无需重复签发");
    return;
  }
  if (quickIssueKeyMutation.isPending.value) return;
  quickIssueKeyMutation.mutate();
}

const pingMutation = useMutation({
  mutationFn: () => {
    const tabMeta = MODALITY_TABS.find((t) => t.key === activeTab.value);
    const proto = tabMeta?.protocol || "openai-chat";
    return apiFetch<GatewayPingResult>("/api/gateway/ping", {
      method: "POST",
      body: {
        model: selectedModel.value.trim() || undefined,
        protocol: proto
      }
    });
  },
  onSuccess: (res) => {
    pingResult.value = res;
    ui.notify(res.ok ? "success" : "error", res.diagnostic || "已完成定向测通", `耗时 ${formatLatencyMs(res.latency_ms)}`);
  },
  onError: (err) => {
    ui.notify("error", "网关测通失败", err instanceof Error ? err.message : undefined);
  }
});

const archiveMutation = useMutation({
  mutationFn: (payload: PlaygroundArchiveResult & { taskType: Exclude<PlaygroundTabKey, "transcription"> }) =>
    apiFetch<PlaygroundTask>("/api/gateway/playground/tasks", {
      method: "POST",
      body: {
        task_type: payload.taskType,
        model: payload.model,
        node_id: payload.nodeId,
        prompt: payload.prompt,
        output_text: payload.outputText,
        params: payload.params,
        status: "succeeded"
      }
    }),
  onSuccess: () => {
    void queryClient.invalidateQueries({ queryKey: ["playground-tasks"] });
  },
  onError: (err) => {
    ui.notify("error", "本次结果已生成，保存归档失败", err.message);
  }
});

async function deleteTask(id: string): Promise<boolean> {
  try {
    await apiFetch<{ message: string }>(`/api/gateway/playground/tasks/${encodeURIComponent(id)}`, {
      method: "DELETE"
    });
    ui.notify("success", "已删除该条试验场归档记录");
    void queryClient.invalidateQueries({ queryKey: ["playground-tasks"] });
    return true;
  } catch (err) {
    ui.notify("error", "删除归档失败", err instanceof Error ? err.message : undefined);
    return false;
  }
}

function switchTab(tab: ActiveTab): void {
  if (activeTab.value === tab) return;
  clearDeploymentKeyDraft?.();
  lockedLaunchModel.value = "";
  lockedLaunchId.value = "";
  selectedDeploymentId.value = "";
  pinnedDeploymentModel.value = "";
  pendingLaunchVoiceId.value = "";
  prefillPrompt.value = null;
  prefillLang.value = null;
  activeTab.value = tab;
  const tabDeps = currentTabOnlineDeps.value;
  if (tabDeps.length > 0) {
    customModelMode.value = false;
  }
  const nextModel = tabDeps[0]?.model_name.trim() || "";
  selectedModel.value = nextModel;
  syncUrlQuery(tab, nextModel, "", "");
}

function handleModelSelect(val: string): void {
  const prevModel = selectedModel.value.trim();
  const cleanVal = val.trim();
  clearDeploymentKeyDraft?.();
  lockedLaunchModel.value = "";
  lockedLaunchId.value = "";
  selectedDeploymentId.value = "";
  pinnedDeploymentModel.value = "";
  pendingLaunchVoiceId.value = "";
  prefillPrompt.value = null;
  selectedModel.value = cleanVal;
  const dep = onlineDeployments.value.find((d) => d.model_name.trim() === cleanVal);
  if (dep) {
    const depTab = getDepTab(dep);
    if (!(activeTab.value === "transcription" && depTab === "audio" && supportsTranscription(dep))) {
      activeTab.value = depTab;
    }
  }
  syncUrlQuery(activeTab.value, cleanVal, cleanVal === prevModel ? undefined : "", "");
}

function handleReuseTask(task: PlaygroundTask): void {
  const rawType = (task.task_type || "").toLowerCase();
  const reuseModel = (task.model || "").trim();
  const paramsObj = (task.params && typeof task.params === "object" ? task.params : {}) as Record<string, unknown>;
  const matchedDep = onlineDeployments.value.find((d) => d.model_name.trim() === reuseModel);
  const matchedOnlyAsr = Boolean(matchedDep && getDepTab(matchedDep) === "transcription");
  const isAsrTask =
    rawType === "transcription" ||
    String(paramsObj.operation || "").toLowerCase() === "transcription" ||
    (rawType === "audio" && (isTranscriptionModelName(reuseModel) || matchedOnlyAsr));
  const targetTab: ActiveTab = isAsrTask
    ? "transcription"
    : rawType === "image" || rawType === "video" || rawType === "audio"
    ? rawType
    : "chat";
  lockedLaunchModel.value = reuseModel;
  activeTab.value = targetTab;
  const matchedOnline = Boolean(matchedDep);
  if (matchedOnline) {
    customModelMode.value = false;
    selectedModel.value = reuseModel;
  } else if (reuseModel && reuseModel !== "unknown") {
    customModelMode.value = true;
    selectedModel.value = reuseModel;
  }
  const reusedVoiceSel = typeof paramsObj.voice_selection === "string" ? paramsObj.voice_selection.trim() : "";
  const reusedVoiceId = targetTab === "audio" && reusedVoiceSel.startsWith("saved:") ? reusedVoiceSel.slice(6).trim() : "";
  pendingLaunchVoiceId.value = reusedVoiceId;
  syncUrlQuery(targetTab, selectedModel.value, reusedVoiceId);
  prefillSeq += 1;
  if (targetTab === "transcription") {
    const langVal = typeof paramsObj.language === "string" ? paramsObj.language.trim() : "";
    prefillLang.value = { id: prefillSeq, language: langVal };
    ui.notify("info", "已切回「转写」工坊并锁定历史模型", "请重新选择本地录音文件即可发起复测");
  } else {
    prefillPrompt.value = { id: prefillSeq, text: task.prompt || "", params: paramsObj };
    ui.notify("info", `已原样复用「${TAB_LABEL_MAP[targetTab]}」提示词与采样参数`, "可直接微调或一键发起复测");
  }
  window.scrollTo({ top: 0, behavior: "smooth" });
}

function goDeployCurrentModality(): void {
  if (activeTab.value === "transcription") {
    draftStore.setDeployNodeDraft({
      nodeId: "",
      category: "audio",
      sourceLabel: "试验场「转写」模态"
    });
    void router.push({ path: "/recipes", query: { category: "audio", scene: "asr" } });
    return;
  }
  const catMap: Record<ActiveTab, string> = {
    chat: "llm",
    image: "image",
    video: "video",
    audio: "audio",
    transcription: "audio"
  };
  const cat = catMap[activeTab.value];
  draftStore.setDeployNodeDraft({
    nodeId: "",
    category: cat,
    sourceLabel: `试验场「${TAB_LABEL_MAP[activeTab.value]}」模态`
  });
  void router.push({ path: "/recipes", query: { category: cat } });
}

function refreshAll(): void {
  void Promise.all([depsQuery.refetch(), tasksQuery.refetch()]);
}

function confirmKeyInput(ev?: KeyboardEvent): void {
  if (ev && (ev.isComposing || ev.keyCode === 229)) return;
  if (hasKey.value) keyEditorOpen.value = false;
}

function handleModalityTabKeydown(ev: KeyboardEvent, idx: number): void {
  const total = MODALITY_TABS.length;
  let nextIdx = -1;
  if (ev.key === "ArrowRight") nextIdx = (idx + 1) % total;
  else if (ev.key === "ArrowLeft") nextIdx = (idx - 1 + total) % total;
  else if (ev.key === "Home") nextIdx = 0;
  else if (ev.key === "End") nextIdx = total - 1;
  if (nextIdx === -1) return;
  ev.preventDefault();
  switchTab(MODALITY_TABS[nextIdx].key);
  const group = (ev.currentTarget as HTMLElement | null)?.parentElement;
  const buttons = group?.querySelectorAll<HTMLButtonElement>('[role="tab"]');
  buttons?.[nextIdx]?.focus();
}

function handleOpenKeyEditor(): void {
  keyEditorOpen.value = true;
}

const historyTasks = computed(() => tasksQuery.data.value?.items || []);
</script>

<template>
  <div class="playground-page" :data-mode="activeTab" :class="{ 'has-notices': ui.toasts.length > 0 }">
    <div class="nexus-card playground-controls">
      <div class="toolbar-grid">
        <div
          role="tablist"
          aria-label="试验场五模态切换"
          class="modality-tabs"
        >
          <button
            v-for="(tab, tabIdx) in MODALITY_TABS"
            :key="tab.key"
            type="button"
            role="tab"
            :aria-selected="activeTab === tab.key"
            :tabindex="activeTab === tab.key ? 0 : -1"
            :data-mode="tab.key"
            @click="switchTab(tab.key)"
            @keydown="handleModalityTabKeydown($event, tabIdx)"
          >
            <MessageSquare v-if="tab.key === 'chat'" class="h-3.5 w-3.5" />
            <ImageIcon v-else-if="tab.key === 'image'" class="h-3.5 w-3.5" />
            <Film v-else-if="tab.key === 'video'" class="h-3.5 w-3.5" />
            <Music v-else-if="tab.key === 'audio'" class="h-3.5 w-3.5" />
            <Mic v-else class="h-3.5 w-3.5" />
            <span>{{ tab.label }}</span>
            <span
              v-if="countsByTab[tab.key] > 0"
              class="online-count nexus-display"
            >
              {{ countsByTab[tab.key] }}
            </span>
          </button>
        </div>
        <div class="model-choice">
          <span class="hidden shrink-0 font-medium text-nexus-secondary sm:inline">测试模型</span>
          <select
            v-if="onlineModelOptions.length > 0 && !customModelMode"
            :value="selectedModel.trim()"
            aria-label="选择在线模型"
            class="nexus-select min-w-0 flex-1 min-h-11 sm:min-h-9"
            @change="handleModelSelect(($event.target as HTMLSelectElement).value)"
          >
            <option value="" disabled>选择在线模型（{{ onlineModelOptions.length }} 款）</option>
            <option
              v-for="opt in onlineModelOptions"
              :key="opt.modelName"
              :value="opt.modelName"
            >
              [{{ TAB_LABEL_MAP[opt.tab] }}] {{ opt.modelName }}{{ opt.count > 1 ? `（${opt.count} 实例）` : "" }}
            </option>
          </select>
          <input
            v-else
            v-model="selectedModel"
            type="text"
            aria-label="当前测试模型标识"
            :placeholder="onlineDeployments.length > 0 ? '手动输入模型标识...' : '暂无在线模型，可手输标识'"
            class="nexus-input min-w-0 flex-1 min-h-11 sm:min-h-9"
            @input="customModelMode = true"
            @change="handleModelSelect(selectedModel)"
          />
          <button
            v-if="onlineDeployments.length > 0"
            type="button"
            :title="customModelMode ? '切回在线模型下拉选择' : '切换为手动输入模型标识'"
            class="nexus-btn-secondary min-h-11 sm:min-h-9"
            @click="customModelMode = !customModelMode"
          >
            {{ customModelMode ? "列表" : "手输" }}
          </button>
        </div>
        <div
          v-if="hasKey"
          class="key-status active"
          :title="usingDeploymentKey ? '已自动匹配当前模型的专属密钥' : '使用手动选择的密钥，切换模型时保留'"
        >
          <CheckCircle2 class="h-3.5 w-3.5 shrink-0 text-emerald-500" />
          <span class="min-w-0 max-w-[6rem] truncate font-mono sm:max-w-[11rem]" :title="ui.privacyMask ? undefined : plainKeyChip">{{ ui.privacyMask ? '••••••••' : plainKeyChip }}</span>
          <button
            type="button"
            class="inline-flex min-h-11 shrink-0 items-center rounded px-1.5 font-medium underline hover:text-emerald-900 dark:hover:text-white sm:min-h-9"
            :aria-expanded="keyEditorOpen"
            @click="keyEditorOpen = !keyEditorOpen"
          >
            {{ keyEditorOpen ? "收起" : "换" }}
          </button>
        </div>

        <div
          v-else
          class="key-status"
        >
          <KeyRound class="hidden h-4 w-4 shrink-0 text-nexus-muted sm:block" />
          <span class="mr-1 hidden text-nexus-muted sm:inline">未填密钥</span>
          <button
            type="button"
            :disabled="quickIssueKeyMutation.isPending.value"
            title="一键签发全权限会话密钥（同标签切页保留、防重复堆积）"
            class="nexus-btn-primary min-h-11 px-2 sm:min-h-9 sm:px-3"
            @click="handleRequestQuickKey"
          >
            <Plus class="hidden h-4 w-4 sm:block" />
            {{ quickIssueKeyMutation.isPending.value ? "签发中" : "签发" }}
          </button>
          <button
            type="button"
            title="手动粘贴已有统一网关密钥"
            class="gateway-tool"
            :aria-expanded="keyEditorOpen"
            @click="keyEditorOpen = !keyEditorOpen"
          >
            {{ keyEditorOpen ? "收起" : "粘贴" }}
          </button>
        </div>
        <div class="gateway-actions">
          <button
            type="button"
            :disabled="pingMutation.isPending.value"
            title="向当前模型与模态发起定向链路测通"
            class="gateway-tool"
            @click="pingMutation.mutate()"
          >
            <Activity class="hidden h-4 w-4 sm:inline" />
            {{ pingMutation.isPending.value ? "测通中" : "测通" }}
          </button>
          <button
            type="button"
            title="打开五模态三语言代码调试与一键连通测试器"
            class="gateway-tool"
            @click="curlTesterOpen = true"
          >
            <Code2 class="hidden h-4 w-4 sm:inline" />
            代码
          </button>
          <button
            type="button"
            title="打开网关密钥管理、状态码分布与调用流水抽屉"
            class="gateway-tool"
            @click="keysDrawerOpen = true"
          >
            <KeyRound class="hidden h-4 w-4 sm:inline" />
            密钥
          </button>
          <button
            type="button"
            class="gateway-tool"
            aria-label="刷新在线模型与归档" title="刷新在线模型与归档"
            @click="refreshAll"
          >
            <RefreshCw class="h-3.5 w-3.5" :class="depsQuery.isFetching.value ? 'animate-spin' : ''" />
          </button>
        </div>
      </div>

      <!-- 按需展开的单行密钥粘贴抽屉（默认零占高） -->
      <div
        v-if="keyEditorOpen"
        class="key-editor"
      >
        <span class="shrink-0 text-[11px] font-medium text-nexus-muted">{{ usingDeploymentKey ? '模型专属密钥 · 随模型切换' : '手动选择 · 仅当前标签页' }}</span>
        <input
          v-model="apiKeyInput"
          :type="ui.privacyMask ? 'password' : 'text'"
          autocomplete="off"
          aria-label="统一网关接口密钥"
          placeholder="粘贴 sk-nexus-... 按回车收起"
          class="nexus-input min-w-0 bg-nexus-bg font-mono"
          @keydown.enter="confirmKeyInput($event)"
          @keydown.escape.stop="keyEditorOpen = false"
        />
        <button v-if="canUseDeploymentKey" type="button" class="gateway-tool" @click="followSelectedModel">
          使用模型专属密钥
        </button>
        <button
          v-if="hasKey"
          type="button"
          class="rounded-lg border border-rose-500/30 bg-rose-500/10 px-2 py-1 text-[11px] text-rose-600 hover:bg-rose-500/20 dark:text-rose-300"
          @click="apiKeyInput = ''"
        >
          清除
        </button>
        <button
          type="button"
          class="rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 text-[11px] font-medium text-nexus-text hover:border-sky-500/40"
          @click="keyEditorOpen = false"
        >
          完成收起
        </button>
      </div>

      <!-- 精确部署实例身份条 / 指定实例下线提醒条（区分模型集合自动路由与指定部署实例，刷新不丢身份） -->
      <div
        v-if="missingPinnedDeployment"
        role="alert"
        data-testid="pinned-deployment-missing"
        class="notice-failure mt-2 flex flex-wrap items-center justify-between gap-2 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3 py-1.5 text-[11px] text-rose-800 dark:text-rose-200"
      >
        <span>
          原指定的部署实例已停用或下线，未静默切换至同名其他实例；请重新选择可用部署或切回自动路由。
        </span>
        <button
          type="button"
          class="rounded-md bg-rose-600 px-2 py-0.5 font-semibold text-white hover:bg-rose-500"
          @click="clearPinnedDeployment"
        >
          切回自动路由 / 重新选择
        </button>
      </div>
      <div
        v-else-if="selectedDepInstanceLabel"
        data-testid="pinned-deployment-banner"
        class="mt-2 flex flex-wrap items-center justify-between gap-2 rounded-lg border border-sky-500/35 bg-sky-500/10 px-3 py-1 text-[11px] text-sky-900 dark:text-sky-200"
      >
        <span>
          已锁定指定部署实例：<strong>{{ selectedDepInstanceLabel }}</strong>（请求将定向路由至该实例，刷新后保持锁定，不退回同名随机匹配）
        </span>
        <div class="flex flex-wrap items-center gap-1.5">
          <select
            v-if="sameModelOnlineDeps.length > 1"
            :value="selectedDeploymentId"
            aria-label="切换同名模型的具体部署实例"
            class="nexus-select min-h-7 py-0.5 text-[11px]"
            @change="handlePinnedDeploymentChange"
          >
            <option v-for="dep in sameModelOnlineDeps" :key="dep.id" :value="dep.id">
              {{ formatDeploymentInstanceLabel(dep) }}
            </option>
          </select>
          <button
            type="button"
            class="rounded-md border border-sky-500/35 bg-nexus-surface px-2 py-0.5 font-medium text-sky-800 hover:bg-sky-500/15 dark:text-sky-200"
            @click="clearPinnedDeployment"
          >
            切回自动路由
          </button>
        </div>
      </div>

      <!-- 极简按需提示条（仅在空态/跨模态/刚测通时单行呈现，平时零占高） -->
      <div
        v-if="modalityMismatchDep"
        class="notice-failure mt-2 flex flex-wrap items-center justify-between gap-2 rounded-lg border border-amber-500/35 bg-amber-500/10 px-3 py-1 text-[11px] text-amber-800 dark:text-amber-200"
      >
        <span>
          模型「{{ modalityMismatchDep.model_name }}」属于「{{ TAB_LABEL_MAP[getDepTab(modalityMismatchDep)] }}」模态，在当前工坊调用将被隔离拦截。
        </span>
        <button
          type="button"
          class="rounded-md bg-amber-600 px-2 py-0.5 font-semibold text-white hover:bg-amber-500"
          @click="handleModelSelect(modalityMismatchDep.model_name)"
        >
          切去「{{ TAB_LABEL_MAP[getDepTab(modalityMismatchDep)] }}」
        </button>
      </div>

      <div
        v-else-if="!depsQuery.isLoading.value && currentTabOnlineDeps.length === 0"
        class="playground-notice"
      >
        <span class="inline-flex items-center gap-1.5">
          <Rocket class="h-3.5 w-3.5 shrink-0 text-sky-500" />
          {{
            activeTab === "transcription"
              ? "暂无在线语音转写模型，可手输兼容 Whisper 的模型标识。"
              : `当前暂无在线「${TAB_LABEL_MAP[activeTab]}」模型`
          }}
        </span>
        <button
          type="button"
          class="inline-flex min-h-11 items-center gap-1 font-semibold text-nexus-accent hover:underline sm:min-h-6"
          @click="goDeployCurrentModality"
        >
          去模型广场部署
          <ArrowRight class="h-3 w-3" />
        </button>
      </div>

      <div
        v-if="pingResult"
        role="status" class="ping-result"
      >
        <div class="flex items-center gap-2">
          <StatusBadge :tone="pingResult.ok ? 'success' : 'danger'" :label="pingResult.ok ? '网关畅通' : '测通异常'" size="xs" />
          <span class="text-nexus-text">{{ pingResult.diagnostic }}</span>
        </div>
        <div class="flex items-center gap-2">
          <span class="font-mono text-nexus-muted">{{ formatLatencyMs(pingResult.latency_ms) }}</span>
          <button type="button" class="text-nexus-muted hover:text-nexus-text" aria-label="关闭测通结果" @click="pingResult = null">
            <X class="h-3 w-3" />
          </button>
        </div>
      </div>
    </div>

    <!-- 五模态专属工作区（按运行模式重建，确保切模式时完整卸载 KeepAlive 缓存并释放流式请求与对象链接） -->
    <p v-if="unavailableModel" role="status" class="nexus-card rounded-xl p-4 text-sm">
      该模型尚未就绪或已停服，请选择运行中的部署。
    </p>
    <div :key="auth.runtimeMode">
    <KeepAlive>
    <ChatPanel
      v-if="!unavailableModel && activeTab === 'chat'"
      :can-use-deployment-key="canUseDeploymentKey && !keyEditorOpen"
      @use-deployment-key="followSelectedModel"
      @open-key-editor="handleOpenKeyEditor"
      :model="selectedModel"
      :api-key="apiKeyInput"
      :deployment-id="selectedDeploymentId.trim()"
      :issuing-key="quickIssueKeyMutation.isPending.value"
      :prefill-prompt="prefillPrompt"
      @request-quick-key="handleRequestQuickKey"
      @archive="(p) => archiveMutation.mutate({ ...p, taskType: 'chat' })"
    />
    <ImagePanel
      v-else-if="!unavailableModel && activeTab === 'image'"
      :model="selectedModel"
      :api-key="apiKeyInput"
      :deployment-id="selectedDeploymentId.trim()"
      :issuing-key="quickIssueKeyMutation.isPending.value"
      :prefill-prompt="prefillPrompt"
      :online-chat-models="onlineChatModels"
      :node-vram-gb="selectedImageNodeInfo.vramGb"
      :node-gpu-type="selectedImageNodeInfo.gpuType"
      @request-quick-key="handleRequestQuickKey"
      @open-key-editor="handleOpenKeyEditor"
      @go-deploy="goDeployCurrentModality"
      @archive="(p) => archiveMutation.mutate({ ...p, taskType: 'image' })"
    />
    <VideoPanel
      v-else-if="!unavailableModel && activeTab === 'video'"
      :model="selectedModel"
      :api-key="apiKeyInput"
      :deployment-id="selectedDeploymentId.trim()"
      :recipe-id="videoDeployment === null ? null : videoDeployment?.recipe_id"
      :issuing-key="quickIssueKeyMutation.isPending.value"
      :prefill-prompt="prefillPrompt"
      @request-quick-key="handleRequestQuickKey"
      @open-key-editor="handleOpenKeyEditor"
      @go-deploy="goDeployCurrentModality"
      @archive="(p) => archiveMutation.mutate({ ...p, taskType: 'video' })"
    />
    <AudioPanel
      v-else-if="!unavailableModel && activeTab === 'audio'"
      :model="selectedModel"
      :api-key="apiKeyInput"
      :deployment-id="selectedDeploymentId.trim()"
      :issuing-key="quickIssueKeyMutation.isPending.value"
      :recipe-id="audioDeployment === null ? null : audioDeployment?.recipe_id"
      :protocol="deploymentAudioProtocol(audioDeployment?.gateway_access?.protocol, audioDeployment?.tuning_protocol)"
      :deployment-pending="depsQuery.isLoading.value && !depsQuery.data.value"
      :prefill-prompt="prefillPrompt"
      :prefill-language="prefillLang"
      @request-quick-key="handleRequestQuickKey"
      @open-key-editor="handleOpenKeyEditor"
      @go-deploy="goDeployCurrentModality"
      @archive="(p) => archiveMutation.mutate({ ...p, taskType: 'audio' })"
    />
    <TranscriptionPanel
      v-else-if="!unavailableModel && activeTab === 'transcription'"
      :model="selectedModel"
      :api-key="apiKeyInput"
      :deployment-id="selectedDeploymentId.trim()"
      :issuing-key="quickIssueKeyMutation.isPending.value"
      :prefill-language="prefillLang"
      @request-quick-key="handleRequestQuickKey"
      @open-key-editor="handleOpenKeyEditor"
      @go-deploy="goDeployCurrentModality"
      @archive="(p) => archiveMutation.mutate({ ...p, taskType: 'audio' })"
    />

    </KeepAlive>
    </div>

    <!-- 历史归档记录（支持一键复用复测） -->
    <PlaygroundHistory
      :tasks="historyTasks"
      :has-history="Boolean(tasksQuery.data.value)"
      :loading="tasksQuery.isFetching.value"
      :error="tasksQuery.error.value?.message"
      :delete-task="deleteTask"
      @retry="tasksQuery.refetch()"
      @reuse="handleReuseTask"
    />

    <!-- 密钥管理与调用统计抽屉（按需懒加载） -->
    <GatewayKeysDrawer
      v-if="keysDrawerOpen"
      v-model:open="keysDrawerOpen"
      @invalidate-key="invalidateKey"
      @use-key="(rawKey) => { apiKeyInput = rawKey; keyEditorOpen = false; }"
    />

    <!-- 五模态三语言代码调试与一键连通测试弹窗（按需懒加载） -->
    <GatewayCurlTesterModal
      v-if="curlTesterOpen"
      v-model:open="curlTesterOpen"
      :initial-modality="testerInitialModality"
      :initial-model="selectedModel"
      :initial-base-url="selectedDep?.gateway_access?.base_url"
    />
  </div>
</template>

<style scoped>
.playground-page {
  --studio-small: calc(.75rem * var(--nexus-font-scale));
  --studio-label: calc(.8125rem * var(--nexus-font-scale));
  --studio-pad: clamp(.875rem, 1.25vw, 1.25rem);
  --studio-color: var(--nexus-accent);
  --studio-tint: var(--nexus-accent-rgb);
  display: grid;
  gap: var(--nexus-section-gap);
  grid-template-columns: minmax(0,1fr);
}
.playground-page[data-mode="image"] { --studio-tint: 127 78 234; --studio-color: #6b37cb; }
/* 全端（含 1440px 桌面端与移动端）均在有通知且存在历史操作区时保留页尾留白与滚动避让边距，避免末条记录操作按钮被吐司压住。 */
.playground-page.has-notices:has(.history-actions) {
  padding-bottom: calc(11.5rem * var(--nexus-font-scale));
}
.playground-page :deep(.history-actions button) {
  scroll-margin-block: 5.5rem 2.5rem;
}
.playground-page.has-notices :deep(.history-actions button) {
  scroll-margin-bottom: calc(12.5rem * var(--nexus-font-scale));
}
@media (max-width: 1023px) {
  /* 手机底栏上方最多叠两条通知，额外叠加上底栏与安全区高度。 */
  .playground-page :deep(.history-actions button) {
    scroll-margin-block: 5.5rem calc(6.5rem + env(safe-area-inset-bottom, 0px));
  }
  .playground-page.has-notices :deep(.history-actions button) {
    scroll-margin-bottom: calc(6.5rem + 11.5rem * var(--nexus-font-scale) + env(safe-area-inset-bottom, 0px));
  }
}
.playground-page[data-mode="video"] { --studio-tint: 242 129 33; --studio-color: #ae4b0c; }
.playground-page[data-mode="audio"] { --studio-tint: 0 154 134; --studio-color: #007769; }
.playground-page[data-mode="transcription"] { --studio-tint: 8 142 202; --studio-color: #036a9d; }
.dark .playground-page[data-mode="image"] { --studio-color: #ceb0ff; }
.dark .playground-page[data-mode="video"] { --studio-color: #ffb664; }
.dark .playground-page[data-mode="audio"] { --studio-color: #5fe6c7; }
.dark .playground-page[data-mode="transcription"] { --studio-color: #7cd9fc; }
.playground-controls {
  min-width: 0;
  container: studio / inline-size;
  padding: .75rem var(--studio-pad);
  font-size: var(--studio-small);
  overflow-wrap: anywhere;
}
.toolbar-grid {
  display: grid;
  grid-template-columns: minmax(0,1fr) auto;
  align-items: center;
  gap: .75rem 1rem;
}
.modality-tabs, .gateway-actions, .model-choice, .key-status, .gateway-tool,
.modality-tabs button, .key-editor, .playground-notice, .ping-result, .ping-result > div {
  display: flex;
  align-items: center;
  gap: .5rem;
  min-width: 0;
}
.modality-tabs, .gateway-actions { grid-row: 1; }
.modality-tabs { grid-column: 1; gap: .25rem; }
.gateway-actions { grid-column: 2; justify-content: flex-end; gap: .25rem; }
.modality-tabs button, .gateway-tool {
  justify-content: center;
  min-height: 2.375rem;
  padding: .25rem .75rem;
  font-size: var(--studio-label);
  font-weight: 550;
  border-radius: var(--nexus-control-radius);
  color: var(--nexus-secondary);
  transition: background-color .16s, color .16s;
}
.modality-tabs button:focus-visible { outline-offset: -2px; }
.modality-tabs button svg, .gateway-tool svg { flex: none; width: 1.15em; height: 1.15em; }
.modality-tabs button:hover, .gateway-tool:hover { background: var(--nexus-elevated); color: var(--nexus-accent); }
.modality-tabs button[aria-selected="true"] {
  color: white;
  background: var(--nexus-primary);
  font-weight: 650;
  box-shadow: var(--nexus-shadow-glow);
}
.online-count {
  min-width: 1.25rem;
  padding-inline: .25rem;
  line-height: 1.5;
  font-size: var(--studio-small);
  background: rgb(16 185 129 / .12);
  color: var(--nexus-positive);
  border-radius: .375rem;
  font-variant-numeric: tabular-nums;
}
[aria-selected="true"] .online-count { color: white; background: rgb(255 255 255 / .2); }
.model-choice { grid-column: 1; }
.model-choice select, .model-choice input {
  width: 0;
  background-color: var(--nexus-bg);
}
.model-choice input:focus, .model-choice select:focus { background-color: var(--nexus-surface); }
.model-choice > span { font-weight: 600; }
.gateway-tool { padding-inline: .625rem; font-size: var(--studio-small); }
.gateway-tool:disabled { opacity: .5; cursor: wait; }
.gateway-actions > button:last-child { min-width: 2.375rem; }
.key-status { justify-content: end; }
.key-status.active { gap: .375rem; color: var(--nexus-positive); }
.key-status.active button { text-decoration: none; border-radius: .5rem; color: var(--nexus-accent); }
.key-status.active button:hover { background: var(--nexus-accent-soft); }
.key-editor, .playground-notice, .ping-result {
  margin-top: .625rem;
  flex-wrap: wrap;
  line-height: 1.6;
  padding: .375rem .75rem;
  border: 1px solid var(--nexus-border);
  border-radius: .75rem;
  background: var(--nexus-bg);
  color: var(--nexus-secondary);
}
.key-editor input { flex: 1 1 13rem; }
.key-editor button, .ping-result button { min-height: 2.125rem; }
.playground-notice, .ping-result { justify-content: space-between; }
.playground-notice { background: rgb(var(--studio-tint) / .055); border-color: rgb(var(--studio-tint) / .17); }
.playground-notice svg { color: var(--studio-color); }
.ping-result > div, .notice-failure { flex-wrap: wrap; }
.ping-result button { min-width: 2.125rem; display: grid; place-items: center; }
@container studio (min-width: 52rem) {
  .toolbar-grid { row-gap: 0; }
  .modality-tabs { padding-bottom: .75rem; }
  .gateway-actions { padding-bottom: .75rem; }
  .model-choice, .key-status { padding-top: .75rem; }
  .toolbar-grid::after {
    content: "";
    grid-column: 1/-1;
    grid-row: 1;
    align-self: end;
    border-bottom: 1px solid var(--nexus-border);
  }
}
@container studio (max-width: 64rem) {
  .modality-tabs button { padding-inline: .5rem; gap: .3rem; }
  .gateway-tool { padding-inline: .5rem; }
}
@container studio (max-width: 51.99rem) {
  .toolbar-grid { gap: .625rem .375rem; }
  .modality-tabs, .model-choice { grid-column: 1/-1; }
  .modality-tabs { display: grid; grid-template-columns: repeat(5, minmax(0,1fr)); }
  .modality-tabs button { flex-wrap: wrap; padding-inline: .125rem; }
  .modality-tabs button > span:first-of-type { white-space: nowrap; }
  .gateway-actions { grid-row: 3; flex-wrap: wrap; }
  .key-status { justify-content: start; flex-wrap: wrap; }
  .gateway-tool { min-width: 2.375rem; }
}
@container studio (max-width: 32rem) {
  .modality-tabs button > svg { display: none; }
  .modality-tabs button { font-size: var(--studio-small); gap: .125rem; }
  .online-count { min-width: 1rem; padding-inline: .125rem; }
  .key-status { gap: .25rem; }
  .key-status.active { flex-wrap: nowrap; }
  .gateway-actions { gap: 0; }
  .gateway-tool { padding-inline: .375rem; }
  .key-editor > input { flex-basis: 100%; }
  .playground-notice { gap: 0; }
}
@container studio (max-width: 20rem) {
  .gateway-tool { min-width: 2rem; padding-inline: .25rem; }
  .key-status.active > svg { display: none; }
  .key-status .nexus-btn-primary { padding-inline: .375rem; }
  .key-status .gateway-tool { padding-inline: .125rem; }
}
@media (max-width: 639px), (pointer: coarse) {
  .gateway-tool, .modality-tabs button, .ping-result button, .key-editor button { min-height: 2.75rem; }
}
@media (prefers-reduced-motion: reduce) {
  .modality-tabs button, .gateway-tool { transition: none; }
}
</style>
