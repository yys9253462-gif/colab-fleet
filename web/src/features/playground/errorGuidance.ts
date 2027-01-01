// 统一网关试验场多模态异常分级中文排障助手与 Base64 安全 Blob 转换工具

export type PlaygroundErrorAction = "issue_key" | "change_key" | "deploy_model" | "retry" | "none";

export interface PlaygroundErrorGuide {
  kind: "missing_key" | "auth_invalid" | "no_model" | "timeout_or_busy" | "generic";
  hint: string;
  action: PlaygroundErrorAction;
  actionLabel: string;
}

/** 按 HTTP 状态码与中文/英文错误特征生成分级排障建议与一键补救动作 */
export function classifyPlaygroundError(statusCode: number, message: string): PlaygroundErrorGuide {
  const text = (message || "").toLowerCase();

  if (statusCode === 401 || statusCode === 403 || /(unauthorized|invalid.*api.?key|密钥无效|鉴权失败|未授权|作用域|权限不足|已停用)/.test(text)) {
    return {
      kind: "auth_invalid",
      hint: "当前密钥可能已吊销、写错或缺少该模态授权作用域，建议更换或重新签发全权限会话密钥。",
      action: "change_key",
      actionLabel: "更换 / 重签密钥"
    };
  }

  const isCircuitOrBusy = /(熔断|circuit[ _-]+(?:breaker|(?:is )?open)|timeout|timed out|限流|rate.?limit|502|504|gateway|连接中断|网络|failed to fetch|忙碌|繁忙|过载|overload|排队|冷却|暂未响应|缺货)/.test(text);
  const isExplicitNoModel = /(model.?not.?found|no.?available|没有在线|尚未就绪|未找到.*模型|已停服|未部署)/.test(text);

  if (
    statusCode === 404 ||
    (isExplicitNoModel && !isCircuitOrBusy) ||
    (statusCode !== 503 && /(服务不可用|暂不可用)/.test(text) && !isCircuitOrBusy)
  ) {
    return {
      kind: "no_model",
      hint: "当前没有匹配的在线推理实例承接该模型或模态，请先在模型广场部署或切选顶部已有在线模型。",
      action: "deploy_model",
      actionLabel: "去广场部署模型"
    };
  }

  if (
    statusCode === 408 ||
    statusCode === 429 ||
    statusCode === 502 ||
    statusCode === 503 ||
    statusCode === 504 ||
    isCircuitOrBusy
  ) {
    return {
      kind: "timeout_or_busy",
      hint: "云端节点可能正处于模型冷加载、高并发排队、临时熔断冷却或短时网络抖动，稍候几秒点击重试通常即可恢复。",
      action: "retry",
      actionLabel: "一键重试"
    };
  }

  return {
    kind: "generic",
    hint: "可微调参数或提示词后直接点击重试。",
    action: "retry",
    actionLabel: "重新尝试"
  };
}

// 与 modelFetch.ts 的 isRasterData 保持同一图像安全白名单集合（支持 png/jpeg/webp/gif/avif，严禁 svg）
const SAFE_IMAGE_MIMES = new Set(["image/png", "image/jpeg", "image/webp", "image/gif", "image/avif"]);
const SAFE_VIDEO_MIMES = new Set(["video/mp4", "video/webm", "video/ogg"]);
const SAFE_AUDIO_MIME_RE = /^audio\/[a-z0-9][a-z0-9.+-]{0,31}$/;

export type SafeMediaKind = "image" | "video" | "audio";

function normalizeMime(mime: string | null | undefined): string {
  return (mime || "").split(";", 1)[0].trim().toLowerCase();
}

/** 规范化图像媒体类型（将历史别名 image/jpg 统一收口为 image/jpeg） */
export function normalizeImageMime(mime: string | null | undefined): string {
  const normalized = normalizeMime(mime);
  return normalized === "image/jpg" ? "image/jpeg" : normalized;
}

/** 根据文件头魔数识别安全白名单内的真实栅格图像格式（仅识别 PNG/JPEG/GIF/WebP/AVIF） */
export function detectSafeImageMimeFromBytes(bytes: Uint8Array): string | null {
  if (!bytes || bytes.byteLength < 3) return null;
  // PNG: 89 50 4E 47 0D 0A 1A 0A
  if (
    bytes.byteLength >= 8 &&
    bytes[0] === 0x89 &&
    bytes[1] === 0x50 &&
    bytes[2] === 0x4e &&
    bytes[3] === 0x47 &&
    bytes[4] === 0x0d &&
    bytes[5] === 0x0a &&
    bytes[6] === 0x1a &&
    bytes[7] === 0x0a
  ) {
    return "image/png";
  }
  // JPEG: FF D8 FF
  if (bytes[0] === 0xff && bytes[1] === 0xd8 && bytes[2] === 0xff) {
    return "image/jpeg";
  }
  // GIF87a / GIF89a
  if (
    bytes.byteLength >= 6 &&
    bytes[0] === 0x47 &&
    bytes[1] === 0x49 &&
    bytes[2] === 0x46 &&
    bytes[3] === 0x38 &&
    (bytes[4] === 0x37 || bytes[4] === 0x39) &&
    bytes[5] === 0x61
  ) {
    return "image/gif";
  }
  // WebP: RIFF....WEBP
  if (
    bytes.byteLength >= 12 &&
    bytes[0] === 0x52 &&
    bytes[1] === 0x49 &&
    bytes[2] === 0x46 &&
    bytes[3] === 0x46 &&
    bytes[8] === 0x57 &&
    bytes[9] === 0x45 &&
    bytes[10] === 0x42 &&
    bytes[11] === 0x50
  ) {
    return "image/webp";
  }
  // AVIF: ....ftyp(avif|avis) 或兼容品牌含 avif/avis
  if (
    bytes.byteLength >= 12 &&
    bytes[4] === 0x66 &&
    bytes[5] === 0x74 &&
    bytes[6] === 0x79 &&
    bytes[7] === 0x70
  ) {
    const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
    const boxSize = Math.min(bytes.byteLength, view.getUint32(0, false) || bytes.byteLength);
    const isAvifBrand = (offset: number) =>
      offset + 4 <= boxSize &&
      bytes[offset] === 0x61 &&
      bytes[offset + 1] === 0x76 &&
      bytes[offset + 2] === 0x69 &&
      (bytes[offset + 3] === 0x66 || bytes[offset + 3] === 0x73);
    if (isAvifBrand(8)) return "image/avif";
    for (let off = 16; off + 4 <= boxSize; off += 4) {
      if (isAvifBrand(off)) return "image/avif";
    }
  }
  return null;
}

/** 拦截伪装为栅格图的可执行文档字节头（如 SVG / HTML / XML / Script） */
export function looksLikeMarkupBytes(bytes: Uint8Array): boolean {
  if (!bytes || bytes.byteLength === 0) return false;
  let offset = 0;
  // 跳过可选的 UTF-8 BOM
  if (bytes.byteLength >= 3 && bytes[0] === 0xef && bytes[1] === 0xbb && bytes[2] === 0xbf) {
    offset = 3;
  }
  while (offset < bytes.byteLength && (bytes[offset] === 0x20 || bytes[offset] === 0x09 || bytes[offset] === 0x0a || bytes[offset] === 0x0d)) {
    offset += 1;
  }
  if (offset >= bytes.byteLength || bytes[offset] !== 0x3c) return false;
  const sampleEnd = Math.min(bytes.byteLength, offset + 24);
  let head = "";
  for (let i = offset; i < sampleEnd; i += 1) {
    head += String.fromCharCode(bytes[i]);
  }
  return /^<(?:svg|!doctype|html|script|\?xml)\b/i.test(head);
}

/** 校验媒体类型是否位于安全白名单内（严禁放行 text/html 或 image/svg+xml 等可执行同源类型） */
export function isSafeMediaMime(mime: string | null | undefined, kind?: SafeMediaKind): boolean {
  const normalized = normalizeMime(mime);
  if (!normalized || normalized === "text/html" || normalized === "image/svg+xml") return false;
  if (kind === "image") return SAFE_IMAGE_MIMES.has(normalized);
  if (kind === "video") return SAFE_VIDEO_MIMES.has(normalized);
  if (kind === "audio") return SAFE_AUDIO_MIME_RE.test(normalized);
  return SAFE_IMAGE_MIMES.has(normalized) || SAFE_VIDEO_MIMES.has(normalized) || SAFE_AUDIO_MIME_RE.test(normalized);
}

/** 将媒体类型收口至指定分类的安全白名单内，非法类型一律回退至固定安全类型 */
export function sanitizeMediaMime(
  mime: string | null | undefined,
  fallback: string,
  kind?: SafeMediaKind
): string {
  const normalized = normalizeMime(mime);
  if (isSafeMediaMime(normalized, kind)) return normalized;
  const safeFallback = normalizeMime(fallback);
  if (isSafeMediaMime(safeFallback, kind)) return safeFallback;
  if (kind === "video") return "video/mp4";
  if (kind === "audio") return "audio/mpeg";
  return "image/png";
}

function inferMediaKind(mime: string): SafeMediaKind | undefined {
  const normalized = normalizeMime(mime);
  if (normalized.startsWith("image/")) return "image";
  if (normalized.startsWith("video/")) return "video";
  if (normalized.startsWith("audio/")) return "audio";
  return undefined;
}

function parseBase64MediaInput(
  b64: string,
  defaultMime: string,
  allowedKind?: SafeMediaKind
): { mime: string; pure: string; kind: SafeMediaKind | undefined } {
  const kind = allowedKind ?? inferMediaKind(defaultMime);
  const raw = b64.trim();
  let mime = kind === "image" ? normalizeImageMime(defaultMime) : normalizeMime(defaultMime);
  let pure = raw;
  if (/^data:/i.test(raw)) {
    const commaIdx = raw.indexOf(",");
    if (commaIdx === -1) {
      throw new Error("服务端返回的媒体数据格式无效，已安全拦截");
    }
    const header = raw.slice(5, commaIdx);
    const parts = header.split(";").map((part) => part.trim().toLowerCase());
    if (!parts.includes("base64")) {
      throw new Error("服务端返回的媒体数据缺少 Base64 编码标记，已安全拦截");
    }
    mime = kind === "image" ? normalizeImageMime(parts[0] || "") : (parts[0] || "");
    pure = raw.slice(commaIdx + 1);
  }
  if (!isSafeMediaMime(mime, kind)) {
    throw new Error("服务端返回了不受支持的媒体类型，已安全拦截");
  }
  return { mime, pure, kind };
}

/** 快速解析 Base64（或 data: 地址）图像的真实安全媒体类型（仅解码前部魔数字节，不重复全量解码） */
export function resolveBase64ImageMime(b64: string, defaultMime = "image/png"): string {
  const { mime, pure } = parseBase64MediaInput(b64, defaultMime, "image");
  const compact = pure.replace(/\s+/g, "");
  const headLen = Math.min(compact.length, 64);
  const alignedLen = headLen - (headLen % 4);
  const prefix = alignedLen > 0 ? compact.slice(0, alignedLen) : compact;
  if (prefix) {
    const bin = globalThis.atob(prefix);
    const sample = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i += 1) {
      sample[i] = bin.charCodeAt(i);
    }
    if (looksLikeMarkupBytes(sample)) {
      throw new Error("服务端返回了不受支持的媒体类型，已安全拦截");
    }
    const detected = detectSafeImageMimeFromBytes(sample);
    if (detected) return detected;
  }
  return mime;
}

const SAFE_MP4_FTYP_BRANDS = new Set([
  "isom", "iso2", "iso3", "iso4", "iso5", "iso6",
  "mp41", "mp42", "mp71", "avc1", "hvc1", "hev1",
  "M4V ", "m4v ", "f4v ", "dash", "msdh", "msix",
  "3gp4", "3gp5", "3gp6", "3gp7", "3g2a", "qt  "
]);

export interface SafeVideoFormatInfo {
  mime: "video/mp4" | "video/webm" | "video/ogg";
  ext: "mp4" | "webm" | "ogg";
  label: "MP4" | "WebM" | "Ogg";
}

/** 按受支持的安全视频 MIME 构造标准格式元信息 */
export function videoFormatFromMime(mime: string | null | undefined): SafeVideoFormatInfo | null {
  const normalized = normalizeMime(mime);
  if (normalized === "video/mp4") return { mime: "video/mp4", ext: "mp4", label: "MP4" };
  if (normalized === "video/webm") return { mime: "video/webm", ext: "webm", label: "WebM" };
  if (normalized === "video/ogg") return { mime: "video/ogg", ext: "ogg", label: "Ogg" };
  return null;
}

/** 按文件地址后缀或 data:video/...;base64 头识别受支持的安全视频格式 */
export function videoFormatFromUrl(url: string | null | undefined): SafeVideoFormatInfo | null {
  const raw = (url || "").trim();
  if (!raw) return null;
  if (/^data:/i.test(raw)) {
    const commaIdx = raw.indexOf(",");
    if (commaIdx === -1) return null;
    const header = raw.slice(5, commaIdx);
    const firstPart = header.split(";")[0] || "";
    return videoFormatFromMime(firstPart);
  }
  const cleanPath = raw.split(/[?#]/, 1)[0].toLowerCase();
  const match = cleanPath.match(/\.([a-z0-9]{2,5})$/);
  if (!match) return null;
  if (match[1] === "mp4" || match[1] === "m4v") return { mime: "video/mp4", ext: "mp4", label: "MP4" };
  if (match[1] === "webm") return { mime: "video/webm", ext: "webm", label: "WebM" };
  if (match[1] === "ogg" || match[1] === "ogv") return { mime: "video/ogg", ext: "ogg", label: "Ogg" };
  return null;
}

/** 根据容器头魔数识别安全白名单内的真实视频格式（WebM / Ogg / MP4，严禁放行伪装标记文档或 AVIF 图像） */
export function detectSafeVideoMimeFromBytes(
  bytes: Uint8Array
): "video/mp4" | "video/webm" | "video/ogg" | null {
  if (!bytes || bytes.byteLength < 4 || looksLikeMarkupBytes(bytes)) return null;
  // WebM (EBML): 1A 45 DF A3
  if (bytes[0] === 0x1a && bytes[1] === 0x45 && bytes[2] === 0xdf && bytes[3] === 0xa3) {
    return "video/webm";
  }
  // Ogg: 4F 67 67 53 ("OggS")，校验版本号为 0
  if (
    bytes[0] === 0x4f &&
    bytes[1] === 0x67 &&
    bytes[2] === 0x67 &&
    bytes[3] === 0x53 &&
    (bytes.byteLength < 5 || bytes[4] === 0x00)
  ) {
    return "video/ogg";
  }
  // MP4: offset 4..7 为 "ftyp"，排除 AVIF 图像品牌
  if (
    bytes.byteLength >= 8 &&
    bytes[4] === 0x66 &&
    bytes[5] === 0x74 &&
    bytes[6] === 0x79 &&
    bytes[7] === 0x70
  ) {
    if (bytes.byteLength < 12) return "video/mp4";
    const brand = String.fromCharCode(bytes[8], bytes[9], bytes[10], bytes[11]);
    if (brand === "avif" || brand === "avis") return null;
    if (SAFE_MP4_FTYP_BRANDS.has(brand)) return "video/mp4";
    const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
    const boxSize = Math.min(bytes.byteLength, view.getUint32(0, false) || bytes.byteLength);
    for (let off = 16; off + 4 <= boxSize; off += 4) {
      const compat = String.fromCharCode(bytes[off], bytes[off + 1], bytes[off + 2], bytes[off + 3]);
      if (SAFE_MP4_FTYP_BRANDS.has(compat)) return "video/mp4";
    }
  }
  return null;
}

/** 快速解析 Base64（或 data: 地址）视频的真实安全媒体类型（优先按容器魔数识别，防止省略 mime_type 时误标 MP4） */
export function resolveBase64VideoMime(
  b64: string,
  declaredMime?: string | null
): "video/mp4" | "video/webm" | "video/ogg" | null {
  const raw = b64.trim();
  let pure = raw;
  let explicitMime = declaredMime ? normalizeMime(declaredMime) : "";
  if (/^data:/i.test(raw)) {
    const commaIdx = raw.indexOf(",");
    if (commaIdx === -1) {
      throw new Error("服务端返回的媒体数据格式无效，已安全拦截");
    }
    const header = raw.slice(5, commaIdx);
    const parts = header.split(";").map((part) => part.trim().toLowerCase());
    if (!parts.includes("base64")) {
      throw new Error("服务端返回的媒体数据缺少 Base64 编码标记，已安全拦截");
    }
    explicitMime = parts[0] || "";
    if (!isSafeMediaMime(explicitMime, "video")) {
      throw new Error("服务端返回了不受支持的媒体类型，已安全拦截");
    }
    pure = raw.slice(commaIdx + 1);
  } else if (explicitMime && !isSafeMediaMime(explicitMime, "video")) {
    throw new Error("服务端返回了不受支持的媒体类型，已安全拦截");
  }
  const compact = pure.replace(/\s+/g, "");
  const headLen = Math.min(compact.length, 96);
  const alignedLen = headLen - (headLen % 4);
  const prefix = alignedLen > 0 ? compact.slice(0, alignedLen) : compact;
  if (prefix) {
    const bin = globalThis.atob(prefix);
    const sample = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i += 1) {
      sample[i] = bin.charCodeAt(i);
    }
    if (looksLikeMarkupBytes(sample)) {
      throw new Error("服务端返回了不受支持的媒体类型，已安全拦截");
    }
    const detected = detectSafeVideoMimeFromBytes(sample);
    if (detected) return detected;
  }
  const fromDeclared = videoFormatFromMime(explicitMime);
  return fromDeclared ? fromDeclared.mime : null;
}

/** 统一解析视频容器与媒体类型（综合字节魔数、Base64 头、响应头/声明 MIME 与地址后缀，绝不无依据强标 MP4） */
export function resolveSafeVideoFormat(input: {
  mimeType?: string | null;
  url?: string | null;
  bytes?: Uint8Array | null;
  b64?: string | null;
}): SafeVideoFormatInfo | null {
  if (input.bytes && input.bytes.byteLength > 0) {
    if (looksLikeMarkupBytes(input.bytes)) {
      throw new Error("服务端返回了不受支持的媒体类型，已安全拦截");
    }
    const detected = detectSafeVideoMimeFromBytes(input.bytes);
    if (detected) return videoFormatFromMime(detected);
  }
  if (input.b64 && input.b64.trim()) {
    const detected = resolveBase64VideoMime(input.b64, input.mimeType);
    if (detected) return videoFormatFromMime(detected);
  }
  const fromMime = videoFormatFromMime(input.mimeType);
  if (fromMime) return fromMime;
  const fromUrl = videoFormatFromUrl(input.url);
  if (fromUrl) return fromUrl;
  return null;
}

/** 将 Base64（含或不含 data: 前缀）转为轻量浏览器 Blob URL，强制执行严格安全媒体类型白名单与真实容器魔数识别 */
export function decodeBase64ToBlobUrl(
  b64: string,
  defaultMime: string,
  allowedKind?: SafeMediaKind
): string {
  const { mime: declaredMime, pure, kind } = parseBase64MediaInput(b64, defaultMime, allowedKind);
  const bin = globalThis.atob(pure.replace(/\s+/g, ""));
  const bytes = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i += 1) {
    bytes[i] = bin.charCodeAt(i);
  }
  let finalMime = declaredMime;
  if (kind === "image") {
    if (looksLikeMarkupBytes(bytes)) {
      throw new Error("服务端返回了不受支持的媒体类型，已安全拦截");
    }
    const detected = detectSafeImageMimeFromBytes(bytes);
    if (detected) finalMime = detected;
  } else if (kind === "video") {
    if (looksLikeMarkupBytes(bytes)) {
      throw new Error("服务端返回了不受支持的媒体类型，已安全拦截");
    }
    const detected = detectSafeVideoMimeFromBytes(bytes);
    if (detected) finalMime = detected;
  }
  return URL.createObjectURL(new Blob([bytes], { type: finalMime }));
}
