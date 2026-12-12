<script setup lang="ts">
// 远端工作台主页面（支持 ?nodeId=&tab= 深链直达、共享节点缓存、历史脚本语法着色、执行计时与中止、远程文件与终端懒加载保活）
import { computed, defineAsyncComponent, nextTick, onBeforeUnmount, reactive, ref, watch } from "vue";
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
import { useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import { useRoute, useRouter } from "vue-router";
import {
  Activity,
  BookmarkPlus,
  Clock,
  Code2,
  Cpu,
  FolderOpen,
  HardDrive,
  History,
  Play,
  RefreshCw,
  Server,
  Sparkles,
  Square,
  Terminal
} from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import { useDraftStore } from "@/shared/stores/draftStore";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatLatencyMs, formatShortTime, formatVramPair } from "@/shared/utils/format";
import type { components } from "@/shared/api/schema.generated";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import CopyButton from "@/shared/components/CopyButton.vue";
import EmptyState from "@/shared/components/EmptyState.vue";
import SnippetLibraryPanel, { type SnippetItem } from "./SnippetLibraryPanel.vue";
import HighlightedCodeBlock from "../playground/HighlightedCodeBlock.vue";
import {
  formatSshEndpoint,
  isSshNode,
  nodeSourceBadgeClass,
  nodeSourcePrefix,
  nodeSourceShortLabel
} from "../recipes/nodeSource";

const RemoteFilesPanel = defineAsyncComponent(() => import("./RemoteFilesPanel.vue"));
const InteractiveTerminalPanel = defineAsyncComponent(() => import("./InteractiveTerminalPanel.vue"));

type PoolNodeOut = components["schemas"]["PoolNodeOut"];
type ExecutionRecord = components["schemas"]["ExecutionRecord"];

interface NodesListRes {
  items: PoolNodeOut[] | null;
  total: number;
}
interface HistoryListRes {
  items: ExecutionRecord[] | null;
  total: number;
}

interface OpsTemplateItem {
  id: string;
  title: string;
  category: string;
  language: "bash" | "python";
  description: string;
  recommended_timeout: number;
  code: string;
}

const FALLBACK_OPS_TEMPLATES: readonly OpsTemplateItem[] = [
  {
    id: "pytorch-cuda-check",
    title: "PyTorch 与 CUDA 检测",
    category: "gpu",
    language: "python",
    description: "一键核验 PyTorch 版本、显卡驱动与可用显存余量",
    recommended_timeout: 30,
    code: `import platform
print("Python 版本:", platform.python_version())
try:
    import torch
    print("PyTorch 版本:", torch.__version__)
    print("CUDA 可用:", torch.cuda.is_available())
    if torch.cuda.is_available():
        for i in range(torch.cuda.device_count()):
            props = torch.cuda.get_device_properties(i)
            free_b, total_b = torch.cuda.mem_get_info(i)
            print(f"显卡 {i}: {props.name} | 可用显存 {free_b/1024**3:.1f}/{total_b/1024**3:.1f} GB")
except Exception as exc:
    print("未检测到 PyTorch:", exc)
`
  },
  {
    id: "hf-speed-check",
    title: "模型社区下载测速",
    category: "network",
    language: "bash",
    description: "实测节点访问开源模型主站与国内加速镜像握手延迟",
    recommended_timeout: 30,
    code: `echo "=== 开源模型主站 (huggingface.co) ==="
curl -sS -o /dev/null -w "响应码: %{http_code} | 建连: %{time_connect}s | 首字节: %{time_starttransfer}s\\n" --max-time 8 https://huggingface.co/ || echo "主站访问超时"
echo "=== 国内镜像站 (hf-mirror.com) ==="
curl -sS -o /dev/null -w "响应码: %{http_code} | 建连: %{time_connect}s | 首字节: %{time_starttransfer}s\\n" --max-time 8 https://hf-mirror.com/ || echo "镜像站访问超时"
`
  },
  {
    id: "sys-gpu-vram-detail",
    title: "系统资源与显存明细",
    category: "system",
    language: "bash",
    description: "汇总展示显卡温度、显存占用、内存余量与磁盘水位",
    recommended_timeout: 25,
    code: `nvidia-smi --query-gpu=name,temperature.gpu,utilization.gpu,memory.used,memory.total --format=csv
echo ""
free -h
echo ""
df -h / /tmp
`
  },
  {
    id: "ai-ports-listen",
    title: "推理服务端口监听",
    category: "service",
    language: "bash",
    description: "排查 8000/8080/8188/8200/8090 等模型推理端口状态",
    recommended_timeout: 20,
    code: `ss -tlnp 2>/dev/null | grep -E ":(8000|8080|8090|8188|8200|11434)\\b" || netstat -tln 2>/dev/null | grep -E ":(8000|8080|8090|8188|8200|11434)\\b" || echo "当前未检测到常见推理端口正在监听"
`
  },
  {
    id: "cache-disk-top",
    title: "模型缓存与大文件盘点",
    category: "cleanup",
    language: "bash",
    description: "定位占用空间最大的模型权重缓存与临时日志目录",
    recommended_timeout: 30,
    code: `echo "=== 根目录与缓存空间占用 ==="
du -sh ~/.cache/huggingface ~/.cache/modelscope /tmp/nexus* 2>/dev/null || true
df -h /
`
  },
  {
    id: "gpu-process-audit",
    title: "显卡与高内存进程巡检",
    category: "gpu",
    language: "bash",
    description: "列出占用显存的计算进程与前 12 条高内存进程",
    recommended_timeout: 20,
    code: `nvidia-smi --query-compute-apps=pid,process_name,used_memory --format=csv 2>/dev/null || true
echo ""
ps -eo pid,pcpu,pmem,cmd --sort=-pmem | head -n 12
`
  }
];

const TEMPLATE_CATEGORY_META: Record<string, { label: string; cls: string }> = {
  gpu: { label: "显卡框架", cls: "border-sky-500/35 bg-sky-500/10 text-sky-700 dark:text-sky-300" },
  network: { label: "网络测速", cls: "border-emerald-500/35 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300" },
  system: { label: "系统资源", cls: "border-indigo-500/35 bg-indigo-500/10 text-indigo-700 dark:text-indigo-300" },
  model: { label: "模型推理", cls: "border-violet-500/35 bg-violet-500/10 text-violet-700 dark:text-violet-300" },
  service: { label: "服务端口", cls: "border-amber-500/35 bg-amber-500/10 text-amber-700 dark:text-amber-300" },
  cleanup: { label: "空间盘点", cls: "border-rose-500/35 bg-rose-500/10 text-rose-700 dark:text-rose-300" }
};

const QUICK_DIAGNOSTICS = [
  { label: "查显卡", command: "nvidia-smi" },
  { label: "查磁盘", command: "df -h / /tmp" },
  { label: "查内存", command: "free -h" },
  { label: "查进程", command: "ps -eo pid,pcpu,pmem,cmd --sort=-pmem | head -n 15" }
] as const;

const route = useRoute();
const router = useRouter();
const ui = useUiStore();
const draftStore = useDraftStore();
const queryClient = useQueryClient();

const VALID_WORK_TABS = new Set<"exec" | "files" | "terminal">(["exec", "files", "terminal"]);
const activeTab = ref<"exec" | "files" | "terminal">("exec");
// 首次点击后保持挂载，切去改文件再切回交互终端绝不断开 WebSocket 也不丢输出
const visitedTabs = reactive({ files: false, terminal: false });
const terminalPrefill = ref<{ id: number; command: string } | null>(null);
let terminalPrefillSeq = 0;

function syncWorkbenchQuery(nodeId: string, tab: "exec" | "files" | "terminal"): void {
  const curNode = typeof route.query.nodeId === "string" ? route.query.nodeId : "";
  const curTab = typeof route.query.tab === "string" ? route.query.tab : "";
  if (curNode === nodeId && curTab === (tab === "exec" ? "" : tab)) return;
  const nextQuery: Record<string, string> = {};
  if (nodeId) nextQuery.nodeId = nodeId;
  if (tab !== "exec") nextQuery.tab = tab;
  void router.replace({ path: "/workbench", query: nextQuery });
}

function switchWorkTab(tab: "exec" | "files" | "terminal", syncUrl = true): void {
  activeTab.value = tab;
  if (tab === "files") visitedTabs.files = true;
  if (tab === "terminal") visitedTabs.terminal = true;
  if (syncUrl && selectedNodeId.value) {
    syncWorkbenchQuery(selectedNodeId.value, tab);
  }
}

function handleInspectInTerminal(command: string): void {
  switchWorkTab("terminal");
  terminalPrefillSeq += 1;
  terminalPrefill.value = { id: terminalPrefillSeq, command };
  ui.notify("info", "已切至交互终端并预填排查命令", "连接终端后按回车即可查看系统目录");
}
// 草稿只消费一次。后续显卡刷新只能更新状态，不能替用户改选另一台机器。
const selectedNodeId = ref(draftStore.consumeWorkbenchNodeDraft() ?? "");
const language = ref<"bash" | "python">("bash");
const timeoutSeconds = ref<number>(60);
const codeText = ref<string>("nvidia-smi");
const latestRecord = ref<ExecutionRecord | null>(null);
const execElapsedSec = ref(0);
const outputSectionRef = ref<HTMLElement | null>(null);
const draftSnippetCommand = ref<{ id: number; command: string } | null>(null);

let snippetDraftSeq = 0;
let execAbortCtrl: AbortController | null = null;
let execAbortedByUser = false;
let execTimer: number | null = null;
let activeExecNodeId = "";

function startExecTimer(): void {
  execElapsedSec.value = 0;
  stopExecTimer();
  execTimer = window.setInterval(() => {
    execElapsedSec.value += 1;
  }, 1000);
}

function stopExecTimer(): void {
  if (execTimer !== null) {
    window.clearInterval(execTimer);
    execTimer = null;
  }
}

function cancelExecution(silent = false): void {
  if (execAbortCtrl) {
    execAbortedByUser = true;
    execAbortCtrl.abort();
    execAbortCtrl = null;
    stopExecTimer();
    if (!silent) {
      ui.notify("info", "已取消本次远端执行等待");
    }
  }
}

watch(
  [() => route.query.nodeId, () => route.query.tab],
  ([nodeId, tab]) => {
    if (route.path !== "/workbench") return;
    if (typeof nodeId === "string" && nodeId.trim()) selectedNodeId.value = nodeId.trim();
    const key = typeof tab === "string" ? tab.trim().toLowerCase() : "";
    const workTab = key as "exec" | "files" | "terminal";
    switchWorkTab(VALID_WORK_TABS.has(workTab) ? workTab : "exec", false);
  },
  { immediate: true }
);

// 与全局算力池共享 ["pool-nodes"] 缓存键，避免跨页重复拉取全量节点
const nodesQuery = useQuery({
  queryKey: ["pool-nodes"],
  queryFn: () => apiFetch<NodesListRes>("/api/pool/nodes")
});

const templatesQuery = useQuery({
  queryKey: ["workbench-ops-templates"],
  queryFn: () => apiFetch<{ items: OpsTemplateItem[] | null; total: number }>("/api/workbench/templates"),
  retry: false
});

const nodes = computed<PoolNodeOut[]>(() => nodesQuery.data.value?.items ?? []);
const activeNodes = computed(() => nodes.value.filter((n) => n.status === "running" || n.status === "warm"));

const opsTemplates = computed<readonly OpsTemplateItem[]>(() => {
  const remote = templatesQuery.data.value?.items;
  if (Array.isArray(remote) && remote.length >= 6) return remote.slice(0, 6);
  if (Array.isArray(remote) && remote.length > 0) {
    const merged = [...remote];
    for (const fb of FALLBACK_OPS_TEMPLATES) {
      if (merged.length >= 6) break;
      if (!merged.some((t) => t.id === fb.id)) merged.push(fb);
    }
    return merged;
  }
  return FALLBACK_OPS_TEMPLATES;
});

watch(
  nodes,
  (all) => {
    if (!selectedNodeId.value && all.length > 0) {
      selectedNodeId.value = (activeNodes.value[0] ?? all[0]).id;
    }
  },
  { immediate: true }
);

// 切换节点时立即清空上一节点的执行输出并中止未完成等待，杜绝跨节点回执串台，并保持深链同步
watch(selectedNodeId, (nextId, prevId) => {
  if (prevId && nextId !== prevId) {
    latestRecord.value = null;
    cancelExecution(true);
  }
  if (nextId && route.path === "/workbench") syncWorkbenchQuery(nextId, activeTab.value);
}, { immediate: true });

const selectedNode = computed<PoolNodeOut | null>(() => nodes.value.find((n) => n.id === selectedNodeId.value) ?? null);
const canExecute = computed(() => Boolean(selectedNode.value && selectedNode.value.status !== "stopped"));

function formatNodeDisplay(node: PoolNodeOut): string {
  const name = (node.name || node.id).trim();
  const gpu = (node.gpu_type || "").trim();
  return !gpu || name.toLowerCase().includes(gpu.toLowerCase()) ? name : `${name} · ${gpu}`;
}

const historyQuery = useQuery({
  queryKey: computed(() => ["workbench-history", selectedNodeId.value]),
  enabled: computed(() => Boolean(selectedNode.value)),
  queryFn: () =>
    apiFetch<HistoryListRes>(`/api/workbench/${encodeURIComponent(selectedNodeId.value)}/exec/history?limit=50`)
});
const historyItems = computed<ExecutionRecord[]>(() => historyQuery.data.value?.items ?? []);
const historyOnlyFailed = ref(false);
const historyExpanded = ref(false);
const failedHistoryCount = computed(() => historyItems.value.filter((r) => r.exit_code !== 0).length);
const filteredHistoryItems = computed(() =>
  historyOnlyFailed.value ? historyItems.value.filter((r) => r.exit_code !== 0) : historyItems.value
);
const visibleHistoryItems = computed(() =>
  historyExpanded.value ? filteredHistoryItems.value : filteredHistoryItems.value.slice(0, 8)
);

const execMutation = useMutation({
  mutationFn: async (payload: { nodeId: string; code: string; language: "bash" | "python"; timeout: number }) => {
    execAbortCtrl = new AbortController();
    execAbortedByUser = false;
    activeExecNodeId = payload.nodeId;
    startExecTimer();
    try {
      return await apiFetch<ExecutionRecord>(`/api/workbench/${encodeURIComponent(payload.nodeId)}/exec`, {
        method: "POST",
        body: { code: payload.code, language: payload.language, timeout_seconds: payload.timeout },
        signal: execAbortCtrl.signal
      });
    } finally {
      stopExecTimer();
      execAbortCtrl = null;
    }
  },
  onSuccess: (rec, vars) => {
    // 若执行期间用户已切走节点，忽略滞后回包防止串台
    if (vars.nodeId !== selectedNodeId.value) return;
    latestRecord.value = rec;
    ui.notify(
      rec.exit_code === 0 ? "success" : "info",
      rec.exit_code === 0
        ? `远端命令执行完成（${formatLatencyMs(rec.duration_ms)}）`
        : `远端命令已返回非零退出码（${rec.exit_code}）`
    );
    void queryClient.invalidateQueries({ queryKey: ["workbench-history", vars.nodeId] });
  },
  onError: (err, vars) => {
    if (execAbortedByUser || vars.nodeId !== activeExecNodeId) {
      execAbortedByUser = false;
      return;
    }
    ui.notify("error", "远端执行失败", err instanceof Error ? err.message : "请检查节点在线状态");
  }
});

function runCurrentCode(): void {
  // 快捷键、书签与诊断胶囊也会调用这里；上一次未结束时再发会覆盖取消句柄与计时器。
  if (execMutation.isPending.value) return;
  const trimmed = codeText.value.trim();
  if (!canExecute.value || !selectedNodeId.value) {
    ui.notify("error", "当前节点不可执行", "请先选择一台运行中的在线算力节点");
    return;
  }
  if (!trimmed) {
    ui.notify("error", "请输入要执行的命令或代码");
    return;
  }
  const safeTimeout = Math.max(5, Math.min(600, Math.round(Number(timeoutSeconds.value) || 60)));
  timeoutSeconds.value = safeTimeout;
  execMutation.mutate({
    nodeId: selectedNodeId.value,
    code: trimmed,
    language: language.value,
    timeout: safeTimeout
  });
}

function saveCurrentAsSnippet(): void {
  const trimmed = codeText.value.trim();
  if (!trimmed) {
    ui.notify("info", "编辑器为空，请先输入命令再存为书签");
    return;
  }
  snippetDraftSeq += 1;
  draftSnippetCommand.value = { id: snippetDraftSeq, command: trimmed };
}

function detectSnippetLanguage(cmd: string): "bash" | "python" {
  const lower = cmd.trim().toLowerCase();
  if (lower.startsWith("import ") || lower.startsWith("from ") || lower.includes("print(")) {
    return "python";
  }
  return "bash";
}

function applyOpsTemplate(tpl: OpsTemplateItem, autoRun: boolean): void {
  language.value = tpl.language === "python" ? "python" : "bash";
  codeText.value = tpl.code;
  timeoutSeconds.value = Math.max(5, Math.min(600, Number(tpl.recommended_timeout) || 60));
  switchWorkTab("exec");
  if (autoRun && canExecute.value) {
    runCurrentCode();
  } else {
    ui.notify("info", `已载入诊断模板「${tpl.title}」`);
  }
}

function handleFillSnippet(item: SnippetItem): void {
  language.value = detectSnippetLanguage(item.command);
  codeText.value = item.command;
  switchWorkTab("exec");
  ui.notify("info", `已将书签「${item.title}」填入执行框`);
}

function handleRunSnippet(item: SnippetItem): void {
  language.value = detectSnippetLanguage(item.command);
  codeText.value = item.command;
  switchWorkTab("exec");
  runCurrentCode();
}

function handleEditorKeydown(ev: KeyboardEvent): void {
  if ((ev.ctrlKey || ev.metaKey) && ev.key === "Enter") {
    ev.preventDefault();
    runCurrentCode();
  }
}

function runQuickDiagnostic(command: string, label: string): void {
  language.value = "bash";
  codeText.value = command;
  switchWorkTab("exec");
  if (canExecute.value) {
    runCurrentCode();
  } else {
    ui.notify("info", `已填入「${label}」诊断命令`);
  }
}

function selectHistoryRecord(rec: ExecutionRecord): void {
  latestRecord.value = rec;
  codeText.value = rec.code;
  language.value = rec.language === "python" ? "python" : "bash";
  ui.notify("info", "已回填该条历史命令与执行回执");
  void nextTick(() => {
    outputSectionRef.value?.scrollIntoView({ behavior: "smooth", block: "nearest" });
  });
}

onBeforeUnmount(() => {
  cancelExecution(true);
  stopExecTimer();
});
</script>

<template>
  <div class="workbench min-w-0 space-y-4">
    <!-- 顶栏：节点切换 + 三合一页签切换（脚本执行 / 远程文件 / 交互终端） -->
    <section
      class="workspace-tools nexus-card flex min-w-0 flex-wrap items-center justify-between gap-3 p-3.5 sm:px-4"
    >
      <div class="node-picker flex min-w-0 flex-wrap items-center gap-2">
        <div
          class="flex size-9 shrink-0 items-center justify-center rounded-[10px] bg-nexus-accent-soft text-nexus-accent"
        >
          <Cpu class="h-4 w-4" />
        </div>
        <span class="shrink-0 text-sm font-semibold text-nexus-text">目标节点</span>
        <StatusBadge :label="`在线 ${activeNodes.length} 台`" tone="success" size="xs" dot />
        <span
          v-if="selectedNode"
          class="hidden shrink-0 items-center gap-1 rounded-full border px-2 py-0.5 text-[10px] font-semibold sm:inline-flex"
          :class="nodeSourceBadgeClass(selectedNode)"
          :title="isSshNode(selectedNode) ? formatSshEndpoint(selectedNode, ui.privacyMask) || '自有直连主机' : '云端算力节点'"
        >
          <Server v-if="isSshNode(selectedNode)" class="h-3 w-3" />
          {{ nodeSourceShortLabel(selectedNode) }}
        </span>
        <select
          v-if="nodes.length > 0"
          v-model="selectedNodeId"
          aria-label="选择目标算力节点"
          :title="selectedNode ? formatNodeDisplay(selectedNode) : undefined"
          class="nexus-select min-w-0 flex-1 truncate"
        >
          <option v-if="selectedNodeId && !selectedNode" :value="selectedNodeId" disabled>原节点不可用，请重新选择</option>
          <option v-for="node in nodes" :key="node.id" :value="node.id">
            {{ nodeSourcePrefix(node) }}[{{ node.status === "stopped" ? "已停机" : "在线" }}] {{ formatNodeDisplay(node) }}（{{
              formatVramPair(node.vram_used_gb, node.vram_total_gb)
            }}）
          </option>
        </select>
        <button
          type="button"
          class="nexus-btn-secondary min-h-[36px] shrink-0 px-2.5 py-2 sm:min-h-0"
          @click="nodesQuery.refetch()"
        >
          <RefreshCw class="h-3.5 w-3.5" :class="nodesQuery.isFetching.value ? 'animate-spin text-sky-500' : ''" />
          刷新
        </button>
      </div>

      <div role="group" aria-label="工作台工具" class="work-tabs grid min-w-0 grid-cols-[1fr_1.22fr_1fr] gap-1 rounded-xl border border-nexus-border bg-nexus-elevated/75 p-1 text-xs">
        <button
          type="button"
          class="inline-flex min-h-11 min-w-0 items-center justify-center gap-1.5 rounded-[9px] px-0.5 font-medium transition sm:min-h-9 sm:px-3"
          :class="activeTab === 'exec' ? 'bg-nexus-surface text-nexus-accent shadow-sm' : 'text-nexus-muted hover:text-nexus-text'"
          :aria-pressed="activeTab === 'exec'"
          @click="switchWorkTab('exec')"
        >
          <Code2 class="h-3.5 w-3.5" />脚本执行
        </button>
        <button
          type="button"
          class="inline-flex min-h-11 min-w-0 items-center justify-center gap-1.5 rounded-[9px] px-0.5 font-medium transition sm:min-h-9 sm:px-3"
          :class="activeTab === 'files' ? 'bg-nexus-surface text-nexus-accent shadow-sm' : 'text-nexus-muted hover:text-nexus-text'"
          :aria-pressed="activeTab === 'files'"
          @click="switchWorkTab('files')"
        >
          <FolderOpen class="h-3.5 w-3.5" />远程文件管理
        </button>
        <button
          type="button"
          class="inline-flex min-h-11 min-w-0 items-center justify-center gap-1.5 rounded-[9px] px-0.5 font-medium transition sm:min-h-9 sm:px-3"
          :class="activeTab === 'terminal' ? 'bg-nexus-surface text-nexus-accent shadow-sm' : 'text-nexus-muted hover:text-nexus-text'"
          :aria-pressed="activeTab === 'terminal'"
          @click="switchWorkTab('terminal')"
        >
          <Terminal class="h-3.5 w-3.5" />交互式终端
        </button>
      </div>
    </section>

    <p
      v-if="nodes.length && selectedNodeId && !selectedNode"
      role="status"
      class="rounded-lg border border-amber-500/25 bg-amber-500/10 px-4 py-3 text-sm text-amber-800 dark:text-amber-200"
    >
      所选节点已不在显卡池中。请确认目标并重新选择，工作台不会自动切换到其他节点。
    </p>

    <QueryErrorBanner
      v-if="nodesQuery.isError.value && nodes.length === 0"
      title="算力节点列表加载失败"
      :message="nodesQuery.error.value instanceof Error ? nodesQuery.error.value.message : undefined"
      :retrying="nodesQuery.isFetching.value"
      @retry="nodesQuery.refetch()"
    />
    <EmptyState
      v-else-if="!nodesQuery.isLoading.value && nodes.length === 0"
      title="当前显卡池尚无可用节点"
      description="先前往「多区域抢卡」获取云端显卡，或在「显卡池」纳管一台自有显卡主机后即可使用远端工作台。"
      illustration="nodes"
      primary-label="去多区域抢卡"
      secondary-label="去显卡池"
      @primary="router.push('/racer')"
      @secondary="router.push('/gpu-pool')"
    />

    <!-- 主工作区：左侧执行/文件/终端 + 右侧命令书签库 -->
    <div v-else class="workspace-body grid min-w-0 grid-cols-1 items-start gap-4">
      <div class="min-w-0 space-y-4">
        <!-- 模式一：命令与脚本一键执行 + 内置 6 格高频运维模板 + 历史回看（v-show 切换保活） -->
        <div v-show="activeTab === 'exec'" class="space-y-4">
          <section class="script-panel nexus-card min-w-0 space-y-3.5 p-3.5 sm:p-5">
            <div class="editor-tools flex flex-wrap items-center justify-between gap-3">
              <div class="inline-flex rounded-xl border border-nexus-border bg-nexus-elevated p-0.5 text-xs">
                <button
                  v-for="lang in (['bash', 'python'] as const)"
                  :key="lang"
                  type="button"
                  class="rounded-lg px-3 py-1 font-medium transition"
                  :class="
                    language === lang
                      ? 'bg-nexus-surface text-nexus-accent shadow-sm'
                      : 'text-nexus-muted hover:text-nexus-text'
                  "
                  :aria-pressed="language === lang"
                  @click="language = lang"
                >
                  {{ lang === "bash" ? "终端脚本（Bash）" : "Python 代码" }}
                </button>
              </div>

              <div class="flex flex-wrap items-center gap-2 text-xs">
                <label class="inline-flex items-center gap-1.5 text-nexus-muted" title="单次执行最长支持 600 秒">
                  <Clock class="h-3.5 w-3.5" />
                  超时（5~600 秒）
                  <input
                    v-model.number="timeoutSeconds"
                    type="number"
                    min="5"
                    max="600"
                    class="nexus-input w-20 px-2 py-1 font-mono"
                  />
                </label>
                <button
                  v-if="execMutation.isPending.value"
                  type="button"
                  class="inline-flex items-center gap-1 rounded-xl border border-rose-500/40 bg-rose-500/15 px-3 py-1.5 text-xs font-semibold text-rose-600 transition hover:bg-rose-500/25 dark:text-rose-300"
                  @click="cancelExecution(false)"
                >
                  <Square class="h-3.5 w-3.5" />
                  取消等待（{{ execElapsedSec }} 秒）
                </button>
                <button
                  v-else
                  type="button"
                  :disabled="!canExecute"
                  class="nexus-btn-primary py-1.5"
                  @click="runCurrentCode"
                >
                  <Play class="h-3.5 w-3.5" />
                  运行（Ctrl+Enter）
                </button>
              </div>
            </div>

            <!-- 小白高频只读诊断快捷胶囊 -->
            <div class="quick-commands flex flex-wrap items-center gap-2 text-xs">
              <span class="text-nexus-muted">一键诊断</span>
              <button
                v-for="item in QUICK_DIAGNOSTICS"
                :key="item.label"
                type="button"
                class="inline-flex min-h-8 items-center justify-center gap-1.5 rounded-lg bg-nexus-elevated/75 px-3 py-1 font-medium text-nexus-secondary transition hover:bg-nexus-accent-soft hover:text-nexus-accent"
                :title="`点击立即运行：${item.command}`"
                @click="runQuickDiagnostic(item.command, item.label)"
              >
                <HardDrive v-if="item.label === '查磁盘'" class="h-3 w-3 text-emerald-500" />
                <Activity v-else-if="item.label === '查内存'" class="h-3 w-3 text-indigo-500" />
                <Cpu v-else class="h-3 w-3 text-sky-500" />
                {{ item.label }}
              </button>
            </div>

            <!-- 编辑区始终显示目标节点，切换主题时保持终端对比度。 -->
            <div class="script-editor overflow-hidden rounded-xl border border-slate-800 bg-[#0e1b31] shadow-sm">
              <div class="flex flex-wrap items-center justify-between gap-2 border-b border-white/10 bg-[#172943] px-3.5 py-2.5 text-[11px] text-slate-300">
                <div class="flex items-center gap-2">
                  <Terminal aria-hidden="true" class="size-4 shrink-0" :class="canExecute ? 'text-emerald-300' : 'text-slate-400'" />
                  <span class="break-all font-mono text-slate-200">
                    {{ selectedNode ? formatNodeDisplay(selectedNode) : "未选定节点" }}
                  </span>
                </div>
                <div class="flex items-center gap-2">
                  <span class="hidden rounded-md border border-white/15 px-1.5 py-0.5 font-mono text-[11px] text-slate-300 sm:inline">Ctrl + Enter 立即执行</span>
                  <button
                    type="button"
                    class="inline-flex items-center gap-1 rounded-md border border-slate-700 bg-slate-800/90 px-2 py-0.5 text-[10px] text-slate-200 transition hover:border-sky-500/50 hover:text-white"
                    title="将当前脚本保存到右侧常用命令书签库"
                    @click="saveCurrentAsSnippet"
                  >
                    <BookmarkPlus class="h-3 w-3 text-sky-400" />
                    存为书签
                  </button>
                </div>
              </div>
              <textarea
                v-model="codeText"
                aria-label="脚本编辑器"
                spellcheck="false"
                autocapitalize="off"
                rows="6"
                placeholder="输入要在目标节点执行的脚本或 Python 代码（按 Ctrl + Enter 立即运行）..."
                class="block min-h-44 w-full resize-y bg-transparent p-4 font-mono text-sm leading-6 text-slate-100 outline-none placeholder:text-slate-400 focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-blue-400"
                @keydown="handleEditorKeydown"
              />
            </div>

            <!-- 最新执行输出回执 -->
            <div
              v-if="latestRecord"
              ref="outputSectionRef"
              class="script-receipt space-y-2 rounded-xl border border-nexus-border bg-nexus-elevated/45 p-3.5"
              :class="latestRecord.exit_code === 0 ? 'border-l-emerald-500' : 'border-l-rose-500'"
            >
              <div class="flex flex-wrap items-center justify-between gap-2 text-xs">
                <div class="flex flex-wrap items-center gap-2">
                  <StatusBadge
                    :tone="latestRecord.exit_code === 0 ? 'success' : 'danger'"
                    :label="`退出码 ${latestRecord.exit_code}`"
                    size="xs"
                  />
                  <span class="font-mono text-[11px] text-nexus-muted">
                    {{ latestRecord.language }} · 耗时 {{ formatLatencyMs(latestRecord.duration_ms) }} ·
                    {{ formatShortTime(latestRecord.created_at) }}
                  </span>
                </div>
                <CopyButton
                  :text="[latestRecord.stdout, latestRecord.stderr].filter(Boolean).join('\n')"
                  label="复制输出"
                  toast-target="命令输出"
                  size="xs"
                />
              </div>
              <div
                v-if="latestRecord.code"
                class="overflow-hidden rounded-lg border border-slate-300/80 bg-slate-950 shadow-sm dark:border-slate-800/90"
              >
                <div class="flex items-center justify-between border-b border-slate-800/80 bg-slate-900/90 px-2.5 py-1 text-[10px] text-slate-400">
                  <span class="font-mono text-sky-300">
                    已执行脚本 · {{ latestRecord.language === "python" ? "Python" : "Bash" }}
                  </span>
                  <CopyButton :text="latestRecord.code" label="复制脚本" toast-target="历史脚本" variant="dark" size="xs" />
                </div>
                <div class="max-h-36 overflow-auto px-3 py-2">
                  <HighlightedCodeBlock
                    :code="latestRecord.code"
                    :lang="latestRecord.language === 'python' ? 'python' : 'bash'"
                    :show-line-numbers="latestRecord.code.includes('\n')"
                  />
                </div>
              </div>
              <pre
                v-if="latestRecord.stdout"
                class="max-h-64 overflow-auto whitespace-pre-wrap break-all rounded-lg border border-slate-300/80 bg-slate-950 p-3 font-mono text-[11px] leading-relaxed text-emerald-200 shadow-sm dark:border-slate-800"
              >{{ latestRecord.stdout }}</pre>
              <pre
                v-if="latestRecord.stderr"
                class="max-h-48 overflow-auto whitespace-pre-wrap break-all rounded-lg border border-rose-500/30 bg-rose-950 p-3 font-mono text-[11px] leading-relaxed text-rose-200"
              >{{ latestRecord.stderr }}</pre>
              <div v-if="!latestRecord.stdout && !latestRecord.stderr" class="text-xs text-nexus-muted">
                命令已结束，无标准输出或错误输出。
              </div>
            </div>
          </section>

          <!-- 内置 6 格高频运维诊断模板卡片 -->
          <section class="nexus-card space-y-4 p-4 text-xs sm:p-5">
            <div class="flex flex-wrap items-center justify-between gap-2">
              <div class="flex items-center gap-2">
                <Sparkles class="h-4 w-4 text-sky-500" />
                <h3 class="text-base font-semibold text-nexus-text">内置高频运维诊断模板</h3>
              </div>
              <span class="text-[11px] text-nexus-muted">可先填入编辑器或直接运行，自动使用建议超时</span>
            </div>
            <!-- 双列舒展布局，彻底消除 1440×900 下模板标题被右侧徽章挤断省略号 -->
            <div class="ops-templates grid grid-cols-1 gap-3 sm:grid-cols-2">
              <div
                v-for="tpl in opsTemplates"
                :key="tpl.id"
                class="flex flex-col justify-between gap-2.5 rounded-xl border border-nexus-border bg-nexus-bg/65 p-3.5 transition hover:border-blue-500/40"
              >
                <div class="space-y-1.5">
                  <div class="flex flex-wrap items-center justify-between gap-1.5">
                    <span
                      class="rounded-full border px-2 py-0.5 text-[10px] font-medium"
                      :class="(TEMPLATE_CATEGORY_META[tpl.category] || TEMPLATE_CATEGORY_META.system).cls"
                    >
                      {{ (TEMPLATE_CATEGORY_META[tpl.category] || TEMPLATE_CATEGORY_META.system).label }}
                    </span>
                    <span class="font-mono text-[10px] text-nexus-muted">
                      {{ tpl.language === "python" ? "Python" : "Bash" }} · {{ tpl.recommended_timeout }} 秒
                    </span>
                  </div>
                  <h4 class="text-sm font-semibold leading-snug text-nexus-text">
                    {{ tpl.title }}
                  </h4>
                  <p class="line-clamp-2 text-[11px] leading-relaxed text-nexus-muted">
                    {{ tpl.description }}
                  </p>
                </div>
                <div class="flex flex-wrap items-center justify-end gap-2 border-t border-nexus-border pt-2">
                  <button
                    type="button"
                    class="rounded-md border border-nexus-border bg-nexus-surface px-2.5 py-1 text-[11px] text-nexus-text hover:border-sky-500/40"
                    @click="applyOpsTemplate(tpl, false)"
                  >
                    填入编辑框
                  </button>
                  <button
                    type="button"
                    :disabled="!canExecute || execMutation.isPending.value"
                    class="inline-flex items-center gap-1 rounded-lg bg-nexus-accent-soft px-2.5 py-1 text-xs font-semibold text-nexus-accent hover:ring-1 hover:ring-inset hover:ring-nexus-accent disabled:opacity-45"
                    @click="applyOpsTemplate(tpl, true)"
                  >
                    <Play class="h-2.5 w-2.5" />
                    立即运行
                  </button>
                </div>
              </div>
            </div>
          </section>

          <!-- 最近执行历史表 -->
          <section class="nexus-card p-4">
            <div class="mb-3 flex flex-wrap items-center justify-between gap-2">
              <div class="flex flex-wrap items-center gap-2">
                <History class="h-4 w-4 text-indigo-500" />
                <h3 class="text-sm font-semibold text-nexus-text">最近执行历史</h3>
                <span v-if="historyQuery.data.value" class="rounded-full bg-nexus-elevated px-2 py-0.5 font-mono text-[10px] text-nexus-muted">
                  {{ historyItems.length }}
                </span>
                <div v-if="historyItems.length > 0" class="inline-flex rounded-lg border border-nexus-border bg-nexus-elevated p-0.5 text-[10px]">
                  <button
                    type="button"
                    class="rounded px-2 py-0.5 font-medium transition"
                    :class="!historyOnlyFailed ? 'bg-nexus-surface text-sky-600 dark:text-sky-400' : 'text-nexus-muted hover:text-nexus-text'"
                    @click="historyOnlyFailed = false"
                  >
                    全部
                  </button>
                  <button
                    type="button"
                    class="rounded px-2 py-0.5 font-medium transition"
                    :class="historyOnlyFailed ? 'bg-rose-500/15 text-rose-600 dark:text-rose-400' : 'text-nexus-muted hover:text-nexus-text'"
                    @click="historyOnlyFailed = true"
                  >
                    仅失败（{{ failedHistoryCount }}）
                  </button>
                </div>
              </div>
              <button
                type="button"
                class="text-xs text-sky-600 hover:underline dark:text-sky-400"
                @click="historyQuery.refetch()"
              >
                刷新记录
              </button>
            </div>

            <QueryErrorBanner
              v-if="historyQuery.isError.value"
              title="执行历史加载失败"
              :message="historyQuery.error.value?.message"
              :retrying="historyQuery.isFetching.value"
              @retry="historyQuery.refetch()"
            />
            <div v-if="historyQuery.data.value && !historyQuery.isError.value && filteredHistoryItems.length === 0" class="py-6 text-center text-xs text-nexus-muted">
              {{
                historyOnlyFailed
                  ? "当前节点暂无非零退出码的失败执行记录。"
                  : "当前节点尚无历史执行记录，点击上方「运行」即可留存审计轨迹。"
              }}
            </div>
            <div v-if="filteredHistoryItems.length" class="divide-y divide-nexus-border">
              <button
                v-for="rec in visibleHistoryItems"
                :key="rec.id"
                type="button"
                class="flex w-full items-center justify-between gap-3 py-2.5 text-left transition hover:bg-nexus-elevated/50"
                @click="selectHistoryRecord(rec)"
              >
                <div class="min-w-0 flex-1">
                  <div class="truncate font-mono text-xs text-nexus-text">
                    {{ rec.code }}
                  </div>
                  <div class="mt-0.5 text-[11px] text-nexus-muted">
                    {{ rec.language }} · {{ formatShortTime(rec.created_at) }} ·
                    {{ formatLatencyMs(rec.duration_ms) }}
                  </div>
                </div>
                <StatusBadge
                  :tone="rec.exit_code === 0 ? 'success' : 'danger'"
                  :label="`退出码 ${rec.exit_code}`"
                  size="xs"
                />
              </button>
            </div>
            <div v-if="filteredHistoryItems.length > 8" class="mt-2.5 text-center">
              <button
                type="button"
                class="rounded-lg border border-nexus-border bg-nexus-elevated px-3 py-1 text-[11px] text-nexus-muted transition hover:border-sky-500/40 hover:text-nexus-text"
                @click="historyExpanded = !historyExpanded"
              >
                {{ historyExpanded ? "收起至前 8 条" : `展开其余 ${filteredHistoryItems.length - 8} 条执行历史` }}
              </button>
            </div>
          </section>
        </div>

        <!-- 模式二：远端安全文件管理（首次访问按需懒加载 + 切换保活） -->
        <RemoteFilesPanel
          v-if="visitedTabs.files"
          v-show="activeTab === 'files'"
          :node-id="selectedNode?.id || ''"
          :node-label="selectedNode ? formatNodeDisplay(selectedNode) : ''"
          :source-type="selectedNode?.source_type || ''"
          :can-access="canExecute"
          @inspect-in-terminal="handleInspectInTerminal"
        />

        <!-- 模式三：原生加密 WebSocket 交互终端（首次访问按需懒加载 + 切换保活永不断连） -->
        <InteractiveTerminalPanel
          v-if="visitedTabs.terminal"
          v-show="activeTab === 'terminal'"
          :node-id="selectedNode?.id || ''"
          :node-label="selectedNode ? formatNodeDisplay(selectedNode) : ''"
          :node-status="selectedNode?.status || 'stopped'"
          :source-type="selectedNode?.source_type || ''"
          :prefill-command="terminalPrefill"
        />
      </div>

      <!-- 右侧命令书签库 -->
      <div class="min-w-0">
        <SnippetLibraryPanel
          :can-run-now="canExecute"
          :draft-command="draftSnippetCommand"
          @fill="handleFillSnippet"
          @run="handleRunSnippet"
        />
      </div>
    </div>
  </div>
</template>

<style scoped>
.workbench {
  --console-bg: #0d1b30;
  --console-bar: #172941;
}
.workspace-tools { container-type: inline-size; }
.node-picker { flex: 1 1 32rem; }
.work-tabs { flex: 0 1 calc(22rem * var(--nexus-font-scale)); }
.work-tabs button { padding-inline: 4px; font-size: calc(.8125rem * var(--nexus-font-scale)); }
.work-tabs button[aria-pressed="true"] {
  font-weight: 600;
  color: white;
  background: var(--nexus-primary);
  box-shadow: var(--nexus-shadow-glow);
}
@container (max-width: 56rem) {
  .node-picker, .work-tabs { flex-basis: 100%; }
}
@media (min-width: 1280px) {
  .workspace-body { grid-template-columns: minmax(0, 1fr) clamp(315px, 25vw, 420px); }
}
.editor-tools > div:first-child { padding: 3px; gap: 2px; }
.editor-tools button { min-height: var(--nexus-control-size); }
.editor-tools button[aria-pressed="true"] { color: var(--nexus-accent); font-weight: 600; }
.quick-commands button { border: 1px solid var(--nexus-border); }
.quick-commands button:hover { border-color: rgb(var(--nexus-accent-rgb) / .35); }
.script-editor {
  background: var(--console-bg);
  border-color: var(--console-bar);
}
.script-editor > div { background: var(--console-bar); }
.script-editor > div > div:first-child { min-width: 0; flex: 1; }
.script-editor > div > div:last-child { flex: none; }
.script-editor button { min-height: 30px; padding-inline: .625rem; }
.script-editor:focus-within { box-shadow: 0 0 0 3px var(--nexus-glow-primary); }
.script-editor textarea {
  line-height: 1.75;
  tab-size: 4;
  caret-color: #72e1c4;
}
.script-receipt { border-left-width: 3px; }
.ops-templates > div { background: rgb(var(--nexus-elevated-rgb) / .44); }
.ops-templates p { font-size: calc(.8125rem * var(--nexus-font-scale)); line-height: 1.58; }
.ops-templates button { min-height: var(--nexus-control-size); }
@media (max-width: 639px), (pointer: coarse) {
  .workbench button { min-height: 44px; }
  .work-tabs button { flex-direction: column; gap: 4px; padding-block: 6px; }
  .editor-tools > div, .editor-tools > div > button { flex-grow: 1; justify-content: center; }
}
@media (max-width: 639px) {
  .node-picker select { order: 1; flex: 1 0 100%; }
  .node-picker button { margin-inline-start: auto; }
  .work-tabs button { font-size: calc(.75rem * var(--nexus-font-scale)); text-wrap: balance; }
  .editor-tools > div:last-child label { width: 100%; gap: 8px; }
  .editor-tools > div:last-child input { margin-inline-start: auto; min-height: 44px; }
  .script-editor > div { padding: 6px 10px; }
  .script-editor > div > div:first-child { gap: 5px; }
  .script-editor button { padding-inline: 6px; }
  .editor-tools > div:last-child button { width: 100%; }
  .quick-commands { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .quick-commands > span { grid-column: 1 / -1; }
  .quick-commands button { padding-inline: 4px; }
  .script-editor textarea { font-size: max(16px, calc(.875rem * var(--nexus-font-scale))); }
  .ops-templates button { flex: 1 1 auto; }
}
</style>
