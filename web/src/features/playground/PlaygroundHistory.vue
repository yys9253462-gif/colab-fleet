<script setup lang="ts">
// 统一网关试验场历史归档列表（支持百条级模态筛选、关键词检索、星标置顶持久化、每页 10 条分页与一键复用复测）
import { computed, onBeforeUnmount, onMounted, ref, watch } from "vue";
import { ChevronLeft, ChevronRight, History, RotateCcw, Search, Star, Trash2, X } from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import { formatShortTime } from "@/shared/utils/format";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import ConfirmActionModal from "@/shared/components/ConfirmActionModal.vue";
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
import { isTranscriptionModelName } from "./audioCapabilities";

type PlaygroundTask = components["schemas"]["PlaygroundTask"];

const STARRED_TASKS_KEY = "nexus_v2_playground_starred_tasks";
const STAR_LIMIT = 200;
const PAGE_SIZE = 10;

const MODALITY_FILTERS = [
  { key: "all", label: "全部" },
  { key: "chat", label: "对话" },
  { key: "image", label: "生图" },
  { key: "video", label: "视频" },
  { key: "audio", label: "音频" },
  { key: "transcription", label: "转写" }
] as const;

function readStarredTaskIds(): string[] | null {
  let raw: string | null;
  try {
    raw = localStorage.getItem(STARRED_TASKS_KEY);
  } catch {
    // 无权读取时不能用空列表覆盖已经保存的收藏。
    return null;
  }
  if (!raw) return [];
  try {
    const parsed = JSON.parse(raw);
    const ids = Array.isArray(parsed) ? parsed.filter((x): x is string => typeof x === "string") : [];
    return [...new Set(ids)].slice(0, STAR_LIMIT);
  } catch {
    return [];
  }
}

const props = defineProps<{
  tasks: PlaygroundTask[];
  hasHistory: boolean;
  loading: boolean;
  error?: string;
  deleteTask: (id: string) => Promise<boolean>;
}>();

const emit = defineEmits<{
  (e: "retry"): void;
  (e: "reuse", task: PlaygroundTask): void;
}>();

const pendingDelete = ref<PlaygroundTask | null>(null);
const deleting = ref(false);
const modalityFilter = ref<string>("all");
const searchKeyword = ref("");
const onlyStarred = ref(false);
const starredIds = ref<string[]>(readStarredTaskIds() ?? []);
const currentPage = ref(1);

// 存储受限时保留本页的逐项选择，避免后续读取或其他标签的更新抹掉这些选择。
const unsavedStars = new Map<string, boolean>();
function mergeStars(saved: string[]): string[] {
  const ids = saved.filter(id => !unsavedStars.has(id));
  for (const [id, selected] of unsavedStars) {
    if (selected) ids.unshift(id);
  }
  return ids.slice(0, STAR_LIMIT);
}

function syncStars(event: StorageEvent): void {
  if (event.key !== null && event.key !== STARRED_TASKS_KEY) return;
  // 事件到达时可能已有下一笔更新，只读当前值，不向其他标签回写。
  const saved = readStarredTaskIds();
  if (saved !== null) starredIds.value = mergeStars(saved);
}
onMounted(() => window.addEventListener("storage", syncStars));
onBeforeUnmount(() => window.removeEventListener("storage", syncStars));

watch([modalityFilter, searchKeyword, onlyStarred], () => {
  currentPage.value = 1;
});

const starredSet = computed(() => new Set(starredIds.value));

function effectiveTaskType(task: PlaygroundTask): string {
  const raw = (task.task_type || "").toLowerCase();
  const paramsObj = (task.params && typeof task.params === "object" ? task.params : {}) as Record<string, unknown>;
  if (
    raw === "transcription" ||
    String(paramsObj.operation || "").toLowerCase() === "transcription" ||
    (raw === "audio" && isTranscriptionModelName(task.model))
  ) {
    return "transcription";
  }
  return raw;
}

const filteredTasks = computed(() => {
  const kw = searchKeyword.value.trim().toLowerCase();
  const list = props.tasks.filter((task) => {
    const typeKey = effectiveTaskType(task);
    if (modalityFilter.value !== "all" && typeKey !== modalityFilter.value) return false;
    if (onlyStarred.value && !starredSet.value.has(task.id)) return false;
    if (kw) {
      const hay = `${task.model} ${task.prompt} ${task.output_text || ""}`.toLowerCase();
      if (!hay.includes(kw)) return false;
    }
    return true;
  });
  // 星标收藏置顶，同级保留服务端时间倒序
  return [...list].sort((a, b) => {
    const sa = starredSet.value.has(a.id) ? 1 : 0;
    const sb = starredSet.value.has(b.id) ? 1 : 0;
    return sb - sa;
  });
});

const totalPages = computed(() => Math.max(1, Math.ceil(filteredTasks.value.length / PAGE_SIZE)));
watch(totalPages, pages => { currentPage.value = Math.min(currentPage.value, pages); });
const safePage = computed(() => Math.min(currentPage.value, totalPages.value));
const pagedTasks = computed(() => {
  const start = (safePage.value - 1) * PAGE_SIZE;
  return filteredTasks.value.slice(start, start + PAGE_SIZE);
});

async function setStar(id: string, selected: boolean): Promise<void> {
  // 按点击时的意图新增或移除这一项，不能对刚从其他标签读来的最新状态再次取反。
  const apply = () => {
    unsavedStars.delete(id);
    unsavedStars.set(id, selected);
    const saved = readStarredTaskIds();
    starredIds.value = mergeStars(saved ?? starredIds.value);
    if (saved === null) return;
    try {
      localStorage.setItem(STARRED_TASKS_KEY, JSON.stringify(starredIds.value));
      unsavedStars.clear();
    } catch {
      // 本标签仍可收藏和撤销，下次操作时再尝试合并保存。
    }
  };
  try {
    if (navigator.locks) {
      await navigator.locks.request(STARRED_TASKS_KEY, apply);
      return;
    }
  } catch {
    // 浏览器不允许使用 Web Locks 时仍在写入前合并最新收藏。
  }
  apply();
}

const TASK_TYPE_LABEL: Record<string, string> = {
  chat: "对话",
  image: "生图",
  video: "视频",
  audio: "音频",
  transcription: "转写",
  embedding: "向量"
};

function labelOfTaskType(task: PlaygroundTask): string {
  const key = effectiveTaskType(task);
  return TASK_TYPE_LABEL[key] || key || "测试";
}

function toneOfTaskType(task: PlaygroundTask): "info" | "success" | "warning" | "neutral" {
  const key = effectiveTaskType(task);
  if (key === "audio" || key === "transcription") return "success";
  if (key === "video") return "warning";
  if (key === "chat" || key === "image") return "info";
  return "neutral";
}

async function confirmDelete(): Promise<void> {
  const target = pendingDelete.value;
  if (!target || deleting.value) return;
  deleting.value = true;
  try {
    if (await props.deleteTask(target.id)) {
      await setStar(target.id, false);
      pendingDelete.value = null;
    }
  } finally {
    deleting.value = false;
  }
}

function resetFilters(): void {
  modalityFilter.value = "all";
  searchKeyword.value = "";
  onlyStarred.value = false;
  currentPage.value = 1;
}
</script>

<template>
  <section class="playground-history nexus-card">
    <div class="archive-bar">
      <div class="flex flex-wrap items-center gap-2">
        <h3 class="archive-heading"><span class="history-mark"><History aria-hidden="true" /></span>试验场归档记录<span v-if="hasHistory">（{{ tasks.length }}）</span></h3>
        <span v-if="tasks.length" class="text-xs text-nexus-muted">可按类型和关键词检索，收藏或复用历史记录。</span>
      </div>
      <div v-if="tasks.length > 0" class="history-tools">
        <div class="history-filters" role="group" aria-label="按类型筛选归档">
          <button
            v-for="m in MODALITY_FILTERS"
            :key="m.key"
            type="button"
            :aria-pressed="modalityFilter === m.key"
            @click="modalityFilter = m.key"
          >
            {{ m.label }}
          </button>
        </div>
        <button
          type="button"
          :aria-pressed="onlyStarred"
          class="nexus-btn-secondary min-h-11 sm:min-h-9"
          :class="
            onlyStarred
              ? 'border-amber-500/45 bg-amber-500/15 text-amber-700 dark:text-amber-300'
              : 'border-nexus-border bg-nexus-elevated text-nexus-muted hover:text-nexus-text'
          "
          @click="onlyStarred = !onlyStarred"
        >
          <Star class="h-3 w-3" :class="onlyStarred ? 'fill-amber-400 text-amber-500' : ''" />
          收藏
        </button>
        <div class="history-search">
          <Search class="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-nexus-muted" />
          <input
            v-model="searchKeyword"
            type="text"
            placeholder="搜模型或提示词..."
            aria-label="搜索归档记录" class="nexus-input pl-8 pr-7"
          />
          <button
            v-if="searchKeyword"
            type="button"
            aria-label="清空搜索"
            class="absolute right-1.5 top-1/2 -translate-y-1/2 text-nexus-muted hover:text-nexus-text"
            @click="searchKeyword = ''"
          >
            <X class="h-3 w-3" />
          </button>
        </div>
      </div>
    </div>

    <QueryErrorBanner
      v-if="error"
      :title="hasHistory ? '归档刷新失败，当前显示上次记录' : '归档记录读取失败'"
      :message="error"
      :retrying="loading"
      @retry="emit('retry')"
    />
    <p v-if="loading && !hasHistory && !error" class="archive-empty">正在读取归档记录…</p>
    <div v-else-if="hasHistory && tasks.length === 0 && !error" class="archive-empty">
      暂无试验场归档记录，完成对话、生成或转写后，可在这里查看和复用。
    </div>
    <div v-else-if="tasks.length > 0 && filteredTasks.length === 0" class="space-y-2 py-6 text-center text-nexus-muted">
      <p>当前筛选条件下没有匹配的归档记录。</p>
      <button type="button" class="text-sky-600 hover:underline dark:text-sky-400" @click="resetFilters">
        重置全部筛选
      </button>
    </div>
    <template v-else-if="pagedTasks.length">
      <div class="history-list">
        <div
          v-for="task in pagedTasks"
          :key="task.id"
          class="history-item" :class="{ pinned: starredSet.has(task.id) }"
        >
          <div class="min-w-0 space-y-1">
            <div class="flex flex-wrap items-center gap-2">
              <StatusBadge :tone="toneOfTaskType(task)" :label="labelOfTaskType(task)" size="xs" />
              <span class="history-model">{{ task.model }}</span>
              <span class="text-[11px] text-nexus-muted">{{ formatShortTime(task.created_at) }}</span>
            </div>
            <p class="line-clamp-1 text-nexus-muted">提示词：{{ task.prompt }}</p>
            <p v-if="task.output_text" class="line-clamp-1 text-nexus-text">
              结果：{{ task.output_text }}
            </p>
          </div>
          <div class="history-actions">
            <button
              type="button"
              :title="starredSet.has(task.id) ? '取消收藏' : '星标收藏置顶'"
              class="rounded-lg p-1.5 transition"
              :class="
                starredSet.has(task.id)
                  ? 'text-amber-500 hover:bg-amber-500/10'
                  : 'text-nexus-muted hover:bg-nexus-elevated hover:text-amber-500'
              "
              @click="setStar(task.id, !starredSet.has(task.id))"
            >
              <Star class="h-3.5 w-3.5" :class="starredSet.has(task.id) ? 'fill-amber-400' : ''" />
            </button>
            <button
              type="button"
              class="inline-flex items-center gap-1 whitespace-nowrap rounded-lg border border-nexus-border bg-nexus-elevated px-2 py-1 text-[11px] text-nexus-muted transition hover:border-sky-500/40 hover:text-sky-600 dark:hover:text-sky-400"
              title="复用该条记录的模态、模型与提示词"
              @click="emit('reuse', task)"
            >
              <RotateCcw class="h-3 w-3" />
              复用
            </button>
            <button
              type="button"
              class="rounded-lg p-1.5 text-nexus-muted hover:bg-rose-500/10 hover:text-rose-600"
              title="删除记录"
              @click="pendingDelete = task"
            >
              <Trash2 class="h-3.5 w-3.5" />
            </button>
          </div>
        </div>
      </div>

      <div
        v-if="totalPages > 1"
        class="flex flex-wrap items-center justify-between gap-2 border-t border-nexus-border pt-2.5 text-[11px]"
      >
        <span class="font-mono text-nexus-muted tabular-nums">
          第 {{ safePage }} / {{ totalPages }} 页 · 匹配 {{ filteredTasks.length }} 条
        </span>
        <div class="flex items-center gap-1.5">
          <button
            type="button"
            :disabled="safePage <= 1"
            class="nexus-btn-secondary px-2 py-1 text-[11px] disabled:opacity-45"
            @click="currentPage = Math.max(1, safePage - 1)"
          >
            <ChevronLeft class="h-3 w-3" />
            上一页
          </button>
          <button
            type="button"
            :disabled="safePage >= totalPages"
            class="nexus-btn-secondary px-2 py-1 text-[11px] disabled:opacity-45"
            @click="currentPage = Math.min(totalPages, safePage + 1)"
          >
            下一页
            <ChevronRight class="h-3 w-3" />
          </button>
        </div>
      </div>
    </template>

    <ConfirmActionModal
      :open="Boolean(pendingDelete)"
      :loading="deleting"
      title="确认删除该条试验场归档"
      :description="`确定移除模型「${pendingDelete?.model || ''}」的测试留档记录吗？`"
      tone="danger"
      confirm-label="确认删除"
      @update:open="(v) => { if (!v) pendingDelete = null; }"
      @confirm="confirmDelete"
    />
  </section>
</template>

<style scoped>
.playground-history {
  container: archive / inline-size;
  display: grid;
  grid-template-columns: minmax(0,1fr);
  gap: .875rem;
  min-width: 0;
  padding: var(--studio-pad);
  font-size: var(--studio-small);
  overflow-wrap: anywhere;
}
.archive-bar, .history-tools, .history-filters, .archive-heading, .history-item, .history-actions {
  min-width: 0;
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: .5rem;
}
.archive-bar, .history-item { justify-content: space-between; }
.archive-heading { font-weight: 650; font-size: calc(1rem * var(--nexus-font-scale)); gap: .375rem; }
.history-mark {
  display: grid;
  place-items: center;
  flex: none;
  width: 2rem;
  height: 2rem;
  border-radius: .625rem;
  background: var(--nexus-accent-soft);
  color: var(--nexus-accent);
}
.history-mark svg { width: 1.125rem; height: 1.125rem; }
.history-tools { gap: .5rem; }
.history-filters { gap: .125rem; }
.history-filters button, .history-actions button {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  min-height: 2.25rem;
  border-radius: var(--nexus-control-radius);
}
.history-filters button {
  min-width: 0;
  padding: .25rem .625rem;
  color: var(--nexus-secondary);
  font-weight: 550;
}
.history-filters button:hover { background: var(--nexus-elevated); }
.history-filters button[aria-pressed="true"] { background: var(--nexus-accent-soft); color: var(--nexus-accent); font-weight: 650; }
.history-search { position: relative; flex: 1 1 13rem; min-width: 0; }
.history-search input { padding-inline: 2rem 1.75rem; background: var(--nexus-bg); }
.history-search input:focus { background: var(--nexus-surface); }
.history-list { display: grid; gap: .625rem; grid-template-columns: minmax(0,1fr); }
.history-item {
  padding: .8125rem;
  border-radius: .75rem;
  border: 1px solid var(--nexus-border);
  background: linear-gradient(115deg, rgb(var(--nexus-accent-rgb) / .035), transparent 65%);
  line-height: 1.65;
}
.history-item.pinned {
  border-color: rgb(245 158 11 / .38);
  background: linear-gradient(115deg, rgb(245 158 11 / .07), transparent 68%);
}
.history-item > div:first-child { flex: 1 1 13rem; }
.history-model { font-size: var(--studio-label); font-weight: 650; color: var(--nexus-text); }
.history-actions { gap: .25rem; margin-left: auto; }
.history-actions button { min-width: 2.25rem; }
.history-actions button:nth-child(2) {
  color: var(--nexus-accent);
  background: var(--nexus-accent-soft);
  border-color: transparent;
  font-size: var(--studio-small);
  padding-inline: .625rem;
  font-weight: 600;
}
.archive-empty {
  color: var(--nexus-muted);
  background: var(--nexus-bg);
  border-radius: .75rem;
  padding: 1rem;
  text-align: center;
  line-height: 1.65;
  text-wrap: pretty;
}
@container archive (max-width: 44rem) {
  .history-tools, .history-filters { width: 100%; }
  .history-filters button { flex: 1 1 auto; padding-inline: .25rem; }
  .history-search { flex: 1 1 9rem; }
}
@container archive (max-width: 27rem) {
  .history-item > div:first-child { flex-basis: 100%; }
  .history-item p { -webkit-line-clamp: 2; }
  .history-actions { flex-wrap: nowrap; width: 100%; padding-top: .5rem; border-top: 1px solid var(--nexus-border); }
  .history-actions button:nth-child(2) { flex: 1; }
  .history-filters button { flex: 1 1 4rem; }
}
@media (max-width: 639px), (pointer: coarse) {
  .history-actions button, .history-filters button { min-height: 2.75rem; min-width: 2.75rem; }
}
</style>
