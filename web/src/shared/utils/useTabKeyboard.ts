// 轻量无障碍页签栏键盘漫游组合工具（支持左右方向键、Home 与 End 顺滑切换页签并同步移动焦点）

/**
 * 在页签栏按钮上绑定 `@keydown`，统一支持 ArrowLeft / ArrowRight / Home / End 键盘漫游切换，
 * 并自动将焦点移至新激活页签按钮。
 */
export function handleTabListKeydown<T extends string>(
  ev: KeyboardEvent,
  keys: readonly T[],
  currentKey: T,
  onSelect: (nextKey: T) => void
): void {
  if (keys.length === 0) return;
  const currentIdx = keys.indexOf(currentKey);
  let nextIdx = -1;

  if (ev.key === "ArrowRight") {
    nextIdx = currentIdx < 0 ? 0 : (currentIdx + 1) % keys.length;
  } else if (ev.key === "ArrowLeft") {
    nextIdx = currentIdx < 0 ? keys.length - 1 : (currentIdx - 1 + keys.length) % keys.length;
  } else if (ev.key === "Home") {
    nextIdx = 0;
  } else if (ev.key === "End") {
    nextIdx = keys.length - 1;
  } else {
    return;
  }

  ev.preventDefault();
  const nextKey = keys[nextIdx];
  onSelect(nextKey);

  const currentTarget = ev.currentTarget instanceof HTMLElement ? ev.currentTarget : null;
  const tablist = currentTarget?.closest('[role="tablist"]');
  if (tablist) {
    const tabButtons = Array.from(tablist.querySelectorAll<HTMLElement>('[role="tab"]:not([disabled])'));
    tabButtons[nextIdx]?.focus({ preventScroll: true });
  }
}
