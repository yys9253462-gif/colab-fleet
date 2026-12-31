<script setup lang="ts">
// 六档显卡显存与 195GB 磁盘防爆预检矩阵弹窗（对接 POST /api/recipes/vram-matrix）
import { computed, reactive, ref, watch } from "vue";
import { useRouter } from "vue-router";
import { AlertTriangle, ArrowRight, Calculator, CheckCircle2, Cpu, HardDrive, ShieldAlert } from "lucide-vue-next";
import {
  BASALT_BLACKWELL_BLOCK_REASON,
  CONTEXT_PRESETS,
  calcMinVramGbForRacer,
  formatAdvancedOptionLabel,
  formatQuantLabel,
  isBasaltRecipe,
  isBasaltSm120Gpu,
  isBlackwellGpu,
  isStrataRecipe,
  isVllmRecipe,
  matchesContextPreset
} from "./vramEstimate";
import { describeEstimate, useVramMatrix } from "./useVramMatrix";
import type { components } from "@/shared/api/schema.generated";
import { useDraftStore } from "@/shared/stores/draftStore";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import StatusBadge from "@/shared/components/StatusBadge.vue";

type RecipeOut = components["schemas"]["RecipeOut"];
type GPUTierEvaluation = components["schemas"]["GPUTierEvaluation"];

const props = withDefaults(
  defineProps<{
    open: boolean;
    initial?: RecipeOut | null;
  }>(),
  { initial: null }
);

const emit = defineEmits<{
  (e: "update:open", value: boolean): void;
}>();

const router = useRouter();
const draftStore = useDraftStore();

function supportsBasaltTier(gpuType?: string | null): boolean {
  return typeof isBasaltSm120Gpu === "function" ? isBasaltSm120Gpu(gpuType) : isBlackwellGpu(gpuType);
}

function goRaceForTier(tier: GPUTierEvaluation): void {
  if (isBasalt.value && !supportsBasaltTier(tier.gpu_type)) return;
  // 按该档位真机物理可用显存减去余量核算实际需求，并按安全系数折算最低物理显存（封顶至单档显存与 128 GB 上限）
  const tierUsable = tier.usable_vram_gb > 0 ? tier.usable_vram_gb : tier.vram_gb;
  const tierRequired =
    Number.isFinite(tier.headroom_gb) && tierUsable > 0
      ? Math.max(0, tierUsable - tier.headroom_gb)
      : (result.value?.required_vram_gb || tierUsable);
  const tierCap = tier.vram_gb > 0 ? Math.min(128, tier.vram_gb) : 128;
  const minVramGb = Math.max(0, Math.min(tierCap, calcMinVramGbForRacer(tierRequired, isVllmRecipe(recipe.value))));
  draftStore.setRacerDraft({
    gpuTiers: isBasalt.value ? ["G4-Blackwell-96GB"] : [tier.gpu_type],
    minVramGb: isBasalt.value ? Math.max(96, minVramGb) : minVramGb,
    sourceLabel: recipe.value ? `显存矩阵 · ${recipe.value.name}` : `显存矩阵 · ${tier.gpu_type}`
  });
  emit("update:open", false);
  void router.push("/racer");
}

const QUANT_OPTIONS = [
  { value: "bf16", label: "原版无损 BF16（高精度）" },
  { value: "bf16_nvfp4_kv", label: "BF16 权重 + NVFP4 缓存（G4 长上下文）" },
  { value: "NVFP4", label: "Basalt NVFP4 极速四比特（G4 32.02 GiB）" },
  { value: "MXFP8", label: "Basalt MXFP8 准无损八比特（G4 57.62 GiB）" },
  { value: "fp16", label: "半精度 FP16" },
  { value: "fp8", label: "八比特 FP8（推荐大卡）" },
  { value: "int8", label: "八比特 INT8" },
  { value: "int4", label: "四比特 INT4" },
  { value: "awq", label: "AWQ 四比特预量化" },
  { value: "gptq", label: "GPTQ 四比特预量化" },
  { value: "Q4_K_M", label: "GGUF Q4_K_M 均衡量化（推荐）" },
  { value: "UD-Q2_K_XL", label: "GGUF UD-Q2_K_XL 动态二比特（UD v3.5）" },
  { value: "UD-Q3_K_XL", label: "GGUF UD-Q3_K_XL 动态三比特（L4 主力 · UD v3.5）" },
  { value: "UD-Q4_K_XL", label: "GGUF UD-Q4_K_XL 动态高精度四比特（UD v3.5）" },
  { value: "UD-Q5_K_XL", label: "GGUF UD-Q5_K_XL 动态五比特高保真（UD v3.5）" },
  { value: "UD-Q6_K", label: "GGUF UD-Q6_K 动态六比特近无损（Strata q4_lite）" },
  { value: "UD-Q6_K_XL", label: "GGUF UD-Q6_K_XL 动态六比特近无损加强（UD v3.5）" },
  { value: "UD-Q8_K_XL", label: "GGUF UD-Q8_K_XL 动态八比特旗舰近无损（UD v3.5）" },
  { value: "INT4-Q4_K", label: "GGUF INT4-Q4_K 官方量化主权重" },
  { value: "IQ4_NL", label: "GGUF IQ4_NL 非线性四比特（L4 专配）" },
  { value: "IQ4_XS", label: "GGUF IQ4_XS 极限省显存档" },
  { value: "Q5_K_M", label: "GGUF Q5_K_M 高质量五比特" },
  { value: "Q6_K", label: "GGUF Q6_K 近无损六比特" },
  { value: "Q8_0", label: "GGUF Q8_0 八比特近无损" },
  { value: "gguf_q4", label: "GGUF Q4 通用均衡量化" }
];

const QUICK_PRESETS = [
  { label: "8B 轻快", params: 8, quant: "bf16", disk: 20 },
  { label: "27B FP8", params: 27.8, quant: "fp8", disk: 34 },
  { label: "35B 混合专家", params: 35, quant: "bf16", disk: 78 },
  { label: "70B 量化旗舰", params: 70, quant: "gguf_q4", disk: 46 }
];

const form = reactive({
  model_params_b: 27.8,
  quantization: "fp8",
  context_length: 16384,
  batch_size: 1,
  extra_overhead_gb: 2,
  estimated_disk_gb: 34,
  low_ram_mode: "auto"
});

const recipe = ref<RecipeOut | null>(null);
const quantParam = computed(() =>
  recipe.value?.extracted_params?.find((p) => /quant|basalt_variant|strata_variant/i.test(String(p.key)))
);
const contextParam = computed(() => recipe.value?.extracted_params?.find(p => /context|max_model_len|ctx/i.test(String(p.key))));
const lowRamParam = computed(() => recipe.value?.extracted_params?.find(p => String(p.key) === "low_ram_mode"));
const isStrata = computed(() => isStrataRecipe(recipe.value) || (result.value?.required_ram_gb ?? 0) > 0);
const isBasalt = computed(() => typeof isBasaltRecipe === "function" && isBasaltRecipe(recipe.value));
const quantOptions = computed(() => {
  if (!recipe.value) return QUANT_OPTIONS;
  if (isBasalt.value) {
    const options = quantParam.value?.options;
    const values = Array.isArray(options) && options.length > 0 ? options.map(String) : ["NVFP4", "MXFP8"];
    return [...new Set([form.quantization, ...values])].filter(Boolean).map(value => ({ value, label: formatQuantLabel(value) }));
  }
  const options = quantParam.value?.options;
  const values = Array.isArray(options) ? options.map(String) : [];
  return [...new Set([form.quantization, ...values])].filter(Boolean).map(value => ({ value, label: formatQuantLabel(value) }));
});

watch(() => [props.open, props.initial] as const, ([open, initial]) => {
  if (!open) return;
  recipe.value = initial;
  form.model_params_b = initial?.params_b ?? 27.8;
  form.estimated_disk_gb = initial?.estimated_disk_gb ?? 34;
  const wfBasaltVariant = typeof initial?.workflow_json?.basalt_variant === "string" ? initial.workflow_json.basalt_variant : "";
  form.quantization = initial
    ? String(quantParam.value?.default || (isBasaltRecipe(initial) ? wfBasaltVariant || "NVFP4" : initial.default_quant) || "")
    : "fp8";
  const wfLowRam = typeof initial?.workflow_json?.low_ram_mode === "string" ? initial.workflow_json.low_ram_mode : "";
  form.low_ram_mode = String(lowRamParam.value?.default || wfLowRam || "auto");
  const rawCtx = initial ? Number(contextParam.value?.default) || 0 : 16384;
  const matchedPreset = CONTEXT_PRESETS.find((p) => matchesContextPreset(rawCtx, p));
  form.context_length = matchedPreset ? matchedPreset.value : rawCtx;
}, { immediate: true });

const matrixRequest = computed(() => {
  if (!props.open) return null;
  if (recipe.value) return {
    recipe_id: recipe.value.id,
    quantization: quantParam.value || isBasalt.value ? form.quantization || undefined : undefined,
    context_length: form.context_length || undefined,
    ...(isStrataRecipe(recipe.value) || lowRamParam.value ? { low_ram_mode: form.low_ram_mode || "auto" } : {})
  };
  return {
    model_params_b: Math.max(0.5, Number(form.model_params_b) || 7),
    quantization: form.quantization,
    context_length: Math.max(1024, Math.round(Number(form.context_length) || 8192)),
    batch_size: form.batch_size,
    extra_overhead_gb: form.extra_overhead_gb,
    estimated_disk_gb: Math.min(2000, Math.max(1, Number(form.estimated_disk_gb) || 10))
  };
});
const { result, loading, error: errorText, retry } = useVramMatrix(matrixRequest);

function applyPreset(p: (typeof QUICK_PRESETS)[number]): void {
  recipe.value = null;
  form.model_params_b = p.params;
  form.quantization = p.quant;
  form.estimated_disk_gb = p.disk;
  if (!form.context_length) form.context_length = 16384;
}

function isBasaltArchUnsupportedTier(tier: GPUTierEvaluation): boolean {
  return isBasalt.value && !supportsBasaltTier(tier.gpu_type);
}

function tierStatusMeta(tier: GPUTierEvaluation): {
  tone: "success" | "warning" | "danger" | "neutral";
  label: string;
  barClass: string;
  topBorderClass: string;
  cardClass: string;
  reason: string;
  canRace: boolean;
  archUnsupported: boolean;
} {
  if (isBasaltArchUnsupportedTier(tier)) {
    return {
      tone: "neutral",
      label: "架构不支持（需 Blackwell）",
      barClass: "bg-slate-400 dark:bg-slate-600",
      topBorderClass: "border-t-2 border-t-slate-400/75",
      cardClass: "opacity-65 bg-slate-500/5",
      reason: `架构不支持（需 Blackwell）：${BASALT_BLACKWELL_BLOCK_REASON}`,
      canRace: false,
      archUnsupported: true
    };
  }
  if (tier.status === "blocked") {
    return {
      tone: "danger",
      label: tier.ram_blocked ? "内存超限拦截" : "超限拦截",
      barClass: "bg-rose-500",
      topBorderClass: "border-t-2 border-t-rose-500/75",
      cardClass: "",
      reason: tier.reason,
      canRace: false,
      archUnsupported: false
    };
  }
  if (tier.status === "tight" || tier.status === "warning") {
    return {
      tone: "warning",
      label: "空卡余量紧凑",
      barClass: "bg-amber-500",
      topBorderClass: "border-t-2 border-t-amber-500/75",
      cardClass: "",
      reason: tier.reason,
      canRace: true,
      archUnsupported: false
    };
  }
  return {
    tone: "success",
    label: "空卡余量充足",
    barClass: "bg-emerald-500",
    topBorderClass: "border-t-2 border-t-emerald-500/75",
    cardClass: "",
    reason: tier.reason,
    canRace: true,
    archUnsupported: false
  };
}

function formatTierShortTitle(tier: GPUTierEvaluation): string {
  const key = (tier.gpu_type || "").toUpperCase();
  if (key.includes("G4")) return `NVIDIA G4 Blackwell · ${tier.vram_gb} GB`;
  if (key.includes("H100")) return `NVIDIA H100 · ${tier.vram_gb} GB`;
  if (key.includes("A100") && tier.vram_gb >= 70) return `NVIDIA A100 · ${tier.vram_gb} GB`;
  if (key.includes("A100")) return `NVIDIA A100 · ${tier.vram_gb} GB`;
  if (key.includes("L4")) return `NVIDIA L4 · ${tier.vram_gb} GB`;
  if (key.includes("T4")) return `NVIDIA T4 · ${tier.vram_gb} GB`;
  return tier.label || `${tier.gpu_type} · ${tier.vram_gb} GB`;
}
</script>

<template>
  <ModalDialog
    :open="open"
    :title="recipe ? `六档显存防爆预检 · ${recipe.name}` : '六档显卡显存与磁盘防爆预检矩阵'"
    subtitle="按空卡容量比较各档显卡。部署时另计同卡占用。云端单盘安全线为 195 GB。"
    size="xl"
    @update:open="emit('update:open', $event)"
  >
    <template #icon>
      <span class="recipe-dialog-mark"><Calculator aria-hidden="true" /></span>
    </template>

    <div class="recipe-sheet matrix-fields space-y-4">
      <!-- 快捷规模预设 -->
      <div class="matrix-presets flex flex-wrap items-center gap-1.5 text-xs">
        <span class="font-semibold text-nexus-text">常用规模</span>
        <button
          v-for="p in QUICK_PRESETS"
          :key="p.label"
          type="button"
          class="rounded-lg border border-nexus-border bg-nexus-elevated px-2.5 py-1 font-medium text-nexus-text transition hover:border-sky-500/40"
          @click="applyPreset(p)"
        >
          {{ p.label }}
        </button>
      </div>
      <div
        v-if="isBasalt"
        data-testid="basalt-matrix-banner"
        class="rounded-xl border border-cyan-500/35 bg-cyan-500/10 px-3.5 py-2.5 text-xs leading-relaxed text-cyan-900 dark:text-cyan-200"
      >
        <strong>Basalt Blackwell 架构专属：</strong>依赖 NVIDIA Blackwell（sm_120+）硬件原生核函数，仅兼容 G4-Blackwell-96GB，其他非 Blackwell 显卡均标记为「架构不支持（需 Blackwell）」且不可强制覆盖（NVFP4 权重 32.02 GiB / MXFP8 权重 57.62 GiB）。
      </div>
      <div
        v-else-if="isStrata"
        class="rounded-xl border border-indigo-500/35 bg-indigo-500/10 px-3.5 py-2.5 text-xs leading-relaxed text-indigo-900 dark:text-indigo-200"
      >
        <strong>Strata 混合分层架构：</strong>热专家驻留显存 + 冷专家常驻内存 + 查表放固态盘；需同步核对显存、主机系统内存与磁盘三联预算，且运行期间须整卡独占（禁止同卡混部）。
      </div>
      <p v-else class="text-xs text-nexus-muted">显存按整模型加载到 GPU 估算。部分层卸载到 CPU、自定义图像或视频分辨率的实际占用需实测。</p>

      <!-- 输入参数栏 -->
      <form
        class="grid grid-cols-1 gap-3 rounded-xl border border-nexus-border bg-nexus-elevated p-3.5 text-xs sm:grid-cols-2 lg:grid-cols-6"
        @submit.prevent="retry"
      >
        <label class="space-y-1">
          <span class="block text-nexus-muted">参数量（十亿 B）</span>
          <input
            v-model.number="form.model_params_b"
            :disabled="Boolean(recipe)"
            type="number"
            step="0.5"
            min="0.5"
            max="400"
            class="nexus-input bg-nexus-surface py-1.5 font-mono tabular-nums"
          />
        </label>
        <label v-if="isStrata || lowRamParam" class="space-y-1 sm:col-span-2">
          <span class="block text-nexus-muted">Strata 内存专家映射模式</span>
          <select v-model="form.low_ram_mode" class="nexus-select bg-nexus-surface py-1.5">
            <option v-for="opt in ['auto', 'on', 'off']" :key="opt" :value="opt">
              {{ formatAdvancedOptionLabel("low_ram_mode", opt) }}
            </option>
          </select>
        </label>
        <label v-else class="space-y-1 sm:col-span-2">
          <span class="block text-nexus-muted">量化精度</span>
          <select
            v-if="!recipe || quantParam || isBasalt"
            v-model="form.quantization"
            :disabled="quantOptions.length <= 1"
            class="nexus-select bg-nexus-surface py-1.5"
          >
            <option v-for="opt in quantOptions" :key="opt.value" :value="opt.value">
              {{ opt.label }}
            </option>
          </select>
          <span v-else class="block py-1.5">{{ result?.input.quantization || form.quantization || "配方默认" }}</span>
        </label>
        <label class="space-y-1">
          <span class="block text-nexus-muted">上下文长度</span>
          <select
            v-model.number="form.context_length"
            :disabled="Boolean(recipe && !contextParam)"
            class="nexus-select bg-nexus-surface py-1.5 font-mono"
          >
            <option v-if="!form.context_length" :value="0">配方默认</option>
            <option v-else-if="!CONTEXT_PRESETS.some(p => matchesContextPreset(form.context_length, p))" :value="form.context_length">{{ form.context_length }}</option>
            <option v-for="p in CONTEXT_PRESETS" :key="p.value" :value="p.value">{{ p.label }}</option>
          </select>
        </label>
        <label class="space-y-1">
          <span class="block text-nexus-muted">预计磁盘（GB）</span>
          <input
            v-model.number="form.estimated_disk_gb"
            :disabled="Boolean(recipe)"
            type="number"
            min="1"
            max="2000"
            class="nexus-input bg-nexus-surface py-1.5 font-mono tabular-nums"
          />
        </label>
        <div class="flex items-end">
          <button
            type="submit"
            :disabled="loading"
            class="nexus-btn-primary w-full rounded-lg px-3 py-1.5 font-semibold text-white transition disabled:opacity-50"
          >
            {{ loading ? "核算中…" : errorText ? "重试" : "重新测算" }}
          </button>
        </div>
      </form>

      <div
        v-if="errorText"
        class="rounded-xl border border-rose-500/35 bg-rose-500/10 p-3 text-xs text-rose-700 dark:text-rose-300"
      >
        {{ errorText }}
      </div>

      <!-- 核算结果总览 -->
      <template v-if="result">
        <div class="matrix-summary grid grid-cols-1 gap-3" :class="isStrata ? 'sm:grid-cols-2 lg:grid-cols-4' : 'sm:grid-cols-3'">
          <div class="rounded-xl border border-nexus-border bg-nexus-surface p-3.5 text-xs">
            <div class="flex items-center gap-1.5 text-nexus-muted">
              <Cpu class="h-3.5 w-3.5 text-sky-500" />
              {{ isStrata ? "显存账（热专家池）" : "总计预估显存" }}
            </div>
            <div class="mt-1 font-mono text-xl font-bold text-nexus-text tabular-nums">
              {{ result.required_vram_gb }} GB
            </div>
            <div class="mt-1 text-[11px] text-nexus-muted tabular-nums">
              {{ describeEstimate(result) }}<br />
              权重 {{ result.breakdown.weights_gb }} GB · 缓存
              {{ result.breakdown.kv_cache_gb }} GB · 开销
              {{ result.breakdown.runtime_overhead_gb }} GB
            </div>
          </div>

          <div v-if="isStrata" class="rounded-xl border border-indigo-500/35 bg-indigo-500/5 p-3.5 text-xs">
            <div class="flex items-center gap-1.5 text-nexus-muted">
              <Cpu class="h-3.5 w-3.5 text-indigo-500" />
              系统内存账（冷专家池）
            </div>
            <div class="mt-1 flex flex-wrap items-center gap-2">
              <span class="font-mono text-xl font-bold text-nexus-text tabular-nums">
                {{ (result.required_ram_gb ?? 0).toFixed(1) }} GiB
              </span>
              <StatusBadge
                :tone="result.ram_mode_used === 'low_ram' ? 'warning' : 'info'"
                :label="result.ram_mode_used === 'low_ram' ? '低内存映射' : '常规常驻'"
                size="xs"
              />
            </div>
            <div class="mt-1 text-[11px] text-nexus-muted tabular-nums">
              <template v-if="result.low_ram_min_gb && result.low_ram_min_gb < (result.required_ram_gb ?? 0)">
                低内存模式可降至 {{ result.low_ram_min_gb.toFixed(1) }} GiB（预留 10% 系统安全余量）
              </template>
              <template v-else>
                节点安全可用系统内存需不低于该值（扣除 10% 系统内核预留）
              </template>
            </div>
          </div>

          <div class="rounded-xl border border-nexus-border bg-nexus-surface p-3.5 text-xs">
            <div class="flex items-center gap-1.5 text-nexus-muted">
              <HardDrive class="h-3.5 w-3.5 text-emerald-500" />
              磁盘防爆体检（红线 {{ result.disk_limit_gb }} GB）
            </div>
            <div class="mt-1 flex flex-wrap items-center gap-2">
              <span class="font-mono text-xl font-bold tabular-nums">
                {{ result.estimated_disk_gb.toFixed(1) }} GB
              </span>
              <StatusBadge
                :tone="result.disk_exceeded ? 'danger' : 'success'"
                :label="result.disk_exceeded ? '超出安全上限' : '磁盘安全'"
                size="xs"
              />
            </div>
            <div v-if="result.disk_breakdown" class="mt-1 text-[11px] text-nexus-muted tabular-nums">
              主权重 {{ result.disk_breakdown.weights_gb.toFixed(1) }}G
              <template v-if="result.disk_breakdown.table_gb > 0"> · 固态盘查表 {{ result.disk_breakdown.table_gb.toFixed(1) }}G</template>
              <template v-if="result.disk_breakdown.companion_gb > 0"> · 伴生 {{ result.disk_breakdown.companion_gb.toFixed(1) }}G</template>
              · 引擎 {{ result.disk_breakdown.engine_gb.toFixed(1) }}G
            </div>
            <div v-else class="mt-1 text-[11px] text-nexus-muted">
              云端单盘常规可用约 236 GB（安全红线 195 GB）；自有大容量主机不受此限
            </div>
          </div>

          <div class="rounded-xl border border-nexus-border bg-nexus-surface p-3.5 text-xs">
            <div class="flex items-center gap-1.5 text-nexus-muted">
              <CheckCircle2 v-if="result.recommended_gpu" class="h-3.5 w-3.5 text-emerald-500" />
              <ShieldAlert v-else class="h-3.5 w-3.5 text-rose-500" />
              推荐起步显卡
            </div>
            <div class="mt-1 font-mono text-lg font-bold text-sky-600 dark:text-sky-400">
              {{ result.recommended_gpu || "超出单卡 96GB 上限" }}
            </div>
            <p class="mt-1 line-clamp-2 text-[11px] text-nexus-muted" :title="result.advice">
              {{ result.advice }}
            </p>
          </div>
        </div>

        <div
          v-if="result.disk_exceeded"
          class="flex items-center gap-2 rounded-xl border border-rose-500/35 bg-rose-500/10 p-3 text-xs text-rose-700 dark:text-rose-300"
        >
          <AlertTriangle class="h-4 w-4 shrink-0" />
          <span>磁盘占用超过常见云端单盘 {{ result.disk_limit_gb }} GB 安全红线；若使用云端卡建议改选低比特量化版本，自有大容量主机可按本机实际磁盘评估。</span>
        </div>

        <!-- 六档显卡逐卡评估网格 -->
        <div class="tier-matrix grid grid-cols-1 gap-3 md:grid-cols-2 lg:grid-cols-3">
          <div
            v-for="tier in result.tiers || []"
            :key="tier.gpu_type"
            :data-testid="`matrix-tier-${tier.gpu_type}`"
            :data-arch-unsupported="tierStatusMeta(tier).archUnsupported ? 'true' : undefined"
            class="nexus-card space-y-2 rounded-xl p-3.5 text-xs"
            :class="[tierStatusMeta(tier).topBorderClass, tierStatusMeta(tier).cardClass]"
          >
            <div class="space-y-1">
              <div class="flex flex-wrap items-center justify-between gap-2">
                <span class="font-semibold text-nexus-text">{{ formatTierShortTitle(tier) }}</span>
                <StatusBadge
                  :tone="tierStatusMeta(tier).tone"
                  :label="tierStatusMeta(tier).label"
                  size="xs"
                />
              </div>
              <div class="font-mono text-[11px] text-nexus-muted tabular-nums">
                <template v-if="tier.usable_vram_gb > 0 && Math.abs(tier.usable_vram_gb - tier.vram_gb) >= 0.05">
                  标称 {{ tier.vram_gb }} GB（真机可用 {{ tier.usable_vram_gb.toFixed(2) }} GiB） · 参考燃速 {{ tier.cu_per_hour }} 计算单元/时
                </template>
                <template v-else>
                  显存 {{ tier.vram_gb }} GB · 参考燃速 {{ tier.cu_per_hour }} 计算单元/时
                </template>
              </div>
            </div>

            <div class="space-y-1">
              <div class="flex items-center justify-between font-mono text-[11px] tabular-nums">
                <span class="text-nexus-muted">{{ isStrata ? "热专家显存占比" : "显存占比" }}</span>
                <span class="font-semibold text-nexus-text">{{ tier.vram_percent.toFixed(1) }}%</span>
              </div>
              <div class="tier-meter h-1.5 w-full overflow-hidden rounded-full bg-slate-200 dark:bg-slate-700">
                <div
                  class="h-full rounded-full transition-all"
                  :class="tierStatusMeta(tier).barClass"
                  :style="{ width: `${Math.min(100, Math.max(0, tier.vram_percent))}%` }"
                />
              </div>
            </div>

            <div v-if="tier.typical_ram_gb && tier.typical_ram_gb > 0" class="space-y-1" data-testid="tier-ram-meter">
              <div class="flex items-center justify-between font-mono text-[11px] tabular-nums">
                <span class="text-nexus-muted">系统内存（典型 {{ tier.typical_ram_gb.toFixed(0) }} GiB）</span>
                <span
                  class="font-semibold"
                  :class="tier.ram_blocked ? 'text-rose-600 dark:text-rose-400' : 'text-nexus-text'"
                >
                  {{ tier.ram_blocked ? "内存超限拦截" : `${(tier.ram_percent ?? 0).toFixed(1)}%` }}
                </span>
              </div>
              <div class="tier-meter h-1.5 w-full overflow-hidden rounded-full bg-slate-200 dark:bg-slate-700">
                <div
                  class="h-full rounded-full transition-all"
                  :class="tier.ram_blocked ? 'bg-rose-500' : (tier.ram_percent ?? 0) > 80 ? 'bg-amber-500' : 'bg-indigo-500'"
                  :style="{ width: `${Math.min(100, Math.max(0, tier.ram_percent ?? 0))}%` }"
                />
              </div>
              <p v-if="tier.ram_reason && tier.ram_reason !== tier.reason" class="text-[10px] leading-snug text-nexus-muted">
                {{ tier.ram_reason }}
              </p>
            </div>

            <p class="text-[11px] leading-relaxed text-nexus-muted">
              {{ tierStatusMeta(tier).reason }}
            </p>

            <button
              v-if="tierStatusMeta(tier).canRace"
              type="button"
              class="inline-flex w-full items-center justify-center gap-1 rounded-lg border border-sky-500/35 bg-sky-500/10 py-1.5 text-[11px] font-medium text-sky-700 transition hover:bg-sky-500/18 dark:text-sky-300"
              @click="goRaceForTier(tier)"
            >
              按此档位去并发抢卡
              <ArrowRight class="h-3 w-3" />
            </button>
          </div>
        </div>
      </template>
    </div>
  </ModalDialog>
</template>
