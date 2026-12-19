<script setup lang="ts">
import { computed, ref, watch } from "vue";
import { useQuery } from "@tanstack/vue-query";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
// 视频、图像、音频三模态参数热调表单子组件（补齐音频快捷预设按钮，与 TuningReconfigureModal 联动）
import { audioCapabilities, speakerOptions } from "../playground/audioCapabilities";
import { canUseVoiceLibrary, supportsLibraryVoice } from "./tuningVoice";

export interface MediaTuningDraft {
  preset: string;
  frames: number | null;
  fps: number | null;
  steps: string;
  resolution: string;
  n: number | null;
  negative_prompt: string;
  enhance_prompt: "" | "on" | "off";
  voice: string;
  speed: string;
  response_format: string;
}

const VIDEO_FRAMES = [25, 49, 81, 124, 192];
const VIDEO_RESOLUTIONS = [
  { value: "960x544", label: "960×544 · 横屏 16:9" },
  { value: "1280x720", label: "1280×720 · 高清横屏 16:9" },
  { value: "832x480", label: "832×480 · 轻快横屏" },
  { value: "720x1280", label: "720×1280 · 竖屏 9:16" }
];
const IMAGE_RESOLUTIONS = [
  { value: "512x512", label: "512×512 · 方形草图 1:1" },
  { value: "1024x1024", label: "1024×1024 · 高清方图 1:1" },
  { value: "1344x768", label: "1344×768 · 高清横屏 16:9" },
  { value: "768x1344", label: "768×1344 · 高清竖屏 9:16" },
  { value: "1024x576", label: "1024×576 · 轻快横屏 16:9" },
  { value: "768x1024", label: "768×1024 · 人像竖屏 3:4" },
  { value: "2048x2048", label: "2048×2048 · 2K 超清方图" }
];

const props = defineProps<{
  protocol: "openai-image" | "openai-video" | "openai-audio";
  audioCaps: ReturnType<typeof audioCapabilities>;
  isMiniMaxH3: boolean;
  modelValue: MediaTuningDraft;
}>();

const emit = defineEmits<{
  (e: "update:modelValue", value: MediaTuningDraft): void;
  (e: "apply-preset", key: "fast" | "balanced" | "high_quality"): void;
}>();
function field<K extends keyof MediaTuningDraft>(key: K) {
  return computed({
    get: () => props.modelValue[key],
    set: (value: MediaTuningDraft[K]) => emit("update:modelValue", { ...props.modelValue, [key]: value })
  });
}
const framesField = field("frames");
const fpsField = field("fps");
const resolutionField = field("resolution");
const stepsField = field("steps");
const nField = field("n");
const negativePromptField = field("negative_prompt");
const enhancePromptField = field("enhance_prompt");
const voiceField = field("voice");
const speedField = field("speed");
const formatField = field("response_format");

const libraryEnabled = computed(() => props.protocol === "openai-audio" && canUseVoiceLibrary(props.audioCaps));
const voices = useQuery({
  queryKey: ["tuning-voices"],
  enabled: libraryEnabled,
  staleTime: 0,
  gcTime: 0,
  queryFn: ({ signal }) => apiFetch<components["schemas"]["VoicesOutBody"]>("/api/gateway/voices", { signal })
});
const compatibleVoices = computed(() =>
  (voices.data.value?.items ?? []).filter(profile => supportsLibraryVoice(props.audioCaps, profile))
);
const speakers = computed(() => props.audioCaps.voice === "qwen" ? speakerOptions.qwen : []);
const hasDescriptionInput = computed(() => props.audioCaps.voice === "description" || props.audioCaps.voice === "style");
const hasVoiceSelect = computed(() => libraryEnabled.value || speakers.value.length > 0);
const isDualVoiceControl = computed(() => hasVoiceSelect.value && hasDescriptionInput.value);
const CUSTOM_VOICE_SENTINEL = "__custom_instruction__";
const customInstructionSelected = ref(false);

const isKnownSelectOption = computed(() => {
  const cur = voiceField.value;
  if (!cur) return true;
  return speakers.value.includes(cur) || compatibleVoices.value.some(profile => profile.name === cur);
});

watch(
  [voiceField, isDualVoiceControl, isKnownSelectOption],
  ([val, dual, known]) => {
    if (!dual) {
      customInstructionSelected.value = false;
      return;
    }
    if (val && !known) {
      customInstructionSelected.value = true;
    } else if (val && known) {
      customInstructionSelected.value = false;
    }
  },
  { immediate: true }
);

const unlistedVoice = computed(() => !isDualVoiceControl.value && Boolean(voiceField.value) && !isKnownSelectOption.value);

const selectVoiceModel = computed<string>({
  get() {
    if (isDualVoiceControl.value && (customInstructionSelected.value || (Boolean(voiceField.value) && !isKnownSelectOption.value))) {
      return CUSTOM_VOICE_SENTINEL;
    }
    return voiceField.value;
  },
  set(next: string) {
    if (next === CUSTOM_VOICE_SENTINEL) {
      customInstructionSelected.value = true;
      if (isKnownSelectOption.value) voiceField.value = "";
      return;
    }
    customInstructionSelected.value = false;
    voiceField.value = next;
  }
});

const showDescriptionTextarea = computed(() =>
  hasDescriptionInput.value && (!hasVoiceSelect.value || customInstructionSelected.value || (Boolean(voiceField.value) && !isKnownSelectOption.value))
);

const descriptionInputModel = computed<string>({
  get: () => voiceField.value,
  set: (next: string) => {
    if (isDualVoiceControl.value) customInstructionSelected.value = true;
    voiceField.value = next;
  }
});
</script>

<template>
  <!-- 视频模态 -->
  <template v-if="protocol === 'openai-video'">
    <div class="grid grid-cols-1 gap-2 sm:grid-cols-3">
      <button
        v-for="p in [
          { k: 'fast', t: '极速预览', s: isMiniMaxH3 ? '124帧 · 20步' : '49帧 · 20步' },
          { k: 'balanced', t: '均衡流畅', s: isMiniMaxH3 ? '124帧 · 30步' : '81帧 · 30步' },
          { k: 'high_quality', t: '影视高质', s: '124帧 · 50步' }
        ]"
        :key="p.k"
        type="button"
        class="tuning-choice tuning-tile"
        :aria-pressed="modelValue.preset === p.k"
        @click="emit('apply-preset', p.k as 'fast' | 'balanced' | 'high_quality')"
      >
        <div class="font-semibold">{{ p.t }}</div>
        <div class="mt-0.5 text-[11px] text-nexus-muted">{{ p.s }}</div>
      </button>
    </div>

    <div class="space-y-1.5">
      <span class="tuning-label">
        生成帧数（自动换算时长）
        <span v-if="isMiniMaxH3" class="text-amber-600 dark:text-amber-400">· MiniMax-H3 最低要求 124 帧，低帧已自动禁用</span>
      </span>
      <div class="grid grid-cols-2 gap-1.5 sm:grid-cols-3">
        <button
          type="button"
          class="tuning-choice"
          :aria-pressed="modelValue.frames === null"
          @click="framesField = null"
        >
          跟随默认
        </button>
        <button
          v-for="f in VIDEO_FRAMES"
          :key="f"
          type="button"
          :disabled="isMiniMaxH3 && f < 124"
          :title="isMiniMaxH3 && f < 124 ? 'MiniMax-H3 视频模型最低要求 124 帧，低于此值将无法推理' : ''"
          class="tuning-choice font-mono"
          :aria-pressed="modelValue.frames === f"
          @click="framesField = f"
        >
          {{ f }} 帧 (~{{ (f / (modelValue.fps || 24)).toFixed(1) }}秒)
        </button>
      </div>
    </div>

    <div class="grid grid-cols-1 items-end gap-3 sm:grid-cols-2">
      <div class="space-y-1">
        <span class="tuning-label">输出帧率</span>
        <div class="grid grid-cols-3 gap-1.5">
          <button
            v-for="fps in [null, 16, 24]"
            :key="String(fps)"
            type="button"
            class="tuning-choice"
            :aria-pressed="modelValue.fps === fps"
            @click="fpsField = fps"
          >
            {{ fps ? `${fps} 帧/秒` : "跟随默认" }}
          </button>
        </div>
      </div>
      <label class="space-y-1">
        <span class="tuning-label">去噪推理步数（{{ isMiniMaxH3 ? 2 : 1 }} ~ 200，留空自动）</span>
        <input
          v-model="stepsField"
          type="number"
          :min="isMiniMaxH3 ? 2 : 1"
          max="200"
          placeholder="例如 20 ~ 50"
          class="nexus-input font-mono"
        />
      </label>
    </div>

    <div class="space-y-1.5">
      <span class="tuning-label">默认输出画幅（横屏 16:9 / 竖屏 9:16）</span>
      <div class="grid grid-cols-1 gap-1.5 sm:grid-cols-2">
        <button
          type="button"
          class="tuning-choice"
          :aria-pressed="modelValue.resolution === ''"
          @click="resolutionField = ''"
        >
          跟随自动
        </button>
        <button
          v-for="res in VIDEO_RESOLUTIONS"
          :key="res.value"
          type="button"
          class="tuning-choice"
          :aria-pressed="modelValue.resolution === res.value"
          @click="resolutionField = res.value"
        >
          {{ res.label }}
        </button>
      </div>
    </div>
  </template>

  <!-- 图像模态 -->
  <template v-else-if="protocol === 'openai-image'">
    <div class="grid grid-cols-1 gap-2 sm:grid-cols-3">
      <button
        v-for="p in [
          { k: 'fast', t: '极速草图', s: '512×512 · 4步' },
          { k: 'balanced', t: '均衡画质', s: '1024×1024 · 12步' },
          { k: 'high_quality', t: '精细精绘', s: '1024×1024 · 28步' }
        ]"
        :key="p.k"
        type="button"
        class="tuning-choice tuning-tile"
        :aria-pressed="modelValue.preset === p.k"
        @click="emit('apply-preset', p.k as 'fast' | 'balanced' | 'high_quality')"
      >
        <div class="font-semibold">{{ p.t }}</div>
        <div class="mt-0.5 text-[11px] text-nexus-muted">{{ p.s }}</div>
      </button>
    </div>

    <div class="space-y-1.5">
      <span class="tuning-label">默认出图画幅（方图 / 横屏 16:9 / 竖屏 3:4）</span>
      <div class="grid grid-cols-1 gap-1.5 sm:grid-cols-2">
        <button
          type="button"
          class="tuning-choice"
          :aria-pressed="modelValue.resolution === ''"
          @click="resolutionField = ''"
        >
          模型最优默认
        </button>
        <button
          v-for="res in IMAGE_RESOLUTIONS"
          :key="res.value"
          type="button"
          class="tuning-choice"
          :aria-pressed="modelValue.resolution === res.value"
          @click="resolutionField = res.value"
        >
          {{ res.label }}
        </button>
      </div>
    </div>

    <div class="grid grid-cols-1 items-end gap-3 sm:grid-cols-2">
      <label class="space-y-1">
        <span class="tuning-label">推理步数（留空跟随模型最优）</span>
        <input v-model="stepsField" type="number" min="1" max="100" class="nexus-input font-mono" />
      </label>
      <label class="space-y-1">
        <span class="tuning-label">单次默认张数（1 ~ 4）</span>
        <select v-model="nField" class="nexus-select">
          <option :value="null">跟随默认（1 张）</option>
          <option :value="1">1 张</option>
          <option :value="2">2 张</option>
          <option :value="3">3 张</option>
          <option :value="4">4 张</option>
        </select>
      </label>
    </div>

    <div class="grid grid-cols-1 items-start gap-3 sm:grid-cols-2">
      <label class="space-y-1">
        <span class="tuning-label">AI 提示词自动扩写</span>
        <select v-model="enhancePromptField" class="nexus-select">
          <option value="">跟随客户端请求</option>
          <option value="on">默认开启（自动润色短句）</option>
          <option value="off">默认关闭（严格按原文出图）</option>
        </select>
      </label>
      <label class="space-y-1">
        <span class="tuning-label">默认反向提示词（过滤模糊/畸形/水印）</span>
        <input
          v-model="negativePromptField"
          type="text"
          maxlength="4000"
          placeholder="留空不设，例如：模糊, 低画质, 畸形手指, 水印"
          class="nexus-input"
        />
      </label>
    </div>
  </template>

  <!-- 音频与音乐模态（补齐快捷预设按钮） -->
  <p v-else-if="!audioCaps.speech" class="rounded-xl border border-nexus-border bg-nexus-elevated p-3 text-nexus-muted">
    转写服务的语言与输出格式在上传录音时动态指定，无需预配置合成参数。
  </p>
  <template v-else>
    <div class="grid grid-cols-1 gap-2 sm:grid-cols-3">
      <button
        v-for="p in [
          {
            k: 'fast',
            t: audioCaps.music ? '轻快编曲' : '明快播报',
            s: audioCaps.speed ? '1.15× 语速 · WAV' : '轻量快捷 · WAV'
          },
          {
            k: 'balanced',
            t: audioCaps.music ? '均衡流行' : '自然均衡',
            s: audioCaps.speed ? '1.0× 语速 · WAV' : '标准均衡 · WAV'
          },
          {
            k: 'high_quality',
            t: audioCaps.music ? '母带精制' : '舒缓精配',
            s: audioCaps.speed ? '0.95× 语速 · 无损 WAV' : '无损精配 · WAV'
          }
        ]"
        :key="p.k"
        type="button"
        class="tuning-choice tuning-tile"
        :aria-pressed="modelValue.preset === p.k"
        @click="emit('apply-preset', p.k as 'fast' | 'balanced' | 'high_quality')"
      >
        <div class="font-semibold">{{ p.t }}</div>
        <div class="mt-0.5 text-[11px] text-nexus-muted">{{ p.s }}</div>
      </button>
    </div>

    <div v-if="audioCaps.voice !== 'none' || libraryEnabled" class="space-y-1">
      <div class="flex flex-wrap items-center justify-between gap-1 font-medium text-nexus-secondary">
        <span>{{
          audioCaps.music
            ? "默认曲风、乐器与人声"
            : libraryEnabled || audioCaps.voice === "kokoro"
            ? "默认音色"
            : "默认音色指令"
        }}</span>
        <span class="font-mono">{{ modelValue.voice.length }} / 512</span>
      </div>
      <template v-if="audioCaps.voice === 'kokoro'">
        <input v-model="voiceField" aria-label="默认音色" class="nexus-input" list="tuning-kokoro-speakers" placeholder="例如 zf_xiaobei" />
        <datalist id="tuning-kokoro-speakers">
          <option v-for="name in speakerOptions.kokoro" :key="name" :value="name" />
        </datalist>
      </template>
      <select v-else-if="hasVoiceSelect" v-model="selectVoiceModel" class="nexus-select" aria-label="默认音色">
        <option value="">模型默认音色</option>
        <option v-if="unlistedVoice" :value="voiceField" disabled>
          当前设置 · {{ voiceField }}
        </option>
        <optgroup v-if="speakers.length" label="内置说话人">
          <option v-for="name in speakers" :key="name" :value="name">{{ name }}</option>
        </optgroup>
        <optgroup v-if="compatibleVoices.length" label="我的音色">
          <option v-for="profile in compatibleVoices" :key="profile.id" :value="profile.name">
            {{ profile.name }}（{{ profile.kind === "lora" ? "训练" : "克隆" }}）
          </option>
        </optgroup>
        <option v-if="isDualVoiceControl" :value="CUSTOM_VOICE_SENTINEL">自定义音色指令（手写描述）</option>
      </select>
      <p v-if="libraryEnabled && voices.isFetching.value" role="status" class="text-xs text-nexus-muted">
        正在读取我的音色…
      </p>
      <p v-else-if="libraryEnabled && voices.isError.value" role="status" class="text-xs text-amber-700 dark:text-amber-300">
        读取我的音色失败，已保留当前设置。
        <button type="button" class="underline" @click="voices.refetch()">重试</button>
      </p>
      <p v-else-if="libraryEnabled && !compatibleVoices.length" class="text-xs text-nexus-muted">
        我的音色中暂无适用于该模型的音色。
      </p>
      <p v-if="audioCaps.instructions === 'dialect'" class="text-xs text-nexus-muted">
        方言与情绪风格指令可在试验场或调用接口时通过 <code class="font-mono">instructions</code> 字段与参考录音同时传入。
      </p>
      <textarea
        v-if="showDescriptionTextarea"
        v-model="descriptionInputModel"
        :aria-label="audioCaps.music ? '默认曲风、乐器与人声' : '默认音色指令'"
        rows="3"
        maxlength="512"
        placeholder="例如：温暖女声配音；或音乐模型填「独立民谣木吉他、温暖女声、节奏舒缓，96 拍/分」"
        class="nexus-input resize-none"
      />
    </div>

    <div class="grid grid-cols-1 items-end gap-3 sm:grid-cols-2">
      <label v-if="audioCaps.speed" class="space-y-1">
        <span class="tuning-label">语速倍率（0.25 ~ 4.0）</span>
        <input
          v-model="speedField"
          type="number"
          step="0.05"
          min="0.25"
          max="4"
          placeholder="1.0"
          class="nexus-input font-mono"
        />
      </label>
      <label class="space-y-1">
        <span class="tuning-label">默认音频格式</span>
        <select v-model="formatField" class="nexus-select">
          <option value="">跟随默认（WAV 无损波形）</option>
          <option value="wav">WAV 无损波形</option>
          <option v-if="!audioCaps.builtin" value="mp3">MP3 压缩格式</option>
        </select>
      </label>
    </div>
  </template>
</template>

<style scoped src="./tuningFields.css"></style>
