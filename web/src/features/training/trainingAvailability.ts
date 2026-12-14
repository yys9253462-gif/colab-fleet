interface TrainingNode {
  id: string;
  status: string;
  lock_holder?: string | null;
}
interface Deployment {
  node_id: string;
  status: string;
  model_name?: string | null;
}
interface TrainingJob {
  node_id: string;
  status: string;
}

const pending = new Set(["starting", "loading", "downloading", "compiling", "deploying", "reloading", "stopping"]);
const occupied = new Set(["preparing", "training", "saving"]);

// 列表是选择前的提示。提交时仍由服务端事务复核，避免把正在下载的模型视为可训练。
export function trainingAvailability(
  node: TrainingNode, deployments: Deployment[], jobs: TrainingJob[], target: RegExp
): { ready: boolean; reason: string } {
  const blocked = (reason: string) => ({ ready: false, reason });
  if (!["running", "warm"].includes(node.status)) return blocked("显卡不在线");
  if (node.lock_holder?.trim()) return blocked("已被独占");
  if (jobs.some(job => job.node_id === node.id && occupied.has(job.status))) return blocked("已有训练任务");
  const sameCard = deployments.filter(d => d.node_id === node.id);
  if (sameCard.some(d => pending.has(d.status))) return blocked("模型状态变更中");
  const ready = sameCard.filter(d => d.status === "running" || d.status === "deployed");
  if (ready.some(d => !target.test(d.model_name ?? ""))) return blocked("有其他在线模型");
  if (!ready.length) return blocked("");
  return { ready: true, reason: "" };
}
