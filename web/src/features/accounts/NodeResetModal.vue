<script setup lang="ts">
// 一键重置显卡节点到纯净状态：下线全部模型、结束推理进程释放显存、清理部署脚本与日志，可选删除模型权重缓存。
import { computed, ref, watch } from "vue";
import { Cpu, FolderMinus, Layers, MemoryStick, RotateCcw, TriangleAlert } from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import { ApiError, apiFetch } from "@/shared/api/client";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatNodeLabel, maskDeploymentText } from "@/shared/utils/format";
import "./poolDialog.css";
import { isDiscoveredCloud } from "./remoteNode";
import { isExclusivelyLocked } from "../recipes/nodeSource";

type PoolNodeOut = components["schemas"]["PoolNodeOut"];
type NodeResetResponse = components["schemas"]["NodeResetResponse"];
type NodeResetRequest = components["schemas"]["NodeResetRequest"];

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
const trainingConflict = ref(false);
const trainingConflictDetail = ref("");
const forceResetConfirmed = ref(false);
const lockedResetConfirmed = ref(false);
const busy = ref(false);
const isSSH = computed(() => props.node?.source_type === "ssh");
const nodeLocked = computed(() => Boolean(props.node && isExclusivelyLocked(props.node)));
const lockedHolderText = computed(() => {
  if (!props.node || !nodeLocked.value) return "";
  if (ui.privacyMask) return "外部任务（隐私模式已隐藏持有者）";
  return (props.node.lock_holder || "").trim() || "外部任务";
});

function resetLocalState(): void {
  clearCache.value = false;
  trainingConflict.value = false;
  trainingConflictDetail.value = "";
  forceResetConfirmed.value = false;
  lockedResetConfirmed.value = false;
}

watch(
  () => [props.open, props.node?.id] as const,
  ([v]) => {
    if (v) resetLocalState();
  }
);

function isTrainingConflictError(err: unknown): boolean {
  if (!(err instanceof ApiError) || err.status !== 409) return false;
  const text = err.detail || err.message || "";
  return text.includes("模型训练任务") || text.includes("正在执行") || text.includes("独占") || text.includes("force=true");
}

async function confirmReset(): Promise<void> {
  if (!props.node || busy.value) return;
  if (nodeLocked.value && !lockedResetConfirmed.value) return;
  if (trainingConflict.value && !forceResetConfirmed.value) return;
  busy.value = true;
  try {
    const body: NodeResetRequest = {
      clear_cache: clearCache.value,
      ...((trainingConflict.value && forceResetConfirmed.value) || (nodeLocked.value && lockedResetConfirmed.value)
        ? { force: true }
        : {})
    };
    const res = await apiFetch<NodeResetResponse>(`/api/recipes/nodes/${encodeURIComponent(props.node.id)}/reset`, {
      method: "POST",
      body,
      timeoutMs: 3 * 60_000
    });
    const vram =
      res.vram_used_gb != null && res.vram_total_gb != null ? `显存 ${res.vram_used_gb} / ${res.vram_total_gb} GB` : "";
    const msg = maskDeploymentText(res.message || "显卡已重置", ui.privacyMask, props.node);
    ui.notify("success", msg || "显卡已重置", vram);
    emit("done", res);
    emit("update:open", false);
  } catch (err) {
    if (err instanceof Error && err.name === "AbortError") return;
    if (!trainingConflict.value && isTrainingConflictError(err)) {
      trainingConflict.value = true;
      forceResetConfirmed.value = false;
      trainingConflictDetail.value = maskDeploymentText(
        err instanceof ApiError ? err.detail : err instanceof Error ? err.message : "",
        ui.privacyMask,
        props.node
      );
      return;
    }
    const detail = maskDeploymentText(err instanceof Error ? err.message : "", ui.privacyMask, props.node);
    ui.notify("error", "重置显卡失败", detail);
  } finally {
    busy.value = false;
  }
}
</script>

<template>
  <ModalDialog
    :open="open"
    title="一键重置显卡"
    :subtitle="isSSH ? '重置面板部署的服务，保留自有主机连接。' : '保留云端运行时，保活和计费继续。'"
    size="md"
    :busy="busy"
    @update:open="emit('update:open', $event)"
  >
    <template #icon>
      <span class="pool-dialog-mark warning" aria-hidden="true"><RotateCcw class="h-[18px] w-[18px]" /></span>
    </template>

    <div class="pool-dialog-body space-y-4">
      <div v-if="node" class="flex items-center gap-3 rounded-xl border border-nexus-border bg-nexus-elevated/50 p-3">
        <span class="pool-dialog-mark" aria-hidden="true"><Cpu class="h-[18px] w-[18px]" /></span>
        <div class="min-w-0">
          <strong class="block text-sm font-semibold">{{ formatNodeLabel(node, ui.privacyMask) }}</strong>
          <div class="text-nexus-muted">{{ isSSH ? "自有主机" : "云端显卡" }}<template v-if="!ui.privacyMask"> · {{ node.gpu_type }}</template></div>
        </div>
      </div>

      <section aria-labelledby="reset-impact" class="space-y-2.5">
        <h4 id="reset-impact" class="pool-dialog-title">
          <TriangleAlert class="warning-icon" aria-hidden="true" /> 重置会影响以下内容
        </h4>
        <ul class="reset-impact-list">
          <li>
            <Layers aria-hidden="true" />
            <div class="min-w-0">
              <p v-if="node && isDiscoveredCloud(node)">重置也会中断其他控制台在这张卡上运行的模型。请先回原面板确认，在原面板管理对应的网关密钥。</p>
              <p v-else>下线这张卡上的全部模型部署，并停用它们的专属网关密钥。</p>
              <div v-if="deploymentNames.length" class="affected-models">
                <p class="font-semibold">将下线 {{ deploymentNames.length }} 个模型</p>
                <ul class="mt-1 space-y-1">
                  <li v-for="(name, i) in deploymentNames" :key="i">{{ name }}</li>
                </ul>
              </div>
            </div>
          </li>
          <li>
            <MemoryStick aria-hidden="true" />
            <span v-if="isSSH">仅结束面板启动的推理进程，保留自有主机上的其他显卡任务。</span>
            <span v-else>结束全部推理进程和其他占用显存的计算进程，释放显存。</span>
          </li>
          <li>
            <FolderMinus aria-hidden="true" />
            <span>删除部署脚本、推理日志与临时文件。</span>
          </li>
        </ul>
      </section>

      <label class="reset-cache" :class="{ 'clear-cache': clearCache, 'cursor-wait': busy }">
        <input v-model="clearCache" type="checkbox" class="mt-0.5 h-4 w-4 shrink-0 rounded accent-rose-600" :disabled="busy" />
        <span>
          <strong class="font-semibold">同时删除已下载的模型权重缓存</strong>
          <span class="mt-0.5 block text-nexus-muted">默认保留缓存。删除可释放磁盘空间，下次部署需要重新下载权重。</span>
        </span>
      </label>

      <section
        v-if="nodeLocked"
        role="alert"
        class="space-y-3 rounded-xl border border-amber-500/45 bg-amber-500/10 p-3.5 text-amber-900 dark:text-amber-200"
      >
        <div class="flex items-start gap-2">
          <TriangleAlert class="mt-0.5 h-4 w-4 shrink-0 text-amber-600 dark:text-amber-400" aria-hidden="true" />
          <div class="min-w-0 space-y-1">
            <h4 class="font-semibold">目标显卡当前处于独占锁定状态</h4>
            <p class="text-xs leading-relaxed opacity-90">
              当前持有者：{{ lockedHolderText }}。直接重置将强制结束卡上正在运行的外部任务或训练进程，请确认后再继续。
            </p>
          </div>
        </div>
        <label class="flex cursor-pointer items-start gap-2.5 rounded-lg border border-amber-500/35 bg-nexus-surface/80 p-2.5 text-xs text-nexus-text">
          <input
            v-model="lockedResetConfirmed"
            type="checkbox"
            class="mt-0.5 h-4 w-4 shrink-0 rounded accent-amber-600"
            :disabled="busy"
          />
          <span>
            <strong class="font-semibold text-amber-800 dark:text-amber-300">确认强制重置已独占显卡</strong>
            <span class="mt-0.5 block text-nexus-muted">我已知晓该显卡被独占占用，愿意承担中断当前占用任务的风险。</span>
          </span>
        </label>
      </section>

      <section
        v-if="trainingConflict"
        role="alert"
        aria-live="assertive"
        class="space-y-3 rounded-xl border border-rose-500/45 bg-rose-500/10 p-3.5 text-rose-800 dark:text-rose-200"
      >
        <div class="flex items-start gap-2">
          <TriangleAlert class="mt-0.5 h-4 w-4 shrink-0 text-rose-600 dark:text-rose-400" aria-hidden="true" />
          <div class="min-w-0 space-y-1">
            <h4 class="font-semibold">检测到进行中的模型训练任务，已拦截常规重置</h4>
            <p class="text-xs leading-relaxed opacity-90">
              {{ trainingConflictDetail || "该显卡当前正在执行模型训练任务。建议先前往训练页面停止任务，避免丢失未保存权重。" }}
            </p>
          </div>
        </div>
        <label class="flex cursor-pointer items-start gap-2.5 rounded-lg border border-rose-500/35 bg-nexus-surface/80 p-2.5 text-xs text-nexus-text">
          <input
            v-model="forceResetConfirmed"
            type="checkbox"
            class="mt-0.5 h-4 w-4 shrink-0 rounded accent-rose-600"
            :disabled="busy"
          />
          <span>
            <strong class="font-semibold text-rose-700 dark:text-rose-300">强制终止训练并重置显卡</strong>
            <span class="mt-0.5 block text-nexus-muted">我已确认该节点正在训练，接受中断训练任务且未保存进度可能丢失的风险。</span>
          </span>
        </label>
      </section>
    </div>
    <template #footer>
      <div class="pool-dialog-actions">
        <button type="button" class="nexus-btn-secondary" :disabled="busy" @click="emit('update:open', false)">取消</button>
        <button
          type="button"
          class="nexus-btn-danger"
          :disabled="busy || !node || (nodeLocked && !lockedResetConfirmed) || (trainingConflict && !forceResetConfirmed)"
          @click="confirmReset"
        >
          <RotateCcw class="h-3.5 w-3.5" :class="{ 'motion-safe:animate-spin': busy }" aria-hidden="true" />
          {{ busy ? "正在重置…" : trainingConflict ? "强制终止训练并重置" : "确认重置" }}
        </button>
      </div>
    </template>
  </ModalDialog>
</template>

<style scoped>
.pool-dialog-title > .warning-icon { @apply text-amber-800 dark:text-amber-300; }
.reset-impact-list { @apply space-y-2.5 text-nexus-secondary; }
.reset-impact-list > li { @apply flex items-start gap-2; }
.reset-impact-list > li > svg { @apply mt-0.5 h-4 w-4 shrink-0 text-nexus-muted; }
.affected-models {
  @apply mt-2 rounded-lg border border-rose-500/25 bg-rose-500/5 px-2.5 py-2 text-rose-700 dark:text-rose-300;
}
.reset-cache {
  @apply flex cursor-pointer items-start gap-2.5 rounded-xl border border-nexus-border-strong p-3 transition-colors;
}
.reset-cache:hover, .reset-cache:focus-within { @apply border-rose-500/55; }
.reset-cache.clear-cache { @apply border-rose-500/60 bg-rose-500/5 text-rose-700 dark:text-rose-300; }
</style>
