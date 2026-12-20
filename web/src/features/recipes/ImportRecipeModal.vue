<script setup lang="ts">
import { RECIPE_NAME_LIMIT } from "./recipeName";
// 自定义配方导入、导出信封自动拆包、高级工作流在线编辑与开源社区联网搜索导入弹窗
import { computed, onBeforeUnmount, reactive, ref, shallowRef, watch } from "vue";
import { safeHref } from "@/shared/utils/safeUrl";
import {
  AlertTriangle,
  ChevronDown,
  ChevronUp,
  Code2,
  Download,
  Edit3,
  ExternalLink,
  Globe,
  Search,
  Sparkles,
  Upload
} from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatCompactNumber } from "@/shared/utils/format";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import StatusBadge from "@/shared/components/StatusBadge.vue";

type RecipeOut = components["schemas"]["RecipeOut"];

interface HubSearchItem {
  repo_id: string;
  author: string;
  model_name: string;
  category: string;
  downloads: number;
  likes: number;
  pipeline_tag: string;
  license_name: string;
  params_b_guess: number;
  tags: string[];
  last_modified: string;
  source_url: string;
  is_gguf: boolean;
}

interface HubSearchResponse {
  items: HubSearchItem[] | null;
  total: number;
  source_mirror: string;
  diagnostic?: string;
}

const CATEGORY_OPTIONS = [
  { value: "llm", label: "大语言模型" },
  { value: "uncensored", label: "无审查模型" },
  { value: "image", label: "图像生成" },
  { value: "video", label: "视频生成" },
  { value: "audio", label: "语音与音乐" },
  { value: "custom", label: "自定义工作流" }
];

const GPU_TIER_PRESETS = ["T4", "L4", "A100-40GB", "A100-80GB", "H100-80GB", "G4-Blackwell-96GB"];

const HUB_HOT_KEYWORDS = [
  { label: "Qwen3", query: "Qwen3", category: "llm" },
  { label: "FLUX", query: "FLUX", category: "image" },
  { label: "Whisper", query: "whisper", category: "audio" },
  { label: "GGUF", query: "GGUF", category: "llm" }
] as const;

const MAX_COLAB_DISK_HINT_GB = 195;
const MAX_RECIPE_DISK_GB = 2000;

const SAMPLE_WORKFLOW = JSON.stringify(
  {
    engine: "vllm",
    port: 8000,
    tool_call_parser: "hermes",
    reasoning_parser: "qwen3",
    start_command:
      "vllm serve Qwen/Qwen3-8B --host 127.0.0.1 --port 8000 --enable-auto-tool-choice --tool-call-parser hermes --reasoning-parser qwen3"
  },
  null,
  2
);

const props = withDefaults(
  defineProps<{
    open: boolean;
    editingRecipe?: RecipeOut | null;
    initialTab?: "manual" | "hub";
  }>(),
  { editingRecipe: null, initialTab: "manual" }
);

const emit = defineEmits<{
  (e: "update:open", value: boolean): void;
  (e: "saved", recipe: RecipeOut): void;
}>();

const ui = useUiStore();
const isEdit = computed(() => Boolean(props.editingRecipe));
const activeTab = ref<"manual" | "hub">("manual");
const saving = ref(false);
const formError = ref("");
const envelopeTip = ref("");
const pendingReader = shallowRef<FileReader | null>(null);
const fileError = ref("");
const advancedWorkflowOpen = ref(false);
const origWorkflowText = ref("");
const initialStartCommand = ref("");

// 社区联网搜索状态（对接 GET /api/recipes/hub/search 与 POST /api/recipes/hub/import）
const hubQuery = ref("");
const hubCategory = ref("llm");
const hubSort = ref<"downloads" | "likes" | "lastModified">("downloads");
const hubMirror = ref(false);
const hubLoading = ref(false);
const hubError = ref("");
const hubDiagnostic = ref("");
const hubMirrorLabel = ref("");
const hubItems = ref<HubSearchItem[]>([]);
const importingRepoId = ref("");

const form = reactive({
  name: "",
  category: "llm",
  description: "",
  model_repo: "",
  default_gpu: "L4",
  default_quant: "bf16",
  params_b: 8,
  estimated_vram_gb: 16,
  estimated_disk_gb: 24,
  license_name: "Apache-2.0",
  source_url: "",
  start_command: "",
  workflow_text: SAMPLE_WORKFLOW
});

function cancelFileRead(): void {
  const reader = pendingReader.value;
  pendingReader.value = null;
  if (reader?.readyState === FileReader.LOADING) reader.abort();
}

// 用户开始手填或粘贴后，之前选中的文件不能再覆盖当前草稿。
watch(form, cancelFileRead, { flush: "sync" });
onBeforeUnmount(cancelFileRead);

function resetForm(): void {
  form.name = "";
  form.category = "llm";
  form.description = "";
  form.model_repo = "";
  form.default_gpu = "L4";
  form.default_quant = "bf16";
  form.params_b = 8;
  form.estimated_vram_gb = 16;
  form.estimated_disk_gb = 24;
  form.license_name = "Apache-2.0";
  form.source_url = "";
  form.start_command = "";
  form.workflow_text = SAMPLE_WORKFLOW;
  envelopeTip.value = "";
}

watch(
  () => [props.open, props.editingRecipe?.id, props.initialTab] as const,
  ([isOpen]) => {
    cancelFileRead();
    fileError.value = "";
    if (!isOpen) return;
    formError.value = "";
    envelopeTip.value = "";
    hubError.value = "";
    const rec = props.editingRecipe;
    if (rec) {
      activeTab.value = "manual";
      advancedWorkflowOpen.value = false;
      form.name = rec.name;
      form.category = rec.category || "custom";
      form.description = rec.description || "";
      form.model_repo = rec.model_repo || "";
      form.default_gpu = rec.default_gpu || "L4";
      form.default_quant = rec.default_quant || "bf16";
      form.params_b = rec.params_b || 0;
      form.estimated_vram_gb = rec.estimated_vram_gb || 16;
      form.estimated_disk_gb = rec.estimated_disk_gb || 24;
      form.license_name = rec.license_name || "";
      form.source_url = rec.source_url || "";
      const wf = rec.workflow_json as Record<string, unknown> | undefined;
      form.start_command = typeof wf?.start_command === "string" ? wf.start_command : "";
      initialStartCommand.value = form.start_command.trim();
      const serialized = JSON.stringify(rec.workflow_json || {}, null, 2);
      form.workflow_text = serialized;
      origWorkflowText.value = serialized;
    } else {
      activeTab.value = props.initialTab || "manual";
      advancedWorkflowOpen.value = false;
      origWorkflowText.value = "";
      initialStartCommand.value = "";
      resetForm();
    }
  },
  { immediate: true }
);

function parseRecipeObject(rawText: string): Record<string, unknown> | null {
  try {
    const parsed = JSON.parse(rawText);
    return parsed && typeof parsed === "object" && !Array.isArray(parsed) ? parsed : null;
  } catch {
    return null;
  }
}

function isEnvelope(obj: Record<string, unknown>): boolean {
  return "workflow_json" in obj &&
    (typeof obj.name === "string" || typeof obj.source_recipe_id === "string" || typeof obj.schema_version === "string");
}

function validWorkflow(value: unknown): boolean {
  return value !== null && typeof value === "object" && !Array.isArray(value) && Object.keys(value).length > 0;
}

/** 兼容用户直接粘贴由「导出脱敏模板」生成的信封 JSON，自动拆包填充表单 */
function handleWorkflowPasteCheck(): void {
  if (isEdit.value) return;
  const env = parseRecipeObject(form.workflow_text);
  if (!env || !isEnvelope(env) || !validWorkflow(env.workflow_json)) return;
  applyEnvelope(env);
}

function applyEnvelope(env: Record<string, unknown>): void {
  if (typeof env.name === "string" && env.name.trim()) form.name = env.name.trim();
  if (typeof env.category === "string" && env.category.trim()) form.category = env.category.trim();
  if (typeof env.description === "string") form.description = env.description;
  if (typeof env.model_repo === "string") form.model_repo = env.model_repo;
  if (typeof env.default_gpu === "string" && env.default_gpu.trim()) form.default_gpu = env.default_gpu.trim();
  if (typeof env.default_quant === "string" && env.default_quant.trim()) form.default_quant = env.default_quant.trim();
  if (typeof env.params_b === "number" && Number.isFinite(env.params_b)) form.params_b = env.params_b;
  if (typeof env.estimated_vram_gb === "number" && env.estimated_vram_gb > 0) form.estimated_vram_gb = env.estimated_vram_gb;
  if (typeof env.estimated_disk_gb === "number" && env.estimated_disk_gb > 0) form.estimated_disk_gb = env.estimated_disk_gb;
  if (typeof env.license_name === "string") form.license_name = env.license_name;
  if (typeof env.source_url === "string") form.source_url = env.source_url;
  form.workflow_text = JSON.stringify(env.workflow_json, null, 2);
  envelopeTip.value = "已自动识别并拆包导出的脱敏配方信封，全部字段已回填就绪。";
}

function handleFileUpload(ev: Event): void {
  const input = ev.target as HTMLInputElement;
  const file = input.files?.[0];
  if (!file || saving.value || importingRepoId.value) return;
  input.value = "";
  cancelFileRead();
  fileError.value = "";
  formError.value = "";
  envelopeTip.value = "";
  const reader = new FileReader();
  pendingReader.value = reader;
  const fail = (message: string) => {
    if (pendingReader.value !== reader) return;
    pendingReader.value = null;
    fileError.value = message;
  };
  reader.onerror = () => fail("无法读取所选配方文件，请重新选择。");
  reader.onabort = () => fail("配方文件读取中断，请重新选择。");
  reader.onload = () => {
    if (pendingReader.value !== reader) return;
    const content = typeof reader.result === "string" ? reader.result : "";
    if (!content.trim()) return fail("所选配方文件为空，请重新选择。");
    const parsed = parseRecipeObject(content);
    if (!parsed) return fail("所选配方文件不是有效的 JSON 对象，请检查文件。");
    const env = isEnvelope(parsed) ? parsed : null;
    if (!validWorkflow(env ? env.workflow_json : parsed)) {
      return fail("配方工作流必须是非空 JSON 对象，请检查文件。");
    }
    pendingReader.value = null;
    if (env) {
      resetForm();
      applyEnvelope(env);
    } else {
      // 纯工作流文件不含名称等配方信息，沿用手动填写的字段。
      form.workflow_text = content;
    }
  };
  try {
    reader.readAsText(file, "utf-8");
  } catch {
    fail("无法读取所选配方文件，请重新选择。");
  }
}

const workflowJsonCheck = computed<{ ok: boolean; error: string }>(() => {
  try {
    const parsed = JSON.parse(form.workflow_text || "{}");
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
      return { ok: false, error: "工作流根节点必须是 JSON 对象（{ ... }）" };
    }
    return { ok: true, error: "" };
  } catch (e) {
    return { ok: false, error: e instanceof Error ? e.message : "JSON 语法无效" };
  }
});

function formatWorkflowJson(): void {
  try {
    const parsed = JSON.parse(form.workflow_text || "{}");
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
      formError.value = "工作流根节点必须是 JSON 对象，无法格式化";
      return;
    }
    form.workflow_text = JSON.stringify(parsed, null, 2);
    formError.value = "";
  } catch (e) {
    formError.value = e instanceof Error ? `工作流 JSON 格式错误：${e.message}` : "工作流 JSON 格式无效";
  }
}

function validateBasicFields(): string {
  const cleanName = form.name.trim();
  if (!cleanName) return "请填写配方名称（或直接粘贴导出的脱敏配方信封 JSON）";
  if (Array.from(cleanName).length > RECIPE_NAME_LIMIT) return `配方名称不能超过 ${RECIPE_NAME_LIMIT} 个字符`;
  const vram = Number(form.estimated_vram_gb);
  if (!Number.isFinite(vram) || vram <= 0 || vram > 512) {
    return "预计显存必须大于 0 且不超过 512 GB";
  }
  const disk = Number(form.estimated_disk_gb);
  if (!Number.isFinite(disk) || disk <= 0 || disk > MAX_RECIPE_DISK_GB) {
    return `预计磁盘空间必须大于 0 且不超过 ${MAX_RECIPE_DISK_GB} GB`;
  }
  const paramsB = Number(form.params_b);
  if (!Number.isFinite(paramsB) || paramsB < 0) {
    return "参数量（B）不能为负数";
  }
  const srcUrl = form.source_url.trim();
  if (srcUrl && !/^https?:\/\/[^\s]+$/i.test(srcUrl)) {
    return "模型主页链接仅支持 http:// 或 https:// 协议地址";
  }
  return "";
}

async function handleSubmit(): Promise<void> {
  if (saving.value || importingRepoId.value || pendingReader.value || fileError.value) return;
  // 若用户直接粘贴完整信封未失焦，先尝试自动拆包
  if (!isEdit.value) handleWorkflowPasteCheck();

  const basicErr = validateBasicFields();
  if (basicErr) {
    formError.value = basicErr;
    return;
  }
  const cleanName = form.name.trim();
  formError.value = "";
  saving.value = true;
  try {
    let saved: RecipeOut;
    if (isEdit.value && props.editingRecipe) {
      const shortcutCommand = form.start_command.trim();
      let editedWorkflow: Record<string, unknown> | undefined;
      if (form.workflow_text.trim() !== origWorkflowText.value.trim()) {
        try {
          const parsed = JSON.parse(form.workflow_text || "{}");
          if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
            throw new Error("工作流必须是 JSON 对象");
          }
          editedWorkflow = parsed as Record<string, unknown>;
        } catch (e) {
          formError.value = e instanceof Error ? `高级工作流 JSON 格式错误：${e.message}` : "高级工作流 JSON 格式无效";
          saving.value = false;
          return;
        }
      }
      saved = await apiFetch<RecipeOut>(
        `/api/recipes/${encodeURIComponent(props.editingRecipe.id)}`,
        {
          method: "PATCH",
          body: {
            name: cleanName,
            category: form.category,
            description: form.description.trim(),
            model_repo: form.model_repo.trim(),
            default_gpu: form.default_gpu.trim() || "L4",
            default_quant: form.default_quant.trim() || "bf16",
            params_b: Number(form.params_b) || 0,
            estimated_vram_gb: Number(form.estimated_vram_gb) || 16,
            estimated_disk_gb: Number(form.estimated_disk_gb) || 24,
            license_name: form.license_name.trim(),
            source_url: form.source_url.trim(),
            start_command: shortcutCommand !== initialStartCommand.value ? shortcutCommand : undefined,
            ...(editedWorkflow ? { workflow_json: editedWorkflow } : {})
          }
        }
      );
      ui.notify("success", `自定义配方「${saved.name}」修改已保存`);
    } else {
      let workflowJson: Record<string, unknown>;
      try {
        const parsed = JSON.parse(form.workflow_text || "{}");
        if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
          throw new Error("工作流必须是 JSON 对象");
        }
        workflowJson = parsed as Record<string, unknown>;
      } catch (e) {
        formError.value = e instanceof Error ? `工作流 JSON 格式错误：${e.message}` : "工作流 JSON 格式无效";
        saving.value = false;
        return;
      }
      saved = await apiFetch<RecipeOut>("/api/recipes/import", {
        method: "POST",
        body: {
          name: cleanName,
          category: form.category,
          description: form.description.trim(),
          model_repo: form.model_repo.trim() || undefined,
          default_gpu: form.default_gpu.trim() || "L4",
          default_quant: form.default_quant.trim() || "bf16",
          params_b: Number(form.params_b) || 0,
          estimated_vram_gb: Number(form.estimated_vram_gb) || 16,
          estimated_disk_gb: Number(form.estimated_disk_gb) || 24,
          license_name: form.license_name.trim() || undefined,
          source_url: form.source_url.trim() || undefined,
          workflow_json: workflowJson
        }
      });
      ui.notify("success", `自定义配方「${saved.name}」已成功导入`);
    }
    emit("saved", saved);
    emit("update:open", false);
  } catch (err) {
    formError.value = err instanceof Error ? err.message : "保存配方失败";
  } finally {
    saving.value = false;
  }
}

function quickSearchHub(keyword: string, cat: string): void {
  hubQuery.value = keyword;
  hubCategory.value = cat;
  void searchHubModels();
}

let hubController: AbortController | undefined;
function cancelHubSearch() {
  hubController?.abort();
  hubController = undefined;
  hubLoading.value = false;
}
watch(() => props.open, open => { if (!open) cancelHubSearch(); });
onBeforeUnmount(cancelHubSearch);

async function searchHubModels(): Promise<void> {
  cancelHubSearch();
  const controller = new AbortController();
  hubController = controller;
  hubLoading.value = true;
  hubError.value = "";
  hubDiagnostic.value = "";
  try {
    const qs = new URLSearchParams({
      query: hubQuery.value.trim(),
      category: hubCategory.value,
      sort: hubSort.value,
      limit: "12",
      mirror: hubMirror.value ? "true" : "false"
    });
    const res = await apiFetch<HubSearchResponse>(`/api/recipes/hub/search?${qs.toString()}`, { signal: controller.signal });
    if (controller.signal.aborted) return;
    hubItems.value = res.items || [];
    hubMirrorLabel.value = res.source_mirror || "";
    hubDiagnostic.value = res.diagnostic || "";
  } catch (err) {
    if (!controller.signal.aborted) hubError.value = err instanceof Error ? err.message : "检索开源社区模型失败";
  } finally {
    if (hubController === controller) {
      hubLoading.value = false;
      hubController = undefined;
    }
  }
}

async function importFromHub(item: HubSearchItem): Promise<void> {
  if (importingRepoId.value) return;
  importingRepoId.value = item.repo_id;
  hubError.value = "";
  try {
    const rawName = (item.model_name || item.repo_id || "").trim();
    const safeNameChars = Array.from(rawName);
    const safeName = safeNameChars.length > 96 ? safeNameChars.slice(0, 96).join("") : rawName;
    const saved = await apiFetch<RecipeOut>("/api/recipes/hub/import", {
      method: "POST",
      body: {
        repo_id: item.repo_id,
        category: item.category || hubCategory.value,
        // GGUF 仓库交由后端默认落入标准档位 Q4_K_M，不再强传非标 "gguf_q4" 触发部署回退告警
        quantization: undefined,
        name: safeName,
        mirror: hubMirror.value
      }
    });
    ui.notify("success", `已从开源社区导入「${saved.name}」`, `仓库：${item.repo_id}`);
    emit("saved", saved);
    emit("update:open", false);
  } catch (err) {
    hubError.value = err instanceof Error ? err.message : "从社区导入配方失败";
  } finally {
    importingRepoId.value = "";
  }
}
</script>

<template>
  <ModalDialog
    :open="open"
    :title="isEdit ? `编辑自定义配方 · ${editingRecipe?.name}` : '导入与社区发现模型配方'"
    subtitle="支持手工录入、导出信封 JSON 一键拆包，或直接检索开源模型社区一键建卡"
    size="xl"
    :busy="saving || Boolean(importingRepoId)"
    @update:open="emit('update:open', $event)"
  >
    <template #icon>
      <span class="recipe-dialog-mark">
        <Edit3 v-if="isEdit" aria-hidden="true" />
        <Globe v-else-if="activeTab === 'hub'" aria-hidden="true" />
        <Upload v-else aria-hidden="true" />
      </span>
    </template>

    <div class="recipe-sheet import-fields space-y-4 text-xs">
      <!-- 双页签切换（新建模式可见） -->
      <div v-if="!isEdit" class="import-tabs grid grid-cols-2 gap-1.5 rounded-xl border border-nexus-border bg-nexus-elevated p-1">
        <button
          type="button"
          class="inline-flex items-center justify-center gap-1.5 rounded-lg py-2 font-medium transition"
          :class="activeTab === 'manual' ? 'bg-nexus-surface text-sky-600 shadow-sm dark:text-sky-400' : 'text-nexus-muted hover:text-nexus-text'"
          :aria-pressed="activeTab === 'manual'"
          @click="activeTab = 'manual'"
        >
          <Upload class="h-3.5 w-3.5" />
          手工导入 / 信封 JSON 拆包
        </button>
        <button
          type="button"
          class="inline-flex items-center justify-center gap-1.5 rounded-lg py-2 font-medium transition"
          :class="activeTab === 'hub' ? 'bg-nexus-surface text-sky-600 shadow-sm dark:text-sky-400' : 'text-nexus-muted hover:text-nexus-text'"
          :aria-pressed="activeTab === 'hub'"
          @click="activeTab = 'hub'"
        >
          <Globe class="h-3.5 w-3.5" />
          开源社区联网搜索导入
        </button>
      </div>

      <!-- 页签一：手工导入 / 信封拆包 / 编辑 -->
      <form
        v-if="activeTab === 'manual' || isEdit"
        id="import-recipe-form"
        class="space-y-3.5"
        @submit.prevent="void handleSubmit()"
      >
        <div
          v-if="!isEdit"
          class="json-upload flex flex-wrap items-center justify-between gap-2 rounded-xl border border-sky-500/25 bg-sky-500/8 px-3 py-2 text-sky-800 dark:text-sky-200"
        >
          <span>已有他人分享的脱敏模板 JSON？可直接上传文件或在下方工作流框粘贴，自动拆包回填全部字段。</span>
          <label class="inline-flex cursor-pointer items-center gap-1 rounded-lg border border-sky-500/40 bg-nexus-surface px-2.5 py-1 text-[11px] font-medium text-sky-600 hover:bg-sky-500/10 dark:text-sky-300">
            <Upload class="h-3 w-3" />
            导入 JSON 文件
            <input type="file" accept=".json,application/json" class="hidden" :disabled="saving || Boolean(importingRepoId)" @change="handleFileUpload" />
          </label>
        </div>

        <p v-if="pendingReader" role="status" class="text-nexus-muted">正在读取配方文件，手动编辑将取消读取。</p>
        <div v-if="fileError" role="alert" class="flex flex-wrap items-center gap-2 text-rose-700 dark:text-rose-300">
          <span>{{ fileError }}当前草稿已保留。</span>
          <button type="button" class="nexus-btn-secondary" @click="fileError = ''">继续使用当前草稿</button>
        </div>
        <div
          v-if="envelopeTip"
          class="rounded-xl border border-emerald-500/35 bg-emerald-500/10 px-3 py-2 text-emerald-700 dark:text-emerald-300"
        >
          {{ envelopeTip }}
        </div>

        <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
          <label class="space-y-1">
            <span class="text-nexus-muted">配方名称 *</span>
            <input
              v-model="form.name"
              type="text"
              required
              placeholder="例如：Qwen3-14B 自定义精调版"
              class="nexus-input"
            />
          </label>

          <label class="space-y-1">
            <span class="text-nexus-muted">模型分类</span>
            <select v-model="form.category" class="nexus-select">
              <option v-for="c in CATEGORY_OPTIONS" :key="c.value" :value="c.value">
                {{ c.label }}
              </option>
            </select>
          </label>
        </div>

        <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
          <label class="space-y-1">
            <span class="text-nexus-muted">开源仓库标识（组织/模型名）</span>
            <input
              v-model="form.model_repo"
              type="text"
              placeholder="例如：Qwen/Qwen3-8B"
              class="nexus-input font-mono"
            />
          </label>
          <label class="space-y-1">
            <span class="text-nexus-muted">建议显卡档位（对齐显存矩阵键名）</span>
            <input
              v-model="form.default_gpu"
              type="text"
              list="import-gpu-tier-presets"
              placeholder="例如：T4 / L4 / A100-40GB / G4-Blackwell-96GB"
              class="nexus-input font-mono"
            />
            <datalist id="import-gpu-tier-presets">
              <option v-for="tier in GPU_TIER_PRESETS" :key="tier" :value="tier" />
            </datalist>
          </label>
        </div>

        <div class="grid grid-cols-2 gap-3 sm:grid-cols-4">
          <label class="space-y-1">
            <span class="text-nexus-muted">参数量（B）</span>
            <input v-model.number="form.params_b" type="number" step="0.1" min="0" class="nexus-input font-mono" />
          </label>
          <label class="space-y-1">
            <span class="text-nexus-muted">默认精度</span>
            <input v-model="form.default_quant" type="text" class="nexus-input font-mono" />
          </label>
          <label class="space-y-1">
            <span class="text-nexus-muted">预计显存（GB）</span>
            <input v-model.number="form.estimated_vram_gb" type="number" step="0.5" min="0.5" class="nexus-input font-mono" />
          </label>
          <label class="space-y-1">
            <span class="text-nexus-muted">预计磁盘（GB）</span>
            <input v-model.number="form.estimated_disk_gb" type="number" step="1" min="1" :max="MAX_RECIPE_DISK_GB" class="nexus-input font-mono" />
          </label>
        </div>

        <div
          v-if="Number(form.estimated_disk_gb) > MAX_COLAB_DISK_HINT_GB"
          class="flex items-center gap-1.5 rounded-xl border border-amber-500/35 bg-amber-500/10 px-3 py-2 text-[11px] text-amber-800 dark:text-amber-200"
        >
          <AlertTriangle class="h-3.5 w-3.5 shrink-0 text-amber-500" />
          <span>提示：预计磁盘大于常见云端单盘 {{ MAX_COLAB_DISK_HINT_GB }} GB 容量，建议确认权重已精简或选用大容量自有显卡节点。</span>
        </div>

        <label class="block space-y-1">
          <span class="text-nexus-muted">模型简介</span>
          <textarea
            v-model="form.description"
            rows="2"
            placeholder="简要描述模型特长与适用场景"
            class="nexus-input resize-none"
          />
        </label>

        <div v-if="isEdit" class="space-y-2.5">
          <label class="block space-y-1">
            <span class="text-nexus-muted">自定义启动命令（可选，留空沿用原工作流）</span>
            <textarea v-model="form.start_command" rows="3" class="nexus-input font-mono text-[11px]" />
            <span class="block text-[11px] text-nexus-muted">
              提示：修改启动命令将切换为自定义执行，请自行保留工具调用参数（vLLM 需含
              <code>--enable-auto-tool-choice --tool-call-parser</code>，llama-server 需含
              <code>--jinja</code>）；若仅调整解析器，建议在下方高级工作流中设置
              <code>tool_call_parser</code> / <code>reasoning_parser</code>。
            </span>
          </label>

          <!-- 可折叠高级工作流 JSON 编辑区（支持修改协议/端口/依赖包等全字段） -->
          <div class="rounded-xl border border-nexus-border bg-nexus-elevated/60">
            <button
              type="button"
              class="flex w-full items-center justify-between gap-2 px-3 py-2 text-left text-[11px] font-medium text-nexus-text hover:text-sky-600 dark:hover:text-sky-400"
              @click="advancedWorkflowOpen = !advancedWorkflowOpen"
            >
              <span class="inline-flex items-center gap-1.5">
                <Code2 class="h-3.5 w-3.5 text-sky-500" />
                高级工作流配置（可修改引擎、端口、协议 gateway_protocol 与依赖包）
              </span>
              <ChevronUp v-if="advancedWorkflowOpen" class="h-3.5 w-3.5" />
              <ChevronDown v-else class="h-3.5 w-3.5" />
            </button>
            <div v-if="advancedWorkflowOpen" class="space-y-2 border-t border-nexus-border/70 p-3">
              <div class="flex flex-wrap items-center justify-between gap-2 text-[11px]">
                <span :class="workflowJsonCheck.ok ? 'text-emerald-600 dark:text-emerald-400' : 'text-rose-600 dark:text-rose-400'">
                  {{ workflowJsonCheck.ok ? "JSON 语法校验通过" : `语法异常：${workflowJsonCheck.error}` }}
                </span>
                <button
                  type="button"
                  class="rounded-md border border-nexus-border bg-nexus-surface px-2 py-0.5 text-[10px] text-nexus-text hover:border-sky-500/45"
                  @click="formatWorkflowJson"
                >
                  一键格式化 JSON
                </button>
              </div>
              <textarea
                v-model="form.workflow_text"
                rows="6"
                class="nexus-input bg-nexus-bg font-mono text-[11px]"
              />
            </div>
          </div>
        </div>

        <label v-else class="block space-y-1">
          <div class="flex items-center justify-between gap-2">
            <span class="text-nexus-muted">工作流配置 JSON（可直接粘贴导出信封 JSON 自动拆包）</span>
            <button
              type="button"
              class="rounded-md border border-nexus-border bg-nexus-elevated px-2 py-0.5 text-[10px] text-nexus-muted hover:text-sky-500"
              @click="formatWorkflowJson"
            >
              格式化
            </button>
          </div>
          <textarea
            v-model="form.workflow_text"
            rows="5"
            class="nexus-input font-mono text-[11px]"
            @input="fileError = ''; envelopeTip = ''"
            @blur="handleWorkflowPasteCheck"
          />
          <span v-if="form.category === 'audio' || form.category === 'custom'" class="block break-words text-[11px] text-nexus-muted">
            导入语音转写服务时，设置 <code>"gateway_protocol": "audio-transcriptions"</code>，并在
            <code>start_command</code> 填写启动命令；纯语音合成可填 <code>audio-speech</code>。
          </span>
        </label>

        <div
          v-if="formError"
          class="rounded-xl border border-rose-500/35 bg-rose-500/10 p-3 text-rose-700 dark:text-rose-300"
        >
          {{ formError }}
        </div>
      </form>

      <!-- 页签二：开源社区联网搜索与一键导入 -->
      <div v-else class="space-y-3.5">
        <form
          class="grid grid-cols-1 gap-2.5 rounded-xl border border-nexus-border bg-nexus-elevated/70 p-3 sm:grid-cols-12"
          @submit.prevent="void searchHubModels()"
        >
          <div class="relative sm:col-span-5">
            <Search class="pointer-events-none absolute left-3 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-nexus-muted" />
            <input
              v-model="hubQuery"
              type="text"
              placeholder="搜索开源模型（如 Qwen3、FLUX、GGUF、Whisper）"
              class="nexus-input pl-8"
            />
          </div>
          <select v-model="hubCategory" class="nexus-select sm:col-span-2">
            <option value="llm">大语言</option>
            <option value="image">图像生成</option>
            <option value="video">视频生成</option>
            <option value="audio">语音音频</option>
          </select>
          <select v-model="hubSort" class="nexus-select sm:col-span-2">
            <option value="downloads">下载最多</option>
            <option value="likes">点赞最多</option>
            <option value="lastModified">最新更新</option>
          </select>
          <button
            type="submit"
            :disabled="hubLoading"
            class="nexus-btn-primary sm:col-span-3"
          >
            <Sparkles class="h-3.5 w-3.5" />
            {{ hubLoading ? "检索中..." : "联网检索模型" }}
          </button>

          <div class="flex flex-wrap items-center justify-between gap-2 pt-0.5 sm:col-span-12">
            <div class="flex flex-wrap items-center gap-1.5 text-[11px]">
              <span class="text-nexus-muted">热门直搜：</span>
              <button
                v-for="hot in HUB_HOT_KEYWORDS"
                :key="hot.label"
                type="button"
                class="rounded-full border border-nexus-border bg-nexus-surface px-2.5 py-0.5 font-mono text-[10px] text-nexus-text transition hover:border-sky-500/45 hover:text-sky-600 dark:hover:text-sky-400"
                @click="quickSearchHub(hot.query, hot.category)"
              >
                {{ hot.label }}
              </button>
            </div>
            <label class="inline-flex cursor-pointer items-center gap-2 text-[11px] text-nexus-muted">
              <input v-model="hubMirror" type="checkbox" class="h-3.5 w-3.5 accent-sky-600" />
              <span>使用国内加速镜像（hf-mirror.com）检索与导入</span>
            </label>
            <span v-if="hubMirrorLabel" class="font-mono text-[10px] text-nexus-muted">
              当前数据源：{{ hubMirrorLabel }}
            </span>
          </div>
        </form>

        <div v-if="hubError" class="rounded-xl border border-rose-500/35 bg-rose-500/10 p-3 text-rose-700 dark:text-rose-300">
          {{ hubError }}
        </div>
        <div v-if="hubDiagnostic" class="rounded-xl border border-amber-500/30 bg-amber-500/10 px-3 py-2 text-[11px] text-amber-800 dark:text-amber-200">
          {{ hubDiagnostic }}
        </div>

        <div v-if="hubItems.length === 0 && !hubLoading" class="rounded-xl border border-dashed border-nexus-border py-10 text-center text-nexus-muted">
          输入模型关键词后点击「联网检索模型」，自动推断参数规模、量化格式与推理引擎，一键导入模型广场。
        </div>

        <div v-else class="grid max-h-[360px] grid-cols-1 gap-2.5 overflow-y-auto pr-0.5 sm:grid-cols-2">
          <div
            v-for="item in hubItems"
            :key="item.repo_id"
            class="flex flex-col justify-between gap-2.5 rounded-xl border border-nexus-border bg-nexus-surface p-3"
          >
            <div class="space-y-1.5">
              <div class="flex items-start justify-between gap-2">
                <a
                  :href="safeHref(item.source_url) || `https://huggingface.co/${item.repo_id}`"
                  target="_blank"
                  rel="noreferrer"
                  class="inline-flex min-w-0 items-center gap-1 font-mono text-xs font-semibold text-nexus-text hover:text-sky-500"
                >
                  <span class="truncate">{{ item.repo_id }}</span>
                  <ExternalLink class="h-3 w-3 shrink-0" />
                </a>
                <StatusBadge v-if="item.is_gguf" tone="success" label="GGUF" size="xs" />
              </div>
              <div class="flex flex-wrap items-center gap-2 font-mono text-[11px] text-nexus-muted tabular-nums">
                <span>下载 {{ formatCompactNumber(item.downloads) }}</span>
                <span>· 点赞 {{ formatCompactNumber(item.likes) }}</span>
                <span v-if="item.params_b_guess > 0">· 约 {{ item.params_b_guess }}B</span>
                <span v-if="item.license_name" class="font-sans">· {{ item.license_name }}</span>
              </div>
            </div>
            <button
              type="button"
              :disabled="Boolean(importingRepoId)"
              class="nexus-btn-secondary w-full py-1.5 text-[11px]"
              @click="void importFromHub(item)"
            >
              <Download class="h-3.5 w-3.5 text-sky-500" />
              {{ importingRepoId === item.repo_id ? "正在生成配方..." : "一键导入配方广场" }}
            </button>
          </div>
        </div>
      </div>
    </div>

    <template #footer>
      <button
        type="button"
        :disabled="saving || Boolean(importingRepoId)"
        class="nexus-btn-secondary"
        @click="emit('update:open', false)"
      >
        取消
      </button>
      <button
        v-if="activeTab === 'manual' || isEdit"
        type="submit"
        form="import-recipe-form"
        :disabled="saving || Boolean(importingRepoId) || Boolean(pendingReader) || Boolean(fileError)"
        class="nexus-btn-primary px-4"
      >
        {{ saving ? "保存中..." : isEdit ? "保存修改" : "确认导入配方" }}
      </button>
    </template>
  </ModalDialog>
</template>
