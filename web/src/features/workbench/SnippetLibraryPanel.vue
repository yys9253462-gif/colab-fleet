<script setup lang="ts">
// 远端工作台常用命令书签库子组件（严格英文分类枚举 + 中文展示标签、统一高对比主按钮、支持筛选与增删改执行）
import { computed, ref, watch } from "vue";
import { useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import { Bookmark, Edit3, Play, Plus, Search, Trash2 } from "lucide-vue-next";
import { decodeSnippet, encodeSnippet } from "./consoleState";
import { apiFetch } from "@/shared/api/client";
import { useUiStore } from "@/shared/stores/uiStore";
import type { components } from "@/shared/api/schema.generated";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import ConfirmActionModal from "@/shared/components/ConfirmActionModal.vue";
import EmptyState from "@/shared/components/EmptyState.vue";
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
import CopyButton from "@/shared/components/CopyButton.vue";

export type SnippetItem = components["schemas"]["Snippet"];
type SnippetPatch = components["schemas"]["SnippetPatchInput"];

interface SnippetSaveRequest {
  id?: string;
  revision: number;
  title: string;
  body: SnippetPatch;
  original?: SnippetItem | null;
}

type SnippetCategoryKey = "general" | "gpu" | "model" | "network" | "cleanup";

interface SnippetListRes {
  items: SnippetItem[] | null;
  total: number;
}

const CATEGORY_OPTIONS: ReadonlyArray<{ value: SnippetCategoryKey; label: string }> = [
  { value: "general", label: "通用运维" },
  { value: "gpu", label: "显卡监控" },
  { value: "model", label: "模型推理" },
  { value: "network", label: "网络诊断" },
  { value: "cleanup", label: "空间清理" }
] as const;

const CATEGORY_LABEL_MAP: Record<string, string> = {
  general: "通用运维",
  gpu: "显卡监控",
  model: "模型推理",
  network: "网络诊断",
  cleanup: "空间清理"
};

const LEGACY_ZH_TO_KEY: Record<string, SnippetCategoryKey> = {
  通用运维: "general",
  运维诊断: "general",
  环境依赖: "general",
  显卡监控: "gpu",
  模型推理: "model",
  模型调试: "model",
  网络诊断: "network",
  空间清理: "cleanup",
  磁盘清理: "cleanup"
};

function normalizeCategoryKey(raw?: string): SnippetCategoryKey {
  const clean = (raw || "").trim();
  if (clean in CATEGORY_LABEL_MAP) return clean as SnippetCategoryKey;
  if (clean in LEGACY_ZH_TO_KEY) return LEGACY_ZH_TO_KEY[clean];
  return "general";
}

function getCategoryLabel(raw?: string): string {
  const key = normalizeCategoryKey(raw);
  return CATEGORY_LABEL_MAP[key] || raw || "通用运维";
}

const props = defineProps<{
  /** 当前是否已有可执行的在线节点 */
  canRunNow: boolean;
  /** 从左侧脚本编辑器一键转存过来的待新建命令草稿 */
  draftCommand?: { id: number; command: string; language?: "bash" | "python" } | null;
}>();

function guessCategoryFromCommand(cmd: string): SnippetCategoryKey {
  const lower = cmd.toLowerCase();
  if (/nvidia-smi|cuda|torch|gpu|vram/.test(lower)) return "gpu";
  if (/curl|wget|ping|ss\s|netstat|hf-mirror|huggingface/.test(lower)) return "network";
  if (/df\s|du\s|rm\s|cache|clean/.test(lower)) return "cleanup";
  if (/vllm|sglang|ollama|llama|comfy|model/.test(lower)) return "model";
  return "general";
}

const emit = defineEmits<{
  (e: "fill", snippet: SnippetItem): void;
  (e: "run", snippet: SnippetItem): void;
}>();

const ui = useUiStore();
const queryClient = useQueryClient();

const categoryFilter = ref<string>("all");
const searchKeyword = ref<string>("");
const editorOpen = ref(false);
const editingSnippet = ref<SnippetItem | null>(null);
let editorRevision = 0;
const deleteTarget = ref<SnippetItem | null>(null);

const formTitle = ref("");
const formCategory = ref<SnippetCategoryKey>("general");
const formLanguage = ref<"bash" | "python">("bash");
const formCommand = ref("");
const formDescription = ref("");

const snippetsQuery = useQuery({
  queryKey: ["workbench-snippets"],
  queryFn: () => apiFetch<SnippetListRes>("/api/workbench/snippets")
});

const allSnippets = computed<SnippetItem[]>(() => snippetsQuery.data.value?.items ?? []);

const activeCategories = computed<SnippetCategoryKey[]>(() => {
  const set = new Set<SnippetCategoryKey>();
  for (const item of allSnippets.value) {
    set.add(normalizeCategoryKey(item.category));
  }
  return CATEGORY_OPTIONS.map((o) => o.value).filter((v) => set.has(v));
});

watch(activeCategories, categories => {
  if (!categories.some(category => category === categoryFilter.value)) categoryFilter.value = "all";
});

const filteredSnippets = computed(() => {
  const kw = searchKeyword.value.trim().toLowerCase();
  return allSnippets.value.filter((item) => {
    const normCat = normalizeCategoryKey(item.category);
    if (categoryFilter.value !== "all" && normCat !== categoryFilter.value) {
      return false;
    }
    if (!kw) return true;
    const hay = `${item.title} ${item.command} ${item.description} ${normCat} ${getCategoryLabel(item.category)}`.toLowerCase();
    return hay.includes(kw);
  });
});

function openCreateModal(prefillCommand?: string): void {
  editorRevision++;
  editingSnippet.value = null;
  formTitle.value = "";
  formCategory.value = prefillCommand ? guessCategoryFromCommand(prefillCommand) : "general";
  formLanguage.value = prefillCommand ? props.draftCommand?.language ?? decodeSnippet(prefillCommand).language : "bash";
  formCommand.value = prefillCommand || "";
  formDescription.value = "";
  editorOpen.value = true;
}

watch(
  () => props.draftCommand?.id,
  () => {
    if (props.draftCommand?.command) {
      openCreateModal(props.draftCommand.command);
    }
  }
);

function openEditModal(item: SnippetItem): void {
  editorRevision++;
  editingSnippet.value = { ...item };
  formTitle.value = item.title;
  formCategory.value = normalizeCategoryKey(item.category);
  const snippet = decodeSnippet(item.command);
  formLanguage.value = snippet.language;
  formCommand.value = snippet.command;
  formDescription.value = item.description || "";
  editorOpen.value = true;
}

const saveMutation = useMutation({
  mutationFn: async (request: SnippetSaveRequest) => {
    if (request.id && request.original) {
      // 允许其他窗口独立修改不同字段。同字段冲突在本地拦截，最后一次读取到提交之间仍由服务端锁定。
      const latest = await apiFetch<SnippetListRes>("/api/workbench/snippets?check=edit");
      queryClient.setQueryData(["workbench-snippets"], latest);
      const current = latest.items?.find(item => item.id === request.id);
      if (!current?.updated_at) throw new Error("无法核对最新书签，请刷新后重试");
      for (const field of ["title", "category", "command", "description"] as const) {
        if (request.body[field] !== undefined && current[field] !== request.original[field] &&
            current[field] !== request.body[field]) throw new Error("其他窗口已修改同一字段，请复制草稿后重新打开核对。");
      }
      return apiFetch<SnippetItem>(
        `/api/workbench/snippets/${encodeURIComponent(request.id)}`,
        { method: "PATCH", body: { ...request.body, expected_updated_at: current.updated_at } }
      );
    }
    return apiFetch<SnippetItem>("/api/workbench/snippets", {
      method: "POST",
      body: request.body
    });
  },
  onSuccess: (_, request) => {
    ui.notify("success", request.id ? "命令书签已更新" : "命令书签已保存", request.title);
    if (editorRevision === request.revision) editorOpen.value = false;
    void queryClient.invalidateQueries({ queryKey: ["workbench-snippets"] });
  },
  onError: (err) => {
    if (err?.name === "AbortError") return;
    if ("status" in err && err.status === 409) {
      void queryClient.invalidateQueries({ queryKey: ["workbench-snippets"] });
    }
    ui.notify("error", "保存书签失败", err instanceof Error ? err.message : "请检查填写内容");
  }
});

const deleteMutation = useMutation({
  mutationFn: (id: string) =>
    apiFetch<{ ok: boolean; message: string }>(
      `/api/workbench/snippets/${encodeURIComponent(id)}`,
      { method: "DELETE" }
    ),
  onSuccess: (res) => {
    ui.notify("success", res.message || "命令书签已删除");
    deleteTarget.value = null;
    void queryClient.invalidateQueries({ queryKey: ["workbench-snippets"] });
  },
  onError: (err) => {
    ui.notify("error", "删除书签失败", err instanceof Error ? err.message : "请稍后重试");
  }
});

function handleSaveSubmit(): void {
  if (saveMutation.isPending.value) return;
  const title = formTitle.value.trim();
  const command = formCommand.value.trim();
  if (!title || !command) {
    ui.notify("error", "请填写书签名称与命令内容");
    return;
  }
  const category = normalizeCategoryKey(formCategory.value);
  const description = formDescription.value.trim();
  const original = editingSnippet.value;
  const body: SnippetPatch = {};
  if (!original || title !== original.title.trim()) body.title = title;
  const previous = original ? decodeSnippet(original.command) : null;
  if (!previous || command !== previous.command.trim() || previous.language !== formLanguage.value) {
    body.command = encodeSnippet(command, formLanguage.value);
  }
  if (!original || category !== normalizeCategoryKey(original.category)) body.category = category;
  if (!original || description !== (original.description || "").trim()) body.description = description;
  if (original && Object.keys(body).length === 0) {
    ui.notify("info", "书签内容没有变化");
    editorOpen.value = false;
    return;
  }
  saveMutation.mutate({ original, id: original?.id, revision: editorRevision, title, body });
}
</script>

<template>
  <section class="bookmarks nexus-card flex min-w-0 flex-col rounded-2xl p-4">
    <div class="bookmark-toolbar flex flex-wrap items-center justify-between gap-2 border-b border-nexus-border pb-3">
      <div class="flex min-w-0 flex-wrap items-center gap-2">
        <span class="bookmark-mark"><Bookmark aria-hidden="true" /></span>
        <h3 class="text-base font-semibold text-nexus-text">常用命令书签库</h3>
        <span v-if="snippetsQuery.data.value" class="rounded-full bg-nexus-elevated px-2 py-0.5 font-mono text-[10px] text-nexus-muted">
          {{ allSnippets.length }}
        </span>
      </div>
      <button
        type="button"
        class="nexus-btn-primary px-2.5 py-1.5"
        @click="openCreateModal()"
      >
        <Plus class="h-3.5 w-3.5" />
        新建
      </button>
    </div>

    <!-- 搜索与分类过滤 -->
    <div class="mt-3 space-y-2">
      <div class="relative">
        <Search class="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-nexus-muted" />
        <input
          v-model="searchKeyword"
          aria-label="搜索书签标题或命令"
          type="text"
          placeholder="搜索书签标题或命令..."
          class="nexus-input bg-nexus-bg py-1.5 pl-8 pr-3"
        />
      </div>
      <div v-if="activeCategories.length > 0" class="bookmark-categories" role="group" aria-label="筛选书签分类">
        <button
          type="button"
          class="min-h-[34px] rounded-lg border px-2.5 py-1 text-[11px] transition sm:min-h-[26px] sm:px-2 sm:py-0.5"
          :class="
            categoryFilter === 'all'
              ? 'border-sky-500/45 bg-sky-500/12 font-medium text-sky-600 dark:text-sky-300'
              : 'border-nexus-border bg-nexus-elevated text-nexus-muted hover:text-nexus-text'
          "
          :aria-pressed="categoryFilter === 'all'"
          @click="categoryFilter = 'all'"
        >
          全部
        </button>
        <button
          v-for="cat in activeCategories"
          :key="cat"
          type="button"
          class="min-h-[34px] rounded-lg border px-2.5 py-1 text-[11px] transition sm:min-h-[26px] sm:px-2 sm:py-0.5"
          :class="
            categoryFilter === cat
              ? 'border-sky-500/45 bg-sky-500/12 font-medium text-sky-600 dark:text-sky-300'
              : 'border-nexus-border bg-nexus-elevated text-nexus-muted hover:text-nexus-text'
          "
          :aria-pressed="categoryFilter === cat"
          @click="categoryFilter = cat"
        >
          {{ getCategoryLabel(cat) }}
        </button>
      </div>
    </div>

    <!-- 书签列表 -->
    <div class="bookmark-list mt-3 space-y-2 overflow-y-auto px-0.5 pb-1">
      <QueryErrorBanner
        v-if="snippetsQuery.isError.value"
        title="命令书签加载失败"
        :message="snippetsQuery.error.value?.message"
        :retrying="snippetsQuery.isFetching.value"
        @retry="snippetsQuery.refetch()"
      />
      <EmptyState
        v-if="snippetsQuery.data.value && !snippetsQuery.isError.value && filteredSnippets.length === 0"
        title="暂无命令书签"
        description="把常用显卡排查、日志查看或磁盘清理命令存成书签，下次一键填入或直接执行。"
        illustration="terminal"
        primary-label="新建首条书签"
        compact
        @primary="openCreateModal()"
      />

      <div
        v-for="item in filteredSnippets"
        :key="item.id"
        class="bookmark rounded-xl border border-nexus-border bg-nexus-surface p-3 transition hover:border-nexus-border-strong"
      >
        <div class="flex items-start justify-between gap-2">
          <div class="min-w-0">
            <div class="flex flex-wrap items-center gap-1.5">
              <span class="bookmark-title">
                {{ item.title }}
              </span>
              <span class="rounded bg-nexus-surface px-1.5 py-0.5 text-[10px] text-nexus-muted">
                {{ getCategoryLabel(item.category) }}
              </span>
            </div>
            <p v-if="item.description" class="mt-0.5 text-[11px] text-nexus-muted">
              {{ item.description }}
            </p>
          </div>
          <div class="flex shrink-0 items-center gap-1.5 sm:gap-1">
            <button
              type="button"
              title="编辑书签"
              aria-label="编辑书签"
              class="inline-flex min-h-[36px] min-w-[36px] items-center justify-center rounded-lg p-2 text-nexus-muted hover:bg-nexus-surface hover:text-nexus-text sm:min-h-[28px] sm:min-w-[28px] sm:p-1"
              @click="openEditModal(item)"
            >
              <Edit3 class="h-3.5 w-3.5" />
            </button>
            <button
              type="button"
              title="删除书签"
              aria-label="删除书签"
              class="inline-flex min-h-[36px] min-w-[36px] items-center justify-center rounded-lg p-2 text-nexus-muted hover:bg-rose-500/12 hover:text-rose-500 sm:min-h-[28px] sm:min-w-[28px] sm:p-1"
              @click="deleteTarget = item"
            >
              <Trash2 class="h-3.5 w-3.5" />
            </button>
          </div>
        </div>

        <pre
          class="mt-2 max-h-24 overflow-auto rounded-lg bg-nexus-elevated/75 px-2.5 py-2 font-mono text-xs leading-relaxed text-nexus-secondary"
        >{{ decodeSnippet(item.command).command }}</pre>

        <div class="bookmark-actions">
          <CopyButton :text="decodeSnippet(item.command).command" label="复制" toast-target="书签命令" variant="ghost" size="xs" />
          <button
            type="button"
            class="nexus-btn-secondary min-h-[36px] px-2.5 py-1 text-[11px] sm:min-h-[28px]"
            @click="emit('fill', item)"
          >
            填入编辑器
          </button>
          <button
            type="button"
            :disabled="!props.canRunNow"
            class="inline-flex min-h-[36px] items-center gap-1 rounded-lg bg-nexus-accent-soft px-2.5 py-1 text-xs font-semibold text-nexus-accent transition hover:ring-1 hover:ring-inset hover:ring-nexus-accent disabled:cursor-not-allowed disabled:opacity-45 sm:min-h-[28px]"
            @click="emit('run', item)"
          >
            <Play class="h-3 w-3" />
            一键执行
          </button>
        </div>
      </div>
    </div>

    <!-- 新建/编辑书签弹窗 -->
    <ModalDialog
      v-model:open="editorOpen"
      :title="editingSnippet ? '编辑命令书签' : '新建命令书签'"
      subtitle="保存高频运维脚本或诊断命令，随时复用"
      :busy="saveMutation.isPending.value"
    >
      <template #icon><span class="bookmark-mark"><Bookmark aria-hidden="true" /></span></template>
      <fieldset :disabled="saveMutation.isPending.value" class="bookmark-form min-w-0 space-y-3 text-xs">
        <div>
          <label for="snippet-title" class="mb-1 block font-medium text-nexus-muted">书签名称</label>
          <input
            id="snippet-title"
            v-model="formTitle"
            type="text"
            maxlength="80"
            placeholder="例如：查看显卡显存与进程占用"
            class="nexus-input bg-nexus-bg"
          />
        </div>
        <div>
          <span id="snippet-category" class="mb-1 block font-medium text-nexus-muted">归属分类</span>
          <div class="bookmark-categories" role="group" aria-labelledby="snippet-category">
            <button
              v-for="cat in CATEGORY_OPTIONS"
              :key="cat.value"
              type="button"
              class="rounded-lg border px-2.5 py-1 text-[11px] transition"
              :class="
                formCategory === cat.value
                  ? 'border-sky-500/50 bg-sky-500/12 font-semibold text-sky-600 dark:text-sky-300'
                  : 'border-nexus-border bg-nexus-elevated text-nexus-muted hover:text-nexus-text'
              "
              :aria-pressed="formCategory === cat.value"
              @click="formCategory = cat.value"
            >
              {{ cat.label }}
            </button>
          </div>
        </div>
        <div>
          <label class="mb-2 flex items-center gap-2">执行语言
            <select v-model="formLanguage" class="nexus-select">
              <option value="bash">终端脚本（Bash）</option>
              <option value="python">Python 代码</option>
            </select>
          </label>
          <label for="snippet-command" class="mb-1 block font-medium text-nexus-muted">命令或代码内容</label>
          <textarea
            id="snippet-command"
            autocapitalize="off"
            spellcheck="false"
            v-model="formCommand"
            rows="4"
            placeholder="例如：nvidia-smi --query-gpu=name,memory.used,memory.total,utilization.gpu --format=csv"
            class="nexus-input bg-nexus-bg font-mono"
          />
        </div>
        <div>
          <label for="snippet-description" class="mb-1 block font-medium text-nexus-muted">用途备注（选填）</label>
          <input
            id="snippet-description"
            v-model="formDescription"
            type="text"
            maxlength="200"
            placeholder="简述命令用途，便于后续检索"
            class="nexus-input bg-nexus-bg"
          />
        </div>
      </fieldset>
      <template #footer>
        <button type="button" class="nexus-btn-secondary"  :disabled="saveMutation.isPending.value" @click="editorOpen = false">
          取消
        </button>
        <button
          type="button"
          :disabled="saveMutation.isPending.value"
          class="nexus-btn-primary px-4"
          @click="handleSaveSubmit"
        >
          {{ saveMutation.isPending.value ? "保存中..." : "保存书签" }}
        </button>
      </template>
    </ModalDialog>

    <!-- 删除二次确认弹窗 -->
    <ConfirmActionModal
      :open="deleteTarget !== null"
      title="删除命令书签"
      :description="`确认永久删除命令书签「${deleteTarget?.title || ''}」吗？此操作不可撤销。`"
      tone="danger"
      confirm-label="确认删除"
      :loading="deleteMutation.isPending.value"
      @update:open="(val) => { if (!val) deleteTarget = null; }"
      @confirm="deleteTarget && deleteMutation.mutate(deleteTarget.id)"
    />
  </section>
</template>

<style scoped>
.bookmarks {
  container: bookmarks / inline-size;
  background-image: radial-gradient(ellipse 19rem 11rem at top left, var(--nexus-accent-soft), transparent);
}
.bookmark-mark {
  flex: none;
  display: grid;
  place-items: center;
  width: 2rem;
  height: 2rem;
  border-radius: .625rem;
  border: 1px solid var(--nexus-border);
  background: var(--nexus-surface);
  color: var(--nexus-accent);
}
.bookmark-mark svg { width: 1.125rem; height: 1.125rem; }
.bookmark-toolbar h3 { font-size: calc(.9375rem * var(--nexus-font-scale)); }
.bookmark-toolbar > button { font-size: var(--work-small); }
.bookmark-categories, .bookmark-actions { display: flex; flex-wrap: wrap; align-items: center; gap: .375rem; }
.bookmark-categories button {
  min-height: 2rem;
  border-color: transparent;
  color: var(--nexus-secondary);
  background-color: var(--nexus-elevated);
  font-size: calc(.75rem * var(--nexus-font-scale));
}
.bookmark-categories button:is([aria-pressed="true"], :hover) {
  border-color: rgb(var(--nexus-accent-rgb) / .3);
  background-color: var(--nexus-accent-soft);
  color: var(--nexus-accent);
}
.bookmark-categories button[aria-pressed="true"] { font-weight: 650; }
.bookmark-title { font-size: var(--work-label); font-weight: 650; color: var(--nexus-text); }
.bookmark p { font-size: var(--work-small); line-height: 1.6; }
.bookmark pre {
  color: var(--nexus-secondary);
  background: var(--nexus-bg);
  border: 1px solid var(--nexus-border);
  white-space: pre-wrap;
  overflow-wrap: anywhere;
  tab-size: 4;
}
.bookmark-actions { margin-top: .625rem; justify-content: end; }
.bookmark-actions :deep(button) { min-height: 2.125rem; font-size: var(--work-small); }
.bookmark-actions :deep(button:first-child) { margin-right: auto; }
.bookmark-form label, .bookmark-form #snippet-category { font-weight: 600; color: var(--nexus-text); }
.bookmark-form textarea {
  min-height: 8rem;
  resize: vertical;
  line-height: 1.65;
  tab-size: 4;
}
@container bookmarks (max-width: 19rem) {
  .bookmark-toolbar > button { flex: 1 0 100%; justify-content: center; }
  .bookmark-actions :deep(button) { flex: 1 0 auto; justify-content: center; }
}
.bookmark-list { max-height: clamp(22rem, 62dvh, 46rem); }
.bookmark { overflow-wrap: anywhere; }
.bookmark:focus-within { border-color: var(--nexus-accent); }
@media (max-width: 639px), (pointer: coarse) {
  .bookmarks button, .bookmark-categories button, .bookmark-actions :deep(button) { min-height: 44px; min-width: 44px; }
}
</style>
