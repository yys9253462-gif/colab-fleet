import type { components } from "@/shared/api/schema.generated";
import type { audioCapabilities } from "../playground/audioCapabilities";

type VoiceControls = Pick<ReturnType<typeof audioCapabilities>, "speech" | "clone" | "trainFamily" | "voice">;
type LibraryVoice = Pick<components["schemas"]["VoiceProfile"], "kind" | "train_model">;

export function canUseVoiceLibrary(caps: VoiceControls): boolean {
  return caps.speech !== false && (caps.clone || Boolean(caps.trainFamily));
}

export function supportsLibraryVoice(caps: VoiceControls, profile: LibraryVoice): boolean {
  if (!canUseVoiceLibrary(caps)) return false;
  if (profile.kind === "clone") return caps.clone;
  return profile.kind === "lora" && Boolean(caps.trainFamily) && profile.train_model === caps.trainFamily;
}

// 热调接口整份覆盖配置。音色库只决定可选项，读取中或读取失败均不应重置已保存的名称。
export function persistedVoice(caps: VoiceControls, value?: string | null): string | undefined {
  if (caps.speech === false || (caps.voice === "none" && !canUseVoiceLibrary(caps))) return undefined;
  return value?.trim() || undefined;
}
