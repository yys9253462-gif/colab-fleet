import { computed, reactive, ref, watch, type Ref } from "vue";
import { useRoute, useRouter } from "vue-router";
import { useDraftStore } from "@/shared/stores/draftStore";
import { safeLocal } from "@/shared/utils/safeStorage";

export const GPU_TIERS = [
  { id: "G4-Blackwell-96GB", shortName: "G4-Blackwell", vram: "96 GB", badge: "旗舰" },
  { id: "H100-80GB", shortName: "H100", vram: "80 GB", badge: "算力王" },
  { id: "A100-80GB", shortName: "A100-80G", vram: "80 GB", badge: "大显存" },
  { id: "A100-40GB", shortName: "A100-40G", vram: "40 GB", badge: "主力" },
  { id: "L4-24GB", shortName: "L4", vram: "24 GB", badge: "性价比" },
  { id: "T4-16GB", shortName: "T4", vram: "16 GB", badge: "入门" }
];

const REGION_PREFS_KEY = "nexus_v2_racer_region_prefs";

interface RacerRegionPrefs {
  multiRegionEnabled?: boolean;
  regionCodes?: string[];
  includeDirectRegion?: boolean;
  regionProbeConcurrency?: number;
  staggerAccounts?: boolean;
  autoKeepAlive?: boolean;
}

// 浏览器禁用存储时的进程内回退缓存，确保切页返回不丢失地区偏好；真实存储可用时始终以真实存储为准。
let fallbackRegionPrefs: RacerRegionPrefs | null = null;

function normalizeRegionCodes(raw: unknown): string[] {
  if (!Array.isArray(raw)) return [];
  const seen = new Set<string>();
  const cleaned: string[] = [];
  for (const item of raw) {
    if (typeof item !== "string") continue;
    const code = item.trim().toUpperCase();
    if (code && !seen.has(code)) {
      seen.add(code);
      cleaned.push(code);
    }
  }
  return cleaned;
}

/** 拆分历史斜杠混合档位（对齐后端 expandTierTokens），保持带容量后缀的 A100/H100 继承规则。 */
function expandTierParts(raw: string): string[] {
  const trimmed = raw.trim();
  if (!trimmed) return [];
  if (!trimmed.includes("/")) return [trimmed];
  const parts = trimmed.split("/").map((p) => p.trim()).filter(Boolean);
  if (parts.length === 2) {
    const leftUpper = parts[0].toUpperCase();
    const rightUpper = parts[1].toUpperCase();
    if (leftUpper === "A100" && rightUpper.startsWith("H100")) {
      const a100Tier = rightUpper.includes("80")
        ? "A100-80GB"
        : rightUpper.includes("40")
        ? "A100-40GB"
        : "A100";
      return [parts[1], a100Tier];
    }
  }
  return parts;
}

/** 返回显卡档位可分到的最大标称显存（GB），与后端 acceptableGPUChoices / tierCapacityGB 保持一致；TPU/NONE 按 0 GB 计，未知新型号不按显存剔除。 */
export function tierMaxVramGB(tier: string): number {
  const trimmed = tier.trim();
  if (!trimmed) return 0;
  if (trimmed.includes("/")) {
    let largest = 0;
    for (const part of expandTierParts(trimmed)) {
      largest = Math.max(largest, tierMaxVramGB(part));
    }
    return largest;
  }
  const upper = trimmed.toUpperCase();
  if (upper.includes("BLACKWELL") || /\bG4\b|^G4[-_/]/.test(upper)) return 96;
  if (upper.includes("H100")) return 80;
  if (upper.includes("A100")) {
    if (upper.includes("40") && !upper.includes("80")) return 40;
    return 80;
  }
  if (/\bL4\b|^L4[-_/]/.test(upper)) return 24;
  if (/\bT4\b|^T4[-_/]/.test(upper)) return 16;
  if (upper.includes("V5E1") || upper.includes("V6E1") || /\bTPU\b|^TPU[-_/]/.test(upper) || /\bNONE\b/.test(upper)) {
    return 0;
  }
  return Number.POSITIVE_INFINITY;
}

/** 按最低显存下限剔除标称显存不达标的候选档位（minVramGb <= 0 时原样保留）。 */
export function filterAcceptableGpuTiers(tiers: readonly string[], minVramGb: number): string[] {
  const minGb = Number(minVramGb);
  if (!Number.isFinite(minGb) || minGb <= 0) {
    return tiers.filter((t) => Boolean(t && t.trim()));
  }
  return tiers.filter((t) => {
    const clean = t.trim();
    if (!clean) return false;
    return tierMaxVramGB(clean) >= minGb;
  });
}

/** 用当前代理池可用地区集清洗持久化草稿中已不存在的脏地区码，确保界面勾选与提交载荷一致。 */
export function pruneUnavailableRegions(selected: readonly string[], availableCodes: readonly string[]): string[] {
  const valid = new Set(normalizeRegionCodes(availableCodes));
  return normalizeRegionCodes(selected).filter((code) => valid.has(code));
}

function readRegionPrefs(): RacerRegionPrefs | null {
  try {
    const raw = safeLocal.getItem(REGION_PREFS_KEY);
    if (!raw) return fallbackRegionPrefs;
    const parsed = JSON.parse(raw) as unknown;
    if (!parsed || typeof parsed !== "object") return fallbackRegionPrefs;
    return parsed as RacerRegionPrefs;
  } catch {
    return fallbackRegionPrefs;
  }
}

function saveRegionPrefs(prefs: RacerRegionPrefs): void {
  if (safeLocal.setItem(REGION_PREFS_KEY, JSON.stringify(prefs))) {
    fallbackRegionPrefs = null;
  } else {
    fallbackRegionPrefs = { ...prefs, regionCodes: prefs.regionCodes ? [...prefs.regionCodes] : undefined };
  }
}

export function resolveGpuTierId(raw: string): string | null {
  const norm = raw.trim().toLowerCase();
  if (!norm) return null;
  const matched = GPU_TIERS.find(
    (t) =>
      t.id.toLowerCase() === norm ||
      t.shortName.toLowerCase() === norm ||
      t.id.toLowerCase().startsWith(norm)
  );
  return matched ? matched.id : null;
}

function parseQueryList(raw: unknown): string[] {
  const items: string[] = [];
  const list = Array.isArray(raw) ? raw : [raw];
  for (const item of list) {
    if (typeof item !== "string") continue;
    for (const part of item.split(",")) {
      const clean = part.trim();
      if (clean) items.push(clean);
    }
  }
  return Array.from(new Set(items));
}

export interface RacerDraftSourceMeta {
  baseLabel?: string;
  accountId?: string;
  accountAlias?: string;
  gpuTier?: string;
  parts: string[];
}

function maskAliasInline(alias: string, privacyMask: boolean): string {
  if (!privacyMask) return alias;
  const letters = Array.from(alias);
  if (letters.length < 4) return (letters.length > 1 ? letters[0] : "") + "****";
  return letters.slice(0, 2).join("") + "****" + letters[letters.length - 1];
}

const QUOTED_ENTITY_INLINE_RE = /(账号筛选|账号|节点|订阅|主机|自有主机|显卡|独立代理|代理)「([^」]{1,120})」/g;

/** 根据实时录屏隐私开关动态渲染抢卡来源提示条，绝不把未掩码账号别名写死到展示字符串中 */
export function formatRacerDraftSourceBanner(
  meta: RacerDraftSourceMeta | null | undefined,
  privacyMask: boolean
): string {
  if (!meta) return "";
  let baseLabel = "";
  const alias = (meta.accountAlias || "").trim();
  const gpuTier = (meta.gpuTier || "").trim();
  if (alias) {
    const safeAlias = maskAliasInline(alias, privacyMask);
    baseLabel = gpuTier ? `账号「${safeAlias}」· ${gpuTier}` : `账号「${safeAlias}」`;
  } else {
    const rawBase = (meta.baseLabel || "").trim() || "来源页面快捷直达";
    baseLabel = privacyMask
      ? rawBase.replace(QUOTED_ENTITY_INLINE_RE, (full, prefix: string, inner: string) =>
          inner.includes("****") ? full : `${prefix}「${maskAliasInline(inner, true)}」`
        )
      : rawBase;
  }
  const parts = Array.isArray(meta.parts) ? meta.parts.filter(Boolean) : [];
  return parts.length > 0 ? `${baseLabel}（已预填：${parts.join(" · ")}）` : baseLabel;
}

// 保留当前表单，分别消费跨页草稿和地址栏参数；地区与保活偏好独立持久化。
export function useRacerDraft(
  singleMode: Readonly<Ref<boolean>>,
  privacyMask?: Readonly<Ref<boolean>>
) {
  const router = useRouter();
  const route = useRoute();
  const draftStore = useDraftStore();
  const initialPrefs = readRegionPrefs();
  const initialRegionCodes = normalizeRegionCodes(initialPrefs?.regionCodes);
  const hasSavedRegionCodes = Array.isArray(initialPrefs?.regionCodes);
  const hadSavedNonEmptyRegions = ref(initialRegionCodes.length > 0);

  const draftSourceMeta = ref<RacerDraftSourceMeta | null>(null);
  const draftSourceBanner = computed<string>({
    get: () => formatRacerDraftSourceBanner(draftSourceMeta.value, Boolean(privacyMask?.value)),
    set: (val: string) => {
      const clean = (val || "").trim();
      draftSourceMeta.value = clean ? { baseLabel: clean, parts: [] } : null;
    }
  });
  const singleAccount = ref("");
  const singleGpu = ref("T4-16GB");
  const autoSelectedRegionsDone = ref(hasSavedRegionCodes);

  const form = reactive({
    name: "多区域并发抢卡",
    gpuPriority: ["G4-Blackwell-96GB", "A100-40GB", "L4-24GB"] as string[],
    minVramGB: 0 as number | "",
    intervalSeconds: 5,
    maxAttempts: 0,
    // null 表示全池。手动取消最后一个账号后，保留空名单直到用户明确恢复全池。
    accountIds: null as string[] | null,
    multiRegionEnabled: initialPrefs?.multiRegionEnabled ?? true,
    regionCodes: initialRegionCodes,
    includeDirectRegion: initialPrefs?.includeDirectRegion ?? true,
    regionProbeConcurrency:
      typeof initialPrefs?.regionProbeConcurrency === "number" &&
      initialPrefs.regionProbeConcurrency >= 1 &&
      initialPrefs.regionProbeConcurrency <= 6
        ? Math.round(initialPrefs.regionProbeConcurrency)
        : 3,
    staggerAccounts: initialPrefs?.staggerAccounts ?? true,
    autoKeepAlive: initialPrefs?.autoKeepAlive ?? true
  });

  watch(
    () => [
      form.multiRegionEnabled,
      [...form.regionCodes],
      form.includeDirectRegion,
      form.regionProbeConcurrency,
      form.staggerAccounts,
      form.autoKeepAlive
    ],
    () => {
      saveRegionPrefs({
        multiRegionEnabled: form.multiRegionEnabled,
        regionCodes: [...form.regionCodes],
        includeDirectRegion: form.includeDirectRegion,
        regionProbeConcurrency: form.regionProbeConcurrency,
        staggerAccounts: form.staggerAccounts,
        autoKeepAlive: form.autoKeepAlive
      });
    },
    { deep: true }
  );

  // 实时响应跨页及原地抢卡草稿（根治已在 /racer 页内打开算力换算器点击「去抢卡」草稿被静默吞没问题）
  watch(
    () => draftStore.racerDraft,
    (pending) => {
      if (!pending) return;
      const draft = draftStore.consumeRacerDraft();
      if (!draft) return;
      const parts: string[] = [];
      if (typeof draft.minVramGb === "number" && Number.isFinite(draft.minVramGb) && draft.minVramGb > 0) {
        form.minVramGB = draft.minVramGb;
        parts.push(`最低显存 ${draft.minVramGb} GB`);
      }
      const resolvedTiers = draft.gpuTiers
        .map((t) => resolveGpuTierId(t) || t.trim())
        .filter(Boolean);
      if (resolvedTiers.length > 0) {
        form.gpuPriority = Array.from(new Set(resolvedTiers));
        if (singleMode.value) singleGpu.value = form.gpuPriority[0];
        parts.push(`显卡档位 ${form.gpuPriority.join(" / ")}`);
      }
      if (draft.accountIds) {
        form.accountIds = Array.from(new Set(draft.accountIds));
        if (singleMode.value) singleAccount.value = form.accountIds[0] ?? "";
        parts.push(`预选 ${form.accountIds.length} 个参与账号`);
      }
      if (draft.regionCodes && draft.regionCodes.length > 0) {
        form.regionCodes = Array.from(new Set(draft.regionCodes.map((r) => r.toUpperCase())));
        form.multiRegionEnabled = true;
        parts.push(`探测区域 ${form.regionCodes.join(" / ")}`);
      }
      draftSourceMeta.value = {
        baseLabel: draft.sourceLabel,
        accountId: draft.sourceAccountId,
        accountAlias: draft.sourceAccountAlias,
        gpuTier: draft.sourceGpuTier,
        parts
      };
    },
    { immediate: true }
  );

  // 支持通过路由查询参数（?gpu=&account=&accounts=&region=）直达预选，消费后清理 URL 避免刷新重复覆盖
  // 当通过零额度试开 T4 深链（zero_cu_t4=1&account=...）进入时，由零额度表单独占消费 account 参数，绝不串扰多区域抢卡草稿。
  watch(
    () => [route.query.zero_cu_t4, route.query.gpu, route.query.account, route.query.accounts, route.query.region] as const,
    ([rawZeroCU, rawGpu, rawAccount, rawAccounts, rawRegion]) => {
      if (rawZeroCU === "1") return;
      const gpuList = parseQueryList(rawGpu)
        .map((g) => resolveGpuTierId(g))
        .filter((g): g is string => Boolean(g));
      const accountList = Array.from(new Set([...parseQueryList(rawAccount), ...parseQueryList(rawAccounts)]));
      const regionList = parseQueryList(rawRegion).map((r) => r.toUpperCase());
      if (gpuList.length === 0 && accountList.length === 0 && regionList.length === 0) return;

      const parts: string[] = [];
      if (gpuList.length > 0) {
        form.gpuPriority = gpuList;
        if (singleMode.value) singleGpu.value = gpuList[0];
        parts.push(`显卡档位 ${gpuList.join(" / ")}`);
      }
      if (accountList.length > 0) {
        form.accountIds = accountList;
        if (singleMode.value) singleAccount.value = accountList[0];
        parts.push(`预选 ${accountList.length} 个参与账号`);
      }
      if (regionList.length > 0) {
        form.regionCodes = regionList;
        form.multiRegionEnabled = true;
        parts.push(`探测区域 ${regionList.join(" / ")}`);
      }
      draftSourceMeta.value = {
        baseLabel: "快捷直达预填完成",
        parts
      };

      const cleanQuery = { ...route.query };
      delete cleanQuery.gpu;
      delete cleanQuery.account;
      delete cleanQuery.accounts;
      delete cleanQuery.region;
      void router.replace({ query: cleanQuery });
    },
    { immediate: true }
  );

  const minVramGB = computed(() => form.minVramGB === "" ? 0 : form.minVramGB);
  const acceptableGpuPriority = computed(() => filterAcceptableGpuTiers(form.gpuPriority, minVramGB.value));
  const numericInputError = computed(() => {
    if (!Number.isFinite(minVramGB.value) || minVramGB.value < 0 || minVramGB.value > 128) {
      return "最低显存须为 0 至 128 GB。";
    }
    if (minVramGB.value > 0 && form.gpuPriority.length > 0 && acceptableGpuPriority.value.length === 0) {
      const maxCap = Math.max(0, ...form.gpuPriority.map(tierMaxVramGB).filter(Number.isFinite));
      return `最低显存 ${minVramGB.value} GB 超出所选档位的最大标称显存（${maxCap} GB），请调低最低显存或勾选更大显存档位。`;
    }
    if (!Number.isFinite(form.intervalSeconds) || form.intervalSeconds < 0.5 || form.intervalSeconds > 3600) {
      return "轮询间隔须为 0.5 至 3600 秒。";
    }
    if (!Number.isInteger(form.maxAttempts) || form.maxAttempts < 0 || form.maxAttempts > 100000) {
      return "最大轮数须为 0 至 100000 的整数，填 0 表示持续抢卡。";
    }
    return "";
  });

  return {
    form,
    singleAccount,
    singleGpu,
    draftSourceMeta,
    draftSourceBanner,
    autoSelectedRegionsDone,
    hadSavedNonEmptyRegions,
    minVramGB,
    acceptableGpuPriority,
    numericInputError
  };
}
