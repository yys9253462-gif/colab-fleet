// 浏览器禁用存储时，只在当前页面维持交互所需状态。异常不应阻止清理和退出。
function safeStorage(kind: "localStorage" | "sessionStorage") {
  const memory = new Map<string, string | null>();
  if (kind === "localStorage" && typeof window !== "undefined") {
    window.addEventListener("storage", (event) => {
      if (event.key === null) {
        memory.clear();
      } else {
        memory.delete(event.key);
      }
    });
  }
  return {
    getItem(key: string): string | null {
      if (memory.has(key)) return memory.get(key) ?? null;
      try { return window[kind].getItem(key); } catch { return null; }
    },
    setItem(key: string, value: string): boolean {
      try { window[kind].setItem(key, value); memory.delete(key); return true; }
      catch { memory.set(key, value); return false; }
    },
    removeItem(key: string): boolean {
      try { window[kind].removeItem(key); memory.delete(key); return true; }
      catch { memory.set(key, null); return false; }
    },
    invalidateMemoryKey(key: string) {
      memory.delete(key);
    },
    clearMemory() {
      memory.clear();
    },
    removeByPrefix(prefix: string) {
      for (const k of Array.from(memory.keys())) {
        if (k.startsWith(prefix)) memory.delete(k);
      }
      try {
        const storage = window[kind];
        for (const k of Object.keys(storage)) {
          if (k.startsWith(prefix)) storage.removeItem(k);
        }
      } catch {
        // 浏览器已禁用存储时仅清理内存回退。
      }
    }
  };
}

export const safeLocal = safeStorage("localStorage");
export const safeSession = safeStorage("sessionStorage");
