// 全站唯一权威显卡费率与显存规格表（与后端 colab.OfficialGPUSpecs 实际计费费率保持 100% 同源）

export interface GpuTierSpec {
  /** 标准显卡档位标识 */
  tier: string;
  /** 简短展示名称 */
  shortName: string;
  /** 中文定位标签 */
  label: string;
  /** 物理总显存（GB） */
  vramGb: number;
  /** 扣除系统/框架开销后的安全可用显存（GB） */
  safeVramGb: number;
  /** 参考每小时算力单元消耗（计算单元/时） */
  cuPerHour: number;
  /** 典型推荐场景 */
  scene: string;
}

export const GPU_TIER_SPECS: readonly GpuTierSpec[] = [
  {
    tier: "T4-16GB",
    shortName: "T4",
    label: "T4 入门卡",
    vramGb: 16,
    safeVramGb: 14.5,
    cuPerHour: 1.96,
    scene: "7B~9B 量化 / 拟真语音 / 轻量绘图"
  },
  {
    tier: "L4-24GB",
    shortName: "L4",
    label: "L4 性价比主力",
    vramGb: 24,
    safeVramGb: 22.0,
    cuPerHour: 4.82,
    scene: "14B~27B 量化 / 旗舰生图 / 轻视频"
  },
  {
    tier: "A100-40GB",
    shortName: "A100-40G",
    label: "A100 专业 40G",
    vramGb: 40,
    safeVramGb: 36.8,
    cuPerHour: 13.08,
    scene: "32B 满血推理 / 高速对话与视频"
  },
  {
    tier: "G4-Blackwell-96GB",
    shortName: "G4-96G",
    label: "G4 Blackwell 96G",
    vramGb: 96,
    safeVramGb: 88.3,
    cuPerHour: 12.35,
    scene: "96G 巨显存高性价比 / 70B+ 与旗舰视频"
  },
  {
    tier: "A100-80GB",
    shortName: "A100-80G",
    label: "A100 大显存 80G",
    vramGb: 80,
    safeVramGb: 73.6,
    cuPerHour: 13.08,
    scene: "70B 量化 / 长上下文满血对话"
  },
  {
    tier: "H100-80GB",
    shortName: "H100",
    label: "H100 算力旗舰",
    vramGb: 80,
    safeVramGb: 73.6,
    cuPerHour: 22.0,
    scene: "FP8 极速吞吐 / 高并发旗舰推理"
  }
] as const;

// 账号卡片四档主力显卡预计续航微型速览（精选 4 档最具代表性的梯队）
export const ACCOUNT_RUNWAY_TIERS: readonly GpuTierSpec[] = [
  GPU_TIER_SPECS[0], // T4 (1.96)
  GPU_TIER_SPECS[1], // L4 (4.82)
  GPU_TIER_SPECS[2], // A100-40G (13.08)
  GPU_TIER_SPECS[3]  // G4-96G (12.35)
] as const;
