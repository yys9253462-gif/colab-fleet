<script setup lang="ts">
import "./settingsOperations.css";
import { computed, onBeforeUnmount, ref, shallowRef } from "vue";
import { useRouter } from "vue-router";
import { useMutation, useQueryClient } from "@tanstack/vue-query";
import { AlertTriangle, ArchiveRestore, ArrowRight, CheckCircle2, Download, FileJson, ShieldCheck, ShieldOff, Trash2, Upload } from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import ConfirmActionModal from "@/shared/components/ConfirmActionModal.vue";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import { useAuthStore } from "@/shared/stores/authStore";
import { useUiStore } from "@/shared/stores/uiStore";
import { triggerBlobDownload } from "@/shared/utils/download";
import { formatDateTime, safeToastText } from "@/shared/utils/format";
import { clearSessionDrafts } from "@/shared/utils/sessionDrafts";
import MigrationCommandPanel from "./MigrationCommandPanel.vue";

type RedactedBackupSnapshot = components["schemas"]["RedactedBackupSnapshot"] & {
  workbench_snippets?: Array<{ id?: string; title?: string }>;
};
type BackupRestoreResult = components["schemas"]["BackupRestoreResult"] & {
  warnings?: string[];
  restored_snippets_count?: number;
};

const MAX_IMPORT_BYTES = 16 * 1024 * 1024;
const SENSITIVE_FIELD_RE = /"(?:refresh_token|access_token|password_hash|private_key|client_secret|ssh_credential|raw_api_key)"\s*:\s*"[^"\s*]{8,}"/i;

const INCLUDED_ITEMS = [
  "系统常规设置（站点名/模式/保活与对账周期）",
  "统一网关智能路由与熔断超时参数",
  "自定义模型配方（官方内置配方自动保护跳过）",
  "多区域抢卡策略预设与无密钥命令书签"
];

const EXCLUDED_ITEMS = [
  "谷歌账号刷新令牌与开放授权加密凭据",
  "管理员口令哈希、活跃会话与网关明文密钥",
  "代理节点池订阅地址、端口及节点密码",
  "外部告警通道回调密钥（恢复后按需重填）"
];

const router = useRouter();
const auth = useAuthStore();
const ui = useUiStore();
const queryClient = useQueryClient();

const exportedSnapshot = ref<RedactedBackupSnapshot | null>(null);
const importRawText = ref("");
const importFileName = ref("");
const isDraggingFile = ref(false);
const parsedSnapshot = shallowRef<RedactedBackupSnapshot | null>(null);
const parseError = ref("");
const sensitiveWarning = ref("");
type RestoreSelection = { snapshot: RedactedBackupSnapshot; filename: string };
const restoreSelection = shallowRef<RestoreSelection | null>(null);
const lastRestoreResult = ref<BackupRestoreResult | null>(null);
const fileInputRef = ref<HTMLInputElement | null>(null);
const readingFile = ref(false);
const validatingText = ref(false);
let activeReader: FileReader | null = null;
let validateTimer: number | null = null;

function cancelValidateTimer(): void {
  if (validateTimer !== null) {
    window.clearTimeout(validateTimer);
    validateTimer = null;
  }
  validatingText.value = false;
}

const exportMutation = useMutation({
  mutationFn: () => apiFetch<RedactedBackupSnapshot>("/api/system/backup"),
  onSuccess: (snap) => {
    exportedSnapshot.value = snap;
    const blob = new Blob([JSON.stringify(snap, null, 2)], {
      type: "application/json;charset=utf-8"
    });
    triggerBlobDownload(blob, `星穹二代脱敏配置备份_${new Date().toISOString().slice(0, 10)}.json`);
    if (snap.warnings?.length) {
      ui.notify("info", `备份已导出，跳过 ${snap.warnings.length} 项`, "请在导出摘要中查看原因");
    } else {
      ui.notify("success", "脱敏配置备份已导出下载", "不含任何账号口令、访问令牌或密钥明文");
    }
  },
  onError: (err) => {
    ui.notify("error", "导出配置备份失败", err instanceof Error ? err.message : "请稍后重试");
  }
});

const restoreMutation = useMutation({
  mutationFn: (selection: RestoreSelection) =>
    apiFetch<BackupRestoreResult>("/api/system/backup", {
      method: "POST",
      body: selection.snapshot
    }),
  onSuccess: async (res, selection) => {
    if (restoreSelection.value === selection) {
      lastRestoreResult.value = res;
      restoreSelection.value = null;
    }
    // 即使在恢复期间切换了设置页签，也必须发出全局结果通知，绝不静默吞掉回执。
    ui.notify("success", res.message || "脱敏配置快照已原子恢复");
    const restoredMode = selection.snapshot.settings?.mode;
    const cachedMode = queryClient.getQueryData<{ mode?: string }>(["system-settings"])?.mode;
    const modeChanged =
      (restoredMode === "live" || restoredMode === "simulation") &&
      (restoredMode !== cachedMode || restoredMode !== auth.runtimeMode);
    if (restoredMode === "live" || restoredMode === "simulation") {
      auth.syncRuntimeMode(restoredMode);
    }
    if (modeChanged || Boolean(restoredMode)) {
      // 快照包含或切换运行模式时，与常规设置切模式保持一致：清空跨模式会话草稿并全量失效所有查询缓存。
      clearSessionDrafts();
      await queryClient.cancelQueries();
      await queryClient.invalidateQueries();
      return;
    }
    // 旧页签的首次读取可能晚于恢复。先取消这些查询，避免旧结果把缓存重新标成最新。
    const affected = new Set([
      "system-settings", "settings-gateway-config", "gateway-config", "recipes-catalog",
      "racer-presets", "workbench-snippets", "workbench-history", "accounts-summary",
      "pool-nodes", "recipe-deployments", "training-jobs", "training-job",
      "system-preflight", "ledger-summary", "ledger-records", "ledger-audit"
    ]);
    const filters = { predicate: (q: { queryKey: readonly unknown[] }) => affected.has(String(q.queryKey[0])) };
    await queryClient.cancelQueries(filters);
    await queryClient.invalidateQueries(filters);
  },
  onError: (err) => {
    ui.notify(
      "error",
      "恢复配置快照失败",
      err instanceof Error ? err.message : "请检查备份文件格式是否完整"
    );
  }
});

function validateBackupText(raw: string): void {
  parseError.value = "";
  sensitiveWarning.value = "";
  parsedSnapshot.value = null;
  const clean = raw.trim();
  if (!clean) return;
  if (new Blob([clean]).size > MAX_IMPORT_BYTES) {
    parseError.value = "导入文本体积超过 16MB 上限，请确认选择了正确的脱敏配置快照文件。";
    return;
  }
  if (SENSITIVE_FIELD_RE.test(clean)) {
    sensitiveWarning.value =
      "检测到快照文本中疑似包含未脱敏凭据或密钥字段，已隐藏原文并阻止恢复，请改用脱敏配置快照。";
    importRawText.value = "";
    parseError.value = "所选快照疑含明文凭据，已阻止提交。";
    return;
  }
  try {
    const obj = JSON.parse(clean) as Partial<RedactedBackupSnapshot>;
    if (!obj || typeof obj !== "object" || !obj.schema_version) {
      parseError.value = "快照缺少版本号字段（schema_version），请确认选择了星穹算力台导出的备份文件。";
      return;
    }
    if (obj.redacted !== true) {
      parseError.value =
        "安全拦截：该文件未显式标注脱敏标记（redacted: true），为防止明文凭据意外导入，仅接受系统导出的合规脱敏快照。";
      importRawText.value = "";
      return;
    }
    parsedSnapshot.value = obj as RedactedBackupSnapshot;
  } catch {
    parseError.value = "配置文本不是合法的 JSON 格式，请检查是否完整复制。";
  }
}

function loadBackupFile(file: File): void {
  clearImportDraft();
  importFileName.value = file.name;
  if (file.size > MAX_IMPORT_BYTES) {
    parseError.value = `所选文件大小 ${(file.size / 1024 / 1024).toFixed(2)} MB，超过 16MB 安全上限，已拦截读取。`;
    ui.notify("error", "备份文件体积超限", "脱敏配置快照不得超过 16MB，请检查是否误选了数据库文件");
    return;
  }
  const reader = new FileReader();
  activeReader = reader;
  readingFile.value = true;
  reader.onload = () => {
    if (activeReader !== reader) return;
    activeReader = null;
    readingFile.value = false;
    const text = String(reader.result || "");
    // 选择文件时先校验。非法/疑含明文文件不进入可见文本区域。
    validateBackupText(text);
    if (parsedSnapshot.value && !parseError.value) importRawText.value = text;
  };
  function readFailed() {
    if (activeReader !== reader) return;
    activeReader = null;
    readingFile.value = false;
    parseError.value = "无法读取所选备份文件，请重新选择文件或直接粘贴快照 JSON。";
  }
  reader.onerror = readFailed;
  reader.onabort = readFailed;
  try {
    reader.readAsText(file, "utf-8");
  } catch {
    readFailed();
  }
}

function handleFileSelect(ev: Event): void {
  const input = ev.target as HTMLInputElement;
  const file = input.files?.[0];
  if (file) loadBackupFile(file);
  input.value = "";
}

function handleDropFile(ev: DragEvent): void {
  isDraggingFile.value = false;
  const file = ev.dataTransfer?.files?.[0];
  if (!file) return;
  loadBackupFile(file);
}

function clearImportDraft(): void {
  cancelValidateTimer();
  const reader = activeReader;
  activeReader = null;
  readingFile.value = false;
  if (reader?.readyState === FileReader.LOADING) reader.abort();
  restoreSelection.value = null;
  lastRestoreResult.value = null;
  importRawText.value = "";
  importFileName.value = "";
  parsedSnapshot.value = null;
  parseError.value = "";
  sensitiveWarning.value = "";
}

onBeforeUnmount(clearImportDraft);

function editImportText(event: Event): void {
  const target = event.target as HTMLTextAreaElement;
  const text = target.value;
  // 隐私模式不保留输入框原文；支持选择文件和完整粘贴，不把敏感文本显示在录屏。
  if (ui.privacyMask) target.value = "";
  clearImportDraft();
  importRawText.value = text;
  if (!text.trim()) return;
  // 粘贴或增删接近 16MB 上限的备份文本时做 250ms 防抖校验，避免逐字触发全量正则与 JSON 解析卡顿主线程。
  validatingText.value = true;
  validateTimer = window.setTimeout(() => {
    validateTimer = null;
    validatingText.value = false;
    validateBackupText(importRawText.value);
  }, 250);
}

function pastePrivateBackup(event: ClipboardEvent): void {
  const text = event.clipboardData?.getData("text/plain") ?? "";
  clearImportDraft();
  validateBackupText(text);
  if (parsedSnapshot.value && !parseError.value) importRawText.value = text;
}

function requestRestore(): void {
  if (validateTimer !== null) {
    cancelValidateTimer();
    validateBackupText(importRawText.value);
  }
  if (readingFile.value || validatingText.value || !parsedSnapshot.value || parseError.value || sensitiveWarning.value || restoreMutation.isPending.value) return;
  restoreSelection.value = { snapshot: parsedSnapshot.value, filename: importFileName.value };
}

const restorePreviewBullets = computed(() => {
  const selection = restoreSelection.value;
  if (!selection) return [];
  const snap = selection.snapshot;
  const list = [
    selection.filename ? (ui.privacyMask ? "已选择快照文件（隐私模式已隐藏文件名）" : `所选文件「${selection.filename}」`) : "来源为粘贴的快照文本",
    `快照版本：${snap.schema_version}（导出于 ${formatDateTime(snap.exported_at)} · 已标记脱敏）`,
    `自定义模型配方：${snap.custom_recipes?.length ?? 0} 款（内置官方配方自动跳过保护）`,
    `抢卡策略预设：${snap.racer_presets?.length ?? 0} 条`,
    `系统设置与网关路由策略：${snap.settings || snap.gateway_config ? "将单事务原子写入" : "无变更"}`
  ];
  if (Array.isArray(snap.workbench_snippets)) {
    list.push(`工作台无密命令书签：${snap.workbench_snippets.length} 条`);
  }
  return list;
});

const restoreWarnings = computed(() => {
  const res = lastRestoreResult.value;
  if (!res) return [];
  if (Array.isArray(res.warnings) && res.warnings.length > 0) {
    return res.warnings;
  }
  return [
    "为防止敏感凭据明文迁移泄漏，脱敏快照不包含外部告警通道回调密钥、谷歌账号凭据及代理节点密码；如在新机恢复，请按需在对应页面重新绑定。"
  ];
});
</script>

<template>
  <div class="backup-sections">
    <!-- 一、脱敏配置一键导出与可视化导入恢复 -->
    <div class="backup-grid">
      <!-- 导出卡片 -->
      <section class="ops-panel backup-export nexus-card flex flex-col justify-between space-y-4 p-5">
        <div class="space-y-3.5">
          <div class="panel-heading flex flex-wrap items-center justify-between gap-2">
            <div class="flex items-center gap-2">
              <span class="ops-symbol" aria-hidden="true"><Download /></span>
              <h3 class="text-sm font-semibold text-nexus-text">一键导出脱敏配置备份</h3>
            </div>
            <StatusBadge tone="success" label="零明文密钥" size="xs" />
          </div>

          <!-- 包含项 / 安全剔除项清晰对照清单 -->
          <div class="backup-includes">
            <div class="space-y-1.5 rounded-xl border border-emerald-500/25 bg-emerald-500/6 p-3">
              <div class="inline-flex items-center gap-1 font-semibold text-emerald-700 dark:text-emerald-300">
                <ShieldCheck class="h-3.5 w-3.5 shrink-0" />
                将打包导出
              </div>
              <ul class="space-y-1 text-nexus-secondary">
                <li v-for="item in INCLUDED_ITEMS" :key="item" class="flex items-start gap-1.5">
                  <span class="mt-1.5 h-1 w-1 shrink-0 rounded-full bg-emerald-500" />
                  <span>{{ item }}</span>
                </li>
              </ul>
            </div>
            <div class="space-y-1.5 rounded-xl border border-nexus-border bg-nexus-elevated/60 p-3">
              <div class="inline-flex items-center gap-1 font-semibold text-nexus-text">
                <ShieldOff class="h-3.5 w-3.5 shrink-0 text-amber-500" />
                自动安全剔除
              </div>
              <ul class="space-y-1 text-nexus-muted">
                <li v-for="item in EXCLUDED_ITEMS" :key="item" class="flex items-start gap-1.5">
                  <span class="mt-1.5 h-1 w-1 shrink-0 rounded-full bg-amber-500/80" />
                  <span>{{ item }}</span>
                </li>
              </ul>
            </div>
          </div>

          <div
            v-if="exportedSnapshot"
            class="export-summary space-y-1 rounded-xl border p-3 text-[11px]"
            :class="exportedSnapshot.warnings?.length
              ? 'border-amber-500/30 bg-amber-500/10 text-amber-800 dark:text-amber-300'
              : 'border-emerald-500/30 bg-emerald-500/8 text-emerald-700 dark:text-emerald-300'"
          >
            <div class="font-semibold">最近一次导出摘要：</div>
            <div class="num-tabular">导出时间：{{ formatDateTime(exportedSnapshot.exported_at) }}</div>
            <div class="num-tabular">
              账号脱敏清单 {{ exportedSnapshot.accounts_summary?.length ?? 0 }} 条 · 自定义配方
              {{ exportedSnapshot.custom_recipes?.length ?? 0 }} 款 · 抢卡预设
              {{ exportedSnapshot.racer_presets?.length ?? 0 }} 条
              <template v-if="exportedSnapshot.workbench_snippets">
                · 命令书签 {{ exportedSnapshot.workbench_snippets.length }} 条
              </template>
            </div>
            <div v-if="exportedSnapshot.warnings?.length" role="status">
              <div class="font-semibold">本次导出跳过 {{ exportedSnapshot.warnings.length }} 项</div>
              <ul class="list-disc space-y-1 break-words pl-4">
                <li v-for="warning in exportedSnapshot.warnings" :key="warning">{{ safeToastText(warning, ui.privacyMask) }}</li>
              </ul>
            </div>
          </div>
        </div>

        <button
          type="button"
          :disabled="exportMutation.isPending.value"
          class="nexus-btn-primary w-full py-2.5"
          @click="exportMutation.mutate()"
        >
          <Download class="h-4 w-4" />
          {{ exportMutation.isPending.value ? "正在打包脱敏快照..." : "导出并下载脱敏备份（.json）" }}
        </button>
      </section>

      <!-- 导入恢复卡片（支持拖拽 + 导入前实时摘要预览 + 导入后 4 格回执与告警提醒） -->
      <section
        class="ops-panel backup-restore nexus-card min-w-0 space-y-3.5 p-5 transition-colors"
        :class="isDraggingFile ? 'border-sky-500 bg-sky-500/5 ring-2 ring-sky-500/25' : ''"
        @dragover.prevent="isDraggingFile = true"
        @dragleave.prevent="isDraggingFile = false"
        @drop.prevent="handleDropFile"
      >
        <div class="panel-heading flex flex-wrap items-center justify-between gap-2">
          <div class="flex items-center gap-2">
            <span class="ops-symbol" aria-hidden="true"><ArchiveRestore /></span>
            <h3 class="text-sm font-semibold text-nexus-text">导入备份并原子恢复</h3>
          </div>
          <div class="flex items-center gap-1.5">
            <input
              ref="fileInputRef"
              type="file"
              accept=".json,application/json"
              class="hidden"
              @change="handleFileSelect"
            />
            <button
              v-if="importRawText || importFileName"
              type="button"
              class="nexus-btn-secondary py-1.5"
              @click="clearImportDraft"
            >
              <Trash2 class="h-3.5 w-3.5 text-nexus-muted" />
              清空
            </button>
            <button
              type="button"
              class="nexus-btn-secondary py-1.5"
              @click="fileInputRef?.click()"
            >
              <Upload class="h-3.5 w-3.5" />
              选择文件（≤16MB）
            </button>
          </div>
        </div>

        <div
          class="backup-drop relative rounded-xl border border-dashed transition-colors"
          :class="isDraggingFile ? 'border-sky-500 bg-sky-500/10' : 'border-nexus-border-strong/60 bg-nexus-elevated/35'"
        >
          <textarea
            v-if="!ui.privacyMask"
            :value="importRawText"
            aria-label="脱敏备份 JSON 内容"
            rows="4"
            placeholder="将 .json 脱敏备份文件拖入此处，或点击右上角选择文件 / 直接粘贴快照 JSON 内容..."
            class="nexus-input min-h-32 border-0 bg-transparent p-3 font-mono text-xs leading-relaxed focus:bg-transparent"
            @input="editImportText"
          />
          <textarea
            v-else
            value=""
            aria-label="脱敏备份 JSON 内容"
            rows="4"
            placeholder="隐私模式：请选择文件或粘贴完整 JSON。内容将隐藏，仅展示校验摘要。"
            class="nexus-input min-h-32 border-0 bg-transparent p-3 font-mono text-xs leading-relaxed"
            @paste.prevent="pastePrivateBackup"
            @input="editImportText"
          />
          <p v-if="ui.privacyMask && parsedSnapshot" class="px-3 py-2 text-xs text-nexus-muted">快照内容已隐藏，校验摘要见下方。</p>
          <div
            v-if="importFileName"
            class="backup-file flex items-center gap-1.5 border-t border-nexus-border/70 px-3 py-1.5 text-[11px] text-nexus-muted"
          >
            <FileJson class="h-3.5 w-3.5 text-sky-500" />
            <span class="font-mono">{{ ui.privacyMask ? "已选择快照文件（隐私模式已隐藏文件名）" : importFileName }}</span>
          </div>
        </div>

        <!-- 导入前实时内联快照预览摘要卡（杜绝盲导发慌） -->
        <div
          v-if="parsedSnapshot && !parseError"
          class="space-y-2.5 rounded-xl border border-sky-500/35 bg-sky-500/8 p-3.5 text-xs"
        >
          <div class="flex flex-wrap items-center justify-between gap-2">
            <span class="inline-flex items-center gap-1.5 font-semibold text-sky-800 dark:text-sky-200">
              <CheckCircle2 class="h-3.5 w-3.5 text-emerald-500" />
              快照校验通过 · 导入内容预览
            </span>
            <div class="flex flex-wrap items-center gap-1.5">
              <StatusBadge tone="success" label="已标记脱敏" size="xs" />
              <StatusBadge tone="info" :label="`版本 ${parsedSnapshot.schema_version}`" size="xs" />
            </div>
          </div>
          <div class="backup-counts">
            <div class="rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1.5">
              <div class="text-nexus-muted">自定义配方</div>
              <div class="num-tabular mt-0.5 font-mono font-semibold text-nexus-text">
                {{ parsedSnapshot.custom_recipes?.length ?? 0 }} 款
              </div>
            </div>
            <div class="rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1.5">
              <div class="text-nexus-muted">抢卡预设</div>
              <div class="num-tabular mt-0.5 font-mono font-semibold text-nexus-text">
                {{ parsedSnapshot.racer_presets?.length ?? 0 }} 条
              </div>
            </div>
            <div class="rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1.5">
              <div class="text-nexus-muted">命令书签</div>
              <div class="num-tabular mt-0.5 font-mono font-semibold text-nexus-text">
                {{ parsedSnapshot.workbench_snippets?.length ?? 0 }} 条
              </div>
            </div>
            <div class="rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1.5">
              <div class="text-nexus-muted">导出时间</div>
              <div class="num-tabular mt-0.5 text-xs font-medium text-nexus-text">
                {{ formatDateTime(parsedSnapshot.exported_at) }}
              </div>
            </div>
          </div>
        </div>

        <div
          v-if="sensitiveWarning"
          class="flex items-start gap-2 rounded-xl border border-amber-500/35 bg-amber-500/10 p-3 text-xs text-amber-800 dark:text-amber-200"
        >
          <AlertTriangle class="mt-0.5 h-4 w-4 shrink-0 text-amber-500" />
          <span>{{ sensitiveWarning }}</span>
        </div>

        <div
          v-if="parseError"
          role="alert"
          class="flex items-start gap-2 rounded-xl border border-rose-500/35 bg-rose-500/10 p-3 text-xs text-rose-700 dark:text-rose-300"
        >
          <AlertTriangle class="mt-0.5 h-4 w-4 shrink-0 text-rose-500" />
          <span>{{ parseError }}</span>
        </div>

        <!-- 恢复成功 4 格回执卡 + 温馨重填提示 -->
        <div
          v-if="lastRestoreResult"
          class="space-y-2.5 rounded-xl border border-emerald-500/35 bg-emerald-500/8 p-3.5 text-xs"
        >
          <div class="flex items-start gap-2 text-emerald-700 dark:text-emerald-300">
            <CheckCircle2 class="mt-0.5 h-4 w-4 shrink-0" />
            <div class="min-w-0 flex-1 space-y-1.5">
              <div class="font-semibold">{{ safeToastText(lastRestoreResult.message, ui.privacyMask) }}</div>
              <div class="backup-counts">
                <div class="rounded-lg bg-nexus-surface/90 px-2 py-1 text-nexus-text num-tabular">
                  自定义配方 <strong>{{ lastRestoreResult.restored_recipes_count }}</strong> 款
                </div>
                <div class="rounded-lg bg-nexus-surface/90 px-2 py-1 text-nexus-text num-tabular">
                  抢卡预设 <strong>{{ lastRestoreResult.restored_presets_count }}</strong> 条
                </div>
                <div class="rounded-lg bg-nexus-surface/90 px-2 py-1 text-nexus-text num-tabular">
                  保护跳过 <strong>{{ lastRestoreResult.skipped_builtin_recipe_ids?.length ?? 0 }}</strong> 款内置
                </div>
                <div class="rounded-lg bg-nexus-surface/90 px-2 py-1 text-nexus-text num-tabular">
                  命令书签 <strong>{{ lastRestoreResult.restored_snippets_count ?? 0 }}</strong> 条
                </div>
              </div>
              <div
                v-for="warn in restoreWarnings"
                :key="warn"
                class="flex items-start gap-1.5 rounded-lg border border-amber-500/30 bg-amber-500/10 px-2.5 py-1.5 text-[11px] text-amber-800 dark:text-amber-200"
              >
                <AlertTriangle class="mt-0.5 h-3.5 w-3.5 shrink-0 text-amber-500" />
                <span>{{ safeToastText(warn, ui.privacyMask) }}</span>
              </div>
              <div class="flex flex-wrap items-center gap-2 pt-0.5">
                <button
                  type="button"
                  class="inline-flex items-center gap-1 text-[11px] font-medium text-sky-700 hover:underline dark:text-sky-300"
                  @click="router.push('/recipes')"
                >
                  前往模型广场查看
                  <ArrowRight class="h-3 w-3" />
                </button>
                <button
                  type="button"
                  class="inline-flex items-center gap-1 text-[11px] font-medium text-sky-700 hover:underline dark:text-sky-300"
                  @click="router.push('/racer')"
                >
                  前往抢卡页查预设
                  <ArrowRight class="h-3 w-3" />
                </button>
              </div>
            </div>
          </div>
        </div>

        <button
          type="button"
          :disabled="readingFile || validatingText || !parsedSnapshot || Boolean(parseError) || restoreMutation.isPending.value"
          class="inline-flex w-full items-center justify-center gap-2 rounded-xl border border-indigo-500/40 bg-indigo-500/12 px-4 py-2.5 text-xs font-semibold text-indigo-700 transition hover:bg-indigo-500/20 disabled:cursor-not-allowed disabled:opacity-45 dark:text-indigo-300"
          @click="requestRestore"
        >
          <ArchiveRestore class="h-4 w-4" />
          {{ readingFile ? "正在读取备份文件…" : validatingText ? "正在校验快照内容…" : parsedSnapshot ? "确认并原子恢复上方配置快照" : "请先选择或粘贴有效的脱敏备份文件" }}
        </button>
      </section>
    </div>

    <MigrationCommandPanel />

    <ConfirmActionModal
      :open="restoreSelection !== null"
      title="确认原子恢复脱敏配置快照"
      description="系统将在单事务内预校验并恢复选中的配置项，恢复过程不会清空您现有的账号登录凭据。"
      :bullets="restorePreviewBullets"
      tone="warning"
      confirm-label="确认执行原子恢复"
      require-check-text="我已核对快照来源可靠，确认覆盖对应设置项与自定义配方"
      :loading="restoreMutation.isPending.value"
      @update:open="open => { if (!open) restoreSelection = null; }"
      @confirm="restoreSelection && restoreMutation.mutate(restoreSelection)"
    />
  </div>
</template>
