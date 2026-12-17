// 算力节点来源判别与语义适配共享工具（区分自有直连主机与云端临时算力，覆盖标签、脱敏端点、磁盘余量与终端指令）

export interface NodeSourceLike {
  source_type?: string | null;
  ssh_host?: string | null;
  ssh_port?: number | null;
  ssh_user?: string | null;
  disk_total_gb?: number | null;
  disk_used_gb?: number | null;
  cu_per_hour?: number | null;
}

export interface DiskBudgetEvaluation {
  /** 是否触发超盘风险拦截提示 */
  exceeds: boolean;
  /** 风险级别：正常 / 提醒 / 告警 */
  tone: "ok" | "info" | "danger";
  /** 面向用户的中文简明说明 */
  message: string;
  /** 实际参考上限（GB），未上报时为 null */
  referenceLimitGb: number | null;
}

/** 常见云端单盘安全红线（GB） */
export const CLOUD_DISK_SAFE_LIMIT_GB = 195;

/** 按来源字符串判断是否为自有直连主机 */
export function isSshSourceType(sourceType?: string | null): boolean {
  return (sourceType || "").trim().toLowerCase() === "ssh";
}

/** 判断算力节点对象是否为自有直连主机 */
export function isSshNode(node?: NodeSourceLike | null): boolean {
  return isSshSourceType(node?.source_type);
}

export interface LockableNode {
  lock_holder?: string | null;
}

/** 节点是否已被智能体或自动化作业独占认领（lock_holder 非空） */
export function isExclusivelyLocked(node?: LockableNode | null): boolean {
  return Boolean(node?.lock_holder?.trim());
}

/** 部署向导默认自动预选：跳过独占锁节点，与后端自动选卡规则一致；没有可用卡时返回 undefined 保持未选中 */
export function pickDefaultDeployNode<T extends LockableNode>(nodes: readonly T[], usable: (node: T) => boolean): T | undefined {
  return nodes.find(node => !isExclusivelyLocked(node) && usable(node));
}

/** 下拉选项与列表前缀标识 */
export function nodeSourcePrefix(node?: NodeSourceLike | null): string {
  return isSshNode(node) ? "[自有主机]" : "[云端卡]";
}

/** 短胶囊文本 */
export function nodeSourceShortLabel(node?: NodeSourceLike | null): string {
  return isSshNode(node) ? "自有主机" : "云端算力";
}

/** 节点来源语义徽标样式（自有主机采用专属靛蓝，云端算力采用天蓝） */
export function nodeSourceBadgeClass(node?: NodeSourceLike | null): string {
  return isSshNode(node)
    ? "border-indigo-500/35 bg-indigo-500/12 text-indigo-700 dark:text-indigo-300"
    : "border-sky-500/30 bg-sky-500/10 text-sky-700 dark:text-sky-300";
}

/** 格式化自有主机连接端点（支持全局隐私打码开关保护） */
export function formatSshEndpoint(node?: NodeSourceLike | null, privacyMask = false): string {
  const host = (node?.ssh_host || "").trim();
  if (!host) return "";
  const port = Number.isFinite(node?.ssh_port) && Number(node?.ssh_port) > 0 ? Math.round(Number(node?.ssh_port)) : 22;
  const user = (node?.ssh_user || "").trim();
  if (privacyMask) {
    return user ? `***@***.***:${port}` : `***.***:${port}`;
  }
  return user ? `${user}@${host}:${port}` : `${host}:${port}`;
}

/** 计算节点当前可用磁盘余量（GB），未上报有效磁盘容量时返回 null */
export function getNodeDiskFreeGb(node?: NodeSourceLike | null): number | null {
  const total = Number(node?.disk_total_gb || 0);
  if (!Number.isFinite(total) || total <= 0) return null;
  const used = Math.max(0, Number(node?.disk_used_gb || 0));
  return Math.max(0, Math.round((total - used) * 10) / 10);
}

/** 评估模型预计磁盘占用相对当前节点的风险（自有主机不套用 195 GB 云盘红线） */
export function evaluateDiskBudget(
  estimatedDiskGb: number,
  node?: NodeSourceLike | null,
  cloudLimitGb = CLOUD_DISK_SAFE_LIMIT_GB
): DiskBudgetEvaluation {
  const need = Math.max(0, Number(estimatedDiskGb || 0));
  if (isSshNode(node)) {
    const freeGb = getNodeDiskFreeGb(node);
    if (freeGb !== null) {
      const safeFree = Math.max(0, Math.round((freeGb - 10) * 10) / 10);
      if (need > safeFree) {
        return {
          exceeds: true,
          tone: "danger",
          message: `预计占用磁盘 ${need} GB，已接近或超出该自有主机剩余空间（约 ${freeGb.toFixed(1)} GB），建议先清理磁盘或改选更低量化。`,
          referenceLimitGb: safeFree
        };
      }
      return {
        exceeds: false,
        tone: "ok",
        message: `自有主机磁盘剩余约 ${freeGb.toFixed(1)} GB，可充裕容纳该权重（不受 ${cloudLimitGb} GB 云盘红线限制）。`,
        referenceLimitGb: freeGb
      };
    }
    return {
      exceeds: false,
      tone: "info",
      message: `自有主机不受 ${cloudLimitGb} GB 云端单盘红线限制，请以本机实际可用磁盘为准。`,
      referenceLimitGb: null
    };
  }

  if (need > cloudLimitGb) {
    return {
      exceeds: true,
      tone: "danger",
      message: `预计磁盘占用 ${need} GB，已超过常见云端单盘 ${cloudLimitGb} GB 安全红线；建议改选低比特量化版本，或改部署至大容量自有主机。`,
      referenceLimitGb: cloudLimitGb
    };
  }
  return {
    exceeds: false,
    tone: "ok",
    message: `预计磁盘占用 ${need} GB，处于常见云端单盘 ${cloudLimitGb} GB 安全范围内。`,
    referenceLimitGb: cloudLimitGb
  };
}

/** 返回节点计费与托管说明 */
export function nodeBillingHint(node?: NodeSourceLike | null): string {
  if (isSshNode(node)) return "零计算单元 · 自有托管常驻";
  const rate = Number(node?.cu_per_hour || 0);
  if (Number.isFinite(rate) && rate > 0) {
    return `云端按时计费 · 约 ${rate.toFixed(2)} 计算单元/时`;
  }
  return "云端按时计费";
}

/** 按节点来源返回终端磁盘余量快查命令（自有主机不含云端专属 /content 目录） */
export function nodeDiskCheckCommand(sourceType?: string | null): string {
  return isSshSourceType(sourceType)
    ? "df -h / /tmp ~ 2>/dev/null || df -h /"
    : "df -h / /content /tmp 2>/dev/null || df -h /";
}
