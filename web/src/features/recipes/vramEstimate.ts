// 部署向导动态显存估算、五模态视觉与文案映射、标题智能拆分、显卡档位快筛、能力微标签与下载进度解析工具
import type { components } from "@/shared/api/schema.generated";

type RecipeOut = components["schemas"]["RecipeOut"];
type VRAMNodeCapacity = components["schemas"]["VRAMNodeCapacity"];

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
  input?: { quantization?: string; model_id?: string } | null;
  tiers?: components["schemas"]["GPUTierEvaluation"][] | null;
};

const HARDWARE_BLOCK_REASON_RE = /原生 FP8|NVFP4|显卡架构不兼容|架构不兼容拦截|GPTQ-Marlin|Compute Capability|sm_?80|算力\s*<\s*8/i;

/** 识别配方是否使用 vLLM 引擎（同卡混部默认按真机可用显存 × 90% 预占池做门禁，空卡默认与 92% 物理安全线统一） */
export function isVllmRecipe(recipe?: { workflow_json?: Record<string, unknown> | null } | null): boolean {
  const engine = typeof recipe?.workflow_json?.engine === "string"
    ? recipe.workflow_json.engine.trim().toLowerCase()
    : "";
  return engine === "vllm";
}

/** 识别配方是否使用 Strata 稀疏大专家混合分层引擎（需显存 + 系统内存 + 磁盘三联预检且整卡独占） */
export function isStrataRecipe(recipe?: { workflow_json?: Record<string, unknown> | null } | null): boolean {
  const engine = typeof recipe?.workflow_json?.engine === "string"
    ? recipe.workflow_json.engine.trim().toLowerCase()
    : "";
  return engine === "strata";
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

/** 与后端显卡架构判定一致：全引擎拦截非 Blackwell 显卡运行 NVFP4，同时校验 Qwen4 bf16_nvfp4_kv 缓存档。 */
export function nvfp4Unavailable(quant?: string, gpu?: string, modelId?: string) {
  const qLow = (quant || "").trim().toLowerCase();
  const mLow = (modelId || "").trim().toLowerCase();
  const isNativeKV = qLow === "bf16_nvfp4_kv";
  const isAnyNVFP4 = isNativeKV || qLow.includes("nvfp4") || mLow.includes("nvfp4");
  if (!isAnyNVFP4) return false;
  const name = gpu?.trim().toUpperCase().replace(/^NVIDIA /, "") || "";
  const isG4 = ["G4", "G4-BLACKWELL-96GB", "RTX PRO 6000 BLACKWELL SERVER EDITION"].includes(name) || name.includes("BLACKWELL");
  if (!isG4) return true;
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
// 未传 nodeCapacity 时按规范显卡档位与非 SM80 架构规则兜底（向后兼容 3 参数调用）。
export function nodeBudget(
  estimate?: Budget | null,
  gpu?: string,
  quant?: string,
  nodeCapacity?: Partial<VRAMNodeCapacity> | null
) {
  const effectiveQuant = quant?.trim() || estimate?.input?.quantization;
  if (nodeCapacity) {
    const block = (nodeCapacity.hardware_block_reason || "").trim();
    const required =
      typeof nodeCapacity.required_vram_gb === "number" &&
      Number.isFinite(nodeCapacity.required_vram_gb) &&
      nodeCapacity.required_vram_gb > 0
        ? nodeCapacity.required_vram_gb
        : estimate?.required_vram_gb ?? 0;
    const allowForceOverride =
      typeof nodeCapacity.allow_force_override === "boolean"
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
  const block = blocked
    ? tier!.reason
    : nvfp4Unavailable(effectiveQuant, gpu, estimate?.input?.model_id)
    ? "NVFP4 缓存仅适用于指定的 Qwen4 配方和 G4 Blackwell 显卡"
    : "";
  const tierTotal = (tier?.usable_vram_gb && tier.usable_vram_gb > 0 ? tier.usable_vram_gb : tier?.vram_gb) ?? 0;
  const required =
    tier && Number.isFinite(tier.headroom_gb) && tierTotal > 0
      ? Math.max(0, Math.round((tierTotal - tier.headroom_gb) * 100) / 100)
      : estimate?.required_vram_gb ?? 0;
  return { required, block, allowForceOverride: !block, diskLimitGb: null as number | null };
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
  "UD-Q4_K_XL": "UD-Q4_K_XL 动态高精度四比特档",
  "INT4-Q4_K": "INT4-Q4_K 官方量化主权重（Meta 三件套）",
  IQ4_NL: "IQ4_NL 非线性四比特档（24G L4 专配）",
  MXFP4: "MXFP4 微缩放四比特档（低显存高速）",
  "LayerFit-IQ4_NL": "LayerFit-IQ4_NL 逐层校准四比特档",
  "UD-IQ4_XS": "UD-IQ4_XS 动态极省四比特档",
  Q5_K: "Q5_K 高质量五比特均衡档",
  Q5_K_M: "Q5_K_M 高质量五比特档",
  Q5_K_S: "Q5_K_S 轻省五比特档",
  Q6_K: "Q6_K 近无损六比特高保真档",
  "UD-Q5_K_M": "UD-Q5_K_M 动态五比特质量档",
  "UD-Q6_K_XL": "UD-Q6_K_XL 动态六比特近无损档",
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
  comfy_int8_w4a8: "Comfy-Org INT8 + W4A8 组合路线（L4 推荐）",
  gguf_q8_0: "社区 GGUF Q8_0 八比特档",
  int8_offload: "INT8 降档 + 分时 CPU 卸载（L4 适配）",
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
    int8: "INT8 八比特键值缓存（长上下文推荐）",
    q4_0: "Q4_0 四比特键值缓存（极限省显存）",
    fp16: "FP16 半精度键值缓存（原精度）",
    auto: "自动选择键值缓存精度"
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
    on: "开启原生视觉看图（加载 Qwen4 视觉分支 · 约 +2.64 GiB 显存）"
  }
};

/** 将下拉选项枚举值转为中文易读标签，未命中则原样保留。 */
export function formatAdvancedOptionLabel(key: string, opt: string): string {
  const byKey = ADVANCED_OPTION_LABELS[key];
  if (byKey && byKey[opt]) return byKey[opt];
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
  const ramBounds = recipeRamBounds(recipe);
  const floorRamGb = ramBounds.supportsLowRam ? ramBounds.minRamGb : ramBounds.estimatedRamGb;
  const tierRamCap = (typicalRamGb: number) =>
    floorRamGb <= 0 || typicalRamGb * RAM_SAFE_FRACTION >= floorRamGb - 1e-6;

  const t4Limit = 15.0 * fraction;
  const l4Limit = 22.49 * fraction;
  const a10040Limit = 39.59 * fraction;
  const a10080Limit = 79.15 * fraction;
  const g4Limit = 95.59 * fraction;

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

  if (isStrataRecipe(recipe)) {
    pushBadge("混合分层", "indigo");
    if (/(95b|104b|125b|155b|763b|百亿|千亿|稀疏|大专家|nemochonk|qwen3\.8|hy4|ling|deepseek)/i.test(haystack)) {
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
