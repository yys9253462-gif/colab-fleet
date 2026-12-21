import { computed, onBeforeUnmount, onMounted, ref, watch } from "vue";
import type { components } from "@/shared/api/schema.generated";
import { cloudNodeExpiryAt } from "./nodeRelease";
import { poolAccountPoints, resolveServerNowMs } from "./poolAccountPoints";

type Account = components["schemas"]["AccountOut"];
type Node = components["schemas"]["PoolNodeOut"];

const NORMAL_TICK_MS = 30_000;
const FINAL_MINUTE_TICK_MS = 1_000;
const FINAL_MINUTE_WINDOW_MS = 90_000;

/** 根据在线云卡距自动销卡的最小剩余时间计算下一次刷新间隔（进入最后 1 分钟自动切 1 秒步进消除停顿） */
export function resolveNextTickDelayMs(nodes: readonly Node[], currentNowMs: number): number {
  let minLeftMs = Number.POSITIVE_INFINITY;
  for (const node of nodes) {
    const expiresAt = cloudNodeExpiryAt(node, currentNowMs);
    if (expiresAt === null) continue;
    const leftMs = expiresAt - currentNowMs;
    if (leftMs > 0 && leftMs < minLeftMs) {
      minLeftMs = leftMs;
    }
  }
  if (!Number.isFinite(minLeftMs)) return NORMAL_TICK_MS;
  if (minLeftMs <= FINAL_MINUTE_WINDOW_MS) return FINAL_MINUTE_TICK_MS;
  return Math.min(NORMAL_TICK_MS, Math.max(FINAL_MINUTE_TICK_MS, minLeftMs - FINAL_MINUTE_WINDOW_MS));
}

// 每页共用一个经服务端时间锚点校准的时钟，余额估算基于完整显卡池，不受模型数量、分页或筛选影响。
export function useNodeAccountPoints(accounts: () => Account[], nodes: () => Node[], mode: () => string | undefined) {
  const localNowMs = ref(Date.now());
  const serverAnchor = ref<{ serverMs: number; capturedLocalMs: number } | null>(null);
  let timer: number | undefined;
  let mounted = false;

  watch(
    () => resolveServerNowMs(nodes()),
    (nextServerMs) => {
      if (nextServerMs !== null) {
        const captured = Date.now();
        serverAnchor.value = { serverMs: nextServerMs, capturedLocalMs: captured };
        localNowMs.value = captured;
      } else {
        serverAnchor.value = null;
      }
    },
    { immediate: true }
  );

  const elapsedSinceAnchorMs = computed(() =>
    serverAnchor.value ? Math.max(0, localNowMs.value - serverAnchor.value.capturedLocalMs) : 0
  );

  const nowMs = computed(() =>
    serverAnchor.value ? serverAnchor.value.serverMs + elapsedSinceAnchorMs.value : localNowMs.value
  );

  function scheduleNextTick(): void {
    if (!mounted || typeof window === "undefined") return;
    window.clearTimeout(timer);
    const delay = resolveNextTickDelayMs(nodes(), nowMs.value);
    timer = window.setTimeout(() => {
      localNowMs.value = Date.now();
      scheduleNextTick();
    }, delay);
  }

  onMounted(() => {
    mounted = true;
    localNowMs.value = Date.now();
    scheduleNextTick();
  });
  onBeforeUnmount(() => {
    mounted = false;
    if (typeof window !== "undefined") window.clearTimeout(timer);
  });

  const points = computed(() =>
    poolAccountPoints(accounts(), nodes(), mode() ?? "", nowMs.value, elapsedSinceAnchorMs.value)
  );
  function nodePoints(node?: Node) {
    return node?.account_id && node.mode === mode() ? points.value.get(node.account_id) : undefined;
  }
  return { nowMs, nodePoints };
}
