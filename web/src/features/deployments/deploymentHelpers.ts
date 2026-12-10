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
