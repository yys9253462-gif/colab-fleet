<script setup lang="ts">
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
import ModalDialog from "@/shared/components/ModalDialog.vue";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import MediaTuningFields from "./MediaTuningFields.vue";
import { audioCapabilities, deploymentAudioProtocol, validSpeaker } from "../playground/audioCapabilities";
import {
  CONTEXT_PRESETS,
  estimateDynamicVramGb,
  QWEN4_NATIVE_KV,
  supportsQwen4NativeKvGpu,
  formatQuantLabel,
  matchesContextPreset
} from "../recipes/vramEstimate";
import { isSshNode } from "../recipes/nodeSource";

type RecipeDeploymentOut = components["schemas"]["RecipeDeploymentOut"];
type RuntimeTuningConfig = components["schemas"]["RuntimeTuningConfig"];
type ReconfigureRes = components["schemas"]["DeploymentReconfigureResponse"];
type PoolNodeOut = components["schemas"]["PoolNodeOut"];
type RecipeOut = components["schemas"]["RecipeOut"];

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

const EMPTY_TUNING = {
  preset: "",
  override_client: false,
  temperature: "",
  thinking_mode: "auto",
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
  voice: "",
  speed: "",
  response_format: ""
};

const props = defineProps<{
  open: boolean;
  deployment: RecipeDeploymentOut | null;
  hostNode?: PoolNodeOut | null;
  recipe?: RecipeOut | null;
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

const reconfigQuant = ref("");
const reconfigCtx = ref<number | null>(null);
const origQuant = ref("");
const origCtx = ref<number | null>(null);
const nativeKv = computed(() => reconfigQuant.value === QWEN4_NATIVE_KV);
const hardwareMismatch = computed(() => nativeKv.value && !!props.hostNode && !supportsQwen4NativeKvGpu(props.hostNode.gpu_type));

// 重配动态显存红绿灯预检
const reconfigEstimatedVramGb = computed<number | null>(() => {
  if (!props.deployment || !hasReconfigureTab.value) return null;
  const baseRecipe = props.recipe ?? {
    estimated_vram_gb: nativeKv.value ? 72 : Math.max(8, (props.hostNode?.vram_total_gb || 24) * 0.55),
    default_quant: origQuant.value || "bf16",
    params_b: 14
  };
  return estimateDynamicVramGb(
    baseRecipe,
    reconfigQuant.value || baseRecipe.default_quant,
    reconfigCtx.value ?? origCtx.value ?? 16384,
    origCtx.value ?? 16384
  );
});

const reconfigVramPercent = computed(() => {
  const req = reconfigEstimatedVramGb.value;
  const total = props.hostNode?.vram_total_gb || 0;
  if (req === null || total <= 0) return null;
  return Math.round((req / total) * 100);
});

const reconfigVramCheck = computed(() => {
  if (hardwareMismatch.value) return { level: "blocked" as const, text: "当前显卡不支持 G4 专属 NVFP4 缓存，请切回 BF16。" };
  const req = reconfigEstimatedVramGb.value;
  const total = props.hostNode?.vram_total_gb || 0;
  if (req === null || total <= 0) return null;
  const ratio = req / total;
  if (ratio > 0.92) {
    return {
      level: "blocked" as const,
      text: `显存超安全红线：重配后预计需 ${req} GB，当前卡 ${total.toFixed(1)} GB（安全线 ${(total * 0.92).toFixed(1)} GB）`
    };
  }
  if (ratio > 0.78) {
    return {
      level: "tight" as const,
      text: `显存紧凑可用：重配后预计需 ${req} GB / 共 ${total.toFixed(1)} GB（余 ${(total - req).toFixed(1)} GB）`
    };
  }
  return {
    level: "safe" as const,
    text: `显存绿灯通过：重配后预计需 ${req} GB / 共 ${total.toFixed(1)} GB（余 ${(total - req).toFixed(1)} GB）`
  };
});

const reconfigBlocked = computed(
  () => activeTab.value === "reconfigure" && (hardwareMismatch.value || (reconfigVramCheck.value?.level === "blocked" && !forceOverrideReconfig.value))
);

function resetFromDeployment(dep: RecipeDeploymentOut): void {
  const rt = dep.runtime_tuning || {};
  tuning.preset = rt.preset || "";
  tuning.override_client = Boolean(rt.override_client);
  tuning.temperature = rt.temperature != null ? String(rt.temperature) : "";
  tuning.thinking_mode = protocol.value === "openai-chat" ? rt.thinking_mode || "auto" : "auto";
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
  const caps = audioCaps.value;
  tuning.voice = caps.voice !== "none" && validSpeaker(caps.voice, rt.voice || "") ? rt.voice || "" : "";
  tuning.speed = caps.speed && rt.speed != null ? String(rt.speed) : "";
  tuning.response_format = !caps.builtin || rt.response_format === "wav" ? rt.response_format || "" : "";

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
  Object.assign(tuning, EMPTY_TUNING);
}

function applyChatPreset(key: "coding" | "balanced" | "creative" | "fast_no_think"): void {
  tuning.preset = key;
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
      } else {
        const caps = audioCaps.value;
        if (!caps.speech) throw new Error("转写服务的语言与输出格式在上传录音时设置。");
        if (!validSpeaker(caps.voice, tuning.voice)) throw new Error("请使用该模型的说话人音色标识。");
        if (caps.voice !== "none") payload.voice = tuning.voice.trim() || undefined;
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
        res.message || "保密钥原位重建已下发",
        res.preserved_api_key ? "原专属网关密钥与地址已完整保留" : undefined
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
    :subtitle="deployment ? `${deployment.model_name} · ${deployment.node_name}` : ''"
    size="lg"
    :busy="saving"
    @update:open="emit('update:open', $event)"
  >
    <template #icon><SlidersHorizontal class="h-4 w-4 text-sky-500" /></template>
    <template #badge>
      <StatusBadge v-if="deployment" tone="info" :label="engineBadgeLabel" size="xs" />
    </template>

    <div class="space-y-4 text-xs">
      <div
        v-if="hasReconfigureTab"
        class="grid grid-cols-2 gap-1.5 rounded-xl border border-nexus-border bg-nexus-elevated p-1"
      >
        <button
          type="button"
          class="inline-flex min-h-[38px] items-center justify-center gap-1.5 rounded-lg px-2 py-2 font-medium transition sm:min-h-0"
          :class="activeTab === 'hot' ? 'bg-nexus-surface text-emerald-600 shadow-sm dark:text-emerald-400' : 'text-nexus-muted'"
          @click="activeTab = 'hot'"
        >
          <Zap class="h-3.5 w-3.5 shrink-0" />
          <span>参数热调</span>
          <span class="hidden sm:inline">（免重启 · 秒生效）</span>
        </button>
        <button
          type="button"
          class="inline-flex min-h-[38px] items-center justify-center gap-1.5 rounded-lg px-2 py-2 font-medium transition sm:min-h-0"
          :class="activeTab === 'reconfigure' ? 'bg-nexus-surface text-sky-600 shadow-sm dark:text-sky-400' : 'text-nexus-muted'"
          @click="activeTab = 'reconfigure'"
        >
          <KeyRound class="h-3.5 w-3.5 shrink-0" />
          <span>精度与上下文</span>
          <span class="hidden sm:inline">（保密钥重载）</span>
        </button>
      </div>

      <div v-if="activeTab === 'hot'" class="space-y-3.5">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <span class="text-nexus-muted">
            {{ hostIsSsh ? "保存后立即由网关注入请求，自有主机推理服务无缝生效。" : "保存后立即由网关注入请求，承载节点进程零中断。" }}
          </span>
          <button
            type="button"
            class="inline-flex min-h-[34px] items-center gap-1 rounded-lg border border-nexus-border bg-nexus-elevated px-2.5 py-1 text-[11px] text-nexus-muted hover:text-nexus-text sm:min-h-0"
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
              class="rounded-xl border p-2.5 text-left transition"
              :class="tuning.preset === p.k ? 'border-sky-500 bg-sky-500/10' : 'border-nexus-border bg-nexus-elevated'"
              @click="applyChatPreset(p.k)"
            >
              <div class="font-semibold text-nexus-text">{{ p.t }}</div>
              <div class="mt-0.5 text-[10px] text-nexus-muted">{{ p.s }}</div>
            </button>
          </div>
          <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <label class="space-y-1">
              <span class="text-nexus-muted">采样温度（0 ~ 2，留空跟随模型默认）</span>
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
              <span class="block text-nexus-muted">深度思考开关</span>
              <div class="grid grid-cols-1 gap-1.5 sm:grid-cols-3">
                <button
                  v-for="m in THINKING_MODES"
                  :key="m.v"
                  type="button"
                  class="min-h-[38px] rounded-xl border py-2 font-medium transition sm:min-h-0"
                  :class="tuning.thinking_mode === m.v ? 'border-sky-500 bg-sky-500/15 text-sky-600 dark:text-sky-400' : 'border-nexus-border bg-nexus-elevated text-nexus-muted'"
                  @click="tuning.thinking_mode = m.v"
                >
                  {{ m.l }}
                </button>
              </div>
            </div>
          </div>
        </template>

        <MediaTuningFields
          v-else
          :protocol="protocol"
          :audio-caps="audioCaps"
          :is-mini-max-h3="isMiniMaxH3"
          :model-value="tuning"
          @apply-preset="applyMediaPreset"
        />

        <label
          v-if="protocol !== 'openai-audio' || audioCaps.speech"
          class="flex cursor-pointer items-center justify-between rounded-xl border border-nexus-border bg-nexus-elevated px-3.5 py-2.5"
        >
          <div>
            <div class="font-medium text-nexus-text">强制覆盖外部客户端传入参数</div>
            <div class="text-[11px] text-nexus-muted">关闭时仅在客户端未显式传值时由本页兜底生效（推荐）</div>
          </div>
          <input v-model="tuning.override_client" type="checkbox" class="h-4 w-4 accent-sky-600" />
        </label>

        <div
          v-if="protocol !== 'openai-audio' || (audioCaps.speech && (audioCaps.steps || audioCaps.seed))"
          class="rounded-xl border border-nexus-border bg-nexus-elevated"
        >
          <button
            type="button"
            class="flex w-full items-center justify-between px-3.5 py-2 text-nexus-muted hover:text-nexus-text"
            @click="advancedOpen = !advancedOpen"
          >
            <span>高级采样与随机种子（留空跟随默认）</span>
            <ChevronUp v-if="advancedOpen" class="h-4 w-4" />
            <ChevronDown v-else class="h-4 w-4" />
          </button>
          <div v-if="advancedOpen" class="grid grid-cols-1 gap-2.5 border-t border-nexus-border p-3 sm:grid-cols-3">
            <template v-if="protocol === 'openai-chat'">
              <label class="space-y-1">
                <span class="text-nexus-muted">核采样概率（0 ~ 1）</span>
                <input v-model="tuning.top_p" type="number" step="0.05" min="0" max="1" placeholder="例如 0.95" class="nexus-input font-mono" />
              </label>
              <label class="space-y-1">
                <span class="text-nexus-muted">存在/重复惩罚（-2 ~ 2）</span>
                <input v-model="tuning.presence_penalty" type="number" step="0.1" min="-2" max="2" placeholder="防复读如 0.4" class="nexus-input font-mono" />
              </label>
              <label class="space-y-1">
                <span class="text-nexus-muted">最大输出词元数</span>
                <input v-model="tuning.max_tokens" type="number" min="1" placeholder="留空不限" class="nexus-input font-mono" />
              </label>
            </template>
            <template v-else>
              <label v-if="protocol !== 'openai-audio'" class="space-y-1 sm:col-span-2">
                <span class="text-nexus-muted">引导系数（蒸馏模型自动跳过）</span>
                <input v-model="tuning.guidance_scale" type="number" step="0.5" min="0" max="30" class="nexus-input font-mono" />
              </label>
              <label v-if="protocol === 'openai-audio' && audioCaps.steps" class="space-y-1">
                <span class="text-nexus-muted">推理步数（1 ~ 200）</span>
                <input v-model="tuning.steps" type="number" min="1" max="200" class="nexus-input font-mono" />
              </label>
              <label v-if="protocol !== 'openai-audio' || audioCaps.seed" class="space-y-1">
                <span class="text-nexus-muted">固定随机种子</span>
                <input v-model="tuning.seed" type="number" min="0" class="nexus-input font-mono" />
              </label>
            </template>
          </div>
        </div>
      </div>

      <!-- 页签二：保密钥原地重配（含动态显存红绿灯 + 4K/8K~1M 上下文 + 后端真实量化档位） -->
      <div v-else class="space-y-4">
        <div class="rounded-xl border border-sky-500/30 bg-sky-500/10 p-3 text-sky-800 dark:text-sky-200">
          {{
            hostIsSsh
              ? "调整下方精度或上下文后将在自有主机无缝重载推理进程，但"
              : "调整下方精度或上下文后将原地重启承载节点推理进程，但"
          }}<strong>原有接口地址与专属密钥 100% 保留</strong>，外部软件零需改动！
        </div>

        <!-- 重配显存红绿灯预检条 -->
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
          <div v-if="reconfigVramPercent !== null && hostNode" class="space-y-1">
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
                :style="{ width: `${Math.min(100, Math.max(4, reconfigVramPercent))}%` }"
              />
              <span class="pointer-events-none absolute inset-y-0 w-[2px] bg-rose-500" style="left: 92%" title="92% 安全红线" />
            </div>
            <div class="flex items-center justify-between font-mono text-[10px] opacity-85">
              <span>重配预计占 {{ reconfigVramPercent }}%（{{ reconfigEstimatedVramGb }} / {{ hostNode.vram_total_gb.toFixed(1) }} GB）</span>
              <span>92% 安全红线</span>
            </div>
          </div>
          <label
            v-if="reconfigVramCheck.level === 'blocked' && !hardwareMismatch"
            class="flex cursor-pointer items-center gap-2 pt-0.5 text-[11px] font-medium"
          >
            <input v-model="forceOverrideReconfig" type="checkbox" class="h-4 w-4 accent-rose-600" />
            <span>我已知晓可能爆显存（显存溢出），强制覆盖安全红线继续重载</span>
          </label>
        </div>

        <div v-if="deployment?.quant_param_key && realQuantOptions.length > 0" class="space-y-1.5">
          <span class="block font-medium text-nexus-text">模型精度 / 量化档位（严格按当前仓库支持档位）</span>
          <div class="grid grid-cols-1 gap-2 sm:grid-cols-2">
            <button
              v-for="q in realQuantOptions"
              :key="q"
              type="button"
              class="rounded-xl border px-3 py-2 text-left transition"
              :class="reconfigQuant === q ? 'border-sky-500 bg-sky-500/12 text-sky-600 dark:text-sky-400' : 'border-nexus-border bg-nexus-elevated text-nexus-text'"
              @click="reconfigQuant = q"
            >
              <div class="flex items-center justify-between font-mono font-semibold">
                <span>{{ q }}</span>
                <span v-if="q === origQuant" class="text-[10px] font-normal text-emerald-500">当前生效</span>
              </div>
              <div class="mt-0.5 truncate text-[10px] text-nexus-muted">{{ formatQuantLabel(q) }}</div>
            </button>
          </div>
        </div>

        <div v-if="deployment?.context_param_key" class="space-y-1.5">
          <span class="block font-medium text-nexus-text">最大上下文长度（支持 4K / 8K ~ 1M 十档）</span>
          <div class="grid grid-cols-2 gap-2 sm:grid-cols-4">
            <button
              v-for="opt in CONTEXT_PRESETS"
              :key="opt.value"
              type="button"
              class="rounded-xl border px-2.5 py-2 text-left transition"
              :class="
                matchesContextPreset(reconfigCtx, opt)
                  ? 'border-sky-500 bg-sky-500/12 text-sky-600 dark:text-sky-400'
                  : 'border-nexus-border bg-nexus-elevated text-nexus-text'
              "
              @click="reconfigCtx = opt.value"
            >
              <div class="flex items-center justify-between font-mono font-semibold">
                <span>{{ opt.label }}</span>
                <span v-if="matchesContextPreset(origCtx, opt)" class="h-1.5 w-1.5 rounded-full bg-emerald-500" title="当前生效" />
              </div>
              <div class="text-[10px] text-nexus-muted">{{ opt.desc }}</div>
            </button>
          </div>
        </div>
      </div>

      <div v-if="errorText" class="rounded-xl border border-rose-500/35 bg-rose-500/10 p-3 text-rose-700 dark:text-rose-300">
        {{ errorText }}
      </div>
    </div>

    <template #footer>
      <button type="button" :disabled="saving" class="nexus-btn-secondary" @click="emit('update:open', false)">
        取消
      </button>
      <button
        type="button"
        :disabled="saving || reconfigBlocked || (activeTab === 'reconfigure' && !reconfigDirty) || (protocol === 'openai-audio' && !audioCaps.speech)"
        class="rounded-xl px-4 py-2 text-xs font-semibold text-white shadow-sm transition disabled:cursor-not-allowed disabled:opacity-45"
        :class="activeTab === 'hot' ? 'bg-emerald-600 hover:bg-emerald-500' : 'nexus-btn-primary'"
        @click="void handleSave()"
      >
        {{
          saving
            ? "正在生效..."
            : activeTab === "hot"
            ? "保存并立即热生效（零中断）"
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
