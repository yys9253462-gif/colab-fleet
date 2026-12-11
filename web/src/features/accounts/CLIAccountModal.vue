<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from "vue";
import { CheckCircle2, ExternalLink, KeyRound, RefreshCw, RotateCcw, Terminal } from "lucide-vue-next";
import { apiFetch, ApiError } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import CopyButton from "@/shared/components/CopyButton.vue";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatDateTime } from "@/shared/utils/format";
import { currentLoginMarker, loginChangedEvent } from "@/shared/utils/pendingOAuth";

type Environment = components["schemas"]["CLIEnvironmentStart"];
type Completion = components["schemas"]["CLIEnvironmentCompletion"];
type Status = components["schemas"]["CLIEnvironmentStatus"];
type WebLoginStart = components["schemas"]["CLIWebLoginStart"];
type WebLoginCancel = components["schemas"]["CLIWebLoginCancelResult"];

interface Draft {
  environment_id: string;
  expires_at: string;
  alias: string;
  login: string;
  commandStyle: "service" | "path";
}

const props = defineProps<{ open: boolean; autoResume: boolean }>();
const emit = defineEmits<{ (e: "update:open", open: boolean): void; (e: "completed"): void }>();
const ui = useUiStore();

const draftKey = "nexus_v2_pending_cli_environment";
const checkedRevisionKey = "nexus_v2_cli_checked_revision";
const environmentPattern = /^cli-[a-f0-9]{32}$/;

const alias = ref("");
const environment = ref<Environment | null>(null);
const authUrl = ref("");
const authCode = ref("");
const busy = ref(false);
const restarting = ref(false);
const waitingForLink = ref(false);
const closeLocked = computed(() => busy.value && !waitingForLink.value);
const feedback = ref("");
const feedbackTone = ref<"info" | "warn">("warn");
const statusError = ref("");
const showTerminalFallback = ref(false);

let expiryTimer: number | undefined;
let request: AbortController | undefined;

function finishRequest(controller: AbortController): void {
  if (request !== controller) return;
  request = undefined;
  busy.value = false;
  restarting.value = false;
  waitingForLink.value = false;
}

function stopWaiting(): void {
  const controller = request;
  if (!controller) return;
  controller.abort();
  finishRequest(controller);
}

function changeOpen(open: boolean): void {
  if (!open) {
    if (closeLocked.value) return;
    stopWaiting();
  }
  emit("update:open", open);
}

// 严格二次校验谷歌官方开放授权链接，防止非官方域名被渲染为可点击外链。
function officialCLIAuthLink(raw: unknown): string | undefined {
  if (typeof raw !== "string") return undefined;
  try {
    const parsed = new URL(raw.trim());
    if (parsed.protocol !== "https:" || parsed.hostname.toLowerCase() !== "accounts.google.com") return undefined;
    if (parsed.username || parsed.password || parsed.hash) return undefined;
    if (parsed.pathname !== "/o/oauth2/auth" && parsed.pathname !== "/o/oauth2/v2/auth") return undefined;
    const q = parsed.searchParams;
    if (q.get("response_type") !== "code" || !q.get("client_id") || !q.get("scope") || !q.get("redirect_uri")) {
      return undefined;
    }
    const redirect = new URL(q.get("redirect_uri")!);
    const isLoopback = ["127.0.0.1", "[::1]", "localhost"].includes(redirect.hostname.toLowerCase());
    if ((redirect.protocol !== "https:" && !(redirect.protocol === "http:" && isLoopback))
      || redirect.username || redirect.password || redirect.hash) {
      return undefined;
    }
    for (const forbidden of ["code", "state", "error", "access_token", "refresh_token", "id_token", "client_secret"]) {
      if (redirect.searchParams.has(forbidden)) return undefined;
    }
    return parsed.href;
  } catch {
    return undefined;
  }
}

const safeAuthUrl = computed(() => officialCLIAuthLink(authUrl.value) ?? "");

function loginCommand(id: string, style: Draft["commandStyle"]): string {
  const binary = style === "service" ? "cd /opt/colab-nexus-v2 && sudo -u colab-nexus ./colab-nexus" : "colab-nexus";
  return `${binary} cli-login --environment ${id}`;
}

function setMessage(text: string, tone: "info" | "warn" = "warn"): void {
  feedback.value = text;
  feedbackTone.value = tone;
}

function clearEnvironment(expectedId?: string): void {
  window.clearTimeout(expiryTimer);
  expiryTimer = undefined;
  environment.value = null;
  authUrl.value = "";
  authCode.value = "";
  showTerminalFallback.value = false;
  if (expectedId) {
    const stored = localStorage.getItem(draftKey);
    try {
      if (stored && JSON.parse(stored)?.environment_id !== expectedId) return;
    } catch { /* 无效草稿直接清理 */ }
  }
  localStorage.removeItem(draftKey);
  sessionStorage.removeItem(checkedRevisionKey);
}

function setEnvironment(data: Environment): void {
  environment.value = data;
  window.clearTimeout(expiryTimer);
  expiryTimer = window.setTimeout(() => {
    clearEnvironment(data.environment_id);
    setMessage("本次原生授权环境已过期，请重新输入别名获取新的授权链接。");
  }, Math.max(0, Date.parse(data.expires_at) - Date.now()));
}

function reportCompletion(id: string, status: string, message?: string): void {
  clearEnvironment(id);
  ui.notify(
    status === "registered" ? "success" : "info",
    message || (status === "registered" ? "原生命令行授权账号已添加" : "该谷歌账号已在账号池中")
  );
  emit("completed");
  emit("update:open", false);
}

async function startWebLogin(envId: string, forceRestart: boolean, controller: AbortController, login: string): Promise<void> {
  const res = await apiFetch<WebLoginStart>(
    `/api/accounts/cli/environments/${encodeURIComponent(envId)}/login/start`,
    { method: "POST", body: { force_restart: forceRestart }, signal: controller.signal }
  );
  if (controller.signal.aborted || currentLoginMarker() !== login || environment.value?.environment_id !== envId) return;

  if (res.status === "registered" || res.status === "already_registered") {
    reportCompletion(envId, res.status, res.message);
    return;
  }
  const validated = officialCLIAuthLink(res.auth_url);
  if (!validated) {
    throw new Error("服务器未返回通过安全校验的谷歌官方授权链接，请重试。");
  }
  authUrl.value = validated;
  if (forceRestart) {
    authCode.value = "";
    setMessage("已为您生成全新的谷歌官方授权链接，请使用新链接完成授权。", "info");
  }
}

function restore(): void {
  setMessage("");
  statusError.value = "";
  alias.value = "";
  environment.value = null;
  authUrl.value = "";
  authCode.value = "";
  showTerminalFallback.value = false;
  window.clearTimeout(expiryTimer);

  const stored = localStorage.getItem(draftKey);
  if (!stored) return;
  let draft: Draft;
  try {
    draft = JSON.parse(stored);
  } catch {
    clearEnvironment();
    return;
  }
  if (!draft || draft.login !== currentLoginMarker() || !environmentPattern.test(draft.environment_id)
    || typeof draft.alias !== "string" || !["service", "path"].includes(draft.commandStyle)
    || !Number.isFinite(Date.parse(draft.expires_at))) {
    clearEnvironment();
    return;
  }
  alias.value = draft.alias;
  if (Date.parse(draft.expires_at) <= Date.now()) {
    clearEnvironment();
    setMessage("上次的授权环境已过期，请重新获取官方授权链接。");
    return;
  }
  setEnvironment({
    environment_id: draft.environment_id,
    expires_at: draft.expires_at,
    terminal_command: loginCommand(draft.environment_id, draft.commandStyle)
  });
  void resumeActiveLink(draft.environment_id);
}

async function resumeActiveLink(envId: string): Promise<void> {
  if (busy.value || restarting.value) return;
  const login = currentLoginMarker();
  busy.value = true;
  waitingForLink.value = true;
  const controller = new AbortController();
  request = controller;
  try {
    await startWebLogin(envId, false, controller, login);
  } catch (err) {
    if (controller.signal.aborted || currentLoginMarker() !== login) return;
    if (err instanceof ApiError && ([404, 410].includes(err.status)
      || (err.status === 409 && err.message.includes("已过期")))) {
      clearEnvironment(envId);
    }
    setMessage(err instanceof Error ? err.message : "暂时未能恢复官方授权链接，请点击重新生成。");
  } finally {
    finishRequest(controller);
  }
}

function closeForLoginChange(): void {
  stopWaiting();
  clearEnvironment();
  alias.value = "";
  setMessage("");
  emit("update:open", false);
}

function syncPending(event: StorageEvent): void {
  if (event.key === draftKey && props.open && !busy.value) restore();
}

async function handleRegenerateLink(): Promise<void> {
  const pending = environment.value;
  if (!pending || busy.value || restarting.value) return;
  if (Date.parse(pending.expires_at) <= Date.now()) {
    clearEnvironment(pending.environment_id);
    setMessage("本次原生授权环境已过期，请重新输入别名获取新链接。");
    return;
  }
  const login = currentLoginMarker();
  restarting.value = true;
  setMessage("");
  const controller = new AbortController();
  request = controller;
  try {
    await startWebLogin(pending.environment_id, true, controller, login);
  } catch (err) {
    if (controller.signal.aborted || currentLoginMarker() !== login) return;
    if (err instanceof ApiError && ([404, 410].includes(err.status)
      || (err.status === 409 && err.message.includes("已过期")))) {
      clearEnvironment(pending.environment_id);
    }
    setMessage(err instanceof Error ? err.message : "重新生成授权链接失败，请重试。");
  } finally {
    finishRequest(controller);
  }
}

async function releaseWebLogin(action: "reset" | "terminal"): Promise<void> {
  const pending = environment.value;
  if (!pending || busy.value || restarting.value) return;
  const login = currentLoginMarker();
  const controller = new AbortController();
  request = controller;
  busy.value = true;
  setMessage("");
  try {
    const result = await apiFetch<WebLoginCancel>(
      `/api/accounts/cli/environments/${encodeURIComponent(pending.environment_id)}/login`,
      { method: "DELETE", signal: controller.signal }
    );
    if (controller.signal.aborted || currentLoginMarker() !== login || environment.value?.environment_id !== pending.environment_id) return;
    if (!result.ok) throw new Error(result.message || "暂未确认释放网页授权，请重试。");
    if (action === "reset") {
      clearEnvironment(pending.environment_id);
    } else {
      authUrl.value = "";
      authCode.value = "";
      setMessage("已释放网页托管链接，您现在可以直接在服务器终端运行上方命令完成登录。", "info");
    }
  } catch (err) {
    if (controller.signal.aborted || currentLoginMarker() !== login || environment.value?.environment_id !== pending.environment_id) return;
    setMessage(err instanceof Error ? err.message : "暂未确认释放网页授权，请重试。");
  } finally {
    finishRequest(controller);
  }
}

async function handleManualComplete(): Promise<void> {
  const pending = environment.value;
  if (!pending || busy.value || restarting.value) return;
  const login = currentLoginMarker();
  busy.value = true;
  setMessage("");
  const controller = new AbortController();
  request = controller;
  try {
    const result = await apiFetch<Completion>(
      `/api/accounts/cli/environments/${encodeURIComponent(pending.environment_id)}/complete`,
      { method: "POST", signal: controller.signal }
    );
    if (controller.signal.aborted || currentLoginMarker() !== login || environment.value?.environment_id !== pending.environment_id) return;
    if (result.status === "login_required") {
      setMessage(result.message || "尚未检测到已完成授权，请先完成谷歌授权后再核验。");
      return;
    }
    if (result.status !== "registered" && result.status !== "already_registered") {
      throw new Error("无法确认登记结果，请重试。");
    }
    reportCompletion(pending.environment_id, result.status, result.message);
  } catch (err) {
    if (controller.signal.aborted || currentLoginMarker() !== login) return;
    if (err instanceof ApiError && ([404, 410].includes(err.status)
      || (err.status === 409 && err.message.includes("已过期")))) {
      clearEnvironment(pending.environment_id);
    }
    setMessage(err instanceof Error ? err.message : "核验失败，请重试。");
  } finally {
    finishRequest(controller);
  }
}

async function submit(): Promise<void> {
  if (busy.value || restarting.value) return;
  const login = currentLoginMarker();
  const pending = environment.value;
  const cleanAlias = alias.value.trim();

  if (!pending && !cleanAlias) return;
  if (pending && Date.parse(pending.expires_at) <= Date.now()) {
    clearEnvironment(pending.environment_id);
    setMessage("本次原生授权环境已过期，请重新输入别名获取新链接。");
    return;
  }

  // 若环境已建好但尚未拿到网页链接（例如链接超时或刚出错清空），主提交动作直接重新生成链接。
  if (pending && !safeAuthUrl.value) {
    await handleRegenerateLink();
    return;
  }

  busy.value = true;
  waitingForLink.value = !pending;
  const controller = new AbortController();
  request = controller;
  setMessage("");

  try {
    const endpoint = "/api/accounts/cli/environments";
    if (!pending) {
      const started = await apiFetch<Environment>(endpoint, {
        method: "POST",
        body: { alias: cleanAlias },
        signal: controller.signal
      });
      if (controller.signal.aborted || currentLoginMarker() !== login) return;
      const commandStyle = started.terminal_command === loginCommand(started.environment_id, "service") ? "service" : "path";
      if (!environmentPattern.test(started.environment_id)
        || started.terminal_command !== loginCommand(started.environment_id, commandStyle)
        || !(Date.parse(started.expires_at) > Date.now())) {
        throw new Error("服务器返回了无效的独立授权环境，请刷新重试。");
      }
      alias.value = cleanAlias;
      const draft: Draft = {
        login,
        alias: cleanAlias,
        environment_id: started.environment_id,
        expires_at: started.expires_at,
        commandStyle
      };
      localStorage.setItem(draftKey, JSON.stringify(draft));
      setEnvironment(started);
      await startWebLogin(started.environment_id, false, controller, login);
    } else {
      const cleanCode = authCode.value.trim();
      if (!cleanCode) {
        setMessage("请先打开上方谷歌官方授权链接，再把页面给出的一次性授权码粘贴到输入框。");
        return;
      }
      const result = await apiFetch<Completion>(
        `${endpoint}/${encodeURIComponent(pending.environment_id)}/login/code`,
        { method: "POST", body: { code: cleanCode }, signal: controller.signal }
      );
      if (controller.signal.aborted || currentLoginMarker() !== login || environment.value?.environment_id !== pending.environment_id) return;
      if (result.status === "registered" || result.status === "already_registered") {
        reportCompletion(pending.environment_id, result.status, result.message);
        return;
      }
      setMessage(result.message || "授权尚未完成，请检查授权码或重新生成链接后再试。");
    }
  } catch (err) {
    if (controller.signal.aborted || currentLoginMarker() !== login) return;
    if (pending) {
      if (err instanceof ApiError && ([404, 410].includes(err.status)
        || (err.status === 409 && err.message.includes("已过期")))) {
        clearEnvironment(pending.environment_id);
      } else {
        // 核对后端会话是否已结束（例如谷歌拒绝该授权码），若已回到 pending 则清空失效链接提示一键重生成。
        const st = await apiFetch<Status>(
          `/api/accounts/cli/environments/${encodeURIComponent(pending.environment_id)}/status`,
          { signal: controller.signal }
        ).catch(() => null);
        if (controller.signal.aborted || currentLoginMarker() !== login || environment.value?.environment_id !== pending.environment_id) return;
        if (st && st.status === "pending") {
          authUrl.value = "";
        }
      }
    }
    setMessage(err instanceof Error ? err.message : "请求失败，请重试。");
  } finally {
    finishRequest(controller);
  }
}

const primaryButtonLabel = computed(() => {
  if (busy.value) {
    return waitingForLink.value ? "正在生成官方链接…" : "正在提交并核验…";
  }
  if (!environment.value) return "获取谷歌官方授权链接";
  if (!safeAuthUrl.value) return "重新生成官方授权链接";
  return "提交授权码并完成绑定";
});

const primaryButtonDisabled = computed(() => {
  if (busy.value || restarting.value) return true;
  if (!environment.value) return !alias.value.trim();
  if (!safeAuthUrl.value) return false;
  return !authCode.value.trim();
});

watch(() => props.open, open => { if (open) restore(); else stopWaiting(); }, { immediate: true });
watch([() => props.open, () => environment.value?.environment_id], ([open, id], _, onCleanup) => {
  if (!open || !id) return;
  const pendingId = id;
  const controller = new AbortController();
  const login = currentLoginMarker();
  let checking = false;

  async function check(): Promise<void> {
    if (document.hidden || checking || busy.value || restarting.value || controller.signal.aborted) return;
    checking = true;
    try {
      const status = await apiFetch<Status>(`/api/accounts/cli/environments/${pendingId}/status`, { signal: controller.signal });
      if (controller.signal.aborted || currentLoginMarker() !== login || environment.value?.environment_id !== pendingId || busy.value || restarting.value) return;
      statusError.value = "";
      if (status.status === "registered" || status.status === "already_registered") {
        reportCompletion(pendingId, status.status);
      } else if (status.status === "expired") {
        clearEnvironment(pendingId);
        setMessage("本次原生授权环境已过期，请重新输入别名获取新链接。");
      } else if (status.status === "pending" && authUrl.value) {
        // 网页托管的后台官方进程已自然超时退出，引导一键重新生成链接。
        authUrl.value = "";
        setMessage("当前官方授权链接已超时释放，请点击「重新生成官方授权链接」继续。");
      } else if (status.status === "pending" && !authUrl.value && status.login_revision > 0 && showTerminalFallback.value) {
        const revision = `${pendingId}:${status.login_revision}`;
        if (sessionStorage.getItem(checkedRevisionKey) !== revision) {
          sessionStorage.setItem(checkedRevisionKey, revision);
          await handleManualComplete();
        }
      }
    } catch (error) {
      if (!controller.signal.aborted && currentLoginMarker() === login) {
        if (error instanceof ApiError && [404, 410].includes(error.status)) {
          clearEnvironment(pendingId);
          setMessage("本次原生授权环境已失效，请重新创建。");
        } else {
          statusError.value = "暂时无法查询授权环境状态，稍后将自动重试。";
        }
      }
    } finally {
      checking = false;
    }
  }

  const timer = window.setInterval(check, 8000);
  window.addEventListener("focus", check);
  document.addEventListener("visibilitychange", check);
  void check();
  onCleanup(() => {
    controller.abort();
    window.clearInterval(timer);
    window.removeEventListener("focus", check);
    document.removeEventListener("visibilitychange", check);
  });
});

onMounted(() => {
  window.addEventListener(loginChangedEvent, closeForLoginChange);
  window.addEventListener("storage", syncPending);
  if (!props.open && props.autoResume) {
    restore();
    if (environment.value) emit("update:open", true);
  }
});

onBeforeUnmount(() => {
  stopWaiting();
  window.removeEventListener(loginChangedEvent, closeForLoginChange);
  window.removeEventListener("storage", syncPending);
  window.clearTimeout(expiryTimer);
});
</script>

<template>
  <ModalDialog :open="open" title="Colab CLI 原生授权" :busy="closeLocked" size="md" @update:open="changeOpen">
    <template #icon><KeyRound class="h-4 w-4 text-sky-600" aria-hidden="true" /></template>

    <form id="colab-cli-account" class="space-y-4 text-xs" @submit.prevent="submit">
      <div class="rounded-xl border border-sky-500/25 bg-sky-500/10 px-3 py-2.5 leading-relaxed text-nexus-text">
        <p class="font-medium text-sky-600 dark:text-sky-400">全程网页内完成 · 无需开服务器终端 · 不受测试名单限制</p>
        <p class="mt-0.5 text-nexus-muted">
          使用谷歌官方云端命令行客户端独立隔离授权，支持任意谷歌账号绑定与官方算力余额自动同步。
        </p>
      </div>

      <template v-if="!environment">
        <label class="block space-y-1.5">
          <span class="font-medium text-nexus-text">账号别名</span>
          <input
            v-model="alias"
            type="text"
            class="nexus-input"
            placeholder="例如 A5（方便在账号池中区分不同账号）"
            maxlength="60"
            required
            :disabled="busy"
          />
        </label>
        <p class="leading-relaxed text-nexus-muted">
          点击下方按钮后，系统将在服务器后台创建独立隔离目录并直接返回谷歌官方授权链接。
        </p>
      </template>

      <template v-else>
        <!-- 当前环境摘要栏 -->
        <div class="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-nexus-border bg-nexus-elevated px-3 py-2">
          <div class="space-y-0.5">
            <div class="flex flex-wrap items-center gap-2">
              <span class="font-semibold text-nexus-text">正在绑定：{{ alias }}</span>
              <span
                v-if="safeAuthUrl"
                class="inline-flex items-center gap-1 rounded-full border border-emerald-500/30 bg-emerald-500/10 px-2 py-0.5 text-[11px] font-medium text-emerald-600 dark:text-emerald-400"
              >
                <CheckCircle2 class="h-3 w-3" aria-hidden="true" />
                官方授权链接已就绪
              </span>
              <span
                v-else
                class="inline-flex items-center rounded-full border border-amber-500/30 bg-amber-500/10 px-2 py-0.5 text-[11px] font-medium text-amber-600 dark:text-amber-400"
              >
                等待生成授权链接
              </span>
            </div>
            <p class="text-[11px] text-nexus-muted">环境有效至 {{ formatDateTime(environment.expires_at) }}</p>
          </div>
          <button
            type="button"
            class="nexus-btn-secondary px-2.5 py-1 text-[11px]"
            :disabled="busy || restarting"
            @click="releaseWebLogin('reset')"
          >
            <RotateCcw class="h-3 w-3" aria-hidden="true" />
            换个别名
          </button>
        </div>

        <!-- 步骤 1：打开谷歌官方授权页 -->
        <div class="space-y-2.5 rounded-xl border border-nexus-border bg-nexus-surface p-3">
          <div class="flex items-center gap-2">
            <span class="inline-flex h-5 w-5 shrink-0 items-center justify-center rounded-full bg-sky-500/15 font-semibold text-sky-600 dark:text-sky-400">1</span>
            <span class="font-semibold text-nexus-text">打开谷歌官方授权页并同意授权</span>
          </div>

          <div v-if="safeAuthUrl" class="flex flex-wrap items-center gap-2">
            <a
              :href="safeAuthUrl"
              target="_blank"
              rel="noopener noreferrer"
              class="nexus-btn-primary inline-flex items-center gap-1.5 py-1.5"
            >
              <ExternalLink class="h-3.5 w-3.5" aria-hidden="true" />
              打开谷歌官方授权页
            </a>
            <CopyButton :text="safeAuthUrl" label="复制授权链接" size="xs" />
            <button
              type="button"
              class="nexus-btn-secondary py-1.5"
              :disabled="busy || restarting"
              @click="handleRegenerateLink"
            >
              <RefreshCw class="h-3.5 w-3.5" :class="restarting ? 'animate-spin' : ''" aria-hidden="true" />
              {{ restarting ? "正在刷新…" : "重新生成链接" }}
            </button>
          </div>
          <div v-else class="flex flex-wrap items-center gap-2">
            <button
              type="button"
              class="nexus-btn-primary py-1.5"
              :disabled="busy || restarting"
              @click="handleRegenerateLink"
            >
              <RefreshCw class="h-3.5 w-3.5" :class="restarting ? 'animate-spin' : ''" aria-hidden="true" />
              {{ restarting ? "正在生成…" : "立即生成官方授权链接" }}
            </button>
          </div>
          <p class="leading-relaxed text-nexus-muted">
            点击打开后选择要绑定的谷歌账号并点击“继续/允许”；如果本浏览器已登录其他账号，可点「复制授权链接」去无痕窗口打开。
          </p>
        </div>

        <!-- 步骤 2：粘回一次性授权码 -->
        <div class="space-y-2 rounded-xl border border-nexus-border bg-nexus-surface p-3">
          <div class="flex items-center gap-2">
            <span class="inline-flex h-5 w-5 shrink-0 items-center justify-center rounded-full bg-indigo-500/15 font-semibold text-indigo-600 dark:text-indigo-400">2</span>
            <span class="font-semibold text-nexus-text">粘贴页面给出的一次性授权码</span>
          </div>
          <input
            v-model="authCode"
            type="text"
            class="nexus-input font-mono"
            placeholder="粘贴谷歌页面显示的一次性授权码（如 4/0A...）或完整回调链接"
            autocomplete="off"
            spellcheck="false"
            maxlength="4096"
            :disabled="busy || restarting || !safeAuthUrl"
          />
          <p class="leading-relaxed text-nexus-muted">
            提交后后端会自动完成官方换证、校验邮箱身份、登记到账号池并同步官方余额与在线实例。
          </p>
        </div>

        <!-- 折叠备用：服务器管理员终端命令行登录 -->
        <details
          :open="showTerminalFallback"
          class="rounded-xl border border-nexus-border/80 bg-nexus-elevated/60 p-3"
          @toggle="showTerminalFallback = ($event.target as HTMLDetailsElement).open"
        >
          <summary class="flex cursor-pointer select-none items-center gap-1.5 font-medium text-nexus-muted hover:text-nexus-text">
            <Terminal class="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
            高级选项：改用服务器终端命令行登录（备用）
          </summary>
          <div class="mt-2.5 space-y-2.5 border-t border-nexus-border/70 pt-2.5">
            <p class="leading-relaxed text-nexus-muted">
              若需要直接在服务器终端操作，可先点「释放网页链接」解除环境锁定，再复制下方命令到管理员终端执行：
            </p>
            <div class="space-y-2 rounded-lg border border-nexus-border bg-nexus-surface p-2.5">
              <code class="block select-all break-all font-mono leading-relaxed">{{ environment.terminal_command }}</code>
              <div class="flex flex-wrap items-center gap-2">
                <CopyButton :text="environment.terminal_command" label="复制命令" size="xs" />
                <button
                  v-if="safeAuthUrl"
                  type="button"
                  class="nexus-btn-secondary py-1 text-[11px]"
                  :disabled="busy || restarting"
                  @click="releaseWebLogin('terminal')"
                >
                  释放网页链接
                </button>
                <button
                  type="button"
                  class="nexus-btn-secondary py-1 text-[11px]"
                  :disabled="busy || restarting"
                  @click="handleManualComplete"
                >
                  终端登录后手动核验登记
                </button>
              </div>
            </div>
          </div>
        </details>
      </template>

      <p
        v-if="feedback || statusError"
        role="status"
        class="break-words rounded-lg border p-2.5 leading-relaxed"
        :class="
          feedbackTone === 'info' && !statusError
            ? 'border-sky-500/30 bg-sky-500/10 text-nexus-text'
            : 'border-amber-500/30 bg-amber-500/10 text-nexus-text'
        "
      >
        {{ feedback || statusError }}
      </p>
    </form>

    <template #footer>
      <button type="button" class="nexus-btn-secondary" :disabled="closeLocked" @click="changeOpen(false)">
        关闭
      </button>
      <button type="submit" form="colab-cli-account" class="nexus-btn-primary" :disabled="primaryButtonDisabled">
        {{ primaryButtonLabel }}
      </button>
    </template>
  </ModalDialog>
</template>
