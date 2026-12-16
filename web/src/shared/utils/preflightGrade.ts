// 统一系统安全与就绪体检评分分级工具（全站总览、设置页与全项体检弹窗共用一套阈值与语义配色）
import type { StatusTone } from "@/shared/components/StatusBadge.vue";

export type PreflightGradeLevel = "A" | "B" | "C" | "D";

export interface PreflightGradeMeta {
  /** 分级代码 */
  level: PreflightGradeLevel;
  /** 弹窗与脱敏摘要完整分级文案 */
  label: string;
  /** 徽章简短分级文案 */
  shortLabel: string;
  /** 统一徽章语义色调 */
  badgeTone: StatusTone;
  /** 环形进度条描边色值 */
  stroke: string;
  /** 文本高亮样式类 */
  textClass: string;
  /** 总览微环进度条样式类 */
  ringClass: string;
  /** 设置页仪表盘配色修饰类 */
  gaugeClass: "" | "good" | "warning" | "danger";
}

/**
 * 规范化体检评分为 0~100 整数；无效值返回 null。
 */
export function normalizePreflightScore(raw: number | null | undefined): number | null {
  if (typeof raw !== "number" || !Number.isFinite(raw)) return null;
  return Math.max(0, Math.min(100, Math.round(raw)));
}

/**
 * 统一体检四级评分阈值：>=90 为 A 级，75~89 为 B 级，55~74 为 C 级，<55 为 D 级。
 */
export function resolvePreflightGrade(rawScore: number): PreflightGradeMeta {
  const score = normalizePreflightScore(rawScore) ?? 0;
  if (score >= 90) {
    return {
      level: "A",
      label: "A 级 · 极佳",
      shortLabel: "基线极佳",
      badgeTone: "success",
      stroke: "#10b981",
      textClass: "text-emerald-600 dark:text-emerald-400",
      ringClass: "text-emerald-600 dark:text-emerald-400",
      gaugeClass: ""
    };
  }
  if (score >= 75) {
    return {
      level: "B",
      label: "B 级 · 良好",
      shortLabel: "基线良好",
      badgeTone: "info",
      stroke: "#3b82f6",
      textClass: "text-sky-600 dark:text-sky-400",
      ringClass: "text-sky-600 dark:text-sky-400",
      gaugeClass: "good"
    };
  }
  if (score >= 55) {
    return {
      level: "C",
      label: "C 级 · 待优化",
      shortLabel: "待优化",
      badgeTone: "warning",
      stroke: "#f59e0b",
      textClass: "text-amber-600 dark:text-amber-400",
      ringClass: "text-amber-500",
      gaugeClass: "warning"
    };
  }
  return {
    level: "D",
    label: "D 级 · 需处理",
    shortLabel: "需处理",
    badgeTone: "danger",
    stroke: "#f43f5e",
    textClass: "text-rose-600 dark:text-rose-400",
    ringClass: "text-rose-500",
    gaugeClass: "danger"
  };
}
