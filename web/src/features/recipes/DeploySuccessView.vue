<script setup lang="ts">
import { useUiStore } from "@/shared/stores/uiStore";
import { maskSensitive } from "@/shared/utils/format";
import { computed, onBeforeUnmount, onMounted, ref, watch } from "vue";
import { useRouter } from "vue-router";
import { ArrowRight, RotateCcw } from "lucide-vue-next";
import { apiFetch, resolveApiUrl } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import CopyButton from "@/shared/components/CopyButton.vue";
import ClientConnectDrawer from "../deployments/ClientConnectDrawer.vue";
import { isDeploymentFailure, isDeploymentStopped } from "./deployProgress";
import DeployProgressPanel from "./DeployProgressPanel.vue";
import { resolveModalityUiMeta } from "./vramEstimate";
import { deploymentAudioProtocol } from "../playground/audioCapabilities";

type RecipeDeploymentOut = components["schemas"]["RecipeDeploymentOut"];
type PoolNodeOut = components["schemas"]["PoolNodeOut"];
type LiveStatus = components["schemas"]["DeploymentLiveStatusResponse"];

const ui = useUiStore();
const props = withDefaults(
  defineProps<{
    deployment: RecipeDeploymentOut;
    hostNode?: PoolNodeOut | null;
  }>(),
  { hostNode: null }
);

const emit = defineEmits<{
  (e: "go-deployments"): void;
  (e: "go-playground"): void;
  (e: "retry-deploy"): void;
  (e: "close"): void;
}>();

const router = useRouter();
const polling = ref(false);
const pollError = ref("");
const liveStatus = ref<LiveStatus | null>(null);
const progressDeployment = computed(() => {
  const live = liveStatus.value;
  const initial = props.deployment;
  if (!live || isDeploymentStopped(initial.status) || isDeploymentFailure(initial.status)) return initial;
  return {
    ...initial,
    status: live.ready ? "running" : live.stage === "starting" ? "starting" : initial.status,
    ready_at: live.ready_at || initial.ready_at
  };
});
let pollTimer: number | null = null;
let pollAbortCtrl: AbortController | null = null;
let pollSeq = 0;
let stoppedPolling = false;

const defaultBaseUrl = computed(() => {
  if (props.deployment.gateway_access?.base_url) return props.deployment.gateway_access.base_url;
  if (typeof window !== "undefined") return new URL(resolveApiUrl("/v1"), window.location.href).toString();
  return "/v1";
});

const isStopped = computed(() => isDeploymentStopped(props.deployment.status, liveStatus.value?.stage));
const isFailed = computed(() => isDeploymentFailure(props.deployment.status, liveStatus.value?.stage));

const effectiveProtocol = computed(() =>
  deploymentAudioProtocol(props.deployment.gateway_access?.protocol, props.deployment.tuning_protocol || "openai-chat")
);
const modalityMeta = computed(() =>
  resolveModalityUiMeta(effectiveProtocol.value, props.deployment.model_name)
);

function clearPollTimer(): void {
  if (pollTimer !== null) {
    window.clearTimeout(pollTimer);
    pollTimer = null;
  }
}

function abortInflightPoll(): void {
  if (pollAbortCtrl) {
    pollAbortCtrl.abort();
    pollAbortCtrl = null;
  }
}

let failures = 0;
async function pollLiveStatus(): Promise<void> {
  if (document.hidden) return;
  if (stoppedPolling || isStopped.value || !props.deployment?.id || polling.value) return;
  clearPollTimer();
  const mySeq = ++pollSeq;
  const ctrl = new AbortController();
  pollAbortCtrl = ctrl;
  polling.value = true;
  try {
    const res = await apiFetch<LiveStatus>(
      `/api/recipes/deployments/${encodeURIComponent(props.deployment.id)}/live-status`,
      { signal: ctrl.signal }
    );
    if (stoppedPolling || mySeq !== pollSeq) return;
    if (res.stage === "unknown") {
      pollError.value = res.hint || res.stage_label || "暂时无法读取进度";
      failures++;
    } else {
      failures = 0;
      liveStatus.value = res;
      pollError.value = "";
    }
  } catch (err) {
    if (stoppedPolling || mySeq !== pollSeq) return;
    failures++;
    pollError.value = err instanceof Error ? err.message : "请稍后重试。";
  } finally {
    if (pollAbortCtrl === ctrl) pollAbortCtrl = null;
    if (mySeq === pollSeq) polling.value = false;
  }
  if (!stoppedPolling && mySeq === pollSeq && !document.hidden && (!liveStatus.value?.ready || failures) && !isStopped.value && !isFailed.value) {
    pollTimer = window.setTimeout(() => void pollLiveStatus(), Math.min(60_000, 4500 * 2 ** failures));
  }
}

watch(
  () => props.deployment.status,
  (status) => {
    if (isDeploymentStopped(status)) {
      clearPollTimer();
      abortInflightPoll();
      if (liveStatus.value) {
        liveStatus.value = {
          ...liveStatus.value,
          ready: false,
          stage: "stopped",
          stage_label: "已停服",
          hint: "该模型已在其他页面停服或被替换，当前三件套已失效。"
        };
      }
    }
  }
);

watch(
  () => props.deployment.id,
  (id) => {
    pollSeq += 1;
    abortInflightPoll();
    polling.value = false;
    pollError.value = "";
    failures = 0;
    liveStatus.value = null;
    clearPollTimer();
    if (id) void pollLiveStatus();
  }
);

function onVisibilityChange() {
  if (document.hidden) clearPollTimer();
  else if (!isFailed.value && (!liveStatus.value?.ready || failures)) void pollLiveStatus();
}
onMounted(() => {
  document.addEventListener("visibilitychange", onVisibilityChange);
  void pollLiveStatus();
});

onBeforeUnmount(() => {
  document.removeEventListener("visibilitychange", onVisibilityChange);
  stoppedPolling = true;
  pollSeq += 1;
  clearPollTimer();
  abortInflightPoll();
});

function buildAllBundle(): string {
  const gw = props.deployment.gateway_access;
  if (!gw) return "";
  return `接口地址：${gw.base_url}\n模型标识：${gw.model_name}\n专属密钥：${gw.api_key || "YOUR_API_KEY"}`;
}

function handleDiagnosisAction(kind: string): void {
  if (kind === "workbench" || kind === "settings") emit("close");
  if (kind === "workbench") {
    void router.push({
      path: "/workbench",
      query: props.deployment.node_id ? { nodeId: props.deployment.node_id } : undefined
    });
    return;
  }
  if (kind === "settings") {
    void router.push("/settings");
    return;
  }
  emit("retry-deploy");
}
</script>

<template>
  <DeployProgressPanel
    :key="deployment.id"
    :deployment="progressDeployment"
    :host-node="hostNode"
    :protocol="effectiveProtocol"
    :live-status="liveStatus"
    :polling="polling"
    :poll-error="pollError"
    show-actions
    @refresh="pollLiveStatus"
    @diagnose="handleDiagnosisAction"
  >
    <template #tools>
      <CopyButton
        v-if="deployment.gateway_access && !isStopped && !isFailed"
        :text="buildAllBundle()"
        :label="deployment.gateway_access.api_key ? '一键复制三件套' : '复制接入信息（密钥占位）'"
        toast-target="全部接入信息"
        size="xs"
      />
    </template>

    <!-- 统一网关接入三件套 -->
    <div v-if="deployment.gateway_access && !isStopped && !isFailed" class="deployment-connection space-y-3">
      <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
        <div class="rounded-xl border border-nexus-border bg-nexus-elevated p-3">
          <div class="mb-1 flex items-center justify-between text-nexus-muted">
            <span>统一接口地址</span>
            <CopyButton :text="deployment.gateway_access.base_url" toast-target="接口地址" size="xs" />
          </div>
          <div class="break-all font-mono font-semibold text-nexus-text">
            {{ maskSensitive(deployment.gateway_access.base_url, ui.privacyMask, 12, 6) }}
          </div>
        </div>

        <div class="rounded-xl border border-nexus-border bg-nexus-elevated p-3">
          <div class="mb-1 flex items-center justify-between text-nexus-muted">
            <span>模型标识</span>
            <CopyButton :text="deployment.gateway_access.model_name" toast-target="模型标识" size="xs" />
          </div>
          <div class="break-all font-mono font-semibold text-nexus-text">
            {{ deployment.gateway_access.model_name }}
          </div>
        </div>
      </div>

      <div class="rounded-xl border border-amber-500/35 bg-amber-500/10 p-3">
        <div class="mb-1.5 flex items-center justify-between">
          <span class="font-medium text-amber-800 dark:text-amber-200">{{ deployment.fixed_model_key ? "固定密钥" : "专属接口密钥" }}</span>
          <div class="flex items-center gap-1.5">
            <CopyButton
              v-if="deployment.gateway_access.api_key"
              :text="deployment.gateway_access.api_key"
              toast-target="专属接口密钥"
              size="xs"
            />
          </div>
        </div>
        <div class="break-all font-mono font-semibold text-nexus-text">
          {{ deployment.gateway_access.key_unavailable_reason || (ui.privacyMask ? '••••••••' : deployment.gateway_access.api_key || deployment.gateway_access.api_key_prefix) }}
          <span v-if="deployment.gateway_access.key_unavailable_reason">可在「试验场」的「密钥」中管理。</span>
        </div>
        <p v-if="deployment.fixed_model_key" class="mt-2 text-nexus-secondary">
          当前模式下该模型的所有显卡共用此密钥。停服后保留，在任一张卡上重签都会同步更新。
        </p>
      </div>
    </div>

    <template #footer="{ hasDiagnosis }">
      <!-- 五大客户端傻瓜接入清单 -->
      <ClientConnectDrawer
        v-if="deployment.gateway_access && !isStopped && !isFailed"
        :deployment="deployment"
        :default-base-url="defaultBaseUrl"
        :fresh-key="deployment.gateway_access.api_key || undefined"
      />

      <div class="deploy-next flex flex-wrap items-center justify-between gap-2 pt-1">
        <span class="text-[11px] text-nexus-muted">
          {{
            isStopped
              ? "模型已正常停服。"
              : isFailed
              ? "可返回向导降低量化档位或切换更大显存显卡后再次部署。"
              : !liveStatus?.ready
              ? "关闭后，可在「在线模型」中点击「查看部署进度」继续查看。"
              : "直达试验场时会自动带入本次模型与会话密钥（仅在当前标签页会话内保活，关闭标签页自动销毁）。"
          }}
        </span>
        <div class="flex flex-wrap items-center gap-2">
          <button
            v-if="isFailed || hasDiagnosis"
            type="button"
            class="inline-flex items-center gap-1 rounded-xl border border-amber-500/40 bg-amber-500/12 px-3 py-1.5 font-semibold text-amber-700 transition hover:bg-amber-500/20 dark:text-amber-300"
            @click="emit('retry-deploy')"
          >
            <RotateCcw class="h-3.5 w-3.5" />
            返回调参重部署
          </button>
          <button
            type="button"
            class="nexus-btn-secondary py-1.5"
            @click="emit('go-deployments')"
          >
            查看在线模型
          </button>
          <button
            v-if="!isFailed && !isStopped"
            type="button"
            class="nexus-btn-primary py-1.5"
            @click="emit('go-playground')"
          >
            {{ modalityMeta.actionLabel }}
            <ArrowRight class="h-3.5 w-3.5" />
          </button>
        </div>
      </div>
    </template>
  </DeployProgressPanel>
</template>
