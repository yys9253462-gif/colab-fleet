<script setup lang="ts">
// 官方命令行账号卡片的异步抢卡加速通道状态徽章与极简一键引导条
import { computed, ref, watch } from "vue";
import {
  AlertTriangle,
  CheckCircle2,
  ExternalLink,
  RefreshCw,
  RotateCcw,
  SlidersHorizontal,
  Zap
} from "lucide-vue-next";
import {
  formatAsyncQuotaSource,
  isOfficialCliAccount,
  readAccountAsyncQuota,
  readAsyncQuotaFields,
  resolveSafeConsoleUrl,
  setupAccountAsyncQuota,
  validateAsyncQuotaProjectId,
  type AsyncQuotaAction,
  type AsyncQuotaSetupResponse
} from "@/shared/api/asyncQuota";
import type { components } from "@/shared/api/schema.generated";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatDateTime, maskAccountAlias, maskPrivacyText, maskSensitive } from "@/shared/utils/format";

type AccountOut = components["schemas"]["AccountOut"];

const props = withDefaults(
  defineProps<{
    account: AccountOut;
    simulationMode?: boolean;
  }>(),
  {
    simulationMode: false
  }
);

const emit = defineEmits<{
  (e: "updated", res: AsyncQuotaSetupResponse): void;
}>();

const ui = useUiStore();

const pendingAction = ref<AsyncQuotaAction | null>(null);
const editorOpen = ref(false);
const projectInput = ref("");
const validationError = ref("");
const localResult = ref<AsyncQuotaSetupResponse | null>(null);

const visible = computed(() => isOfficialCliAccount(props.account, props.simulationMode));

// 账号列表从服务端刷新后，清空本地即时缓存以服务端权威状态为准。
watch(
  () => [props.account.id, props.account.entitlements],
  ([nextId], [prevId]) => {
    localResult.value = null;
    if (nextId !== prevId) {
      editorOpen.value = false;
      projectInput.value = "";
      validationError.value = "";
    }
  }
);

const asyncState = computed(() => {
  if (localResult.value) return readAsyncQuotaFields(localResult.value);
  return readAccountAsyncQuota(props.account);
});

const consoleUrl = computed(() => resolveSafeConsoleUrl(localResult.value?.console_url));
const isPending = computed(() => pendingAction.value !== null);
const sourceLabel = computed(() => formatAsyncQuotaSource(asyncState.value.source));

function maskText(raw: string, extraSensitive: string[] = []): string {
  const clean = raw.trim();
  if (!clean) return "";
  const accountProjectId = readAccountAsyncQuota(props.account).projectId;
  const sensitiveValues = new Set(
    [
      props.account.proxy_url_masked,
      asyncState.value.projectId,
      accountProjectId,
      ...extraSensitive
    ].filter((v): v is string => Boolean(v && v.trim()))
  );
  return maskPrivacyText(clean, ui.privacyMask, [
    { value: props.account.alias, kind: "alias" },
    { value: props.account.email, kind: "email" },
    ...Array.from(sensitiveValues, (value) => ({ value, kind: "sensitive" as const }))
  ]);
}

const displayProjectId = computed(() => {
  const pid = asyncState.value.projectId;
  if (!pid) return "";
  return maskSensitive(pid, ui.privacyMask);
});

const displayMessage = computed(() => maskText(asyncState.value.message));

const readySummary = computed(() => {
  const parts = [sourceLabel.value, displayProjectId.value].filter(Boolean);
  return parts.join(" · ");
});

const readyTooltip = computed(() => {
  const parts: string[] = [];
  if (displayProjectId.value) parts.push(`配额项目：${displayProjectId.value}`);
  if (sourceLabel.value) parts.push(`来源：${sourceLabel.value}`);
  if (displayMessage.value) parts.push(displayMessage.value);
  if (asyncState.value.checkedAt) parts.push(`上次检查：${formatDateTime(asyncState.value.checkedAt)}`);
  return parts.join(" | ") || "已启用异步抢卡加速通道";
});

function toggleEditor(): void {
  if (editorOpen.value) {
    editorOpen.value = false;
    validationError.value = "";
    return;
  }
  validationError.value = "";
  projectInput.value = ui.privacyMask ? "" : asyncState.value.projectId;
  editorOpen.value = true;
}

// 动态开启隐私模式时立即清除已预填的已保存明文项目编号，防止展开输入框后切隐私开关仍明文暴露。
watch(
  () => ui.privacyMask,
  (masked) => {
    if (!masked) return;
    const savedId = asyncState.value.projectId.trim();
    if (savedId && projectInput.value.trim() === savedId) {
      projectInput.value = "";
    }
  }
);

function handleProjectInput(): void {
  if (validationError.value) {
    const check = validateAsyncQuotaProjectId(projectInput.value);
    validationError.value = projectInput.value.trim() ? check.error : "";
  }
}

function notifyResult(action: AsyncQuotaAction, res: AsyncQuotaSetupResponse, previousProjectId = ""): void {
  const parsed = readAsyncQuotaFields(res);
  const alias = maskAccountAlias(props.account.alias, ui.privacyMask);
  const detail = maskText(parsed.message, [previousProjectId, parsed.projectId]);
  const projectHint = parsed.projectId ? `配额项目 ${maskSensitive(parsed.projectId, ui.privacyMask)}` : "";

  if (parsed.status === "ready") {
    const title = action === "set"
      ? `「${alias}」手动配额项目已验证启用`
      : action === "clear"
        ? `「${alias}」已恢复自动异步抢卡`
        : `「${alias}」异步抢卡已就绪`;
    ui.notify("success", title, detail || projectHint);
    return;
  }
  if (parsed.status === "tos_required") {
    ui.notify(
      "info",
      `「${alias}」需先同意谷歌云服务条款`,
      detail || "请点击「打开谷歌云同意条款」完成确认后，再点击「同意后一键启用」。"
    );
    return;
  }
  if (parsed.status === "disabled") {
    ui.notify("info", `「${alias}」暂未启用异步抢卡通道`, detail || undefined);
    return;
  }
  ui.notify("info", `「${alias}」异步抢卡暂未就绪`, detail || "未就绪前抢卡将自动走同步接口，稍后可重试检测。");
}

async function runAction(action: AsyncQuotaAction, quotaProjectId?: string): Promise<void> {
  if (isPending.value) return;
  const previousProjectId = asyncState.value.projectId;
  pendingAction.value = action;
  validationError.value = "";
  try {
    const res = await setupAccountAsyncQuota(props.account.id, {
      action,
      quota_project_id: quotaProjectId
    });
    localResult.value = res;
    if (action === "set" || action === "clear") {
      editorOpen.value = false;
      if (action === "clear") projectInput.value = "";
    }
    notifyResult(action, res, previousProjectId);
    emit("updated", res);
  } catch (err) {
    if (err instanceof Error && err.name === "AbortError") return;
    const rawMsg = err instanceof Error ? err.message : "";
    const title = action === "set"
      ? "保存配额项目失败"
      : action === "clear"
        ? "恢复自动配额项目失败"
        : "检测并启用异步抢卡失败";
    ui.notify("error", title, maskText(rawMsg) || "请稍后重试或检查网络与账号授权状态");
  } finally {
    pendingAction.value = null;
  }
}

async function submitManualProject(): Promise<void> {
  const check = validateAsyncQuotaProjectId(projectInput.value);
  if (!check.valid) {
    validationError.value = check.error;
    return;
  }
  await runAction("set", check.normalized);
}
</script>

<template>
  <div
    v-if="visible"
    class="async-quota-bar"
    :class="{
      'is-ready': asyncState.status === 'ready',
      'is-tos': asyncState.status === 'tos_required',
      'is-idle': asyncState.status !== 'ready' && asyncState.status !== 'tos_required'
    }"
    :data-async-status="asyncState.status || 'empty'"
  >
    <!-- 状态一：异步抢卡已就绪 -->
    <div v-if="asyncState.status === 'ready'" class="async-row">
      <div class="async-status-main" :title="readyTooltip">
        <span class="async-badge-ready">
          <CheckCircle2 class="size-3.5" aria-hidden="true" />
          异步抢卡已就绪
        </span>
        <span v-if="readySummary" class="async-meta num-tabular">{{ readySummary }}</span>
      </div>
      <button
        type="button"
        class="async-text-btn"
        :disabled="isPending"
        :aria-expanded="editorOpen"
        @click="toggleEditor"
      >
        <SlidersHorizontal class="size-3" aria-hidden="true" />
        {{ editorOpen ? "收起" : "调整" }}
      </button>
    </div>

    <!-- 状态二：需同意谷歌云服务条款 -->
    <div v-else-if="asyncState.status === 'tos_required'" class="async-tos-box" role="status">
      <div class="async-tos-head">
        <AlertTriangle class="size-3.5 shrink-0" aria-hidden="true" />
        <span>需同意谷歌云服务条款以解锁异步抢卡（未同意前自动走同步接口）</span>
      </div>
      <p v-if="displayMessage && !displayMessage.includes('需同意谷歌云服务条款')" class="async-tos-note">
        {{ displayMessage }}
      </p>
      <div class="async-tos-actions">
        <a
          :href="consoleUrl"
          target="_blank"
          rel="noopener noreferrer"
          class="async-btn async-btn-outline"
        >
          <ExternalLink class="size-3.5" aria-hidden="true" />
          打开谷歌云同意条款
        </a>
        <button
          type="button"
          class="async-btn async-btn-amber"
          :disabled="isPending"
          :aria-busy="pendingAction === 'auto'"
          @click="runAction('auto')"
        >
          <RefreshCw v-if="pendingAction === 'auto'" class="size-3.5 animate-spin" aria-hidden="true" />
          <Zap v-else class="size-3.5" aria-hidden="true" />
          {{ pendingAction === "auto" ? "正在启用…" : "同意后一键启用" }}
        </button>
        <button
          type="button"
          class="async-text-btn ml-auto"
          :disabled="isPending"
          :aria-expanded="editorOpen"
          @click="toggleEditor"
        >
          {{ editorOpen ? "收起" : "高级配额项目" }}
        </button>
      </div>
    </div>

    <!-- 状态三：暂不可用、未启用或尚未检测 -->
    <div v-else class="async-row">
      <div class="async-status-main" :title="displayMessage || '自动创建或复用免费谷歌云配额项目以启用异步抢卡通道'">
        <span class="async-idle-label">
          <Zap class="size-3.5" aria-hidden="true" />
          {{ asyncState.status === "unavailable" ? "异步抢卡暂不可用" : asyncState.status === "disabled" ? "异步抢卡未启用" : "异步抢卡加速通道" }}
        </span>
        <span v-if="displayMessage" class="async-meta">{{ displayMessage }}</span>
      </div>
      <div class="async-idle-actions">
        <button
          type="button"
          class="async-btn async-btn-soft"
          :disabled="isPending"
          :aria-busy="pendingAction === 'auto'"
          @click="runAction('auto')"
        >
          <RefreshCw v-if="pendingAction === 'auto'" class="size-3.5 animate-spin" aria-hidden="true" />
          <Zap v-else class="size-3.5" aria-hidden="true" />
          {{ pendingAction === "auto" ? "检测启用中…" : "检测并启用异步抢卡" }}
        </button>
        <button
          type="button"
          class="async-text-btn"
          :disabled="isPending"
          :aria-expanded="editorOpen"
          title="手动指定或重置谷歌云配额项目编号"
          @click="toggleEditor"
        >
          {{ editorOpen ? "收起" : "高级配额项目" }}
        </button>
      </div>
    </div>

    <!-- 极简内联高级配额项目配置面板 -->
    <form v-if="editorOpen" class="async-editor" novalidate @submit.prevent="submitManualProject">
      <label class="async-editor-label">
        <span>手动指定谷歌云配额项目编号</span>
        <input
          v-model="projectInput"
          :type="ui?.privacyMask ? 'password' : 'text'"
          autocomplete="off"
          spellcheck="false"
          class="nexus-input async-editor-input"
          placeholder="例如 colab-quota-prod-01（6～30 位小写字母/数字/连字符）"
          aria-label="谷歌云配额项目编号"
          :aria-invalid="Boolean(validationError)"
          :disabled="isPending"
          @input="handleProjectInput"
        />
      </label>
      <p v-if="validationError" role="alert" class="async-editor-error">{{ validationError }}</p>
      <div class="async-editor-actions">
        <button
          type="submit"
          class="async-btn async-btn-primary"
          :disabled="isPending"
          :aria-busy="pendingAction === 'set'"
        >
          <RefreshCw v-if="pendingAction === 'set'" class="size-3.5 animate-spin" aria-hidden="true" />
          {{ pendingAction === "set" ? "验证中…" : "保存并验证" }}
        </button>
        <button
          type="button"
          class="async-btn async-btn-outline"
          :disabled="isPending"
          :aria-busy="pendingAction === 'clear'"
          @click="runAction('clear')"
        >
          <RotateCcw class="size-3.5" :class="{ 'animate-spin': pendingAction === 'clear' }" aria-hidden="true" />
          {{ pendingAction === "clear" ? "恢复中…" : "恢复自动" }}
        </button>
        <button
          type="button"
          class="async-text-btn ml-auto"
          :disabled="isPending"
          @click="toggleEditor"
        >
          取消
        </button>
      </div>
    </form>
  </div>
</template>

<style scoped>
.async-quota-bar {
  margin-top: .75rem;
  border-radius: var(--nexus-control-radius);
  border: 1px solid var(--nexus-border);
  background: var(--nexus-bg);
  padding: .5rem .625rem;
  font-size: calc(.75rem * var(--nexus-font-scale, 1));
  line-height: 1.45;
}
.async-quota-bar.is-ready {
  border-color: color-mix(in srgb, var(--nexus-positive) 26%, var(--nexus-border));
  background: color-mix(in srgb, var(--nexus-positive) 6%, var(--nexus-surface));
}
.async-quota-bar.is-tos {
  @apply border-amber-500/35 bg-amber-500/10 text-amber-900 dark:text-amber-200;
  padding: .625rem .75rem;
}
.async-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: .375rem .625rem;
}
.async-status-main {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: .25rem .5rem;
  min-width: 0;
  flex: 1 1 11rem;
}
.async-badge-ready {
  display: inline-flex;
  align-items: center;
  gap: .25rem;
  border-radius: 9999px;
  padding: .125rem .5rem;
  font-weight: 600;
  color: var(--nexus-positive);
  background: color-mix(in srgb, var(--nexus-positive) 13%, var(--nexus-surface));
  white-space: nowrap;
}
.async-idle-label {
  display: inline-flex;
  align-items: center;
  gap: .3rem;
  font-weight: 550;
  color: var(--nexus-secondary);
  white-space: nowrap;
}
.async-idle-label svg { color: var(--nexus-accent); flex: none; }
.async-meta {
  color: var(--nexus-muted);
  font-size: calc(.6875rem * var(--nexus-font-scale, 1));
  overflow-wrap: anywhere;
}
.async-idle-actions, .async-tos-actions, .async-editor-actions {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: .375rem;
}
.async-tos-box {
  display: grid;
  gap: .45rem;
}
.async-tos-head {
  display: flex;
  align-items: flex-start;
  gap: .375rem;
  font-weight: 600;
}
.async-tos-head svg {
  margin-top: .15rem;
  @apply text-amber-600 dark:text-amber-300;
}
.async-tos-note {
  font-size: calc(.6875rem * var(--nexus-font-scale, 1));
  @apply text-amber-800/90 dark:text-amber-200/90;
  overflow-wrap: anywhere;
}
.async-btn {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: .3rem;
  min-height: 2rem;
  padding: .25rem .625rem;
  border-radius: .5rem;
  font-size: calc(.75rem * var(--nexus-font-scale, 1));
  font-weight: 600;
  white-space: nowrap;
  transition: background-color var(--nexus-speed), border-color var(--nexus-speed), color var(--nexus-speed);
}
.async-btn:disabled { opacity: .55; cursor: not-allowed; }
.async-btn-soft {
  border: 1px solid rgb(var(--nexus-accent-rgb) / .24);
  background: var(--nexus-accent-soft);
  color: var(--nexus-accent);
}
.async-btn-soft:enabled:hover {
  border-color: rgb(var(--nexus-accent-rgb) / .45);
  background: rgb(var(--nexus-accent-rgb) / .18);
}
.async-btn-primary {
  background: var(--nexus-primary);
  color: white;
}
.async-btn-primary:enabled:hover { background: var(--nexus-primary-hover); }
.async-btn-amber {
  @apply bg-amber-700 text-white hover:bg-amber-800 dark:bg-amber-500 dark:text-slate-950 dark:hover:bg-amber-400;
}
.async-btn-outline {
  border: 1px solid var(--nexus-border-strong);
  background: var(--nexus-surface);
  color: var(--nexus-text);
}
.async-btn-outline:hover:not(:disabled) {
  border-color: var(--nexus-accent);
  color: var(--nexus-accent);
}
.async-text-btn {
  display: inline-flex;
  align-items: center;
  gap: .25rem;
  min-height: 1.875rem;
  padding: .125rem .35rem;
  border-radius: .375rem;
  font-size: calc(.75rem * var(--nexus-font-scale, 1));
  font-weight: 550;
  color: var(--nexus-secondary);
  white-space: nowrap;
}
.async-text-btn:enabled:hover {
  color: var(--nexus-accent);
  background: var(--nexus-elevated);
}
.async-text-btn:disabled { opacity: .55; cursor: not-allowed; }
.async-editor {
  margin-top: .5rem;
  padding-top: .5rem;
  border-top: 1px solid var(--nexus-border);
  display: grid;
  gap: .45rem;
}
.async-editor-label {
  display: grid;
  gap: .3rem;
  font-size: calc(.6875rem * var(--nexus-font-scale, 1));
  font-weight: 600;
  color: var(--nexus-secondary);
}
.async-editor-input {
  min-height: 2.25rem;
  font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
}
.async-editor-error {
  font-size: calc(.6875rem * var(--nexus-font-scale, 1));
  @apply text-rose-700 dark:text-rose-300;
}
@media (max-width: 639px), (pointer: coarse) {
  .async-btn, .async-text-btn { min-height: 2.5rem; }
  .async-editor-input { min-height: 2.75rem; }
}
</style>
