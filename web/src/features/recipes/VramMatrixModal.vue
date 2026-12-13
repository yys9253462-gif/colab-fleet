<script setup lang="ts">
// 六档显卡显存与 195GB 磁盘防爆预检矩阵弹窗（对接 POST /api/recipes/vram-matrix）
import { reactive, ref, watch } from "vue";
import { useRouter } from "vue-router";
import { AlertTriangle, ArrowRight, Calculator, CheckCircle2, Cpu, HardDrive, ShieldAlert } from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import { useDraftStore } from "@/shared/stores/draftStore";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import { QWEN4_NATIVE_KV, QUANT_LABELS } from "./vramEstimate";

type VRAMMatrixResponse = components["schemas"]["VRAMMatrixResponse"];
type GPUTierEvaluation = components["schemas"]["GPUTierEvaluation"];

export interface VramMatrixInitial {
  recipeId?: string;
  name?: string;
  paramsB?: number;
  quantization?: string;
  diskGb?: number;
}

const props = withDefaults(
  defineProps<{
    open: boolean;
    initial?: VramMatrixInitial | null;
  }>(),
  { initial: null }
);

const emit = defineEmits<{
  (e: "update:open", value: boolean): void;
}>();

const router = useRouter();
const draftStore = useDraftStore();

function goRaceForTier(tier: GPUTierEvaluation): void {
  draftStore.setRacerDraft({
    gpuTiers: [tier.gpu_type],
    minVramGb: Math.ceil(result.value?.required_vram_gb || tier.vram_gb),
    sourceLabel: props.initial?.name ? `显存矩阵 · ${props.initial.name}` : `显存矩阵 · ${tier.gpu_type}`
  });
  emit("update:open", false);
  void router.push("/racer");
}

const QUANT_OPTIONS = [
  { value: "bf16", label: "原版无损 BF16（高精度）" },
  { value: "fp16", label: "半精度 FP16" },
  { value: "fp8", label: "八比特 FP8（推荐大卡）" },
  { value: "int8", label: "八比特 INT8" },
  { value: "int4", label: "四比特 INT4 / AWQ" },
  { value: "gguf_q4", label: "GGUF Q4 均衡量化" }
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
  estimated_disk_gb: 34
});

const loading = ref(false);
const errorText = ref("");
const result = ref<VRAMMatrixResponse | null>(null);

function normalizeQuant(raw?: string): string {
  const q = (raw || "").trim().toLowerCase();
  if (["bf16", "fp16", "fp8", "int8", "int4", "gguf_q4"].includes(q)) return q;
  if (q.includes("gguf") || q.includes("q4")) return "gguf_q4";
  if (q.includes("awq") || q.includes("gptq") || q.includes("4bit")) return "int4";
  if (q.includes("fp8")) return "fp8";
  if (q.includes("8")) return "int8";
  return "bf16";
}

async function runEvaluate(): Promise<void> {
  loading.value = true;
  errorText.value = "";
  try {
    result.value = await apiFetch<VRAMMatrixResponse>("/api/recipes/vram-matrix", {
      method: "POST",
      body: {
        recipe_id: form.quantization === QWEN4_NATIVE_KV ? props.initial?.recipeId : undefined,
        model_params_b: Math.max(0.5, Number(form.model_params_b) || 7),
        quantization: form.quantization,
        context_length: Math.max(1024, Math.round(Number(form.context_length) || 8192)),
        batch_size: Math.max(1, Math.round(Number(form.batch_size) || 1)),
        extra_overhead_gb: Math.max(0, Number(form.extra_overhead_gb) || 0),
        estimated_disk_gb: Math.max(1, Number(form.estimated_disk_gb) || 10)
      }
    });
  } catch (err) {
    errorText.value = err instanceof Error ? err.message : "显存矩阵测算失败";
  } finally {
    loading.value = false;
  }
}

function applyPreset(p: (typeof QUICK_PRESETS)[number]): void {
  form.model_params_b = p.params;
  form.quantization = p.quant;
  form.estimated_disk_gb = p.disk;
  void runEvaluate();
}

watch(
  () => [props.open, props.initial] as const,
  ([isOpen, init]) => {
    if (!isOpen) return;
    if (init) {
      if (init.paramsB && init.paramsB > 0) form.model_params_b = Number(init.paramsB.toFixed(1));
      if (init.quantization) form.quantization = normalizeQuant(init.quantization);
      if (init.diskGb && init.diskGb > 0) form.estimated_disk_gb = Math.round(init.diskGb);
    }
    void runEvaluate();
  },
  { immediate: true }
);

function tierStatusMeta(tier: GPUTierEvaluation): {
  tone: "success" | "warning" | "danger";
  label: string;
  barClass: string;
  topBorderClass: string;
} {
  if (tier.status === "blocked") {
    return {
      tone: "danger",
      label: "超限拦截",
      barClass: "bg-rose-500",
      topBorderClass: "border-t-2 border-t-rose-500/75"
    };
  }
  if (tier.status === "tight" || tier.status === "warning") {
    return {
      tone: "warning",
      label: "紧凑可用",
      barClass: "bg-amber-500",
      topBorderClass: "border-t-2 border-t-amber-500/75"
    };
  }
  return {
    tone: "success",
    label: "充裕稳跑",
    barClass: "bg-emerald-500",
    topBorderClass: "border-t-2 border-t-emerald-500/75"
  };
}

function formatTierShortTitle(tier: GPUTierEvaluation): string {
  const key = (tier.gpu_type || "").toUpperCase();
  if (key.includes("G4")) return `NVIDIA G4 Blackwell · ${tier.vram_gb}GB`;
  if (key.includes("H100")) return `NVIDIA H100 · ${tier.vram_gb}GB`;
  if (key.includes("A100") && tier.vram_gb >= 70) return `NVIDIA A100 · ${tier.vram_gb}GB`;
  if (key.includes("A100")) return `NVIDIA A100 · ${tier.vram_gb}GB`;
  if (key.includes("L4")) return `NVIDIA L4 · ${tier.vram_gb}GB`;
  if (key.includes("T4")) return `NVIDIA T4 · ${tier.vram_gb}GB`;
  return tier.label || `${tier.gpu_type} · ${tier.vram_gb}GB`;
}
</script>

<template>
  <ModalDialog
    :open="open"
    :title="initial?.name ? `六档显存防爆预检 · ${initial.name}` : '六档显卡显存与磁盘防爆预检矩阵'"
    subtitle="实时核算模型权重、上下文缓存、运行开销与云端单盘 195 GB 安全红线（自有大硬盘主机不受此限）"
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

      <!-- 输入参数栏 -->
      <form
        class="grid grid-cols-1 gap-3 rounded-xl border border-nexus-border bg-nexus-elevated p-3.5 text-xs sm:grid-cols-2 lg:grid-cols-6"
        @submit.prevent="void runEvaluate()"
      >
        <label class="space-y-1">
          <span class="block text-nexus-muted">参数量（十亿 B）</span>
          <input
            v-model.number="form.model_params_b"
            type="number"
            step="0.5"
            min="0.5"
            max="400"
            class="nexus-input bg-nexus-surface py-1.5 font-mono tabular-nums"
          />
        </label>
        <label class="space-y-1 sm:col-span-2">
          <span class="block text-nexus-muted">量化精度</span>
          <select
            v-model="form.quantization"
            class="nexus-select bg-nexus-surface py-1.5"
          >
            <option v-for="opt in QUANT_OPTIONS" :key="opt.value" :value="opt.value">
              {{ opt.label }}
            </option>
            <option v-if="initial?.recipeId === 'model-qwen4-35b-a3b-uncensored'" :value="QWEN4_NATIVE_KV">
              {{ QUANT_LABELS[QWEN4_NATIVE_KV] }}
            </option>
          </select>
        </label>
        <label class="space-y-1">
          <span class="block text-nexus-muted">上下文长度</span>
          <select
            v-model.number="form.context_length"
            class="nexus-select bg-nexus-surface py-1.5 font-mono"
          >
            <option :value="4096">4K</option>
            <option :value="8192">8K</option>
            <option :value="16384">16K</option>
            <option :value="32768">32K</option>
            <option :value="65536">64K</option>
            <option :value="131072">128K</option>
            <option :value="200000">200K</option>
            <option v-if="initial?.recipeId === 'model-qwen4-35b-a3b-uncensored'" :value="1048576">1M（1,048,576）</option>
          </select>
        </label>
        <label class="space-y-1">
          <span class="block text-nexus-muted">预计磁盘（GB）</span>
          <input
            v-model.number="form.estimated_disk_gb"
            type="number"
            min="1"
            max="500"
            class="nexus-input bg-nexus-surface py-1.5 font-mono tabular-nums"
          />
        </label>
        <div class="flex items-end">
          <button
            type="submit"
            :disabled="loading"
            class="nexus-btn-primary w-full rounded-lg px-3 py-1.5 font-semibold text-white transition disabled:opacity-50"
          >
            {{ loading ? "核算中..." : "重新测算" }}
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
        <div class="matrix-summary grid grid-cols-1 gap-3 sm:grid-cols-3">
          <div class="rounded-xl border border-nexus-border bg-nexus-surface p-3.5 text-xs">
            <div class="flex items-center gap-1.5 text-nexus-muted">
              <Cpu class="h-3.5 w-3.5 text-sky-500" />
              总计预估显存
            </div>
            <div class="mt-1 font-mono text-xl font-bold text-nexus-text tabular-nums">
              {{ result.required_vram_gb.toFixed(1) }} GB
            </div>
            <div class="mt-1 text-[11px] text-nexus-muted tabular-nums">
              权重 {{ result.breakdown.weights_gb.toFixed(1) }}G · 缓存
              {{ result.breakdown.kv_cache_gb.toFixed(1) }}G · 开销
              {{ result.breakdown.runtime_overhead_gb.toFixed(1) }}G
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
            <div class="mt-1 text-[11px] text-nexus-muted">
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
            class="nexus-card space-y-2 rounded-xl p-3.5 text-xs"
            :class="tierStatusMeta(tier).topBorderClass"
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
                显存 {{ tier.vram_gb }} GB · 参考燃速 {{ tier.cu_per_hour }} 算力单元/时
              </div>
            </div>

            <div class="space-y-1">
              <div class="flex items-center justify-between font-mono text-[11px] tabular-nums">
                <span class="text-nexus-muted">显存占比</span>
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

            <p class="text-[11px] leading-relaxed text-nexus-muted">
              {{ tier.reason }}
            </p>

            <button
              v-if="tier.status !== 'blocked'"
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
