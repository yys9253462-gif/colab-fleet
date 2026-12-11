<script setup lang="ts">
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
// 四步新手引导进度条组件（满 4/4 自动收折为单行翠绿胶囊释放首屏 210px 视野，支持手动展开回看、顶栏一键唤出与后端持久关闭）
import { computed, nextTick, ref, watch } from "vue";
import { useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import { useRouter } from "vue-router";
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

type OnboardingStateOut = components["schemas"]["OnboardingStateOut"];

interface StepDefinition {
  id: string;
  order: number;
  detectKey: "has_compute_source" | "has_active_node" | "has_deployment" | "has_inference";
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
const forceRevealed = ref(false);

// 响应顶栏「上手 X/4」一键直达：自动展开路线图并平滑滚动入视口（若曾关闭则自动恢复显示）
watch(
  () => ui.onboardingRevealToken,
  (token) => {
    if (!token) return;
    forceRevealed.value = true;
    manualExpanded.value = true;
    if (state.value?.dismissed) {
      patchMutation.mutate({ dismissed: false });
    }
    void nextTick(() => {
      sectionRef.value?.scrollIntoView({ behavior: "smooth", block: "center" });
    });
  }
);

const STEPS: StepDefinition[] = [
  {
    id: "account",
    order: 1,
    detectKey: "has_compute_source",
    title: "连接算力来源",
    subtitle: "接入 Colab 时先填写账号别名，再到 Google 授权。使用自有主机请前往「显卡池」。",
    actionLabel: "去接入账号",
    route: "/accounts?connect=colab",
    icon: Users
  },
  {
    id: "node",
    order: 2,
    detectKey: "has_active_node",
    title: "准备一台在线显卡",
    subtitle: "选择账号和卡型，申请一次；自有主机上线后可直接部署",
    actionLabel: "去申请显卡",
    route: "/racer?single=1",
    icon: Zap
  },
  {
    id: "deployment",
    order: 3,
    detectKey: "has_deployment",
    title: "部署第一个模型",
    subtitle: "选择适合显存的配方，等模型就绪后复制接口密钥",
    actionLabel: "去模型广场",
    route: "/recipes",
    icon: Blocks
  },
  {
    id: "inference",
    order: 4,
    detectKey: "has_inference",
    title: "首次调用模型接口",
    subtitle: "在试验场选择模型，发出第一条请求并查看结果",
    actionLabel: "去试验场",
    route: "/playground",
    icon: Sparkles
  }
];

const onboardingQuery = useQuery({
  queryKey: ["settings-onboarding"],
  queryFn: () => apiFetch<OnboardingStateOut>("/api/settings/onboarding")
});

const patchMutation = useMutation({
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
  onSuccess: (next) => {
    queryClient.setQueryData(["settings-onboarding"], next);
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
const manualSet = computed(() => new Set(state.value?.completed_steps ?? []));

const resolvedSteps = computed(() => {
  const detected = state.value?.detected_steps ?? {};
  return STEPS.map((step) => {
    const autoDone = Boolean(detected[step.detectKey]);
    const manualDone = manualSet.value.has(step.id);
    return { ...step, autoDone, done: autoDone || manualDone };
  });
});

const completedCount = computed(() => resolvedSteps.value.filter((s) => s.done).length);
const allCompleted = computed(() => completedCount.value === STEPS.length);
const progressPercent = computed(() => Math.round((completedCount.value / STEPS.length) * 100));
const nextRecommendedStep = computed(() => resolvedSteps.value.find((s) => !s.done) ?? null);

const isExpanded = computed(() => {
  if (manualExpanded.value !== null) return manualExpanded.value;
  return !allCompleted.value;
});

const shouldRender = computed(() => {
  if (props.forceShow || forceRevealed.value) return true;
  if (onboardingQuery.isLoading.value) return false;
  if (state.value?.dismissed) return false;
  return true;
});

function toggleExpand(): void {
  manualExpanded.value = !isExpanded.value;
}

function toggleManualStep(stepId: string, autoDone: boolean): void {
  if (autoDone) return;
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
  patchMutation.mutate({ dismissed: true, completed: allCompleted.value });
  ui.notify("info", "已收起新手入门进度条", "后续随时可在「系统设置」重新唤出");
}

function goStep(route: string, order: number): void {
  patchMutation.mutate({ current_step: order });
  void router.push(route);
}
</script>

<template>
  <QueryErrorBanner
    v-if="shouldRender && onboardingQuery.isError.value"
    :title="state ? '新手引导刷新失败，当前显示上次进度' : '新手引导读取失败'"
    :message="onboardingQuery.error.value?.message"
    :retrying="onboardingQuery.isFetching.value"
    @retry="onboardingQuery.refetch()"
  />
  <section
    v-if="shouldRender && (state || !onboardingQuery.isError.value)"
    ref="sectionRef"
    data-testid="quickstart-checklist"
    class="nexus-card overflow-hidden"
    :class="allCompleted && !isExpanded ? 'border-emerald-500/35' : 'border-sky-500/30'"
  >
    <!-- 全部 4/4 完成且折叠态：单行精致翠绿微光胶囊（为老用户释放首屏黄金视野） -->
    <div
      v-if="allCompleted && !isExpanded"
      class="flex flex-wrap items-center justify-between gap-2.5 bg-gradient-to-r from-emerald-500/10 via-teal-500/6 to-transparent px-4 py-2.5"
    >
      <div class="flex min-w-0 items-center gap-2.5 text-xs">
        <span class="flex h-6 w-6 shrink-0 items-center justify-center rounded-lg bg-emerald-500/15 text-emerald-600 dark:text-emerald-400">
          <CheckCircle2 class="h-3.5 w-3.5" />
        </span>
        <span class="font-semibold text-emerald-700 dark:text-emerald-300">全部四步已就绪（4 / 4）</span>
        <span class="hidden truncate text-nexus-muted sm:inline">
          算力来源、在线节点、模型部署和接口调用均已完成。
        </span>
      </div>
      <div class="flex shrink-0 items-center gap-1.5">
        <button
          type="button"
          class="inline-flex items-center gap-1 rounded-xl bg-emerald-600 px-3 py-1 text-xs font-semibold text-white shadow-sm transition hover:bg-emerald-500"
          @click="router.push('/playground')"
        >
          <Sparkles class="h-3 w-3" />
          去试验场体验
          <ArrowRight class="h-3 w-3" />
        </button>
        <button
          type="button"
          class="rounded-lg border border-nexus-border bg-nexus-surface/80 px-2.5 py-1 text-[11px] text-nexus-muted transition hover:text-nexus-text"
          @click="toggleExpand"
        >
          展开回看
        </button>
        <button
          type="button"
          class="rounded-lg p-1 text-nexus-muted transition hover:bg-nexus-elevated hover:text-nexus-text"
          title="不再显示此入门进度条"
          aria-label="关闭新手引导"
          @click="handleDismiss"
        >
          <X class="h-3.5 w-3.5" />
        </button>
      </div>
    </div>

    <!-- 展开态或未满 4/4：完整引导头部 + 进度条 + 四步卡片 -->
    <template v-else>
      <div
        class="flex flex-wrap items-center justify-between gap-3 border-b border-nexus-border bg-sky-500/[0.06] px-4 py-3 sm:px-5"
      >
        <div class="flex min-w-0 items-center gap-2.5">
          <div
            class="flex h-8 w-8 shrink-0 items-center justify-center rounded-xl bg-gradient-to-br from-sky-500/20 to-indigo-500/20 text-sky-600 dark:text-sky-400"
          >
            <Compass class="h-4 w-4" />
          </div>
          <div class="min-w-0">
            <div class="flex flex-wrap items-center gap-2">
              <h3 class="text-sm font-semibold text-nexus-text">四步快速上手路线图</h3>
              <span
                class="rounded-full bg-sky-500/15 px-2 py-0.5 font-mono text-[11px] font-semibold text-sky-700 tabular-nums dark:text-sky-300"
              >
                已完成 {{ completedCount }} / {{ STEPS.length }}（{{ progressPercent }}%）
              </span>
            </div>
            <p class="mt-0.5 truncate text-xs text-nexus-muted">
              {{
                nextRecommendedStep
                  ? `推荐下一步：${nextRecommendedStep.title} —— ${nextRecommendedStep.subtitle}`
                  : "全部四步已就绪！您现在可以随时前往「统一网关试验场」体验多模态模型。"
              }}
            </p>
          </div>
        </div>

        <div class="flex shrink-0 items-center gap-1.5">
          <button
            v-if="nextRecommendedStep"
            type="button"
            class="nexus-btn-primary py-1.5"
            @click="goStep(nextRecommendedStep.route, nextRecommendedStep.order)"
          >
            {{ nextRecommendedStep.actionLabel }}
            <ArrowRight class="h-3.5 w-3.5" />
          </button>
          <button
            type="button"
            :aria-expanded="isExpanded"
            class="rounded-lg p-1.5 text-nexus-muted transition hover:bg-nexus-elevated hover:text-nexus-text"
            :title="isExpanded ? '折叠步骤详情' : '展开步骤详情'"
            @click="toggleExpand"
          >
            <ChevronUp v-if="isExpanded" class="h-4 w-4" />
            <ChevronDown v-else class="h-4 w-4" />
          </button>
          <button
            type="button"
            class="rounded-lg p-1.5 text-nexus-muted transition hover:bg-nexus-elevated hover:text-nexus-text"
            title="不再自动显示此入门进度条"
            @click="handleDismiss"
          >
            <X class="h-4 w-4" />
          </button>
        </div>
      </div>

      <div
        class="h-1 w-full bg-nexus-elevated"
        role="progressbar"
        aria-label="新手上手进度"
        aria-valuemin="0"
        aria-valuemax="100"
        :aria-valuenow="progressPercent"
      >
        <div
          class="h-full bg-gradient-to-r from-sky-500 to-emerald-500 transition-all duration-300"
          :style="{ width: `${progressPercent}%` }"
        />
      </div>

      <div v-if="isExpanded" class="grid grid-cols-1 gap-3 p-4 sm:grid-cols-2 xl:grid-cols-4">
        <div
          v-for="step in resolvedSteps"
          :key="step.id"
          class="flex flex-col justify-between gap-3 rounded-xl border p-3.5 transition"
          :class="
            step.done
              ? 'border-emerald-500/35 bg-emerald-500/[0.06]'
              : nextRecommendedStep?.id === step.id
              ? 'border-sky-500/50 bg-sky-500/[0.06] ring-1 ring-sky-500/20'
              : 'border-nexus-border bg-nexus-elevated/55'
          "
        >
          <div class="space-y-1.5">
            <div class="flex items-center justify-between gap-2">
              <button
                type="button"
                :disabled="step.autoDone || patchMutation.isPending.value"
                class="inline-flex items-center gap-1.5 text-xs font-semibold transition"
                :class="
                  step.done
                    ? 'text-emerald-700 dark:text-emerald-300'
                    : 'text-nexus-text hover:text-sky-600'
                "
                :title="step.autoDone ? '已由后端环境实时探测完成' : '点击手工标记完成状态'"
                @click="toggleManualStep(step.id, step.autoDone)"
              >
                <CheckCircle2 v-if="step.done" class="h-4 w-4 shrink-0 text-emerald-500" />
                <Circle v-else class="h-4 w-4 shrink-0 text-nexus-muted" />
                <span>{{ step.order }}. {{ step.title }}</span>
              </button>
              <component :is="step.icon" class="h-3.5 w-3.5 shrink-0 text-nexus-muted" />
            </div>
            <p class="text-[11px] leading-relaxed text-nexus-muted">{{ step.subtitle }}</p>
          </div>

          <div class="flex items-center justify-between gap-2 pt-1 text-[11px]">
            <span
              class="font-medium"
              :class="step.done ? 'text-emerald-600 dark:text-emerald-400' : 'text-nexus-muted'"
            >
              {{ step.autoDone ? "已自动检测达标" : step.done ? "已标记完成" : "待完成" }}
            </span>
            <button
              type="button"
              class="inline-flex items-center gap-0.5 font-medium text-sky-600 hover:underline dark:text-sky-400"
              @click="goStep(step.route, step.order)"
            >
              {{ step.actionLabel }}
              <ArrowRight class="h-3 w-3" />
            </button>
          </div>
        </div>
      </div>
    </template>
  </section>
</template>
