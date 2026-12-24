<script setup lang="ts">
import { triggerBlobDownload } from "@/shared/utils/download";
import "./settingsOperations.css";
// 账号凭证迁移：把全部账号（含授权令牌、独立代理、官方命令行环境、本站谷歌 OAuth 客户端）导出为明文文件，
// 在另一台服务器的同一位置导入。按管理员要求不设口令，文件需妥善保管。
import { onScopeDispose, ref } from "vue";
import { useQueryClient } from "@tanstack/vue-query";
import { AlertTriangle, Download, KeyRound, Upload } from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import { apiFetch } from "@/shared/api/client";
import { useUiStore } from "@/shared/stores/uiStore";
import { maskAccountAlias, maskEmail, maskPrivacyText, type PrivacyMaskTarget } from "@/shared/utils/format";
import { currentLoginMarker, loginChangedEvent } from "@/shared/utils/pendingOAuth";

type ExportOut = components["schemas"]["CredentialExportOutput"];
type ImportOut = components["schemas"]["CredentialImportOutput"];

const ui = useUiStore();
const qc = useQueryClient();

const exporting = ref(false);
const lastExport = ref<ExportOut | null>(null);
const importText = ref("");
const importName = ref("");
const importPass = ref("");
const importEncrypted = ref(false);
const importing = ref(false);
const importResult = ref<ImportOut | null>(null);

// 会话切换时网络可能已经返回，下载和展示结果前仍需核对所属会话与当前中止控制器。
let login = currentLoginMarker();
let controller = new AbortController();
let disposed = false;
let pendingReader: FileReader | null = null;
let activeExportCtrl: AbortController | null = null;
let activeImportCtrl: AbortController | null = null;

function activeFor(sessionLogin = login, ctrl = controller): boolean {
  return !disposed && !ctrl.signal.aborted && sessionLogin === currentLoginMarker();
}

function clearSelection() {
  const previous = pendingReader;
  pendingReader = null;
  previous?.abort();
  importText.value = "";
  importName.value = "";
  importPass.value = "";
  importEncrypted.value = false;
  importResult.value = null;
}

function discardTransfers(rearm = false) {
  controller.abort();
  if (rearm) activeImportCtrl?.abort();
  activeExportCtrl = null;
  activeImportCtrl = null;
  exporting.value = false;
  importing.value = false;
  clearSelection();
  lastExport.value = null;
  if (rearm && !disposed) {
    // 登录态变更但组件未重新挂载时，立即重建控制器并同步会话标记，避免后续迁移操作永久处于中止死锁。
    login = currentLoginMarker();
    controller = new AbortController();
  }
}

const handleLoginChanged = () => discardTransfers(true);
window.addEventListener(loginChangedEvent, handleLoginChanged);
onScopeDispose(() => {
  disposed = true;
  window.removeEventListener(loginChangedEvent, handleLoginChanged);
  discardTransfers(false);
});

function displayDetail(text: string, extra?: { alias?: string; email?: string }) {
  if (!ui.privacyMask) return text;
  const targets: PrivacyMaskTarget[] = [];
  if (extra?.alias) targets.push({ value: extra.alias, kind: "alias" });
  if (extra?.email) targets.push({ value: extra.email, kind: "email" });
  for (const item of importResult.value?.items ?? []) {
    if (item.alias) targets.push({ value: item.alias, kind: "alias" });
    if (item.email) targets.push({ value: item.email, kind: "email" });
  }
  return maskPrivacyText(text, true, targets);
}

async function doExport() {
  const opLogin = login;
  const opCtrl = controller;
  if (exporting.value || !activeFor(opLogin, opCtrl)) return;
  exporting.value = true;
  activeExportCtrl = opCtrl;
  try {
    const out = await apiFetch<ExportOut>("/api/accounts/credentials/export", {
      method: "POST",
      body: {},
      signal: opCtrl.signal,
      timeoutMs: 180000
    });
    if (!activeFor(opLogin, opCtrl)) return;
    triggerBlobDownload(new Blob([out.bundle], { type: "application/json" }), out.file_name, 10000);
    lastExport.value = { ...out, bundle: "" };
    ui.notify("success", `已导出 ${out.accounts} 个账号`, "文件含全部账号令牌，请妥善保管，迁移完成后删除");
  } catch (err) {
    if (activeFor(opLogin, opCtrl)) ui.notify("error", "导出账号凭证失败", err instanceof Error ? displayDetail(err.message) : "");
  } finally {
    if (activeExportCtrl === opCtrl) {
      activeExportCtrl = null;
      exporting.value = false;
    }
  }
}

function onFile(e: Event) {
  const input = e.target as HTMLInputElement;
  const f = input.files?.[0];
  input.value = "";
  const opLogin = login;
  const opCtrl = controller;
  if (!f || importing.value || !activeFor(opLogin, opCtrl)) return;
  clearSelection();
  if (f.size > 60 * 1024 * 1024) {
    ui.notify("error", "文件过大", "账号迁移文件不能超过 60 MiB");
    return;
  }
  const reader = new FileReader();
  pendingReader = reader;
  function readFailed() {
    if (pendingReader !== reader || !activeFor(opLogin, opCtrl)) return;
    pendingReader = null;
    ui.notify("error", "文件读取失败", "请检查文件是否可用，再重新选择。");
  }
  reader.onerror = readFailed;
  reader.onabort = readFailed;
  reader.onload = () => {
    if (pendingReader !== reader || !activeFor(opLogin, opCtrl)) return;
    pendingReader = null;
    const text = String(reader.result || "");
    try {
      const parsed: unknown = JSON.parse(text);
      if (parsed === null || typeof parsed !== "object" || Array.isArray(parsed)) {
        throw new Error("无效迁移文件根节点");
      }
      importEncrypted.value = Boolean((parsed as Record<string, unknown>).ciphertext);
    } catch {
      ui.notify("error", "迁移文件格式错误", "请选择面板导出的账号迁移文件。");
      return;
    }
    importText.value = text;
    importName.value = f.name;
  };
  try {
    reader.readAsText(f);
  } catch {
    readFailed();
  }
}

async function doImport() {
  const opLogin = login;
  if (!activeFor(opLogin, controller) || !importText.value || (importEncrypted.value && !importPass.value) || importing.value) return;
  // 切换设置分组只卸载表单。已发出的写入继续收取回执，换登录后丢弃。
  const importController = new AbortController();
  const currentSession = () => !importController.signal.aborted && opLogin === currentLoginMarker();
  importing.value = true;
  activeImportCtrl = importController;
  try {
    const out = await apiFetch<ImportOut>("/api/accounts/credentials/import", {
      method: "POST",
      body: importEncrypted.value ? { bundle: importText.value, passphrase: importPass.value } : { bundle: importText.value },
      signal: importController.signal,
      timeoutMs: 180000
    });
    if (!currentSession()) return;
    if (!disposed) importResult.value = out;
    importPass.value = "";
    // 账号摘要变化会由导航统一重查引导进度，避免重复请求。导入只会新建账号，不会修改显卡与部署。
    const affected = ["ledger-audit"];
    if (out.created) affected.push("accounts-summary", "ledger-summary", "ledger-summary-30d", "system-preflight");
    if (out.oauth_client === "saved") affected.push("accounts-oauth-config", "system-settings");
    await Promise.all(affected.map(key => qc.invalidateQueries({ queryKey: [key] })));
    if (!currentSession()) return;
    const clientPending = String(out.oauth_client) === "pending";
    const partial = out.failed > 0 || out.oauth_client === "different" || clientPending;
    const detail = clientPending ? "账号已保存，谷歌 OAuth 客户端尚未确认保存。请核对并重试同一迁移文件。" :
      out.oauth_client === "different" ? "本机 OAuth 客户端不同，请重新核对网页授权。" :
      disposed ? "可到账号页核对结果" : "详情见下方导入结果";
    ui.notify(partial ? "info" : "success", `新建 ${out.created} 个、跳过 ${out.skipped} 个${out.failed ? `、失败 ${out.failed} 个` : ""}`, detail);
  } catch (err) {
    if (currentSession()) ui.notify("error", "导入账号凭证失败", err instanceof Error ? displayDetail(err.message) : "");
  } finally {
    if (activeImportCtrl === importController) {
      activeImportCtrl = null;
      importing.value = false;
    }
  }
}

const resultLabel: Record<string, string> = { created: "已导入", skipped: "已跳过", failed: "失败" };
const oauthLabel: Record<string, string> = {
  none: "迁移文件不含谷歌 OAuth 客户端",
  saved: "本机原先未配置谷歌 OAuth 客户端，已保存迁移文件中的客户端",
  same: "本机的谷歌 OAuth 客户端与原服务器一致",
  different: "本机的谷歌 OAuth 客户端与原服务器不同",
  pending: "谷歌 OAuth 客户端尚未确认保存，请核对配置；如迁移文件包含客户端，可重新导入同一文件补齐"
};
</script>

<template>
  <div class="transfer-grid">
    <section class="ops-panel export-accounts nexus-card space-y-3.5 p-5">
      <div class="panel-heading flex items-center gap-2">
        <span class="ops-symbol" aria-hidden="true"><KeyRound /></span>
        <h3 class="text-sm font-semibold text-nexus-text">导出账号凭证（迁移到新服务器）</h3>
      </div>
      <p class="text-xs leading-relaxed text-nexus-secondary">
        导出全部账号的谷歌授权令牌、独立代理、官方命令行环境和余额批次，以及本站的谷歌 OAuth 客户端。
      </p>
      <div class="transfer-notice">
        <AlertTriangle class="mt-0.5 h-3.5 w-3.5 shrink-0" />
        <span>文件不加密，里面是全部账号的明文令牌，拿到文件的人可以直接使用这些账号。不要发到聊天或公开网盘，迁移完成后请删除。</span>
      </div>
      <div class="transfer-footer">
        <span v-if="lastExport" class="text-[11px] text-nexus-muted">
          上次导出 {{ lastExport.accounts }} 个账号，其中官方命令行 {{ lastExport.cli_accounts }} 个{{ lastExport.includes_oauth_client ? "，含谷歌 OAuth 客户端" : "" }}
        </span>
        <span v-else />
        <button type="button" class="nexus-btn-primary py-1.5" :disabled="exporting" @click="doExport">
          <Download class="h-3.5 w-3.5" />{{ exporting ? "导出中…" : "导出账号文件" }}
        </button>
      </div>
    </section>

    <section class="ops-panel import-accounts nexus-card space-y-3.5 p-5">
      <div class="panel-heading flex items-center gap-2">
        <span class="ops-symbol" aria-hidden="true"><Upload /></span>
        <h3 class="text-sm font-semibold text-nexus-text">导入账号凭证</h3>
      </div>
      <p class="text-xs leading-relaxed text-nexus-secondary">选择从另一台服务器导出的文件。本机已有同一邮箱的账号会跳过，不会覆盖。导入后请核对授权与存储绑定，先同步余额再抢卡。</p>
      <div class="transfer-notice">
        <AlertTriangle class="mt-0.5 h-3.5 w-3.5 shrink-0" />
        <span>同一个谷歌账号不要在两台服务器上同时使用：两边都会抢卡、保活和扫描，可能把对方开的卡当成游离卡纳管甚至停掉。旧服务器上的卡请先停掉，或在旧服务器暂停这些账号。</span>
      </div>
      <div class="transfer-picker">
        <label class="nexus-btn-secondary py-1.5" :class="importing ? 'cursor-not-allowed opacity-50' : 'cursor-pointer'">
          <Upload class="h-3.5 w-3.5" />选择迁移文件
          <input type="file" accept=".json,application/json" class="sr-only" :disabled="importing" @change="onFile" />
        </label>
        <span v-if="importName" class="text-xs text-nexus-muted">{{ ui.privacyMask ? "已选择迁移文件（隐私模式已隐藏文件名）" : importName }}</span>
      </div>
      <label v-if="importEncrypted" class="block space-y-1 text-xs">
        <span class="text-nexus-muted">这个文件已加密，请输入导出时设置的迁移口令</span>
        <input v-model="importPass" type="password" autocomplete="off" class="nexus-input" :disabled="importing" />
      </label>
      <div class="transfer-footer">
        <button type="button" class="nexus-btn-primary py-1.5" :disabled="!importText || (importEncrypted && !importPass) || importing" @click="doImport">
          {{ importing ? "导入中…" : "导入账号" }}
        </button>
      </div>
      <div v-if="importResult" class="transfer-summary space-y-2 text-xs">
        <div class="space-y-1">
          <div v-for="(item, index) in importResult.items" :key="index" class="flex items-start justify-between gap-2 rounded-lg border border-nexus-border px-2.5 py-1.5">
            <div class="min-w-0">
              <div class="truncate font-medium text-nexus-text">{{ maskAccountAlias(item.alias, ui.privacyMask) }} <span class="font-normal text-nexus-muted">{{ maskEmail(item.email, ui.privacyMask) }}</span></div>
              <div class="text-[11px] text-nexus-muted">{{ displayDetail(item.message, item) }}</div>
            </div>
            <span class="shrink-0" :class="item.result === 'created' ? 'text-emerald-600 dark:text-emerald-400' : item.result === 'failed' ? 'text-rose-600 dark:text-rose-400' : 'text-nexus-muted'">{{ resultLabel[item.result] || item.result }}</span>
          </div>
        </div>
        <p class="text-[11px] text-nexus-muted">{{ oauthLabel[importResult.oauth_client] || importResult.oauth_client }}</p>
        <ul v-if="importResult.warnings.length" class="space-y-1 text-[11px] text-amber-700 dark:text-amber-300">
          <li v-for="(w, index) in importResult.warnings" :key="index">· {{ displayDetail(w) }}</li>
        </ul>
      </div>
    </section>
  </div>
</template>
