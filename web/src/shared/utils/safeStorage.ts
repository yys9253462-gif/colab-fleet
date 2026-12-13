// 浏览器禁用存储时，只在当前页面维持交互所需状态。异常不应阻止清理和退出。
function safeStorage(kind: "localStorage" | "sessionStorage") {
  const memory = new Map<string, string | null>();
  return {
    getItem(key: string): string | null {
      if (memory.has(key)) return memory.get(key) ?? null;
      try { return window[kind].getItem(key); } catch { return null; }
    },
    setItem(key: string, value: string) {
      try { window[kind].setItem(key, value); memory.delete(key); }
      catch { memory.set(key, value); }
    },
    removeItem(key: string) {
      try { window[kind].removeItem(key); memory.delete(key); }
      catch { memory.set(key, null); }
    }
  };
}

export const safeLocal = safeStorage("localStorage");
export const safeSession = safeStorage("sessionStorage");
