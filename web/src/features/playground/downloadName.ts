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

const IMAGE_MIME_EXT_MAP: Record<string, string> = {
  "image/png": "png",
  "image/jpeg": "jpg",
  "image/jpg": "jpg",
  "image/webp": "webp",
  "image/gif": "gif",
  "image/avif": "avif"
};

/** 按真实安全图像媒体类型或地址后缀推导下载扩展名（绝不把未转码的非 PNG 图像误标为 png） */
export function resolveImageDownloadExt(mime?: string | null, fallbackUrl?: string): string {
  const normalized = (mime || "").split(";", 1)[0].trim().toLowerCase();
  if (normalized && IMAGE_MIME_EXT_MAP[normalized]) {
    return IMAGE_MIME_EXT_MAP[normalized];
  }
  if (fallbackUrl) {
    const cleanPath = fallbackUrl.trim().split(/[?#]/, 1)[0].toLowerCase();
    const match = cleanPath.match(/\.([a-z0-9]{2,5})$/);
    if (match) {
      const ext = match[1] === "jpeg" ? "jpg" : match[1];
      if (ext === "png" || ext === "jpg" || ext === "webp" || ext === "gif" || ext === "avif") {
        return ext;
      }
    }
  }
  return "png";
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
