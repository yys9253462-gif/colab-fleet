<script setup lang="ts">
import { computed, ref } from "vue";
import { Download, FileUp, X } from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatShortTime } from "@/shared/utils/format";
import { exportSnapshot, importSnapshot, remoteNodeSummary, removeSnapshot } from "./remoteNode";
import { nodeStartInfo } from "./nodeRelease";

const props = defineProps<{
  node: components["schemas"]["PoolNodeOut"];
  models: string[];
  receiving: boolean;
  nowMs: number;
  observedAt: number;
}>();
const input = ref<HTMLInputElement>();
const ui = useUiStore();
const current = computed(() => props.receiving ? remoteNodeSummary(props.node, props.nowMs) : null);

async function save() {
  try {
    const start = nodeStartInfo(props.node, Date.now());
    const snapshot = await exportSnapshot(props.node, props.models, start.exact ? start.at : null, props.observedAt);
    const link = document.createElement("a");
    link.href = URL.createObjectURL(new Blob([JSON.stringify(snapshot)], { type: "application/json" }));
    link.download = "显卡快照-" + snapshot.capturedAt + ".json";
    link.click();
    setTimeout(() => URL.revokeObjectURL(link.href), 10000);
  } catch (err) {
    ui.notify("error", "快照导出失败", err instanceof Error ? err.message : "");
  }
}

async function load(event: Event) {
  const el = event.target as HTMLInputElement;
  const file = el.files?.[0];
  el.value = "";
  if (!file) return;
  try {
    await importSnapshot(props.node, file);
    ui.notify("success", "已导入显卡快照", "仅在当前标签页展示，不会接管原面板的模型。");
  } catch (err) {
    ui.notify("error", "快照导入失败", err instanceof Error ? err.message : "");
  }
}
</script>

<template>
  <div v-if="receiving" class="remote">
    <div v-if="current" class="snapshot">
      <strong v-for="(name, i) in current.models" :key="i">{{ name }}</strong>
      <span v-if="!current.models.length">{{ current.automatic ? "未检测到模型服务" : "原面板当时没有活跃的部署记录" }}</span>
      <span v-if="current.automatic" class="synced">自动同步 · {{ formatShortTime(current.capturedAt) }} · 只读</span>
      <template v-else>
        <span>原面板快照 · {{ formatShortTime(current.capturedAt) }} · 非实时</span>
        <button type="button" aria-label="移除快照" title="移除快照" @click="removeSnapshot(node)"><X /></button>
      </template>
    </div>
    <template v-else>
      <strong>远端模型待核实</strong>
      <span>面板会自动核对云端实例，暂时无法确认时请勿重复部署。</span>
    </template>
    <template v-if="!current?.automatic && node.colab_endpoint">
      <input ref="input" type="file" hidden accept=".json,application/json" @change="load" />
      <button type="button" title="自动核对暂不可用时，可用原面板快照辅助查看" @click="input?.click()">
        <FileUp />{{ current ? "更新快照" : "导入显卡快照" }}
      </button>
    </template>
  </div>
  <button v-else-if="node.colab_endpoint" type="button" :disabled="!observedAt" class="export"
    title="供另一台控制台查看这张卡的模型名和开卡时间，不包含账号或密钥" @click="save">
    <Download />导出显卡快照
  </button>
</template>

<style scoped>
.remote, .snapshot { display: flex; flex-wrap: wrap; align-items: center; gap: .375rem .75rem; min-width: 0; }
.remote { flex: 1 1 15rem; color: var(--nexus-muted); padding-block: .25rem; }
.synced { color: var(--nexus-accent); padding: .2rem .5rem; border-radius: .5rem; background: var(--nexus-accent-soft); }
strong { color: var(--nexus-text); overflow-wrap: anywhere; }
button {
  display: inline-flex; align-items: center; gap: .25rem; min-height: 2rem; color: var(--nexus-accent);
  border-radius: .4rem; font-size: var(--gpu-label); font-weight: 600;
}
.export { margin-left: auto; white-space: nowrap; }
button:hover { text-decoration: underline; }
button:disabled { opacity: .55; }
button svg { width: .875rem; height: .875rem; }
</style>
