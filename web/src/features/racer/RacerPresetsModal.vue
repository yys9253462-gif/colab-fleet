<script setup lang="ts">
// 保存当前抢卡参数为可复用策略预设弹窗（严格对齐 CreatePresetRequest 契约）
import { reactive, watch } from "vue";
import { useMutation } from "@tanstack/vue-query";
import { BookmarkPlus } from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import { useUiStore } from "@/shared/stores/uiStore";

type CreatePresetRequest = components["schemas"]["CreatePresetRequest"];
type PresetOut = components["schemas"]["PresetOut"];

const props = defineProps<{
  open: boolean;
  gpuTiers: string[];
  minVramGb: number;
  pollIntervalSeconds: number;
  maxRounds: number;
  accountIds: string[] | null;
}>();

const emit = defineEmits<{
  (e: "update:open", val: boolean): void;
  (e: "saved"): void;
}>();

const ui = useUiStore();
const form = reactive({
  name: "",
  description: ""
});

watch(
  () => props.open,
  (isOpen) => {
    if (!isOpen) return;
    form.name = "";
    form.description = "";
  }
);

const saveMutation = useMutation({
  mutationFn: async () => {
    const cleanName = form.name.trim();
    if (!cleanName) throw new Error("请填写策略预设名称");
    if (props.gpuTiers.length === 0) throw new Error("请至少勾选一个优先显卡档位");
    if (props.accountIds?.length === 0) throw new Error("请先选择空闲账号或恢复全池");
    const payload: CreatePresetRequest = {
      name: cleanName,
      description: form.description.trim() || undefined,
      gpu_tiers: [...props.gpuTiers],
      min_vram_gb: props.minVramGb,
      poll_interval_seconds: Math.max(1, Number(props.pollIntervalSeconds) || 5),
      max_rounds: Math.max(0, Math.round(props.maxRounds || 0)),
      continuous: props.maxRounds === 0,
      account_ids: props.accountIds ?? undefined
    };
    return apiFetch<PresetOut>("/api/racer/presets", {
      method: "POST",
      body: payload
    });
  },
  onSuccess: () => {
    ui.notify("success", "抢卡策略预设已保存");
    emit("update:open", false);
    emit("saved");
  },
  onError: (err) => {
    ui.notify("error", "保存策略预设失败", err instanceof Error ? err.message : "");
  }
});
</script>

<template>
  <ModalDialog
    :open="open"
    title="保存为抢卡策略预设"
    subtitle="下次一键回填显卡优先级、探测间隔与账号列表"
    size="sm"
    :busy="saveMutation.isPending.value"
    @update:open="emit('update:open', $event)"
  >
    <template #icon>
      <div class="flex h-7 w-7 items-center justify-center rounded-lg bg-amber-500/12 text-amber-600 dark:text-amber-400">
        <BookmarkPlus class="h-4 w-4" />
      </div>
    </template>

    <form id="preset-form" class="space-y-3.5 text-xs" @submit.prevent="saveMutation.mutate()">
      <div>
        <label class="mb-1 block font-medium text-nexus-muted">预设名称</label>
        <input
          v-model="form.name"
          type="text"
          required
          placeholder="例如：96G 旗舰保底方案"
          class="nexus-input"
        />
      </div>
      <div>
        <label class="mb-1 block font-medium text-nexus-muted">简要说明（可选）</label>
        <input
          v-model="form.description"
          type="text"
          placeholder="例如：优先 Blackwell 96G，保底 A100 40G"
          class="nexus-input"
        />
      </div>
      <div class="space-y-1 rounded-xl border border-nexus-border bg-nexus-elevated p-3 text-[11px] text-nexus-muted">
        <div>优先卡型：<span class="font-medium text-nexus-text">{{ gpuTiers.join(" → ") || "未选" }}</span></div>
        <div>最低显存：<span class="font-medium text-nexus-text">{{ minVramGb > 0 ? `${minVramGb} GB` : "不限" }}</span></div>
        <div class="num-tabular">
          探测间隔：<span class="font-mono font-medium text-nexus-text">{{ pollIntervalSeconds }}</span> 秒 · 轮数：<span class="font-medium text-nexus-text">{{
            maxRounds === 0 ? "持续抢到成功" : `${maxRounds} 轮`
          }}</span>
        </div>
        <div class="num-tabular">
          参与账号：<span class="font-medium text-nexus-text">{{
            accountIds === null ? "全池空闲账号自动轮询" : `已指定 ${accountIds.length} 个账号`
          }}</span>
        </div>
      </div>
      <p v-if="accountIds?.length === 0" role="status" class="text-xs text-nexus-muted">指定范围内没有空闲账号，请返回重新选择。</p>
    </form>

    <template #footer>
      <button
        type="button"
        class="nexus-btn-secondary py-2"
        @click="emit('update:open', false)"
      >
        取消
      </button>
      <button
        type="submit"
        form="preset-form"
        :disabled="saveMutation.isPending.value || accountIds?.length === 0"
        class="nexus-btn-primary py-2"
      >
        {{ saveMutation.isPending.value ? "保存中..." : "保存预设" }}
      </button>
    </template>
  </ModalDialog>
</template>
