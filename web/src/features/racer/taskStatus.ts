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

type TaskLog = Partial<components["schemas"]["RacerLogEntry"]>;
type ProgressTask = Pick<components["schemas"]["RacerTaskOut"],
  "id" | "status" | "finished_at" | "logs" | "max_attempts" | "zero_cu_t4">;

const waitLabels = ["等待人工处理未定位实例", "等待核对", "等待可用账号", "等待可用代理", "等待数据库恢复", "等待重试入池"];

// 只留每个任务最后的轮次状态、每个账号最后的隔离状态和续跑标记。
// 不同实例或重启后序号会重置，不能拿上一次启动的序号覆盖新事件。
export function recordRacerProgress(states: Map<string, TaskLog>, entry: TaskLog): void {
  function keep(key: string) {
    const prev = states.get(key);
    if (prev) {
      if (entry.event_source === prev.event_source && entry.seq && prev.seq) {
        if (entry.seq <= prev.seq) return;
      } else if (Date.parse(entry.timestamp ?? "") < Date.parse(prev.timestamp ?? "")) return;
    }
    states.set(key, entry);
  }
  switch (entry.type) {
    case "task_resumed":
      keep("resume");
      keep("round");
      break;
    case "task_suspended":
    case "round_waiting":
    case "probe":
    case "winner_pending":
      keep("round");
      break;
    case "account_isolated":
    case "account_resumed":
      if (entry.account_id) keep(`account:${entry.account_id}`);
      break;
  }
}

export function racerProgress(task: ProgressTask, live?: Map<string, TaskLog>) {
  const state = { label: "", reason: "", isolated: [] as string[], resumed: false, reviewing: false };
  if (task.zero_cu_t4 || task.max_attempts !== 0 || !isActiveRacerTask(task) || isDrainingRacerTask(task)) {
    return state;
  }
  const latest = new Map<string, TaskLog>();
  for (const entry of task.logs ?? []) {
    if (entry.task_id === task.id) recordRacerProgress(latest, entry);
  }
  for (const event of live?.values() ?? []) recordRacerProgress(latest, event);
  const round = latest.get("round");
  if (round?.type === "task_suspended" || round?.type === "round_waiting") {
    state.reason = round.message || "";
    state.label = round.type === "task_suspended" ? "挂起中" :
      waitLabels.find(label => state.reason.includes(label)) ?? "等待恢复";
  }
  state.resumed = latest.has("resume");
  for (const event of latest.values()) {
    if (event.type === "account_isolated" || event.type === "account_resumed") state.reviewing = true;
    if (event.type === "account_isolated" && event.message) state.isolated.push(event.message);
  }
  return state;
}
