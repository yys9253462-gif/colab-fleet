<script setup lang="ts">
import { deploymentListQuery } from "@/shared/api/deploymentList";
// 模型训练：上传 5～10 分钟录音 → 显卡上自动切句与识别文字 → 检查修改 → VoxCPM2 LoRA 训练 → 保存到服务器 / 谷歌云盘。
import { computed, onBeforeUnmount, reactive, ref, shallowRef, watch } from "vue";
import { useRouter } from "vue-router";
import { useQuery, useQueryClient } from "@tanstack/vue-query";
import {
  ArrowDown, AudioLines, CheckCircle2, Circle, Cloud, Cpu, Download, FileAudio,
  FolderCheck, Headphones, ListChecks, Loader2, Mic, Pause, Play, RefreshCw,
  SlidersHorizontal, Square, Trash2, Upload, XCircle
} from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import { useDraftStore } from "@/shared/stores/draftStore";
import { safeHref } from "@/shared/utils/safeUrl";
import { archiveName, progressPercent, voiceNameError, selectWeightTarget, writeWeights } from "./trainingFiles";
import { ApiError, apiFetch, getStoredToken, resolveApiUrl, handleUnauthorizedResponse } from "@/shared/api/client";
import { triggerBlobDownload } from "@/shared/utils/download";
import { translateHttpError, translateNetworkError } from "@/shared/utils/friendlyErrors";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatNodeLabel } from "@/shared/utils/format";
import { trainingAvailability } from "./trainingAvailability";
import TrainingOverview from "./TrainingOverview.vue";
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
import { AudioPrepError, base64ToBlobUrl, blobToMonoWav, wavToBase64 } from "./audioPrep";

type Job = components["schemas"]["Job"];
type Segment = components["schemas"]["Segment"];
type DriveStatus = components["schemas"]["DriveStatus"];
type ListNodesOutputBody = components["schemas"]["ListNodesOutputBody"];

const ui = useUiStore();
const router = useRouter();
const drafts = useDraftStore();

const qc = useQueryClient();
const MAX_SEC = 15 * 60;
const ACTIVE = ["preparing", "training", "saving"];

const nodesQ = useQuery({ queryKey: ["pool-nodes"], queryFn: () => apiFetch<ListNodesOutputBody>("/api/pool/nodes") });
const depsQ = useQuery(deploymentListQuery({ status: "active", limit: 200 }));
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
    deployPattern: /qwen3-tts-12hz-1\.7b-(?:customvoice|voicedesign)/i,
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
  const deployments = depsQ.data.value?.items ?? [];
  const depsReady = Boolean(depsQ.data.value && !depsQ.isError.value);
  const jobsReady = Boolean(jobsQ.data.value && !jobsQ.isError.value);
  const nodesReady = !nodesQ.isError.value;
  return (nodesQ.data.value?.items ?? [])
    .filter((n) => n.status === "running" || n.status === "warm")
    .map((n) => ({
      id: n.id,
      name: n.name,
      gpu: n.gpu_type,
      mode: n.mode,
      ...(!nodesReady
        ? { ready: false, reason: "显卡状态待核对" }
        : !depsReady
        ? { ready: false, reason: "部署状态待核对" }
        : !jobsReady
        ? { ready: false, reason: "任务占用待核对" }
        : trainingAvailability(n, deployments, jobs.value, curModel.value.deployPattern))
    }));
});

/** 统一使用全站同源节点唯一匿名标签（按 mode:id 稳定编号），杜绝录屏隐私开启时不同同型显卡渲染成完全相同文案 */
function formatTrainingNodeOptionText(node: {
  id: string;
  mode?: string;
  name: string;
  gpu: string;
  ready: boolean;
  reason?: string;
}): string {
  const label = formatNodeLabel(
    { id: node.id, mode: node.mode, name: node.name, gpu_type: node.gpu },
    ui.privacyMask
  );
  const base = ui.privacyMask ? label : `${label} · ${node.gpu}`;
  return node.ready ? base : `${base}（${node.reason || "未部署 " + curModel.value.deployHint}）`;
}

/** 训练历史列表与详情页复用显卡池同源匿名节点编号，跨页、排序与刷新均保持唯一可核对身份 */
function formatTrainingJobNode(target: Pick<Job, "node_id" | "node_name">): string {
  const host = (nodesQ.data.value?.items ?? []).find((n) => n.id === target.node_id);
  return formatNodeLabel(
    {
      id: target.node_id || "",
      mode: host?.mode,
      name: target.node_name || host?.name || target.node_id || "未知节点",
      gpu_type: host?.gpu_type || ""
    },
    ui.privacyMask
  );
}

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
let isUnmounted = false;
let createAbortCtrl: AbortController | null = null;
const downloadControllers = new Map<string, AbortController>();

watch(voxNodes, (list) => {
  if (!list.find((n) => n.id === nodeId.value)?.ready) nodeId.value = list.find((n) => n.ready)?.id ?? "";
}, { immediate: true });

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
    const wav = new Blob([r.wav], { type: "audio/wav" });
    const encoded = await wavToBase64(wav);
    if (selection !== audioSelection) return;
    wavB64.value = encoded;
    wavSeconds.value = Math.round(r.seconds);
    wavTrimmed.value = r.trimmed;
    previewUrl.value = URL.createObjectURL(wav);
  } catch (err) {
    if (selection === audioSelection) {
      const detail = err instanceof AudioPrepError
        ? err.message
        : "请换成 mp3、m4a、wav 或 ogg 格式（压缩音频建议 32 MB / 30 分钟以内，PCM WAV 最高支持 300 MB 流式切片）";
      ui.notify("error", "无法读取该录音", detail);
    }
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
    ui.notify("error", "文件过大", "请选择 300 MB 以内的录音，较长的录音可先转成单声道或 MP3");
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
    current.onerror = () => {
      current.onstop = null;
      current.stream.getTracks().forEach(t => t.stop());
      if (recorder !== current) return;
      window.clearInterval(recTimer);
      recording.value = false;
      recorder = null;
      if (selection === audioSelection) ui.notify("error", "录音中断，请重新录制");
    };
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

const nameProblem = computed(() => voiceNameError(name.value));
const canCreate = computed(() => !converting.value && !nameProblem.value && name.value.trim() && nodeId.value && wavB64.value && !creating.value && voxNodes.value.find((n) => n.id === nodeId.value)?.ready);

function cancelCreate() {
  if (createAbortCtrl) {
    createAbortCtrl.abort();
    createAbortCtrl = null;
  }
}

async function create() {
  if (!canCreate.value) return;
  creating.value = true;
  const controller = new AbortController();
  createAbortCtrl = controller;
  try {
    const j = await apiFetch<Job>("/api/training/jobs", {
      method: "POST",
      body: { name: name.value.trim(), model: modelId.value, node_id: nodeId.value, audio_b64: wavB64.value, language: language.value },
      timeoutMs: 10 * 60 * 1000,
      signal: controller.signal
    });
    if (isUnmounted || controller.signal.aborted) return;
    ui.notify("success", "录音已上传", "正在显卡上切句并识别文字，约 1～3 分钟");
    name.value = "";
    clearAudio();
    selectedId.value = j.id;
    await qc.invalidateQueries({ queryKey: ["training-jobs"] });
  } catch (err) {
    if (isUnmounted) return;
    if (controller.signal.aborted || (err instanceof DOMException && err.name === "AbortError")) {
      ui.notify("info", "已取消本次录音上传");
      return;
    }
    ui.notify("error", "新建训练失败", err instanceof Error ? err.message : "");
  } finally {
    if (createAbortCtrl === controller) createAbortCtrl = null;
    creating.value = false;
  }
}

// ---------- 任务详情 ----------
const selectedId = ref("");
watch(jobs, (list) => {
  if (!selectedId.value && list.length) selectedId.value = list[0].id;
}, { immediate: true });
const detailQ = useQuery({
  queryKey: computed(() => ["training-job", selectedId.value]),
  queryFn: () => apiFetch<Job>(`/api/training/jobs/${encodeURIComponent(selectedId.value)}`),
  enabled: computed(() => Boolean(selectedId.value)),
  refetchInterval: (q) => {
    const detailStatus = q.state.data?.status;
    const listStatus = jobs.value.find(item => item.id === q.queryKey[1])?.status;
    return (detailStatus && ACTIVE.includes(detailStatus)) || (listStatus && ACTIVE.includes(listStatus)) ? 5000 : false;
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
  if (j?.id === id && listed && j.status !== listed.status && !detailQ.isFetching.value) {
    void detailQ.refetch();
  }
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
const startingIds = ref(new Set<string>());
const starting = computed(() => startingIds.value.has(selectedId.value));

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
    const authUrl = safeHref(result.auth_url);
    if (action === "begin" && authUrl) window.open(authUrl, "_blank", "noopener,noreferrer");
    if (action === "finish" && result.mounted) {
      ui.notify("success", "谷歌云盘已挂载", "训练结果会同时保存到「我的云端硬盘/星穹训练」");
    }
  } catch (err) {
    if (request === driveRequest && review.value?.saveDrive) {
      const errMsg = err instanceof Error ? err.message : "";
      if (action === "finish") {
        // 授权完成接口失败（会话过期/被取消）时主动退出 pending 态，允许重新发起挂载或复查状态
        drive.value = {
          mounted: false,
          pending: false,
          message: errMsg || "谷歌云盘授权会话已失效或超时，请重新点击挂载谷歌云盘。"
        };
      }
      ui.notify("error", action === "check" ? "查询云盘状态失败" : "挂载谷歌云盘失败", errMsg);
    }
  } finally {
    if (request === driveRequest) driveBusy.value = false;
  }
}

async function start() {
  const draft = review.value;
  if (!draft || draft.id !== selectedId.value || starting.value || actionJobs.value.has(draft.id)) return;
  const overLimit = draft.segments
    .map((s, idx) => ({ num: idx + 1, enabled: s.enabled, len: Array.from(s.text || "").length }))
    .filter((item) => item.enabled && item.len > 300);
  if (overLimit.length > 0) {
    ui.notify(
      "error",
      "存在超过 300 字的已勾选语句",
      `第 ${overLimit.map((item) => item.num).join("、")} 句超过 300 字上限，请精简文本或取消勾选后再开始训练。`
    );
    return;
  }
  startingIds.value.add(draft.id);
  try {
    await apiFetch(`/api/training/jobs/${encodeURIComponent(draft.id)}/start`, {
      method: "POST",
      body: {
        segments: draft.segments.map((s) => {
          const chars = Array.from(s.text || "");
          // 未勾选段落可能因识别幻觉超 300 字，提交前安全截断以免触发后端整包 422 校验失败
          const safeText = !s.enabled && chars.length > 300 ? chars.slice(0, 300).join("") : s.text;
          return { idx: s.idx, text: safeText, enabled: s.enabled };
        }),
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
    if (err instanceof Error && "status" in err && err.status === 409) {
      await Promise.all([refreshAll(), nodesQ.refetch(), depsQ.refetch()]);
    }
    ui.notify("error", "开始训练失败", err instanceof Error ? err.message : "");
  } finally {
    startingIds.value.delete(draft.id);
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

watch([selectedId, () => job.value?.status], clearConfirmation, { flush: "sync" });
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

const actionJobs = ref(new Set<string>());
async function cancelJob() {
  const id = job.value?.id;
  if (!id || id !== selectedId.value || actionJobs.value.has(id) || !confirmAction("cancel")) return;
  actionJobs.value.add(id);
  try {
    await apiFetch(`/api/training/jobs/${encodeURIComponent(id)}/cancel`, { method: "POST" });
    await refreshAll();
  } catch (err) {
    ui.notify("error", "停止失败", err instanceof Error ? err.message : "");
    if (err instanceof ApiError && err.status === 409) {
      void refreshAll();
    }
  } finally {
    actionJobs.value.delete(id);
  }
}

async function deleteJob() {
  const id = job.value?.id;
  if (!id || id !== selectedId.value || actionJobs.value.has(id) || startingIds.value.has(id) || !confirmAction("delete")) return;
  actionJobs.value.add(id);
  try {
    await apiFetch(`/api/training/jobs/${encodeURIComponent(id)}`, { method: "DELETE", timeoutMs: 120000 });
    discardDraft(id);
    if (selectedId.value === id) selectedId.value = "";
    await refreshAll();
  } catch (err) {
    ui.notify("error", "删除失败", err instanceof Error ? err.message : "");
  } finally {
    actionJobs.value.delete(id);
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

function tryVoice(target: Job) {
  const family = modelOf(target.model);
  const active = (depsQ.data.value?.items ?? []).find(d => family.deployPattern.test(d.model_name) && ["running", "deployed"].includes(d.status));
  if (!active) {
    ui.notify("info", "请先部署对应的语音模型", family.deployHint);
    return;
  }
  drafts.setPlaygroundDraft({
    model: active.model_name, modality: "audio", deploymentId: active.id,
    nodeId: active.node_id, apiKey: active.gateway_access?.api_key || undefined,
    voiceId: target.voice_id || undefined, sourceLabel: "训练音色试听"
  });
  const query: Record<string, string> = { tab: "audio", model: active.model_name };
  if (target.voice_id?.trim()) query.voiceId = target.voice_id.trim();
  void router.push({ path: "/playground", query });
}

function cancelDownloadLora(jobId: string) {
  const ctrl = downloadControllers.get(jobId);
  if (ctrl) ctrl.abort();
}

async function downloadLora() {
  const selected = job.value;
  if (!selected || downloadingJobs.value.has(selected.id)) return;
  const { id, name, model, lora_bytes: expectedBytes } = selected;
  const controller = new AbortController();
  downloadControllers.set(id, controller);
  downloadingJobs.value.add(id);
  try {
    const weight = model === "qwen3tts" ? "model" : model === "omnivoice" ? "adapter_model" : "lora_weights";
    const suggested = `${name}-${model}-${weight}.safetensors`;
    const token = getStoredToken();
    const handle = await selectWeightTarget(expectedBytes, suggested);
    if (isUnmounted || controller.signal.aborted) return;
    if (token !== getStoredToken()) throw new Error("登录状态已改变，请重新下载。");
    const res = await fetch(resolveApiUrl(`/api/training/jobs/${encodeURIComponent(id)}/lora`), {
      headers: { Authorization: `Bearer ${token}` },
      signal: controller.signal
    });
    if (isUnmounted || controller.signal.aborted) {
      await res.body?.cancel();
      return;
    }
    handleUnauthorizedResponse(res.status, token);
    if (!res.ok) {
      const detail = await res.json().catch(() => null);
      throw new Error(translateHttpError(res.status, detail));
    }
    if (handle) {
      const writer = await handle.createWritable().catch(async err => {
        await res.body?.cancel();
        throw err;
      });
      await writeWeights(res, expectedBytes, writer);
    } else {
      const parts: BlobPart[] = [];
      await writeWeights(res, expectedBytes, new WritableStream({ write(chunk) { parts.push(chunk.slice().buffer); } }));
      if (isUnmounted || controller.signal.aborted) return;
      triggerBlobDownload(new Blob(parts), archiveName(res.headers.get("Content-Disposition"), suggested), 10000);
    }
  } catch (err) {
    if (isUnmounted) return;
    if (controller.signal.aborted || (err instanceof DOMException && err.name === "AbortError")) {
      ui.notify("info", `已取消下载「${name}」训练结果`);
      return;
    }
    ui.notify("error", `下载「${name}」训练结果失败`, translateNetworkError(err));
  } finally {
    if (downloadControllers.get(id) === controller) downloadControllers.delete(id);
    downloadingJobs.value.delete(id);
  }
}

onBeforeUnmount(() => {
  isUnmounted = true;
  cancelCreate();
  for (const ctrl of downloadControllers.values()) ctrl.abort();
  downloadControllers.clear();
  stopPreview();
  clearAudio();
  if (recorder) {
    recorder.onstop = null;
    recorder.onerror = null;
    if (recorder.state === "recording") recorder.stop();
    recorder.stream.getTracks().forEach((t) => t.stop());
    recorder = null;
  }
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
const progressPct = computed(() => (job.value && job.value.progress_total ? progressPercent(job.value.progress_step, job.value.progress_total) : 0));

// 复用任务清单和显卡快照，云盘归档缺少回执时单独标注。
const activity = computed(() => {
  let active = 0, reviewing = 0, archived = 0, unconfirmed = 0;
  for (const item of jobs.value) {
    if (ACTIVE.includes(item.status)) active++;
    else if (item.status === "review") reviewing++;
    else if (driveUnconfirmed(item)) unconfirmed++;
    else if (item.status === "done") archived++;
  }
  return { active, reviewing, archived, unconfirmed };
});
const tasksPanel = ref<HTMLElement | null>(null);
function showTasks() {
  tasksPanel.value?.focus({ preventScroll: true });
  tasksPanel.value?.scrollIntoView({ block: "start" });
}
</script>

<template>
  <div class="training">
    <header class="training-heading">
      <span class="section-icon"><AudioLines aria-hidden="true" /></span>
      <div>
        <h2>新建专属音色训练</h2>
        <p>选择模型并上传录音，逐句校对后开始训练。音色可保存到服务器或谷歌云盘。</p>
      </div>
      <button type="button" class="nexus-btn-secondary" @click="showTasks">
        <ListChecks aria-hidden="true" />查看任务<ArrowDown aria-hidden="true" />
      </button>
    </header>

    <TrainingOverview
      :total="jobs.length" v-bind="activity"
      :matched="voxNodes.filter(n => n.ready).length" :model="curModel.label.replace('（推荐）', '')"
      :gpu-loading="nodesQ.isLoading.value || depsQ.isLoading.value || jobsQ.isLoading.value"
      :jobs-loading="jobsQ.isLoading.value"
      :gpu-unavailable="!nodesQ.data.value || !depsQ.data.value || !jobsQ.data.value || nodesQ.isError.value || depsQ.isError.value || jobsQ.isError.value"
      :jobs-unavailable="!jobsQ.data.value"
    />

    <QueryErrorBanner
      v-if="nodesQ.isError.value || depsQ.isError.value"
      :title="nodesQ.isError.value ? '在线显卡列表加载失败' : '在线模型部署状态加载失败'"
      :message="(nodesQ.isError.value ? nodesQ.error.value?.message : depsQ.error.value?.message) || undefined"
      :retrying="nodesQ.isFetching.value || depsQ.isFetching.value"
      @retry="() => { if (nodesQ.isError.value) void nodesQ.refetch(); if (depsQ.isError.value) void depsQ.refetch(); }"
    />

    <section class="training-create nexus-card" aria-label="新建训练">
      <div>
        <h3 class="step-heading"><span>01</span>选择训练模型</h3>
        <div class="training-models" role="group" aria-label="训练模型">
          <button v-for="m in MODELS" :disabled="creating" :key="m.id" type="button" :aria-pressed="modelId === m.id"
            class="model-choice" :data-model="m.id" @click="modelId = m.id">
            <span class="model-caption">
              <span class="model-symbol"><AudioLines aria-hidden="true" /></span>
              <strong>{{ m.label }}</strong>
              <CheckCircle2 v-if="modelId === m.id" aria-hidden="true" />
              <Circle v-else aria-hidden="true" />
            </span>
            <span class="model-note">{{ m.desc }}</span>
            <span class="model-specs">
              <span class="memory-requirement"><Cpu aria-hidden="true" />显存 ≥ {{ m.vram }} GB</span>
              <span><FolderCheck aria-hidden="true" />{{ m.resultSize }}</span>
            </span>
          </button>
        </div>
      </div>
      <div>
        <h3 class="step-heading"><span>02</span>设置音色与显卡</h3>
        <div class="training-inputs">
          <label class="min-w-0 space-y-1.5">
            <span class="text-xs font-medium text-nexus-secondary">音色名</span>
            <input v-model="name" :disabled="creating" maxlength="40" class="nexus-input" placeholder="例如：我的声音" />
            <span v-if="nameProblem" role="alert" class="block text-xs text-rose-600 dark:text-rose-400">{{ nameProblem }}</span>
            <span v-else class="block text-xs text-nexus-muted">训练完成后用于语音接口的 voice 参数</span>
          </label>
          <div class="min-w-0 space-y-1.5">
            <label for="training-gpu" class="text-xs font-medium text-nexus-secondary">在哪张卡上训练</label>
            <select id="training-gpu" v-model="nodeId" :disabled="creating" class="nexus-select">
              <option value="" disabled>选择显卡</option>
              <option
                v-for="n in voxNodes"
                :key="n.id"
                :value="n.id"
                :disabled="!n.ready"
                :title="formatTrainingNodeOptionText(n)"
              >
                {{ formatTrainingNodeOptionText(n) }}
              </option>
            </select>
            <button v-if="voxNodes.length && voxNodes.some((n) => !n.ready && !n.reason)" type="button" class="text-xs text-nexus-accent hover:underline" @click="router.push('/recipes')">
              先去部署 {{ curModel.deployHint }} →
            </button>
            <span v-if="nodesQ.isError.value" class="text-xs text-rose-600 dark:text-rose-400">显卡列表读取失败，请点击上方横幅重试</span>
            <span v-else-if="nodesQ.isLoading.value && !voxNodes.length" class="text-xs text-nexus-muted">正在读取在线显卡…</span>
            <span v-else-if="!voxNodes.length" class="text-xs text-nexus-muted">没有运行中的显卡，请先<RouterLink to="/racer" class="text-nexus-accent hover:underline">抢卡</RouterLink></span>
            <span v-else-if="voxNodes.some((n) => n.ready)" class="block text-xs text-nexus-muted">
              已找到就绪的 {{ curModel.deployHint }}，请预留至少 {{ curModel.vram }} GB 显存
            </span>
          </div>
          <label class="min-w-0 space-y-1.5">
            <span class="text-xs font-medium text-nexus-secondary">录音语言</span>
            <select v-model="language" :disabled="creating" class="nexus-select">
              <option value="auto">自动识别</option>
              <option value="zh">普通话</option>
              <option value="yue">粤语</option>
              <option value="en">英语</option>
              <option value="ja">日语</option>
              <option value="ko">韩语</option>
            </select>
          </label>
        </div>
      </div>
      <div>
        <h3 class="step-heading"><span>03</span>准备训练录音</h3>
        <div class="recording-box" :class="{ recording, ready: Boolean(previewUrl) }">
          <span class="recorder-icon">
            <component :is="recording ? Mic : FileAudio" aria-hidden="true" />
          </span>
          <div class="record-instructions">
            <strong>准备 5～10 分钟录音（文件不超过 300 MB）</strong>
            <p>仅可使用你本人或已获授权的声音。请在安静环境下单人自然说话，避免背景音乐。</p>
          </div>
          <div class="record-actions">
            <label class="nexus-btn-secondary relative min-h-11 focus-within:ring-2 focus-within:ring-nexus-accent sm:min-h-9" :class="creating || recording || converting || requestingMic ? 'cursor-not-allowed opacity-50' : 'cursor-pointer'">
              <Upload class="h-3.5 w-3.5" />选择录音文件
              <input type="file" accept="audio/*,.wav,.mp3,.m4a,.ogg,.webm,.flac" class="sr-only" :disabled="creating || recording || converting || requestingMic" @change="onFile" />
            </label>
            <button type="button" class="nexus-btn-secondary min-h-11 sm:min-h-9" :disabled="creating || requestingMic || converting" :class="recording ? 'border-rose-500/50 text-rose-600 dark:text-rose-400' : ''" @click="toggleRecord">
              <component :is="recording ? Square : Mic" class="h-3.5 w-3.5" />{{ requestingMic ? "正在打开麦克风…" : recording ? `停止录音（${fmtSec(recordSec)}）` : "现场录音" }}
            </button>
          </div>
          <div v-if="converting || wavSeconds" class="record-preview">
            <span v-if="converting" class="preview-wait"><Loader2 class="motion-safe:animate-spin" />正在转换录音…</span>
            <span v-else-if="wavSeconds" role="status" class="preview-confirm">
              <CheckCircle2 aria-hidden="true" />已就绪 {{ fmtSec(wavSeconds) }}{{ wavTrimmed ? "（超过 15 分钟，已截取前 15 分钟）" : "" }}
            </span>
            <audio v-if="previewUrl" :src="previewUrl" controls aria-label="试听训练录音" />
          </div>
        </div>
        <div class="upload-footer">
          <p>显卡会自动切分短句并识别文字，下一步可逐句试听和修改。</p>
          <div class="flex flex-wrap items-center gap-2">
            <button v-if="creating" type="button" class="nexus-btn-secondary border-rose-500/40 text-rose-600 dark:text-rose-300" @click="cancelCreate">
              <XCircle class="h-3.5 w-3.5" />取消上传
            </button>
            <button type="button" class="nexus-btn-primary" :disabled="!canCreate" @click="create">
              <Loader2 v-if="creating" class="motion-safe:animate-spin" /><Upload v-else aria-hidden="true" />
              {{ creating ? "上传中…" : "上传并整理录音" }}
            </button>
          </div>
        </div>
      </div>
    </section>

    <div ref="tasksPanel" tabindex="-1" class="training-tasks" :class="{ populated: selectedId || jobs.length }">
      <aside class="job-directory nexus-card">
        <div class="job-heading">
          <h2 class="flex items-center gap-2 text-base font-semibold text-nexus-text">
            <ListChecks class="h-5 w-5 text-nexus-accent" aria-hidden="true" />训练任务
            <span v-if="jobsQ.data.value" aria-hidden="true" class="nexus-display rounded-md bg-nexus-elevated px-2 text-xs text-nexus-secondary">{{ jobs.length }}</span>
          </h2>
          <button type="button" class="nexus-btn-secondary min-h-11 min-w-11 px-2 py-1 sm:min-h-8 sm:min-w-8" title="刷新" aria-label="刷新" @click="refreshAll"><RefreshCw class="h-4 w-4" :class="{ 'motion-safe:animate-spin': jobsQ.isFetching.value || detailQ.isFetching.value }" /></button>
        </div>
        <QueryErrorBanner
          v-if="jobsQ.isError.value"
          :title="jobsQ.data.value ? '训练任务列表刷新失败，当前显示上次记录' : '训练任务列表读取失败'"
          :message="jobsQ.error.value?.message"
          :retrying="jobsQ.isFetching.value"
          @retry="jobsQ.refetch()"
        />
        <p v-else-if="jobsQ.isLoading.value" class="text-xs text-nexus-muted">正在读取训练任务…</p>
        <p v-else-if="!jobs.length" class="empty-jobs"><FileAudio aria-hidden="true" />还没有训练任务。</p>
        <button
          v-for="j in jobs"
          :key="j.id"
          type="button"
          class="training-job" :data-state="driveUnconfirmed(j) ? 'unconfirmed' : j.status"
          :aria-pressed="j.id === selectedId"
          :class="j.id === selectedId ? 'border-nexus-accent/60 bg-nexus-accent-soft' : 'border-nexus-border hover:bg-nexus-elevated/60'"
          @click="selectedId = j.id"
        >
          <span class="job-title">
            <strong>{{ j.name }}</strong>
            <span class="status-label" :class="statusClass(j)">{{ statusLabel(j) }}</span>
          </span>
          <span class="job-meta">{{ modelOf(j.model).label.replace("（推荐）", "") }} · {{ formatTrainingJobNode(j) }} · {{ fmtSec(j.source_seconds) }}</span>
          <span v-if="j.status === 'training' && j.progress_total" class="mt-2 block h-1.5 overflow-hidden rounded bg-nexus-elevated">
            <span class="block h-full rounded-full bg-nexus-accent" :style="{ width: `${progressPercent(j.progress_step, j.progress_total)}%` }" />
          </span>
        </button>
      </aside>

      <section v-if="job" class="training-detail nexus-card" :data-state="driveUnconfirmed(job) ? 'unconfirmed' : job.status">
        <QueryErrorBanner
          v-if="detailQ.isError.value"
          title="训练任务详情刷新失败，当前显示上次进度"
          :message="detailQ.error.value?.message"
          :retrying="detailQ.isFetching.value"
          @retry="detailQ.refetch()"
        />
        <div class="detail-heading">
          <span class="section-icon"><AudioLines aria-hidden="true" /></span>
          <div>
            <h2 class="text-base font-semibold text-nexus-text">{{ job.name }}</h2>
            <p class="text-xs text-nexus-muted">{{ jobModel.label }} · {{ formatTrainingJobNode(job) }} · 录音 {{ fmtSec(job.source_seconds) }} · {{ job.segment_count }} 句</p>
          </div>
          <span class="status-label" :class="statusClass(job)">{{ statusLabel(job) }}</span>
        </div>
        <p v-if="driveUnconfirmed(job)" role="alert" class="rounded-lg border border-amber-500/30 bg-amber-500/5 p-3 text-sm text-amber-800 dark:text-amber-200">
          未确认谷歌云盘的保存位置。请先核对云盘和训练显卡上的文件，再删除任务。
        </p>
        <p v-if="jobMessage" class="job-message">{{ jobMessage }}</p>
        <p v-if="job.error" role="alert" class="whitespace-pre-wrap rounded-lg border border-rose-500/30 bg-rose-500/5 p-2 text-xs text-rose-700 dark:text-rose-300">{{ job.error }}</p>

        <div v-if="job.status === 'preparing' || job.status === 'saving'" class="flex flex-wrap items-center gap-2 text-nexus-muted">
          <Loader2 class="h-4 w-4 shrink-0 motion-safe:animate-spin" />
          <span>请稍候，页面会自动刷新</span>
          <button
            v-if="job.status === 'preparing'"
            type="button"
            class="nexus-btn-secondary ml-auto shrink-0 py-1.5"
            :class="pendingAction === 'cancel' ? 'border-rose-500/50 text-rose-600 dark:text-rose-400' : ''"
            :disabled="actionJobs.has(job.id)"
            @click="cancelJob"
          >{{ pendingAction === "cancel" ? "再点一次取消" : "取消整理" }}</button>
          <!-- 归档中只有节点已在显卡池确认停机或被删除时才能停止，否则后端返回 409 并说明原因。 -->
          <button
            v-if="job.status === 'saving'"
            type="button"
            class="nexus-btn-secondary ml-auto shrink-0 py-1.5"
            :class="pendingAction === 'cancel' ? 'border-rose-500/50 text-rose-600 dark:text-rose-400' : ''"
            :disabled="actionJobs.has(job.id)"
            title="节点在显卡池确认停机或已删除后才能停止归档"
            @click="cancelJob"
          >{{ pendingAction === "cancel" ? "再点一次停止" : "停止归档" }}</button>
          <p v-if="job.status === 'saving'" class="w-full text-[11px] leading-relaxed text-amber-700 dark:text-amber-300">
            前提说明：仅当训练节点已在「显卡池」确认停机或已被删除时才能停止归档；正常归档中请稍候页面自动完成。
          </p>
        </div>

        <p v-if="job.status === 'review' && listedJob?.status === 'review' && !review" class="text-xs text-nexus-muted">
          正在核对最新录音和切句…
        </p>
        <template v-if="job.status === 'review' && review">
          <div class="review-heading">
            <h3><Headphones aria-hidden="true" />逐句校对</h3>
            <span>已选 {{ usedCount }} 句，共 {{ fmtSec(usedSeconds) }}</span>
            <p>逐句试听并修正文字。遇到杂音、多人说话或读错的句子，可取消勾选。</p>
          </div>
          <div class="segment-list max-h-[28rem] space-y-1.5 overflow-y-auto pr-1">
            <div v-for="(s, i) in edits" :key="s.idx" class="segment" :class="{ omitted: !s.enabled, playing: playing === `${job.id}:${s.idx}` }">
              <input v-model="s.enabled" :disabled="starting" :aria-label="'第 ' + (i + 1) + ' 句参与训练'" type="checkbox" class="h-4 w-4 shrink-0" :title="s.enabled ? '取消勾选则不参与训练' : '勾选参与训练'" />
              <button type="button" class="nexus-btn-secondary shrink-0 px-1.5 py-1"
                :aria-label="playing === `${job.id}:${s.idx}` ? '暂停试听' : '试听此句'" @click="play(job.id, s.idx)">
                <component :is="playing === `${job.id}:${s.idx}` ? Pause : Play" class="h-3 w-3" />
              </button>
              <span class="segment-time">第 {{ i + 1 }} 句 · {{ (s.end - s.start).toFixed(1) }} 秒</span>
              <input
                v-model="s.text"
                :disabled="starting"
                :aria-label="'第 ' + (i + 1) + ' 句文字'"
                maxlength="300"
                class="nexus-input min-w-0 flex-1 py-1 text-xs"
                :class="s.enabled && Array.from(s.text || '').length > 300 ? 'border-rose-500 ring-1 ring-rose-500/40' : ''"
              />
              <span
                v-if="s.enabled && Array.from(s.text || '').length > 300"
                class="shrink-0 font-mono text-[10px] text-rose-600 dark:text-rose-400"
              >
                {{ Array.from(s.text || '').length }}/300
              </span>
            </div>
          </div>

          <h3 class="setting-title"><SlidersHorizontal aria-hidden="true" />训练与保存</h3>
          <div class="review-settings">
            <label class="space-y-1">
              <span class="text-xs text-nexus-muted">{{ jobModel.stepsLabel }}（越多越像，也越久）</span>
              <select v-model.number="review.steps" :disabled="starting" class="nexus-select">
                <option v-for="o in jobModel.stepOptions" :key="o.value" :value="o.value">{{ o.label }}</option>
              </select>
              <span class="text-[11px] text-nexus-muted">时间按 G4 显卡估算，训练期间按显卡正常计费</span>
            </label>
            <div class="space-y-1.5">
              <span class="text-xs text-nexus-muted">训练结果保存到</span>
              <label class="flex items-center gap-2"><input v-model="review.saveServer" :disabled="starting" type="checkbox" class="h-4 w-4" />服务器（登记为「我的音色」，任何卡部署 {{ jobModel.deployHint }} 都能用；{{ jobModel.resultSize }}）</label>
              <label class="flex items-center gap-2"><input v-model="review.saveDrive" :disabled="starting" type="checkbox" class="h-4 w-4" /><Cloud class="h-3.5 w-3.5" />该账号的谷歌云盘</label>
              <div v-if="review.saveDrive" class="ml-6 space-y-1.5 text-xs">
                <div v-if="driveBusy" class="flex items-center gap-1 text-nexus-muted"><Loader2 class="h-3 w-3 motion-safe:animate-spin" />处理中…</div>
                <template v-else-if="drive?.mounted">
                  <div class="flex items-center gap-1 text-emerald-700 dark:text-emerald-300"><CheckCircle2 class="h-3.5 w-3.5" />云盘已挂载，会保存到「我的云端硬盘/星穹训练」</div>
                  <label class="flex items-center gap-2"><input v-model="review.driveDataset" :disabled="starting" type="checkbox" class="h-3.5 w-3.5" />同时保存切好的录音和文字（训练数据）</label>
                </template>
                <template v-else-if="drive?.pending">
                  <p class="text-nexus-muted">已打开谷歌授权页（没弹出就<a :href="safeHref(drive.auth_url)" target="_blank" rel="noopener noreferrer" class="text-nexus-accent underline">点这里</a>），登录这个账号并点「允许」，然后：</p>
                  <div class="flex flex-wrap gap-2">
                    <button type="button" class="nexus-btn-primary px-2 py-1" :disabled="starting" @click="updateDrive('finish')">我已授权</button>
                    <button type="button" class="nexus-btn-secondary px-2 py-1" :disabled="starting" @click="updateDrive('begin')"><Cloud class="h-3.5 w-3.5" />重新挂载谷歌云盘</button>
                    <button type="button" class="nexus-btn-secondary px-2 py-1" :disabled="starting" @click="updateDrive('check')"><RefreshCw class="h-3.5 w-3.5" />重新查询云盘状态</button>
                  </div>
                </template>
                <template v-else>
                  <p class="text-nexus-muted">{{ drive?.message || "挂载前需要完成该账号的谷歌授权。" }}</p>
                  <div class="flex flex-wrap gap-2">
                    <button type="button" class="nexus-btn-secondary px-2 py-1" :disabled="starting" @click="updateDrive('begin')"><Cloud class="h-3.5 w-3.5" />挂载谷歌云盘</button>
                    <button type="button" class="nexus-btn-secondary px-2 py-1" :disabled="starting" @click="updateDrive('check')"><RefreshCw class="h-3.5 w-3.5" />重新查询云盘状态</button>
                  </div>
                </template>
              </div>
            </div>
          </div>
          <div class="training-actions">
            <button type="button" class="delete-job nexus-btn-secondary py-1.5" :class="{ confirming: pendingAction === 'delete' }" :disabled="starting || actionJobs.has(job.id)" @click="deleteJob">
              <Trash2 class="h-3.5 w-3.5" />{{ pendingAction === "delete" ? "再点一次删除" : "删除任务" }}
            </button>
            <button type="button" class="nexus-btn-primary py-1.5" :disabled="starting || usedCount < 10 || (!review.saveServer && !review.saveDrive) || (review.saveDrive && !drive?.mounted)" @click="start">
              <Loader2 v-if="starting" class="h-3.5 w-3.5 motion-safe:animate-spin" />{{ starting ? "启动中（首次需下载训练代码）…" : "开始训练" }}
            </button>
          </div>
        </template>

        <template v-if="job.status === 'training'">
          <div class="progress-panel">
            <div class="progress-caption">
              <strong>{{ progressPct }}%</strong>
              <span>第 {{ job.progress_step }} / {{ job.progress_total }} 步</span>
              <span v-if="job.loss">损失 {{ job.loss.toFixed(3) }}</span>
            </div>
            <div role="progressbar" aria-label="训练进度" :aria-valuenow="progressPct" class="progress-track"><div class="h-full rounded-full bg-nexus-accent motion-safe:transition-all" :style="{ width: `${progressPct}%` }" /></div>
          </div>
          <p v-if="!job.progress_step" class="text-xs text-nexus-muted">首次训练需要下载官方训练代码{{ job.model === "qwen3tts" ? "和约 5 GB 基础模型" : job.model === "omnivoice" ? "和录音编码模型" : "" }}，进度会在几分钟后开始走。</p>
          <p class="text-xs text-nexus-muted">训练在显卡上独立运行，关掉页面或重启服务都不会中断。请保持这张卡在线。</p>
          <div class="training-actions">
            <button type="button" class="nexus-btn-secondary py-1.5" :class="pendingAction === 'cancel' ? 'border-rose-500/50 text-rose-600 dark:text-rose-400' : ''" :disabled="actionJobs.has(job.id)" @click="cancelJob">
              <XCircle class="h-3.5 w-3.5" />{{ pendingAction === "cancel" ? "再点一次停止" : "停止训练" }}
            </button>
          </div>
        </template>

        <template v-if="job.status === 'done'">
          <div v-if="job.has_sample || hasServerVoice" class="training-actions result-actions">
            <button v-if="job.has_sample" type="button" class="nexus-btn-primary py-1.5" @click="play(job.id, 'sample')">
              <component :is="playing === `${job.id}:sample` ? Pause : Play" class="h-3.5 w-3.5" />试听训练效果
            </button>
            <button v-if="hasServerVoice" type="button" class="nexus-btn-secondary py-1.5" :disabled="downloadingJobs.has(job.id)" @click="downloadLora">
              <component :is="downloadingJobs.has(job.id) ? Loader2 : Download" class="h-3.5 w-3.5" :class="{ 'motion-safe:animate-spin': downloadingJobs.has(job.id) }" />
              {{ downloadingJobs.has(job.id) ? "正在下载" : "下载训练结果" }}（{{ job.lora_bytes > 1073741824 ? (job.lora_bytes / 1073741824).toFixed(1) + " GB" : (job.lora_bytes / 1048576).toFixed(0) + " MB" }}）
            </button>
            <button
              v-if="hasServerVoice && downloadingJobs.has(job.id)"
              type="button"
              class="nexus-btn-secondary border-rose-500/40 py-1.5 text-rose-600 dark:text-rose-300"
              @click="cancelDownloadLora(job.id)"
            >
              <XCircle class="h-3.5 w-3.5" />取消下载
            </button>
            <button v-if="hasServerVoice" type="button" class="nexus-btn-secondary py-1.5" @click="tryVoice(job)">去试验场使用</button>
          </div>
          <p v-if="hasServerVoice" class="usage-tip">
            调用 {{ jobModel.deployHint }} 的 /v1/audio/speech 时把 voice 设为「{{ job.name }}」即可。换别的卡部署同一模型也能用，首次调用会自动把训练结果传到那张卡{{ job.model === "qwen3tts" ? "（约 4 GB，需要约 10 分钟，期间接口会提示稍后重试）" : "" }}。
          </p>
        </template>

        <p v-if="(job.status === 'done' || job.status === 'failed') && job.drive_path?.trim()" class="usage-tip">谷歌云盘位置：{{ job.drive_path }}</p>
        <div v-if="['done', 'failed', 'cancelled'].includes(job.status)" class="training-actions">
          <button type="button" class="delete-job nexus-btn-secondary py-1.5" :class="{ confirming: pendingAction === 'delete' }" :disabled="starting || actionJobs.has(job.id)" @click="deleteJob">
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

<style scoped src="./trainingPage.css"></style>
