import type { components } from "@/shared/api/schema.generated";
import { nodeStartInfo } from "./nodeRelease";

type Account = components["schemas"]["AccountOut"];
type Node = components["schemas"]["PoolNodeOut"] & {
  zero_cu_t4?: boolean;
};

// 识别 0 CU 免费标准 T4：优先消费后端 zero_cu_t4 标记，兼容旧版接口下 cu_per_hour === 0 的 T4 节点
function isFreeZeroCuT4(node: Node): boolean {
  if (node.zero_cu_t4 === true) return true;
  return node.cu_per_hour === 0 && /\bT4\b|^T4[-_/]/i.test((node.gpu_type || "").trim());
}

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
}

function validAmount(value: number | undefined): value is number {
  return typeof value === "number" && Number.isFinite(value) && value >= 0;
}

// 账号账面余额已经反映停卡结算。这里只估自上次官方观测以来、仍在用的云卡。
function summarize(account: Account, active: Node[], mode: string, now: number): AccountPoints {
  const observedAt = Date.parse(account.cu_balance_observed_at ?? "");
  const known = mode === "live" && account.cu_balance_reported === true &&
    Number.isFinite(observedAt) && validAmount(account.cu_balance_observed);
  const simulation = mode === "simulation";
  const remaining = known ? account.cu_balance_observed! :
    simulation && validAmount(account.cu_balance) ? account.cu_balance : null;
  const unavailable = account.cu_balance_reported === false && (!account.cli_managed || account.cli_web_oauth)
    ? "未公开" : "待同步";
  const result: AccountPoints = {
    alias: account.alias, remaining, estimated: null,
    observedAt: known ? account.cu_balance_observed_at : undefined,
    remainingNote: unavailable, estimateNote: simulation ? "—" : unavailable, rate: null, runwayHours: null
  };
  if (!known || !validAmount(account.cu_balance)) return result;

  let rate = 0;
  for (const node of active) {
    if (!validAmount(node.cu_per_hour)) {
      result.estimateNote = "待核对费率";
      if (account.cu_balance === 0) result.estimated = 0;
      return result;
    }
    if (node.cu_per_hour === 0) {
      if (isFreeZeroCuT4(node)) continue;
      result.estimateNote = "待核对费率";
      if (account.cu_balance === 0) result.estimated = 0;
      return result;
    }
    rate += node.cu_per_hour;
  }
  result.rate = rate;
  if (account.cu_balance === 0) {
    result.estimated = 0;
    if (rate > 0) result.runwayHours = 0;
    return result;
  }

  // 在一次快照与下一次之间可能有批次到期；缺少这期间的逐笔消耗就无法准确区分过期和用量。
  let latestExpiry = 0;
  for (const batch of account.batches ?? []) {
    const expiry = Date.parse(batch.expires_at);
    if (expiry > observedAt && expiry <= now) latestExpiry = Math.max(latestExpiry, expiry);
  }
  let consumed = 0;
  for (const node of active) {
    if (node.cu_per_hour === 0 && isFreeZeroCuT4(node)) continue;
    const { at: started, exact } = nodeStartInfo(node, now);
    if (started !== null && !exact && started > observedAt) {
      result.estimateNote = "待同步";
      result.estimateDetail = "最近一次余额同步后才发现了这个账号的云卡，实际开卡时间未知。请重新同步账号余额后查看预计计算点和可用时长。";
      return result;
    }
    if (started === null || latestExpiry > Math.max(observedAt, started)) {
      result.estimateNote = "待同步";
      return result;
    }
    consumed += node.cu_per_hour * Math.max(0, now - Math.max(observedAt, started)) / 3_600_000;
  }
  result.estimated = Math.max(0, account.cu_balance - consumed);
  if (rate > 0) {
    const hours = result.estimated / rate;
    if (Number.isFinite(hours)) result.runwayHours = hours;
  }
  return result;
}

export function poolAccountPoints(accounts: Account[], nodes: Node[], mode: string, now: number) {
  const byAccount = new Map<string, Node[]>();
  for (const node of nodes) {
    if (!node.account_id || node.mode !== mode || node.source_type !== "colab" ||
        !["running", "warm", "orphan"].includes(node.status)) continue;
    const active = byAccount.get(node.account_id);
    if (active) active.push(node);
    else byAccount.set(node.account_id, [node]);
  }
  const summaries = new Map<string, AccountPoints>();
  for (const account of accounts) {
    summaries.set(account.id, summarize(account, byAccount.get(account.id) ?? [], mode, now));
  }
  return summaries;
}
