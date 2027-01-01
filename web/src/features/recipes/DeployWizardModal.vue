<script setup lang="ts">
import { nodeBudget } from "./vramEstimate";
// 模型一键部署向导弹窗（空闲够显存卡精准锁定、大卡同卡混部 vs 替换旧模型双选、可视化分段显存进度条与 10 档上下文选择）
import { computed, reactive, ref, watch } from "vue";
import { useRouter } from "vue-router";
import { isDiscoveredCloud } from "@/features/accounts/remoteNode";
import {
  AlertTriangle,
  ArrowRight,
  CheckCircle2,
  ChevronDown,
  ChevronUp,
  HardDrive,
  Layers,
  RefreshCw,
  Rocket,
  Server,
  ShieldCheck,
  SlidersHorizontal,
  Zap
} from "lucide-vue-next";
import { ApiError, apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import { useUiStore } from "@/shared/stores/uiStore";
import { useDraftStore } from "@/shared/stores/draftStore";
import { formatDeploymentNode, formatNodeLabel, maskDeploymentText, maskNodeGuardReason } from "@/shared/utils/format";
import { safeHref } from "@/shared/utils/safeUrl";
import { playgroundModality, toCompatibleDraftModality } from "../playground/audioCapabilities";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import { useVramMatrix, describeEstimate } from "./useVramMatrix";
import DeploySuccessView from "./DeploySuccessView.vue";
import FixedKeySwitch from "../deployments/FixedKeySwitch.vue";
import {
  CONTEXT_PRESETS,
  RAM_SAFE_FRACTION,
  VRAM_SAFE_FRACTION,
  buildDeployMatrixRequest,
  calcMinVramGbForRacer,
  describeAudioAcceleration,
  describeImageAcceleration,
  describeVideoAcceleration,
  describeVllmAcceleration,
  estimateBasaltVramBudget,
  evaluateRamGuard,
  evaluateVramGuard,
  findRecipeQuantParam,
  formatAdvancedOptionLabel,
  formatQuantLabel,
  isAudioRecipe,
  isBasaltMuseGlimmerModel,
  isBasaltRecipe,
  isDiffusersImageRecipe,
  isDiffusersVideoRecipe,
  isStrataRecipe,
  isVllmRecipe,
  lookupBasaltVariantSpec,
  lookupTypicalRamGbForGpu,
  matchesContextPreset,
  parseExplicitVllmMemUtil,
  recipeRamBounds,
  recommendedRacerTiersForVram,
  resolveAuthoritativeNodeVram,
  resolveUncensoredLoRAInfo,
  type RecipeWithBasalt
} from "./vramEstimate";
import {
  CLOUD_DISK_SAFE_LIMIT_GB,
  evaluateDiskBudget,
  formatSshEndpoint,
  isSshNode,
  nodeBillingHint,
  isExclusivelyLocked,
  nodeSourceBadgeClass,
  nodeSourcePrefix,
  nodeSourceShortLabel,
  pickDefaultDeployNode
} from "./nodeSource";

type RecipeOut = RecipeWithBasalt;
type PoolNodeOut = components["schemas"]["PoolNodeOut"];
type RecipeDeploymentOut = components["schemas"]["RecipeDeploymentOut"];
type VRAMNodeCapacity = components["schemas"]["VRAMNodeCapacity"];

interface ExtractedParam {
  key: string;
  label?: string;
  type?: string;
  default?: unknown;
  options?: string[];
}

const props = withDefaults(
  defineProps<{
    open: boolean;
    recipe: RecipeOut | null;
    nodes: PoolNodeOut[];
    nodesUpdatedAt?: number;
    nodesRequestedAt?: number;
    activeDeployments: RecipeDeploymentOut[];
    preferredNodeId?: string;
  }>(),
  { nodesUpdatedAt: 0, nodesRequestedAt: 0, preferredNodeId: "" }
);

const emit = defineEmits<{
  (e: "update:open", value: boolean): void;
  (e: "deployed", dep: RecipeDeploymentOut, replaced: string[]): void;
  (e: "refresh-nodes"): void;
}>();

const router = useRouter();
const ui = useUiStore();
const draftStore = useDraftStore();

const selectedNodeId = ref("");
const mustReselectNode = ref(false);
let hasExplicitTarget = false;
const forceOverride = ref(false);
// 忙碌显卡部署策略：coexist（同卡混部保留旧模型）vs replace（替换停用旧模型腾显存）
const busyStrategy = ref<"coexist" | "replace">("replace");
const confirmReplaceBusy = ref(false);
const confirmLockedNode = ref(false);
const advancedOpen = ref(false);
const deploying = ref(false);
const deployError = ref("");
const deployResult = ref<RecipeDeploymentOut | null>(null);
const deployedHostNode = ref<PoolNodeOut | null>(null);
const formParams = reactive<Record<string, unknown>>({});
const hfTokenInput = ref("");
const saveHfToken = ref(true);
const savedHfTokenInfo = ref<{ hasToken: boolean; masked: string; hasEnv: boolean }>({
  hasToken: false,
  masked: "",
  hasEnv: false
});
const needsHfToken = computed(() => Boolean(props.recipe?.requires_hf_token));
const hasEffectiveHfToken = computed(() =>
  Boolean(hfTokenInput.value.trim() || savedHfTokenInfo.value.hasToken || savedHfTokenInfo.value.hasEnv)
);

// 确认弹窗可能跨过另一个标签页的重签或停服。只跟随同一次部署的列表快照；从活跃列表消失后同步落为已停服终态，避免已就绪绿标与缺失三件套同时并存。
watch(() => props.activeDeployments, (active, previous) => {
  const result = deployResult.value;
  if (!result) return;
  const matches = (dep: RecipeDeploymentOut) => dep.id === result.id && dep.mode === result.mode;
  const latest = active.find(matches);
  if (latest) deployResult.value = latest;
  else if (previous.some(matches)) deployResult.value = { ...result, status: "stopped", gateway_access: undefined };
});

const activeModelByNode = computed(() => {
  const map = new Map<string, string[]>();
  for (const dep of props.activeDeployments) {
    const st = (dep.status || "").toLowerCase();
    if (st !== "stopped" && st !== "failed") {
      const list = map.get(dep.node_id) || [];
      list.push(dep.model_name || dep.recipe_name);
      map.set(dep.node_id, list);
    }
  }
  const summary = new Map<string, string>();
  for (const [nodeId, list] of map.entries()) {
    summary.set(nodeId, list.length > 1 ? `${list.length} 个模型（${list.join(" + ")}）` : list[0]);
  }
  return summary;
});

const extractedParams = computed<ExtractedParam[]>(() => {
  const raw = props.recipe?.extracted_params;
  if (!Array.isArray(raw)) return [];
  return raw
    .filter((item): item is Record<string, unknown> => Boolean(item && typeof item === "object"))
    .map((item) => ({
      key: String(item.key || ""),
      label: typeof item.label === "string" ? item.label : undefined,
      type: typeof item.type === "string" ? item.type : undefined,
      default: item.default,
      options: Array.isArray(item.options) ? item.options.map(String) : undefined
    }))
    .filter((p) => Boolean(p.key));
});

const quantParam = computed(() =>
  typeof findRecipeQuantParam === "function"
    ? findRecipeQuantParam(extractedParams.value, props.recipe)
    : extractedParams.value.find((p) => /quant|strata_variant|basalt_variant/i.test(p.key)) ?? null
);
const contextParam = computed(
  () => extractedParams.value.find((p) => /context|max_model_len|ctx/i.test(p.key)) ?? null
);
const uncensoredLoraInfo = computed(() => resolveUncensoredLoRAInfo(props.recipe));
const uncensoredLoraEnabled = computed({
  get: () => Boolean(uncensoredLoraInfo.value?.available) && String(formParams.uncensored_lora || "off").toLowerCase() === "on",
  set: (checked: boolean) => {
    if (!uncensoredLoraInfo.value?.available) return;
    formParams.uncensored_lora = checked ? "on" : "off";
  }
});
const VLLM_ACCEL_PARAM_KEYS = new Set(["kv_cache_dtype", "spec_mode", "spec_draft_n_max", "flashinfer_autotune", "vision_mode"]);
const STRATA_CONFIG_PARAM_KEYS = new Set(["low_ram_mode", "kv_cache_type", "spec_mode"]);
const BASALT_CONFIG_PARAM_ORDER = [
  "basalt_variant",
  "basalt_drafter",
  "basalt_ple_io",
  "kv_cache_type",
  "parallel_slots"
] as const;
const BASALT_CONFIG_PARAM_KEYS = new Set<string>(BASALT_CONFIG_PARAM_ORDER);
const BASALT_PARAM_DEFAULTS: Readonly<Record<(typeof BASALT_CONFIG_PARAM_ORDER)[number], ExtractedParam>> = {
  basalt_variant: {
    key: "basalt_variant",
    label: "Basalt 权重变体（内置 PLE + 视觉 + DFlash2）",
    type: "select",
    default: "NVFP4",
    options: ["NVFP4", "MXFP8"]
  },
  basalt_drafter: {
    key: "basalt_drafter",
    label: "投机解码草稿（Drafter）",
    type: "select",
    default: "dflash2",
    options: ["dflash2", "dmtp", "mtp", "off"]
  },
  basalt_ple_io: {
    key: "basalt_ple_io",
    label: "PLE 词元嵌入挂载策略",
    type: "select",
    default: "ram",
    options: ["ram", "direct"]
  },
  kv_cache_type: {
    key: "kv_cache_type",
    label: "键值缓存精度（KV Cache）",
    type: "select",
    default: "int8",
    options: ["int8", "fp16", "nvfp4"]
  },
  parallel_slots: {
    key: "parallel_slots",
    label: "最大并发槽位（max-running）",
    type: "select",
    default: "4",
    options: ["1", "2", "4", "8"]
  }
};
// L4 生图加速引擎卡片优先展示的核心控制项（仅渲染当前配方实际声明支持的字段）
const IMAGE_ACCEL_PARAM_ORDER = [
  "quant_tag",
  "sage_attention",
  "teacache",
  "torch_compile",
  "vae_tiling",
  "encoder_offload",
  "fast_fp8_matmul",
  "prompt_upsampler"
] as const;
const IMAGE_ACCEL_PARAM_KEYS = new Set<string>(IMAGE_ACCEL_PARAM_ORDER);
// L4 视频加速引擎卡片优先展示的核心控制项（仅渲染当前配方实际声明支持的字段）
const VIDEO_ACCEL_PARAM_ORDER = [
  "quant_tag",
  "sage_attention",
  "teacache",
  "vae_tiling",
  "encoder_offload",
  "fast_fp8_matmul",
  "torch_compile"
] as const;
const VIDEO_ACCEL_PARAM_KEYS = new Set<string>(VIDEO_ACCEL_PARAM_ORDER);
// L4 语音并发与流式引擎卡片优先展示的核心控制项（仅渲染当前配方实际声明支持的字段）
const AUDIO_ACCEL_PARAM_ORDER = [
  "quantization",
  "quant_tag",
  "compute_type",
  "max_num_seqs",
  "stream_chunked"
] as const;
const AUDIO_ACCEL_PARAM_KEYS = new Set<string>(AUDIO_ACCEL_PARAM_ORDER);
const IMAGE_PARAM_FALLBACK_LABELS: Record<string, string> = {
  quant_tag: "量化与加速路线",
  quantization: "量化精度档位",
  sage_attention: "注意力加速（SageAttention）",
  teacache: "步间特征缓存（TeaCache）",
  torch_compile: "计算图编译优化（torch.compile）",
  vae_tiling: "解码分块防爆显存（VAE 分块）",
  encoder_offload: "文本编码器分时卸载",
  fast_fp8_matmul: "快速 FP8 矩阵乘加速",
  prompt_upsampler: "内置提示词扩写器",
  guidance_scale: "引导系数（CFG）",
  max_num_seqs: "最大并发路数（max_num_seqs）",
  compute_type: "转写计算精度（compute_type）",
  stream_chunked: "分块实时流式（stream_chunked）"
};
const isStrata = computed(() => typeof isStrataRecipe === "function" && isStrataRecipe(props.recipe));
const isBasalt = computed(() => typeof isBasaltRecipe === "function" && isBasaltRecipe(props.recipe));
const isBasaltGlimmer = computed(
  () =>
    isBasalt.value &&
    typeof isBasaltMuseGlimmerModel === "function" &&
    isBasaltMuseGlimmerModel(
      String(formParams.model_id ?? props.recipe?.workflow_json?.model_id ?? props.recipe?.model_repo ?? props.recipe?.id ?? "")
    )
);
const isDiffusersImage = computed(
  () => typeof isDiffusersImageRecipe === "function" && isDiffusersImageRecipe(props.recipe)
);
const isDiffusersVideo = computed(
  () => typeof isDiffusersVideoRecipe === "function" && isDiffusersVideoRecipe(props.recipe)
);
const isAudio = computed(
  () => typeof isAudioRecipe === "function" && isAudioRecipe(props.recipe)
);
const isStrataNativeIQPack = computed(() => {
  if (!isStrata.value || !props.recipe) return false;
  const wf = (props.recipe.workflow_json || {}) as Record<string, unknown>;
  const fam = String(formParams.strata_family ?? wf.strata_family ?? "").trim().toLowerCase();
  const variant = String(formParams.strata_variant ?? wf.strata_variant ?? props.recipe.default_quant ?? "").trim().toLowerCase();
  return (fam === "q4_lite" || fam === "qwen38") && !variant.endsWith(".strata");
});
const strataConfigParams = computed(() => {
  if (!isStrata.value) return [];
  return extractedParams.value
    .filter((p) => STRATA_CONFIG_PARAM_KEYS.has(p.key))
    .map((p) => {
      if (isStrataNativeIQPack.value && p.key === "spec_mode" && Array.isArray(p.options)) {
        return {
          ...p,
          options: p.options.filter((opt) => String(opt).trim().toLowerCase() !== "off")
        };
      }
      return p;
    });
});
const basaltConfigParams = computed<ExtractedParam[]>(() => {
  if (!isBasalt.value) return [];
  const byKey = new Map(extractedParams.value.map((p) => [p.key, p]));
  const keys = isBasaltGlimmer.value
    ? BASALT_CONFIG_PARAM_ORDER.filter((k) => k !== "basalt_ple_io")
    : BASALT_CONFIG_PARAM_ORDER;
  return keys.map((key) => {
    const found = byKey.get(key);
    const fallback = BASALT_PARAM_DEFAULTS[key];
    return {
      key,
      label: found?.label || fallback.label,
      type: found?.type || fallback.type,
      default: found?.default ?? fallback.default,
      options: found?.options && found.options.length > 0 ? found.options : fallback.options
    };
  });
});
const basaltBudgetPreview = computed(() => {
  if (!isBasalt.value || typeof estimateBasaltVramBudget !== "function") return null;
  const wf = props.recipe?.workflow_json || {};
  const modelHint = String(formParams.model_id ?? wf.model_id ?? props.recipe?.model_repo ?? props.recipe?.id ?? "");
  const variant = String(formParams.basalt_variant ?? props.recipe?.basalt_variant ?? wf.basalt_variant ?? "NVFP4");
  const pleIo = isBasaltGlimmer.value ? "" : String(formParams.basalt_ple_io ?? props.recipe?.basalt_ple_io ?? wf.basalt_ple_io ?? "ram");
  const kvCacheType = String(formParams.kv_cache_type ?? wf.kv_cache_type ?? "int8");
  const visionMode = String(formParams.vision_mode ?? wf.vision_mode ?? "off");
  const drafter = String(formParams.basalt_drafter ?? props.recipe?.basalt_drafter ?? wf.basalt_drafter ?? "dflash2");
  const ctxKey = contextParam.value?.key;
  const ctxSize = Number((ctxKey ? formParams[ctxKey] : undefined) ?? wf.ctx_size ?? 131072) || 131072;
  const parallelSlots = Number(formParams.parallel_slots ?? wf.parallel_slots ?? 4) || 4;
  const local = estimateBasaltVramBudget(variant, { ctxSize, parallelSlots, pleIo, kvCacheType, visionMode, drafter, modelHint });
  const matrixTotal = estimate.value?.required_vram_gb;
  if (typeof matrixTotal === "number" && Number.isFinite(matrixTotal) && matrixTotal > 0) {
    return {
      ...local,
      totalVramGb: Math.round(matrixTotal * 100) / 100
    };
  }
  return local;
});
const vllmAccelParams = computed(() =>
  isVllmRecipe(props.recipe) ? extractedParams.value.filter((p) => VLLM_ACCEL_PARAM_KEYS.has(p.key)) : []
);
const vllmAccelSummary = computed(() =>
  describeVllmAcceleration(props.recipe, formParams, chosenNode.value?.gpu_type || props.recipe?.default_gpu)
);
const imageAccelParams = computed(() => {
  if (!isDiffusersImage.value) return [];
  const byKey = new Map(extractedParams.value.map((p) => [p.key, p]));
  const ordered: ExtractedParam[] = [];
  for (const key of IMAGE_ACCEL_PARAM_ORDER) {
    const found = byKey.get(key);
    if (found) ordered.push(found);
  }
  return ordered;
});
const imageAccelSummary = computed(() =>
  typeof describeImageAcceleration === "function"
    ? describeImageAcceleration(props.recipe, formParams, chosenNode.value?.gpu_type || props.recipe?.default_gpu)
    : null
);
const videoAccelParams = computed(() => {
  if (!isDiffusersVideo.value) return [];
  const byKey = new Map(extractedParams.value.map((p) => [p.key, p]));
  const ordered: ExtractedParam[] = [];
  for (const key of VIDEO_ACCEL_PARAM_ORDER) {
    const found = byKey.get(key);
    if (found) ordered.push(found);
  }
  return ordered;
});
const videoAccelSummary = computed(() =>
  typeof describeVideoAcceleration === "function"
    ? describeVideoAcceleration(props.recipe, formParams, chosenNode.value?.gpu_type || props.recipe?.default_gpu)
    : null
);
const audioAccelParams = computed(() => {
  if (!isAudio.value) return [];
  const byKey = new Map(extractedParams.value.map((p) => [p.key, p]));
  const ordered: ExtractedParam[] = [];
  for (const key of AUDIO_ACCEL_PARAM_ORDER) {
    const found = byKey.get(key);
    if (found) ordered.push(found);
  }
  return ordered;
});
const audioAccelSummary = computed(() =>
  typeof describeAudioAcceleration === "function"
    ? describeAudioAcceleration(props.recipe, formParams, chosenNode.value?.gpu_type || props.recipe?.default_gpu)
    : null
);
const showTopQuantParam = computed(() => {
  if (!quantParam.value) return false;
  const key = quantParam.value.key;
  if (isBasalt.value && (key === "basalt_variant" || key === "quantization")) return false;
  if (isDiffusersImage.value && key === "quant_tag") return false;
  if (isDiffusersVideo.value && key === "quant_tag") return false;
  if (isAudio.value && (key === "quant_tag" || key === "quantization")) return false;
  return true;
});
function imageParamLabel(param: ExtractedParam): string {
  return param.label || IMAGE_PARAM_FALLBACK_LABELS[param.key] || param.key;
}
const otherParams = computed(() =>
  extractedParams.value.filter(
    (p) =>
      p.key !== quantParam.value?.key &&
      p.key !== contextParam.value?.key &&
      p.key !== "uncensored_lora" &&
      !(isVllmRecipe(props.recipe) && VLLM_ACCEL_PARAM_KEYS.has(p.key)) &&
      !(isStrata.value && STRATA_CONFIG_PARAM_KEYS.has(p.key)) &&
      !(isBasalt.value && BASALT_CONFIG_PARAM_KEYS.has(p.key)) &&
      !(isDiffusersImage.value && IMAGE_ACCEL_PARAM_KEYS.has(p.key)) &&
      !(isDiffusersVideo.value && VIDEO_ACCEL_PARAM_KEYS.has(p.key)) &&
      !(isAudio.value && AUDIO_ACCEL_PARAM_KEYS.has(p.key))
  )
);

const estimateRequest = computed(() => {
  const recipe = props.recipe;
  if (!props.open || !recipe || deployResult.value) return null;
  if (typeof buildDeployMatrixRequest === "function") {
    return buildDeployMatrixRequest({
      recipe,
      formParams,
      quantParamKey: quantParam.value?.key ?? null,
      contextParamKey: contextParam.value?.key ?? null,
      uncensoredLoraEnabled: uncensoredLoraEnabled.value,
      includeNodeCapacity: true
    });
  }
  const wf = (recipe.workflow_json ?? {}) as Record<string, unknown>;
  const gpuLayersRaw = Number(formParams.gpu_layers ?? formParams.n_gpu_layers ?? formParams.ngl);
  const framesRaw = Number(formParams.frames ?? formParams.num_frames);
  const memUtilRaw = Number(formParams.gpu_memory_utilization);
  const maxNumSeqsRaw = Number(formParams.max_num_seqs);
  const resolutionRaw = String(formParams.resolution ?? "").trim();
  const kvCacheDtypeRaw = String(formParams.kv_cache_dtype ?? "").trim().toLowerCase();
  const kvCacheTypeRaw = String(formParams.kv_cache_type ?? (!isVllmRecipe(recipe) ? wf.kv_cache_type ?? "" : "")).trim().toLowerCase();
  const parallelSlotsRaw = String(formParams.parallel_slots ?? wf.parallel_slots ?? "").trim();
  const visionModeRaw = String(formParams.vision_mode ?? wf.vision_mode ?? "").trim().toLowerCase();
  const lowRamModeRaw = String(formParams.low_ram_mode ?? wf.low_ram_mode ?? "").trim().toLowerCase();
  const quantTagRaw = String(formParams.quant_tag ?? "").trim();
  const computeTypeRaw = String(formParams.compute_type ?? "").trim();
  const basaltVariantRaw = isBasalt.value
    ? String(formParams.basalt_variant ?? recipe.basalt_variant ?? wf.basalt_variant ?? "NVFP4").trim()
    : "";
  const basaltDrafterRaw = isBasalt.value
    ? String(formParams.basalt_drafter ?? recipe.basalt_drafter ?? wf.basalt_drafter ?? "dflash2").trim()
    : "";
  const basaltPleIoRaw = isBasalt.value
    ? String(formParams.basalt_ple_io ?? recipe.basalt_ple_io ?? wf.basalt_ple_io ?? "ram").trim()
    : "";
  const quantValueRaw = isBasalt.value
    ? basaltVariantRaw
    : quantParam.value
    ? String(formParams[quantParam.value.key] || "").trim()
    : String(formParams.strata_variant || formParams.gguf_quant || formParams.quant_variant || "").trim() ||
      quantTagRaw ||
      String(formParams.quantization || "").trim() ||
      computeTypeRaw;
  const payload: Partial<components["schemas"]["VRAMMatrixRequest"]> & {
    max_num_seqs?: number;
    quant_tag?: string;
    basalt_variant?: string;
    basalt_drafter?: string;
    basalt_ple_io?: string;
    kv_cache_type?: string;
    parallel_slots?: string;
  } = {
    recipe_id: recipe.id,
    model_id: String(formParams.model_id || formParams.model_name || "").trim() || undefined,
    quantization: quantValueRaw || undefined,
    context_length: contextParam.value ? Number(formParams[contextParam.value.key]) || undefined : undefined,
    ...(Number.isFinite(gpuLayersRaw) && gpuLayersRaw > 0 ? { gpu_layers: Math.round(gpuLayersRaw) } : {}),
    ...(Number.isFinite(framesRaw) && framesRaw > 0 ? { frames: Math.round(framesRaw) } : {}),
    ...(Number.isFinite(memUtilRaw) && memUtilRaw > 0.05 && memUtilRaw <= 0.99 ? { gpu_memory_utilization: memUtilRaw } : {}),
    ...(Number.isFinite(maxNumSeqsRaw) && maxNumSeqsRaw > 0 ? { max_num_seqs: Math.round(maxNumSeqsRaw) } : {}),
    ...(quantTagRaw ? { quant_tag: quantTagRaw } : {}),
    ...(kvCacheDtypeRaw ? { kv_cache_dtype: kvCacheDtypeRaw } : {}),
    ...(kvCacheTypeRaw ? { kv_cache_type: kvCacheTypeRaw } : {}),
    ...(parallelSlotsRaw ? { parallel_slots: parallelSlotsRaw } : {}),
    ...(resolutionRaw ? { resolution: resolutionRaw } : {}),
    ...(uncensoredLoraEnabled.value ? { uncensored_lora: "on" } : {}),
    ...(visionModeRaw === "on" || visionModeRaw === "off" || visionModeRaw === "dynamic" ? { vision_mode: visionModeRaw } : {}),
    ...(lowRamModeRaw === "auto" || lowRamModeRaw === "on" || lowRamModeRaw === "off" ? { low_ram_mode: lowRamModeRaw } : {}),
    ...(basaltVariantRaw ? { basalt_variant: basaltVariantRaw } : {}),
    ...(basaltDrafterRaw ? { basalt_drafter: basaltDrafterRaw } : {}),
    ...(basaltPleIoRaw ? { basalt_ple_io: basaltPleIoRaw } : {}),
    include_node_capacity: true
  };
  return payload;
});
const { result: estimate, updatedAt: estimateUpdatedAt, requestedAt: estimateRequestedAt, loading, error: estimateError, retry } = useVramMatrix(estimateRequest);
const capacityById = computed(
  () => new Map<string, VRAMNodeCapacity>((estimate.value?.node_capacities ?? []).map(c => [c.node_id, c]))
);
const effectiveDiskGb = computed(() => {
  const dynamicDisk = estimate.value?.estimated_disk_gb;
  if (typeof dynamicDisk === "number" && Number.isFinite(dynamicDisk) && dynamicDisk > 0) {
    return Math.round(dynamicDisk * 10) / 10;
  }
  return basaltBudgetPreview.value?.estimatedDiskGb || props.recipe?.estimated_disk_gb || 0;
});
function budgetFor(node?: PoolNodeOut | null) {
  const cap = node ? capacityById.value.get(node.id) : undefined;
  return nodeBudget(estimate.value, node?.gpu_type, estimateRequest.value?.quantization, cap, props.recipe);
}
const dynamicVramGb = computed(() => budgetFor(chosenNode.value).required);

// 比较节点列表与显存矩阵快照的新旧：仅当矩阵响应不早于节点列表时才用其独占持有人覆盖，避免旧矩阵盖掉较新解锁或加锁
let snapshotClock = 0;
const nodesSnapshotSeq = ref(++snapshotClock);
const estimateSnapshotSeq = ref(estimate.value ? ++snapshotClock : 0);
watch(
  () => [props.nodes, props.nodes.map((n) => `${n.id}:${(n.lock_holder || "").trim()}`).join("|")] as const,
  () => {
    nodesSnapshotSeq.value = ++snapshotClock;
  },
  { flush: "sync" }
);
watch(
  estimate,
  (val) => {
    if (val) estimateSnapshotSeq.value = ++snapshotClock;
  },
  { flush: "sync" }
);
// 判定显存矩阵与节点池请求是否在途时间窗口交叠：交叠期无法分辨服务端读库先后，保守保留非空独占锁提示复核。
const snapshotsOverlapInFlight = computed(() => {
  if (!estimate.value) return false;
  const matReqTs = estimateRequestedAt?.value ?? 0;
  const matArrTs = estimateUpdatedAt?.value ?? 0;
  const nodesReqTs = props.nodesRequestedAt ?? 0;
  const nodesArrTs = props.nodesUpdatedAt ?? 0;
  if (matReqTs > 0 && matArrTs > 0 && nodesReqTs > 0 && nodesArrTs > 0) {
    return nodesReqTs < matArrTs && matReqTs < nodesArrTs;
  }
  return false;
});
const matrixLockIsFresh = computed(() => {
  if (!estimate.value) return false;
  const matReqTs = estimateRequestedAt?.value ?? 0;
  const nodesReqTs = props.nodesRequestedAt ?? 0;
  if (matReqTs > 0 && nodesReqTs > 0 && matReqTs !== nodesReqTs) {
    return matReqTs > nodesReqTs;
  }
  const matTs = estimateUpdatedAt?.value ?? 0;
  const nodesTs = props.nodesUpdatedAt ?? 0;
  if (matTs > 0 && nodesTs > 0 && matTs !== nodesTs) {
    return matTs > nodesTs;
  }
  return estimateSnapshotSeq.value >= nodesSnapshotSeq.value;
});

// 将显存矩阵快照里的实时独占持有人合入节点视图，防止模型广场缓存过期或请求乱序抵达导致误判为空闲
function mergeCapacityLock(node: PoolNodeOut): PoolNodeOut {
  if (!estimate.value) return node;
  const cap = capacityById.value.get(node.id);
  if (!cap || !Object.prototype.hasOwnProperty.call(cap, "lock_holder")) {
    return node;
  }
  const nodeHolder = (node.lock_holder || "").trim();
  const capHolder = (cap.lock_holder || "").trim();
  if (snapshotsOverlapInFlight.value) {
    if (nodeHolder && capHolder) {
      return matrixLockIsFresh.value && capHolder !== nodeHolder ? { ...node, lock_holder: capHolder } : node;
    }
    const conservativeHolder = nodeHolder || capHolder;
    return conservativeHolder !== nodeHolder ? { ...node, lock_holder: conservativeHolder } : node;
  }
  if (!matrixLockIsFresh.value) return node;
  if (capHolder !== nodeHolder) {
    return { ...node, lock_holder: capHolder };
  }
  return node;
}

function explicitVllmMemUtil(): number | null {
  if (!isVllmRecipe(props.recipe)) return null;
  return parseExplicitVllmMemUtil(formParams, props.recipe?.workflow_json);
}

function resolveNodeRamForGuard(node?: PoolNodeOut | null, cap?: Partial<VRAMNodeCapacity> | null) {
  const observed = Boolean(cap?.ram_observed ?? node?.ram_observed);
  const capTotal = Number(cap?.ram_total_gb ?? 0);
  const capAvail = Number(cap?.ram_avail_gb ?? 0);
  const nodeTotal = Number(node?.ram_total_gb ?? 0);
  const nodeAvail = Number(node?.ram_avail_gb ?? 0);
  const totalGb = Number.isFinite(capTotal) && capTotal > 0
    ? capTotal
    : Number.isFinite(nodeTotal) && nodeTotal > 0
    ? nodeTotal
    : 0;
  let availGb = 0;
  if (observed) {
    availGb = Number.isFinite(capAvail) && capAvail > 0
      ? capAvail
      : Number.isFinite(nodeAvail) && nodeAvail > 0
      ? nodeAvail
      : 0;
  } else if (Number.isFinite(capAvail) && capAvail > 0) {
    availGb = capAvail;
  } else if (Number.isFinite(nodeAvail) && nodeAvail > 0) {
    availGb = nodeAvail;
  } else if (isSshNode(node) && totalGb > 0) {
    availGb = totalGb;
  } else {
    const typical = typeof lookupTypicalRamGbForGpu === "function" ? lookupTypicalRamGbForGpu(node?.gpu_type) : 0;
    availGb = typical > 0 ? typical : totalGb;
  }
  const effectiveTotalGb = totalGb > 0 ? totalGb : availGb;
  return { totalGb: effectiveTotalGb, availGb, observed };
}

function sanitizeGuardReason(reason: string, node?: PoolNodeOut | null): string {
  if (!reason) return "";
  if (typeof maskNodeGuardReason === "function") {
    return maskNodeGuardReason(reason, ui.privacyMask, node, props.nodes);
  }
  return maskDeploymentText(reason, ui.privacyMask, node);
}

function resolveNodeVramForGuard(node?: PoolNodeOut | null, cap?: Partial<VRAMNodeCapacity> | null) {
  if (typeof resolveAuthoritativeNodeVram === "function") {
    return resolveAuthoritativeNodeVram(node, cap);
  }
  const rawTotal = Number(cap?.total_vram_gb ?? node?.vram_total_gb ?? 0);
  return {
    effectiveVramGb: Number.isFinite(rawTotal) && rawTotal > 0 ? rawTotal : 0,
    rawTotalVramGb: Number.isFinite(rawTotal) && rawTotal > 0 ? rawTotal : 0,
    observed: true
  };
}

function isExclusiveCoexistBlockedForNode(nodeId: string, cap?: Partial<VRAMNodeCapacity> | null): string {
  const node = props.nodes.find((n) => n.id === nodeId) ?? null;
  const backendReason = (cap?.coexist_blocked_reason || "").trim();
  if (backendReason) return sanitizeGuardReason(backendReason, node);
  const hasBusy = Boolean(cap?.active_deployments) || (Number(cap?.occupied_vram_gb || 0) > 0) || activeModelByNode.value.has(nodeId);
  if (!hasBusy) return "";
  if (isStrata.value || Boolean(props.recipe?.exclusive_gpu) || Boolean(cap?.exclusive_gpu)) {
    return "Strata 混合分层引擎需整卡独占显存与系统内存，禁止同卡混部；请选择「替换旧模型」或「改用空闲显卡」";
  }
  return "";
}

function nodeRamBlockedReason(node?: PoolNodeOut | null, cap?: Partial<VRAMNodeCapacity> | null): string {
  const backendReason = (cap?.ram_block_reason || "").trim();
  if (backendReason) return sanitizeGuardReason(backendReason, node);
  if (!node || !props.recipe) return "";
  const bounds = typeof recipeRamBounds === "function"
    ? recipeRamBounds(props.recipe)
    : { estimatedRamGb: 0, minRamGb: 0, supportsLowRam: false, exclusiveGpu: false };
  const requiredHint = Number(cap?.required_ram_gb ?? estimate.value?.required_ram_gb ?? bounds.estimatedRamGb ?? 0);
  if (!isStrata.value && requiredHint <= 0 && bounds.estimatedRamGb <= 0) return "";
  const ram = resolveNodeRamForGuard(node, cap);
  if (ram.availGb <= 0 && ram.totalGb <= 0) return "";
  if (typeof evaluateRamGuard !== "function") return "";
  const mode = String(formParams.low_ram_mode ?? props.recipe.workflow_json?.low_ram_mode ?? "auto");
  const evalRes = evaluateRamGuard({
    availRamGb: ram.availGb > 0 ? ram.availGb : ram.totalGb,
    totalRamGb: ram.totalGb,
    estimatedRamGb: bounds.estimatedRamGb > 0 ? bounds.estimatedRamGb : requiredHint,
    minRamGb: Number(estimate.value?.low_ram_min_gb ?? bounds.minRamGb ?? requiredHint),
    supportsLowRam: bounds.supportsLowRam,
    lowRamMode: mode
  });
  return evalRes.blocked ? sanitizeGuardReason(evalRes.reason, node) : "";
}

function fitsWithExisting(nodeId: string): boolean {
  const cap = capacityById.value.get(nodeId);
  const node = props.nodes.find(n => n.id === nodeId);
  const budget = budgetFor(node);
  const diskEval = evaluateDiskBudget(effectiveDiskGb.value, node, CLOUD_DISK_SAFE_LIMIT_GB, cap?.disk_limit_gb);
  const effectiveVram = resolveNodeVramForGuard(node, cap).effectiveVramGb;
  if (budget.block || diskEval.exceeds || !cap || effectiveVram <= 0) return false;
  if (isExclusiveCoexistBlockedForNode(nodeId, cap)) return false;
  if (nodeRamBlockedReason(node, cap)) return false;
  return evaluateVramGuard({
    totalVramGb: effectiveVram,
    requiredVramGb: budget.required,
    occupiedVramGb: cap.occupied_vram_gb,
    isVllm: isVllmRecipe(props.recipe),
    explicitVllmMemUtil: explicitVllmMemUtil()
  }).ok;
}

function needsOccupancyCheck(node: PoolNodeOut) {
  return isDiscoveredCloud(node) && !capacityById.value.get(node.id)?.active_deployments &&
    !activeModelByNode.value.has(node.id);
}

const onlineNodes = computed(() => props.nodes.filter(n => n.status === "running" || n.status === "warm")
  .map(mergeCapacityLock)
  .sort((a, b) => {
    const locked = Number(isExclusivelyLocked(a)) - Number(isExclusivelyLocked(b));
    if (locked) return locked;
    const incompatible = Number(Boolean(budgetFor(a).block)) - Number(Boolean(budgetFor(b).block));
    if (incompatible) return incompatible;
    const unknown = Number(needsOccupancyCheck(a)) - Number(needsOccupancyCheck(b));
    if (unknown) return unknown;
    const fit = Number(fitsWithExisting(b.id)) - Number(fitsWithExisting(a.id));
    const busy = Number(Boolean(capacityById.value.get(a.id)?.active_deployments)) -
      Number(Boolean(capacityById.value.get(b.id)?.active_deployments));
    return fit || busy || b.vram_total_gb - a.vram_total_gb;
  }));

const chosenNode = computed(() => onlineNodes.value.find(n => n.id === selectedNodeId.value) ?? null);
const successHostNode = computed(() => deployedHostNode.value ?? chosenNode.value);
const capacity = computed(() => chosenNode.value && capacityById.value.get(chosenNode.value.id));
const chosenNodeBusyModel = computed(() =>
  capacity.value?.active_deployments ? activeModelByNode.value.get(selectedNodeId.value) || `${capacity.value.active_deployments} 个已有部署` : ""
);
const idleFitNode = computed(() => onlineNodes.value.find(n => !isExclusivelyLocked(n) &&
  !capacityById.value.get(n.id)?.active_deployments && !activeModelByNode.value.has(n.id) &&
  !needsOccupancyCheck(n) && fitsWithExisting(n.id)
));
const coexistBlockedReason = computed(() => {
  if (!chosenNode.value || !chosenNodeBusyModel.value) return "";
  return isExclusiveCoexistBlockedForNode(chosenNode.value.id, capacity.value);
});
const canCoexistOnBusyNode = computed(() => !coexistBlockedReason.value && fitsWithExisting(selectedNodeId.value));
const coexistBlockedByExclusive = computed(
  () => Boolean(chosenNodeBusyModel.value) && busyStrategy.value === "coexist" && Boolean(coexistBlockedReason.value)
);
const effectiveOccupiedGb = computed(() => chosenNodeBusyModel.value && busyStrategy.value === "replace"
  ? capacity.value?.replace_occupied_vram_gb ?? 0 : capacity.value?.occupied_vram_gb ?? 0);
const effectiveTotalNeededGb = computed(() => effectiveOccupiedGb.value + dynamicVramGb.value);

const chosenNodeVram = computed(() => resolveNodeVramForGuard(chosenNode.value, capacity.value));
const vramSegments = computed(() => {
  const total = chosenNodeVram.value.effectiveVramGb || 1;
  const existingPct = Math.min(100, (effectiveOccupiedGb.value / total) * 100);
  const newPct = Math.min(Math.max(0, 100 - existingPct), (dynamicVramGb.value / total) * 100);
  return {
    total,
    observed: chosenNodeVram.value.observed,
    existingPct,
    newPct,
    totalPct: Math.min(100, existingPct + newPct)
  };
});

const chosenBudget = computed(() => budgetFor(chosenNode.value));
const hardwareBlocked = computed(() =>
  chosenNode.value && chosenBudget.value.block
    ? sanitizeGuardReason(chosenBudget.value.block, chosenNode.value)
    : ""
);
const chosenVramGuard = computed(() => {
  if (!capacity.value || chosenNodeVram.value.effectiveVramGb <= 0) return null;
  return evaluateVramGuard({
    totalVramGb: chosenNodeVram.value.effectiveVramGb,
    requiredVramGb: dynamicVramGb.value,
    occupiedVramGb: effectiveOccupiedGb.value,
    isVllm: isVllmRecipe(props.recipe),
    explicitVllmMemUtil: explicitVllmMemUtil()
  });
});

const vramStatus = computed(() => {
  if (!capacity.value || chosenNodeVram.value.effectiveVramGb <= 0 || !chosenVramGuard.value) return null;
  if (hardwareBlocked.value) return { level: "blocked" as const, text: hardwareBlocked.value };
  const total = chosenNodeVram.value.effectiveVramGb;
  const vramObserveTag = chosenNodeVram.value.observed ? "" : "（按保守有效容量 · 待实测确认）";
  const req = effectiveTotalNeededGb.value;
  const guard = chosenVramGuard.value;
  const coresidentExtra = capacity.value.coresident_audio_reserve_gb && capacity.value.coresident_audio_reserve_gb > 0
    ? `（含 ASR+TTS 共卡护栏缓冲 +${capacity.value.coresident_audio_reserve_gb.toFixed(1)} GB）`
    : "";
  const modeNote = effectiveOccupiedGb.value > 0
    ? `共需约 ${req.toFixed(2)} GB（已有占用 ${effectiveOccupiedGb.value.toFixed(2)} GB${coresidentExtra} + 本模型 ${dynamicVramGb.value} GB）`
    : `当前配置需约 ${dynamicVramGb.value} GB`;
  if (guard.poolBlocked && guard.vllmPoolBudgetGb !== null && guard.vllmPoolUtil !== null) {
    const poolPct = Math.round(guard.vllmPoolUtil * 100);
    if (guard.poolRequiredExceeded) {
      return {
        level: "blocked" as const,
        text: `vLLM 混部显存池不足：本模型预计需 ${dynamicVramGb.value} GB，超出单进程 ${guard.vllmPoolBudgetGb.toFixed(2)} GB 显存池（${poolPct}%）（请调高显存利用率或切换替换模式）`
      };
    }
    return {
      level: "blocked" as const,
      text: `vLLM 混部显存池不足：需独占 ${guard.vllmPoolBudgetGb.toFixed(2)} GB 显存池（${poolPct}%），扣除同卡已有占用 ${effectiveOccupiedGb.value.toFixed(2)} GB 后仅剩 ${guard.freePhysicalGb.toFixed(2)} GB（请切换替换模式或调低显存利用率）`
    };
  }
  if (!guard.ok) {
    return {
      level: "blocked" as const,
      text: `显存超出安全红线：${modeNote}，所选显卡有效可用 ${total.toFixed(2)} GB${vramObserveTag}（安全线 ${guard.effectiveLimitGb.toFixed(2)} GB）`
    };
  }
  if (chosenNode.value && needsOccupancyCheck(chosenNode.value)) {
    return {
      level: "tight" as const,
      text: `请先核实原面板上的模型和实际显存占用。当前配置预计需要 ${dynamicVramGb.value} GB，其他面板的占用可能未计入。`
    };
  }
  if (guard.tight) {
    return {
      level: "tight" as const,
      text: `显存紧凑可用：${modeNote} / 有效可用 ${total.toFixed(2)} GB${vramObserveTag}（余 ${(total - req).toFixed(1)} GB）`
    };
  }
  return {
    level: "safe" as const,
    text: `显存绿灯通过：${modeNote}，距安全线还有 ${(guard.effectiveLimitGb - req).toFixed(1)} GB${vramObserveTag}`
  };
});

const ramStatus = computed(() => {
  if (!chosenNode.value || !capacity.value || !props.recipe) return null;
  const bounds = typeof recipeRamBounds === "function"
    ? recipeRamBounds(props.recipe)
    : { estimatedRamGb: 0, minRamGb: 0, supportsLowRam: false, exclusiveGpu: false };
  const capReqRam = Number(capacity.value.required_ram_gb ?? 0);
  const estReqRam = Number(estimate.value?.required_ram_gb ?? 0);
  const backendRamBlock = (capacity.value.ram_block_reason || "").trim();
  const hasRamSignal = isStrata.value || capReqRam > 0 || estReqRam > 0 || bounds.estimatedRamGb > 0 || Boolean(backendRamBlock);
  if (!hasRamSignal) return null;

  const nodeRam = resolveNodeRamForGuard(chosenNode.value, capacity.value);
  const estMin = bounds.estimatedRamGb > 0 ? bounds.estimatedRamGb : (estReqRam > 0 ? estReqRam : capReqRam);
  const lowMin = Number(estimate.value?.low_ram_min_gb ?? 0) > 0
    ? Number(estimate.value!.low_ram_min_gb)
    : bounds.minRamGb > 0
    ? bounds.minRamGb
    : estMin;
  const currentMode = String(formParams.low_ram_mode ?? props.recipe.workflow_json?.low_ram_mode ?? "auto").trim().toLowerCase();
  const guard = typeof evaluateRamGuard === "function"
    ? evaluateRamGuard({
        availRamGb: nodeRam.availGb > 0 ? nodeRam.availGb : nodeRam.totalGb,
        totalRamGb: nodeRam.totalGb,
        estimatedRamGb: estMin,
        minRamGb: lowMin,
        supportsLowRam: bounds.supportsLowRam || lowMin < estMin,
        lowRamMode: currentMode
      })
    : null;

  const requiredRamGb = capReqRam > 0 ? capReqRam : (guard?.requiredRamGb ?? estReqRam);
  const availRamGb = nodeRam.availGb > 0 ? nodeRam.availGb : nodeRam.totalGb;
  const totalRamGb = nodeRam.totalGb > 0 ? nodeRam.totalGb : availRamGb;
  const safeAvailRamGb = Math.round(availRamGb * (typeof RAM_SAFE_FRACTION === "number" ? RAM_SAFE_FRACTION : 0.9) * 10) / 10;
  const blocked = Boolean(backendRamBlock) || Boolean(guard?.blocked);
  const modeUsed = estimate.value?.ram_mode_used || guard?.ramModeUsed || "resident";
  const level: "safe" | "tight" | "blocked" = blocked
    ? "blocked"
    : guard?.autoSwitched || modeUsed === "low_ram" || (availRamGb > 0 && requiredRamGb / availRamGb > 0.78)
    ? "tight"
    : "safe";
  const text = sanitizeGuardReason(
    backendRamBlock || guard?.reason || (
      blocked
        ? `主机系统内存不足：需 ${requiredRamGb.toFixed(1)} GiB，当前安全可用 ${safeAvailRamGb.toFixed(1)} GiB`
        : `系统内存绿灯通过：需 ${requiredRamGb.toFixed(1)} GiB，安全可用 ${safeAvailRamGb.toFixed(1)} GiB`
    ),
    chosenNode.value
  );
  const percent = availRamGb > 0 ? Math.min(100, Math.round((requiredRamGb / availRamGb) * 1000) / 10) : 100;
  const canSwitchLowRam = blocked && (bounds.supportsLowRam || lowMin < estMin) && currentMode !== "on" && safeAvailRamGb + 1e-6 >= lowMin;
  return {
    level,
    blocked,
    text,
    requiredRamGb,
    availRamGb,
    totalRamGb,
    safeAvailRamGb,
    observed: nodeRam.observed,
    modeUsed,
    lowMin,
    percent,
    canSwitchLowRam
  };
});

const ramBlocked = computed(() => Boolean(ramStatus.value?.blocked));
const diskBreakdown = computed(() => estimate.value?.disk_breakdown ?? null);
const diskMeterPercent = computed(() => {
  const limit = chosenNodeDiskBudget.value.referenceLimitGb;
  if (!limit || limit <= 0) return null;
  return Math.min(100, Math.round((effectiveDiskGb.value / limit) * 1000) / 10);
});

const blockedByVram = computed(() =>
  Boolean(hardwareBlocked.value) ||
  Boolean(ramBlocked.value) ||
  Boolean(coexistBlockedByExclusive.value) ||
  (vramStatus.value?.level === "blocked" && !forceOverride.value) ||
  (Boolean(chosenNodeDiskBudget.value?.exceeds) && !forceOverride.value)
);
const vramOnlyBlocked = computed(() => !hardwareBlocked.value && !ramBlocked.value && vramStatus.value?.level === "blocked");
const diskBlocked = computed(() => !hardwareBlocked.value && !ramBlocked.value && Boolean(chosenNodeDiskBudget.value?.exceeds));
const allowForceOverrideForChosen = computed(() => !hardwareBlocked.value && !ramBlocked.value && chosenBudget.value.allowForceOverride);
// 手动选择被独占认领的显卡时，后端按显式指定复核，需管理员确认会与独占作业争抢显存。
const chosenNodeLockHolder = computed(() => chosenNode.value?.lock_holder?.trim() || "");
const chosenNodeLocked = computed(() => isExclusivelyLocked(chosenNode.value));
const needsLockedConfirm = computed(() => chosenNodeLocked.value && !confirmLockedNode.value);
const needsReplaceConfirm = computed(
  () => Boolean(chosenNodeBusyModel.value) && busyStrategy.value === "replace" && !confirmReplaceBusy.value
);

let strategyInitializedNodeId = "";

watch([selectedNodeId, estimate], ([nodeId], prev) => {
  const prevNodeId = prev?.[0] ?? "";
  forceOverride.value = false;
  if (nodeId !== prevNodeId) {
    deployError.value = "";
    strategyInitializedNodeId = "";
    confirmReplaceBusy.value = false;
  }
  if (!capacity.value) return;
  if (strategyInitializedNodeId !== nodeId) {
    strategyInitializedNodeId = nodeId;
    busyStrategy.value = canCoexistOnBusyNode.value ? "coexist" : "replace";
  } else if (busyStrategy.value === "coexist" && !canCoexistOnBusyNode.value) {
    // 仅在同卡重算后原「同卡混部」策略超出显存红线变得不可行时切换为替换，绝不静默覆盖用户已选定的替换策略。
    busyStrategy.value = "replace";
    confirmReplaceBusy.value = false;
  }
});

function chooseNode(id: string) {
  hasExplicitTarget = true;
  mustReselectNode.value = false;
  if (id !== selectedNodeId.value) confirmLockedNode.value = false;
  selectedNodeId.value = id;
}

// 切换节点或同卡独占持有人发生变更时自动重置二次确认，防止旧确认穿透到新独占作业
watch([selectedNodeId, chosenNodeLockHolder], () => {
  confirmLockedNode.value = false;
});

watch([onlineNodes, estimate], ([nodes, budget], [previousNodes]) => {
  if (!props.open || deployResult.value || deploying.value) return;
  if (chosenNode.value) {
    // 自动预选中的显卡在快照刷新后变为独占锁定时，自动改选其他未锁定卡或清空，避免盲传被锁节点编号；
    // 若撤离前存在未消费的提交错误（如 409 独占冲突），先转为吐司提醒，避免节点切换后静默清空报错。
    if (!hasExplicitTarget && isExclusivelyLocked(chosenNode.value)) {
      const nextId = budget
        ? (idleFitNode.value || pickDefaultDeployNode(nodes, n => !needsOccupancyCheck(n) && !budgetFor(n).block))?.id || ""
        : "";
      if (nextId !== selectedNodeId.value) {
        const pendingError = deployError.value.trim();
        if (pendingError) {
          if (nextId) {
            ui.notify("info", "原预选显卡已被独占，已自动切换至其他空闲显卡", pendingError);
          } else {
            ui.notify("error", "原预选显卡已被独占，请重新选择可用显卡", pendingError);
          }
        }
        selectedNodeId.value = nextId;
      }
    }
    return;
  }
  if (hasExplicitTarget) {
    const id = selectedNodeId.value;
    if (id && (props.nodes.length || previousNodes.some(n => n.id === id) || (budget && !capacityById.value.has(id)))) {
      const pendingError = deployError.value.trim();
      if (pendingError) {
        ui.notify("error", "原所选显卡已离线，请重新选择可用显卡", pendingError);
      }
      selectedNodeId.value = "";
      mustReselectNode.value = true;
    }
    return;
  }
  if (budget) {
    const nextId = (idleFitNode.value || pickDefaultDeployNode(nodes, n => !needsOccupancyCheck(n) && !budgetFor(n).block))?.id || "";
    if (selectedNodeId.value && nextId !== selectedNodeId.value) {
      const pendingError = deployError.value.trim();
      if (pendingError) {
        if (nextId) {
          ui.notify("info", "原预选显卡状态已变更，已自动切换至其他空闲显卡", pendingError);
        } else {
          ui.notify("error", "原预选显卡已离线，请重新选择可用显卡", pendingError);
        }
      }
    }
    selectedNodeId.value = nextId;
  }
});

function parseValidPort(value: unknown): number | null {
  if (typeof value === "boolean" || value === null || value === undefined || value === "") return null;
  const n = Number(value);
  return Number.isInteger(n) && n >= 1 && n <= 65535 ? n : null;
}

function defaultPortForRecipe(recipe: RecipeOut | null, paramsList: ExtractedParam[]): number {
  for (const key of ["port", "service_port"]) {
    const param = paramsList.find((p) => p.key === key);
    const fromParam = parseValidPort(param?.default);
    if (fromParam !== null) return fromParam;
  }
  const wf = recipe?.workflow_json;
  if (wf && typeof wf === "object") {
    const fromWf = parseValidPort(wf.port) ?? parseValidPort(wf.service_port);
    if (fromWf !== null) return fromWf;
  }
  const proto = String(wf?.gateway_protocol || "").trim().toLowerCase();
  const engine = String(wf?.engine || "").trim().toLowerCase();
  const cat = String(recipe?.category || "").trim().toLowerCase();
  if (proto === "image-generations" || engine === "diffusers-image" || cat === "image") return 8188;
  if (proto === "video-generations" || engine === "diffusers-video" || cat === "video") return 8200;
  if (
    proto === "audio" ||
    proto === "audio-speech" ||
    proto === "audio-transcriptions" ||
    engine === "tts-server" ||
    engine === "transformers-audio" ||
    cat === "audio"
  ) {
    return 8090;
  }
  return 8000;
}

function extractActiveDeploymentPort(dep: RecipeDeploymentOut): number | null {
  const params = dep.params && typeof dep.params === "object" ? dep.params : null;
  if (params) {
    const fromParams = parseValidPort(params.port) ?? parseValidPort(params.service_port);
    if (fromParams !== null) return fromParams;
  }
  const rawUrl = String(dep.access_url || "").trim();
  if (rawUrl) {
    const m = rawUrl.match(/^https?:\/\/(?:127\.0\.0\.1|localhost):(\d{1,5})(?:[/?#]|$)/i);
    if (m) {
      const fromUrl = parseValidPort(m[1]);
      if (fromUrl !== null) return fromUrl;
    }
  }
  const proto = String(dep.gateway_access?.protocol || dep.tuning_protocol || "").trim().toLowerCase();
  const engine = String(dep.engine_type || "").trim().toLowerCase();
  if (proto === "image-generations" || engine === "diffusers-image") return 8188;
  if (proto === "video-generations" || engine === "diffusers-video") return 8200;
  if (
    proto === "audio" ||
    proto === "audio-speech" ||
    proto === "audio-transcriptions" ||
    engine === "tts-server" ||
    engine === "transformers-audio"
  ) {
    return 8090;
  }
  return 8000;
}

function pickFirstAvailablePort(basePort: number, occupied: Set<number>): number {
  let candidate = basePort;
  while (occupied.has(candidate) && candidate < 65535) {
    candidate += 1;
  }
  if (!occupied.has(candidate)) return candidate;
  for (let p = 1024; p < basePort; p += 1) {
    if (!occupied.has(p)) return p;
  }
  return basePort;
}

const portParamKey = computed<"port" | "service_port">(() => {
  if (extractedParams.value.some((p) => p.key === "port")) return "port";
  if (extractedParams.value.some((p) => p.key === "service_port")) return "service_port";
  const wf = props.recipe?.workflow_json;
  if (wf && typeof wf === "object" && parseValidPort(wf.service_port) !== null && parseValidPort(wf.port) === null) {
    return "service_port";
  }
  return "port";
});
const hasExplicitPortParam = computed(() =>
  extractedParams.value.some((p) => p.key === "port" || p.key === "service_port")
);
const recipeDefaultPort = computed(() => defaultPortForRecipe(props.recipe, extractedParams.value));

// 按目标节点汇总活跃部署（排除已停服/失败）已占用的服务端口集合，口径与后端端口冲突护栏完全一致
const activeOccupiedPortsByNode = computed(() => {
  const byNode = new Map<string, Set<number>>();
  const nodeModeById = new Map<string, string>(props.nodes.map((n) => [n.id, n.mode || ""]));
  for (const dep of props.activeDeployments) {
    const st = (dep.status || "").toLowerCase();
    if (st === "stopped" || st === "failed") continue;
    const nodeMode = nodeModeById.get(dep.node_id) || "";
    if (nodeMode && dep.mode && dep.mode !== nodeMode) continue;
    const port = extractActiveDeploymentPort(dep);
    if (port === null) continue;
    const set = byNode.get(dep.node_id) || new Set<number>();
    set.add(port);
    byNode.set(dep.node_id, set);
  }
  return byNode;
});

const chosenNodeOccupiedPorts = computed<Set<number>>(() => {
  if (!selectedNodeId.value) return new Set<number>();
  return activeOccupiedPortsByNode.value.get(selectedNodeId.value) ?? new Set<number>();
});

const portManuallyEdited = ref(false);
let applyingAutoPort = false;
let resettingFormParams = false;
const autoPortAvoidance = ref<{ defaultPort: number; assignedPort: number; occupiedPorts: number[] } | null>(null);

function syncAutoPortAvoidance(): void {
  if (!props.open || !props.recipe || deployResult.value) return;
  if (portManuallyEdited.value) {
    autoPortAvoidance.value = null;
    return;
  }
  const basePort = recipeDefaultPort.value;
  const key = portParamKey.value;
  const willReplace = Boolean(chosenNodeBusyModel.value) && busyStrategy.value === "replace";
  const occupied = chosenNodeOccupiedPorts.value;
  const needsAvoid = !willReplace && occupied.size > 0 && occupied.has(basePort);
  const targetPort = needsAvoid ? pickFirstAvailablePort(basePort, occupied) : basePort;
  const avoided = needsAvoid && targetPort !== basePort;

  applyingAutoPort = true;
  try {
    if (avoided) {
      formParams[key] = targetPort;
      if (key === "port" && Object.prototype.hasOwnProperty.call(formParams, "service_port")) {
        formParams.service_port = targetPort;
      } else if (key === "service_port" && Object.prototype.hasOwnProperty.call(formParams, "port")) {
        formParams.port = targetPort;
      }
      autoPortAvoidance.value = {
        defaultPort: basePort,
        assignedPort: targetPort,
        occupiedPorts: Array.from(occupied).sort((a, b) => a - b)
      };
    } else {
      if (hasExplicitPortParam.value) {
        formParams[key] = basePort;
        if (key === "port" && Object.prototype.hasOwnProperty.call(formParams, "service_port")) {
          formParams.service_port = basePort;
        } else if (key === "service_port" && Object.prototype.hasOwnProperty.call(formParams, "port")) {
          formParams.port = basePort;
        }
      } else {
        delete formParams[key];
      }
      autoPortAvoidance.value = null;
    }
  } finally {
    applyingAutoPort = false;
  }
}

watch(
  () => [props.open, props.recipe?.id] as const,
  ([isOpen], _prev, onCleanup) => {
    if (!isOpen || !props.recipe) return;
    deployResult.value = null;
    deployedHostNode.value = null;
    deployError.value = "";
    forceOverride.value = false;
    confirmReplaceBusy.value = false;
    confirmLockedNode.value = false;
    advancedOpen.value = false;
    hfTokenInput.value = "";
    saveHfToken.value = true;
    if (props.recipe.requires_hf_token) {
      const settingsCtrl = new AbortController();
      onCleanup(() => settingsCtrl.abort());
      void apiFetch<components["schemas"]["SystemSettingsOut"]>("/api/settings", { signal: settingsCtrl.signal })
        .then((st) => {
          if (settingsCtrl.signal.aborted) return;
          savedHfTokenInfo.value = {
            hasToken: Boolean(st?.has_hf_token),
            masked: st?.hf_token_masked || "",
            hasEnv: Boolean(st?.has_env_hf_token)
          };
        })
        .catch(() => {
          if (settingsCtrl.signal.aborted) return;
          savedHfTokenInfo.value = { hasToken: false, masked: "", hasEnv: false };
        });
    } else {
      savedHfTokenInfo.value = { hasToken: false, masked: "", hasEnv: false };
    }
    resettingFormParams = true;
    try {
      for (const k of Object.keys(formParams)) delete formParams[k];
      for (const p of extractedParams.value) {
        if (p.type === "boolean") {
          formParams[p.key] = p.default === true || p.default === "true" || p.default === "1";
        } else if (p.default !== undefined && p.default !== null) {
          formParams[p.key] = p.default;
        }
      }
      if (typeof isBasaltRecipe === "function" && isBasaltRecipe(props.recipe)) {
        const wf = props.recipe.workflow_json || {};
        const glimmerBasalt =
          typeof isBasaltMuseGlimmerModel === "function" &&
          isBasaltMuseGlimmerModel(String(wf.model_id ?? props.recipe.model_repo ?? props.recipe.id ?? ""));
        if (!formParams.basalt_variant) {
          formParams.basalt_variant = String(props.recipe.basalt_variant ?? wf.basalt_variant ?? "NVFP4");
        }
        if (!formParams.basalt_drafter) {
          formParams.basalt_drafter = String(props.recipe.basalt_drafter ?? wf.basalt_drafter ?? "dflash2");
        }
        if (!glimmerBasalt && !formParams.basalt_ple_io) {
          formParams.basalt_ple_io = String(props.recipe.basalt_ple_io ?? wf.basalt_ple_io ?? "ram");
        }
        if (!formParams.kv_cache_type) {
          formParams.kv_cache_type = String(wf.kv_cache_type ?? "int8");
        }
        if (!formParams.parallel_slots) {
          formParams.parallel_slots = String(wf.parallel_slots ?? "4");
        }
      }
      portManuallyEdited.value = false;
      autoPortAvoidance.value = null;
    } finally {
      resettingFormParams = false;
    }
    selectedNodeId.value = props.preferredNodeId || "";
    hasExplicitTarget = Boolean(selectedNodeId.value);
    mustReselectNode.value = false;
    strategyInitializedNodeId = "";
    syncAutoPortAvoidance();
  },
  { immediate: true }
);

// 监听用户手动修改端口：绝不覆盖用户主动输入的自定义端口号
watch(
  () => [formParams.port, formParams.service_port] as const,
  (nextVal, prevVal) => {
    if (!props.open || !props.recipe || applyingAutoPort || resettingFormParams) return;
    if (prevVal && nextVal[0] === prevVal[0] && nextVal[1] === prevVal[1]) return;
    portManuallyEdited.value = true;
    autoPortAvoidance.value = null;
  },
  { flush: "sync" }
);

// 切换目标节点、混部/替换策略或节点活跃部署变化时自动避让已占端口
watch(
  [selectedNodeId, busyStrategy, chosenNodeBusyModel, chosenNodeOccupiedPorts],
  () => {
    syncAutoPortAvoidance();
  },
  { flush: "sync" }
);

// 和服务端 resolveModelName 保持一致，允许在高级参数中修改实际模型标识。
const fixedModelName = computed(() => {
  const recipe = props.recipe;
  if (!props.open || !recipe || deployResult.value) return "";
  return [formParams.model_id, formParams.model_name, recipe.workflow_json?.model_id, recipe.model_repo, recipe.id]
    .map(value => String(value ?? "").trim()).find(Boolean) || "";
});
const fixedMode = computed(() => chosenNode.value?.mode || onlineNodes.value[0]?.mode);
const fixedState = ref<"loading" | "error" | "fixed" | "independent">("loading");
const fixedUnavailable = ref("");
const fixedRetry = ref(0);
const requestFixedKey = ref(false);
const confirmShare = ref(false);
const needsShareConfirm = computed(() => requestFixedKey.value && !confirmShare.value);
const blockedByKey = computed(() => fixedState.value === "loading" || fixedState.value === "error" ||
  !!fixedUnavailable.value || needsShareConfirm.value);

watch([fixedModelName, fixedMode, fixedRetry], ([model, mode], previous, onCleanup) => {
  requestFixedKey.value = false;
  confirmShare.value = false;
  fixedState.value = "loading";
  fixedUnavailable.value = "";
  if (!model || !mode) return;
  const controller = new AbortController();
  const timer = setTimeout(async () => {
    try {
      const params = new URLSearchParams({ model_name: model });
      const result = await apiFetch<components["schemas"]["KeyState"]>(`/api/recipes/fixed-key?${params}`, {
        signal: controller.signal, timeoutMs: 8000
      });
      if (controller.signal.aborted) return;
      fixedUnavailable.value = result?.unavailable_reason || "";
      fixedState.value = typeof result?.enabled !== "boolean" ? "error" : result.enabled ? "fixed" : "independent";
    } catch {
      if (!controller.signal.aborted) fixedState.value = "error";
    }
  }, previous?.[0] && previous[0] !== model ? 200 : 0);
  onCleanup(() => { clearTimeout(timer); controller.abort(); });
}, { immediate: true });

const chosenNodeIsSsh = computed(() => isSshNode(chosenNode.value));
const chosenNodeEndpoint = computed(() => formatSshEndpoint(chosenNode.value, ui.privacyMask));
const chosenNodeDiskBudget = computed(() =>
  evaluateDiskBudget(effectiveDiskGb.value, chosenNode.value, CLOUD_DISK_SAFE_LIMIT_GB, capacity.value?.disk_limit_gb)
);

function formatNodeOption(n: PoolNodeOut): string {
  const srcTag = nodeSourcePrefix(n);
  const cap = capacityById.value.get(n.id);
  const busy = activeModelByNode.value.get(n.id);
  const statusTag = isExclusivelyLocked(n) ? "[已独占]" : needsOccupancyCheck(n) ? "[占用待核实]"
    : !cap ? "" : cap.active_deployments || busy ? `[忙·${busy?.slice(0, 12) || `${cap.active_deployments} 个部署`}]` : "[空闲]";
  const nodeVram = resolveNodeVramForGuard(n, cap);
  const vramGb = (nodeVram.effectiveVramGb || n.vram_total_gb).toFixed(1);
  const vramSuffix = nodeVram.observed ? "" : "待实测";
  const rawRamTotal = Number(cap?.ram_total_gb ?? n.ram_total_gb ?? 0);
  const rawRamAvail = Number(cap?.ram_avail_gb ?? n.ram_avail_gb ?? 0);
  const displayRam = Number.isFinite(rawRamTotal) && rawRamTotal > 0
    ? rawRamTotal
    : Number.isFinite(rawRamAvail) && rawRamAvail > 0
    ? rawRamAvail
    : 0;
  const capacityText = displayRam > 0
    ? `${vramGb}G显存${vramSuffix ? `(${vramSuffix})` : ""} · ${Math.round(displayRam)}G内存`
    : `${vramGb} GB${vramSuffix ? `（${vramSuffix}）` : ""}`;
  return `${srcTag}${statusTag} ${formatNodeLabel(n, ui.privacyMask)} (${capacityText})`;
}

function switchToLowRamMode(): void {
  formParams.low_ram_mode = "on";
  deployError.value = "";
}

function applyRecommendedImageSteps(): void {
  const rec = imageAccelSummary.value?.recommendedSteps;
  if (typeof rec === "number" && rec > 0) {
    formParams.steps = rec;
  }
}

function applyRecommendedVideoSteps(): void {
  const rec = videoAccelSummary.value?.recommendedSteps;
  if (typeof rec === "number" && rec > 0) {
    formParams.steps = rec;
  }
}

// 切换生图或视频 quant_tag 路线时联动同步建议步数（仅在用户尚未手改自定义步数时自动更新，避免覆盖手工输入）
watch(
  () => formParams.quant_tag,
  (nextQuant, prevQuant) => {
    if (!props.open || !props.recipe) return;
    const nextStr = String(nextQuant ?? "").trim();
    const prevStr = String(prevQuant ?? "").trim();
    if (!nextStr || !prevStr || nextStr === prevStr) return;
    const gpu = chosenNode.value?.gpu_type || props.recipe.default_gpu;
    if (isDiffusersImage.value && typeof describeImageAcceleration === "function") {
      const prevSummary = describeImageAcceleration(props.recipe, { ...formParams, quant_tag: prevStr }, gpu);
      const nextSummary = describeImageAcceleration(props.recipe, { ...formParams, quant_tag: nextStr }, gpu);
      const nextSteps = nextSummary?.recommendedSteps;
      const prevSteps = prevSummary?.recommendedSteps ?? Number(props.recipe.workflow_json?.steps ?? 0);
      const curSteps = Number(formParams.steps ?? 0);
      if (
        typeof nextSteps === "number" &&
        nextSteps > 0 &&
        extractedParams.value.some((p) => p.key === "steps") &&
        (!curSteps || curSteps === prevSteps)
      ) {
        formParams.steps = nextSteps;
      }
      return;
    }
    if (isDiffusersVideo.value && typeof describeVideoAcceleration === "function") {
      const prevSummary = describeVideoAcceleration(props.recipe, { ...formParams, quant_tag: prevStr }, gpu);
      const nextSummary = describeVideoAcceleration(props.recipe, { ...formParams, quant_tag: nextStr }, gpu);
      const nextSteps = nextSummary?.recommendedSteps;
      const prevSteps = prevSummary?.recommendedSteps ?? Number(props.recipe.workflow_json?.steps ?? 0);
      const curSteps = Number(formParams.steps ?? 0);
      if (
        typeof nextSteps === "number" &&
        nextSteps > 0 &&
        extractedParams.value.some((p) => p.key === "steps") &&
        (!curSteps || curSteps === prevSteps)
      ) {
        formParams.steps = nextSteps;
      }
    }
  }
);

async function handleSubmit(): Promise<void> {
  if (!props.recipe || !chosenNode.value || deploying.value || !vramStatus.value || blockedByVram.value || ramBlocked.value || coexistBlockedByExclusive.value || blockedByKey.value) return;
  if (needsLockedConfirm.value) {
    deployError.value = "所选显卡已被独占认领，请先勾选确认或改选其他显卡";
    return;
  }
  if (needsReplaceConfirm.value) {
    deployError.value = "请先勾选下方替换确认，或切换为「同卡混部」/「改用空闲显卡」";
    return;
  }
  if (isStrataNativeIQPack.value && String(formParams.spec_mode ?? "").trim().toLowerCase() === "off") {
    deployError.value = "Strata native 索引包（q4_lite / qwen38）受底层引擎硬约束必须启用 --spec >= 2，不支持将投机解码设为 off（不会静默开启）；请改选 auto 或 mtp 后重试";
    return;
  }
  const submittedNode = chosenNode.value;
  deploying.value = true;
  deployError.value = "";
  try {
    const shouldReplace = Boolean(chosenNodeBusyModel.value && busyStrategy.value === "replace" && confirmReplaceBusy.value);
    const replaced = shouldReplace ? props.activeDeployments
      .filter(dep => dep.node_id === submittedNode.id && dep.mode === submittedNode.mode)
      .map(dep => dep.id) : [];
    const submittedHfToken = hfTokenInput.value.trim();
    const basaltVariant = isBasalt.value
      ? String(formParams.basalt_variant ?? props.recipe.basalt_variant ?? props.recipe.workflow_json?.basalt_variant ?? "NVFP4").trim()
      : "";
    const basaltDrafter = isBasalt.value
      ? String(formParams.basalt_drafter ?? props.recipe.basalt_drafter ?? props.recipe.workflow_json?.basalt_drafter ?? "dflash2").trim()
      : "";
    const basaltPleIo =
      isBasalt.value && !isBasaltGlimmer.value
        ? String(formParams.basalt_ple_io ?? props.recipe.basalt_ple_io ?? props.recipe.workflow_json?.basalt_ple_io ?? "ram").trim()
        : "";
    const submittedParams: Record<string, unknown> = {
      ...formParams,
      ...(isBasalt.value
        ? {
            basalt_variant: basaltVariant,
            basalt_drafter: basaltDrafter,
            ...(basaltPleIo ? { basalt_ple_io: basaltPleIo } : {})
          }
        : {})
    };
    const effectiveForceOverride = allowForceOverrideForChosen.value && forceOverride.value;
    const deployBody: Record<string, unknown> = {
      recipe_id: props.recipe.id,
      node_id: submittedNode.id,
      params: submittedParams,
      expected_binding: fixedState.value,
      ...(requestFixedKey.value && fixedState.value === "independent" ? { fixed_model_key: true } : {}),
      ...(chosenNodeLocked.value && confirmLockedNode.value ? { confirm_locked_node: true } : {}),
      ...(submittedHfToken ? { hf_token: submittedHfToken, save_hf_token: saveHfToken.value } : {}),
      ...(isBasalt.value
        ? {
            basalt_variant: basaltVariant,
            basalt_drafter: basaltDrafter,
            ...(basaltPleIo ? { basalt_ple_io: basaltPleIo } : {})
          }
        : {}),
      force_override: effectiveForceOverride,
      replace_existing: shouldReplace
    };
    const dep = await apiFetch<RecipeDeploymentOut>("/api/recipes/deploy", {
      method: "POST",
      body: deployBody
    });
    if (submittedHfToken && saveHfToken.value) {
      const masked = submittedHfToken.length > 8
        ? `${submittedHfToken.slice(0, 4)}****${submittedHfToken.slice(-4)}`
        : "hf_****";
      savedHfTokenInfo.value = {
        ...savedHfTokenInfo.value,
        hasToken: true,
        masked
      };
    }
    hfTokenInput.value = "";
    deployedHostNode.value = submittedNode;
    deployResult.value = dep;
    const notice = dep.gateway_access?.key_notice?.startsWith("已改用该模型的固定密钥") ? "已改用该模型的固定密钥。" : "";
    ui.notify("success", `模型「${dep.recipe_name}」已下发部署`, `${notice}承载显卡：${formatDeploymentNode(dep, submittedNode, ui.privacyMask)}`);
    emit("deployed", dep, replaced);
  } catch (err) {
    if (err instanceof ApiError && err.status === 409) {
      fixedRetry.value++;
      confirmReplaceBusy.value = false;
      confirmLockedNode.value = false;
      retry();
      emit("refresh-nodes");
    }
    const errMsg = err instanceof Error ? err.message : "下发模型部署失败";
    deployError.value = errMsg;
    if (submittedNode.id !== chosenNode.value?.id) {
      ui.notify("error", "原显卡部署失败，请核对所选显卡后重试", errMsg);
    }
  } finally {
    deploying.value = false;
  }
}

function handleRetryDeploy(): void {
  deployResult.value = null;
  deployedHostNode.value = null;
  deployError.value = "";
  confirmReplaceBusy.value = false;
  confirmLockedNode.value = false;
  forceOverride.value = false;
  strategyInitializedNodeId = "";
  ui.notify("info", "已返回部署向导，可降低量化档位、勾选替换模式或更换更大显卡后重试");
}

function goPlayground(): void {
  const dep = deployResult.value;
  if (!dep) return;
  const tab = playgroundModality(dep.gateway_access?.protocol, dep.tuning_protocol, dep.model_name);
  draftStore.setPlaygroundDraft({
    model: dep.model_name,
    modality: toCompatibleDraftModality(tab),
    deploymentId: dep.id,
    nodeId: dep.node_id,
    apiKey: dep.gateway_access?.api_key || undefined,
    sourceLabel: "部署成功直达"
  });
  emit("update:open", false);
  void router.push({ path: "/playground", query: { tab, model: dep.model_name } });
}

function goRacer(): void {
  if (props.recipe && isBasalt.value) {
    const variantSpec = typeof lookupBasaltVariantSpec === "function"
      ? lookupBasaltVariantSpec(
          String(formParams.basalt_variant ?? props.recipe.basalt_variant ?? props.recipe.workflow_json?.basalt_variant ?? "NVFP4"),
          props.recipe.model_repo || props.recipe.id
        )
      : null;
    const required = estimate.value?.required_vram_gb || dynamicVramGb.value || variantSpec?.estimatedVramGb || 36;
    draftStore.setRacerDraft({
      gpuTiers: ["G4-Blackwell-96GB"],
      minVramGb: Math.max(96, calcMinVramGbForRacer(required, false)),
      sourceLabel: `模型「${props.recipe.name}」`
    });
  } else if (props.recipe && estimate.value) {
    // 优先采用顶层显存需求并按安全系数（常规 0.92 / vLLM 0.90）折算最低物理显存，终结 23 GB 仍推荐 L4 的死循环
    const required = estimate.value.required_vram_gb || dynamicVramGb.value;
    const vllm = isVllmRecipe(props.recipe);
    const strata = isStrata.value;
    const targetVram = Math.max(strata ? 24 : 0, calcMinVramGbForRacer(required, vllm));
    let gpuTiers = recommendedRacerTiersForVram(required, props.recipe.default_gpu, vllm);
    if (strata) {
      gpuTiers = gpuTiers.filter((t) => !/^T4/i.test(t));
      if (gpuTiers.length === 0) gpuTiers = ["A100-40GB", "G4-Blackwell-96GB", "A100-80GB"];
    }
    draftStore.setRacerDraft({
      gpuTiers,
      minVramGb: targetVram,
      sourceLabel: `模型「${props.recipe.name}」`
    });
  }
  emit("update:open", false);
  void router.push("/racer");
}
</script>

<template>
  <ModalDialog
    :open="open"
    :title="deployResult ? `已下发 · ${deployResult.recipe_name}` : `部署 · ${recipe?.name || ''}`"
    :subtitle="
      deployResult
        ? `承载节点：${formatDeploymentNode(deployResult, successHostNode, ui.privacyMask)}（${nodeSourceShortLabel(successHostNode)}）· ${
            deployResult.status === 'stopped'
              ? '该部署已停服，网关三件套已失效'
              : deployResult.status === 'failed' || deployResult.status === 'error'
              ? '部署启动异常，请查看下方诊断与远端日志'
              : '网关三件套已自动签发'
          }`
        : recipe
        ? `${estimate ? `${describeEstimate(estimate)} ${dynamicVramGb} GB · ` : ''}预计磁盘 ${effectiveDiskGb} GB · 建议 ${recipe.default_gpu}`
        : ''
    "
    size="lg"
    :busy="deploying"
    @update:open="emit('update:open', $event)"
  >
    <template #icon>
      <span class="recipe-dialog-mark" :class="{ success: deployResult }">
        <CheckCircle2 v-if="deployResult" aria-hidden="true" />
        <Rocket v-else aria-hidden="true" />
      </span>
    </template>

    <DeploySuccessView
      v-if="deployResult"
      :deployment="deployResult"
      :host-node="successHostNode"
      @close="emit('update:open', false)"
      @go-deployments="emit('update:open', false); void router.push('/deployments')"
      @go-playground="goPlayground"
      @retry-deploy="handleRetryDeploy"
    />

    <div v-else-if="recipe" class="space-y-4 text-xs">
      <p v-if="loading" role="status" class="text-nexus-muted">正在核算显存…</p>
      <div v-else-if="estimateError || (chosenNode && !vramStatus)" role="alert" class="flex items-center gap-2 text-amber-700 dark:text-amber-300">
        {{ maskDeploymentText(estimateError, ui.privacyMask, chosenNode) || "未获取到该节点的显存容量" }}
        <button type="button" class="nexus-btn-secondary" @click="retry">重试</button>
      </div>
      <div
        v-if="onlineNodes.length === 0"
        class="recipe-sheet deployment-empty space-y-3 rounded-xl border border-amber-500/35 bg-amber-500/10 p-4 text-amber-800 dark:text-amber-200"
      >
        <div class="flex items-center gap-2 font-semibold">
          <AlertTriangle class="h-4 w-4 shrink-0" />
          当前显卡池暂无在线节点
        </div>
        <p class="leading-relaxed">
          {{ isBasalt ? "Basalt 引擎严格要求 NVIDIA Blackwell 架构（sm_120），请先前往多区域抢卡台获取 G4-Blackwell-96GB 显卡。" : "请先前往多区域抢卡台获取在线显卡，或在" }}<RouterLink v-if="!isBasalt" to="/gpu-pool" class="font-medium underline">显卡池</RouterLink><template v-if="!isBasalt">纳管自有显卡服务器。</template>
        </p>
        <button type="button" class="nexus-btn-primary" :disabled="!estimate && !isBasalt" @click="goRacer">
          {{ isBasalt ? "去抢 G4-Blackwell-96GB 显卡" : "去多区域并发抢卡" }}
          <ArrowRight class="h-3.5 w-3.5" />
        </button>
      </div>

      <div v-else class="recipe-sheet deploy-fields space-y-4">
        <!-- 忙碌显卡双策略选择卡片：支持大显存卡同卡混部或安全替换旧模型 -->
        <div
          v-if="chosenNodeBusyModel"
          class="space-y-2.5 rounded-xl border border-amber-500/40 bg-amber-500/10 p-3.5 text-amber-900 dark:text-amber-200"
        >
          <div class="flex flex-wrap items-center justify-between gap-2">
            <span class="font-semibold">所选显卡正在运行「{{ chosenNodeBusyModel }}」</span>
            <button
              v-if="idleFitNode"
              type="button"
              class="rounded-lg bg-emerald-600 px-2.5 py-1 text-[11px] font-semibold text-white hover:bg-emerald-500"
              @click="chooseNode(idleFitNode.id); confirmReplaceBusy = false"
            >
              改用空闲大卡（{{ (typeof resolveNodeVramForGuard === 'function' ? resolveNodeVramForGuard(idleFitNode, capacityById.get(idleFitNode.id)).effectiveVramGb : (capacityById.get(idleFitNode.id)?.total_vram_gb ?? idleFitNode.vram_total_gb)).toFixed(1) }} GB）→
            </button>
          </div>

          <div class="strategy-grid grid grid-cols-1 gap-2 sm:grid-cols-2">
            <button
              type="button"
              :disabled="!canCoexistOnBusyNode"
              :aria-pressed="busyStrategy === 'coexist'"
              class="flex flex-col gap-0.5 rounded-xl border p-2.5 text-left transition disabled:cursor-not-allowed disabled:opacity-45"
              :class="
                busyStrategy === 'coexist'
                  ? 'border-emerald-500 bg-emerald-500/12 text-emerald-800 dark:text-emerald-200'
                  : 'border-nexus-border bg-nexus-surface/80 text-nexus-text'
              "
              @click="busyStrategy = 'coexist'; confirmReplaceBusy = false"
            >
              <span class="inline-flex items-center gap-1.5 font-semibold">
                <Layers class="h-3.5 w-3.5 text-emerald-500" />
                同卡混部（保留旧模型）
              </span>
              <span class="text-[10px] text-nexus-muted">
                {{
                  coexistBlockedReason
                    ? coexistBlockedReason
                    : canCoexistOnBusyNode
                    ? `合计预估占用在 92% 安全线以内`
                    : `合并占用超 92% 红线，需选择替换模式`
                }}
              </span>
            </button>

            <button
              type="button"
              class="flex flex-col gap-0.5 rounded-xl border p-2.5 text-left transition"
              :aria-pressed="busyStrategy === 'replace'"
              :class="
                busyStrategy === 'replace'
                  ? 'border-amber-500 bg-amber-500/15 text-amber-900 dark:text-amber-200'
                  : 'border-nexus-border bg-nexus-surface/80 text-nexus-text'
              "
              @click="busyStrategy = 'replace'"
            >
              <span class="inline-flex items-center gap-1.5 font-semibold">
                <RefreshCw class="h-3.5 w-3.5 text-amber-500" />
                替换旧模型（释放其显存）
              </span>
              <span class="text-[10px] text-nexus-muted">停服同卡旧模型，保留固定密钥，吊销独立密钥</span>
            </button>
          </div>

          <label v-if="busyStrategy === 'replace'" class="flex cursor-pointer items-center gap-2 pt-0.5">
            <input v-model="confirmReplaceBusy" type="checkbox" class="h-4 w-4 accent-amber-600" />
            <span>我已知晓并确认自动停用该卡上的旧模型以腾出显存</span>
          </label>
          <div
            v-if="autoPortAvoidance && busyStrategy === 'coexist'"
            data-testid="auto-port-avoidance-notice"
            class="flex flex-wrap items-center gap-2 rounded-lg border border-emerald-500/35 bg-emerald-500/12 px-2.5 py-1.5 text-[11px] text-emerald-900 dark:text-emerald-200"
          >
            <span class="rounded-md bg-emerald-600 px-1.5 py-0.5 text-[10px] font-semibold text-white">端口自动避让</span>
            <span>同卡混部已自动避让已占端口，当前分配端口 <strong class="font-mono">{{ autoPortAvoidance.assignedPort }}</strong>（默认 <code class="font-mono">{{ autoPortAvoidance.defaultPort }}</code> 已占用）</span>
          </div>
        </div>

        <!-- 显存评估与可视化分段进度条（含 92% 红线刻度） -->
        <div
          v-if="vramStatus"
          class="deploy-budget space-y-2 rounded-xl border px-3.5 py-3"
          :class="
            vramStatus.level === 'blocked'
              ? 'border-rose-500/40 bg-rose-500/10 text-rose-700 dark:text-rose-300'
              : vramStatus.level === 'tight'
              ? 'border-amber-500/35 bg-amber-500/10 text-amber-700 dark:text-amber-300'
              : 'border-emerald-500/35 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300'
          "
        >
          <div class="flex flex-wrap items-center justify-between gap-2">
            <div class="flex items-center gap-2">
              <ShieldCheck v-if="vramStatus.level === 'safe'" class="h-4 w-4 shrink-0" />
              <AlertTriangle v-else class="h-4 w-4 shrink-0" />
              <span><strong v-if="isStrata">显存（热专家池）· </strong>{{ vramStatus.text }}</span>
            </div>
            <button
              v-if="vramStatus.level === 'blocked'"
              type="button"
              class="inline-flex shrink-0 items-center gap-1 rounded-lg bg-rose-600 px-2.5 py-1 text-[11px] font-semibold text-white hover:bg-rose-500"
              @click="goRacer"
            >
              去抢更大显卡 →
            </button>
          </div>

          <!-- 分段显存条：原有占用（灰蓝）+ 新模型预估（绿/黄/红）+ 92% 安全线 -->
          <div class="space-y-1">
            <div class="deploy-meter relative flex h-2 w-full overflow-hidden rounded-full bg-slate-900/15 dark:bg-slate-950/60">
              <div
                v-if="vramSegments.existingPct > 0"
                class="h-full bg-slate-500/70 transition-all duration-300"
                :style="{ width: `${vramSegments.existingPct}%` }"
                title="同卡已有显存占用"
              />
              <div
                class="h-full transition-all duration-300"
                :class="
                  vramStatus.level === 'blocked'
                    ? 'bg-rose-500'
                    : vramStatus.level === 'tight'
                    ? 'bg-amber-400'
                    : 'bg-emerald-500'
                "
                :style="{ width: `${vramSegments.newPct}%` }"
                title="本次部署预估显存"
              />
              <span
                class="pointer-events-none absolute inset-y-0 w-[2px] bg-rose-500"
                :style="{ left: `${chosenVramGuard?.safeLinePercent ?? 92}%` }"
                :title="chosenVramGuard?.safeLineLabel || '92% 安全红线'"
              />
            </div>
            <div class="flex items-center justify-between font-mono text-[10px] opacity-85">
              <span>预计占 {{ vramSegments.totalPct.toFixed(0) }}%（{{ effectiveTotalNeededGb.toFixed(2) }} / {{ vramSegments.total.toFixed(2) }} GB{{ vramSegments.observed === false ? " · 待实测确认" : "" }}）</span>
              <span>{{ chosenVramGuard?.safeLineLabel || "92% 安全红线" }}</span>
            </div>
          </div>

          <p v-if="hardwareBlocked" role="alert">请切换模型、精度或显卡。</p>
          <label v-else-if="vramOnlyBlocked && allowForceOverrideForChosen" class="flex cursor-pointer items-center gap-2 pt-0.5 text-[11px] font-medium">
            <input v-model="forceOverride" type="checkbox" class="h-4 w-4 accent-rose-600" />
            <span>{{ diskBlocked ? "我已知晓可能触发显存溢出或磁盘空间不足，强制覆盖安全上限继续部署" : "我已知晓可能爆显存（显存溢出），强制覆盖安全红线继续部署" }}</span>
          </label>
        </div>

        <!-- 系统内存（冷专家池）三联预检条（Strata 引擎硬拦截，不可误点小内存卡） -->
        <div
          v-if="ramStatus"
          data-testid="strata-ram-budget"
          class="space-y-2 rounded-xl border px-3.5 py-3"
          :class="
            ramStatus.level === 'blocked'
              ? 'border-rose-500/40 bg-rose-500/10 text-rose-700 dark:text-rose-300'
              : ramStatus.level === 'tight'
              ? 'border-amber-500/35 bg-amber-500/10 text-amber-800 dark:text-amber-200'
              : 'border-emerald-500/35 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300'
          "
        >
          <div class="flex flex-wrap items-center justify-between gap-2">
            <div class="flex items-center gap-2">
              <ShieldCheck v-if="ramStatus.level === 'safe'" class="h-4 w-4 shrink-0" />
              <AlertTriangle v-else class="h-4 w-4 shrink-0" />
              <span><strong>系统内存（冷专家池）· </strong>{{ ramStatus.text }}</span>
            </div>
            <div class="flex flex-wrap items-center gap-1.5">
              <button
                v-if="ramStatus.canSwitchLowRam"
                type="button"
                class="inline-flex shrink-0 items-center gap-1 rounded-lg bg-amber-600 px-2.5 py-1 text-[11px] font-semibold text-white hover:bg-amber-500"
                @click="switchToLowRamMode"
              >
                切换低内存模式（最低 {{ ramStatus.lowMin.toFixed(1) }} GiB）
              </button>
              <button
                v-if="ramStatus.blocked"
                type="button"
                class="inline-flex shrink-0 items-center gap-1 rounded-lg bg-rose-600 px-2.5 py-1 text-[11px] font-semibold text-white hover:bg-rose-500"
                @click="goRacer"
              >
                去抢大内存显卡 →
              </button>
            </div>
          </div>
          <div class="space-y-1">
            <div class="relative flex h-2 w-full overflow-hidden rounded-full bg-slate-900/15 dark:bg-slate-950/60">
              <div
                class="h-full transition-all duration-300"
                :class="
                  ramStatus.level === 'blocked'
                    ? 'bg-rose-500'
                    : ramStatus.level === 'tight'
                    ? 'bg-amber-400'
                    : 'bg-emerald-500'
                "
                :style="{ width: `${Math.min(100, Math.max(4, ramStatus.percent))}%` }"
                title="模型预计所需主机系统内存"
              />
              <span
                class="pointer-events-none absolute inset-y-0 w-[2px] bg-rose-500"
                style="left: 90%"
                title="90% 系统内存安全红线（保留 10% 给系统内核与页缓存）"
              />
            </div>
            <div class="flex flex-wrap items-center justify-between gap-2 font-mono text-[10px] opacity-85">
              <span>
                预计需 {{ ramStatus.requiredRamGb.toFixed(1) }} GiB / 安全可用 {{ ramStatus.safeAvailRamGb.toFixed(1) }} GiB（总 {{ ramStatus.totalRamGb.toFixed(1) }} GiB · {{ ramStatus.observed ? "实测" : "规格估算" }}）
              </span>
              <span>{{ ramStatus.modeUsed === "low_ram" ? "低内存映射模式 · 90% 红线" : "常规常驻模式 · 90% 红线" }}</span>
            </div>
          </div>
        </div>

        <label class="block space-y-1.5">
          <span class="font-medium text-nexus-text">目标算力节点（优先锁定显存充裕的空闲显卡）</span>
          <select :value="selectedNodeId" class="nexus-select w-full truncate bg-nexus-bg"
            @change="chooseNode(($event.target as HTMLSelectElement).value)">
            <option v-if="mustReselectNode" disabled value="">原目标显卡已离线，请重新选择</option>
            <option v-else-if="!selectedNodeId" disabled value="">请选择目标显卡</option>
            <option v-for="node in onlineNodes" :key="node.id" :value="node.id">{{ formatNodeOption(node) }}</option>
          </select>
        </label>
        <label v-if="chosenNodeLocked" class="flex cursor-pointer items-center gap-2 rounded-xl border border-amber-500/35 bg-amber-500/10 px-3 py-2 text-[11px] text-amber-800 dark:text-amber-200">
          <input v-model="confirmLockedNode" type="checkbox" class="h-4 w-4 accent-amber-600" />
          <span>该显卡正被「{{ chosenNodeLockHolder }}」独占使用，我确认仍要部署（可能与其争抢显存）</span>
        </label>
        <div
          v-if="autoPortAvoidance && (!chosenNodeBusyModel || busyStrategy !== 'coexist')"
          data-testid="auto-port-avoidance-notice"
          class="flex flex-wrap items-center gap-2 rounded-xl border border-emerald-500/35 bg-emerald-500/10 px-3 py-2 text-[11px] text-emerald-900 dark:text-emerald-200"
        >
          <span class="rounded-md bg-emerald-600 px-1.5 py-0.5 text-[10px] font-semibold text-white">端口自动避让</span>
          <span>同卡混部已自动避让已占端口，当前分配端口 <strong class="font-mono">{{ autoPortAvoidance.assignedPort }}</strong>（默认 <code class="font-mono">{{ autoPortAvoidance.defaultPort }}</code> 已占用）</span>
        </div>

        <!-- 承载节点来源与磁盘预算提示条（自有主机取消 195 GB 云盘红线误判与计费焦虑） -->
        <div
          v-if="chosenNode"
          class="flex flex-col gap-1.5 rounded-xl border px-3 py-2 text-[11px]"
          :class="
            chosenNodeDiskBudget.exceeds
              ? 'border-rose-500/35 bg-rose-500/10 text-rose-800 dark:text-rose-200'
              : chosenNodeIsSsh
              ? 'border-indigo-500/30 bg-indigo-500/8 text-nexus-text'
              : 'border-nexus-border bg-nexus-elevated/70 text-nexus-muted'
          "
        >
          <div class="flex flex-wrap items-center gap-1.5">
            <span
              class="inline-flex items-center gap-1 rounded-full border px-2 py-0.5 text-[10px] font-semibold"
              :class="nodeSourceBadgeClass(chosenNode)"
            >
              <Server v-if="chosenNodeIsSsh" class="h-3 w-3" />
              {{ nodeSourceShortLabel(chosenNode) }}
            </span>
            <span class="font-medium text-nexus-text">{{ nodeBillingHint(chosenNode) }}</span>
            <span v-if="chosenNodeIsSsh && chosenNodeEndpoint" class="truncate font-mono text-[10px] text-nexus-muted">
              · {{ chosenNodeEndpoint }}
            </span>
          </div>
          <div class="flex items-start gap-1.5 leading-relaxed">
            <HardDrive class="mt-0.5 h-3.5 w-3.5 shrink-0" :class="chosenNodeDiskBudget.exceeds ? 'text-rose-500' : 'text-emerald-500'" />
            <span><strong v-if="isStrata || diskBreakdown">磁盘（含伴生/查表）· </strong>{{ chosenNodeDiskBudget.message }}</span>
          </div>
          <div v-if="(isStrata || diskBreakdown) && diskMeterPercent !== null" class="space-y-1 pt-0.5" data-testid="strata-disk-breakdown">
            <div class="relative flex h-1.5 w-full overflow-hidden rounded-full bg-slate-900/15 dark:bg-slate-950/60">
              <div
                class="h-full transition-all duration-300"
                :class="chosenNodeDiskBudget.exceeds ? 'bg-rose-500' : diskMeterPercent > 80 ? 'bg-amber-400' : 'bg-emerald-500'"
                :style="{ width: `${Math.min(100, Math.max(4, diskMeterPercent))}%` }"
              />
            </div>
            <div v-if="diskBreakdown" class="flex flex-wrap items-center justify-between gap-1 font-mono text-[10px] opacity-85">
              <span>
                主权重 {{ diskBreakdown.weights_gb.toFixed(1) }} GB
                <template v-if="diskBreakdown.table_gb > 0"> · 外置查表 {{ diskBreakdown.table_gb.toFixed(1) }} GB（固态盘直读）</template>
                <template v-if="diskBreakdown.companion_gb > 0"> · 伴生组件 {{ diskBreakdown.companion_gb.toFixed(1) }} GB</template>
                · 引擎 {{ diskBreakdown.engine_gb.toFixed(1) }} GB
              </span>
              <span>{{ effectiveDiskGb.toFixed(1) }} / {{ chosenNodeDiskBudget.referenceLimitGb?.toFixed(1) }} GB</span>
            </div>
          </div>
          <label
            v-if="diskBlocked && !vramOnlyBlocked && allowForceOverrideForChosen"
            class="flex cursor-pointer items-center gap-2 pt-0.5 font-medium text-rose-800 dark:text-rose-200"
          >
            <input v-model="forceOverride" type="checkbox" class="h-4 w-4 accent-rose-600" />
            <span>我已知晓磁盘空间可能不足，强制覆盖磁盘安全上限继续部署</span>
          </label>
        </div>

        <div class="space-y-2 rounded-xl border border-nexus-border bg-nexus-elevated/70 px-3 py-2">
          <div class="flex flex-wrap items-center gap-x-3">
            <FixedKeySwitch
              :checked="fixedState === 'fixed' || requestFixedKey"
              :disabled="fixedState !== 'independent' || deploying"
              aria-describedby="fixed-key-hint"
              @toggle="requestFixedKey = !requestFixedKey; confirmShare = false"
            />
            <span class="min-w-0 break-all font-mono text-nexus-muted">{{ fixedModelName }}</span>
          </div>
          <p id="fixed-key-hint" aria-live="polite" class="leading-relaxed text-nexus-secondary">
            <template v-if="fixedState === 'loading'">正在查询固定密钥设置…</template>
            <template v-else-if="fixedState === 'error'">
              暂时无法查询密钥设置，请重试后再部署。
              <button type="button" class="text-nexus-accent underline" @click="fixedRetry++">重新查询</button>
            </template>
            <template v-else-if="fixedUnavailable">
              {{ fixedUnavailable }} 请到「网关试验场」的「密钥」中处理。若当前无部署，可选择「解除固定并停用」，然后重新查询。
              <button type="button" class="text-nexus-accent underline" @click="fixedRetry++">重新查询</button>
            </template>
            <template v-else-if="fixedState === 'fixed'">
              已开启，本次部署沿用固定密钥。有在线部署时可在「在线模型」管理。全部停服后，请到「网关试验场」的「密钥」中选择「解除固定并停用」。
            </template>
            <template v-else>
              开启后，当前运行模式下，模型标识相同的所有显卡共用一把密钥。停服保留，换卡部署自动沿用。
            </template>
          </p>
          <div v-if="requestFixedKey" class="space-y-1 leading-relaxed text-amber-800 dark:text-amber-200">
            <p>如已有同模型在线，将沿用最早仍在线的部署密钥。要指定保留哪把密钥，请先到「在线模型」从对应显卡开启。</p>
            <label class="flex cursor-pointer items-center gap-2">
              <input v-model="confirmShare" :disabled="deploying" type="checkbox" class="accent-amber-600" />
              <span>我确认共用密钥，其他在线部署的旧密钥将立即失效。</span>
            </label>
          </div>
        </div>

        <div
          v-if="needsHfToken"
          class="space-y-2 rounded-xl border px-3.5 py-2.5 text-[11px]"
          :class="hasEffectiveHfToken ? 'border-emerald-500/35 bg-emerald-500/8 text-nexus-text' : 'border-amber-500/40 bg-amber-500/10 text-amber-900 dark:text-amber-200'"
        >
          <div class="flex flex-wrap items-center justify-between gap-2">
            <span class="inline-flex items-center gap-1.5 font-semibold">
              <ShieldCheck v-if="hasEffectiveHfToken" class="h-3.5 w-3.5 text-emerald-600 dark:text-emerald-400" />
              <AlertTriangle v-else class="h-3.5 w-3.5 text-amber-600 dark:text-amber-400" />
              HuggingFace 门禁旗舰授权
            </span>
            <div class="flex flex-wrap items-center gap-2.5">
              <a
                v-if="safeHref(recipe?.source_url)"
                :href="safeHref(recipe?.source_url)"
                target="_blank"
                rel="noopener noreferrer"
                class="font-medium text-nexus-accent underline hover:opacity-80"
              >1. 去模型主页同意协议 ↗</a>
              <a
                href="https://huggingface.co/settings/tokens"
                target="_blank"
                rel="noopener noreferrer"
                class="font-medium text-nexus-accent underline hover:opacity-80"
              >2. 获取读取令牌 ↗</a>
            </div>
          </div>
          <p v-if="savedHfTokenInfo.hasToken" class="leading-relaxed text-nexus-secondary">
            已检测到系统加密托管的令牌 <code class="font-mono">{{ ui.privacyMask ? '已隐藏' : savedHfTokenInfo.masked }}</code>，可直接部署；如需本次更换可在下方输入。
          </p>
          <p v-else-if="savedHfTokenInfo.hasEnv" class="leading-relaxed text-nexus-secondary">
            已检测到宿主机环境变量 <code class="font-mono">HF_TOKEN</code> 生效，可直接部署。
          </p>
          <p v-else class="leading-relaxed">
            该模型受官方门禁保护：请先在上方模型主页点击同意协议，再粘贴您的 HuggingFace 读取令牌（<code class="font-mono">hf_...</code>）。
          </p>
          <input
            v-model="hfTokenInput"
            type="password"
            autocomplete="off"
            :placeholder="savedHfTokenInfo.hasToken || savedHfTokenInfo.hasEnv ? '留空自动沿用已存令牌，或输入新令牌覆盖' : '粘贴您的 HuggingFace 读取令牌（hf_...）'"
            class="nexus-input bg-nexus-bg py-1.5 font-mono"
          />
          <label v-if="hfTokenInput.trim()" class="flex cursor-pointer items-center gap-2 text-nexus-secondary">
            <input v-model="saveHfToken" type="checkbox" class="h-3.5 w-3.5 accent-sky-600" />
            <span>加密保存到「系统设置」，后续部署其他门禁旗舰免重复填写</span>
          </label>
        </div>

        <div v-if="showTopQuantParam || contextParam" class="inference-options grid grid-cols-1 gap-3 sm:grid-cols-2">
          <label v-if="showTopQuantParam && quantParam" class="block space-y-1.5">
            <span class="font-medium text-nexus-text">{{ quantParam.label || "模型精度与量化档位" }}</span>
            <select
              v-if="quantParam.options && quantParam.options.length > 0"
              v-model="formParams[quantParam.key]"
              class="nexus-select bg-nexus-bg"
            >
              <option v-for="opt in quantParam.options" :key="opt" :value="opt">{{ formatQuantLabel(opt) }}</option>
            </select>
            <input v-else v-model="formParams[quantParam.key]" type="text" class="nexus-input bg-nexus-bg font-mono" />
          </label>

          <div v-if="contextParam" class="space-y-1.5">
            <span class="block font-medium text-nexus-text">{{ contextParam.label || "上下文长度窗口" }}</span>
            <div class="context-choices grid grid-cols-3 gap-1.5 sm:grid-cols-4">
              <button
                v-for="ctx in CONTEXT_PRESETS"
                :key="ctx.value"
                type="button"
                :title="`${ctx.label}（${ctx.value.toLocaleString('zh-CN')} 词元 · ${ctx.desc}）`"
                class="min-h-[36px] rounded-lg border py-1.5 text-center font-mono text-[11px] transition sm:min-h-0"
                :class="
                  matchesContextPreset(Number(formParams[contextParam.key]), ctx)
                    ? 'border-sky-500 bg-sky-500/15 font-semibold text-sky-600 dark:text-sky-400'
                    : 'border-nexus-border bg-nexus-elevated text-nexus-muted hover:text-nexus-text'
                "
                @click="formParams[contextParam.key] = ctx.value"
              >
                {{ ctx.label }}
              </button>
            </div>
          </div>
        </div>

        <div
          v-if="imageAccelSummary"
          data-testid="image-accel-section"
          class="space-y-2.5 rounded-xl border border-violet-500/30 bg-violet-500/5 px-3.5 py-3 text-[11px]"
        >
          <div class="flex flex-wrap items-center justify-between gap-2">
            <span class="inline-flex items-center gap-1.5 font-semibold text-nexus-text">
              <Zap class="h-3.5 w-3.5 text-violet-500" />
              L4 生图加速引擎
            </span>
            <div class="flex flex-wrap items-center gap-1.5">
              <span
                v-for="b in imageAccelSummary.badges"
                :key="b.label"
                class="rounded-md px-1.5 py-0.5 text-[10px] font-medium"
                :class="
                  b.tone === 'emerald'
                    ? 'bg-emerald-500/12 text-emerald-800 dark:text-emerald-300'
                    : b.tone === 'sky'
                    ? 'bg-sky-500/12 text-sky-800 dark:text-sky-300'
                    : b.tone === 'amber'
                    ? 'bg-amber-500/15 text-amber-900 dark:text-amber-300'
                    : b.tone === 'rose'
                    ? 'bg-rose-500/15 text-rose-800 dark:text-rose-300'
                    : 'bg-slate-500/12 text-slate-700 dark:text-slate-300'
                "
              >{{ b.label }}</span>
            </div>
          </div>
          <div
            v-if="imageAccelSummary.stepHint"
            data-testid="image-step-hint"
            class="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-violet-500/20 bg-violet-500/8 px-2.5 py-1.5 text-nexus-text"
          >
            <span class="leading-relaxed">{{ imageAccelSummary.stepHint }}</span>
            <button
              v-if="
                imageAccelSummary.recommendedSteps &&
                extractedParams.some((p) => p.key === 'steps') &&
                Number(formParams.steps) !== imageAccelSummary.recommendedSteps
              "
              type="button"
              class="shrink-0 rounded-md bg-violet-600 px-2 py-0.5 text-[10px] font-semibold text-white hover:bg-violet-500"
              @click="applyRecommendedImageSteps"
            >
              套用 {{ imageAccelSummary.recommendedSteps }} 步
            </button>
          </div>
          <div v-if="imageAccelSummary.warnings.length > 0" class="space-y-1">
            <p
              v-for="warn in imageAccelSummary.warnings"
              :key="warn"
              class="flex items-start gap-1.5 leading-relaxed text-amber-800 dark:text-amber-200"
            >
              <AlertTriangle class="mt-0.5 h-3.5 w-3.5 shrink-0 text-amber-600 dark:text-amber-400" />
              <span>{{ warn }}</span>
            </p>
          </div>
          <div v-if="imageAccelSummary.tips.length > 0" class="space-y-1">
            <p
              v-for="tip in imageAccelSummary.tips"
              :key="tip"
              class="leading-relaxed text-nexus-secondary"
            >
              {{ tip }}
            </p>
          </div>
          <div v-if="imageAccelParams.length > 0" class="grid grid-cols-1 gap-2.5 pt-0.5 sm:grid-cols-2">
            <label v-for="p in imageAccelParams" :key="p.key" class="block space-y-1">
              <span class="font-medium text-nexus-muted">{{ imageParamLabel(p) }}</span>
              <select
                v-if="p.options && p.options.length > 0"
                v-model="formParams[p.key]"
                class="nexus-select bg-nexus-bg py-1.5"
              >
                <option v-for="opt in p.options" :key="opt" :value="opt">{{ formatAdvancedOptionLabel(p.key, opt) }}</option>
              </select>
              <input
                v-else
                v-model="formParams[p.key]"
                :type="p.type === 'number' || p.type === 'integer' ? 'number' : 'text'"
                class="nexus-input bg-nexus-bg py-1.5 font-mono"
              />
            </label>
          </div>
        </div>

        <div
          v-if="videoAccelSummary"
          data-testid="video-accel-section"
          class="space-y-2.5 rounded-xl border border-sky-500/35 bg-sky-500/8 px-3.5 py-3 text-[11px] dark:border-sky-400/35 dark:bg-sky-950/35"
        >
          <div class="flex flex-wrap items-center justify-between gap-2">
            <span class="inline-flex items-center gap-1.5 font-semibold text-nexus-text">
              <Zap class="h-3.5 w-3.5 text-sky-600 dark:text-sky-400" />
              L4 视频加速引擎
            </span>
            <div class="flex flex-wrap items-center gap-1.5">
              <span
                v-for="b in videoAccelSummary.badges"
                :key="b.label"
                class="rounded-md px-1.5 py-0.5 text-[10px] font-medium"
                :class="
                  b.tone === 'emerald'
                    ? 'bg-emerald-500/15 text-emerald-900 dark:text-emerald-200'
                    : b.tone === 'sky'
                    ? 'bg-sky-500/15 text-sky-900 dark:text-sky-200'
                    : b.tone === 'amber'
                    ? 'bg-amber-500/18 text-amber-950 dark:text-amber-200'
                    : b.tone === 'rose'
                    ? 'bg-rose-500/18 text-rose-900 dark:text-rose-200'
                    : 'bg-slate-500/15 text-slate-800 dark:text-slate-200'
                "
              >{{ b.label }}</span>
            </div>
          </div>
          <div
            v-if="videoAccelSummary.stepHint"
            data-testid="video-step-hint"
            class="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-sky-500/25 bg-sky-500/10 px-2.5 py-1.5 text-nexus-text dark:border-sky-400/25 dark:bg-sky-900/30"
          >
            <span class="leading-relaxed">{{ videoAccelSummary.stepHint }}</span>
            <button
              v-if="
                videoAccelSummary.recommendedSteps &&
                extractedParams.some((p) => p.key === 'steps') &&
                Number(formParams.steps) !== videoAccelSummary.recommendedSteps
              "
              type="button"
              class="shrink-0 rounded-md bg-sky-600 px-2 py-0.5 text-[10px] font-semibold text-white hover:bg-sky-500"
              @click="applyRecommendedVideoSteps"
            >
              套用 {{ videoAccelSummary.recommendedSteps }} 步
            </button>
          </div>
          <p
            v-if="videoAccelSummary.frameGridHint"
            data-testid="video-frame-grid-hint"
            class="rounded-lg border border-nexus-border bg-nexus-surface/80 px-2.5 py-1.5 leading-relaxed text-nexus-text"
          >
            {{ videoAccelSummary.frameGridHint }}
          </p>
          <div v-if="videoAccelSummary.warnings.length > 0" class="space-y-1">
            <p
              v-for="warn in videoAccelSummary.warnings"
              :key="warn"
              class="flex items-start gap-1.5 leading-relaxed text-amber-900 dark:text-amber-200"
            >
              <AlertTriangle class="mt-0.5 h-3.5 w-3.5 shrink-0 text-amber-600 dark:text-amber-400" />
              <span>{{ warn }}</span>
            </p>
          </div>
          <div v-if="videoAccelSummary.tips.length > 0" class="space-y-1">
            <p
              v-for="tip in videoAccelSummary.tips"
              :key="tip"
              class="leading-relaxed text-nexus-secondary"
            >
              {{ tip }}
            </p>
          </div>
          <div v-if="videoAccelParams.length > 0" class="grid grid-cols-1 gap-2.5 pt-0.5 sm:grid-cols-2">
            <label v-for="p in videoAccelParams" :key="p.key" class="block space-y-1">
              <span class="font-medium text-nexus-muted">{{ imageParamLabel(p) }}</span>
              <select
                v-if="p.options && p.options.length > 0"
                v-model="formParams[p.key]"
                class="nexus-select bg-nexus-bg py-1.5"
              >
                <option v-for="opt in p.options" :key="opt" :value="opt">{{ formatAdvancedOptionLabel(p.key, opt) }}</option>
              </select>
              <input
                v-else
                v-model="formParams[p.key]"
                :type="p.type === 'number' || p.type === 'integer' ? 'number' : 'text'"
                class="nexus-input bg-nexus-bg py-1.5 font-mono"
              />
            </label>
          </div>
        </div>

        <div
          v-if="audioAccelSummary"
          data-testid="audio-accel-section"
          class="space-y-2.5 rounded-xl border border-emerald-500/35 bg-emerald-500/8 px-3.5 py-3 text-[11px] dark:border-emerald-400/35 dark:bg-emerald-950/30"
        >
          <div class="flex flex-wrap items-center justify-between gap-2">
            <span class="inline-flex items-center gap-1.5 font-semibold text-nexus-text">
              <Zap class="h-3.5 w-3.5 text-emerald-600 dark:text-emerald-400" />
              L4 语音并发与流式引擎
            </span>
            <div class="flex flex-wrap items-center gap-1.5">
              <span
                v-for="b in audioAccelSummary.badges"
                :key="b.label"
                class="rounded-md px-1.5 py-0.5 text-[10px] font-medium"
                :class="
                  b.tone === 'emerald'
                    ? 'bg-emerald-500/15 text-emerald-900 dark:text-emerald-200'
                    : b.tone === 'sky'
                    ? 'bg-sky-500/15 text-sky-900 dark:text-sky-200'
                    : b.tone === 'amber'
                    ? 'bg-amber-500/18 text-amber-950 dark:text-amber-200'
                    : b.tone === 'rose'
                    ? 'bg-rose-500/18 text-rose-900 dark:text-rose-200'
                    : 'bg-slate-500/15 text-slate-800 dark:text-slate-200'
                "
              >{{ b.label }}</span>
            </div>
          </div>
          <div class="grid grid-cols-1 gap-1.5 rounded-lg border border-nexus-border bg-nexus-surface/80 px-2.5 py-2 text-nexus-text sm:grid-cols-2">
            <div><span class="text-nexus-muted">并发策略：</span><span class="font-medium">{{ audioAccelSummary.concurrencyLabel }}</span></div>
            <div><span class="text-nexus-muted">流式模式：</span><span class="font-medium">{{ audioAccelSummary.streamingLabel }}</span></div>
            <div class="sm:col-span-2">
              <span class="text-nexus-muted">同卡常驻：</span>
              <span
                class="font-medium"
                :class="audioAccelSummary.supportsCoResident ? 'text-emerald-800 dark:text-emerald-300' : 'text-amber-900 dark:text-amber-200'"
              >{{ audioAccelSummary.coResidentHint }}</span>
            </div>
          </div>
          <div v-if="audioAccelSummary.warnings.length > 0" class="space-y-1">
            <p
              v-for="warn in audioAccelSummary.warnings"
              :key="warn"
              class="flex items-start gap-1.5 leading-relaxed text-amber-900 dark:text-amber-200"
            >
              <AlertTriangle class="mt-0.5 h-3.5 w-3.5 shrink-0 text-amber-600 dark:text-amber-400" />
              <span>{{ warn }}</span>
            </p>
          </div>
          <div v-if="audioAccelSummary.tips.length > 0" class="space-y-1">
            <p
              v-for="tip in audioAccelSummary.tips"
              :key="tip"
              class="leading-relaxed text-nexus-secondary"
            >
              {{ tip }}
            </p>
          </div>
          <div v-if="audioAccelParams.length > 0" class="grid grid-cols-1 gap-2.5 pt-0.5 sm:grid-cols-2">
            <label v-for="p in audioAccelParams" :key="p.key" class="block space-y-1">
              <span class="font-medium text-nexus-muted">{{ imageParamLabel(p) }}</span>
              <select
                v-if="p.options && p.options.length > 0"
                v-model="formParams[p.key]"
                class="nexus-select bg-nexus-bg py-1.5"
              >
                <option v-for="opt in p.options" :key="opt" :value="opt">{{ formatAdvancedOptionLabel(p.key, opt) }}</option>
              </select>
              <input
                v-else
                v-model="formParams[p.key]"
                :type="p.type === 'number' || p.type === 'integer' ? 'number' : 'text'"
                class="nexus-input bg-nexus-bg py-1.5 font-mono"
              />
            </label>
          </div>
        </div>

        <div
          v-if="isStrata && strataConfigParams.length > 0"
          data-testid="strata-config-section"
          class="space-y-2.5 rounded-xl border border-indigo-500/30 bg-indigo-500/5 px-3.5 py-3 text-[11px]"
        >
          <div class="flex flex-wrap items-center justify-between gap-2">
            <span class="inline-flex items-center gap-1.5 font-semibold text-nexus-text">
              <Zap class="h-3.5 w-3.5 text-indigo-500" />
              Strata 混合分层引擎配置（整卡独占 · 禁同卡混部）
            </span>
            <span class="rounded-md bg-indigo-500/12 px-1.5 py-0.5 text-[10px] font-medium text-indigo-700 dark:text-indigo-300">
              热专家显存 + 冷专家内存
            </span>
          </div>
          <div class="grid grid-cols-1 gap-2.5 sm:grid-cols-2">
            <label v-for="p in strataConfigParams" :key="p.key" class="block space-y-1">
              <span class="font-medium text-nexus-muted">{{ p.label || p.key }}</span>
              <select
                v-if="p.options && p.options.length > 0"
                v-model="formParams[p.key]"
                class="nexus-select bg-nexus-bg py-1.5"
              >
                <option v-for="opt in p.options" :key="opt" :value="opt">{{ formatAdvancedOptionLabel(p.key, opt) }}</option>
              </select>
              <input
                v-else
                v-model="formParams[p.key]"
                type="text"
                class="nexus-input bg-nexus-bg py-1.5 font-mono"
              />
            </label>
          </div>
        </div>

        <div
          v-if="isBasalt"
          data-testid="basalt-config-section"
          class="space-y-2.5 rounded-xl border border-cyan-500/35 bg-cyan-500/8 px-3.5 py-3 text-[11px] dark:border-cyan-400/35 dark:bg-cyan-950/30"
        >
          <div class="flex flex-wrap items-center justify-between gap-2">
            <span class="inline-flex items-center gap-1.5 font-semibold text-nexus-text">
              <Zap class="h-3.5 w-3.5 text-cyan-600 dark:text-cyan-400" />
              Basalt G4 Blackwell 专属引擎配置（仅支持 sm_120）
            </span>
            <span
              v-if="basaltBudgetPreview"
              data-testid="basalt-budget-badge"
              class="rounded-md bg-cyan-500/15 px-1.5 py-0.5 font-mono text-[10px] font-medium text-cyan-900 dark:text-cyan-200"
            >
              {{ basaltBudgetPreview.variant }} 权重 {{ basaltBudgetPreview.weightsGb.toFixed(2) }} GiB · 预估 {{ basaltBudgetPreview.totalVramGb.toFixed(1) }} GiB
            </span>
          </div>
          <p class="leading-relaxed text-nexus-secondary">
            单包内置 PLE 词元嵌入、视觉分支与 MTP/DFlash2 投机草稿；严格限定 NVIDIA Blackwell（G4-Blackwell-96GB，驱动 ≥ 580.95.05）。
          </p>
          <div v-if="basaltConfigParams && basaltConfigParams.length > 0" class="grid grid-cols-1 gap-2.5 sm:grid-cols-2">
            <label v-for="p in basaltConfigParams" :key="p.key" class="block space-y-1">
              <span class="font-medium text-nexus-muted">{{ p.label || p.key }}</span>
              <select
                v-if="p.options && p.options.length > 0"
                v-model="formParams[p.key]"
                :data-testid="`basalt-param-${p.key}`"
                class="nexus-select bg-nexus-bg py-1.5"
              >
                <option v-for="opt in p.options" :key="opt" :value="opt">{{ formatAdvancedOptionLabel(p.key, opt) }}</option>
              </select>
              <input
                v-else
                v-model="formParams[p.key]"
                :data-testid="`basalt-param-${p.key}`"
                :type="p.type === 'number' || p.type === 'integer' ? 'number' : 'text'"
                class="nexus-input bg-nexus-bg py-1.5 font-mono"
              />
            </label>
          </div>
        </div>

        <div
          v-if="vllmAccelSummary"
          class="space-y-2.5 rounded-xl border border-sky-500/30 bg-sky-500/5 px-3.5 py-3 text-[11px]"
        >
          <div class="flex flex-wrap items-center justify-between gap-2">
            <span class="inline-flex items-center gap-1.5 font-semibold text-nexus-text">
              <Zap class="h-3.5 w-3.5 text-sky-500" />
              G4 / vLLM 推理加速引擎
            </span>
            <div class="flex flex-wrap items-center gap-1.5">
              <span
                v-for="b in vllmAccelSummary.badges"
                :key="b.label"
                class="rounded-md px-1.5 py-0.5 text-[10px] font-medium"
                :class="
                  b.tone === 'emerald'
                    ? 'bg-emerald-500/12 text-emerald-700 dark:text-emerald-300'
                    : b.tone === 'sky'
                    ? 'bg-sky-500/12 text-sky-700 dark:text-sky-300'
                    : b.tone === 'amber'
                    ? 'bg-amber-500/15 text-amber-800 dark:text-amber-300'
                    : 'bg-slate-500/12 text-slate-600 dark:text-slate-300'
                "
              >{{ b.label }}</span>
            </div>
          </div>
          <p v-if="vllmAccelSummary.g4Tip" class="leading-relaxed text-nexus-secondary">
            {{ vllmAccelSummary.g4Tip }}
          </p>
          <div v-if="vllmAccelParams.length > 0" class="grid grid-cols-1 gap-2.5 pt-0.5 sm:grid-cols-2">
            <label v-for="p in vllmAccelParams" :key="p.key" class="block space-y-1">
              <span class="font-medium text-nexus-muted">{{ p.label || p.key }}</span>
              <select
                v-if="p.options && p.options.length > 0"
                v-model="formParams[p.key]"
                class="nexus-select bg-nexus-bg py-1.5"
              >
                <option v-for="opt in p.options" :key="opt" :value="opt">{{ formatAdvancedOptionLabel(p.key, opt) }}</option>
              </select>
              <input
                v-else
                v-model="formParams[p.key]"
                :type="p.type === 'number' || p.type === 'integer' ? 'number' : 'text'"
                min="1"
                max="8"
                class="nexus-input bg-nexus-bg py-1.5 font-mono"
              />
            </label>
          </div>
        </div>

        <div
          v-if="uncensoredLoraInfo"
          class="space-y-1.5 rounded-xl border px-3.5 py-2.5 text-[11px]"
          :class="uncensoredLoraInfo.available ? 'border-nexus-border bg-nexus-elevated/80 text-nexus-text' : 'border-nexus-border/70 bg-nexus-elevated/40 text-nexus-muted opacity-75'"
        >
          <div class="flex flex-wrap items-center justify-between gap-2">
            <label
              class="inline-flex items-center gap-2 font-medium"
              :class="uncensoredLoraInfo.available ? 'cursor-pointer text-nexus-text' : 'cursor-not-allowed text-nexus-muted'"
            >
              <input
                v-model="uncensoredLoraEnabled"
                type="checkbox"
                :disabled="!uncensoredLoraInfo.available || deploying"
                class="h-4 w-4 accent-sky-600 disabled:cursor-not-allowed disabled:opacity-50"
              />
              <span>无审查 LoRA 开关</span>
            </label>
            <span
              v-if="uncensoredLoraInfo.available"
              class="rounded-md bg-sky-500/12 px-1.5 py-0.5 text-[10px] font-medium text-sky-700 dark:text-sky-300"
            >{{ uncensoredLoraEnabled ? `已开启 · 显存账 +${uncensoredLoraInfo.vramDeltaGb} GiB` : `默认关 · 开启显存 +${uncensoredLoraInfo.vramDeltaGb} GiB` }}</span>
            <span
              v-else
              class="rounded-md bg-slate-500/15 px-1.5 py-0.5 text-[10px] font-medium text-slate-600 dark:text-slate-300"
            >{{ uncensoredLoraInfo.fullModelHint ? "走整模型路线" : "无可用 LoRA" }}</span>
          </div>
          <p v-if="uncensoredLoraInfo.available" class="leading-relaxed text-nexus-secondary">
            同底座 LoRA：<code class="font-mono">{{ uncensoredLoraInfo.repo }}</code> / <code class="font-mono">{{ uncensoredLoraInfo.file }}</code>（{{ uncensoredLoraInfo.sizeLabel }} · {{ uncensoredLoraInfo.license }}）。<template v-if="uncensoredLoraInfo.fullModelHint">{{ uncensoredLoraInfo.fullModelHint }}。</template>
          </p>
          <p v-else class="leading-relaxed text-nexus-muted">
            {{ uncensoredLoraInfo.disabledReason }}
          </p>
        </div>

        <div v-if="otherParams.length > 0" class="rounded-xl border border-nexus-border bg-nexus-elevated">
          <button
            type="button"
            class="advanced-control flex w-full items-center justify-between gap-2 px-3.5 py-2.5 text-left font-medium text-nexus-text"
            :aria-expanded="advancedOpen"
            @click="advancedOpen = !advancedOpen"
          >
            <span class="inline-flex items-center gap-1.5">
              <SlidersHorizontal class="h-3.5 w-3.5 text-sky-500" />
              高级运行参数（已预填官方最优值，新手无需修改）
            </span>
            <ChevronUp v-if="advancedOpen" class="h-4 w-4 text-nexus-muted" />
            <ChevronDown v-else class="h-4 w-4 text-nexus-muted" />
          </button>
          <div v-if="advancedOpen" class="grid grid-cols-1 gap-3 border-t border-nexus-border p-3.5 sm:grid-cols-2">
            <div v-for="p in otherParams" :key="p.key" class="block space-y-1">
              <label
                v-if="p.type === 'boolean'"
                class="flex min-h-[38px] cursor-pointer items-center justify-between gap-2 rounded-lg border border-nexus-border bg-nexus-surface px-3 py-1.5"
              >
                <span class="text-nexus-text">{{ p.label || p.key }}</span>
                <span class="inline-flex items-center gap-1.5 text-[11px] text-nexus-muted">
                  <input
                    :checked="Boolean(formParams[p.key])"
                    type="checkbox"
                    class="h-4 w-4 accent-sky-600"
                    @change="formParams[p.key] = ($event.target as HTMLInputElement).checked"
                  />
                  <span>{{ formParams[p.key] ? "开启" : "关闭" }}</span>
                </span>
              </label>
              <label v-else class="block space-y-1">
                <span class="flex items-center justify-between gap-2 text-nexus-muted">
                  <span>{{ p.label || p.key }}</span>
                  <span
                    v-if="autoPortAvoidance && p.key === portParamKey"
                    class="rounded bg-emerald-500/15 px-1.5 py-0.5 font-mono text-[10px] font-medium text-emerald-700 dark:text-emerald-300"
                  >已避让 {{ autoPortAvoidance.defaultPort }}→{{ autoPortAvoidance.assignedPort }}</span>
                </span>
                <select
                  v-if="p.options && p.options.length > 0"
                  v-model="formParams[p.key]"
                  class="nexus-select bg-nexus-surface py-1.5"
                >
                  <option v-for="opt in p.options" :key="opt" :value="opt">{{ formatAdvancedOptionLabel(p.key, opt) }}</option>
                </select>
                <input
                  v-else
                  v-model="formParams[p.key]"
                  :type="p.type === 'number' || p.type === 'integer' ? 'number' : 'text'"
                  class="nexus-input bg-nexus-surface py-1.5 font-mono"
                />
              </label>
            </div>
          </div>
        </div>

        <div
          v-if="deployError"
          class="space-y-2 rounded-xl border border-rose-500/35 bg-rose-500/10 p-3 text-rose-700 dark:text-rose-300"
        >
          <div>{{ maskDeploymentText(deployError, ui.privacyMask, chosenNode) }}</div>
          <label
            v-if="!hardwareBlocked && allowForceOverrideForChosen && /显存|磁盘|防爆|上限|force_override/i.test(deployError)"
            class="flex cursor-pointer items-center gap-2 font-medium"
          >
            <input v-model="forceOverride" type="checkbox" class="h-4 w-4 accent-rose-600" />
            <span>我已知晓爆显存或爆盘风险，强制覆盖安全红线部署</span>
          </label>
        </div>
      </div>
    </div>

    <template v-if="!deployResult" #footer>
      <button type="button" :disabled="deploying" class="nexus-btn-secondary" @click="emit('update:open', false)">
        取消
      </button>
      <button
        v-if="onlineNodes.length > 0"
        type="button"
        :disabled="deploying || !vramStatus || blockedByVram || ramBlocked || coexistBlockedByExclusive || needsReplaceConfirm || needsLockedConfirm || blockedByKey"
        class="inline-flex items-center gap-1.5 rounded-xl px-4 py-2 text-xs font-semibold text-white shadow-sm transition disabled:cursor-not-allowed disabled:opacity-45"
        :class="chosenNodeBusyModel && busyStrategy === 'replace' ? 'bg-amber-600 hover:bg-amber-500' : 'nexus-btn-primary'"
        @click="void handleSubmit()"
      >
        <Rocket class="h-3.5 w-3.5" />
        {{
          deploying
            ? "正在下发部署..."
            : mustReselectNode
            ? "请重新选择目标显卡"
            : estimate && !chosenNode
            ? "请选择目标显卡"
            : !vramStatus
            ? (loading ? "正在核算显存…" : "等待显存估算")
            : isBasalt && hardwareBlocked
            ? "需 G4 Blackwell 显卡（不可强制覆盖）"
            : hardwareBlocked
            ? "所选显卡与当前精度不兼容"
            : ramBlocked
            ? "系统内存不足（请切低内存或换大内存卡）"
            : coexistBlockedByExclusive
            ? "Strata 禁止同卡混部（请选择替换或空闲卡）"
            : blockedByVram && vramOnlyBlocked && diskBlocked
            ? "显存与磁盘均超上限（请换卡或勾选覆盖）"
            : blockedByVram && diskBlocked && !vramOnlyBlocked
            ? "磁盘超上限（请降档、清盘或勾选覆盖）"
            : blockedByVram
            ? "显存超红线（请换卡或勾选覆盖）"
            : chosenNodeBusyModel && busyStrategy === "replace"
            ? "替换旧模型并一键部署"
            : chosenNodeBusyModel
            ? "同卡混部并一键部署"
            : "确认一键部署"
        }}
      </button>
    </template>
  </ModalDialog>
</template>
