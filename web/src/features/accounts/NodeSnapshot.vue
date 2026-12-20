<script setup lang="ts">
import { triggerBlobDownload } from "@/shared/utils/download";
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
  refreshBeforeExport?: (nodeId: string) => Promise<{ models: string[]; observedAt: number } | null>;
}>();
const input = ref<HTMLInputElement>();
const exporting = ref(false);
const ui = useUiStore();
const current = computed(() => props.receiving ? remoteNodeSummary(props.node, props.nowMs) : null);

async function save() {
  if (exporting.value) return;
  exporting.value = true;
  try {
    let models = props.models;
    let capturedAt = props.observedAt;
    const now = Date.now();
    const start = nodeStartInfo(props.node, now);
    const stale = !capturedAt || now - capturedAt > 15_000 || (start.exact && start.at !== null && start.at > capturedAt);
    if (stale && props.refreshBeforeExport) {
      const fresh = await props.refreshBeforeExport(props.node.id);
      if (fresh) {
        models = fresh.models;
        capturedAt = fresh.observedAt;
      }
    }
    const exportNow = Date.now();
    if (start.exact && start.at !== null && capturedAt < start.at && start.at <= exportNow + 60_000) {
      capturedAt = Math.min(exportNow + 60_000, Math.max(capturedAt, start.at));
    }
    const snapshot = await exportSnapshot(props.node, models, start.exact ? start.at : null, capturedAt);
    triggerBlobDownload(new Blob([JSON.stringify(snapshot)], { type: "application/json" }),
      "显卡快照-" + snapshot.capturedAt + ".json", 10000);
  } catch (err) {
    ui.notify("error", "快照导出失败", err instanceof Error ? err.message : "");
  } finally {
    exporting.value = false;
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
  <button v-else-if="node.colab_endpoint" type="button" :disabled="(!observedAt && !refreshBeforeExport) || exporting" class="export"
    title="供另一台控制台查看这张卡的模型名和开卡时间，不包含账号或密钥" @click="save">
    <Download />{{ exporting ? "正在核对最新状态…" : "导出显卡快照" }}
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
