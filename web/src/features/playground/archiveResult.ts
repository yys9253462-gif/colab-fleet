export interface PlaygroundArchiveResult {
  model: string;
  nodeId?: string;
  prompt: string;
  outputText: string;
  params: Record<string, unknown>;
}

// 同名模型可由不同节点响应，网关成功回执中的节点才代表这次实际路由。
export function archiveNodeId(response: Response): string | undefined {
  return response.headers.get("X-Nexus-Node-Id")?.trim() || undefined;
}
