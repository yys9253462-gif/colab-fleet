<script setup lang="ts">
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
// 首装与已有资源的工作区共用同一个上手进度。
import { computed, nextTick, ref, watch } from "vue";
import { useIsMutating, useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import { onBeforeRouteLeave, useRouter } from "vue-router";
import {
  ArrowRight,
  Blocks,
  CheckCircle2,
  ChevronDown,
  ChevronUp,
  Circle,
  Compass,
  Sparkles,
  Users,
  X,
  Zap
} from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import { useUiStore } from "@/shared/stores/uiStore";
import type { components } from "@/shared/api/schema.generated";
import { onboardingProgressKey, onboardingStepCount, resolveOnboardingProgress, type OnboardingStepId } from "./progress";

type OnboardingStateOut = components["schemas"]["OnboardingStateOut"];

interface StepDefinition {
  title: string;
  subtitle: string;
  actionLabel: string;
  route: string;
  icon: typeof Users;
}

const props = withDefaults(
  defineProps<{
    /** 为 true 时即便已手动关闭也强制展示 */
    forceShow?: boolean;
  }>(),
  { forceShow: false }
);

const router = useRouter();
const ui = useUiStore();
const queryClient = useQueryClient();

// manualExpanded 为 null 表示遵循自动策略：全部 4/4 完成默认折叠释放首屏，未完成则默认展开
const manualExpanded = ref<boolean | null>(null);
const sectionRef = ref<HTMLElement | null>(null);

const stepDetails: Record<OnboardingStepId, StepDefinition> = {
  account: {
    title: "连接算力来源",
    subtitle: "接入 Colab 时先填写账号别名，再到 Google 授权。使用自有主机请前往「显卡池」。",
    actionLabel: "去接入账号",
    route: "/accounts?connect=colab",
    icon: Users
  },
  node: {
    title: "准备一台在线显卡",
    subtitle: "选择账号和卡型，申请一次；自有主机上线后可直接部署",
    actionLabel: "去申请显卡",
    route: "/racer?single=1",
    icon: Zap
  },
  deployment: {
    title: "部署第一个模型",
    subtitle: "选择适合显存的配方，等模型就绪后复制接口密钥",
    actionLabel: "去模型广场",
    route: "/recipes",
    icon: Blocks
  },
  inference: {
    title: "首次调用模型接口",
    subtitle: "在试验场选择模型，发出第一条请求并查看结果",
    actionLabel: "去试验场",
    route: "/playground",
    icon: Sparkles
  }
};

const onboardingQuery = useQuery({
  queryKey: onboardingProgressKey,
  queryFn: () => apiFetch<OnboardingStateOut>("/api/settings/onboarding")
});

// 跳转后立刻回到总览，上一份清单的保存也可能仍在进行。
const pendingWrites = useIsMutating({ mutationKey: onboardingProgressKey });
const saving = computed(() => pendingWrites.value > 0);
const patchMutation = useMutation({
  mutationKey: onboardingProgressKey,
  mutationFn: (patch: {
    completed?: boolean;
    dismissed?: boolean;
    current_step?: number;
    completed_steps?: string[];
  }) =>
    apiFetch<OnboardingStateOut>("/api/settings/onboarding", {
      method: "PATCH",
      body: patch
    }),
  onSuccess: async (next, patch) => {
    // 刷新可能早于保存发出，不能用迟到的旧进度覆盖保存回执。
    await queryClient.cancelQueries({ queryKey: onboardingProgressKey, exact: true });
    queryClient.setQueryData(onboardingProgressKey, next);
    if (patch.dismissed && next.dismissed) {
      ui.notify("info", "已收起新手入门进度条", "后续随时可在「系统设置」重新唤出");
    }
  },
  onError: (err) => {
    ui.notify(
      "error",
      "更新新手引导进度失败",
      err instanceof Error ? err.message : "请稍后重试"
    );
  }
});

const state = computed(() => onboardingQuery.data.value);
// 跨页点击先于总览挂载。等到有可信的进度且在途保存结束，再消费这次请求。
watch(
  () => {
    if (!ui.onboardingRevealToken || !onboardingQuery.isSuccess.value ||
        onboardingQuery.isFetching.value || saving.value) return;
    return state.value;
  },
  async (saved) => {
    if (!saved) return;
    ui.onboardingRevealToken = 0;
    if (saved.dismissed) {
      try {
        await patchMutation.mutateAsync({ dismissed: false });
      } catch {
        return; // 保存错误已显示，保留原有关闭选择。
      }
    }
    manualExpanded.value = true;
    await nextTick();
    const reduceMotion = window.matchMedia("(prefers-reduced-motion: reduce)").matches;
    sectionRef.value?.scrollIntoView({ behavior: reduceMotion ? "instant" : "smooth", block: "center" });
  },
  { immediate: true }
);
onBeforeRouteLeave(() => { ui.onboardingRevealToken = 0; });

const resolvedSteps = computed(() =>
  resolveOnboardingProgress(state.value).map((step, index) => ({ ...stepDetails[step.id], ...step, order: index + 1 }))
);

const completedCount = computed(() => resolvedSteps.value.filter((s) => s.done).length);
const allCompleted = computed(() => completedCount.value === onboardingStepCount);
const progressPercent = computed(() => Math.round((completedCount.value / onboardingStepCount) * 100));
const nextRecommendedStep = computed(() => resolvedSteps.value.find((s) => !s.done) ?? null);

const isExpanded = computed(() => {
  if (manualExpanded.value !== null) return manualExpanded.value;
  return !allCompleted.value;
});

const shouldRender = computed(() => {
  if (props.forceShow) return true;
  if (onboardingQuery.isLoading.value) return false;
  if (state.value?.dismissed) return false;
  return true;
});

function toggleExpand(): void {
  manualExpanded.value = !isExpanded.value;
}

function toggleManualStep(stepId: string, autoDone: boolean): void {
  if (autoDone || saving.value) return;
  const current = new Set(state.value?.completed_steps ?? []);
  if (current.has(stepId)) current.delete(stepId);
  else current.add(stepId);
  const nextList = Array.from(current);
  const allDone = resolvedSteps.value.every((s) => s.autoDone || current.has(s.id));
  patchMutation.mutate({
    completed_steps: nextList,
    completed: allDone,
    current_step: resolvedSteps.value.find((s) => !s.autoDone && !current.has(s.id))?.order ?? 5
  });
}

function handleDismiss(): void {
  if (saving.value) return;
  ui.onboardingRevealToken = 0;
  patchMutation.mutate({ dismissed: true, completed: allCompleted.value });
}

function goStep(route: string, order: number): void {
  if (saving.value) return;
  patchMutation.mutate({ current_step: order });
  void router.push(route);
}
</script>

<template>
  <QueryErrorBanner
    v-if="(shouldRender || ui.onboardingRevealToken) && onboardingQuery.isError.value"
    :title="state ? '新手引导刷新失败，当前显示上次进度' : '新手引导读取失败'"
    :message="onboardingQuery.error.value?.message"
    :retrying="onboardingQuery.isFetching.value"
    @retry="onboardingQuery.refetch()"
  />
  <section
    v-if="shouldRender && (state || !onboardingQuery.isError.value)"
    ref="sectionRef"
    data-testid="quickstart-checklist"
    class="guide nexus-card min-w-0 overflow-hidden"
  >
    <div v-if="allCompleted && !isExpanded" class="flex flex-wrap items-center justify-between gap-2 px-4 py-2">
      <div class="flex flex-wrap items-center gap-2">
        <CheckCircle2 class="h-5 w-5 text-teal-600 dark:text-teal-400" />
        <span class="text-sm font-semibold text-teal-700 dark:text-teal-300">全部四步已就绪（4 / 4）</span>
        <span class="hidden text-xs text-nexus-muted sm:inline">算力来源、在线节点、模型部署和接口调用均已完成。</span>
      </div>
      <div class="flex flex-wrap items-center gap-2">
        <button type="button" class="nexus-btn-primary" @click="router.push('/playground')">
          <Sparkles class="h-4 w-4" />
          去试验场体验
          <ArrowRight class="h-4 w-4" />
        </button>
        <button type="button" class="nexus-btn-secondary" aria-expanded="false" @click="toggleExpand">
          展开回看
        </button>
        <button
          type="button"
          class="icon-button"
          title="不再显示此入门进度条"
          aria-label="关闭新手引导"
          :disabled="saving"
          @click="handleDismiss"
        >
          <X class="h-4 w-4" />
        </button>
      </div>
    </div>

    <template v-else>
      <div class="guide-heading">
        <div class="flex flex-wrap items-center gap-x-3 gap-y-0.5">
          <h2 class="inline-flex items-center gap-2 text-base font-semibold">
            <Compass class="h-5 w-5 text-nexus-accent" />
            四步快速上手路线图
          </h2>
          <span class="guide-count num-tabular text-xs text-nexus-muted">
            已完成 {{ completedCount }} / {{ onboardingStepCount }}（{{ progressPercent }}%）
          </span>
        </div>

        <div class="guide-controls flex items-center">
          <button
            type="button"
            :aria-expanded="isExpanded"
            class="icon-button"
            :title="isExpanded ? '折叠步骤详情' : '展开步骤详情'"
            @click="toggleExpand"
          >
            <ChevronUp v-if="isExpanded" class="h-4 w-4" />
            <ChevronDown v-else class="h-4 w-4" />
          </button>
          <button
            type="button"
            class="icon-button"
            title="不再自动显示此入门进度条"
            aria-label="关闭新手引导"
            :disabled="saving"
            @click="handleDismiss"
          >
            <X class="h-4 w-4" />
          </button>
        </div>

        <p class="text-xs leading-relaxed text-nexus-muted">
          <template v-if="nextRecommendedStep">
            下一步，<strong class="font-semibold text-nexus-text">{{ nextRecommendedStep.title }}</strong>
            <span v-if="!isExpanded"> —— {{ nextRecommendedStep.subtitle }}</span>
          </template>
          <template v-else>全部四步已就绪！您现在可以随时前往「统一网关试验场」体验多模态模型。</template>
        </p>
        <button
          v-if="nextRecommendedStep"
          type="button"
          class="guide-next nexus-btn-primary"
          :disabled="saving"
          @click="goStep(nextRecommendedStep.route, nextRecommendedStep.order)"
        >
          {{ nextRecommendedStep.actionLabel }}
          <ArrowRight class="h-4 w-4" />
        </button>
      </div>

      <div
        class="h-1 bg-nexus-elevated"
        role="progressbar"
        aria-label="新手上手进度"
        aria-valuemin="0"
        aria-valuemax="100"
        :aria-valuenow="progressPercent"
      >
        <div
          class="h-full origin-left bg-teal-600 motion-safe:transition-transform dark:bg-teal-400"
          :style="{ transform: `scaleX(${progressPercent / 100})` }"
        />
      </div>

      <ol v-if="isExpanded" class="steps">
        <li
          v-for="step in resolvedSteps"
          :key="step.id"
          :aria-current="nextRecommendedStep?.id === step.id ? 'step' : undefined"
          class="step"
        >
          <button
            type="button"
            :disabled="step.autoDone || saving"
            :aria-pressed="step.done"
            class="step-toggle flex items-center gap-2 text-left text-sm font-semibold"
            :class="step.done ? 'text-teal-700 dark:text-teal-300' : 'text-nexus-text'"
            :title="step.autoDone ? '已由后端环境实时探测完成' : '点击手工标记完成状态'"
            @click="toggleManualStep(step.id, step.autoDone)"
          >
            <CheckCircle2 v-if="step.done" class="h-4 w-4 shrink-0" />
            <Circle v-else class="h-4 w-4 shrink-0" />
            <span>{{ step.order }}. {{ step.title }}</span>
          </button>
          <p class="step-note text-xs leading-relaxed text-nexus-muted">{{ step.subtitle }}</p>
          <span
            class="step-status inline-flex items-center gap-1.5 text-xs"
            :class="step.done ? 'text-teal-700 dark:text-teal-300' : 'text-nexus-muted'"
          >
            <component :is="step.icon" class="h-3.5 w-3.5 shrink-0" />
            {{ step.autoDone ? "已自动检测达标" : step.done ? "已标记完成" : "待完成" }}
          </span>
          <button
            type="button"
            class="step-link inline-flex items-center justify-end gap-1 text-xs font-medium text-nexus-accent hover:underline"
            :disabled="saving"
            @click="goStep(step.route, step.order)"
          >
            {{ step.actionLabel }}
            <ArrowRight class="h-3.5 w-3.5 shrink-0" />
          </button>
        </li>
      </ol>
    </template>
  </section>
</template>

<style scoped>
.guide { container: guide / inline-size; }
.guide-heading {
  background: linear-gradient(112deg, rgb(var(--nexus-accent-rgb) / .07), transparent 65%);
}
.guide-heading h2 > svg {
  width: 1.875rem;
  height: 1.875rem;
  padding: .3rem;
  border: 1px solid rgb(var(--nexus-accent-rgb) / .15);
  border-radius: .625rem;
  background: var(--nexus-accent-soft);
}
.guide-count {
  padding: .15rem .5rem;
  border-radius: .5rem;
  background: rgb(var(--nexus-accent-rgb) / .08);
  color: var(--nexus-accent);
  font-weight: 550;
}
.guide .step-toggle svg { flex: none; }
.guide .step-status { align-self: center; width: fit-content; }
.guide .step:has([aria-pressed="true"]) .step-status {
  border-radius: .5rem;
  padding: .15rem .4rem;
  background-color: rgb(16 185 129 / .1);
}
.guide .step-link { padding-inline: .25rem; border-radius: .5rem; }
.guide .step-link:hover { background: var(--nexus-accent-soft); text-decoration: none; }
.step-link { font-weight: 550; }
.step-note { text-wrap: pretty; }
@media (prefers-reduced-motion: no-preference) {
  .step-link svg { transition: transform .2s var(--nexus-ease); }
  .step-link:hover svg { transform: translateX(2px); }
}
.guide-heading {
  display: grid;
  grid-template-columns: minmax(0, 1fr) auto;
  gap: .5rem;
  align-items: center;
  padding: 1rem;
}
.guide-controls { justify-self: end; }
.guide-heading p { grid-column: 1; }
.icon-button {
  display: grid;
  place-items: center;
  min-width: 2.75rem;
  min-height: 2.75rem;
  color: var(--nexus-muted);
  border-radius: .5rem;
}
.icon-button:hover {
  color: var(--nexus-text);
  background: var(--nexus-elevated);
}
.steps {
  display: grid;
  gap: 1px;
  background: var(--nexus-border);
}
.step {
  display: grid;
  grid-template-columns: 1fr auto;
  grid-template-areas: "name action" "note note" "status status";
  gap: .25rem .5rem;
  padding: .625rem 1rem;
  background: var(--nexus-surface);
}
.step[aria-current] {
  background: linear-gradient(110deg, var(--nexus-accent-soft), transparent), var(--nexus-surface);
  box-shadow: inset 0 3px 0 var(--nexus-accent);
}
.step[aria-current] .step-toggle, .step-toggle:enabled:hover { color: var(--nexus-accent); }
.step-toggle { grid-area: name; }
.step-note { grid-area: note; }
.step-status { grid-area: status; }
.step-link { grid-area: action; }

@container guide (max-width: 35.99rem) {
  .guide button { min-height: 2.75rem; }
  .step { padding-block: .375rem .75rem; }
  .guide-heading h2 { font-size: var(--nexus-label-size); }
  .guide-heading h2 > svg { height: 1.5rem; width: 1.5rem; padding: .2rem; }
  .guide-count { margin-top: .2rem; }
}
@container guide (min-width: 21rem) and (max-width: 35.99rem) {
  .step {
    grid-template-columns: minmax(0, 1fr) minmax(3em, max-content) auto;
    grid-template-areas: "name status action" "note note note";
  }
  .step-status svg { display: none; }
}
@container guide (min-width: 36rem) {
  .guide-heading {
    grid-template-columns: minmax(0, 1fr) auto auto;
    gap: .25rem .75rem;
    padding: 1rem 1.25rem;
  }
  .guide-controls { grid-area: 1 / 3 / 3 / 4; }
  .guide-next { grid-area: 1 / 2 / 3 / 3; }
  .steps { grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .step {
    grid-template-columns: 1fr 1fr;
    grid-template-rows: auto 1fr auto;
    grid-template-areas: "name name" "note note" "status action";
    gap: .5rem .25rem;
    padding: 1rem 1.25rem .625rem;
  }
  .step-toggle, .step-link { min-height: 2rem; }
}
@container guide (min-width: 58rem) {
  .steps { grid-template-columns: repeat(4, minmax(0, 1fr)); }
}
</style>
