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

export function cloudNodeExpiryAt(node: Node, nowMs: number): number | null {
  if (node.source_type !== "colab" || (node.status !== "running" && node.status !== "warm")) return null;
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
