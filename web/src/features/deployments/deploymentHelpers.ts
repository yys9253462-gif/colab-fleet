// 在线模型运行参数徽章与显卡实时遥测合并工具
import type { components } from "@/shared/api/schema.generated";
import type { CardTelemetry } from "./DeploymentCard.vue";
import { deploymentAudioProtocol } from "../playground/audioCapabilities";

type RecipeDeploymentOut = components["schemas"]["RecipeDeploymentOut"];
type PoolNodeOut = components["schemas"]["PoolNodeOut"];
type LiveStatus = components["schemas"]["DeploymentLiveStatusResponse"];

export function buildParamBadges(dep: RecipeDeploymentOut): string[] {
  const badges: string[] = [];
  const params = (dep.params || {}) as Record<string, unknown>;
  const rt = dep.runtime_tuning || {};
  const proto = deploymentAudioProtocol(dep.gateway_access?.protocol, dep.tuning_protocol || "openai-chat");
  const isChat = proto === "openai-chat";

  if (dep.quant_param_key && params[dep.quant_param_key]) {
    badges.push(`精度: ${String(params[dep.quant_param_key])}`);
  }
  if (dep.context_param_key && Number(params[dep.context_param_key]) > 0) {
    const rawCtx = Number(params[dep.context_param_key]);
    const k = Math.round(rawCtx / 1024);
    badges.push(`上下文: ${rawCtx >= 1000000 ? "1M" : k >= 1000 ? `${(k / 1024).toFixed(0)}M` : `${k}K`}`);
  }
  if (isChat) {
    if (rt.temperature !== undefined && rt.temperature !== null) badges.push(`温度: ${rt.temperature}`);
    if (rt.thinking_mode && rt.thinking_mode !== "auto") {
      badges.push(`思考: ${rt.thinking_mode === "on" ? "开启" : "关闭"}`);
    }
  } else {
    if (rt.frames) badges.push(`帧数: ${rt.frames}`);
    if (rt.resolution) badges.push(`画幅: ${rt.resolution}`);
    if (rt.steps) badges.push(`步数: ${rt.steps}`);
    if (rt.voice) badges.push("已配音色/曲风");
  }
  return badges.slice(0, 5);
}

export function resolveCardTelemetry(
  live: LiveStatus | undefined,
  node: PoolNodeOut | undefined
): CardTelemetry {
  const hasLiveVram = live?.vram_total_gb !== undefined && live.vram_total_gb !== null && live.vram_total_gb > 0;
  const nodeTotal = node && node.vram_total_gb > 0 ? node.vram_total_gb : null;
  // 演练模式或节点自带精确总量时，防止探活兜底值将 24GB 卡错刷为 96GB
  const totalGb =
    nodeTotal !== null && (!hasLiveVram || live?.mode === "simulation")
      ? nodeTotal
      : hasLiveVram
      ? live.vram_total_gb ?? nodeTotal
      : nodeTotal;

  const rawUsed = hasLiveVram ? (live.vram_used_gb ?? null) : (node?.vram_used_gb ?? null);
  const usedGb =
    rawUsed !== null && totalGb !== null ? Math.min(rawUsed, totalGb) : rawUsed;

  const percent =
    usedGb !== null && totalGb !== null && totalGb > 0
      ? Number(((usedGb / totalGb) * 100).toFixed(1))
      : (live?.vram_percent ?? node?.vram_percent ?? null);

  return {
    vramUsedGb: usedGb,
    vramTotalGb: totalGb,
    vramPercent: percent,
    gpuUtilPercent: live?.gpu_util_percent ?? node?.gpu_util_percent ?? null,
    temperatureC: live?.gpu_temperature_c ?? node?.gpu_temperature_c ?? null,
    live: Boolean(hasLiveVram),
    sourceLabel: hasLiveVram ? "实时遥测" : node ? "节点快照" : ""
  };
}

// 在线模型页空态文案与操作分发（区分“搜索筛选无匹配”与“全局确实无运行中模型”，零外部导入避免破坏 Node 直载）
export type DeploymentStatusTab = "active" | "failed" | "ended" | "all";

export interface DeploymentsEmptyStateInput {
  statusFilter: DeploymentStatusTab;
  searchQuery: string;
  hasRemoteNodes: boolean;
  runningCount: number;
  currentTabUnfilteredCount: number;
  /** 当前分类在前端已加载到的记录条数（未加载完后端全量历史时用于明确提示搜索范围） */
  loadedCurrentTabCount?: number;
  /** 是否允许继续加载更多更早的历史记录 */
  canLoadMoreHistory?: boolean;
}

export interface DeploymentsEmptyStateView {
  isFilteredEmpty: boolean;
  /** 是否因仅加载了部分历史记录导致的局部无匹配（严禁误报“全库无匹配”） */
  isPartialHistoryScope?: boolean;
  title: string;
  description: string;
  primaryLabel: string;
  primaryAction: "clear-search" | "go-recipes" | "show-all" | "load-more";
  secondaryLabel?: string;
  secondaryAction?: "go-recipes" | "clear-search";
}

export function resolveDeploymentsEmptyState(
  input: DeploymentsEmptyStateInput
): DeploymentsEmptyStateView {
  const cleanSearch = input.searchQuery.trim();
  const runningCount = Math.max(0, Math.round(Number(input.runningCount) || 0));
  const tabCount = Math.max(0, Math.round(Number(input.currentTabUnfilteredCount) || 0));
  const hasLoadedCount =
    typeof input.loadedCurrentTabCount === "number" && Number.isFinite(input.loadedCurrentTabCount);
  const loadedCount = hasLoadedCount ? Math.max(0, Math.round(input.loadedCurrentTabCount!)) : tabCount;
  const isPartialScope = hasLoadedCount && loadedCount < tabCount;

  if (cleanSearch) {
    if (isPartialScope) {
      const unloadedCount = tabCount - loadedCount;
      const canLoadMore = Boolean(input.canLoadMoreHistory);
      return {
        isFilteredEmpty: true,
        isPartialHistoryScope: true,
        title: `当前已加载的 ${loadedCount} 条历史中无匹配`,
        description: `仅在当前已加载的 ${loadedCount} 条记录中搜索「${cleanSearch}」未命中（全库共 ${tabCount} 条，另有 ${unloadedCount} 条更早历史尚未加载）。${canLoadMore ? "可继续加载更多历史再搜索，或清空筛选查看已加载记录。" : "可调整筛选条件或清空筛选查看已加载记录。"}`,
        primaryLabel: canLoadMore ? "继续加载更多历史" : "清空筛选条件",
        primaryAction: canLoadMore ? "load-more" : "clear-search",
        secondaryLabel: canLoadMore ? "清空筛选条件" : "前往模型配方广场",
        secondaryAction: canLoadMore ? "clear-search" : "go-recipes"
      };
    }
    if (input.statusFilter === "active") {
      return {
        isFilteredEmpty: true,
        isPartialHistoryScope: false,
        title: "没有匹配的在线模型",
        description:
          runningCount > 0
            ? `搜索「${cleanSearch}」未匹配到结果，可清空筛选条件查看全部 ${runningCount} 个运行中模型。`
            : `搜索「${cleanSearch}」未匹配到运行中的在线模型，可清空筛选条件重新查看。`,
        primaryLabel: "清空筛选条件",
        primaryAction: "clear-search",
        secondaryLabel: "前往模型配方广场",
        secondaryAction: "go-recipes"
      };
    }
    return {
      isFilteredEmpty: true,
      isPartialHistoryScope: false,
      title: "没有匹配的模型部署记录",
      description:
        tabCount > 0
          ? `搜索「${cleanSearch}」未匹配到结果，可清空筛选条件查看当前分类下的全部 ${tabCount} 条记录。`
          : `搜索「${cleanSearch}」未匹配到任何模型部署记录，可清空筛选条件重新查看。`,
      primaryLabel: "清空筛选条件",
      primaryAction: "clear-search",
      secondaryLabel: "前往模型配方广场",
      secondaryAction: "go-recipes"
    };
  }

  if (input.statusFilter !== "active") {
    const descByTab: Record<Exclude<DeploymentStatusTab, "active">, string> = {
      failed: "当前没有失败状态的模型部署记录。",
      ended: "当前没有已结束的历史模型部署记录。",
      all: input.hasRemoteNodes
        ? "异地显卡的模型会自动同步，查看和操作原部署请回到原面板。"
        : "从配方广场部署模型后，可在这里查看显卡负载、调整推理参数和复制接入信息。"
    };
    return {
      isFilteredEmpty: false,
      title: "暂无匹配的模型部署记录",
      description: descByTab[input.statusFilter],
      primaryLabel: input.statusFilter === "all" ? "前往模型配方广场" : "查看全部部署",
      primaryAction: input.statusFilter === "all" ? "go-recipes" : "show-all",
      ...(input.statusFilter === "all"
        ? {}
        : { secondaryLabel: "前往模型配方广场", secondaryAction: "go-recipes" as const })
    };
  }

  return {
    isFilteredEmpty: false,
    title: input.hasRemoteNodes ? "本面板暂无运行中的模型" : "当前没有运行中的在线模型",
    description: input.hasRemoteNodes
      ? "异地显卡的模型会自动同步，查看和操作原部署请回到原面板。"
      : "从配方广场部署模型后，可在这里查看显卡负载、调整推理参数和复制接入信息。",
    primaryLabel: "前往模型配方广场",
    primaryAction: "go-recipes"
  };
}
