<script setup lang="ts">
// 视频、图像、音频三模态参数热调表单子组件（补齐音频快捷预设按钮，与 TuningReconfigureModal 联动）
import { audioCapabilities, speakerOptions } from "../playground/audioCapabilities";

export interface MediaTuningDraft {
  preset: string;
  frames: number | null;
  fps: number | null;
  steps: string;
  resolution: string;
  n: number | null;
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
  { value: "1024x576", label: "1024×576 · 横屏 16:9" },
  { value: "768x1024", label: "768×1024 · 竖屏 3:4" }
];

defineProps<{
  protocol: "openai-image" | "openai-video" | "openai-audio";
  audioCaps: ReturnType<typeof audioCapabilities>;
  isMiniMaxH3: boolean;
  modelValue: MediaTuningDraft;
}>();

const emit = defineEmits<{
  (e: "apply-preset", key: "fast" | "balanced" | "high_quality"): void;
}>();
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
        class="rounded-xl border p-2.5 text-left transition"
        :class="modelValue.preset === p.k ? 'border-sky-500 bg-sky-500/10' : 'border-nexus-border bg-nexus-elevated'"
        @click="emit('apply-preset', p.k as 'fast' | 'balanced' | 'high_quality')"
      >
        <div class="font-semibold text-nexus-text">{{ p.t }}</div>
        <div class="mt-0.5 text-[10px] text-nexus-muted">{{ p.s }}</div>
      </button>
    </div>

    <div class="space-y-1.5">
      <span class="block text-nexus-muted">
        生成帧数（自动换算时长）
        <span v-if="isMiniMaxH3" class="text-amber-600 dark:text-amber-400">· MiniMax-H3 最低要求 124 帧，低帧已自动禁用</span>
      </span>
      <div class="grid grid-cols-2 gap-1.5 sm:grid-cols-3">
        <button
          type="button"
          class="rounded-lg border px-2 py-1.5 text-center transition"
          :class="modelValue.frames === null ? 'border-sky-500 bg-sky-500/15 text-sky-600 dark:text-sky-400' : 'border-nexus-border bg-nexus-elevated text-nexus-muted'"
          @click="modelValue.frames = null"
        >
          跟随默认
        </button>
        <button
          v-for="f in VIDEO_FRAMES"
          :key="f"
          type="button"
          :disabled="isMiniMaxH3 && f < 124"
          :title="isMiniMaxH3 && f < 124 ? 'MiniMax-H3 视频模型最低要求 124 帧，低于此值将无法推理' : ''"
          class="rounded-lg border px-2 py-1.5 text-center font-mono transition disabled:cursor-not-allowed disabled:opacity-35"
          :class="modelValue.frames === f ? 'border-sky-500 bg-sky-500/15 text-sky-600 dark:text-sky-400' : 'border-nexus-border bg-nexus-elevated text-nexus-muted'"
          @click="modelValue.frames = f"
        >
          {{ f }} 帧 (~{{ (f / (modelValue.fps || 24)).toFixed(1) }}秒)
        </button>
      </div>
    </div>

    <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
      <div class="space-y-1">
        <span class="block text-nexus-muted">输出帧率</span>
        <div class="flex gap-1.5">
          <button
            v-for="fps in [null, 16, 24]"
            :key="String(fps)"
            type="button"
            class="flex-1 rounded-xl border py-1.5 font-medium transition"
            :class="modelValue.fps === fps ? 'border-sky-500 bg-sky-500/15 text-sky-600 dark:text-sky-400' : 'border-nexus-border bg-nexus-elevated text-nexus-muted'"
            @click="modelValue.fps = fps"
          >
            {{ fps ? `${fps} 帧/秒` : "跟随默认" }}
          </button>
        </div>
      </div>
      <label class="space-y-1">
        <span class="text-nexus-muted">去噪推理步数（{{ isMiniMaxH3 ? 2 : 1 }} ~ 200，留空自动）</span>
        <input
          v-model="modelValue.steps"
          type="number"
          :min="isMiniMaxH3 ? 2 : 1"
          max="200"
          placeholder="例如 20 ~ 50"
          class="nexus-input font-mono"
        />
      </label>
    </div>

    <div class="space-y-1.5">
      <span class="block text-nexus-muted">默认输出画幅（横屏 16:9 / 竖屏 9:16）</span>
      <div class="flex flex-wrap gap-1.5">
        <button
          type="button"
          class="rounded-lg border px-2.5 py-1 transition"
          :class="modelValue.resolution === '' ? 'border-sky-500 bg-sky-500/15 text-sky-600 dark:text-sky-400' : 'border-nexus-border bg-nexus-elevated text-nexus-muted'"
          @click="modelValue.resolution = ''"
        >
          跟随自动
        </button>
        <button
          v-for="res in VIDEO_RESOLUTIONS"
          :key="res.value"
          type="button"
          class="rounded-lg border px-2.5 py-1 transition"
          :class="modelValue.resolution === res.value ? 'border-sky-500 bg-sky-500/15 text-sky-600 dark:text-sky-400' : 'border-nexus-border bg-nexus-elevated text-nexus-muted'"
          @click="modelValue.resolution = res.value"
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
        class="rounded-xl border p-2.5 text-left transition"
        :class="modelValue.preset === p.k ? 'border-sky-500 bg-sky-500/10' : 'border-nexus-border bg-nexus-elevated'"
        @click="emit('apply-preset', p.k as 'fast' | 'balanced' | 'high_quality')"
      >
        <div class="font-semibold text-nexus-text">{{ p.t }}</div>
        <div class="mt-0.5 text-[10px] text-nexus-muted">{{ p.s }}</div>
      </button>
    </div>

    <div class="space-y-1.5">
      <span class="block text-nexus-muted">默认出图画幅（方图 / 横屏 16:9 / 竖屏 3:4）</span>
      <div class="flex flex-wrap gap-1.5">
        <button
          type="button"
          class="rounded-lg border px-2.5 py-1 transition"
          :class="modelValue.resolution === '' ? 'border-sky-500 bg-sky-500/15 text-sky-600 dark:text-sky-400' : 'border-nexus-border bg-nexus-elevated text-nexus-muted'"
          @click="modelValue.resolution = ''"
        >
          模型最优默认
        </button>
        <button
          v-for="res in IMAGE_RESOLUTIONS"
          :key="res.value"
          type="button"
          class="rounded-lg border px-2.5 py-1 transition"
          :class="modelValue.resolution === res.value ? 'border-sky-500 bg-sky-500/15 text-sky-600 dark:text-sky-400' : 'border-nexus-border bg-nexus-elevated text-nexus-muted'"
          @click="modelValue.resolution = res.value"
        >
          {{ res.label }}
        </button>
      </div>
    </div>

    <div class="grid grid-cols-2 gap-3">
      <label class="space-y-1">
        <span class="text-nexus-muted">推理步数（留空跟随模型最优）</span>
        <input v-model="modelValue.steps" type="number" min="1" max="100" class="nexus-input font-mono" />
      </label>
      <label class="space-y-1">
        <span class="text-nexus-muted">单次默认张数（1 ~ 4）</span>
        <select v-model="modelValue.n" class="nexus-select">
          <option :value="null">跟随默认（1 张）</option>
          <option :value="1">1 张</option>
          <option :value="2">2 张</option>
          <option :value="3">3 张</option>
          <option :value="4">4 张</option>
        </select>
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
        class="rounded-xl border p-2.5 text-left transition"
        :class="modelValue.preset === p.k ? 'border-sky-500 bg-sky-500/10' : 'border-nexus-border bg-nexus-elevated'"
        @click="emit('apply-preset', p.k as 'fast' | 'balanced' | 'high_quality')"
      >
        <div class="font-semibold text-nexus-text">{{ p.t }}</div>
        <div class="mt-0.5 text-[10px] text-nexus-muted">{{ p.s }}</div>
      </button>
    </div>

    <label v-if="audioCaps.voice !== 'none'" class="block space-y-1">
      <div class="flex items-center justify-between text-nexus-muted">
        <span>{{
          audioCaps.music
            ? "默认曲风、乐器与人声"
            : ["kokoro", "qwen"].includes(audioCaps.voice)
            ? "默认说话人音色标识"
            : "默认音色指令"
        }}</span>
        <span class="font-mono">{{ modelValue.voice.length }} / 512</span>
      </div>
      <template v-if="audioCaps.voice === 'kokoro'">
        <input v-model="modelValue.voice" class="nexus-input" list="tuning-kokoro-speakers" placeholder="例如 zf_xiaobei" />
        <datalist id="tuning-kokoro-speakers">
          <option v-for="name in speakerOptions.kokoro" :key="name" :value="name" />
        </datalist>
      </template>
      <select v-else-if="audioCaps.voice === 'qwen'" v-model="modelValue.voice" class="nexus-select">
        <option value="">模型默认音色</option>
        <option v-for="name in speakerOptions.qwen" :key="name" :value="name">{{ name }}</option>
      </select>
      <textarea
        v-else
        v-model="modelValue.voice"
        rows="3"
        maxlength="512"
        placeholder="例如：温暖女声配音；或音乐模型填「独立民谣木吉他、温暖女声、节奏舒缓，96 拍/分」"
        class="nexus-input resize-none"
      />
    </label>

    <div class="grid grid-cols-2 gap-3">
      <label v-if="audioCaps.speed" class="space-y-1">
        <span class="text-nexus-muted">语速倍率（0.25 ~ 4.0）</span>
        <input
          v-model="modelValue.speed"
          type="number"
          step="0.05"
          min="0.25"
          max="4"
          placeholder="1.0"
          class="nexus-input font-mono"
        />
      </label>
      <label class="space-y-1">
        <span class="text-nexus-muted">默认音频格式</span>
        <select v-model="modelValue.response_format" class="nexus-select">
          <option value="">跟随默认（WAV 无损波形）</option>
          <option value="wav">WAV 无损波形</option>
          <option v-if="!audioCaps.builtin" value="mp3">MP3 压缩格式</option>
        </select>
      </label>
    </div>
  </template>
</template>
