<script setup lang="ts">
import { computed, defineAsyncComponent } from "vue";
import { useRoute, useRouter } from "vue-router";
import { ArchiveRestore, Bell, Cpu, Globe, Network, Settings, ShieldCheck } from "lucide-vue-next";
import { handleTabListKeydown } from "@/shared/utils/useTabKeyboard";
import { provideSettingsDraft } from "./useSettingsDraft";

const GeneralSettingsPanel = defineAsyncComponent(() => import("./GeneralSettingsPanel.vue"));
const SecuritySessionsPanel = defineAsyncComponent(() => import("./SecuritySessionsPanel.vue"));
const GatewayMcpPanel = defineAsyncComponent(() => import("./GatewayMcpPanel.vue"));
const ComputeSettingsPanel = defineAsyncComponent(() => import("./ComputeSettingsPanel.vue"));
const ProxySettingsPanel = defineAsyncComponent(() => import("./ProxySettingsPanel.vue"));
const AlertsSettingsPanel = defineAsyncComponent(() => import("./AlertsSettingsPanel.vue"));
const BackupMigrationPanel = defineAsyncComponent(() => import("./BackupMigrationPanel.vue"));
const AccountTransferPanel = defineAsyncComponent(() => import("./AccountTransferPanel.vue"));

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

function switchTab(next: SettingsTab) {
  if (activeTab.value === next) return;
  const query = { ...route.query };
  if (next === "general") delete query.tab;
  else query.tab = next;
  void router.replace({ query, hash: route.hash });
}
</script>

<template>
  <div class="space-y-4">
    <div role="tablist" aria-label="系统设置功能分组"
      class="nexus-card grid grid-cols-2 gap-1 p-1 text-xs sm:grid-cols-4 xl:grid-cols-7">
      <button v-for="tab in tabs" :id="`settings-tab-${tab.key}`" :key="tab.key" type="button" role="tab"
        :aria-selected="activeTab === tab.key" :aria-controls="`settings-panel-${tab.key}`"
        :tabindex="activeTab === tab.key ? 0 : -1"
        class="inline-flex min-h-10 items-center justify-center gap-2 rounded-lg px-2 py-2 font-medium transition"
        :class="activeTab === tab.key
          ? 'bg-gradient-to-b from-blue-600 to-indigo-600 text-white shadow-sm'
          : 'text-nexus-muted hover:bg-nexus-elevated hover:text-nexus-text'"
        @click="switchTab(tab.key)" @keydown="handleTabListKeydown($event, tabKeys, activeTab, switchTab)">
        <component :is="tab.icon" class="h-4 w-4 shrink-0" />
        {{ tab.label }}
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
