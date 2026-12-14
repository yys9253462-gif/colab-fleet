<script setup lang="ts">
// 自有安全外壳显卡机纳管弹窗（支持本地私钥读取、常见显卡一键快选、智能粘贴拆解、逐字段红框校验与安全拦截）
import { nextTick, reactive, ref, watch } from "vue";
import { useMutation } from "@tanstack/vue-query";
import {
  AlertCircle,
  Cpu,
  Eye,
  EyeOff,
  FileKey2,
  Info,
  KeyRound,
  LoaderCircle,
  Server,
  ShieldCheck,
  Upload
} from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import { useUiStore } from "@/shared/stores/uiStore";
import { maskSensitive } from "@/shared/utils/format";
import "./poolDialog.css";

type CreateSSHNodeRequest = components["schemas"]["CreateSSHNodeRequest"];
type PoolNodeOut = components["schemas"]["PoolNodeOut"];

interface GpuPreset {
  label: string;
  gpuType: string;
  vramGb: number;
  diskGb: number;
}

const GPU_PRESETS: GpuPreset[] = [
  { label: "RTX-4090 · 24G", gpuType: "RTX-4090-24GB", vramGb: 24, diskGb: 200 },
  { label: "2×RTX-4090 · 48G", gpuType: "2xRTX-4090-48GB", vramGb: 48, diskGb: 500 },
  { label: "RTX-5090 · 32G", gpuType: "RTX-5090-32GB", vramGb: 32, diskGb: 300 },
  { label: "RTX-3090 · 24G", gpuType: "RTX-3090-24GB", vramGb: 24, diskGb: 200 },
  { label: "H100 · 80G", gpuType: "H100-80GB", vramGb: 80, diskGb: 500 }
];

const UNSAFE_SHELL_RE = /[\s;|&$`'"<>\\\r\n]/;
const MAX_KEY_FILE_BYTES = 64 * 1024;

const props = defineProps<{ open: boolean }>();
const emit = defineEmits<{
  (e: "update:open", val: boolean): void;
  (e: "created"): void;
}>();

const ui = useUiStore();
const formError = ref("");
const showPassword = ref(false);
const keyFileName = ref("");
const keyFileInputRef = ref<HTMLInputElement | null>(null);

const form = reactive({
  name: "",
  gpu_type: "RTX-4090-24GB",
  vram_total_gb: 24,
  disk_total_gb: 200,
  ssh_host: "",
  ssh_port: 22,
  ssh_user: "root",
  ssh_auth_type: "key" as "key" | "password",
  ssh_credential: "",
  note: ""
});

type FieldKey = "name" | "ssh_host" | "ssh_port" | "ssh_user" | "ssh_credential";
const fieldErrors = reactive<Record<FieldKey, string>>({
  name: "",
  ssh_host: "",
  ssh_port: "",
  ssh_user: "",
  ssh_credential: ""
});

function clearFieldErrors(): void {
  fieldErrors.name = "";
  fieldErrors.ssh_host = "";
  fieldErrors.ssh_port = "";
  fieldErrors.ssh_user = "";
  fieldErrors.ssh_credential = "";
  formError.value = "";
}

watch(
  () => props.open,
  (isOpen) => {
    if (!isOpen) return;
    clearFieldErrors();
    showPassword.value = false;
    keyFileName.value = "";
    form.name = "";
    form.gpu_type = "RTX-4090-24GB";
    form.vram_total_gb = 24;
    form.disk_total_gb = 200;
    form.ssh_host = "";
    form.ssh_port = 22;
    form.ssh_user = "root";
    form.ssh_auth_type = "key";
    form.ssh_credential = "";
    form.note = "";
  }
);

function applyGpuPreset(preset: GpuPreset): void {
  form.gpu_type = preset.gpuType;
  form.vram_total_gb = preset.vramGb;
  form.disk_total_gb = preset.diskGb;
}

/** 智能解析粘贴的 `user@host:port` 或 `ssh -p 2222 user@host` 字符串 */
function trySmartParseHost(rawInput: string): boolean {
  const raw = rawInput.trim();
  if (!raw) return false;
  // 场景一：完整命令 ssh -p 2222 ubuntu@198.51.100.42
  if (/^ssh\s+/i.test(raw)) {
    const portMatch = raw.match(/(?:-p|--port)\s+(\d{1,5})/);
    const targetMatch = raw.match(/([a-zA-Z0-9._-]+)@([^\s:]+)(?::(\d{1,5}))?/);
    if (targetMatch) {
      form.ssh_user = targetMatch[1];
      form.ssh_host = targetMatch[2];
      const portStr = portMatch?.[1] || targetMatch[3];
      if (portStr) {
        const parsedPort = Number(portStr);
        if (parsedPort >= 1 && parsedPort <= 65535) form.ssh_port = parsedPort;
      }
      fieldErrors.ssh_host = "";
      fieldErrors.ssh_user = "";
      fieldErrors.ssh_port = "";
      ui.notify(
        "info",
        "已自动拆解连接命令",
        `${ui.privacyMask ? "***" : form.ssh_user}@${maskSensitive(form.ssh_host, ui.privacyMask)}:${form.ssh_port}`
      );
      return true;
    }
  }
  // 场景二：user@host:port 或 ssh://user@host:port
  const cleaned = raw.replace(/^ssh:\/\//i, "");
  const m = cleaned.match(/^(?:([a-zA-Z0-9._-]+)@)?([^\s:/@]+)(?::(\d{1,5}))?$/);
  if (m && (m[1] || m[3] || /^ssh:\/\//i.test(raw))) {
    if (m[1]) form.ssh_user = m[1];
    form.ssh_host = m[2];
    if (m[3]) {
      const parsedPort = Number(m[3]);
      if (parsedPort >= 1 && parsedPort <= 65535) form.ssh_port = parsedPort;
    }
    fieldErrors.ssh_host = "";
    fieldErrors.ssh_user = "";
    fieldErrors.ssh_port = "";
    ui.notify(
      "info",
      "已自动识别主机、用户与端口",
      `${ui.privacyMask ? "***" : form.ssh_user}@${maskSensitive(form.ssh_host, ui.privacyMask)}:${form.ssh_port}`
    );
    return true;
  }
  return false;
}

function handleHostPaste(ev: ClipboardEvent): void {
  const pasted = ev.clipboardData?.getData("text") || "";
  if (trySmartParseHost(pasted)) {
    ev.preventDefault();
  }
}

function handleHostBlur(): void {
  const trimmed = form.ssh_host.trim();
  if (!trySmartParseHost(trimmed)) {
    form.ssh_host = trimmed;
  }
}

/** 前端同步安全初筛：拦截回环、云元数据与明显非法主机 */
function checkHostSafety(host: string): string {
  const lower = host.toLowerCase().replace(/^\[|\]$/g, "");
  if (!lower) return "请填写宿主机局域网或公网地址";
  if (UNSAFE_SHELL_RE.test(lower)) return "主机地址不可包含空格或特殊控制字符";
  if (lower.includes("://")) return "请直接填写主机地址或域名，无需携带协议头";
  if (
    lower === "localhost" ||
    lower === "::1" ||
    lower === "0.0.0.0" ||
    lower === "::" ||
    /^127(?:\.\d{1,3}){3}$/.test(lower)
  ) {
    return "安全策略禁止纳管本机回环或未指定地址（127.x / localhost / ::1 / 0.0.0.0）";
  }
  if (
    lower === "metadata.google.internal" ||
    lower === "metadata.goog" ||
    lower === "100.100.100.200" ||
    lower.startsWith("169.254.") ||
    lower.startsWith("fe80:") ||
    lower === "fd00:ec2::254"
  ) {
    return "安全策略禁止纳管云元数据或链路本地地址（防内网元数据越权）";
  }
  return "";
}

function handleKeyFileSelect(ev: Event): void {
  const input = ev.target as HTMLInputElement;
  const file = input.files?.[0];
  input.value = "";
  if (!file) return;
  if (file.size > MAX_KEY_FILE_BYTES) {
    fieldErrors.ssh_credential = "私钥文件超出 64KB 上限，请确认选择了正确的密钥文件";
    return;
  }
  const reader = new FileReader();
  reader.onload = () => {
    const content = typeof reader.result === "string" ? reader.result : "";
    if (!content.trim()) {
      fieldErrors.ssh_credential = "所选私钥文件内容为空";
      return;
    }
    form.ssh_auth_type = "key";
    form.ssh_credential = content.trim();
    keyFileName.value = file.name;
    fieldErrors.ssh_credential = "";
    formError.value = "";
    ui.notify("success", "已读取本地私钥文件", ui.privacyMask ? "已隐藏" : file.name);
  };
  reader.onerror = () => {
    fieldErrors.ssh_credential = "读取本地私钥文件失败，请检查文件权限后重试";
  };
  reader.readAsText(file, "utf-8");
}

function validateAllFields(): FieldKey | null {
  clearFieldErrors();
  let firstInvalid: FieldKey | null = null;
  const mark = (k: FieldKey, msg: string) => {
    if (!fieldErrors[k]) fieldErrors[k] = msg;
    if (!firstInvalid) firstInvalid = k;
  };

  if (!form.name.trim()) {
    mark("name", "请填写易于识别的节点名称（例如：工作室双卡 4090 主机）");
  }
  const hostErr = checkHostSafety(form.ssh_host.trim());
  if (hostErr) {
    mark("ssh_host", hostErr);
  }
  const userTrim = form.ssh_user.trim();
  if (!userTrim) {
    mark("ssh_user", "请填写登录用户名（如 root 或 ubuntu）");
  } else if (UNSAFE_SHELL_RE.test(userTrim)) {
    mark("ssh_user", "用户名不可包含空格、分号或其他特殊控制字符");
  }
  if (!Number.isFinite(form.ssh_port) || form.ssh_port < 1 || form.ssh_port > 65535) {
    mark("ssh_port", "端口须在 1 ~ 65535 之间（默认 22）");
  }
  const cred = form.ssh_credential.trim();
  if (!cred) {
    mark(
      "ssh_credential",
      form.ssh_auth_type === "key" ? "请粘贴或导入完整的安全外壳私钥文本" : "请输入安全外壳登录口令"
    );
  } else if (form.ssh_auth_type === "key") {
    if (!/-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----/.test(cred) || !/-----END [A-Z0-9 ]*PRIVATE KEY-----/.test(cred)) {
      mark("ssh_credential", "私钥格式不完整，需包含完整的 -----BEGIN ... PRIVATE KEY----- 与 END 尾行");
    } else if (/ENCRYPTED/.test(cred)) {
      mark("ssh_credential", "暂不支持带密码短语的加密私钥，请先转换为无口令私钥后导入");
    }
  }
  return firstInvalid;
}

class FormValidationError extends Error {}

const createMutation = useMutation({
  mutationFn: async () => {
    const firstInvalid = validateAllFields();
    if (firstInvalid) {
      formError.value = fieldErrors[firstInvalid];
      await nextTick();
      const invalidField = document.getElementById(`ssh-field-${firstInvalid}`);
      invalidField?.querySelector<HTMLElement>('[aria-invalid="true"]')?.focus({ preventScroll: true });
      invalidField?.scrollIntoView({
        behavior: window.matchMedia("(prefers-reduced-motion: reduce)").matches ? "instant" : "smooth",
        block: "center"
      });
      throw new FormValidationError(fieldErrors[firstInvalid]);
    }
    const payload: CreateSSHNodeRequest = {
      name: form.name.trim(),
      gpu_type: form.gpu_type.trim() || "GPU",
      vram_total_gb: Math.max(1, Number(form.vram_total_gb) || 24),
      disk_total_gb: Math.max(10, Number(form.disk_total_gb) || 200),
      ssh_host: form.ssh_host.trim(),
      ssh_port: Math.max(1, Math.min(65535, Math.round(form.ssh_port || 22))),
      ssh_user: form.ssh_user.trim(),
      ssh_auth_type: form.ssh_auth_type,
      ssh_credential: form.ssh_credential,
      note: form.note.trim() || undefined
    };
    return apiFetch<PoolNodeOut>("/api/pool/ssh-nodes", {
      method: "POST",
      body: payload
    });
  },
  onSuccess: (created) => {
    const isStopped = created.status === "stopped";
    ui.notify(
      isStopped ? "info" : "success",
      isStopped ? "主机档案已保存，但连通初检未通过" : "自有显卡主机已加入显卡池",
      isStopped
        ? "已暂存为已停用状态，核对主机端口与凭据后可随时重新启用"
        : "零计算单元扣费，可在「远端工作台」一键查显卡核验"
    );
    emit("update:open", false);
    emit("created");
  },
  onError: (err) => {
    if (err?.name === "AbortError") return;
    if (err instanceof FormValidationError) return;
    const msg = ui.privacyMask ? "错误明细已隐藏" : err instanceof Error ? err.message : "纳管自有主机失败";
    formError.value = msg;
    ui.notify("error", "纳管自有主机失败", msg);
  }
});
</script>

<template>
  <ModalDialog
    :open="open"
    title="纳管自有主机"
    subtitle="通过 SSH 将自有显卡接入显卡池，不消耗 Colab 计算单元。"
    size="lg"
    :busy="createMutation.isPending.value"
    @update:open="emit('update:open', $event)"
  >
    <template #icon>
      <span class="pool-dialog-mark" aria-hidden="true"><Server class="h-[18px] w-[18px]" /></span>
    </template>

    <form
      id="ssh-node-form"
      class="pool-dialog-body space-y-4"
      novalidate
      @submit.prevent="createMutation.mutate()"
    >
      <div v-if="formError" role="alert" class="pool-dialog-error">
        <AlertCircle class="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
        <span>{{ formError }}</span>
      </div>

      <section class="space-y-3" aria-labelledby="ssh-device-title">
        <h4 id="ssh-device-title" class="pool-dialog-title">
          <Cpu aria-hidden="true" /> 主机与显卡
        </h4>
        <div class="grid gap-3 sm:grid-cols-2">
          <div id="ssh-field-name">
            <label for="ssh-name">节点名称 <span aria-hidden="true">*</span></label>
            <input
              id="ssh-name"
              v-model="form.name"
              aria-required="true"
              :aria-invalid="Boolean(fieldErrors.name)"
              :aria-describedby="fieldErrors.name ? 'ssh-name-error' : undefined"
              type="text"
              placeholder="例如：工作室双卡 4090 主机"
              class="nexus-input"
              @input="fieldErrors.name = ''; formError = ''"
            />
            <p v-if="fieldErrors.name" id="ssh-name-error" role="alert">{{ fieldErrors.name }}</p>
          </div>
          <div>
            <label for="ssh-note">备注（可选）</label>
            <input id="ssh-note" v-model="form.note" type="text" placeholder="例如：局域网千兆直连" class="nexus-input" />
          </div>
        </div>
        <div class="gpu-settings">
          <p class="mb-2 text-nexus-secondary">选择预设可填入型号、显存和磁盘容量，也可以手动调整。</p>
          <div class="gpu-presets" role="group" aria-label="常用显卡预设">
            <button
              v-for="preset in GPU_PRESETS"
              :key="preset.gpuType"
              type="button"
              :aria-label="preset.label"
              :aria-pressed="form.gpu_type === preset.gpuType && form.vram_total_gb === preset.vramGb && form.disk_total_gb === preset.diskGb"
              @click="applyGpuPreset(preset)"
            >
              <strong>{{ preset.label.split(" · ")[0] }}</strong>
              <span class="num-tabular">{{ preset.vramGb }} GB</span>
            </button>
          </div>
          <div class="mt-3 grid grid-cols-2 gap-3 sm:grid-cols-[2fr_1fr_1fr]">
            <div class="col-span-2 sm:col-span-1">
              <label for="ssh-gpu">显卡型号</label>
              <input id="ssh-gpu" v-model="form.gpu_type" type="text" placeholder="例如：RTX-4090-24GB / H100-80GB" class="nexus-input font-mono" />
            </div>
            <div>
              <label for="ssh-vram">总显存（GB）</label>
              <input id="ssh-vram" v-model.number="form.vram_total_gb" type="number" min="1" inputmode="decimal" class="nexus-input num-tabular" />
            </div>
            <div>
              <label for="ssh-disk">可用磁盘（GB）</label>
              <input id="ssh-disk" v-model.number="form.disk_total_gb" type="number" min="10" inputmode="decimal" class="nexus-input num-tabular" />
            </div>
          </div>
        </div>
      </section>

      <section class="space-y-3" aria-labelledby="ssh-connection-title">
        <h4 id="ssh-connection-title" class="pool-dialog-title">
          <KeyRound aria-hidden="true" /> SSH 连接
        </h4>
        <div class="grid grid-cols-2 gap-3 sm:grid-cols-4">
          <div id="ssh-field-ssh_host" class="col-span-2">
            <label for="ssh-host">主机地址 <span aria-hidden="true">*</span></label>
            <input
              id="ssh-host"
              v-model="form.ssh_host"
              aria-required="true"
              :aria-invalid="Boolean(fieldErrors.ssh_host)"
              :aria-describedby="fieldErrors.ssh_host ? 'ssh-host-error' : 'ssh-host-hint'"
              type="text"
              placeholder="192.168.1.50 或 gpu.example.com"
              autocapitalize="off"
              spellcheck="false"
              class="nexus-input font-mono"
              @paste="handleHostPaste"
              @blur="handleHostBlur"
              @input="fieldErrors.ssh_host = ''; formError = ''"
            />
            <p v-if="fieldErrors.ssh_host" id="ssh-host-error" role="alert">{{ fieldErrors.ssh_host }}</p>
          </div>
          <div id="ssh-field-ssh_port">
            <label for="ssh-port">端口 <span aria-hidden="true">*</span></label>
            <input
              id="ssh-port"
              v-model.number="form.ssh_port"
              aria-required="true"
              :aria-invalid="Boolean(fieldErrors.ssh_port)"
              :aria-describedby="fieldErrors.ssh_port ? 'ssh-port-error' : undefined"
              type="number"
              inputmode="numeric"
              min="1"
              max="65535"
              class="nexus-input num-tabular"
              @input="fieldErrors.ssh_port = ''; formError = ''"
            />
            <p v-if="fieldErrors.ssh_port" id="ssh-port-error" role="alert">{{ fieldErrors.ssh_port }}</p>
          </div>
          <div id="ssh-field-ssh_user">
            <label for="ssh-user">登录用户 <span aria-hidden="true">*</span></label>
            <input
              id="ssh-user"
              v-model="form.ssh_user"
              aria-required="true"
              :aria-invalid="Boolean(fieldErrors.ssh_user)"
              :aria-describedby="fieldErrors.ssh_user ? 'ssh-user-error' : undefined"
              type="text"
              autocapitalize="off"
              spellcheck="false"
              class="nexus-input font-mono"
              @input="fieldErrors.ssh_user = ''; formError = ''"
            />
            <p v-if="fieldErrors.ssh_user" id="ssh-user-error" role="alert">{{ fieldErrors.ssh_user }}</p>
          </div>
        </div>
        <p id="ssh-host-hint" class="flex items-start gap-1.5 text-nexus-muted">
          <Info class="mt-0.5 h-3.5 w-3.5 shrink-0 text-nexus-accent" aria-hidden="true" />
          <span>粘贴 <code>ubuntu@主机:2222</code> 可自动填入用户和端口。支持局域网地址，禁止回环和云元数据地址。</span>
        </p>
        <div class="auth-row">
          <div class="flex flex-wrap items-center gap-2">
            <label for="ssh-auth">认证方式</label>
            <select id="ssh-auth" v-model="form.ssh_auth_type" class="nexus-select" @change="fieldErrors.ssh_credential = ''">
              <option value="key">私钥认证（推荐）</option>
              <option value="password">口令认证</option>
            </select>
          </div>
          <div v-if="form.ssh_auth_type === 'key'" class="flex min-w-0 flex-wrap items-center gap-2">
            <input
              ref="keyFileInputRef"
              type="file"
              accept=".pem,.key,.ppk,.txt,id_rsa,id_ed25519,id_ecdsa"
              class="hidden"
              @change="handleKeyFileSelect"
            />
            <span v-if="keyFileName" role="status" class="inline-flex min-w-0 items-center gap-1 text-emerald-700 dark:text-emerald-300">
              <FileKey2 class="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
              <span>{{ ui.privacyMask ? '已隐藏' : keyFileName }}</span>
            </span>
            <button type="button" class="nexus-btn-secondary" @click="keyFileInputRef?.click()">
              <Upload class="h-3.5 w-3.5 text-nexus-accent" aria-hidden="true" />
              读取本地私钥 (.pem/.key)
            </button>
          </div>
        </div>
        <div id="ssh-field-ssh_credential">
          <label for="ssh-credential">
            {{ form.ssh_auth_type === "key" ? "私钥内容（无口令，最大 64 KB）" : "登录口令" }}
            <span aria-hidden="true">*</span>
          </label>
          <textarea
            v-if="form.ssh_auth_type === 'key'"
            id="ssh-credential"
            v-model="form.ssh_credential"
            rows="3"
            spellcheck="false"
            autocapitalize="off"
            autocomplete="off"
            aria-required="true"
            :aria-invalid="Boolean(fieldErrors.ssh_credential)"
            :aria-describedby="fieldErrors.ssh_credential ? 'ssh-credential-error' : undefined"
            placeholder="粘贴完整私钥文本，保留开头和结尾的标记行。"
            class="nexus-input block resize-y font-mono"
            @input="fieldErrors.ssh_credential = ''; formError = ''"
          />
          <div v-else class="relative">
            <input
              id="ssh-credential"
              v-model="form.ssh_credential"
              :type="showPassword ? 'text' : 'password'"
              autocomplete="new-password"
              aria-required="true"
              :aria-invalid="Boolean(fieldErrors.ssh_credential)"
              :aria-describedby="fieldErrors.ssh_credential ? 'ssh-credential-error' : undefined"
              placeholder="输入安全外壳登录口令"
              class="nexus-input pr-12"
              @input="fieldErrors.ssh_credential = ''; formError = ''"
            />
            <button
              type="button"
              class="absolute inset-y-0 right-0 inline-flex w-11 items-center justify-center rounded-lg text-nexus-muted hover:bg-nexus-accent-soft hover:text-nexus-accent"
              :aria-label="showPassword ? '隐藏口令' : '显示口令'"
              @click="showPassword = !showPassword"
            >
              <EyeOff v-if="showPassword" class="h-4 w-4" aria-hidden="true" />
              <Eye v-else class="h-4 w-4" aria-hidden="true" />
            </button>
          </div>
          <p v-if="fieldErrors.ssh_credential" id="ssh-credential-error" role="alert">{{ fieldErrors.ssh_credential }}</p>
        </div>
        <p class="flex items-start gap-1.5 text-nexus-muted">
          <ShieldCheck class="mt-0.5 h-4 w-4 shrink-0 text-emerald-700 dark:text-emerald-300" aria-hidden="true" />
          <span>私钥与口令使用本地主密钥加密保存，保存后不再显示明文。</span>
        </p>
      </section>
    </form>

    <template #footer>
      <div class="pool-dialog-actions">
        <button type="button" class="nexus-btn-secondary" :disabled="createMutation.isPending.value" @click="emit('update:open', false)">
          取消
        </button>
        <button
          type="submit"
          form="ssh-node-form"
          :disabled="createMutation.isPending.value"
          class="nexus-btn-primary"
        >
          <LoaderCircle v-if="createMutation.isPending.value" class="h-4 w-4 motion-safe:animate-spin" aria-hidden="true" />
          <Server v-else class="h-4 w-4" aria-hidden="true" />
          {{ createMutation.isPending.value ? "纳管中..." : "确认纳管主机" }}
        </button>
      </div>
    </template>
  </ModalDialog>
</template>

<style scoped>
#ssh-node-form .grid > * { min-width: 0; }
#ssh-node-form label {
  @apply mb-1.5 block font-semibold text-nexus-secondary;
}
#ssh-node-form label > span,
#ssh-node-form p[role="alert"] {
  @apply text-rose-700 dark:text-rose-300;
}
#ssh-node-form p[role="alert"] { margin-top: .25rem; }
#ssh-node-form .auth-row label { margin-bottom: 0; }
.gpu-settings { @apply rounded-xl border border-nexus-border bg-nexus-elevated/50 p-2.5 sm:p-3; }
.gpu-presets { @apply flex flex-wrap gap-1.5; }
.gpu-presets button {
  @apply flex min-h-11 flex-col items-center justify-center rounded-lg border border-nexus-border-strong bg-nexus-surface px-1 py-1.5 text-nexus-secondary transition-colors;
  flex: 1 1 6rem;
}
.gpu-presets button:hover { @apply border-nexus-accent/50 text-nexus-accent; }
.gpu-presets button[aria-pressed="true"] {
  @apply border-nexus-accent bg-nexus-accent-soft text-nexus-accent;
  box-shadow: inset 0 0 0 .5px var(--nexus-accent);
}
.gpu-presets strong { @apply font-semibold; }
.auth-row { @apply flex flex-wrap items-center justify-between gap-2; }
.auth-row .nexus-select { width: auto; max-width: 100%; }
.auth-row option { color: var(--nexus-text); background: var(--nexus-surface); }
@media (max-width: 639px), (pointer: coarse) {
  .nexus-input, .nexus-select { font-size: max(16px, var(--nexus-label-size)); }
}
</style>
