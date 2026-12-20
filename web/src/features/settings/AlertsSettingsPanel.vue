<script setup lang="ts">
import { computed, reactive, ref, watch } from "vue";
import { useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import { AlertCircle, Bell, Eye, EyeOff, LoaderCircle, Pencil, Plus, Power, Send, Trash2, Webhook } from "lucide-vue-next";
import { ApiError, apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import ConfirmActionModal from "@/shared/components/ConfirmActionModal.vue";
import EmptyState from "@/shared/components/EmptyState.vue";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import { useUiStore } from "@/shared/stores/uiStore";
import { maskSensitive } from "@/shared/utils/format";

type SystemSettingsOut = components["schemas"]["SystemSettingsOut"];
type WebhookItem = components["schemas"]["WebhookItem"];

interface WebhookTestResult {
  ok: boolean;
  status_code?: number;
  latency_ms?: number;
  message?: string;
}

const CHANNEL_LABELS: Record<string, string> = {
  generic: "通用回调",
  feishu: "飞书机器人",
  dingtalk: "钉钉机器人",
  wecom: "企业微信",
  telegram: "Telegram 机器人",
  discord: "Discord 频道"
};

const ui = useUiStore();
const queryClient = useQueryClient();

// 告警通道新增/编辑弹窗、内联报错、删除确认与测试状态
const webhookModalOpen = ref(false);
const revealWebhookUrl = ref(false);
const maskWebhookUrlInput = computed(() => ui.privacyMask && !revealWebhookUrl.value);
const editingWebhookTarget = ref<WebhookItem | null>(null);
const webhookFormError = ref("");
const unresolvedTarget = ref(false);
let openedRevision = "";
let formSession = 0;
let formRevision = 0;
interface DeleteRequest {
  item: WebhookItem;
  revision: string;
}
const pendingDeleteWebhook = ref<DeleteRequest | null>(null);
const deleteConflict = ref("");
const testingWebhookIds = reactive(new Set<string>());
const webhookForm = reactive({
  name: "",
  channel: "generic",
  url: "",
  enabled: true
});

watch(
  () => [webhookForm.name, webhookForm.channel, webhookForm.url, webhookForm.enabled],
  () => {
    formRevision++;
    if (!unresolvedTarget.value) webhookFormError.value = "";
  },
  { flush: "sync" }
);

watch(
  () => [ui.privacyMask, webhookModalOpen.value] as const,
  () => {
    revealWebhookUrl.value = false;
  }
);

function openCreateWebhookModal(): void {
  formSession++;
  unresolvedTarget.value = false;
  revealWebhookUrl.value = false;
  editingWebhookTarget.value = null;
  webhookForm.name = "";
  webhookForm.channel = "generic";
  webhookForm.url = "";
  webhookForm.enabled = true;
  webhookFormError.value = "";
  webhookModalOpen.value = true;
}

function openEditWebhookModal(wh: WebhookItem): void {
  formSession++;
  unresolvedTarget.value = false;
  revealWebhookUrl.value = false;
  openedRevision = settingsQuery.data.value?.webhooks_revision ?? "";
  editingWebhookTarget.value = wh;
  webhookForm.name = wh.name || "";
  webhookForm.channel = wh.channel || "generic";
  webhookForm.url = wh.url || "";
  webhookForm.enabled = Boolean(wh.enabled);
  webhookFormError.value = "";
  webhookModalOpen.value = true;
}

const settingsQuery = useQuery({
  queryKey: ["system-settings"],
  queryFn: () => apiFetch<SystemSettingsOut>("/api/settings")
});
const webhooks = computed<WebhookItem[]>(() => settingsQuery.data.value?.webhooks ?? []);
const unreadableChannels = computed(() => !!settingsQuery.data.value &&
  (!settingsQuery.data.value.webhooks || !settingsQuery.data.value.webhooks_revision));

type WebhookFields = typeof webhookForm;

function fieldsOf(item: WebhookItem): WebhookFields {
  return { name: item.name, channel: item.channel || "generic", url: item.url, enabled: Boolean(item.enabled) };
}

function changedFields(draft: WebhookFields, baseline: WebhookFields): Partial<WebhookFields> {
  const changes: Partial<WebhookFields> = {};
  for (const key of ["name", "channel", "url"] as const) {
    if (draft[key] !== baseline[key]) changes[key] = draft[key];
  }
  if (draft.enabled !== baseline.enabled) changes.enabled = draft.enabled;
  return changes;
}

function conflicts(before: WebhookFields, current: WebhookFields, changes: Partial<WebhookFields>) {
  const remote = changedFields(current, before);
  if ((changes.url !== undefined && remote.channel !== undefined) ||
      (changes.channel !== undefined && remote.url !== undefined)) return true;
  return (Object.keys(changes) as (keyof WebhookFields)[]).some(key =>
    remote[key] !== undefined && remote[key] !== changes[key]);
}

function sameWebhook(item: WebhookItem, target: WebhookItem) {
  return target.id ? item.id === target.id : item === target;
}

function rebaseEditor(target: WebhookItem, previous: WebhookFields) {
  const edits = changedFields(webhookForm, previous);
  openedRevision = settingsQuery.data.value?.webhooks_revision ?? "";
  editingWebhookTarget.value = target;
  Object.assign(webhookForm, fieldsOf(target), edits);
}

function snapshotForWrite() {
  const config = settingsQuery.data.value;
  if (!config?.webhooks || !config.webhooks_revision) {
    const note = "暂时无法读取告警通道的最新版本，请重新加载。";
    if (webhookModalOpen.value) webhookFormError.value = note;
    else ui.notify("error", "无法保存告警通道", note);
    return;
  }
  return { items: [...config.webhooks], expectedRevision: config.webhooks_revision };
}

interface WebhookChange {
  items: WebhookItem[];
  expectedRevision: string;
  editor?: { session: number; revision: number; index: number; submitted: WebhookFields };
  deleting?: DeleteRequest;
}

function savedEditorTarget(rows: WebhookItem[], items: WebhookItem[], index: number): WebhookItem | undefined {
  const submitted = items[index];
  if (submitted.id) return rows.find(row => row.id === submitted.id);
  const oldIds = new Set(items.filter(item => item !== submitted).map(item => item.id));
  const added = rows.filter(row =>
    row.id && !oldIds.has(row.id) && row.name === submitted.name && row.channel === submitted.channel
  );
  return added.length === 1 ? added[0] : undefined;
}

const updateWebhooksMutation = useMutation({
  mutationFn: ({ items, expectedRevision }: WebhookChange) =>
    apiFetch<SystemSettingsOut>("/api/settings", {
      method: "PATCH",
      body: { webhooks: items, expected_webhooks_revision: expectedRevision }
    }),
  onSuccess: (saved, { items, editor, deleting }) => {
    queryClient.setQueryData(["system-settings"], saved);
    if (deleting && pendingDeleteWebhook.value === deleting) pendingDeleteWebhook.value = null;
    if (editor && webhookModalOpen.value && editor.session === formSession) {
      if (editor.revision === formRevision) {
        webhookModalOpen.value = false;
        editingWebhookTarget.value = null;
        webhookForm.url = "";
      } else {
        const savedTarget = savedEditorTarget(saved.webhooks ?? [], items, editor.index);
        if (savedTarget) {
          rebaseEditor(savedTarget, editor.submitted);
        } else {
          unresolvedTarget.value = true;
          webhookFormError.value = "上一版已保存，但无法确认对应的通道。请复制需要保留的修改，再从列表重新打开目标通道。";
        }
      }
    }
    ui.notify("success", "告警通知通道列表已更新");
    void queryClient.invalidateQueries({ queryKey: ["system-settings"] });
  },
  onError: async (err, { editor, deleting }) => {
    if (err instanceof ApiError && err.status === 409) {
      const refreshed = await settingsQuery.refetch();
      const latest = refreshed.isSuccess && refreshed.data?.webhooks_revision ? refreshed.data.webhooks : null;
      let note = latest
        ? "其他操作已更改告警通道。已加载最新列表，请核对后重试。"
        : "告警通道已更改，读取最新列表失败，请稍后重试。";
      if (editor) {
        if (!webhookModalOpen.value || editor.session !== formSession) {
          ui.notify("error", "告警通道未更新", note);
          return;
        }
        const target = editingWebhookTarget.value;
        if (target && latest) {
          const current = latest.find(row => sameWebhook(row, target));
          if (!current) {
            unresolvedTarget.value = true;
            webhookFormError.value = "最新列表中已没有此通道。当前草稿已保留，可复制需要的修改。";
            ui.notify("error", "告警通道未更新", "最新列表中已没有此通道。");
            return;
          }
          rebaseEditor(current, fieldsOf(target));
        }
        webhookFormError.value = note;
        ui.notify("error", "告警通道存在并发冲突", note);
      } else {
        if (deleting) {
          if (pendingDeleteWebhook.value !== deleting) return;
          const current = latest?.find(row => sameWebhook(row, deleting.item));
          if (current && refreshed.data?.webhooks_revision) {
            pendingDeleteWebhook.value = { item: current, revision: refreshed.data.webhooks_revision };
          } else if (latest) note = "最新列表中已没有此通道，可以关闭确认窗口。";
          deleteConflict.value = note;
        }
        ui.notify("error", "告警通道未更新", note);
      }
      return;
    }
    const msg = err instanceof Error ? err.message : "请核对回调地址格式";
    if (editor && webhookModalOpen.value && editor.session === formSession) {
      webhookFormError.value = msg;
    }
    ui.notify("error", "保存告警通道失败", msg);
  }
});

const testWebhookMutation = useMutation({
  mutationFn: (wh: WebhookItem) => {
    return apiFetch<WebhookTestResult>("/api/settings/webhooks/test", {
      method: "POST",
      body: {
        id: wh.id || undefined,
        name: wh.name,
        channel: wh.channel || "generic",
        url: wh.url
      }
    });
  },
  onSuccess: (res, wh) => {
    const latency = typeof res.latency_ms === "number" ? ` · 耗时 ${res.latency_ms}ms` : "";
    if (res.ok) {
      ui.notify("success", `「${wh.name}」测试派发成功`, `${res.message || "远端已接收"}${latency}`);
    } else {
      ui.notify(
        "error",
        `「${wh.name}」测试未通过`,
        `${res.message || `状态码 ${res.status_code ?? "--"}`}${latency}`
      );
    }
  },
  onError: (err, wh) => {
    ui.notify("error", `「${wh.name}」测试派发失败`, err instanceof Error ? err.message : "请检查网络与地址");
  },
  onSettled: (_data, _error, wh) => {
    testingWebhookIds.delete(wh.id || wh.name);
  }
});

function testWebhook(wh: WebhookItem): void {
  const id = wh.id || wh.name;
  if (testingWebhookIds.has(id)) return;
  testingWebhookIds.add(id);
  testWebhookMutation.mutate(wh);
}

function submitWebhookForm(): void {
  if (unresolvedTarget.value || updateWebhooksMutation.isPending.value) return;
  const cleanName = webhookForm.name.trim();
  const cleanUrl = webhookForm.url.trim();
  if (!cleanName) {
    webhookFormError.value = "请填写告警通道名称";
    return;
  }
  if (!/^https?:\/\//i.test(cleanUrl)) {
    webhookFormError.value = "回调地址必须以 http:// 或 https:// 开头";
    return;
  }
  webhookFormError.value = "";
  const editing = editingWebhookTarget.value;
  const snapshot = snapshotForWrite();
  if (!snapshot) return;
  const { items } = snapshot;
  const index = editing
    ? items.findIndex(item => sameWebhook(item, editing))
    : items.length;
  if (index < 0) {
    webhookFormError.value = "列表中已找不到原通道，请重新选择要编辑的通道。";
    return;
  }
  const submitted = { ...webhookForm };
  const clean = { ...submitted, name: cleanName, url: cleanUrl };
  if (editing) {
    const before = fieldsOf(editing);
    const changes = changedFields(clean, before);
    if (openedRevision !== snapshot.expectedRevision && conflicts(before, fieldsOf(items[index]), changes)) {
      rebaseEditor(items[index], before);
      webhookFormError.value = "其他操作已更改同一字段或关联的通道和地址。已保留草稿，请核对后重试。";
      return;
    }
    items[index] = { ...items[index], ...changes };
  } else {
    items[index] = clean;
  }
  updateWebhooksMutation.mutate({ ...snapshot, editor: { session: formSession, revision: formRevision, index, submitted } });
}

function toggleWebhookEnabled(target: WebhookItem): void {
  const snapshot = snapshotForWrite();
  if (!snapshot) return;
  const index = snapshot.items.findIndex(item => sameWebhook(item, target));
  if (index < 0) return;
  snapshot.items[index] = { ...snapshot.items[index], enabled: !target.enabled };
  updateWebhooksMutation.mutate(snapshot);
}

function prepareDeleteWebhook(item: WebhookItem): void {
  deleteConflict.value = "";
  pendingDeleteWebhook.value = { item, revision: settingsQuery.data.value?.webhooks_revision ?? "" };
}

function deleteWebhookItem(target: DeleteRequest): void {
  if (updateWebhooksMutation.isPending.value) return;
  const snapshot = snapshotForWrite();
  if (!snapshot) return;
  const index = snapshot.items.findIndex(item => sameWebhook(item, target.item));
  if (index < 0) {
    deleteConflict.value = "最新列表中已没有此通道，可以关闭确认窗口。";
    return;
  }
  // 后台刷新可能已取得新修订号，不能拿它替旧弹窗提交删除。
  if (snapshot.expectedRevision !== target.revision) {
    pendingDeleteWebhook.value = { item: snapshot.items[index], revision: snapshot.expectedRevision };
    deleteConflict.value = "告警通道配置已更改，请核对最新通道后再次确认。";
    return;
  }
  snapshot.items.splice(index, 1);
  updateWebhooksMutation.mutate({ ...snapshot, deleting: target });
}
</script>

<template>
  <div class="space-y-5">
    <section v-if="!settingsQuery.data.value || unreadableChannels" class="nexus-card p-5 text-sm text-nexus-muted" aria-live="polite">
      <template v-if="unreadableChannels || settingsQuery.isError.value">
        <p role="alert">{{ unreadableChannels ? "告警通道配置无法读取。原配置已保留，修复后可重新加载。" : "读取告警通道失败，请重试。" }}</p>
        <button type="button" class="nexus-btn-secondary mt-3" :disabled="settingsQuery.isFetching.value" @click="settingsQuery.refetch()">重新加载</button>
      </template>
      <p v-else>正在读取告警通道…</p>
    </section>
    <section v-else class="nexus-card alert-panel space-y-3.5 p-5">
      <div class="panel-heading flex flex-wrap items-center justify-between gap-2">
        <div class="setting-title">
          <span class="setting-mark alerts"><Bell aria-hidden="true" /></span>
          <h3 class="text-sm font-semibold text-nexus-text">外部告警通知通道</h3>
          <span class="num-tabular rounded-full bg-nexus-elevated px-2 py-0.5 text-[10px] text-nexus-muted">
            {{ webhooks.length }} 条
          </span>
        </div>
        <button type="button" class="nexus-btn-primary py-1.5 text-xs" @click="openCreateWebhookModal">
          <Plus class="h-3.5 w-3.5" aria-hidden="true" />
          新增告警通道
        </button>
      </div>

      <EmptyState
        v-if="webhooks.length === 0"
        class="channels-empty"
        compact
        illustration="shield"
        title="尚未配置外部告警通知通道"
        description="支持接入飞书、钉钉、Telegram、Discord 或自定义回调地址，在节点失联、游离卡漏费或算力临期时第一时间送达提醒。"
        primary-label="新增首个告警通道"
        @primary="openCreateWebhookModal"
      />

      <div v-else class="channel-grid grid gap-3">
        <div
          v-for="wh in webhooks"
          :key="wh.id || wh.name"
          class="channel-item"
          :class="{ enabled: wh.enabled }"
        >
          <div class="min-w-0 flex-1">
            <div class="flex flex-wrap items-center gap-1.5">
              <span class="channel-icon"><Webhook aria-hidden="true" /></span>
              <span class="channel-name">{{ wh.name }}</span>
              <StatusBadge
                :label="CHANNEL_LABELS[wh.channel || 'generic'] || wh.channel || '通用回调'"
                tone="info"
                size="xs"
              />
              <StatusBadge
                :tone="wh.enabled ? 'success' : 'neutral'"
                :label="wh.enabled ? '已启用' : '已停用'"
                size="xs"
              />
            </div>
            <div
              class="channel-url truncate font-mono text-xs text-nexus-secondary"
              :title="maskSensitive(wh.url, ui.privacyMask, 18, 6)"
            >
              {{ maskSensitive(wh.url, ui.privacyMask, 18, 6) }}
            </div>
          </div>
          <div class="channel-actions flex flex-wrap items-center gap-2 border-t border-nexus-border pt-3">
            <button
              type="button"
              :disabled="testingWebhookIds.has(wh.id || wh.name)"
              class="inline-flex min-h-[32px] items-center gap-1 rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 text-[11px] font-medium text-nexus-text transition hover:border-blue-500/40 disabled:opacity-45 sm:min-h-0 sm:px-2"
              @click="testWebhook(wh)"
            >
              <LoaderCircle v-if="testingWebhookIds.has(wh.id || wh.name)" aria-hidden="true" class="motion-safe:animate-spin" />
              <Send v-else aria-hidden="true" />
              {{ testingWebhookIds.has(wh.id || wh.name) ? "派发中" : "测试" }}
            </button>
            <button
              type="button"
              :disabled="updateWebhooksMutation.isPending.value"
              class="inline-flex min-h-[32px] items-center gap-1 rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 text-[11px] text-nexus-secondary transition hover:border-blue-500/40 hover:text-nexus-text sm:min-h-0 sm:px-2"
              title="编辑通道名称、平台或回调地址"
              @click="openEditWebhookModal(wh)"
            >
              <Pencil class="h-3 w-3" />
              编辑
            </button>
            <button
              type="button"
              :disabled="updateWebhooksMutation.isPending.value"
              class="min-h-[32px] rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 text-[11px] text-nexus-muted transition hover:text-nexus-text sm:min-h-0 sm:px-2"
              @click="toggleWebhookEnabled(wh)"
            >
              <Power aria-hidden="true" />{{ wh.enabled ? "停用" : "启用" }}
            </button>
            <button
              type="button"
              :disabled="updateWebhooksMutation.isPending.value"
              class="inline-flex min-h-[32px] min-w-[32px] items-center justify-center rounded-lg border border-rose-500/30 bg-rose-500/10 p-1 text-rose-600 transition hover:bg-rose-500/20 dark:text-rose-400 sm:min-h-0 sm:min-w-0 sm:p-1.5"
              title="删除通道"
              aria-label="删除该告警通道"
              @click="prepareDeleteWebhook(wh)"
            >
              <Trash2 class="h-3 w-3" />
            </button>
          </div>
        </div>
      </div>
    </section>

    <!-- 新增 / 编辑告警通道弹窗 -->
    <ModalDialog
      v-model:open="webhookModalOpen"
      :title="editingWebhookTarget ? '编辑外部告警通知通道' : '新增外部告警通知通道'"
      subtitle="回调地址入库后自动脱敏保存，支持即时测试连通性"
      size="sm"
      :busy="updateWebhooksMutation.isPending.value"
    >
      <template #icon><span class="setting-mark alerts"><Bell aria-hidden="true" /></span></template>
      <form novalidate class="notification-form space-y-3.5 text-xs" @submit.prevent="submitWebhookForm">
        <label class="block space-y-1">
          <span class="font-medium text-nexus-muted">通道名称</span>
          <input
            v-model="webhookForm.name"
            data-autofocus
            type="text"
            maxlength="40"
            :disabled="updateWebhooksMutation.isPending.value"
            placeholder="例如：运维飞书值班群"
            class="nexus-input"
          />
        </label>
        <label class="block space-y-1">
          <span class="font-medium text-nexus-muted">通知平台类型</span>
          <select v-model="webhookForm.channel" :disabled="updateWebhooksMutation.isPending.value" class="nexus-select">
            <option value="generic">通用 HTTP 回调（JSON）</option>
            <option value="feishu">飞书群机器人</option>
            <option value="dingtalk">钉钉群机器人</option>
            <option value="wecom">企业微信群机器人</option>
            <option value="telegram">Telegram 机器人</option>
            <option value="discord">Discord 频道回调</option>
          </select>
        </label>
        <div class="space-y-1">
          <div class="flex items-center justify-between gap-2">
            <label for="webhook-url-input" class="font-semibold text-nexus-text">回调地址（HTTP / HTTPS）</label>
            <button
              v-if="ui.privacyMask"
              type="button"
              class="inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-[11px] text-nexus-secondary transition hover:bg-nexus-elevated hover:text-nexus-text"
              :aria-pressed="revealWebhookUrl"
              @click="revealWebhookUrl = !revealWebhookUrl"
            >
              <EyeOff v-if="revealWebhookUrl" class="h-3 w-3" aria-hidden="true" />
              <Eye v-else class="h-3 w-3" aria-hidden="true" />
              {{ revealWebhookUrl ? "隐藏地址" : "临时显示" }}
            </button>
          </div>
          <input
            id="webhook-url-input"
            v-model="webhookForm.url"
            :type="maskWebhookUrlInput ? 'password' : 'url'"
            :disabled="updateWebhooksMutation.isPending.value"
            autocomplete="off"
            placeholder="https://open.feishu.cn/open-apis/bot/v2/hook/..."
            class="nexus-input font-mono"
          />
        </div>
        <label class="setting-toggle">
          <input v-model="webhookForm.enabled" :disabled="updateWebhooksMutation.isPending.value" type="checkbox" class="setting-switch" />
          <span>{{ editingWebhookTarget ? "启用此告警通道派发" : "创建后立即启用告警派发" }}</span>
        </label>

        <div
          v-if="webhookFormError"
          role="alert"
          class="flex items-center gap-1.5 rounded-xl border border-rose-500/35 bg-rose-500/10 px-3 py-2 text-[11px] text-rose-700 dark:text-rose-300"
        >
          <AlertCircle class="h-3.5 w-3.5 shrink-0 text-rose-500" />
          <span>{{ webhookFormError }}</span>
        </div>

        <div class="notification-actions flex flex-wrap justify-end gap-2 border-t border-nexus-border pt-3">
          <button :disabled="updateWebhooksMutation.isPending.value" type="button" class="nexus-btn-secondary py-1.5" @click="webhookModalOpen = false">取消</button>
          <button type="submit" :disabled="updateWebhooksMutation.isPending.value || unresolvedTarget" class="nexus-btn-primary py-1.5">
            {{ updateWebhooksMutation.isPending.value ? "保存中..." : editingWebhookTarget ? "更新通道" : "保存通道" }}
          </button>
        </div>
      </form>
    </ModalDialog>

    <ConfirmActionModal
      :open="pendingDeleteWebhook !== null"
      title="确认删除告警通知通道"
      :description="`确定移除告警通道「${pendingDeleteWebhook?.item.name || ''}」（${CHANNEL_LABELS[pendingDeleteWebhook?.item.channel || 'generic'] || '通用回调'}）？移除后该通道将不再接收节点异常与临期算力提醒。${deleteConflict}`"
      confirm-label="确认删除"
      :loading="updateWebhooksMutation.isPending.value"
      @update:open="(v) => { if (!v) pendingDeleteWebhook = null; }"
      @confirm="pendingDeleteWebhook && deleteWebhookItem(pendingDeleteWebhook)"
    />
  </div>
</template>

<style scoped>
.channel-grid { grid-template-columns: repeat(auto-fit, minmax(min(100%, 23rem), 1fr)); }
.channels-empty {
  border: 1px dashed var(--nexus-border-strong);
  border-radius: .875rem;
  background: radial-gradient(ellipse at top,var(--nexus-accent-soft),transparent 72%);
}
.channel-item {
  display: flex;
  flex-direction: column;
  gap: .875rem;
  min-width: 0;
  padding: var(--panel-gutter);
  border-radius: .875rem;
  border: 1px solid var(--nexus-border);
  font-size: var(--panel-small);
  background: var(--nexus-bg);
}
.channel-item.enabled { background: linear-gradient(120deg, rgb(10 174 133 / .055), transparent 55%), var(--nexus-surface); }
.channel-item:focus-within { border-color: var(--nexus-accent); }
.channel-name { font-size: calc(.9375rem * var(--nexus-font-scale)); font-weight: 650; color: var(--nexus-text); }
.channel-icon {
  display: grid;
  place-items: center;
  flex: none;
  width: 2rem;
  height: 2rem;
  border-radius: .625rem;
  color: var(--nexus-secondary);
  background: var(--nexus-elevated);
}
.channel-icon svg { width: 1.125rem; height: 1.125rem; }
.enabled .channel-icon { @apply bg-emerald-500/10 text-emerald-700 dark:text-emerald-300; }
.channel-url {
  margin-top: .75rem;
  border: 1px solid var(--nexus-border);
  border-radius: .625rem;
  padding: .5rem .625rem;
  background: rgb(var(--nexus-elevated-rgb) / .6);
}
.channel-actions button {
  display: inline-flex;
  align-items: center;
  gap: .375rem;
  min-height: var(--nexus-control-size);
  font-size: var(--panel-small);
  justify-content: center;
}
.channel-actions svg { flex: none; width: 1.125em; height: 1.125em; }
.channel-actions button:first-child { color: var(--nexus-accent); }
.channel-actions button:last-child { margin-inline-start: auto; min-width: var(--nexus-control-size); }
.notification-form { overflow-wrap: anywhere; }
.notification-form label > span { font-weight: 600; color: var(--nexus-text); }
.notification-form :is(.nexus-input,.nexus-select) { min-height: 2.5rem; }
@media (max-width: 639px), (pointer: coarse) {
  .channel-actions { gap: 6px; }
  .channel-actions button:not(:last-child) { flex: 1 1 auto; padding-inline: 5px; }
  .channel-actions button:last-child { min-width: 2.75rem; }
  .notification-actions button { flex: 1 1 auto; min-height: 2.75rem; }
}
</style>
