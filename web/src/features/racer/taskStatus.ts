import type { components } from "@/shared/api/schema.generated";

type RaceResult = Pick<components["schemas"]["RacerTaskOut"], "status" | "winner_gpu_type" | "created_at" | "finished_at">;

type TaskState = Pick<RaceResult, "status" | "finished_at">;

export function isDrainingRacerTask(task?: TaskState): boolean {
  return task?.status === "cancelled" && !task.finished_at;
}

export function isActiveRacerTask(task?: TaskState): boolean {
  return isDrainingRacerTask(task) || task?.status === "running" || task?.status === "pending" || task?.status === "queued";
}

export function isWonTask(task: RaceResult): boolean {
  const status = (task.status || "").toLowerCase();
  if (isActiveRacerTask({ status, finished_at: task.finished_at }) || ["failed", "cancelled", "canceled", "stopped"].includes(status)) return false;
  return ["won", "succeeded", "completed"].includes(status) || Boolean(task.winner_gpu_type);
}

// 按服务器记录的任务受理与胜出时间计算，包含排队、轮间等待和退避，不叠加并发出口耗时。
export function racerWinDuration(task: RaceResult): string {
  if (!isWonTask(task) || !task.created_at || !task.finished_at) return "";
  const elapsed = Date.parse(task.finished_at) - Date.parse(task.created_at);
  if (!Number.isFinite(elapsed) || elapsed < 0) return "";
  if (elapsed < 1000) return "不到 1 秒";

  const seconds = Math.floor(elapsed / 1000);
  const minutes = Math.floor(seconds / 60);
  if (!minutes) return `${seconds} 秒`;
  const hours = Math.floor(minutes / 60);
  const prefix = hours ? `${hours} 小时 ` : "";
  return `${prefix}${minutes % 60} 分 ${seconds % 60} 秒`;
}
