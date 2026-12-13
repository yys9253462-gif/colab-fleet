import { shallowReactive, watch, type ComputedRef } from "vue";
import type { components } from "@/shared/api/schema.generated";
import { isActiveRacerTask } from "./taskStatus";

type Task = components["schemas"]["RacerTaskOut"];
type Entry = components["schemas"]["RacerLogEntry"];
type Reading = { count: number; seq: number };
type Meter = { current?: Reading; peak?: Reading };

function isCount(value: unknown): value is number {
  return typeof value === "number" && Number.isSafeInteger(value) && value >= 0;
}

// 任务列表、历史回放和实时推送的到达顺序不固定。两项计数分别比对序号，缺项不覆盖已知值。
export function useRacerConcurrency(tasks: ComputedRef<Task[]>) {
  const meters = shallowReactive(new Map<string, Meter>());

  function record(id: string, sequence: number | undefined, source: Partial<Entry> | Task) {
    if (!id || (!isCount(source.in_flight) && !isCount(source.peak_concurrency))) return;
    const seq = isCount(sequence) ? sequence : 0;
    const previous = meters.get(id);
    let { current, peak } = previous ?? {};
    if (isCount(source.in_flight) && (!current || seq > current.seq || (seq === 0 && current.seq === 0))) {
      current = { count: source.in_flight, seq };
    }
    if (isCount(source.peak_concurrency) && (!peak || seq >= peak.seq)) {
      peak = { count: Math.max(peak?.count ?? 0, source.peak_concurrency), seq };
    }
    if (current !== previous?.current || peak !== previous?.peak) meters.set(id, { current, peak });
  }

  function recordLog(entry: Partial<Entry>) {
    if (entry.task_id) record(entry.task_id, entry.seq, entry);
  }

  function recordTask(task: Task) {
    record(task.id, task.concurrency_seq, task);
    for (const entry of task.logs ?? []) {
      if (entry.task_id === task.id) recordLog(entry);
    }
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
