import type { components } from "@/shared/api/schema.generated";
import { formatNodeLabel } from "@/shared/utils/format";
import { isDiscoveredCloud, parseNodeCreatedAt, parseNodeTimestamp, savedNodeSnapshot } from "./remoteNode";

export { parseNodeCreatedAt };

type Node = components["schemas"]["PoolNodeOut"];

const CLOCK_TOLERANCE_MS = 60_000;

/** 官方确认的开卡时间优先；旧节点按原开卡回执或本站纳管时间展示。 */
export function nodeStartInfo(node: Node, nowMs: number) {
  // 旧版无时区建档时间按协调世界时补齐解析，与后端保持一致。
  const recorded = parseNodeCreatedAt(node.created_at);
  const official = node.source_type === "colab" ? parseNodeTimestamp(node.runtime_started_at) : null;
  if (official !== null && official <= nowMs + CLOCK_TOLERANCE_MS &&
      (recorded === null || official <= recorded + CLOCK_TOLERANCE_MS)) {
    return { at: official, exact: true };
  }
  const exact = recorded !== null && (node.id.startsWith("node-race-") || node.id.startsWith("node-adopt-"));
  return { at: recorded, exact };
}

// 运行时估计和原面板快照仅用于展示，余额计算继续使用本站及官方记录。
export function displayNodeStart(node: Node, nowMs: number) {
  const start = nodeStartInfo(node, nowMs);
  if (start.exact) return { at: start.at, source: "confirmed" as const };
  if (isDiscoveredCloud(node) && node.mode === "live") {
    const estimated = parseNodeTimestamp(node.runtime_estimated_at);
    if (estimated != null && estimated > 0 && estimated <= nowMs + CLOCK_TOLERANCE_MS &&
        (start.at == null || estimated <= start.at + CLOCK_TOLERANCE_MS)) {
      return { at: estimated, source: "estimate" as const };
    }
    const saved = savedNodeSnapshot(node, nowMs)?.startedAt;
    if (saved != null) return { at: saved, source: "snapshot" as const };
  }
  return { at: start.at, source: "recorded" as const };
}

/** 识别当前实际免费（0 计算单元）的标准 T4：保留来源标记，但一旦官方校准为正费率（cu_per_hour > 0）或费率未知，绝不视为免费 0CU T4 */
export function isFreeZeroCuT4Node(node?: Pick<Node, "source_type" | "gpu_type" | "cu_per_hour" | "zero_cu_t4"> | null): boolean {
  if (!node) return false;
  if (node.source_type && node.source_type !== "colab") return false;
  const rate = node.cu_per_hour;
  if (typeof rate !== "number" || !Number.isFinite(rate) || rate > 0) return false;
  if (node.zero_cu_t4 === true) return rate <= 0;
  return rate === 0 && /\bT4\b|^T4[-_/]/i.test((node.gpu_type || "").trim());
}

/** 识别免费 CPU / 非 GPU 零费率会话（不消耗计算单元，绝不可一票否决同账号计费显卡续航） */
export function isZeroCuNonGpuNode(node?: Pick<Node, "source_type" | "gpu_type" | "cu_per_hour"> | null): boolean {
  if (!node || node.cu_per_hour !== 0) return false;
  if (node.source_type && node.source_type !== "colab") return false;
  const g = (node.gpu_type || "").trim().toUpperCase();
  return g === "" || g === "CPU" || g === "NONE" || g === "VARIANT_CPU" || /^CPU\b/.test(g) || /^NONE\b/.test(g);
}

export function cloudNodeExpiryAt(node: Node, nowMs: number): number | null {
  if (node.source_type !== "colab" || (node.status !== "running" && node.status !== "warm")) return null;
  // 免费零计算单元 T4 以及原 0CU T4 校准转计费会话，回收窗口均由云端动态决定，绝不擅自承诺付费显卡 24 小时寿命保障。
  if (isFreeZeroCuT4Node(node) || node.zero_cu_t4 === true) return null;
  const { at, source } = displayNodeStart(node, nowMs);
  return source === "recorded" || at === null ? null : at + 24 * 3_600_000;
}

export function needsReleaseCheck(node: Node): boolean {
  return node.source_type === "colab" && node.status === "stopped" && !node.verified_stopped;
}

export function nodeStopCopy(node: Node, privacyMask = false): { action: string; description: string } {
  const label = formatNodeLabel(node, privacyMask);
  if (node.mode === "simulation") {
    return { action: "停止演练", description: `将「${label}」标记为已停止，更新本站的演练记录。` };
  }
  if (node.source_type !== "colab") {
    return { action: "停用节点", description: `在算力台停用「${label}」。主机电源和服务商计费仍由你管理。` };
  }
  return {
    action: needsReleaseCheck(node) ? "重试释放" : "释放显卡",
    description: `向谷歌云端提交「${label}」的释放请求并核对运行时状态。本站按运行时长和参考费率估算计算单元。`
  };
}
