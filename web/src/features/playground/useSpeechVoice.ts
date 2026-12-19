import { computed, ref, watch, type ComputedRef } from "vue";
import { apiFetch } from "@/shared/api/client";
import { musicStyle, speakerOptions, type audioCapabilities } from "./audioCapabilities";
import { kokoroSpeakerGroups } from "./kokoroSpeakers";

type Capabilities = ReturnType<typeof audioCapabilities>;
type SavedVoice = { id: string; name: string; kind: string; train_model: string };
type Design = { key: string; label: string; text: string };

const speechDesigns: Design[] = [
  { key: "gentle", label: "温柔女声", text: "温柔的年轻女声，语气亲切，语速舒缓" },
  { key: "steady", label: "沉稳男声", text: "沉稳的中年男声，音调偏低，吐字清晰" },
  { key: "bright", label: "活力旁白", text: "明快有活力的年轻女声，节奏轻快，适合旁白" }
];
const omniDesigns: Design[] = [
  { key: "gentle", label: "青年女声", text: "female, young adult, moderate pitch" },
  { key: "steady", label: "沉稳男声", text: "male, middle-aged, low pitch" },
  { key: "whisper", label: "轻声耳语", text: "female, young adult, whisper" }
];
const musicalStyles: Design[] = [
  { key: "folk", label: "民谣女声", text: musicStyle },
  { key: "rock", label: "摇滚男声", text: "rock, electric guitar, strong male vocal, 120 BPM" },
  { key: "choir", label: "流行合唱", text: "pop, piano, mixed choir, 100 BPM" }
];

export function useSpeechVoice(caps: ComputedRef<Capabilities>) {
  const selection = ref("");
  const customText = ref("");
  const voices = ref<SavedVoice[]>([]);
  const libraryState = ref<"loading" | "ready" | "error">("loading");
  const libraryEnabled = computed(() => caps.value.clone || Boolean(caps.value.trainFamily));
  const compatible = computed(() => voices.value.filter(v =>
    v.kind === "lora" ? v.train_model === caps.value.trainFamily : caps.value.clone
  ));
  const speakerGroups = computed(() => {
    if (caps.value.voice === "kokoro") return kokoroSpeakerGroups;
    if (caps.value.voice === "qwen") return [{ label: "模型说话人", speakers: speakerOptions.qwen.map(value => ({ label: value, value })) }];
    return [];
  });
  const designs = computed(() => {
    if (caps.value.music) return musicalStyles;
    if (caps.value.trainFamily === "omnivoice") return omniDesigns;
    if (caps.value.trainFamily === "voxcpm2" || (caps.value.builtin && caps.value.voice === "description")) return speechDesigns;
    return [];
  });
  const customAllowed = computed(() => designs.value.length > 0 || ["kokoro", "description"].includes(caps.value.voice));
  const customLabel = computed(() => {
    if (caps.value.voice === "kokoro") return "自定义或混合音色";
    if (caps.value.music) return "自定义人声与曲风";
    return caps.value.builtin ? "自定义音色描述" : "填写上游音色标识";
  });
  const savedVoice = computed(() => compatible.value.find(v => "saved:" + v.id === selection.value));
  const designText = computed(() => designs.value.find(v => "design:" + v.key === selection.value)?.text);
  const editorText = computed({
    get: () => designText.value ?? customText.value,
    set: (text: string) => {
      if (selection.value !== "attributes") select("custom");
      customText.value = text;
    }
  });
  const speaker = computed(() => speakerGroups.value.flatMap(g => g.speakers).find(v => v.value === selection.value));
  let legacyVoice = "";
  let request = 0;

  function select(value: string) {
    legacyVoice = "";
    selection.value = value;
    customText.value = "";
  }

  function resolveLegacyVoice() {
    if (!legacyVoice) return;
    const saved = compatible.value.find(v => v.name === legacyVoice);
    if (saved) select("saved:" + saved.id);
  }

  function updateVoices(values: SavedVoice[]) {
    request++;
    voices.value = values;
    libraryState.value = "ready";
    resolveLegacyVoice();
  }

  async function loadVoices() {
    const current = ++request;
    libraryState.value = "loading";
    try {
      const res = await apiFetch<{ items: SavedVoice[] | null }>("/api/gateway/voices");
      if (current !== request) return;
      updateVoices(res.items ?? []);
    } catch {
      if (current === request) libraryState.value = "error";
    }
  }
  watch(libraryEnabled, enabled => { if (enabled) void loadVoices(); }, { immediate: true });

  function restore(params: Record<string, unknown> = {}) {
    select("");
    const old = typeof params.voice === "string" ? params.voice : "";
    const key = typeof params.voice_selection === "string" ? params.voice_selection : "";
    if (key.startsWith("saved:") && libraryEnabled.value) {
      select(key);
      return;
    }
    if (key === "attributes" && caps.value.trainFamily === "omnivoice") {
      select(key);
      customText.value = old;
      return;
    }
    if (designs.value.some(v => "design:" + v.key === key)) {
      select(key);
      return;
    }
    const named = speakerGroups.value.flatMap(g => g.speakers).find(v => v.value.toLowerCase() === old.toLowerCase());
    if (named) {
      select(named.value);
      return;
    }
    const text =
      typeof params.voice_design === "string"
        ? params.voice_design
        : caps.value.instructions === "voice" && typeof params.instructions === "string"
        ? params.instructions
        : old;
    if (text && customAllowed.value) {
      select("custom");
      customText.value = text;
    }
    if (!key && old && libraryEnabled.value) {
      // 早期的训练/克隆记录只保存名称，这些模型当时无法发送自定义描述。
      if (caps.value.voice === "none" || caps.value.voice === "qwen") {
        select("saved:legacy");
      }
      legacyVoice = old;
      resolveLegacyVoice();
    }
  }

  function resolve(input: string) {
    const value = (savedVoice.value?.name ?? speaker.value?.value ?? designText.value ??
      (["custom", "attributes"].includes(selection.value) ? customText.value : "")).trim();
    const prefix = caps.value.trainFamily === "voxcpm2" && !savedVoice.value && Boolean(value);
    // MOSS-TTS v1.5 的音色描述走独立 instructions 字段，避免超过 32 字符被运行时按 language 静默丢弃。
    const asVoiceInstructions = caps.value.instructions === "voice" && !savedVoice.value && Boolean(value);
    return {
      input: prefix ? `(${value})${input}` : input,
      voice: prefix || asVoiceInstructions ? "" : value,
      instructions: asVoiceInstructions ? value : "",
      params: {
        ...(selection.value ? { voice_selection: selection.value } : {}),
        ...(prefix
          ? { voice_design: value }
          : asVoiceInstructions
          ? { instructions: value }
          : value
          ? { voice: value }
          : {})
      }
    };
  }

  return { selection, editorText, speakerGroups, designs, customAllowed, customLabel, compatible,
    libraryEnabled, libraryState, savedVoice, select, loadVoices, updateVoices, resolve, restore };
}
