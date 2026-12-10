package catalog

import (
	"errors"
	"regexp"
	"slices"
	"strings"
)

// AudioControls describe parameters consumed by the built-in speech runtime.
// Callers establish built-in recipe identity before looking up these defaults.
type AudioControls struct {
	Speed, Steps, Seed bool
	// Clone 是否支持用「我的音色」里的参考录音克隆声音。
	Clone bool
	// TrainFamily 可加载哪一类训练音色（voxcpm2 / omnivoice / qwen3tts），空表示不支持。
	TrainFamily string
	voice string
}

func (c AudioControls) Validate(voice, format string, speed float64, hasSteps, hasSeed bool) error {
	switch {
	case format != "" && !strings.EqualFold(strings.TrimSpace(format), "wav"):
		return errors.New("该内置音频模型仅输出 WAV，请使用 response_format=wav")
	case !c.AcceptsVoice(voice):
		return errors.New("该模型不支持此音色，请选择模型提供的音色或使用默认音色")
	case !c.Speed && speed != 1:
		return errors.New("该模型不支持调整语速，请省略 speed 或设为 1")
	case c.Speed && (speed < 0.25 || speed > 4.0):
		return errors.New("语速 speed 需在 0.25~4.0 之间")
	case hasSteps && !c.Steps:
		return errors.New("该模型不支持调整推理步数，请省略 steps")
	case hasSeed && !c.Seed:
		return errors.New("该模型不支持指定随机种子，请省略 seed")
	}
	return nil
}

func BuiltinAudioControls(model string) AudioControls {
	switch strings.ToLower(strings.TrimSpace(model)) {
	case "hexgrad/kokoro-82m", "kokoro-82m":
		return AudioControls{Speed: true, voice: "kokoro"}
	case "qwen/qwen3-tts-12hz-1.7b-customvoice", "qwen3-tts-12hz-1.7b-customvoice":
		return AudioControls{voice: "qwen", TrainFamily: "qwen3tts"}
	case "qwen/qwen3-tts-12hz-1.7b-voicedesign", "qwen3-tts-12hz-1.7b-voicedesign":
		return AudioControls{voice: "description", TrainFamily: "qwen3tts"}
	case "k2-fsa/omnivoice", "omnivoice":
		return AudioControls{Speed: true, Clone: true, voice: "description", TrainFamily: "omnivoice"}
	case "minimaxai/minimax-music3", "minimax-music3":
		return AudioControls{Steps: true, Seed: true, voice: "description"}
	case "resembleai/chatterbox", "chatterbox":
		return AudioControls{Clone: true}
	case "swivid/f5-tts", "f5-tts":
		return AudioControls{Speed: true}
	case "openbmb/voxcpm2", "voxcpm2":
		return AudioControls{Steps: true, Clone: true, TrainFamily: "voxcpm2"}
	default:
		return AudioControls{}
	}
}

var kokoroSpeakers = regexp.MustCompile(`^[a-z]{2}_[a-z0-9]+(,[a-z]{2}_[a-z0-9]+)*$`)

func (c AudioControls) AcceptsVoice(voice string) bool {
	v := strings.ToLower(strings.TrimSpace(voice))
	if slices.Contains([]string{"", "default", "alloy", "nova", "shimmer", "echo", "onyx", "fable"}, v) {
		return true
	}
	switch c.voice {
	case "description":
		return true
	case "kokoro":
		return kokoroSpeakers.MatchString(v)
	case "qwen":
		return slices.Contains([]string{"vivian", "serena", "uncle_fu", "dylan", "eric", "ryan", "aiden", "ono_anna", "sohee"}, v)
	}
	return false
}

// TrainModelLabel 训练模型系列的中文名。
func TrainModelLabel(family string) string {
	switch family {
	case "voxcpm2":
		return "VoxCPM2"
	case "omnivoice":
		return "OmniVoice"
	case "qwen3tts":
		return "Qwen3-TTS（CustomVoice 或 VoiceDesign）"
	}
	return family
}
