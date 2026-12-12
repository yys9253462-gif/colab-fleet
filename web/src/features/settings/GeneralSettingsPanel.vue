<script setup lang="ts">
import { computed } from "vue";
import { useRouter } from "vue-router";
import { useIsMutating, useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import { Activity, Compass, Globe, Moon, SlidersHorizontal, Sun } from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import { useUiStore, FONT_SCALE_PRESETS } from "@/shared/stores/uiStore";
import { onboardingProgressKey } from "@/features/onboarding/progress";
import SettingsDraftForm from "./SettingsDraftForm.vue";
import SoftwareUpdatePanel from "./SoftwareUpdatePanel.vue";
import { useSettingsDraft } from "./useSettingsDraft";

const { form } = useSettingsDraft();
const router = useRouter();
const ui = useUiStore();
const queryClient = useQueryClient();
const preflightQuery = useQuery({
  queryKey: ["system-preflight"],
  queryFn: () => apiFetch<components["schemas"]["PreflightReportOut"]>("/api/system/preflight"),
  staleTime: 30_000
});

const preflightScore = computed(() => {
  const raw = preflightQuery.data.value?.ready_score;
  return typeof raw === "number" && Number.isFinite(raw) ? Math.max(0, Math.min(100, Math.round(raw))) : null;
});

function formatBytes(bytes?: number): string {
  if (!bytes || !Number.isFinite(bytes) || bytes <= 0) return "--";
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  return `${(bytes / 1024 / 1024).toFixed(2)} MB`;
}

const onboardingWrites = useIsMutating({ mutationKey: onboardingProgressKey });
const restoreOnboardingMutation = useMutation({
  mutationKey: onboardingProgressKey,
  mutationFn: () =>
    apiFetch<components["schemas"]["OnboardingStateOut"]>("/api/settings/onboarding", {
      method: "PATCH",
      body: { dismissed: false }
    }),
  onSuccess: async (next) => {
    await queryClient.cancelQueries({ queryKey: onboardingProgressKey, exact: true });
    queryClient.setQueryData(onboardingProgressKey, next);
    ui.notify("success", "已重新开启新手引导进度条", "前往「算力总览」即可再次查看四步引导");
  },
  onError: (err) => {
    ui.notify("error", "恢复新手引导失败", err instanceof Error ? err.message : "请稍后重试");
  }
});
</script>

<template>
  <div class="general-panels">
    <SettingsDraftForm title="站点设置">
      <label class="block space-y-2 text-xs font-medium text-nexus-secondary">
        <span>控制台站点名称</span>
        <input v-model="form.site_title" type="text" maxlength="40" placeholder="例如：星穹算力台" class="nexus-input" />
      </label>
      <label class="flex cursor-pointer items-start gap-2.5 text-xs leading-relaxed text-nexus-secondary">
        <input
          v-model="form.privacy_mask_default"
          type="checkbox"
          class="mt-0.5 size-4 shrink-0 rounded accent-blue-600"
        />
        默认开启录屏与演示隐私打码（自动脱敏展示邮箱、账号别名、节点地址、代理与回调链接）
      </label>
      <div v-if="ui.hasManualPrivacy" class="ml-6 flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-nexus-muted">
        <span>本浏览器已单独{{ ui.privacyMask ? "开启" : "关闭" }}隐私打码。</span>
        <button type="button" class="nexus-btn-secondary py-1" @click="ui.setPrivacyPreference(null)">跟随站点默认</button>
      </div>
    </SettingsDraftForm>

    <section class="nexus-card appearance-panel min-w-0 space-y-4 p-4 text-xs sm:p-5">
      <div class="panel-heading flex items-center gap-2">
        <SlidersHorizontal class="h-4 w-4 text-blue-500" />
        <h3 class="text-base font-semibold text-nexus-text">外观、字号与排版密度</h3>
      </div>
      <div class="preference-rows">
        <span>排版密度</span>
        <div class="inline-flex rounded-xl border border-nexus-border bg-nexus-elevated p-0.5">
          <button
            type="button"
            class="rounded-lg px-2.5 py-1 text-[11px] font-medium transition"
            :aria-pressed="ui.density === 'comfortable'"
            :class="
              ui.density === 'comfortable'
                ? 'bg-nexus-surface text-nexus-text shadow-sm'
                : 'text-nexus-muted hover:text-nexus-text'
            "
            @click="ui.density = 'comfortable'"
          >
            舒适标准
          </button>
          <button
            type="button"
            class="rounded-lg px-2.5 py-1 text-[11px] font-medium transition"
            :aria-pressed="ui.density === 'compact'"
            :class="
              ui.density === 'compact'
                ? 'bg-nexus-surface text-nexus-text shadow-sm'
                : 'text-nexus-muted hover:text-nexus-text'
            "
            @click="ui.density = 'compact'"
          >
            高密紧凑
          </button>
        </div>
        <span>界面主题</span>
        <div class="inline-flex rounded-xl border border-nexus-border bg-nexus-elevated p-0.5">
          <button
            type="button"
            class="inline-flex items-center gap-1 rounded-lg px-2.5 py-1 text-[11px] font-medium transition"
            :aria-pressed="!ui.darkMode"
            :class="
              !ui.darkMode
                ? 'bg-nexus-surface text-nexus-text shadow-sm'
                : 'text-nexus-muted hover:text-nexus-text'
            "
            @click="ui.darkMode = false"
          >
            <Sun class="h-3.5 w-3.5 text-amber-500" />
            云瓷浅色
          </button>
          <button
            type="button"
            class="inline-flex items-center gap-1 rounded-lg px-2.5 py-1 text-[11px] font-medium transition"
            :aria-pressed="ui.darkMode"
            :class="
              ui.darkMode
                ? 'bg-nexus-surface text-nexus-text shadow-sm'
                : 'text-nexus-muted hover:text-nexus-text'
            "
            @click="ui.darkMode = true"
          >
            <Moon class="h-3.5 w-3.5 text-indigo-400" />
            黑曜石
          </button>
        </div>
        <span>文字大小</span>
        <div class="inline-flex rounded-xl border border-nexus-border bg-nexus-elevated p-0.5">
          <button
            v-for="preset in FONT_SCALE_PRESETS"
            :key="preset.value"
            type="button"
            :title="preset.desc"
            class="num-tabular rounded-lg px-2 py-1 text-[11px] font-medium transition"
            :aria-pressed="ui.fontScale === preset.value"
            :class="
              ui.fontScale === preset.value
                ? 'bg-nexus-surface text-blue-600 shadow-sm dark:text-blue-400'
                : 'text-nexus-muted hover:text-nexus-text'
            "
            @click="ui.setFontScale(preset.value)"
          >
            {{ preset.value }}%
          </button>
        </div>
      </div>
    </section>

    <section class="nexus-card status-panel flex flex-wrap items-center justify-between gap-4 p-4 sm:p-5 lg:col-span-2">
      <div class="flex min-w-0 items-center gap-3.5">
        <div
          class="nexus-display flex size-14 shrink-0 items-center justify-center rounded-full border-2 text-xl font-semibold"
          :class="
            preflightScore === null
              ? 'border-nexus-border bg-nexus-elevated text-nexus-muted'
              : preflightScore >= 85
                ? 'border-emerald-500/40 bg-emerald-500/12 text-emerald-600 dark:text-emerald-300'
                : preflightScore >= 60
                  ? 'border-amber-500/40 bg-amber-500/12 text-amber-600 dark:text-amber-300'
                  : 'border-rose-500/40 bg-rose-500/12 text-rose-600 dark:text-rose-300'
          "
        >
          {{ preflightScore ?? "--" }}
        </div>
        <div class="min-w-0">
          <div class="flex flex-wrap items-center gap-2">
            <h3 class="text-sm font-semibold text-nexus-text">关于与运行状态</h3>
            <StatusBadge
              :label="
                preflightScore === null
                  ? (preflightQuery.isError.value ? '读取失败' : '读取中')
                  : preflightScore >= 85
                    ? '基线优秀'
                    : preflightScore >= 60
                      ? '建议关注'
                      : '存在隐患'
              "
              :tone="
                preflightScore === null
                  ? 'neutral'
                  : preflightScore >= 85
                    ? 'success'
                    : preflightScore >= 60
                      ? 'warning'
                      : 'danger'
              "
              size="xs"
              dot
            />
          </div>
          <div class="num-tabular mt-1 flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-nexus-secondary">
            <span>本地库体积：{{ formatBytes(preflightQuery.data.value?.db_size_bytes) }}</span>
            <span>活跃会话：{{ preflightQuery.data.value?.active_sessions_count ?? "--" }} 台</span>
            <span>锁定来源：{{ preflightQuery.data.value?.locked_sources_count ?? "--" }} 个</span>
            <button
              v-if="(preflightQuery.data.value?.expiring_soon_cu ?? 0) > 0"
              type="button"
              class="num-tabular inline-flex items-center gap-1 rounded-full border border-amber-500/40 bg-amber-500/12 px-2 py-[1px] font-medium text-amber-800 transition hover:bg-amber-500/20 dark:text-amber-300"
              title="点击查看 14 天内额度即将到期的账号"
              @click="router.push('/accounts?filter=expiring')"
            >
              临期算力：{{ preflightQuery.data.value?.expiring_soon_cu?.toFixed(1) }} 计算单元 →
            </button>
          </div>
        </div>
      </div>
      <div class="flex flex-wrap items-center gap-2 text-xs">
        <button type="button" class="nexus-btn-secondary py-1.5" @click="ui.openReverseProxyBuilder()">
          <Globe class="h-3.5 w-3.5 text-indigo-500" />
          反代配置器
        </button>
        <button
          type="button"
          :disabled="onboardingWrites > 0"
          class="nexus-btn-secondary py-2"
          @click="!onboardingWrites && restoreOnboardingMutation.mutate()"
        >
          <Compass class="h-3.5 w-3.5 text-blue-500" />
          {{ restoreOnboardingMutation.isPending.value ? "恢复中..." : "重新展示新手引导进度条" }}
        </button>

        <button type="button" class="nexus-btn-primary py-1.5" @click="ui.openHealthCheck()">
          <Activity class="h-3.5 w-3.5" />
          打开全项体检
        </button>
      </div>
    </section>
    <SoftwareUpdatePanel class="lg:col-span-2" />
  </div>
</template>

<style scoped>
.general-panels { display: grid; gap: 1rem; grid-template-columns: minmax(0, 1fr); }
.appearance-panel { container-type: inline-size; display: flex; flex-direction: column; }
.preference-rows {
  display: grid;
  flex: 1;
  grid-template-columns: minmax(max-content, .64fr) minmax(0, 1fr);
  align-content: space-evenly;
  align-items: center;
  gap: 12px 16px;
  color: var(--nexus-secondary);
  font-size: var(--panel-caption);
  font-weight: 500;
}
.preference-rows > div {
  justify-self: stretch;
  gap: 2px;
  padding: 3px;
  border-radius: 12px;
}
.preference-rows button {
  flex: 1;
  justify-content: center;
  min-height: var(--nexus-control-size);
  min-width: 0;
  white-space: nowrap;
  padding-inline: 6px;
}
.preference-rows button[aria-pressed="true"] {
  color: var(--nexus-accent);
  font-weight: 600;
  box-shadow: inset 0 0 0 1px rgb(var(--nexus-accent-rgb) / .24), 0 1px 3px var(--nexus-border);
}
@media (min-width: 1024px) {
  .general-panels { grid-template-columns: repeat(2, minmax(0, 1fr)); }
}
@container (max-width: 415px) {
  .preference-rows { grid-template-columns: max-content minmax(0, 1fr); column-gap: 12px; }
  .preference-rows button { padding-inline: 3px; }
}
@container (max-width: 307px) {
  .preference-rows { grid-template-columns: minmax(0, 1fr); row-gap: 8px; }
}
@media (max-width: 639px) {
  .status-panel > div:last-child, .status-panel button { flex: 1 1 auto; }
}
</style>
