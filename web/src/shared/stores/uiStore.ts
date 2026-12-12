// 全局轻量界面状态仓（黑曜石/云瓷双主题、外观密度、字号无级调控、热同步站点标题、共享高频弹窗宿主与防遮挡吐司）
import { defineStore } from "pinia";
import { computed, onScopeDispose, ref, watch } from "vue";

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
  try {
    const saved = localStorage.getItem(FONT_SCALE_STORAGE_KEY);
    if (!saved) return FONT_SCALE_DEFAULT;
    return clampFontScale(Number(saved));
  } catch {
    return FONT_SCALE_DEFAULT;
  }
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
  try {
    const saved = localStorage.getItem(THEME_STORAGE_KEY);
    // 默认黑曜石深色主题，充分尊重已保存的浅色偏好
    return saved !== "light";
  } catch {
    return true;
  }
}

function readInitialDensity(): UiDensity {
  try {
    return localStorage.getItem(DENSITY_STORAGE_KEY) === "compact" ? "compact" : "comfortable";
  } catch {
    return "comfortable";
  }
}

function readStoredPrivacy(): boolean | null | undefined {
  try {
    const value = localStorage.getItem(PRIVACY_STORAGE_KEY);
    if (value === "1") return true;
    if (value === "0") return false;
    return null;
  } catch {
    return undefined;
  }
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

  const hasBusyModal = computed<boolean>(() => busyModalCount.value > 0);

  const applyThemeClass = (isDark: boolean) => {
    if (typeof document !== "undefined") {
      document.documentElement.classList.toggle("dark", isDark);
    }
  };

  applyThemeClass(darkMode.value);
  applyFontScaleToDocument(fontScale.value);
  applyDensityToDocument(density.value);

  watch(darkMode, (val) => {
    try {
      localStorage.setItem(THEME_STORAGE_KEY, val ? "dark" : "light");
    } catch {
      // 忽略无痕浏览器存储受限异常
    }
    applyThemeClass(val);
  });

  watch(density, (val) => {
    try {
      localStorage.setItem(DENSITY_STORAGE_KEY, val);
    } catch {
      // 忽略存储受限
    }
    applyDensityToDocument(val);
  });

  if (typeof window !== "undefined") {
    const syncPrivacy = (event: StorageEvent) => {
      if (event.key !== PRIVACY_STORAGE_KEY && event.key !== null) return;
      try {
        if (event.storageArea !== window.localStorage) return;
      } catch {
        return;
      }
      const stored = readStoredPrivacy();
      if (stored !== undefined) manualPrivacy.value = stored;
    };
    window.addEventListener("storage", syncPrivacy);
    onScopeDispose(() => window.removeEventListener("storage", syncPrivacy));
  }

  watch(fontScale, (val) => {
    const safe = clampFontScale(val);
    if (safe !== val) {
      fontScale.value = safe;
      return;
    }
    try {
      localStorage.setItem(FONT_SCALE_STORAGE_KEY, String(safe));
    } catch {
      // 忽略存储受限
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
    try {
      if (value === null) localStorage.removeItem(PRIVACY_STORAGE_KEY);
      else localStorage.setItem(PRIVACY_STORAGE_KEY, value ? "1" : "0");
    } catch {
      // 存储受限时，这次手动选择仍在当前页面生效。
    }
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
