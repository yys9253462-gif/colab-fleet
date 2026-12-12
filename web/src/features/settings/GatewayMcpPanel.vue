<script setup lang="ts">
import { computed, ref, watch } from "vue";
import { useRouter } from "vue-router";
import { useQuery } from "@tanstack/vue-query";
import { ArrowRight, Bot, KeyRound, Lock, RefreshCw, ShieldAlert, ShieldCheck, Sparkles, Terminal } from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import { useUiStore } from "@/shared/stores/uiStore";
import type { components } from "@/shared/api/schema.generated";
import CopyButton from "@/shared/components/CopyButton.vue";
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import GatewayRoutingPanel from "./GatewayRoutingPanel.vue";

type McpSnippetRes = components["schemas"]["SnippetOutBody"];

type McpClientId = "cursor" | "claude" | "windsurf" | "cherry" | "generic";

const SESSION_KEY_STORAGE = "nexus_v2_playground_session_api_key";
const KEY_PLACEHOLDER = "<替换为您的 sk-nexus-... 网关密钥>";

const MCP_CLIENT_TABS: Array<{
  id: McpClientId;
  label: string;
  filePath: string;
  hint: string;
}> = [
  {
    id: "cursor",
    label: "Cursor 编辑器",
    filePath: "~/.cursor/mcp.json",
    hint: "原生支持可流式 HTTP 接入，保存后在设置 → MCP 刷新即可出现工具清单"
  },
  {
    id: "claude",
    label: "Claude 桌面端",
    filePath: "claude_desktop_config.json",
    hint: "通过轻量官方桥接器 mcp-remote 连接远程流式端点（需本机已装 Node.js）"
  },
  {
    id: "windsurf",
    label: "Windsurf 编辑器",
    filePath: "~/.codeium/windsurf/mcp_config.json",
    hint: "使用 serverUrl 字段直连远程流式智能体端点并透传鉴权请求头"
  },
  {
    id: "cherry",
    label: "Cherry Studio",
    filePath: "设置 → MCP 服务器 → 快速添加",
    hint: "既可对照下方四项字段在图形界面粘贴，也可直接导入下方 JSON 片段"
  },
  {
    id: "generic",
    label: "通用流式协议",
    filePath: "mcp.json（Streamable HTTP）",
    hint: "适用于所有支持 2025-03-26 流式 HTTP 规范的编程智能体与自研编排框架"
  }
];

// 与后端冻结契约 100% 对齐的 6 只读（mcp_read）与 5 操作/执行（mcp）工具中文释义表
const MCP_READONLY_TOOL_META: Record<string, string> = {
  pool_overview: "账号余额与显卡池概况",
  list_accounts: "算力账号与余额清单",
  list_nodes: "在线显卡节点与显存",
  list_models: "统一网关可用模型列表",
  list_recipes: "内置与自定义模型配方",
  get_billing_summary: "算力消耗与续航账单"
};

const MCP_WRITE_TOOL_META: Record<string, string> = {
  exec_code: "远端显卡执行代码（高危）",
  claim_or_race_gpu: "发起并发抢卡调度",
  release_node: "停机并释放显卡节点",
  deploy_recipe: "一键部署开源模型",
  list_remote_files: "浏览远端节点工作区文件"
};

const router = useRouter();
const ui = useUiStore();

const activeClient = ref<McpClientId>("cursor");
const endpointSource = ref<"browser" | "server">("browser");
const customApiKey = ref("");

const mcpSnippetQuery = useQuery({
  queryKey: ["settings-mcp-snippet"],
  queryFn: ({ signal }) => apiFetch<McpSnippetRes>("/api/mcp/snippet", { signal }),
  retry: false
});

const browserOriginEndpoint = computed(() => {
  if (typeof window === "undefined" || !window.location?.origin) return "";
  return `${window.location.origin.replace(/\/+$/, "")}/mcp`;
});

const serverReportedEndpoint = computed(() => {
  const raw = mcpSnippetQuery.data.value?.endpoint?.trim();
  if (!raw) return "";
  try {
    const endpoint = new URL(raw);
    return ["http:", "https:"].includes(endpoint.protocol) && endpoint.hostname && !endpoint.username && !endpoint.password
      ? endpoint.href : "";
  } catch {
    return "";
  }
});

const hasDistinctServerEndpoint = computed(
  () =>
    Boolean(browserOriginEndpoint.value) &&
    Boolean(serverReportedEndpoint.value) &&
    browserOriginEndpoint.value !== serverReportedEndpoint.value
);

watch(hasDistinctServerEndpoint, distinct => {
  if (!distinct) endpointSource.value = "browser";
});

const effectiveEndpoint = computed(() =>
  endpointSource.value === "server" && serverReportedEndpoint.value
    ? serverReportedEndpoint.value : browserOriginEndpoint.value || serverReportedEndpoint.value
);

const sessionStoredKey = computed(() => {
  try {
    return sessionStorage.getItem(SESSION_KEY_STORAGE)?.trim() || "";
  } catch {
    return "";
  }
});

function fillFromSessionKey(): void {
  const key = sessionStoredKey.value;
  if (!key) {
    ui.notify("info", "当前标签页暂未缓存试验场密钥", "可先前往统一网关签发或手动粘贴");
    return;
  }
  customApiKey.value = key;
  ui.notify("success", "已带入当前会话缓存的网关密钥", "已直接代入下方客户端配置，复制即可使用");
}

const activeClientMeta = computed(
  () => MCP_CLIENT_TABS.find((t) => t.id === activeClient.value) ?? MCP_CLIENT_TABS[0]
);

function buildClientConfigObject(authValue: string): Record<string, unknown> {
  const url = effectiveEndpoint.value;
  const authHeader = `Bearer ${authValue}`;
  if (activeClient.value === "claude") {
    return {
      mcpServers: {
        "colab-nexus": {
          command: "npx",
          args: ["-y", "mcp-remote", url, "--header", `Authorization:${authHeader}`]
        }
      }
    };
  }
  if (activeClient.value === "windsurf") {
    return {
      mcpServers: {
        "colab-nexus": {
          serverUrl: url,
          headers: {
            Authorization: authHeader
          }
        }
      }
    };
  }
  if (activeClient.value === "cherry") {
    return {
      mcpServers: {
        "colab-nexus": {
          name: "星穹算力台",
          type: "streamableHttp",
          baseUrl: url,
          headers: {
            Authorization: authHeader
          }
        }
      }
    };
  }
  if (activeClient.value === "cursor") {
    return {
      mcpServers: {
        "colab-nexus": {
          url,
          headers: {
            Authorization: authHeader
          }
        }
      }
    };
  }
  return {
    mcpServers: {
      "colab-nexus": {
        type: "http",
        url,
        headers: {
          Authorization: authHeader
        }
      }
    }
  };
}

const effectiveKey = computed(() => customApiKey.value.trim() || KEY_PLACEHOLDER);

const mcpConfigJson = computed(() =>
  JSON.stringify(buildClientConfigObject(effectiveKey.value), null, 2)
);

const mcpTools = computed(() => mcpSnippetQuery.data.value?.tools ?? []);

const readOnlyTools = computed(() => {
  const list = mcpTools.value.filter((t) => Object.prototype.hasOwnProperty.call(MCP_READONLY_TOOL_META, t.name));
  if (list.length > 0) {
    return list.map((t) => ({
      name: t.name,
      zh: MCP_READONLY_TOOL_META[t.name] || t.description || "只读查询",
      description: t.description
    }));
  }
  return Object.entries(MCP_READONLY_TOOL_META).map(([name, zh]) => ({
    name,
    zh,
    description: zh
  }));
});

const writeControlTools = computed(() => {
  const list = mcpTools.value.filter((t) => !Object.prototype.hasOwnProperty.call(MCP_READONLY_TOOL_META, t.name));
  if (list.length > 0) {
    return list.map((t) => ({
      name: t.name,
      zh: MCP_WRITE_TOOL_META[t.name] || t.description || "控制与远端操作",
      description: t.description
    }));
  }
  return Object.entries(MCP_WRITE_TOOL_META).map(([name, zh]) => ({
    name,
    zh,
    description: zh
  }));
});
</script>

<template>
  <div class="space-y-5">
    <GatewayRoutingPanel />

    <section class="nexus-card space-y-4 rounded-2xl p-5">
      <div class="panel-heading flex flex-wrap items-center justify-between gap-2">
        <div class="flex flex-wrap items-center gap-2">
          <Bot class="h-4 w-4 text-indigo-500" />
          <h3 class="text-sm font-semibold text-nexus-text">
            原生智能体协议（MCP）多客户端一键接入
          </h3>
          <StatusBadge
            v-if="mcpSnippetQuery.data.value?.protocol_version"
            tone="accent"
            :label="`协议 ${mcpSnippetQuery.data.value.protocol_version}`"
            size="xs"
          />
        </div>
        <div class="flex flex-wrap items-center gap-1.5">
          <button
            type="button"
            class="nexus-btn-secondary py-1.5"
            @click="mcpSnippetQuery.refetch()"
          >
            <RefreshCw class="h-3.5 w-3.5" :class="mcpSnippetQuery.isFetching.value ? 'animate-spin text-blue-500' : ''" />
            刷新声明
          </button>
          <button
            type="button"
            class="inline-flex items-center gap-1 rounded-xl border border-indigo-500/35 bg-indigo-500/10 px-3 py-1.5 text-xs font-medium text-indigo-700 transition hover:bg-indigo-500/18 dark:text-indigo-300"
            @click="router.push({ path: '/playground', query: { openKeys: '1' } })"
          >
            <KeyRound class="h-3.5 w-3.5" />
            签发管理密钥
            <ArrowRight class="h-3.5 w-3.5" />
          </button>
        </div>
      </div>

      <QueryErrorBanner
        v-if="mcpSnippetQuery.isError.value"
        :title="mcpSnippetQuery.data.value ? 'MCP 接入信息刷新失败，显示上次读取的声明' : 'MCP 接入信息读取失败'"
        :message="mcpSnippetQuery.error.value instanceof Error ? mcpSnippetQuery.error.value.message : undefined"
        :retrying="mcpSnippetQuery.isFetching.value"
        @retry="mcpSnippetQuery.refetch()"
      />

      <!-- 接入端点 + 来源切换 + 密钥即时代入工具条 -->
      <div class="grid gap-3 lg:grid-cols-2">
        <div class="space-y-2 rounded-xl border border-nexus-border bg-nexus-elevated/55 p-3 text-xs">
          <div class="flex flex-wrap items-center justify-between gap-2">
            <span class="font-medium text-nexus-muted">接入端点地址</span>
            <div
              v-if="hasDistinctServerEndpoint"
              class="inline-flex rounded-lg border border-nexus-border bg-nexus-surface p-0.5 text-[11px]"
            >
              <button
                type="button"
                class="rounded-md px-2 py-0.5 font-medium transition"
                :class="endpointSource === 'browser' ? 'bg-blue-600 text-white shadow-sm' : 'text-nexus-muted hover:text-nexus-text'"
                @click="endpointSource = 'browser'"
              >
                当前访问域名
              </button>
              <button
                type="button"
                class="rounded-md px-2 py-0.5 font-medium transition"
                :class="endpointSource === 'server' ? 'bg-blue-600 text-white shadow-sm' : 'text-nexus-muted hover:text-nexus-text'"
                @click="endpointSource = 'server'"
              >
                本机直连
              </button>
            </div>
          </div>
          <div class="flex items-center justify-between gap-2">
            <span class="min-w-0 break-all font-mono font-semibold text-sky-700 dark:text-sky-400">
              {{ effectiveEndpoint }}
            </span>
            <CopyButton
              :text="effectiveEndpoint"
              label="复制地址"
              toast-target="智能体接入地址"
              size="xs"
            />
          </div>
        </div>

        <div class="space-y-2 rounded-xl border border-nexus-border bg-nexus-elevated/55 p-3 text-xs">
          <div class="flex flex-wrap items-center justify-between gap-2">
            <span class="inline-flex items-center gap-1 font-medium text-nexus-muted">
              <Lock class="h-3 w-3 text-indigo-500" />
              临时填入网关密钥（仅本页即时拼装，绝不上传）
            </span>
            <button
              v-if="sessionStoredKey"
              type="button"
              class="inline-flex items-center gap-1 rounded-lg border border-indigo-500/35 bg-indigo-500/10 px-2 py-0.5 text-[11px] font-medium text-indigo-700 transition hover:bg-indigo-500/20 dark:text-indigo-300"
              @click="fillFromSessionKey"
            >
              <Sparkles class="h-3 w-3" />
              填入当前会话密钥
            </button>
          </div>
          <div class="flex items-center gap-1.5">
            <input
              v-model="customApiKey"
              type="text"
              autocomplete="off"
              spellcheck="false"
              placeholder="粘贴 sk-nexus-... 密钥自动替换下方占位符（留空保留占位）"
              class="nexus-input bg-nexus-surface font-mono"
            />
          </div>
        </div>
      </div>

      <!-- 11 项内置工具双色读写分层展示（严格对齐 mcp_read 6 只读 vs mcp 5 读写） -->
      <div class="grid gap-3 lg:grid-cols-2">
        <div class="space-y-2 rounded-xl border border-emerald-500/25 bg-emerald-500/5 p-3.5 text-xs">
          <div class="flex flex-wrap items-center justify-between gap-2">
            <span class="inline-flex items-center gap-1.5 font-semibold text-emerald-700 dark:text-emerald-300">
              <ShieldCheck class="h-3.5 w-3.5 shrink-0" />
              安全只读工具（{{ readOnlyTools.length }} 项）
            </span>
            <StatusBadge tone="success" label="适配 mcp_read 只读作用域" size="xs" />
          </div>
          <p class="text-[11px] text-nexus-muted">
            仅查询状态、余额、节点与配方目录，零远端触达与零扣费操作，推荐日常对话助手默认仅授此权限。
          </p>
          <div class="grid grid-cols-1 gap-1.5 sm:grid-cols-2">
            <div
              v-for="tool in readOnlyTools"
              :key="tool.name"
              :title="tool.description"
              class="flex flex-col rounded-lg border border-emerald-500/20 bg-nexus-surface px-2.5 py-1.5"
            >
              <span class="truncate font-mono text-[11px] font-semibold text-nexus-text">{{ tool.name }}</span>
              <span class="truncate text-[10px] text-nexus-muted">{{ tool.zh }}</span>
            </div>
          </div>
        </div>

        <div class="space-y-2 rounded-xl border border-amber-500/30 bg-amber-500/5 p-3.5 text-xs">
          <div class="flex flex-wrap items-center justify-between gap-2">
            <span class="inline-flex items-center gap-1.5 font-semibold text-amber-800 dark:text-amber-300">
              <ShieldAlert class="h-3.5 w-3.5 shrink-0" />
              写操作与远端执行工具（{{ writeControlTools.length }} 项）
            </span>
            <StatusBadge tone="warning" label="需 mcp 全权作用域" size="xs" />
          </div>
          <p class="text-[11px] text-nexus-muted">
            可执行远端脚本、抢卡、停卡释放、部署模型或读远端文件，请仅授予受信任的自主运维智能体。
          </p>
          <div class="grid grid-cols-1 gap-1.5 sm:grid-cols-2">
            <div
              v-for="tool in writeControlTools"
              :key="tool.name"
              :title="tool.description"
              class="flex flex-col rounded-lg border border-amber-500/25 bg-nexus-surface px-2.5 py-1.5"
            >
              <span class="truncate font-mono text-[11px] font-semibold text-nexus-text">{{ tool.name }}</span>
              <span class="truncate text-[10px] text-nexus-muted">{{ tool.zh }}</span>
            </div>
          </div>
        </div>
      </div>

      <!-- 五端可视化客户端配置切换器 + 双主题柔和代码窗 -->
      <div class="space-y-2.5">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <div class="inline-flex max-w-full overflow-x-auto rounded-xl border border-nexus-border bg-nexus-elevated p-0.5 text-xs">
            <button
              v-for="tab in MCP_CLIENT_TABS"
              :key="tab.id"
              type="button"
              class="shrink-0 whitespace-nowrap rounded-lg px-2.5 py-1 text-[11px] font-medium transition"
              :class="
                activeClient === tab.id
                  ? 'bg-nexus-surface text-blue-600 shadow-sm dark:text-sky-400'
                  : 'text-nexus-muted hover:text-nexus-text'
              "
              @click="activeClient = tab.id"
            >
              {{ tab.label }}
            </button>
          </div>
          <CopyButton
            :text="mcpConfigJson"
            label="复制客户端配置"
            toast-target="智能体客户端配置"
            variant="solid"
            size="xs"
          />
        </div>

        <!-- Cherry Studio 图形填表快捷对照卡片 -->
        <div
          v-if="activeClient === 'cherry'"
          class="grid grid-cols-1 gap-2 rounded-xl border border-sky-500/25 bg-sky-500/6 p-3 text-[11px] sm:grid-cols-2 lg:grid-cols-4"
        >
          <div class="space-y-0.5">
            <div class="text-nexus-muted">服务器名称</div>
            <div class="font-mono font-semibold text-nexus-text">星穹算力台</div>
          </div>
          <div class="space-y-0.5">
            <div class="text-nexus-muted">传输类型</div>
            <div class="font-semibold text-nexus-text">可流式传输的 HTTP（streamableHttp）</div>
          </div>
          <div class="space-y-0.5">
            <div class="text-nexus-muted">端点地址（URL）</div>
            <div class="truncate font-mono font-semibold text-sky-700 dark:text-sky-400" :title="effectiveEndpoint">
              {{ effectiveEndpoint }}
            </div>
          </div>
          <div class="space-y-0.5">
            <div class="text-nexus-muted">请求头（Headers）</div>
            <div class="truncate font-mono text-nexus-text" :title="`Authorization: Bearer ${effectiveKey}`">
              Authorization: Bearer {{ effectiveKey }}
            </div>
          </div>
        </div>

        <p class="text-[11px] text-nexus-muted">
          {{ activeClientMeta.hint }}
        </p>

        <div class="overflow-hidden rounded-xl border border-slate-300/90 bg-slate-900 shadow-card ring-1 ring-slate-900/5 dark:border-slate-800 dark:bg-slate-950 dark:ring-white/5">
          <div class="flex flex-wrap items-center justify-between gap-2 border-b border-slate-700/80 bg-slate-800/90 px-3.5 py-2 text-[11px] text-slate-200 dark:border-slate-800 dark:bg-slate-900/90">
            <span class="inline-flex items-center gap-1.5 font-mono">
              <Terminal class="h-3.5 w-3.5 text-sky-400" />
              {{ activeClientMeta.filePath }}
            </span>
            <span v-if="customApiKey.trim()" class="text-[10px] text-emerald-300">
              已代入密钥（复制即用）
            </span>
            <span v-else class="text-[10px] text-slate-400">
              占位符模式 · 可在上方填入密钥即时拼装
            </span>
          </div>
          <pre class="max-h-72 overflow-auto p-4 font-mono text-[11px] leading-relaxed text-sky-200">{{ mcpConfigJson }}</pre>
        </div>
      </div>
    </section>
  </div>
</template>
