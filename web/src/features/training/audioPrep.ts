// 浏览器端录音整理：任意常见格式（mp3/m4a/wav/ogg/webm）解码后重采样为单声道 16 位 PCM WAV。

const MAX_WAV_HEADER_SCAN_BYTES = 64 * 1024;
/** 非 PCM 压缩音频（MP3/M4A/OGG/WebM/FLAC）无法按字节流式切片，超限必须拒收防浏览器全量解码 OOM。 */
export const MAX_COMPRESSED_DECODE_BYTES = 32 * 1024 * 1024;
/** 压缩音频元数据时长上限（40 分钟），避免低码率数小时播客解压为 GB 级 Float32 缓冲卡死页面。 */
export const MAX_COMPRESSED_DURATION_SEC = 40 * 60;

export class AudioPrepError extends Error {
  constructor(message: string) {
    super(message);
    this.name = "AudioPrepError";
  }
}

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

function buildPcmWavHeader(
  channels: number,
  rate: number,
  bitsPerSample: number,
  frameSize: number,
  dataBytes: number
): Uint8Array<ArrayBuffer> {
  const buf = new ArrayBuffer(44);
  const view = new DataView(buf);
  const writeStr = (off: number, str: string) => [...str].forEach((c, i) => view.setUint8(off + i, c.charCodeAt(0)));
  writeStr(0, "RIFF");
  view.setUint32(4, 36 + dataBytes, true);
  writeStr(8, "WAVEfmt ");
  view.setUint32(16, 16, true);
  view.setUint16(20, 1, true);
  view.setUint16(22, channels, true);
  view.setUint32(24, rate, true);
  view.setUint32(28, rate * frameSize, true);
  view.setUint16(32, frameSize, true);
  view.setUint16(34, bitsPerSample, true);
  writeStr(36, "data");
  view.setUint32(40, dataBytes, true);
  return new Uint8Array(buf);
}

/** 轻量探测音频时长（仅读封装元数据，不解码整段 PCM）。在无 DOM 环境或无法读取时返回 null。 */
export function probeAudioDuration(blob: Blob): Promise<number | null> {
  if (typeof Audio === "undefined" || typeof URL === "undefined" || typeof URL.createObjectURL !== "function") {
    return Promise.resolve(null);
  }
  return new Promise((resolve) => {
    const url = URL.createObjectURL(blob);
    const el = new Audio();
    let settled = false;
    const finish = (val: number | null) => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      el.onloadedmetadata = null;
      el.onerror = null;
      el.removeAttribute("src");
      URL.revokeObjectURL(url);
      resolve(val);
    };
    const timer = setTimeout(() => finish(null), 5000);
    el.preload = "metadata";
    el.onloadedmetadata = () => finish(Number.isFinite(el.duration) && el.duration > 0 ? el.duration : null);
    el.onerror = () => finish(null);
    el.src = url;
  });
}

// 常规与带扩展元数据块（JUNK/LIST/INFO/fact/bext 等）的 PCM WAV 仅按 RIFF 子块定位并切片目标区间，避免 300 MB 文件全量展开爆内存。
export async function pcmChunks(blob: Blob, maxSec: number) {
  if (blob.size < 44) return null;
  const scanLen = Math.min(blob.size, MAX_WAV_HEADER_SCAN_BYTES);
  const headBuf = await blob.slice(0, scanLen).arrayBuffer();
  const view = new DataView(headBuf);
  if (view.byteLength < 12 || view.getUint32(0) !== 0x52494646 || view.getUint32(8) !== 0x57415645) {
    return null;
  }

  let format = 0;
  let channels = 0;
  let rate = 0;
  let frameSize = 0;
  let bitsPerSample = 0;
  let foundFmt = false;
  let dataOffset = -1;
  let dataBytes = 0;

  let pos = 12;
  while (pos + 8 <= view.byteLength) {
    const chunkId = view.getUint32(pos);
    const chunkSize = view.getUint32(pos + 4, true);
    const bodyStart = pos + 8;
    if (chunkId === 0x666d7420) {
      if (chunkSize < 16 || bodyStart + 16 > view.byteLength) return null;
      format = view.getUint16(bodyStart, true);
      channels = view.getUint16(bodyStart + 2, true);
      rate = view.getUint32(bodyStart + 4, true);
      frameSize = view.getUint16(bodyStart + 12, true);
      bitsPerSample = view.getUint16(bodyStart + 14, true);
      foundFmt = true;
    } else if (chunkId === 0x64617461) {
      dataOffset = bodyStart;
      dataBytes = chunkSize;
      break;
    }
    const step = 8 + chunkSize + (chunkSize & 1);
    if (!Number.isSafeInteger(step) || step < 8 || pos + step > blob.size) break;
    pos += step;
  }

  if (
    !foundFmt ||
    dataOffset < 0 ||
    format !== 1 ||
    !channels ||
    channels > 8 ||
    rate < 8000 ||
    rate > 192000 ||
    !frameSize ||
    frameSize > 32 ||
    bitsPerSample < 8 ||
    bitsPerSample > 32 ||
    blob.size <= dataOffset
  ) {
    return null;
  }

  // 兼容流式录制 WAV（data 块长度填 0 或 0xFFFFFFFF）及尾部微截断 PCM 文件：按实际可用字节向下对齐到整帧
  const availBytes = blob.size - dataOffset;
  let effectiveDataBytes = dataBytes;
  if (!dataBytes || dataOffset + dataBytes > blob.size) {
    effectiveDataBytes = Math.floor(availBytes / frameSize) * frameSize;
  } else if (dataBytes % frameSize !== 0) {
    return null;
  }
  if (effectiveDataBytes < frameSize) {
    return null;
  }

  const perSecond = rate * frameSize;
  const limit = Math.min(effectiveDataBytes, perSecond * maxSec);
  const files: Blob[] = [];
  for (let off = 0; off < limit; off += perSecond * 30) {
    const size = Math.min(limit - off, perSecond * 30);
    const header = buildPcmWavHeader(channels, rate, bitsPerSample, frameSize, size);
    files.push(new Blob([header, blob.slice(dataOffset + off, dataOffset + off + size)], { type: "audio/wav" }));
  }
  return { files, trimmed: limit < effectiveDataBytes, seconds: limit / perSecond };
}

/** 解码任意音频并转成指定采样率的单声道 WAV；maxSec 之外的部分截掉。 */
export async function blobToMonoWav(blob: Blob, rate: number, maxSec: number): Promise<{ wav: Uint8Array<ArrayBuffer>; seconds: number; trimmed: boolean }> {
  // 对超过 16 MB 的音频优先尝试流式解析 PCM WAV 切片，兼容标准与扩展元数据头 WAV
  const chunks = blob.size > 16 * 1024 * 1024 ? await pcmChunks(blob, maxSec) : null;
  if (!chunks && blob.size > MAX_COMPRESSED_DECODE_BYTES) {
    throw new AudioPrepError(
      "压缩音频超过 32 MB 无法在浏览器内安全全量解码，请先转为 16 位 PCM WAV（支持最高 300 MB 流式切片），或裁剪至 15 分钟 / 32 MB 以内后重试。"
    );
  }
  if (!chunks) {
    const approxSec = await probeAudioDuration(blob);
    if (approxSec !== null && approxSec > MAX_COMPRESSED_DURATION_SEC) {
      throw new AudioPrepError(
        `该压缩录音时长约 ${Math.round(approxSec / 60)} 分钟，在浏览器内全量解码极易导致内存溢出；请先裁剪至 30 分钟以内，或转为 PCM WAV（自动流式截取前 ${Math.round(maxSec / 60)} 分钟）。`
      );
    }
  }
  const ctx = new AudioContext({ sampleRate: rate });
  try {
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
