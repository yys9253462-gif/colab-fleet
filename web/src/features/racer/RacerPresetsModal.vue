<script setup lang="ts">
// 保存当前抢卡参数为可复用策略预设弹窗（严格对齐 CreatePresetRequest 契约）
import { computed, reactive, watch } from "vue";
import { useMutation } from "@tanstack/vue-query";
import { ArrowRight, BookmarkPlus, CircleAlert, LoaderCircle, UsersRound } from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import { useUiStore } from "@/shared/stores/uiStore";
import { filterAcceptableGpuTiers } from "./useRacerDraft";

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

const vramTierMismatch = computed(() => {
  const minGb = Number(props.minVramGb) || 0;
  return minGb > 0 && props.gpuTiers.length > 0 && filterAcceptableGpuTiers(props.gpuTiers, minGb).length === 0;
});

const saveMutation = useMutation({
  mutationFn: async () => {
    const cleanName = form.name.trim();
    if (!cleanName) throw new Error("请填写策略预设名称");
    if (props.gpuTiers.length === 0) throw new Error("请至少勾选一个优先显卡档位");
    const minGb = Number(props.minVramGb) || 0;
    if (minGb > 0 && filterAcceptableGpuTiers(props.gpuTiers, minGb).length === 0) {
      throw new Error(`最低显存 ${minGb} GB 超出所选档位的最大标称显存，请调低最低显存或选择更大显存档位后再保存预设`);
    }
    if (props.accountIds?.length === 0) throw new Error("请先选择空闲账号或恢复全池");
    if (props.pollIntervalSeconds > 600 || props.maxRounds > 10000) {
      throw new Error("保存预设时轮间间隔最多 600 秒，最多 10000 轮。请调低参数或直接启动任务。");
    }
    const payload: CreatePresetRequest = {
      name: cleanName,
      description: form.description.trim() || undefined,
      gpu_tiers: [...props.gpuTiers],
      min_vram_gb: props.minVramGb,
      poll_interval_seconds: Math.max(0.5, Number(props.pollIntervalSeconds) || 5),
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
    :open="open" title="保存为抢卡策略预设" subtitle="下次可一键恢复显卡顺序、轮询参数和参与账号。"
    size="sm" :busy="saveMutation.isPending.value" @update:open="emit('update:open', $event)"
  >
    <template #icon>
      <span class="preset-icon"><BookmarkPlus class="h-4 w-4" aria-hidden="true" /></span>
    </template>

    <form novalidate id="preset-form" class="preset-form" @submit.prevent="saveMutation.mutate()">
      <div>
        <label for="preset-name">预设名称</label>
        <input id="preset-name" maxlength="60" v-model="form.name" type="text" required data-autofocus
          placeholder="例如：96G 旗舰保底方案" class="nexus-input" />
      </div>
      <div>
        <label for="preset-description">简要说明（可选）</label>
        <input id="preset-description" maxlength="240" v-model="form.description" type="text"
          placeholder="例如：优先 Blackwell 96G，保底 A100 40G" class="nexus-input" />
      </div>

      <section class="preset-preview" aria-label="预设参数预览">
        <h3>优先卡型</h3>
        <ol v-if="gpuTiers.length" class="preset-tiers">
          <li v-for="(tier, index) in gpuTiers" :key="index">
            <ArrowRight v-if="index" aria-hidden="true" />
            <span>{{ tier }}</span>
          </li>
        </ol>
        <p v-else>未选</p>
        <dl class="preset-limits">
          <div>
            <dt>最低显存</dt>
            <dd>{{ minVramGb > 0 ? `${minVramGb} GB` : "不限" }}</dd>
          </div>
          <div>
            <dt>探测间隔</dt>
            <dd>{{ pollIntervalSeconds }} 秒</dd>
          </div>
          <div>
            <dt>最大轮数</dt>
            <dd>{{ maxRounds === 0 ? "持续抢卡" : `${maxRounds} 轮` }}</dd>
          </div>
        </dl>
        <div class="preset-accounts">
          <span><UsersRound aria-hidden="true" />参与账号</span>
          <strong>{{ accountIds === null ? "全池空闲账号自动轮询" : `已指定 ${accountIds.length} 个账号` }}</strong>
        </div>
      </section>
      <p v-if="accountIds?.length === 0" role="status" class="preset-warning">
        <CircleAlert aria-hidden="true" class="h-4 w-4 shrink-0" />指定范围内没有空闲账号，请返回重新选择。
      </p>
      <p v-else-if="vramTierMismatch" role="alert" class="preset-warning">
        <CircleAlert aria-hidden="true" class="h-4 w-4 shrink-0" />所选显卡档位均低于最低显存要求（{{ minVramGb }} GB），请先返回调整后再保存预设。
      </p>
    </form>

    <template #footer>
      <button :disabled="saveMutation.isPending.value" type="button" class="nexus-btn-secondary max-sm:min-h-11 max-sm:flex-1" @click="emit('update:open', false)">
        取消
      </button>
      <button type="submit" form="preset-form" :disabled="saveMutation.isPending.value || accountIds?.length === 0 || vramTierMismatch"
        :aria-busy="saveMutation.isPending.value" class="nexus-btn-primary max-sm:min-h-11 max-sm:flex-[2]">
        <LoaderCircle v-if="saveMutation.isPending.value" class="h-4 w-4 motion-safe:animate-spin" aria-hidden="true" />
        <BookmarkPlus v-else class="h-4 w-4" aria-hidden="true" />
        {{ saveMutation.isPending.value ? "保存中..." : "保存预设" }}
      </button>
    </template>
  </ModalDialog>
</template>

<style scoped>
.preset-icon {
  display: inline-grid;
  place-items: center;
  width: 2rem;
  height: 2rem;
  border-radius: .625rem;
  color: var(--nexus-accent);
  background: var(--nexus-accent-soft);
}
.preset-form, .preset-preview { display: grid; grid-template-columns: minmax(0, 1fr); gap: 1rem; }
.preset-form {
  container: preset / inline-size;
  color: var(--nexus-text);
  font-size: var(--nexus-label-size);
  line-height: 1.55;
  overflow-wrap: anywhere;
}
.preset-form label, .preset-preview h3 { display: block; font-weight: 600; margin-bottom: .375rem; }
.preset-preview {
  gap: .75rem;
  border: 1px solid var(--nexus-border);
  border-radius: .75rem;
  padding: .875rem;
  background: linear-gradient(120deg, rgb(var(--nexus-accent-rgb) / .055), rgb(var(--nexus-elevated-rgb) / .45));
  color: var(--nexus-secondary);
  font-size: calc(.75rem * var(--nexus-font-scale));
}
.preset-preview h3 { margin: 0; }
.preset-tiers, .preset-tiers li, .preset-accounts, .preset-accounts span {
  display: flex;
  align-items: center;
  gap: .375rem;
}
.preset-tiers, .preset-accounts { flex-wrap: wrap; }
.preset-tiers { margin-top: -.375rem; }
.preset-tiers li { min-width: 0; }
.preset-tiers span {
  padding: .2rem .45rem;
  border-radius: .375rem;
  background: var(--nexus-surface);
  box-shadow: inset 0 0 0 1px var(--nexus-border);
  color: var(--nexus-text);
  font: 600 1em/1.5 var(--nexus-display);
}
.preset-tiers li:first-child span { color: var(--nexus-accent); background: var(--nexus-accent-soft); }
.preset-preview svg { width: 1.125em; height: 1.125em; flex: none; }
.preset-limits { display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); gap: .625rem; }
.preset-limits dd {
  margin-top: .15rem;
  color: var(--nexus-text);
  font: 600 1.15em/1.4 var(--nexus-display);
}
.preset-accounts { justify-content: space-between; padding-top: .625rem; border-top: 1px solid var(--nexus-border); }
.preset-accounts strong { color: var(--nexus-text); font-weight: 550; }
.preset-warning { @apply flex items-start gap-2 rounded-xl bg-amber-500/10 px-3 py-2.5 text-amber-800 dark:text-amber-300; }
@container preset (max-width: 22em) {
  .preset-limits { grid-template-columns: 1fr; gap: .375rem; }
  .preset-limits div { display: flex; flex-wrap: wrap; gap: .25rem; align-items: baseline; justify-content: space-between; }
}
</style>
