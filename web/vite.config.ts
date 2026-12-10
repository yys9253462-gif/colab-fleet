// 星穹算力台二代前端构建与开发代理配置
import { fileURLToPath, URL } from "node:url";
import { defineConfig } from "vite";
import vue from "@vitejs/plugin-vue";

export default defineConfig({
  plugins: [vue()],
  // 相对路径打包，天然兼容根域名（/）与任意反向代理子路径
  base: "./",
  resolve: {
    alias: {
      "@": fileURLToPath(new URL("./src", import.meta.url))
    }
  },
  server: {
    port: 5173,
    proxy: {
      "/api": {
        target: "http://127.0.0.1:8765",
        changeOrigin: true,
        ws: true
      },
      "/v1": {
        target: "http://127.0.0.1:8765",
        changeOrigin: true
      },
      "/mcp": {
        target: "http://127.0.0.1:8765",
        changeOrigin: true
      }
    }
  },
  build: {
    outDir: "dist",
    emptyOutDir: true,
    sourcemap: false,
    rollupOptions: {
      output: {
        manualChunks: {
          "vue-core": ["vue", "vue-router", "pinia"],
          "vue-query": ["@tanstack/vue-query"],
          icons: ["lucide-vue-next"]
        }
      }
    }
  }
});
