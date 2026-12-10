// 统一网关试验场可读产物下载命名工具（自动提取模型短名、安全清洗提示词摘要与时分戳）

function pad2(n: number): string {
  return String(n).padStart(2, "0");
}

function sanitizeSegment(raw: string, maxLen: number): string {
  return (raw || "")
    .replace(/[\\/:*?"<>|\r\n\t]+/g, " ")
    .replace(/\s+/g, "-")
    .replace(/[^\p{L}\p{N}_.-]/gu, "")
    .replace(/-+/g, "-")
    .replace(/^[-_.]+|[-_.]+$/g, "")
    .slice(0, maxLen);
}

/** 生成人类可读、跨平台安全的文件名，例如：星穹绘图_FLUX2-dev_霓虹古镇海报_1210_0125.png */
export function buildReadableDownloadName(
  prefix: string,
  modelName: string,
  promptExcerpt: string,
  ext: string
): string {
  const now = new Date();
  const stamp = `${pad2(now.getMonth() + 1)}${pad2(now.getDate())}_${pad2(now.getHours())}${pad2(now.getMinutes())}`;
  const rawModelTail = (modelName || "").split("/").pop() || "";
  const modelSeg = sanitizeSegment(rawModelTail, 20);
  const promptSeg = sanitizeSegment(promptExcerpt, 14);
  const parts = [prefix, modelSeg, promptSeg, stamp].filter(Boolean);
  const safeExt = (ext || "txt").replace(/[^a-z0-9]/gi, "").toLowerCase() || "txt";
  return `${parts.join("_")}.${safeExt}`;
}
