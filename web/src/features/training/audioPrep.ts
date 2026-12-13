// 浏览器端录音整理：任意常见格式（mp3/m4a/wav/ogg/webm）解码后重采样为单声道 16 位 PCM WAV。

export function encodeWav(samples: Float32Array, rate: number): Uint8Array<ArrayBuffer> {
  const buf = new ArrayBuffer(44 + samples.length * 2);
  const view = new DataView(buf);
  const writeStr = (off: number, str: string) => [...str].forEach((c, i) => view.setUint8(off + i, c.charCodeAt(0)));
  writeStr(0, "RIFF");
  view.setUint32(4, 36 + samples.length * 2, true);
  writeStr(8, "WAVEfmt ");
  view.setUint32(16, 16, true);
  view.setUint16(20, 1, true);
  view.setUint16(22, 1, true);
  view.setUint32(24, rate, true);
  view.setUint32(28, rate * 2, true);
  view.setUint16(32, 2, true);
  view.setUint16(34, 16, true);
  writeStr(36, "data");
  view.setUint32(40, samples.length * 2, true);
  for (let i = 0; i < samples.length; i++) {
    const v = Math.max(-1, Math.min(1, samples[i]));
    view.setInt16(44 + i * 2, v < 0 ? v * 0x8000 : v * 0x7fff, true);
  }
  return new Uint8Array(buf);
}

export function wavToBase64(wav: Blob): Promise<string> {
  return new Promise((resolve, reject) => {
    const reader = new FileReader();
    reader.onerror = () => reject(reader.error);
    reader.onload = () => resolve(String(reader.result).split(",")[1]);
    reader.readAsDataURL(wav);
  });
}

export function base64ToBlobUrl(b64: string, type = "audio/wav"): string {
  const bytes = Uint8Array.from(atob(b64), (c) => c.charCodeAt(0));
  return URL.createObjectURL(new Blob([bytes], { type }));
}

// 常规 PCM WAV 仅切片选中区间。每段单独解码、混音，避免 300 MB 文件展开为多个整段浮点缓冲。
export async function pcmChunks(blob: Blob, maxSec: number) {
  if (blob.size < 44) return null;
  const header = await blob.slice(0, 44).arrayBuffer();
  const h = new DataView(header);
  const format = h.getUint16(20, true);
  const rate = h.getUint32(24, true);
  const frameSize = h.getUint16(32, true);
  const bytes = h.getUint32(40, true);
  if (h.getUint32(0) !== 0x52494646 || h.getUint32(8) !== 0x57415645 ||
      h.getUint32(12) !== 0x666d7420 || h.getUint32(16, true) !== 16 ||
      h.getUint32(36) !== 0x64617461 || format !== 1 || !bytes || bytes + 44 > blob.size ||
      rate < 8000 || rate > 192000 || !frameSize || frameSize > 8 || bytes % frameSize) return null;
  const perSecond = rate * frameSize;
  const limit = Math.min(bytes, perSecond * maxSec);
  const files: Blob[] = [];
  for (let pos = 0; pos < limit; pos += perSecond * 30) {
    const size = Math.min(limit - pos, perSecond * 30);
    h.setUint32(4, 36 + size, true);
    h.setUint32(40, size, true);
    files.push(new Blob([header, blob.slice(pos + 44, pos + 44 + size)], { type: "audio/wav" }));
  }
  return { files, trimmed: limit < bytes, seconds: limit / perSecond };
}

/** 解码任意音频并转成指定采样率的单声道 WAV；maxSec 之外的部分截掉。 */
export async function blobToMonoWav(blob: Blob, rate: number, maxSec: number): Promise<{ wav: Uint8Array<ArrayBuffer>; seconds: number; trimmed: boolean }> {
  const ctx = new AudioContext({ sampleRate: rate });
  try {
    const chunks = blob.size > 32 * 1024 * 1024 ? await pcmChunks(blob, maxSec) : null;
    if (chunks) {
      const wav = new Uint8Array(44 + Math.ceil(chunks.seconds * rate) * 2);
      let offset = 44;
      for (const part of chunks.files) {
        const decoded = await ctx.decodeAudioData(await part.arrayBuffer());
        const bytes = await mixWav(decoded, rate, decoded.duration);
        if (offset === 44) wav.set(bytes.subarray(0, 44));
        const segment = bytes.subarray(44, 44 + wav.length - offset);
        wav.set(segment, offset);
        offset += segment.length;
      }
      const header = new DataView(wav.buffer);
      header.setUint32(4, offset - 8, true);
      header.setUint32(40, offset - 44, true);
      return { wav: wav.subarray(0, offset), seconds: chunks.seconds, trimmed: chunks.trimmed };
    }
    const decoded = await ctx.decodeAudioData(await blob.arrayBuffer());
    const useSec = Math.min(decoded.duration, maxSec);
    const wav = await mixWav(decoded, rate, useSec);
    return { wav, seconds: useSec, trimmed: decoded.duration > maxSec };
  } finally {
    void ctx.close();
  }
}

async function mixWav(decoded: AudioBuffer, rate: number, seconds: number) {
  const offline = new OfflineAudioContext(1, Math.ceil(seconds * rate), rate);
  const src = offline.createBufferSource();
  src.buffer = decoded;
  src.connect(offline.destination);
  src.start(0);
  const rendered = await offline.startRendering();
  return encodeWav(rendered.getChannelData(0), rate);
}
