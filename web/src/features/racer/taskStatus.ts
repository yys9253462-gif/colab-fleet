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

const STOP_RECHECK_UNCONFIRMED_RE = /仍有\s*\d+\s*个账号.*未能确认|回执自动核对未能确认/;
const STOP_RECHECK_CLEARED_RE = /已自动核对全部待核对回执，没有新增计费/;
const CLEAN_PROXY_RECHECK_RE = /连续三次核对未见新增|后台再复查一轮后自动恢复/;

const waitLabels = ["等待账号权限更新", "等待人工处理未定位实例", "等待核对", "等待可用账号", "等待可用代理", "等待数据库恢复", "等待重试入池"];

// 只留每个任务最后的轮次状态、每个账号最后的隔离状态和续跑标记。
// 不同实例或重启后序号会重置，不能拿上一次启动的序号覆盖新事件。
export function recordRacerProgress(states: Map<string, TaskLog>, entry: TaskLog): void {
  function keep(key: string) {
    const prev = states.get(key);
    if (prev) {
      if (entry.event_source === prev.event_source && entry.seq && prev.seq) {
        if (entry.seq <= prev.seq) return;
      } else {
        const nextMs = entryTimeMs(entry);
        const prevMs = entryTimeMs(prev);
        if (!Number.isFinite(nextMs) && Number.isFinite(prevMs)) return;
        if (Number.isFinite(nextMs) && Number.isFinite(prevMs) && nextMs < prevMs) return;
      }
    }
    states.set(key, entry);
  }
  switch (entry.type) {
    case "task_resumed":
      keep("resume");
      keep("round");
      break;
    case "round_waiting":
      // 携带 account_id 的 round_waiting 仅表示单账号级预检/复核进度，不代表整任务停等，不得覆盖整任务级 round 状态槽
      if (!entry.account_id) keep("round");
      break;
    case "task_suspended":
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

function entryTimeMs(entry: TaskLog): number {
  const raw = entry.last_timestamp || entry.timestamp || "";
  const ms = Date.parse(raw);
  return Number.isFinite(ms) ? ms : Number.NaN;
}

function isEventLater(candidate: TaskLog, target: TaskLog, candidateIndex: number, targetIndex: number): boolean {
  if (candidate.event_source && target.event_source && candidate.event_source === target.event_source &&
      candidate.seq && target.seq) {
    return candidate.seq > target.seq;
  }
  if (!candidate.event_source && !target.event_source && candidate.seq && target.seq) {
    return candidate.seq > target.seq;
  }
  const candMs = entryTimeMs(candidate);
  const targetMs = entryTimeMs(target);
  if (Number.isFinite(candMs) && Number.isFinite(targetMs) && candMs !== targetMs) {
    return candMs > targetMs;
  }
  return candidateIndex > targetIndex;
}

/** 按事件顺序及账号编号逐条核销未确认释放记录：仅同账号且存在更晚恢复记录时才算核清，无账号归属的停机超时告警永不核销。 */
export function unresolvedReleaseUnconfirmed(
  task: Pick<components["schemas"]["RacerTaskOut"], "id" | "logs">,
  live?: Map<string, TaskLog>
): TaskLog[] {
  const combined: TaskLog[] = [];
  for (const entry of task.logs ?? []) {
    if (!entry.task_id || entry.task_id === task.id) combined.push(entry);
  }
  for (const event of live?.values() ?? []) {
    if (!event.task_id || event.task_id === task.id) combined.push(event);
  }
  const resumed: Array<{ entry: TaskLog; index: number }> = [];
  const clearedAll: Array<{ entry: TaskLog; index: number }> = [];
  combined.forEach((entry, index) => {
    if (entry.type === "account_resumed" && entry.account_id) {
      resumed.push({ entry, index });
    }
    if (entry.type === "task_cancelled" && STOP_RECHECK_CLEARED_RE.test(entry.message || "")) {
      clearedAll.push({ entry, index });
    }
  });
  const pending = combined.filter((entry, index) => {
    if (entry.type !== "release_unconfirmed") return false;
    if (clearedAll.some(({ entry: c, index: cIdx }) => isEventLater(c, entry, cIdx, index))) {
      return false;
    }
    if (!entry.account_id) return true;
    return !resumed.some(
      ({ entry: r, index: rIdx }) => r.account_id === entry.account_id && isEventLater(r, entry, rIdx, index)
    );
  });
  if (pending.length > 0) return pending;
  // 停机收尾自动复查若未确认但未单独补发 release_unconfirmed，需按终态总结日志兜底触发待核对告警
  const stopUnconfirmed = combined.filter(
    (entry, index) =>
      (entry.type === "task_cancelled" || entry.type === "task_failed") &&
      STOP_RECHECK_UNCONFIRMED_RE.test(entry.message || "") &&
      !clearedAll.some(({ entry: c, index: cIdx }) => isEventLater(c, entry, cIdx, index))
  );
  return stopUnconfirmed;
}

export function racerProgress(task: ProgressTask, live?: Map<string, TaskLog>) {
  const hasUnconfirmedRelease = unresolvedReleaseUnconfirmed(task, live).length > 0;
  const state = {
    label: "",
    reason: "",
    isolated: [] as string[],
    rechecking: [] as string[],
    resumed: false,
    hasUnconfirmedRelease
  };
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
    if (event.type === "account_isolated" && event.message) {
      if (CLEAN_PROXY_RECHECK_RE.test(event.message)) {
        state.rechecking.push(event.message);
      } else {
        state.isolated.push(event.message);
      }
    }
  }
  return state;
}
