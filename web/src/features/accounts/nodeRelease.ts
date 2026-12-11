import type { components } from "@/shared/api/schema.generated";

type Node = components["schemas"]["PoolNodeOut"];

/** 抢卡回执或官方会话历史提供开卡时间，其他云卡只记录本站发现时间。 */
export function isGrabTimeExact(node: Node): boolean {
  return node.id.startsWith("node-race-") || node.id.startsWith("node-adopt-");
}

export function cloudNodeExpiryAt(node: Node): number | null {
  if (node.source_type !== "colab" || (node.status !== "running" && node.status !== "warm")) return null;
  const started = Date.parse(node.created_at);
  return Number.isFinite(started) ? started + 24 * 3_600_000 : null;
}

export function needsReleaseCheck(node: Node): boolean {
  return node.source_type === "colab" && node.status === "stopped" && !node.verified_stopped;
}

export function nodeStopCopy(node: Node): { action: string; description: string } {
  if (node.mode === "simulation") {
    return { action: "停止演练", description: `将「${node.name}」标记为已停止，更新本站的演练记录。` };
  }
  if (node.source_type !== "colab") {
    return { action: "停用节点", description: `在算力台停用「${node.name}」。主机电源和服务商计费仍由你管理。` };
  }
  return {
    action: needsReleaseCheck(node) ? "重试释放" : "释放显卡",
    description: `向谷歌云端提交「${node.name}」的释放请求并核对运行时状态。本站按运行时长和参考费率估算计算单元。`
  };
}
