// 部署向导动态显存估算、五模态视觉与文案映射、标题智能拆分、显卡档位快筛、能力微标签与下载进度解析工具
import type { components } from "@/shared/api/schema.generated";

type RecipeOut = components["schemas"]["RecipeOut"];
type VRAMNodeCapacity = components["schemas"]["VRAMNodeCapacity"];

/** 兼容扩展字段：覆盖 Basalt 引擎配方与部署请求参数，兼容自动重生成前后的接口类型 */
export interface BasaltWorkflowFields {
  basalt_variant?: "NVFP4" | "MXFP8" | string;
  basalt_drafter?: "dflash2" | "dmtp" | "mtp" | "off" | string;
  basalt_ple_io?: "ram" | "direct" | string;
}

export type RecipeWithBasalt = RecipeOut & Partial<BasaltWorkflowFields> & {
  workflow_json?: (Record<string, unknown> & Partial<BasaltWorkflowFields>) | null;
};

export const BASALT_BLACKWELL_BLOCK_REASON =
  "Basalt 引擎依赖 NVIDIA Blackwell 架构（sm_120），仅支持 G4-Blackwell-96GB，当前显卡不兼容且不可强制覆盖";

export interface Qwen4Ud35ShardSpec {
  quant: string;
  weightsBytes: number;
  weightsGb: number;
  pleRamBytes: number;
  pleRamGb: number;
  totalBytes: number;
  totalGb: number;
}

/**
 * unsloth/Qwen4-35B-A3B-GGUF 与 SC117/Qwen4-35B-A3B-abliterated-UD-GGUF 逐字节同源分片表
 * 分片 1 为主权重（驻留显存），分片 2 为 PLE 词元嵌入表（卸载驻留主机内存，须从显存账中精确扣减）。
 */
export const QWEN4_35B_UD35_SHARD_TABLE: Readonly<Record<string, Qwen4Ud35ShardSpec>> = {
  "UD-Q2_K_XL": {
    quant: "UD-Q2_K_XL",
    weightsBytes: 16161538144,
    weightsGb: 15.05,
    pleRamBytes: 11520258240,
    pleRamGb: 10.73,
    totalBytes: 27681796384,
    totalGb: 25.78
  },
  "UD-Q3_K_XL": {
    quant: "UD-Q3_K_XL",
    weightsBytes: 19360743520,
    weightsGb: 18.03,
    pleRamBytes: 11520258240,
    pleRamGb: 10.73,
    totalBytes: 30881001760,
    totalGb: 28.76
  },
  "UD-IQ4_XS": {
    quant: "UD-IQ4_XS",
    weightsBytes: 20516282464,
    weightsGb: 19.11,
    pleRamBytes: 11520258240,
    pleRamGb: 10.73,
    totalBytes: 32036540704,
    totalGb: 29.84
  },
  IQ4_XS: {
    quant: "IQ4_XS",
    weightsBytes: 20516282464,
    weightsGb: 19.11,
    pleRamBytes: 11520258240,
    pleRamGb: 10.73,
    totalBytes: 32036540704,
    totalGb: 29.84
  },
  "UD-Q4_K_M": {
    quant: "UD-Q4_K_M",
    weightsBytes: 23664328800,
    weightsGb: 22.04,
    pleRamBytes: 11520258240,
    pleRamGb: 10.73,
    totalBytes: 35184587040,
    totalGb: 32.77
  },
  Q4_K_M: {
    quant: "Q4_K_M",
    weightsBytes: 23664328800,
    weightsGb: 22.04,
    pleRamBytes: 11520258240,
    pleRamGb: 10.73,
    totalBytes: 35184587040,
    totalGb: 32.77
  },
  "UD-Q4_K_XL": {
    quant: "UD-Q4_K_XL",
    weightsBytes: 25096552544,
    weightsGb: 23.37,
    pleRamBytes: 11520258240,
    pleRamGb: 10.73,
    totalBytes: 36616810784,
    totalGb: 34.1
  },
  "UD-Q5_K_XL": {
    quant: "UD-Q5_K_XL",
    weightsBytes: 27838636640,
    weightsGb: 25.93,
    pleRamBytes: 15360344256,
    pleRamGb: 14.31,
    totalBytes: 43198980896,
    totalGb: 40.23
  },
  "UD-Q6_K": {
    quant: "UD-Q6_K",
    weightsBytes: 29186981984,
    weightsGb: 27.18,
    pleRamBytes: 21760487616,
    pleRamGb: 20.27,
    totalBytes: 50947469600,
    totalGb: 47.45
  },
  Q6_K: {
    quant: "Q6_K",
    weightsBytes: 29186981984,
    weightsGb: 27.18,
    pleRamBytes: 21760487616,
    pleRamGb: 20.27,
    totalBytes: 50947469600,
    totalGb: 47.45
  },
  "UD-Q6_K_XL": {
    quant: "UD-Q6_K_XL",
    weightsBytes: 30450999392,
    weightsGb: 28.36,
    pleRamBytes: 21760487616,
    pleRamGb: 20.27,
    totalBytes: 52211487008,
    totalGb: 48.63
  },
  "UD-Q8_K_XL": {
    quant: "UD-Q8_K_XL",
    weightsBytes: 41651081312,
    weightsGb: 38.79,
    pleRamBytes: 21760487616,
    pleRamGb: 20.27,
    totalBytes: 63411568928,
    totalGb: 59.06
  },
  Q8_0: {
    quant: "Q8_0",
    weightsBytes: 38232743776,
    weightsGb: 35.61,
    pleRamBytes: 21760487616,
    pleRamGb: 20.27,
    totalBytes: 59993231392,
    totalGb: 55.88
  }
} as const;

export type BasaltVariantKey = "NVFP4" | "MXFP8" | "STQ-3.50BPW" | "STQ-3.00BPW" | "STQ-2.50BPW" | "STQ-2.00BPW";

export interface BasaltVariantSpec {
  variant: BasaltVariantKey;
  bytes: number;
  weightsGb: number;
  estimatedVramGb: number;
  estimatedDiskGb: number;
  summary: string;
}

/** jesdga/Qwen4-35B-A3B-Basalt 与 SC117/Qwen4-35B-A3B-abliterated-Basalt 精确单包权重规格（内置 PLE + 视觉 + MTP + DFlash2） */
export const BASALT_QWEN4_35B_VARIANT_TABLE: Readonly<Record<"NVFP4" | "MXFP8", BasaltVariantSpec>> = {
  NVFP4: {
    variant: "NVFP4",
    bytes: 34384266513,
    weightsGb: 32.02,
    estimatedVramGb: 36.0,
    estimatedDiskGb: 36,
    summary: "极速 4-bit 原生包（权重 32.02 GiB · 内置 PLE + 视觉 + MTP + DFlash2）"
  },
  MXFP8: {
    variant: "MXFP8",
    bytes: 61871688510,
    weightsGb: 57.62,
    estimatedVramGb: 62.0,
    estimatedDiskGb: 62,
    summary: "准无损 8-bit 微缩放包（权重 57.62 GiB · 内置 PLE + 视觉 + MTP + DFlash2）"
  }
} as const;

/** jesdga/Muse-Glimmer-1.5-Basalt 与 nokeepai/Muse-Glimmer-1.5-30B-Unbound-Basalt 精确单包规格（稠密 30B，全内置视觉 + DFlash2） */
export const BASALT_MUSE_GLIMMER_VARIANT_TABLE: Readonly<
  Record<"NVFP4" | "STQ-3.50BPW" | "STQ-3.00BPW" | "STQ-2.50BPW" | "STQ-2.00BPW", BasaltVariantSpec>
> = {
  NVFP4: {
    variant: "NVFP4",
    bytes: 19307681427,
    weightsGb: 17.98,
    estimatedVramGb: 24.5,
    estimatedDiskGb: 20,
    summary: "原生 4-bit 单包（17.98 GiB · 内置 ViT 视觉塔 + DFlash2 草稿）"
  },
  "STQ-3.50BPW": {
    variant: "STQ-3.50BPW",
    bytes: 16457349867,
    weightsGb: 15.33,
    estimatedVramGb: 19.3,
    estimatedDiskGb: 17,
    summary: "STQ-Trellis 3.50bpw 单包（15.33 GiB · 内置视觉 + DFlash2）"
  },
  "STQ-3.00BPW": {
    variant: "STQ-3.00BPW",
    bytes: 14886582970,
    weightsGb: 13.86,
    estimatedVramGb: 17.8,
    estimatedDiskGb: 16,
    summary: "STQ-Trellis 3.00bpw 单包（13.86 GiB · 内置视觉 + DFlash2）"
  },
  "STQ-2.50BPW": {
    variant: "STQ-2.50BPW",
    bytes: 13313718850,
    weightsGb: 12.40,
    estimatedVramGb: 16.4,
    estimatedDiskGb: 14,
    summary: "STQ-Trellis 2.50bpw 单包（12.40 GiB · 内置视觉 + DFlash2）"
  },
  "STQ-2.00BPW": {
    variant: "STQ-2.00BPW",
    bytes: 11742951883,
    weightsGb: 10.94,
    estimatedVramGb: 14.9,
    estimatedDiskGb: 13,
    summary: "STQ-Trellis 2.00bpw 单包（10.94 GiB · 内置视觉 + DFlash2）"
  }
} as const;

export function isBasaltMuseGlimmerModel(idOrRepo?: string | null): boolean {
  const low = (idOrRepo || "").trim().toLowerCase();
  return low.includes("muse-glimmer") || low.includes("museglimmer");
}

/** 查询 Qwen4-35B-A3B Unsloth UD v3.5 量化档位精确双分片规格 */
export function lookupQwen4Ud35Spec(quant?: string | null): Qwen4Ud35ShardSpec | null {
  const raw = (quant || "").trim();
  if (!raw) return null;
  if (QWEN4_35B_UD35_SHARD_TABLE[raw]) return QWEN4_35B_UD35_SHARD_TABLE[raw];
  const upper = raw.toUpperCase();
  for (const [key, spec] of Object.entries(QWEN4_35B_UD35_SHARD_TABLE)) {
    if (key.toUpperCase() === upper) return spec;
  }
  return null;
}

/** 按 Qwen4-35B-A3B UD v3.5 分档查询可卸载至主机内存的 PLE 体积（GiB），用于显存账扣减 */
export function lookupQwen4PleOffloadGb(quant?: string | null): number {
  const spec = lookupQwen4Ud35Spec(quant);
  if (spec) return spec.pleRamGb;
  const upper = (quant || "").trim().toUpperCase();
  if (!upper) return 0;
  if (/(?:^|[-_])(Q8_0|Q8_K|Q6_K)/.test(upper)) return 20.27;
  if (/(?:^|[-_])Q5_K/.test(upper)) return 14.31;
  if (/(?:^|[-_])(Q2_K|Q3_K|IQ4|Q4_K)/.test(upper)) return 10.73;
  return 0;
}

/** 计算 Qwen4-35B-A3B 扣减 PLE 内存卸载后的精确显存与磁盘分项账 */
export function estimateQwen4Ud35Vram(
  quant?: string | null,
  options: { overheadGb?: number } = {}
): {
  quant: string;
  totalFileGb: number;
  pleOffloadGb: number;
  weightsVramGb: number;
  overheadGb: number;
  estimatedVramGb: number;
} | null {
  const spec = lookupQwen4Ud35Spec(quant);
  if (!spec) return null;
  const overheadGb = Math.max(0, Number(options.overheadGb ?? 1.57));
  const weightsVramGb = Math.round((spec.totalGb - spec.pleRamGb) * 100) / 100;
  const estimatedVramGb = Math.round((weightsVramGb + overheadGb) * 100) / 100;
  return {
    quant: spec.quant,
    totalFileGb: spec.totalGb,
    pleOffloadGb: spec.pleRamGb,
    weightsVramGb,
    overheadGb,
    estimatedVramGb
  };
}

/** 查询 Basalt 权重变体精确规格（默认兼容 Qwen4 NVFP4/MXFP8，传入 Muse Glimmer 标识时自动按 18G 稠密家族核算） */
export function lookupBasaltVariantSpec(variant?: string | null, modelHint?: string | null): BasaltVariantSpec | null {
  const norm = (variant || "").trim().toUpperCase();
  if (isBasaltMuseGlimmerModel(modelHint)) {
    if (norm in BASALT_MUSE_GLIMMER_VARIANT_TABLE) {
      return BASALT_MUSE_GLIMMER_VARIANT_TABLE[norm as keyof typeof BASALT_MUSE_GLIMMER_VARIANT_TABLE];
    }
    if (norm.includes("NVFP4")) return BASALT_MUSE_GLIMMER_VARIANT_TABLE.NVFP4;
    return null;
  }
  if (norm === "NVFP4" || norm.includes("NVFP4")) return BASALT_QWEN4_35B_VARIANT_TABLE.NVFP4;
  if (norm === "MXFP8" || norm.includes("MXFP8")) return BASALT_QWEN4_35B_VARIANT_TABLE.MXFP8;
  if (norm in BASALT_MUSE_GLIMMER_VARIANT_TABLE) {
    return BASALT_MUSE_GLIMMER_VARIANT_TABLE[norm as keyof typeof BASALT_MUSE_GLIMMER_VARIANT_TABLE];
  }
  return null;
}

/** 计算 Basalt 变体在不同上下文、并发槽位、KV 缓存精度、视觉开关与 PLE 挂载策略下的精确显存预算 */
export function estimateBasaltVramBudget(
  variant?: string | null,
  options: {
    ctxSize?: number;
    parallelSlots?: number;
    pleIo?: string | null;
    kvCacheType?: string | null;
    visionMode?: string | null;
    drafter?: string | null;
    modelHint?: string | null;
  } = {}
): {
  variant: BasaltVariantKey;
  weightsGb: number;
  kvAndRuntimeGb: number;
  pleVramGb: number;
  totalVramGb: number;
  estimatedDiskGb: number;
} {
  const isGlimmer = isBasaltMuseGlimmerModel(options.modelHint);
  const spec =
    lookupBasaltVariantSpec(variant, options.modelHint) ??
    (isGlimmer ? BASALT_MUSE_GLIMMER_VARIANT_TABLE.NVFP4 : BASALT_QWEN4_35B_VARIANT_TABLE.NVFP4);
  const ctx = Math.max(8192, Number(options.ctxSize) || 131072);
  const slots = Math.max(1, Math.min(16, Math.round(Number(options.parallelSlots) || 4)));
  const pleIo = (options.pleIo || "ram").trim().toLowerCase();
  const kvType = (options.kvCacheType || "int8").trim().toLowerCase();
  const visionMode = (options.visionMode || "off").trim().toLowerCase();
  const drafter = (options.drafter || "dflash2").trim().toLowerCase();

  // 基线配置（131072 上下文、int8 KV、4 并发槽位、vision off、dflash2）严格对齐规范值：
  // NVFP4 36.0 GiB（含 3.98 GiB KV+运行时），MXFP8 62.0 GiB
  const baseOverheadGb = Math.round((spec.estimatedVramGb - spec.weightsGb) * 100) / 100;
  const kvTypeFactor = kvType === "fp16" || kvType === "bf16" ? 2.0 : kvType === "nvfp4" || kvType === "fp4" ? 0.55 : 1.0;
  const kvScale = (ctx / 131072) * (0.55 + 0.45 * (slots / 4)) * kvTypeFactor;
  const kvAndRuntimeGb = Math.max(1.8, Math.round((1.4 + Math.max(0, baseOverheadGb - 1.4) * kvScale) * 100) / 100);
  const visionExtraGb = visionMode === "dynamic" || visionMode === "on" ? 1.1 : 0;
  const drafterDeltaGb = drafter === "off" ? -0.6 : 0;
  const effectiveWeightsGb = Math.max(1.0, Math.round((spec.weightsGb + visionExtraGb + drafterDeltaGb) * 100) / 100);
  const pleVramGb = pleIo === "direct" || pleIo === "ram" ? 0 : 0;
  const totalVramGb = Math.round((effectiveWeightsGb + kvAndRuntimeGb + pleVramGb) * 100) / 100;
  return {
    variant: spec.variant,
    weightsGb: effectiveWeightsGb,
    kvAndRuntimeGb,
    pleVramGb,
    totalVramGb,
    estimatedDiskGb: spec.estimatedDiskGb
  };
}

type RecipeMemory = Pick<RecipeOut, "estimated_vram_gb" | "default_vram_gb">;
export const VRAM_SAFE_FRACTION = 0.92;
export const VLLM_SAFE_FRACTION = 0.9;
export const RAM_SAFE_FRACTION = 0.9;

// 零运行时外部导入：与 shared/utils/gpuTiers.ts 及后端包 A 规范表保持 100% 数值一致（由 S68 单测强断言同源）
export const CANONICAL_GPU_VRAM_TIERS = [
  { tier: "T4-16GB", shortName: "T4", alias: "T4", vramGb: 16, usableVramGb: 15.0, typicalRamGb: 12.0, cuPerHour: 1.32 },
  { tier: "L4-24GB", shortName: "L4", alias: "L4", vramGb: 24, usableVramGb: 22.49, typicalRamGb: 50.0, cuPerHour: 2.73 },
  { tier: "A100-40GB", shortName: "A100-40G", alias: "A100", vramGb: 40, usableVramGb: 39.59, typicalRamGb: 80.0, cuPerHour: 11.77 },
  { tier: "G4-Blackwell-96GB", shortName: "G4-96G", alias: "G4", vramGb: 96, usableVramGb: 95.59, typicalRamGb: 170.0, cuPerHour: 12.35 },
  { tier: "A100-80GB", shortName: "A100-80G", alias: undefined as string | undefined, vramGb: 80, usableVramGb: 79.15, typicalRamGb: 160.0, cuPerHour: 14.5 },
  { tier: "H100-80GB", shortName: "H100", alias: "H100", vramGb: 80, usableVramGb: 79.15, typicalRamGb: 160.0, cuPerHour: 19.6 }
] as const;

/** 查询规范显卡档位的典型可用主机系统内存（GiB，与后端 colab.UsableRAMForGPU 保持一致） */
export function lookupTypicalRamGbForGpu(raw?: string | null): number {
  return lookupCanonicalGpuTier(raw)?.typicalRamGb ?? 0;
}

function lookupCanonicalGpuTier(raw?: string | null) {
  const norm = (raw || "").trim().toUpperCase().replace(/^NVIDIA\s+/, "");
  if (!norm) return undefined;
  for (const spec of CANONICAL_GPU_VRAM_TIERS) {
    if (
      spec.tier.toUpperCase() === norm ||
      spec.shortName.toUpperCase() === norm ||
      (spec.alias && spec.alias.toUpperCase() === norm)
    ) {
      return spec;
    }
  }
  if (norm.includes("BLACKWELL") || /\bG4\b|^G4[-_/]/.test(norm)) {
    return CANONICAL_GPU_VRAM_TIERS.find((s) => s.tier === "G4-Blackwell-96GB");
  }
  if (norm.includes("H100")) return CANONICAL_GPU_VRAM_TIERS.find((s) => s.tier === "H100-80GB");
  if (norm.includes("A100")) {
    return norm.includes("80")
      ? CANONICAL_GPU_VRAM_TIERS.find((s) => s.tier === "A100-80GB")
      : CANONICAL_GPU_VRAM_TIERS.find((s) => s.tier === "A100-40GB");
  }
  if (/\bL4\b|^L4[-_/]/.test(norm)) return CANONICAL_GPU_VRAM_TIERS.find((s) => s.tier === "L4-24GB");
  if (/\bT4\b|^T4[-_/]/.test(norm)) return CANONICAL_GPU_VRAM_TIERS.find((s) => s.tier === "T4-16GB");
  return undefined;
}

type Budget = {
  required_vram_gb: number;
  input?: { quantization?: string; model_id?: string; recipe_id?: string; engine?: string } | null;
  tiers?: components["schemas"]["GPUTierEvaluation"][] | null;
};

const HARDWARE_BLOCK_REASON_RE = /原生 FP8|NVFP4|Basalt|Blackwell|sm_?120|不可强制覆盖|显卡架构不兼容|架构不兼容拦截|GPTQ-Marlin|Compute Capability|sm_?80|算力\s*<\s*8/i;

/** 识别配方是否使用 vLLM 引擎（同卡混部默认按真机可用显存 × 90% 预占池做门禁，空卡默认与 92% 物理安全线统一） */
export function isVllmRecipe(recipe?: { workflow_json?: Record<string, unknown> | null } | null): boolean {
  const engine = typeof recipe?.workflow_json?.engine === "string"
    ? recipe.workflow_json.engine.trim().toLowerCase()
    : "";
  return engine === "vllm";
}

/** 识别配方是否使用 Basalt Blackwell 专属原生推理引擎（严格限定 NVIDIA Blackwell sm_120+ / G4-Blackwell-96GB） */
export function isBasaltRecipe(recipe?: { workflow_json?: Record<string, unknown> | null } | null): boolean {
  const engine = typeof recipe?.workflow_json?.engine === "string"
    ? recipe.workflow_json.engine.trim().toLowerCase()
    : "";
  return engine === "basalt";
}

/** 识别配方是否使用 Strata 稀疏大专家混合分层引擎（需显存 + 系统内存 + 磁盘三联预检且整卡独占） */
export function isStrataRecipe(recipe?: { workflow_json?: Record<string, unknown> | null } | null): boolean {
  const engine = typeof recipe?.workflow_json?.engine === "string"
    ? recipe.workflow_json.engine.trim().toLowerCase()
    : "";
  return engine === "strata";
}

/** 识别配方是否使用多模态生图引擎（diffusers-image，覆盖原生 Diffusers 与无头 ComfyUI 加速路线） */
export function isDiffusersImageRecipe(recipe?: {
  category?: string;
  workflow_json?: Record<string, unknown> | null;
} | null): boolean {
  const engine = typeof recipe?.workflow_json?.engine === "string"
    ? recipe.workflow_json.engine.trim().toLowerCase()
    : "";
  return engine === "diffusers-image";
}

/** 识别配方是否使用视频生成引擎（diffusers-video，覆盖原生 Diffusers 与 ComfyUI 视频加速路线） */
export function isDiffusersVideoRecipe(recipe?: {
  category?: string;
  workflow_json?: Record<string, unknown> | null;
} | null): boolean {
  const engine = typeof recipe?.workflow_json?.engine === "string"
    ? recipe.workflow_json.engine.trim().toLowerCase()
    : "";
  if (engine === "diffusers-video") return true;
  return !engine && (recipe?.category || "").trim().toLowerCase() === "video";
}

/** 识别配方是否使用语音合成、语音转写或音乐生成引擎（tts-server / transformers-audio） */
export function isAudioRecipe(recipe?: {
  category?: string;
  workflow_json?: Record<string, unknown> | null;
} | null): boolean {
  const engine = typeof recipe?.workflow_json?.engine === "string"
    ? recipe.workflow_json.engine.trim().toLowerCase()
    : "";
  if (engine === "tts-server" || engine === "transformers-audio") return true;
  return !engine && (recipe?.category || "").trim().toLowerCase() === "audio";
}

export interface RecipeRamBounds {
  /** 常规常驻模式所需主机系统内存（GiB） */
  estimatedRamGb: number;
  /** 支持低内存专家映射模式时的最低系统内存下限（GiB） */
  minRamGb: number;
  /** 是否支持自动或手动切换低内存专家映射模式 */
  supportsLowRam: boolean;
  /** 是否为整卡独占引擎（禁止与同卡其他模型混部） */
  exclusiveGpu: boolean;
}

/** 统一解析配方的主机系统内存上下限与整卡独占属性（优先读取 RecipeOut 派生字段，兼容回退 workflow_json） */
export function recipeRamBounds(recipe?: {
  estimated_ram_gb?: number | null;
  min_ram_gb?: number | null;
  supports_low_ram?: boolean | null;
  exclusive_gpu?: boolean | null;
  workflow_json?: Record<string, unknown> | null;
} | null): RecipeRamBounds {
  const wf = recipe?.workflow_json;
  const wfMinRam = Number(wf?.min_ram_gb ?? 0);
  const wfLowRam = Number(wf?.low_ram_min_gb ?? 0);
  const rawEst = Number(recipe?.estimated_ram_gb ?? 0);
  const rawMin = Number(recipe?.min_ram_gb ?? 0);
  const estimatedRamGb = Number.isFinite(rawEst) && rawEst > 0
    ? Math.round(rawEst * 10) / 10
    : Number.isFinite(wfMinRam) && wfMinRam > 0
    ? Math.round(wfMinRam * 10) / 10
    : 0;
  const candidateLow = Number.isFinite(rawMin) && rawMin > 0
    ? Math.round(rawMin * 10) / 10
    : Number.isFinite(wfLowRam) && wfLowRam > 0
    ? Math.round(wfLowRam * 10) / 10
    : estimatedRamGb;
  const minRamGb = estimatedRamGb > 0 ? Math.min(estimatedRamGb, candidateLow > 0 ? candidateLow : estimatedRamGb) : candidateLow;
  const supportsLowRam = Boolean(recipe?.supports_low_ram) || (estimatedRamGb > 0 && minRamGb > 0 && minRamGb < estimatedRamGb);
  const exclusiveGpu = Boolean(recipe?.exclusive_gpu) || isStrataRecipe(recipe);
  return { estimatedRamGb, minRamGb, supportsLowRam, exclusiveGpu };
}

export interface RamGuardInput {
  /** 节点当前可用系统内存（GiB，未扣 10% 系统余量） */
  availRamGb: number;
  /** 节点总物理系统内存（GiB，用于占比展示） */
  totalRamGb?: number;
  /** 常规常驻模式所需系统内存（GiB） */
  estimatedRamGb: number;
  /** 低内存映射模式最低内存门槛（GiB） */
  minRamGb?: number;
  /** 是否支持低内存专家映射模式 */
  supportsLowRam?: boolean;
  /** 低内存专家映射模式：auto / on / off */
  lowRamMode?: string | null;
}

export interface RamGuardEvaluation {
  ok: boolean;
  blocked: boolean;
  tight: boolean;
  autoSwitched: boolean;
  level: "safe" | "tight" | "blocked";
  ramModeUsed: "resident" | "low_ram";
  requiredRamGb: number;
  safeAvailRamGb: number;
  totalRamGb: number;
  percent: number;
  reason: string;
}

/**
 * 与后端 resolveStrataRAMRequirement 完全同源的系统内存三联门禁判定：
 * - 节点可用内存保留 10% 给系统内核与页缓存（safeAvail = avail * 0.90）；
 * - low_ram_mode=on：校验 safeAvail >= lowMin；
 * - low_ram_mode=off：校验 safeAvail >= estMin（不足时提示可切换 auto/on）；
 * - low_ram_mode=auto：优先常规常驻，不足且满足 lowMin 时自动收敛低内存并标为 tight，仍不足则硬拦截。
 */
export function evaluateRamGuard(input: RamGuardInput): RamGuardEvaluation {
  const estMin = Math.max(0, Math.round((Number(input.estimatedRamGb) || 0) * 10) / 10);
  const rawLow = Math.max(0, Math.round((Number(input.minRamGb) || 0) * 10) / 10);
  const lowMin = rawLow > 0 && rawLow < estMin ? rawLow : estMin;
  const supportsLow = Boolean(input.supportsLowRam) || (lowMin > 0 && lowMin < estMin);
  const avail = Math.max(0, Number(input.availRamGb) || 0);
  const total = Math.max(avail, Number(input.totalRamGb) || 0);
  const safeAvailRamGb = Math.round(avail * RAM_SAFE_FRACTION * 10) / 10;
  const eps = 1e-6;

  if (estMin <= 0 && lowMin <= 0) {
    return {
      ok: true,
      blocked: false,
      tight: false,
      autoSwitched: false,
      level: "safe",
      ramModeUsed: "resident",
      requiredRamGb: 0,
      safeAvailRamGb,
      totalRamGb: total,
      percent: 0,
      reason: "无特殊系统内存门槛"
    };
  }

  const mode = (input.lowRamMode || "auto").trim().toLowerCase();
  const calcPct = (req: number) => (avail > 0 ? Math.round((req / avail) * 1000) / 10 : total > 0 ? Math.round((req / total) * 1000) / 10 : 100);

  if (mode === "on") {
    const req = lowMin;
    const pct = calcPct(req);
    if (safeAvailRamGb + eps < req) {
      const gap = Math.round((req - safeAvailRamGb) * 10) / 10;
      return {
        ok: false,
        blocked: true,
        tight: false,
        autoSwitched: false,
        level: "blocked",
        ramModeUsed: "low_ram",
        requiredRamGb: req,
        safeAvailRamGb,
        totalRamGb: total,
        percent: pct,
        reason: `主机系统内存不足：已开启低内存模式仍需至少 ${req.toFixed(1)} GiB，当前安全可用仅 ${safeAvailRamGb.toFixed(1)} GiB（缺口 ${gap.toFixed(1)} GiB），请更换大内存显卡`
      };
    }
    return {
      ok: true,
      blocked: false,
      tight: true,
      autoSwitched: false,
      level: "tight",
      ramModeUsed: "low_ram",
      requiredRamGb: req,
      safeAvailRamGb,
      totalRamGb: total,
      percent: pct,
      reason: `已启用低内存专家映射模式（需 ${req.toFixed(1)} GiB，安全可用 ${safeAvailRamGb.toFixed(1)} GiB）`
    };
  }

  if (mode === "off") {
    const req = estMin;
    const pct = calcPct(req);
    if (safeAvailRamGb + eps < req) {
      const gap = Math.round((req - safeAvailRamGb) * 10) / 10;
      const hint = supportsLow && safeAvailRamGb + eps >= lowMin
        ? `；可切换低内存模式（最低 ${lowMin.toFixed(1)} GiB）或更换大内存显卡`
        : "，请更换大内存显卡";
      return {
        ok: false,
        blocked: true,
        tight: false,
        autoSwitched: false,
        level: "blocked",
        ramModeUsed: "resident",
        requiredRamGb: req,
        safeAvailRamGb,
        totalRamGb: total,
        percent: pct,
        reason: `主机系统内存不足：常规常驻模式需 ${req.toFixed(1)} GiB，当前安全可用仅 ${safeAvailRamGb.toFixed(1)} GiB（缺口 ${gap.toFixed(1)} GiB）${hint}`
      };
    }
    const tight = avail > 0 && req / avail > 0.78;
    return {
      ok: true,
      blocked: false,
      tight,
      autoSwitched: false,
      level: tight ? "tight" : "safe",
      ramModeUsed: "resident",
      requiredRamGb: req,
      safeAvailRamGb,
      totalRamGb: total,
      percent: pct,
      reason: `常规内存常驻模式（需 ${req.toFixed(1)} GiB，安全可用 ${safeAvailRamGb.toFixed(1)} GiB）`
    };
  }

  // auto 模式
  if (safeAvailRamGb + eps >= estMin) {
    const pct = calcPct(estMin);
    const tight = avail > 0 && estMin / avail > 0.78;
    return {
      ok: true,
      blocked: false,
      tight,
      autoSwitched: false,
      level: tight ? "tight" : "safe",
      ramModeUsed: "resident",
      requiredRamGb: estMin,
      safeAvailRamGb,
      totalRamGb: total,
      percent: pct,
      reason: `常规内存常驻模式就绪（需 ${estMin.toFixed(1)} GiB，安全可用 ${safeAvailRamGb.toFixed(1)} GiB）`
    };
  }

  if (supportsLow && safeAvailRamGb + eps >= lowMin) {
    return {
      ok: true,
      blocked: false,
      tight: true,
      autoSwitched: true,
      level: "tight",
      ramModeUsed: "low_ram",
      requiredRamGb: lowMin,
      safeAvailRamGb,
      totalRamGb: total,
      percent: calcPct(lowMin),
      reason: `系统内存低于常规 ${estMin.toFixed(1)} GiB（安全可用 ${safeAvailRamGb.toFixed(1)} GiB），将自动切换低内存模式（最低 ${lowMin.toFixed(1)} GiB）`
    };
  }

  const gap = Math.round((lowMin - safeAvailRamGb) * 10) / 10;
  return {
    ok: false,
    blocked: true,
    tight: false,
    autoSwitched: false,
    level: "blocked",
    ramModeUsed: supportsLow ? "low_ram" : "resident",
    requiredRamGb: lowMin,
    safeAvailRamGb,
    totalRamGb: total,
    percent: calcPct(lowMin),
    reason: `主机系统内存不足：最低需 ${lowMin.toFixed(1)} GiB，当前安全可用仅 ${safeAvailRamGb.toFixed(1)} GiB（缺口 ${gap.toFixed(1)} GiB），请更换大内存显卡`
  };
}

/** 解析显式配置的 vLLM 显存利用率（(0.05, 0.99] 有效，未配置或无效返回 null） */
export function parseExplicitVllmMemUtil(
  params?: Record<string, unknown> | null,
  workflowJson?: Record<string, unknown> | null
): number | null {
  const raw = params?.gpu_memory_utilization ?? workflowJson?.gpu_memory_utilization;
  if (raw === undefined || raw === null || String(raw).trim() === "") return null;
  const n = Number(raw);
  return Number.isFinite(n) && n > 0.05 && n <= 0.99 ? n : null;
}

export interface VramGuardInput {
  totalVramGb: number;
  requiredVramGb: number;
  occupiedVramGb?: number;
  isVllm?: boolean;
  explicitVllmMemUtil?: number | null;
}

export interface VramGuardEvaluation {
  ok: boolean;
  /** 是否因 vLLM 同卡混部显存池（默认 90% 或显式利用率）超限/剩余物理显存不足而被拦截 */
  poolBlocked: boolean;
  /** 单进程 vLLM 模型需求超出其显存池预算 */
  poolRequiredExceeded: boolean;
  /** 同卡扣除已有占用后剩余物理显存不足以预占 vLLM 显存池 */
  poolFreeInsufficient: boolean;
  /** 整卡物理总占用（已有 + 本模型）或空卡单模型是否超出安全线 */
  safeLimitExceeded: boolean;
  /** 显存条红线刻度百分比（0~100） */
  safeLinePercent: number;
  /** 显存条红线刻度文案 */
  safeLineLabel: string;
  /** 整卡物理安全上限（真机可用显存 × 92%） */
  physicalSafeLimitGb: number;
  /** 当前生效安全上限（空卡显式 vLLM 利用率为池上限，其余为整卡 92% 物理安全上限） */
  effectiveLimitGb: number;
  /** 启用 vLLM 显存池门禁时的利用率（0~1），未启用为 null */
  vllmPoolUtil: number | null;
  /** 启用 vLLM 显存池门禁时的单进程池预算（GB），未启用为 null */
  vllmPoolBudgetGb: number | null;
  /** 扣除同卡已有占用后的剩余物理显存（GB） */
  freePhysicalGb: number;
  /** 总物理显存需求（同卡已有 + 本模型） */
  totalRequiredGb: number;
  /** 是否处于紧凑预警区间（未超限但总占比 > 78%） */
  tight: boolean;
}

/**
 * 与后端 checkNodeResourceGuard 完全同源的显存安全门禁判定：
 * - 非 vLLM：occupied + required <= total × 92%
 * - vLLM 空卡且未显式指定 gpu_memory_utilization：required <= total × 92%（与后端 90%~92% 紧凑放行口径一致）
 * - vLLM 空卡且显式指定 gpu_memory_utilization：required <= total × expUtil，红线同步至 expUtil%
 * - vLLM 同卡混部（occupied > 0）：按 poolUtil = expUtil ?? 0.90 校验 required <= poolBudget 且 freePhysical >= poolBudget，
 *   且物理总占用 occupied + required <= total × 92%（绝不拿总占用去与单进程低利用率显存池做错误二次比对）
 */
export function evaluateVramGuard(input: VramGuardInput): VramGuardEvaluation {
  const total = Math.max(0, Number(input.totalVramGb) || 0);
  const required = Math.max(0, Number(input.requiredVramGb) || 0);
  const occupied = Math.max(0, Number(input.occupiedVramGb) || 0);
  const totalRequiredGb = occupied + required;
  const freePhysicalGb = Math.max(0, total - occupied);
  const physicalSafeLimitGb = total * VRAM_SAFE_FRACTION;
  const hasExplicit =
    typeof input.explicitVllmMemUtil === "number" &&
    Number.isFinite(input.explicitVllmMemUtil) &&
    input.explicitVllmMemUtil > 0.05 &&
    input.explicitVllmMemUtil <= 0.99;

  if (input.isVllm) {
    if (occupied > 0) {
      const poolUtil = hasExplicit ? input.explicitVllmMemUtil! : VLLM_SAFE_FRACTION;
      const poolBudget = total * poolUtil;
      const poolRequiredExceeded = required > poolBudget;
      const poolFreeInsufficient = freePhysicalGb < poolBudget;
      const poolBlocked = poolRequiredExceeded || poolFreeInsufficient;
      const safeLimitExceeded = totalRequiredGb > physicalSafeLimitGb;
      const ok = !poolBlocked && !safeLimitExceeded;
      const poolPct = Math.round(poolUtil * 100);
      return {
        ok,
        poolBlocked,
        poolRequiredExceeded,
        poolFreeInsufficient,
        safeLimitExceeded,
        safeLinePercent: Math.round(VRAM_SAFE_FRACTION * 100),
        safeLineLabel: `92% 物理红线（vLLM 池 ${poolPct}%）`,
        physicalSafeLimitGb,
        effectiveLimitGb: physicalSafeLimitGb,
        vllmPoolUtil: poolUtil,
        vllmPoolBudgetGb: poolBudget,
        freePhysicalGb,
        totalRequiredGb,
        tight: ok && total > 0 && totalRequiredGb / total > 0.78
      };
    }

    if (hasExplicit) {
      const poolUtil = input.explicitVllmMemUtil!;
      const poolBudget = total * poolUtil;
      const poolPct = Math.round(poolUtil * 1000) / 10;
      const safeLimitExceeded = required > poolBudget;
      const ok = !safeLimitExceeded;
      return {
        ok,
        poolBlocked: false,
        poolRequiredExceeded: safeLimitExceeded,
        poolFreeInsufficient: false,
        safeLimitExceeded,
        safeLinePercent: Math.max(5, Math.min(99, poolPct)),
        safeLineLabel: `${Math.round(poolUtil * 100)}% 显存池上限`,
        physicalSafeLimitGb,
        effectiveLimitGb: poolBudget,
        vllmPoolUtil: poolUtil,
        vllmPoolBudgetGb: poolBudget,
        freePhysicalGb,
        totalRequiredGb,
        tight: ok && total > 0 && totalRequiredGb / total > 0.78
      };
    }
  }

  const safeLimitExceeded = totalRequiredGb > physicalSafeLimitGb;
  const ok = !safeLimitExceeded;
  return {
    ok,
    poolBlocked: false,
    poolRequiredExceeded: false,
    poolFreeInsufficient: false,
    safeLimitExceeded,
    safeLinePercent: Math.round(VRAM_SAFE_FRACTION * 100),
    safeLineLabel: "92% 安全红线",
    physicalSafeLimitGb,
    effectiveLimitGb: physicalSafeLimitGb,
    vllmPoolUtil: null,
    vllmPoolBudgetGb: null,
    freePhysicalGb,
    totalRequiredGb,
    tight: ok && total > 0 && totalRequiredGb / total > 0.78
  };
}

/** 识别算力低于 Ampere sm_80 的旧卡（如 T4 / V100 / P100 / P4 / K80 / RTX 20xx / Quadro RTX x000） */
export function isBelowSM80Gpu(gpu?: string | null): boolean {
  const upper = (gpu || "").trim().toUpperCase().replace(/^NVIDIA\s+/, "");
  if (!upper) return false;
  return /\b(T4|V100|P100|P40|P4|K80|M60|TITAN\s+RTX|GTX\s*1\d{3}|RTX\s*20\d{2}|QUADRO\s+RTX\s*[4568]000)\b|^T4[-_/]|^V100[-_/]|^P100[-_/]/.test(upper);
}

export interface AuthoritativeNodeVram {
  /** 用于安全门禁与容量条的权威有效可用显存（GiB） */
  effectiveVramGb: number;
  /** 原始上报或规格标称显存（GiB） */
  rawTotalVramGb: number;
  /** 是否已完成物理探针实测；false 表示暂按保守有效容量核算，待实测确认 */
  observed: boolean;
}

/**
 * 统一核算节点的权威有效可用显存（消除云卡名义容量 24.0 GB 与实测 22.49 GB 往返导致的绿灯翻红灯）：
 * 1. 优先消费后端矩阵显式返回的 effective_vram_gb；
 * 2. 若后端暂未下发 effective_vram_gb，则对非自有主机（云端卡）按 CANONICAL_GPU_VRAM_TIERS 保守收敛（如 L4 22.49 GB），
 *    若物理实测值低于规范上限则取更保守的实测值；
 * 3. 同时明确标记 observed，未取得物理实测时在 UI 中标注「待实测确认」。
 */
export function resolveAuthoritativeNodeVram(
  node?: {
    gpu_type?: string | null;
    source_type?: string | null;
    vram_total_gb?: number | null;
    vram_observed?: boolean | null;
    vram_measured?: boolean | null;
  } | null,
  cap?: (Partial<VRAMNodeCapacity> & {
    effective_vram_gb?: number | null;
    nominal_vram_gb?: number | null;
    vram_observed?: boolean | null;
    vram_measured?: boolean | null;
  }) | null
): AuthoritativeNodeVram {
  const capRawTotal = Number(cap?.total_vram_gb ?? 0);
  const nodeRawTotal = Number(node?.vram_total_gb ?? 0);
  const rawTotalVramGb =
    Number.isFinite(capRawTotal) && capRawTotal > 0
      ? capRawTotal
      : Number.isFinite(nodeRawTotal) && nodeRawTotal > 0
      ? nodeRawTotal
      : 0;

  const capEffective = Number(cap?.effective_vram_gb ?? 0);
  const isSsh = (node?.source_type || "").trim().toLowerCase() === "ssh";
  const spec = !isSsh ? lookupCanonicalGpuTier(node?.gpu_type) : undefined;

  let effectiveVramGb = 0;
  if (Number.isFinite(capEffective) && capEffective > 0) {
    effectiveVramGb = capEffective;
    // 若本地实测值严格低于规范/汇报值且为正，取更保守者
    if (rawTotalVramGb > 0 && rawTotalVramGb < effectiveVramGb) {
      effectiveVramGb = rawTotalVramGb;
    }
  } else if (spec && spec.usableVramGb > 0) {
    // 云端协作卡在名义规格（如 L4 24.0 GB）与实测（22.49 GB）之间一律按保守有效容量核算
    effectiveVramGb =
      rawTotalVramGb > 0 && rawTotalVramGb <= spec.usableVramGb ? rawTotalVramGb : spec.usableVramGb;
  } else {
    effectiveVramGb = rawTotalVramGb > 0 ? rawTotalVramGb : (lookupCanonicalGpuTier(node?.gpu_type)?.usableVramGb ?? 0);
  }

  let observed: boolean;
  if (typeof cap?.vram_measured === "boolean") {
    observed = cap.vram_measured;
  } else if (typeof cap?.vram_observed === "boolean") {
    observed = cap.vram_observed;
  } else if (typeof node?.vram_measured === "boolean") {
    observed = node.vram_measured;
  } else if (typeof node?.vram_observed === "boolean") {
    observed = node.vram_observed;
  } else if (isSsh) {
    observed = rawTotalVramGb > 0;
  } else if (spec && spec.usableVramGb > 0) {
    // 云端卡若仍是名义标称整数（高于真机可用上限），说明尚未经探针物理实测
    observed = rawTotalVramGb > 0 && rawTotalVramGb <= spec.usableVramGb + 0.05;
  } else {
    observed = rawTotalVramGb > 0;
  }

  return {
    effectiveVramGb: Math.round(Math.max(0, effectiveVramGb) * 100) / 100,
    rawTotalVramGb: Math.round(Math.max(0, rawTotalVramGb) * 100) / 100,
    observed
  };
}

/** 识别显卡是否属于广义 NVIDIA Blackwell 架构家族（含数据中心 B200/B300/GB200/GB300 与桌面/工作站 G4/RTX 50，供通用 NVFP4 判断） */
export function isBlackwellGpu(gpu?: string | null): boolean {
  const name = gpu?.trim().toUpperCase().replace(/^NVIDIA\s+/, "") || "";
  if (!name) return false;
  if (
    ["G4", "G4-BLACKWELL-96GB", "RTX PRO 6000 BLACKWELL SERVER EDITION"].includes(name) ||
    name.includes("BLACKWELL")
  ) {
    return true;
  }
  return /\bG4\b|^G4[-_/]|\b(?:G?B(?:100|200|300)|B40)\b|\bRTX\s*50\d{2}\b|\bRTX\s*50\b|\bSM_?12[01]\b/.test(name);
}

/** 识别数据中心 Blackwell（SM100 / SM103：B100 / B200 / B300 / GB200 / GB300 / B40），其计算能力为 10.0/10.3，不满足 Basalt >= 12.0 门槛 */
const DATACENTER_BLACKWELL_SM100_RE = /\b(?:G?B(?:100|200|300)|B40|SM_?10[03])\b/i;

/** 严格识别满足 Basalt v0.12.0 硬门槛（SM120 / SM121，计算能力 >= 12.0）的目标显卡，绝不把裸泛词 Blackwell 或 B100/B200/B300/GB200/GB300/B40 当成 SM120 放行 */
export function isBasaltSm120Gpu(gpu?: string | null, computeCapability?: number | null): boolean {
  if (typeof computeCapability === "number" && Number.isFinite(computeCapability) && computeCapability > 0) {
    return computeCapability >= 12.0;
  }
  const name = gpu?.trim().toUpperCase().replace(/^NVIDIA\s+/, "") || "";
  if (!name) return false;
  // 先显式拦截数据中心 Blackwell SM100/103（即使名字里带有 Blackwell 字样也必须拒绝）
  if (DATACENTER_BLACKWELL_SM100_RE.test(name)) return false;
  // 仅放行明确的 SM120 / SM121 型号：G4 / RTX PRO 6000 / RTX 50xx / SM120 / SM121 / DGX Spark / GB10
  return (
    name === "G4" ||
    name === "G4-BLACKWELL-96GB" ||
    /\bG4\b|^G4[-_/]/.test(name) ||
    /\bRTX\s+PRO\s+6000\b/.test(name) ||
    /\bRTX\s*50(?:90|80|70|60|50|\d{2})\b/.test(name) ||
    /\bRTX\s*50\b/.test(name) ||
    /\bSM_?12[01]\b/.test(name) ||
    /\b(?:GB10|DGX\s*SPARK)\b/.test(name)
  );
}

const BASALT_DATACENTER_BLACKWELL_BLOCK_REASON =
  "Basalt 引擎依赖 NVIDIA Blackwell 架构（sm_120 / 算力 ≥ 12.0），数据中心卡 B100/B200/B300/GB200/GB300/B40 为 SM100/SM103（算力 10.0/10.3），当前显卡不兼容且不可强制覆盖";

const BASALT_UNKNOWN_GPU_BLOCK_REASON =
  "未能确认目标显卡计算架构，Basalt 引擎依赖 NVIDIA Blackwell 架构（sm_120 / 算力 ≥ 12.0），仅支持 G4-Blackwell-96GB、RTX PRO 6000 或 RTX 50 系列，当前不可强制覆盖";

/** 校验目标节点显卡是否满足 Basalt 引擎的 SM120（算力 >= 12.0）硬门槛（未知显卡、非 SM120 及数据中心 B200/B300/GB200/GB300 一律硬拦截且不可强制覆盖） */
export function checkBasaltNodeCompatibility(
  recipe?: { workflow_json?: Record<string, unknown> | null } | null,
  gpu?: string | null,
  computeCapability?: number | null
): { compatible: boolean; blockReason: string; allowForceOverride: boolean } {
  if (!isBasaltRecipe(recipe)) {
    return { compatible: true, blockReason: "", allowForceOverride: true };
  }
  if (typeof computeCapability === "number" && Number.isFinite(computeCapability) && computeCapability > 0) {
    if (computeCapability >= 12.0) {
      return { compatible: true, blockReason: "", allowForceOverride: true };
    }
    return {
      compatible: false,
      blockReason: `Basalt 引擎依赖 NVIDIA Blackwell 架构（sm_120 / 算力 ≥ 12.0），当前显卡计算能力为 ${computeCapability.toFixed(1)}，不兼容且不可强制覆盖`,
      allowForceOverride: false
    };
  }
  const cleanGpu = (gpu || "").trim();
  if (!cleanGpu) {
    return {
      compatible: false,
      blockReason: BASALT_UNKNOWN_GPU_BLOCK_REASON,
      allowForceOverride: false
    };
  }
  if (isBasaltSm120Gpu(cleanGpu)) {
    return { compatible: true, blockReason: "", allowForceOverride: true };
  }
  if (DATACENTER_BLACKWELL_SM100_RE.test(cleanGpu)) {
    return {
      compatible: false,
      blockReason: BASALT_DATACENTER_BLACKWELL_BLOCK_REASON,
      allowForceOverride: false
    };
  }
  // 裸泛词 "Blackwell" 无法确认是 SM120 还是 SM100，必须拦截并提示待确认
  if (/blackwell/i.test(cleanGpu)) {
    return {
      compatible: false,
      blockReason: BASALT_UNKNOWN_GPU_BLOCK_REASON,
      allowForceOverride: false
    };
  }
  return {
    compatible: false,
    blockReason: BASALT_BLACKWELL_BLOCK_REASON,
    allowForceOverride: false
  };
}

/** 与后端显卡架构判定一致：全引擎拦截非 Blackwell 显卡运行 NVFP4，同时校验 Qwen4 bf16_nvfp4_kv 缓存档。 */
export function nvfp4Unavailable(quant?: string, gpu?: string, modelId?: string) {
  const qLow = (quant || "").trim().toLowerCase();
  const mLow = (modelId || "").trim().toLowerCase();
  const isNativeKV = qLow === "bf16_nvfp4_kv";
  const isAnyNVFP4 = isNativeKV || qLow.includes("nvfp4") || mLow.includes("nvfp4");
  if (!isAnyNVFP4) return false;
  if (!isBlackwellGpu(gpu)) return true;
  if (isNativeKV && mLow && !/qwen4.*35b.*uncensored/i.test(mLow)) {
    return true;
  }
  return false;
}

function matchTierEvaluation(
  tiers: readonly components["schemas"]["GPUTierEvaluation"][] | null | undefined,
  gpu?: string
) {
  if (!tiers?.length || !gpu?.trim()) return undefined;
  const upper = gpu.trim().toUpperCase().replace(/^NVIDIA\s+/, "");
  const spec = lookupCanonicalGpuTier(upper);
  return tiers.find((t) => {
    const key = (t.gpu_type || "").trim().toUpperCase();
    if (!key) return false;
    if (key === upper) return true;
    if (spec) {
      if (key === spec.tier.toUpperCase()) return true;
      if (spec.alias && key === spec.alias.toUpperCase()) return true;
      if (spec.shortName && key === spec.shortName.toUpperCase()) return true;
    }
    if (upper.includes("T4") && (key === "T4" || key.startsWith("T4-"))) return true;
    if (upper.includes("L4") && (key === "L4" || key.startsWith("L4-"))) return true;
    if (upper.includes("G4") || upper.includes("BLACKWELL")) return key === "G4" || key.startsWith("G4-");
    return false;
  });
}

// 优先直接消费后端 VRAMNodeCapacity 下发的权威字段（required_vram_gb / hardware_block_reason / allow_force_override / disk_limit_gb），
// 同时对 Basalt 引擎执行 Blackwell sm_120 架构硬拦截（非 Blackwell 显卡一律不可用且强制禁止覆盖），
// 未传 nodeCapacity 时按规范显卡档位与非 SM80 架构规则兜底（向后兼容 3/4 参数调用）。
export function nodeBudget(
  estimate?: Budget | null,
  gpu?: string,
  quant?: string,
  nodeCapacity?: Partial<VRAMNodeCapacity> | null,
  recipe?: { workflow_json?: Record<string, unknown> | null } | null
) {
  const effectiveQuant = quant?.trim() || estimate?.input?.quantization;
  const inferredBasalt =
    isBasaltRecipe(recipe) ||
    (estimate?.input?.engine || "").trim().toLowerCase() === "basalt" ||
    /basalt/i.test(estimate?.input?.recipe_id || "") ||
    /basalt/i.test(estimate?.input?.model_id || "");
  const basaltCompat =
    inferredBasalt && Boolean(gpu?.trim())
      ? checkBasaltNodeCompatibility({ workflow_json: { engine: "basalt" } }, gpu)
      : { compatible: true, blockReason: "", allowForceOverride: true };
  const basaltHardBlock = !basaltCompat.compatible ? basaltCompat.blockReason : "";

  if (nodeCapacity) {
    const backendBlock = (nodeCapacity.hardware_block_reason || "").trim();
    const block = basaltHardBlock
      ? (backendBlock && /basalt/i.test(backendBlock) && /blackwell|sm_?120/i.test(backendBlock) ? backendBlock : basaltHardBlock)
      : backendBlock;
    const required =
      typeof nodeCapacity.required_vram_gb === "number" &&
      Number.isFinite(nodeCapacity.required_vram_gb) &&
      nodeCapacity.required_vram_gb > 0
        ? nodeCapacity.required_vram_gb
        : estimate?.required_vram_gb ?? 0;
    const allowForceOverride = basaltHardBlock
      ? false
      : typeof nodeCapacity.allow_force_override === "boolean"
      ? nodeCapacity.allow_force_override
      : !block;
    const diskLimitGb =
      typeof nodeCapacity.disk_limit_gb === "number" &&
      Number.isFinite(nodeCapacity.disk_limit_gb) &&
      nodeCapacity.disk_limit_gb > 0
        ? nodeCapacity.disk_limit_gb
        : null;
    return { required, block, allowForceOverride, diskLimitGb };
  }

  let tier = matchTierEvaluation(estimate?.tiers, gpu);
  // 兜底覆盖 V100 / P100 / RTX 20xx 等非 SM80 自有卡：复用 T4 档位检测出的 SM80 / 原生 FP8 硬件架构拦截
  if (!tier && isBelowSM80Gpu(gpu)) {
    const t4Tier = matchTierEvaluation(estimate?.tiers, "T4-16GB");
    if (t4Tier?.status === "blocked" && HARDWARE_BLOCK_REASON_RE.test(t4Tier.reason)) {
      tier = t4Tier;
    }
  }
  const blocked = Boolean(tier?.status === "blocked" && HARDWARE_BLOCK_REASON_RE.test(tier.reason));
  const block = basaltHardBlock
    ? basaltHardBlock
    : blocked
    ? tier!.reason
    : nvfp4Unavailable(effectiveQuant, gpu, estimate?.input?.model_id)
    ? (
      isBlackwellGpu(gpu)
        ? "NVFP4 键值缓存档位仅适用于指定的 Qwen4 配方"
        : "当前显卡非 Blackwell 架构，严禁使用 NVFP4 精度，请切换 INT8-ConvRot / FP8 / GGUF 档位"
    )
    : "";
  const tierTotal = (tier?.usable_vram_gb && tier.usable_vram_gb > 0 ? tier.usable_vram_gb : tier?.vram_gb) ?? 0;
  const fallbackBasaltVram = inferredBasalt ? estimateBasaltVramBudget(effectiveQuant).totalVramGb : 0;
  const required =
    tier && Number.isFinite(tier.headroom_gb) && tierTotal > 0
      ? Math.max(0, Math.round((tierTotal - tier.headroom_gb) * 100) / 100)
      : estimate?.required_vram_gb ?? fallbackBasaltVram;
  return { required, block, allowForceOverride: basaltHardBlock ? false : !block, diskLimitGb: null as number | null };
}

/** 计算「去抢大卡」传入抢卡页的最低物理显存门槛（统一按空卡 92% 安全线折算，与后端空卡放行口径一致） */
export function calcMinVramGbForRacer(requiredVramGb: number, _isVllm = false): number {
  const req = Number(requiredVramGb);
  if (!Number.isFinite(req) || req <= 0) return 0;
  return Math.max(0, Math.min(128, Math.ceil(req / VRAM_SAFE_FRACTION)));
}

/** 按包 A 真机物理可用显存 × 空卡 92% 安全系数筛选可稳跑该显存需求的抢卡候选档位（按费率与显存阶梯排序） */
export function recommendedRacerTiersForVram(
  requiredVramGb: number,
  fallbackGpu?: string | null,
  _isVllm = false
): string[] {
  const req = Math.max(0, Number(requiredVramGb) || 0);
  const fitting = CANONICAL_GPU_VRAM_TIERS.filter((spec) => spec.usableVramGb * VRAM_SAFE_FRACTION >= req - 1e-6);
  if (fitting.length === 0) {
    return ["G4-Blackwell-96GB", "H100-80GB", "A100-80GB"];
  }
  const ordered = [...fitting]
    .sort((a, b) => a.cuPerHour - b.cuPerHour || a.usableVramGb - b.usableVramGb)
    .map((s) => s.tier);
  const fallbackSpec = lookupCanonicalGpuTier(fallbackGpu);
  if (fallbackSpec && fitting.some((s) => s.tier === fallbackSpec.tier)) {
    return [fallbackSpec.tier, ...ordered.filter((t) => t !== fallbackSpec.tier)].slice(0, 3);
  }
  return ordered.slice(0, 3);
}

export function defaultVramGb(recipe: RecipeMemory): number {
  return recipe.default_vram_gb ?? recipe.estimated_vram_gb;
}

export function emptyCardFit(
  required: number,
  total: number,
  options: { isVllm?: boolean; usedVramGb?: number | null; hardwareBlockReason?: string } = {}
) {
  if (total <= 0) return { fits: false, level: "none", tone: "neutral", label: "暂无参考卡" } as const;
  if (options.hardwareBlockReason) {
    return { fits: false, level: "blocked", tone: "danger", label: options.hardwareBlockReason } as const;
  }
  // 空卡统一对齐后端与部署向导的 92% 安全线；同卡已有占用时对 vLLM 仍遵循 90% 混部显存池规则
  const limit = total * VRAM_SAFE_FRACTION;
  if (required > limit) {
    return {
      fits: false,
      level: "blocked",
      tone: "danger",
      label: `超空卡安全线 ${(required - limit).toFixed(1)} GB`
    } as const;
  }
  const used = typeof options.usedVramGb === "number" && Number.isFinite(options.usedVramGb) && options.usedVramGb > 0
    ? options.usedVramGb
    : 0;
  const needsReplace = used > 0 && (
    options.isVllm
      ? !evaluateVramGuard({ totalVramGb: total, requiredVramGb: required, occupiedVramGb: used, isVllm: true }).ok
      : used + required > limit
  );
  if (needsReplace) {
    return {
      fits: true,
      level: "tight",
      tone: "warning",
      label: `空卡可跑 · 现占 ${used.toFixed(1)} GB（需替换）`
    } as const;
  }
  return required <= total * 0.78
    ? { fits: true, level: "safe", tone: "success", label: "空卡余量充足" } as const
    : { fits: true, level: "tight", tone: "warning", label: "空卡余量紧凑" } as const;
}

export const QUANT_LABELS: Record<string, string> = {
  bf16: "原版无损 BF16（高精度推荐大卡）",
  bf16_nvfp4_kv: "BF16 权重 + NVFP4 缓存（G4 长上下文）",
  nvfp4: "原生四比特 NVFP4（G4 Blackwell 硬件满血加速）",
  NVFP4: "NVFP4 极速四比特（Basalt G4 · 32.02 GiB · 内置 PLE+视觉+DFlash2）",
  MXFP8: "MXFP8 准无损八比特（Basalt G4 · 57.62 GiB · 内置 PLE+视觉+DFlash2）",
  fp16: "半精度 FP16（通用加速）",
  fp8: "八比特 FP8（显存减半接近无损）",
  int8: "八比特 INT8（节省显存）",
  int4: "四比特 INT4（极省显存）",
  awq: "AWQ 四比特预量化",
  gptq: "GPTQ 四比特预量化",
  bitsandbytes: "动态四比特量化（bitsandbytes）",
  gguf_q4: "GGUF Q4 均衡量化",
  Q4_K_M: "Q4_K_M 均衡档（性价比最佳推荐）",
  Q4_K_S: "Q4_K_S 轻省四比特档（更省显存）",
  Q4_K_XL: "Q4_K_XL 动态高精度四比特档",
  "UD-Q2_K_XL": "UD-Q2_K_XL 动态二比特极致压缩档（Unsloth UD v3.5 · PLE 卸载 10.73 GiB）",
  "UD-Q3_K_XL": "UD-Q3_K_XL 动态三比特 L4 主力档（Unsloth UD v3.5 · PLE 卸载 10.73 GiB）",
  "UD-Q4_K_XL": "UD-Q4_K_XL 动态高精度四比特档（Unsloth UD v3.5 · PLE 卸载 10.73 GiB）",
  "INT4-Q4_K": "INT4-Q4_K 官方量化主权重（Meta 三件套）",
  IQ4_NL: "IQ4_NL 非线性四比特档（24G L4 专配）",
  MXFP4: "MXFP4 微缩放四比特档（低显存高速）",
  "LayerFit-IQ4_NL": "LayerFit-IQ4_NL 逐层校准四比特档",
  "UD-IQ4_XS": "UD-IQ4_XS 动态极省四比特档（Unsloth UD v3.5 · PLE 卸载 10.73 GiB）",
  Q5_K: "Q5_K 高质量五比特均衡档",
  Q5_K_M: "Q5_K_M 高质量五比特档",
  Q5_K_S: "Q5_K_S 轻省五比特档",
  "UD-Q5_K_XL": "UD-Q5_K_XL 动态五比特高保真档（Unsloth UD v3.5 · PLE 卸载 14.31 GiB）",
  Q6_K: "Q6_K 近无损六比特高保真档",
  "UD-Q6_K": "UD-Q6_K 动态六比特近无损档（Strata q4_lite 推荐 · PLE 卸载 20.27 GiB）",
  "UD-Q5_K_M": "UD-Q5_K_M 动态五比特质量档",
  "UD-Q6_K_XL": "UD-Q6_K_XL 动态六比特近无损加强档（Unsloth UD v3.5 · PLE 卸载 20.27 GiB）",
  "UD-Q8_K_XL": "UD-Q8_K_XL 动态八比特旗舰近无损档（Unsloth UD v3.5 · PLE 卸载 20.27 GiB）",
  Q8_0: "Q8_0 八比特近无损档",
  IQ4_XS: "IQ4_XS 极限省显存档",
  Q3_K_XL: "Q3_K_XL 动态三比特高省显存档",
  Q3_K_M: "Q3_K_M 三比特极致压缩档",
  Q3_K_S: "Q3_K_S 三比特超低显存档",
  IQ3_S: "IQ3_S 极限三比特压缩档",
  IQ3_XXS: "IQ3_XXS 超极限三比特压缩档",
  Q2_K_XL: "Q2_K_XL 动态二比特极限压缩档",
  IQ2_XXS: "IQ2_XXS 极限二比特实验档",
  IQ2_XS: "IQ2_XS 极稀疏二比特旗舰压缩档（Strata 百亿推荐）",
  IQ2_CH: "IQ2_CH 稀疏通道混合二比特档（Strata 混元推荐）",
  IQ2_S: "IQ2_S 稀疏二比特均衡压缩档（Strata）",
  "GSQ-RCO-IQ2_S": "GSQ-RCO-IQ2_S 稀疏大专家校准二比特档（Strata 推荐）",
  "GSQ-RCO-IQ1_S": "GSQ-RCO-IQ1_S 稀疏一比特级联校准档（Strata 763B G4 推荐）",
  "GSQ-RCO-IQ1_M": "GSQ-RCO-IQ1_M 稀疏一比特加强校准档（Strata 763B 去审查）",
  "CHiPS-Compact": "CHiPS-Compact 消融压缩档（Strata 去审查推荐）",
  "SQ-64": "SQ-64 标量量化档（Strata）",
  "SQ-96": "SQ-96 高精度标量量化档（Strata 百灵推荐）",
  Q2_0: "Q2_0 紧凑二比特档（Strata）",
  Q2_K: "Q2_K 二比特实验压缩档",
  "int8-convrot": "INT8-ConvRot 官方旋转八比特量化（L4 推荐）",
  int8_convrot: "INT8-ConvRot 官方旋转八比特量化（L4 推荐）",
  comfy_int8_w4a8: "ComfyUI INT8 + W4A8 组合直驻路线（L4 推荐）",
  w4a8_int8: "W4A8 + INT8 精简核（L4 推荐）",
  fp8_mixed: "FP8 混合低精度量化（L4 全常驻推荐）",
  Q4_K_M_4step: "GGUF Q4_K_M + 4步闪电 LoRA（L4 极速推荐）",
  Q4_K_M_8step: "GGUF Q4_K_M + 8步闪电 LoRA（均衡画质）",
  int8_dmd_8step: "INT8-ConvRot + 8步 DMD 极速 LoRA（L4 推荐）",
  int8_sft_25step: "INT8-ConvRot + 25步原版精绘（高细节）",
  bnb_nf4: "NF4 四比特预量化（bitsandbytes）",
  gguf_q8_0: "社区 GGUF Q8_0 八比特档",
  int8_offload: "INT8 降档 + 分时 CPU 卸载（L4 适配）",
  bf16_offload: "BF16 原精度 + 分时 CPU 卸载（L4 适配）",
  fp8_4step: "FP8 + 4步闪电（L4 极速视频推荐）",
  fp16_4step: "FP16 + 4步闪电直出（L4 极速视频推荐）",
  bf16_4step: "BF16 + 4步闪电全常驻（L4 轻量视频推荐）",
  bf16_16step: "BF16 16步蒸馏路线（L4 极速推荐）",
  bf16_distilled_8step: "BF16 8步蒸馏直出（L4 极速推荐）",
  fp8_distilled_8step: "FP8 8步蒸馏直出（L4 高画质推荐）",
  fp8_cfg_distilled: "FP8 CFG 蒸馏档（轻显存备选）",
  diffusers_sft: "原版 Diffusers SFT 路线（兼容回退）",
  diffusers_bf16: "原版 Diffusers BF16 路线（兼容回退）",
  diffusers_fp32: "原版 Diffusers FP32 路线（兼容回退）",
  fp32: "全精度 FP32（原生无量化）",
  float16: "半精度 FP16（高吞吐推荐）",
  int8_float16: "混合八比特 INT8+FP16（共卡极限省显存）",
  "faster-whisper": "CTranslate2 faster-whisper 极速量化"
};

export interface ContextPresetItem {
  value: number;
  label: string;
  desc: string;
  aliases?: number[];
}

// 完整覆盖 4K / 8K / 16K / 32K / 64K / 128K / 200K / 400K / 800K / 1M 十档窗口
export const CONTEXT_PRESETS: readonly ContextPresetItem[] = [
  { value: 4096, label: "4K", desc: "极省显存" },
  { value: 8192, label: "8K", desc: "轻量对话" },
  { value: 16384, label: "16K", desc: "常规均衡" },
  { value: 32768, label: "32K", desc: "日常代码" },
  { value: 65536, label: "64K", desc: "长文分析" },
  { value: 131072, label: "128K", desc: "标准旗舰" },
  { value: 204800, label: "200K", desc: "超长项目", aliases: [200000] },
  { value: 409600, label: "400K", desc: "超大窗口", aliases: [400000] },
  { value: 819200, label: "800K", desc: "极限长文", aliases: [800000] },
  { value: 1048576, label: "1M", desc: "百万满血", aliases: [1000000] }
] as const;

export function matchesContextPreset(current: number | null | undefined, preset: ContextPresetItem): boolean {
  if (!current || !Number.isFinite(current)) return false;
  if (current === preset.value) return true;
  return Boolean(preset.aliases?.includes(current));
}

export function formatQuantLabel(opt: string): string {
  return QUANT_LABELS[opt] || `${opt}（自定义精度档位）`;
}

/** 提炼卡片硬件条专用的紧凑量化短标识（如 FP8 / BF16 / Q4_K_M / GGUF） */
export function formatCompactQuantTag(raw?: string | null): string {
  const clean = (raw || "").trim();
  if (!clean) return "";
  const lower = clean.toLowerCase();
  if (lower === "bf16") return "BF16";
  if (lower === "nvfp4") return "NVFP4";
  if (lower === "mxfp8") return "MXFP8";
  if (lower === "fp16") return "FP16";
  if (lower === "fp8") return "FP8";
  if (lower === "int8") return "INT8";
  if (lower === "int4") return "INT4";
  if (lower === "awq") return "AWQ";
  if (lower === "gptq") return "GPTQ";
  if (lower === "bitsandbytes") return "BNB4";
  if (lower === "gguf_q4") return "GGUF Q4";
  if (lower === "gsq-rco-iq2_s") return "GSQ-RCO-IQ2_S";
  if (lower === "chips-compact") return "CHiPS-Compact";
  if (lower === "iq2_xs") return "IQ2_XS";
  if (lower === "iq2_s") return "IQ2_S";
  return clean.toUpperCase().slice(0, 12);
}

export interface RecipeL4Meta {
  speedSource: "measured" | "estimated" | null;
  speedSourceTag: string;
  speedLabel: string;
  ttftLabel: string;
  vramLedger: string;
  l4TierStatus: "ready" | "large_gpu_only" | "";
  licenseWarning: string;
}

/** 提取内置 L4 极速双轨与生图/语音配方的结构化速度口径（实测/估算）、显存分项账、大卡专属与许可证警示 */
export function extractL4RecipeMeta(recipe?: { default_gpu?: string; workflow_json?: Record<string, unknown> | null } | null): RecipeL4Meta | null {
  const wf = recipe?.workflow_json;
  if (!wf || typeof wf !== "object") return null;
  const rawSource = typeof wf.l4_speed_source === "string" ? wf.l4_speed_source.trim().toLowerCase() : "";
  const speedSource: "measured" | "estimated" | null =
    rawSource === "measured" ? "measured" : rawSource === "estimated" ? "estimated" : null;
  const speedLabel = typeof wf.l4_speed_label === "string" ? wf.l4_speed_label.trim() : "";
  const ttftLabel = typeof wf.l4_ttft_label === "string" ? wf.l4_ttft_label.trim() : "";
  const vramLedger = typeof wf.vram_ledger === "string" ? wf.vram_ledger.trim() : "";
  const rawTier = typeof wf.l4_tier_status === "string" ? wf.l4_tier_status.trim().toLowerCase() : "";
  const l4TierStatus: "ready" | "large_gpu_only" | "" =
    rawTier === "large_gpu_only" ? "large_gpu_only" : rawTier === "ready" ? "ready" : "";
  const licenseWarning = typeof wf.license_warning === "string" ? wf.license_warning.trim() : "";
  if (!speedSource && !speedLabel && !vramLedger && !l4TierStatus && !licenseWarning) return null;
  const isLargeOnly = l4TierStatus === "large_gpu_only";
  const isG4Default = (recipe?.default_gpu || "").trim().toUpperCase().includes("G4");
  const isG4Label = /^G4\b/i.test(speedLabel);
  const speedSourceTag = speedSource === "measured"
    ? (isG4Label || (isLargeOnly && isG4Default) ? "G4 实测" : isLargeOnly ? "大卡实测" : "L4 实测")
    : speedSource === "estimated"
    ? (isG4Label || (isLargeOnly && isG4Default) ? "G4 估算" : isLargeOnly ? "大卡估算" : "L4 估算")
    : "";
  return { speedSource, speedSourceTag, speedLabel, ttftLabel, vramLedger, l4TierStatus, licenseWarning };
}

const ADVANCED_OPTION_LABELS: Record<string, Record<string, string>> = {
  kv_cache_dtype: {
    auto: "原精度自动（默认 BF16/FP16 缓存）",
    fp8: "FP8 键值缓存（显存减半 · L4/A100/H100/G4）",
    nvfp4: "NVFP4 键值缓存（G4 Blackwell 专属极限省显存）"
  },
  spec_mode: {
    mtp: "开启 MTP 原生投机解码（无损提速约 1.5–2.2×）",
    dflash: "开启 DFlash2 无损投机解码",
    dflash2: "开启 DFlash2 无损投机解码（Strata 伴生草稿）",
    dmtp5: "开启 DMTP-5 稀疏投机解码（NemoChonk 伴生草稿）",
    "dfly2.1": "开启 DFly 2.1 无损投机解码（混元 Hy4.1 伴生草稿）",
    dspark: "开启 DSpark-3 专家投机解码（DeepSeek-V4.1 伴生草稿）",
    on: "开启原生投机解码",
    auto: "自动探测投机解码（按模型原生能力启停）",
    off: "关闭投机解码（裸跑原速）"
  },
  low_ram_mode: {
    auto: "自动按内存切换（推荐 · 内存偏紧时自动降级低内存）",
    on: "低内存专家映射模式（省系统内存 · 吞吐略有下降）",
    off: "常规常驻模式（全冷专家常驻内存 · 满速）"
  },
  kv_cache_type: {
    q8_0: "Q8_0 八比特键值缓存（推荐均衡）",
    q8_0_q4_0: "Q8_0+Q4_0 混合键值缓存（L4 长上下文推荐）",
    int8: "INT8 八比特键值缓存（长上下文推荐）",
    nvfp4: "NVFP4 四比特键值缓存（Blackwell 极限省显存）",
    q4_0: "Q4_0 四比特键值缓存（极限省显存）",
    fp16: "FP16 半精度键值缓存（原精度）",
    auto: "自动选择键值缓存精度"
  },
  basalt_variant: {
    NVFP4: "NVFP4 极速四比特（原生单包 · 内置视觉与 DFlash2）",
    MXFP8: "MXFP8 准无损八比特（57.62 GiB · 内置 PLE+视觉+DFlash2）",
    "STQ-3.50BPW": "STQ-3.50bpw 精量单包（15.33 GiB · 内置视觉+DFlash2）",
    "STQ-3.00BPW": "STQ-3.00bpw 轻盈单包（13.86 GiB · 内置视觉+DFlash2）",
    "STQ-2.50BPW": "STQ-2.50bpw 极省显存包（12.40 GiB · 内置视觉+DFlash2）",
    "STQ-2.00BPW": "STQ-2.00bpw 极限压缩包（10.94 GiB · 内置视觉+DFlash2）"
  },
  basalt_drafter: {
    dflash2: "DFlash 2 投机草稿（默认推荐 · 无损极速提速）",
    dmtp: "DMTP 混合投机（MTP 首词 + DFlash 2 后续 · 单卡最高速）",
    mtp: "MTP 原生多词元预测草稿（稳态提速）",
    off: "关闭投机草稿（spec=0 · 裸跑原速）"
  },
  basalt_ple_io: {
    ram: "主机内存常驻（ram · 默认推荐，零额外显存与盘 I/O）",
    direct: "SSD 裸盘直读（direct · 4KiB 按需直读，零主机内存占用）"
  },
  parallel_slots: {
    "1": "1 路（单路独享最低显存）",
    "2": "2 路（轻量并发槽位）",
    "4": "4 路（G4 推荐并发槽位）",
    "8": "8 路（高并发槽位）"
  },
  flashinfer_autotune: {
    fast_start: "极速冷启动（跳过核函数自调优 · 默认）",
    max_throughput: "极限吞吐（开启 FlashInfer 自调优 · 长跑推荐）"
  },
  moe_backend: {
    auto: "自动选择最佳专家内核（默认）",
    b12x: "Blackwell 原生 b12x 内核（绕开 Marlin PTX · G4 专属）",
    flashinfer_trtllm: "FlashInfer TRT-LLM 专家内核",
    flashinfer_cutlass: "FlashInfer CUTLASS 专家内核",
    triton: "Triton 通用专家内核"
  },
  vision_mode: {
    off: "关闭视觉（纯文本极速模式 · 省约 2.64 GiB 显存）",
    on: "开启原生视觉看图（加载 Qwen4 视觉分支 · 约 +2.64 GiB 显存）",
    dynamic: "动态视觉看图（Basalt 闲置 0 GiB 显存 · 仅看图时加载）"
  },
  quant_tag: {
    comfy_int8_w4a8: "ComfyUI INT8+W4A8 直驻（L4 极速推荐）",
    int8_convrot: "INT8-ConvRot 核（L4 极速推荐）",
    "int8-convrot": "INT8-ConvRot 核（L4 极速推荐）",
    w4a8_int8: "W4A8+INT8 精简核（L4 推荐）",
    fp8: "FP8 低精度（显存减半加速）",
    fp8_mixed: "FP8 低精度混合直驻（L4 推荐）",
    fp8_4step: "FP8 + 4步闪电（L4 极速视频推荐）",
    fp16_4step: "4步闪电直出（FP16 极速推荐）",
    bf16_4step: "BF16 + 4步闪电（L4 全常驻推荐）",
    bf16_16step: "16步蒸馏路线（BF16 极速推荐）",
    bf16_distilled_8step: "8步蒸馏直出（BF16 极速推荐）",
    fp8_distilled_8step: "FP8 + 8步蒸馏直出（L4 高画质推荐）",
    fp8_cfg_distilled: "FP8 CFG 蒸馏档（轻显存备选）",
    diffusers_sft: "原版 Diffusers SFT 路线（兼容回退）",
    diffusers_bf16: "原版 Diffusers BF16 路线（兼容回退）",
    diffusers_fp32: "原版 Diffusers FP32 路线（兼容回退）",
    bf16_offload: "BF16 原精度 + 分时 CPU 卸载（L4 适配）",
    int8_offload: "INT8 降档 + 分时 CPU 卸载（L4 适配）",
    Q4_K_M: "GGUF Q4_K_M 均衡四比特档",
    Q4_K_M_4step: "GGUF Q4 + 4步闪电（L4 极速推荐）",
    Q4_K_M_8step: "GGUF Q4 + 8步闪电（均衡画质）",
    int8_dmd_8step: "INT8 + 8步 DMD 极速（L4 推荐）",
    int8_sft_25step: "INT8 + 25步原版精绘（高细节）",
    gguf_q8_0: "社区 GGUF Q8_0 八比特档",
    bnb_nf4: "NF4 四比特预量化",
    fp16: "半精度 FP16（通用轻量加速）",
    bf16: "原版 BF16（无损高精度推荐大卡）",
    fp32: "全精度 FP32（原生无量化）",
    "faster-whisper": "CTranslate2 批处理转写量化"
  },
  quantization: {
    bf16: "原版 BF16（真实无损精度 · SGLang Omni 推荐）",
    fp16: "半精度 FP16（通用轻量加速）",
    fp8: "八比特 FP8（低显存加速）",
    int8: "八比特 INT8（节省显存）",
    int4: "四比特 INT4（极省显存）",
    fp32: "全精度 FP32（原生无量化）",
    bf16_offload: "BF16 + 分时 CPU 卸载（L4 适配）",
    int8_offload: "INT8 + 分时 CPU 卸载（L4 适配）",
    "faster-whisper": "CTranslate2 批处理转写量化"
  },
  compute_type: {
    float16: "半精度 FP16（高吞吐默认推荐）",
    int8_float16: "混合八比特 INT8+FP16（共卡极限省显存）",
    int8: "纯八比特 INT8（极低显存占用）",
    bfloat16: "脑浮点 BF16（L4/A100 原生兼容）",
    float32: "全精度 FP32（最高精度）"
  },
  stream_chunked: {
    on: "开启分块实时流式（亚秒级首包推荐）",
    off: "关闭实时流式（整句生成后一次返回）",
    auto: "自动按后端能力启用流式输出"
  },
  max_num_seqs: {
    "1": "1 路（单路独享最低显存）",
    "2": "2 路（轻量并发）",
    "4": "4 路（常规并发）",
    "6": "6 路（中等并发）",
    "8": "8 路（L4 推荐高并发）",
    "12": "12 路（L4 满血高并发）",
    "16": "16 路（轻量模型超高并发）"
  },
  audio_backend: {
    "sglang-omni": "SGLang Omni 高并发真流式引擎",
    "faster-whisper": "CTranslate2 批处理转写引擎",
    diffusers: "Diffusers BF16 直驻引擎",
    native: "原生单路推理引擎"
  },
  sage_attention: {
    on: "开启（SM80+ 注意力核提速）",
    off: "关闭（兼容优先 · Qwen 系列防黑图默认）",
    auto: "自动探测（L4/A100/G4 自动开，T4 自动跳过）",
    force: "强制开启（跳过 Qwen 防黑图护栏 · 仅调试用）"
  },
  fast_fp8_matmul: {
    on: "开启（快速 FP8 矩阵乘 · Ada/Hopper/Blackwell）",
    off: "关闭（标准矩阵计算 · 防黑图与兼容优先）",
    auto: "自动按显卡架构启用"
  },
  torch_compile: {
    off: "关闭（免首次编译等待 · 推荐默认）",
    on: "开启（图编译提速 · 首次出图需预热约 1~3 分钟）"
  },
  teacache: {
    off: "关闭（完整步数采样 · 低步数蒸馏默认防崩图）",
    on: "开启（跨步缓存提速 · 仅建议 20+ 步非蒸馏）",
    auto: "自动按步数判定（低步数蒸馏自动禁用）"
  },
  vae_tiling: {
    on: "开启 VAE 分块解码（2K 高清防爆显存 · 推荐）",
    off: "关闭 VAE 分块（大卡整图无接缝直解）",
    auto: "自动按分辨率与显存切换"
  },
  encoder_offload: {
    on: "开启编码器分时卸载（文本编码后回落内存 · L4 省显存）",
    off: "关闭卸载（全组件常驻显存 · 连续出图更快）",
    auto: "自动按显存余量决定常驻或卸载"
  },
  prompt_upsampler: {
    w4a8_required: "内置 W4A8 提示词扩写（官方必需）",
    required: "内置提示词扩写（官方必需）",
    auto: "自动按显存启停扩写器（小卡防爆显存自动跳过）",
    on: "开启内置提示词扩写（丰富画面细节）",
    off: "关闭内置扩写（直出原始提示词 · 更省显存）"
  },
  guidance_scale: {
    "0": "0.0（无引导蒸馏单通）",
    "0.0": "0.0（无引导蒸馏单通）",
    "1": "1.0（蒸馏直出引导系数 · 推荐）",
    "1.0": "1.0（蒸馏直出引导系数 · 推荐）",
    "1.5": "1.5（轻度引导系数）",
    "1.75": "1.75（平衡负向词引导系数）",
    "2.5": "2.5（中等写实引导系数）",
    "3.5": "3.5（标准写实引导系数）",
    "4": "4.0（高保真精细引导系数）",
    "4.0": "4.0（高保真精细引导系数）"
  }
};

/** 将下拉选项枚举值转为中文易读标签，未命中则按量化表兜底或原样保留。 */
export function formatAdvancedOptionLabel(key: string, opt: string): string {
  const byKey = ADVANCED_OPTION_LABELS[key];
  if (byKey && byKey[opt]) return byKey[opt];
  if ((key === "quant_tag" || key === "quantization" || key === "basalt_variant") && QUANT_LABELS[opt]) return QUANT_LABELS[opt];
  if ((key === "max_num_seqs" || key === "parallel_slots") && /^\d+$/.test(opt.trim())) return `${opt.trim()} 路并发`;
  return opt;
}

export interface VllmAccelerationSummary {
  badges: Array<{ label: string; tone: "emerald" | "sky" | "amber" | "neutral" }>;
  g4Tip: string;
}

/** 汇总 vLLM 部署向导当前生效的硬件与推理加速项，帮助用户一眼看清 G4 Blackwell / MTP / KV 缓存加速状态。 */
export function describeVllmAcceleration(
  recipe: { default_quant?: string; model_repo?: string; workflow_json?: Record<string, unknown> | null } | null | undefined,
  formParams: Record<string, unknown>,
  gpuType?: string | null
): VllmAccelerationSummary | null {
  if (!isVllmRecipe(recipe)) return null;
  const wf = recipe?.workflow_json || {};
  const quant = String(formParams.quantization ?? wf.quantization ?? recipe?.default_quant ?? "").trim().toLowerCase();
  const repo = String(formParams.model_id ?? wf.model_id ?? recipe?.model_repo ?? "").trim().toLowerCase();
  const kvDtype = String(formParams.kv_cache_dtype ?? wf.kv_cache_dtype ?? "auto").trim().toLowerCase();
  const specMode = String(formParams.spec_mode ?? wf.spec_mode ?? "").trim().toLowerCase();
  const specN = Number(formParams.spec_draft_n_max ?? wf.spec_draft_n_max ?? 2) || 2;
  const autotune = String(formParams.flashinfer_autotune ?? wf.flashinfer_autotune ?? "fast_start").trim().toLowerCase();
  const moeBackend = String(formParams.moe_backend ?? wf.moe_backend ?? "").trim().toLowerCase();
  const visionMode = String(formParams.vision_mode ?? wf.vision_mode ?? "").trim().toLowerCase();
  const isG4 = /G4|BLACKWELL|PRO\s*6000/i.test(gpuType || "");

  const badges: VllmAccelerationSummary["badges"] = [];
  if (quant === "nvfp4" || /(?:^|[^a-z0-9])nvfp4(?:$|[^a-z0-9])/i.test(repo)) {
    badges.push({ label: "原生 NVFP4 硬件四比特", tone: "emerald" });
  } else if (quant === "fp8" || /(?:^|[^a-z0-9])fp8(?:$|[^a-z0-9])/i.test(repo)) {
    badges.push({ label: "FP8 权重加速", tone: "emerald" });
  } else if (quant === "bf16_nvfp4_kv") {
    badges.push({ label: "BF16 权重 + NVFP4 缓存", tone: "emerald" });
  } else {
    badges.push({ label: "BF16 原版无损", tone: "neutral" });
  }

  if (quant !== "bf16_nvfp4_kv") {
    if (kvDtype === "nvfp4") {
      badges.push({ label: "NVFP4 键值缓存（G4 专属）", tone: "emerald" });
    } else if (kvDtype === "fp8") {
      badges.push({ label: "FP8 键值缓存（省 ~45% KV）", tone: "sky" });
    }
  }

  if (specMode === "mtp") {
    badges.push({ label: `MTP 投机解码 ×${specN}`, tone: "emerald" });
  } else if (specMode === "auto") {
    badges.push({ label: "MTP 投机自动探测", tone: "sky" });
  }

  badges.push({ label: "前缀缓存自动开启", tone: "sky" });
  if (moeBackend === "b12x") {
    badges.push({ label: "Blackwell b12x 原生专家核", tone: "emerald" });
  }
  if (autotune === "max_throughput") {
    badges.push({ label: "FlashInfer 极限吞吐自调优", tone: "amber" });
  }
  if (visionMode === "on") {
    badges.push({ label: "原生视觉看图（+2.64 GiB）", tone: "emerald" });
  } else if (visionMode === "off") {
    badges.push({ label: "纯文本极速（可切视觉）", tone: "neutral" });
  }

  let g4Tip = "";
  if (isG4 && quant === "bf16" && (kvDtype === "" || kvDtype === "auto")) {
    g4Tip = "当前已选 G4 Blackwell 96GB：可将键值缓存切为 FP8 / NVFP4 释放长上下文显存，或切 FP8 权重/原生 NVFP4 配方进一步提速。";
  } else if (isG4 && autotune !== "max_throughput") {
    g4Tip = "G4 长时间满载推理可在下方将「核函数自调优模式」切为极限吞吐以榨干 Blackwell 算力。";
  }
  return { badges, g4Tip };
}

export interface ImageAccelerationBadge {
  label: string;
  tone: "emerald" | "sky" | "amber" | "rose" | "neutral";
}

export interface ImageQuantStepSuggestion {
  recommendedSteps: number;
  hint: string;
}

export interface ImageAccelerationSummary {
  /** 当前量化/引擎路线中文名称 */
  routeLabel: string;
  /** 加速项与安全护栏中文徽章列表 */
  badges: ImageAccelerationBadge[];
  /** 性能与编译预热等操作提示 */
  tips: string[];
  /** 防黑图、防崩图与架构兼容警示项 */
  warnings: string[];
  /** 随量化路线联动的步数建议中文说明 */
  stepHint: string;
  /** 当前量化路线对应的推荐采样步数（无特殊联动时为 null） */
  recommendedSteps: number | null;
}

/** 按生图模型与当前选中的 quant_tag 推导联动步数建议（如 Z-Image-Turbo 8/9 步、Qwen-Image-2512 4/8 步、MOSS 8/25 步）。 */
export function resolveImageQuantStepSuggestion(
  recipe: {
    id?: string;
    name?: string;
    model_repo?: string;
    default_quant?: string;
    workflow_json?: Record<string, unknown> | null;
  } | null | undefined,
  quantTag?: string | null
): ImageQuantStepSuggestion | null {
  if (!recipe) return null;
  const wf = recipe.workflow_json || {};
  const qLow = String(quantTag ?? wf.quant_tag ?? recipe.default_quant ?? "").trim().toLowerCase();
  const sig = `${recipe.id || ""} ${recipe.name || ""} ${recipe.model_repo || ""} ${String(wf.model_id || "")} ${String(wf.pipeline_kind || "")}`.toLowerCase();

  if (/z[-_ ]?image[-_ ]?turbo/.test(sig)) {
    if (qLow === "int8_convrot" || qLow === "int8-convrot") {
      return {
        recommendedSteps: 8,
        hint: "当前 ComfyUI INT8-ConvRot 路线建议 8 步（CFG=1.0），切原版 BF16 走 Diffusers 9 步"
      };
    }
    if (qLow === "fp8" || qLow === "gguf_q8_0") {
      return {
        recommendedSteps: 9,
        hint: "当前 Diffusers 量化路线建议 9 步（无引导 guidance=0.0），ComfyUI 路线对应 8 步"
      };
    }
    return {
      recommendedSteps: 9,
      hint: "当前原版 BF16（Diffusers）路线建议 9 步（guidance=0.0），切 INT8-ConvRot 核对应 8 步"
    };
  }

  if (/z[-_ ]?image(?!.*turbo)/i.test(sig) && !/turbo/.test(sig)) {
    if (qLow === "int8_convrot" || qLow === "int8-convrot") {
      return {
        recommendedSteps: 25,
        hint: "当前 ComfyUI INT8-ConvRot 路线建议 25 步（CFG=4.0），切原版 BF16 走 Diffusers 30 步"
      };
    }
    if (qLow === "bf16") {
      return {
        recommendedSteps: 30,
        hint: "当前原版 BF16（Diffusers）路线建议 30 步（CFG=4.0），切 INT8-ConvRot 核对应 25 步"
      };
    }
  }

  if (/chroma1[-_ ]?hd/i.test(sig)) {
    if (qLow === "fp8_mixed") {
      return {
        recommendedSteps: 26,
        hint: "当前 ComfyUI FP8mixed 三仓路线建议 26 步（CFG=3.5），切原版 BF16 对应 28 步"
      };
    }
    if (qLow === "bf16") {
      return {
        recommendedSteps: 28,
        hint: "当前原版 BF16（Diffusers）路线建议 28 步（CFG=3.5），切 FP8mixed 核对应 26 步"
      };
    }
  }

  if (qLow === "q4_k_m_4step") {
    return {
      recommendedSteps: 4,
      hint: "当前 GGUF Q4 + 4步闪电 LoRA 路线建议 4 步（极速直出，切 8步档可增细节）"
    };
  }
  if (qLow === "q4_k_m_8step") {
    return {
      recommendedSteps: 8,
      hint: "当前 GGUF Q4 + 8步闪电 LoRA 路线建议 8 步（均衡细节，切 4步档可翻倍提速）"
    };
  }

  if (qLow === "int8_dmd_8step") {
    return {
      recommendedSteps: 8,
      hint: "当前 INT8 + 8步 DMD 极速路线建议 8 步（CFG=1.0，切原版 SFT 路线为 25 步）"
    };
  }
  if (qLow === "int8_sft_25step") {
    return {
      recommendedSteps: 25,
      hint: "当前 INT8 + 25步原版精绘路线建议 25 步（CFG=2.5，切 8步 DMD 档极速出图）"
    };
  }

  if (/qwen[-_ ]?image[-_ ]?2\.?1(?!.*turbo)/i.test(sig) && !/turbo/.test(sig)) {
    if (qLow === "comfy_int8_w4a8") {
      return {
        recommendedSteps: 25,
        hint: "当前 ComfyUI INT8+W4A8 直驻路线建议 25 步（L4 全常驻，切 BF16 为 40 步）"
      };
    }
    if (qLow === "bf16") {
      return {
        recommendedSteps: 40,
        hint: "当前原版 BF16 路线建议 40 步（高精慢绘，切 ComfyUI INT8+W4A8 为 25 步）"
      };
    }
  }

  if (/qwen[-_ ]?image[-_ ]?2\.?1.*turbo/i.test(sig)) {
    return {
      recommendedSteps: 8,
      hint: "固化官方 8 步时间步表（切量化路线时步数保持 8 步不变）"
    };
  }

  return null;
}

/** 将生图量化标识映射为精炼的中文路线名称与徽章色调。 */
function resolveImageQuantRoute(rawQuant: string): { label: string; tone: ImageAccelerationBadge["tone"] } {
  const clean = rawQuant.trim();
  const qLow = clean.toLowerCase();
  if (qLow === "comfy_int8_w4a8") return { label: "ComfyUI INT8+W4A8 直驻", tone: "emerald" };
  if (qLow === "int8_convrot" || qLow === "int8-convrot") return { label: "INT8-ConvRot 核", tone: "emerald" };
  if (qLow === "w4a8_int8") return { label: "W4A8+INT8 精简核", tone: "emerald" };
  if (qLow === "fp8" || qLow === "fp8_mixed") return { label: "FP8 低精度", tone: "emerald" };
  if (qLow === "q4_k_m_4step") return { label: "GGUF Q4 + 4步闪电", tone: "emerald" };
  if (qLow === "q4_k_m_8step") return { label: "GGUF Q4 + 8步闪电", tone: "emerald" };
  if (qLow === "q4_k_m") return { label: "GGUF Q4 量化", tone: "emerald" };
  if (qLow === "int8_dmd_8step") return { label: "INT8 + 8步 DMD 极速", tone: "emerald" };
  if (qLow === "int8_sft_25step") return { label: "INT8 + 25步精绘", tone: "sky" };
  if (qLow === "gguf_q8_0") return { label: "GGUF Q8_0 量化", tone: "emerald" };
  if (qLow === "bnb_nf4" || qLow === "int4" || qLow === "bitsandbytes") return { label: "NF4 四比特量化", tone: "sky" };
  if (qLow === "fp16") return { label: "半精度 FP16", tone: "sky" };
  if (!qLow || qLow === "bf16") return { label: "原版 BF16", tone: "neutral" };
  if (qLow.includes("nvfp4")) return { label: "NVFP4 四比特", tone: "amber" };
  return { label: `${clean} 路线`, tone: "neutral" };
}

/** 汇总 diffusers-image 生图配方的量化路线、SageAttention、TeaCache、VAE 分块、编码器卸载与编译预热状态。 */
export function describeImageAcceleration(
  recipe: {
    id?: string;
    name?: string;
    category?: string;
    default_quant?: string;
    model_repo?: string;
    workflow_json?: Record<string, unknown> | null;
  } | null | undefined,
  formParams: Record<string, unknown>,
  gpuType?: string | null
): ImageAccelerationSummary | null {
  if (!isDiffusersImageRecipe(recipe)) return null;
  const wf = recipe?.workflow_json || {};
  const rawQuant = String(formParams.quant_tag ?? wf.quant_tag ?? recipe?.default_quant ?? "bf16").trim();
  const qLow = rawQuant.toLowerCase();
  const route = resolveImageQuantRoute(rawQuant);
  const stepSuggestion = resolveImageQuantStepSuggestion(recipe, rawQuant);

  const sig = `${recipe?.id || ""} ${recipe?.name || ""} ${recipe?.model_repo || ""} ${String(wf.model_id || "")} ${String(wf.pipeline_kind || "")}`.toLowerCase();
  const isQwenImage = /qwen[-_ ]?image/.test(sig);
  const isZImageBase =
    (recipe?.id || "").trim().toLowerCase() === "model-z-image-base" ||
    String(wf.pipeline_kind || "").trim().toLowerCase() === "comfy_z_image";
  const isBelowSm80 = isBelowSM80Gpu(gpuType);

  const sageRaw = String(formParams.sage_attention ?? wf.sage_attention ?? "off").trim().toLowerCase();
  const teacacheRaw = String(formParams.teacache ?? wf.teacache ?? "off").trim().toLowerCase();
  const vaeTilingRaw = String(formParams.vae_tiling ?? wf.vae_tiling ?? "on").trim().toLowerCase();
  const encoderOffloadRaw = String(formParams.encoder_offload ?? wf.encoder_offload ?? "on").trim().toLowerCase();
  const torchCompileRaw = String(formParams.torch_compile ?? wf.torch_compile ?? "off").trim().toLowerCase();
  const fastFp8Raw = String(formParams.fast_fp8_matmul ?? wf.fast_fp8_matmul ?? "off").trim().toLowerCase();

  const defaultSteps = Number(wf.steps ?? 0) || 0;
  const formSteps = Number(formParams.steps ?? 0) || 0;
  const effectiveSteps = stepSuggestion?.recommendedSteps ?? (formSteps > 0 ? formSteps : defaultSteps);
  const isDistilledLowSteps = effectiveSteps > 0 && effectiveSteps <= 12;

  const badges: ImageAccelerationBadge[] = [{ label: route.label, tone: route.tone }];
  const tips: string[] = [];
  const warnings: string[] = [];

  // 1. SageAttention 状态与防黑图 / T4 SM75 护栏
  if (isQwenImage) {
    if (sageRaw === "force") {
      badges.push({ label: "SageAttention 强制开启（黑图风险）", tone: "rose" });
      warnings.push("Qwen-Image 系列已强制开启 SageAttention，可能触发全黑图异常；若成图异常请立即改回关闭。");
    } else {
      badges.push({ label: "Qwen 防黑图已默认关闭", tone: "amber" });
      warnings.push("Qwen-Image 系列开启 SageAttention 易出全黑图，护栏已默认关闭以保障成图稳定。");
    }
  } else if (isZImageBase && (sageRaw === "off" || sageRaw === "force" || qLow !== "bf16")) {
    if (sageRaw === "force") {
      badges.push({ label: "SageAttention 强制开启（黑图风险）", tone: "rose" });
      warnings.push("Z-Image 原版在 L4 25 步 CFG=4.0 下强制开启 SageAttention 易触发 NaN 全黑图；若成图异常请立即改回关闭。");
    } else {
      badges.push({ label: "Z-Image 原版防黑图已默认关闭", tone: "amber" });
      warnings.push("Z-Image 原版（25 步 CFG=4.0）开启 SageAttention 1.0.6 会触发 NaN 全黑图，护栏已默认关闭以保障成图稳定。");
    }
  } else if (isBelowSm80) {
    badges.push({ label: "SageAttention · T4/SM75 自动跳过", tone: sageRaw === "off" ? "neutral" : "amber" });
    warnings.push("当前显卡为 T4 / SM75（算力低于 SM80），启动时将自动跳过 SageAttention 并回退标准注意力内核。");
  } else if (sageRaw === "on" || sageRaw === "force") {
    badges.push({ label: "SageAttention 加速已开启", tone: "emerald" });
  } else if (sageRaw === "auto") {
    badges.push({ label: "SageAttention 自动加速（SM80+）", tone: "sky" });
  } else {
    badges.push({ label: "SageAttention 已关闭", tone: "neutral" });
  }

  // 2. 低算力显卡与 FP8 / 快速 FP8 矩阵乘提示
  if (isBelowSm80 && (qLow === "fp8" || qLow === "fp8_mixed")) {
    warnings.push("当前显卡算力低于 SM80，不支持 FP8 低精度生图，请切换 BF16 / FP16 或改用 L4 及以上显卡。");
  } else if (!isQwenImage && !isBelowSm80 && fastFp8Raw === "on") {
    badges.push({ label: "快速 FP8 矩阵乘", tone: "emerald" });
  }

  // 3. TeaCache 步间缓存护栏与提速提示
  if (isDistilledLowSteps) {
    badges.push({ label: "低步数蒸馏禁用防崩图", tone: "amber" });
    if (teacacheRaw === "on") {
      warnings.push(`当前路线仅需 ${effectiveSteps} 步（≤ 12 步蒸馏模型），开启 TeaCache 极易糊图或崩图，运行时护栏将自动禁用。`);
    } else {
      tips.push(`当前为低步数蒸馏模型（${effectiveSteps} 步），已默认禁用 TeaCache 防止崩图。`);
    }
  } else if (effectiveSteps >= 20) {
    if (teacacheRaw === "on") {
      badges.push({ label: "TeaCache 步间缓存提速已开启", tone: "emerald" });
      tips.push(`当前为 ${effectiveSteps} 步非蒸馏精绘，已开启 TeaCache 可选步间缓存提速。`);
    } else {
      badges.push({ label: "TeaCache 可选缓存提速", tone: "sky" });
      tips.push(`当前为 ${effectiveSteps} 步非蒸馏模型，可按需开启 TeaCache 步间缓存进一步提速。`);
    }
  } else if (teacacheRaw === "on") {
    badges.push({ label: "TeaCache 步间缓存已开启", tone: "sky" });
  }

  // 4. VAE 分块与编码器分时卸载状态
  if (vaeTilingRaw === "off") {
    badges.push({ label: "VAE 整图直解", tone: "sky" });
  } else {
    badges.push({ label: "VAE 分块防爆显存", tone: "sky" });
  }

  if (encoderOffloadRaw === "off") {
    badges.push({ label: "编码器全常驻显存", tone: "emerald" });
  } else {
    badges.push({ label: "编码器分时卸载", tone: "sky" });
  }

  // 5. torch.compile 图编译与首次预热提示
  if (torchCompileRaw === "on") {
    badges.push({ label: "torch.compile 图编译（需首次预热）", tone: "amber" });
    tips.push("已开启 torch.compile 图编译优化：首次冷启动与首张出图需额外预热约 1~3 分钟，预热完成后连续出图显著提速。");
  } else {
    badges.push({ label: "torch.compile 关闭（免首次预热）", tone: "neutral" });
  }

  return {
    routeLabel: route.label,
    badges,
    tips,
    warnings,
    stepHint: stepSuggestion?.hint || "",
    recommendedSteps: stepSuggestion?.recommendedSteps ?? null
  };
}

export interface VideoAccelerationSummary {
  /** 当前视频量化/蒸馏路线中文名称 */
  routeLabel: string;
  /** 视频加速项、护栏与时空网格徽章列表 */
  badges: ImageAccelerationBadge[];
  /** 操作建议与性能说明 */
  tips: string[];
  /** 硬件架构兼容、低步数缓存或尾帧爆显存警示 */
  warnings: string[];
  /** 当前模型家族帧数时空网格说明 */
  frameGridHint: string;
  /** 随视频量化/蒸馏路线联动的建议步数说明 */
  stepHint: string;
  /** 当前路线对应的推荐采样步数（无特殊联动时为 null） */
  recommendedSteps: number | null;
}

/** 按视频模型与当前选中的量化/蒸馏标识推导建议步数与中文提示。 */
export function resolveVideoQuantStepSuggestion(
  recipe: {
    id?: string;
    name?: string;
    model_repo?: string;
    default_quant?: string;
    workflow_json?: Record<string, unknown> | null;
  } | null | undefined,
  quantTag?: string | null
): ImageQuantStepSuggestion | null {
  if (!recipe) return null;
  const wf = recipe.workflow_json || {};
  const qLow = String(quantTag ?? wf.quant_tag ?? recipe.default_quant ?? "").trim().toLowerCase();
  if (qLow === "fp8_4step") {
    return { recommendedSteps: 4, hint: "当前 FP8 + 4步闪电 ComfyUI 路线建议 4 步（CFG=1.0，单专家轮驻稳压 L4 显存）" };
  }
  if (qLow === "fp16_4step") {
    return { recommendedSteps: 4, hint: "当前 4步闪电直出路线建议 4 步（CFG=1.0，切原版 BF16 / CFG 蒸馏档对应更高步数）" };
  }
  if (qLow === "bf16_4step") {
    return { recommendedSteps: 4, hint: "当前 BF16 + 4步闪电全常驻路线建议 4 步（CFG=1.0，轻量全驻留极速出片）" };
  }
  if (qLow === "bf16_distilled_8step" || qLow === "fp8_distilled_8step") {
    return { recommendedSteps: 8, hint: "当前 8步蒸馏路线固化官方 0.9.8 蒸馏时间步表（建议 8 步、CFG=1.0）" };
  }
  if (qLow === "bf16_16step") {
    return { recommendedSteps: 16, hint: "当前 16步蒸馏路线建议 16 步（CFG=1.0，切原版 Diffusers SFT 路线为 30 步）" };
  }
  if (qLow === "fp8_cfg_distilled") {
    return { recommendedSteps: 16, hint: "当前 FP8 CFG 蒸馏档建议 16~20 步（可按需开启步间缓存提速）" };
  }
  if (qLow === "diffusers_sft" || qLow === "diffusers_bf16" || qLow === "diffusers_fp32") {
    return { recommendedSteps: 30, hint: "当前原版 Diffusers 兼容路线建议 30 步（切 ComfyUI 蒸馏档可大幅提速）" };
  }
  return null;
}

/** 将视频量化/蒸馏标识映射为精炼的中文路线名称与徽章色调。 */
function resolveVideoQuantRoute(rawQuant: string): { label: string; tone: ImageAccelerationBadge["tone"] } {
  const clean = rawQuant.trim();
  const qLow = clean.toLowerCase();
  if (qLow === "fp8_4step") return { label: "FP8 + 4步闪电", tone: "emerald" };
  if (qLow === "fp16_4step") return { label: "4步闪电直出", tone: "emerald" };
  if (qLow === "bf16_4step") return { label: "BF16 + 4步闪电", tone: "emerald" };
  if (qLow === "bf16_distilled_8step") return { label: "8步蒸馏", tone: "emerald" };
  if (qLow === "fp8_distilled_8step") return { label: "FP8 + 8步蒸馏", tone: "emerald" };
  if (qLow === "bf16_16step") return { label: "16步蒸馏", tone: "emerald" };
  if (qLow === "fp8_cfg_distilled") return { label: "FP8 CFG 蒸馏", tone: "sky" };
  if (qLow === "diffusers_sft" || qLow === "diffusers_bf16" || qLow === "diffusers_fp32") {
    return { label: "原版 Diffusers 兼容", tone: "neutral" };
  }
  if (qLow === "fp8" || qLow === "fp8_mixed") return { label: "FP8 低精度", tone: "emerald" };
  if (qLow === "fp16") return { label: "半精度 FP16", tone: "sky" };
  if (!qLow || qLow === "bf16") return { label: "原版 BF16", tone: "neutral" };
  return { label: `${clean} 路线`, tone: "neutral" };
}

/** 汇总视频生成配方的量化/蒸馏路线、SageAttention、3D-VAE 分块、低步数禁 TeaCache 与帧数网格状态。 */
export function describeVideoAcceleration(
  recipe: {
    id?: string;
    name?: string;
    category?: string;
    default_quant?: string;
    model_repo?: string;
    workflow_json?: Record<string, unknown> | null;
  } | null | undefined,
  formParams: Record<string, unknown>,
  gpuType?: string | null
): VideoAccelerationSummary | null {
  if (!isDiffusersVideoRecipe(recipe)) return null;
  const wf = recipe?.workflow_json || {};
  const rawQuant = String(formParams.quant_tag ?? wf.quant_tag ?? recipe?.default_quant ?? "bf16").trim();
  const qLow = rawQuant.toLowerCase();
  const route = resolveVideoQuantRoute(rawQuant);
  const stepSuggestion = resolveVideoQuantStepSuggestion(recipe, rawQuant);

  const sig = `${recipe?.id || ""} ${recipe?.name || ""} ${recipe?.model_repo || ""} ${String(wf.model_id || "")} ${String(wf.pipeline_kind || "")}`.toLowerCase();
  const isMiniMaxH3 = /minimax[-_]?h3/.test(sig);
  const isLtx = /\bltx/.test(sig);
  const isBelowSm80 = isBelowSM80Gpu(gpuType);

  const sageRaw = String(formParams.sage_attention ?? wf.sage_attention ?? (isMiniMaxH3 ? "off" : "on")).trim().toLowerCase();
  const teacacheRaw = String(formParams.teacache ?? wf.teacache ?? "off").trim().toLowerCase();
  const vaeTilingRaw = String(formParams.vae_tiling ?? wf.vae_tiling ?? "on").trim().toLowerCase();
  const fastFp8Raw = String(formParams.fast_fp8_matmul ?? wf.fast_fp8_matmul ?? "off").trim().toLowerCase();
  const encoderOffloadRaw = String(formParams.encoder_offload ?? wf.encoder_offload ?? "auto").trim().toLowerCase();

  const defaultSteps = Number(wf.steps ?? 0) || 0;
  const formSteps = Number(formParams.steps ?? 0) || 0;
  const effectiveSteps = stepSuggestion?.recommendedSteps ?? (formSteps > 0 ? formSteps : defaultSteps);
  const isLowStepDistill = effectiveSteps > 0 && effectiveSteps <= 12;

  const badges: ImageAccelerationBadge[] = [{ label: route.label, tone: route.tone }];
  const tips: string[] = [];
  const warnings: string[] = [];

  // 1. SageAttention 与低算力 SM75 护栏
  if (isBelowSm80) {
    badges.push({ label: "SageAttention · T4/SM75 自动跳过", tone: "amber" });
    warnings.push("当前显卡算力低于 SM80，启动时将自动跳过 SageAttention 并回退标准注意力内核。");
  } else if (sageRaw === "on" || sageRaw === "force") {
    badges.push({ label: "SageAttention 加速已开启", tone: "emerald" });
  } else if (sageRaw === "auto") {
    badges.push({ label: "SageAttention 自动加速（SM80+）", tone: "sky" });
  } else {
    badges.push({ label: "SageAttention 已关闭", tone: "neutral" });
  }

  if (isBelowSm80 && qLow.includes("fp8")) {
    warnings.push("当前显卡算力低于 SM80，不支持 FP8 量化视频推理，请切换 BF16 / FP16 或改用 L4 及以上显卡。");
  } else if (!isBelowSm80 && fastFp8Raw === "on") {
    badges.push({ label: "快速 FP8 矩阵乘", tone: "emerald" });
  }

  // 2. 3D-VAE 分块防尾帧爆显存
  if (vaeTilingRaw === "off") {
    badges.push({ label: "3D-VAE 整帧直解", tone: "amber" });
    warnings.push("已关闭 3D-VAE 分块解码：49~124 帧尾段解码激活峰值高，在 24GB 显卡上易触发尾帧爆显存。");
  } else {
    badges.push({ label: "3D-VAE 分块防尾帧爆显存", tone: "sky" });
  }

  // 3. 低步数蒸馏禁 TeaCache
  if (isLowStepDistill) {
    badges.push({ label: "低步数蒸馏禁 TeaCache", tone: "amber" });
    if (teacacheRaw === "on") {
      warnings.push(`当前为 ${effectiveSteps} 步极速蒸馏视频模型，开启 TeaCache 极易导致画面静止、色块或严重掉帧，运行时将强制禁用。`);
    } else {
      tips.push(`当前为 ${effectiveSteps} 步蒸馏路线，已默认禁用 TeaCache 保障帧间连贯与画质稳定。`);
    }
  } else if (effectiveSteps >= 16) {
    if (teacacheRaw === "on") {
      badges.push({ label: "TeaCache 步间缓存已开启", tone: "emerald" });
    } else {
      badges.push({ label: "TeaCache 可选缓存提速", tone: "sky" });
    }
  }

  if (encoderOffloadRaw === "on") {
    badges.push({ label: "编码器分时卸载", tone: "sky" });
  }

  // 4. 帧数时空网格提示（Wan/混元/Kandinsky 4k+1、LTX 8k+1、MiniMax-H3 >=124）
  let frameGridHint = "";
  if (isMiniMaxH3) {
    badges.push({ label: "帧数网格 >=124（17k+5）", tone: "amber" });
    frameGridHint = "MiniMax-H3 音画同步模型须满足 >=124 帧（17k+5 时空网格，推荐 124 / 192 帧），低于 124 帧将无法正常出片。";
  } else if (isLtx) {
    badges.push({ label: "帧数网格 8k+1", tone: "sky" });
    frameGridHint = "LTX 系列须遵循 8k+1 时空帧数网格（推荐 49 / 97 / 121 帧），违背网格易导致尾帧循环异常。";
  } else {
    badges.push({ label: "帧数网格 4k+1", tone: "sky" });
    frameGridHint = "Wan / 混元 / Kandinsky 须遵循 4k+1 时空帧数网格（推荐 49 / 81 / 121 帧），违背网格易引发尾帧撕裂。";
  }

  return {
    routeLabel: route.label,
    badges,
    tips,
    warnings,
    frameGridHint,
    stepHint: stepSuggestion?.hint || "",
    recommendedSteps: stepSuggestion?.recommendedSteps ?? null
  };
}

export interface AudioAccelerationSummary {
  /** 推理引擎中文名称 */
  engineLabel: string;
  /** 并发路数中文说明 */
  concurrencyLabel: string;
  /** 流式首包模式中文说明 */
  streamingLabel: string;
  /** 同卡常驻（ASR+TTS 共卡 vs 音乐独占）中文说明 */
  coResidentHint: string;
  /** 是否为音乐生成模型 */
  isMusic: boolean;
  /** 是否推荐支持 ASR+TTS 同卡常驻 */
  supportsCoResident: boolean;
  /** 语音加速与并发/共卡护栏徽章列表 */
  badges: ImageAccelerationBadge[];
  /** 操作建议 */
  tips: string[];
  /** 独占与兼容警示 */
  warnings: string[];
}

/** 汇总语音合成、语音转写与音乐生成配方的推理引擎、并发路数、流式首包模式与同卡常驻策略。 */
export function describeAudioAcceleration(
  recipe: {
    id?: string;
    name?: string;
    category?: string;
    default_quant?: string;
    estimated_vram_gb?: number | null;
    model_repo?: string;
    workflow_json?: Record<string, unknown> | null;
  } | null | undefined,
  formParams: Record<string, unknown>,
  gpuType?: string | null
): AudioAccelerationSummary | null {
  if (!isAudioRecipe(recipe)) return null;
  const wf = recipe?.workflow_json || {};
  const engine = String(wf.engine ?? "").trim().toLowerCase();
  const audioBackend = String(formParams.audio_backend ?? wf.audio_backend ?? "").trim().toLowerCase();
  const pipelineKind = String(wf.pipeline_kind ?? "").trim().toLowerCase();
  const coGroup = String(wf.co_resident_group ?? "").trim().toLowerCase();
  const quantTag = String(formParams.quant_tag ?? formParams.quantization ?? wf.quant_tag ?? wf.quantization ?? recipe?.default_quant ?? "").trim().toLowerCase();
  const computeType = String(formParams.compute_type ?? wf.compute_type ?? "").trim().toLowerCase();
  const streamChunked = String(formParams.stream_chunked ?? wf.stream_chunked ?? "on").trim().toLowerCase();
  const sig = `${recipe?.id || ""} ${recipe?.name || ""} ${recipe?.model_repo || ""} ${pipelineKind}`.toLowerCase();

  const isMusic =
    coGroup === "music" ||
    /acestep|ace-step|minimax[-_]?music|yue2/.test(sig);
  const isAsr =
    engine === "transformers-audio" ||
    coGroup === "asr" ||
    /whisper|sensevoice|qwen3[-_]?asr|fun[-_]?asr/.test(sig);
  const isSglangOmni =
    audioBackend === "sglang-omni" ||
    /sglang_omni|zonos3|ming3_tts|fish_s2_pro|dots_tts|drama3/.test(pipelineKind) ||
    /(?:^model-(?:voxcpm2|qwen3-tts|cosyvoice3|qwen3-tts-06b)-l4$|drama-3|zonos3|ming-30-tts|fish-s2-pro|dots-tts)/i.test(recipe?.id || "");
  const isFasterWhisper =
    audioBackend === "faster-whisper" ||
    pipelineKind === "faster_whisper_asr" ||
    quantTag === "faster-whisper";
  const isCosyVoice3 = /cosyvoice3/.test(sig);
  const isKokoro = /kokoro/.test(sig);
  const isBelowSm80 = isBelowSM80Gpu(gpuType);

  let engineLabel = "原生单路";
  let engineTone: ImageAccelerationBadge["tone"] = "neutral";
  if (isSglangOmni) {
    engineLabel = "SGLang Omni 高并发真流式";
    engineTone = "emerald";
  } else if (isFasterWhisper) {
    engineLabel = "CTranslate2 批处理转写";
    engineTone = "emerald";
  } else if (isMusic) {
    engineLabel = quantTag.includes("offload") ? "Diffusers 分时卸载音乐" : "Diffusers BF16 音乐直驻";
    engineTone = quantTag.includes("offload") ? "amber" : "sky";
  }

  const maxSeqsRaw = Number(formParams.max_num_seqs ?? wf.max_num_seqs ?? 0);
  const maxSeqs = Number.isFinite(maxSeqsRaw) && maxSeqsRaw > 0 ? Math.round(maxSeqsRaw) : 0;

  let concurrencyLabel = "单路串行（原生隔离）";
  if (maxSeqs > 0) {
    concurrencyLabel = `最高 ${maxSeqs} 路并发（max_num_seqs=${maxSeqs}）`;
  } else if (isFasterWhisper) {
    concurrencyLabel = "批处理 16 路并发转写（CT2）";
  } else if (isMusic) {
    concurrencyLabel = "单曲独占队列（防显存抖动）";
  }

  let streamingLabel = "网关分句拼接流式";
  if (isMusic) {
    streamingLabel = "整曲无损渲染输出（WAV）";
  } else if (isAsr) {
    streamingLabel = "分段批处理转写（支持 JSON / SRT / VTT 字幕）";
  } else if (isSglangOmni && isCosyVoice3) {
    streamingLabel = "整句流匹配声码（首包慢于 Qwen3 / VoxCPM2）";
  } else if (isSglangOmni) {
    streamingLabel = streamChunked === "off"
      ? "整句合并返回（已手动关闭分块流式）"
      : "原生逐帧真流式首包（亚秒级 TTFB）";
  } else if (isKokoro) {
    streamingLabel = "内置生成器流式分块（边生成边播）";
  }

  const badges: ImageAccelerationBadge[] = [{ label: engineLabel, tone: engineTone }];
  const tips: string[] = [];
  const warnings: string[] = [];

  if (maxSeqs > 0) {
    badges.push({ label: `并发 ${maxSeqs} 路`, tone: "sky" });
  } else if (isFasterWhisper) {
    badges.push({ label: "CT2 批处理转写", tone: "sky" });
  } else if (isMusic) {
    badges.push({ label: "单曲独占", tone: "amber" });
  } else {
    badges.push({ label: "原生单路", tone: "neutral" });
  }

  if (isFasterWhisper) {
    const ctLabel = computeType === "int8_float16" ? "INT8+FP16 极省显存" : "FP16 高吞吐";
    badges.push({ label: `计算精度 ${ctLabel}`, tone: "sky" });
  }

  if (!isMusic && !isAsr) {
    if (isSglangOmni && !isCosyVoice3 && streamChunked !== "off") {
      badges.push({ label: "真流式亚秒级首包", tone: "emerald" });
    } else if (isSglangOmni && isCosyVoice3) {
      badges.push({ label: "整句流匹配声码", tone: "sky" });
    } else if (isKokoro) {
      badges.push({ label: "分块流式首包", tone: "sky" });
    } else {
      badges.push({ label: "分句拼接流式", tone: "sky" });
    }
  } else if (isAsr) {
    badges.push({ label: "SRT / VTT 字幕直出", tone: "sky" });
  }

  const estVram = Number(recipe?.estimated_vram_gb ?? 0) || 0;
  const isLargeOnly = String(wf.l4_tier_status ?? "").trim().toLowerCase() === "large_gpu_only";
  let supportsCoResident = false;
  let coResidentHint = "";
  if (isMusic) {
    supportsCoResident = false;
    coResidentHint = "建议独占单卡、勿与语音共卡（音乐扩散与声码显存峰值高，且网关已保底 300 秒长超时）。";
    badges.push({ label: "建议独占单卡 · 勿与语音共卡", tone: "amber" });
    warnings.push("音乐生成模型建议独占单卡、勿与语音共卡，避免长曲渲染触发同卡显存溢出或排队超时。");
  } else if (isLargeOnly || estVram >= 17 || /fish[-_]?s2[-_]?pro/.test(sig)) {
    supportsCoResident = false;
    coResidentHint = "显存占用接近单卡安全红线，建议单卡独占部署，避免与重型 ASR / TTS 同卡常驻。";
    badges.push({ label: "高显存 · 建议单卡独占", tone: "amber" });
  } else {
    supportsCoResident = true;
    coResidentHint = "支持 ASR + TTS 同卡常驻（总显存稳压 L4 20.69 GiB 安全线即可双服务共存，网关自动对共卡并发折减保底）。";
    badges.push({ label: "支持 ASR+TTS 同卡常驻", tone: "emerald" });
  }

  if (isSglangOmni && !isAsr) {
    tips.push("SGLang Omni 高并发档支持参考录音克隆与真流式首包，暂不支持专属训练音色（LoRA）热加载；需训练音色请选用原生单路配方。");
    if (isBelowSm80) {
      warnings.push("当前显卡算力低于 SM80（T4），SGLang Omni 高并发档建议部署在 L4 / A100 / G4 等 SM80+ 显卡上。");
    }
  } else if (!isMusic && !isAsr && /voxcpm2|omnivoice|qwen3-tts/.test(sig)) {
    tips.push("当前原生单路档支持专属训练音色（LoRA）热加载，适合精细音色定制与低成本部署。");
  } else if (isAsr) {
    tips.push("语音识别支持在试验场直接切换 JSON、SRT 字幕、VTT 字幕与详细时间戳（verbose_json）格式并一键下载。");
  }

  return {
    engineLabel,
    concurrencyLabel,
    streamingLabel,
    coResidentHint,
    isMusic,
    supportsCoResident,
    badges,
    tips,
    warnings
  };
}

export interface UncensoredLoRAUiInfo {
  available: boolean;
  repo?: string;
  file?: string;
  sizeLabel?: string;
  license?: string;
  vramDeltaGb?: number;
  fullModelHint?: string;
  disabledReason?: string;
}

/** 统一解析所有 LLM 配方的「无审查 LoRA」可用性与显存增量（与后端 runtimes.LookupUncensoredLoRA 严格同源，严禁跨底座通用） */
export function resolveUncensoredLoRAInfo(recipe?: {
  id?: string;
  category?: string;
  model_repo?: string;
  workflow_json?: Record<string, unknown> | null;
} | null): UncensoredLoRAUiInfo | null {
  if (!recipe || (recipe.category || "").trim().toLowerCase() !== "llm") return null;
  const wf = recipe.workflow_json || {};
  const engine = typeof wf.engine === "string" ? wf.engine.trim().toLowerCase() : "";
  const repo = (typeof wf.model_id === "string" && wf.model_id.trim() ? wf.model_id : recipe.model_repo || "").trim().toLowerCase();

  if (engine === "llama-server") {
    if (repo === "meta-models/muse-glimmer-1.5-30b-gguf" || repo === "unsloth/muse-glimmer-1.5-30b-gguf") {
      return {
        available: true,
        repo: "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF",
        file: "Muse-Glimmer-1.5-30B-Uncensored-LoRA.gguf",
        sizeLabel: "8.23 MiB",
        license: "Apache-2.0",
        vramDeltaGb: 0.15,
        fullModelHint: "亦可直接部署去审查整模型版 model-muse-glimmer-15-30b-uncensored-gguf"
      };
    }
    if (repo === "unsloth/qwen4-35b-a3b-gguf") {
      return {
        available: true,
        repo: "ZeroWw/Qwen4-35B-A3B-Uncensored-LoRA-GGUF",
        file: "Qwen4-35B-A3B-Uncensored-LoRA.gguf",
        sizeLabel: "65.87 MiB",
        license: "Apache-2.0（继承底座）",
        vramDeltaGb: 0.25,
        fullModelHint: "已有去审查整模型版：AtomicChat/Qwen4-35B-A3B-Uncensored-GGUF / OpenUncensored/Qwen4-35B-A3B-Uncensored"
      };
    }
    if (repo === "unsloth/qwen3.8-27b-gguf") {
      return {
        available: true,
        repo: "MurakumoKyo/Qwen3.8-27B-Uncensored-LoRA-GGUF",
        file: "PhalaCloud-Qwen3.8-27B-Uncensored-LoRA_BF16.gguf",
        sizeLabel: "12.39 MiB",
        license: "Apache-2.0",
        vramDeltaGb: 0.15,
        fullModelHint: "已有去审查整模型版：hletrd/Qwen3.8-27B-Uncensored-GGUF / huihui-ai/Huihui-Qwen3.8-27B-abliterated-GGUF"
      };
    }
    if (repo === "unsloth/gemma-4-26b-a4b-it-gguf") {
      return {
        available: true,
        repo: "ZeroWw/gemma-4-26B-A4B-it-Uncensored-LoRA-GGUF",
        file: "gemma-4-26B-A4B-it-Uncensored-LoRA.gguf",
        sizeLabel: "10.28 MiB",
        license: "Gemma",
        vramDeltaGb: 0.15,
        fullModelHint: "已有去审查整模型版：llmfan46/gemma-4-26B-A4B-it-ultra-uncensored-heretic-GGUF"
      };
    }
  }

  // 不可开：优先注明已有去审查整模型版路线，其余统一标「无可用 LoRA」
  const fullModelRouteMap: Record<string, string> = {
    "qwen/qwen4-35b-a3b-fp8": "已有去审查整模型版，推荐走整模型路线（OpenUncensored/Qwen4-35B-A3B-Uncensored、satellitedown/Qwen4-35B-A3B-NVFP4-Abliterated 或 GGUF 版）；当前 vLLM FP8 不支持动态 LoRA",
    "radixark/qwen4-35b-a3b-nvfp4": "已有同架构 G4 原生无审查 NVFP4 整模型版，推荐直接部署 satellitedown/Qwen4-35B-A3B-NVFP4-Abliterated",
    "unsloth/qwen3.6-35b-a3b-nvfp4-fast": "已有同架构 G4 原生无审查 NVFP4 整模型版，推荐直接部署 AEON-7/Qwen3.6-35B-A3B-heretic-NVFP4",
    "nvidia/qwen3.6-35b-a3b-nvfp4": "已有同架构 G4 原生无审查 NVFP4 整模型版，推荐直接部署 AEON-7/Qwen3.6-35B-A3B-heretic-NVFP4",
    "meta-models/muse-glimmer-1.5-30b": "已有去审查整模型版，推荐走整模型路线（AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF），或改用 GGUF 版开启 LoRA",
    "qwen/qwen3.8-27b-fp8": "已有去审查整模型版，推荐走整模型路线（hletrd/Qwen3.8-27B-Uncensored-GGUF），或改用 GGUF 版开启 LoRA",
    "google/gemma-4-e4b-it": "无可用 LoRA；已有去审查整模型版，推荐走整模型路线（llmfan46/gemma-4-E4B-it-ultra-uncensored-heretic-GGUF）",
    "unsloth/qwen3-coder-next-gguf": "无可用 LoRA；已有去审查整模型版，推荐走整模型路线（llmfan46/Qwen3-Coder-Next-Uncensored-Heretic-GGUF）",
    "unsloth/glm-4.7-flash-gguf": "无可用 LoRA；已有去审查整模型版，推荐走整模型路线（mradermacher/Huihui-GLM-4.7-Flash-abliterated-GGUF）",
    "unsloth/gpt-oss-20b-gguf": "无合规实核 GGUF LoRA；已有去审查整模型版，推荐走整模型路线（bartowski/huihui-ai_Huihui-gpt-oss-20b-BF16-abliterated-GGUF）",
    "unsloth/inkling-2-mini-gguf": "无可用 GGUF LoRA；已有去审查整模型版，推荐走整模型路线（AtomicChat/Inkling-2-Mini-Uncensored-GGUF）",
    "netprojects/nemotron-labs-cascade-3-30b-a3b-gguf": "无可用 LoRA；已有 L4 去审查整模型版，推荐走整模型路线（synthetic0x/Nemotron-Labs-Cascade-3-30B-A3B-Heretic-GGUF）",
    "openbmb/minicpm5-15b-a2.5b-gguf": "无可用 LoRA；已有 L4 去审查整模型版，推荐走整模型路线（SC117/MiniCPM5-15B-A2.5B-abliterated-FIT-GGUF）",
    "openbmb/minicpm-v-4.7-35b-a3b-gguf": "无可用 LoRA；已有 L4 去审查整模型版，推荐走整模型路线（AtomicChat/MiniCPM-V-4.7-35B-A3B-Uncensored-GGUF）",
    "google/gemma-4-31b-it": "无可用同底座 LoRA（社区 LoRA 为衍生底座，不可跨底座）；已有 L4 去审查整模型版，推荐走整模型路线（mradermacher/gemma-4-31B-it-ARA-heretic-GGUF）"
  };
  const reason = fullModelRouteMap[repo] || "无可用 LoRA（未核实到同底座且同引擎可加载的无审查 LoRA，LoRA 不可跨底座通用）";
  const hasFullRoute = reason.includes("整模型路线");
  return {
    available: false,
    fullModelHint: hasFullRoute ? reason : undefined,
    disabledReason: reason
  };
}

/** 统一判定模型配方是否属于语音转写（ASR）服务 */
export function isTranscriptionRecipe(recipe: {
  id?: string;
  name?: string;
  category?: string;
  model_repo?: string;
  description?: string;
  workflow_json?: Record<string, unknown>;
}): boolean {
  const wf = recipe.workflow_json;
  const gwProto = typeof wf?.gateway_protocol === "string" ? wf.gateway_protocol.toLowerCase() : "";
  const pipeKind = typeof wf?.pipeline_kind === "string" ? wf.pipeline_kind.toLowerCase() : "";
  const engine = typeof wf?.engine === "string" ? wf.engine.toLowerCase() : "";
  if (gwProto.includes("transcription") || pipeKind.includes("asr") || pipeKind.includes("whisper") || pipeKind.includes("sensevoice") || pipeKind.includes("qwen3_asr")) {
    return true;
  }
  if (engine === "transformers-audio" && (recipe.category || "").toLowerCase() === "audio") {
    return true;
  }
  const sig = `${recipe.id || ""} ${recipe.name || ""} ${recipe.model_repo || ""}`;
  return /(whisper|qwen3[-_]?asr|sensevoice|paraformer|\basr\b|语音转写|自动语音识别)/i.test(sig);
}

/** 将「模型英文主名 (中文亮点卖点)」优雅拆分为主标题与副亮点行，避免 1440px 卡片截断中文卖点 */
export function splitRecipeTitle(rawName: string): { mainTitle: string; tagline: string } {
  const trimmed = (rawName || "").trim();
  const match = trimmed.match(/^(.+?)\s*[（(]([^()（）]+)[)）]\s*$/);
  if (match && match[1].trim().length >= 3 && match[2].trim().length >= 2) {
    return { mainTitle: match[1].trim(), tagline: match[2].trim() };
  }
  return { mainTitle: trimmed, tagline: "" };
}

export interface ModalityUiMeta {
  kind: "chat" | "image" | "video" | "audio" | "transcription";
  label: string;
  actionLabel: string;
  readyActionLabel: string;
  pendingActionLabel: string;
  readyStageLabel: string;
  readyHint: string;
  waitingHint: string;
  badgeClass: string;
  accentBorderClass: string;
}

/** 统一解析全站各模态的图标色调、就绪文案与按钮动作名称（杜绝音频/视频出现「试聊」违和文案） */
export function resolveModalityUiMeta(
  protocol?: string | null,
  modelName?: string | null,
  category?: string | null
): ModalityUiMeta {
  const proto = (protocol || "").trim().toLowerCase();
  const cat = (category || "").trim().toLowerCase();
  const name = (modelName || "").trim().toLowerCase();

  if (
    proto.includes("transcription") ||
    proto === "audio-transcriptions" ||
    /(whisper|qwen3[-_]?asr|sensevoice|paraformer|\basr\b|语音转写|自动语音识别)/i.test(name)
  ) {
    return {
      kind: "transcription",
      label: "语音转写",
      actionLabel: "去转写音频",
      readyActionLabel: "已就绪 · 立即转写音频",
      pendingActionLabel: "前往试验场（就绪后转写）",
      readyStageLabel: "语音转写服务已就绪，可上传录音转文字",
      readyHint: "远端语音识别引擎已绿灯就绪，现在即可前往试验场「转写」工坊上传录音一键转文字。",
      waitingHint: "首次拉起需加载声学识别权重（约 1~3 分钟）；绿灯后即可上传录音实时转写。",
      badgeClass: "border-teal-500/35 bg-teal-500/12 text-teal-700 dark:text-teal-300",
      accentBorderClass: "border-l-teal-500"
    };
  }

  if (proto.includes("audio") || cat === "audio") {
    const isMusic = /music|ace[-_]?step|yue2|歌曲|作曲|音乐/.test(name);
    return {
      kind: "audio",
      label: isMusic ? "AI 音乐" : "语音合成",
      actionLabel: isMusic ? "立即创作音乐" : "立即试听配音",
      readyActionLabel: isMusic ? "已就绪 · 立即创作音乐" : "已就绪 · 立即试听配音",
      pendingActionLabel: isMusic ? "前往试验场（就绪后作曲）" : "前往试验场（就绪后配音）",
      readyStageLabel: isMusic ? "音乐生成模型已就绪，可立即创作歌曲" : "语音合成模型已就绪，可立即配音试听",
      readyHint: isMusic
        ? "远端音乐引擎已绿灯就绪，前往试验场输入歌词与曲风即可生成带唱腔音频。"
        : "远端语音合成服务已绿灯就绪，前往试验场输入文本即可合成并在线试听。",
      waitingHint: "首次拉起需准备音频环境并加载声学权重（约 1~3 分钟）；绿灯后即可在线试听并下载。",
      badgeClass: "border-emerald-500/35 bg-emerald-500/12 text-emerald-700 dark:text-emerald-300",
      accentBorderClass: "border-l-emerald-500"
    };
  }

  if (proto.includes("video") || cat === "video") {
    return {
      kind: "video",
      label: "视频生成",
      actionLabel: "立即生视频",
      readyActionLabel: "已就绪 · 立即生视频",
      pendingActionLabel: "前往试验场（就绪后生视频）",
      readyStageLabel: "视频生成引擎已就绪，可立即渲染短视频",
      readyHint: "远端视频引擎已绿灯就绪，前往试验场输入镜头描述即可渲染并在线播放 MP4。",
      waitingHint: "视频模型权重较大，首次加载约需 3~8 分钟；进度实时更新，绿灯后即可生成短视频。",
      badgeClass: "border-amber-500/35 bg-amber-500/12 text-amber-700 dark:text-amber-300",
      accentBorderClass: "border-l-amber-500"
    };
  }

  if (proto.includes("image") || cat === "image") {
    return {
      kind: "image",
      label: "图像生成",
      actionLabel: "立即画一张",
      readyActionLabel: "已就绪 · 立即画一张",
      pendingActionLabel: "前往试验场（就绪后绘新图）",
      readyStageLabel: "绘图模型已就绪，可立即出图预览",
      readyHint: "远端绘图引擎已绿灯就绪，前往试验场输入中文画面描述即可高清出图并下载。",
      waitingHint: "首次拉起需准备绘图环境与权重加载（约 2~5 分钟）；绿灯后即可在试验场画图预览。",
      badgeClass: "border-violet-500/35 bg-violet-500/12 text-violet-700 dark:text-violet-300",
      accentBorderClass: "border-l-violet-500"
    };
  }

  return {
    kind: "chat",
    label: cat === "uncensored" ? "无审查对话" : "文本对话",
    actionLabel: "立即试聊",
    readyActionLabel: "已就绪 · 立即前往试聊",
    pendingActionLabel: "前往试验场（就绪后试聊）",
    readyStageLabel: "大语言模型已就绪，可立即流式对话",
    readyHint: "远端推理服务已绿灯就绪，现在即可前往试验场流式试聊，或把三件套粘贴到外部软件。",
    waitingHint: "正在检查引擎和模型文件。首次启动耗时取决于下载、加载和编译进度。",
    badgeClass:
      cat === "uncensored"
        ? "border-rose-500/35 bg-rose-500/12 text-rose-700 dark:text-rose-300"
        : "border-sky-500/35 bg-sky-500/12 text-sky-700 dark:text-sky-300",
    accentBorderClass: "border-l-sky-500"
  };
}

/** 修正后端实时状态通用文案，防止非对话模态出现「可立即对话 / 试聊」等跨模态违和字样 */
export function adaptLiveStatusTextForModality(
  protocol: string | null | undefined,
  modelName: string | null | undefined,
  stage: string | undefined,
  rawStageLabel: string | undefined,
  rawHint: string | undefined,
  progress?: StartupDisplay | null
): { stageLabel: string; hint: string } {
  if (progress && (stage !== progress.phase || !rawHint || !rawStageLabel)) {
    return {
      stageLabel: "正在" + progress.title,
      hint: "进度按当前阶段单独计算，完成后还需确认服务就绪。"
    };
  }
  const meta = resolveModalityUiMeta(protocol, modelName);
  if (meta.kind === "chat") {
    return {
      stageLabel: rawStageLabel || "正在探查远端运行状态与权重加载进度...",
      hint: rawHint || meta.waitingHint
    };
  }
  if (stage === "ready") {
    const labelBad = !rawStageLabel || /对话|试聊/.test(rawStageLabel);
    const hintBad = !rawHint || /对话|试聊/.test(rawHint);
    return {
      stageLabel: labelBad ? meta.readyStageLabel : rawStageLabel,
      hint: hintBad ? meta.readyHint : rawHint
    };
  }
  const fixedHint = rawHint
    ? rawHint.replace(/立刻试聊|立即试聊|直接开聊/g, meta.actionLabel)
    : meta.waitingHint;
  return {
    stageLabel: rawStageLabel ? rawStageLabel.replace(/对话/g, meta.label) : "正在探查远端运行状态与权重加载进度...",
    hint: fixedHint
  };
}

export type RecipeGpuTierFilter = "all" | "t4" | "l4" | "a100" | "g4";

export interface RecipeGpuTierOption {
  key: RecipeGpuTierFilter;
  label: string;
  hint: string;
}

export const RECIPE_GPU_TIER_OPTIONS: readonly RecipeGpuTierOption[] = [
  { key: "all", label: "全部档位", hint: "展示当前分类下全部显存阶梯模型" },
  { key: "t4", label: "T4 16 GB", hint: "符合 T4 真机空卡 92% 安全线（≤ 13.80 GiB）" },
  { key: "l4", label: "L4 24 GB", hint: "符合 L4 真机空卡 92% 安全线（≤ 20.69 GiB）" },
  { key: "a100", label: "A100 40 GB+", hint: "需大于 L4 安全线且在 A100 80G 真机 92% 安全线内（≤ 72.82 GiB）" },
  { key: "g4", label: "G4 96 GB", hint: "大于 36.42 GiB 或推荐使用 G4，且在 G4 真机 92% 安全线内（≤ 87.94 GiB）" }
] as const;

// 严格按包 A 真机物理可用显存 × 0.92 空卡安全线 + 各档典型系统内存过滤（防止高内存 Strata 配方误推给 12 GiB 内存 T4 卡）。
export function matchesRecipeGpuTier(
  recipe: RecipeMemory & {
    default_gpu?: string;
    estimated_ram_gb?: number | null;
    min_ram_gb?: number | null;
    supports_low_ram?: boolean | null;
    workflow_json?: Record<string, unknown>;
  },
  tier: RecipeGpuTierFilter
): boolean {
  if (tier === "all") return true;
  const vram = defaultVramGb(recipe);
  const gpu = (recipe.default_gpu || "").toUpperCase();
  const fraction = VRAM_SAFE_FRACTION;
  const strata = isStrataRecipe(recipe);
  const basalt = isBasaltRecipe(recipe);
  const ramBounds = recipeRamBounds(recipe);
  const floorRamGb = ramBounds.supportsLowRam ? ramBounds.minRamGb : ramBounds.estimatedRamGb;
  const tierRamCap = (typicalRamGb: number) =>
    floorRamGb <= 0 || typicalRamGb * RAM_SAFE_FRACTION >= floorRamGb - 1e-6;

  const t4Limit = 15.0 * fraction;
  const l4Limit = 22.49 * fraction;
  const a10040Limit = 39.59 * fraction;
  const a10080Limit = 79.15 * fraction;
  const g4Limit = 95.59 * fraction;

  // Basalt 引擎严格限定 NVIDIA Blackwell sm_120 架构，仅匹配 G4 档位
  if (basalt) {
    return tier === "g4" && vram <= g4Limit && tierRamCap(170.0);
  }

  if (tier === "t4") {
    if (strata) return false;
    return vram <= t4Limit && tierRamCap(12.0);
  }
  if (tier === "l4") {
    return vram <= l4Limit && tierRamCap(50.0);
  }
  if (tier === "a100") {
    return ((vram > l4Limit && vram <= a10080Limit) || (/(A100|H100)/.test(gpu) && vram <= a10080Limit)) && tierRamCap(160.0);
  }
  if (tier === "g4") {
    return (vram > a10040Limit || /(G4|BLACKWELL|96G)/.test(gpu)) && vram <= g4Limit && tierRamCap(170.0);
  }
  return true;
}

export interface RecipeCapabilityBadge {
  label: string;
  tone: "sky" | "indigo" | "emerald" | "amber" | "rose";
}

/** 从配方名称、简介、仓库与分类提炼最多 2 枚精炼纯简体中文能力微标签 */
export function extractRecipeCapabilityBadges(recipe: {
  name?: string;
  description?: string;
  category?: string;
  model_repo?: string;
  release_label?: string;
  default_quant?: string;
  workflow_json?: Record<string, unknown>;
}): RecipeCapabilityBadge[] {
  const wfTags = Array.isArray(recipe.workflow_json?.tags)
    ? (recipe.workflow_json?.tags as unknown[]).map(String).join(" ")
    : "";
  const haystack = [
    recipe.name || "",
    recipe.description || "",
    recipe.model_repo || "",
    recipe.release_label || "",
    recipe.default_quant || "",
    wfTags
  ]
    .join(" ")
    .toLowerCase();
  const cat = (recipe.category || "").trim().toLowerCase();
  const badges: RecipeCapabilityBadge[] = [];
  const pushBadge = (label: string, tone: RecipeCapabilityBadge["tone"]) => {
    if (badges.length >= 2) return;
    if (badges.some((b) => b.label === label)) return;
    badges.push({ label, tone });
  };

  if (cat === "audio") {
    if (isTranscriptionRecipe(recipe)) {
      pushBadge("语音转写", "emerald");
      if (/(qwen3[-_]?asr|52 语|22 中文方言)/.test(haystack)) {
        pushBadge("多语种方言", "sky");
      } else if (/(99|srt|vtt|字幕|whisper)/.test(haystack)) {
        pushBadge("多语种字幕", "sky");
      } else if (/(sensevoice|方言|粤|15 倍|中文转写)/.test(haystack)) {
        pushBadge("中文方言极速", "sky");
      } else if (/(极速|超轻量|轻量|turbo|small)/.test(haystack)) {
        pushBadge("极速轻量", "sky");
      }
      return badges;
    }
    if (/(minimax[-_]?music|ace[-_]?step|yue2|歌曲|作曲|唱腔|音乐)/.test(haystack)) {
      pushBadge("音乐生成", "indigo");
      pushBadge(/(ace[-_]?step|yue2)/.test(haystack) ? "全曲立体声" : "带唱腔歌曲", "amber");
    }
    if (/(voicedesign|voice-design|声音设计|音色设计)/.test(haystack)) {
      pushBadge("声音设计", "indigo");
    }
    if (/(drama[-_]?3|多角色|广播剧)/.test(haystack)) {
      pushBadge("多角色剧场", "indigo");
    }
    if (/(零样本|语音克隆|声纹克隆|clone|zero-shot|voxcpm|qwen3-tts-12hz-1\.7b-base|omnivoice|cosyvoice|indextts|moss-tts|f5-tts|chatterbox)/.test(haystack)) {
      pushBadge("零样本克隆", "emerald");
    }
    if (/(kokoro|82m|0\.6b|极速|超轻量|轻量)/.test(haystack)) {
      pushBadge("极速轻量", "sky");
    }
    if (/(customvoice|情感|多角色|多语种|情绪|自然配音|播报|长篇)/.test(haystack)) {
      pushBadge("情感配音", "amber");
    }
    return badges;
  }

  if (cat === "image") {
    const cleaned = haystack.replace(/非蒸馏/g, "");
    if (/(edit|修图|编辑|改图|kontext|inpaint)/.test(cleaned)) {
      pushBadge("图像编辑", "indigo");
    }
    if (/(中文|汉字|海报|排版|qwen-image|glm-image|ernie-image|ideogram)/.test(cleaned)) {
      pushBadge("中文海报", "amber");
    }
    if (/(turbo|klein|schnell|极速|4步|8步|蒸馏)/.test(cleaned)) {
      pushBadge("极速出图", "emerald");
    } else if (/(非蒸馏|精细采样|2048|33\.1b|32b|旗舰)/.test(haystack)) {
      pushBadge("旗舰画质", "indigo");
    }
    if (/(flux|chroma|写实|摄影|人像|电影质感|hidream|krea|minimax-h3)/.test(cleaned)) {
      pushBadge("写实画质", "sky");
    }
    return badges;
  }

  if (cat === "video") {
    if (/(音画同生|音视频同生|音频同步|配音同步|ltx-2|minimax[-_]h3)/.test(haystack)) {
      pushBadge("音画同生", "indigo");
    }
    if (/(i2v|ti2v|图生视频|首尾帧|framepack)/.test(haystack)) {
      pushBadge("图生视频", "emerald");
    }
    if (/(实时|极速|lite|distilled)/.test(haystack)) {
      pushBadge("实时极速", "amber");
    }
    if (/(a14b|hunyuanvideo|wan2|电影|1080p|高帧)/.test(haystack)) {
      pushBadge("电影级画质", "sky");
    }
    if (badges.length === 0 && /(t2v|文生视频)/.test(haystack)) {
      pushBadge("文生视频", "sky");
    }
    return badges;
  }

  if (isBasaltRecipe(recipe)) {
    pushBadge("Blackwell 原生", "sky");
    pushBadge("DFlash2 投机", "emerald");
    return badges;
  }
  if (isStrataRecipe(recipe)) {
    pushBadge("混合分层", "indigo");
    if (/(q4_lite|95b|104b|125b|155b|763b|百亿|千亿|稀疏|大专家|nemochonk|qwen3\.8|qwen4|hy4|ling|deepseek)/i.test(haystack)) {
      pushBadge("稀疏大专家", "sky");
    }
  }
  if (/(coder|代码|编程|开发|sql)/.test(haystack)) pushBadge("代码推理", "indigo");
  if (/(thinking|qwq|deepseek-r1|r1-|深度思考|慢思考|逻辑推理|数学推理|reasoning)/.test(haystack)) {
    pushBadge("深度思考", "sky");
  }
  if (/(qwen.*-vl|vl-|全模态|多模态|视觉理解|看图|图文|gemma-4)/.test(haystack)) {
    pushBadge("多模态视觉", "emerald");
  }
  if (/(长上下文|128k|256k|409600|百万字|长文档|长文本)/.test(haystack)) {
    pushBadge("长上下文", "amber");
  }
  if (badges.length < 2 && /(gguf|q4_k_m|int4|低显存)/.test(haystack)) {
    pushBadge("低显存量化", "emerald");
  }
  if (badges.length === 0 && cat === "uncensored") {
    pushBadge("零拒答微调", "rose");
  }
  return badges;
}

const CATEGORY_ORDER: Record<string, number> = {
  llm: 0,
  uncensored: 1,
  image: 2,
  video: 3,
  audio: 4,
  custom: 5
};

const FLAGSHIP_PRIORITY_PATTERNS: readonly RegExp[] = [
  /muse[-_]?glimmer[-_]?15[-_]?30b[-_]?official/i,
  /qwen4[-_]?35b[-_]?a3b[-_]?l4/i,
  /nemotron[-_]?cascade3/i,
  /muse[-_]?glimmer[-_]?15[-_]?30b/i,
  /qwen4[-_]?35b.*fp8/i,
  /qwen4[-_]?35b.*gguf/i,
  /gemma[-_]?4[-_]?26b/i,
  /minicpm[-_]?v47/i,
  /qwen3\.?8[-_]?27b/i,
  /qwen3\.?6[-_]?27b/i,
  /gemma[-_]?4[-_]?31b/i,
  /qwen3[-_]?coder[-_]?next/i,
  /deepseek[-_]?v4/i,
  /deepseek[-_]?r1/i,
  /glm[-_]?4\.?7/i,
  /gpt[-_]?oss[-_]?120b/i,
  /gpt[-_]?oss[-_]?20b/i,
  /minimax[-_]?h3/i,
  /flux[-_.]?3/i,
  /flux\.?2[-_]?dev/i,
  /krea[-_]?2/i,
  /ideogram[-_]?4\.?6/i,
  /ernie[-_]?image/i,
  /qwen[-_]?image[-_]?2512/i,
  /flux\.?2/i,
  /qwen[-_]?image/i,
  /wan2\.?2/i,
  /ltx[-_]?2/i,
  /qwen3[-_]?asr[-_]?1\.7b/i,
  /whisper[-_]?large[-_]?v3[-_]?turbo/i,
  /sensevoice[-_]?small/i,
  /qwen3[-_]?tts[-_]?12hz[-_]?1\.7b[-_]?base/i,
  /voxcpm2/i,
  /cosyvoice3/i,
  /indextts[-_]?2\.5/i,
  /moss[-_]?tts[-_]?v1\.5/i,
  /drama[-_]?3/i,
  /ace[-_]?step/i,
  /yue2/i,
  /minimax[-_]?music/i
];

/** 核心旗舰标杆模型判定（每模态克制挑选代表旗舰，授予精致推荐微标） */
const FLAGSHIP_BADGE_PATTERNS: readonly RegExp[] = [
  /muse[-_]?glimmer[-_]?15[-_]?30b[-_]?official/i,
  /qwen4[-_]?35b[-_]?a3b[-_]?l4/i,
  /nemotron[-_]?cascade3/i,
  /qwen4[-_]?35b.*fp8/i,
  /qwen4[-_]?35b.*gguf/i,
  /gemma[-_]?4[-_]?31b/i,
  /qwen3[-_]?coder[-_]?next/i,
  /deepseek[-_]?v4/i,
  /flux[-_.]?3[-_]?image/i,
  /flux\.?2[-_]?dev/i,
  /ernie[-_]?image/i,
  /qwen[-_]?image/i,
  /wan2\.?2.*a14b/i,
  /minimax[-_]?h3/i,
  /ltx[-_]?2/i,
  /qwen3[-_]?asr[-_]?1\.7b/i,
  /whisper[-_]?large[-_]?v3[-_]?turbo/i,
  /qwen3[-_]?tts[-_]?12hz[-_]?1\.7b[-_]?base/i,
  /ace[-_]?step/i,
  /yue2/i,
  /drama[-_]?3/i,
  /minimax[-_]?music/i,
  /voxcpm2/i
];

export function isFlagshipRecipe(recipe: Pick<RecipeOut, "id" | "name" | "model_repo" | "builtin">): boolean {
  if (!recipe.builtin) return false;
  const sig = `${recipe.id} ${recipe.name} ${recipe.model_repo || ""}`;
  return FLAGSHIP_BADGE_PATTERNS.some((pattern) => pattern.test(sig));
}

/**
 * 旗舰大模型置顶推荐排序权重（绝不让语音/小模型按字母排在首位）
 */
export function computeRecipeRecommendRank(recipe: RecipeOut): number {
  const catBase = (CATEGORY_ORDER[recipe.category] ?? 6) * 1000;
  const sig = `${recipe.id} ${recipe.name} ${recipe.model_repo || ""}`;
  let flagshipIdx = 500;
  for (let i = 0; i < FLAGSHIP_PRIORITY_PATTERNS.length; i += 1) {
    if (FLAGSHIP_PRIORITY_PATTERNS[i].test(sig)) {
      flagshipIdx = i * 10;
      break;
    }
  }
  // 自定义/克隆副本仅保留极轻排序微调（+15），不再施加 +120 惩罚沉底
  const builtinBonus = recipe.builtin ? 0 : 15;
  const paramBonus = Math.max(0, 99 - Math.min(99, Math.round(Number(recipe.params_b) || 0)));
  return catBase + flagshipIdx + builtinBonus + paramBonus * 0.1;
}

export interface DownloadProgressInfo {
  percent: number | null;
  speedText: string | null;
  summaryText: string | null;
}

type LiveStatus = components["schemas"]["DeploymentLiveStatusResponse"];
type ProgressReport = NonNullable<LiveStatus["startup_progress"]>;
const phaseTitles = { downloading: "下载权重", loading: "加载分片", compiling: "编译引擎" } as const;
type Phase = keyof typeof phaseTitles;
export interface StartupDisplay extends DownloadProgressInfo {
  phase: Phase;
  title: string;
}

function isMeasuredStage(stage: string): stage is Phase {
  return stage === "downloading" || stage === "loading" || stage === "compiling";
}

function formatCounts(done: number, total: number, unit?: string): string {
  if (unit === "bytes") {
    const units = ["B", "KiB", "MiB", "GiB", "TiB", "PiB"];
    const i = Math.min(units.length - 1, Math.floor(Math.log2(total) / 10));
    const format = (n: number) => Number((n / 1024 ** i).toFixed(2));
    return `${format(done)}/${format(total)} ${units[i]}`;
  }
  const suffix = unit === "shards" ? " 分片" : unit === "files" ? " 文件" :
    unit === "steps" ? " 步" : unit === "graphs" ? " 张计算图" : "";
  return `${done}/${total}${suffix}`;
}

function displayProgress(phase: Phase, report: ProgressReport): StartupDisplay {
  const { completed, total, percent } = report;
  let ratio = typeof percent === "number" && percent >= 0 && percent <= 100 ? percent : null;
  let summary = report.summary_text || null;
  if (typeof completed === "number" && Number.isSafeInteger(completed) &&
      typeof total === "number" && Number.isSafeInteger(total) && total > 0 && completed >= 0 && completed <= total) {
    // 四舍五入不能让未完成的阶段提前显示 100%。
    ratio = completed === total ? 100 : Math.min(99.9, Math.round(completed * 1000 / total) / 10);
    summary = formatCounts(completed, total, report.unit);
  }
  return {
    title: phaseTitles[phase], phase, percent: ratio, summaryText: summary,
    speedText: phase === "downloading" ? report.speed_text || null : null
  };
}

// 旧接口没有 startup_progress。只从同一行取值，按时间倒序识别阶段，不能拼接其他阶段的数字。
function legacyProgress(logs: readonly string[] | null | undefined): ProgressReport | null {
  const lines = (logs ?? []).slice(-30).join("\n").split(/[\r\n]+/);
  for (const line of lines.reverse()) {
    if (/application startup complete|uvicorn running on|server is listening on|started server process|engine startup complete|服务端口已就绪/i.test(line)) return null;
    if (/KV cache usage|installing|安装依赖|\.whl\b|\.tar\.gz\b|tokenizer\.json|compilation_config[=:]|download_dir[=:]/i.test(line)) continue;
    if (/-\d+-of-\d+\.(?:safetensors|bin|gguf)\b|\bcompiling\b.*\btook\s+\d/i.test(line)) continue;
    const marker = line.match(/\[权重下载进度\]\s+(bytes|files)\s+(\d+)\/(\d+)/);
    if (marker) return { phase: "downloading", unit: marker[1], completed: Number(marker[2]), total: Number(marker[3]) };
    const pct = line.match(/\b(\d{1,3}(?:\.\d+)?)\s*%/);
    const percent = pct && !/memory|utilization/i.test(line) ? Number(pct[1]) : undefined;
    const graph = /capturing (?:cuda\s*)?graphs?/i.test(line);
    const compiling = graph || /\bcompiling\b|(?:torch\.compile|compilation)\s*(?:progress|:)|编译引擎/i.test(line);
    if (compiling || /loading (?:safetensors )?(?:checkpoint )?shards?|loading safetensors|加载分片/i.test(line)) {
      const count = line.slice(Math.max(0, line.search(/compiling|capturing|loading|编译引擎|加载分片/i))).match(/\b(\d+)\s*\/\s*(\d+)\b/);
      return {
        phase: compiling ? "compiling" : "loading", percent, unit: graph ? "graphs" : compiling ? "steps" : "shards",
        ...(count ? { completed: Number(count[1]), total: Number(count[2]) } : {})
      };
    }
    if (!pct || !/weights?\b|下载进度|正在拉取|Fetching\s+\d+\s+files|\.safetensors\b|\.gguf\b/i.test(line)) continue;
    const speed = line.match(/\d+(?:\.\d+)?\s*(?:[GMK]i?)?B\/s/i);
    const size = line.match(/\d+(?:\.\d+)?\s*[GMK](?:i?B)?\s*\/\s*\d+(?:\.\d+)?\s*[GMK](?:i?B)?/i);
    const files = line.match(/Fetching\s+\d+\s+files.*?(\d+\s*\/\s*\d+)/i);
    return {
      phase: "downloading", percent, speed_text: speed?.[0].replace(/\s+/g, " "),
      summary_text: size?.[0].replace(/\s+/g, "") ?? (files ? "分片 " + files[1].replace(/\s+/g, "") : undefined)
    };
  }
  return null;
}

export function extractDownloadProgress(logs?: string[] | null): DownloadProgressInfo {
  const report = legacyProgress(logs);
  if (report?.phase !== "downloading") return { percent: null, speedText: null, summaryText: null };
  const { percent, speedText, summaryText } = displayProgress("downloading", report);
  return { percent, speedText, summaryText };
}

type StartupDeployment = Pick<components["schemas"]["RecipeDeploymentOut"], "status" | "ready_at">;

// 在线进程短暂未响应时，探针仍可能返回 starting 和启动期的旧日志。
// 重启、重配可能沿用旧 ready_at，列表明确处于启动中时仍允许旧接口提供进度。
export function awaitingOnlineProbe(live?: LiveStatus | null, deployment?: StartupDeployment): boolean {
  if (!live || live.ready || live.startup_progress || ["failed", "stopped", "ready"].includes(live.stage)) return false;
  if (live.stage === "starting" && live.stage_label === "等待模型确认") return false;
  if (live.stage === "starting" && live.ready_at && !deployment?.ready_at) return true;
  return deployment?.status
    ? ["running", "deployed"].includes(deployment.status)
    : Boolean(live.ready_at || deployment?.ready_at);
}

export function resolveStartupProgress(live?: LiveStatus | null, deployment?: StartupDeployment): StartupDisplay | null {
  if (!live || live.ready || !["starting", "deploying", "downloading", "loading", "compiling"].includes(live.stage)) return null;
  const { stage, startup_progress: report } = live;
  if (report && isMeasuredStage(report.phase)) return displayProgress(report.phase, report);
  if (report !== undefined || awaitingOnlineProbe(live, deployment)) return null;
  // 兼容旧接口省略进度字段的情况。模型名待确认与降级后的空进度都不能重播旧日志。
  if (stage === "starting" && (live.stage_label === "等待模型确认" || live.ready_at)) return null;
  const old = legacyProgress(live.recent_logs);
  if (old && isMeasuredStage(old.phase) && !(stage === "compiling" && old.phase !== "compiling") &&
      !(stage === "loading" && old.phase === "downloading")) return displayProgress(old.phase, old);
  return isMeasuredStage(stage) ? displayProgress(stage, { phase: stage }) : null;
}

export function triggerJsonDownload(filename: string, data: unknown): void {
  const blob = new Blob([JSON.stringify(data, null, 2)], { type: "application/json;charset=utf-8" });
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = filename;
  document.body.appendChild(a);
  a.click();
  document.body.removeChild(a);
  window.setTimeout(() => URL.revokeObjectURL(url), 1000);
}

// =========================================================================
// 部署向导、显存矩阵预检与原位重配的统一参数映射纯函数（零外部运行时依赖）
// 覆盖 Basalt / Strata / GGUF / vLLM 全引擎，支持 matrixParams.ts 独立导出单测
// =========================================================================

export interface MatrixExtractedParamLike {
  key: string;
  label?: string;
  type?: string;
  default?: unknown;
  options?: string[];
}

export type ExtendedVRAMMatrixRequest = Partial<components["schemas"]["VRAMMatrixRequest"]> & {
  max_num_seqs?: number;
  quant_tag?: string;
  basalt_variant?: string;
  basalt_drafter?: string;
  basalt_ple_io?: string;
  kv_cache_type?: string;
  parallel_slots?: string;
  strata_variant?: string;
  spec_mode?: string;
  mmproj?: string;
};

export type NormalizedEngineKind = "basalt" | "strata" | "vllm" | "llama-server" | "other";

/** 识别配方或部署所使用的规范引擎类别 */
export function resolveMatrixEngineKind(
  recipeOrEngine?:
    | string
    | {
        id?: string | null;
        name?: string | null;
        engine_type?: string | null;
        workflow_json?: Record<string, unknown> | null;
      }
    | null
): NormalizedEngineKind {
  if (!recipeOrEngine) return "other";
  const raw =
    typeof recipeOrEngine === "string"
      ? recipeOrEngine
      : String(recipeOrEngine.workflow_json?.engine ?? recipeOrEngine.engine_type ?? "");
  const eng = raw.trim().toLowerCase();
  if (eng.includes("basalt")) return "basalt";
  if (eng.includes("strata")) return "strata";
  if (eng === "vllm" || eng.includes("vllm")) return "vllm";
  if (eng.includes("llama") || eng.includes("gguf")) return "llama-server";
  return "other";
}

/** 归一化多模态视觉开关（完整保留 Basalt 支持的 dynamic，绝不裁掉合法值） */
export function normalizeVisionMode(raw: unknown): "off" | "on" | "dynamic" | undefined {
  const clean = String(raw ?? "").trim().toLowerCase();
  if (clean === "off" || clean === "on" || clean === "dynamic") {
    return clean;
  }
  return undefined;
}

/** 归一化 Strata 低内存专家映射模式 */
export function normalizeLowRamMode(raw: unknown): "auto" | "on" | "off" | undefined {
  const clean = String(raw ?? "").trim().toLowerCase();
  if (clean === "auto" || clean === "on" || clean === "off") {
    return clean;
  }
  return undefined;
}

/** 归一化正整数并发槽位（字符串形式发送给矩阵接口，如 "1" / "4" / "8"） */
export function normalizeParallelSlots(raw: unknown): string | undefined {
  if (raw === undefined || raw === null) return undefined;
  const clean = String(raw).trim();
  if (!clean) return undefined;
  const num = Number(clean);
  if (!Number.isFinite(num) || num <= 0) return undefined;
  return String(Math.round(num));
}

const QUANT_PARAM_KEY_PRIORITY = [
  "basalt_variant",
  "strata_variant",
  "gguf_quant",
  "quant_variant",
  "quant_tag",
  "quantization",
  "compute_type"
] as const;

/** 从配方提取参数列表中定位量化/权重变体参数项（覆盖 basalt_variant / strata_variant / gguf_quant / quant_variant 等） */
export function findRecipeQuantParam<T extends MatrixExtractedParamLike>(
  extractedParams: readonly T[] | null | undefined,
  recipe?: Pick<RecipeOut, "workflow_json"> | null
): T | null {
  if (!Array.isArray(extractedParams) || extractedParams.length === 0) return null;
  const engine = resolveMatrixEngineKind(recipe);
  const byKey = new Map(extractedParams.map((p) => [p.key.trim().toLowerCase(), p]));
  if (engine === "basalt" && byKey.has("basalt_variant")) {
    return byKey.get("basalt_variant") ?? null;
  }
  if (engine === "strata" && byKey.has("strata_variant")) {
    return byKey.get("strata_variant") ?? null;
  }
  for (const key of QUANT_PARAM_KEY_PRIORITY) {
    if (byKey.has(key)) return byKey.get(key) ?? null;
  }
  return (
    extractedParams.find((p) => /quant|strata_variant|basalt_variant/i.test(p.key)) ?? null
  );
}

/** 从表单参数、配方默认值与工作流中按引擎优先级提取有效量化档位 */
export function resolveEffectiveQuantization(
  params: Record<string, unknown>,
  recipe?: (Partial<RecipeOut> & {
    basalt_variant?: string;
    workflow_json?: Record<string, unknown> | null;
  }) | null,
  quantParamKey?: string | null
): string {
  const wf = (recipe?.workflow_json ?? {}) as Record<string, unknown>;
  const engine = resolveMatrixEngineKind(recipe);

  const pickNonEmpty = (...candidates: unknown[]): string => {
    for (const item of candidates) {
      const s = String(item ?? "").trim();
      if (s) return s;
    }
    return "";
  };

  if (engine === "basalt") {
    return pickNonEmpty(
      params.basalt_variant,
      quantParamKey ? params[quantParamKey] : undefined,
      params.quantization,
      recipe?.basalt_variant,
      wf.basalt_variant,
      recipe?.default_quant,
      "NVFP4"
    );
  }
  if (engine === "strata") {
    return pickNonEmpty(
      params.strata_variant,
      quantParamKey ? params[quantParamKey] : undefined,
      params.quant_variant,
      params.quantization,
      wf.strata_variant,
      recipe?.default_quant
    );
  }
  return pickNonEmpty(
    quantParamKey ? params[quantParamKey] : undefined,
    params.gguf_quant,
    params.quant_variant,
    params.strata_variant,
    params.quant_tag,
    params.quantization,
    params.compute_type,
    wf.gguf_quant,
    wf.quant_variant,
    wf.strata_variant,
    wf.quant_tag,
    wf.quantization,
    recipe?.default_quant
  );
}

export interface BuildDeployMatrixInput {
  recipe: Partial<RecipeOut> & {
    id: string;
    basalt_variant?: string;
    basalt_drafter?: string;
    basalt_ple_io?: string;
    workflow_json?: Record<string, unknown> | null;
  };
  formParams: Record<string, unknown>;
  quantParamKey?: string | null;
  contextParamKey?: string | null;
  uncensoredLoraEnabled?: boolean;
  includeNodeCapacity?: boolean;
}

/** 构造部署向导的显存矩阵预检请求，确保 Basalt / Strata / GGUF / vLLM 所有显存相关字段与最终提交完全一致 */
export function buildDeployMatrixRequest(input: BuildDeployMatrixInput): ExtendedVRAMMatrixRequest {
  const { recipe, formParams, quantParamKey, contextParamKey, uncensoredLoraEnabled } = input;
  const wf = (recipe.workflow_json ?? {}) as Record<string, unknown>;
  const engine = resolveMatrixEngineKind(recipe);
  const isBasalt = engine === "basalt";
  const isVllm = engine === "vllm";

  const gpuLayersRaw = Number(formParams.gpu_layers ?? formParams.n_gpu_layers ?? formParams.ngl);
  const framesRaw = Number(formParams.frames ?? formParams.num_frames);
  const memUtilRaw = Number(formParams.gpu_memory_utilization);
  const maxNumSeqsRaw = Number(formParams.max_num_seqs);
  const resolutionRaw = String(formParams.resolution ?? "").trim();
  const quantTagRaw = String(formParams.quant_tag ?? "").trim();

  // 明确区分 vLLM 的 kv_cache_dtype 与 Basalt / Strata / GGUF 的 kv_cache_type
  const kvCacheDtypeRaw = String(formParams.kv_cache_dtype ?? (isVllm ? wf.kv_cache_dtype ?? "" : ""))
    .trim()
    .toLowerCase();
  const kvCacheTypeRaw = String(
    formParams.kv_cache_type ?? (!isVllm ? wf.kv_cache_type ?? "" : "")
  )
    .trim()
    .toLowerCase();

  // 保留 dynamic 视觉模式（不再把 dynamic 截断丢弃）
  const visionMode = normalizeVisionMode(formParams.vision_mode ?? wf.vision_mode);
  const lowRamMode = normalizeLowRamMode(formParams.low_ram_mode ?? wf.low_ram_mode);
  const parallelSlots = normalizeParallelSlots(formParams.parallel_slots ?? wf.parallel_slots);

  const basaltVariantRaw = isBasalt
    ? String(
        formParams.basalt_variant ?? recipe.basalt_variant ?? wf.basalt_variant ?? recipe.default_quant ?? "NVFP4"
      ).trim()
    : "";
  const basaltDrafterRaw = isBasalt
    ? String(formParams.basalt_drafter ?? recipe.basalt_drafter ?? wf.basalt_drafter ?? "dflash2").trim()
    : "";
  const isBasaltGlimmer = isBasalt && isBasaltMuseGlimmerModel(String(formParams.model_id ?? wf.model_id ?? recipe.model_repo ?? recipe.id ?? ""));
  const basaltPleIoRaw =
    isBasalt && !isBasaltGlimmer
      ? String(formParams.basalt_ple_io ?? recipe.basalt_ple_io ?? wf.basalt_ple_io ?? "ram").trim()
      : "";
  const specModeRaw = String(formParams.spec_mode ?? wf.spec_mode ?? "").trim().toLowerCase();
  const mmprojRaw = String(formParams.mmproj ?? wf.mmproj ?? "").trim().toLowerCase();

  const quantValueRaw = resolveEffectiveQuantization(formParams, recipe, quantParamKey);
  const ctxSource = contextParamKey
    ? formParams[contextParamKey]
    : formParams.ctx_size ?? formParams.max_model_len ?? formParams.context_length ?? wf.ctx_size ?? wf.max_model_len;
  const ctxNum = Number(ctxSource);

  const strataVariantRaw =
    engine === "strata"
      ? String(formParams.strata_variant ?? (quantParamKey === "strata_variant" ? formParams[quantParamKey] : undefined) ?? wf.strata_variant ?? "").trim()
      : "";

  return {
    recipe_id: recipe.id,
    model_id: String(formParams.model_id || formParams.model_name || "").trim() || undefined,
    quantization: quantValueRaw || undefined,
    context_length: Number.isFinite(ctxNum) && ctxNum > 0 ? Math.round(ctxNum) : undefined,
    ...(Number.isFinite(gpuLayersRaw) && gpuLayersRaw > 0 ? { gpu_layers: Math.round(gpuLayersRaw) } : {}),
    ...(Number.isFinite(framesRaw) && framesRaw > 0 ? { frames: Math.round(framesRaw) } : {}),
    ...(Number.isFinite(memUtilRaw) && memUtilRaw > 0.05 && memUtilRaw <= 0.99
      ? { gpu_memory_utilization: memUtilRaw }
      : {}),
    ...(Number.isFinite(maxNumSeqsRaw) && maxNumSeqsRaw > 0 ? { max_num_seqs: Math.round(maxNumSeqsRaw) } : {}),
    ...(quantTagRaw ? { quant_tag: quantTagRaw } : {}),
    ...(kvCacheDtypeRaw ? { kv_cache_dtype: kvCacheDtypeRaw } : {}),
    ...(kvCacheTypeRaw ? { kv_cache_type: kvCacheTypeRaw } : {}),
    ...(parallelSlots ? { parallel_slots: parallelSlots } : {}),
    ...(resolutionRaw ? { resolution: resolutionRaw } : {}),
    ...(uncensoredLoraEnabled ? { uncensored_lora: "on" } : {}),
    ...(visionMode ? { vision_mode: visionMode } : {}),
    ...(lowRamMode ? { low_ram_mode: lowRamMode } : {}),
    ...(basaltVariantRaw ? { basalt_variant: basaltVariantRaw } : {}),
    ...(strataVariantRaw ? { strata_variant: strataVariantRaw } : {}),
    ...(basaltDrafterRaw ? { basalt_drafter: basaltDrafterRaw } : {}),
    ...(basaltPleIoRaw ? { basalt_ple_io: basaltPleIoRaw } : {}),
    ...(specModeRaw ? { spec_mode: specModeRaw } : {}),
    ...(mmprojRaw ? { mmproj: mmprojRaw } : {}),
    include_node_capacity: input.includeNodeCapacity ?? true
  };
}

export interface ReconfigFormState {
  quant: string;
  ctx: number | null;
  visionMode: string;
  kvCacheDtype: string;
  kvCacheType: string;
  parallelSlots: string;
  lowRamMode: string;
  basaltDrafter: string;
  basaltPleIo: string;
  uncensoredLora: string;
  gpuMemUtil: string | number;
  gpuLayers: string | number;
  gpuLayersParamKey: string;
}

/** 从已有部署记录提取原位重配弹窗初始状态：Basalt 量化仅使用唯一权威字段 quant，并完整继承 kv_cache_type / parallel_slots / vision_mode（含 dynamic）等 */
export function extractReconfigureInitialState(
  dep: Pick<
    components["schemas"]["RecipeDeploymentOut"],
    "engine_type" | "quant_param_key" | "context_param_key" | "params"
  > & { model_name?: string; recipe_id?: string }
): ReconfigFormState {
  const params = ((dep.params || {}) as Record<string, unknown>);
  const engine = resolveMatrixEngineKind(dep);
  const isBasalt = engine === "basalt";
  const isBasaltGlimmer = isBasalt && isBasaltMuseGlimmerModel(dep.model_name || dep.recipe_id || "");
  const isStrata = engine === "strata";

  // 唯一权威量化状态：Basalt 优先读取 basalt_variant / quant_param_key，不再分裂两套状态
  const rawQuant = isBasalt
    ? String(
        params.basalt_variant ??
          (dep.quant_param_key ? params[dep.quant_param_key] : undefined) ??
          "NVFP4"
      ).trim()
    : dep.quant_param_key && params[dep.quant_param_key] != null
    ? String(params[dep.quant_param_key]).trim()
    : String(
        params.strata_variant ?? params.gguf_quant ?? params.quant_variant ?? params.quantization ?? ""
      ).trim();

  const ctxRaw =
    dep.context_param_key && Number(params[dep.context_param_key]) > 0
      ? Number(params[dep.context_param_key])
      : null;

  const visionMode = normalizeVisionMode(params.vision_mode) ?? "";
  const kvCacheDtype =
    typeof params.kv_cache_dtype === "string" ? params.kv_cache_dtype.trim().toLowerCase() : "";
  const kvCacheType =
    typeof params.kv_cache_type === "string" ? params.kv_cache_type.trim().toLowerCase() : "";
  const parallelSlots = normalizeParallelSlots(params.parallel_slots) ?? "";

  const lowRamMode =
    normalizeLowRamMode(params.low_ram_mode) ?? (isStrata ? "auto" : "");
  const basaltDrafter =
    typeof params.basalt_drafter === "string" && params.basalt_drafter.trim()
      ? params.basalt_drafter.trim().toLowerCase()
      : isBasalt
      ? "dflash2"
      : "";
  const basaltPleIo =
    isBasaltGlimmer
      ? ""
      : typeof params.basalt_ple_io === "string" && params.basalt_ple_io.trim()
      ? params.basalt_ple_io.trim().toLowerCase()
      : isBasalt
      ? "ram"
      : "";
  const uncensoredLora =
    typeof params.uncensored_lora === "string" ? params.uncensored_lora.trim().toLowerCase() : "";

  const gpuMemUtil =
    params.gpu_memory_utilization !== undefined &&
    params.gpu_memory_utilization !== null &&
    String(params.gpu_memory_utilization).trim() !== ""
      ? String(params.gpu_memory_utilization).trim()
      : "";

  let gpuLayersParamKey = "gpu_layers";
  let gpuLayers = "";
  if (params.gpu_layers !== undefined && params.gpu_layers !== null && String(params.gpu_layers).trim() !== "") {
    gpuLayersParamKey = "gpu_layers";
    gpuLayers = String(params.gpu_layers).trim();
  } else if (
    params.n_gpu_layers !== undefined &&
    params.n_gpu_layers !== null &&
    String(params.n_gpu_layers).trim() !== ""
  ) {
    gpuLayersParamKey = "n_gpu_layers";
    gpuLayers = String(params.n_gpu_layers).trim();
  } else if (params.ngl !== undefined && params.ngl !== null && String(params.ngl).trim() !== "") {
    gpuLayersParamKey = "ngl";
    gpuLayers = String(params.ngl).trim();
  }

  return {
    quant: rawQuant,
    ctx: ctxRaw,
    visionMode,
    kvCacheDtype,
    kvCacheType,
    parallelSlots,
    lowRamMode,
    basaltDrafter,
    basaltPleIo,
    uncensoredLora,
    gpuMemUtil,
    gpuLayers,
    gpuLayersParamKey
  };
}

export interface BuildReconfigureMatrixInput {
  deployment: Pick<
    components["schemas"]["RecipeDeploymentOut"],
    "id" | "recipe_id" | "model_name" | "engine_type" | "quant_param_key" | "context_param_key" | "params"
  >;
  state: ReconfigFormState;
  effectiveMemUtil: number | null;
  includeNodeCapacity?: boolean;
}

/** 构造原位重配弹窗的显存矩阵请求：继承已有部署有效参数并叠加用户草稿，杜绝回落配方默认值导致估值失真 */
export function buildReconfigureMatrixRequest(
  input: BuildReconfigureMatrixInput
): ExtendedVRAMMatrixRequest {
  const { deployment, state, effectiveMemUtil } = input;
  const engine = resolveMatrixEngineKind(deployment);
  const isBasalt = engine === "basalt";
  const depParams = ((deployment.params || {}) as Record<string, unknown>);

  const canonicalQuant = state.quant.trim();
  const visionMode = normalizeVisionMode(state.visionMode || depParams.vision_mode);
  const kvDtypeRaw = String(state.kvCacheDtype || depParams.kv_cache_dtype || "").trim().toLowerCase();
  const kvTypeRaw = String(state.kvCacheType || depParams.kv_cache_type || "").trim().toLowerCase();
  const parallelSlots = normalizeParallelSlots(state.parallelSlots || depParams.parallel_slots);
  const lowRamMode = normalizeLowRamMode(state.lowRamMode || depParams.low_ram_mode);
  const loraRaw = String(state.uncensoredLora || depParams.uncensored_lora || "").trim().toLowerCase();
  const gpuLayersClean = String(state.gpuLayers ?? "").trim();
  const gpuLayersNum = gpuLayersClean ? Number(gpuLayersClean) : NaN;
  const basaltVariantRaw = isBasalt ? canonicalQuant : "";
  const strataVariantRaw = engine === "strata" ? canonicalQuant : "";
  const basaltDrafterRaw = isBasalt ? String(state.basaltDrafter || depParams.basalt_drafter || "").trim() : "";
  const isBasaltGlimmer = isBasalt && isBasaltMuseGlimmerModel(deployment.model_name || deployment.recipe_id);
  const basaltPleIoRaw =
    isBasalt && !isBasaltGlimmer ? String(state.basaltPleIo || depParams.basalt_ple_io || "").trim() : "";
  const specModeRaw = String(depParams.spec_mode || "").trim().toLowerCase();
  const mmprojRaw = String(depParams.mmproj || "").trim().toLowerCase();

  return {
    recipe_id: deployment.recipe_id,
    model_id: deployment.model_name,
    reconfigure_deployment_id: deployment.id,
    context_length: state.ctx || undefined,
    quantization: canonicalQuant || undefined,
    ...(visionMode ? { vision_mode: visionMode } : {}),
    ...(kvDtypeRaw ? { kv_cache_dtype: kvDtypeRaw } : {}),
    ...(kvTypeRaw ? { kv_cache_type: kvTypeRaw } : {}),
    ...(parallelSlots ? { parallel_slots: parallelSlots } : {}),
    ...(lowRamMode ? { low_ram_mode: lowRamMode } : {}),
    ...(loraRaw === "on" || loraRaw === "off" ? { uncensored_lora: loraRaw } : {}),
    ...(basaltVariantRaw ? { basalt_variant: basaltVariantRaw } : {}),
    ...(strataVariantRaw ? { strata_variant: strataVariantRaw } : {}),
    ...(basaltDrafterRaw ? { basalt_drafter: basaltDrafterRaw } : {}),
    ...(basaltPleIoRaw ? { basalt_ple_io: basaltPleIoRaw } : {}),
    ...(specModeRaw ? { spec_mode: specModeRaw } : {}),
    ...(mmprojRaw ? { mmproj: mmprojRaw } : {}),
    ...(effectiveMemUtil !== null ? { gpu_memory_utilization: effectiveMemUtil } : {}),
    ...(Number.isFinite(gpuLayersNum) && gpuLayersNum > 0 ? { gpu_layers: Math.round(gpuLayersNum) } : {}),
    include_node_capacity: input.includeNodeCapacity ?? true
  };
}

export interface BuildReconfigureSubmitInput {
  deployment: Pick<
    components["schemas"]["RecipeDeploymentOut"],
    "engine_type" | "quant_param_key" | "context_param_key"
  >;
  current: ReconfigFormState;
  original: ReconfigFormState;
}

/** 构造原位重配保存提交载荷：保证 Basalt 量化唯一权威写入、KV 精度 / 并发槽位 / dynamic 视觉与预检 100% 一致 */
export function buildReconfigureSubmitParams(
  input: BuildReconfigureSubmitInput
): { ok: true; params: Record<string, unknown> } | { ok: false; error: string } {
  const { deployment, current, original } = input;
  const engine = resolveMatrixEngineKind(deployment);
  const isBasalt = engine === "basalt";
  const params: Record<string, unknown> = {};

  const canonicalQuant = current.quant.trim();
  if (canonicalQuant) {
    if (deployment.quant_param_key) {
      params[deployment.quant_param_key] = canonicalQuant;
    }
    if (isBasalt) {
      // Basalt 量化与 quant_param_key 同源，绝不再被另一套独立状态覆写
      params.basalt_variant = canonicalQuant;
    }
  }
  if (deployment.context_param_key && current.ctx) {
    params[deployment.context_param_key] = current.ctx;
  }
  const curVision = normalizeVisionMode(current.visionMode);
  const origVision = normalizeVisionMode(original.visionMode);
  if (curVision && (curVision !== origVision || Boolean(origVision))) {
    params.vision_mode = curVision;
  }
  const curKvDtype = current.kvCacheDtype.trim().toLowerCase();
  const origKvDtype = original.kvCacheDtype.trim().toLowerCase();
  if (curKvDtype && (curKvDtype !== origKvDtype || Boolean(origKvDtype))) {
    params.kv_cache_dtype = curKvDtype;
  }
  const curKvType = current.kvCacheType.trim().toLowerCase();
  const origKvType = original.kvCacheType.trim().toLowerCase();
  if (curKvType && (curKvType !== origKvType || Boolean(origKvType))) {
    params.kv_cache_type = curKvType;
  }
  const curSlots = normalizeParallelSlots(current.parallelSlots);
  const origSlots = normalizeParallelSlots(original.parallelSlots);
  if (curSlots && (curSlots !== origSlots || Boolean(origSlots))) {
    params.parallel_slots = curSlots;
  }
  const curLowRam = normalizeLowRamMode(current.lowRamMode);
  const origLowRam = normalizeLowRamMode(original.lowRamMode);
  if (curLowRam && (curLowRam !== origLowRam || Boolean(origLowRam))) {
    params.low_ram_mode = curLowRam;
  }
  if (isBasalt) {
    const curDrafter = current.basaltDrafter.trim().toLowerCase();
    const origDrafter = original.basaltDrafter.trim().toLowerCase();
    if (curDrafter && (curDrafter !== origDrafter || Boolean(origDrafter))) {
      params.basalt_drafter = curDrafter;
    }
    const curPleIo = current.basaltPleIo.trim().toLowerCase();
    const origPleIo = original.basaltPleIo.trim().toLowerCase();
    if (curPleIo && (curPleIo !== origPleIo || Boolean(origPleIo))) {
      params.basalt_ple_io = curPleIo;
    }
  }

  const cleanMemUtil = String(current.gpuMemUtil ?? "").trim();
  if (cleanMemUtil !== String(original.gpuMemUtil ?? "").trim()) {
    if (cleanMemUtil === "") {
      params.gpu_memory_utilization = "";
    } else {
      const parsedUtil = Number(cleanMemUtil);
      if (!Number.isFinite(parsedUtil) || parsedUtil <= 0.05 || parsedUtil > 0.99) {
        return { ok: false, error: "vLLM 显存池利用率须在 0.06 ~ 0.99 之间，留空将跟随默认策略" };
      }
      params.gpu_memory_utilization = parsedUtil;
    }
  }

  const cleanGpuLayers = String(current.gpuLayers ?? "").trim();
  if (cleanGpuLayers !== String(original.gpuLayers ?? "").trim() && cleanGpuLayers !== "") {
    const parsedLayers = Number(cleanGpuLayers);
    if (!Number.isInteger(parsedLayers) || parsedLayers < 1 || parsedLayers > 999) {
      return { ok: false, error: "显卡卸载层数须为 1 ~ 999 之间的整数" };
    }
    params[current.gpuLayersParamKey || "gpu_layers"] = parsedLayers;
  }

  return { ok: true, params };
}

// =========================================================================
// 模型配方广场部署就绪态与启动中态分拣（杜绝把仍在拉取/加载中的部署误标“运行中 · 去体验”）
// =========================================================================

const DEPLOYMENT_STARTING_STATUSES = new Set([
  "deploying",
  "starting",
  "loading",
  "downloading",
  "pulling",
  "compiling",
  "pending",
  "initializing",
  "installing",
  "probing",
  "reconfiguring"
]);

/** 判断某条活跃部署是否已经真正就绪可推理体验（仅 ready 或已取得就绪观察的 running/deployed 返回 true） */
export function isDeploymentReadyForExperience(
  dep?: { status?: string | null; ready_at?: string | null; mode?: string | null } | null
): boolean {
  if (!dep) return false;
  const st = (dep.status || "").trim().toLowerCase();
  if (!st || st === "stopped" || st === "failed" || st === "error") return false;
  if (DEPLOYMENT_STARTING_STATUSES.has(st)) return false;
  if (st === "ready") return true;
  if (st === "running" || st === "deployed") {
    if ((dep.mode || "").trim().toLowerCase() === "simulation") return true;
    return Boolean((dep.ready_at || "").trim());
  }
  return false;
}

/** 将某配方的全部活跃部署拆分为「已就绪可体验」与「启动中/加载中」两组（排除 stopped/failed/error） */
export function partitionRecipeDeployments<
  T extends { status?: string | null; ready_at?: string | null; mode?: string | null }
>(deps: readonly T[] | null | undefined): { ready: T[]; starting: T[] } {
  const ready: T[] = [];
  const starting: T[] = [];
  if (!Array.isArray(deps)) return { ready, starting };
  for (const dep of deps) {
    const st = (dep?.status || "").trim().toLowerCase();
    if (!st || st === "stopped" || st === "failed" || st === "error") continue;
    if (isDeploymentReadyForExperience(dep)) {
      ready.push(dep);
    } else {
      starting.push(dep);
    }
  }
  return { ready, starting };
}
