<script setup lang="ts">
// 「我的音色」：上传或现场录制 3～30 秒参考录音，保存为克隆音色；合成时在 voice 参数里填音色名即可使用。
// 浏览器端把任意常见格式（mp3/m4a/wav/ogg/webm）统一转成 24kHz 单声道 16 位 WAV 再上传，后端只需校验 WAV。
import { computed, onBeforeUnmount, ref, watch } from "vue";
import { Mic, Pause, Play, Square, Trash2, Upload } from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import { apiFetch } from "@/shared/api/client";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import { useUiStore } from "@/shared/stores/uiStore";

type VoiceProfile = components["schemas"]["VoiceProfile"];

const props = defineProps<{ open: boolean }>();
const emit = defineEmits<{
  (e: "update:open", v: boolean): void;
  (e: "changed", values: VoiceProfile[]): void;
}>();

const ui = useUiStore();
const TARGET_RATE = 24000;
const MIN_SEC = 3;
const MAX_SEC = 30;

const voices = ref<VoiceProfile[]>([]);
const loadingList = ref(false);
const name = ref("");
const refText = ref("");
const wavB64 = ref("");
const wavSeconds = ref(0);
const wavUrl = ref("");
const trimmed = ref(false);
const busy = ref(false);
const decoding = ref(false);
const recording = ref(false);
const playingId = ref("");
const pendingDeleteId = ref("");
let sourceVersion = 0;
let recorder: MediaRecorder | null = null;
let player: HTMLAudioElement | null = null;
let previewController: AbortController | undefined;
let playingUrl = "";
let deleteTimer = 0;

const nameValid = computed(() => /^[\p{Script=Han}A-Za-z0-9_-]{1,40}$/u.test(name.value.trim()));
const canSave = computed(() => nameValid.value && wavB64.value !== "" && !busy.value);

async function loadVoices(notify = false): Promise<void> {
  loadingList.value = true;
  try {
    const res = await apiFetch<{ items: VoiceProfile[] | null }>("/api/gateway/voices");
    voices.value = res.items ?? [];
    if (notify) emit("changed", voices.value);
  } catch (err) {
    ui.notify("error", "读取音色失败", err instanceof Error ? err.message : "");
  } finally {
    loadingList.value = false;
  }
}

watch(
  () => props.open,
  (v) => {
    if (v) void loadVoices();
    else stopAll();
  },
  { immediate: true }
);

function encodeWav(samples: Float32Array, rate: number): Uint8Array<ArrayBuffer> {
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

function toBase64(bytes: Uint8Array): string {
  let bin = "";
  for (let i = 0; i < bytes.length; i += 0x8000) bin += String.fromCharCode(...bytes.subarray(i, i + 0x8000));
  return btoa(bin);
}

// 文件解码、离线转码和录音结束回调都可能晚于下一次选择。
function cancelPendingAudio(): void {
  sourceVersion++;
  decoding.value = false;
  if (recorder?.state === "recording") recorder.stop();
  recorder?.stream.getTracks().forEach((track) => track.stop());
  recorder = null;
  recording.value = false;
}

function clearAudio(): void {
  cancelPendingAudio();
  wavB64.value = "";
  wavSeconds.value = 0;
  trimmed.value = false;
  if (wavUrl.value) URL.revokeObjectURL(wavUrl.value);
  wavUrl.value = "";
}

async function loadAudioBlob(blob: Blob, version: number): Promise<void> {
  if (blob.size > 50 * 1024 * 1024) {
    ui.notify("error", "文件过大", "请选择 50 MB 以内的录音");
    return;
  }
  decoding.value = true;
  let ctx: AudioContext | undefined;
  try {
    const bytes = await blob.arrayBuffer();
    if (version !== sourceVersion) return;
    ctx = new AudioContext();
    const decoded = await ctx.decodeAudioData(bytes);
    if (version !== sourceVersion) return;
    if (decoded.duration < MIN_SEC) {
      ui.notify("error", "录音太短", `至少需要 ${MIN_SEC} 秒，建议 10～30 秒清晰人声`);
      return;
    }
    const useSec = Math.min(decoded.duration, MAX_SEC);
    const offline = new OfflineAudioContext(1, Math.ceil(useSec * TARGET_RATE), TARGET_RATE);
    const src = offline.createBufferSource();
    src.buffer = decoded;
    src.connect(offline.destination);
    src.start(0);
    const rendered = await offline.startRendering();
    if (version !== sourceVersion) return;
    const wav = encodeWav(rendered.getChannelData(0), TARGET_RATE);
    const encoded = toBase64(wav);
    wavUrl.value = URL.createObjectURL(new Blob([wav], { type: "audio/wav" }));
    wavB64.value = encoded;
    wavSeconds.value = Math.round(useSec * 10) / 10;
    trimmed.value = decoded.duration > MAX_SEC;
  } catch {
    if (version !== sourceVersion) return;
    ui.notify("error", "无法读取该录音", "请换成 mp3、m4a、wav 或 ogg 格式的人声录音");
  } finally {
    if (version === sourceVersion) decoding.value = false;
    void ctx?.close();
  }
}

function onFile(e: Event): void {
  const file = (e.target as HTMLInputElement).files?.[0];
  (e.target as HTMLInputElement).value = "";
  if (!file || busy.value) return;
  clearAudio();
  void loadAudioBlob(file, sourceVersion);
}

async function toggleRecord(): Promise<void> {
  if (busy.value) return;
  if (recording.value && recorder) {
    if (recorder.state === "recording") recorder.stop();
    return;
  }
  clearAudio();
  const version = sourceVersion;
  let stream: MediaStream | undefined;
  try {
    stream = await navigator.mediaDevices.getUserMedia({ audio: true });
    if (version !== sourceVersion) {
      stream.getTracks().forEach((track) => track.stop());
      return;
    }
    const current = new MediaRecorder(stream);
    const chunks: Blob[] = [];
    current.ondataavailable = (ev) => ev.data.size > 0 && chunks.push(ev.data);
    current.onstop = () => {
      window.clearTimeout(timer);
      current.stream.getTracks().forEach((track) => track.stop());
      if (version !== sourceVersion) return;
      recorder = null;
      recording.value = false;
      void loadAudioBlob(new Blob(chunks, { type: current.mimeType || "audio/webm" }), version);
    };
    current.start();
    recorder = current;
    recording.value = true;
    const timer = window.setTimeout(() => {
      if (current.state === "recording") current.stop();
    }, MAX_SEC * 1000);
  } catch {
    stream?.getTracks().forEach((track) => track.stop());
    if (version !== sourceVersion) return;
    ui.notify("error", "无法使用麦克风", "请在浏览器地址栏允许本站使用麦克风后重试");
  }
}

async function save(): Promise<void> {
  if (!canSave.value) return;
  busy.value = true;
  const savedName = name.value.trim();
  try {
    await apiFetch("/api/gateway/voices", {
      method: "POST",
      body: { name: savedName, ref_text: refText.value.trim() || undefined, audio_b64: wavB64.value }
    });
    ui.notify("success", `音色「${savedName}」已保存`, "在支持克隆的语音模型里选择它，或调用接口时把 voice 设为这个名字");
    name.value = "";
    refText.value = "";
    clearAudio();
    await loadVoices(true);
  } catch (err) {
    ui.notify("error", "保存音色失败", err instanceof Error ? err.message : "");
  } finally {
    busy.value = false;
  }
}

function stopPreview() {
  previewController?.abort();
  previewController = undefined;
  if (player) {
    player.onended = null;
    player.onerror = null;
    player.pause();
    player.removeAttribute("src");
    player = null;
  }
  if (playingUrl) URL.revokeObjectURL(playingUrl);
  playingUrl = "";
  playingId.value = "";
}

async function preview(v: VoiceProfile): Promise<void> {
  const toggleOff = playingId.value === v.id;
  stopPreview();
  if (toggleOff) return;
  const controller = new AbortController();
  previewController = controller;
  playingId.value = v.id;
  try {
    const res = await apiFetch<{ audio_b64: string }>(`/api/gateway/voices/${encodeURIComponent(v.id)}/audio`, { signal: controller.signal });
    if (controller.signal.aborted || !props.open) return;
    const bytes = Uint8Array.from(atob(res.audio_b64), (c) => c.charCodeAt(0));
    playingUrl = URL.createObjectURL(new Blob([bytes], { type: "audio/wav" }));
    player = new Audio(playingUrl);
    player.onended = () => { if (controller === previewController) stopPreview(); };
    player.onerror = () => {
      if (controller !== previewController) return;
      stopPreview();
      ui.notify("error", "音色试听失败，请检查录音格式");
    };
    await player.play();
  } catch (err) {
    if (previewController !== controller) return;
    stopPreview();
    ui.notify("error", "试听失败", err instanceof Error ? err.message : "");
  }
}

async function remove(v: VoiceProfile): Promise<void> {
  if (pendingDeleteId.value !== v.id) {
    pendingDeleteId.value = v.id;
    window.clearTimeout(deleteTimer);
    deleteTimer = window.setTimeout(() => {
      if (pendingDeleteId.value === v.id) pendingDeleteId.value = "";
    }, 4000);
    return;
  }
  window.clearTimeout(deleteTimer);
  pendingDeleteId.value = "";
  if (playingId.value === v.id) stopPreview();
  try {
    await apiFetch(`/api/gateway/voices/${encodeURIComponent(v.id)}`, { method: "DELETE" });
    await loadVoices(true);
  } catch (err) {
    ui.notify("error", "删除失败", err instanceof Error ? err.message : "");
  }
}

function stopAll(): void {
  stopPreview();
  window.clearTimeout(deleteTimer);
  clearAudio();
}

onBeforeUnmount(stopAll);
</script>

<template>
  <ModalDialog :open="open" title="我的音色" subtitle="上传一段自己的声音，语音模型就能用这个声音说话" size="lg" :busy="busy" @update:open="emit('update:open', $event)">
    <template #icon><span class="voice-symbol"><Mic aria-hidden="true" /></span></template>
    <div class="voice-library space-y-4 text-xs">
      <section class="voice-create space-y-2.5 rounded-xl border border-nexus-border bg-nexus-elevated/50 p-3">
        <h3 class="text-sm font-semibold text-nexus-text">新建音色</h3>
        <p class="text-nexus-muted">录音建议 10～30 秒，只有一个人说话、没有背景音乐和噪音；超过 30 秒会自动截取前 30 秒。仅可使用你本人或已获授权的声音。</p>
        <div class="voice-inputs">
          <label class="nexus-btn-secondary file-pick cursor-pointer py-1.5">
            <Upload class="h-3.5 w-3.5" />选择录音文件
            <input type="file" accept="audio/*,.wav,.mp3,.m4a,.ogg,.webm" class="sr-only" :disabled="busy" @change="onFile" />
          </label>
          <button type="button" class="nexus-btn-secondary py-1.5" :class="recording ? 'border-rose-500/50 text-rose-600' : ''" :disabled="busy" @click="toggleRecord">
            <component :is="recording ? Square : Mic" class="h-3.5 w-3.5" />{{ recording ? "停止录音" : "现场录音" }}
          </button>
          <span v-if="decoding" role="status" class="text-nexus-muted">正在处理录音…</span>
          <span v-else-if="wavSeconds" class="text-nexus-muted">已就绪 {{ wavSeconds }} 秒{{ trimmed ? "（已截取前 30 秒）" : "" }}</span>
        </div>
        <audio v-if="wavUrl" :src="wavUrl" controls class="h-9 w-full" />
        <div class="grid gap-2 sm:grid-cols-2">
          <label class="space-y-1">
            <span class="text-nexus-muted">音色名（调用时填入 voice）</span>
            <input v-model="name" :disabled="busy" maxlength="40" class="nexus-input" placeholder="例如：我的声音" />
            <span v-if="name && !nameValid" class="text-rose-600">只能用中英文、数字、下划线或短横线</span>
          </label>
          <label class="space-y-1">
            <span class="text-nexus-muted">录音里说的文字（选填，填了克隆更像）</span>
            <input v-model="refText" :disabled="busy" maxlength="600" class="nexus-input" placeholder="逐字填写录音内容" />
          </label>
        </div>
        <div class="flex justify-end">
          <button type="button" class="nexus-btn-primary py-1.5" :disabled="!canSave" @click="save">{{ busy ? "保存中…" : "保存音色" }}</button>
        </div>
      </section>

      <section class="space-y-2">
        <h3 class="text-sm font-semibold text-nexus-text">已保存的音色（{{ voices.length }}）</h3>
        <p v-if="!loadingList && voices.length === 0" class="text-nexus-muted">还没有音色。保存后可在 VoxCPM2、OmniVoice、Chatterbox 中使用。想要更像，可以到「模型训练」用 5～10 分钟录音训练专属音色。</p>
        <div v-for="v in voices" :key="v.id" class="voice-row">
          <div class="min-w-0">
            <div class="truncate font-medium text-nexus-text">{{ v.name }}</div>
            <div v-if="v.kind === 'lora'" class="truncate text-[11px] text-nexus-muted">
              训练音色 · 仅 {{ ({ voxcpm2: "VoxCPM2", omnivoice: "OmniVoice", qwen3tts: "Qwen3-TTS" } as Record<string, string>)[v.train_model] || v.train_model }} 可用{{ v.duration_sec ? " · 可试听训练效果" : "" }}
            </div>
            <div v-else class="truncate text-[11px] text-nexus-muted">{{ v.duration_sec }} 秒 · {{ v.ref_text || "未填写录音文字" }}</div>
          </div>
          <div class="voice-actions">
            <button v-if="v.kind !== 'lora' || v.duration_sec" type="button" class="nexus-btn-secondary px-2 py-1" :title="playingId === v.id ? '停止' : '试听'" @click="preview(v)">
              <component :is="playingId === v.id ? Pause : Play" class="h-3.5 w-3.5" />
            </button>
            <button type="button" class="nexus-btn-secondary px-2 py-1" :class="pendingDeleteId === v.id ? 'border-rose-500/50 text-rose-600' : ''" :aria-label="pendingDeleteId === v.id ? '再点一次删除' : '删除音色 ' + v.name" @click="remove(v)">
              <Trash2 class="h-3.5 w-3.5" />{{ pendingDeleteId === v.id ? "再点一次删除" : "" }}
            </button>
          </div>
        </div>
      </section>
    </div>
  </ModalDialog>
</template>

<style scoped>
.voice-symbol {
  display: grid;
  place-items: center;
  width: 2rem;
  height: 2rem;
  border-radius: .625rem;
  color: var(--nexus-positive);
  background: rgb(16 185 129 / .12);
}
.voice-symbol svg { width: 1.125rem; height: 1.125rem; }
.voice-library { overflow-wrap: anywhere; line-height: 1.65; container: voices / inline-size; }
.voice-create { background: linear-gradient(120deg, rgb(16 185 129 / .055), transparent 70%); }
.voice-inputs, .voice-row, .voice-actions {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: .5rem;
  min-width: 0;
}
.voice-row {
  justify-content: space-between;
  padding: .75rem;
  border: 1px solid var(--nexus-border);
  border-radius: .75rem;
}
.voice-row > div:first-child { flex: 1 1 10rem; }
.voice-row .truncate { white-space: normal; }
.voice-actions { margin-left: auto; }
.voice-library label:has(input[type="file"]):focus-within { outline: 2px solid var(--nexus-accent); }
.voice-library .file-pick, .voice-library button { min-height: 2.375rem; }
.voice-library .nexus-input { min-width: 0; }
.voice-library .grid label { min-width: 0; }
.voice-library .grid label > span:first-child { font-weight: 600; color: var(--nexus-secondary); }
.voice-library audio { max-width: 100%; }
.voice-actions button { min-width: 2.375rem; }
.voice-actions button:last-child:hover { @apply text-rose-700 dark:text-rose-300; }
@container voices (max-width: 27rem) {
  .voice-library .file-pick, .voice-library button { min-height: 2.75rem; }
  .voice-actions button { min-width: 2.75rem; }
  .voice-inputs > :is(button, label) { flex: 1 1 auto; }
  .voice-library .nexus-btn-primary { width: 100%; }
}
</style>
