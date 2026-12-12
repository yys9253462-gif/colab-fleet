<script setup lang="ts">
// 代理地区国旗墙（手机双列+超 6 国默认折叠）与节点明细（桌面五列高清表 + 手机零横滚指尖卡片视图 + 多协议分色徽标 + 按订阅筛选）
import { computed, onBeforeUnmount, ref, watch } from "vue";
import {
  ArrowUpDown,
  ChevronDown,
  ChevronLeft,
  ChevronRight,
  ChevronUp,
  Power,
  PowerOff,
  Search,
  Sparkles,
  Trash2,
  Wifi
} from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import EmptyState from "@/shared/components/EmptyState.vue";
import RegionFlag from "@/shared/components/RegionFlag.vue";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatLatencyMs, maskSensitive } from "@/shared/utils/format";

type RegionSummaryOut = components["schemas"]["RegionSummaryOut"];
type ProxyNodeOut = components["schemas"]["ProxyNodeOut"];
type SubscriptionOut = components["schemas"]["SubscriptionOut"];

export type ProxyStatusFilter = "all" | "healthy" | "failed" | "enabled" | "disabled";

const MOBILE_REGION_COLLAPSE_LIMIT = 6;

const props = withDefaults(
  defineProps<{
    regions: RegionSummaryOut[];
    nodes: ProxyNodeOut[];
    subscriptions?: SubscriptionOut[];
    selectedSubscriptionId?: string;
    testingScope: string | null;
    togglingNodeIds: ReadonlySet<string>;
    togglingRegionCode?: string | null;
    batchBusy?: boolean;
    initialStatus?: ProxyStatusFilter;
    initialRegion?: string;
  }>(),
  {
    subscriptions: () => [],
    selectedSubscriptionId: "ALL",
    togglingRegionCode: null,
    batchBusy: false,
    initialStatus: "all",
    initialRegion: "ALL"
  }
);

const emit = defineEmits<{
  (e: "update:selectedSubscriptionId", val: string): void;
  (e: "test-region", regionCode: string): void;
  (e: "toggle-region", payload: { regionCode: string; enabled: boolean }): void;
  (e: "test-node", node: ProxyNodeOut): void;
  (e: "toggle-node", node: ProxyNodeOut): void;
  (e: "request-delete", node: ProxyNodeOut): void;
  (e: "batch-disable-failed", nodes: ProxyNodeOut[]): void;
  (e: "batch-delete-failed", nodes: ProxyNodeOut[]): void;
}>();

const ui = useUiStore();
const selectedRegion = ref(props.initialRegion || "ALL");
const statusFilter = ref<ProxyStatusFilter>(props.initialStatus || "all");
const localSubId = ref(props.selectedSubscriptionId || "ALL");
const sortByLatency = ref(false);
const searchKeyword = ref("");
const debouncedKeyword = ref("");
const regionCardsExpanded = ref(true);
const showAllRegionsMobile = ref(false);
const pageSize = ref<number>(25);
const page = ref(1);
const tableSectionRef = ref<HTMLElement | null>(null);

watch(
  () => props.initialStatus,
  (next) => {
    if (next) statusFilter.value = next;
  }
);

watch(
  () => props.initialRegion,
  (next) => {
    selectedRegion.value = next || "ALL";
  }
);

watch(
  () => props.selectedSubscriptionId,
  (next) => {
    localSubId.value = next || "ALL";
  }
);

function setSubFilter(val: string): void {
  localSubId.value = val;
  emit("update:selectedSubscriptionId", val);
}

let searchTimer: number | undefined;
watch(searchKeyword, (val) => {
  window.clearTimeout(searchTimer);
  searchTimer = window.setTimeout(() => {
    debouncedKeyword.value = val.trim().toLowerCase();
  }, 240);
});
onBeforeUnmount(() => {
  window.clearTimeout(searchTimer);
});

const subNameById = computed<Record<string, string>>(() => {
  const map: Record<string, string> = {};
  for (const s of props.subscriptions) {
    map[s.id] = s.name;
  }
  return map;
});

const failedNodes = computed(() => props.nodes.filter((n) => n.last_test_ok === false));
const failedEnabledNodes = computed(() => failedNodes.value.filter((n) => n.enabled));
const failedCount = computed(() => failedNodes.value.length);
const disabledCount = computed(() => props.nodes.filter((n) => !n.enabled).length);
const hasAnyFilter = computed(
  () =>
    selectedRegion.value !== "ALL" ||
    localSubId.value !== "ALL" ||
    statusFilter.value !== "all" ||
    Boolean(searchKeyword.value.trim())
);

const filteredNodes = computed(() => {
  const kw = debouncedKeyword.value;
  const list = props.nodes.filter((n) => {
    if (selectedRegion.value !== "ALL" && n.region_code !== selectedRegion.value) return false;
    if (localSubId.value !== "ALL" && n.subscription_id !== localSubId.value) return false;
    if (statusFilter.value === "healthy" && !n.last_test_ok) return false;
    if (statusFilter.value === "failed" && n.last_test_ok !== false) return false;
    if (statusFilter.value === "enabled" && !n.enabled) return false;
    if (statusFilter.value === "disabled" && n.enabled) return false;
    if (!kw) return true;
    return (
      n.name.toLowerCase().includes(kw) ||
      n.protocol.toLowerCase().includes(kw) ||
      protocolBadgeMeta(n.protocol).label.toLowerCase().includes(kw) ||
      n.region_label.toLowerCase().includes(kw) ||
      n.region_code.toLowerCase().includes(kw)
    );
  });
  if (!sortByLatency.value) return list;
  return [...list].sort((a, b) => {
    const score = (n: ProxyNodeOut) =>
      n.last_test_ok && typeof n.latency_ms === "number" && n.latency_ms > 0
        ? n.latency_ms
        : n.last_test_ok === false
          ? 999_999
          : 500_000;
    return score(a) - score(b);
  });
});

const totalPages = computed(() => {
  if (pageSize.value <= 0) return 1;
  return Math.max(1, Math.ceil(filteredNodes.value.length / pageSize.value));
});

const pagedNodes = computed(() => {
  if (pageSize.value <= 0) return filteredNodes.value;
  const safePage = Math.min(page.value, totalPages.value);
  const start = (safePage - 1) * pageSize.value;
  return filteredNodes.value.slice(start, start + pageSize.value);
});

watch([selectedRegion, localSubId, statusFilter, debouncedKeyword, sortByLatency, pageSize], () => {
  page.value = 1;
});

watch(totalPages, (maxP) => {
  if (page.value > maxP) page.value = maxP;
});

function goPage(next: number): void {
  const clamped = Math.max(1, Math.min(totalPages.value, next));
  if (clamped === page.value) return;
  page.value = clamped;
  tableSectionRef.value?.scrollIntoView({ behavior: "smooth", block: "start" });
}

function resetAllFilters(): void {
  selectedRegion.value = "ALL";
  setSubFilter("ALL");
  statusFilter.value = "all";
  searchKeyword.value = "";
  debouncedKeyword.value = "";
}

function regionHealthPercent(r: RegionSummaryOut): number {
  if (!r.total_nodes) return 0;
  return Math.min(100, Math.round((r.healthy_nodes / r.total_nodes) * 100));
}

function selectRegionCard(code: string): void {
  selectedRegion.value = selectedRegion.value === code ? "ALL" : code;
}

/** 多协议语义分色徽标与紧凑简称（根治 SHADOWSOCKS 截断并一眼识别传输代差） */
function protocolBadgeMeta(raw: string): { label: string; cls: string; title: string } {
  const p = (raw || "").trim().toLowerCase();
  if (p === "hysteria2" || p === "hy2") {
    return {
      label: "HY2",
      cls: "border-emerald-500/35 bg-emerald-500/12 text-emerald-700 dark:text-emerald-300",
      title: "Hysteria2（高速抗丢包 QUIC 传输）"
    };
  }
  if (p === "tuic") {
    return {
      label: "TUIC",
      cls: "border-teal-500/35 bg-teal-500/12 text-teal-700 dark:text-teal-300",
      title: "TUIC（低延迟 QUIC 复用协议）"
    };
  }
  if (p === "vless") {
    return {
      label: "VLESS",
      cls: "border-sky-500/35 bg-sky-500/12 text-sky-700 dark:text-sky-300",
      title: "VLESS 现代轻量化传输协议"
    };
  }
  if (p === "trojan") {
    return {
      label: "TROJAN",
      cls: "border-amber-500/35 bg-amber-500/12 text-amber-800 dark:text-amber-300",
      title: "Trojan 伪装传输协议"
    };
  }
  if (p === "vmess") {
    return {
      label: "VMESS",
      cls: "border-violet-500/35 bg-violet-500/12 text-violet-700 dark:text-violet-300",
      title: "VMess 加密传输协议"
    };
  }
  if (p === "shadowsocks" || p === "ss") {
    return {
      label: "SS",
      cls: "border-orange-500/35 bg-orange-500/12 text-orange-700 dark:text-orange-300",
      title: "Shadowsocks 轻量代理协议"
    };
  }
  if (p === "anytls") {
    return {
      label: "ANYTLS",
      cls: "border-cyan-500/35 bg-cyan-500/12 text-cyan-700 dark:text-cyan-300",
      title: "AnyTLS 安全传输协议"
    };
  }
  if (p === "socks5" || p === "socks") {
    return {
      label: "SOCKS5",
      cls: "border-nexus-border bg-nexus-elevated text-nexus-secondary",
      title: "SOCKS5 通用代理协议"
    };
  }
  if (p === "http" || p === "https") {
    return {
      label: p.toUpperCase(),
      cls: "border-nexus-border bg-nexus-elevated text-nexus-secondary",
      title: "HTTP 代理协议"
    };
  }
  return {
    label: (raw || "未知").toUpperCase().slice(0, 8),
    cls: "border-nexus-border bg-nexus-elevated text-nexus-muted",
    title: raw || "代理协议"
  };
}
</script>

<template>
  <div class="space-y-5">
    <!-- 国家与地区分布国旗墙（手机端双列紧致 + 超 6 国默认折叠，大幅缩短直达节点距离） -->
    <section v-if="regions.length > 0" class="nexus-card space-y-3.5 p-4 sm:p-5">
      <div class="flex flex-wrap items-center justify-between gap-2">
        <div>
          <h2 class="text-base font-semibold text-nexus-text">国家与地区分布（{{ regions.length }} 区）</h2>
          <p class="mt-0.5 text-xs text-nexus-muted">
            点击任意国旗卡片筛选该区节点，支持按国家整区启停或单区并发测活
          </p>
        </div>
        <div class="flex flex-wrap items-center gap-2 text-xs">
          <button
            v-if="selectedRegion !== 'ALL'"
            type="button"
            class="min-h-11 rounded-lg px-3 py-1 font-medium text-nexus-accent hover:bg-nexus-accent-soft sm:min-h-9"
            @click="selectedRegion = 'ALL'"
          >
            显示全部地区
          </button>
          <button
            type="button"
            class="nexus-btn-secondary min-h-11 sm:min-h-9"
            :aria-expanded="regionCardsExpanded"
            @click="regionCardsExpanded = !regionCardsExpanded"
          >
            <component :is="regionCardsExpanded ? ChevronUp : ChevronDown" class="h-3.5 w-3.5" />
            {{ regionCardsExpanded ? "收起国家墙" : "展开国家墙" }}
          </button>
        </div>
      </div>

      <template v-if="regionCardsExpanded">
        <div class="grid grid-cols-1 gap-2.5 min-[360px]:grid-cols-2 sm:gap-3 min-[1120px]:grid-cols-3 min-[1360px]:grid-cols-4">
          <div
            v-for="(r, idx) in regions"
            :key="r.region_code"
            class="group relative min-w-0 cursor-pointer flex-col justify-between gap-2 rounded-xl border px-2.5 pb-1.5 pt-3 transition-colors sm:gap-3 sm:px-3.5 sm:pt-3.5"
            :class="[
              idx >= MOBILE_REGION_COLLAPSE_LIMIT && !showAllRegionsMobile && selectedRegion !== r.region_code
                ? 'hidden sm:flex'
                : 'flex',
              selectedRegion === r.region_code
                ? 'border-nexus-accent/65 bg-nexus-accent-soft'
                : 'border-transparent bg-nexus-elevated/55 hover:border-nexus-accent/40'
            ]"
            @click="selectRegionCard(r.region_code)"
          >
            <div class="space-y-2">
              <div class="flex flex-wrap items-start justify-between gap-1.5 sm:gap-2">
                <div class="flex min-w-0 items-center gap-2 sm:gap-2.5">
                  <RegionFlag :code="r.region_code" size="sm" class="sm:hidden" />
                  <RegionFlag :code="r.region_code" size="md" class="hidden sm:inline-flex" />
                  <div class="min-w-0">
                    <div class="flex items-center gap-1">
                      <button
                        type="button"
                        class="truncate text-left text-sm font-semibold text-nexus-text group-hover:text-nexus-accent"
                        :title="r.region_label"
                        :aria-pressed="selectedRegion === r.region_code"
                      >
                        {{ r.region_label }}
                      </button>
                      <span class="hidden text-xs text-nexus-muted sm:inline">
                        {{ r.region_code }}
                      </span>
                    </div>
                    <div class="mt-0.5 flex flex-wrap items-center gap-1 text-xs">
                      <span
                        v-if="r.colab_recommended"
                        class="inline-flex items-center gap-0.5 font-medium text-emerald-700 dark:text-emerald-300"
                      >
                        <Sparkles class="h-2.5 w-2.5 sm:h-3 sm:w-3" />
                        推荐
                      </span>
                      <span v-else class="text-nexus-muted">常规</span>
                      <span v-if="r.best_latency_ms" class="num-tabular text-nexus-muted">
                        · {{ formatLatencyMs(r.best_latency_ms) }}
                      </span>
                    </div>
                  </div>
                </div>
                <StatusBadge
                  class="hidden sm:inline-flex"
                  :label="r.enabled_nodes > 0 ? '已启用' : '已停用'"
                  :tone="r.enabled_nodes > 0 ? 'success' : 'neutral'"
                  size="xs"
                />
              </div>

              <!-- 健康率细条 -->
              <div class="space-y-1">
                <div class="flex flex-wrap items-center justify-between gap-x-1 text-xs text-nexus-muted">
                  <span class="num-tabular">健康 {{ r.healthy_nodes }}/{{ r.total_nodes }}</span>
                  <span class="num-tabular">启用 {{ r.enabled_nodes }}</span>
                </div>
                <div class="h-1.5 w-full overflow-hidden rounded-full bg-nexus-surface">
                  <div
                    class="h-full rounded-full transition-[width] duration-300"
                    :class="
                      r.healthy_nodes > 0
                        ? 'bg-emerald-500'
                        : 'bg-slate-400/50'
                    "
                    :style="{ width: `${regionHealthPercent(r)}%` }"
                  />
                </div>
              </div>
            </div>

            <div class="flex flex-wrap items-center gap-1 text-xs sm:gap-1.5">
              <button
                type="button"
                :disabled="togglingRegionCode === r.region_code"
                class="inline-flex min-h-11 flex-1 items-center justify-center gap-1 rounded-lg px-1 py-1 font-medium transition-colors disabled:opacity-50 sm:min-h-9"
                :class="
                  r.enabled_nodes > 0
                    ? 'text-nexus-secondary hover:bg-nexus-surface hover:text-amber-800 dark:hover:text-amber-300'
                    : 'text-emerald-700 hover:bg-nexus-surface dark:text-emerald-300'
                "
                @click.stop="emit('toggle-region', { regionCode: r.region_code, enabled: r.enabled_nodes === 0 })"
              >
                <Power class="h-3 w-3 shrink-0" />
                <span>{{ r.enabled_nodes > 0 ? "停用" : "启用" }}</span>
              </button>
              <button
                type="button"
                :disabled="testingScope !== null || r.enabled_nodes === 0"
                class="inline-flex min-h-11 flex-1 items-center justify-center gap-1 rounded-lg px-1 py-1 font-medium text-nexus-accent enabled:hover:bg-nexus-surface disabled:opacity-50 sm:min-h-9"
                @click.stop="emit('test-region', r.region_code)"
              >
                <Wifi class="h-3 w-3 shrink-0" :class="testingScope === `region:${r.region_code}` ? 'animate-pulse' : ''" />
                <span>{{ testingScope === `region:${r.region_code}` ? "测活中" : "测活" }}</span>
              </button>
            </div>
          </div>
        </div>

        <!-- 手机端超过 6 个国家时的一键展开/收起按钮 -->
        <button
          v-if="regions.length > MOBILE_REGION_COLLAPSE_LIMIT"
          type="button"
          class="flex min-h-11 w-full items-center justify-center gap-1.5 rounded-xl border border-nexus-border bg-nexus-elevated/70 px-3 py-2 text-xs font-medium text-nexus-secondary transition hover:border-blue-500/40 hover:text-nexus-text sm:hidden"
          @click="showAllRegionsMobile = !showAllRegionsMobile"
        >
          <component :is="showAllRegionsMobile ? ChevronUp : ChevronDown" class="h-3.5 w-3.5" />
          {{
            showAllRegionsMobile
              ? "收起其余国家/地区"
              : `展开全部国家/地区（余 ${regions.length - MOBILE_REGION_COLLAPSE_LIMIT} 区）`
          }}
        </button>
      </template>
    </section>

    <!-- 节点明细区（移动端零横滚指尖卡片视图 + 桌面端五列高清表） -->
    <section ref="tableSectionRef" class="nexus-card space-y-4 p-4 sm:p-5">
      <div class="flex flex-wrap items-center justify-between gap-2.5">
        <div class="flex flex-wrap items-center gap-2">
          <h2 class="text-base font-semibold text-nexus-text">代理节点明细</h2>
          <span class="num-tabular text-xs text-nexus-muted">
            {{ selectedRegion === "ALL" ? "全部地区" : selectedRegion }} · {{ filteredNodes.length }} 个
          </span>
        </div>

        <div class="flex w-full flex-wrap items-center gap-2 text-xs sm:w-auto">
          <div class="flex min-w-0 max-w-full flex-wrap items-center gap-1 rounded-xl bg-nexus-elevated p-1 max-sm:w-full">
            <button
              v-for="tab in ([
                { k: 'all', l: '全部' },
                { k: 'healthy', l: '仅健康' },
                { k: 'failed', l: failedCount > 0 ? `仅异常 (${failedCount})` : '仅异常' },
                { k: 'enabled', l: '已启用' },
                { k: 'disabled', l: disabledCount > 0 ? `已停用 (${disabledCount})` : '已停用' }
              ] as const)"
              :key="tab.k"
              type="button"
              class="min-h-11 flex-1 rounded-lg px-1 py-1 font-medium transition-colors sm:min-h-8 sm:flex-none sm:px-2.5"
              :aria-pressed="statusFilter === tab.k"
              :class="
                statusFilter === tab.k
                  ? tab.k === 'failed'
                    ? 'bg-rose-500/15 text-rose-600 shadow-sm dark:text-rose-300'
                    : 'bg-nexus-surface text-nexus-accent shadow-sm'
                  : 'text-nexus-muted hover:text-nexus-text'
              "
              @click="statusFilter = tab.k"
            >
              {{ tab.l }}
            </button>
          </div>

          <select
            v-if="subscriptions.length > 0"
            :value="localSubId"
            aria-label="按所属订阅筛选代理节点"
            class="nexus-select min-h-11 min-w-0 sm:min-h-10 sm:w-auto sm:max-w-[180px]"
            @change="setSubFilter(($event.target as HTMLSelectElement).value)"
          >
            <option value="ALL">全部订阅源（{{ subscriptions.length }}）</option>
            <option v-for="sub in subscriptions" :key="sub.id" :value="sub.id">
              {{ sub.name }}（{{ sub.node_count }}）
            </option>
          </select>

          <div class="relative min-w-0 flex-1 sm:w-52 sm:flex-none">
            <Search class="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-nexus-muted" />
            <input
              v-model="searchKeyword"
              type="text"
              placeholder="搜节点名、国家或协议..."
              class="nexus-input min-h-11 pl-8 pr-3 sm:min-h-10"
              aria-label="搜索代理节点"
            />
          </div>

          <button
            type="button"
            class="inline-flex min-h-11 items-center gap-1.5 rounded-lg border px-2.5 py-1.5 text-xs font-medium transition-colors sm:min-h-10"
            :aria-pressed="sortByLatency"
            :class="
              sortByLatency
                ? 'border-nexus-accent/50 bg-nexus-accent-soft text-nexus-accent'
                : 'border-nexus-border bg-nexus-surface text-nexus-secondary hover:bg-nexus-elevated'
            "
            title="按测活延迟由低到高排列，健康极速线路优先置顶"
            @click="sortByLatency = !sortByLatency"
          >
            <ArrowUpDown class="h-3 w-3" />
            {{ sortByLatency ? "按延迟排序" : "默认排序" }}
          </button>
        </div>
      </div>

      <!-- 异常节点批量治理快捷条 -->
      <div
        v-if="failedCount > 0"
        class="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-rose-500/25 bg-rose-500/6 px-3.5 py-2.5 text-xs"
      >
        <span class="text-nexus-secondary">
          检测到 <strong class="font-mono font-semibold text-rose-700 dark:text-rose-300">{{ failedCount }}</strong> 个测活失败节点
          <span v-if="failedEnabledNodes.length > 0" class="text-nexus-muted">
            （其中 {{ failedEnabledNodes.length }} 个仍处于启用态，可能拖慢抢卡探测）
          </span>
        </span>
        <div class="flex flex-wrap items-center gap-1.5">
          <button
            v-if="failedEnabledNodes.length > 0"
            type="button"
            :disabled="batchBusy"
            class="inline-flex min-h-11 items-center gap-1 rounded-lg border border-amber-500/35 bg-amber-500/12 px-2.5 py-1 text-xs font-medium text-amber-700 transition hover:bg-amber-500/20 disabled:opacity-45 dark:text-amber-300 sm:min-h-9"
            @click="emit('batch-disable-failed', failedEnabledNodes)"
          >
            <PowerOff class="h-3 w-3" />
            一键停用异常（{{ failedEnabledNodes.length }}）
          </button>
          <button
            type="button"
            :disabled="batchBusy"
            class="inline-flex min-h-11 items-center gap-1 rounded-lg border border-rose-500/35 bg-rose-500/12 px-2.5 py-1 text-xs font-medium text-rose-600 transition hover:bg-rose-500/20 disabled:opacity-45 dark:text-rose-300 sm:min-h-9"
            @click="emit('batch-delete-failed', failedNodes)"
          >
            <Trash2 class="h-3 w-3" />
            一键清理异常（{{ failedCount }}）
          </button>
        </div>
      </div>

      <EmptyState
        v-if="filteredNodes.length === 0"
        compact
        illustration="search"
        title="暂无符合条件的代理节点"
        description="当前地区、订阅、状态或关键词筛选下无匹配线路，可一键恢复展示全部节点。"
        :primary-label="hasAnyFilter ? '一键重置全部筛选' : undefined"
        @primary="resetAllFilters"
      />

      <template v-else>
        <!-- 手机与窄平板：零横滚高密度指尖卡片视图（<768px） -->
        <div class="space-y-2.5 md:hidden">
          <div
            v-for="node in pagedNodes"
            :key="node.id"
            class="space-y-2.5 rounded-xl bg-nexus-elevated/45 p-3.5 text-xs"
            :class="!node.enabled ? 'opacity-75' : ''"
          >
            <div class="flex items-start justify-between gap-2">
              <div class="flex min-w-0 items-start gap-2">
                <RegionFlag :code="node.region_code" size="sm" class="mt-0.5" />
                <div class="min-w-0">
                  <div class="break-words text-sm font-semibold text-nexus-text [overflow-wrap:anywhere]">{{ node.name }}</div>
                  <div class="mt-1 flex flex-wrap items-center gap-1.5">
                    <span
                      class="inline-flex items-center rounded-md border px-1.5 py-[1px] font-mono text-xs font-semibold"
                      :class="protocolBadgeMeta(node.protocol).cls"
                      :title="protocolBadgeMeta(node.protocol).title"
                    >
                      {{ protocolBadgeMeta(node.protocol).label }}
                    </span>
                    <span class="text-xs text-nexus-muted">{{ node.region_label }}</span>
                    <span
                      v-if="subNameById[node.subscription_id] && subscriptions.length > 1"
                      class="max-w-[120px] truncate rounded bg-nexus-surface px-1.5 py-[1px] text-xs text-nexus-muted"
                    >
                      {{ subNameById[node.subscription_id] }}
                    </span>
                  </div>
                </div>
              </div>
              <StatusBadge
                :label="node.enabled ? '已启用' : '已停用'"
                :tone="node.enabled ? 'success' : 'neutral'"
                size="xs"
              />
            </div>

            <div class="flex flex-wrap items-center justify-between gap-2 text-xs">
              <span class="truncate font-mono text-nexus-muted">
                {{ maskSensitive(`${node.server_masked}:${node.port}`, ui.privacyMask) }}
              </span>
              <span v-if="node.last_test_ok" class="num-tabular shrink-0 font-semibold text-emerald-700 dark:text-emerald-300">
                {{ formatLatencyMs(node.latency_ms) }}
              </span>
              <span v-else-if="node.last_test_ok === false" class="shrink-0 font-medium text-rose-700 dark:text-rose-300">
                测活未通过
              </span>
              <span v-else class="shrink-0 text-nexus-muted">尚未测活</span>
            </div>

            <p
              v-if="node.last_test_ok === false && node.last_error"
              class="break-words rounded-lg border border-rose-500/25 bg-rose-500/8 px-2.5 py-1.5 text-xs leading-relaxed text-rose-700 dark:text-rose-300"
            >
              {{ node.last_error }}
            </p>

            <div class="grid grid-cols-3 gap-2 border-t border-nexus-border pt-2">
              <button
                type="button"
                :disabled="testingScope !== null"
                class="inline-flex min-h-11 items-center justify-center gap-1.5 rounded-lg bg-nexus-surface px-1.5 font-semibold text-nexus-accent hover:bg-nexus-accent-soft disabled:opacity-50"
                @click="emit('test-node', node)"
              >
                <Wifi class="h-3.5 w-3.5" :class="testingScope === `node:${node.id}` ? 'animate-pulse' : ''" />
                {{ testingScope === `node:${node.id}` ? "测活中" : "测活" }}
              </button>
              <button
                type="button"
                :disabled="togglingNodeIds.has(node.id)"
                class="inline-flex min-h-11 items-center justify-center gap-1.5 rounded-lg px-1.5 font-medium text-nexus-secondary hover:bg-nexus-surface disabled:opacity-50"
                @click="emit('toggle-node', node)"
              >
                <Power class="h-3.5 w-3.5" />
                {{ node.enabled ? "停用" : "启用" }}
              </button>
              <button
                type="button"
                class="inline-flex min-h-11 items-center justify-center gap-1.5 rounded-lg px-1.5 font-medium text-rose-700 hover:bg-rose-500/10 dark:text-rose-300"
                @click="emit('request-delete', node)"
              >
                <Trash2 class="h-3.5 w-3.5" />
                删除
              </button>
            </div>
          </div>
        </div>

        <!-- 平板及桌面端五列高清明细表（≥768px） -->
        <div class="hidden min-w-0 overflow-x-auto rounded-xl md:block">
          <table class="w-full min-w-[660px] text-left text-xs [overflow-wrap:anywhere]">
            <thead>
              <tr class="border-b border-nexus-border bg-nexus-elevated/75 text-nexus-secondary [&>th]:py-3">
                <th class="px-3 font-semibold">节点名称与主机</th>
                <th class="pr-3 font-semibold">地区与协议</th>
                <th class="pr-3 font-semibold">测活延迟 / 报错诊断</th>
                <th class="pr-3 font-semibold">状态</th>
                <th class="pr-3 text-right font-semibold">操作</th>
              </tr>
            </thead>
            <tbody>
              <tr
                v-for="node in pagedNodes"
                :key="node.id"
                class="border-b border-nexus-border/60 transition hover:bg-nexus-elevated/45 last:border-none"
              >
                <td class="px-3 py-3">
                  <div class="text-sm font-semibold text-nexus-text">{{ node.name }}</div>
                  <div class="mt-0.5 font-mono text-xs text-nexus-muted">
                    {{ maskSensitive(`${node.server_masked}:${node.port}`, ui.privacyMask) }}
                  </div>
                </td>
                <td class="py-2.5 pr-3">
                  <div class="flex items-center gap-1.5">
                    <RegionFlag :code="node.region_code" size="xs" />
                    <span class="whitespace-nowrap">{{ node.region_label }}</span>
                    <span
                      class="inline-flex shrink-0 items-center rounded-md border px-1.5 py-[1px] font-mono text-xs font-semibold"
                      :class="protocolBadgeMeta(node.protocol).cls"
                      :title="protocolBadgeMeta(node.protocol).title"
                    >
                      {{ protocolBadgeMeta(node.protocol).label }}
                    </span>
                  </div>
                </td>
                <td class="py-2.5 pr-3">
                  <span v-if="node.last_test_ok" class="num-tabular whitespace-nowrap text-emerald-700 dark:text-emerald-300">
                    {{ formatLatencyMs(node.latency_ms) }}
                  </span>
                  <span
                    v-else-if="node.last_test_ok === false"
                    class="line-clamp-2 max-w-xs text-xs text-rose-700 dark:text-rose-300"
                    :title="node.last_error"
                  >
                    {{ node.last_error || "连通性测活未通过" }}
                  </span>
                  <span v-else class="whitespace-nowrap text-nexus-muted">尚未测活</span>
                </td>
                <td class="whitespace-nowrap py-2.5 pr-3">
                  <StatusBadge :label="node.enabled ? '已启用' : '已停用'" :tone="node.enabled ? 'success' : 'neutral'" size="xs" />
                </td>
                <td class="whitespace-nowrap py-2.5 text-right">
                  <div class="inline-flex shrink-0 flex-nowrap items-center gap-1 pr-1">
                    <button
                      type="button"
                      :disabled="testingScope !== null"
                      class="min-h-9 shrink-0 whitespace-nowrap rounded-lg px-2.5 font-medium text-nexus-accent enabled:hover:bg-nexus-accent-soft disabled:opacity-45"
                      @click="emit('test-node', node)"
                    >
                      {{ testingScope === `node:${node.id}` ? "测活中" : "测活" }}
                    </button>
                    <button
                      type="button"
                      :disabled="togglingNodeIds.has(node.id)"
                      class="inline-flex min-h-9 shrink-0 items-center gap-1 whitespace-nowrap rounded-lg px-2 text-nexus-secondary enabled:hover:bg-nexus-elevated disabled:opacity-45"
                      @click="emit('toggle-node', node)"
                    >
                      <Power class="h-3 w-3 shrink-0" />
                      {{ node.enabled ? "停用" : "启用" }}
                    </button>
                    <button
                      type="button"
                      class="inline-flex h-9 w-9 shrink-0 items-center justify-center rounded-lg text-nexus-muted hover:bg-rose-500/10 hover:text-rose-700 dark:hover:text-rose-300"
                      title="删除该节点"
                      aria-label="删除该节点"
                      @click="emit('request-delete', node)"
                    >
                      <Trash2 class="h-3.5 w-3.5" />
                    </button>
                  </div>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </template>

      <!-- 客户端轻量分页器 -->
      <div
        v-if="filteredNodes.length > 25"
        class="flex flex-wrap items-center justify-between gap-2 border-t border-nexus-border/70 pt-3 text-xs text-nexus-muted"
      >
        <div class="flex flex-wrap items-center gap-2">
          <span class="num-tabular">
            共 {{ filteredNodes.length }} 个节点 · 第 {{ page }} / {{ totalPages }} 页
          </span>
          <select
            v-model.number="pageSize"
            aria-label="每页显示节点数量"
            class="nexus-select w-auto max-w-full bg-nexus-surface px-2 max-sm:min-h-11"
          >
            <option :value="25">25 条/页</option>
            <option :value="50">50 条/页</option>
            <option :value="100">100 条/页</option>
            <option :value="0">显示全部</option>
          </select>
        </div>
        <div v-if="totalPages > 1" class="flex flex-wrap items-center gap-1.5">
          <button
            type="button"
            :disabled="page <= 1"
            class="min-h-11 rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 text-xs text-nexus-text transition hover:bg-nexus-elevated disabled:opacity-45 sm:min-h-9 sm:px-2"
            @click="goPage(1)"
          >
            首页
          </button>
          <button
            type="button"
            :disabled="page <= 1"
            class="inline-flex min-h-11 items-center gap-0.5 rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 text-xs text-nexus-text transition hover:bg-nexus-elevated disabled:opacity-45 sm:min-h-9 sm:px-2"
            @click="goPage(page - 1)"
          >
            <ChevronLeft class="h-3.5 w-3.5" />
            上一页
          </button>
          <button
            type="button"
            :disabled="page >= totalPages"
            class="inline-flex min-h-11 items-center gap-0.5 rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 text-xs text-nexus-text transition hover:bg-nexus-elevated disabled:opacity-45 sm:min-h-9 sm:px-2"
            @click="goPage(page + 1)"
          >
            下一页
            <ChevronRight class="h-3.5 w-3.5" />
          </button>
          <button
            type="button"
            :disabled="page >= totalPages"
            class="min-h-11 rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 text-xs text-nexus-text transition hover:bg-nexus-elevated disabled:opacity-45 sm:min-h-9 sm:px-2"
            @click="goPage(totalPages)"
          >
            末页
          </button>
        </div>
      </div>
    </section>
  </div>
</template>
