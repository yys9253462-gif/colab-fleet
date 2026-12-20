<script setup lang="ts">
import "./settingsOperations.css";
import { computed, ref, watch } from "vue";
import { useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import { Clock3, LogOut, Monitor, RefreshCw, ShieldAlert, ShieldCheck, Unlock, XCircle } from "lucide-vue-next";
import { ApiError, apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import ConfirmActionModal from "@/shared/components/ConfirmActionModal.vue";
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import { useAuthStore, type SessionItemModel } from "@/shared/stores/authStore";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatDateTime, formatDuration } from "@/shared/utils/format";
import PasswordSettingsPanel from "./PasswordSettingsPanel.vue";

type LockoutEntry = components["schemas"]["LockoutEntry"];

interface SessionsRes {
  server_time?: string;
  items: SessionItemModel[] | null;
  total: number;
}

interface LockoutsRes {
  window_seconds: number;
  max_attempts: number;
  items: LockoutEntry[] | null;
}

const ui = useUiStore();
const auth = useAuthStore();
const queryClient = useQueryClient();

const revokeConfirmOpen = ref(false);
const pendingRevokeSession = ref<SessionItemModel | null>(null);
const revokingPrefix = ref<string | null>(null);
const nowMs = ref(Date.now());

const sessionsQuery = useQuery({
  queryKey: ["settings-auth-sessions"],
  queryFn: async () => {
    let serverTime: number | undefined;
    const data = await apiFetch<SessionsRes>("/api/auth/sessions", {
      onServerDate: value => { serverTime = value; }
    });
    const timestamp = Date.parse(data.server_time ?? "");
    if (Number.isFinite(timestamp)) serverTime = timestamp;
    return { ...data, serverTime, receivedAt: performance.now(), localTime: Date.now() };
  }
});

const lockoutsQuery = useQuery({
  queryKey: ["settings-auth-lockouts"],
  queryFn: ({ signal }) => apiFetch<LockoutsRes>("/api/auth/lockouts", { signal }),
  retry: false
});

function sessionDeadline(item: SessionItemModel): number {
  const deadline = Date.parse(item.expires_at);
  // 保留服务端返回、但本机无法解析到期时间的旧记录，倒计时显示「未知」。
  return Number.isFinite(deadline) ? deadline : Infinity;
}

// 用响应时间锚定本次快照，以单调时钟推进。缺 Date 时保留服务端刚确认有效、
// 但按本机时间已过期的记录，避免设备时钟超前导致刚加载就误删设备。
const sessions = computed(() => {
  const snapshot = sessionsQuery.data.value;
  if (!snapshot?.items) return [];
  return snapshot.items.filter(item => {
    const end = sessionDeadline(item);
    return end > nowMs.value || (snapshot.serverTime === undefined && end <= snapshot.localTime);
  });
});
const lockoutNowMs = ref(Date.now());
const lockouts = computed(() => {
  const ageSeconds = Math.max(0, Math.floor((lockoutNowMs.value - lockoutsQuery.dataUpdatedAt.value) / 1000));
  return (lockoutsQuery.data.value?.items ?? []).map(row => ({
    ...row,
    retry_after_seconds: Math.max(0, row.retry_after_seconds - ageSeconds)
  }));
});
const otherSessionCount = computed(() => sessions.value.filter((s) => !s.is_current).length);

watch([lockoutsQuery.data, lockoutsQuery.dataUpdatedAt], ([snapshot, receivedAt], _, onCleanup) => {
  const deadlines = (snapshot?.items ?? [])
    .filter(row => row.is_locked && row.retry_after_seconds > 0)
    .map(row => receivedAt + row.retry_after_seconds * 1000);
  if (!deadlines.length) return;

  let timer: number | undefined;
  let checkedThrough = receivedAt;
  function tick() {
    window.clearTimeout(timer);
    if (document.hidden) return;
    const now = Date.now();
    lockoutNowMs.value = now;
    if (deadlines.some(at => at > checkedThrough && at <= now)) {
      checkedThrough = now;
      if (!lockoutsQuery.isError.value) void lockoutsQuery.refetch({ cancelRefetch: false });
    }
    if (deadlines.some(at => at > now)) {
      timer = window.setTimeout(tick, 1000 - Math.max(0, now - receivedAt) % 1000);
    }
  }
  tick();
  document.addEventListener("visibilitychange", tick);
  onCleanup(() => {
    window.clearTimeout(timer);
    document.removeEventListener("visibilitychange", tick);
  });
}, { immediate: true });

watch(sessionsQuery.data, (snapshot, _, onCleanup) => {
  if (!snapshot) return;
  const items = snapshot.items ?? [];
  const baseTime = snapshot.serverTime ?? snapshot.localTime;
  const receivedAt = snapshot.receivedAt;
  let timer: number | undefined;
  const wallAt = snapshot.localTime;
  let lastCalibration = -Infinity;
  function tick() {
    window.clearTimeout(timer);
    if (document.hidden) return;
    const elapsed = Math.max(0, performance.now() - receivedAt);
    const drift = Date.now() - wallAt - elapsed;
    const unverified = snapshot?.serverTime === undefined && items.some(item => sessionDeadline(item) <= wallAt);
    const needsCalibration = drift > 5000 || unverified;
    // 挂钟可能被手动调整，仅用漂移触发校时，避免按本机时间误删有效会话。
    if (needsCalibration && elapsed - lastCalibration >= 60_000 && (drift > 5000 || elapsed >= 60_000)) {
      lastCalibration = elapsed;
      void sessionsQuery.refetch({ cancelRefetch: false });
    }
    const now = baseTime + elapsed;
    nowMs.value = now;
    let next = Infinity;
    for (const item of items) {
      const deadline = sessionDeadline(item);
      if (deadline > now && deadline < next) next = deadline;
    }
    if (Number.isFinite(next) || needsCalibration) {
      timer = window.setTimeout(tick, Math.min(60_000, next - now));
    }
  }
  tick();
  document.addEventListener("visibilitychange", tick);
  onCleanup(() => {
    window.clearTimeout(timer);
    document.removeEventListener("visibilitychange", tick);
  });
}, { immediate: true });

watch(sessions, active => {
  const target = pendingRevokeSession.value;
  if (!revokeSingleMutation.isPending.value && target && !active.some(item => item.token_prefix === target.token_prefix && !item.is_current)) {
    pendingRevokeSession.value = null;
  }
  if (!revokeOthersMutation.isPending.value && otherSessionCount.value === 0) revokeConfirmOpen.value = false;
});

function formatRemainingExpiry(expiresAt: string): { text: string; urgent: boolean } {
  const ts = Date.parse(expiresAt);
  if (!Number.isFinite(ts)) return { text: "未知", urgent: false };
  const diffSec = Math.ceil((ts - nowMs.value) / 1000);
  if (diffSec <= 0 && sessionsQuery.data.value?.serverTime === undefined) return { text: "待核对", urgent: true };
  if (diffSec <= 0) return { text: "已过期", urgent: true };
  const days = Math.floor(diffSec / 86400);
  const hours = Math.floor((diffSec % 86400) / 3600);
  const mins = Math.floor((diffSec % 3600) / 60);
  if (days >= 1) return { text: `剩 ${days} 天 ${hours} 小时`, urgent: false };
  if (hours >= 1) return { text: `剩 ${hours} 小时 ${mins} 分`, urgent: hours < 12 };
  return { text: `剩 ${Math.max(1, mins)} 分钟`, urgent: true };
}

const revokeSingleMutation = useMutation({
  mutationFn: (prefix: string) => {
    revokingPrefix.value = prefix;
    return apiFetch<{ ok: boolean; message?: string }>(
      `/api/auth/sessions/${encodeURIComponent(prefix)}`,
      { method: "DELETE" }
    );
  },
  onSuccess: (res, prefix) => {
    if (pendingRevokeSession.value?.token_prefix === prefix) pendingRevokeSession.value = null;
    ui.notify("success", res.message || `已吊销设备会话 ${prefix}`);
    void auth.refreshStatus();
    void queryClient.invalidateQueries({ queryKey: ["settings-auth-sessions"] });
    void queryClient.invalidateQueries({ queryKey: ["system-preflight"] });
  },
  onError: async (err, prefix) => {
    if (err instanceof ApiError && err.status === 404) {
      const refreshed = await sessionsQuery.refetch();
      if (refreshed.isSuccess && !refreshed.data.items?.some((item) => item.token_prefix === prefix)) {
        if (pendingRevokeSession.value?.token_prefix === prefix) pendingRevokeSession.value = null;
        void queryClient.invalidateQueries({ queryKey: ["system-preflight"] });
        ui.notify("info", "该设备会话已结束");
        return;
      }
    }
    ui.notify("error", "吊销该设备会话失败", err instanceof Error ? err.message : "请稍后重试");
  },
  onSettled: () => {
    revokingPrefix.value = null;
  }
});

const revokeOthersMutation = useMutation({
  mutationFn: () =>
    apiFetch<{ revoked_count: number; message: string }>("/api/auth/sessions/revoke-others", {
      method: "POST"
    }),
  onSuccess: (res) => {
    ui.notify(
      "success",
      res.message || "已踢出其余设备会话",
      `共吊销 ${res.revoked_count} 台其他设备`
    );
    revokeConfirmOpen.value = false;
    void auth.refreshStatus();
    void queryClient.invalidateQueries({ queryKey: ["settings-auth-sessions"] });
    void queryClient.invalidateQueries({ queryKey: ["system-preflight"] });
  },
  onError: (err) => {
    ui.notify("error", "踢出其余设备失败", err instanceof Error ? err.message : "请稍后重试");
  }
});

const revocationBusy = computed(() => revokeSingleMutation.isPending.value || revokeOthersMutation.isPending.value);

const clearLockoutsMutation = useMutation({
  mutationFn: () =>
    apiFetch<{ ok: boolean; cleared_sources?: number; message?: string }>(
      "/api/auth/lockouts/clear",
      { method: "POST" }
    ),
  onSuccess: (res) => {
    ui.notify(
      "success",
      res.message || "已清除全部登录防爆破锁定记录",
      typeof res.cleared_sources === "number" ? `释放 ${res.cleared_sources} 个受限来源` : undefined
    );
    void queryClient.invalidateQueries({ queryKey: ["settings-auth-lockouts"] });
    void queryClient.invalidateQueries({ queryKey: ["system-preflight"] });
  },
  onError: (err) => {
    ui.notify("error", "解除锁定失败", err instanceof Error ? err.message : "请稍后重试");
  }
});
</script>

<template>
  <div class="security-sections">
    <PasswordSettingsPanel />

    <!-- 二、活跃管理会话管理（剩余有效倒计时 + 当前本机柔光高亮 + 移动端堆叠卡片） -->
    <section class="ops-panel sessions-panel nexus-card p-5">
      <div class="panel-heading mb-4 flex flex-wrap items-center justify-between gap-2">
        <div class="session-title">
          <span class="ops-symbol" aria-hidden="true"><ShieldCheck /></span>
          <h3 class="text-sm font-semibold text-nexus-text">活跃管理会话</h3>
          <span v-if="sessionsQuery.data.value" class="session-count num-tabular">
            {{ sessions.length }} 台设备
          </span>
        </div>
        <div class="flex flex-wrap items-center gap-2">
          <button type="button" class="nexus-btn-secondary py-1.5" @click="sessionsQuery.refetch()">
            <RefreshCw class="h-3.5 w-3.5" :class="sessionsQuery.isFetching.value ? 'animate-spin text-blue-500' : ''" />
            刷新
          </button>
          <button
            v-if="sessionsQuery.data.value"
            type="button"
            :disabled="revocationBusy || otherSessionCount === 0"
            class="inline-flex items-center gap-1 rounded-xl border border-rose-500/35 bg-rose-500/10 px-3 py-1.5 text-xs font-medium text-rose-600 transition hover:bg-rose-500/18 disabled:cursor-not-allowed disabled:opacity-45 dark:text-rose-300"
            @click="revokeConfirmOpen = true"
          >
            <LogOut class="h-3.5 w-3.5" />
            踢出其余设备（{{ otherSessionCount }}）
          </button>
        </div>
      </div>

      <QueryErrorBanner
        v-if="sessionsQuery.isError.value"
        :title="sessionsQuery.data.value ? '设备列表刷新失败，显示上次读取的结果' : '设备列表读取失败'"
        :message="sessionsQuery.error.value?.message"
        :retrying="sessionsQuery.isFetching.value"
        class="mb-3"
        @retry="sessionsQuery.refetch()"
      />

      <!-- 首次加载骨架占位（彻底杜绝切入安全子页签时先闪空态再跳出列表） -->
      <div v-if="sessionsQuery.isLoading.value && sessions.length === 0" class="space-y-2.5">
        <div v-for="i in 3" :key="i" class="flex items-center justify-between gap-3 rounded-xl border border-nexus-border bg-nexus-surface p-3.5">
          <div class="space-y-1.5">
            <div class="nexus-skeleton h-4 w-36" />
            <div class="nexus-skeleton h-3 w-52" />
          </div>
          <div class="nexus-skeleton h-6 w-20 rounded-lg" />
        </div>
      </div>

      <template v-else-if="sessionsQuery.data.value">
      <!-- 移动端紧凑卡片列表（<640px 彻底告别横滚表格） -->
      <div class="session-rows space-y-2.5 md:hidden">
        <div
          v-for="item in sessions"
          :key="`mob-${item.token_prefix}`"
          class="session-info space-y-2 rounded-xl border p-3.5 text-xs" :data-current="item.is_current"
          :class="
            item.is_current
              ? 'border-emerald-500/35 bg-emerald-500/6'
              : 'border-nexus-border bg-nexus-surface'
          "
        >
          <div class="flex items-center justify-between gap-2">
            <span class="inline-flex items-center gap-1.5 font-mono font-semibold text-nexus-text">
              <Monitor class="h-3.5 w-3.5 text-nexus-muted" />
              {{ item.token_prefix }}
            </span>
            <StatusBadge
              :tone="item.is_current ? 'success' : 'neutral'"
              :label="item.is_current ? '当前本机' : '其余设备'"
              :dot="item.is_current"
              :pulse="item.is_current"
              size="xs"
            />
          </div>
          <div class="session-dates num-tabular">
            <div>签发：{{ formatDateTime(item.created_at) }}</div>
            <div>
              <span
                class="inline-flex items-center gap-1 rounded-full px-2 py-[1px] font-medium"
                :class="
                  formatRemainingExpiry(item.expires_at).urgent
                    ? 'bg-amber-500/15 text-amber-700 dark:text-amber-300'
                    : 'bg-nexus-elevated text-nexus-secondary'
                "
              >
                <Clock3 class="h-3 w-3" />
                {{ formatRemainingExpiry(item.expires_at).text }}
              </span>
            </div>
          </div>
          <div class="flex justify-end border-t border-nexus-border/70 pt-2">
            <span v-if="item.is_current" class="text-[11px] font-medium text-emerald-700 dark:text-emerald-300">当前活跃会话</span>
            <button
              v-else
              type="button"
              :disabled="revocationBusy"
              class="inline-flex items-center gap-1 rounded-lg border border-rose-500/30 bg-rose-500/10 px-2.5 py-1 text-[11px] font-medium text-rose-600 transition hover:bg-rose-500/20 disabled:opacity-45 dark:text-rose-400"
              @click="pendingRevokeSession = item"
            >
              <XCircle class="h-3 w-3" />
              {{ revokingPrefix === item.token_prefix ? "吊销中" : "吊销此设备" }}
            </button>
          </div>
        </div>
      </div>

      <!-- 桌面与平板宽表 -->
      <div class="ops-table hidden md:block">
        <table class="session-table w-full border-collapse text-left text-xs">
          <thead>
            <tr class="border-b border-nexus-border bg-nexus-elevated/60 text-nexus-muted">
              <th class="px-3.5 py-2.5 font-medium">令牌脱敏前缀</th>
              <th class="px-3.5 py-2.5 font-medium">签发时间</th>
              <th class="px-3.5 py-2.5 font-medium">剩余有效期</th>
              <th class="px-3.5 py-2.5 font-medium">设备状态</th>
              <th class="px-3.5 py-2.5 text-right font-medium">操作</th>
            </tr>
          </thead>
          <tbody class="divide-y divide-nexus-border/70">
            <tr
              v-for="item in sessions"
              :key="item.token_prefix"
              class="transition" :data-current="item.is_current"
              :class="item.is_current ? 'bg-emerald-500/6 hover:bg-emerald-500/10' : 'hover:bg-nexus-elevated/40'"
            >
              <td class="px-3.5 py-2.5 font-mono font-medium text-nexus-text"><span class="session-device"><Monitor aria-hidden="true" />{{ item.token_prefix }}</span></td>
              <td class="num-tabular px-3.5 py-2.5 text-[11px] text-nexus-muted">
                {{ formatDateTime(item.created_at) }}
              </td>
              <td class="num-tabular px-3.5 py-2.5 text-[11px]">
                <div class="flex flex-wrap items-center gap-1.5">
                  <span
                    class="inline-flex items-center gap-1 rounded-full px-2 py-[1px] font-medium"
                    :class="
                      formatRemainingExpiry(item.expires_at).urgent
                        ? 'bg-amber-500/15 text-amber-800 dark:text-amber-300'
                        : 'bg-nexus-elevated text-nexus-secondary'
                    "
                  >
                    <Clock3 class="h-3 w-3 shrink-0" />
                    {{ formatRemainingExpiry(item.expires_at).text }}
                  </span>
                  <span class="text-[10px] text-nexus-muted">至 {{ formatDateTime(item.expires_at) }}</span>
                </div>
              </td>
              <td class="px-3.5 py-2.5">
                <StatusBadge
                  :tone="item.is_current ? 'success' : 'neutral'"
                  :label="item.is_current ? '当前本机' : '其余设备'"
                  :dot="item.is_current"
                  :pulse="item.is_current"
                  size="xs"
                />
              </td>
              <td class="px-3.5 py-2.5 text-right">
                <span v-if="item.is_current" class="text-[11px] font-medium text-emerald-700 dark:text-emerald-300">当前会话</span>
                <button
                  v-else
                  type="button"
                  :disabled="revocationBusy"
                  class="inline-flex items-center gap-1 rounded-lg border border-rose-500/30 bg-rose-500/10 px-2.5 py-1 text-[11px] font-medium text-rose-600 transition hover:bg-rose-500/20 disabled:opacity-45 dark:text-rose-400"
                  @click="pendingRevokeSession = item"
                >
                  <XCircle class="h-3 w-3" />
                  {{ revokingPrefix === item.token_prefix ? "吊销中" : "吊销此设备" }}
                </button>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
      </template>
    </section>

    <!-- 三、防爆破登录锁定列表 -->
    <section class="ops-panel lockout-panel nexus-card p-5">
      <div class="panel-heading mb-4 flex flex-wrap items-center justify-between gap-2">
        <div class="flex flex-wrap items-center gap-2">
          <span class="ops-symbol" aria-hidden="true"><ShieldAlert /></span>
          <h3 class="text-sm font-semibold text-nexus-text">登录防爆破锁定监控</h3>
          <span v-if="lockoutsQuery.data.value" class="num-tabular text-[11px] text-nexus-muted">
            统计窗口 {{ lockoutsQuery.data.value.window_seconds }} 秒 · 阈值
            {{ lockoutsQuery.data.value.max_attempts }} 次
          </span>
        </div>
        <div class="flex flex-wrap items-center gap-2">
          <button
            v-if="lockouts.length > 0"
            type="button"
            :disabled="clearLockoutsMutation.isPending.value"
            class="inline-flex items-center gap-1 rounded-xl border border-amber-500/40 bg-amber-500/12 px-3 py-1.5 text-xs font-medium text-amber-700 transition hover:bg-amber-500/20 disabled:opacity-45 dark:text-amber-300"
            @click="clearLockoutsMutation.mutate()"
          >
            <Unlock class="h-3.5 w-3.5" />
            {{ clearLockoutsMutation.isPending.value ? "解除中..." : "一键解除全部锁定" }}
          </button>
          <button type="button" class="nexus-btn-secondary py-1.5" @click="lockoutsQuery.refetch()">
            <RefreshCw class="h-3.5 w-3.5" :class="lockoutsQuery.isFetching.value ? 'animate-spin text-blue-500' : ''" />
            刷新
          </button>
        </div>
      </div>

      <QueryErrorBanner
        v-if="lockoutsQuery.isError.value"
        :title="lockoutsQuery.data.value ? '锁定列表刷新失败，显示上次读取的结果' : '锁定列表读取失败'"
        :message="lockoutsQuery.error.value?.message"
        :retrying="lockoutsQuery.isFetching.value"
        class="mb-3"
        @retry="lockoutsQuery.refetch()"
      />
      <p v-if="lockoutsQuery.isLoading.value" role="status" class="text-xs text-nexus-muted">
        正在读取登录锁定记录…
      </p>
      <div
        v-else-if="lockoutsQuery.data.value && !lockoutsQuery.isError.value && lockouts.length === 0"
        class="lockout-empty"
      >
        <ShieldCheck aria-hidden="true" />
        当前统计窗口内未发现失败登录或被锁定来源。
      </div>
      <p v-else-if="lockoutsQuery.data.value && lockouts.length === 0" class="text-xs text-nexus-muted">
        上次读取时没有锁定记录。
      </p>
      <div v-else-if="lockouts.length > 0" class="ops-table lockout-grid">
        <table class="w-full border-collapse text-left text-xs">
          <thead>
            <tr class="border-b border-nexus-border bg-nexus-elevated/60 text-nexus-muted">
              <th class="px-3.5 py-2.5 font-medium">脱敏来源地址</th>
              <th class="px-3.5 py-2.5 text-right font-medium">连续失败次数</th>
              <th class="px-3.5 py-2.5 font-medium">拦截状态</th>
              <th class="px-3.5 py-2.5 text-right font-medium">剩余冷却</th>
            </tr>
          </thead>
          <tbody class="divide-y divide-nexus-border/70">
            <tr
              v-for="(row, idx) in lockouts"
              :key="`${row.masked_source}:${idx}:${row.is_locked ? 1 : 0}:${row.failed_attempts}:${row.retry_after_seconds}`"
            >
              <td data-label="脱敏来源地址" class="num-tabular px-3.5 py-2.5 font-mono text-nexus-text">{{ row.masked_source }}</td>
              <td data-label="连续失败次数" class="num-tabular px-3.5 py-2.5 text-right font-semibold text-amber-600 dark:text-amber-400">
                {{ row.failed_attempts }} 次
              </td>
              <td data-label="拦截状态" class="px-3.5 py-2.5">
                <StatusBadge
                  :tone="row.is_locked && row.retry_after_seconds > 0 ? 'danger' : 'warning'"
                  :label="!row.is_locked ? '观察计数中' : row.retry_after_seconds > 0 ? '已触发锁定' : '到期待核对'"
                  size="xs"
                />
              </td>
              <td data-label="剩余冷却" class="num-tabular px-3.5 py-2.5 text-right text-nexus-muted">
                {{ row.is_locked ? formatDuration(row.retry_after_seconds) : "--" }}
              </td>
            </tr>
          </tbody>
        </table>
      </div>
    </section>

    <ConfirmActionModal
      v-model:open="revokeConfirmOpen"
      title="踢出其余全部登录设备"
      :description="`确认立即吊销除本机外的 ${otherSessionCount} 个活跃会话吗？被踢出设备需要重新输入管理员口令才可登录。`"
      confirm-label="确认全部踢出"
      :loading="revokeOthersMutation.isPending.value"
      @confirm="revokeOthersMutation.mutate()"
    />

    <ConfirmActionModal
      :open="pendingRevokeSession !== null"
      title="确认吊销指定设备会话"
      :description="`确定强制下线令牌前缀为「${pendingRevokeSession?.token_prefix || ''}」的登录设备吗？该设备需重新验证管理员口令。`"
      confirm-label="确认吊销"
      :loading="revokeSingleMutation.isPending.value"
      @update:open="(v) => { if (!v) pendingRevokeSession = null; }"
      @confirm="pendingRevokeSession && revokeSingleMutation.mutate(pendingRevokeSession.token_prefix)"
    />
  </div>
</template>
