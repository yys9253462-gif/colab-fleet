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
  Server,
  ShieldCheck,
  Upload
} from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import { useUiStore } from "@/shared/stores/uiStore";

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
      ui.notify("info", "已自动拆解连接命令", `${form.ssh_user}@${form.ssh_host}:${form.ssh_port}`);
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
    ui.notify("info", "已自动识别主机、用户与端口", `${form.ssh_user}@${form.ssh_host}:${form.ssh_port}`);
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
    ui.notify("success", "已读取本地私钥文件", file.name);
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

const createMutation = useMutation({
  mutationFn: async () => {
    const firstInvalid = validateAllFields();
    if (firstInvalid) {
      formError.value = fieldErrors[firstInvalid];
      await nextTick();
      document.getElementById(`ssh-field-${firstInvalid}`)?.scrollIntoView({
        behavior: "smooth",
        block: "center"
      });
      throw new Error(fieldErrors[firstInvalid]);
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
    const msg = err instanceof Error ? err.message : "纳管自有主机失败";
    formError.value = msg;
    ui.notify("error", "纳管自有主机失败", msg);
  }
});
</script>

<template>
  <ModalDialog
    :open="open"
    title="纳管自有安全外壳显卡机"
    subtitle="将家庭或机房自有显卡服务器接入统一调度池，零计算单元扣费"
    size="lg"
    :busy="createMutation.isPending.value"
    @update:open="emit('update:open', $event)"
  >
    <template #icon>
      <div class="flex h-7 w-7 items-center justify-center rounded-lg bg-indigo-500/12 text-indigo-600 dark:text-indigo-400">
        <Server class="h-4 w-4" />
      </div>
    </template>

    <div
      class="mb-3.5 flex items-start gap-2 rounded-xl border border-sky-500/25 bg-sky-500/8 px-3 py-2 text-[11px] leading-relaxed text-sky-700 dark:text-sky-300 sm:px-3.5 sm:py-2.5 sm:text-xs"
    >
      <Info class="mt-0.5 h-4 w-4 shrink-0" />
      <span>
        支持直接粘贴 <code class="font-mono">ubuntu@主机:2222</code> 自动拆填；支持私网局域网显卡机，自动拦截本机回环与云元数据地址。
      </span>
    </div>

    <div
      v-if="formError"
      role="alert"
      class="mb-3.5 flex items-start gap-2 rounded-xl border border-rose-500/40 bg-rose-500/10 px-3.5 py-2.5 text-xs text-rose-700 dark:text-rose-300"
    >
      <AlertCircle class="mt-0.5 h-4 w-4 shrink-0" />
      <span>{{ formError }}</span>
    </div>

    <form id="ssh-node-form" class="space-y-3 text-xs sm:space-y-3.5" novalidate @submit.prevent="createMutation.mutate()">
      <!-- 常见自有显卡一键快选预设 -->
      <div class="space-y-1.5">
        <div class="flex items-center gap-1.5 text-[11px] font-medium text-nexus-muted">
          <Cpu class="h-3.5 w-3.5 text-indigo-500" />
          <span>常见自有显卡快选（一键联动型号与显存）</span>
        </div>
        <div class="flex flex-wrap gap-1.5">
          <button
            v-for="preset in GPU_PRESETS"
            :key="preset.gpuType"
            type="button"
            class="min-h-[32px] rounded-lg border px-2.5 py-1 text-[11px] font-medium transition sm:min-h-0"
            :class="
              form.gpu_type === preset.gpuType
                ? 'border-indigo-500/50 bg-indigo-500/12 text-indigo-700 dark:text-indigo-300'
                : 'border-nexus-border bg-nexus-elevated/60 text-nexus-muted hover:border-indigo-500/35 hover:text-nexus-text'
            "
            @click="applyGpuPreset(preset)"
          >
            {{ preset.label }}
          </button>
        </div>
      </div>

      <div class="grid gap-3 sm:grid-cols-2">
        <div id="ssh-field-name">
          <label class="mb-1 block font-medium text-nexus-muted">节点名称 <span class="text-rose-500">*</span></label>
          <input
            v-model="form.name"
            type="text"
            placeholder="例如：工作室双卡 4090 主机"
            class="nexus-input"
            :class="fieldErrors.name ? 'border-rose-500/70 focus:border-rose-500 focus:ring-rose-500/20' : ''"
            @input="fieldErrors.name = ''; formError = ''"
          />
          <p v-if="fieldErrors.name" role="alert" class="mt-1 text-[11px] text-rose-600 dark:text-rose-400">
            {{ fieldErrors.name }}
          </p>
        </div>
        <div>
          <label class="mb-1 block font-medium text-nexus-muted">显卡型号</label>
          <input
            v-model="form.gpu_type"
            type="text"
            placeholder="例如：RTX-4090-24GB / H100-80GB"
            class="nexus-input font-mono"
          />
        </div>
      </div>

      <!-- 主机地址 + 手机紧凑双列端口与登录用户 -->
      <div class="grid grid-cols-2 gap-3 sm:grid-cols-4">
        <div id="ssh-field-ssh_host" class="col-span-2">
          <label class="mb-1 block font-medium text-nexus-muted">主机地址（可贴 user@host:port）<span class="text-rose-500">*</span></label>
          <input
            v-model="form.ssh_host"
            type="text"
            placeholder="192.168.1.50 或 gpu.example.com"
            class="nexus-input font-mono"
            :class="fieldErrors.ssh_host ? 'border-rose-500/70 focus:border-rose-500 focus:ring-rose-500/20' : ''"
            @paste="handleHostPaste"
            @blur="handleHostBlur"
            @input="fieldErrors.ssh_host = ''; formError = ''"
          />
          <p v-if="fieldErrors.ssh_host" role="alert" class="mt-1 text-[11px] text-rose-600 dark:text-rose-400">
            {{ fieldErrors.ssh_host }}
          </p>
        </div>
        <div id="ssh-field-ssh_port">
          <label class="mb-1 block font-medium text-nexus-muted">端口</label>
          <input
            v-model.number="form.ssh_port"
            type="number"
            min="1"
            max="65535"
            class="nexus-input font-mono num-tabular"
            :class="fieldErrors.ssh_port ? 'border-rose-500/70 focus:border-rose-500 focus:ring-rose-500/20' : ''"
            @input="fieldErrors.ssh_port = ''; formError = ''"
          />
          <p v-if="fieldErrors.ssh_port" role="alert" class="mt-1 text-[11px] text-rose-600 dark:text-rose-400">
            {{ fieldErrors.ssh_port }}
          </p>
        </div>
        <div id="ssh-field-ssh_user">
          <label class="mb-1 block font-medium text-nexus-muted">登录用户 <span class="text-rose-500">*</span></label>
          <input
            v-model="form.ssh_user"
            type="text"
            class="nexus-input font-mono"
            :class="fieldErrors.ssh_user ? 'border-rose-500/70 focus:border-rose-500 focus:ring-rose-500/20' : ''"
            @input="fieldErrors.ssh_user = ''; formError = ''"
          />
          <p v-if="fieldErrors.ssh_user" role="alert" class="mt-1 text-[11px] text-rose-600 dark:text-rose-400">
            {{ fieldErrors.ssh_user }}
          </p>
        </div>
      </div>

      <!-- 手机紧凑双列显存/磁盘 + 认证方式 -->
      <div class="grid grid-cols-2 gap-3 sm:grid-cols-3">
        <div>
          <label class="mb-1 block font-medium text-nexus-muted">总显存（GB）</label>
          <input v-model.number="form.vram_total_gb" type="number" min="1" class="nexus-input font-mono num-tabular" />
        </div>
        <div>
          <label class="mb-1 block font-medium text-nexus-muted">可用磁盘（GB）</label>
          <input v-model.number="form.disk_total_gb" type="number" min="10" class="nexus-input font-mono num-tabular" />
        </div>
        <div class="col-span-2 sm:col-span-1">
          <label class="mb-1 block font-medium text-nexus-muted">认证方式</label>
          <select v-model="form.ssh_auth_type" class="nexus-select" @change="fieldErrors.ssh_credential = ''">
            <option value="key">私钥认证（推荐）</option>
            <option value="password">口令认证</option>
          </select>
        </div>
      </div>

      <div id="ssh-field-ssh_credential">
        <div class="mb-1 flex flex-wrap items-center justify-between gap-2">
          <label class="font-medium text-nexus-muted">
            {{ form.ssh_auth_type === "key" ? "私钥内容（无口令标准私钥）" : "登录口令" }}
            <span class="text-rose-500">*</span>
          </label>
          <div v-if="form.ssh_auth_type === 'key'" class="flex items-center gap-1.5">
            <input
              ref="keyFileInputRef"
              type="file"
              accept=".pem,.key,.ppk,.txt,id_rsa,id_ed25519,id_ecdsa"
              class="hidden"
              @change="handleKeyFileSelect"
            />
            <span v-if="keyFileName" class="inline-flex items-center gap-1 font-mono text-[10px] text-emerald-600 dark:text-emerald-400">
              <FileKey2 class="h-3 w-3" />
              {{ keyFileName }}
            </span>
            <button
              type="button"
              class="inline-flex min-h-[30px] items-center gap-1 rounded-lg border border-nexus-border bg-nexus-elevated px-2.5 py-1 text-[11px] font-medium text-nexus-text transition hover:border-indigo-500/40"
              @click="keyFileInputRef?.click()"
            >
              <Upload class="h-3 w-3 text-indigo-500" />
              读取本地私钥 (.pem/.key)
            </button>
          </div>
        </div>
        <textarea
          v-if="form.ssh_auth_type === 'key'"
          v-model="form.ssh_credential"
          rows="4"
          placeholder="粘贴以 -----BEGIN OPENSSH PRIVATE KEY----- 开头的完整私钥文本，或点击右上角读取本地私钥文件"
          class="nexus-input p-3 font-mono text-[11px]"
          :class="fieldErrors.ssh_credential ? 'border-rose-500/70 focus:border-rose-500 focus:ring-rose-500/20' : ''"
          @input="fieldErrors.ssh_credential = ''; formError = ''"
        />
        <div v-else class="relative">
          <input
            v-model="form.ssh_credential"
            :type="showPassword ? 'text' : 'password'"
            autocomplete="new-password"
            placeholder="输入安全外壳登录口令"
            class="nexus-input pr-10"
            :class="fieldErrors.ssh_credential ? 'border-rose-500/70 focus:border-rose-500 focus:ring-rose-500/20' : ''"
            @input="fieldErrors.ssh_credential = ''; formError = ''"
          />
          <button
            type="button"
            class="absolute right-1.5 top-1/2 inline-flex h-8 w-8 -translate-y-1/2 items-center justify-center rounded-lg text-nexus-muted transition hover:bg-nexus-elevated hover:text-nexus-text"
            :aria-label="showPassword ? '隐藏口令' : '显示口令'"
            @click="showPassword = !showPassword"
          >
            <EyeOff v-if="showPassword" class="h-3.5 w-3.5" />
            <Eye v-else class="h-3.5 w-3.5" />
          </button>
        </div>
        <p v-if="fieldErrors.ssh_credential" role="alert" class="mt-1 text-[11px] text-rose-600 dark:text-rose-400">
          {{ fieldErrors.ssh_credential }}
        </p>
      </div>

      <div>
        <label class="mb-1 block font-medium text-nexus-muted">备注（可选）</label>
        <input v-model="form.note" type="text" placeholder="例如：局域网千兆直连" class="nexus-input" />
      </div>

      <div class="flex items-center gap-2 text-[11px] text-nexus-muted">
        <ShieldCheck class="h-3.5 w-3.5 shrink-0 text-emerald-500" />
        <span>私钥与口令经本地主密钥加密存储，界面永不回显明文</span>
      </div>
    </form>

    <template #footer>
      <button type="button" class="nexus-btn-secondary min-h-[38px] sm:min-h-0" @click="emit('update:open', false)">
        取消
      </button>
      <button
        type="submit"
        form="ssh-node-form"
        :disabled="createMutation.isPending.value"
        class="nexus-btn-primary min-h-[38px] sm:min-h-0"
      >
        {{ createMutation.isPending.value ? "纳管中..." : "确认纳管主机" }}
      </button>
    </template>
  </ModalDialog>
</template>
