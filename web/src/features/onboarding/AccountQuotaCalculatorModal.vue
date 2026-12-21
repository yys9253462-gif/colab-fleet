<script setup lang="ts">
// 算力预算与 6 档显卡续航换算器（按余额算续航 / 按模型规模反推最划算卡型，并一键直达抢卡）
import { computed, ref, watch } from "vue";
import { useRouter } from "vue-router";
import { Calculator, Cpu, Sparkles, Zap } from "lucide-vue-next";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import { useDraftStore } from "@/shared/stores/draftStore";
import { formatRunwayHoursText } from "@/shared/utils/format";
import { GPU_TIER_SPECS } from "@/shared/utils/gpuTiers";

const GPU_RATE_SPECS = GPU_TIER_SPECS;

const MODEL_SIZE_PRESETS = [
  { label: "8B~9B 轻量", vramNeedGb: 9 },
  { label: "14B~27B 中型", vramNeedGb: 19 },
  { label: "32B~35B 旗舰", vramNeedGb: 34 },
  { label: "70B 巨量（4-bit）", vramNeedGb: 44 },
  { label: "视频 / 超大上下文", vramNeedGb: 72 }
] as const;

const props = defineProps<{
  open: boolean;
  initialCu?: number | null;
}>();

const emit = defineEmits<{
  (e: "update:open", val: boolean): void;
}>();

const router = useRouter();
const draftStore = useDraftStore();

const calcTab = ref<"runway" | "model">("runway");
const cuInput = ref<number>(100);
const targetVramNeedGb = ref<number>(19);

watch(
  () => [props.open, props.initialCu] as const,
  ([isOpen, init]) => {
    if (!isOpen) return;
    if (typeof init === "number" && Number.isFinite(init) && init > 0) {
      cuInput.value = Number(init.toFixed(1));
    }
  },
  { immediate: true }
);

const safeCu = computed(() => Math.max(0, Number.isFinite(cuInput.value) ? cuInput.value : 0));

const runwayRows = computed(() =>
  GPU_RATE_SPECS.map((spec) => {
    const hours = spec.cuPerHour > 0 ? safeCu.value / spec.cuPerHour : 0;
    return {
      ...spec,
      hours,
      hoursText: formatRunwayHoursText(hours, { compact: true })
    };
  })
);

const modelMatchRows = computed(() =>
  GPU_RATE_SPECS.map((spec) => {
    const fits = spec.safeVramGb >= targetVramNeedGb.value;
    const margin = spec.safeVramGb - targetVramNeedGb.value;
    const hours = spec.cuPerHour > 0 ? safeCu.value / spec.cuPerHour : 0;
    return {
      ...spec,
      fits,
      margin,
      hours,
      hoursText: formatRunwayHoursText(hours, { compact: true })
    };
  })
);

const bestFitTier = computed(() => {
  const candidates = modelMatchRows.value.filter((r) => r.fits);
  if (candidates.length === 0) return null;
  return [...candidates].sort((a, b) => a.cuPerHour - b.cuPerHour)[0];
});

function goRaceWithTier(tier: string): void {
  draftStore.setRacerDraft({
    gpuTiers: [tier],
    sourceLabel: `算力预算换算器推荐（${tier}）`
  });
  emit("update:open", false);
  void router.push("/racer");
}
</script>

<template>
  <ModalDialog
    :open="open"
    title="算力预算与显卡续航换算器"
    subtitle="按参考燃速即时估算 6 档显卡可运行小时数，或按模型显存反推最划算卡型并一键抢卡"
    size="lg"
    @update:open="emit('update:open', $event)"
  >
    <template #icon>
      <div class="flex h-7 w-7 items-center justify-center rounded-lg bg-amber-500/12 text-amber-600 dark:text-amber-400">
        <Calculator class="h-4 w-4" />
      </div>
    </template>

    <div class="space-y-4 text-xs">
      <!-- 双模式切换 + 余额输入 -->
      <div class="flex flex-wrap items-center justify-between gap-3">
        <div class="inline-flex rounded-xl border border-nexus-border bg-nexus-elevated p-1">
          <button
            type="button"
            class="rounded-lg px-3 py-1 font-medium transition"
            :class="calcTab === 'runway' ? 'bg-nexus-surface text-sky-600 shadow-sm dark:text-sky-400' : 'text-nexus-muted hover:text-nexus-text'"
            @click="calcTab = 'runway'"
          >
            按余额算续航
          </button>
          <button
            type="button"
            class="rounded-lg px-3 py-1 font-medium transition"
            :class="calcTab === 'model' ? 'bg-nexus-surface text-sky-600 shadow-sm dark:text-sky-400' : 'text-nexus-muted hover:text-nexus-text'"
            @click="calcTab = 'model'"
          >
            按模型选最省卡型
          </button>
        </div>

        <div class="flex flex-wrap items-center gap-2">
          <span class="text-nexus-muted">可用预算</span>
          <input
            v-model.number="cuInput"
            type="number"
            min="0"
            step="10"
            class="nexus-input w-28 py-1.5 font-mono num-tabular"
            aria-label="可用计算单元预算"
          />
          <span class="text-nexus-muted">计算单元</span>
          <div class="flex gap-1">
            <button
              v-for="preset in [100, 300, 500]"
              :key="preset"
              type="button"
              class="rounded-lg border border-nexus-border bg-nexus-elevated px-2 py-1 font-mono text-[11px] text-nexus-muted hover:text-nexus-text"
              @click="cuInput = preset"
            >
              {{ preset }}
            </button>
          </div>
        </div>
      </div>

      <!-- 模式二：模型显存需求选择 -->
      <div v-if="calcTab === 'model'" class="space-y-2 rounded-xl border border-nexus-border bg-nexus-elevated/55 p-3.5">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <span class="font-medium text-nexus-text">目标模型预计显存占用（GB）</span>
          <span class="font-mono text-sm font-semibold text-sky-600 dark:text-sky-400 num-tabular">{{ targetVramNeedGb }} GB</span>
        </div>
        <input v-model.number="targetVramNeedGb" type="range" min="4" max="88" step="1" class="w-full" />
        <div class="flex flex-wrap gap-1.5 pt-1">
          <button
            v-for="m in MODEL_SIZE_PRESETS"
            :key="m.label"
            type="button"
            class="rounded-lg border px-2.5 py-1 text-[11px] transition"
            :class="
              targetVramNeedGb === m.vramNeedGb
                ? 'border-sky-500/50 bg-sky-500/12 font-medium text-sky-700 dark:text-sky-300'
                : 'border-nexus-border bg-nexus-surface text-nexus-muted hover:text-nexus-text'
            "
            @click="targetVramNeedGb = m.vramNeedGb"
          >
            {{ m.label }}（{{ m.vramNeedGb }}G）
          </button>
        </div>
        <div
          v-if="bestFitTier"
          class="mt-2 flex flex-wrap items-center justify-between gap-2 rounded-xl border border-emerald-500/30 bg-emerald-500/10 px-3 py-2 text-emerald-700 dark:text-emerald-300"
        >
          <span class="inline-flex items-center gap-1.5 font-medium">
            <Sparkles class="h-3.5 w-3.5 shrink-0" />
            最省推荐：<strong>{{ bestFitTier.tier }}</strong>（约 {{ bestFitTier.cuPerHour }} 计算单元/时，当前预算可跑 {{ formatRunwayHoursText(bestFitTier.hours) }}）
          </span>
          <button
            type="button"
            class="nexus-btn-primary py-1"
            @click="goRaceWithTier(bestFitTier.tier)"
          >
            <Zap class="h-3 w-3" />
            立即抢此卡
          </button>
        </div>
      </div>

      <!-- 六档显卡对比卡片网格（宽敞双列，125% 大字号下绝不挤折按钮与显存单价） -->
      <div class="grid gap-3 sm:grid-cols-2">
        <div
          v-for="row in calcTab === 'runway' ? runwayRows : modelMatchRows"
          :key="row.tier"
          class="flex min-w-0 flex-col justify-between gap-2.5 rounded-xl border p-3.5 transition"
          :class="
            calcTab === 'model' && bestFitTier?.tier === row.tier
              ? 'border-emerald-500/55 bg-emerald-500/8 ring-1 ring-emerald-500/20'
              : calcTab === 'model' && 'fits' in row && !row.fits
              ? 'border-nexus-border bg-nexus-elevated/35 opacity-60'
              : 'border-nexus-border bg-nexus-surface'
          "
        >
          <div class="space-y-1">
            <div class="flex items-center justify-between gap-2">
              <span class="inline-flex min-w-0 items-center gap-1.5 font-semibold text-nexus-text">
                <Cpu class="h-3.5 w-3.5 shrink-0 text-sky-500" />
                <span class="truncate">{{ row.tier }}</span>
              </span>
              <StatusBadge
                v-if="calcTab === 'model' && 'fits' in row"
                :tone="row.fits ? (bestFitTier?.tier === row.tier ? 'success' : 'info') : 'danger'"
                :label="bestFitTier?.tier === row.tier ? '最省推荐' : row.fits ? '可稳跑' : '显存不足'"
                size="xs"
              />
              <span v-else class="shrink-0 whitespace-nowrap font-mono text-[10px] text-nexus-muted num-tabular" :title="`真机可用 ${row.usableVramGb.toFixed(2)} GiB · 92% 安全线 ${row.safeVramGb.toFixed(2)} GiB`">
                可用 {{ row.usableVramGb.toFixed(1) }} GiB（安全 {{ row.safeVramGb.toFixed(1) }}）
              </span>
            </div>
            <div class="text-[11px] leading-relaxed text-nexus-muted">{{ row.scene }}</div>
          </div>

          <div class="flex items-end justify-between gap-2 border-t border-nexus-border/70 pt-2.5">
            <div class="min-w-0">
              <div class="font-mono text-base font-semibold text-nexus-text num-tabular">
                {{ row.hoursText }}
              </div>
              <div class="whitespace-nowrap font-mono text-[10px] text-nexus-muted">{{ row.cuPerHour }} 计算单元/时</div>
            </div>
            <button
              type="button"
              :disabled="calcTab === 'model' && 'fits' in row && !row.fits"
              class="inline-flex shrink-0 whitespace-nowrap items-center gap-1 rounded-lg border border-sky-500/35 bg-sky-500/10 px-2.5 py-1 text-[11px] font-medium text-sky-700 transition hover:bg-sky-500/20 disabled:cursor-not-allowed disabled:opacity-40 dark:text-sky-300"
              @click="goRaceWithTier(row.tier)"
            >
              <Zap class="h-3 w-3 shrink-0" />
              去抢卡
            </button>
          </div>
        </div>
      </div>

      <p class="text-[11px] text-nexus-muted">
        注：燃速为谷歌官方公开参考费率，实际扣费将由系统每 15 分钟自动拉取官方余额进行真实对账校准。
      </p>
    </div>
  </ModalDialog>
</template>
