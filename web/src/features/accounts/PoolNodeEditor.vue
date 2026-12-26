<script setup lang="ts">
// 节点编辑弹窗：云端卡编辑名称与备注；自有安全外壳主机同步支持连接参数、加密凭据更新（留空不覆写）及主机公钥指纹查看与重置。
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from "vue";
import {
  AlertCircle,
  Check,
  Eye,
  EyeOff,
  FileKey2,
  Fingerprint,
  KeyRound,
  LoaderCircle,
  Pencil,
  RefreshCw,
  RotateCcw,
  ShieldCheck,
  Upload
} from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import ConfirmActionModal from "@/shared/components/ConfirmActionModal.vue";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatDateTime, formatNodeLabel, maskPrivacyText, maskSensitive } from "@/shared/utils/format";

type PoolNodeOut = components["schemas"]["PoolNodeOut"];
type UpdateNodeRequest = components["schemas"]["UpdateNodeRequest"];
type SshHostPinBody = components["schemas"]["SshHostPinBody"];
type SshHostPinResetBody = components["schemas"]["SshHostPinResetBody"];

const UNSAFE_SHELL_RE = /[\s;|&$`'"<>\\\r\n]/;
const MAX_KEY_FILE_BYTES = 64 * 1024;

const props = defineProps<{ node: PoolNodeOut; saving?: boolean }>();
const emit = defineEmits<{
  close: [];
  save: [payload: { nodeId: string; patch: UpdateNodeRequest }];
  "pin-reset": [];
}>();

const ui = useUiStore();
const isSsh = computed(() => props.node.source_type === "ssh");

const name = ref(props.node.name);
const note = ref(props.node.note || "");
const sshHost = ref(props.node.ssh_host || "");
const sshPort = ref(props.node.ssh_port || 22);
const sshUser = ref(props.node.ssh_user || "");
const initialAuthType = computed<"key" | "password">(() =>
  props.node.ssh_auth_type === "key" ? "key" : "password"
);
const sshAuthType = ref<"key" | "password">(initialAuthType.value);
const sshCredential = ref("");
const showPassword = ref(false);
const revealHostInPrivacy = ref(false);
const revealUserInPrivacy = ref(false);
const maskHostInput = computed(() => ui.privacyMask && !revealHostInPrivacy.value);
const maskUserInput = computed(() => ui.privacyMask && !revealUserInPrivacy.value);
watch(
  () => ui.privacyMask,
  (masked) => {
    if (masked) {
      revealHostInPrivacy.value = false;
      revealUserInPrivacy.value = false;
    }
  }
);
const keyFileName = ref("");
const keyFileInputRef = ref<HTMLInputElement | null>(null);

const fieldErrors = reactive({
  name: "",
  ssh_host: "",
  ssh_port: "",
  ssh_user: "",
  ssh_credential: ""
});

const pinData = ref<SshHostPinBody | null>(null);
const pinLoading = ref(false);
const pinError = ref("");
const resetConfirmOpen = ref(false);
const resettingPin = ref(false);

function syncFromNode(node: PoolNodeOut): void {
  name.value = node.name;
  note.value = node.note || "";
  sshHost.value = node.ssh_host || "";
  sshPort.value = node.ssh_port || 22;
  sshUser.value = node.ssh_user || "";
  sshAuthType.value = node.ssh_auth_type === "key" ? "key" : "password";
  sshCredential.value = "";
  showPassword.value = false;
  revealHostInPrivacy.value = false;
  revealUserInPrivacy.value = false;
  keyFileName.value = "";
  fieldErrors.name = "";
  fieldErrors.ssh_host = "";
  fieldErrors.ssh_port = "";
  fieldErrors.ssh_user = "";
  fieldErrors.ssh_credential = "";
}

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
    return "安全策略禁止使用本机回环或未指定地址（127.x / localhost / ::1 / 0.0.0.0）";
  }
  if (
    lower === "metadata.google.internal" ||
    lower === "metadata.goog" ||
    lower === "100.100.100.200" ||
    lower.startsWith("169.254.") ||
    lower.startsWith("fe80:") ||
    lower === "fd00:ec2::254"
  ) {
    return "安全策略禁止使用云元数据或链路本地地址";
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
    sshAuthType.value = "key";
    sshCredential.value = content.trim();
    keyFileName.value = file.name;
    fieldErrors.ssh_credential = "";
    ui.notify("success", "已读取本地私钥文件", ui.privacyMask ? "私钥文件名在隐私模式下已隐藏" : file.name);
  };
  reader.onerror = () => {
    fieldErrors.ssh_credential = "读取本地私钥文件失败，请检查文件权限后重试";
  };
  reader.readAsText(file, "utf-8");
}

let pinRequest: AbortController | undefined;
onBeforeUnmount(() => pinRequest?.abort());

async function loadHostPin(): Promise<void> {
  pinRequest?.abort();
  pinData.value = null;
  pinLoading.value = false;
  if (!isSsh.value) return;
  const request = pinRequest = new AbortController();
  pinLoading.value = true;
  pinError.value = "";
  try {
    const result = await apiFetch<SshHostPinBody>(
      `/api/pool/nodes/${encodeURIComponent(props.node.id)}/ssh-host-pin`,
      { signal: request.signal }
    );
    if (!request.signal.aborted) pinData.value = result;
  } catch (err) {
    if (err instanceof Error && err.name === "AbortError") return;
    if (request.signal.aborted) return;
    pinData.value = null;
    pinError.value = maskPrivacyText(
      err instanceof Error ? err.message : "查询主机公钥指纹失败",
      ui.privacyMask,
      [
        { value: props.node.name, kind: "alias" },
        { value: props.node.ssh_host, kind: "sensitive" },
        { value: props.node.ssh_user, kind: "user" }
      ]
    );
  } finally {
    if (!request.signal.aborted) pinLoading.value = false;
  }
}

async function confirmResetPin(): Promise<void> {
  if (!isSsh.value || resettingPin.value) return;
  resettingPin.value = true;
  try {
    const res = await apiFetch<SshHostPinResetBody>(
      `/api/pool/nodes/${encodeURIComponent(props.node.id)}/ssh-host-pin`,
      { method: "DELETE" }
    );
    resetConfirmOpen.value = false;
    const maskedHost = maskSensitive(res.host || props.node.ssh_host, ui.privacyMask);
    const msg = maskPrivacyText(res.message || "已重置主机公钥指纹", ui.privacyMask, [
      { value: res.host, kind: "sensitive" },
      { value: props.node.ssh_host, kind: "sensitive" },
      { value: props.node.name, kind: "alias" }
    ]);
    ui.notify("success", res.cleared ? "已重置主机公钥指纹" : "主机指纹状态已确认", `${msg}（目标：${maskedHost}）`);
    emit("pin-reset");
    await loadHostPin();
  } catch (err) {
    if (err instanceof Error && err.name === "AbortError") return;
    const detail = maskPrivacyText(err instanceof Error ? err.message : "重置主机公钥指纹失败", ui.privacyMask, [
      { value: props.node.ssh_host, kind: "sensitive" },
      { value: props.node.name, kind: "alias" }
    ]);
    ui.notify("error", "重置主机公钥指纹失败", detail);
  } finally {
    resettingPin.value = false;
  }
}

watch(
  () => props.node.id,
  () => {
    resetConfirmOpen.value = false;
    syncFromNode(props.node);
    void loadHostPin();
  }
);

onMounted(() => {
  void loadHostPin();
});

function validateForm(): boolean {
  fieldErrors.name = "";
  fieldErrors.ssh_host = "";
  fieldErrors.ssh_port = "";
  fieldErrors.ssh_user = "";
  fieldErrors.ssh_credential = "";

  let ok = true;
  if (!name.value.trim()) {
    fieldErrors.name = "节点名称不能为空";
    ok = false;
  }
  if (!isSsh.value) return ok;

  const hostTrim = sshHost.value.trim();
  const hostErr = checkHostSafety(hostTrim);
  if (hostErr) {
    fieldErrors.ssh_host = hostErr;
    ok = false;
  }
  const portNum = Math.round(Number(sshPort.value));
  if (!Number.isFinite(portNum) || portNum < 1 || portNum > 65535) {
    fieldErrors.ssh_port = "端口须在 1 ~ 65535 之间";
    ok = false;
  }
  const userTrim = sshUser.value.trim();
  if (!userTrim) {
    fieldErrors.ssh_user = "请填写登录用户名";
    ok = false;
  } else if (UNSAFE_SHELL_RE.test(userTrim)) {
    fieldErrors.ssh_user = "用户名不可包含空格或特殊控制字符";
    ok = false;
  }

  const credTrim = sshCredential.value.trim();
  if (credTrim) {
    if (sshAuthType.value === "key") {
      if (!/-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----/.test(credTrim) || !/-----END [A-Z0-9 ]*PRIVATE KEY-----/.test(credTrim)) {
        fieldErrors.ssh_credential = "私钥格式不完整，需包含完整的开头与结尾标记行";
        ok = false;
      } else if (/ENCRYPTED/.test(credTrim)) {
        fieldErrors.ssh_credential = "暂不支持带密码短语的加密私钥，请先转换为无口令私钥";
        ok = false;
      }
    }
  } else if (sshAuthType.value === "key" && initialAuthType.value !== "key") {
    fieldErrors.ssh_credential = "切换为私钥认证时，请同步粘贴或导入合法无口令私钥";
    ok = false;
  } else if (sshAuthType.value === "password" && initialAuthType.value !== "password") {
    fieldErrors.ssh_credential = "切换为口令认证时，请同步填写安全外壳登录口令";
    ok = false;
  }
  return ok;
}

function submit(): void {
  if (props.saving) return;
  if (!validateForm()) return;

  const patch: UpdateNodeRequest = {
    name: name.value.trim(),
    note: note.value.trim()
  };

  if (isSsh.value) {
    const hostTrim = sshHost.value.trim();
    const portNum = Math.round(Number(sshPort.value));
    const userTrim = sshUser.value.trim();
    const credTrim = sshCredential.value.trim();

    if (hostTrim !== (props.node.ssh_host || "").trim()) {
      patch.ssh_host = hostTrim;
    }
    if (portNum !== (props.node.ssh_port || 22)) {
      patch.ssh_port = portNum;
    }
    if (userTrim !== (props.node.ssh_user || "").trim()) {
      patch.ssh_user = userTrim;
    }
    if (sshAuthType.value !== initialAuthType.value) {
      patch.ssh_auth_type = sshAuthType.value;
    }
    if (credTrim) {
      patch.ssh_auth_type = sshAuthType.value;
      patch.ssh_credential = credTrim;
    }
  }

  emit("save", { nodeId: props.node.id, patch });
}
</script>

<template>
  <ModalDialog
    :open="true"
    :title="isSsh ? '编辑自有主机配置与安全指纹' : '编辑节点名称与备注'"
    :subtitle="isSsh ? '可更新主机连接参数与加密凭据（留空不覆写），并查看或重置已钉扎的主机公钥指纹。' : '修改显示名称，不影响正在运行的模型。'"
    :busy="saving || resettingPin"
    :size="isSsh ? 'lg' : 'sm'"
    @update:open="(v) => { if (!v) emit('close'); }"
  >
    <template #icon><Pencil class="h-4 w-4" /></template>

    <form novalidate class="space-y-4 text-sm" @submit.prevent="submit">
      <div class="grid gap-3" :class="isSsh ? 'sm:grid-cols-2' : ''">
        <div>
          <label for="gpu-label" class="font-semibold text-nexus-text">节点展示名称</label>
          <input
            id="gpu-label"
            v-model="name"
            type="text"
            required
            maxlength="64"
            class="nexus-input mt-1.5"
            :aria-invalid="Boolean(fieldErrors.name)"
            placeholder="例如：美西主力 A100 节点"
            @input="fieldErrors.name = ''"
          />
          <p v-if="fieldErrors.name" role="alert" class="mt-1 text-xs text-rose-700 dark:text-rose-300">{{ fieldErrors.name }}</p>
        </div>

        <div v-if="isSsh">
          <div class="flex flex-wrap items-center justify-between">
            <label for="gpu-note" class="font-semibold text-nexus-text">节点备注（可选）</label>
            <span class="num-tabular text-xs text-nexus-muted">{{ note.length }} / 240</span>
          </div>
          <input
            id="gpu-note"
            v-model="note"
            type="text"
            maxlength="240"
            class="nexus-input mt-1.5"
            placeholder="记录承载的模型、机房位置或线路说明"
          />
        </div>
      </div>

      <div v-if="!isSsh">
        <div class="flex flex-wrap items-center justify-between">
          <label for="gpu-note" class="font-semibold text-nexus-text">节点备注（可选）</label>
          <span class="num-tabular text-xs text-nexus-muted">{{ note.length }} / 240</span>
        </div>
        <textarea
          id="gpu-note"
          v-model="note"
          rows="3"
          maxlength="240"
          class="nexus-input mt-1.5 resize-y"
          placeholder="记录承载的模型、到期提醒或网络线路说明"
        />
      </div>

      <template v-if="isSsh">
        <section class="space-y-3 rounded-xl border border-nexus-border bg-nexus-elevated/40 p-3.5" aria-labelledby="edit-ssh-conn-title">
          <h4 id="edit-ssh-conn-title" class="flex items-center gap-1.5 text-xs font-semibold text-nexus-text">
            <KeyRound class="h-4 w-4 text-nexus-accent" aria-hidden="true" />
            安全外壳连接与凭据更新
          </h4>

          <div class="grid grid-cols-2 gap-3 sm:grid-cols-4">
            <div class="col-span-2">
              <div class="flex items-center justify-between gap-2">
                <label for="edit-ssh-host" class="block text-xs font-semibold text-nexus-secondary">主机地址</label>
                <button
                  v-if="ui.privacyMask"
                  type="button"
                  class="inline-flex items-center gap-1 text-[11px] text-nexus-accent hover:underline"
                  @click="revealHostInPrivacy = !revealHostInPrivacy"
                >
                  <EyeOff v-if="revealHostInPrivacy" class="h-3 w-3" aria-hidden="true" />
                  <Eye v-else class="h-3 w-3" aria-hidden="true" />
                  {{ revealHostInPrivacy ? "隐藏" : "临时显示" }}
                </button>
              </div>
              <input
                id="edit-ssh-host"
                v-model="sshHost"
                :type="maskHostInput ? 'password' : 'text'"
                autocomplete="off"
                autocapitalize="off"
                spellcheck="false"
                :aria-invalid="Boolean(fieldErrors.ssh_host)"
                placeholder="例如：192.168.1.50 或 gpu.example.com"
                class="nexus-input mt-1 font-mono"
                @input="fieldErrors.ssh_host = ''"
              />
              <p v-if="fieldErrors.ssh_host" role="alert" class="mt-1 text-xs text-rose-700 dark:text-rose-300">{{ fieldErrors.ssh_host }}</p>
            </div>
            <div>
              <label for="edit-ssh-port" class="block text-xs font-semibold text-nexus-secondary">端口</label>
              <input
                id="edit-ssh-port"
                v-model.number="sshPort"
                type="number"
                inputmode="numeric"
                min="1"
                max="65535"
                :aria-invalid="Boolean(fieldErrors.ssh_port)"
                class="nexus-input mt-1 num-tabular"
                @input="fieldErrors.ssh_port = ''"
              />
              <p v-if="fieldErrors.ssh_port" role="alert" class="mt-1 text-xs text-rose-700 dark:text-rose-300">{{ fieldErrors.ssh_port }}</p>
            </div>
            <div>
              <div class="flex items-center justify-between gap-1">
                <label for="edit-ssh-user" class="block text-xs font-semibold text-nexus-secondary">登录用户名</label>
                <button
                  v-if="ui.privacyMask"
                  type="button"
                  class="inline-flex items-center gap-0.5 text-[11px] text-nexus-accent hover:underline"
                  @click="revealUserInPrivacy = !revealUserInPrivacy"
                >
                  <EyeOff v-if="revealUserInPrivacy" class="h-3 w-3" aria-hidden="true" />
                  <Eye v-else class="h-3 w-3" aria-hidden="true" />
                  {{ revealUserInPrivacy ? "隐藏" : "显示" }}
                </button>
              </div>
              <input
                id="edit-ssh-user"
                v-model="sshUser"
                :type="maskUserInput ? 'password' : 'text'"
                autocomplete="off"
                autocapitalize="off"
                spellcheck="false"
                :aria-invalid="Boolean(fieldErrors.ssh_user)"
                class="nexus-input mt-1 font-mono"
                @input="fieldErrors.ssh_user = ''"
              />
              <p v-if="fieldErrors.ssh_user" role="alert" class="mt-1 text-xs text-rose-700 dark:text-rose-300">{{ fieldErrors.ssh_user }}</p>
            </div>
          </div>

          <div class="flex flex-wrap items-center justify-between gap-2">
            <div class="flex flex-wrap items-center gap-2">
              <label for="edit-ssh-auth" class="text-xs font-semibold text-nexus-secondary">认证方式</label>
              <select
                id="edit-ssh-auth"
                v-model="sshAuthType"
                class="nexus-select"
                @change="fieldErrors.ssh_credential = ''"
              >
                <option value="key">私钥认证（推荐）</option>
                <option value="password">口令认证</option>
              </select>
            </div>
            <div v-if="sshAuthType === 'key'" class="flex min-w-0 flex-wrap items-center gap-2">
              <input
                ref="keyFileInputRef"
                type="file"
                accept=".pem,.key,.ppk,.txt,id_rsa,id_ed25519,id_ecdsa"
                class="hidden"
                @change="handleKeyFileSelect"
              />
              <span v-if="keyFileName" role="status" class="inline-flex items-center gap-1 text-xs text-emerald-700 dark:text-emerald-300">
                <FileKey2 class="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
                <span>{{ ui.privacyMask ? "已读取本地私钥" : keyFileName }}</span>
              </span>
              <button type="button" class="nexus-btn-secondary text-xs" @click="keyFileInputRef?.click()">
                <Upload class="h-3.5 w-3.5 text-nexus-accent" aria-hidden="true" />
                读取本地私钥
              </button>
            </div>
          </div>

          <div>
            <label for="edit-ssh-credential" class="block text-xs font-semibold text-nexus-secondary">
              {{ sshAuthType === "key" ? "更新私钥内容（留空则保持原有凭据不变）" : "更新登录口令（留空则保持原有凭据不变）" }}
            </label>
            <textarea
              v-if="sshAuthType === 'key'"
              id="edit-ssh-credential"
              v-model="sshCredential"
              rows="3"
              spellcheck="false"
              autocapitalize="off"
              autocomplete="off"
              :aria-invalid="Boolean(fieldErrors.ssh_credential)"
              :placeholder="node.has_ssh_credential ? '已加密保存原凭据；不修改请留空，填写新私钥将加密覆写' : '粘贴完整无口令私钥文本'"
              class="nexus-input mt-1.5 block resize-y font-mono text-xs"
              @input="fieldErrors.ssh_credential = ''"
            />
            <div v-else class="relative mt-1.5">
              <input
                id="edit-ssh-credential"
                v-model="sshCredential"
                :type="showPassword ? 'text' : 'password'"
                autocomplete="new-password"
                :aria-invalid="Boolean(fieldErrors.ssh_credential)"
                :placeholder="node.has_ssh_credential ? '已加密保存原口令；不修改请留空' : '输入安全外壳登录口令'"
                class="nexus-input pr-12"
                @input="fieldErrors.ssh_credential = ''"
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
            <p v-if="fieldErrors.ssh_credential" role="alert" class="mt-1 text-xs text-rose-700 dark:text-rose-300">{{ fieldErrors.ssh_credential }}</p>
            <p class="mt-1.5 flex items-start gap-1.5 text-xs text-nexus-muted">
              <ShieldCheck class="mt-0.5 h-3.5 w-3.5 shrink-0 text-emerald-700 dark:text-emerald-300" aria-hidden="true" />
              <span>凭据字段留空时不会覆写既有加密凭据；修改主机或凭据后会自动失效旧隧道并按新配置重连。</span>
            </p>
          </div>
        </section>

        <section class="space-y-2.5 rounded-xl border border-nexus-border bg-nexus-elevated/40 p-3.5" aria-labelledby="edit-ssh-pin-title">
          <div class="flex flex-wrap items-center justify-between gap-2">
            <h4 id="edit-ssh-pin-title" class="flex items-center gap-1.5 text-xs font-semibold text-nexus-text">
              <Fingerprint class="h-4 w-4 text-nexus-accent" aria-hidden="true" />
              主机公钥指纹（首次信任钉扎）
            </h4>
            <div class="flex flex-wrap items-center gap-1.5">
              <button
                type="button"
                class="nexus-btn-secondary text-xs"
                :disabled="pinLoading || resettingPin"
                @click="void loadHostPin()"
              >
                <RefreshCw class="h-3.5 w-3.5" :class="{ 'motion-safe:animate-spin': pinLoading }" aria-hidden="true" />
                刷新指纹
              </button>
              <button
                type="button"
                class="nexus-btn-danger text-xs"
                :disabled="pinLoading || resettingPin"
                @click="resetConfirmOpen = true"
              >
                <RotateCcw class="h-3.5 w-3.5" aria-hidden="true" />
                重置主机指纹
              </button>
            </div>
          </div>

          <div v-if="pinLoading && !pinData" class="flex items-center gap-2 text-xs text-nexus-muted">
            <LoaderCircle class="h-3.5 w-3.5 motion-safe:animate-spin" aria-hidden="true" />
            正在读取已钉扎的主机公钥指纹…
          </div>

          <div v-else-if="pinError" role="alert" class="flex items-start gap-2 rounded-lg border border-rose-500/30 bg-rose-500/10 p-2.5 text-xs text-rose-700 dark:text-rose-300">
            <AlertCircle class="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden="true" />
            <span>{{ pinError }}</span>
          </div>

          <div v-else-if="pinData?.pinned" class="space-y-1.5 rounded-lg border border-nexus-border bg-nexus-surface/80 p-2.5 text-xs">
            <div class="flex flex-wrap items-center justify-between gap-2">
              <span class="text-nexus-muted">目标地址</span>
              <code class="font-mono text-nexus-text">{{ maskSensitive(pinData.host, ui.privacyMask) }}</code>
            </div>
            <div class="flex flex-wrap items-center justify-between gap-2">
              <span class="text-nexus-muted">公钥算法</span>
              <code class="font-mono text-nexus-text">{{ pinData.key_type || "未知" }}</code>
            </div>
            <div class="flex flex-wrap items-center justify-between gap-2">
              <span class="text-nexus-muted">公钥指纹</span>
              <code class="break-all font-mono text-nexus-text">{{ ui.privacyMask ? maskSensitive(pinData.fingerprint, true, 10, 6) : (pinData.fingerprint || "--") }}</code>
            </div>
            <div class="flex flex-wrap items-center justify-between gap-2">
              <span class="text-nexus-muted">首次钉扎时间</span>
              <span class="num-tabular text-nexus-secondary">{{ formatDateTime(pinData.pinned_at) }}</span>
            </div>
          </div>

          <p v-else class="rounded-lg border border-nexus-border bg-nexus-surface/70 p-2.5 text-xs text-nexus-muted">
            当前主机（{{ maskSensitive(pinData?.host || `${props.node.ssh_host || ""}:${props.node.ssh_port || 22}`, ui.privacyMask) }}）尚未钉扎历史公钥指纹，下次连通时将自动执行首次信任钉扎。
          </p>

          <p class="text-xs leading-relaxed text-nexus-muted">
            仅在目标宿主机重装系统、轮换安全外壳主机密钥或切换密钥算法后执行重置；若未操作主机却提示指纹冲突，请先排查网络劫持风险。
          </p>
        </section>
      </template>

      <div class="flex flex-wrap justify-end gap-2 border-t border-nexus-border pt-4">
        <button type="button" :disabled="saving" class="nexus-btn-secondary max-sm:min-h-11 max-sm:flex-1" @click="emit('close')">取消</button>
        <button type="submit" :disabled="saving" class="nexus-btn-primary max-sm:min-h-11 max-sm:flex-1">
          <Check class="h-4 w-4" />{{ saving ? "保存中..." : "保存更改" }}
        </button>
      </div>
    </form>

    <ConfirmActionModal
      :open="resetConfirmOpen"
      title="确认重置主机公钥指纹"
      :description="`确定清除自有主机「${formatNodeLabel(props.node, ui.privacyMask)}」（${maskSensitive(pinData?.host || `${props.node.ssh_host || ''}:${props.node.ssh_port || 22}`, ui.privacyMask)}）的历史公钥指纹？`"
      :bullets="[
        '将立即清除已钉扎的主机公钥并断开该节点既有连接隧道。',
        '下次探活、重新启用或打开远端工作台时，系统会按新主机公钥重新建立首次信任。',
        '请先人工核实目标主机确实发生过重装系统或密钥轮换。'
      ]"
      tone="danger"
      require-check-text="我已核实目标主机身份，确认清除历史主机公钥指纹"
      confirm-label="确认重置指纹"
      cancel-label="取消"
      :loading="resettingPin"
      @update:open="(v) => { if (!v) resetConfirmOpen = false; }"
      @confirm="void confirmResetPin()"
    />
  </ModalDialog>
</template>
