export type StopIntent = "normal" | "confirmed-force";
export type StopConflict = "training" | "locked";

export function stopPayload(intent: StopIntent) {
  const force = intent === "confirmed-force";
  return {
    enforce_double_check: true,
    force,
    reason: force ? "用户确认中断任务并强制停机结算" : "用户主动一键停机结算"
  };
}

// 只为服务器明确允许强制释放的两类冲突提供二次确认。未知冲突保持拦截。
export function stopConflict(status: number, detail: string): StopConflict | null {
  if (status !== 409) return null;
  if (detail.includes("正在执行模型训练任务")) return "training";
  if (detail.includes("独占锁定")) return "locked";
  return null;
}
