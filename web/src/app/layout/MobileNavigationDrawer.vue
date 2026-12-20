<script setup lang="ts">
import FontScaleControl from "@/shared/components/FontScaleControl.vue";
import { nextTick, onBeforeUnmount, ref, watch } from "vue";
import { Compass, LogOut, RefreshCw, X } from "lucide-vue-next";
import { useUiStore } from "@/shared/stores/uiStore";
import BrandMark from "@/shared/components/BrandMark.vue";
import NavigationMenu from "./NavigationMenu.vue";
import VersionCheck from "./VersionCheck.vue";
import {
  getFocusableElements,
  isTopOverlay,
  pushOverlay,
  removeOverlay,
  trapTabKeyInContainer
} from "@/shared/utils/overlayStack";

defineProps<{
  activeNodesCount: number;
  healthyProxiesCount: number;
  proxyRegionsCount: number;
  runningDeploymentsCount: number;
  onboardingFraction: string;
  refreshingGlobal: boolean;
  currentMode: "live" | "simulation";
  shortVersion: string;
}>();
const emit = defineEmits<{ refresh: []; switchMode: []; logout: [] }>();
const ui = useUiStore();

const mobileDrawerRef = ref<HTMLElement | null>(null);
const mobileDrawerOverlayId = Symbol("mobile-nav-drawer");
let mobileDrawerCounted = false;
let mobileDrawerOpener: HTMLElement | null = null;

function handleDrawerKeydown(ev: KeyboardEvent): void {
  if (!ui.mobileNavOpen || !isTopOverlay(mobileDrawerOverlayId)) return;
  if (ev.key === "Escape") {
    ev.preventDefault();
    ev.stopImmediatePropagation();
    ui.mobileNavOpen = false;
    return;
  }
  if (ev.key === "Tab") {
    trapTabKeyInContainer(ev, mobileDrawerRef.value);
  }
}

watch(
  () => ui.mobileNavOpen,
  (opened) => {
    if (opened) {
      mobileDrawerOpener =
        document.activeElement instanceof HTMLElement ? document.activeElement : null;
      pushOverlay(mobileDrawerOverlayId);
      if (!mobileDrawerCounted) {
        mobileDrawerCounted = true;
        ui.registerModalOpen();
      }
      window.addEventListener("keydown", handleDrawerKeydown);
      void nextTick(() => {
        if (!isTopOverlay(mobileDrawerOverlayId)) return;
        const focusables = getFocusableElements(mobileDrawerRef.value);
        (focusables[0] ?? mobileDrawerRef.value)?.focus({ preventScroll: true });
      });
    } else {
      const wasTop = removeOverlay(mobileDrawerOverlayId);
      window.removeEventListener("keydown", handleDrawerKeydown);
      if (mobileDrawerCounted) {
        mobileDrawerCounted = false;
        ui.registerModalClose();
      }
      const target = mobileDrawerOpener;
      mobileDrawerOpener = null;
      if (wasTop && target && target.isConnected) {
        void nextTick(() => {
          if (target.isConnected) target.focus({ preventScroll: true });
        });
      }
    }
  },
  { immediate: true }
);

onBeforeUnmount(() => {
  window.removeEventListener("keydown", handleDrawerKeydown);
  removeOverlay(mobileDrawerOverlayId);
  if (mobileDrawerCounted) {
    mobileDrawerCounted = false;
    ui.registerModalClose();
  }
});
</script>

<template>
  <Transition
    enter-active-class="transition duration-200 ease-out"
    enter-from-class="opacity-0"
    enter-to-class="opacity-100"
    leave-active-class="transition duration-150 ease-in"
    leave-from-class="opacity-100"
    leave-to-class="opacity-0"
  >
    <div v-if="ui.mobileNavOpen" class="fixed inset-0 z-50 flex overscroll-contain lg:hidden">
      <div class="fixed inset-0 touch-none bg-slate-950/55 backdrop-blur-sm" @click="ui.mobileNavOpen = false" />
      <aside
        id="mobile-navigation-drawer"
        ref="mobileDrawerRef"
        role="dialog"
        aria-modal="true"
        aria-label="主导航菜单"
        tabindex="-1"
        class="nexus-sidebar nexus-drawer-in relative z-10 flex w-[292px] max-w-[88vw] flex-col border-r border-nexus-border shadow-2xl"
      >
        <div class="flex h-16 items-center justify-between border-b border-nexus-border px-4">
          <div class="flex min-w-0 items-center gap-2.5">
            <BrandMark class="size-9 shrink-0" />
            <span class="truncate text-sm font-semibold">{{ ui.siteTitle }}</span>
          </div>
          <button
            type="button"
            aria-label="关闭菜单"
            class="inline-flex h-11 w-11 items-center justify-center rounded-xl text-nexus-muted transition hover:bg-nexus-elevated hover:text-nexus-text"
            @click="ui.mobileNavOpen = false"
          >
            <X class="h-4 w-4" />
          </button>
        </div>

        <NavigationMenu
          mobile
          :active-nodes-count="activeNodesCount"
          :healthy-proxies-count="healthyProxiesCount"
          :proxy-regions-count="proxyRegionsCount"
          :running-deployments-count="runningDeploymentsCount"
          @navigate="ui.mobileNavOpen = false"
        />

        <div class="space-y-2 border-t border-nexus-border p-3 text-xs">
          <div class="flex items-center justify-between sm:hidden"><span>界面字号</span><FontScaleControl on-dark-surface /></div>
          <div class="grid grid-cols-2 gap-1.5">
            <button
              type="button"
              class="inline-flex min-h-11 items-center justify-center gap-1.5 rounded-xl border border-nexus-border bg-nexus-elevated/70 px-2.5 py-1.5 font-medium text-nexus-secondary"
              @click="ui.mobileNavOpen = false; ui.openHealthCheck()"
            >
              <Compass class="h-3.5 w-3.5 text-blue-300" />
              体检 {{ onboardingFraction }}
            </button>
            <button
              type="button"
              class="inline-flex min-h-11 items-center justify-center gap-1.5 rounded-xl border border-nexus-border bg-nexus-elevated/70 px-2.5 py-1.5 font-medium text-nexus-secondary"
              @click="ui.mobileNavOpen = false; emit('refresh')"
            >
              <RefreshCw class="h-3.5 w-3.5" :class="refreshingGlobal ? 'animate-spin text-blue-500' : ''" />
              刷新摘要
            </button>
          </div>
          <VersionCheck />
          <div class="flex items-center gap-1.5">
            <button
              type="button"
              class="flex min-w-0 flex-1 items-center justify-between rounded-xl border border-nexus-border bg-nexus-elevated/70 px-3 py-2 text-nexus-secondary"
              @click="ui.mobileNavOpen = false; emit('switchMode')"
            >
              <span class="inline-flex items-center gap-2 truncate">
                <span class="h-2 w-2 shrink-0 rounded-full" :class="currentMode === 'live' ? 'bg-emerald-500' : 'bg-amber-500'" />
                {{ currentMode === "live" ? "真实云端" : "仿真演练" }}
              </span>
              <span class="max-w-[48%] truncate font-mono text-[10px] text-nexus-muted" :title="shortVersion">{{ shortVersion }}</span>
            </button>
            <button
              type="button"
              aria-label="退出登录"
              title="退出登录"
              class="inline-flex h-11 w-11 shrink-0 items-center justify-center rounded-xl border border-rose-500/30 bg-rose-500/10 text-rose-300 dark:text-rose-400"
              @click="ui.mobileNavOpen = false; emit('logout')"
            >
              <LogOut class="h-4 w-4" />
            </button>
          </div>
        </div>
      </aside>
    </div>
  </Transition>
</template>
