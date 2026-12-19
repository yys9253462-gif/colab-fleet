// 星穹算力台二代前端主入口（挂载前同步恢复字号并立即并行预取鉴权状态，缩短跨国首屏瀑布）
import { createApp } from "vue";
import { createPinia } from "pinia";
import { VueQueryPlugin, QueryClient } from "@tanstack/vue-query";
import App from "./app/App.vue";
import { router } from "./app/router";
import { ApiError } from "./shared/api/client";
import { useAuthStore } from "./shared/stores/authStore";
import { applyFontScaleToDocument, readStoredFontScale } from "./shared/stores/uiStore";
import "./index.css";

// 挂载首帧前同步写入全局字号缩放比例，避免刷新闪屏（主题类由 index.html 与 uiStore 统一维护）
applyFontScaleToDocument(readStoredFontScale());

const queryClient = new QueryClient({
  defaultOptions: {
    queries: {
      staleTime: 15_000,
      retry: (failureCount, error) => !(error instanceof ApiError && error.status >= 400 && error.status < 500) && failureCount < 1,
      refetchOnWindowFocus: true
    }
  }
});

const pinia = createPinia();
const app = createApp(App);
app.use(pinia);

// 在路由挂载前立即并行发起会话预检，与前端初始化重叠消除首屏串行等待
void useAuthStore(pinia).refreshStatus();

app.use(VueQueryPlugin, { queryClient });
app.use(router);
app.mount("#app");
