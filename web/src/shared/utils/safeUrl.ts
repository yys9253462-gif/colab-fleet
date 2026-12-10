/**
 * 只放行可安全绑定到 href/src 的地址，拦截 javascript:、data:text/html 等可执行协议。
 * 后端或上游模型返回的地址一律先经过这里，再绑定到可点击元素上。
 */
export function isSafeHttpUrl(raw: string | null | undefined): boolean {
  if (!raw) return false;
  return /^https?:\/\/[^\s<>]+$/i.test(raw.trim());
}

/** 媒体结果链接：额外允许本页生成的 blob: 地址。 */
export function isSafeMediaUrl(raw: string | null | undefined): boolean {
  if (!raw) return false;
  const trimmed = raw.trim();
  return isSafeHttpUrl(trimmed) || /^blob:https?:\/\/[^\s<>]+$/i.test(trimmed);
}

/** 返回可绑定的安全链接；不安全时返回 undefined，使 :href 不渲染。 */
export function safeHref(raw: string | null | undefined): string | undefined {
  return isSafeHttpUrl(raw) ? raw!.trim() : undefined;
}
