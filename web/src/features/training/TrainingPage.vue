<script setup lang="ts">
import { deploymentListQuery } from "@/shared/api/deploymentList";
// 模型训练：上传 5～10 分钟录音 → 显卡上自动切句与识别文字 → 检查修改 → VoxCPM2 LoRA 训练 → 保存到服务器 / 谷歌云盘。
import { computed, onBeforeUnmount, reactive, ref, shallowRef, watch } from "vue";
import { useRouter } from "vue-router";
import { useQuery, useQueryClient } from "@tanstack/vue-query";
import { CheckCircle2, Circle, Cloud, Download, Loader2, Mic, Pause, Play, RefreshCw, Square, Trash2, Upload, XCircle } from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import { apiFetch, getStoredToken, resolveApiUrl } from "@/shared/api/client";
import { triggerBlobDownload } from "@/shared/utils/download";
import { translateHttpError, translateNetworkError } from "@/shared/utils/friendlyErrors";
import { useUiStore } from "@/shared/stores/uiStore";
import ModelMark from "../recipes/ModelMark.vue";
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
import { base64ToBlobUrl, blobToMonoWav, bytesToBase64 } from "./audioPrep";

type Job = components["schemas"]["Job"];
type Segment = components["schemas"]["Segment"];
type DriveStatus = components["schemas"]["DriveStatus"];
type ListNodesOutputBody = components["schemas"]["ListNodesOutputBody"];

const ui = useUiStore();
const router = useRouter();
const qc = useQueryClient();
const MAX_SEC = 15 * 60;
const ACTIVE = ["preparing", "training", "saving"];

const nodesQ = useQuery({ queryKey: ["pool-nodes"], queryFn: () => apiFetch<ListNodesOutputBody>("/api/pool/nodes") });
const depsQ = useQuery(deploymentListQuery());
const jobsQ = useQuery({
  queryKey: ["training-jobs"],
  queryFn: () => apiFetch<{ items: Job[] | null }>("/api/training/jobs"),
  refetchInterval: (q) => ((q.state.data?.items ?? []).some((j) => ACTIVE.includes(j.status)) ? 5000 : false)
});
const jobs = computed(() => jobsQ.data.value?.items ?? []);

interface TrainModel {
  id: "voxcpm2" | "omnivoice" | "qwen3tts";
  label: string;
  deployPattern: RegExp;
  deployHint: string;
  desc: string;
  vram: number;
  stepsLabel: string;
  stepOptions: { value: number; label: string }[];
  defaultSteps: number;
  resultSize: string;
}
const MODELS: TrainModel[] = [
  {
    id: "voxcpm2",
    label: "VoxCPM2（推荐）",
    deployPattern: /voxcpm2/i,
    deployHint: "VoxCPM2",
    desc: "官方 LoRA 训练，可商用（Apache-2.0），中文与方言效果好。训练结果约 70 MB。",
    vram: 16,
    stepsLabel: "训练步数",
    stepOptions: [
      { value: 500, label: "500 步（快，约 8 分钟）" },
      { value: 1000, label: "1000 步（推荐，约 15 分钟）" },
      { value: 2000, label: "2000 步（约 30 分钟）" }
    ],
    defaultSteps: 1000,
    resultSize: "约 70 MB"
  },
  {
    id: "omnivoice",
    label: "OmniVoice",
    deployPattern: /omnivoice/i,
    deployHint: "OmniVoice",
    desc: "官方 LoRA 训练，速度最快，支持 600+ 语种。注意：模型权重为 CC-BY-NC，训练出的音色不可商用。训练结果约 110 MB。",
    vram: 12,
    stepsLabel: "训练步数",
    stepOptions: [
      { value: 1000, label: "1000 步（快，约 3 分钟）" },
      { value: 2000, label: "2000 步（推荐，约 6 分钟）" },
      { value: 4000, label: "4000 步（约 12 分钟）" }
    ],
    defaultSteps: 2000,
    resultSize: "约 110 MB"
  },
  {
    id: "qwen3tts",
    label: "Qwen3-TTS",
    deployPattern: /qwen3-tts-12hz-1\.7b-/i,
    deployHint: "Qwen3-TTS CustomVoice 或 VoiceDesign",
    desc: "官方单说话人完整微调（基于 1.7B-Base，Apache-2.0 可商用）。训练结果是完整模型，约 4 GB；首次训练会下载约 5 GB 基础模型，换卡使用时需约 10 分钟传输。",
    vram: 24,
    stepsLabel: "训练轮数",
    stepOptions: [
      { value: 2, label: "2 轮（快）" },
      { value: 3, label: "3 轮（推荐）" },
      { value: 5, label: "5 轮（更像，可能过拟合）" }
    ],
    defaultSteps: 3,
    resultSize: "约 4 GB"
  }
];
const modelId = ref<TrainModel["id"]>("voxcpm2");
const modelOf = (id?: string) => MODELS.find((m) => m.id === id) ?? MODELS[0];
const curModel = computed(() => modelOf(modelId.value));

const voxNodes = computed(() => {
  const pat = curModel.value.deployPattern;
  const deps = (depsQ.data.value?.items ?? []).filter(
    (d) => pat.test(d.model_name || "") && ["running", "deployed", "starting", "loading", "downloading", "deploying"].includes(d.status)
  );
  return (nodesQ.data.value?.items ?? [])
    .filter((n) => n.status === "running")
    .map((n) => ({ id: n.id, name: n.name, gpu: n.gpu_type, ready: deps.some((d) => d.node_id === n.id) }));
});

// ---------- 新建 ----------
const name = ref("");
const nodeId = ref("");
const language = ref("auto");
const wavB64 = ref("");
const wavSeconds = ref(0);
const wavTrimmed = ref(false);
const previewUrl = ref("");
const creating = ref(false);
const converting = ref(false);
const requestingMic = ref(false);
const recording = ref(false);
const recordSec = ref(0);
let audioSelection = 0;
let recorder: MediaRecorder | null = null;
let recTimer = 0;

watch(voxNodes, (list) => {
  if (!list.find((n) => n.id === nodeId.value)?.ready) nodeId.value = list.find((n) => n.ready)?.id ?? "";
});

function clearAudio() {
  audioSelection++;
  converting.value = false;
  wavB64.value = "";
  wavSeconds.value = 0;
  wavTrimmed.value = false;
  if (previewUrl.value) URL.revokeObjectURL(previewUrl.value);
  previewUrl.value = "";
  return audioSelection;
}

async function useBlob(blob: Blob, selection: number) {
  converting.value = true;
  try {
    const r = await blobToMonoWav(blob, 24000, MAX_SEC);
    if (selection !== audioSelection) return;
    if (r.seconds < 60) {
      ui.notify("error", "录音太短", "训练至少需要 1 分钟，建议 5～10 分钟清晰人声");
      return;
    }
    wavB64.value = bytesToBase64(r.wav);
    wavSeconds.value = Math.round(r.seconds);
    wavTrimmed.value = r.trimmed;
    previewUrl.value = URL.createObjectURL(new Blob([r.wav], { type: "audio/wav" }));
  } catch {
    if (selection === audioSelection) ui.notify("error", "无法读取该录音", "请换成 mp3、m4a、wav 或 ogg 格式");
  } finally {
    if (selection === audioSelection) converting.value = false;
  }
}

function onFile(e: Event) {
  const input = e.target as HTMLInputElement;
  const f = input.files?.[0];
  input.value = "";
  if (!f) return;
  const selection = clearAudio();
  if (f.size > 300 * 1024 * 1024) {
    ui.notify("error", "文件过大", "请选择 300 MB 以内的录音");
    return;
  }
  void useBlob(f, selection);
}

async function toggleRecord() {
  if (recording.value && recorder) {
    if (recorder.state === "recording") recorder.stop();
    return;
  }
  const selection = clearAudio();
  requestingMic.value = true;
  let stream: MediaStream | undefined;
  try {
    stream = await navigator.mediaDevices.getUserMedia({ audio: true });
    if (selection !== audioSelection) {
      stream.getTracks().forEach((t) => t.stop());
      return;
    }
    const current = new MediaRecorder(stream);
    const chunks: Blob[] = [];
    current.ondataavailable = (ev) => ev.data.size > 0 && chunks.push(ev.data);
    current.onstop = () => {
      current.stream.getTracks().forEach((t) => t.stop());
      window.clearInterval(recTimer);
      recording.value = false;
      recorder = null;
      if (selection === audioSelection) void useBlob(new Blob(chunks, { type: current.mimeType || "audio/webm" }), selection);
    };
    current.start(1000);
    recorder = current;
    recording.value = true;
    recordSec.value = 0;
    recTimer = window.setInterval(() => {
      recordSec.value++;
      if (recordSec.value >= MAX_SEC && current.state === "recording") current.stop();
    }, 1000);
  } catch {
    stream?.getTracks().forEach((t) => t.stop());
    if (selection === audioSelection) ui.notify("error", "无法使用麦克风", "请检查麦克风及浏览器录音权限");
  } finally {
    requestingMic.value = false;
  }
}

const canCreate = computed(() => name.value.trim() && nodeId.value && wavB64.value && !creating.value && voxNodes.value.find((n) => n.id === nodeId.value)?.ready);

async function create() {
  if (!canCreate.value) return;
  creating.value = true;
  try {
    const j = await apiFetch<Job>("/api/training/jobs", {
      method: "POST",
      body: { name: name.value.trim(), model: modelId.value, node_id: nodeId.value, audio_b64: wavB64.value, language: language.value },
      timeoutMs: 10 * 60 * 1000
    });
    ui.notify("success", "录音已上传", "正在显卡上切句并识别文字，约 1～3 分钟");
    name.value = "";
    clearAudio();
    selectedId.value = j.id;
    await qc.invalidateQueries({ queryKey: ["training-jobs"] });
  } catch (err) {
    ui.notify("error", "新建训练失败", err instanceof Error ? err.message : "");
  } finally {
    creating.value = false;
  }
}

// ---------- 任务详情 ----------
const selectedId = ref("");
watch(jobs, (list) => {
  if (!selectedId.value && list.length) selectedId.value = list[0].id;
});
const detailQ = useQuery({
  queryKey: computed(() => ["training-job", selectedId.value]),
  queryFn: () => apiFetch<Job>(`/api/training/jobs/${encodeURIComponent(selectedId.value)}`),
  enabled: computed(() => Boolean(selectedId.value)),
  refetchInterval: (q) => {
    const status = q.state.data?.status ?? jobs.value.find(item => item.id === q.queryKey[1])?.status;
    return status && ACTIVE.includes(status) ? 5000 : false;
  }
});
const job = computed(() => detailQ.data.value);

interface ReviewDraft {
  id: string;
  source: string;
  segments: Segment[];
  steps: number;
  saveServer: boolean;
  saveDrive: boolean;
  driveDataset: boolean;
}

const reviewDrafts = new Map<string, ReviewDraft>();
const review = shallowRef<ReviewDraft>();
function discardDraft(id: string) {
  reviewDrafts.delete(id);
  if (review.value?.id === id) review.value = undefined;
}
watch(jobs, (list) => {
  const pending = new Set(list.filter(j => j.status === "review").map(j => j.id));
  for (const id of reviewDrafts.keys()) {
    if (!pending.has(id)) discardDraft(id);
  }
});
function reviewRevision(j: Job): string {
  return JSON.stringify([j.created_at, j.updated_at, j.model, j.language, j.node_id, j.source_seconds, j.segment_count]);
}
const listedJob = computed(() => jobs.value.find(j => j.id === selectedId.value));
watch([selectedId, job, listedJob], ([id, j, listed]) => {
  if (j?.id !== id || j.status !== "review" || listed?.status !== "review") {
    if (j?.id === id && j.status !== "review") discardDraft(id);
    review.value = undefined;
    return;
  }
  const revision = reviewRevision(j);
  if (reviewRevision(listed) !== revision) {
    review.value = undefined;
    if (!detailQ.isFetching.value) void detailQ.refetch();
    if (!jobsQ.isFetching.value) void jobsQ.refetch();
    return;
  }
  // 旧任务没有独立的切句版本号，同一秒内重切也可能只有片段时间或原文发生变化。
  const source = revision + JSON.stringify(j.segments ?? []);
  let draft = reviewDrafts.get(id);
  if (!draft || draft.source !== source) {
    draft = reactive({
      id, source, segments: (j.segments ?? []).map(s => ({ ...s })),
      steps: modelOf(j.model).defaultSteps, saveServer: true, saveDrive: false, driveDataset: false
    });
    reviewDrafts.set(id, draft);
  }
  review.value = draft;
}, { immediate: true });
const edits = computed(() => review.value?.segments ?? []);
const usedCount = computed(() => edits.value.filter((s) => s.enabled && s.text.trim()).length);
const usedSeconds = computed(() => Math.round(edits.value.filter((s) => s.enabled && s.text.trim()).reduce((a, s) => a + (s.end - s.start), 0)));

const jobModel = computed(() => modelOf(job.value?.model));
const drive = ref<DriveStatus | null>(null);
const driveBusy = ref(false);
const starting = ref(false);

let driveRequest = 0;
watch([review, () => review.value?.saveDrive], ([draft]) => {
  driveRequest++;
  drive.value = null;
  driveBusy.value = false;
  if (draft?.saveDrive) void updateDrive("check");
});
onBeforeUnmount(() => { driveRequest++; });

async function updateDrive(action: "check" | "begin" | "finish") {
  const currentJob = job.value;
  if (!currentJob || review.value?.id !== currentJob.id || !review.value.saveDrive) return;
  const request = ++driveRequest;
  const path = `/api/training/nodes/${encodeURIComponent(currentJob.node_id)}/drive`;
  driveBusy.value = true;
  try {
    const result = action === "check"
      ? await apiFetch<DriveStatus>(path)
      : await apiFetch<DriveStatus>(`${path}/${action}`, { method: "POST", timeoutMs: 180000 });
    if (request !== driveRequest || !review.value?.saveDrive) return;
    drive.value = result;
    if (action === "begin" && result.auth_url) window.open(result.auth_url, "_blank", "noopener");
    if (action === "finish" && result.mounted) {
      ui.notify("success", "谷歌云盘已挂载", "训练结果会同时保存到「我的云端硬盘/星穹训练」");
    }
  } catch (err) {
    if (request === driveRequest && review.value?.saveDrive) {
      ui.notify("error", action === "check" ? "查询云盘状态失败" : "挂载谷歌云盘失败", err instanceof Error ? err.message : "");
    }
  } finally {
    if (request === driveRequest) driveBusy.value = false;
  }
}

async function start() {
  const draft = review.value;
  if (!draft || draft.id !== selectedId.value || starting.value) return;
  starting.value = true;
  try {
    await apiFetch(`/api/training/jobs/${encodeURIComponent(draft.id)}/start`, {
      method: "POST",
      body: {
        segments: draft.segments.map((s) => ({ idx: s.idx, text: s.text, enabled: s.enabled })),
        steps: draft.steps,
        save_server: draft.saveServer,
        save_drive: draft.saveDrive,
        drive_dataset: draft.saveDrive && draft.driveDataset
      },
      timeoutMs: 16 * 60 * 1000
    });
    if (reviewDrafts.get(draft.id) === draft) discardDraft(draft.id);
    ui.notify("success", "已开始训练", "训练在显卡上独立运行，关掉页面也不会中断");
    await refreshAll();
  } catch (err) {
    ui.notify("error", "开始训练失败", err instanceof Error ? err.message : "");
  } finally {
    starting.value = false;
  }
}

async function refreshAll() {
  await Promise.all([qc.invalidateQueries({ queryKey: ["training-jobs"] }), qc.invalidateQueries({ queryKey: ["training-job"] })]);
}

type JobAction = "cancel" | "delete";
const pendingAction = ref<JobAction>();
let confirmationTimer: number | undefined;

function clearConfirmation() {
  window.clearTimeout(confirmationTimer);
  pendingAction.value = undefined;
}

watch(selectedId, clearConfirmation, { flush: "sync" });
onBeforeUnmount(clearConfirmation);

function confirmAction(action: JobAction) {
  const confirmed = pendingAction.value === action;
  clearConfirmation();
  if (!confirmed) {
    pendingAction.value = action;
    confirmationTimer = window.setTimeout(clearConfirmation, 4000);
  }
  return confirmed;
}

async function cancelJob() {
  const id = job.value?.id;
  if (!id || id !== selectedId.value || !confirmAction("cancel")) return;
  try {
    await apiFetch(`/api/training/jobs/${encodeURIComponent(id)}/cancel`, { method: "POST" });
    await refreshAll();
  } catch (err) {
    ui.notify("error", "停止失败", err instanceof Error ? err.message : "");
  }
}

async function deleteJob() {
  const id = job.value?.id;
  if (!id || id !== selectedId.value || !confirmAction("delete")) return;
  try {
    await apiFetch(`/api/training/jobs/${encodeURIComponent(id)}`, { method: "DELETE", timeoutMs: 120000 });
    discardDraft(id);
    if (selectedId.value === id) selectedId.value = "";
    await refreshAll();
  } catch (err) {
    ui.notify("error", "删除失败", err instanceof Error ? err.message : "");
  }
}

// ---------- 试听 ----------
const playing = ref("");
interface AudioPreview {
  controller: AbortController;
  player?: HTMLAudioElement;
  url?: string;
}
let preview: AudioPreview | undefined;

function stopPreview() {
  const current = preview;
  preview = undefined;
  playing.value = "";
  if (!current) return;
  current.controller.abort();
  if (current.player) {
    current.player.onended = null;
    current.player.onerror = null;
    current.player.pause();
    current.player.removeAttribute("src");
    current.player.load();
  }
  if (current.url) URL.revokeObjectURL(current.url);
}

watch(selectedId, stopPreview, { flush: "sync" });

async function play(jobId: string, part: number | "sample") {
  if (jobId !== selectedId.value) return;
  const key = `${jobId}:${part}`;
  if (playing.value === key) {
    stopPreview();
    return;
  }
  stopPreview();
  const current: AudioPreview = { controller: new AbortController() };
  preview = current;
  playing.value = key;
  try {
    const suffix = part === "sample" ? "sample" : `segments/${part}/audio`;
    const res = await apiFetch<{ audio_b64: string }>(`/api/training/jobs/${encodeURIComponent(jobId)}/${suffix}`, {
      signal: current.controller.signal
    });
    if (preview !== current) return;
    current.url = base64ToBlobUrl(res.audio_b64);
    const audio = new Audio(current.url);
    current.player = audio;
    audio.onended = () => { if (preview === current) stopPreview(); };
    audio.onerror = () => {
      if (preview !== current) return;
      stopPreview();
      ui.notify("error", "试听失败", "浏览器无法播放这段音频。");
    };
    await audio.play();
  } catch (err) {
    if (preview !== current) return;
    stopPreview();
    ui.notify("error", "试听失败", err instanceof Error ? err.message : "");
  }
}

const downloadingJobs = ref(new Set<string>());

async function downloadLora() {
  const selected = job.value;
  if (!selected || downloadingJobs.value.has(selected.id)) return;
  const { id, name, model, lora_bytes: expectedBytes } = selected;
  downloadingJobs.value.add(id);
  try {
    const res = await fetch(resolveApiUrl(`/api/training/jobs/${encodeURIComponent(id)}/lora`), {
      headers: { Authorization: `Bearer ${getStoredToken()}` }
    });
    if (!res.ok) {
      const detail = await res.json().catch(() => null);
      throw new Error(translateHttpError(res.status, detail));
    }
    const blob = await res.blob();
    if (blob.size === 0) throw new Error("下载内容为空，请刷新任务后重试。");
    if (expectedBytes > 0 && blob.size !== expectedBytes) {
      throw new Error("下载文件大小与归档记录不符，请刷新任务后重试。");
    }
    triggerBlobDownload(blob, `${name}-${model}.safetensors`, 10000);
  } catch (err) {
    ui.notify("error", `下载「${name}」训练结果失败`, translateNetworkError(err));
  } finally {
    downloadingJobs.value.delete(id);
  }
}

onBeforeUnmount(() => {
  stopPreview();
  clearAudio();
  if (recorder?.state === "recording") recorder.stop();
  recorder?.stream.getTracks().forEach((t) => t.stop());
  window.clearInterval(recTimer);
});

const statusText: Record<string, string> = {
  preparing: "整理录音中",
  review: "待检查文字",
  training: "训练中",
  saving: "保存中",
  done: "已完成",
  failed: "失败",
  cancelled: "已停止"
};
// 旧版只存云盘时，即使没有收到保存路径也可能已经标为 done。
const driveUnconfirmed = (j: Job) => j.status === "done" && j.save_drive && !j.save_server && !j.drive_path?.trim();
const statusLabel = (j: Job) => driveUnconfirmed(j) ? "云盘保存未确认" : statusText[j.status] || j.status;
function statusClass(j: Job) {
  if (driveUnconfirmed(j)) return "text-amber-700 dark:text-amber-300";
  if (j.status === "done") return "text-emerald-700 dark:text-emerald-300";
  if (j.status === "failed") return "text-rose-700 dark:text-rose-300";
  return ACTIVE.includes(j.status) ? "text-nexus-accent" : "text-nexus-muted";
}
const jobMessage = computed(() => {
  const j = job.value;
  if (!j || !driveUnconfirmed(j)) return j?.message;
  // 去掉旧版拼接的成功前缀，保留括号里的云盘错误、试听提示等原始说明。
  return j.message?.trim().replace(/^已完成(?:；已存到谷歌云盘：\s*)?/, "").replace(/^（([\s\S]+)）$/, "$1");
});
// 导出前就会分配音色编号，只有服务器归档完成后才能据此提供使用入口。
const hasServerVoice = computed(() => {
  const j = job.value;
  return j?.status === "done" && j.save_server && Boolean(j.voice_id?.trim());
});
const fmtSec = (s: number) => (s >= 60 ? `${Math.floor(s / 60)} 分 ${Math.round(s % 60)} 秒` : `${Math.round(s)} 秒`);
const progressPct = computed(() => (job.value && job.value.progress_total ? Math.min(100, Math.round((job.value.progress_step / job.value.progress_total) * 100)) : 0));
</script>

<template>
  <div class="training space-y-4 text-sm">
    <section class="nexus-card space-y-5 rounded-2xl p-4 sm:p-5">
      <header class="flex items-center gap-3 border-b border-nexus-border pb-4">
        <ModelMark kind="audio" class="h-10 w-10" />
        <div>
          <h2 class="text-lg font-semibold text-nexus-text">新建专属音色训练</h2>
          <p class="mt-0.5 text-xs leading-relaxed text-nexus-muted">
            选择模型并上传录音，逐句校对后开始训练。音色可保存到服务器或谷歌云盘。
          </p>
        </div>
      </header>
      <div class="training-models grid gap-2 md:grid-cols-3 md:gap-3" role="group" aria-label="训练模型">
        <button
          v-for="m in MODELS"
          :key="m.id"
          type="button"
          :aria-pressed="modelId === m.id"
          class="flex min-w-0 flex-col gap-2 rounded-xl border p-3 text-left sm:p-4"
          :class="modelId === m.id ? 'border-nexus-accent bg-nexus-accent-soft' : 'border-nexus-border hover:bg-nexus-elevated/60'"
          @click="modelId = m.id"
        >
          <span class="flex w-full flex-wrap items-center gap-2 font-semibold text-nexus-text">
            <CheckCircle2 v-if="modelId === m.id" class="h-4 w-4 text-nexus-accent" />
            <Circle v-else class="h-4 w-4 text-nexus-muted" />
            {{ m.label }}
            <span class="memory-requirement nexus-display ml-auto rounded-md border border-nexus-border bg-nexus-surface px-1.5 py-0.5 text-xs font-medium text-nexus-secondary">显存 ≥ {{ m.vram }} GB</span>
          </span>
          <span class="text-xs leading-relaxed text-nexus-secondary">{{ m.desc }}</span>
        </button>
      </div>
      <div class="training-inputs grid gap-4 border-t border-nexus-border pt-4 md:grid-cols-[1fr_1.5fr_1fr]">
        <label class="min-w-0 space-y-1.5">
          <span class="text-xs font-medium text-nexus-secondary">音色名</span>
          <input v-model="name" maxlength="40" class="nexus-input" placeholder="例如：我的声音" />
          <span class="block text-xs text-nexus-muted">训练完成后用于语音接口的 voice 参数</span>
        </label>
        <div class="min-w-0 space-y-1.5">
          <label for="training-gpu" class="text-xs font-medium text-nexus-secondary">在哪张卡上训练</label>
          <select id="training-gpu" v-model="nodeId" class="nexus-select">
            <option value="" disabled>选择显卡</option>
            <option v-for="n in voxNodes" :key="n.id" :value="n.id" :disabled="!n.ready">
              {{ n.name }} · {{ n.gpu }}{{ n.ready ? "" : `（未部署 ${curModel.deployHint}）` }}
            </option>
          </select>
          <button v-if="voxNodes.length && !voxNodes.some((n) => n.ready)" type="button" class="text-xs text-nexus-accent hover:underline" @click="router.push('/recipes')">
            先去部署 {{ curModel.deployHint }} →
          </button>
          <span v-if="!voxNodes.length" class="text-xs text-nexus-muted">没有运行中的显卡，请先抢卡</span>
          <span v-else-if="voxNodes.some((n) => n.ready)" class="block text-xs text-nexus-muted">
            需先部署 {{ curModel.deployHint }}，剩余显存 ≥ {{ curModel.vram }} GB
          </span>
        </div>
        <label class="min-w-0 space-y-1.5">
          <span class="text-xs font-medium text-nexus-secondary">录音语言</span>
          <select v-model="language" class="nexus-select">
            <option value="auto">自动识别</option>
            <option value="zh">普通话</option>
            <option value="yue">粤语</option>
            <option value="en">英语</option>
            <option value="ja">日语</option>
            <option value="ko">韩语</option>
          </select>
        </label>
      </div>
      <div class="recording-box flex flex-wrap items-center justify-between gap-3 rounded-xl border border-dashed border-nexus-border-strong bg-nexus-bg p-4 sm:p-5">
        <div class="min-w-0 flex-auto sm:flex-1 sm:basis-80">
          <p class="flex items-center gap-2 font-semibold text-nexus-text">
            <Mic class="h-4 w-4 text-nexus-accent" aria-hidden="true" />准备 5～10 分钟录音
          </p>
          <p class="mt-1 text-xs leading-relaxed text-nexus-muted">
            仅可使用你本人或已获授权的声音。请在安静环境下单人自然说话，避免背景音乐。
          </p>
        </div>
        <div class="flex flex-wrap items-center gap-2">
          <label class="nexus-btn-secondary relative min-h-11 focus-within:ring-2 focus-within:ring-nexus-accent sm:min-h-9" :class="creating || recording ? 'cursor-not-allowed opacity-50' : 'cursor-pointer'">
            <Upload class="h-3.5 w-3.5" />选择录音文件
            <input type="file" accept="audio/*,.wav,.mp3,.m4a,.ogg,.webm,.flac" class="sr-only" :disabled="creating || recording" @change="onFile" />
          </label>
          <button type="button" class="nexus-btn-secondary min-h-11 sm:min-h-9" :disabled="creating || requestingMic" :class="recording ? 'border-rose-500/50 text-rose-600' : ''" @click="toggleRecord">
            <component :is="recording ? Square : Mic" class="h-3.5 w-3.5" />{{ requestingMic ? "正在打开麦克风…" : recording ? `停止录音（${fmtSec(recordSec)}）` : "现场录音" }}
          </button>
          <span v-if="converting" class="text-xs text-nexus-muted">正在转换录音…</span>
          <span v-else-if="wavSeconds" role="status" class="text-xs text-emerald-700 dark:text-emerald-300">已就绪 {{ fmtSec(wavSeconds) }}{{ wavTrimmed ? "（超过 15 分钟，已截取前 15 分钟）" : "" }}</span>
        </div>
        <audio v-if="previewUrl" :src="previewUrl" controls class="h-9 w-full min-w-0" />
      </div>
      <div class="flex flex-wrap items-center justify-between gap-3">
        <p class="text-xs text-nexus-muted">显卡会自动切分短句并识别文字，下一步可逐句试听和修改。</p>
        <button type="button" class="nexus-btn-primary min-h-11 w-full sm:min-h-9 sm:w-auto" :disabled="!canCreate" @click="create">
          <Loader2 v-if="creating" class="h-4 w-4 animate-spin" /><Upload v-else class="h-4 w-4" />
          {{ creating ? "上传中…" : "上传并整理录音" }}
        </button>
      </div>
    </section>

    <div class="grid grid-cols-1 items-start gap-4" :class="{ 'lg:grid-cols-[18rem_minmax(0,1fr)]': selectedId || jobs.length }">
      <aside class="nexus-card min-w-0 space-y-2 p-4">
        <div class="flex items-center justify-between">
          <h2 class="flex items-center gap-2 text-base font-semibold text-nexus-text">
            训练任务
            <span v-if="jobsQ.data.value" aria-hidden="true" class="nexus-display rounded-md bg-nexus-elevated px-2 text-xs text-nexus-secondary">{{ jobs.length }}</span>
          </h2>
          <button type="button" class="nexus-btn-secondary min-h-11 min-w-11 px-2 py-1 sm:min-h-8 sm:min-w-8" title="刷新" aria-label="刷新" @click="refreshAll"><RefreshCw class="h-3.5 w-3.5" /></button>
        </div>
        <QueryErrorBanner
          v-if="jobsQ.isError.value"
          :title="jobsQ.data.value ? '训练任务列表刷新失败，当前显示上次记录' : '训练任务列表读取失败'"
          :message="jobsQ.error.value?.message"
          :retrying="jobsQ.isFetching.value"
          @retry="jobsQ.refetch()"
        />
        <p v-else-if="jobsQ.isLoading.value" class="text-xs text-nexus-muted">正在读取训练任务…</p>
        <p v-else-if="!jobs.length" class="border-t border-nexus-border py-6 text-center text-sm text-nexus-muted">还没有训练任务。</p>
        <button
          v-for="j in jobs"
          :key="j.id"
          type="button"
          class="training-job w-full rounded-xl border px-3 py-3 text-left"
          :aria-pressed="j.id === selectedId"
          :class="j.id === selectedId ? 'border-nexus-accent/60 bg-nexus-accent-soft' : 'border-nexus-border hover:bg-nexus-elevated/60'"
          @click="selectedId = j.id"
        >
          <div class="flex items-center justify-between gap-2">
            <span class="truncate font-medium text-nexus-text">{{ j.name }}</span>
            <span class="shrink-0 text-xs" :class="statusClass(j)">{{ statusLabel(j) }}</span>
          </div>
          <div class="mt-1 truncate text-xs text-nexus-muted">{{ modelOf(j.model).label.replace("（推荐）", "") }} · {{ j.node_name || j.node_id }} · {{ fmtSec(j.source_seconds) }}</div>
          <div v-if="j.status === 'training' && j.progress_total" class="mt-2 h-1.5 overflow-hidden rounded bg-nexus-elevated">
            <div class="h-full rounded-full bg-nexus-accent" :style="{ width: `${Math.round((j.progress_step / j.progress_total) * 100)}%` }" />
          </div>
        </button>
      </aside>

      <section v-if="job" class="training-detail nexus-card min-w-0 space-y-4 break-words rounded-2xl p-4 sm:p-5">
        <QueryErrorBanner
          v-if="detailQ.isError.value"
          title="训练任务详情刷新失败，当前显示上次进度"
          :message="detailQ.error.value?.message"
          :retrying="detailQ.isFetching.value"
          @retry="detailQ.refetch()"
        />
        <div class="flex flex-wrap items-start justify-between gap-2">
          <div>
            <h2 class="text-base font-semibold text-nexus-text">{{ job.name }}</h2>
            <p class="text-xs text-nexus-muted">{{ jobModel.label }} · {{ job.node_name || job.node_id }} · 录音 {{ fmtSec(job.source_seconds) }} · {{ job.segment_count }} 句</p>
          </div>
          <span class="status-label inline-flex items-center gap-1.5 text-sm font-medium" :class="statusClass(job)">{{ statusLabel(job) }}</span>
        </div>
        <p v-if="driveUnconfirmed(job)" role="alert" class="rounded-lg border border-amber-500/30 bg-amber-500/5 p-3 text-sm text-amber-800 dark:text-amber-200">
          未确认谷歌云盘的保存位置。请先核对云盘和训练显卡上的文件，再删除任务。
        </p>
        <p v-if="jobMessage" class="text-nexus-text">{{ jobMessage }}</p>
        <p v-if="job.error" class="whitespace-pre-wrap rounded-lg border border-rose-500/30 bg-rose-500/5 p-2 text-xs text-rose-700 dark:text-rose-300">{{ job.error }}</p>

        <div v-if="job.status === 'preparing' || job.status === 'saving'" class="flex items-center gap-2 text-nexus-muted">
          <Loader2 class="h-4 w-4 animate-spin" />请稍候，页面会自动刷新
        </div>

        <p v-if="job.status === 'review' && listedJob?.status === 'review' && !review" class="text-xs text-nexus-muted">
          正在核对最新录音和切句…
        </p>
        <template v-if="job.status === 'review' && review">
          <div class="flex flex-wrap items-center justify-between gap-2 text-xs text-nexus-muted">
            <span>已选 {{ usedCount }} 句，共 {{ fmtSec(usedSeconds) }}。听一下每句，把识别错的字改对；有杂音、多人说话或读错的句子取消勾选。</span>
          </div>
          <div class="segment-list max-h-[28rem] space-y-1.5 overflow-y-auto pr-1">
            <div v-for="s in edits" :key="s.idx" class="flex items-center gap-2 rounded-lg border border-nexus-border px-2 py-1.5" :class="s.enabled ? '' : 'opacity-50'">
              <input v-model="s.enabled" type="checkbox" class="h-4 w-4 shrink-0" :title="s.enabled ? '取消勾选则不参与训练' : '勾选参与训练'" />
              <button type="button" class="nexus-btn-secondary shrink-0 px-1.5 py-1"
                :aria-label="playing === `${job.id}:${s.idx}` ? '暂停试听' : '试听此句'" @click="play(job.id, s.idx)">
                <component :is="playing === `${job.id}:${s.idx}` ? Pause : Play" class="h-3 w-3" />
              </button>
              <span class="nexus-display w-10 shrink-0 text-xs text-nexus-muted">{{ (s.end - s.start).toFixed(1) }}s</span>
              <input v-model="s.text" maxlength="300" class="nexus-input min-w-0 flex-1 py-1 text-xs" />
            </div>
          </div>

          <div class="grid gap-4 rounded-xl border border-nexus-border bg-nexus-bg p-4 md:grid-cols-2">
            <label class="space-y-1">
              <span class="text-xs text-nexus-muted">{{ jobModel.stepsLabel }}（越多越像，也越久）</span>
              <select v-model.number="review.steps" class="nexus-select">
                <option v-for="o in jobModel.stepOptions" :key="o.value" :value="o.value">{{ o.label }}</option>
              </select>
              <span class="text-[11px] text-nexus-muted">时间按 G4 显卡估算，训练期间按显卡正常计费</span>
            </label>
            <div class="space-y-1.5">
              <span class="text-xs text-nexus-muted">训练结果保存到</span>
              <label class="flex items-center gap-2"><input v-model="review.saveServer" type="checkbox" class="h-4 w-4" />服务器（登记为「我的音色」，任何卡部署 {{ jobModel.deployHint }} 都能用；{{ jobModel.resultSize }}）</label>
              <label class="flex items-center gap-2"><input v-model="review.saveDrive" type="checkbox" class="h-4 w-4" /><Cloud class="h-3.5 w-3.5" />该账号的谷歌云盘</label>
              <div v-if="review.saveDrive" class="ml-6 space-y-1.5 text-xs">
                <div v-if="driveBusy" class="flex items-center gap-1 text-nexus-muted"><Loader2 class="h-3 w-3 animate-spin" />处理中…</div>
                <template v-else-if="drive?.mounted">
                  <div class="flex items-center gap-1 text-emerald-600"><CheckCircle2 class="h-3.5 w-3.5" />云盘已挂载，会保存到「我的云端硬盘/星穹训练」</div>
                  <label class="flex items-center gap-2"><input v-model="review.driveDataset" type="checkbox" class="h-3.5 w-3.5" />同时保存切好的录音和文字（训练数据）</label>
                </template>
                <template v-else-if="drive?.pending">
                  <p class="text-nexus-muted">已打开谷歌授权页（没弹出就<a :href="drive.auth_url" target="_blank" rel="noopener" class="text-nexus-accent underline">点这里</a>），登录这个账号并点「允许」，然后：</p>
                  <button type="button" class="nexus-btn-primary px-2 py-1" @click="updateDrive('finish')">我已授权</button>
                </template>
                <template v-else>
                  <p class="text-nexus-muted">{{ drive?.message || "挂载前需要完成该账号的谷歌授权。" }}</p>
                  <div class="flex flex-wrap gap-2">
                    <button type="button" class="nexus-btn-secondary px-2 py-1" @click="updateDrive('begin')"><Cloud class="h-3.5 w-3.5" />挂载谷歌云盘</button>
                    <button type="button" class="nexus-btn-secondary px-2 py-1" @click="updateDrive('check')"><RefreshCw class="h-3.5 w-3.5" />重新查询云盘状态</button>
                  </div>
                </template>
              </div>
            </div>
          </div>
          <div class="flex justify-end gap-2">
            <button type="button" class="nexus-btn-secondary py-1.5" @click="deleteJob">
              <Trash2 class="h-3.5 w-3.5" />{{ pendingAction === "delete" ? "再点一次删除" : "删除任务" }}
            </button>
            <button type="button" class="nexus-btn-primary py-1.5" :disabled="starting || usedCount < 10 || (!review.saveServer && !review.saveDrive) || (review.saveDrive && !drive?.mounted)" @click="start">
              <Loader2 v-if="starting" class="h-3.5 w-3.5 animate-spin" />{{ starting ? "启动中（首次需下载训练代码）…" : "开始训练" }}
            </button>
          </div>
        </template>

        <template v-if="job.status === 'training'">
          <div class="space-y-1">
            <div class="flex justify-between text-xs text-nexus-muted">
              <span>第 {{ job.progress_step }} / {{ job.progress_total }} 步</span>
              <span v-if="job.loss">损失 {{ job.loss.toFixed(3) }}</span>
            </div>
            <div role="progressbar" aria-label="训练进度" :aria-valuenow="progressPct" class="h-2 overflow-hidden rounded-full bg-nexus-elevated"><div class="h-full rounded-full bg-nexus-accent motion-safe:transition-all" :style="{ width: `${progressPct}%` }" /></div>
          </div>
          <p v-if="!job.progress_step" class="text-xs text-nexus-muted">首次训练需要下载官方训练代码{{ job.model === "qwen3tts" ? "和约 5 GB 基础模型" : job.model === "omnivoice" ? "和录音编码模型" : "" }}，进度会在几分钟后开始走。</p>
          <p class="text-xs text-nexus-muted">训练在显卡上独立运行，关掉页面或重启服务都不会中断。请保持这张卡在线。</p>
          <div class="flex justify-end">
            <button type="button" class="nexus-btn-secondary py-1.5" :class="pendingAction === 'cancel' ? 'border-rose-500/50 text-rose-600' : ''" @click="cancelJob">
              <XCircle class="h-3.5 w-3.5" />{{ pendingAction === "cancel" ? "再点一次停止" : "停止训练" }}
            </button>
          </div>
        </template>

        <template v-if="job.status === 'done'">
          <div v-if="job.has_sample || hasServerVoice" class="flex flex-wrap gap-2">
            <button v-if="job.has_sample" type="button" class="nexus-btn-primary py-1.5" @click="play(job.id, 'sample')">
              <component :is="playing === `${job.id}:sample` ? Pause : Play" class="h-3.5 w-3.5" />试听训练效果
            </button>
            <button v-if="hasServerVoice" type="button" class="nexus-btn-secondary py-1.5" :disabled="downloadingJobs.has(job.id)" @click="downloadLora">
              <component :is="downloadingJobs.has(job.id) ? Loader2 : Download" class="h-3.5 w-3.5" :class="{ 'animate-spin': downloadingJobs.has(job.id) }" />
              {{ downloadingJobs.has(job.id) ? "正在下载" : "下载训练结果" }}（{{ job.lora_bytes > 1073741824 ? (job.lora_bytes / 1073741824).toFixed(1) + " GB" : (job.lora_bytes / 1048576).toFixed(0) + " MB" }}）
            </button>
            <button v-if="hasServerVoice" type="button" class="nexus-btn-secondary py-1.5" @click="router.push('/playground')">去试验场使用</button>
          </div>
          <p v-if="hasServerVoice" class="text-xs text-nexus-muted">
            调用 {{ jobModel.deployHint }} 的 /v1/audio/speech 时把 voice 设为「{{ job.name }}」即可。换别的卡部署同一模型也能用，首次调用会自动把训练结果传到那张卡{{ job.model === "qwen3tts" ? "（约 4 GB，需要约 10 分钟，期间接口会提示稍后重试）" : "" }}。
          </p>
        </template>

        <p v-if="(job.status === 'done' || job.status === 'failed') && job.drive_path?.trim()" class="text-xs text-nexus-muted">谷歌云盘位置：{{ job.drive_path }}</p>
        <div v-if="['done', 'failed', 'cancelled'].includes(job.status)" class="flex justify-end">
          <button type="button" class="nexus-btn-secondary py-1.5" @click="deleteJob">
            <Trash2 class="h-3.5 w-3.5" />{{ pendingAction === "delete" ? "再点一次删除" : hasServerVoice ? "删除任务（音色保留）" : "删除任务" }}
          </button>
        </div>
      </section>
      <QueryErrorBanner
        v-else-if="selectedId && detailQ.isError.value"
        title="训练任务详情读取失败"
        :message="detailQ.error.value?.message"
        :retrying="detailQ.isFetching.value"
        @retry="detailQ.refetch()"
      />
      <section v-else-if="selectedId || jobs.length" class="rounded-2xl border border-dashed border-nexus-border p-8 text-center text-nexus-muted">
        {{ selectedId ? "正在读取任务详情…" : "选择任务查看详情" }}
      </section>
    </div>
  </div>
</template>

<style scoped>
.training header p, .training-models button > span:last-child { text-wrap: pretty; }
.training-models button { transition: background-color var(--nexus-speed), border-color var(--nexus-speed); }
.training-models [aria-pressed="true"] { box-shadow: inset 0 0 0 1px var(--nexus-accent); }
.training-models [aria-pressed="true"] .memory-requirement { color: var(--nexus-accent); }
@media (min-width: 768px) and (max-width: 1023px) {
  .training-models .memory-requirement { margin-left: 1.5rem; }
}
.training-inputs :is(input, select) { font-size: inherit; }
.recording-box:focus-within { border-color: var(--nexus-accent); }
.training-job[aria-pressed="true"] { box-shadow: inset 3px 0 var(--nexus-accent); }
.status-label::before { content: ""; width: .45rem; height: .45rem; background: currentColor; border-radius: 50%; }
.segment-list > div:focus-within { border-color: var(--nexus-accent); }
.segment-list input[type="checkbox"] { accent-color: var(--nexus-accent); }
@media (max-width: 639px) {
  .recording-box > div:last-of-type { width: 100%; }
  .recording-box :is(button, label) { flex: 1 1 auto; }
  .segment-list > div { gap: .375rem; padding-inline: .375rem; }
  .segment-list button { min-width: 44px; }
  .training-detail :is(button, label:has(input[type="checkbox"])) { min-height: 44px; }
}
</style>
