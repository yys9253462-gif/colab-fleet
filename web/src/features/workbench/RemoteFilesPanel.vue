<script setup lang="ts">
// 远端工作台安全文件管理器子组件（双序列号防竞态、零依赖八语言高亮阅读/编辑双视图、未保存保护、Ctrl+S 保存与深路径截断防护）
import { computed, nextTick, onBeforeUnmount, ref, watch } from "vue";
import {
  ArrowDown,
  ArrowUp,
  ArrowUpDown,
  CornerDownRight,
  Download,
  Edit3,
  Eye,
  FileCode2,
  FilePlus2,
  Folder,
  FolderPlus,
  RefreshCw,
  Save,
  Search,
  Terminal,
  Trash2
} from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatBytes, formatShortTime } from "@/shared/utils/format";
import { triggerBlobDownload } from "@/shared/utils/download";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import ConfirmActionModal from "@/shared/components/ConfirmActionModal.vue";
import EmptyState from "@/shared/components/EmptyState.vue";
import CopyButton from "@/shared/components/CopyButton.vue";
import HighlightedCodeBlock from "../playground/HighlightedCodeBlock.vue";
import { normalizeCodeLang } from "../playground/codeHighlight";
import { isSshSourceType } from "../recipes/nodeSource";

interface RemoteFileItem {
  name: string;
  path: string;
  is_dir: boolean;
  is_symlink?: boolean;
  size: number;
  modified_at: string;
}

interface RemoteFilesListRes {
  node_id: string;
  path: string;
  items: RemoteFileItem[] | null;
  total: number;
  total_entries?: number;
  truncated?: boolean;
  skipped_invalid?: number;
}

interface FileVersion {
  path: string;
  etag?: string;
  modified_at?: string;
}

interface RemoteFileContentRes extends FileVersion {
  node_id: string;
  content: string;
  size: number;
}

// 在线文本编辑体积上限（2 MiB）与常见二进制权重/媒体后缀拦截清单
const MAX_EDITABLE_BYTES = 2 * 1024 * 1024;
const BINARY_EXT_PATTERN =
  /\.(safetensors|bin|gguf|pt|pth|ckpt|onnx|pb|h5|mp4|mov|mkv|webm|avi|png|jpe?g|webp|gif|bmp|ico|wav|mp3|flac|ogg|m4a|zip|tar|gz|tgz|bz2|xz|7z|rar|so|dll|exe|whl|pdf|pyc)$/i;

const NEW_FILE_PRESETS = [
  { label: "Python 脚本", name: "check_gpu.py" },
  { label: "Bash 脚本", name: "run.sh" },
  { label: "JSON 配置", name: "config.json" },
  { label: "空白文本", name: "notes.txt" }
] as const;

const props = defineProps<{
  nodeId: string;
  nodeLabel: string;
  sourceType?: string;
  canAccess: boolean;
}>();

const isSshTarget = computed(() => isSshSourceType(props.sourceType));

const emit = defineEmits<{
  (e: "inspect-in-terminal", command: string): void;
}>();

const ui = useUiStore();

const currentPath = ref("");
const items = ref<RemoteFileItem[]>([]);
const dirTotalEntries = ref<number | null>(null);
const dirTruncated = ref(false);
const dirSkippedInvalid = ref(0);
const loading = ref(false);
const errorText = ref("");
const filterKeyword = ref("");
const downloadingFiles = ref(new Set<string>());
const pathJumpOpen = ref(false);
const pathJumpInput = ref("");
const recentDirs = ref<string[]>([]);
const sortField = ref<"name" | "size" | "modified_at">("name");
const sortOrder = ref<"asc" | "desc">("asc");

// 新建目录弹窗
const mkdirOpen = ref(false);
const mkdirName = ref("");
const mkdirSaving = ref(false);
const mkdirInputRef = ref<HTMLInputElement | null>(null);
const editorPathInputRef = ref<HTMLInputElement | null>(null);
const editorTextareaRef = ref<HTMLTextAreaElement | null>(null);

// 文件读写编辑弹窗 + 双视图阅读/编辑 + 脏态保护
const editorOpen = ref(false);
const editorVersion = ref<FileVersion | null>(null);
const conflict = ref<RemoteFileContentRes | null>(null);
const readingConflict = ref<number>();
const editorIsNew = ref(false);
const editorMode = ref<"preview" | "edit">("preview");
const editorPath = ref("");
const editorOrigPath = ref("");
const editorContent = ref("");
const editorOrigContent = ref("");
const editorLoading = ref(false);
const editorSession = ref(0);
const conflictLoading = computed(() => readingConflict.value === editorSession.value);
const savingSession = ref<number>();
const editorSaving = computed(() => savingSession.value === editorSession.value);
const discardConfirmOpen = ref(false);

const editorExtLang = computed(() => {
  const clean = editorPath.value.trim().toLowerCase();
  const dot = clean.lastIndexOf(".");
  if (dot <= 0) return "";
  return clean.slice(dot + 1);
});

const editorLangLabel = computed(() => normalizeCodeLang(editorExtLang.value).label);
const editorLineCount = computed(() => (editorContent.value ? editorContent.value.replace(/\r\n?/g, "\n").split("\n").length : 0));
const editorByteCount = ref(0);
const textEncoder = new TextEncoder();
watch(editorContent, (value, _old, onCleanup) => {
  const timer = window.setTimeout(() => {
    editorByteCount.value = textEncoder.encode(value).byteLength;
  }, 160);
  onCleanup(() => window.clearTimeout(timer));
});

// 删除确认
const deleteTarget = ref<RemoteFileItem | null>(null);
const deleting = ref(false);

// 目录请求与当前编辑会话分别跟踪。
let dirReqSeq = 0;
let nodeViewRevision = 0;

const editorDirty = computed(
  () => editorOpen.value && !editorLoading.value &&
    (editorContent.value !== editorOrigContent.value || editorPath.value.trim() !== editorOrigPath.value)
);

const breadcrumbs = computed(() => {
  const clean = currentPath.value.replace(/^\/+|\/+$/g, "");
  if (!clean) return [];
  const parts = clean.split("/").filter(Boolean);
  return parts.map((seg, idx) => ({
    label: seg,
    path: parts.slice(0, idx + 1).join("/")
  }));
});

const dirStats = computed(() => {
  let dirs = 0;
  let files = 0;
  let totalBytes = 0;
  for (const it of items.value) {
    if (it.is_dir) dirs += 1;
    else {
      files += 1;
      totalBytes += Number(it.size) || 0;
    }
  }
  return { dirs, files, totalBytes };
});

function toggleSort(field: "name" | "size" | "modified_at"): void {
  if (sortField.value === field) {
    sortOrder.value = sortOrder.value === "asc" ? "desc" : "asc";
  } else {
    sortField.value = field;
    sortOrder.value = field === "name" ? "asc" : "desc";
  }
}

const filteredItems = computed(() => {
  const kw = filterKeyword.value.trim().toLowerCase();
  const base = kw ? items.value.filter((i) => i.name.toLowerCase().includes(kw)) : items.value;
  const dir = sortOrder.value === "asc" ? 1 : -1;
  return [...base].sort((a, b) => {
    if (a.is_dir !== b.is_dir) return a.is_dir ? -1 : 1;
    if (sortField.value === "size") {
      return ((a.size || 0) - (b.size || 0)) * dir || a.name.localeCompare(b.name, "zh-CN");
    }
    if (sortField.value === "modified_at") {
      return (a.modified_at || "").localeCompare(b.modified_at || "") * dir || a.name.localeCompare(b.name, "zh-CN");
    }
    return a.name.localeCompare(b.name, "zh-CN") * dir;
  });
});

function isBinaryOrTooLarge(item: RemoteFileItem): string | null {
  if (item.is_dir) return null;
  if (item.is_symlink) {
    return `「${item.name}」是符号链接，受工作区沙箱限制暂不支持在线阅读、编辑或下载，请在交互终端中查看指向路径。`;
  }
  if (BINARY_EXT_PATTERN.test(item.name)) {
    return `「${item.name}」为模型权重、压缩包或音视频二进制文件，不支持在线文本编辑，建议通过交互终端处理。`;
  }
  if (item.size > MAX_EDITABLE_BYTES) {
    return `「${item.name}」体积达 ${formatBytes(item.size)}（超过 2 MiB 在线编辑上限），请改用终端脚本按行排查。`;
  }
  return null;
}

function buildSymlinkInspectCommand(path: string): string {
  const escaped = path.replace(/'/g, "'\\''");
  return `ls -ld -- '${escaped}'`;
}

async function loadDir(targetPath: string): Promise<void> {
  const mySeq = ++dirReqSeq;
  if (!props.nodeId || !props.canAccess) {
    items.value = [];
    dirTotalEntries.value = null;
    dirTruncated.value = false;
    dirSkippedInvalid.value = 0;
    currentPath.value = "";
    loading.value = false;
    errorText.value = "";
    return;
  }
  loading.value = true;
  errorText.value = "";
  dirTotalEntries.value = null;
  dirTruncated.value = false;
  dirSkippedInvalid.value = 0;
  try {
    const qs = targetPath ? `?path=${encodeURIComponent(targetPath)}` : "";
    const res = await apiFetch<RemoteFilesListRes>(
      `/api/workbench/${encodeURIComponent(props.nodeId)}/files${qs}`
    );
    if (mySeq !== dirReqSeq) return;
    const resolvedPath = (res.path || targetPath).replace(/^\/+|\/+$/g, "");
    currentPath.value = resolvedPath;
    items.value = res.items || [];
    dirTotalEntries.value = typeof res.total_entries === "number" ? res.total_entries : items.value.length;
    dirTruncated.value = Boolean(res.truncated);
    dirSkippedInvalid.value = typeof res.skipped_invalid === "number" && res.skipped_invalid > 0 ? res.skipped_invalid : 0;
    if (resolvedPath) {
      recentDirs.value = [resolvedPath, ...recentDirs.value.filter((d) => d !== resolvedPath)].slice(0, 3);
    }
  } catch (err) {
    if (mySeq !== dirReqSeq) return;
    errorText.value = err instanceof Error ? err.message : "加载远端目录失败";
  } finally {
    if (mySeq === dirReqSeq) loading.value = false;
  }
}

watch(
  () => [props.nodeId, props.canAccess] as const,
  ([node,online], previous) => {
    const previousNode = previous?.[0];
    if (node === previousNode) {
      if (online) void loadDir(currentPath.value);
      else { dirReqSeq++; loading.value = false; }
      return;
    }
    conflict.value = null;
    editorVersion.value = null;
    nodeViewRevision++;
    editorSession.value += 1;
    editorOpen.value = false;
    discardConfirmOpen.value = false;
    deleteTarget.value = null;
    deleting.value = false;
    mkdirOpen.value = false;
    mkdirName.value = "";
    mkdirSaving.value = false;
    currentPath.value = "";
    items.value = [];
    filterKeyword.value = "";
    recentDirs.value = [];
    pathJumpOpen.value = false;
    void loadDir("");
  },
  { immediate: true }
);

function openPathJump(): void {
  pathJumpInput.value = currentPath.value;
  pathJumpOpen.value = !pathJumpOpen.value;
}

function submitPathJump(): void {
  const clean = pathJumpInput.value.trim().replace(/^\/+|\/+$/g, "");
  pathJumpOpen.value = false;
  void loadDir(clean);
}

function applyNewFilePreset(fileName: string): void {
  if (conflictLoading.value) return;
  editorPath.value = joinRelPath(currentPath.value, fileName);
}

function goParentDir(): void {
  const clean = currentPath.value.replace(/^\/+|\/+$/g, "");
  if (!clean) return;
  const parts = clean.split("/").filter(Boolean);
  parts.pop();
  void loadDir(parts.join("/"));
}

function joinRelPath(base: string, child: string): string {
  const cleanChild = child.replace(/^\/+|\/+$/g, "");
  const cleanBase = base.replace(/^\/+|\/+$/g, "");
  return cleanBase ? `${cleanBase}/${cleanChild}` : cleanChild;
}

// 与 sanitizeRemoteRelPath 对齐。上级目录必须显式拒绝，不可先折叠掉再提交。
function editorFilePath(raw: string): string {
  const path = raw.replace(/\\/g, "/").trim();
  const parts = path.split("/").filter(part => part && part !== ".");
  if (!parts.length || /[\0\r\n]/.test(path) || parts.includes("..") || parts[0].startsWith("..")) {
    throw new Error("请输入有效的工作区文件路径，不可使用上级目录或控制字符");
  }
  return parts.join("/");
}

async function readTextFile(nodeId: string, path: string): Promise<RemoteFileContentRes> {
  path = editorFilePath(path);
  const res = await apiFetch<RemoteFileContentRes>(
    `/api/workbench/${encodeURIComponent(nodeId)}/files/content?path=${encodeURIComponent(path)}`
  );
  if (res.node_id !== nodeId || res.path !== path || typeof res.content !== "string") {
    throw new Error("文件信息不完整或与所选文件不符，请刷新目录后重试");
  }
  // 文件可能在列目录之后变化，以本次读取返回的 UTF-8 字节数为准。
  if (new Blob([res.content]).size !== res.size) {
    throw new Error("文件内容与返回的字节数不符，请重新读取");
  }
  if (res.size > MAX_EDITABLE_BYTES) {
    throw new Error("文件已超过 2 MiB 在线读取上限，请刷新目录后重试");
  }
  return res;
}

async function openItem(item: RemoteFileItem): Promise<void> {
  if (item.is_dir) {
    await loadDir(item.path);
    return;
  }
  const blockedReason = isBinaryOrTooLarge(item);
  if (blockedReason) {
    ui.notify("info", "已拦截非文本或超大文件在线读取", blockedReason);
    return;
  }
  const session = ++editorSession.value;
  editorIsNew.value = false;
  editorMode.value = "preview";
  editorPath.value = item.path;
  editorOrigPath.value = item.path.trim();
  editorContent.value = "";
  editorOrigContent.value = "";
  editorOpen.value = true;
  editorLoading.value = true;
  try {
    const { content: text, path, etag, modified_at } = await readTextFile(props.nodeId, item.path);
    if (session !== editorSession.value) return;
    editorVersion.value = { path, etag, modified_at };
    editorContent.value = text;
    editorOrigContent.value = text;
  } catch (err) {
    if (session !== editorSession.value) return;
    ui.notify("error", "读取文件内容失败", err instanceof Error ? err.message : undefined);
    editorOpen.value = false;
  } finally {
    if (session === editorSession.value) editorLoading.value = false;
  }
}

function downloadKey(nodeId: string, path: string): string {
  return JSON.stringify([nodeId, path]);
}

async function downloadTextFile(item: RemoteFileItem): Promise<void> {
  const nodeId = props.nodeId;
  if (!nodeId || !props.canAccess || item.is_dir) return;
  const blockedReason = isBinaryOrTooLarge(item);
  if (blockedReason) {
    ui.notify("info", "暂不支持直接下载大型二进制文件", blockedReason);
    return;
  }
  const key = downloadKey(nodeId, item.path);
  if (downloadingFiles.value.has(key)) return;
  downloadingFiles.value.add(key);
  const source = `${props.nodeLabel || nodeId} · ${item.path}`;
  try {
    const { content: text } = await readTextFile(nodeId, item.path);
    const blob = new Blob([text], { type: "text/plain;charset=utf-8" });
    triggerBlobDownload(blob, item.name, 1000);
    ui.notify("success", `已下载文本文件「${item.name}」`, source);
  } catch (err) {
    ui.notify("error", `下载文本文件「${item.name}」失败`, err instanceof Error ? `${source} · ${err.message}` : source);
  } finally {
    downloadingFiles.value.delete(key);
  }
}

function openCreateFile(): void {
  editorSession.value += 1;
  editorVersion.value = null;
  editorIsNew.value = true;
  editorMode.value = "edit";
  editorPath.value = joinRelPath(currentPath.value, "notes.txt");
  editorOrigPath.value = editorPath.value;
  editorContent.value = "";
  editorOrigContent.value = "";
  editorLoading.value = false;
  editorOpen.value = true;
}

function requestCloseEditor(): void {
  if (editorSaving.value) return;
  if (editorDirty.value) {
    discardConfirmOpen.value = true;
    return;
  }
  editorOpen.value = false;
}

function handleEditorOpenChange(nextOpen: boolean): void {
  if (!nextOpen) {
    requestCloseEditor();
  } else {
    editorOpen.value = true;
  }
}

function handleEditorGlobalKeydown(ev: KeyboardEvent): void {
  if (!editorOpen.value || discardConfirmOpen.value || conflict.value) return;
  if ((ev.ctrlKey || ev.metaKey) && !ev.altKey && ev.key.toLowerCase() === "s") {
    ev.preventDefault();
    if (editorIsNew.value || editorMode.value === "edit" || editorDirty.value) {
      void saveFileContent();
    }
  }
}

watch(editorOpen, (isOpen) => {
  if (typeof window === "undefined") return;
  if (isOpen) {
    window.addEventListener("keydown", handleEditorGlobalKeydown);
    void nextTick(() => {
      if (editorIsNew.value) editorPathInputRef.value?.focus();
      else if (editorMode.value === "edit") editorTextareaRef.value?.focus();
    });
  } else {
    window.removeEventListener("keydown", handleEditorGlobalKeydown);
  }
});

watch(editorMode, (mode) => {
  if (editorOpen.value && mode === "edit") {
    void nextTick(() => editorTextareaRef.value?.focus());
  }
});

watch(mkdirOpen, (isOpen) => {
  if (isOpen) {
    void nextTick(() => mkdirInputRef.value?.focus());
  }
});

onBeforeUnmount(() => {
  editorSession.value += 1;
  if (typeof window !== "undefined") {
    window.removeEventListener("keydown", handleEditorGlobalKeydown);
  }
});

function handlePathJumpEnter(ev: KeyboardEvent): void {
  if (ev.isComposing || ev.keyCode === 229) return;
  ev.preventDefault();
  submitPathJump();
}

function handleMkdirEnter(ev: KeyboardEvent): void {
  if (ev.isComposing || ev.keyCode === 229) return;
  ev.preventDefault();
  void createDirectory();
}

function confirmDiscardChanges(): void {
  discardConfirmOpen.value = false;
  editorOrigContent.value = editorContent.value;
  editorOpen.value = false;
}

async function saveFileContent(confirmed?: FileVersion): Promise<void> {
  if (!editorOpen.value || editorSaving.value || editorLoading.value) return;
  if (!props.canAccess) {
    ui.notify("info", "节点已离线，已保留草稿，请恢复连接后再保存");
    return;
  }
  let target: string;
  try {
    target = editorFilePath(editorPath.value);
  } catch (err) {
    ui.notify("error", "文件路径无效", err instanceof Error ? err.message : undefined);
    return;
  }
  editorPath.value = target;
  const session = editorSession.value;
  const nodeId = props.nodeId;
  const content = editorContent.value;
  if (new Blob([content]).size > MAX_EDITABLE_BYTES) {
    ui.notify("error", "内容超过 2 MiB 在线编辑上限，请缩减后再保存");
    return;
  }
  if (confirmed && confirmed.path !== target) return;
  const base = confirmed ?? (editorVersion.value?.path === target ? editorVersion.value : null);
  if (base && !base.etag && !base.modified_at) {
    ui.notify("error", "缺少文件版本信息，请重新打开文件核对");
    return;
  }
  savingSession.value = session;
  try {
    const res = await apiFetch<FileVersion & { ok: boolean; message?: string }>(
      `/api/workbench/${encodeURIComponent(nodeId)}/files/content`,
      {
        method: "PUT",
        body: {
          path: target, content,
          expected_etag: base ? base.etag : "new",
          expected_modified_at: base?.modified_at
        }
      }
    );
    if (session !== editorSession.value || nodeId !== props.nodeId) return;
    if (!res.ok || res.path !== target) throw new Error("保存回执与目标文件不符，请核对远端内容");
    editorVersion.value = { path: res.path, etag: res.etag, modified_at: res.modified_at };
    editorOrigPath.value = res.path;
    editorOrigContent.value = content;
    const changedSinceSave = editorDirty.value;
    ui.notify("success", res.message || `已保存远端文件「${target}」`, changedSinceSave ? "后续更改尚未保存" : undefined);
    if (!changedSinceSave) editorOpen.value = false;
    void loadDir(currentPath.value);
  } catch (err) {
    if (session === editorSession.value && nodeId === props.nodeId) {
      if (err instanceof Error && err.name === "AbortError") return;
      if (err instanceof Error && "status" in err && err.status === 409) {
        if (target !== editorPath.value.trim()) {
          ui.notify("info", "先前路径发生版本冲突，当前路径和草稿已保留，请重新保存");
          return;
        }
        // 首次保存仍允许继续改名。发生冲突后才锁定正在回读的路径。
        readingConflict.value = session;
        try {
          const latest = await readTextFile(nodeId, target);
          if (session !== editorSession.value || nodeId !== props.nodeId) return;
          if (!latest.etag && !latest.modified_at) throw new Error("远端文件缺少可确认的版本");
          conflict.value = latest;
        } catch (readError) {
          if (session !== editorSession.value || nodeId !== props.nodeId) return;
          if (readError instanceof Error && readError.name === "AbortError") return;
          if (readError instanceof Error && "status" in readError &&
              (readError.status === 404 || /文件不存在|FILE_NOT_FOUND|FileNotFoundError|No such file or directory/i.test(readError.message))) {
            editorVersion.value = null;
            editorIsNew.value = true;
            editorMode.value = "edit";
            ui.notify("info", "远端文件已不存在，草稿已保留", "可更改路径或重新保存，仅在目标不存在时创建。");
          } else {
            const readReason = readError instanceof Error && readError.message.trim()
              ? readError.message.trim()
              : "远端可能已被替换为目录、符号链接、二进制文件或超过 2 MiB 上限";
            ui.notify(
              "error",
              "版本冲突，无法读取远端新版内容",
              `${readReason}（草稿已保留，可更换路径保存或前往交互终端核对）`
            );
          }
        } finally {
          if (readingConflict.value === session) readingConflict.value = undefined;
        }
        return;
      }
      ui.notify("error", "保存远端文件失败", err instanceof Error ? err.message : undefined);
    }
  } finally {
    if (savingSession.value === session) savingSession.value = undefined;
  }
}

function readLatest() {
  const latest = conflict.value;
  if (!latest) return;
  editorPath.value = editorOrigPath.value = latest.path;
  editorContent.value = editorOrigContent.value = latest.content;
  editorIsNew.value = false;
  editorVersion.value = { path: latest.path, etag: latest.etag, modified_at: latest.modified_at };
  conflict.value = null;
}

async function confirmOverwrite() {
  const version = conflict.value;
  if (!version) return;
  if (!props.canAccess) {
    ui.notify("info", "节点已离线，请恢复连接后再确认覆盖");
    return;
  }
  conflict.value = null;
  await saveFileContent(version);
}

async function createDirectory(): Promise<void> {
  const name = mkdirName.value.trim();
  if (!name || mkdirSaving.value) return;
  const view = nodeViewRevision;
  mkdirSaving.value = true;
  try {
    const fullPath = joinRelPath(currentPath.value, name);
    const res = await apiFetch<{ ok: boolean; message?: string }>(
      `/api/workbench/${encodeURIComponent(props.nodeId)}/files/mkdir`,
      {
        method: "POST",
        body: { path: fullPath }
      }
    );
    if (view !== nodeViewRevision) return;
    ui.notify("success", res.message || `目录「${name}」已创建`);
    mkdirOpen.value = false;
    mkdirName.value = "";
    await loadDir(currentPath.value);
  } catch (err) {
    if (view === nodeViewRevision) ui.notify("error", "新建目录失败", err instanceof Error ? err.message : undefined);
  } finally {
    if (view === nodeViewRevision) mkdirSaving.value = false;
  }
}

async function confirmDelete(): Promise<void> {
  const target = deleteTarget.value;
  if (!target || deleting.value) return;
  const view = nodeViewRevision;
  deleting.value = true;
  try {
    const res = await apiFetch<{ ok: boolean; message?: string }>(
      `/api/workbench/${encodeURIComponent(props.nodeId)}/files?path=${encodeURIComponent(target.path)}`,
      { method: "DELETE" }
    );
    if (view !== nodeViewRevision) return;
    ui.notify("success", res.message || `已删除「${target.name}」`);
    deleteTarget.value = null;
    await loadDir(currentPath.value);
  } catch (err) {
    if (view === nodeViewRevision) ui.notify("error", "删除失败", err instanceof Error ? err.message : undefined);
  } finally {
    if (view === nodeViewRevision) deleting.value = false;
  }
}
</script>

<template>
  <section class="file-workspace nexus-card min-w-0 space-y-3.5 p-3.5 text-xs sm:p-5">
    <header class="file-heading">
      <span class="file-mark"><Folder aria-hidden="true" /></span>
      <h3>节点文件</h3>
      <span class="file-target">{{ nodeLabel || "未选节点" }}</span>
    </header>
    <!-- 工具栏：面包屑路径 + 新建文件/目录/刷新 -->
    <div class="file-tools flex flex-wrap items-center justify-between gap-3">
      <div class="path-tools flex min-w-0 flex-wrap items-center gap-2">
        <button
          type="button"
          :disabled="!currentPath || loading"
          title="返回上级目录"
          class="nexus-btn-secondary px-2 py-1 text-[11px]"
          @click="goParentDir"
        >
          <ArrowUp class="h-3.5 w-3.5" />
          上级
        </button>
        <div class="file-path flex min-w-0 flex-wrap items-center gap-1 rounded-xl border border-nexus-border bg-nexus-elevated/60 px-3 font-mono text-xs">
          <button
            type="button"
            class="text-sky-600 hover:underline dark:text-sky-400"
            @click="void loadDir('')"
          >
            工作根目录
          </button>
          <template v-for="crumb in breadcrumbs" :key="crumb.path">
            <span class="text-nexus-muted">/</span>
            <button
              type="button"
              class="text-nexus-text hover:text-sky-500"
              @click="void loadDir(crumb.path)"
            >
              {{ crumb.label }}
            </button>
          </template>
        </div>
        <button
          type="button"
          :disabled="!canAccess"
          title="手动输入工作区相对路径快速直达"
          class="nexus-btn-secondary px-2 py-1 text-[11px]"
          @click="openPathJump"
        >
          <CornerDownRight class="h-3 w-3 text-sky-500" />
          直达
        </button>
      </div>

      <div class="file-actions flex min-w-0 flex-wrap items-center gap-2">
        <div class="relative min-w-0 flex-1">
          <Search class="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-nexus-muted" />
          <input
            v-model="filterKeyword"
            type="text"
            aria-label="过滤文件名"
            placeholder="过滤文件名..."
            class="nexus-input py-1 pl-7 pr-2 text-[11px]"
          />
        </div>
        <button
          type="button"
          :disabled="!canAccess"
          class="nexus-btn-secondary py-1 text-[11px]"
          @click="mkdirName = ''; mkdirOpen = true"
        >
          <FolderPlus class="h-3.5 w-3.5 text-amber-500" />
          建目录
        </button>
        <button
          type="button"
          :disabled="!canAccess"
          class="nexus-btn-primary py-1 text-xs"
          @click="openCreateFile"
        >
          <FilePlus2 class="h-3.5 w-3.5" />
          新建文件
        </button>
        <button
          type="button"
          :disabled="!canAccess || loading"
          class="nexus-btn-secondary px-2 py-1 text-[11px]"
          title="刷新当前目录"
          aria-label="刷新当前目录"
          @click="void loadDir(currentPath)"
        >
          <RefreshCw class="h-3.5 w-3.5" :class="loading ? 'animate-spin text-sky-500' : ''" />
        </button>
      </div>
    </div>

    <!-- 手输相对路径跳转条（按需展开） -->
    <div
      v-if="pathJumpOpen && canAccess"
      class="path-jump flex flex-wrap items-center gap-2 rounded-xl border border-sky-500/30 bg-nexus-elevated/70 px-3 py-2"
    >
      <span class="text-[11px] text-nexus-muted">相对工作区路径：</span>
      <input
        v-model="pathJumpInput"
        aria-label="相对工作区路径"
        type="text"
        placeholder="例如 scripts 或 models（留空回到根目录）"
        class="nexus-input min-w-[180px] flex-1 bg-nexus-bg py-1 font-mono text-[11px]"
        @keydown.enter="handlePathJumpEnter"
      />
      <button type="button" class="nexus-btn-primary px-2.5 py-1 text-[11px]" @click="submitPathJump">跳转</button>
      <button type="button" class="nexus-btn-secondary px-2 py-1 text-[11px]" @click="pathJumpOpen = false">取消</button>
    </div>

    <!-- 快捷锚点条：最近访问子目录 + 安全联动终端排查 /tmp 推理日志 + 目录统计 -->
    <div
      v-if="canAccess"
      class="file-shortcuts flex min-w-0 flex-wrap items-center justify-between gap-2 border-t border-nexus-border pt-3 text-xs"
    >
      <div class="flex flex-wrap items-center gap-1.5">
        <span class="text-nexus-muted">常用位置</span>
        <button
          type="button"
          class="inline-flex min-h-[32px] items-center rounded-md border border-nexus-border bg-nexus-surface px-2.5 py-1 font-mono text-[11px] text-nexus-text hover:border-sky-500/40 sm:min-h-[26px] sm:px-2 sm:py-0.5 sm:text-[10px]"
          @click="void loadDir('')"
        >
          工作区根
        </button>
        <button
          v-for="dir in recentDirs"
          :key="dir"
          type="button"
          class="inline-flex min-h-[32px] items-center rounded-md border border-sky-500/30 bg-sky-500/10 px-2.5 py-1 font-mono text-[11px] text-sky-700 hover:bg-sky-500/20 dark:text-sky-300 sm:min-h-[26px] sm:px-2 sm:py-0.5 sm:text-[10px]"
          @click="void loadDir(dir)"
        >
          /{{ dir }}
        </button>
        <button
          type="button"
          title="文件管理器受工作区沙箱保护；点击前往交互终端安全查看 /tmp 推理日志与系统目录"
          class="inline-flex min-h-[32px] items-center gap-1 rounded-md border border-indigo-500/35 bg-indigo-500/10 px-2.5 py-1 text-[11px] font-medium text-indigo-700 hover:bg-indigo-500/20 dark:text-indigo-300 sm:min-h-[26px] sm:px-2 sm:py-0.5 sm:text-[10px]"
          @click="emit('inspect-in-terminal', 'ls -lht /tmp/nexus* /var/log/ 2>/dev/null | head -n 30')"
        >
          <Terminal class="h-3 w-3" />
          终端查 /tmp 日志
        </button>
      </div>
      <span class="font-mono text-[10px] text-nexus-muted tabular-nums">
        {{ dirStats.dirs }} 文件夹 · {{ dirStats.files }} 文件 · 共 {{ formatBytes(dirStats.totalBytes) }}<template v-if="dirTruncated && dirTotalEntries !== null">（仅展示前 {{ items.length }} / 共 {{ dirTotalEntries }} 项）</template>
      </span>
    </div>

    <div
      v-if="canAccess && (dirTruncated || dirSkippedInvalid > 0)"
      class="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-amber-500/35 bg-amber-500/10 px-3 py-2 text-[11px] text-amber-800 dark:text-amber-200"
    >
      <span>
        <template v-if="dirTruncated">
          当前目录条目较多（共 {{ dirTotalEntries ?? items.length }} 项），为保障流畅浏览已截断展示前 {{ items.length }} 项。
        </template>
        <template v-if="dirSkippedInvalid > 0">
          已跳过 {{ dirSkippedInvalid }} 条非 UTF-8 异常编码文件名。
        </template>
        如需浏览完整目录，建议改用交互终端排查。
      </span>
    </div>

    <div v-if="!canAccess" class="rounded-xl border border-amber-500/35 bg-amber-500/10 p-3 text-amber-800 dark:text-amber-200">
      {{
        isSshTarget
          ? `自有主机「${nodeLabel || "未选定"}」当前已停用或离线，请先在「显卡池」恢复启用后再浏览与管理远端文件。`
          : `当前节点「${nodeLabel || "未选定"}」已停机，请切换到运行中的在线算力节点以浏览与管理远端文件。`
      }}
    </div>

    <div v-else-if="errorText" role="alert" class="rounded-xl border border-rose-500/35 bg-rose-500/10 p-3 text-rose-700 dark:text-rose-300">
      {{ errorText }}
    </div>

    <!-- 目录加载骨架屏（统一全站 nexus-skeleton 光扫，对齐真实行高防跳动） -->
    <div v-else-if="loading && items.length === 0" class="space-y-2 rounded-xl border border-nexus-border p-3">
      <div v-for="i in 5" :key="i" class="flex items-center justify-between gap-3 py-1.5">
        <div class="nexus-skeleton h-5 w-48 rounded-md" />
        <div class="flex items-center gap-2">
          <div class="nexus-skeleton h-4 w-16 rounded-md" />
          <div class="nexus-skeleton h-7 w-20 rounded-lg" />
        </div>
      </div>
    </div>

    <EmptyState
      v-else-if="!loading && filteredItems.length === 0"
      :title="items.length ? '未找到匹配文件' : '当前目录为空'"
      :description="items.length ? '请调整文件名筛选条件。' : '可点击「建目录」或「新建文件」在远端节点工作区创建配置与脚本文件。'"
      :illustration="items.length ? 'search' : 'nodes'"
      compact
    />

    <div v-else class="file-list overflow-x-auto rounded-xl border border-nexus-border">
      <table aria-label="远程文件列表" class="w-full text-left text-xs">
        <thead class="border-b border-nexus-border bg-nexus-elevated text-nexus-muted">
          <tr>
            <th :aria-sort="sortField === 'name' ? (sortOrder === 'asc' ? 'ascending' : 'descending') : 'none'" class="px-3 py-2 font-medium">
              <button type="button" class="inline-flex items-center gap-1 hover:text-nexus-text" @click="toggleSort('name')">
                名称
                <ArrowUp v-if="sortField === 'name' && sortOrder === 'asc'" class="h-3 w-3 text-sky-500" />
                <ArrowDown v-else-if="sortField === 'name' && sortOrder === 'desc'" class="h-3 w-3 text-sky-500" />
                <ArrowUpDown v-else class="h-3 w-3 opacity-50" />
              </button>
            </th>
            <th :aria-sort="sortField === 'size' ? (sortOrder === 'asc' ? 'ascending' : 'descending') : 'none'" class="px-3 py-2 text-right font-medium">
              <button type="button" class="inline-flex items-center gap-1 hover:text-nexus-text" @click="toggleSort('size')">
                大小
                <ArrowUp v-if="sortField === 'size' && sortOrder === 'asc'" class="h-3 w-3 text-sky-500" />
                <ArrowDown v-else-if="sortField === 'size' && sortOrder === 'desc'" class="h-3 w-3 text-sky-500" />
                <ArrowUpDown v-else class="h-3 w-3 opacity-50" />
              </button>
            </th>
            <th :aria-sort="sortField === 'modified_at' ? (sortOrder === 'asc' ? 'ascending' : 'descending') : 'none'" class="hidden px-3 py-2 font-medium sm:table-cell">
              <button type="button" class="inline-flex items-center gap-1 hover:text-nexus-text" @click="toggleSort('modified_at')">
                修改时间
                <ArrowUp v-if="sortField === 'modified_at' && sortOrder === 'asc'" class="h-3 w-3 text-sky-500" />
                <ArrowDown v-else-if="sortField === 'modified_at' && sortOrder === 'desc'" class="h-3 w-3 text-sky-500" />
                <ArrowUpDown v-else class="h-3 w-3 opacity-50" />
              </button>
            </th>
            <th class="px-3 py-2 text-right font-medium">操作</th>
          </tr>
        </thead>
        <tbody class="divide-y divide-nexus-border/70">
          <tr v-for="item in filteredItems" :key="item.path" class="hover:bg-nexus-elevated/45">
            <td class="px-3 py-2">
              <button
                type="button"
                :title="item.path"
                class="inline-flex min-h-[34px] max-w-[160px] items-center gap-2 font-mono text-nexus-text hover:text-sky-600 dark:hover:text-sky-400 sm:min-h-0 sm:max-w-[300px]"
                @click="void openItem(item)"
              >
                <Folder v-if="item.is_dir" class="h-4 w-4 shrink-0 text-amber-500" />
                <FileCode2 v-else class="h-4 w-4 shrink-0 text-sky-500" />
                <span class="file-name">{{ item.name }}</span>
                <span
                  v-if="item.is_symlink"
                  class="shrink-0 rounded border border-amber-500/40 bg-amber-500/10 px-1.5 py-0.5 font-sans text-[10px] font-medium text-amber-700 dark:text-amber-300"
                >
                  软链
                </span>
              </button>
            </td>
            <td class="whitespace-nowrap px-2.5 py-2 text-right font-mono text-[11px] text-nexus-muted tabular-nums sm:px-3">
              {{ item.is_dir || item.is_symlink ? "--" : formatBytes(item.size) }}
            </td>
            <td class="hidden whitespace-nowrap px-3 py-2 font-mono text-[11px] text-nexus-muted sm:table-cell">
              {{ item.modified_at ? formatShortTime(item.modified_at) : "--" }}
            </td>
            <td class="whitespace-nowrap px-2.5 py-2 text-right sm:px-3">
              <div class="inline-flex items-center gap-1.5 sm:gap-1">
                <CopyButton :text="item.path" label="路径" toast-target="远端路径" variant="ghost" size="xs" class="hidden sm:inline-flex" />
                <button
                  v-if="item.is_symlink"
                  type="button"
                  title="符号链接不穿透沙箱读取，点击前往交互终端查看链接目标"
                  class="inline-flex min-h-[36px] items-center rounded-lg border border-amber-500/35 bg-amber-500/10 px-2.5 py-1 text-[11px] text-amber-800 hover:bg-amber-500/20 dark:text-amber-200 sm:min-h-[28px] sm:px-2 sm:py-0.5"
                  @click="emit('inspect-in-terminal', buildSymlinkInspectCommand(item.path))"
                >
                  终端查看
                </button>
                <button
                  v-else
                  type="button"
                  class="inline-flex min-h-[36px] items-center rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 text-[11px] text-nexus-text hover:border-sky-500/40 sm:min-h-[28px] sm:px-2 sm:py-0.5"
                  @click="void openItem(item)"
                >
                  {{ item.is_dir ? "进入" : "查看" }}<span class="hidden sm:inline">{{ item.is_dir ? "" : "/编辑" }}</span>
                </button>
                <button
                  v-if="!item.is_dir && !item.is_symlink && !isBinaryOrTooLarge(item)"
                  type="button"
                  :disabled="downloadingFiles.has(downloadKey(nodeId, item.path))"
                  :aria-busy="downloadingFiles.has(downloadKey(nodeId, item.path))"
                  title="下载该文本文件到本地"
                  aria-label="下载该文本文件到本地"
                  class="inline-flex min-h-[36px] min-w-[36px] items-center justify-center rounded-lg border border-nexus-border bg-nexus-surface p-2 text-nexus-muted hover:border-sky-500/40 hover:text-sky-600 disabled:opacity-45 dark:hover:text-sky-400 sm:min-h-[28px] sm:min-w-[28px] sm:p-1"
                  @click="void downloadTextFile(item)"
                >
                  <RefreshCw v-if="downloadingFiles.has(downloadKey(nodeId, item.path))" class="h-3.5 w-3.5 motion-safe:animate-spin" />
                  <Download v-else class="h-3.5 w-3.5" />
                </button>
                <button
                  type="button"
                  title="删除"
                  aria-label="删除"
                  class="ml-0.5 inline-flex min-h-[36px] min-w-[36px] items-center justify-center rounded-lg border border-rose-500/30 bg-rose-500/10 p-2 text-rose-600 hover:bg-rose-500/20 dark:text-rose-400 sm:ml-0 sm:min-h-[28px] sm:min-w-[28px] sm:p-1"
                  @click="deleteTarget = item"
                >
                  <Trash2 class="h-3.5 w-3.5" />
                </button>
              </div>
            </td>
          </tr>
        </tbody>
      </table>
    </div>

    <!-- 新建目录弹窗 -->
    <ModalDialog
      v-model:open="mkdirOpen"
      title="新建远端目录"
      :subtitle="`当前所在目录：/${currentPath || ''}`"
      size="sm"
      :busy="mkdirSaving"
    >
      <template #icon><span class="file-mark"><FolderPlus aria-hidden="true" /></span></template>
      <label class="block space-y-1.5 text-xs">
        <span class="text-nexus-muted">目录名称</span>
        <input
          ref="mkdirInputRef"
          v-model="mkdirName"
          type="text"
          placeholder="例如：scripts 或 outputs"
          class="nexus-input font-mono"
          @keydown.enter="handleMkdirEnter"
        />
      </label>
      <template #footer>
        <button type="button" class="nexus-btn-secondary" :disabled="mkdirSaving" @click="mkdirOpen = false">取消</button>
        <button
          type="button"
          :disabled="!mkdirName.trim() || mkdirSaving"
          class="nexus-btn-primary"
          @click="void createDirectory()"
        >
          {{ mkdirSaving ? "创建中..." : "确认创建" }}
        </button>
      </template>
    </ModalDialog>

    <!-- 文件查看与编辑弹窗（支持八语言高亮阅读/编辑双视图、深路径截断防撑爆与 Ctrl+S 快捷保存） -->
    <ModalDialog
      :open="editorOpen"
      :title="editorIsNew ? '新建远端文本文件' : '远端文本文件阅读与编辑'"
      subtitle="按文件后缀显示语法高亮。按 Ctrl+S 将更改写入目标节点的工作区。"
      size="xl"
      :close-on-backdrop="!editorDirty"
      :close-on-esc="!editorDirty"
      :busy="editorSaving"
      @update:open="handleEditorOpenChange"
      @blocked-close="requestCloseEditor"
    >
      <template #icon><span class="file-mark"><FileCode2 aria-hidden="true" /></span></template>
      <div class="remote-editor space-y-3 text-xs">
        <div class="space-y-2">
          <!-- 已有文件：安全截断完整路径 + 行数体积统计 + 阅读/编辑双视图切换 -->
          <div
            v-if="!editorIsNew"
            class="file-identity flex flex-wrap items-center justify-between gap-2 rounded-xl border border-nexus-border bg-nexus-elevated/70 px-3 py-2"
          >
            <div class="flex min-w-0 flex-1 items-center gap-2">
              <FileCode2 class="h-3.5 w-3.5 shrink-0 text-sky-500" />
              <span class="truncate font-mono font-medium text-nexus-text" :title="editorPath">{{ editorPath }}</span>
              <CopyButton :text="editorPath" label="复制路径" toast-target="远端路径" size="xs" />
            </div>
            <div class="file-view-tools flex min-w-0 flex-wrap items-center gap-2">
              <span class="font-mono text-[10px] tabular-nums text-nexus-muted">
                {{ editorLangLabel }} · {{ editorLineCount }} 行 · {{ formatBytes(editorByteCount) }}
              </span>
              <div class="inline-flex rounded-lg border border-nexus-border bg-nexus-surface p-0.5 text-[11px]">
                <button
                  type="button"
                  class="inline-flex items-center gap-1 rounded-md px-2 py-0.5 font-medium transition"
                  :class="editorMode === 'preview' ? 'bg-sky-500/15 text-sky-600 dark:text-sky-300' : 'text-nexus-muted hover:text-nexus-text'"
                  :aria-pressed="editorMode === 'preview'"
                  @click="editorMode = 'preview'"
                >
                  <Eye class="h-3 w-3" />
                  高亮阅读
                </button>
                <button
                  type="button"
                  class="inline-flex items-center gap-1 rounded-md px-2 py-0.5 font-medium transition"
                  :class="editorMode === 'edit' ? 'bg-sky-500/15 text-sky-600 dark:text-sky-300' : 'text-nexus-muted hover:text-nexus-text'"
                  :aria-pressed="editorMode === 'edit'"
                  @click="editorMode = 'edit'"
                >
                  <Edit3 class="h-3 w-3" />
                  编辑修改
                </button>
              </div>
            </div>
          </div>

          <div class="flex flex-wrap items-center justify-between gap-2">
            <label v-if="editorIsNew" class="flex-1 space-y-1">
              <span class="text-nexus-muted">相对工作目录路径（支持直接保存空文件）</span>
              <input ref="editorPathInputRef" v-model="editorPath" :disabled="conflictLoading" type="text" class="nexus-input font-mono" placeholder="例如：check.py" />
            </label>
            <span
              v-if="editorDirty"
              class="rounded-full border border-amber-500/40 bg-amber-500/12 px-2.5 py-0.5 text-[11px] font-medium text-amber-700 dark:text-amber-300"
            >
              有未保存更改 · 按 Ctrl+S 保存
            </span>
          </div>
          <div v-if="editorIsNew" class="flex flex-wrap items-center gap-1.5 text-[11px]">
            <span class="text-nexus-muted">快速模板：</span>
            <button
              v-for="preset in NEW_FILE_PRESETS"
              :key="preset.name"
              :disabled="conflictLoading"
              type="button"
              class="rounded-md border border-nexus-border bg-nexus-elevated px-2 py-0.5 text-[10px] text-nexus-text hover:border-sky-500/40"
              @click="applyNewFilePreset(preset.name)"
            >
              {{ preset.label }}（{{ preset.name }}）
            </button>
          </div>
        </div>
        <div v-if="editorLoading" class="py-10 text-center text-nexus-muted">正在读取远端文件内容...</div>
        <!-- 零依赖八语言语法高亮阅读视图（亮色柔化外框 + 深色语法画布） -->
        <div
          v-else-if="!editorIsNew && editorMode === 'preview'"
          class="overflow-hidden rounded-xl border border-slate-300/80 bg-slate-950 shadow-sm dark:border-slate-800"
        >
          <div class="file-preview-tools flex flex-wrap items-center justify-between gap-2 border-b border-slate-800 bg-slate-900/90 px-3 py-1.5 text-[11px] text-slate-400">
            <span class="font-mono text-sky-300">{{ editorLangLabel }} · 只读高亮预览</span>
            <div class="flex items-center gap-1.5">
              <CopyButton :text="editorContent" label="复制全文" toast-target="文件内容" variant="dark" size="xs" />
              <button
                type="button"
                class="inline-flex items-center gap-1 rounded-md border border-slate-700 bg-slate-800/90 px-2 py-0.5 text-[10px] text-slate-200 hover:border-sky-500/50 hover:text-white"
                @click="editorMode = 'edit'"
              >
                <Edit3 class="h-3 w-3" />
                切到编辑
              </button>
            </div>
          </div>
          <div class="max-h-[380px] overflow-auto px-3 py-2.5">
            <HighlightedCodeBlock
              :code="editorContent || '# 文件当前为空'"
              :lang="editorExtLang"
              show-line-numbers
            />
          </div>
        </div>
        <textarea
          v-else
          ref="editorTextareaRef"
          v-model="editorContent"
          aria-label="远端文件内容"
          autocapitalize="off"
          spellcheck="false"
          rows="14"
          class="w-full rounded-xl border border-slate-300/80 bg-slate-950 p-3 font-mono text-xs leading-relaxed text-slate-100 shadow-sm outline-none focus:border-sky-500 dark:border-slate-800"
        />
      </div>
      <template #footer>
        <button type="button" class="nexus-btn-secondary" :disabled="editorSaving" @click="requestCloseEditor">关闭</button>
        <button
          v-if="editorIsNew || editorMode === 'edit' || editorDirty"
          type="button"
          :disabled="!canAccess || editorSaving || editorLoading || !editorPath.trim()"
          class="nexus-btn-primary"
          @click="void saveFileContent()"
        >
          <Save class="h-3.5 w-3.5" />
          {{ editorSaving ? "保存中..." : "保存文件（Ctrl+S）" }}
        </button>
      </template>
    </ModalDialog>

    <ModalDialog
      :open="Boolean(conflict)"
      title="远端已有同名文件或版本已变更"
      size="sm"
      @update:open="(v) => { if (!v) conflict = null; }"
    >
      <p class="break-all text-sm">文件「{{ conflict?.path }}」已有其他内容。覆盖会替换远端版本，重读新版会放弃本地草稿。</p>
      <p v-if="!canAccess" class="mt-2 text-xs text-amber-600 dark:text-amber-400" role="status">节点已离线，恢复连接后才能覆盖。</p>
      <template #footer>
        <div class="flex flex-wrap justify-end gap-2">
          <button type="button" class="nexus-btn-secondary" @click="conflict = null">取消并保留草稿</button>
          <button type="button" class="nexus-btn-secondary" @click="readLatest">重读新版</button>
          <button type="button" class="nexus-btn-danger" :disabled="!canAccess" @click="confirmOverwrite">确认覆盖当前版本</button>
        </div>
      </template>
    </ModalDialog>

    <ConfirmActionModal
      :open="discardConfirmOpen"
      title="放弃未保存的文件修改"
      description="当前编辑框内容尚未保存到远端节点，直接关闭将丢失本次修改，确定要放弃吗？"
      tone="warning"
      confirm-label="放弃修改并关闭"
      @update:open="(v) => { discardConfirmOpen = v; }"
      @confirm="confirmDiscardChanges"
    />

    <ConfirmActionModal
      :open="Boolean(deleteTarget)"
      title="确认删除远端路径"
      :description="`即将永久删除「${deleteTarget?.path || ''}」，此操作不可撤销。`"
      tone="danger"
      confirm-label="确认删除"
      :loading="deleting"
      @update:open="(v) => { if (!v) deleteTarget = null; }"
      @confirm="void confirmDelete()"
    />
  </section>
</template>

<style scoped>
.file-heading, .file-mark, .file-target { display: flex; align-items: center; gap: .5rem; min-width: 0; }
.file-heading { flex-wrap: wrap; }
.file-heading h3 { color: var(--nexus-text); font-size: calc(1rem * var(--nexus-font-scale)); font-weight: 650; }
.file-mark {
  display: grid;
  place-items: center;
  width: 2rem;
  height: 2rem;
  border-radius: .625rem;
  background: var(--nexus-accent-soft);
  color: var(--nexus-accent);
}
.file-mark svg { width: 1.125rem; height: 1.125rem; }
.file-target {
  margin-left: auto;
  color: var(--nexus-secondary);
  padding: .25rem .625rem;
  border: 1px solid var(--nexus-border);
  border-radius: var(--nexus-control-radius);
  overflow-wrap: anywhere;
}
.file-workspace .file-tools { padding: .75rem; background: var(--nexus-bg); border: 1px solid var(--nexus-border); border-radius: .875rem; }
.file-workspace .file-path { background: var(--nexus-surface); color: var(--nexus-secondary); }
.file-path button:first-child { color: var(--nexus-accent); font-weight: 650; }
.file-tools button, .file-actions input, .file-shortcuts button, .path-jump :is(input,button) { font-size: var(--work-small); }
.file-shortcuts button { min-height: 2rem; }
.file-tools :is(button, input) { min-height: 2.375rem; }
.file-name { text-align: left; overflow-wrap: anywhere; }
.file-workspace .file-list td:last-child button { font-size: var(--work-small); }
.file-list tbody td:first-child > button { text-align: left; font-weight: 550; }
.file-list td:last-child button[aria-busy="true"] { color: var(--nexus-accent); background: var(--nexus-accent-soft); }
.file-list thead { background: var(--nexus-bg); }
.remote-editor { overflow-wrap: anywhere; }
.remote-editor :is(button, input, textarea) { min-width: 0; }
.remote-editor button { min-height: 2.125rem; }
.file-identity > div:first-child { flex-basis: 12rem; }
.file-view-tools > div { flex-wrap: wrap; max-width: 100%; }
.file-view-tools button[aria-pressed="true"] { color: var(--nexus-accent); background: var(--nexus-accent-soft); }
.remote-editor textarea { color: #eef5ff; background: #0c192e; line-height: 1.75; tab-size: 4; caret-color: #72e1c4; }
.remote-editor textarea:focus-visible { box-shadow: 0 0 0 3px var(--nexus-glow-primary); }
.file-preview-tools > div { display: flex; min-width: 0; flex-wrap: wrap; }
.file-workspace { container-type: inline-size; }
.path-tools, .file-actions { flex: 1 1 100%; }
.file-path {
  flex: 1 1 12rem;
  min-height: var(--nexus-control-size);
  overflow-wrap: anywhere;
}
.file-path button, .file-shortcuts button {
  max-inline-size: 100%;
  text-align: start;
  overflow-wrap: anywhere;
}
.file-actions > button:last-child { min-width: var(--nexus-control-size); }
.file-shortcuts > div { min-width: 0; }
.file-list th { font-weight: 600; color: var(--nexus-secondary); }
.file-list th[aria-sort]:not([aria-sort="none"]) { color: var(--nexus-accent); }
.file-list th button { white-space: nowrap; }
.file-list tbody tr:is(:hover, :focus-within) { background: var(--nexus-accent-soft); }
.file-list tbody tr button { min-height: var(--nexus-control-size); }
.file-list tbody td:first-child > button { max-width: min(34cqw, 22rem); }
@container (max-width: 650px) {
  .file-list :is(th, td):nth-child(3) { display: none; }
  .file-actions > div { flex-basis: 100%; }
  .file-actions > button:not(:last-child) { flex-grow: 1; }
}
@container (max-width: 32rem) {
  .path-jump > input { flex-basis: 100%; }
  .file-actions button, .path-tools button { padding-inline: .5rem; }
  .file-target { flex: 1 0 100%; background-color: var(--nexus-bg); }
  .file-path { order: 1; flex-basis: 100%; }
  .path-tools > button:last-child { margin-inline-start: auto; }
  .file-list table, .file-list thead, .file-list tbody { display: block; }
  .file-list tr {
    display: grid;
    grid-template-columns: minmax(0, 1fr) auto;
    align-items: center;
    padding: 4px;
  }
  .file-list :is(th, td) { padding: 2px 8px; }
  .file-list th:last-child { display: none; }
  .file-list tbody td:first-child > button { max-width: 100%; }
  .file-list tbody tr { padding: .5rem .25rem; }
  .file-list tr > td:first-child { min-width: 0; }
  .file-list td:last-child { grid-column: 1 / -1; }
  .file-list td:last-child button:not(.hidden) { min-width: 44px; justify-content: center; }
}
@media (max-width: 639px), (pointer: coarse) {
  .file-workspace button, .file-workspace .file-list tbody td button, .remote-editor button { min-height: 44px; }
  .file-actions > button:last-child { min-width: 44px; }
  .remote-editor textarea { font-size: max(16px, calc(.875rem * var(--nexus-font-scale))); }
}
</style>
