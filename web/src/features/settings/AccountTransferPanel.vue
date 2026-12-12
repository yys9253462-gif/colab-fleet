<script setup lang="ts">
// 账号凭证迁移：把全部账号（含授权令牌、独立代理、官方命令行环境、本站谷歌 OAuth 客户端）导出为明文文件，
// 在另一台服务器的同一位置导入。按管理员要求不设口令，文件需妥善保管。
import { onScopeDispose, ref } from "vue";
import { useQueryClient } from "@tanstack/vue-query";
import { AlertTriangle, Download, KeyRound, Upload } from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import { apiFetch } from "@/shared/api/client";
import { useUiStore } from "@/shared/stores/uiStore";
import { maskAccountAlias } from "@/shared/utils/format";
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

// 会话切换时网络可能已经返回，下载和展示结果前仍需核对所属会话。
const login = currentLoginMarker();
const controller = new AbortController();
const urls = new Set<string>();
let pendingReader: FileReader | null = null;

function active() {
  return !controller.signal.aborted && login === currentLoginMarker();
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

function revokeDownload(url: string) {
  if (urls.delete(url)) URL.revokeObjectURL(url);
}

function discardTransfers() {
  controller.abort();
  clearSelection();
  lastExport.value = null;
  urls.forEach(revokeDownload);
}

window.addEventListener(loginChangedEvent, discardTransfers);
onScopeDispose(() => {
  window.removeEventListener(loginChangedEvent, discardTransfers);
  discardTransfers();
});

function displayDetail(text: string) {
  return ui.privacyMask ? text.replace(/账号「(.+)」/gu, (_, alias) => `账号「${maskAccountAlias(alias)}」`) : text;
}

async function doExport() {
  if (exporting.value || !active()) return;
  exporting.value = true;
  try {
    const out = await apiFetch<ExportOut>("/api/accounts/credentials/export", {
      method: "POST",
      body: {},
      signal: controller.signal,
      timeoutMs: 180000
    });
    if (!active()) return;
    const url = URL.createObjectURL(new Blob([out.bundle], { type: "application/json" }));
    urls.add(url);
    const a = document.createElement("a");
    a.href = url;
    a.download = out.file_name;
    a.click();
    window.setTimeout(() => revokeDownload(url), 10000);
    lastExport.value = { ...out, bundle: "" };
    ui.notify("success", `已导出 ${out.accounts} 个账号`, "文件含全部账号令牌，请妥善保管，迁移完成后删除");
  } catch (err) {
    if (active()) ui.notify("error", "导出账号凭证失败", err instanceof Error ? displayDetail(err.message) : "");
  } finally {
    exporting.value = false;
  }
}

function onFile(e: Event) {
  const input = e.target as HTMLInputElement;
  const f = input.files?.[0];
  input.value = "";
  if (!f || importing.value || !active()) return;
  clearSelection();
  if (f.size > 60 * 1024 * 1024) {
    ui.notify("error", "文件过大", "账号迁移文件不能超过 60 MiB");
    return;
  }
  const reader = new FileReader();
  pendingReader = reader;
  function readFailed() {
    if (pendingReader !== reader || !active()) return;
    pendingReader = null;
    ui.notify("error", "文件读取失败", "请检查文件是否可用，再重新选择。");
  }
  reader.onerror = readFailed;
  reader.onabort = readFailed;
  reader.onload = () => {
    if (pendingReader !== reader || !active()) return;
    pendingReader = null;
    const text = String(reader.result || "");
    try {
      importEncrypted.value = Boolean(JSON.parse(text).ciphertext);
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
  if (!active() || !importText.value || (importEncrypted.value && !importPass.value) || importing.value) return;
  importing.value = true;
  try {
    const out = await apiFetch<ImportOut>("/api/accounts/credentials/import", {
      method: "POST",
      body: importEncrypted.value ? { bundle: importText.value, passphrase: importPass.value } : { bundle: importText.value },
      signal: controller.signal,
      timeoutMs: 180000
    });
    if (!active()) return;
    importResult.value = out;
    importPass.value = "";
    // 账号摘要变化会由导航统一重查引导进度，避免重复请求。导入只会新建账号，不会修改显卡与部署。
    const affected = ["ledger-audit"];
    if (out.created) affected.push("accounts-summary", "ledger-summary", "ledger-summary-30d", "system-preflight");
    if (out.oauth_client === "saved") affected.push("accounts-oauth-config", "system-settings");
    await Promise.all(affected.map(key => qc.invalidateQueries({ queryKey: [key] })));
    if (!active()) return;
    ui.notify(out.failed ? "info" : "success", `新建 ${out.created} 个、跳过 ${out.skipped} 个${out.failed ? `、失败 ${out.failed} 个` : ""}`, "详情见下方导入结果");
  } catch (err) {
    if (active()) ui.notify("error", "导入账号凭证失败", err instanceof Error ? displayDetail(err.message) : "");
  } finally {
    importing.value = false;
  }
}

const resultLabel: Record<string, string> = { created: "已导入", skipped: "已跳过", failed: "失败" };
const oauthLabel: Record<string, string> = {
  none: "迁移文件不含谷歌 OAuth 客户端",
  saved: "本机原先未配置谷歌 OAuth 客户端，已保存迁移文件中的客户端",
  same: "本机的谷歌 OAuth 客户端与原服务器一致",
  different: "本机的谷歌 OAuth 客户端与原服务器不同"
};
</script>

<template>
  <div class="grid grid-cols-1 gap-5 lg:grid-cols-2">
    <section class="nexus-card space-y-3.5 p-5">
      <div class="panel-heading flex items-center gap-2">
        <KeyRound class="h-4 w-4 text-amber-600 dark:text-amber-400" />
        <h3 class="text-sm font-semibold text-nexus-text">导出账号凭证（迁移到新服务器）</h3>
      </div>
      <p class="text-xs leading-relaxed text-nexus-secondary">
        导出全部账号的谷歌授权令牌、独立代理、官方命令行环境和余额批次，以及本站的谷歌 OAuth 客户端。
      </p>
      <div class="flex items-start gap-2 rounded-xl border border-amber-500/30 bg-amber-500/8 p-2.5 text-[11px] leading-relaxed text-amber-800 dark:text-amber-200">
        <AlertTriangle class="mt-0.5 h-3.5 w-3.5 shrink-0" />
        <span>文件不加密，里面是全部账号的明文令牌，拿到文件的人可以直接使用这些账号。不要发到聊天或公开网盘，迁移完成后请删除。</span>
      </div>
      <div class="flex items-center justify-between gap-2">
        <span v-if="lastExport" class="text-[11px] text-nexus-muted">
          上次导出 {{ lastExport.accounts }} 个账号，其中官方命令行 {{ lastExport.cli_accounts }} 个{{ lastExport.includes_oauth_client ? "，含谷歌 OAuth 客户端" : "" }}
        </span>
        <span v-else />
        <button type="button" class="nexus-btn-primary py-1.5" :disabled="exporting" @click="doExport">
          <Download class="h-3.5 w-3.5" />{{ exporting ? "导出中…" : "导出账号文件" }}
        </button>
      </div>
    </section>

    <section class="nexus-card space-y-3.5 p-5">
      <div class="panel-heading flex items-center gap-2">
        <Upload class="h-4 w-4 text-blue-600 dark:text-blue-400" />
        <h3 class="text-sm font-semibold text-nexus-text">导入账号凭证</h3>
      </div>
      <p class="text-xs leading-relaxed text-nexus-secondary">选择从另一台服务器导出的文件。本机已有同一邮箱的账号会跳过，不会覆盖。导入后请核对授权与存储绑定，先同步余额再抢卡。</p>
      <div class="flex items-start gap-2 rounded-xl border border-amber-500/30 bg-amber-500/8 p-2.5 text-[11px] leading-relaxed text-amber-800 dark:text-amber-200">
        <AlertTriangle class="mt-0.5 h-3.5 w-3.5 shrink-0" />
        <span>同一个谷歌账号不要在两台服务器上同时使用：两边都会抢卡、保活和扫描，可能把对方开的卡当成游离卡纳管甚至停掉。旧服务器上的卡请先停掉，或在旧服务器暂停这些账号。</span>
      </div>
      <div class="flex flex-wrap items-center gap-2">
        <label class="nexus-btn-secondary py-1.5" :class="importing ? 'cursor-not-allowed opacity-50' : 'cursor-pointer'">
          <Upload class="h-3.5 w-3.5" />选择迁移文件
          <input type="file" accept=".json,application/json" class="hidden" :disabled="importing" @change="onFile" />
        </label>
        <span v-if="importName" class="truncate text-xs text-nexus-muted">{{ importName }}</span>
      </div>
      <label v-if="importEncrypted" class="block space-y-1 text-xs">
        <span class="text-nexus-muted">这个文件已加密，请输入导出时设置的迁移口令</span>
        <input v-model="importPass" type="password" autocomplete="off" class="nexus-input" :disabled="importing" />
      </label>
      <div class="flex justify-end">
        <button type="button" class="nexus-btn-primary py-1.5" :disabled="!importText || (importEncrypted && !importPass) || importing" @click="doImport">
          {{ importing ? "导入中…" : "导入账号" }}
        </button>
      </div>
      <div v-if="importResult" class="space-y-2 text-xs">
        <div class="space-y-1">
          <div v-for="(item, index) in importResult.items" :key="index" class="flex items-start justify-between gap-2 rounded-lg border border-nexus-border px-2.5 py-1.5">
            <div class="min-w-0">
              <div class="truncate font-medium text-nexus-text">{{ maskAccountAlias(item.alias, ui.privacyMask) }} <span class="font-normal text-nexus-muted">{{ item.email }}</span></div>
              <div class="text-[11px] text-nexus-muted">{{ displayDetail(item.message) }}</div>
            </div>
            <span class="shrink-0" :class="item.result === 'created' ? 'text-emerald-600' : item.result === 'failed' ? 'text-rose-600' : 'text-nexus-muted'">{{ resultLabel[item.result] || item.result }}</span>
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
