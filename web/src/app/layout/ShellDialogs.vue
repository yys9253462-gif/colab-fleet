<script setup lang="ts">
import { clearSessionDrafts } from "@/shared/utils/sessionDrafts";
import { lazyModule } from "@/shared/lazyModule";
import { defineAsyncComponent } from "vue";
import { useMutation, useQueryClient } from "@tanstack/vue-query";
import { ShieldAlert, Sparkles } from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import { useAuthStore } from "@/shared/stores/authStore";
import { useUiStore } from "@/shared/stores/uiStore";
import ModalDialog from "@/shared/components/ModalDialog.vue";

// 全站按需工具弹窗统一异步分包，大幅削减 AppShell 首屏同步体积
const AccountQuotaCalculatorModal = defineAsyncComponent(
  lazyModule("AccountQuotaCalculatorModal", () => import("@/features/onboarding/AccountQuotaCalculatorModal.vue"))
);
const CommandPaletteModal = defineAsyncComponent(
  lazyModule("CommandPaletteModal", () => import("@/features/onboarding/CommandPaletteModal.vue"))
);
const HealthCheckModal = defineAsyncComponent(
  lazyModule("HealthCheckModal", () => import("@/features/onboarding/HealthCheckModal.vue"))
);
const KeyboardShortcutsModal = defineAsyncComponent(
  lazyModule("KeyboardShortcutsModal", () => import("@/features/onboarding/KeyboardShortcutsModal.vue"))
);
const VpsReverseProxyBuilder = defineAsyncComponent(
  lazyModule("VpsReverseProxyBuilder", () => import("@/features/onboarding/VpsReverseProxyBuilder.vue"))
);

defineProps<{ currentMode: "live" | "simulation"; totalCuBalance: number }>();
const modeModalOpen = defineModel<boolean>("modeModalOpen", { required: true });
const auth = useAuthStore();
const ui = useUiStore();
const queryClient = useQueryClient();
type SystemSettingsOut = components["schemas"]["SystemSettingsOut"];

const switchModeMutation = useMutation({
  mutationFn: (nextMode: "live" | "simulation") =>
    apiFetch<SystemSettingsOut>("/api/settings", {
      method: "PATCH",
      body: { mode: nextMode }
    }),
  onSuccess: (res) => {
    modeModalOpen.value = false;
    auth.syncRuntimeMode(res.mode);
    clearSessionDrafts();
    ui.notify(
      "success",
      `已切换至${res.mode === "simulation" ? "仿真演练模式" : "真实云端模式"}`,
      "全部看板与列表数据已自动隔离刷新"
    );
    void queryClient.invalidateQueries();
  },
  onError: (err) => {
    if (err?.name === "AbortError") return;
    ui.notify("error", "切换运行模式失败", err instanceof Error ? err.message : "请稍后重试");
  }
});
</script>

<template>
  <CommandPaletteModal v-if="ui.commandPaletteOpen" v-model:open="ui.commandPaletteOpen" />
  <HealthCheckModal v-if="ui.healthCheckOpen" v-model:open="ui.healthCheckOpen" />
  <AccountQuotaCalculatorModal
    v-if="ui.quotaCalcOpen"
    v-model:open="ui.quotaCalcOpen"
    :initial-cu="ui.quotaCalcInitialCu ?? (totalCuBalance > 0 ? totalCuBalance : null)"
  />
  <KeyboardShortcutsModal v-if="ui.shortcutsOpen" v-model:open="ui.shortcutsOpen" />
  <ModalDialog
    v-model:open="ui.reverseProxyOpen"
    title="云主机可视化反向代理生成器"
    subtitle="防注入生成流式对话、网页终端与大视频传输可用的 Caddy / Nginx 配置"
    size="lg"
  >
    <VpsReverseProxyBuilder v-if="ui.reverseProxyOpen" />
  </ModalDialog>

  <!-- 运行模式快捷切换弹窗 -->
  <ModalDialog
    v-model:open="modeModalOpen"
    title="切换全局运行模式"
    subtitle="真实云端与仿真演练数据完全隔离，可随时无损切换"
    size="sm"
    :busy="switchModeMutation.isPending.value"
  >
    <div class="space-y-2.5 text-xs">
      <button
        type="button"
        :disabled="switchModeMutation.isPending.value"
        class="flex w-full items-start gap-3 rounded-2xl border p-4 text-left transition"
        :class="
          currentMode === 'live'
            ? 'border-emerald-500/60 bg-emerald-500/10'
            : 'border-nexus-border bg-nexus-elevated/55 hover:border-nexus-border-strong'
        "
        @click="switchModeMutation.mutate('live')"
      >
        <ShieldAlert class="mt-0.5 h-4 w-4 shrink-0 text-emerald-500" />
        <div>
          <div class="text-sm font-semibold text-nexus-text">真实云端模式</div>
          <p class="mt-0.5 text-xs text-nexus-muted">直连真实云端显卡与自有主机，开启官方实时燃速自动对账。</p>
        </div>
      </button>

      <button
        type="button"
        :disabled="switchModeMutation.isPending.value"
        class="flex w-full items-start gap-3 rounded-2xl border p-4 text-left transition"
        :class="
          currentMode === 'simulation'
            ? 'border-amber-500/60 bg-amber-500/10'
            : 'border-nexus-border bg-nexus-elevated/55 hover:border-nexus-border-strong'
        "
        @click="switchModeMutation.mutate('simulation')"
      >
        <Sparkles class="mt-0.5 h-4 w-4 shrink-0 text-amber-500" />
        <div>
          <div class="text-sm font-semibold text-nexus-text">仿真演练模式</div>
          <p class="mt-0.5 text-xs text-nexus-muted">无账号全链路离线演示与压测，不消耗真实云端算力额度。</p>
        </div>
      </button>
    </div>
  </ModalDialog>
</template>
