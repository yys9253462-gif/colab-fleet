// High-risk stop writes require a valid, target-bound receipt and a fresh independent control-plane read.
// No failed/unknown response is authorization to display "stopped" or to mutate the cached node as stopped.
export class UnconfirmedStopError extends Error {
  constructor(message: string) {
    super(message);
    this.name = "UnconfirmedStopError";
  }
}
type Request = (path: string, options?: { method?: string; body?: unknown; timeoutMs?: number }) => Promise<unknown>;
type NodeTarget = { id: string; mode: string; source_type: string };
type StopNodeReceipt = { ok: true; node_id: string; status: "stopped"; verified_stopped: true; settled_cu: number; cascaded_deployments: number; message?: string };
type StopDeploymentReceipt = { ok: true; deployment_id: string; current_status: "stopped" | "failed"; already_stopped: boolean; message?: string };
const record = (v: unknown): Record<string, unknown> | undefined =>
  v && typeof v === "object" && !Array.isArray(v) ? v as Record<string, unknown> : undefined;
const nonnegative = (v: unknown): v is number => typeof v === "number" && Number.isFinite(v) && v >= 0;

async function readConfirmation(request: Request, url: string): Promise<Record<string, unknown>> {
  try {
    const out = record(await request(url, { timeoutMs: 20_000 }));
    if (out) return out;
  } catch (err) {
    if (err instanceof Error && err.name === "AbortError") throw err;
  }
  throw new UnconfirmedStopError("已收到操作回执，但最新状态未确认，请刷新列表并核对云端状态，勿假定停费。");
}

export async function stopAndVerifyNode(request: Request, node: NodeTarget, payload: unknown): Promise<StopNodeReceipt> {
  const out = record(await request(`/api/pool/nodes/${encodeURIComponent(node.id)}/stop`, { method: "POST", body: payload }));
  if (!out || out.ok !== true || out.node_id !== node.id || out.status !== "stopped" ||
      out.verified_stopped !== true || !nonnegative(out.settled_cu) ||
      !nonnegative(out.cascaded_deployments) || !Number.isInteger(out.cascaded_deployments) ||
      (out.message !== undefined && typeof out.message !== "string")) {
    throw new UnconfirmedStopError("未取得该显卡已释放的有效回执，请核对最新显卡状态与云端账单；本次不能确认停费。");
  }
  const latest = await readConfirmation(request, "/api/pool/nodes");
  if (!Array.isArray(latest.items)) {
    throw new UnconfirmedStopError("显卡状态复核数据不完整，请刷新列表并核对云端状态。");
  }
  const matching = latest.items.map(record).filter(item => item?.id === node.id);
  const fresh = matching[0];
  // 仿真 Colab 停机后服务端会自动清除已确认记录；真实云端缺失记录不能作为停费证明。
  if (!(matching.length === 1 && fresh?.mode === node.mode && fresh?.source_type === node.source_type &&
      fresh.status === "stopped" && fresh.verified_stopped === true) &&
      !(matching.length === 0 && node.mode === "simulation" && node.source_type === "colab")) {
    throw new UnconfirmedStopError("停机回执与最新显卡列表不一致，请核对显卡是否仍在线；本次不能确认停费。");
  }
  return out as StopNodeReceipt;
}

export async function stopAndVerifyDeployment(request: Request, id: string): Promise<StopDeploymentReceipt> {
  const base = `/api/recipes/deployments/${encodeURIComponent(id)}`;
  const out = record(await request(base + "/stop", { method: "POST" }));
  if (!out || out.ok !== true || out.deployment_id !== id ||
      (out.current_status !== "stopped" && out.current_status !== "failed") ||
      typeof out.already_stopped !== "boolean" || (out.message !== undefined && typeof out.message !== "string")) {
    throw new UnconfirmedStopError("未取得该模型的有效下线回执，请刷新列表并核对实际运行状态。");
  }
  const latest = await readConfirmation(request, base + "/live-status");
  if (latest.deployment_id !== id || latest.stage !== out.current_status ||
      latest.ready !== false || latest.process_alive !== false) {
    throw new UnconfirmedStopError("下线回执与最新模型状态不一致，请核对实际运行状态。");
  }
  return out as StopDeploymentReceipt;
}
