<script setup lang="ts">
// 系统操作审计日志分页表子组件（支持中文化动作副标、翻页防闪烁、点击行展开完整详情与一键复制、筛选重置）
import { computed, onBeforeUnmount, ref, watch } from "vue";
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
import { keepPreviousData, useQuery } from "@tanstack/vue-query";
import { ChevronDown, ChevronLeft, ChevronRight, RefreshCw, Search } from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import { formatRecordTime } from "./ledgerRecords";
import type { components } from "@/shared/api/schema.generated";
import CopyButton from "@/shared/components/CopyButton.vue";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import EmptyState from "@/shared/components/EmptyState.vue";

type AuditLogOut = components["schemas"]["AuditLogOut"];

interface AuditListRes {
  items: AuditLogOut[] | null;
  total: number;
}

const ACTION_LABEL_MAP: Record<string, string> = {
  "auth.setup": "初始化管理员口令",
  "auth.login": "管理员登录",
  "auth.login_failed": "登录口令校验失败",
  "auth.logout": "管理员退出登录",
  "auth.change_password": "修改管理员口令",
  "auth.revoke_session": "吊销单台设备会话",
  "auth.revoke_other_sessions": "踢出其余登录设备",
  "auth.clear_lockouts": "清除登录防爆破锁定",
  "settings.update": "更新系统常规设置",
  "gateway.config_update": "修改统一网关路由策略",
  "gateway.key_create": "签发网关访问密钥",
  "gateway.key_delete": "吊销网关访问密钥",
  "backup.export": "导出脱敏配置备份",
  "backup.restore": "恢复脱敏配置快照",
  "ledger.prune": "清理历史算力流水",
  "accounts.create": "新增算力账号",
  "accounts.delete": "删除算力账号",
  "pool.stop_node": "停机结算显卡节点",
  "racer.start": "发起并发抢卡任务"
};

const props = defineProps<{
  /** 统计窗口天数 */
  days: number;
}>();

const pageSize = ref<number>(15);
const page = ref(1);
const jumpPageInput = ref("");
const actionFilter = defineModel<string>("actionFilter", { default: "" });
const debouncedAction = ref(actionFilter.value.trim());
const statusFilter = defineModel<string>("statusFilter", { default: "" });
const expandedRowId = ref<string | null>(null);
const sectionRef = ref<HTMLElement | null>(null);

const hasActiveFilter = computed(() => Boolean(actionFilter.value.trim() || statusFilter.value));

let actionTimer: number | undefined;
watch(actionFilter, (val) => {
  window.clearTimeout(actionTimer);
  actionTimer = window.setTimeout(() => {
    debouncedAction.value = val.trim();
  }, 280);
});
onBeforeUnmount(() => {
  window.clearTimeout(actionTimer);
});

watch(
  () => [props.days, debouncedAction.value, statusFilter.value, pageSize.value],
  () => {
    page.value = 1;
    expandedRowId.value = null;
  }
);

const queryUrl = computed(() => {
  const qs = new URLSearchParams({
    days: String(props.days),
    limit: String(pageSize.value),
    offset: String((page.value - 1) * pageSize.value)
  });
  if (debouncedAction.value) qs.set("action", debouncedAction.value);
  if (statusFilter.value) qs.set("status", statusFilter.value);
  return `/api/ledger/audit?${qs.toString()}`;
});

const auditQuery = useQuery({
  queryKey: computed(() => ["ledger-audit", queryUrl.value]),
  queryFn: () => apiFetch<AuditListRes>(queryUrl.value),
  placeholderData: keepPreviousData
});

const items = computed<AuditLogOut[]>(() => auditQuery.data.value?.items ?? []);
const total = computed(() => auditQuery.data.value?.total ?? 0);
const totalPages = computed(() => Math.max(1, Math.ceil(total.value / pageSize.value)));
// 清理或筛选后总页数变少时把当前页拉回范围内，避免停在越界空页。
watch(totalPages, (maxPage) => {
  if (page.value > maxPage) page.value = maxPage;
});

function goPage(next: number): void {
  const clamped = Math.max(1, Math.min(totalPages.value, Math.round(next)));
  if (clamped === page.value) return;
  page.value = clamped;
  expandedRowId.value = null;
  sectionRef.value?.scrollIntoView({ behavior: "smooth", block: "start" });
}

function submitJumpPage(): void {
  const parsed = Number(jumpPageInput.value);
  if (Number.isFinite(parsed) && parsed >= 1) {
    goPage(parsed);
  }
  jumpPageInput.value = "";
}

function resetFilters(): void {
  actionFilter.value = "";
  debouncedAction.value = "";
  statusFilter.value = "";
}

function toggleExpand(id: string): void {
  expandedRowId.value = expandedRowId.value === id ? null : id;
}

function resolveActionLabel(action: string): string {
  const key = (action || "").trim().toLowerCase();
  if (ACTION_LABEL_MAP[key]) return ACTION_LABEL_MAP[key];
  if (key.startsWith("auth.")) return "认证与会话治理";
  if (key.startsWith("settings.")) return "系统设置变更";
  if (key.startsWith("gateway.")) return "网关密钥与路由";
  if (key.startsWith("backup.")) return "配置备份与迁移";
  if (key.startsWith("ledger.")) return "账本运维操作";
  if (key.startsWith("accounts.")) return "账号保险库操作";
  if (key.startsWith("pool.")) return "显卡池节点操作";
  if (key.startsWith("racer.")) return "多区域抢卡操作";
  if (key.startsWith("proxies.")) return "代理节点池操作";
  return action || "系统动作";
}

function resolveAuditStatusMeta(raw: string): {
  tone: "success" | "danger" | "warning" | "neutral";
  label: string;
} {
  const s = (raw || "").trim().toLowerCase();
  if (s === "ok" || s === "success") return { tone: "success", label: "成功" };
  if (s === "failed" || s === "error" || s === "denied") {
    return { tone: "danger", label: "失败" };
  }
  if (s === "warning") return { tone: "warning", label: "告警" };
  return { tone: "neutral", label: raw || "记录" };
}

function buildCopyAudit(row: AuditLogOut): string {
  return [
    `时间：${formatRecordTime(row.created_at)}`,
    `主体：${row.actor || "系统"}`,
    `动作：${resolveActionLabel(row.action)}（${row.action}）`,
    `资源：${row.resource || "--"}`,
    `结果：${resolveAuditStatusMeta(row.status).label}`,
    `详情：${row.detail || "--"}`
  ].join("\n");
}
</script>

<template>
  <section ref="sectionRef" class="ledger-table nexus-card space-y-4 rounded-2xl p-5">
    <!-- 顶部筛选栏（加宽搜索框确保占位提示完整可见） -->
    <div class="table-tools flex flex-wrap items-center justify-between gap-3">
      <div class="flex w-full flex-wrap items-center gap-2 text-xs sm:w-auto">
        <div class="relative w-full sm:w-auto sm:min-w-[280px]">
          <Search class="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-nexus-muted" />
          <input
            v-model="actionFilter"
            type="text"
            aria-label="按动作标识筛选审计日志"
            placeholder="按动作标识筛选（如 auth / settings）..."
            class="nexus-input bg-nexus-bg py-1.5 pl-8 pr-3"
          />
        </div>

        <select
          v-model="statusFilter"
          aria-label="按执行状态筛选审计日志"
          class="nexus-select w-auto bg-nexus-bg px-3 py-1.5"
        >
          <option value="">全部状态</option>
          <option value="ok">正常通过</option>
          <option value="success">执行成功</option>
          <option value="failed">执行失败</option>
          <option value="error">异常报错</option>
        </select>

        <button
          v-if="hasActiveFilter"
          type="button"
          class="text-xs font-medium text-sky-600 hover:underline dark:text-sky-400"
          @click="resetFilters"
        >
          重置筛选
        </button>
      </div>

      <div class="flex items-center gap-2 text-xs text-nexus-muted">
        <span class="font-mono tabular-nums">共 {{ total }} 条审计</span>
        <button
          type="button"
          class="nexus-btn-secondary px-2.5 py-1.5"
          @click="auditQuery.refetch()"
        >
          <RefreshCw class="h-3.5 w-3.5" :class="auditQuery.isFetching.value ? 'animate-spin' : ''" />
          刷新
        </button>
      </div>
    </div>

    <QueryErrorBanner
      v-if="auditQuery.isError.value && items.length === 0"
      :message="auditQuery.error.value instanceof Error ? auditQuery.error.value.message : undefined"
      :retrying="auditQuery.isFetching.value"
      @retry="auditQuery.refetch()"
    />
    <EmptyState
      v-else-if="!auditQuery.isLoading.value && items.length === 0"
      :title="hasActiveFilter ? '当前筛选下暂无匹配审计日志' : '所选窗口内暂无系统审计日志'"
      :description="
        hasActiveFilter
          ? '可点击下方一键重置动作与状态筛选，查看全部关键操作留痕。'
          : '登录鉴权、配置变更、密钥签发与备份恢复等关键治理动作均会自动留痕。'
      "
      :illustration="hasActiveFilter ? 'search' : 'shield'"
      :primary-label="hasActiveFilter ? '一键重置筛选' : undefined"
      compact
      @primary="resetFilters"
    />

    <template v-else>
      <!-- 手机端零横滚审计日志卡片列表（<768px） -->
      <div
        class="space-y-2.5 transition-opacity duration-150 md:hidden"
        :class="auditQuery.isPlaceholderData.value ? 'opacity-65' : 'opacity-100'"
      >
        <div
          v-for="row in items"
          :key="row.id"
          class="mobile-entry rounded-xl border border-nexus-border bg-nexus-elevated/35 p-3.5 text-xs transition-colors"
          :class="expandedRowId === row.id ? 'border-sky-500/45 bg-sky-500/5' : ''"
        >
          <button
            type="button"
            class="w-full text-left"
            :aria-expanded="expandedRowId === row.id"
            @click="toggleExpand(row.id)"
          >
            <div class="flex items-start justify-between gap-2">
              <div class="min-w-0">
                <div class="flex flex-wrap items-center gap-1.5">
                  <span class="font-semibold text-nexus-text">{{ resolveActionLabel(row.action) }}</span>
                  <StatusBadge
                    :tone="resolveAuditStatusMeta(row.status).tone"
                    :label="resolveAuditStatusMeta(row.status).label"
                    size="xs"
                  />
                </div>
                <div class="mt-0.5 font-mono text-[10px] text-sky-600/85 dark:text-sky-400/85">{{ row.action }}</div>
              </div>
              <ChevronDown
                class="mt-0.5 h-4 w-4 shrink-0 text-nexus-muted transition-transform duration-150"
                :class="expandedRowId === row.id ? 'rotate-180 text-sky-500' : ''"
              />
            </div>

            <div class="mt-2 flex flex-wrap items-center justify-between gap-2 text-[11px] text-nexus-muted">
              <span class="truncate">主体：{{ row.actor || "系统" }}</span>
              <span class="shrink-0 font-mono num-tabular">{{ formatRecordTime(row.created_at) }}</span>
            </div>
            <p class="mt-1 line-clamp-2 break-words text-[11px] text-nexus-secondary">
              {{ row.detail || row.resource || "点击展开查看详情" }}
            </p>
          </button>

          <div
            v-if="expandedRowId === row.id"
            class="mt-2.5 space-y-2 border-t border-nexus-border/70 pt-2.5"
          >
            <div v-if="row.resource" class="break-all font-mono text-[10px] text-nexus-muted">
              资源：{{ row.resource }}
            </div>
            <p class="whitespace-pre-wrap break-words text-xs leading-relaxed text-nexus-text">
              {{ row.detail || "该审计记录未附带额外详情说明。" }}
            </p>
            <div class="flex justify-end">
              <CopyButton :text="buildCopyAudit(row)" label="复制详情" toast-target="操作审计详情" size="xs" />
            </div>
          </div>
        </div>
      </div>

      <!-- 平板及桌面端七列高清表格（≥768px） -->
      <div
        class="hidden overflow-x-auto rounded-xl border border-nexus-border transition-opacity duration-150 md:block"
        :class="auditQuery.isPlaceholderData.value ? 'opacity-65' : 'opacity-100'"
      >
      <table aria-label="系统操作审计" class="w-full min-w-[760px] border-collapse text-left text-xs">
        <thead>
          <tr class="border-b border-nexus-border bg-nexus-elevated/60 text-nexus-muted">
            <th class="w-8 px-2 py-2.5 font-medium" aria-label="展开" />
            <th class="px-3 py-2.5 font-medium">操作时间</th>
            <th class="px-3 py-2.5 font-medium">执行主体</th>
            <th class="px-3 py-2.5 font-medium">治理动作</th>
            <th class="px-3 py-2.5 font-medium">目标资源</th>
            <th class="px-3 py-2.5 font-medium">结果</th>
            <th class="px-3 py-2.5 font-medium">操作详情（点击行展开）</th>
          </tr>
        </thead>
        <tbody class="divide-y divide-nexus-border/70">
          <template v-for="row in items" :key="row.id">
            <tr
              class="cursor-pointer transition-colors hover:bg-nexus-elevated/45"
              tabindex="0"
              :aria-expanded="expandedRowId === row.id"
              @keydown.enter.prevent="toggleExpand(row.id)"
              @keydown.space.prevent="toggleExpand(row.id)"
              :class="expandedRowId === row.id ? 'bg-sky-500/6' : ''"
              @click="toggleExpand(row.id)"
            >
              <td class="px-2 py-2.5 text-center text-nexus-muted">
                <ChevronDown
                  class="inline-block h-3.5 w-3.5 transition-transform duration-150"
                  :class="expandedRowId === row.id ? 'rotate-180 text-sky-500' : ''"
                />
              </td>
              <td class="whitespace-nowrap px-3 py-2.5 font-mono text-[11px] text-nexus-muted tabular-nums">
                {{ formatRecordTime(row.created_at) }}
              </td>
              <td class="whitespace-nowrap px-3 py-2.5 font-medium text-nexus-text">
                {{ row.actor || "系统" }}
              </td>
              <td class="whitespace-nowrap px-3 py-2.5">
                <div class="font-medium text-nexus-text">{{ resolveActionLabel(row.action) }}</div>
                <div class="font-mono text-[10px] text-sky-600/85 dark:text-sky-400/85">{{ row.action }}</div>
              </td>
              <td class="max-w-[200px] truncate px-3 py-2.5 font-mono text-[11px] text-nexus-muted" :title="row.resource">
                {{ row.resource || "--" }}
              </td>
              <td class="whitespace-nowrap px-3 py-2.5">
                <StatusBadge
                  :tone="resolveAuditStatusMeta(row.status).tone"
                  :label="resolveAuditStatusMeta(row.status).label"
                  size="xs"
                />
              </td>
              <td class="max-w-[440px] truncate px-3 py-2.5 text-nexus-text" :title="row.detail">
                {{ row.detail || "--" }}
              </td>
            </tr>
            <!-- 点击任意行展开完整审计详情与一键复制 -->
            <tr v-if="expandedRowId === row.id" class="bg-nexus-elevated/35">
              <td colspan="7" class="px-4 py-3">
                <div class="flex flex-wrap items-start justify-between gap-3 rounded-xl border border-nexus-border bg-nexus-surface/90 p-3 text-xs">
                  <div class="min-w-0 flex-1 space-y-1.5">
                    <div class="flex flex-wrap items-center gap-2 text-[11px] text-nexus-muted">
                      <span class="font-semibold text-nexus-text">{{ resolveActionLabel(row.action) }}</span>
                      <span class="rounded bg-nexus-elevated px-1.5 py-0.5 font-mono text-[10px]">{{ row.action }}</span>
                      <span v-if="row.resource" class="font-mono break-all">资源：{{ row.resource }}</span>
                    </div>
                    <p class="whitespace-pre-wrap break-words leading-relaxed text-nexus-text">
                      {{ row.detail || "该审计记录未附带额外详情说明。" }}
                    </p>
                  </div>
                  <div class="shrink-0" @click.stop>
                    <CopyButton :text="buildCopyAudit(row)" label="复制详情" toast-target="操作审计详情" size="xs" />
                  </div>
                </div>
              </td>
            </tr>
          </template>
        </tbody>
      </table>
      </div>
    </template>

    <!-- 分页器（支持 15/30/50 每页条数切换、首末页与直达跳页） -->
    <div v-if="total > 15" class="flex min-w-0 flex-wrap items-center justify-between gap-3 border-t border-nexus-border pt-3 text-xs text-nexus-muted">
      <div class="flex flex-wrap items-center gap-2">
        <span class="font-mono tabular-nums">第 {{ page }} / {{ totalPages }} 页（共 {{ total }} 条）</span>
        <select
          v-model.number="pageSize"
          aria-label="每页显示审计日志条数"
          class="nexus-select w-auto rounded-lg bg-nexus-surface px-2 py-1 text-[11px]"
        >
          <option :value="15">15 条/页</option>
          <option :value="30">30 条/页</option>
          <option :value="50">50 条/页</option>
        </select>
      </div>
      <div v-if="totalPages > 1" class="flex flex-wrap items-center gap-1.5">
        <button
          type="button"
          :disabled="page <= 1"
          class="min-h-[34px] rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 text-[11px] text-nexus-text transition hover:bg-nexus-elevated disabled:cursor-not-allowed disabled:opacity-45 sm:min-h-0 sm:px-2"
          @click="goPage(1)"
        >
          首页
        </button>
        <button
          type="button"
          :disabled="page <= 1"
          class="inline-flex min-h-[34px] items-center gap-0.5 rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 text-[11px] text-nexus-text transition hover:bg-nexus-elevated disabled:cursor-not-allowed disabled:opacity-45 sm:min-h-0 sm:px-2"
          @click="goPage(page - 1)"
        >
          <ChevronLeft class="h-3.5 w-3.5" />
          上一页
        </button>
        <form class="inline-flex items-center gap-1" @submit.prevent="submitJumpPage">
          <input
            v-model="jumpPageInput"
            type="number"
            min="1"
            :max="totalPages"
            placeholder="页码"
            aria-label="跳转到指定页码"
            class="nexus-input w-14 rounded-lg bg-nexus-bg px-2 py-1 text-center font-mono text-[11px] num-tabular"
          />
          <button
            type="submit"
            class="min-h-[34px] rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 text-[11px] text-nexus-text transition hover:bg-nexus-elevated sm:min-h-0 sm:px-2"
          >
            跳转
          </button>
        </form>
        <button
          type="button"
          :disabled="page >= totalPages"
          class="inline-flex min-h-[34px] items-center gap-0.5 rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 text-[11px] text-nexus-text transition hover:bg-nexus-elevated disabled:cursor-not-allowed disabled:opacity-45 sm:min-h-0 sm:px-2"
          @click="goPage(page + 1)"
        >
          下一页
          <ChevronRight class="h-3.5 w-3.5" />
        </button>
        <button
          type="button"
          :disabled="page >= totalPages"
          class="rounded-lg border border-nexus-border bg-nexus-surface px-2 py-1 text-[11px] text-nexus-text transition hover:bg-nexus-elevated disabled:cursor-not-allowed disabled:opacity-45"
          @click="goPage(totalPages)"
        >
          末页
        </button>
      </div>
    </div>
  </section>
</template>
