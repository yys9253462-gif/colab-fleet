import { computed, reactive, ref, watch, type Ref } from "vue";
import { useRoute, useRouter } from "vue-router";
import { useDraftStore } from "@/shared/stores/draftStore";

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

/** 用当前代理池可用地区集清洗持久化草稿中已不存在的脏地区码，确保界面勾选与提交载荷一致。 */
export function pruneUnavailableRegions(selected: readonly string[], availableCodes: readonly string[]): string[] {
  const valid = new Set(normalizeRegionCodes(availableCodes));
  return normalizeRegionCodes(selected).filter((code) => valid.has(code));
}

function readRegionPrefs(): RacerRegionPrefs | null {
  try {
    const raw = localStorage.getItem(REGION_PREFS_KEY);
    if (!raw) return fallbackRegionPrefs;
    const parsed = JSON.parse(raw) as unknown;
    if (!parsed || typeof parsed !== "object") return fallbackRegionPrefs;
    return parsed as RacerRegionPrefs;
  } catch {
    return fallbackRegionPrefs;
  }
}

function saveRegionPrefs(prefs: RacerRegionPrefs): void {
  try {
    localStorage.setItem(REGION_PREFS_KEY, JSON.stringify(prefs));
    fallbackRegionPrefs = null;
  } catch {
    fallbackRegionPrefs = { ...prefs, regionCodes: prefs.regionCodes ? [...prefs.regionCodes] : undefined };
  }
}

function resolveGpuTierId(raw: string): string | null {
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

// 保留当前表单，分别消费跨页草稿和地址栏参数；地区与保活偏好独立持久化。
export function useRacerDraft(singleMode: Readonly<Ref<boolean>>) {
  const router = useRouter();
  const route = useRoute();
  const draftStore = useDraftStore();
  const initialPrefs = readRegionPrefs();
  const initialRegionCodes = normalizeRegionCodes(initialPrefs?.regionCodes);
  const hasSavedRegionCodes = Array.isArray(initialPrefs?.regionCodes);
  const hadSavedNonEmptyRegions = ref(initialRegionCodes.length > 0);

  const draftSourceBanner = ref("");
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
    autoKeepAlive: initialPrefs?.autoKeepAlive ?? true
  });

  watch(
    () => [
      form.multiRegionEnabled,
      [...form.regionCodes],
      form.includeDirectRegion,
      form.regionProbeConcurrency,
      form.autoKeepAlive
    ],
    () => {
      saveRegionPrefs({
        multiRegionEnabled: form.multiRegionEnabled,
        regionCodes: [...form.regionCodes],
        includeDirectRegion: form.includeDirectRegion,
        regionProbeConcurrency: form.regionProbeConcurrency,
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
      const baseLabel = draft.sourceLabel || "来源页面快捷直达";
      draftSourceBanner.value = parts.length > 0 ? `${baseLabel}（已预填：${parts.join(" · ")}）` : baseLabel;
    },
    { immediate: true }
  );

  // 支持通过路由查询参数（?gpu=&account=&accounts=&region=）直达预选，消费后清理 URL 避免刷新重复覆盖
  watch(
    () => [route.query.gpu, route.query.account, route.query.accounts, route.query.region] as const,
    ([rawGpu, rawAccount, rawAccounts, rawRegion]) => {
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
      draftSourceBanner.value = `快捷直达预填完成（${parts.join(" · ")}）`;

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
  const numericInputError = computed(() => {
    if (!Number.isFinite(minVramGB.value) || minVramGB.value < 0 || minVramGB.value > 128) {
      return "最低显存须为 0 至 128 GB。";
    }
    if (!Number.isFinite(form.intervalSeconds) || form.intervalSeconds < 1 || form.intervalSeconds > 3600) {
      return "轮询间隔须为 1 至 3600 秒。";
    }
    if (!Number.isInteger(form.maxAttempts) || form.maxAttempts < 0 || form.maxAttempts > 100000) {
      return "最大轮数须为 0 至 100000 的整数，填 0 表示持续抢卡。";
    }
    return "";
  });

  return { form, singleAccount, singleGpu, draftSourceBanner, autoSelectedRegionsDone, hadSavedNonEmptyRegions, minVramGB, numericInputError };
}
