<script setup lang="ts">
import { modelFetch } from "./modelFetch";
import ModelMark from "../recipes/ModelMark.vue";
import PreviewMark from "./PreviewMark.vue";
import "./playgroundMedia.css";
// 视频生成试验场面板（Blob 上限 8 段自动淘汰释放、卸载防漏、分级排障补救、直播裸 MP4 与可读命名下载）
import { computed, onDeactivated, onBeforeUnmount, ref, watch } from "vue";
import { archiveNodeId, type PlaygroundArchiveResult } from "./archiveResult";
import {
  Clock,
  Download,
  KeyRound,
  RefreshCw,
  Rocket,
  RotateCcw,
  Sparkles,
  Square,
  Trash2,
  X
} from "lucide-vue-next";
import { resolveApiUrl } from "@/shared/api/client";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatBytes } from "@/shared/utils/format";
import { isSafeHttpUrl } from "@/shared/utils/safeUrl";
import { translateHttpError, translateNetworkError } from "@/shared/utils/friendlyErrors";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import CopyButton from "@/shared/components/CopyButton.vue";
import { buildReadableDownloadName } from "./downloadName";
import {
  classifyPlaygroundError,
  decodeBase64ToBlobUrl,
  isSafeMediaMime,
  sanitizeMediaMime,
  type PlaygroundErrorGuide
} from "./errorGuidance";

interface VideoOutputItem {
  id: string;
  url: string;
  isBlob: boolean;
  model: string;
  prompt: string;
  meta: string;
  asyncStatus?: string;
  taskId?: string;
}

interface VideoResultEntry {
  b64_json?: string;
  url?: string;
  frames?: number;
  fps?: number;
  mime_type?: string;
}

interface VideoJobSnapshot {
  job_id?: string;
  id?: string;
  status?: string;
  stage?: string;
  progress?: number;
  queue_position?: number;
  node_id?: string;
  error?: string;
  message?: string;
  video_url?: string;
  url?: string;
  status_url?: string;
  events_url?: string;
  cancel_url?: string;
  data?: VideoResultEntry[];
  result?: {
    video_url?: string;
    url?: string;
    data?: VideoResultEntry[];
  } | null;
}

const MAX_VIDEOS = 8;
const SAFE_VIDEO_FILE_PATH_RE = /^\/v1\/videos\/files\/[A-Za-z0-9._-]+$/;
const VIDEO_JOB_TERMINAL_STATES = new Set(["completed", "failed", "cancelled", "uncertain"]);

const BASE_FPS_OPTIONS: ReadonlyArray<{ value: number; label: string }> = [
  { value: 16, label: "16 帧/秒" },
  { value: 24, label: "24 帧/秒" }
];

const BASE_RESOLUTION_OPTIONS: ReadonlyArray<{ value: string; label: string }> = [
  { value: "960x544", label: "960×544 横屏" },
  { value: "832x480", label: "832×480 轻快" },
  { value: "1280x720", label: "1280×720 高清" }
];

const RESOLUTION_PATTERN = /^\d{2,4}x\d{2,4}$/i;

const SAMPLE_PROMPTS = [
  { label: "金色海浪日落", text: "电影级航拍海面日落，金色海浪轻柔拍打礁石，几只海鸥顺风滑翔，伴有真实海浪声" },
  { label: "霓虹雨夜街景", text: "东京赛博雨夜街头，霓虹光影在积水中倒映闪烁，镜头缓慢推进，细腻雨滴声" }
];

const props = defineProps<{
  model: string;
  apiKey: string;
  issuingKey?: boolean;
  prefillPrompt?: { id: number; text: string; params?: Record<string, unknown> } | null;
}>();

const emit = defineEmits<{
  (e: "archive", payload: PlaygroundArchiveResult): void;
  (e: "request-quick-key"): void;
  (e: "open-key-editor"): void;
  (e: "go-deploy"): void;
}>();

const ui = useUiStore();
const promptText = ref("");
// 默认全量中性留空：不覆盖 LTX-2.5 等蒸馏 8 步最优配置，也不拦截在线模型热调参数
const frames = ref<number | null>(null);
const fps = ref<number | null>(null);
const steps = ref<number | "">("");
const resolution = ref("");
const loading = ref(false);
const elapsedSec = ref(0);
const activeJobId = ref("");
const jobStatusText = ref("");
const jobProgress = ref<number | null>(null);
const jobQueuePos = ref<number | null>(null);
const errorText = ref("");
const errorGuide = ref<PlaygroundErrorGuide | null>(null);
const videos = ref<VideoOutputItem[]>([]);

let ticker: number | null = null;
let abortCtrl: AbortController | null = null;
let isUnmounted = false;

const isMiniMaxH3 = computed(() => /minimax[-_]?h3/i.test(props.model || ""));
const isLtxVideo = computed(() => /\bltx/i.test(props.model || ""));
const minSteps = computed(() => (isMiniMaxH3.value ? 2 : 1));
const hasOverride = computed(() => Boolean(frames.value !== null || fps.value !== null || steps.value !== "" || resolution.value));

const frameOptions = computed(() => {
  // 仅 MiniMax-H3 显示 124 帧起，其余模型按标准 49 / 81 / 97 / 121 帧展示
  const base = isMiniMaxH3.value ? [124, 192] : [49, 81, 97, 121];
  if (frames.value !== null && !base.includes(frames.value)) {
    return [...base, frames.value].sort((a, b) => a - b);
  }
  return base;
});

const frameGridHint = computed(() => {
  if (isMiniMaxH3.value) return "MiniMax-H3 最低 124 帧（17k+5 时空网格）";
  if (isLtxVideo.value) return "LTX 系列遵循 8k+1 网格（推荐 49 / 97 / 121 帧）";
  return "Wan / 混元 / Kandinsky 遵循 4k+1 网格（推荐 49 / 81 / 121 帧）";
});

const fpsOptions = computed(() => {
  const list = [...BASE_FPS_OPTIONS];
  if (fps.value !== null && !list.some((o) => o.value === fps.value)) {
    list.push({ value: fps.value, label: `${fps.value} 帧/秒（复用）` });
    list.sort((a, b) => a.value - b.value);
  }
  return list;
});

const resolutionOptions = computed(() => {
  const list = [...BASE_RESOLUTION_OPTIONS];
  if (resolution.value && !list.some((o) => o.value === resolution.value)) {
    list.push({ value: resolution.value, label: `${resolution.value}（复用）` });
  }
  return list;
});

watch(
  () => props.prefillPrompt?.id,
  () => {
    const p = props.prefillPrompt;
    if (!p) return;
    if (p.text) {
      promptText.value = p.text;
    }
    if (p.params) {
      const fr = Number(p.params.frames);
      const roundedFrames = Number.isFinite(fr) && fr > 0 ? Math.round(fr) : null;
      frames.value = roundedFrames !== null && isMiniMaxH3.value ? Math.max(124, roundedFrames) : roundedFrames;
      const f = Number(p.params.fps);
      fps.value = Number.isFinite(f) && f >= 1 && f <= 120 ? Math.round(f) : null;
      const st = Number(p.params.steps);
      const roundedSteps = Number.isFinite(st) ? Math.round(st) : NaN;
      steps.value = Number.isFinite(roundedSteps) && roundedSteps >= minSteps.value && roundedSteps <= 200 ? roundedSteps : "";
      const rawRes = typeof p.params.resolution === "string" ? p.params.resolution.trim().toLowerCase() : "";
      resolution.value =
        BASE_RESOLUTION_OPTIONS.some((o) => o.value === rawRes) || RESOLUTION_PATTERN.test(rawRes) ? rawRes : "";
    }
  },
  { immediate: true }
);

watch(
  () => [props.apiKey, props.model] as const,
  () => {
    errorGuide.value = null;
    errorText.value = "";
  }
);

watch(
  () => props.model,
  (next, prev) => {
    if (prev && prev.trim() && next !== prev && (abortCtrl || activeJobId.value)) {
      cancelGenerate();
    }
  }
);

watch(isMiniMaxH3, (isH3) => {
  if (isH3 && frames.value !== null && frames.value < 124) {
    frames.value = 124;
  }
});

function revokeVideo(v: VideoOutputItem): void {
  if (v.isBlob && v.url) URL.revokeObjectURL(v.url);
}

function pushVideoWithCap(item: VideoOutputItem): void {
  if (isUnmounted) {
    revokeVideo(item);
    return;
  }
  const combined = [item, ...videos.value];
  const kept = combined.slice(0, MAX_VIDEOS);
  const evicted = combined.slice(MAX_VIDEOS);
  for (const old of evicted) revokeVideo(old);
  videos.value = kept;
}

function removeVideo(id: string): void {
  const target = videos.value.find((v) => v.id === id);
  if (target) revokeVideo(target);
  videos.value = videos.value.filter((v) => v.id !== id);
}

function clearVideos(): void {
  for (const v of videos.value) revokeVideo(v);
  videos.value = [];
  ui.notify("info", "已清空视频舞台并释放浏览器内存");
}

function resetNeutral(): void {
  frames.value = null;
  fps.value = null;
  steps.value = "";
  resolution.value = "";
}

function reusePrompt(text: string): void {
  promptText.value = text;
  ui.notify("info", "已回填该视频提示词，可调整参数后再生成");
}

function handleErrorAction(): void {
  const act = errorGuide.value?.action;
  if (act === "issue_key") emit("request-quick-key");
  else if (act === "change_key") emit("open-key-editor");
  else if (act === "deploy_model") emit("go-deploy");
  else if (act === "retry") void generateVideo();
}

function startTimer(): void {
  elapsedSec.value = 0;
  stopTimer();
  ticker = window.setInterval(() => {
    elapsedSec.value += 1;
  }, 1000);
}

function stopTimer(): void {
  if (ticker !== null) {
    window.clearInterval(ticker);
    ticker = null;
  }
}

function resetJobProgress(): void {
  activeJobId.value = "";
  jobStatusText.value = "";
  jobProgress.value = null;
  jobQueuePos.value = null;
}

function applyJobSnapshot(snap: VideoJobSnapshot): void {
  const st = (snap.status || "").trim().toLowerCase();
  const stage = (snap.stage || "").trim();
  const prog = typeof snap.progress === "number" && Number.isFinite(snap.progress)
    ? Math.max(0, Math.min(100, Math.round(snap.progress)))
    : null;
  const qpos = typeof snap.queue_position === "number" && Number.isFinite(snap.queue_position) && snap.queue_position > 0
    ? Math.round(snap.queue_position)
    : null;
  jobProgress.value = prog;
  jobQueuePos.value = qpos;
  if (st === "queued" || st === "pending") {
    jobStatusText.value = qpos ? `队列排队中（第 ${qpos} 位）` : "队列排队等待显卡调度";
  } else if (st === "cancelling") {
    jobStatusText.value = "正在通知远端显卡中止推理...";
  } else if (st === "running" || st === "processing" || st === "in_progress") {
    const stageDesc = stage || "显卡逐帧渲染中";
    jobStatusText.value = prog !== null ? `${stageDesc} · ${prog}%` : stageDesc;
  } else if (st === "completed") {
    jobStatusText.value = "渲染完成，正在加载 MP4 视频流";
  } else if (stage) {
    jobStatusText.value = stage;
  }
}

function resolvePlayableVideoUrl(rawUrl: string): string {
  const clean = rawUrl.trim();
  if (!clean) return "";
  if (SAFE_VIDEO_FILE_PATH_RE.test(clean)) {
    return resolveApiUrl(clean);
  }
  if (isSafeHttpUrl(clean)) {
    return clean;
  }
  return "";
}

function extractVideoOutputFromSnapshot(snap: VideoJobSnapshot): {
  videoUrl: string;
  isBlob: boolean;
  entry?: VideoResultEntry;
} | null {
  const firstEntry = snap.result?.data?.[0] || snap.data?.[0];
  const rawDirect =
    snap.video_url ||
    snap.result?.video_url ||
    firstEntry?.url ||
    snap.result?.url ||
    snap.url ||
    "";
  if (rawDirect.trim()) {
    if (/^data:/i.test(rawDirect.trim())) {
      return {
        videoUrl: decodeBase64ToBlobUrl(rawDirect, "video/mp4", "video"),
        isBlob: true,
        entry: firstEntry
      };
    }
    const safeUrl = resolvePlayableVideoUrl(rawDirect);
    if (!safeUrl) {
      throw new Error("服务端返回的视频地址协议不受支持，已安全拦截");
    }
    return { videoUrl: safeUrl, isBlob: false, entry: firstEntry };
  }
  if (firstEntry?.b64_json) {
    const declaredMime = firstEntry.mime_type?.trim();
    if (declaredMime && !isSafeMediaMime(declaredMime, "video")) {
      throw new Error("服务端返回的视频媒体类型不受支持，已安全拦截");
    }
    return {
      videoUrl: decodeBase64ToBlobUrl(firstEntry.b64_json, declaredMime || "video/mp4", "video"),
      isBlob: true,
      entry: firstEntry
    };
  }
  return null;
}

async function cancelRemoteVideoJob(jobId: string): Promise<void> {
  const key = props.apiKey.trim();
  if (!jobId || !key) return;
  try {
    await modelFetch(
      resolveApiUrl(`/v1/videos/jobs/${encodeURIComponent(jobId)}/cancel`),
      {
        method: "POST",
        headers: { Authorization: `Bearer ${key}` }
      },
      15_000
    );
  } catch {
    // 远端取消兜底静默，避免网络波动阻塞界面恢复
  }
}

function cancelGenerate(): void {
  const jobId = activeJobId.value;
  resetJobProgress();
  if (jobId) {
    void cancelRemoteVideoJob(jobId);
  }
  if (abortCtrl) {
    abortCtrl.abort();
    abortCtrl = null;
    if (!isUnmounted) {
      ui.notify("info", jobId ? "已通知远端显卡中止视频渲染任务" : "已中止视频生成等待");
    }
  }
  stopTimer();
  loading.value = false;
}

async function subscribeVideoJobEvents(
  eventsPath: string,
  authHeader: string,
  signal: AbortSignal
): Promise<VideoJobSnapshot | null> {
  try {
    const sseRes = await modelFetch(
      resolveApiUrl(eventsPath),
      {
        method: "GET",
        headers: {
          Accept: "text/event-stream",
          Authorization: authHeader
        },
        signal
      },
      20 * 60_000
    );
    if (!sseRes.ok || !sseRes.body || typeof sseRes.body.getReader !== "function") {
      return null;
    }
    const reader = sseRes.body.getReader();
    const decoder = new TextDecoder("utf-8");
    let buffer = "";
    let latest: VideoJobSnapshot | null = null;
    while (true) {
      const { value, done } = await reader.read();
      if (done) break;
      if (signal.aborted || isUnmounted) return latest;
      buffer += decoder.decode(value, { stream: true });
      const lines = buffer.split(/\r?\n/);
      buffer = lines.pop() ?? "";
      for (const rawLine of lines) {
        const line = rawLine.trim();
        if (!line.startsWith("data:")) continue;
        const payload = line.slice(5).trim();
        if (!payload || payload === "[DONE]") continue;
        try {
          const snap = JSON.parse(payload) as VideoJobSnapshot;
          latest = snap;
          applyJobSnapshot(snap);
          if (VIDEO_JOB_TERMINAL_STATES.has((snap.status || "").trim().toLowerCase())) {
            try {
              await reader.cancel();
            } catch {
              /* 忽略流关闭异常 */
            }
            return snap;
          }
        } catch {
          /* 忽略非 JSON 心跳数据帧 */
        }
      }
    }
    return latest;
  } catch (err) {
    if (signal.aborted) throw err;
    return null;
  }
}

async function pollVideoJobUntilTerminal(
  statusPath: string,
  authHeader: string,
  signal: AbortSignal
): Promise<VideoJobSnapshot> {
  let lastSnap: VideoJobSnapshot | null = null;
  for (let round = 0; round < 600; round += 1) {
    if (signal.aborted || isUnmounted) {
      throw new DOMException("已中止轮询", "AbortError");
    }
    const res = await modelFetch(
      resolveApiUrl(statusPath),
      {
        method: "GET",
        headers: { Authorization: authHeader },
        signal
      },
      30_000
    );
    if (!res.ok) {
      const rawErr = await res.text();
      let parsedErr: Record<string, unknown> | null = null;
      try {
        parsedErr = JSON.parse(rawErr) as Record<string, unknown>;
      } catch {
        parsedErr = null;
      }
      throw new Error(translateHttpError(res.status, parsedErr, rawErr, statusPath));
    }
    const snap = (await res.json()) as VideoJobSnapshot;
    lastSnap = snap;
    applyJobSnapshot(snap);
    if (VIDEO_JOB_TERMINAL_STATES.has((snap.status || "").trim().toLowerCase())) {
      return snap;
    }
    await new Promise<void>((resolve, reject) => {
      const timer = setTimeout(() => {
        signal.removeEventListener("abort", onAbort);
        resolve();
      }, 1500);
      const onAbort = () => {
        clearTimeout(timer);
        reject(new DOMException("已中止轮询", "AbortError"));
      };
      signal.addEventListener("abort", onAbort, { once: true });
    });
  }
  return lastSnap || { status: "failed", error: "异步视频渲染轮询超时，请稍后重试" };
}

async function generateVideo(): Promise<void> {
  const prompt = promptText.value.trim();
  const model = props.model.trim();
  if (!prompt || loading.value) return;
  errorGuide.value = null;
  if (!model) {
    errorText.value = "请先在上方选择或输入在线视频生成模型标识";
    errorGuide.value = {
      kind: "no_model",
      hint: "当前未选定在线视频模型，可从顶部切换或前往模型广场部署视频模型。",
      action: "deploy_model",
      actionLabel: "去广场部署模型"
    };
    return;
  }
  if (!props.apiKey.trim()) {
    errorText.value = "当前尚未配置统一网关接口密钥，点击右侧即可一键签发会话密钥。";
    errorGuide.value = {
      kind: "missing_key",
      hint: "签发后自动保存在当前标签页会话内，切页或刷新无需重复签发。",
      action: "issue_key",
      actionLabel: "一键签发临时密钥"
    };
    return;
  }

  const requestedSteps = steps.value === "" ? undefined : steps.value;
  if (
    requestedSteps !== undefined &&
    (!Number.isInteger(requestedSteps) || requestedSteps < minSteps.value || requestedSteps > 200)
  ) {
    errorText.value = `去噪步数须为 ${minSteps.value} 到 200 之间的整数，留空将遵循模型/热调最优默认。`;
    return;
  }

  loading.value = true;
  errorText.value = "";
  resetJobProgress();
  jobStatusText.value = "正在提交视频渲染任务...";
  startTimer();
  const controller = new AbortController();
  abortCtrl = controller;
  let lastHttpStatus = 0;

  try {
    const requestedFrames = frames.value !== null && isMiniMaxH3.value ? Math.max(124, frames.value) : frames.value;
    const params = {
      ...(requestedFrames !== null ? { frames: requestedFrames } : {}),
      ...(fps.value !== null ? { fps: fps.value } : {}),
      ...(requestedSteps !== undefined ? { steps: requestedSteps } : {}),
      ...(resolution.value ? { resolution: resolution.value } : {})
    };
    const authHeader = `Bearer ${props.apiKey.trim()}`;
    const reqBody = JSON.stringify({ model, prompt, ...params, num_frames: params.frames });

    // 优先对接新异步视频队列 POST /v1/videos/jobs；遇旧后端 404/405/501 自动平滑回退同步接口
    const jobRes = await modelFetch(
      resolveApiUrl("/v1/videos/jobs"),
      {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          Authorization: authHeader
        },
        body: reqBody,
        signal: controller.signal
      },
      2 * 60_000
    );

    if (jobRes.status !== 404 && jobRes.status !== 405 && jobRes.status !== 501) {
      lastHttpStatus = jobRes.status;
      const simulatedJob = jobRes.headers.get("X-Nexus-Mode") === "simulation";
      const rawJob = await jobRes.text();
      if (isUnmounted || controller.signal.aborted) return;
      if (!jobRes.ok) {
        let parsedErr: Record<string, unknown> | null = null;
        try {
          parsedErr = JSON.parse(rawJob) as Record<string, unknown>;
        } catch {
          parsedErr = null;
        }
        throw new Error(translateHttpError(jobRes.status, parsedErr, rawJob, "/v1/videos/jobs"));
      }
      let snap = JSON.parse(rawJob) as VideoJobSnapshot;
      const jobId = (snap.job_id || snap.id || "").trim();
      if (jobId) activeJobId.value = jobId;
      applyJobSnapshot(snap);

      const statusPath = (snap.status_url || (jobId ? `/v1/videos/jobs/${encodeURIComponent(jobId)}` : "")).trim();
      const eventsPath = (snap.events_url || (jobId ? `/v1/videos/jobs/${encodeURIComponent(jobId)}/events` : "")).trim();
      const initialState = (snap.status || "").trim().toLowerCase();
      if (jobId && !VIDEO_JOB_TERMINAL_STATES.has(initialState)) {
        const sseSnap = eventsPath ? await subscribeVideoJobEvents(eventsPath, authHeader, controller.signal) : null;
        if (isUnmounted || controller.signal.aborted) return;
        if (sseSnap) snap = sseSnap;
        if (!VIDEO_JOB_TERMINAL_STATES.has((snap.status || "").trim().toLowerCase()) && statusPath) {
          snap = await pollVideoJobUntilTerminal(statusPath, authHeader, controller.signal);
          if (isUnmounted || controller.signal.aborted) return;
        }
      }

      const finalState = (snap.status || "").trim().toLowerCase();
      if (finalState === "cancelled") {
        ui.notify("info", "远端视频渲染任务已取消");
        return;
      }
      if (finalState === "failed" || finalState === "uncertain") {
        throw new Error(snap.error || snap.message || "远端视频渲染失败，请稍后重试");
      }

      const media = extractVideoOutputFromSnapshot(snap);
      if (!media) {
        throw new Error("异步视频任务已完成，但未返回有效的 MP4 文件链接或视频数据");
      }
      const resultLabel = simulatedJob ? "演练样片（未调用真实模型）" : "直链 MP4 异步成片";
      const meta = simulatedJob
        ? `${resultLabel} · 耗时 ${elapsedSec.value} 秒`
        : `${media.entry?.frames ? `${media.entry.frames} 帧 · ` : ""}${media.entry?.fps ? `${media.entry.fps} 帧/秒 · ` : ""}直链 MP4 · 耗时 ${elapsedSec.value} 秒`;
      pushVideoWithCap({ id: `vid-${Date.now()}`, url: media.videoUrl, isBlob: media.isBlob, model, prompt, meta, taskId: jobId || undefined });
      ui.notify("success", simulatedJob ? "已取得演练样片" : "视频渲染完成", meta);
      emit("archive", {
        model,
        nodeId: snap.node_id || archiveNodeId(jobRes),
        prompt,
        outputText: simulatedJob ? meta : `${resultLabel}（${meta}）`,
        params: {
          ...params,
          ...(simulatedJob ? { mode: "simulation" } : {})
        }
      });
      return;
    }

    // 兼容回退路径：旧后端尚无 /v1/videos/jobs 时平滑回退同步 /v1/videos/generations
    jobStatusText.value = "当前后端使用同步通道，正在渲染视频...";
    const res = await modelFetch(resolveApiUrl("/v1/videos/generations"), {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        Authorization: authHeader
      },
      body: reqBody,
      signal: controller.signal
    }, 20 * 60_000);

    lastHttpStatus = res.status;
    const contentType = (res.headers.get("content-type") || "").toLowerCase();
    const simulated = res.headers.get("X-Nexus-Mode") === "simulation";

    if (!res.ok) {
      const rawErr = await res.text();
      if (isUnmounted || controller.signal.aborted) return;
      let parsedErr: Record<string, unknown> | null = null;
      try {
        parsedErr = JSON.parse(rawErr) as Record<string, unknown>;
      } catch {
        parsedErr = null;
      }
      throw new Error(translateHttpError(res.status, parsedErr, rawErr, "/v1/videos/generations"));
    }

    // 路径一：上游直接返回裸 video/mp4 或二进制视频流（统一收口为白名单视频类型）
    if (contentType.startsWith("video/") || contentType.includes("application/octet-stream")) {
      const rawBlob = await res.blob();
      if (isUnmounted || controller.signal.aborted) return;
      if (rawBlob.size === 0) throw new Error("服务端返回了空的视频二进制流");
      const safeType = sanitizeMediaMime(contentType, "video/mp4", "video");
      const blob = new Blob([rawBlob], { type: safeType });
      const videoUrl = URL.createObjectURL(blob);
      const resultLabel = simulated ? "演练样片（未调用真实模型）" : "直出 MP4 视频流";
      const meta = `${resultLabel} · ${formatBytes(blob.size)} · 耗时 ${elapsedSec.value} 秒`;
      pushVideoWithCap({ id: `vid-${Date.now()}`, url: videoUrl, isBlob: true, model, prompt, meta });
      ui.notify("success", simulated ? "已取得演练样片" : "视频渲染完成", meta);
      emit("archive", {
        model,
        nodeId: archiveNodeId(res),
        prompt,
        outputText: meta,
        params: {
          ...params,
          ...(simulated ? { mode: "simulation" } : {})
        }
      });
      return;
    }

    // 路径二：JSON 响应
    const raw = await res.text();
    if (isUnmounted || controller.signal.aborted) return;
    const parsed = JSON.parse(raw) as {
      id?: string;
      task_id?: string;
      status?: string;
      message?: string;
      url?: string;
      video_url?: string;
      data?: Array<{ b64_json?: string; url?: string; frames?: number; fps?: number; mime_type?: string }>;
    };

    const first = parsed.data?.[0];
    const directUrl = first?.url || parsed.video_url || parsed.url || "";
    const hasMedia = Boolean(first?.b64_json || directUrl);

    if (!hasMedia) {
      const asyncState = (parsed.status || "").toLowerCase();
      const hasAsyncState = ["queued", "pending", "processing", "running", "in_progress", "submitted"].includes(asyncState);
      if (hasAsyncState || Boolean(parsed.task_id)) {
        const taskId = parsed.task_id || parsed.id || "未知编号";
        const meta = `异步视频任务已受理（状态：${parsed.status || "处理中"} · 耗时 ${elapsedSec.value} 秒）`;
        pushVideoWithCap({
          id: `vid-task-${Date.now()}`,
          url: "",
          isBlob: false,
          model,
          prompt,
          meta: parsed.message ? `${meta} · ${parsed.message}` : meta,
          asyncStatus: parsed.status || "处理中",
          taskId
        });
        ui.notify("info", "视频已进入异步渲染队列", `任务编号：${taskId}`);
        return;
      }
      throw new Error("服务端未返回有效 MP4 视频流或异步任务回执");
    }

    let videoUrl = "";
    let isBlob = false;
    if (first?.b64_json) {
      const declaredMime = first.mime_type?.trim();
      if (declaredMime && !isSafeMediaMime(declaredMime, "video")) {
        throw new Error("服务端返回的视频媒体类型不受支持，已安全拦截");
      }
      videoUrl = decodeBase64ToBlobUrl(first.b64_json, declaredMime || "video/mp4", "video");
      isBlob = true;
    } else if (/^data:/i.test(directUrl.trim())) {
      videoUrl = decodeBase64ToBlobUrl(directUrl, "video/mp4", "video");
      isBlob = true;
    } else if (SAFE_VIDEO_FILE_PATH_RE.test(directUrl.trim())) {
      videoUrl = resolveApiUrl(directUrl.trim());
    } else if (isSafeHttpUrl(directUrl)) {
      videoUrl = directUrl.trim();
    } else {
      // 上游返回的地址会绑定到"下载 MP4"链接，非 http(s) 协议（如 javascript:、blob:）一律丢弃。
      throw new Error("服务端返回的视频地址协议不受支持，已拦截");
    }

    const resultLabel = simulated ? "演练样片（未调用真实模型）" : "生成 MP4 视频";
    const meta = simulated
      ? `${resultLabel} · 耗时 ${elapsedSec.value} 秒`
      : `${first?.frames ? `${first.frames} 帧 · ` : ""}${first?.fps ? `${first.fps} 帧/秒 · ` : ""}耗时 ${elapsedSec.value} 秒`;
    pushVideoWithCap({ id: `vid-${Date.now()}`, url: videoUrl, isBlob, model, prompt, meta });
    ui.notify("success", simulated ? "已取得演练样片" : "视频渲染完成", meta);
    emit("archive", {
      model,
      nodeId: archiveNodeId(res),
      prompt,
      outputText: simulated ? meta : `${resultLabel}（${meta}）`,
      params: {
        ...params,
        ...(simulated ? { mode: "simulation" } : {})
      }
    });
  } catch (err) {
    if (isUnmounted || controller.signal.aborted) return;
    if (err instanceof DOMException && err.name === "AbortError") {
      ui.notify("info", "已中止视频生成等待");
    } else {
      const msg = translateNetworkError(err);
      errorText.value = msg;
      errorGuide.value = classifyPlaygroundError(lastHttpStatus, msg);
    }
  } finally {
    if (abortCtrl === controller) {
      stopTimer();
      resetJobProgress();
      abortCtrl = null;
      loading.value = false;
    }
  }
}

onBeforeUnmount(() => {
  isUnmounted = true;
  cancelGenerate();
  for (const v of videos.value) revokeVideo(v);
  videos.value = [];
});
const mediaElements = ref<HTMLMediaElement[]>([]);
onDeactivated(() => {
  for (const media of mediaElements.value) media.pause();
});
</script>

<template>
  <div class="media-workspace" data-mode="video">
    <div class="media-settings nexus-card">
      <div class="media-head">
        <span class="media-title"><ModelMark kind="video" />视频时长与采样参数</span>
        <button
          v-if="hasOverride"
          type="button"
          class="inline-flex items-center gap-1 rounded-md border border-nexus-border bg-nexus-elevated px-2 py-0.5 text-[10px] text-nexus-muted hover:text-nexus-text"
          @click="resetNeutral"
        >
          <RotateCcw class="h-2.5 w-2.5" />
          恢复默认中性
        </button>
        <span v-else class="rounded-full bg-emerald-500/12 px-2 py-0.5 text-[10px] font-medium text-emerald-700 dark:text-emerald-300">
          跟随模型/热调最优
        </span>
      </div>

      <div class="space-y-1.5">
        <span class="block text-nexus-muted">
          视频帧数
          <span
            class="ml-1"
            :class="isMiniMaxH3 ? 'text-amber-600 dark:text-amber-400' : 'text-sky-700 dark:text-sky-300'"
          >· {{ frameGridHint }}</span>
        </span>
        <div class="media-chips frame-count" role="group" aria-label="视频帧数">
          <button
            type="button"
            :aria-pressed="frames === null"
            @click="frames = null"
          >
            跟随默认
          </button>
          <button
            v-for="f in frameOptions"
            :key="f"
            type="button"
            :aria-pressed="frames === f"
            @click="frames = f"
          >
            {{ f }} 帧 (~{{ (f / (fps || 24)).toFixed(1) }}秒)
          </button>
        </div>
      </div>

      <div class="media-fields frames">
        <label class="space-y-1">
          <span class="text-nexus-muted">帧率</span>
          <select v-model="fps" class="nexus-select py-1.5 font-mono">
            <option :value="null">自动默认</option>
            <option v-for="opt in fpsOptions" :key="opt.value" :value="opt.value">{{ opt.label }}</option>
          </select>
        </label>
        <label class="space-y-1">
          <span class="text-nexus-muted">步数（{{ minSteps }}–200）</span>
          <input
            v-model.number="steps"
            type="number"
            :min="minSteps"
            max="200"
            placeholder="模型最优"
            class="nexus-input py-1.5 font-mono"
          />
        </label>
        <label class="space-y-1">
          <span class="text-nexus-muted">画幅</span>
          <select v-model="resolution" class="nexus-select py-1.5">
            <option value="">自动最优</option>
            <option v-for="opt in resolutionOptions" :key="opt.value" :value="opt.value">{{ opt.label }}</option>
          </select>
        </label>
      </div>

      <div class="space-y-1.5">
        <div class="prompt-title">
          <span class="font-medium text-nexus-text">画面与运镜描述</span>
          <div class="flex gap-1">
            <button
              v-for="sp in SAMPLE_PROMPTS"
              :key="sp.label"
              type="button"
              class="rounded-md border border-nexus-border bg-nexus-elevated px-2 py-0.5 text-[10px] text-nexus-muted hover:text-sky-500"
              @click="promptText = sp.text"
            >
              {{ sp.label }}
            </button>
          </div>
        </div>
        <textarea
          v-model="promptText"
          rows="4"
          placeholder="描述画面主体动作、镜头运镜与环境氛围（Ctrl+Enter 快捷生成）..."
          class="nexus-input studio-prompt"
          @keydown.ctrl.enter.prevent="void generateVideo()"
          @keydown.meta.enter.prevent="void generateVideo()"
        />
      </div>

      <div v-if="loading" class="space-y-2 rounded-xl border border-sky-500/30 bg-sky-500/10 p-3 text-sky-800 dark:text-sky-200">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <span>
            {{ jobStatusText || "正在逐帧渲染视频" }}，已耗时 <strong class="font-mono">{{ elapsedSec }}</strong> 秒
          </span>
          <span v-if="activeJobId" class="font-mono text-[10px] opacity-80">任务 {{ activeJobId.slice(0, 12) }}</span>
        </div>
        <div v-if="jobProgress !== null" class="h-1.5 w-full overflow-hidden rounded-full bg-sky-500/20">
          <div
            class="h-full rounded-full bg-sky-600 transition-all duration-300 dark:bg-sky-400"
            :style="{ width: `${jobProgress}%` }"
          />
        </div>
      </div>

      <div
        v-if="errorText"
        class="space-y-2 rounded-xl border border-rose-500/35 bg-rose-500/10 p-3 text-rose-700 dark:text-rose-300"
      >
        <div class="flex flex-wrap items-center justify-between gap-2">
          <span class="font-medium">{{ errorText }}</span>
          <button
            v-if="errorGuide && errorGuide.action !== 'none'"
            type="button"
            :disabled="errorGuide.action === 'issue_key' && issuingKey"
            class="inline-flex shrink-0 items-center gap-1 rounded-lg bg-sky-600 px-2.5 py-1 text-[11px] font-semibold text-white hover:bg-sky-500 disabled:opacity-50"
            @click="handleErrorAction"
          >
            <KeyRound v-if="errorGuide.action === 'issue_key' || errorGuide.action === 'change_key'" class="h-3 w-3" />
            <Rocket v-else-if="errorGuide.action === 'deploy_model'" class="h-3 w-3" />
            <RefreshCw v-else class="h-3 w-3" />
            {{ errorGuide.action === "issue_key" && issuingKey ? "正在签发..." : errorGuide.actionLabel }}
          </button>
        </div>
        <p v-if="errorGuide?.hint" class="text-[11px] opacity-90">{{ errorGuide.hint }}</p>
      </div>

      <div class="media-submit">
        <button
          type="button"
          :disabled="loading || !promptText.trim()"
          class="nexus-btn-primary flex-1 py-2.5"
          @click="void generateVideo()"
        >
          <Sparkles class="h-4 w-4" />
          {{ loading ? `视频渲染中（已耗时 ${elapsedSec} 秒）...` : "立即生成短视频" }}
        </button>
        <button
          v-if="loading"
          type="button"
          class="inline-flex shrink-0 items-center gap-1 rounded-xl border border-rose-500/40 bg-rose-500/15 px-3 py-2.5 text-xs font-semibold text-rose-600 transition hover:bg-rose-500/25 dark:text-rose-300"
          @click="cancelGenerate"
        >
          <Square class="h-3.5 w-3.5" />
          取消
        </button>
      </div>
    </div>

    <!-- 右侧双主题自适应视频放映舞台（云瓷柔和画室 + 黑曜石深邃影棚 + 加载脉冲码表，上限 8 段自动回收内存） -->
    <div class="media-stage nexus-card">
      <div v-if="videos.length > 0" class="media-result-head">
        <span class="font-mono tabular-nums">本会话视频舞台（{{ videos.length }} / {{ MAX_VIDEOS }} 段，超限自动回收内存）</span>
        <button
          type="button"
          class="inline-flex min-h-[34px] items-center gap-1 rounded-lg border border-nexus-border bg-nexus-elevated px-2.5 py-1 text-nexus-muted hover:border-rose-500/40 hover:text-rose-500 sm:min-h-0 sm:px-2 sm:py-0.5"
          @click="clearVideos"
        >
          <Trash2 class="h-3 w-3" />
          清空释放
        </button>
      </div>

      <div
        v-if="videos.length === 0"
        class="media-wait" role="status"
      >
        <PreviewMark kind="video" :busy="loading" />
        <p class="mt-3 text-base font-semibold text-nexus-text">
          {{ loading ? "推理显卡正在逐帧渲染视频" : "等待视频生成结果" }}
        </p>
        <p class="mt-1.5 max-w-xs leading-relaxed text-nexus-muted">
          {{
            loading
              ? "长帧视频通常耗时 30 秒 ~ 4 分钟，完成后将在此直接流畅播放并开放下载"
              : "生成后可在这里查看任务状态、播放或下载视频。"
          }}
        </p>
        <div
          v-if="loading"
          class="mt-3 inline-flex items-center gap-2 rounded-full border border-amber-500/35 bg-amber-500/12 px-3 py-1 font-mono text-[11px] font-medium tabular-nums text-amber-700 dark:text-amber-300"
        >
          <span class="h-2 w-2 animate-ping rounded-full bg-amber-500" />
          已渲染 {{ elapsedSec }} 秒
        </div>
      </div>
      <div v-else class="space-y-4">
        <div
          v-for="v in videos"
          :key="v.id"
          class="media-result space-y-2.5"
        >
          <div class="flex items-center justify-between gap-2 text-[11px] text-nexus-muted dark:text-slate-400">
            <span class="truncate font-mono tabular-nums">{{ v.meta }}</span>
            <button
              type="button"
              title="移除该视频并释放内存"
              class="rounded-md p-1 text-nexus-muted hover:bg-nexus-surface hover:text-rose-500 dark:text-slate-400 dark:hover:bg-slate-800 dark:hover:text-rose-400"
              @click="removeVideo(v.id)"
            >
              <X class="h-3.5 w-3.5" />
            </button>
          </div>
          <video ref="mediaElements"
            v-if="v.url"
            :src="v.url"
            controls
            playsinline
            class="max-h-[420px] w-full rounded-lg bg-black"
          />
          <div
            v-else
            class="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-sky-500/30 bg-sky-500/10 px-3 py-2.5 text-sky-800 dark:text-sky-200"
          >
            <div class="flex items-center gap-2">
              <Clock class="h-4 w-4 text-sky-500 dark:text-sky-400" />
              <span>异步任务编号：<code class="font-mono">{{ v.taskId }}</code></span>
            </div>
            <div class="flex items-center gap-1.5">
              <CopyButton v-if="v.taskId" :text="v.taskId" label="复制编号" toast-target="异步任务编号" size="xs" />
              <StatusBadge tone="info" :label="v.asyncStatus || '处理中'" size="xs" />
            </div>
          </div>
          <p class="line-clamp-2 text-[11px] text-nexus-muted dark:text-slate-400">{{ v.prompt }}</p>
          <div class="flex flex-wrap items-center justify-end gap-1.5 text-[11px] text-nexus-muted dark:text-slate-400">
            <button
              type="button"
              class="inline-flex items-center gap-1 rounded-lg border border-nexus-border bg-nexus-surface px-2 py-1 text-[11px] text-nexus-text hover:border-sky-500/50 dark:border-slate-700 dark:bg-slate-900 dark:text-slate-300 dark:hover:text-white"
              @click="reusePrompt(v.prompt)"
            >
              <RotateCcw class="h-3 w-3" />
              复用
            </button>
            <a
              v-if="v.url"
              :href="v.url"
              :download="buildReadableDownloadName('星穹视频', v.model, v.prompt, 'mp4')"
              class="inline-flex items-center gap-1 rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 font-medium text-nexus-text hover:border-sky-500/50 dark:border-slate-700 dark:bg-slate-800/90 dark:text-slate-200 dark:hover:text-white"
            >
              <Download class="h-3 w-3" />
              下载 MP4
            </a>
          </div>
        </div>
      </div>
    </div>
  </div>
</template>
