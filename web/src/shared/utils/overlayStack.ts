// 全站顶层弹层统一栈与无障碍焦点锁工具（供通用模态框、超级指令面板、移动端侧滑抽屉共享，根治双层叠层按退出键连环误关与焦点穿透）

const FOCUSABLE_SELECTOR = [
  "button:not([disabled]):not([aria-hidden='true'])",
  "a[href]:not([aria-hidden='true'])",
  "input:not([disabled]):not([type='hidden']):not([aria-hidden='true'])",
  "textarea:not([disabled]):not([aria-hidden='true'])",
  "select:not([disabled]):not([aria-hidden='true'])",
  "summary:not([aria-hidden='true'])",
  "[contenteditable='true']:not([aria-hidden='true'])",
  "[tabindex]:not([tabindex='-1']):not([disabled]):not([aria-hidden='true'])"
].join(", ");

const overlayStack: symbol[] = [];
const scrollLockIds = new Set<symbol>();
let savedBodyOverflow = "";

/** 将弹层压入全局顶层栈，并按需锁住文档背景滚动（轻量非模态气泡可传 lockScroll: false） */
export function pushOverlay(id: symbol, options: { lockScroll?: boolean } = {}): void {
  const existingIdx = overlayStack.indexOf(id);
  if (existingIdx !== -1) {
    overlayStack.splice(existingIdx, 1);
  }
  if (options.lockScroll !== false) {
    if (scrollLockIds.size === 0 && typeof document !== "undefined") {
      savedBodyOverflow = document.body.style.overflow;
      document.body.style.overflow = "hidden";
    }
    scrollLockIds.add(id);
  }
  overlayStack.push(id);
}

/** 将弹层从全局顶层栈移除，返回移除前是否处于栈顶 */
export function removeOverlay(id: symbol): boolean {
  const idx = overlayStack.indexOf(id);
  if (idx === -1) return false;
  const wasTop = idx === overlayStack.length - 1;
  overlayStack.splice(idx, 1);
  if (scrollLockIds.delete(id) && scrollLockIds.size === 0 && typeof document !== "undefined") {
    document.body.style.overflow = savedBodyOverflow;
  }
  return wasTop;
}

/** 判断指定弹层当前是否处于全局栈顶 */
export function isTopOverlay(id: symbol): boolean {
  return overlayStack.length > 0 && overlayStack[overlayStack.length - 1] === id;
}

/** 当前是否存在任意顶层弹层 */
export function hasActiveOverlay(): boolean {
  return overlayStack.length > 0;
}

/** 读取容器内所有当前可见且可被键盘制表键聚焦的元素（含摘要与自定义焦点节点） */
export function getFocusableElements(root: HTMLElement | null): HTMLElement[] {
  if (!root) return [];
  const candidates = Array.from(root.querySelectorAll<HTMLElement>(FOCUSABLE_SELECTOR));
  return candidates.filter((el) => {
    if (el.tabIndex < 0) return false;
    if (el.getClientRects().length === 0) return false;
    const style = window.getComputedStyle(el);
    if (style.visibility === "hidden" || style.display === "none") return false;
    if (style.pointerEvents === "none" && style.opacity === "0") return false;
    return true;
  });
}

/**
 * 统一处理弹层内的 Tab / Shift+Tab 循环焦点陷阱：
 * - 若焦点已漂移至容器外或停留在容器壳体上，自动拉回首/末可聚焦控件；
 * - 到达首/末边界时平滑首尾回环，彻底杜绝逃逸到遮罩后的主画布。
 */
export function trapTabKeyInContainer(ev: KeyboardEvent, container: HTMLElement | null): void {
  if (ev.key !== "Tab" || !container) return;
  const items = getFocusableElements(container);
  if (items.length === 0) {
    ev.preventDefault();
    container.focus({ preventScroll: true });
    return;
  }
  const active = document.activeElement instanceof HTMLElement ? document.activeElement : null;
  const first = items[0];
  const last = items[items.length - 1];

  if (!active || active === container || !container.contains(active)) {
    ev.preventDefault();
    (ev.shiftKey ? last : first).focus({ preventScroll: true });
    return;
  }
  if (ev.shiftKey && active === first) {
    ev.preventDefault();
    last.focus({ preventScroll: true });
    return;
  }
  if (!ev.shiftKey && active === last) {
    ev.preventDefault();
    first.focus({ preventScroll: true });
  }
}
