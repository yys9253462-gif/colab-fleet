const reserved = new Set(["default","alloy","nova","shimmer","echo","onyx","fable","vivian","serena","uncle_fu","dylan","eric","ryan","aiden","ono_anna","sohee"]);

export function voiceNameError(value: string): string {
  const name = value.trim();
  if (!name) return "";
  if (!/^[\p{Script=Han}A-Za-z0-9_-]{1,40}$/u.test(name)) return "音色名限 40 个中文、英文字母、数字、下划线或短横线";
  return reserved.has(name.toLowerCase()) || /^[a-z]{2}_[a-z0-9]+$/i.test(name) ? "与内置音色重名，请换一个名称" : "";
}

export function progressPercent(step: number, total: number): number {
  return total > 0 ? Math.max(0, Math.min(100, Math.round(step / total * 100))) : 0;
}

export function archiveName(header: string | null, fallback: string): string {
  const encoded = header?.match(/filename\*\s*=\s*UTF-8''([^;\s]+)/i)?.[1];
  const simple = header?.match(/filename\s*=\s*"?([^";]+)"?/i)?.[1];
  try {
    const name = encoded ? decodeURIComponent(encoded) : simple;
    return name && /^[\p{Script=Han}A-Za-z0-9_-]+\.safetensors$/u.test(name) ? name : fallback;
  } catch {
    return fallback;
  }
}

// 打开保存对话框需要用户手势，必须在首次网络等待之前执行。
export async function selectWeightTarget(expected: number, suggestedName: string) {
  if (expected > 0 && expected <= 128 * 1024 * 1024) return null;
  const browser = window as Window & {
    showSaveFilePicker?: (o: { suggestedName: string }) => Promise<{ createWritable(): Promise<WritableStream<Uint8Array>> }>;
  };
  if (!browser.showSaveFilePicker) throw new Error("大文件需要流式保存，请在电脑端使用 Chrome 或 Edge 通过 HTTPS 打开面板。");
  return browser.showSaveFilePicker({ suggestedName });
}

export async function writeWeights(response: Response, expected: number, sink: WritableStream<Uint8Array>) {
  const sizeError = "下载文件大小与归档记录不符，请刷新任务后重试。";
  if (!response.body) {
    await sink.abort();
    throw new Error(sizeError);
  }
  let total = 0;
  // 文件系统写入器在 close 后才替换目标。校验失败会由 pipeTo 中止，保留原文件。
  await response.body.pipeThrough(new TransformStream<Uint8Array, Uint8Array>({
    transform(chunk, controller) {
      total += chunk.byteLength;
      if (expected > 0 && total > expected) throw new Error(sizeError);
      controller.enqueue(chunk);
    },
    flush() {
      if (!total || expected > 0 && expected !== total) throw new Error(sizeError);
    }
  })).pipeTo(sink);
}
