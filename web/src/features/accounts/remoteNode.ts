import { shallowReactive } from "vue";
import type { components } from "@/shared/api/schema.generated";
import { safeSession } from "@/shared/utils/safeStorage";

type Node = components["schemas"]["PoolNodeOut"];
type Snapshot = {
  version: 1;
  fingerprint: string;
  capturedAt: number;
  startedAt: number | null;
  models: string[];
};
type RemoteSummary = Pick<Snapshot, "capturedAt" | "models"> & { automatic: boolean };

const day = 24 * 3_600_000;
const prefix = "nexus:card-snapshot:";
const records = shallowReactive(new Map<string, Snapshot | null>());
let sessionRevision = 0;

export function clearNodeSnapshots() {
  sessionRevision++;
  records.clear();
  safeSession.removeByPrefix(prefix);
}

export function parseNodeTimestamp(value: string | null | undefined): number | null {
  if (typeof value !== "string" ||
      !/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?(?:Z|[+-]\d{2}:\d{2})$/.test(value)) return null;
  const at = Date.parse(value);
  const localPart = value.slice(0, 19);
  // 单独核对原始日历部分，防止非法日期被静默顺延，同时兼容带时区偏移的时间。
  const calendar = Date.parse(localPart + "Z");
  return Number.isFinite(at) && Number.isFinite(calendar) &&
    new Date(calendar).toISOString().slice(0, 19) === localPart ? at : null;
}

/** 归一化旧版无时区建档时间（YYYY-MM-DD HH:MM:SS）为协调世界时毫秒，与后端保持一致。 */
export function parseNodeCreatedAt(value: string | null | undefined): number | null {
  if (typeof value !== "string") return null;
  const trimmed = value.trim();
  if (!trimmed) return null;
  const normalized = /^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(?:\.\d{1,9})?$/.test(trimmed)
    ? trimmed.replace(" ", "T") + "Z"
    : trimmed;
  return parseNodeTimestamp(normalized);
}

export function isDiscoveredCloud(node: Node) {
  return node.source_type === "colab" && (node.status === "running" || node.status === "warm") &&
    /^node-(colab|orphan|adopt)-/.test(node.id);
}

export function missingCloudReadings(node: Node) {
  return isDiscoveredCloud(node) && node.gpu_temperature_c == null && !node.vram_used_gb && !node.gpu_util_percent;
}

// 会话名和本地账号编号不能跨控制台匹配。只导出这台运行时的指纹，不导出端点、账号或部署详情。
async function fingerprint(node: Node) {
  if (!node.colab_endpoint?.trim() || node.mode !== "live" || node.source_type !== "colab") {
    throw new Error("未取得云端实例标识，请先同步账号。");
  }
  if (!globalThis.crypto?.subtle) throw new Error("请使用 HTTPS 或本机地址打开面板后再试。");
  const bytes = new TextEncoder().encode("nexus:runtime:v1:" + node.colab_endpoint.trim());
  const digest = await crypto.subtle.digest("SHA-256", bytes);
  return Array.from(new Uint8Array(digest), b => b.toString(16).padStart(2, "0")).join("");
}

function key(node: Node) {
  return prefix + JSON.stringify([node.mode, node.id, node.account_id, node.created_at]);
}

function validate(s: Snapshot, node: Node, now: number) {
  if (!s || s.version !== 1 || typeof s.fingerprint !== "string" || !/^[a-f0-9]{64}$/.test(s.fingerprint) ||
      !Array.isArray(s.models) || s.models.length > 64 ||
      s.models.some(m => typeof m !== "string" || !m.trim() || m.length > 256 || /[\p{Cc}\p{Cf}]/u.test(m))) {
    throw new Error("文件格式不正确，请选择从原面板导出的显卡快照。");
  }
  const firstSeen = parseNodeCreatedAt(node.created_at) ?? Date.parse(node.created_at);
  if (!Number.isSafeInteger(s.capturedAt) || s.capturedAt > now + 60_000 || now - s.capturedAt >= day ||
      (s.startedAt !== null && (!Number.isSafeInteger(s.startedAt) || s.startedAt > s.capturedAt + 60_000 ||
        s.startedAt > now + 60_000 || s.startedAt > firstSeen + 60_000 || now - s.startedAt >= day))) {
    throw new Error("快照时间无效或已过期，请回原面板重新导出。");
  }
  return { version: 1 as const, fingerprint: s.fingerprint, models: s.models, capturedAt: s.capturedAt, startedAt: s.startedAt };
}

export async function exportSnapshot(node: Node, models: string[], startedAt: number | null, capturedAt: number) {
  return validate({ version: 1, fingerprint: await fingerprint(node), models, startedAt, capturedAt }, node, Date.now());
}

// 成功的观测（包括未发现服务）优先于历史快照。没有观测时，允许查看以前导入的文件。
export function remoteNodeSummary(node: Node, now = Date.now()): RemoteSummary | null {
  if (!isDiscoveredCloud(node) || node.mode !== "live") return null;
  const at = Date.parse(node.remote_observed_at ?? "");
  if (Number.isFinite(at) && at <= now + 60_000) {
    return { capturedAt: at, models: node.remote_models ?? [], automatic: true };
  }
  const saved = savedNodeSnapshot(node, now);
  return saved && { capturedAt: saved.capturedAt, models: saved.models, automatic: false };
}

// 快照只供当前标签页查看，不写入部署、账本或网关。刷新后重新验证云端实例。
export function savedNodeSnapshot(node: Node, now = Date.now()): Snapshot | null {
  if (!isDiscoveredCloud(node) || !node.colab_endpoint || node.mode !== "live") return null;
  const storageKey = key(node);
  const identity = storageKey + node.colab_endpoint;
  if (!records.has(identity)) {
    records.set(identity, null);
    try {
      const data = safeSession.getItem(storageKey);
      if (data) {
        const saved = validate(JSON.parse(data), node, now);
        void fingerprint(node).then(id => {
          if (id === saved.fingerprint && records.get(identity) === null && safeSession.getItem(storageKey) === data) {
            records.set(identity, saved);
          }
        }).catch(() => undefined);
      }
    } catch { /* 储存不可用或缓存过期时仍显示待核实。 */ }
  }
  const s = records.get(identity);
  return s && now - (s.startedAt ?? s.capturedAt) < day ? s : null;
}

export async function importSnapshot(node: Node, file: File) {
  const revision = sessionRevision;
  if (file.size > 64 * 1024 || !isDiscoveredCloud(node)) throw new Error("无法导入，请检查文件大小和显卡状态。");
  let data: Snapshot;
  try {
    data = JSON.parse(await file.text());
  } catch {
    throw new Error("无法读取快照，请选择原面板导出的 JSON 文件。");
  }
  const s = validate(data, node, Date.now());
  if (s.fingerprint !== await fingerprint(node)) throw new Error("快照不属于这张显卡，请核对原面板中的云端实例。");
  if (revision !== sessionRevision) throw new Error("登录状态已变化，请重新导入。");
  if ((savedNodeSnapshot(node)?.capturedAt ?? 0) > s.capturedAt) throw new Error("已有更新的快照。");
  safeSession.setItem(key(node), JSON.stringify(s));
  records.set(key(node) + node.colab_endpoint, s);
}

export function removeSnapshot(node: Node) {
  records.delete(key(node) + node.colab_endpoint);
  safeSession.removeItem(key(node));
}
