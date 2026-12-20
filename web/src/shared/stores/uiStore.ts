// 全局轻量界面状态仓（黑曜石/云瓷双主题、外观密度、字号无级调控、热同步站点标题、共享高频弹窗宿主与防遮挡吐司）
import { defineStore } from "pinia";
import { computed, onScopeDispose, ref, watch } from "vue";
import { safeLocal } from "@/shared/utils/safeStorage";

export interface ToastAction {
  label: string;
  route?: string;
  onClick?: () => void;
}

export interface ToastMessage {
  id: string;
  fromDialog?: boolean;
  type: "success" | "error" | "info";
  title: string;
  detail?: string;
  action?: ToastAction;
}

export interface FontScalePreset {
  label: string;
  desc: string;
  value: number;
}

export type UiDensity = "comfortable" | "compact";

export const THEME_STORAGE_KEY = "nexus_v2_theme";
export const PRIVACY_STORAGE_KEY = "nexus_v2_privacy";
export const FONT_SCALE_STORAGE_KEY = "nexus_v2_font_scale";
export const DENSITY_STORAGE_KEY = "nexus_v2_ui_density";
export const FONT_SCALE_MIN = 85;
export const FONT_SCALE_MAX = 135;
export const FONT_SCALE_DEFAULT = 100;

export const FONT_SCALE_PRESETS: readonly FontScalePreset[] = [
  { label: "紧凑", desc: "适合小屏多行展示", value: 90 },
  { label: "标准", desc: "默认推荐精致密度", value: 100 },
  { label: "舒适", desc: "略大护眼中文阅读", value: 112 },
  { label: "超大", desc: "高分屏远距护眼", value: 125 }
] as const;

export function clampFontScale(raw: number): number {
  if (!Number.isFinite(raw)) return FONT_SCALE_DEFAULT;
  return Math.max(FONT_SCALE_MIN, Math.min(FONT_SCALE_MAX, Math.round(raw)));
}

export function readStoredFontScale(): number {
  const saved = safeLocal.getItem(FONT_SCALE_STORAGE_KEY);
  if (!saved) return FONT_SCALE_DEFAULT;
  return clampFontScale(Number(saved));
}

export function applyFontScaleToDocument(percent: number): void {
  if (typeof document === "undefined") return;
  const safe = clampFontScale(percent);
  const ratio = Number((safe / 100).toFixed(3));
  document.documentElement.style.setProperty("--nexus-font-scale", String(ratio));
  document.documentElement.dataset.fontScale = String(safe);
}

export function applyDensityToDocument(mode: UiDensity): void {
  if (typeof document === "undefined") return;
  if (mode === "compact") {
    document.documentElement.setAttribute("data-density", "compact");
  } else {
    document.documentElement.removeAttribute("data-density");
  }
}

function readInitialDarkMode(): boolean {
  const saved = safeLocal.getItem(THEME_STORAGE_KEY);
  // 默认黑曜石深色主题，充分尊重已保存的浅色偏好
  return saved !== "light";
}

function readInitialDensity(): UiDensity {
  return safeLocal.getItem(DENSITY_STORAGE_KEY) === "compact" ? "compact" : "comfortable";
}

function readStoredPrivacy(): boolean | null {
  const value = safeLocal.getItem(PRIVACY_STORAGE_KEY);
  if (value === "1") return true;
  if (value === "0") return false;
  return null;
}

export const useUiStore = defineStore("ui", () => {
  const darkMode = ref<boolean>(readInitialDarkMode());
  const density = ref<UiDensity>(readInitialDensity());
  const manualPrivacy = ref<boolean | null>(readStoredPrivacy() ?? null);
  const defaultPrivacy = ref<boolean | null>(null);
  const privacyMask = computed(() => manualPrivacy.value ?? defaultPrivacy.value ?? true);
  const hasManualPrivacy = computed(() => manualPrivacy.value !== null);
  const fontScale = ref<number>(readStoredFontScale());
  const siteTitle = ref<string>("星穹算力台");
  const mobileNavOpen = ref<boolean>(false);
  const routeLoading = ref<boolean>(false);
  const onboardingRevealToken = ref<number>(0);
  const toasts = ref<ToastMessage[]>([]);
  const activeModalCount = ref<number>(0);
  const busyModalCount = ref<number>(0);

  // 全站共享高频工具弹窗状态（互斥调度，可在顶栏/侧栏/指令面板任意处直达）
  const commandPaletteOpen = ref<boolean>(false);
  const healthCheckOpen = ref<boolean>(false);
  const quotaCalcOpen = ref<boolean>(false);
  const quotaCalcInitialCu = ref<number | null>(null);
  const shortcutsOpen = ref<boolean>(false);
  const reverseProxyOpen = ref<boolean>(false);

  const hasTopModalOpen = computed<boolean>(
    () =>
      activeModalCount.value > 0 ||
      commandPaletteOpen.value ||
      healthCheckOpen.value ||
      quotaCalcOpen.value ||
      shortcutsOpen.value ||
      reverseProxyOpen.value
  );

  const utilityModalCount = computed<number>(
    () =>
      (commandPaletteOpen.value ? 1 : 0) +
      (healthCheckOpen.value ? 1 : 0) +
      (quotaCalcOpen.value ? 1 : 0) +
      (shortcutsOpen.value ? 1 : 0) +
      (reverseProxyOpen.value ? 1 : 0)
  );

  // 存在业务模态窗（如账号编辑、主机配置、部署向导、二次确认弹窗）时保护草稿，禁止快捷键或指令面板静默跳页
  const hasBlockingBusinessModal = computed<boolean>(
    () => activeModalCount.value > utilityModalCount.value + (mobileNavOpen.value ? 1 : 0)
  );

  const hasBusyModal = computed<boolean>(() => busyModalCount.value > 0);

  const applyThemeClass = (isDark: boolean) => {
    if (typeof document !== "undefined") {
      document.documentElement.classList.toggle("dark", isDark);
    }
  };

  applyThemeClass(darkMode.value);
  applyFontScaleToDocument(fontScale.value);
  applyDensityToDocument(density.value);

  const syncedFromStorage: {
    darkMode: boolean | null;
    density: UiDensity | null;
    fontScale: number | null;
  } = { darkMode: null, density: null, fontScale: null };

  watch(darkMode, (val) => {
    if (syncedFromStorage.darkMode === val) {
      syncedFromStorage.darkMode = null;
    } else {
      safeLocal.setItem(THEME_STORAGE_KEY, val ? "dark" : "light");
    }
    applyThemeClass(val);
  });

  watch(density, (val) => {
    if (syncedFromStorage.density === val) {
      syncedFromStorage.density = null;
    } else {
      safeLocal.setItem(DENSITY_STORAGE_KEY, val);
    }
    applyDensityToDocument(val);
  });

  if (typeof window !== "undefined") {
    const syncAppearanceAcrossTabs = (event: StorageEvent) => {
      const key = event.key;
      if (
        key !== null &&
        key !== PRIVACY_STORAGE_KEY &&
        key !== THEME_STORAGE_KEY &&
        key !== FONT_SCALE_STORAGE_KEY &&
        key !== DENSITY_STORAGE_KEY
      ) {
        return;
      }
      try {
        if (event.storageArea !== window.localStorage) return;
      } catch {
        return;
      }
      if (key === null) {
        safeLocal.clearMemory();
      } else {
        safeLocal.invalidateMemoryKey(key);
      }
      if (key === null || key === PRIVACY_STORAGE_KEY) {
        manualPrivacy.value = readStoredPrivacy();
      }
      if (key === null || key === THEME_STORAGE_KEY) {
        const nextDark = readInitialDarkMode();
        if (darkMode.value !== nextDark) {
          syncedFromStorage.darkMode = nextDark;
          darkMode.value = nextDark;
        }
        applyThemeClass(nextDark);
      }
      if (key === null || key === FONT_SCALE_STORAGE_KEY) {
        const nextScale = readStoredFontScale();
        if (fontScale.value !== nextScale) {
          syncedFromStorage.fontScale = nextScale;
          fontScale.value = nextScale;
        }
        applyFontScaleToDocument(nextScale);
      }
      if (key === null || key === DENSITY_STORAGE_KEY) {
        const nextDensity = readInitialDensity();
        if (density.value !== nextDensity) {
          syncedFromStorage.density = nextDensity;
          density.value = nextDensity;
        }
        applyDensityToDocument(nextDensity);
      }
    };
    window.addEventListener("storage", syncAppearanceAcrossTabs);
    onScopeDispose(() => window.removeEventListener("storage", syncAppearanceAcrossTabs));
  }

  watch(fontScale, (val) => {
    const safe = clampFontScale(val);
    if (safe !== val) {
      fontScale.value = safe;
      return;
    }
    if (syncedFromStorage.fontScale === safe) {
      syncedFromStorage.fontScale = null;
    } else {
      safeLocal.setItem(FONT_SCALE_STORAGE_KEY, String(safe));
    }
    applyFontScaleToDocument(safe);
  });

  watch(
    siteTitle,
    (title) => {
      if (typeof document !== "undefined" && title.trim()) {
        document.title = `${title.trim()} · 多账号混合算力与全模态模型工作台`;
      }
    },
    { immediate: true }
  );

  const fontScaleLabel = computed<string>(() => {
    const exact = FONT_SCALE_PRESETS.find((item) => item.value === fontScale.value);
    if (exact) return exact.label;
    if (fontScale.value < 95) return "偏小";
    if (fontScale.value <= 105) return "标准";
    if (fontScale.value <= 118) return "舒适";
    return "超大";
  });

  function setFontScale(percent: number) {
    fontScale.value = clampFontScale(percent);
  }

  function stepFontScale(delta: number) {
    fontScale.value = clampFontScale(fontScale.value + delta);
  }

  function resetFontScale() {
    fontScale.value = FONT_SCALE_DEFAULT;
  }

  function toggleDarkMode() {
    darkMode.value = !darkMode.value;
  }

  function toggleDensity() {
    density.value = density.value === "compact" ? "comfortable" : "compact";
  }

  function setPrivacyPreference(value: boolean | null) {
    manualPrivacy.value = value;
    if (value === null) safeLocal.removeItem(PRIVACY_STORAGE_KEY);
    else safeLocal.setItem(PRIVACY_STORAGE_KEY, value ? "1" : "0");
  }

  function togglePrivacyMask() {
    setPrivacyPreference(!privacyMask.value);
  }

  /**
   * 从服务端系统设置热同步站点标题与默认隐私策略
   */
  function applySystemSettings(opts: { siteTitle?: string | null; privacyMaskDefault?: boolean | null }) {
    if (typeof opts.siteTitle === "string" && opts.siteTitle.trim()) {
      siteTitle.value = opts.siteTitle.trim();
    }
    if (typeof opts.privacyMaskDefault === "boolean") {
      defaultPrivacy.value = opts.privacyMaskDefault;
    }
  }

  function closeAllUtilityModals() {
    commandPaletteOpen.value = false;
    healthCheckOpen.value = false;
    quotaCalcOpen.value = false;
    shortcutsOpen.value = false;
    reverseProxyOpen.value = false;
  }

  function openCommandPalette() {
    closeAllUtilityModals();
    commandPaletteOpen.value = true;
  }

  function openHealthCheck() {
    closeAllUtilityModals();
    healthCheckOpen.value = true;
  }

  function openQuotaCalc(initialCu?: number) {
    closeAllUtilityModals();
    quotaCalcInitialCu.value =
      typeof initialCu === "number" && Number.isFinite(initialCu) && initialCu > 0
        ? Number(initialCu.toFixed(1))
        : null;
    quotaCalcOpen.value = true;
  }

  function openShortcuts() {
    closeAllUtilityModals();
    shortcutsOpen.value = true;
  }

  function openReverseProxyBuilder() {
    closeAllUtilityModals();
    reverseProxyOpen.value = true;
  }

  function registerModalOpen() {
    activeModalCount.value += 1;
  }

  function registerModalClose() {
    activeModalCount.value = Math.max(0, activeModalCount.value - 1);
  }

  function registerModalBusy() {
    busyModalCount.value += 1;
  }

  function unregisterModalBusy() {
    busyModalCount.value = Math.max(0, busyModalCount.value - 1);
  }

  let routeLoadingTimer: number | undefined;

  function startRouteLoading() {
    if (typeof window === "undefined") return;
    window.clearTimeout(routeLoadingTimer);
    // 延迟 90ms 再亮起进度条，本机/缓存秒切时不闪烁，跨国拉分包立即显现
    routeLoadingTimer = window.setTimeout(() => {
      routeLoading.value = true;
    }, 90);
  }

  function finishRouteLoading() {
    if (typeof window !== "undefined") {
      window.clearTimeout(routeLoadingTimer);
    }
    routeLoading.value = false;
  }

  function revealOnboardingGuide() {
    onboardingRevealToken.value += 1;
  }

  const toastTimers = new Map<string, number>();

  function clearToastTimer(id: string) {
    const handle = toastTimers.get(id);
    if (handle !== undefined) {
      window.clearTimeout(handle);
      toastTimers.delete(id);
    }
  }

  function notify(
    type: ToastMessage["type"],
    title: string,
    detail?: string,
    action?: ToastAction
  ) {
    const id = `${Date.now()}-${Math.random().toString(36).slice(2, 7)}`;
    // 同屏严格限制最多 2 条吐司，避免连续点击遮挡卡片操作区，同时回收被顶掉吐司的定时器
    const next = [...toasts.value, { id, type, title, detail, action, fromDialog: hasTopModalOpen.value }];
    if (next.length > 2) {
      for (const dropped of next.slice(0, next.length - 2)) {
        clearToastTimer(dropped.id);
      }
    }
    toasts.value = next.slice(-2);
    const ttl = type === "error" ? 5600 : 4000;
    const handle = window.setTimeout(() => {
      toastTimers.delete(id);
      toasts.value = toasts.value.filter((t) => t.id !== id);
    }, ttl);
    toastTimers.set(id, handle);
  }

  function dismissToast(id: string) {
    clearToastTimer(id);
    toasts.value = toasts.value.filter((t) => t.id !== id);
  }

  return {
    darkMode,
    density,
    privacyMask,
    hasManualPrivacy,
    fontScale,
    fontScaleLabel,
    siteTitle,
    mobileNavOpen,
    routeLoading,
    onboardingRevealToken,
    toasts,
    activeModalCount,
    busyModalCount,
    hasTopModalOpen,
    hasBusyModal,
    hasBlockingBusinessModal,
    commandPaletteOpen,
    healthCheckOpen,
    quotaCalcOpen,
    quotaCalcInitialCu,
    shortcutsOpen,
    reverseProxyOpen,
    setFontScale,
    stepFontScale,
    resetFontScale,
    toggleDarkMode,
    toggleDensity,
    togglePrivacyMask,
    setPrivacyPreference,
    applySystemSettings,
    closeAllUtilityModals,
    openCommandPalette,
    openHealthCheck,
    openQuotaCalc,
    openShortcuts,
    openReverseProxyBuilder,
    registerModalOpen,
    registerModalClose,
    registerModalBusy,
    unregisterModalBusy,
    startRouteLoading,
    finishRouteLoading,
    revealOnboardingGuide,
    notify,
    dismissToast
  };
});
