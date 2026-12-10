<script setup lang="ts">
// 一键重置显卡节点到纯净状态：下线全部模型、结束推理进程释放显存、清理部署脚本与日志，可选删除模型权重缓存。
import { computed, ref, watch } from "vue";
import { RotateCcw } from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import { apiFetch } from "@/shared/api/client";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import { useUiStore } from "@/shared/stores/uiStore";

type PoolNodeOut = components["schemas"]["PoolNodeOut"];
type NodeResetResponse = components["schemas"]["NodeResetResponse"];

const props = defineProps<{
  open: boolean;
  node: PoolNodeOut | null;
  /** 该节点上正在运行的模型名称，用于提醒将被下线的内容 */
  deploymentNames: string[];
}>();

const emit = defineEmits<{
  (e: "update:open", v: boolean): void;
  (e: "done", res: NodeResetResponse): void;
}>();

const ui = useUiStore();
const clearCache = ref(false);
const busy = ref(false);
const isSSH = computed(() => props.node?.source_type === "ssh");

watch(
  () => props.open,
  (v) => {
    if (v) clearCache.value = false;
  }
);

async function confirmReset(): Promise<void> {
  if (!props.node || busy.value) return;
  busy.value = true;
  try {
    const res = await apiFetch<NodeResetResponse>(`/api/recipes/nodes/${encodeURIComponent(props.node.id)}/reset`, {
      method: "POST",
      body: { clear_cache: clearCache.value },
      timeoutMs: 3 * 60_000
    });
    const vram =
      res.vram_used_gb != null && res.vram_total_gb != null ? `显存 ${res.vram_used_gb} / ${res.vram_total_gb} GB` : "";
    ui.notify("success", res.message || "显卡已重置", vram);
    emit("done", res);
    emit("update:open", false);
  } catch (err) {
    ui.notify("error", "重置显卡失败", err instanceof Error ? err.message : "");
  } finally {
    busy.value = false;
  }
}
</script>

<template>
  <ModalDialog
    :open="open"
    title="一键重置显卡"
    :subtitle="node ? `${node.name}（${node.gpu_type}）` : ''"
    size="md"
    :busy="busy"
    @update:open="emit('update:open', $event)"
  >
    <div class="space-y-3 text-xs leading-relaxed text-nexus-text">
      <p>把这张卡恢复到刚抢到时的纯净状态，云端运行时保留，保活与计费不受影响：</p>
      <ul class="list-disc space-y-1 pl-5 text-nexus-muted">
        <li>
          下线这张卡上的全部模型部署，并停用它们的专属网关密钥
          <span v-if="deploymentNames.length > 0" class="font-medium text-rose-600 dark:text-rose-400">
            （将下线：{{ deploymentNames.join("、") }}）
          </span>
        </li>
        <li v-if="isSSH">结束本站拉起的推理进程，自有主机上你自己的其他显卡任务不会被结束</li>
        <li v-else>结束全部推理进程与其他占用显存的计算进程，释放显存</li>
        <li>删除部署脚本、推理日志与临时文件</li>
      </ul>
      <label class="flex cursor-pointer items-start gap-2 rounded-lg border border-nexus-border bg-nexus-elevated/60 p-2.5">
        <input v-model="clearCache" type="checkbox" class="mt-0.5" :disabled="busy" />
        <span>
          同时删除已下载的模型权重缓存
          <span class="block text-[11px] text-nexus-muted">释放磁盘空间；下次部署需要重新下载权重，耗时更长</span>
        </span>
      </label>
    </div>
    <template #footer>
      <div class="flex justify-end gap-2">
        <button type="button" class="nexus-btn-secondary" :disabled="busy" @click="emit('update:open', false)">取消</button>
        <button type="button" class="nexus-btn-danger" :disabled="busy || !node" @click="confirmReset">
          <RotateCcw class="h-3.5 w-3.5" :class="busy ? 'animate-spin' : ''" />
          {{ busy ? "正在重置…" : "确认重置" }}
        </button>
      </div>
    </template>
  </ModalDialog>
</template>
