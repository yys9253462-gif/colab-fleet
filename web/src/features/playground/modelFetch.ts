// 模型输出允许外链与栅格图，不接受可执行文档或任意地址协议（与 errorGuidance.ts 的 SAFE_IMAGE_MIMES 严格一致）。
export function isRasterData(raw: string) {
  return /^data:image\/(?:png|jpeg|gif|webp|avif);base64,/i.test(raw.trim());
}

// 从等待响应头开始计时，每个数据块到达后重新计时。活跃的长生成没有总时长限制。
export async function modelFetch(url: string, options: RequestInit, idleMs = 5 * 60_000, request: typeof fetch = fetch) {
  const controller = new AbortController();
  const abort = () => controller.abort(options.signal?.reason);
  if (options.signal?.aborted) abort();
  else options.signal?.addEventListener("abort", abort, { once: true });
  let timer: ReturnType<typeof setTimeout>;
  function refresh() {
    clearTimeout(timer);
    timer = setTimeout(() => controller.abort(new DOMException("模型响应等待超时，请稍后重试。", "TimeoutError")), idleMs);
  }
  function release() {
    clearTimeout(timer);
    options.signal?.removeEventListener("abort", abort);
  }
  refresh();
  try {
    const response = await request(url, { ...options, signal: controller.signal });
    if (!response.body) {
      release();
      return response;
    }
    const reader = response.body.getReader();
    const stream = new ReadableStream<Uint8Array>({
      async pull(output) {
        try {
          const next = await reader.read();
          if (next.done) {
            release();
            output.close();
          } else {
            refresh();
            output.enqueue(next.value);
          }
        } catch (err) {
          release();
          output.error(controller.signal.reason ?? err);
        }
      },
      cancel(reason) {
        release();
        return reader.cancel(reason);
      }
    });
    return new Response(stream, { headers: response.headers, status: response.status, statusText: response.statusText });
  } catch (err) {
    release();
    throw controller.signal.reason ?? err;
  }
}
