<script setup lang="ts">
// 多国家代理订阅弹窗（支持新建导入与粘贴型订阅原地更新正文，原生支持本地配置文件读取、实时节点预估与内联校验）
import { computed, onBeforeUnmount, reactive, ref, shallowRef, watch } from "vue";
import { useMutation } from "@tanstack/vue-query";
import { AlertCircle, ClipboardPaste, FileText, Link2, ShieldCheck, Upload } from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import { useUiStore } from "@/shared/stores/uiStore";

type CreateSubscriptionInput = components["schemas"]["CreateSubscriptionInput"];
type CreateSubscriptionResult = components["schemas"]["CreateSubscriptionResult"];
type SubscriptionOut = components["schemas"]["SubscriptionOut"];
type UpdateSubscriptionContentBody = components["schemas"]["UpdateSubscriptionContentHTTPInputBody"];

const MAX_CONFIG_FILE_BYTES = 4 * 1024 * 1024;
const PROTOCOL_LINE_RE = /^(?:vless|vmess|trojan|ss|ssr|hysteria2|hy2|tuic|anytls|socks5|socks|http|https):\/\//i;

const props = withDefaults(
  defineProps<{
    open: boolean;
    /** 传入已有粘贴型订阅时进入「原地更新正文」模式（PUT /api/proxies/subscriptions/{id}/content） */
    editingSubscription?: SubscriptionOut | null;
  }>(),
  { editingSubscription: null }
);

const emit = defineEmits<{
  (e: "update:open", val: boolean): void;
  (e: "created"): void;
}>();

const ui = useUiStore();
const formError = ref("");
const loadedFileName = ref("");
const fileInputRef = ref<HTMLInputElement | null>(null);
const activeReader = shallowRef<FileReader | null>(null);
let autoNamed = false;
let editorVersion = 0;

const isUpdateContentMode = computed(() => props.editingSubscription !== null);

const form = reactive({
  mode: "url" as "url" | "raw",
  name: "",
  url: "",
  raw_content: "",
  auto_test: true
});

function stopFileRead(): void {
  const reader = activeReader.value;
  activeReader.value = null;
  if (reader?.readyState === FileReader.LOADING) reader.abort();
}

function clearFileSource(): void {
  stopFileRead();
  loadedFileName.value = "";
  if (autoNamed) form.name = "";
  autoNamed = false;
  formError.value = "";
}

function switchMode(mode: "url" | "raw"): void {
  if (mode !== form.mode) stopFileRead();
  form.mode = mode;
  formError.value = "";
}

watch(
  () => [props.open, props.editingSubscription?.id ?? ""] as const,
  ([isOpen]) => {
    editorVersion++;
    clearFileSource();
    submitMutation.reset();
    if (!isOpen) return;
    form.mode = props.editingSubscription ? "raw" : "url";
    form.name = props.editingSubscription?.name || "";
    form.url = "";
    form.raw_content = "";
    form.auto_test = true;
  }
);
onBeforeUnmount(() => {
  editorVersion++;
  stopFileRead();
});

/** 轻量实时预估已粘贴/读取文本中的格式与疑似节点数（纯前端展示） */
const rawPreviewMeta = computed(() => {
  const text = form.raw_content.trim();
  if (!text) return null;
  const lines = text.split(/\r?\n/).map((l) => l.trim()).filter(Boolean);
  const uriCount = lines.filter((l) => PROTOCOL_LINE_RE.test(l)).length;
  if (uriCount > 0) {
    return {
      formatHint: "分享链接清单",
      estimatedCount: uriCount,
      lineCount: lines.length
    };
  }
  if (/^\s*\{/.test(text) && text.includes("outbounds")) {
    const typeMatches = text.match(/"type"\s*:\s*"(?:vless|vmess|trojan|shadowsocks|hysteria2|tuic|anytls|socks|http)"/gi);
    return {
      formatHint: "sing-box JSON 配置",
      estimatedCount: typeMatches?.length ?? 0,
      lineCount: lines.length
    };
  }
  if (/(?:^|\n)proxies\s*:/i.test(text)) {
    const clashMatches = text.match(/(?:^|\n)\s*-\s*(?:\{?\s*name\s*:|\{?\s*"name"\s*:)/g);
    return {
      formatHint: "Clash YAML 配置",
      estimatedCount: clashMatches?.length ?? 0,
      lineCount: lines.length
    };
  }
  if (/^[A-Za-z0-9+/=_-]{40,}$/.test(text.replace(/\s+/g, ""))) {
    return {
      formatHint: "疑似 Base64 编码订阅串",
      estimatedCount: null as number | null,
      lineCount: lines.length
    };
  }
  return {
    formatHint: "自定义文本内容",
    estimatedCount: null as number | null,
    lineCount: lines.length
  };
});

function handleConfigFileSelect(ev: Event): void {
  const input = ev.target as HTMLInputElement;
  const file = input.files?.[0];
  input.value = "";
  if (!file) return;
  clearFileSource();
  form.raw_content = "";
  if (file.size > MAX_CONFIG_FILE_BYTES) {
    formError.value = "所选配置文件超过 4 MiB 上限，请精简后再导入";
    return;
  }
  const reader = new FileReader();
  activeReader.value = reader;
  reader.onload = () => {
    if (activeReader.value !== reader) return;
    activeReader.value = null;
    const content = typeof reader.result === "string" ? reader.result : "";
    if (!content.trim()) {
      formError.value = "所选配置文件内容为空";
      return;
    }
    form.raw_content = content;
    loadedFileName.value = file.name;
    if (!isUpdateContentMode.value && !form.name.trim()) {
      form.name = file.name.replace(/\.(?:ya?ml|json|txt)$/i, "").slice(0, 48);
      autoNamed = true;
    }
    formError.value = "";
    ui.notify("success", "已加载本地代理配置文件", file.name);
  };
  function readFailed(): void {
    if (activeReader.value !== reader) return;
    activeReader.value = null;
    formError.value = "读取本地配置文件失败，请检查文件可读性后重试";
  }
  reader.onerror = readFailed;
  reader.onabort = readFailed;
  try {
    reader.readAsText(file, "utf-8");
  } catch {
    readFailed();
  }
}

function submit(): void {
  if (activeReader.value || submitMutation.isPending.value) return;
  formError.value = "";
  submitMutation.mutate({ version: editorVersion, id: props.editingSubscription?.id, draft: { ...form } });
}

const submitMutation = useMutation({
  mutationFn: async ({ id, draft }: { version: number; id?: string; draft: typeof form }) => {
    if (id) {
      const trimmedRaw = draft.raw_content.trim();
      if (!trimmedRaw) {
        throw new Error("请粘贴或导入新版节点链接、Clash YAML、sing-box JSON 或 Base64 订阅正文");
      }
      if (new Blob([trimmedRaw]).size > MAX_CONFIG_FILE_BYTES) {
        throw new Error("节点正文超过 4 MiB 上限，请精简后重试");
      }
      const body: UpdateSubscriptionContentBody = { content: trimmedRaw };
      const updated = await apiFetch<SubscriptionOut>(
        `/api/proxies/subscriptions/${encodeURIComponent(id)}/content`,
        {
          method: "PUT",
          body
        }
      );
      return { kind: "updated" as const, sub: updated };
    }

    if (draft.mode === "url") {
      const trimmedUrl = draft.url.trim();
      if (!trimmedUrl) {
        throw new Error("请填写以 http:// 或 https:// 开头的公网订阅链接");
      }
      if (!/^https?:\/\/\S+/i.test(trimmedUrl)) {
        throw new Error("订阅链接必须以 http:// 或 https:// 开头，且不可包含空格");
      }
    } else {
      const trimmedRaw = draft.raw_content.trim();
      if (!trimmedRaw) {
        throw new Error("请粘贴 sing-box JSON、Clash YAML、Base64 文本或节点分享链接");
      }
      if (new Blob([trimmedRaw]).size > MAX_CONFIG_FILE_BYTES) {
        throw new Error("粘贴的节点正文超过 4 MiB 上限，请分批导入");
      }
    }

    const payload: CreateSubscriptionInput = {
      name: draft.name.trim() || undefined,
      url: draft.mode === "url" ? draft.url.trim() : undefined,
      raw_content: draft.mode === "raw" ? draft.raw_content.trim() : undefined,
      auto_test: draft.auto_test
    };
    const created = await apiFetch<CreateSubscriptionResult>("/api/proxies/subscriptions", {
      method: "POST",
      body: payload
    });
    return { kind: "created" as const, res: created };
  },
  onSuccess: (outcome, { version }) => {
    emit("created");
    if (version !== editorVersion) return;
    if (outcome.kind === "updated") {
      ui.notify(
        "success",
        `订阅「${outcome.sub.name}」正文已原地更新`,
        `当前共 ${outcome.sub.node_count} 个节点（${outcome.sub.region_count} 个地区），已自动保留既有节点标识与手工停用态`
      );
    } else {
      const res = outcome.res;
      const detail = `识别格式：${res.detected_format_label} · 导入 ${res.imported_nodes} 个节点${
        res.skipped_total > 0 ? `（跳过 ${res.skipped_total} 条无效或受限项）` : ""
      }`;
      ui.notify("success", res.message || "代理订阅导入成功", detail);
    }
    emit("update:open", false);
  },
  onError: (err, { version, id }) => {
    if (version !== editorVersion) return;
    const title = id ? "更新订阅正文失败" : "导入代理订阅失败";
    const msg = err instanceof Error ? err.message : title;
    formError.value = msg;
    ui.notify("error", title, msg);
  }
});
</script>

<template>
  <ModalDialog
    :open="open"
    :title="isUpdateContentMode ? `更新订阅正文 · ${editingSubscription?.name || ''}` : '导入多国家代理订阅'"
    :subtitle="
      isUpdateContentMode
        ? '原地覆盖解析节点清单，自动保留既有节点标识、手工停用状态与历史延迟'
        : '原生支持 sing-box JSON、Clash YAML、Base64 及 VLESS / VMess / Trojan / SS / Hysteria2 / TUIC 链接'
    "
    size="lg"
    :busy="submitMutation.isPending.value"
    @update:open="emit('update:open', $event)"
  >
    <div
      v-if="formError"
      role="alert"
      class="mb-3.5 flex items-start gap-2 rounded-xl border border-rose-500/40 bg-rose-500/10 px-3.5 py-2.5 text-xs text-rose-700 dark:text-rose-300"
    >
      <AlertCircle class="mt-0.5 h-4 w-4 shrink-0" />
      <span>{{ formError }}</span>
    </div>

    <form id="proxy-sub-form" class="space-y-4 text-xs" novalidate @submit.prevent="submit">
      <div
        v-if="!isUpdateContentMode"
        class="grid grid-cols-2 gap-1.5 rounded-xl border border-nexus-border bg-nexus-elevated p-1"
      >
        <button
          type="button"
          class="flex min-h-[36px] items-center justify-center gap-1.5 rounded-lg py-2 font-medium transition sm:min-h-0"
          :class="form.mode === 'url' ? 'bg-nexus-surface text-nexus-text shadow-sm' : 'text-nexus-muted'"
          @click="switchMode('url')"
        >
          <Link2 class="h-3.5 w-3.5" />
          订阅链接导入
        </button>
        <button
          type="button"
          class="flex min-h-[36px] items-center justify-center gap-1.5 rounded-lg py-2 font-medium transition sm:min-h-0"
          :class="form.mode === 'raw' ? 'bg-nexus-surface text-nexus-text shadow-sm' : 'text-nexus-muted'"
          @click="switchMode('raw')"
        >
          <ClipboardPaste class="h-3.5 w-3.5" />
          粘贴 / 本地文件
        </button>
      </div>

      <div v-if="!isUpdateContentMode">
        <label class="mb-1 block font-medium text-nexus-muted">订阅备注名（可选）</label>
        <input
          v-model="form.name"
          type="text"
          placeholder="例如：多国主力线路"
          class="nexus-input"
          @input="autoNamed = false"
        />
      </div>

      <div v-if="!isUpdateContentMode && form.mode === 'url'">
        <label class="mb-1 block font-medium text-nexus-muted">订阅地址（HTTP / HTTPS）</label>
        <input
          v-model="form.url"
          type="url"
          placeholder="https://example.com/api/v1/client/subscribe?token=...&format=singbox"
          class="nexus-input font-mono"
          @input="formError = ''"
        />
      </div>

      <div v-else class="space-y-2">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <label class="font-medium text-nexus-muted">
            {{ isUpdateContentMode ? "新版节点链接或配置文件正文" : "节点链接或配置文件正文" }}
          </label>
          <div class="flex items-center gap-1.5">
            <input
              ref="fileInputRef"
              type="file"
              accept=".yaml,.yml,.json,.txt,.conf"
              class="hidden"
              @change="handleConfigFileSelect"
            />
            <span v-if="loadedFileName" class="inline-flex items-center gap-1 font-mono text-[10px] text-emerald-600 dark:text-emerald-400">
              <FileText class="h-3 w-3" />
              {{ loadedFileName }}
            </span>
            <span v-else-if="activeReader" role="status" class="text-[11px] text-nexus-muted">正在读取文件…</span>
            <button
              type="button"
              class="inline-flex min-h-[30px] items-center gap-1 rounded-lg border border-nexus-border bg-nexus-elevated px-2.5 py-1 text-[11px] font-medium text-nexus-text transition hover:border-blue-500/40"
              @click="fileInputRef?.click()"
            >
              <Upload class="h-3 w-3 text-blue-500" />
              读取本地文件 (.yaml/.json/.txt)
            </button>
          </div>
        </div>
        <textarea
          v-model="form.raw_content"
          rows="7"
          placeholder="每行粘贴一条分享链接，或直接粘贴 / 导入 sing-box JSON、Clash YAML、Base64 订阅正文"
          class="nexus-input p-3 font-mono leading-relaxed"
          @input="clearFileSource"
        />
        <div
          v-if="rawPreviewMeta"
          class="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-sky-500/25 bg-sky-500/8 px-3 py-1.5 text-[11px] text-sky-700 dark:text-sky-300"
        >
          <span>
            实时识别：<strong>{{ rawPreviewMeta.formatHint }}</strong>
          </span>
          <span class="font-mono num-tabular">
            {{ rawPreviewMeta.lineCount }} 行{{
              rawPreviewMeta.estimatedCount !== null && rawPreviewMeta.estimatedCount > 0
                ? ` · 预估约 ${rawPreviewMeta.estimatedCount} 个节点`
                : ""
            }}
          </span>
        </div>
      </div>

      <label
        v-if="!isUpdateContentMode"
        class="flex cursor-pointer items-center gap-2 rounded-xl border border-nexus-border bg-nexus-elevated px-3.5 py-2.5"
      >
        <input v-model="form.auto_test" type="checkbox" class="h-4 w-4 accent-sky-600" />
        <span>导入完成后自动并发检测谷歌连通性与真实延迟</span>
      </label>

      <div class="flex items-center gap-2 text-[11px] text-nexus-muted">
        <ShieldCheck class="h-3.5 w-3.5 shrink-0 text-emerald-500" />
        <span>
          {{
            isUpdateContentMode
              ? "采用事务内原位增量更新：既有节点编号、手工停用态与测活延迟无损保留，仅清理已下线幽灵节点"
              : "内置防内网穿透校验（自动拦截私网与云元数据地址），凭据加密落盘且代码级原生直拨"
          }}
        </span>
      </div>
    </form>

    <template #footer>
      <button
        type="button"
        class="nexus-btn-secondary min-h-[38px] px-4 py-2 sm:min-h-0"
        @click="emit('update:open', false)"
      >
        取消
      </button>
      <button
        type="submit"
        form="proxy-sub-form"
        :disabled="submitMutation.isPending.value || !!activeReader || (form.mode === 'raw' && !rawPreviewMeta)"
        class="nexus-btn-primary min-h-[38px] rounded-xl px-4 py-2 text-xs font-semibold text-white disabled:opacity-50 sm:min-h-0"
      >
        {{
          submitMutation.isPending.value
            ? isUpdateContentMode ? "原位更新中..." : "解析导入中..."
            : isUpdateContentMode ? "保存并原位更新" : "确认导入订阅"
        }}
      </button>
    </template>
  </ModalDialog>
</template>
