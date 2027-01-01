import { kokoroSpeakerGroups } from "./kokoroSpeakers";

type VoiceControl = "none" | "kokoro" | "qwen" | "description" | "style";
interface AudioControls {
  voice: VoiceControl;
  speed: boolean;
  /** 支持用「我的音色」里的参考录音克隆声音 */
  clone?: boolean;
  /** 必须提供参考录音音色才允许发起合成（不接受空默认音色） */
  requiresClone?: boolean;
  /** 可使用哪一类「模型训练」得到的专属音色 */
  trainFamily?: "voxcpm2" | "omnivoice" | "qwen3tts";
  /** 是否通过独立 instructions 字段传递音色描述（voice）或方言/风格指令（dialect） */
  instructions?: "voice" | "dialect";
  /** 是否固定走 SGLang Omni 高并发后端（禁用训练音色 lora_id 与非法 steps） */
  sglangOmni?: boolean;
}

const builtin: Record<string, AudioControls> = {
  "openbmb/voxcpm2": { voice: "none", speed: false, clone: true, trainFamily: "voxcpm2" },
  "qwen/qwen3-tts-12hz-1.7b-base": { voice: "none", speed: false, clone: true, requiresClone: true },
  "qwen/qwen3-tts-12hz-0.6b-base": { voice: "none", speed: false, clone: true, requiresClone: true, sglangOmni: true },
  "qwen/qwen3-tts-12hz-1.7b-customvoice": { voice: "qwen", speed: false, trainFamily: "qwen3tts" },
  "k2-fsa/omnivoice": { voice: "description", speed: true, clone: true, trainFamily: "omnivoice" },
  "qwen/qwen3-tts-12hz-1.7b-voicedesign": { voice: "description", speed: false, trainFamily: "qwen3tts" },
  "funaudiollm/fun-cosyvoice3-0.5b-2512": { voice: "none", speed: false, clone: true, requiresClone: true, instructions: "dialect" },
  "indexteam/indextts-2.5": { voice: "none", speed: true, clone: true, requiresClone: true },
  "openmoss-team/moss-tts-v1.5": { voice: "description", speed: false, clone: true, instructions: "voice" },
  "fishaudio/drama-3-int4": { voice: "none", speed: false, clone: true, sglangOmni: true },
  "fishaudio/s2-pro": { voice: "none", speed: false, clone: true, sglangOmni: true },
  "zyphra/zonos3-mini": { voice: "none", speed: false, clone: true, sglangOmni: true },
  "inclusionai/ming-3.0-tts-0.5b": { voice: "none", speed: false, clone: true, sglangOmni: true },
  "dots-studio/dots.tts-mf": { voice: "none", speed: false, clone: true, sglangOmni: true },
  "resembleai/chatterbox": { voice: "none", speed: false, clone: true },
  "swivid/f5-tts": { voice: "none", speed: true },
  "minimaxai/minimax-music3": { voice: "style", speed: false },
  "ace-step/ace-step1.5": { voice: "style", speed: false },
  "ace-music/ace-step1.5": { voice: "style", speed: false },
  "ace-music/acestep-v15-xl-turbo": { voice: "style", speed: false },
  "ace-music/acestep-v15-xl-turbo-diffusers": { voice: "style", speed: false },
  "m-a-p/yue2-3b": { voice: "style", speed: false },
  "hexgrad/kokoro-82m": { voice: "kokoro", speed: true }
};

export type PlaygroundTabKey = "chat" | "image" | "video" | "audio" | "transcription";

const TRANSCRIPTION_PROTOCOLS = new Set([
  "audio-transcriptions",
  "openai-audio-transcriptions",
  "audio-transcription",
  "openai-audio-transcription"
]);

const SPEECH_PROTOCOLS = new Set(["audio-speech", "openai-audio-speech"]);

const TRANSCRIPTION_MODEL_PATTERN = /(whisper|qwen3[-_]?asr|fun[-_]?asr|paraformer|sensevoice|\basr\b|语音转写|自动语音识别)/i;

const SGLANG_OMNI_RECIPE_PATTERN = /(?:^model-(?:voxcpm2|qwen3-tts|cosyvoice3|qwen3-tts-06b)-l4$|-sglang-omni$|drama-3|zonos3|ming-30-tts|fish-s2-pro|dots-tts)/i;

/** 判断网关协议是否属于语音识别转写（ASR，兼容单复数命名） */
export function isTranscriptionProtocol(protocol?: string | null): boolean {
  const norm = (protocol || "").trim().toLowerCase();
  if (!norm) return false;
  return TRANSCRIPTION_PROTOCOLS.has(norm) || norm.includes("transcription");
}

/** 判断模型名称或标识是否属于语音识别转写（ASR）家族 */
export function isTranscriptionModelName(modelName?: string | null): boolean {
  return TRANSCRIPTION_MODEL_PATTERN.test((modelName || "").trim());
}

export function audioCapabilities(model: string, protocol: string, recipeId?: string | null) {
  const name = model.trim().toLowerCase();
  const known = builtin[name] ?? (!name.includes("/") ? Object.entries(builtin).find(([id]) => id.split("/")[1] === name)?.[1] : undefined);
  const controls = recipeId === null || recipeId?.startsWith("recipe-") ? undefined : known;
  const onlyTranscription = isTranscriptionProtocol(protocol) || (!controls && isTranscriptionModelName(name));
  const onlySpeech = SPEECH_PROTOCOLS.has((protocol || "").trim().toLowerCase());
  const music = controls?.voice === "style";
  const isSglangOmni = Boolean(controls?.sglangOmni) || SGLANG_OMNI_RECIPE_PATTERN.test((recipeId || "").trim());
  return {
    builtin: Boolean(controls),
    speech: !onlyTranscription,
    transcription: onlyTranscription || (!controls && !onlySpeech && Boolean(name)),
    music,
    lyrics: music,
    duration: music,
    sglangOmni: isSglangOmni,
    steps: !controls || (music && controls !== builtin["m-a-p/yue2-3b"]) || (!isSglangOmni && controls === builtin["openbmb/voxcpm2"]),
    seed: !controls || music,
    voice: controls?.voice ?? "description",
    speed: controls?.speed ?? true,
    clone: Boolean(controls?.clone),
    requiresClone: Boolean(controls?.requiresClone),
    // SGLang Omni 高并发后端不支持训练音色（lora_id）热加载，显式清空 trainFamily 防误发
    trainFamily: isSglangOmni ? "" : (controls?.trainFamily ?? ""),
    instructions: (controls?.instructions ?? "") as "" | "voice" | "dialect"
  };
}

export function deploymentAudioProtocol(access?: string, tuning?: string) {
  const explicit = [access, tuning].find((p) => {
    const norm = (p || "").trim().toLowerCase();
    return Boolean(norm) && (SPEECH_PROTOCOLS.has(norm) || isTranscriptionProtocol(norm));
  });
  return explicit ?? access ?? tuning ?? "openai-audio";
}

/** 精确解析五模态试验场页签（语音转写一等公民，绝不误落至语音合成页签） */
export function playgroundModality(access?: string, tuning?: string, modelName?: string): PlaygroundTabKey {
  const protocol = deploymentAudioProtocol(access, tuning || "openai-chat").trim().toLowerCase();
  if (isTranscriptionProtocol(protocol)) return "transcription";
  if (protocol.includes("audio")) {
    return isTranscriptionModelName(modelName) ? "transcription" : "audio";
  }
  if (protocol.includes("image")) return "image";
  if (protocol.includes("video")) return "video";
  return "chat";
}

/** 将五模态页签安全映射到兼容草稿字段（配合路由查询参数实现双保险直达） */
export function toCompatibleDraftModality(tab: PlaygroundTabKey): "chat" | "image" | "video" | "audio" {
  return tab === "transcription" ? "audio" : tab;
}

export const speechSample = "欢迎来到星穹算力台二代。";
export const musicSample = "[verse]\n夜风掠过海岸线，星光落在浪花间\n[chorus]\n扬起风帆奔向明天";
export const musicStyle = "indie folk, acoustic guitar, warm female vocal, 96 BPM";
/** 声音克隆必需型 TTS 示例中用于替换的已登记音色占位标识 */
export const CLONE_VOICE_PLACEHOLDER = "YOUR_REGISTERED_VOICE";
/** 声音克隆必需型 TTS 的前置条件统一中文说明 */
export const CLONE_VOICE_PRECONDITION_HINT =
  `前置说明：该声音克隆模型必须提供参考录音音色，请先在「我的音色」上传并登记参考录音，再将 voice 中的 ${CLONE_VOICE_PLACEHOLDER} 替换为已登记音色名称（若已在部署热调中设置合法默认参考音色，可省略 voice 沿用默认）。`;
export const speakerOptions = {
  kokoro: kokoroSpeakerGroups.flatMap(group => group.speakers.map(speaker => speaker.value)),
  qwen: ["Vivian", "Serena", "Uncle_Fu", "Dylan", "Eric", "Ryan", "Aiden", "Ono_Anna", "Sohee"]
};

export function validSpeaker(voice: VoiceControl, value: string) {
  const name = value.trim().toLowerCase();
  if (["", "default", "alloy", "nova", "shimmer", "echo", "onyx", "fable"].includes(name)) return true;
  if (voice === "qwen") return speakerOptions.qwen.some(v => v.toLowerCase() === name);
  return voice !== "kokoro" || name.split(",").every(v => /^[a-z]{2}_[a-z0-9]+$/.test(v));
}
