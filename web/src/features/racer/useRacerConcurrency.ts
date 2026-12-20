import { shallowReactive, watch, type ComputedRef } from "vue";
import type { components } from "@/shared/api/schema.generated";
import { isActiveRacerTask } from "./taskStatus";

type Task = components["schemas"]["RacerTaskOut"] & {
  concurrency_event_source?: string;
  concurrency_timestamp?: string;
};
type Entry = components["schemas"]["RacerLogEntry"];
type Reading = { count: number; seq: number; eventSource: string; timeMs: number | null; supersedesSource?: string };
type Meter = { current?: Reading; peak?: Reading };

const SNAPSHOT_SOURCE = "__snapshot__";

function isCount(value: unknown): value is number {
  return typeof value === "number" && Number.isSafeInteger(value) && value >= 0;
}

function parseTimestampMs(raw: string | undefined): number | null {
  if (!raw) return null;
  const ms = Date.parse(raw);
  return Number.isFinite(ms) ? ms : null;
}

function entryTimeMs(entry: Partial<Entry>): number | null {
  return parseTimestampMs(entry.last_timestamp || entry.timestamp);
}

function shouldReplaceCurrent(previous: Reading | undefined, next: Reading): boolean {
  if (!previous) return true;
  if (next.eventSource === previous.eventSource) {
    if (next.seq > 0 && previous.seq > 0) return next.seq > previous.seq;
    if (next.seq > 0 && previous.seq === 0) {
      return next.timeMs === null || previous.timeMs === null || next.timeMs >= previous.timeMs;
    }
    if (next.seq === 0 && previous.seq === 0) {
      return next.timeMs === null || previous.timeMs === null || next.timeMs >= previous.timeMs;
    }
    return next.timeMs !== null && previous.timeMs !== null && next.timeMs > previous.timeMs;
  }
  // 跨服务重启纪元：新旧进程初始序号随机独立，不能直接比对裸序号，改按时间戳与跨纪元快照标记裁决最新在途并发。
  if (next.eventSource === SNAPSHOT_SOURCE) {
    if (next.supersedesSource && previous.eventSource === next.supersedesSource) return true;
    if (next.timeMs !== null && previous.timeMs !== null) {
      return next.timeMs > previous.timeMs;
    }
    return next.timeMs !== null && previous.timeMs === null;
  }
  if (previous.eventSource === SNAPSHOT_SOURCE) {
    if (previous.supersedesSource && next.eventSource === previous.supersedesSource) {
      return next.timeMs !== null && previous.timeMs !== null && next.timeMs > previous.timeMs;
    }
    if (next.timeMs !== null && previous.timeMs !== null) {
      return next.timeMs >= previous.timeMs;
    }
    return true;
  }
  if (next.timeMs !== null && previous.timeMs !== null) {
    if (next.timeMs !== previous.timeMs) return next.timeMs > previous.timeMs;
    if (next.eventSource && !previous.eventSource) return true;
    if (!next.eventSource && previous.eventSource) return false;
    return false;
  }
  if (next.timeMs !== null && previous.timeMs === null) return true;
  if (next.timeMs === null && previous.timeMs !== null) return false;
  return next.seq > previous.seq || (next.seq === 0 && previous.seq === 0);
}

// 任务列表、历史回放和实时推送的到达顺序不固定。同来源按序号递增、跨重启来源按时间戳裁决，峰值取全周期最大值。
export function useRacerConcurrency(tasks: ComputedRef<Task[]>) {
  const meters = shallowReactive(new Map<string, Meter>());

  function record(
    id: string,
    sequence: number | undefined,
    source: Partial<Entry> | Task,
    eventSource = "",
    timeMs: number | null = null,
    supersedesSource?: string
  ) {
    if (!id || (!isCount(source.in_flight) && !isCount(source.peak_concurrency))) return;
    const seq = isCount(sequence) ? sequence : 0;
    const previous = meters.get(id);
    let { current, peak } = previous ?? {};
    if (isCount(source.in_flight)) {
      const candidate: Reading = { count: source.in_flight, seq, eventSource, timeMs, supersedesSource };
      if (shouldReplaceCurrent(current, candidate)) {
        current = candidate;
      }
    }
    // 同一来源的峰值已包含此前的并发记录。迟到的旧序号不能改写更新的快照。
    // 重启后来源变化，仍需从旧进程的回放中取全周期最高值。
    const sameSource = peak?.eventSource === eventSource;
    if (isCount(source.peak_concurrency) && !(peak && sameSource && seq > 0 && seq < peak.seq)) {
      if (!peak || source.peak_concurrency > peak.count || (sameSource && seq > peak.seq)) {
        peak = { count: Math.max(peak?.count ?? 0, source.peak_concurrency), seq, eventSource, timeMs };
      }
    }
    if (current !== previous?.current || peak !== previous?.peak) meters.set(id, { current, peak });
  }

  function recordLog(entry: Partial<Entry>) {
    if (entry.task_id) {
      record(entry.task_id, entry.seq, entry, entry.event_source || "", entryTimeMs(entry));
    }
  }

  function recordTask(task: Task) {
    const taskLogs = (task.logs ?? []).filter(entry => entry.task_id === task.id);
    const seq = isCount(task.concurrency_seq) ? task.concurrency_seq : 0;
    // 先记录可读历史日志，再结合顶层实时并发快照：concurrency 事件不落入 task.logs，
    // 当服务端重启换新纪元（新 seq 小于等于旧日志最大 seq）时，严禁把新快照错归旧事件来源导致在途并发回退。
    for (const entry of taskLogs) {
      recordLog(entry);
    }
    let snapSource = task.concurrency_event_source || "";
    let snapTimeMs: number | null = parseTimestampMs(task.concurrency_timestamp);
    let supersedesSource: string | undefined;
    if (!snapSource && seq > 0) {
      const exact = taskLogs.find(entry => entry.seq === seq);
      if (exact) {
        snapSource = exact.event_source || "";
        snapTimeMs = entryTimeMs(exact);
      }
    }
    if (!snapSource && taskLogs.length > 0) {
      let newest: Entry | undefined;
      let newestTime = -Infinity;
      for (const entry of taskLogs) {
        const ms = entryTimeMs(entry);
        if (ms !== null && ms >= newestTime) {
          newest = entry;
          newestTime = ms;
        }
      }
      if (newest) {
        const newestSource = newest.event_source || "";
        let maxSeqInNewestSource = 0;
        for (const entry of taskLogs) {
          if ((entry.event_source || "") === newestSource && isCount(entry.seq) && entry.seq > maxSeqInNewestSource) {
            maxSeqInNewestSource = entry.seq;
          }
        }
        if (seq > 0 && maxSeqInNewestSource > 0 && seq <= maxSeqInNewestSource) {
          // 顶层快照序号小于等于历史日志中最新来源的最大序号，必为重启后新纪元的纯内存 concurrency 快照
          snapSource = SNAPSHOT_SOURCE;
          snapTimeMs = snapTimeMs ?? newestTime;
          supersedesSource = newestSource;
        } else {
          snapSource = newestSource;
          snapTimeMs = snapTimeMs ?? newestTime;
        }
      }
    }
    if (snapTimeMs === null) {
      snapTimeMs = parseTimestampMs(task.finished_at || task.created_at);
    }
    record(task.id, task.concurrency_seq, task, snapSource, snapTimeMs, supersedesSource);
  }

  watch(tasks, rows => {
    const ids = new Set(rows.map(task => task.id));
    for (const id of meters.keys()) if (!ids.has(id)) meters.delete(id);
    for (const task of rows) recordTask(task);
  }, { immediate: true });

  function counts(task: Task) {
    const meter = meters.get(task.id);
    return {
      current: isActiveRacerTask(task) ? meter?.current?.count : undefined,
      peak: meter?.peak?.count
    };
  }
  return { counts, recordLog, recordTask };
}
