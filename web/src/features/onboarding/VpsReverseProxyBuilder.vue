<script setup lang="ts">
import { useId } from "vue";
const inputId = useId();
// 云主机可视化反向代理生成器（防注入校验域名/端口/子路径，一键生成 Caddyfile 与 Nginx 流式反代配置）
import { computed, ref } from "vue";
import { AlertTriangle, Compass, Globe, ShieldCheck } from "lucide-vue-next";
import CopyButton from "@/shared/components/CopyButton.vue";
import { useUiStore } from "@/shared/stores/uiStore";

const props = withDefaults(
  defineProps<{
    /** 默认本机后端端口 */
    defaultPort?: number;
  }>(),
  { defaultPort: 8765 }
);

const ui = useUiStore();
const domain = ref("nexus.example.com");
const localPort = ref<number>(props.defaultPort);
const subPath = ref("");
const activeFormat = ref<"caddy" | "nginx">("caddy");

const DOMAIN_RE = /^(?:[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?\.)+[a-zA-Z]{2,63}$/;
// 逐段校验子路径：严禁连续斜杠（//），防止生成协议相对开放重定向
const SUBPATH_RE = /^\/[a-zA-Z0-9_-]+(?:\/[a-zA-Z0-9_-]+)*$/;

function fillCurrentDomain(): void {
  if (typeof window === "undefined") return;
  const host = (window.location.hostname || "").trim().toLowerCase();
  if (!host || host === "localhost" || host === "127.0.0.1" || host === "::1" || !DOMAIN_RE.test(host)) {
    ui.notify("info", "当前为本机回环或纯网际地址", "请手动填写已解析到该云主机的公网域名，如 colab.example.com。");
    return;
  }
  domain.value = host;
  ui.notify("success", "已自动填入当前访问域名", host);
}

const cleanDomain = computed(() => domain.value.trim().toLowerCase());
const rawPortNum = computed(() => Number(localPort.value));
const isPortValid = computed(
  () => Number.isInteger(rawPortNum.value) && rawPortNum.value >= 1024 && rawPortNum.value <= 65535
);
const cleanPort = computed(() => (isPortValid.value ? rawPortNum.value : 8765));
const rawSubPath = computed(() => subPath.value.trim());
const cleanSubPath = computed(() => {
  const raw = rawSubPath.value.replace(/\/+$/, "");
  if (!raw || raw === "/") return "";
  return raw.startsWith("/") ? raw : `/${raw}`;
});

const validationError = computed(() => {
  if (!DOMAIN_RE.test(cleanDomain.value)) {
    return "请输入合法域名（如 nexus.example.com，勿包含协议头或特殊符号）";
  }
  if (!isPortValid.value) {
    return "本机服务监听端口须为 1024 ~ 65535 之间的整数，请修正后再复制配置";
  }
  if (rawSubPath.value.includes("//")) {
    return "子路径不可包含连续斜杠（//），请使用单斜杠分隔（如 /nexus）";
  }
  if (cleanSubPath.value && (cleanSubPath.value.length > 41 || !SUBPATH_RE.test(cleanSubPath.value))) {
    return "子路径仅允许以 / 开头的字母、数字、下划线或短横线，且总长不超过 41 位（如 /nexus）";
  }
  return "";
});

const caddyConfig = computed(() => {
  if (validationError.value) return "# 请先修正上方域名、端口或子路径格式";
  const upstream = `127.0.0.1:${cleanPort.value}`;
  if (cleanSubPath.value) {
    return `${cleanDomain.value} {
    encode gzip zstd

    # 挂载子路径反代（保持流式响应零缓冲与大视频上传不超时）
    redir ${cleanSubPath.value} ${cleanSubPath.value}/ 308
    handle_path ${cleanSubPath.value}/* {
        reverse_proxy ${upstream} {
            flush_interval -1
            header_up X-Forwarded-Proto {scheme}
            header_up X-Forwarded-Host {host}
            transport http {
                read_timeout 600s
                write_timeout 600s
            }
        }
    }
}`;
  }
  return `${cleanDomain.value} {
    encode gzip zstd

    # 根域名一键自动签发 HTTPS 证书（全模态流式 SSE/WebSocket 零缓冲）
    reverse_proxy ${upstream} {
        flush_interval -1
        header_up X-Forwarded-Proto {scheme}
        header_up X-Forwarded-Host {host}
        transport http {
            read_timeout 600s
            write_timeout 600s
        }
    }
}`;
});

const nginxConfig = computed(() => {
  if (validationError.value) return "# 请先修正上方域名、端口或子路径格式";
  const loc = cleanSubPath.value ? `${cleanSubPath.value}/` : "/";
  const pass = cleanSubPath.value
    ? `http://127.0.0.1:${cleanPort.value}/`
    : `http://127.0.0.1:${cleanPort.value}`;
  const exactRedirectBlock = cleanSubPath.value
    ? `\n    # 无尾斜杠访问子路径时自动 308 补齐末尾斜杠，防止直接 404\n    location = ${cleanSubPath.value} {\n        return 308 ${cleanSubPath.value}/;\n    }\n`
    : "";
  return `server {
    listen 443 ssl;
    # Nginx 1.25.1 及以上可启用下一行
    # http2 on;
    server_name ${cleanDomain.value};

    # 请替换为实际证书路径
    ssl_certificate     /etc/letsencrypt/live/${cleanDomain.value}/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/${cleanDomain.value}/privkey.pem;
    client_max_body_size 128m;
${exactRedirectBlock}
    location ${loc} {
        proxy_pass ${pass};
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "upgrade";
        # 关闭缓冲以支持流式对话 SSE 与交互终端实时输出
        proxy_buffering off;
        proxy_read_timeout 600s;
        proxy_send_timeout 600s;
    }
}`;
});

const activeSnippet = computed(() => (activeFormat.value === "caddy" ? caddyConfig.value : nginxConfig.value));
</script>

<template>
  <section class="nexus-card space-y-4 rounded-2xl p-5 text-xs">
    <div class="flex flex-wrap items-center justify-between gap-2">
      <div class="flex items-center gap-2">
        <Globe class="h-4 w-4 text-sky-600 dark:text-sky-400" />
        <div>
          <h3 class="text-sm font-semibold text-nexus-text">云主机可视化反向代理生成器</h3>
          <p class="text-[11px] text-nexus-muted">
            一键生成支持流式对话（SSE）、网页交互终端（WebSocket）与 128MB 视频流的反代配置
          </p>
        </div>
      </div>

      <div class="inline-flex rounded-xl border border-nexus-border bg-nexus-elevated p-0.5">
        <button
          type="button"
          class="rounded-lg px-2.5 py-1 text-[11px] font-medium transition"
          :class="activeFormat === 'caddy' ? 'bg-nexus-surface text-sky-600 shadow-sm dark:text-sky-400' : 'text-nexus-muted hover:text-nexus-text'"
          @click="activeFormat = 'caddy'"
        >
          Caddyfile（推荐自动证书）
        </button>
        <button
          type="button"
          class="rounded-lg px-2.5 py-1 text-[11px] font-medium transition"
          :class="activeFormat === 'nginx' ? 'bg-nexus-surface text-sky-600 shadow-sm dark:text-sky-400' : 'text-nexus-muted hover:text-nexus-text'"
          @click="activeFormat = 'nginx'"
        >
          Nginx 配置
        </button>
      </div>
    </div>

    <div class="grid gap-3 sm:grid-cols-3">
      <div>
        <div class="mb-1 flex items-center justify-between gap-2">
          <label :for="`proxy-${inputId}-domain`" class="text-nexus-muted">公网访问域名</label>
          <button
            type="button"
            class="inline-flex items-center gap-1 rounded-md border border-nexus-border bg-nexus-elevated px-1.5 py-[2px] text-[10px] font-medium text-sky-600 transition hover:border-sky-500/40 hover:bg-sky-500/10 dark:text-sky-400"
            title="自动检测并填入当前浏览器访问的公网域名"
            @click="fillCurrentDomain"
          >
            <Compass class="h-3 w-3" />
            填入当前域名
          </button>
        </div>
        <input :id="`proxy-${inputId}-domain`"
          v-model="domain"
          type="text"
          placeholder="nexus.example.com"
          class="nexus-input font-mono"
        />
      </div>
      <div>
        <label :for="`proxy-${inputId}-localPort`" class="mb-1 block text-nexus-muted">本机服务监听端口</label>
        <input :id="`proxy-${inputId}-localPort`"
          v-model.number="localPort"
          type="number"
          min="1024"
          max="65535"
          class="nexus-input font-mono num-tabular"
        />
      </div>
      <div>
        <label :for="`proxy-${inputId}-subPath`" class="mb-1 block text-nexus-muted">挂载子路径（根域名请留空）</label>
        <input :id="`proxy-${inputId}-subPath`"
          v-model="subPath"
          type="text"
          placeholder="留空或如 /nexus"
          class="nexus-input font-mono"
        />
      </div>
    </div>

    <div
      v-if="validationError"
      class="flex items-center gap-2 rounded-xl border border-amber-500/35 bg-amber-500/10 px-3 py-2 text-amber-700 dark:text-amber-300"
    >
      <AlertTriangle class="h-3.5 w-3.5 shrink-0" />
      <span>{{ validationError }}</span>
    </div>

    <div class="overflow-hidden rounded-xl border border-slate-300/90 bg-slate-900 shadow-card ring-1 ring-slate-900/5 dark:border-slate-800 dark:bg-slate-950">
      <div class="flex items-center justify-between border-b border-slate-700/80 bg-slate-800/95 px-3.5 py-2 text-[11px] text-slate-200 dark:border-slate-800 dark:bg-slate-900/90 dark:text-slate-300">
        <span class="inline-flex items-center gap-1.5 font-mono">
          <ShieldCheck class="h-3.5 w-3.5 text-emerald-400" />
          {{ activeFormat === "caddy" ? "Caddyfile" : "nginx-colab-nexus.conf" }}
        </span>
        <CopyButton
          :text="activeSnippet"
          :disabled="Boolean(validationError)"
          label="复制配置"
          :toast-target="activeFormat === 'caddy' ? 'Caddyfile 反代配置' : 'Nginx 反代配置'"
          variant="dark"
          size="xs"
        />
      </div>
      <pre class="max-h-64 overflow-auto p-3.5 font-mono text-[11px] leading-relaxed text-sky-100 dark:text-sky-200">{{ activeSnippet }}</pre>
    </div>
  </section>
</template>
