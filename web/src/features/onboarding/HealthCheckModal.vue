<script setup lang="ts">
// 可视化环形安全基线与开箱就绪体检中心弹窗（0~100 动态 SVG 圆环评分、逐项巡检卡片、一键直达修复与脱敏摘要复制）
import { computed, onBeforeUnmount, ref, watch } from "vue";
import { useRouter } from "vue-router";
import { useQueryClient } from "@tanstack/vue-query";
import {
  AlertTriangle,
  ArrowRight,
  CheckCircle2,
  Database,
  RefreshCw,
  ShieldAlert,
  ShieldCheck,
  XCircle
} from "lucide-vue-next";
import { ApiError, apiFetch } from "@/shared/api/client";
import CopyButton from "@/shared/components/CopyButton.vue";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import { formatBytes, formatDateTime } from "@/shared/utils/format";
import { normalizePreflightScore, resolvePreflightGrade } from "@/shared/utils/preflightGrade";

export interface PreflightCheckItem {
  key: string;
  label: string;
  status: "ok" | "pass" | "healthy" | "warn" | "fail" | string;
  detail: string;
  action_route?: string;
}

const TABLE_NAME_CN: Record<string, string> = {
  accounts: "算力账号",
  pool_nodes: "显卡节点",
  recipe_deployments: "模型部署",
  ledger_records: "算力流水",
  audit_logs: "操作审计",
  proxy_nodes: "代理节点",
  gateway_keys: "网关密钥",
  admin_sessions: "活跃会话",
  cu_batches: "额度批次",
  racer_tasks: "抢卡记录",
  racer_presets: "抢卡预设",
  proxy_subscriptions: "代理订阅",
  gateway_requests: "网关调用"
};

function isPassStatus(status?: string): boolean {
  const norm = (status || "").trim().toLowerCase();
  return norm === "ok" || norm === "pass" || norm === "healthy";
}

function isWarnStatus(status?: string): boolean {
  const norm = (status || "").trim().toLowerCase();
  return norm === "warn" || norm === "warning";
}

function formatTableLabel(tbl: string): string {
  return TABLE_NAME_CN[tbl] || tbl;
}

export interface PreflightReport {
  ready_score: number;
  checks: PreflightCheckItem[];
  expiring_soon_cu: number;
  expiring_accounts_count: number;
  recent_failed_logins: number;
  locked_sources_count: number;
  active_sessions_count: number;
  db_size_bytes: number;
  table_counts?: Record<string, number>;
  mode?: string;
  checked_at?: string;
}

interface HealthFallback {
  status?: string;
  version?: string;
  mode?: string;
  database?: string;
}

const props = defineProps<{
  open: boolean;
}>();

const emit = defineEmits<{
  (e: "update:open", val: boolean): void;
}>();

const router = useRouter();
const queryClient = useQueryClient();
const loading = ref(false);
const report = ref<PreflightReport | null>(null);
const fallbackNotice = ref("");
const checkError = ref("");
let activeController: AbortController | null = null;
let checkSeq = 0;

function abortActiveCheck(): void {
  activeController?.abort();
  activeController = null;
}

async function runCheck(fresh = false): Promise<void> {
  abortActiveCheck();
  const seq = ++checkSeq;
  const controller = new AbortController();
  activeController = controller;
  loading.value = true;
  fallbackNotice.value = "";
  checkError.value = "";
  try {
    const endpoint = fresh ? "/api/system/preflight?fresh=true" : "/api/system/preflight";
    const data = await apiFetch<PreflightReport>(endpoint, {
      signal: controller.signal
    });
    if (seq !== checkSeq || controller.signal.aborted) return;
    report.value = data;
    // 回写共享体检缓存，使设置页与总览页同步呈现最新评分与会话数。
    queryClient.setQueryData(["system-preflight"], data);
  } catch (err) {
    if (seq !== checkSeq || controller.signal.aborted) return;
    // 仅当旧版后端未实现 /api/system/preflight（返回 404）时才走轻量聚合降级；401、超时或服务端故障直接报错退出。
    if (!(err instanceof ApiError && err.status === 404)) {
      report.value = null;
      checkError.value = err instanceof Error && err.message ? err.message : "体检服务暂不可达，请检查网络连接后重试。";
      return;
    }
    try {
      const [health, accs, nodes, lockouts] = await Promise.all([
        apiFetch<HealthFallback>("/api/health", { signal: controller.signal }).catch(() => null),
        apiFetch<{ total?: number; usable_cu_balance?: number; mode?: string }>("/api/accounts", { signal: controller.signal }).catch(() => null),
        apiFetch<{ total?: number; items?: Array<{ status: string }> }>("/api/pool/nodes", { signal: controller.signal }).catch(() => null),
        apiFetch<{ items?: Array<{ is_locked?: boolean; failed_attempts?: number }> }>("/api/auth/lockouts", { signal: controller.signal }).catch(() => null)
      ]);
      if (seq !== checkSeq || controller.signal.aborted) return;
      if (!health && !accs && !nodes && !lockouts) {
        report.value = null;
        checkError.value = "体检服务暂不可达，请检查网络连接后重试。";
        return;
      }
      const checks: PreflightCheckItem[] = [];
      let score = 40;
      const healthOk = health?.status === "ok" || health?.status === "healthy";
      checks.push({
        key: "service_health",
        label: "控制面内核与数据库状态",
        status: healthOk ? "pass" : "fail",
        detail: healthOk
          ? `内核在线（${health?.version || "2.0"} · ${health?.mode === "simulation" ? "仿真演练" : "真实云端"}）`
          : "无法确认内核健康状态",
        action_route: "/settings"
      });
      if (healthOk) score += 20;

      const accCount = accs?.total ?? 0;
      checks.push({
        key: "compute_accounts",
        label: "算力账号与可用余额",
        status: accCount > 0 ? "pass" : "warn",
        detail: accCount > 0 ? `已托管 ${accCount} 个算力账号` : "尚未接入 Colab 账号",
        action_route: "/accounts"
      });
      if (accCount > 0) score += 15;

      const onlineNodes = (nodes?.items ?? []).filter((n) => n.status === "running" || n.status === "warm").length;
      checks.push({
        key: "active_gpus",
        label: "在线显卡节点就绪度",
        status: onlineNodes > 0 ? "pass" : "warn",
        detail: onlineNodes > 0 ? `当前有 ${onlineNodes} 台在线显卡可立即部署模型` : "当前无在线显卡，可前往多区域抢卡获取",
        action_route: onlineNodes > 0 ? "/gpu-pool" : "/racer"
      });
      if (onlineNodes > 0) score += 15;

      const lockedCount = (lockouts?.items ?? []).filter((i) => i.is_locked).length;
      checks.push({
        key: "auth_security",
        label: "登录防爆破与访问安全",
        status: lockouts && lockedCount === 0 ? "pass" : "warn",
        detail: !lockouts ? "无法读取登录锁定记录" : lockedCount === 0 ? "近期无异常防爆破锁定来源" : `当前拦截 ${lockedCount} 个异常来源`,
        action_route: "/settings?tab=security"
      });
      if (lockouts && lockedCount === 0) score += 10;

      report.value = {
        ready_score: Math.min(100, score),
        checks,
        expiring_soon_cu: 0,
        expiring_accounts_count: 0,
        recent_failed_logins: (lockouts?.items ?? []).reduce((s, i) => s + (i.failed_attempts || 0), 0),
        locked_sources_count: lockedCount,
        active_sessions_count: 1,
        db_size_bytes: 0,
        mode: health?.mode || accs?.mode || "live",
        checked_at: new Date().toISOString()
      };
      fallbackNotice.value = "当前使用轻量聚合探活口径，后端完成体检接口升级后将自动呈现完整存储与临期统计。";
    } finally {
      // 保底结束
    }
  } finally {
    if (activeController === controller) {
      activeController = null;
    }
    if (seq === checkSeq) {
      loading.value = false;
    }
  }
}

watch(
  () => props.open,
  (val) => {
    if (val) {
      void runCheck();
    } else {
      abortActiveCheck();
      loading.value = false;
    }
  },
  { immediate: true }
);

onBeforeUnmount(() => {
  checkSeq += 1;
  abortActiveCheck();
});

const score = computed(() => normalizePreflightScore(report.value?.ready_score) ?? 0);
const grade = computed(() => resolvePreflightGrade(score.value));

const ringRadius = 42;
const ringCircumference = 2 * Math.PI * ringRadius;
const ringOffset = computed(() => ringCircumference * (1 - score.value / 100));

const summaryCopyText = computed(() => {
  const r = report.value;
  if (!r) return "";
  const lines = [
    `【星穹算力台强脱敏健康体检摘要】`,
    `综合就绪评分：${score.value} 分（${grade.value.label}）`,
    `运行模式：${r.mode === "simulation" ? "仿真演练" : "真实云端"}`,
    `活跃会话：${r.active_sessions_count} 台 · 防爆破锁定：${r.locked_sources_count} 处 · 数据库体积：${r.db_size_bytes > 0 ? formatBytes(r.db_size_bytes) : "未上报"}`,
    `巡检明细：`
  ];
  for (const item of r.checks || []) {
    const tag = isPassStatus(item.status) ? "正常" : isWarnStatus(item.status) ? "提示" : "异常";
    lines.push(`- [${tag}] ${item.label}：${item.detail}`);
  }
  return lines.join("\n");
});

const SECURITY_CHECK_KEYS = new Set(["admin_security", "risk_guard", "auth_security", "login_lockouts"]);

function resolveActionRoute(route?: string, key?: string): string {
  if (!route) return "";
  if (route === "/settings" && key && SECURITY_CHECK_KEYS.has(key)) {
    return "/settings?tab=security";
  }
  return route;
}

function navigateFix(route?: string, key?: string): void {
  const target = resolveActionRoute(route, key);
  if (!target) return;
  emit("update:open", false);
  void router.push(target);
}
</script>

<template>
  <ModalDialog
    :open="open"
    title="系统环形安全与就绪体检中心"
    subtitle="实时评估显卡池、临期额度、数据库健康、防爆破拦截与会话安全（零明文密钥脱敏）"
    size="lg"
    @update:open="emit('update:open', $event)"
  >
    <template #icon>
      <div class="flex h-7 w-7 items-center justify-center rounded-lg bg-emerald-500/12 text-emerald-600 dark:text-emerald-400">
        <ShieldCheck class="h-4 w-4" />
      </div>
    </template>

    <div v-if="loading && !report" class="space-y-3 py-6">
      <div class="nexus-skeleton mx-auto h-24 w-24 rounded-full" />
      <div class="nexus-skeleton h-12 w-full" />
      <div class="nexus-skeleton h-12 w-full" />
    </div>

    <div v-else-if="report" class="space-y-4 text-xs">
      <!-- 顶部环形评分仪表盘 + 关键体征 -->
      <div class="flex flex-col items-center gap-5 rounded-2xl border border-nexus-border bg-nexus-elevated/60 p-4 sm:flex-row">
        <div class="relative flex h-28 w-28 shrink-0 items-center justify-center">
          <svg viewBox="0 0 100 100" class="h-28 w-28 -rotate-90" aria-hidden="true">
            <circle cx="50" cy="50" :r="ringRadius" fill="none" stroke="currentColor" stroke-width="7" class="text-nexus-border" />
            <circle
              cx="50"
              cy="50"
              :r="ringRadius"
              fill="none"
              :stroke="grade.stroke"
              stroke-width="7"
              stroke-linecap="round"
              :stroke-dasharray="ringCircumference"
              :stroke-dashoffset="ringOffset"
              class="transition-all duration-500"
            />
          </svg>
          <div class="absolute inset-0 flex flex-col items-center justify-center">
            <span class="font-mono text-2xl font-semibold tracking-tight text-nexus-text num-tabular">{{ score }}</span>
            <span class="text-[10px] text-nexus-muted">就绪分</span>
          </div>
        </div>

        <div class="min-w-0 flex-1 space-y-2.5 text-center sm:text-left">
          <div class="flex flex-wrap items-center justify-center gap-2 sm:justify-start">
            <span class="text-sm font-semibold" :class="grade.textClass">{{ grade.label }}</span>
            <StatusBadge
              :tone="report.mode === 'simulation' ? 'warning' : 'success'"
              :label="report.mode === 'simulation' ? '仿真演练' : '真实云端'"
              size="xs"
            />
            <span v-if="report.checked_at" class="font-mono text-[10px] text-nexus-muted">
              {{ formatDateTime(report.checked_at) }}
            </span>
          </div>

          <div class="grid grid-cols-2 gap-2 sm:grid-cols-4">
            <div class="rounded-xl border border-nexus-border bg-nexus-surface px-2.5 py-2">
              <div class="text-[10px] text-nexus-muted">14 天临期</div>
              <div class="mt-0.5 font-mono text-xs font-semibold num-tabular" :class="report.expiring_soon_cu > 0 ? 'text-amber-600 dark:text-amber-400' : 'text-nexus-text'">
                {{ report.expiring_soon_cu.toFixed(1) }} 单元
              </div>
            </div>
            <div class="rounded-xl border border-nexus-border bg-nexus-surface px-2.5 py-2">
              <div class="text-[10px] text-nexus-muted">防爆破锁定</div>
              <div class="mt-0.5 font-mono text-xs font-semibold num-tabular" :class="report.locked_sources_count > 0 ? 'text-rose-600 dark:text-rose-400' : 'text-emerald-600 dark:text-emerald-400'">
                {{ report.locked_sources_count }} 处
              </div>
            </div>
            <div class="rounded-xl border border-nexus-border bg-nexus-surface px-2.5 py-2">
              <div class="text-[10px] text-nexus-muted">活跃管理会话</div>
              <div class="mt-0.5 font-mono text-xs font-semibold text-nexus-text num-tabular">
                {{ report.active_sessions_count }} 台
              </div>
            </div>
            <div class="rounded-xl border border-nexus-border bg-nexus-surface px-2.5 py-2">
              <div class="text-[10px] text-nexus-muted">数据库体量</div>
              <div class="mt-0.5 font-mono text-xs font-semibold text-nexus-text num-tabular">
                {{ report.db_size_bytes > 0 ? formatBytes(report.db_size_bytes) : "正常" }}
              </div>
            </div>
          </div>
        </div>
      </div>

      <p v-if="fallbackNotice" class="rounded-xl border border-sky-500/25 bg-sky-500/8 px-3 py-2 text-[11px] text-sky-700 dark:text-sky-300">
        {{ fallbackNotice }}
      </p>

      <!-- 逐项安全与就绪明细卡 -->
      <div class="grid gap-2.5 sm:grid-cols-2">
        <div
          v-for="item in report.checks"
          :key="item.key"
          class="flex flex-col justify-between gap-2 rounded-xl border p-3.5"
          :class="
            isPassStatus(item.status)
              ? 'border-emerald-500/25 bg-emerald-500/[0.04]'
              : isWarnStatus(item.status)
              ? 'border-amber-500/35 bg-amber-500/[0.06]'
              : 'border-rose-500/35 bg-rose-500/[0.06]'
          "
        >
          <div class="flex items-start justify-between gap-2">
            <div class="flex min-w-0 items-center gap-2">
              <CheckCircle2 v-if="isPassStatus(item.status)" class="h-4 w-4 shrink-0 text-emerald-500" />
              <AlertTriangle v-else-if="isWarnStatus(item.status)" class="h-4 w-4 shrink-0 text-amber-500" />
              <XCircle v-else class="h-4 w-4 shrink-0 text-rose-500" />
              <span class="truncate font-semibold text-nexus-text" :title="item.label">{{ item.label }}</span>
            </div>
            <StatusBadge
              :tone="isPassStatus(item.status) ? 'success' : isWarnStatus(item.status) ? 'warning' : 'danger'"
              :label="isPassStatus(item.status) ? '正常' : isWarnStatus(item.status) ? '待优化' : '需处理'"
              size="xs"
            />
          </div>
          <p class="text-[11px] leading-relaxed text-nexus-muted">{{ item.detail }}</p>
          <div v-if="!isPassStatus(item.status) && item.action_route" class="pt-0.5">
            <button
              type="button"
              class="inline-flex items-center gap-1 text-[11px] font-medium text-sky-600 hover:underline dark:text-sky-400"
              @click="navigateFix(item.action_route, item.key)"
            >
              <span>立即前往处理</span>
              <ArrowRight class="h-3 w-3" />
            </button>
          </div>
        </div>
      </div>

      <!-- 数据库表行数分布（若有，全中文化展示） -->
      <div
        v-if="report.table_counts && Object.keys(report.table_counts).length > 0"
        class="rounded-xl border border-nexus-border bg-nexus-elevated/45 p-3.5"
      >
        <div class="mb-2 flex items-center gap-1.5 font-semibold text-nexus-text">
          <Database class="h-3.5 w-3.5 text-indigo-500" />
          核心业务数据分布
        </div>
        <div class="flex flex-wrap gap-2">
          <span
            v-for="(cnt, tbl) in report.table_counts"
            :key="tbl"
            :title="`底层数据表：${tbl}`"
            class="inline-flex items-center gap-1.5 rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 text-[11px]"
          >
            <span class="text-nexus-muted">{{ formatTableLabel(String(tbl)) }}</span>
            <strong class="font-mono text-nexus-text num-tabular">{{ cnt }}</strong>
          </span>
        </div>
      </div>
    </div>

    <div v-else class="flex items-center gap-2 py-8 text-xs text-nexus-muted">
      <ShieldAlert class="h-4 w-4 shrink-0 text-amber-500" />
      <span>{{ checkError || "体检服务暂不可达，请检查网络连接后重试。" }}</span>
    </div>

    <template #footer>
      <CopyButton
        v-if="summaryCopyText"
        :text="summaryCopyText"
        label="复制脱敏体检摘要"
        toast-target="脱敏体检摘要"
        size="sm"
      />
      <button type="button" class="nexus-btn-secondary" :disabled="loading" @click="void runCheck(true)">
        <RefreshCw class="h-3.5 w-3.5" :class="loading ? 'animate-spin' : ''" />
        重新体检
      </button>
      <button type="button" class="nexus-btn-primary" @click="emit('update:open', false)">
        完成关闭
      </button>
    </template>
  </ModalDialog>
</template>
