// 全站唯一权威硬件规格、真机可用显存与计算单元参考费率表（与后端 colab.AllCanonicalSpecs 保持 100% 同源）

export const GPU_SAFE_VRAM_FRACTION = 0.92;
export const VLLM_SAFE_VRAM_FRACTION = 0.9;

export interface GpuTierSpec {
  /** 标准硬件档位标识 */
  tier: string;
  /** 简短展示名称 */
  shortName: string;
  /** 兼容简称别名（用于兼容后端旧简写键如 T4 / L4） */
  alias?: string;
  /** 加速器类型：显卡或张量处理器 */
  acceleratorKind?: "gpu" | "tpu";
  /** 中文定位标签 */
  label: string;
  /** 标称物理显存（GB） */
  vramGb: number;
  /** 云端真机物理可用显存（GiB，扣除纠错内存与驱动预留） */
  usableVramGb: number;
  /** 按真机可用显存 × 92% 核算的安全可用显存上限（GiB） */
  safeVramGb: number;
  /** 云端典型可用系统内存（GiB，与后端 colab.UsableRAMForGPU 保持同源） */
  typicalRamGb?: number;
  /** 唯一权威基准参考费率（计算单元/时） */
  cuPerHour: number;
  /** 典型推荐场景 */
  scene: string;
}

function round2(value: number): number {
  return Math.round(value * 100) / 100;
}

export const GPU_TIER_SPECS: readonly GpuTierSpec[] = [
  {
    tier: "T4-16GB",
    shortName: "T4",
    alias: "T4",
    acceleratorKind: "gpu",
    label: "T4 入门卡",
    vramGb: 16,
    usableVramGb: 15.0,
    safeVramGb: round2(15.0 * GPU_SAFE_VRAM_FRACTION), // 13.80 GiB
    typicalRamGb: 12.0,
    cuPerHour: 1.32,
    scene: "7B~9B 量化 / 拟真语音 / 轻量绘图"
  },
  {
    tier: "L4-24GB",
    shortName: "L4",
    alias: "L4",
    acceleratorKind: "gpu",
    label: "L4 性价比主力",
    vramGb: 24,
    usableVramGb: 22.49,
    safeVramGb: round2(22.49 * GPU_SAFE_VRAM_FRACTION), // 20.69 GiB
    typicalRamGb: 50.0,
    cuPerHour: 2.73,
    scene: "14B~27B 量化 / 旗舰生图 / 轻视频"
  },
  {
    tier: "A100-40GB",
    shortName: "A100-40G",
    alias: "A100",
    acceleratorKind: "gpu",
    label: "A100 专业 40G",
    vramGb: 40,
    usableVramGb: 39.59,
    safeVramGb: round2(39.59 * GPU_SAFE_VRAM_FRACTION), // 36.42 GiB
    typicalRamGb: 80.0,
    cuPerHour: 11.77,
    scene: "32B 满血推理 / 高速对话与视频"
  },
  {
    tier: "G4-Blackwell-96GB",
    shortName: "G4-96G",
    alias: "G4",
    acceleratorKind: "gpu",
    label: "G4 Blackwell 96G",
    vramGb: 96,
    usableVramGb: 95.59,
    safeVramGb: round2(95.59 * GPU_SAFE_VRAM_FRACTION), // 87.94 GiB
    typicalRamGb: 170.0,
    cuPerHour: 12.35,
    scene: "96G 巨显存高性价比 / 70B+ 与旗舰视频"
  },
  {
    tier: "A100-80GB",
    shortName: "A100-80G",
    acceleratorKind: "gpu",
    label: "A100 大显存 80G",
    vramGb: 80,
    usableVramGb: 79.15,
    safeVramGb: round2(79.15 * GPU_SAFE_VRAM_FRACTION), // 72.82 GiB
    typicalRamGb: 160.0,
    cuPerHour: 14.5,
    scene: "70B 量化 / 长上下文满血对话"
  },
  {
    tier: "H100-80GB",
    shortName: "H100",
    alias: "H100",
    acceleratorKind: "gpu",
    label: "H100 算力旗舰",
    vramGb: 80,
    usableVramGb: 79.15,
    safeVramGb: round2(79.15 * GPU_SAFE_VRAM_FRACTION), // 72.82 GiB
    typicalRamGb: 160.0,
    cuPerHour: 19.6,
    scene: "FP8 极速吞吐 / 高并发旗舰推理"
  }
] as const;

// 张量处理器（TPU）规范档位与参考费率（与后端包 A 注册表完全对齐）
export const TPU_TIER_SPECS: readonly GpuTierSpec[] = [
  {
    tier: "V5E1",
    shortName: "V5E1",
    alias: "V5E",
    acceleratorKind: "tpu",
    label: "张量处理器 v5e-1",
    vramGb: 16,
    usableVramGb: 16.0,
    safeVramGb: round2(16.0 * GPU_SAFE_VRAM_FRACTION), // 14.72 GiB
    typicalRamGb: 45.0,
    cuPerHour: 2.0,
    scene: "轻量张量加速推理与微调"
  },
  {
    tier: "V6E1",
    shortName: "V6E1",
    alias: "V6E",
    acceleratorKind: "tpu",
    label: "张量处理器 v6e-1",
    vramGb: 32,
    usableVramGb: 32.0,
    safeVramGb: round2(32.0 * GPU_SAFE_VRAM_FRACTION), // 29.44 GiB
    typicalRamGb: 90.0,
    cuPerHour: 3.5,
    scene: "新一代高带宽张量加速推理与训练"
  }
] as const;

export const ALL_HARDWARE_TIER_SPECS: readonly GpuTierSpec[] = [
  ...GPU_TIER_SPECS,
  ...TPU_TIER_SPECS
] as const;

/** 按显卡或张量处理器标识查询包 A 规范硬件规格（支持简称、全称与大小写不敏感匹配） */
export function lookupHardwareTierSpec(raw?: string | null): GpuTierSpec | undefined {
  const norm = (raw || "").trim().toUpperCase().replace(/^NVIDIA\s+/, "");
  if (!norm) return undefined;
  for (const spec of ALL_HARDWARE_TIER_SPECS) {
    if (
      spec.tier.toUpperCase() === norm ||
      spec.shortName.toUpperCase() === norm ||
      (spec.alias && spec.alias.toUpperCase() === norm)
    ) {
      return spec;
    }
  }
  if (norm.includes("BLACKWELL") || /\bG4\b|^G4[-_/]/.test(norm)) {
    return GPU_TIER_SPECS.find((s) => s.tier === "G4-Blackwell-96GB");
  }
  if (norm.includes("H100")) return GPU_TIER_SPECS.find((s) => s.tier === "H100-80GB");
  if (norm.includes("A100")) {
    return norm.includes("80")
      ? GPU_TIER_SPECS.find((s) => s.tier === "A100-80GB")
      : GPU_TIER_SPECS.find((s) => s.tier === "A100-40GB");
  }
  if (/\bL4\b|^L4[-_/]/.test(norm)) return GPU_TIER_SPECS.find((s) => s.tier === "L4-24GB");
  if (/\bT4\b|^T4[-_/]/.test(norm)) return GPU_TIER_SPECS.find((s) => s.tier === "T4-16GB");
  if (norm.includes("V6E")) return TPU_TIER_SPECS.find((s) => s.tier === "V6E1");
  if (norm.includes("V5E") || norm.includes("V5P") || norm.includes("V28") || norm.includes("V2-8")) {
    return TPU_TIER_SPECS.find((s) => s.tier === "V5E1");
  }
  return undefined;
}

/** 计算节点有效真机可用显存（GiB）：云端协作卡尚未探针校准为标称整数时收敛至包 A 真机物理可用容量 */
export function resolveEffectiveNodeVramGb(
  gpuType?: string | null,
  sourceType?: string | null,
  reportedTotalGb?: number | null
): number {
  const reported = Number(reportedTotalGb || 0);
  const isSsh = (sourceType || "").trim().toLowerCase() === "ssh";
  if (!isSsh) {
    const spec = lookupHardwareTierSpec(gpuType);
    if (spec && spec.acceleratorKind === "gpu" && spec.usableVramGb > 0) {
      if (!Number.isFinite(reported) || reported <= 0 || reported > spec.usableVramGb) {
        return spec.usableVramGb;
      }
      return reported;
    }
  }
  if (Number.isFinite(reported) && reported > 0) return reported;
  return lookupHardwareTierSpec(gpuType)?.usableVramGb ?? 0;
}

export interface NodeRamTelemetry {
  /** 主机系统总内存（GiB），0 表示未知 */
  totalGb: number;
  /** 主机当前可用内存（GiB），未观测时按规格或总内存估算 */
  availGb: number;
  /** 是否已完成远端心跳实测 */
  observed: boolean;
  /** 是否来自云卡典型规格估算 */
  isSpecEstimate: boolean;
}

/** 统一解析节点主机系统内存遥测（与后端 effectiveNodeAvailRAMGB 口径保持 100% 一致） */
export function resolveNodeRamTelemetry(node?: {
  gpu_type?: string | null;
  source_type?: string | null;
  ram_total_gb?: number | null;
  ram_avail_gb?: number | null;
  ram_observed?: boolean | null;
} | null): NodeRamTelemetry {
  if (!node) return { totalGb: 0, availGb: 0, observed: false, isSpecEstimate: false };
  const total = Number(node.ram_total_gb || 0);
  const avail = Number(node.ram_avail_gb || 0);
  const observed = Boolean(node.ram_observed);
  const isSsh = (node.source_type || "").trim().toLowerCase() === "ssh";
  if (observed) {
    const safeAvail = Number.isFinite(avail) && avail > 0 ? round2(avail) : 0;
    const safeTotal = Number.isFinite(total) && total > 0 ? round2(total) : safeAvail;
    return { totalGb: safeTotal, availGb: safeAvail, observed: true, isSpecEstimate: false };
  }
  if (Number.isFinite(avail) && avail > 0) {
    const safeTotal = Number.isFinite(total) && total > 0 ? round2(total) : round2(avail);
    return { totalGb: safeTotal, availGb: round2(avail), observed: false, isSpecEstimate: !isSsh };
  }
  if (isSsh && Number.isFinite(total) && total > 0) {
    return { totalGb: round2(total), availGb: round2(total), observed: false, isSpecEstimate: false };
  }
  const specRam = lookupHardwareTierSpec(node.gpu_type)?.typicalRamGb ?? 0;
  if (!isSsh && specRam > 0) {
    const safeTotal = Number.isFinite(total) && total > 0 ? round2(total) : specRam;
    return { totalGb: safeTotal, availGb: specRam, observed: false, isSpecEstimate: true };
  }
  if (Number.isFinite(total) && total > 0) {
    return { totalGb: round2(total), availGb: round2(total), observed: false, isSpecEstimate: !isSsh };
  }
  return { totalGb: 0, availGb: 0, observed: false, isSpecEstimate: false };
}

// 账号卡片四档主力显卡预计续航微型速览（精选 4 档最具代表性的梯队）
export const ACCOUNT_RUNWAY_TIERS: readonly GpuTierSpec[] = [
  GPU_TIER_SPECS[0], // T4 (1.32)
  GPU_TIER_SPECS[1], // L4 (2.73)
  GPU_TIER_SPECS[2], // A100-40G (11.77)
  GPU_TIER_SPECS[3]  // G4-96G (12.35)
] as const;
