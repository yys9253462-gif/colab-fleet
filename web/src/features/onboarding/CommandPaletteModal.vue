<script setup lang="ts">
import { formatNodeLabel, maskAccountAlias } from "@/shared/utils/format";
import { missingCloudReadings } from "@/features/accounts/remoteNode";
import { defaultVramGb } from "../recipes/vramEstimate";
// 全局超级指令面板（Ctrl+K / Cmd+K）：支持一键高频工具、实时索引 116 款开源模型、在线节点直达工作台、账号与导航页面搜索
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch, type Component } from "vue";
import { useRouter } from "vue-router";
import { navItems } from "@/app/layout/navigation";
import { useQueryClient } from "@tanstack/vue-query";
import {
  ArchiveRestore,
  ArrowRight,
  Calculator,
  Cpu,
  Eye,
  EyeOff,
  Flame,
  Globe,
  KeyRound,
  Keyboard,
  Moon,
  RefreshCw,
  Search,
  Server,
  ShieldCheck,
  SlidersHorizontal,
  Sun,
  X
} from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import { useAuthStore } from "@/shared/stores/authStore";
import { useDraftStore } from "@/shared/stores/draftStore";
import { useUiStore } from "@/shared/stores/uiStore";
import {
  isTopOverlay,
  pushOverlay,
  removeOverlay,
  trapTabKeyInContainer
} from "@/shared/utils/overlayStack";

type RecipeOut = components["schemas"]["RecipeOut"];
type PoolNodeOut = components["schemas"]["PoolNodeOut"];
type AccountOut = components["schemas"]["AccountOut"];

type BadgeTone = "sky" | "rose" | "emerald" | "amber" | "indigo";

interface PaletteItem {
  id: string;
  group: string;
  title: string;
  subtitle: string;
  keywords: string;
  badge?: string;
  badgeTone?: BadgeTone;
  icon: Component;
  iconClass?: string;
  run: () => void;
}

const props = withDefaults(
  defineProps<{
    open?: boolean;
  }>(),
  { open: undefined }
);

const emit = defineEmits<{
  (e: "update:open", value: boolean): void;
}>();

const router = useRouter();
const ui = useUiStore();
const auth = useAuthStore();
const draftStore = useDraftStore();
const queryClient = useQueryClient();

const query = ref("");
const activeIndex = ref(0);
const dialogRef = ref<HTMLElement | null>(null);
const inputRef = ref<HTMLInputElement | null>(null);
const optionRefs = ref<Array<HTMLButtonElement | null>>([]);
const paletteOverlayId = Symbol("command-palette");
let countedModal = false;
let opener: HTMLElement | null = null;

const cachedRecipes = ref<RecipeOut[]>([]);
const cachedNodes = ref<PoolNodeOut[]>([]);
const cachedAccounts = ref<AccountOut[]>([]);
const loadingIndex = ref(false);
let lastLoadedAt = 0;

const HOT_CHIPS = ["体检", "换算", "快捷键", "Qwen", "无审查", "视频", "转写", "抢卡", "工作台"] as const;

const CATEGORY_CN: Record<string, string> = {
  llm: "大语言模型",
  uncensored: "无审查模型",
  image: "图像生成",
  video: "视频生成",
  audio: "语音与音乐",
  custom: "自定义配方"
};

const isOpen = computed<boolean>({
  get: () => (props.open !== undefined ? props.open : ui.commandPaletteOpen),
  set: (val) => {
    ui.commandPaletteOpen = val;
    emit("update:open", val);
  }
});

function closePalette(): void {
  isOpen.value = false;
}

function goPage(target: string | { path: string; query?: Record<string, string> }): void {
  const hasBusinessModal =
    typeof ui.hasBlockingBusinessModal === "boolean"
      ? ui.hasBlockingBusinessModal
      : ui.activeModalCount >
        (ui.commandPaletteOpen ? 1 : 0) +
          (ui.healthCheckOpen ? 1 : 0) +
          (ui.quotaCalcOpen ? 1 : 0) +
          (ui.shortcutsOpen ? 1 : 0) +
          (ui.reverseProxyOpen ? 1 : 0) +
          (ui.mobileNavOpen ? 1 : 0);
  closePalette();
  if (hasBusinessModal) {
    ui.notify("info", "请先处理当前打开的业务弹窗", "保存或关闭当前弹窗后再切换页面，避免丢失未保存内容");
    return;
  }
  void router.push(target);
}

async function ensureDynamicIndex(): Promise<void> {
  const fresh = cachedRecipes.value.length > 0 && Date.now() - lastLoadedAt < 60_000;
  if (fresh || loadingIndex.value) return;
  loadingIndex.value = true;
  try {
    // 复用 TanStack Query 全局缓存，避免与主壳层或业务页重复发起跨国请求
    const [recipesRes, nodesRes, accountsRes] = await Promise.all([
      queryClient
        .fetchQuery({
          queryKey: ["recipes-catalog"],
          queryFn: ({ signal }) => apiFetch<{ items?: RecipeOut[] | null }>("/api/recipes", { signal }),
          staleTime: 60_000
        })
        .catch(() => null),
      queryClient
        .fetchQuery({
          queryKey: ["pool-nodes"],
          queryFn: ({ signal }) => apiFetch<{ items?: PoolNodeOut[] | null }>("/api/pool/nodes", { signal }),
          staleTime: 15_000
        })
        .catch(() => null),
      queryClient
        .fetchQuery({
          queryKey: ["accounts-summary"],
          queryFn: ({ signal }) => apiFetch<{ items?: AccountOut[] | null }>("/api/accounts", { signal }),
          staleTime: 15_000
        })
        .catch(() => null)
    ]);
    if (recipesRes?.items) cachedRecipes.value = recipesRes.items;
    if (nodesRes?.items) cachedNodes.value = nodesRes.items;
    if (accountsRes?.items) cachedAccounts.value = accountsRes.items;
    lastLoadedAt = Date.now();
  } finally {
    loadingIndex.value = false;
  }
}

const allItems = computed<PaletteItem[]>(() => {
  const quickActions: PaletteItem[] = [
    {
      id: "act-health-check",
      group: "一键高频工具",
      title: "打开环形安全与就绪体检中心",
      subtitle: "查看 0~100 综合就绪评分、防爆破拦截、数据库体量与一键修复直达",
      keywords: "体检 健康 安全 评分 诊断 就绪 巡检 health preflight",
      badge: "安全体检",
      badgeTone: "emerald",
      icon: ShieldCheck,
      iconClass: "text-emerald-600 dark:text-emerald-400",
      run: () => {
        closePalette();
        ui.openHealthCheck();
      }
    },
    {
      id: "act-quota-calc",
      group: "一键高频工具",
      title: "打开算力预算与显卡续航换算器",
      subtitle: "按余额测算 6 档显卡续航小时数，或按模型显存反推最省卡型并一键抢卡",
      keywords: "换算 计算器 预算 续航 显卡 费率 calculator quota gpu",
      badge: "预算换算",
      badgeTone: "amber",
      icon: Calculator,
      iconClass: "text-amber-600 dark:text-amber-400",
      run: () => {
        closePalette();
        ui.openQuotaCalc();
      }
    },
    {
      id: "act-shortcuts",
      group: "一键高频工具",
      title: "查看全站键盘快捷键速查（?）",
      subtitle: "浏览 Ctrl+K、Alt+1~9 与 Alt+0 秒切模块热键，支持直接点击直达",
      keywords: "快捷键 热键 键盘 帮助 速查 shortcut keyboard",
      badge: "按 ?",
      badgeTone: "sky",
      icon: Keyboard,
      iconClass: "text-sky-600 dark:text-sky-400",
      run: () => {
        closePalette();
        ui.openShortcuts();
      }
    },
    {
      id: "act-reverse-proxy",
      group: "一键高频工具",
      title: "打开云主机可视化反向代理生成器",
      subtitle: "防注入生成支持流式对话、交互终端与大视频传输的 Caddy / Nginx 配置",
      keywords: "反代 反向代理 域名 证书 caddy nginx proxy vps",
      badge: "反代配置",
      badgeTone: "sky",
      icon: Globe,
      iconClass: "text-blue-600 dark:text-blue-400",
      run: () => {
        closePalette();
        ui.openReverseProxyBuilder();
      }
    },
    {
      id: "act-backup",
      group: "一键高频工具",
      title: "前往脱敏配置备份与一代迁移中心",
      subtitle: "导出零密钥 JSON 配置快照，或原子导入恢复系统设置与自定义配方",
      keywords: "备份 恢复 迁移 导出 导入 backup restore migrate",
      badge: "脱敏搬家",
      badgeTone: "indigo",
      icon: ArchiveRestore,
      iconClass: "text-indigo-600 dark:text-indigo-400",
      run: () => goPage("/settings?tab=backup")
    },
    {
      id: "act-theme",
      group: "一键高频工具",
      title: ui.darkMode ? "切换为云瓷浅色主题" : "切换为黑曜石深色主题",
      subtitle: "即时切换全站高对比双主题配色体系并记住偏好",
      keywords: "theme zhuti 主题 深色 浅色 dark light",
      icon: ui.darkMode ? Sun : Moon,
      iconClass: ui.darkMode ? "text-amber-500" : "text-indigo-500",
      run: () => {
        ui.toggleDarkMode();
        closePalette();
      }
    },
    {
      id: "act-density",
      group: "一键高频工具",
      title: ui.density === "compact" ? "切换外观密度：舒适标准模式" : "切换外观密度：紧凑高效模式",
      subtitle: ui.density === "compact" ? "恢复大屏呼吸留白与舒适间距" : "收紧卡片留白与行高，一屏展示更多内容",
      keywords: "密度 紧凑 舒适 布局 density compact comfortable",
      badge: ui.density === "compact" ? "当前紧凑" : "当前标准",
      badgeTone: "indigo",
      icon: SlidersHorizontal,
      iconClass: "text-indigo-500",
      run: () => {
        ui.toggleDensity();
        ui.notify("info", `界面密度已切换为「${ui.density === "compact" ? "紧凑高效" : "舒适标准"}」`);
        closePalette();
      }
    },
    {
      id: "act-privacy",
      group: "一键高频工具",
      title: ui.privacyMask ? "关闭录屏隐私打码" : "开启录屏隐私打码",
      subtitle: "隐藏邮箱、账号别名、节点地址、代理与回调链接防截图泄露",
      keywords: "privacy yinsi 隐私 打码 脱敏",
      badge: ui.privacyMask ? "已开启" : undefined,
      badgeTone: "amber",
      icon: ui.privacyMask ? Eye : EyeOff,
      iconClass: "text-amber-500",
      run: () => {
        ui.togglePrivacyMask();
        closePalette();
      }
    },
    {
      id: "act-refresh-auth",
      group: "一键高频工具",
      title: "刷新管理员会话与版本状态",
      subtitle: "同步服务端最新版本号、活跃设备数与鉴权状态",
      keywords: "refresh shuaxin 刷新 会话 状态",
      icon: RefreshCw,
      iconClass: "text-sky-500",
      run: async () => {
        closePalette();
        if (await auth.refreshStatus()) ui.notify("info", "已刷新管理员会话与版本状态");
      }
    }
  ];

  const pageItems: PaletteItem[] = navItems.map((item) => ({
    id: `nav-${item.to.slice(1)}`,
    group: "核心页面",
    title: item.label,
    subtitle: item.description,
    keywords: `${item.to.slice(1)} ${item.keywords} ${router.resolve(item.to).meta.title ?? ""}`,
    icon: item.icon,
    run: () => goPage(item.to)
  }));

  const recipeItems: PaletteItem[] = cachedRecipes.value.map((r) => {
    const catLabel = CATEGORY_CN[r.category] || r.category;
    const isUncensored = r.category === "uncensored";
    return {
      id: `recipe-${r.id}`,
      group: "开源模型直达",
      title: r.name,
      subtitle: `${catLabel} · 推荐 ${r.default_gpu} · 默认约 ${defaultVramGb(r)} GB 显存${r.model_repo ? ` · ${r.model_repo}` : ""}`,
      keywords: `${r.name} ${r.model_repo || ""} ${catLabel} ${r.category} ${r.default_gpu} ${r.description || ""} ${isUncensored ? "无审查 uncensored" : ""}`,
      badge: isUncensored ? "无审查" : r.default_gpu,
      badgeTone: isUncensored ? "rose" : "sky",
      icon: isUncensored ? Flame : Cpu,
      iconClass: isUncensored ? "text-rose-500" : "text-violet-500",
      run: () => {
        goPage({
          path: "/recipes",
          query: {
            category: r.category,
            search: r.model_repo || r.name,
            deployRecipe: r.id
          }
        });
      }
    };
  });

  const nodeItems: PaletteItem[] = cachedNodes.value
    .filter(
      (n) =>
        (n.status === "running" || n.status === "warm") &&
        !(n.source_type === "colab" && Boolean(n.account_missing))
    )
    .map((n) => {
      const displayLabel = formatNodeLabel(n, ui.privacyMask);
      const telemetryMissing = missingCloudReadings(n);
      return {
        id: `node-${n.id}`,
        group: "直达在线显卡工作台",
        title: `${displayLabel}（${n.gpu_type}）`,
        subtitle: telemetryMissing
          ? "显存遥测待核实 · 点击进入远端工作台"
          : `显存 ${n.vram_used_gb.toFixed(1)} / ${n.vram_total_gb.toFixed(1)} GB · 点击进入远端工作台`,
        keywords: `${ui.privacyMask ? displayLabel : n.name} ${n.gpu_type} ${n.status} 节点 显卡 工作台`,
        badge: n.status === "running" ? "运行中" : "热池",
        badgeTone: n.status === "running" ? "emerald" : "sky",
        icon: Server,
        iconClass: "text-emerald-500",
        run: () => {
          draftStore.setWorkbenchNodeDraft(n.id);
          goPage("/workbench");
        }
      };
    });

  const accountItems: PaletteItem[] = cachedAccounts.value.map((acc) => {
    const maskedAlias = maskAccountAlias(acc.alias, ui.privacyMask);
    return {
      id: `acc-${acc.id}`,
      group: "多账号保险库",
      title: maskedAlias,
      subtitle: `${acc.cu_balance_reported === false ? "余额待查" : `剩余 ${acc.cu_balance.toFixed(1)} 计算单元`} · 状态 ${acc.status}`,
      keywords: `${ui.privacyMask ? maskedAlias : acc.alias} ${acc.tier} ${acc.status} 账号`,
      icon: KeyRound,
      iconClass: "text-sky-500",
      run: () => goPage("/accounts")
    };
  });

  return [...quickActions, ...pageItems, ...recipeItems, ...nodeItems, ...accountItems];
});

const filteredItems = computed(() => {
  const kw = query.value.trim().toLowerCase();
  if (!kw) {
    const quick = allItems.value.filter((i) => i.group === "一键高频工具");
    const topRecipes = allItems.value.filter((i) => i.group === "开源模型直达").slice(0, 4);
    const pages = allItems.value.filter((i) => i.group === "核心页面");
    return [...quick, ...topRecipes, ...pages];
  }
  const parts = kw.split(/\s+/).filter(Boolean);
  const scored: Array<{ item: PaletteItem; score: number; order: number }> = [];
  allItems.value.forEach((item, order) => {
    const titleLower = item.title.toLowerCase();
    const hay = `${titleLower} ${item.subtitle} ${item.group} ${item.keywords}`.toLowerCase();
    if (!parts.every((part) => hay.includes(part))) return;
    let score = 0;
    if (titleLower === kw) score += 1000;
    else if (titleLower.startsWith(kw)) score += 520;
    else if (titleLower.includes(kw)) score += 180;
    if (item.group === "核心页面") {
      if (titleLower.includes(kw)) score += 320;
      else score += 90;
    } else if (item.group === "一键高频工具") {
      score += 40;
    }
    scored.push({ item, score, order });
  });
  scored.sort((a, b) => b.score - a.score || a.order - b.order);
  return scored.map((entry) => entry.item);
});

watch(filteredItems, () => {
  activeIndex.value = 0;
});

watch(activeIndex, (idx) => {
  if (!isOpen.value) return;
  optionRefs.value[idx]?.scrollIntoView({ block: "nearest" });
});

function restorePaletteFocus(wasTop: boolean): void {
  const target = opener;
  opener = null;
  if (!wasTop || !target || !target.isConnected) return;
  void nextTick(() => {
    if (target.isConnected && !ui.hasTopModalOpen) {
      target.focus({ preventScroll: true });
    }
  });
}

watch(
  isOpen,
  (opened) => {
    if (opened) {
      query.value = "";
      activeIndex.value = 0;
      opener = document.activeElement instanceof HTMLElement ? document.activeElement : null;
      pushOverlay(paletteOverlayId);
      if (!countedModal) {
        countedModal = true;
        ui.registerModalOpen();
      }
      void ensureDynamicIndex();
      void nextTick(() => {
        if (isTopOverlay(paletteOverlayId)) {
          inputRef.value?.focus({ preventScroll: true });
        }
      });
    } else {
      const wasTop = removeOverlay(paletteOverlayId);
      if (countedModal) {
        countedModal = false;
        ui.registerModalClose();
      }
      restorePaletteFocus(wasTop);
    }
  },
  { immediate: true }
);

function badgeClass(tone?: BadgeTone): string {
  switch (tone) {
    case "rose":
      return "border-rose-500/35 bg-rose-500/12 text-rose-600 dark:text-rose-300";
    case "emerald":
      return "border-emerald-500/35 bg-emerald-500/12 text-emerald-700 dark:text-emerald-300";
    case "amber":
      return "border-amber-500/35 bg-amber-500/12 text-amber-700 dark:text-amber-300";
    case "indigo":
      return "border-indigo-500/35 bg-indigo-500/12 text-indigo-700 dark:text-indigo-300";
    default:
      return "border-sky-500/35 bg-sky-500/12 text-sky-700 dark:text-sky-300";
  }
}

function executeItem(item: PaletteItem | undefined): void {
  if (!item) return;
  item.run();
}

function handlePaletteKeydown(ev: KeyboardEvent): void {
  if (ev.isComposing || ev.keyCode === 229) return;
  if (ev.key === "Enter") {
    ev.preventDefault();
    executeItem(filteredItems.value[activeIndex.value]);
  }
}

function handleGlobalShortcut(ev: KeyboardEvent): void {
  if (ev.isComposing || ev.keyCode === 229) return;
  if (!isOpen.value || !isTopOverlay(paletteOverlayId)) return;
  if (ev.key === "Escape") {
    ev.preventDefault();
    ev.stopImmediatePropagation();
    closePalette();
    return;
  }
  if (ev.key === "Tab") {
    trapTabKeyInContainer(ev, dialogRef.value);
    return;
  }
  if (ev.key === "ArrowDown") {
    ev.preventDefault();
    if (filteredItems.value.length > 0) {
      activeIndex.value = (activeIndex.value + 1) % filteredItems.value.length;
    }
    return;
  }
  if (ev.key === "ArrowUp") {
    ev.preventDefault();
    if (filteredItems.value.length > 0) {
      activeIndex.value =
        (activeIndex.value - 1 + filteredItems.value.length) % filteredItems.value.length;
    }
  }
}

onMounted(() => {
  window.addEventListener("keydown", handleGlobalShortcut);
});

onBeforeUnmount(() => {
  window.removeEventListener("keydown", handleGlobalShortcut);
  const wasTop = removeOverlay(paletteOverlayId);
  if (countedModal) {
    countedModal = false;
    ui.registerModalClose();
  }
  restorePaletteFocus(wasTop);
});
</script>

<template>
  <Teleport to="body">
    <Transition
      enter-active-class="transition duration-150 ease-out"
      enter-from-class="opacity-0"
      enter-to-class="opacity-100"
      leave-active-class="transition duration-120 ease-in"
      leave-from-class="opacity-100"
      leave-to-class="opacity-0"
    >
      <div
        v-if="isOpen"
        ref="dialogRef"
        tabindex="-1"
        data-testid="command-palette-modal"
        class="fixed inset-0 z-[60] flex items-start justify-center bg-slate-950/65 px-3 pt-[9vh] backdrop-blur-sm sm:px-4 sm:pt-[11vh]"
        role="dialog"
        aria-modal="true"
        aria-label="全局超级指令面板"
        @click.self="closePalette"
      >
      <div
        class="nexus-modal-in flex max-h-[76dvh] w-full max-w-2xl flex-col overflow-hidden rounded-2xl border border-nexus-border-strong bg-nexus-surface text-nexus-text shadow-2xl ring-1 ring-nexus-border"
      >
        <!-- 搜索输入栏 -->
        <div class="palette-search flex items-center gap-2.5 border-b border-nexus-border px-4 py-3">
          <Search class="h-4 w-4 shrink-0 text-sky-600 dark:text-sky-400" />
          <input
            ref="inputRef"
            v-model="query"
            aria-label="搜索功能、模型和节点"
            type="text"
            placeholder="输入模型（如 Qwen / 无审查 / 视频）、节点、账号或高频工具..."
            class="min-w-0 flex-1 bg-transparent text-sm text-nexus-text outline-none placeholder:text-nexus-muted"
            @keydown="handlePaletteKeydown"
          />
          <button
            v-if="query"
            type="button"
            aria-label="清空搜索词"
            class="rounded-md p-1 text-nexus-muted hover:bg-nexus-elevated hover:text-nexus-text"
            @click="query = ''; inputRef?.focus()"
          >
            <X class="h-3.5 w-3.5" />
          </button>
          <kbd class="hidden shrink-0 rounded border border-nexus-border bg-nexus-elevated px-1.5 py-0.5 font-mono text-[10px] text-nexus-muted sm:inline">
            ESC
          </kbd>
        </div>

        <!-- 快搜直达热搜芯片 -->
        <div class="palette-hints flex flex-wrap items-center gap-1.5 border-b border-nexus-border bg-nexus-elevated/45 px-4 py-2 text-xs">
          <span class="text-nexus-muted">常用搜索</span>
          <button
            v-for="chip in HOT_CHIPS"
            :key="chip"
            type="button"
            class="rounded-md border border-nexus-border bg-nexus-surface px-2 py-0.5 text-nexus-secondary transition hover:border-sky-500/40 hover:text-sky-600 dark:hover:text-sky-400"
            @click="query = chip; inputRef?.focus()"
          >
            {{ chip }}
          </button>
        </div>

        <!-- 候选结果列表（按分组展示） -->
        <div class="modal-body-scroll min-h-0 flex-1 overflow-y-auto p-2">
          <div
            v-if="filteredItems.length === 0"
            class="py-10 text-center text-xs text-nexus-muted [overflow-wrap:anywhere]"
          >
            未找到匹配「{{ query }}」的模型、页面、节点或快捷工具
          </div>

          <template v-for="(item, idx) in filteredItems" :key="item.id">
            <div
              v-if="idx === 0 || filteredItems[idx - 1].group !== item.group"
              class="px-3 pb-1 pt-2.5 text-[11px] font-semibold text-nexus-muted first:pt-1"
            >
              {{ item.group }}
              <span v-if="item.group === '开源模型直达' && loadingIndex">（索引加载中...）</span>
            </div>

            <button
              :ref="(el) => { optionRefs[idx] = el as HTMLButtonElement | null; }"
              type="button"
              class="flex w-full items-center justify-between gap-3 rounded-xl px-3 py-2 text-left transition"
              :class="
                idx === activeIndex
                  ? 'bg-sky-500/14 text-nexus-text ring-1 ring-sky-500/30'
                  : 'text-nexus-secondary hover:bg-nexus-elevated'
              "
              @mouseenter="activeIndex = idx"
              @click="executeItem(item)"
            >
              <div class="flex min-w-0 items-center gap-3">
                <div class="flex h-8 w-8 shrink-0 items-center justify-center rounded-lg border border-nexus-border bg-nexus-elevated">
                  <component :is="item.icon" class="h-4 w-4" :class="item.iconClass || 'text-sky-500'" />
                </div>
                <div class="min-w-0">
                  <div class="flex items-center gap-1.5">
                    <span class="truncate text-xs font-semibold text-nexus-text">{{ item.title }}</span>
                    <span
                      v-if="item.badge"
                      class="shrink-0 rounded-full border px-1.5 py-0.5 text-[10px] font-medium"
                      :class="badgeClass(item.badgeTone)"
                    >
                      {{ item.badge }}
                    </span>
                  </div>
                  <div class="truncate text-[11px] text-nexus-muted">{{ item.subtitle }}</div>
                </div>
              </div>
              <ArrowRight
                class="h-3.5 w-3.5 shrink-0 transition"
                :class="idx === activeIndex ? 'translate-x-0.5 text-sky-600 dark:text-sky-400' : 'text-nexus-muted/70'"
              />
            </button>
          </template>
        </div>

        <!-- 底部热键提示与已索引计数 -->
        <div class="flex flex-wrap items-center justify-between gap-2 border-t border-nexus-border bg-nexus-elevated/60 px-4 py-2 text-[11px] text-nexus-muted">
          <span>↑↓ 选择 · 回车直达 · 按 ? 查全站快捷键 · Alt+1~9 切页</span>
          <span class="font-mono num-tabular">已索引 {{ cachedRecipes.length }} 款开源模型</span>
        </div>
      </div>
    </div>
    </Transition>
  </Teleport>
</template>

<style scoped>
.palette-search {
  background: linear-gradient(100deg, rgb(var(--nexus-accent-rgb) / .06), transparent);
  border-bottom-color: var(--nexus-border-strong);
}
.palette-search:focus-within { box-shadow: inset 0 -2px rgb(var(--nexus-accent-rgb) / .38); }
.palette-search > svg { width: 1.25rem; height: 1.25rem; color: var(--nexus-accent); }
.palette-search input { min-height: 2.25rem; }
.palette-search button { width: 2rem; height: 2rem; display: grid; place-items: center; }
.palette-hints button { min-height: 1.875rem; border-radius: .5rem; font-weight: 550; }
@media (max-width: 40rem) {
  .palette-hints { flex-wrap: nowrap; overflow-x: auto; padding: .5rem .75rem; }
  .palette-hints > * { flex: none; }
  .palette-hints button { min-height: 2.25rem; }
  .palette-search { padding: .5rem .75rem; }
  .palette-search input { min-height: 2.75rem; font-size: 1rem; }
}
</style>
