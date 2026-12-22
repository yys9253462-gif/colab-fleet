<script setup lang="ts">
import { nodeBudget } from "../recipes/vramEstimate";
// 全四大模态免重启热调优与保密钥原位重建双页签弹窗（补齐 4K/8K~1M 上下文、重配显存红绿灯预检、严守后端真实量化选项与跨模态字段隔离）
import { computed, reactive, ref, watch } from "vue";
import {
  AlertTriangle,
  ChevronDown,
  ChevronUp,
  KeyRound,
  RotateCcw,
  ShieldCheck,
  SlidersHorizontal,
  Zap
} from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatDeploymentNode, maskDeploymentText } from "@/shared/utils/format";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import MediaTuningFields from "./MediaTuningFields.vue";
import { canUseVoiceLibrary, persistedVoice } from "./tuningVoice";
import { audioCapabilities, deploymentAudioProtocol, validSpeaker } from "../playground/audioCapabilities";
import {
  CONTEXT_PRESETS,
  VRAM_SAFE_FRACTION,
  formatQuantLabel,
  matchesContextPreset
} from "../recipes/vramEstimate";
import { describeEstimate, useVramMatrix } from "../recipes/useVramMatrix";
import { CLOUD_DISK_SAFE_LIMIT_GB, evaluateDiskBudget, isSshNode } from "../recipes/nodeSource";

type RecipeDeploymentOut = components["schemas"]["RecipeDeploymentOut"];
type RuntimeTuningConfig = components["schemas"]["RuntimeTuningConfig"];
type ReconfigureRes = components["schemas"]["DeploymentReconfigureResponse"];
type PoolNodeOut = components["schemas"]["PoolNodeOut"];

const CHAT_PRESETS = [
  { k: "coding" as const, t: "精准写代码", s: "低温 · 开深思" },
  { k: "balanced" as const, t: "均衡通用", s: "稳妥 · 跟随" },
  { k: "creative" as const, t: "创意自由", s: "高灵感 · 防复读" },
  { k: "fast_no_think" as const, t: "极速直答", s: "关思考 · 秒回" }
];

const THINKING_MODES = [
  { v: "auto", l: "跟随模型" },
  { v: "on", l: "开启深思" },
  { v: "off", l: "关闭秒回" }
];

const REASONING_EFFORTS = [
  { v: "", l: "跟随默认" },
  { v: "low", l: "轻度（low）" },
  { v: "medium", l: "均衡（medium）" },
  { v: "high", l: "深度（high）" },
  { v: "xhigh", l: "极限（xhigh）" }
];

const EMPTY_TUNING = {
  preset: "",
  override_client: false,
  temperature: "",
  thinking_mode: "auto",
  reasoning_effort: "",
  reasoning_budget: "",
  top_p: "",
  presence_penalty: "",
  max_tokens: "",
  frames: null as number | null,
  fps: null as number | null,
  steps: "",
  resolution: "",
  guidance_scale: "",
  seed: "",
  n: null as number | null,
  negative_prompt: "",
  enhance_prompt: "" as "" | "on" | "off",
  voice: "",
  speed: "",
  response_format: ""
};

const props = defineProps<{
  open: boolean;
  deployment: RecipeDeploymentOut | null;
  hostNode?: PoolNodeOut | null;
}>();

const emit = defineEmits<{
  (e: "update:open", value: boolean): void;
  (e: "updated", dep: RecipeDeploymentOut): void;
  (e: "submission-failed", id: string): void;
}>();

const ui = useUiStore();
const activeTab = ref<"hot" | "reconfigure">("hot");
const advancedOpen = ref(false);
const saving = ref(false);
const errorText = ref("");
const forceOverrideReconfig = ref(false);

const rawProtocol = computed(() =>
  deploymentAudioProtocol(props.deployment?.gateway_access?.protocol, props.deployment?.tuning_protocol || "openai-chat")
);
const audioCaps = computed(() =>
  audioCapabilities(props.deployment?.model_name || "", rawProtocol.value, props.deployment?.recipe_id)
);
const protocol = computed(() => {
  const p = rawProtocol.value.includes("audio") ? "openai-audio" : rawProtocol.value;
  return p as "openai-chat" | "openai-image" | "openai-video" | "openai-audio";
});

// 严格按后端 /tuning-options 或部署详情返回的真实可选量化渲染（绝不硬塞非法量化）
const realQuantOptions = computed<string[]>(() => {
  const opts = props.deployment?.available_quant_options;
  if (!Array.isArray(opts)) return [];
  const seen = new Set<string>();
  const cleaned: string[] = [];
  for (const raw of opts) {
    const val = String(raw || "").trim();
    if (val && !seen.has(val)) {
      seen.add(val);
      cleaned.push(val);
    }
  }
  return cleaned;
});

const hasReconfigureTab = computed(() => {
  const dep = props.deployment;
  if (!dep || protocol.value !== "openai-chat") return false;
  return Boolean(dep.context_param_key || (dep.quant_param_key && realQuantOptions.value.length > 0));
});

const isMiniMaxH3 = computed(() => /minimax[-_]?h3/i.test(props.deployment?.model_name || ""));

const tuning = reactive({ ...EMPTY_TUNING });
let applyingChatPreset = false;

watch(
  () =>
    [
      tuning.temperature,
      tuning.thinking_mode,
      tuning.reasoning_effort,
      tuning.reasoning_budget,
      tuning.top_p,
      tuning.presence_penalty,
      tuning.max_tokens
    ] as const,
  () => {
    if (!applyingChatPreset && protocol.value === "openai-chat" && tuning.preset) {
      tuning.preset = "";
    }
  },
  { flush: "sync" }
);

const reconfigQuant = ref("");
const reconfigCtx = ref<number | null>(null);
const origQuant = ref("");
const origCtx = ref<number | null>(null);

const estimateRequest = computed(() => {
  const dep = props.deployment;
  if (!props.open || activeTab.value !== "reconfigure" || !hasReconfigureTab.value || !dep) return null;
  return {
    recipe_id: dep.recipe_id,
    model_id: dep.model_name,
    reconfigure_deployment_id: dep.id,
    context_length: reconfigCtx.value || undefined,
    quantization: reconfigQuant.value || undefined,
    include_node_capacity: true
  };
});
const { result: estimate, loading, error: estimateError, retry } = useVramMatrix(estimateRequest);
watch(estimateRequest, () => { forceOverrideReconfig.value = false; });

const reconfigNodeCapacity = computed(
  () => estimate.value?.node_capacities?.find((c) => c.node_id === props.deployment?.node_id) ?? null
);
const currentBudget = computed(() =>
  nodeBudget(estimate.value, props.hostNode?.gpu_type, reconfigQuant.value, reconfigNodeCapacity.value)
);
const hardwareBlocked = computed(() => currentBudget.value.block);
const reconfigDiskCheck = computed(() => {
  const need = Number(estimate.value?.estimated_disk_gb ?? 0);
  if (!Number.isFinite(need) || need <= 0) return null;
  const evalRes = evaluateDiskBudget(
    need,
    props.hostNode,
    CLOUD_DISK_SAFE_LIMIT_GB,
    reconfigNodeCapacity.value?.disk_limit_gb
  );
  return {
    exceeds: evalRes.exceeds,
    need: Math.round(need * 10) / 10,
    limit: evalRes.referenceLimitGb,
    message: evalRes.exceeds ? evalRes.message : ""
  };
});
const errorAllowsForceOverride = computed(() =>
  activeTab.value === "reconfigure" &&
  !hardwareBlocked.value &&
  currentBudget.value.allowForceOverride &&
  /(磁盘|显存|安全线|安全上限|force_override)/i.test(errorText.value)
);
const reconfigVramCheck = computed(() => {
  const response = estimate.value;
  const capacity = reconfigNodeCapacity.value;
  if (!response || !capacity || capacity.total_vram_gb <= 0) return null;
  const total = capacity.total_vram_gb;
  const required = currentBudget.value.required + capacity.occupied_vram_gb;
  const limit = total * VRAM_SAFE_FRACTION;
  const level = hardwareBlocked.value || required > limit ? "blocked" : required > total * 0.78 ? "tight" : "safe";
  const note = level === "blocked" ? "超出安全线" : level === "tight" ? "显存紧凑" : "显存充足";
  const text = hardwareBlocked.value || `${describeEstimate(response)} ${currentBudget.value.required} GB，同卡其他占用 ${capacity.occupied_vram_gb.toFixed(2)} GB。${note}（安全线 ${limit.toFixed(2)} GB）`;
  const percent = Math.round((required / total) * 1000) / 10;
  return { level, text, total, required, percent };
});
const reconfigVramExceeded = computed(() => !hardwareBlocked.value && reconfigVramCheck.value?.level === "blocked");
const reconfigDiskExceeded = computed(() => !hardwareBlocked.value && Boolean(reconfigDiskCheck.value?.exceeds));
const reconfigNeedsOverride = computed(() =>
  !hardwareBlocked.value &&
  currentBudget.value.allowForceOverride &&
  (reconfigVramExceeded.value || reconfigDiskExceeded.value)
);
const reconfigBlocked = computed(() => activeTab.value === "reconfigure" &&
  (Boolean(hardwareBlocked.value) || !reconfigVramCheck.value || ((reconfigVramExceeded.value || reconfigDiskExceeded.value) && !forceOverrideReconfig.value)));

function resetFromDeployment(dep: RecipeDeploymentOut): void {
  applyingChatPreset = true;
  try {
    const rt = dep.runtime_tuning || {};
    tuning.preset = rt.preset || "";
    tuning.override_client = Boolean(rt.override_client);
    tuning.temperature = rt.temperature != null ? String(rt.temperature) : "";
    tuning.thinking_mode = protocol.value === "openai-chat" ? rt.thinking_mode || "auto" : "auto";
    tuning.reasoning_effort = protocol.value === "openai-chat" ? rt.reasoning_effort || "" : "";
    tuning.reasoning_budget =
      protocol.value === "openai-chat" && rt.reasoning_budget != null ? String(rt.reasoning_budget) : "";
    tuning.top_p = rt.top_p != null ? String(rt.top_p) : "";
    tuning.presence_penalty = rt.presence_penalty != null ? String(rt.presence_penalty) : "";
    tuning.max_tokens = rt.max_tokens != null ? String(rt.max_tokens) : "";
    tuning.frames = rt.frames ?? null;
    tuning.fps = rt.fps ?? null;
    tuning.steps = rt.steps != null ? String(rt.steps) : "";
    tuning.resolution = rt.resolution || "";
    tuning.guidance_scale = rt.guidance_scale != null ? String(rt.guidance_scale) : "";
    tuning.seed = rt.seed != null ? String(rt.seed) : "";
    tuning.n = rt.n ?? null;
    tuning.negative_prompt = rt.negative_prompt || "";
    tuning.enhance_prompt = rt.enhance_prompt === true ? "on" : rt.enhance_prompt === false ? "off" : "";
    const caps = audioCaps.value;
    tuning.voice = persistedVoice(caps, rt.voice) ?? "";
    tuning.speed = caps.speed && rt.speed != null ? String(rt.speed) : "";
    tuning.response_format = !caps.builtin || rt.response_format === "wav" ? rt.response_format || "" : "";
  } finally {
    applyingChatPreset = false;
  }

  const params = (dep.params || {}) as Record<string, unknown>;
  origQuant.value = dep.quant_param_key && params[dep.quant_param_key] ? String(params[dep.quant_param_key]) : "";
  origCtx.value =
    dep.context_param_key && Number(params[dep.context_param_key]) > 0 ? Number(params[dep.context_param_key]) : null;
  reconfigQuant.value = origQuant.value;
  reconfigCtx.value = origCtx.value;
  forceOverrideReconfig.value = false;
}

watch(
  () => [props.open, props.deployment?.id] as const,
  ([isOpen]) => {
    if (!isOpen || !props.deployment) return;
    activeTab.value = "hot";
    advancedOpen.value = false;
    errorText.value = "";
    resetFromDeployment(props.deployment);
  },
  { immediate: true }
);

function resetNeutral(): void {
  applyingChatPreset = true;
  try {
    Object.assign(tuning, EMPTY_TUNING);
  } finally {
    applyingChatPreset = false;
  }
}

function applyChatPreset(key: "coding" | "balanced" | "creative" | "fast_no_think"): void {
  applyingChatPreset = true;
  try {
    tuning.preset = key;
    // 切换快捷预设时统一清空非本预设的采样项与自定义思考细分项，防止旧参数串入。
    tuning.top_p = "";
    tuning.presence_penalty = "";
    tuning.reasoning_effort = "";
    tuning.reasoning_budget = "";
    if (key === "coding") {
      tuning.temperature = "0.2";
      tuning.thinking_mode = "on";
    } else if (key === "balanced") {
      tuning.temperature = "0.7";
      tuning.thinking_mode = "auto";
    } else if (key === "creative") {
      tuning.temperature = "0.95";
      tuning.presence_penalty = "0.4";
      tuning.thinking_mode = "auto";
    } else {
      tuning.temperature = "0.5";
      tuning.thinking_mode = "off";
    }
  } finally {
    applyingChatPreset = false;
  }
}

function applyMediaPreset(key: "fast" | "balanced" | "high_quality"): void {
  tuning.preset = key;
  if (protocol.value === "openai-video") {
    const minFrames = isMiniMaxH3.value ? 124 : 49;
    tuning.frames = key === "fast" ? minFrames : key === "balanced" ? Math.max(81, minFrames) : 124;
    tuning.fps = 24;
    tuning.steps = key === "fast" ? "20" : key === "balanced" ? "30" : "50";
  } else if (protocol.value === "openai-image") {
    tuning.resolution = key === "fast" ? "512x512" : "1024x1024";
    tuning.steps = key === "fast" ? "4" : key === "balanced" ? "12" : "28";
  } else if (protocol.value === "openai-audio") {
    tuning.speed = audioCaps.value.speed ? (key === "fast" ? "1.15" : key === "high_quality" ? "0.95" : "1.0") : "";
    tuning.response_format = "wav";
  }
}

function numOrUndef(raw: string | number): number | undefined {
  const clean = String(raw).trim();
  if (!clean) return undefined;
  const n = Number(clean);
  return Number.isFinite(n) ? n : undefined;
}

const reconfigDirty = computed(() => reconfigQuant.value !== origQuant.value || reconfigCtx.value !== origCtx.value);

async function handleSave(): Promise<void> {
  const dep = props.deployment;
  if (!dep || saving.value || reconfigBlocked.value) return;
  saving.value = true;
  let submitted = false;
  errorText.value = "";
  try {
    if (activeTab.value === "hot") {
      // 严格按协议隔离字段：绝不给视频/图像/音频模型提交 thinking_mode 等大语言字段
      const payload: RuntimeTuningConfig = {
        preset: tuning.preset || undefined,
        override_client: tuning.override_client
      };
      if (protocol.value === "openai-chat") {
        payload.temperature = numOrUndef(tuning.temperature);
        payload.thinking_mode = tuning.thinking_mode !== "auto" ? tuning.thinking_mode : undefined;
        if (tuning.thinking_mode !== "off") {
          const cleanEffort = tuning.reasoning_effort.trim().toLowerCase();
          if (cleanEffort) payload.reasoning_effort = cleanEffort;
          const rawBudget = String(tuning.reasoning_budget).trim();
          if (rawBudget !== "") {
            const parsedBudget = Number(rawBudget);
            if (!Number.isInteger(parsedBudget) || parsedBudget < -1 || parsedBudget > 131072) {
              throw new Error("思考词元预算须为 -1 到 131072 之间的整数（-1 不限，0 关闭）");
            }
            payload.reasoning_budget = parsedBudget;
          }
        }
        payload.top_p = numOrUndef(tuning.top_p);
        payload.presence_penalty = numOrUndef(tuning.presence_penalty);
        payload.max_tokens = numOrUndef(tuning.max_tokens);
      } else if (protocol.value === "openai-video") {
        payload.frames = tuning.frames ?? undefined;
        payload.fps = tuning.fps ?? undefined;
        payload.steps = numOrUndef(tuning.steps);
        const minSteps = isMiniMaxH3.value ? 2 : 1;
        if (
          payload.steps !== undefined &&
          (!Number.isInteger(payload.steps) || payload.steps < minSteps || payload.steps > 200)
        ) {
          throw new Error(`去噪步数须为 ${minSteps} 到 200 之间的整数`);
        }
        payload.resolution = tuning.resolution || undefined;
        payload.guidance_scale = numOrUndef(tuning.guidance_scale);
        payload.seed = numOrUndef(tuning.seed);
      } else if (protocol.value === "openai-image") {
        payload.resolution = tuning.resolution || undefined;
        payload.steps = numOrUndef(tuning.steps);
        payload.n = tuning.n ?? undefined;
        payload.guidance_scale = numOrUndef(tuning.guidance_scale);
        payload.seed = numOrUndef(tuning.seed);
        if (tuning.negative_prompt.trim()) payload.negative_prompt = tuning.negative_prompt.trim();
        if (tuning.enhance_prompt === "on") payload.enhance_prompt = true;
        else if (tuning.enhance_prompt === "off") payload.enhance_prompt = false;
      } else {
        const caps = audioCaps.value;
        if (!caps.speech) throw new Error("转写服务的语言与输出格式在上传录音时设置。");
        // 个人音色按名称由服务端核对克隆能力及训练模型，不能用内置说话人列表过滤。
        if (!canUseVoiceLibrary(caps) && !validSpeaker(caps.voice, tuning.voice)) {
          throw new Error("请使用该模型的说话人音色标识。");
        }
        payload.voice = persistedVoice(caps, tuning.voice);
        if (caps.speed) payload.speed = numOrUndef(tuning.speed);
        if (!caps.builtin || tuning.response_format === "wav") {
          payload.response_format = tuning.response_format || undefined;
        }
        if (caps.steps) payload.steps = numOrUndef(tuning.steps);
        if (caps.seed) payload.seed = numOrUndef(tuning.seed);
      }
      submitted = true;
      const updated = await apiFetch<RecipeDeploymentOut>(
        `/api/recipes/deployments/${encodeURIComponent(dep.id)}/tuning`,
        { method: "PATCH", body: payload }
      );
      ui.notify(
        "success",
        "运行参数热调已秒生效",
        hostIsSsh.value ? "自有主机无缝生效，原接口地址与密钥不变" : "承载节点进程零中断，原接口地址与密钥不变"
      );
      emit("updated", updated);
      emit("update:open", false);
    } else {
      const params: Record<string, unknown> = {};
      if (dep.quant_param_key && reconfigQuant.value) params[dep.quant_param_key] = reconfigQuant.value;
      if (dep.context_param_key && reconfigCtx.value) params[dep.context_param_key] = reconfigCtx.value;
      submitted = true;
      const res = await apiFetch<ReconfigureRes>(
        `/api/recipes/deployments/${encodeURIComponent(dep.id)}/reconfigure`,
        { method: "POST", body: { params, force_override: forceOverrideReconfig.value } }
      );
      ui.notify(
        "success",
        maskDeploymentText(res.message, ui.privacyMask, props.hostNode, dep) || "原位重建已下发",
        res.preserved_api_key
          ? "已保留原接口地址与密钥。"
          : "密钥已变更，请到「在线模型」复制当前密钥并更新客户端。"
      );
      emit("updated", res.deployment);
      emit("update:open", false);
    }
  } catch (err) {
    errorText.value = err instanceof Error ? err.message : "提交调优配置失败";
    // 远端可能已经停止旧进程。保留弹窗错误，同时让列表确认实际状态。
    if (submitted) emit("submission-failed", dep.id);
  } finally {
    saving.value = false;
  }
}

const hostIsSsh = computed(() => isSshNode(props.hostNode));

const modalTitle = computed(() => {
  if (protocol.value === "openai-video") return "视频生成 · 参数热调";
  if (protocol.value === "openai-image") return "图像生成 · 参数热调";
  if (protocol.value === "openai-audio") return "语音与音乐 · 参数热调";
  return "参数热调与保密钥原位重建";
});

const engineBadgeLabel = computed(() => {
  const raw = (props.deployment?.engine_type || protocol.value || "").toLowerCase();
  if (raw.includes("vllm")) return "高速对话推理引擎";
  if (raw.includes("llama") || raw.includes("gguf")) return "量化推理引擎";
  if (raw.includes("video")) return "视频扩散引擎";
  if (raw.includes("image") || raw.includes("comfy")) return "图像扩散引擎";
  if (raw.includes("audio") || raw.includes("tts") || raw.includes("music")) return "语音与音乐引擎";
  return "对话推理引擎";
});
</script>

<template>
  <ModalDialog
    :open="open"
    :title="modalTitle"
    :subtitle="deployment ? `${deployment.model_name} · ${formatDeploymentNode(deployment, hostNode, ui.privacyMask)}` : ''"
    size="lg"
    width-class="max-w-2xl [overflow-wrap:anywhere]"
    :busy="saving"
    @update:open="emit('update:open', $event)"
  >
    <template #icon>
      <span class="hidden h-8 w-8 place-items-center rounded-lg bg-nexus-accent-soft text-nexus-accent sm:grid">
        <SlidersHorizontal class="h-4 w-4" aria-hidden="true" />
      </span>
    </template>
    <template #badge>
      <StatusBadge v-if="deployment" tone="info" :label="engineBadgeLabel" size="xs" />
    </template>

    <div class="min-w-0 space-y-4 text-xs">
      <div
        v-if="hasReconfigureTab"
        role="group"
        aria-label="调优方式"
        class="grid grid-cols-2 gap-1.5 rounded-xl border border-nexus-border bg-nexus-elevated p-1"
      >
        <button
          type="button"
          class="tuning-tab"
          :aria-pressed="activeTab === 'hot'"
          @click="activeTab = 'hot'"
        >
          <Zap class="h-3.5 w-3.5 shrink-0" />
          <span>参数热调</span>
          <span class="hidden text-[11px] sm:inline">（免重启 · 秒生效）</span>
        </button>
        <button
          type="button"
          class="tuning-tab"
          :aria-pressed="activeTab === 'reconfigure'"
          @click="activeTab = 'reconfigure'"
        >
          <KeyRound class="h-3.5 w-3.5 shrink-0" />
          <span>精度与上下文</span>
          <span class="hidden text-[11px] sm:inline">（保密钥重载）</span>
        </button>
      </div>

      <div v-if="activeTab === 'hot'" class="space-y-3.5">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <div class="min-w-0 flex-1">
            <h4 class="font-semibold text-nexus-text">{{ protocol === 'openai-audio' && !audioCaps.speech ? "转写设置" : "快捷预设" }}</h4>
            <p v-if="protocol !== 'openai-audio' || audioCaps.speech" class="mt-0.5 text-[11px] text-nexus-muted">
              保存后立即生效，无需重启{{ hostIsSsh ? "自有主机上的服务" : "推理服务" }}。
            </p>
          </div>
          <button
            type="button"
            class="nexus-btn-secondary shrink-0"
            @click="resetNeutral"
          >
            <RotateCcw class="h-3 w-3" />恢复默认
          </button>
        </div>

        <template v-if="protocol === 'openai-chat'">
          <div class="grid grid-cols-2 gap-2 sm:grid-cols-4">
            <button
              v-for="p in CHAT_PRESETS"
              :key="p.k"
              type="button"
              class="tuning-choice tuning-tile"
              :aria-pressed="tuning.preset === p.k"
              @click="applyChatPreset(p.k)"
            >
              <div class="font-semibold">{{ p.t }}</div>
              <div class="mt-0.5 text-[11px] text-nexus-muted">{{ p.s }}</div>
            </button>
          </div>
          <div class="grid grid-cols-1 items-end gap-3 sm:grid-cols-2">
            <label class="space-y-1">
              <span class="tuning-label">采样温度（0 ~ 2，留空用默认值）</span>
              <input
                v-model="tuning.temperature"
                type="number"
                step="0.05"
                min="0"
                max="2"
                placeholder="例如 0.7"
                class="nexus-input font-mono"
              />
            </label>
            <div class="space-y-1">
              <span class="tuning-label">深度思考开关</span>
              <div class="grid grid-cols-3 gap-1.5">
                <button
                  v-for="m in THINKING_MODES"
                  :key="m.v"
                  type="button"
                  class="tuning-choice"
                  :aria-pressed="tuning.thinking_mode === m.v"
                  @click="tuning.thinking_mode = m.v"
                >
                  {{ m.l }}
                </button>
              </div>
            </div>
          </div>
          <div class="grid grid-cols-1 items-end gap-3 sm:grid-cols-2">
            <label class="space-y-1">
              <span class="tuning-label">思考强度档位（无需重启秒生效）</span>
              <select
                v-model="tuning.reasoning_effort"
                :disabled="tuning.thinking_mode === 'off'"
                class="nexus-input"
              >
                <option v-for="item in REASONING_EFFORTS" :key="item.v || 'auto'" :value="item.v">
                  {{ item.l }}
                </option>
              </select>
            </label>
            <label class="space-y-1">
              <span class="tuning-label">思考词元预算（留空跟随 / -1 不限 / 0 关闭）</span>
              <input
                v-model="tuning.reasoning_budget"
                type="number"
                step="1"
                min="-1"
                max="131072"
                :disabled="tuning.thinking_mode === 'off'"
                :placeholder="tuning.thinking_mode === 'off' ? '已关闭思考（0 词元秒回）' : '例如 256 或 -1'"
                class="nexus-input font-mono"
              />
            </label>
          </div>
        </template>

        <MediaTuningFields
          v-else
          :protocol="protocol"
          :audio-caps="audioCaps"
          :is-mini-max-h3="isMiniMaxH3"
          :model-value="tuning"
          @update:model-value="Object.assign(tuning, $event)"
          @apply-preset="applyMediaPreset"
        />

        <label
          v-if="protocol !== 'openai-audio' || audioCaps.speech"
          class="flex cursor-pointer items-center justify-between gap-3 rounded-xl border px-3.5 py-2.5"
          :class="tuning.override_client ? 'border-amber-500/40 bg-amber-500/10' : 'border-nexus-border bg-nexus-elevated/50'"
        >
          <div>
            <div class="font-medium text-nexus-text">强制覆盖外部客户端传入参数</div>
            <div class="text-[11px] text-nexus-muted">{{ tuning.override_client ? "已开启，客户端传入的同名参数将被覆盖。" : "建议保持关闭，仅补充客户端未指定的参数。" }}</div>
          </div>
          <input v-model="tuning.override_client" type="checkbox" class="h-4 w-4 shrink-0" />
        </label>

        <div
          v-if="protocol !== 'openai-audio' || (audioCaps.speech && (audioCaps.steps || audioCaps.seed))"
          class="rounded-xl border border-nexus-border bg-nexus-elevated"
        >
          <button
            type="button"
            class="flex min-h-11 w-full items-center justify-between gap-2 px-3.5 py-2 text-left font-medium text-nexus-secondary hover:text-nexus-accent"
            :aria-expanded="advancedOpen"
            @click="advancedOpen = !advancedOpen"
          >
            <span>高级采样与随机种子（留空跟随默认）</span>
            <ChevronUp v-if="advancedOpen" class="h-4 w-4" />
            <ChevronDown v-else class="h-4 w-4" />
          </button>
          <div v-if="advancedOpen" class="grid grid-cols-1 items-end gap-2.5 border-t border-nexus-border bg-nexus-surface p-3 sm:grid-cols-3">
            <template v-if="protocol === 'openai-chat'">
              <label class="space-y-1">
                <span class="tuning-label">核采样概率（0 ~ 1）</span>
                <input v-model="tuning.top_p" type="number" step="0.05" min="0" max="1" placeholder="例如 0.95" class="nexus-input font-mono" />
              </label>
              <label class="space-y-1">
                <span class="tuning-label">存在/重复惩罚（-2 ~ 2）</span>
                <input v-model="tuning.presence_penalty" type="number" step="0.1" min="-2" max="2" placeholder="防复读如 0.4" class="nexus-input font-mono" />
              </label>
              <label class="space-y-1">
                <span class="tuning-label">最大输出词元数</span>
                <input v-model="tuning.max_tokens" type="number" min="1" placeholder="留空不限" class="nexus-input font-mono" />
              </label>
            </template>
            <template v-else>
              <label v-if="protocol !== 'openai-audio'" class="space-y-1 sm:col-span-2">
                <span class="tuning-label">引导系数（蒸馏模型自动跳过）</span>
                <input v-model="tuning.guidance_scale" type="number" step="0.5" min="0" max="30" class="nexus-input font-mono" />
              </label>
              <label v-if="protocol === 'openai-audio' && audioCaps.steps" class="space-y-1">
                <span class="tuning-label">推理步数（1 ~ 200）</span>
                <input v-model="tuning.steps" type="number" min="1" max="200" class="nexus-input font-mono" />
              </label>
              <label v-if="protocol !== 'openai-audio' || audioCaps.seed" class="space-y-1">
                <span class="tuning-label">固定随机种子</span>
                <input v-model="tuning.seed" type="number" min="0" class="nexus-input font-mono" />
              </label>
            </template>
          </div>
        </div>
      </div>

      <!-- 页签二：保密钥原地重配（含动态显存红绿灯 + 4K/8K~1M 上下文 + 后端真实量化档位） -->
      <div v-else class="space-y-4">
        <div class="rounded-xl border border-amber-500/30 bg-amber-500/10 p-3 leading-relaxed text-amber-800 dark:text-amber-200">
          {{
            hostIsSsh
              ? "保存后会重载自有主机上的推理进程，服务可能短暂中断。"
              : "保存后会重启节点上的推理进程，服务可能短暂中断。"
          }}<strong>仅调整精度与上下文会保留密钥。模型标识改变时，按新模型的密钥设置接入。</strong>
        </div>

        <p v-if="loading" role="status" class="text-nexus-muted">正在核算显存…</p>
        <div v-else-if="estimateError || !reconfigVramCheck" role="alert" class="flex flex-wrap items-center gap-2 text-amber-700 dark:text-amber-300">
          {{ maskDeploymentText(estimateError, ui.privacyMask, hostNode, deployment) || "未获取到该节点的显存容量" }}
          <button type="button" class="nexus-btn-secondary" @click="retry">重试</button>
        </div>
        <div
          v-if="reconfigVramCheck"
          class="space-y-2 rounded-xl border px-3.5 py-2.5"
          :class="
            reconfigVramCheck.level === 'blocked'
              ? 'border-rose-500/40 bg-rose-500/10 text-rose-700 dark:text-rose-300'
              : reconfigVramCheck.level === 'tight'
              ? 'border-amber-500/35 bg-amber-500/10 text-amber-700 dark:text-amber-300'
              : 'border-emerald-500/35 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300'
          "
        >
          <div class="flex items-center gap-2">
            <ShieldCheck v-if="reconfigVramCheck.level === 'safe'" class="h-4 w-4 shrink-0" />
            <AlertTriangle v-else class="h-4 w-4 shrink-0" />
            <span>{{ reconfigVramCheck.text }}</span>
          </div>
          <div class="space-y-1">
            <div class="relative h-2 w-full overflow-hidden rounded-full bg-slate-900/15 dark:bg-slate-950/60">
              <div
                class="h-full rounded-full transition-all duration-300"
                :class="
                  reconfigVramCheck.level === 'blocked'
                    ? 'bg-rose-500'
                    : reconfigVramCheck.level === 'tight'
                    ? 'bg-amber-400'
                    : 'bg-emerald-500'
                "
                :style="{ width: `${Math.min(100, Math.max(4, reconfigVramCheck.percent))}%` }"
              />
              <span class="pointer-events-none absolute inset-y-0 w-[2px] bg-rose-500" style="left: 92%" title="92% 安全红线" />
            </div>
            <div class="flex flex-wrap items-center justify-between gap-x-2 font-mono text-[11px]">
              <span>重配预计占 {{ reconfigVramCheck.percent.toFixed(1) }}%（{{ reconfigVramCheck.required.toFixed(2) }} / {{ reconfigVramCheck.total.toFixed(2) }} GB）</span>
              <span>92% 安全红线</span>
            </div>
          </div>
          <div
            v-if="reconfigDiskCheck?.exceeds"
            role="alert"
            class="flex items-start gap-2 rounded-lg border border-rose-500/35 bg-rose-500/10 px-2.5 py-2 text-[11px] text-rose-700 dark:text-rose-300"
          >
            <AlertTriangle class="mt-0.5 h-3.5 w-3.5 shrink-0" />
            <span>{{ reconfigDiskCheck.message }}</span>
          </div>
          <label
            v-if="reconfigNeedsOverride"
            class="flex cursor-pointer items-center gap-2 pt-0.5 text-[11px] font-medium"
          >
            <input v-model="forceOverrideReconfig" type="checkbox" class="h-4 w-4 shrink-0 accent-rose-600" />
            <span>{{
              reconfigVramExceeded && reconfigDiskExceeded
                ? "我已知晓可能触发显存溢出或磁盘空间不足，强制覆盖安全上限继续重载"
                : reconfigDiskExceeded
                ? "我已知晓磁盘空间可能不足，强制覆盖磁盘安全上限继续重载"
                : "我已知晓可能触发显存溢出，强制覆盖显存安全红线继续重载"
            }}</span>
          </label>
        </div>

        <div
          v-if="hardwareBlocked"
          role="alert"
          class="flex items-start gap-2 rounded-xl border border-rose-500/40 bg-rose-500/10 px-3.5 py-2.5 text-rose-700 dark:text-rose-300"
        >
          <AlertTriangle class="mt-0.5 h-4 w-4 shrink-0" />
          <span>
            当前显卡与精度不兼容，无法强制覆盖，请切换其他精度档位。
          </span>
        </div>

        <div v-if="deployment?.quant_param_key && realQuantOptions.length > 0" class="space-y-1.5">
          <span class="tuning-label">模型精度与量化档位</span>
          <div class="grid grid-cols-1 gap-2 sm:grid-cols-2">
            <button
              v-for="q in realQuantOptions"
              :key="q"
              type="button"
              class="tuning-choice tuning-tile"
              :aria-pressed="reconfigQuant === q"
              @click="reconfigQuant = q"
            >
              <div class="flex flex-wrap items-center justify-between gap-x-1 font-mono font-semibold">
                <span>{{ q }}</span>
                <span v-if="q === origQuant" class="text-[10px] font-normal text-emerald-700 dark:text-emerald-300">当前生效</span>
              </div>
              <div class="mt-0.5 text-[11px] text-nexus-muted">{{ formatQuantLabel(q) }}</div>
            </button>
          </div>
        </div>

        <div v-if="deployment?.context_param_key" class="space-y-1.5">
          <span class="tuning-label">最大上下文长度</span>
          <div class="grid grid-cols-2 gap-2 sm:grid-cols-5">
            <button
              v-for="opt in CONTEXT_PRESETS"
              :key="opt.value"
              type="button"
              class="tuning-choice tuning-tile"
              :aria-pressed="matchesContextPreset(reconfigCtx, opt)"
              @click="reconfigCtx = opt.value"
            >
              <div class="flex flex-wrap items-center justify-between gap-x-1 font-mono font-semibold">
                <span>{{ opt.label }}</span>
                <span v-if="matchesContextPreset(origCtx, opt)" class="h-1.5 w-1.5 rounded-full bg-emerald-500" title="当前生效" />
              </div>
              <div class="text-[10px] text-nexus-muted">{{ opt.desc }}</div>
            </button>
          </div>
        </div>
      </div>

      <div v-if="errorText" role="alert" class="space-y-2 rounded-xl border border-rose-500/35 bg-rose-500/10 p-3 text-rose-700 dark:text-rose-300">
        <div>{{ maskDeploymentText(errorText, ui.privacyMask, hostNode, deployment) }}</div>
        <label
          v-if="errorAllowsForceOverride && !reconfigNeedsOverride"
          class="flex cursor-pointer items-center gap-2 text-[11px] font-medium"
        >
          <input v-model="forceOverrideReconfig" type="checkbox" class="h-4 w-4 shrink-0 accent-rose-600" />
          <span>我已核对目标节点剩余显存与磁盘空间，强制覆盖安全红线重试</span>
        </label>
      </div>
    </div>

    <template #footer>
      <button type="button" :disabled="saving" class="nexus-btn-secondary shrink-0" @click="emit('update:open', false)">
        取消
      </button>
      <button
        type="button"
        :disabled="saving || reconfigBlocked || (activeTab === 'reconfigure' && !reconfigDirty) || (protocol === 'openai-audio' && !audioCaps.speech)"
        class="nexus-btn-primary min-w-0 flex-1 sm:flex-none disabled:shadow-none"
        @click="void handleSave()"
      >
        {{
          saving
            ? "正在生效..."
            : activeTab === "hot"
            ? "保存并立即热生效（零中断）"
            : hardwareBlocked
            ? "当前显卡不支持此精度，请切换精度"
            : !reconfigVramCheck
            ? (loading ? "正在核算显存…" : "等待显存估算")
            : reconfigBlocked && reconfigVramExceeded && reconfigDiskExceeded
            ? "显存与磁盘均超上限（请降档或勾选覆盖）"
            : reconfigBlocked && reconfigDiskExceeded && !reconfigVramExceeded
            ? "磁盘超上限（请降档、清盘或勾选覆盖）"
            : reconfigBlocked
            ? "显存超红线（请降档或勾选覆盖）"
            : reconfigDirty
            ? "保密钥原地重载"
            : "请先修改精度或上下文"
        }}
      </button>
    </template>
  </ModalDialog>
</template>

<style scoped src="./tuningFields.css"></style>
