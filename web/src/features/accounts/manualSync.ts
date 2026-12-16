import { reactive } from "vue";

// 同一账号在卡片、详情、抢卡及历史记录中共享倒计时。按截止时间计算，后台标签页恢复后也能赶上。
const deadlines = new Map<string, number>();
const remaining = reactive(new Map<string, number>());
let timer: ReturnType<typeof setTimeout> | undefined;

export function syncWaitSeconds(id: string) {
  return remaining.get(id) ?? 0;
}

export function setSyncDeadline(id: string, until: number) {
  if (!Number.isFinite(until) || until <= Date.now()) return;
  deadlines.set(id, until);
  remaining.set(id, Math.ceil((until - Date.now()) / 1000));
  timer ??= setTimeout(tick, 1000);
}

function tick() {
  const now = Date.now();
  for (const [id, until] of deadlines) {
    if (until <= now) {
      deadlines.delete(id);
      remaining.delete(id);
    } else {
      remaining.set(id, Math.ceil((until - now) / 1000));
    }
  }
  timer = deadlines.size ? setTimeout(tick, 1000) : undefined;
}
