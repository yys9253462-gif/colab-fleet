import { shallowRef } from "vue";
import { safeSession } from "@/shared/utils/safeStorage";

// 只重试当前构建里的同源分包。不能根据报错地址随意执行代码，也不能把依赖当成页面组件。
const assetRoot = new URL(/* @vite-ignore */ "./", import.meta.url);
const failures = new WeakSet<object>();
window.addEventListener("vite:preloadError", event => {
  const error = (event as Event & { payload?: unknown }).payload;
  if (error instanceof Error) failures.add(error);
});

export function isLoadFailure(error: unknown): error is Error {
  return error instanceof Error && failures.has(error);
}

function failedAsset(error: Error) {
  const match = error.message.match(/https?:\/\/[^\s"'<>]+(?=$|[\s"'<>])/);
  if (!match) return;
  try {
    const url = new URL(match[0]);
    if (url.origin !== location.origin || new URL("./", url).href !== assetRoot.href || url.username || url.password) return;
    return url;
  } catch { return; }
}

function retryStylesheet(url: URL): Promise<void> {
  // Chromium 对连接被重置的样式表也可能创建空 sheet，以 Vite 的加载失败事件为准。
  const link = Array.from(document.querySelectorAll<HTMLLinkElement>('link[rel="stylesheet"]'))
    .find(item => item.href === url.href);
  if (!link) return Promise.reject();
  return new Promise((resolve, reject) => {
    const next = link.cloneNode(false) as HTMLLinkElement;
    next.onload = () => resolve();
    next.onerror = () => reject();
    url.searchParams.set("retry", String(Date.now()));
    next.href = url.href;
    link.replaceWith(next);
  });
}

function waitToRetry(): Promise<void> {
  if (navigator.onLine) return new Promise(resolve => setTimeout(resolve, 250));
  return new Promise(resolve => {
    const timer = window.setTimeout(finish, 15_000);
    function finish() {
      window.clearTimeout(timer);
      window.removeEventListener("online", finish);
      resolve();
    }
    window.addEventListener("online", finish);
  });
}

export function lazyModule<T>(name: string, load: () => Promise<T>): () => Promise<T> {
  return async () => {
    try {
      return await load();
    } catch (error) {
      if (!isLoadFailure(error)) throw error;
      const url = failedAsset(error);
      if (!url) throw error;
      const file = url.pathname.split("/").pop()!;
      // 浏览器会缓存失败的 import；给原文件添加一次性查询参数，不重放点击或业务请求。
      await waitToRetry();
      if (!navigator.onLine) throw error;
      try {
        if (file.endsWith(".css") && error.message.startsWith("Unable to preload CSS")) {
          await retryStylesheet(url);
          return await load();
        }
        if (error instanceof TypeError && file.startsWith(name + "-") && /^[\w-]+\.js$/.test(file)) {
          url.searchParams.set("retry", String(Date.now()));
          return await import(/* @vite-ignore */ url.href);
        }
      } catch { /* 下方统一处理旧版资源过期和持续断网。 */ }
      throw error;
    }
  };
}

export const moduleProblem = shallowRef<{ path: string; updated: boolean } | null>(null);

export function reloadModulePage(path: string) {
  const target = new URL(location.href);
  target.hash = path;
  history.replaceState(null, "", target);
  location.reload();
}

async function hasNewBuild() {
  const entry = document.querySelector<HTMLScriptElement>('script[type="module"][src]');
  if (!entry || !navigator.onLine) return false;
  const response = await fetch(location.pathname, {
    cache: "no-store", redirect: "error", signal: AbortSignal.timeout(4500)
  });
  if (!response.ok) return false;
  const html = new DOMParser().parseFromString(await response.text(), "text/html");
  const src = html.querySelector('script[type="module"][src]')?.getAttribute("src");
  if (!src) return false;
  const next = new URL(src, location.href);
  return next.origin === location.origin && next.pathname !== new URL(entry.src).pathname &&
    new URL("./", next).href === assetRoot.href;
}

// 导航明确请求了另一个页面。确认线上入口已更新才切换，绝不因普通可见性变化丢弃草稿。
export async function reportModuleProblem(path: string, canReplace?: () => boolean) {
  const problem = { path, updated: false };
  moduleProblem.value = problem;
  const updated = await hasNewBuild().catch(() => false);
  if (!updated || moduleProblem.value !== problem) return;
  moduleProblem.value = { path, updated };
  if (!canReplace?.() || document.hidden) return;
  const key = "nexus:module-reload";
  const last = Number(safeSession.getItem(key));
  if (Number.isFinite(last) && Date.now() - last < 60_000) return;
  safeSession.setItem(key, String(Date.now()));
  reloadModulePage(path);
}
