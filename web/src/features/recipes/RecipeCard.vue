<script setup lang="ts">
import { computed } from "vue";
import { safeHref } from "@/shared/utils/safeUrl";
import {
  ArrowRight, Check, Copy, Cpu, Download, Edit3, ExternalLink, Rocket, Scale,
  SlidersHorizontal, Sparkles, Star, Trash2
} from "lucide-vue-next";
import ModelMark from "./ModelMark.vue";
import type { components } from "@/shared/api/schema.generated";
import StatusBadge, { type StatusTone } from "@/shared/components/StatusBadge.vue";
import {
  extractL4RecipeMeta,
  extractRecipeCapabilityBadges,
  formatCompactQuantTag,
  isBasaltRecipe,
  isFlagshipRecipe,
  isStrataRecipe,
  defaultVramGb,
  isTranscriptionRecipe,
  recipeRamBounds,
  splitRecipeTitle
} from "./vramEstimate";
import {
  resolveCommercialMeta,
  resolveGuideSpeedMeta,
  resolveGuideTierMeta,
  type RecipeWithGuide
} from "./recipeGuide";

type RecipeOut = RecipeWithGuide;

const props = defineProps<{
  recipe: RecipeOut;
  categoryLabel: string;
  fitLevel: "safe" | "tight" | "blocked" | "none";
  fitTone: StatusTone;
  fitLabel: string;
  referenceVramGb?: number;
  runningCount?: number;
  startingCount?: number;
  starred?: boolean;
  compared?: boolean;
  compareFull?: boolean;
  cloning?: boolean;
  highlighted?: boolean;
}>();

const emit = defineEmits<{
  (e: "matrix", rec: RecipeOut): void;
  (e: "clone", rec: RecipeOut): void;
  (e: "export", rec: RecipeOut): void;
  (e: "deploy", rec: RecipeOut): void;
  (e: "open-running", rec: RecipeOut): void;
  (e: "open-progress", rec: RecipeOut): void;
  (e: "pick-capability", keyword: string): void;
  (e: "race", rec: RecipeOut): void;
  (e: "edit", rec: RecipeOut): void;
  (e: "delete", rec: RecipeOut): void;
  (e: "toggle-star", rec: RecipeOut): void;
  (e: "toggle-compare", rec: RecipeOut): void;
}>();

const titleParts = computed(() => splitRecipeTitle(props.recipe.name));
const capabilityBadges = computed(() => extractRecipeCapabilityBadges(props.recipe));
const isAsrRecipe = computed(() => isTranscriptionRecipe(props.recipe));
const isFlagship = computed(() => isFlagshipRecipe(props.recipe));
const isStrata = computed(() => isStrataRecipe(props.recipe));
const isBasalt = computed(() => typeof isBasaltRecipe === "function" && isBasaltRecipe(props.recipe));
const strataFamily = computed(() =>
  typeof props.recipe.workflow_json?.strata_family === "string"
    ? props.recipe.workflow_json.strata_family.trim().toLowerCase()
    : ""
);
const isUd35 = computed(() =>
  !isBasalt.value &&
  /ud[-_ ]?v3\.5|ud-q[2-8]_k|abliterated-ud-gguf/i.test(
    `${props.recipe.id} ${props.recipe.name} ${props.recipe.model_repo || ""} ${props.recipe.default_quant || ""} ${props.recipe.description || ""}`
  )
);
const ramBounds = computed(() => recipeRamBounds(props.recipe));
const showRamTriple = computed(() => isStrata.value || ramBounds.value.estimatedRamGb > 0);
const compactQuantTag = computed(() => formatCompactQuantTag(props.recipe.default_quant));
const l4Meta = computed(() => extractL4RecipeMeta(props.recipe));
const guideTierMeta = computed(() => resolveGuideTierMeta(props.recipe));
const guideTier = computed(() => guideTierMeta.value?.tier ?? "");
const guideBadge = computed(() => (props.recipe.guide?.badge || "").trim());
const commercialMeta = computed(() => resolveCommercialMeta(props.recipe));
const guideSpeedMeta = computed(() => resolveGuideSpeedMeta(props.recipe));
const guideWhyChoose = computed(() => (props.recipe.guide?.why_choose || "").trim());
const guideAvoidWhen = computed(() => (props.recipe.guide?.avoid_when || "").trim());
const hasGuideSummary = computed(() => Boolean(guideWhyChoose.value || guideAvoidWhen.value));
const displaySceneChips = computed<string[]>(() => {
  const bestFor = props.recipe.guide?.best_for;
  if (Array.isArray(bestFor) && bestFor.length > 0) {
    return bestFor.filter((item) => typeof item === "string" && item.trim().length > 0).slice(0, 3);
  }
  return capabilityBadges.value.map((b) => b.label);
});
const isL4LargeGpuOnly = computed(
  () => l4Meta.value?.l4TierStatus === "large_gpu_only" && (Number(props.referenceVramGb) || 0) > 0 && (Number(props.referenceVramGb) || 0) <= 24.5
);

const displayCategoryLabel = computed(() => (isAsrRecipe.value ? "语音转写" : props.categoryLabel));

const vramPercent = computed<number | null>(() => {
  const refVram = Number(props.referenceVramGb) || 0;
  if (refVram <= 0) return null;
  return Math.round((defaultVramGb(props.recipe) / refVram) * 100);
});

const vramBarClass = computed(() => {
  if (props.fitLevel === "blocked") return "bg-rose-500";
  if (props.fitLevel === "tight") return "bg-amber-400";
  return "bg-emerald-500";
});
</script>

<template>
  <article
    class="recipe-card nexus-card-hover"
    :data-recipe-id="recipe.id"
    :data-kind="isAsrRecipe ? 'transcription' : recipe.category"
    :class="{
      'is-compared': compared,
      'is-starred': starred,
      'is-l4-large-only': isL4LargeGpuOnly,
      'is-highlighted': highlighted,
      'is-tier-flagship': guideTier === 'flagship'
    }"
  >
    <header class="recipe-heading">
      <span class="recipe-emblem">
        <ModelMark :kind="isAsrRecipe ? 'transcription' : recipe.category" />
      </span>
      <div class="min-w-0 flex-1">
        <h3 :title="recipe.name" class="line-clamp-2">
          {{ titleParts.mainTitle }}
        </h3>
        <p v-if="titleParts.tagline" :title="titleParts.tagline" class="mt-0.5 truncate text-nexus-muted">
          {{ titleParts.tagline }}
        </p>
      </div>
      <div class="header-actions">
        <button
          type="button"
          :title="starred ? '取消星标收藏' : '星标收藏并置顶'"
          :aria-label="starred ? '取消收藏' : '收藏模型'"
          :aria-pressed="!!starred"
          class="icon-action hover:text-amber-600"
          @click="emit('toggle-star', recipe)"
        >
          <Star class="h-4 w-4" :class="starred ? 'fill-amber-400 text-amber-600 dark:text-amber-300' : ''" />
        </button>
        <button
          type="button"
          :disabled="!compared && compareFull"
          :title="compared ? '移出并排对比' : compareFull ? '最多同时对比 3 款模型' : '加入并排对比'"
          :aria-pressed="!!compared"
          class="compare-action"
          :class="compared ? 'bg-nexus-accent-soft text-nexus-accent' : 'text-nexus-muted'"
          @click="emit('toggle-compare', recipe)"
        >
          <Check v-if="compared" class="h-3.5 w-3.5" />
          <Scale v-else class="h-3.5 w-3.5" />
          <span>{{ compared ? "已选" : "对比" }}</span>
        </button>
      </div>
    </header>

    <div v-if="recipe.model_repo || recipe.params_b > 0" class="repo-meta">
      <a
        v-if="recipe.model_repo"
        :href="safeHref(recipe.source_url) || `https://huggingface.co/${recipe.model_repo}`"
        target="_blank"
        rel="noreferrer"
        class="repo-link"
        :title="recipe.model_repo"
      >
        <span class="truncate">{{ recipe.model_repo }}</span>
        <ExternalLink class="h-3 w-3 shrink-0" />
      </a>
      <span v-if="recipe.params_b > 0" class="model-size nexus-display num-tabular">{{ recipe.params_b }}B</span>
    </div>

    <div class="model-tags">
      <span class="category-tag">{{ displayCategoryLabel }}</span>
      <span
        v-if="guideTierMeta"
        data-testid="guide-tier-badge"
        class="guide-tier-badge"
        :class="guideTierMeta.className"
        :title="`选型推荐分级：${guideTierMeta.label}`"
      >
        <Sparkles v-if="guideTierMeta.tier === 'flagship'" class="h-3 w-3" />
        {{ guideTierMeta.label }}
      </span>
      <span v-else-if="isFlagship" title="同类模型中的旗舰推荐" class="flagship">
        <Sparkles class="h-3 w-3" />旗舰
      </span>
      <span
        v-if="guideBadge"
        data-testid="guide-badge"
        class="guide-badge"
        :title="guideBadge"
      >{{ guideBadge }}</span>
      <span
        v-if="commercialMeta"
        data-testid="guide-commercial-badge"
        class="guide-commercial-badge"
        :class="commercialMeta.className"
        :title="commercialMeta.title"
      >{{ commercialMeta.label }}</span>
      <span
        v-if="isBasalt"
        data-testid="basalt-engine-badge"
        title="Basalt Blackwell 引擎：原生 sm_120 硬件加速，内置 PLE + 视觉 + DFlash2，仅支持 G4-Blackwell-96GB"
        class="inline-flex items-center rounded-md border border-cyan-500/40 bg-cyan-500/12 px-1.5 py-0.5 text-[10px] font-medium text-cyan-800 dark:text-cyan-300"
      >Basalt Blackwell 引擎</span>
      <span
        v-if="isStrata"
        title="Strata 混合分层引擎：热专家驻留显存 + 冷专家常驻内存 + 整卡独占运行（禁止同卡混部）"
        class="inline-flex items-center rounded-md border border-indigo-500/35 bg-indigo-500/12 px-1.5 py-0.5 text-[10px] font-medium text-indigo-800 dark:text-indigo-300"
      >{{ strataFamily === "q4_lite" ? "Strata 混合分层 · q4_lite" : "Strata 混合分层" }}</span>
      <span
        v-if="isUd35"
        data-testid="ud35-badge"
        title="Unsloth Dynamic v3.5 量化：支持分档 PLE 驻留内存卸载，兼顾显存占用与高精度推理"
        class="inline-flex items-center rounded-md border border-teal-500/35 bg-teal-500/12 px-1.5 py-0.5 text-[10px] font-medium text-teal-800 dark:text-teal-300"
      >UD v3.5</span>
      <span
        v-if="showRamTriple && compactQuantTag"
        :title="`默认权重精度档位：${recipe.default_quant || compactQuantTag}`"
        class="inline-flex items-center rounded-md border border-nexus-border bg-nexus-elevated px-1.5 py-0.5 font-mono text-[10px] font-medium text-nexus-secondary"
      >{{ compactQuantTag }}</span>
      <span
        v-if="!commercialMeta && l4Meta?.licenseWarning"
        :title="l4Meta.licenseWarning"
        class="inline-flex items-center rounded-md border border-rose-500/35 bg-rose-500/12 px-1.5 py-0.5 text-[10px] font-medium text-rose-800 dark:text-rose-300"
      >{{ l4Meta.licenseWarning }}</span>
      <span
        v-if="recipe.default_quant === 'nvfp4'"
        title="Blackwell 原生 4 比特张量核心满血格式，仅支持 G4-Blackwell-96GB（SM120）及 Blackwell 架构显卡"
        class="inline-flex items-center rounded-md border border-sky-500/35 bg-sky-500/12 px-1.5 py-0.5 text-[10px] font-medium text-sky-800 dark:text-sky-300"
      >G4 原生 NVFP4</span>
      <span
        v-if="l4Meta?.l4TierStatus === 'large_gpu_only' && (isL4LargeGpuOnly || recipe.default_quant !== 'nvfp4')"
        title="默认显存或硬件架构超出 L4 24GB 范围，请使用 A100/G4 大卡运行"
        class="inline-flex items-center rounded-md border border-slate-500/35 bg-slate-500/12 px-1.5 py-0.5 text-[10px] font-medium text-slate-700 dark:text-slate-300"
      >大卡专属 · L4 不可用</span>
      <span
        v-if="recipe.requires_hf_token"
        title="该仓库为 HuggingFace 门禁模型，部署前需在官网模型页同意协议并配置访问令牌"
        class="inline-flex items-center rounded-md border border-amber-500/35 bg-amber-500/12 px-1.5 py-0.5 text-[10px] font-medium text-amber-800 dark:text-amber-300"
      >需 HF 令牌</span>
      <span v-if="!recipe.builtin" class="text-nexus-accent">自定义</span>
      <button
        v-for="chip in displaySceneChips"
        :key="chip"
        type="button"
        :title="`点击一键筛选所有「${chip}」模型`"
        class="capability"
        @click="emit('pick-capability', chip)"
      >{{ chip }}</button>
      <button
        v-if="(runningCount || 0) > 0"
        type="button"
        data-testid="recipe-running-experience-btn"
        title="该模型已有就绪在线实例运行中，点击直达体验避免重复部署"
        class="inline-flex items-center gap-1 rounded-md bg-emerald-500/10 px-2 py-1 text-emerald-800 hover:bg-emerald-500/20 dark:text-emerald-300"
        @click="emit('open-running', recipe)"
      >
        运行中{{ (runningCount || 0) > 1 ? ` ×${runningCount}` : "" }} · 去体验
        <ArrowRight class="h-3 w-3" />
      </button>
      <button
        v-else-if="(startingCount || 0) > 0"
        type="button"
        data-testid="recipe-starting-progress-btn"
        title="该模型正在拉取权重或加载中，尚未就绪推理，点击查看部署进度"
        class="inline-flex items-center gap-1 rounded-md bg-amber-500/12 px-2 py-1 text-amber-800 hover:bg-amber-500/20 dark:text-amber-300"
        @click="emit('open-progress', recipe)"
      >
        启动中 / 加载中{{ (startingCount || 0) > 1 ? ` ×${startingCount}` : "" }} · 查看进度
        <ArrowRight class="h-3 w-3" />
      </button>
      <button
        v-if="(runningCount || 0) > 0 && (startingCount || 0) > 0"
        type="button"
        data-testid="recipe-extra-starting-btn"
        title="该配方另有正在部署启动中的实例，点击查看进度"
        class="inline-flex items-center gap-1 rounded-md bg-amber-500/10 px-1.5 py-0.5 text-[10px] text-amber-800 hover:bg-amber-500/20 dark:text-amber-300"
        @click="emit('open-progress', recipe)"
      >
        另有 {{ startingCount }} 个启动中
      </button>
    </div>

    <div v-if="hasGuideSummary" class="guide-summary" :title="recipe.description">
      <p v-if="guideWhyChoose" data-testid="guide-why-choose" class="guide-why-choose line-clamp-2">
        <span class="guide-inline-tag is-why">推荐</span>{{ guideWhyChoose }}
      </p>
      <p v-if="guideAvoidWhen" data-testid="guide-avoid-when" class="guide-avoid-when line-clamp-2">
        <span class="guide-inline-tag is-avoid">注意</span>{{ guideAvoidWhen }}
      </p>
    </div>
    <p v-else :title="recipe.description" class="model-description line-clamp-2">{{ recipe.description }}</p>

    <div class="resource-estimate" :data-level="fitLevel" role="group" aria-label="资源预估">
      <dl v-if="showRamTriple" class="specs num-tabular text-nexus-muted" data-testid="strata-triple-specs">
        <div title="热专家池与常驻主干预估显存（需整卡独占）">
          <dt>显存</dt><dd>{{ defaultVramGb(recipe) }} GB</dd>
        </div>
        <div :title="ramBounds.supportsLowRam ? `常规常驻需 ${ramBounds.estimatedRamGb} GiB 系统内存，低内存模式最低 ${ramBounds.minRamGb} GiB` : `预计需 ${ramBounds.estimatedRamGb} GiB 系统内存`">
          <dt>内存</dt>
          <dd>
            {{ ramBounds.estimatedRamGb }} GB
            <span v-if="ramBounds.supportsLowRam && ramBounds.minRamGb < ramBounds.estimatedRamGb" class="block text-[10px] font-normal text-nexus-muted">低至 {{ ramBounds.minRamGb }}G</span>
          </dd>
        </div>
        <div title="含主权重、伴生组件与外置查表的预计磁盘占用">
          <dt>磁盘</dt><dd>{{ recipe.estimated_disk_gb }} GB</dd>
        </div>
      </dl>
      <dl v-else class="specs num-tabular text-nexus-muted">
        <div title="默认参数预估显存">
          <dt>显存</dt><dd>{{ defaultVramGb(recipe) }} GB</dd>
        </div>
        <div title="预计磁盘占用">
          <dt>磁盘</dt><dd>{{ recipe.estimated_disk_gb }} GB</dd>
        </div>
        <div v-if="compactQuantTag" class="quant-tag" title="默认权重精度档位">
          <dt>精度</dt><dd>{{ compactQuantTag }}</dd>
        </div>
      </dl>
      <div v-if="vramPercent !== null" class="vram-track" role="meter" aria-valuemin="0" aria-valuemax="100"
        :aria-valuenow="Math.min(100, Math.max(0, vramPercent))" :aria-valuetext="`占参考卡容量的 ${vramPercent}%`" aria-label="预计显存占用"
        :title="`预计占参考卡显存的 ${vramPercent}%`">
        <div class="h-full rounded-full" :class="vramBarClass"
          :style="{ width: `${Math.min(100, Math.max(3, vramPercent))}%` }" />
        <span class="absolute inset-y-0 w-0.5 bg-rose-500/80" style="left: 92%" title="92% 安全显存红线" />
      </div>
      <div class="capacity-row">
        <span class="recommendation" :title="recipe.default_gpu"><Cpu aria-hidden="true" />{{ recipe.default_gpu }}</span>
        <span class="inline-flex min-w-0 flex-wrap items-center gap-1.5">
          <span v-if="vramPercent !== null" class="nexus-display text-nexus-muted" :title="`预计占参考卡显存的 ${vramPercent}%`">{{ vramPercent }}%</span>
          <StatusBadge :tone="fitTone" dot :label="fitLabel" size="xs" />
        </span>
      </div>
      <div v-if="guideSpeedMeta" class="l4-telemetry" aria-label="推理速度与显存分项账">
        <div v-if="guideSpeedMeta.summaryText || guideSpeedMeta.pillLabel" class="l4-speed-row">
          <span
            v-if="guideSpeedMeta.pillLabel"
            class="l4-source-pill"
            :class="guideSpeedMeta.verified ? 'is-measured' : 'is-estimated'"
          >{{ guideSpeedMeta.pillLabel }}</span>
          <span class="l4-speed-text" :title="guideSpeedMeta.summaryText">
            {{ guideSpeedMeta.summaryText }}
          </span>
        </div>
        <p v-if="guideSpeedMeta.vramLedger" class="l4-ledger-text line-clamp-1" :title="guideSpeedMeta.vramLedger">
          显存账：{{ guideSpeedMeta.vramLedger }}
        </p>
      </div>
    </div>

    <div v-if="!recipe.builtin" class="custom-actions">
      <button type="button" title="编辑自定义配方" aria-label="编辑自定义配方" class="nexus-btn-secondary flex-1" @click="emit('edit', recipe)">
        <Edit3 class="h-3.5 w-3.5" />编辑配方
      </button>
      <button type="button" title="删除自定义配方" aria-label="删除自定义配方" class="nexus-btn-danger flex-1" @click="emit('delete', recipe)">
        <Trash2 class="h-3.5 w-3.5" />删除配方
      </button>
    </div>
    <footer class="model-actions" :class="{ 'needs-gpu': fitLevel === 'blocked' }">
      <button
        type="button" title="导出脱敏配方模板（JSON）" aria-label="导出脱敏配方模板"
        class="icon-action" @click="emit('export', recipe)"
      >
        <Download class="h-4 w-4" />
      </button>
      <button type="button" title="六档显卡显存预检矩阵" class="nexus-btn-secondary px-2" @click="emit('matrix', recipe)">
        <SlidersHorizontal class="h-3.5 w-3.5" aria-hidden="true" />
        测算
      </button>
      <button type="button" :disabled="cloning" title="克隆为可自定义编辑的本地副本" class="nexus-btn-secondary px-2" @click="emit('clone', recipe)">
        <Copy class="h-3.5 w-3.5" aria-hidden="true" />
        克隆
      </button>
      <button
        v-if="fitLevel === 'blocked'"
        type="button" title="默认参数预估超过参考卡空卡安全线，按所需容量抢卡"
        class="nexus-btn-secondary flex-auto px-2 text-amber-800 dark:text-amber-300"
        @click="emit('race', recipe)"
      >
        去抢大卡
        <ArrowRight class="h-3.5 w-3.5" aria-hidden="true" />
      </button>
      <button
        type="button" class="nexus-btn-primary deploy-button"
        :title="fitLevel === 'blocked' ? '仍可在向导中降量化或换卡部署' : undefined"
        @click="emit('deploy', recipe)"
      >
        <Rocket class="h-3.5 w-3.5" />
        {{ fitLevel === "blocked" ? "部署" : "一键部署" }}
      </button>
    </footer>
  </article>
</template>

<style scoped src="./recipeCard.css"></style>
