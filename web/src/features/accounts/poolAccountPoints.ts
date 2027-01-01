import type { components } from "@/shared/api/schema.generated";
import { isFreeZeroCuT4Node, isZeroCuNonGpuNode, needsReleaseCheck, nodeStartInfo } from "./nodeRelease";

type Account = components["schemas"]["AccountOut"];
type Node = components["schemas"]["PoolNodeOut"];

export interface AccountPoints {
  alias: string;
  remaining: number | null;
  estimated: number | null;
  observedAt?: string;
  remainingNote: string;
  estimateNote: string;
  estimateDetail?: string;
  rate: number | null;
  runwayHours: number | null;
  /** 是否存在尚未手工确认到期日的有效批次 */
  hasUnconfirmedExpiry?: boolean;
  /** 同账号下尚未确认云端停机释放的云卡数量 */
  unverifiedStoppedCount?: number;
}

const INFLIGHT_WINDOW_CAP_MS = 2 * 3_600_000;

function validAmount(value: number | undefined | null): value is number {
  return typeof value === "number" && Number.isFinite(value) && value >= 0;
}

/** 从节点列表提取后端统一下发的最新服务端 UTC 时间戳（消除浏览器本地时钟漂移） */
export function resolveServerNowMs(nodes: readonly Node[]): number | null {
  let latest: number | null = null;
  for (const node of nodes) {
    const raw = node.server_now?.trim();
    if (!raw) continue;
    const ms = Date.parse(raw);
    if (Number.isFinite(ms) && (latest === null || ms > latest)) {
      latest = ms;
    }
  }
  return latest;
}

/** 结合已确认批次到期时间轴，基于预计可用计算点与当前燃速推算算术自洽的续航小时数 */
function computeBatchAwareRunwayHours(
  account: Account,
  estimatedCu: number,
  rate: number,
  nowMs: number
): { hours: number; truncatedByBatchExpiry: boolean } {
  if (!Number.isFinite(estimatedCu) || estimatedCu <= 0 || !Number.isFinite(rate) || rate <= 0) {
    return { hours: 0, truncatedByBatchExpiry: false };
  }
  const linearHours = estimatedCu / rate;
  const confirmedBatches = (account.batches ?? [])
    .filter((b) => b.expiry_confirmed !== false && validAmount(b.remaining_cu) && b.remaining_cu > 0)
    .map((b) => ({
      remaining: b.remaining_cu,
      expiresAt: Date.parse(b.expires_at)
    }))
    .filter((b) => Number.isFinite(b.expiresAt) && b.expiresAt > nowMs)
    .sort((a, b) => a.expiresAt - b.expiresAt);

  if (confirmedBatches.length === 0) {
    return { hours: linearHours, truncatedByBatchExpiry: false };
  }

  // 先按先到期优先将账面扣减到与当前 estimatedCu 对齐
  const totalConfirmed = confirmedBatches.reduce((sum, b) => sum + b.remaining, 0);
  let preDeduct = Math.max(0, totalConfirmed - estimatedCu);
  const pools = confirmedBatches.map((b) => {
    const cut = Math.min(b.remaining, preDeduct);
    preDeduct -= cut;
    return { remaining: b.remaining - cut, expiresAt: b.expiresAt };
  });
  // 若存在未确认到期日余额（无硬到期截断），置于末尾按无期限处理
  const unconfirmedRemainder = Math.max(0, estimatedCu - pools.reduce((sum, b) => sum + b.remaining, 0));
  if (unconfirmedRemainder > 1e-6) {
    pools.push({ remaining: unconfirmedRemainder, expiresAt: Number.POSITIVE_INFINITY });
  }

  let cursorMs = nowMs;
  let totalHours = 0;
  let truncated = false;
  for (const pool of pools) {
    if (pool.remaining <= 1e-9) continue;
    if (pool.expiresAt <= cursorMs) {
      truncated = true;
      continue;
    }
    const maxRunHours = (pool.expiresAt - cursorMs) / 3_600_000;
    const neededHours = pool.remaining / rate;
    if (neededHours <= maxRunHours) {
      totalHours += neededHours;
      cursorMs += neededHours * 3_600_000;
    } else {
      totalHours += maxRunHours;
      cursorMs = pool.expiresAt;
      truncated = true;
    }
  }
  return { hours: Math.max(0, totalHours), truncatedByBatchExpiry: truncated };
}

// 账号账面余额已经反映停卡结算。优先消费后端权威续航与服务端时间戳，但当后端旧观测窗导致续航与本地已知开卡口径明显冲突时按一致口径回算。
function summarize(
  account: Account,
  active: Node[],
  unverifiedStoppedCount: number,
  mode: string,
  now: number,
  elapsedMs: number
): AccountPoints {
  const observedAt = Date.parse(account.cu_balance_observed_at ?? "");
  const known = mode === "live" && account.cu_balance_reported === true &&
    Number.isFinite(observedAt) && validAmount(account.cu_balance_observed);
  const simulation = mode === "simulation";
  const remaining = known ? account.cu_balance_observed! :
    simulation && validAmount(account.cu_balance) ? account.cu_balance : null;
  const unavailable = account.cu_balance_reported === false && (!account.cli_managed || account.cli_web_oauth)
    ? "未公开" : "待同步";
  const result: AccountPoints = {
    alias: account.alias,
    remaining,
    estimated: null,
    observedAt: known ? account.cu_balance_observed_at : undefined,
    remainingNote: unavailable,
    estimateNote: simulation ? "—" : unavailable,
    rate: null,
    runwayHours: null,
    hasUnconfirmedExpiry: Boolean(account.has_unconfirmed_expiry),
    unverifiedStoppedCount
  };
  if (!known || !validAmount(account.cu_balance)) return result;

  let rate = 0;
  let backendRunway: number | null = null;
  for (const node of active) {
    if (!validAmount(node.cu_per_hour)) {
      result.estimateNote = "待核对费率";
      if (account.cu_balance === 0) result.estimated = 0;
      return result;
    }
    if (node.cu_per_hour === 0) {
      // 免费 0 计算单元 T4 与免费 CPU / 非 GPU 零费率会话均不消耗计算单元，绝不一票否决同账号计费显卡续航。
      if (isFreeZeroCuT4Node(node) || isZeroCuNonGpuNode(node)) continue;
      result.estimateNote = "待核对费率";
      if (account.cu_balance === 0) result.estimated = 0;
      return result;
    }
    rate += node.cu_per_hour;
    if (backendRunway === null && validAmount(node.estimated_runway_hours)) {
      backendRunway = node.estimated_runway_hours;
    }
  }
  if (backendRunway === null && rate > 0 && validAmount(account.current_runway_hours)) {
    backendRunway = account.current_runway_hours;
  }

  result.rate = rate;
  if (account.cu_balance === 0) {
    result.estimated = 0;
    if (rate > 0) result.runwayHours = 0;
    return result;
  }

  // 仅已手工确认到期日的批次才参与跨观测点到期截断，未确认到期日的官方同步快照不阻断预测。
  let latestConfirmedExpiry = 0;
  for (const batch of account.batches ?? []) {
    if (batch.expiry_confirmed === false) continue;
    const expiry = Date.parse(batch.expires_at);
    if (expiry > observedAt && expiry <= now) latestConfirmedExpiry = Math.max(latestConfirmedExpiry, expiry);
  }
  const elapsedHours = Math.max(0, elapsedMs) / 3_600_000;
  // 与后端 EstimateNodesInflightCU 100% 统一：单卡在途估算窗口受 2 小时上限约束，杜绝旧余额观测窗将预计可用 CU 扣成 0 导致与续航矛盾
  const windowFloor = now - INFLIGHT_WINDOW_CAP_MS;
  const baseStart = Math.max(observedAt, windowFloor);
  const windowCapped = observedAt < windowFloor;
  let consumed = 0;
  let hasStartGap = false;
  let hasCardStartedAfterObserved = false;
  for (const node of active) {
    if (node.cu_per_hour === 0 && (isFreeZeroCuT4Node(node) || isZeroCuNonGpuNode(node))) continue;
    const { at: started, exact } = nodeStartInfo(node, now);
    if (started !== null && !exact && started > observedAt) {
      hasStartGap = true;
      if (backendRunway === null) {
        result.estimateNote = "待同步";
        result.estimateDetail = "最近一次余额同步后才发现了这个账号的云卡，实际开卡时间未知。请重新同步账号余额后查看预计计算点和可用时长。";
        return result;
      }
      continue;
    }
    if (started === null || latestConfirmedExpiry > Math.max(observedAt, started)) {
      hasStartGap = true;
      if (backendRunway === null) {
        result.estimateNote = "待同步";
        return result;
      }
      continue;
    }
    if (started > observedAt) {
      hasCardStartedAfterObserved = true;
    }
    const effectiveStart = exact ? Math.max(baseStart, started) : baseStart;
    consumed += node.cu_per_hour * Math.max(0, now - effectiveStart) / 3_600_000;
  }

  // 统一扣除起点：以有效账面余额扣除在途消耗；若存在补录批次使账面高于观测值，预计值明确不超过当前有效账面余额。
  const baseBalance = account.cu_balance;
  if (!hasStartGap) {
    result.estimated = Math.max(0, baseBalance - consumed);
  } else if (backendRunway !== null && rate > 0) {
    result.estimated = Math.max(0, Math.min(baseBalance, (backendRunway - elapsedHours) * rate));
  }

  if (rate > 0) {
    const adjustedBackendRunway = backendRunway !== null ? Math.max(0, backendRunway - elapsedHours) : null;
    const localEval =
      !hasStartGap && result.estimated !== null
        ? computeBatchAwareRunwayHours(account, result.estimated, rate, now)
        : null;

    if (adjustedBackendRunway !== null) {
      // 当已知每张卡的精确开卡起点且预计可用 CU > 0 时，若后端续航为 0、新开卡窗冲突、后端漏计待复核停机卡而更乐观、
      // 或 2 小时封顶窗口下随时间滚动导致后端线性扣减与一致估算偏离，统一按本地同源估算输出续航以消除矛盾。
      const backendZeroConflict = Boolean(localEval && result.estimated! > 0 && adjustedBackendRunway <= 0);
      const newCardWindowConflict = Boolean(
        localEval &&
          hasCardStartedAfterObserved &&
          !localEval.truncatedByBatchExpiry &&
          localEval.hours - adjustedBackendRunway > 0.05
      );
      const backendOverOptimisticConflict = Boolean(
        localEval && adjustedBackendRunway - localEval.hours > 0.1
      );
      const cappedWindowDriftConflict = Boolean(
        localEval &&
          windowCapped &&
          elapsedHours > 0 &&
          !localEval.truncatedByBatchExpiry &&
          localEval.hours - adjustedBackendRunway > 0.1
      );
      if (
        backendZeroConflict ||
        newCardWindowConflict ||
        backendOverOptimisticConflict ||
        cappedWindowDriftConflict
      ) {
        result.runwayHours = localEval!.hours;
      } else {
        result.runwayHours = adjustedBackendRunway;
      }
    } else if (localEval) {
      if (Number.isFinite(localEval.hours)) result.runwayHours = localEval.hours;
    }
  }
  return result;
}

export function poolAccountPoints(
  accounts: Account[],
  nodes: Node[],
  mode: string,
  now: number,
  elapsedMs = 0
) {
  const byAccount = new Map<string, Node[]>();
  const unverifiedStoppedByAccount = new Map<string, number>();
  for (const node of nodes) {
    if (!node.account_id || node.mode !== mode || node.source_type !== "colab") continue;
    const unverifiedStopped = needsReleaseCheck(node);
    if (unverifiedStopped) {
      unverifiedStoppedByAccount.set(node.account_id, (unverifiedStoppedByAccount.get(node.account_id) ?? 0) + 1);
    } else if (!["running", "warm", "orphan"].includes(node.status)) {
      continue;
    }
    // 与后端 ComputeAccountRunway 口径保持 100% 一致：待复核停机云卡（status=stopped 且未确认停机）仍可能继续计费，必须纳入在途消耗与燃速计算
    const active = byAccount.get(node.account_id);
    if (active) active.push(node);
    else byAccount.set(node.account_id, [node]);
  }
  const serverNowMs = resolveServerNowMs(nodes);
  const effectiveNow = serverNowMs !== null ? serverNowMs + Math.max(0, elapsedMs) : now;
  const summaries = new Map<string, AccountPoints>();
  for (const account of accounts) {
    summaries.set(
      account.id,
      summarize(
        account,
        byAccount.get(account.id) ?? [],
        unverifiedStoppedByAccount.get(account.id) ?? 0,
        mode,
        effectiveNow,
        elapsedMs
      )
    );
  }
  return summaries;
}
