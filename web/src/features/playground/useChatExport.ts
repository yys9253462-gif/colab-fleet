import { onBeforeUnmount, ref, type Ref } from "vue";
import { useUiStore } from "@/shared/stores/uiStore";
import { copyToClipboard } from "@/shared/utils/format";
import type { ChatMessage } from "./chatReply";
import { buildReadableDownloadName } from "./downloadName";

export function formatToolArgs(raw: string): string {
  const trimmed = raw.trim();
  if (!trimmed) return "{}";
  try {
    return JSON.stringify(JSON.parse(trimmed), null, 2);
  } catch {
    return trimmed;
  }
}

export function useChatExport(model: () => string, systemPrompt: Ref<string>, messages: Ref<ChatMessage[]>) {
  const ui = useUiStore();
  const copiedAll = ref(false);
  let copyAllTimer: number | null = null;

  function buildConversationMarkdown(): string {
    const lines: string[] = [
      `# 星穹统一网关对话记录`,
      ``,
      `- 当前模型：\`${model() || "未指定"}\``,
      `- 导出时间：${new Date().toLocaleString("zh-CN")}`,
      systemPrompt.value.trim() ? `- 系统指令：${systemPrompt.value.trim()}` : "",
      ``,
      `---`,
      ``
    ].filter(Boolean);

    for (const m of messages.value) {
      if (m.role === "user") {
        lines.push("## 用户");
      } else {
        const metaParts = [
          m.modelName ? `模型：${m.modelName}` : "",
          m.latencyMs ? `耗时 ${(m.latencyMs / 1000).toFixed(2)} 秒` : ""
        ].filter(Boolean);
        lines.push(`## 助手${metaParts.length > 0 ? `（${metaParts.join(" · ")}）` : ""}`);
      }
      lines.push("");
      if (m.reasoning) {
        lines.push("<details><summary>深度思考过程</summary>", "", m.reasoning, "", "</details>", "");
      }
      if (m.toolCalls?.length) {
        lines.push("### 工具调用", "");
        for (const tc of m.toolCalls) {
          lines.push(`- **${tc.name || "未命名工具"}** (\`${tc.id}\`)`, "```json", formatToolArgs(tc.argumentsText), "```", "");
        }
      }
      if (m.content) {
        lines.push(m.content, "");
      }
    }
    return lines.join("\n");
  }

  async function copyAllMarkdown(): Promise<void> {
    if (messages.value.length === 0) {
      ui.notify("info", "当前对话为空，暂无可复制内容");
      return;
    }
    const ok = await copyToClipboard(buildConversationMarkdown());
    if (ok) {
      copiedAll.value = true;
      if (copyAllTimer !== null) window.clearTimeout(copyAllTimer);
      copyAllTimer = window.setTimeout(() => {
        copiedAll.value = false;
        copyAllTimer = null;
      }, 1600);
      ui.notify("success", "已复制整段对话 Markdown 到剪贴板");
    } else {
      ui.notify("error", "浏览器剪贴板受限，请改用「导出记录」下载文件");
    }
  }

  function exportMarkdown(): void {
    if (messages.value.length === 0) {
      ui.notify("info", "当前对话为空，暂无可导出内容");
      return;
    }
    const firstPrompt = messages.value.find((m) => m.role === "user")?.content || "";
    const blob = new Blob([buildConversationMarkdown()], { type: "text/markdown;charset=utf-8" });
    const url = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = url;
    a.download = buildReadableDownloadName("星穹对话", model(), firstPrompt, "md");
    document.body.appendChild(a);
    a.click();
    a.remove();
    window.setTimeout(() => URL.revokeObjectURL(url), 1000);
    ui.notify("success", "已导出当前对话为 Markdown 文件");
  }

  onBeforeUnmount(() => {
    if (copyAllTimer !== null) {
      window.clearTimeout(copyAllTimer);
      copyAllTimer = null;
    }
  });

  return { copiedAll, copyAllMarkdown, exportMarkdown };
}
