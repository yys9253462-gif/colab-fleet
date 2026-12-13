<script setup lang="ts">
import { lazyModule } from "@/shared/lazyModule";
import { computed, defineAsyncComponent, watchPostEffect } from "vue";
import { useRoute, useRouter } from "vue-router";
import { ArchiveRestore, Bell, Cpu, Globe, Network, Settings, ShieldCheck } from "lucide-vue-next";
import { handleTabListKeydown } from "@/shared/utils/useTabKeyboard";
import { provideSettingsDraft } from "./useSettingsDraft";
import "./settingsControls.css";

const GeneralSettingsPanel = defineAsyncComponent(lazyModule("GeneralSettingsPanel", () => import("./GeneralSettingsPanel.vue")));
const SecuritySessionsPanel = defineAsyncComponent(lazyModule("SecuritySessionsPanel", () => import("./SecuritySessionsPanel.vue")));
const GatewayMcpPanel = defineAsyncComponent(lazyModule("GatewayMcpPanel", () => import("./GatewayMcpPanel.vue")));
const ComputeSettingsPanel = defineAsyncComponent(lazyModule("ComputeSettingsPanel", () => import("./ComputeSettingsPanel.vue")));
const ProxySettingsPanel = defineAsyncComponent(lazyModule("ProxySettingsPanel", () => import("./ProxySettingsPanel.vue")));
const AlertsSettingsPanel = defineAsyncComponent(lazyModule("AlertsSettingsPanel", () => import("./AlertsSettingsPanel.vue")));
const BackupMigrationPanel = defineAsyncComponent(lazyModule("BackupMigrationPanel", () => import("./BackupMigrationPanel.vue")));
const AccountTransferPanel = defineAsyncComponent(lazyModule("AccountTransferPanel", () => import("./AccountTransferPanel.vue")));

const tabs = [
  { key: "general", label: "常规与关于", icon: Settings },
  { key: "security", label: "口令与会话", icon: ShieldCheck },
  { key: "gateway", label: "网关", icon: Network },
  { key: "compute", label: "显卡与保活", icon: Cpu },
  { key: "proxy", label: "代理", icon: Globe },
  { key: "alerts", label: "告警通知", icon: Bell },
  { key: "backup", label: "备份与迁移", icon: ArchiveRestore }
] as const;
type SettingsTab = (typeof tabs)[number]["key"];
const tabKeys = tabs.map(tab => tab.key);
const route = useRoute();
const router = useRouter();
const activeTab = computed(() => tabs.find(tab => tab.key === route.query.tab)?.key ?? "general");
provideSettingsDraft(computed(() => ["general", "compute", "proxy"].includes(activeTab.value)));

// 从深链进入或使用键盘切换时，只移动分组栏，保留页面滚动位置。
watchPostEffect(() => {
  const active = document.getElementById(`settings-tab-${activeTab.value}`);
  const list = active?.parentElement;
  if (!active || !list || list.scrollWidth <= list.clientWidth) return;
  const item = active.getBoundingClientRect();
  const bounds = list.getBoundingClientRect();
  if (item.left < bounds.left || item.right > bounds.right) {
    list.scrollLeft += item.left - bounds.left - (bounds.width - item.width) / 2;
  }
});

function switchTab(next: SettingsTab) {
  if (activeTab.value === next) return;
  const query = { ...route.query };
  if (next === "general") delete query.tab;
  else query.tab = next;
  void router.replace({ query, hash: route.hash });
}
</script>

<template>
  <div class="settings-page">
    <div role="tablist" aria-label="系统设置功能分组"
      class="settings-tabs nexus-card">
      <button v-for="tab in tabs" :id="`settings-tab-${tab.key}`" :key="tab.key" type="button" role="tab"
        :aria-selected="activeTab === tab.key" :aria-controls="`settings-panel-${tab.key}`"
        :tabindex="activeTab === tab.key ? 0 : -1"
        class="settings-tab"
        @click="switchTab(tab.key)" @keydown="handleTabListKeydown($event, tabKeys, activeTab, switchTab)">
        <span class="tab-symbol" aria-hidden="true"><component :is="tab.icon" /></span>
        <span>{{ tab.label }}</span>
      </button>
    </div>
    <div :id="`settings-panel-${activeTab}`" role="tabpanel" :aria-labelledby="`settings-tab-${activeTab}`" class="min-w-0">
      <GeneralSettingsPanel v-if="activeTab === 'general'" />
      <SecuritySessionsPanel v-else-if="activeTab === 'security'" />
      <div v-else-if="activeTab === 'gateway'" class="space-y-4">
        <GatewayMcpPanel />
        <button type="button" class="nexus-btn-secondary" @click="switchTab('proxy')">
          <Globe class="h-3.5 w-3.5" />打开反代配置器
        </button>
      </div>
      <ComputeSettingsPanel v-else-if="activeTab === 'compute'" />
      <ProxySettingsPanel v-else-if="activeTab === 'proxy'" />
      <AlertsSettingsPanel v-else-if="activeTab === 'alerts'" />
      <div v-else class="space-y-5">
        <BackupMigrationPanel />
        <AccountTransferPanel />
      </div>
    </div>
  </div>
</template>

<style scoped>
.settings-page {
  --panel-gutter: clamp(14px, 1.5vw, 22px);
  --panel-caption: calc(.8125rem * var(--nexus-font-scale));
  --panel-small: calc(.75rem * var(--nexus-font-scale));
  container: settings / inline-size;
  display: grid;
  align-items: start;
  grid-template-columns: minmax(0, 1fr);
  gap: var(--nexus-section-gap);
  min-width: 0;
}
.settings-tabs {
  display: grid;
  grid-template-columns: repeat(7, minmax(0, 1fr));
  align-items: stretch;
  gap: .375rem;
  padding: .5rem;
  min-width: 0;
}
.settings-tabs button {
  display: flex;
  align-items: center;
  justify-content: center;
  gap: .5rem;
  padding: .375rem .25rem;
  min-height: 2.875rem;
  min-width: 0;
  border-radius: .75rem;
  font-weight: 550;
  font-size: var(--panel-caption);
  color: var(--nexus-secondary);
  line-height: 1.35;
  text-wrap: balance;
  overflow-wrap: anywhere;
}
.tab-symbol {
  display: grid;
  place-items: center;
  flex-shrink: 0;
  width: 1.875rem;
  height: 1.875rem;
  border-radius: .625rem;
  color: var(--nexus-accent);
  background: var(--nexus-accent-soft);
}
.tab-symbol svg { width: 1.125rem; height: 1.125rem; }
.settings-tabs button:hover { color: var(--nexus-accent); background: var(--nexus-accent-soft); }
.settings-tabs button[aria-selected="true"] {
  background: linear-gradient(125deg, #143e98, #275fe2);
  color: white;
  font-weight: 600;
  box-shadow: var(--nexus-shadow-glow);
}
.settings-tabs [aria-selected="true"] .tab-symbol { background: rgb(255 255 255 / .15); color: white; }
.settings-tabs button:focus-visible { outline-color: var(--nexus-accent); }
.settings-page :deep(section.nexus-card) {
  min-inline-size: 0;
  padding: var(--panel-gutter);
  overflow-wrap: anywhere;
}
.settings-page :deep(section.nexus-card h3) {
  font-size: calc(1rem * var(--nexus-font-scale));
  line-height: 1.45;
  text-wrap: pretty;
}
.settings-page :deep(.panel-heading) {
  padding-bottom: .875rem;
  border-bottom: 1px solid var(--nexus-border);
  row-gap: .75rem;
}
.settings-page :deep(.panel-heading svg:first-child:not(button svg)) {
  flex-shrink: 0;
  width: 1.125rem;
  height: 1.125rem;
  color: var(--nexus-accent);
}
.settings-page :deep(.nexus-card :is(.nexus-input, .nexus-select, label, p.text-xs)) {
  font-size: var(--panel-caption);
  line-height: 1.6;
}
.settings-page :deep(.num-tabular:not(.font-mono)) {
  font-family: var(--nexus-display);
  font-variant-numeric: tabular-nums;
}
.settings-page :deep(input[type="checkbox"]) { accent-color: var(--nexus-primary); }
.settings-page :deep(thead th) {
  font-weight: 600;
  white-space: nowrap;
  color: var(--nexus-secondary);
  background: var(--nexus-elevated);
}
.settings-page :deep(tbody tr:hover) { background: var(--nexus-accent-soft); }
.settings-page :deep(details[open]) { background: rgb(var(--nexus-elevated-rgb) / .4); }
@media (prefers-reduced-motion: no-preference) {
  .settings-tabs button { transition: color var(--nexus-speed), background-color var(--nexus-speed); }
}
@container settings (max-width: 60rem) {
  .settings-tabs { gap: .25rem; padding: .375rem; }
  .settings-tabs button { flex-direction: column; gap: .25rem; font-size: var(--panel-small); }
  .tab-symbol { width: 1.5rem; height: 1.5rem; }
}
@container settings (max-width: 43rem) {
  .settings-tabs { grid-template-columns: repeat(12, minmax(0, 1fr)); }
  .settings-tabs button { grid-column: span 3; padding-inline: .125rem; }
  .settings-tabs button:nth-child(n+5) { grid-column: span 4; }
}
@media (max-width: 639px), (pointer: coarse) {
  .settings-page :deep(.nexus-card button:not(.absolute)) { min-height: 44px; }
  .settings-page :deep(.nexus-card .panel-heading > div) { flex-wrap: wrap; }
  .settings-page :deep(.nexus-card .panel-heading button) { flex-grow: 1; }
}
</style>
