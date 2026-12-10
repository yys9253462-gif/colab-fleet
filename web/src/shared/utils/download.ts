// 统一浏览器 Blob 下载与对象链接延迟回收工具（默认延迟 3000ms 释放，兼顾大文件拉起与零内存泄漏）

export function triggerBlobDownload(blob: Blob, filename: string, revokeDelayMs = 3000): void {
  const url = URL.createObjectURL(blob);
  const anchor = document.createElement("a");
  anchor.href = url;
  anchor.download = filename;
  document.body.appendChild(anchor);
  anchor.click();
  document.body.removeChild(anchor);
  window.setTimeout(() => {
    URL.revokeObjectURL(url);
  }, Math.max(500, revokeDelayMs));
}
