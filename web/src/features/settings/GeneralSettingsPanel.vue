<script setup lang="ts">
import { formatBytes } from "@/shared/utils/format";
import { normalizePreflightScore, resolvePreflightGrade } from "@/shared/utils/preflightGrade";
import { computed } from "vue";
import { useRouter } from "vue-router";
import { useIsMutating, useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import { Activity, Compass, Database, Globe, LockKeyhole, Monitor, Moon, RefreshCw, Rows2, Rows3, SlidersHorizontal, Sun } from "lucide-vue-next";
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
  queryFn: ({ signal }) => apiFetch<components["schemas"]["PreflightReportOut"]>("/api/system/preflight", { signal }),
  staleTime: 30_000
});

const preflightScore = computed(() => normalizePreflightScore(preflightQuery.data.value?.ready_score));
const preflightGrade = computed(() => (preflightScore.value === null ? null : resolvePreflightGrade(preflightScore.value)));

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
      <div class="site-title">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <label for="settings-site-title">控制台站点名称</label>
          <span class="num-tabular text-xs text-nexus-muted">{{ form.site_title?.length ?? 0 }} / 40</span>
        </div>
        <input id="settings-site-title" v-model="form.site_title" type="text" maxlength="40" placeholder="例如：星穹算力台" class="nexus-input mt-2" />
      </div>
      <label class="setting-toggle">
        <input
          v-model="form.privacy_mask_default"
          type="checkbox"
          class="setting-switch"
        />
        <span>
          <strong>默认开启录屏与演示隐私打码</strong>
          <span>自动脱敏展示邮箱、账号别名、节点地址、代理与回调链接。</span>
        </span>
      </label>
      <div v-if="ui.hasManualPrivacy" class="flex flex-wrap items-center justify-between gap-2 text-xs text-nexus-muted">
        <span>本浏览器已单独{{ ui.privacyMask ? "开启" : "关闭" }}隐私打码。</span>
        <button type="button" class="nexus-btn-secondary py-1" @click="ui.setPrivacyPreference(null)">跟随站点默认</button>
      </div>
    </SettingsDraftForm>

    <section class="nexus-card appearance-panel min-w-0 space-y-4 p-4 text-xs sm:p-5">
      <div class="panel-heading flex flex-wrap items-center justify-between gap-2">
        <div class="setting-title">
          <span class="setting-mark appearance"><SlidersHorizontal aria-hidden="true" /></span>
          <h3 class="text-base font-semibold text-nexus-text">外观、字号与排版密度</h3>
        </div>
        <span class="preference-hint">本机即时生效</span>
      </div>
      <div class="preference-rows">
        <span id="preference-density">排版密度</span>
        <div role="group" aria-labelledby="preference-density">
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
            <Rows2 aria-hidden="true" />舒适标准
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
            <Rows3 aria-hidden="true" />高密紧凑
          </button>
        </div>
        <span id="preference-theme">界面主题</span>
        <div role="group" aria-labelledby="preference-theme">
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
        <span id="preference-size">文字大小</span>
        <div role="group" aria-labelledby="preference-size">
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

    <section class="nexus-card status-panel lg:col-span-2">
      <div class="status-readings">
        <div class="score-tile">
          <div class="score-gauge nexus-display" :class="preflightGrade?.gaugeClass || ''"
            :style="{ '--score': (preflightScore ?? 0) + '%' }" :aria-label="preflightScore === null ? '尚无体检评分' : '体检评分 ' + preflightScore">
            <strong>{{ preflightScore ?? "—" }}</strong>
          </div>
          <div>
            <h3 class="font-semibold">关于与运行状态</h3>
            <span>系统体检评分</span>
          </div>
        </div>
        <div class="status-content">
          <div class="flex flex-wrap items-center gap-2">
            <StatusBadge
              :label="
                preflightGrade
                  ? preflightGrade.shortLabel
                  : preflightQuery.isError.value
                    ? '读取失败'
                    : '读取中'
              "
              :tone="
                preflightGrade
                  ? preflightGrade.badgeTone
                  : preflightQuery.isError.value
                    ? 'danger'
                    : 'neutral'
              "
              size="xs"
              dot
            />
            <button
              v-if="preflightQuery.isError.value"
              type="button"
              :disabled="preflightQuery.isFetching.value"
              class="inline-flex items-center gap-1 rounded-full border border-rose-500/35 bg-rose-500/10 px-2.5 py-0.5 text-[11px] font-medium text-rose-700 transition hover:bg-rose-500/20 disabled:opacity-50 dark:text-rose-300"
              @click="void preflightQuery.refetch()"
            >
              <RefreshCw class="h-3 w-3" :class="{ 'motion-safe:animate-spin': preflightQuery.isFetching.value }" />
              {{ preflightQuery.isFetching.value ? "重试中..." : "重试体检" }}
            </button>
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
          <dl class="status-figures num-tabular">
            <div><dt><Database aria-hidden="true" />本地库体积</dt><dd>{{ formatBytes(preflightQuery.data.value?.db_size_bytes) }}</dd></div>
            <div><dt><Monitor aria-hidden="true" />活跃会话</dt><dd>{{ preflightQuery.data.value?.active_sessions_count ?? "—" }} 台</dd></div>
            <div><dt><LockKeyhole aria-hidden="true" />锁定来源</dt><dd>{{ preflightQuery.data.value?.locked_sources_count ?? "—" }} 个</dd></div>
          </dl>
        </div>
      </div>
      <div class="status-actions">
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
.general-panels { display: grid; gap: var(--nexus-section-gap); grid-template-columns: minmax(0, 1fr); }
.site-title label { color: var(--nexus-text); font-weight: 600; }
.appearance-panel { container: preferences / inline-size; display: flex; flex-direction: column; }
.preference-hint { color: var(--nexus-muted); font-size: var(--panel-small); }
.preference-rows {
  display: grid;
  flex: 1;
  grid-template-columns: max-content minmax(0, 1fr);
  align-content: space-evenly;
  align-items: center;
  gap: .875rem 1.375rem;
  color: var(--nexus-secondary);
  font-size: var(--panel-caption);
  font-weight: 550;
}
.preference-rows > div {
  display: grid;
  grid-auto-flow: column;
  grid-auto-columns: minmax(0,1fr);
  align-items: stretch;
  background: var(--nexus-bg);
  border: 1px solid var(--nexus-border);
  gap: .1875rem;
  padding: .1875rem;
  border-radius: .75rem;
}
.preference-rows button {
  display: flex;
  align-items: center;
  justify-content: center;
  gap: .375rem;
  font-size: var(--panel-small);
  min-height: var(--nexus-control-size);
  min-width: 0;
  text-align: center;
  color: var(--nexus-secondary);
  padding-inline: .25rem;
}
.preference-rows button svg { width: 1.15em; height: 1.15em; flex: none; }
.preference-rows button:hover { color: var(--nexus-accent); }
.preference-rows button[aria-pressed="true"] {
  color: var(--nexus-accent);
  background-color: var(--nexus-surface);
  font-weight: 650;
  box-shadow: inset 0 0 0 1px rgb(var(--nexus-accent-rgb) / .24), 0 1px 3px var(--nexus-border);
}
.status-panel {
  display: grid;
  grid-template-columns: minmax(0,1fr) auto;
  align-items: center;
  gap: var(--panel-gutter);
}
.status-readings {
  display: grid;
  grid-template-columns: minmax(13rem,1fr) minmax(0,1.6fr);
  align-items: stretch;
  gap: var(--panel-gutter);
  min-width: 0;
}
.score-tile {
  display: flex;
  align-items: center;
  gap: .75rem;
  color: white;
  padding: .875rem;
  border-radius: .875rem;
  background:
    radial-gradient(circle at 100% 0%, rgb(95 183 255 / .48), transparent 54%),
    linear-gradient(110deg,#102d61,#174fc2);
}
.score-tile h3 { color: white; }
.score-tile span { color: #dcecff; font-size: var(--panel-small); }
.score-gauge {
  --tone: #5ff0c4;
  display: grid;
  place-items: center;
  color: white;
  width: 4.125rem;
  aspect-ratio: 1;
  flex: none;
  border-radius: 50%;
  background: conic-gradient(var(--tone) var(--score), #ffffff2e var(--score));
  padding: .3125rem;
}
.score-gauge.good { --tone: #7dd3fc; }
.score-gauge.warning { --tone: #ffcb76; }
.score-gauge.danger { --tone: #ff8ea6; }
.score-gauge strong {
  display: grid;
  place-items: center;
  border-radius: inherit;
  background: #143778;
  width: 100%;
  height: 100%;
  font-weight: 650;
  font-size: calc(1.25rem * var(--nexus-font-scale));
}
.status-content { align-self: center; min-width: 0; display: grid; gap: .5rem; }
.status-figures {
  display: grid;
  grid-template-columns: 1.25fr 1fr 1fr;
  gap: .75rem;
}
.status-figures > div { min-width: 0; }
.status-figures > div + div { padding-inline-start: .75rem; border-inline-start: 1px solid var(--nexus-border); }
.status-figures dt {
  display: flex;
  gap: .25rem;
  align-items: center;
  font-size: var(--panel-small);
  color: var(--nexus-secondary);
  font-family: var(--nexus-sans, inherit);
}
.status-figures dt svg { width: 1.125em; height: 1.125em; color: var(--nexus-accent); flex: none; }
.status-figures dd { margin-top: .25rem; font-size: calc(.9375rem * var(--nexus-font-scale)); font-weight: 650; color: var(--nexus-text); }
.status-actions { display: flex; flex-wrap: wrap; align-items: center; justify-content: end; gap: .5rem; font-size: var(--panel-small); }
.status-actions button { white-space: normal; text-wrap: balance; }
@media (min-width: 1024px) {
  .general-panels { grid-template-columns: repeat(2, minmax(0, 1fr)); }
}
@container preferences (max-width: 25rem) {
  .preference-rows { grid-template-columns: minmax(0,1fr); gap: .5rem; }
}
@container preferences (max-width: 18rem) {
  .preference-rows > div:last-child { grid-auto-flow: row; grid-template-columns: repeat(2,minmax(0,1fr)); }
}
@container settings (max-width: 78rem) {
  .status-panel { grid-template-columns: minmax(0,1fr); }
  .status-actions { padding-top: .875rem; border-top: 1px solid var(--nexus-border); }
}
@container settings (max-width: 43rem) {
  .status-readings { grid-template-columns: minmax(0,1fr); }
  .status-figures dt svg { display: none; }
  .score-tile { padding: .625rem .75rem; }
  .score-gauge { width: 3.625rem; }
  .status-actions button { flex: 1 1 auto; }
}
@container settings (max-width: 23rem) {
  .status-figures { grid-template-columns: minmax(0,1fr); gap: .375rem; }
  .status-figures > div { display: flex; flex-wrap: wrap; justify-content: space-between; align-items: baseline; gap: .375rem; }
  .status-figures > div + div { padding: 0; border: 0; }
  .status-figures dt svg { display: block; }
  .status-figures dd { margin: 0; }
}
</style>
