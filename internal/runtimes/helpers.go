// 包 runtimes 的安全包名过滤、忽略模式清洗、FP8 原生仓识别与参数转义辅助函数。
package runtimes

import (
	"regexp"
	"sort"
	"strings"
)

var nativeFP8RepoRe = regexp.MustCompile(`(?i)(?:^|[^A-Z0-9])(?:FP8|NVFP4)(?:$|[^A-Z0-9])`)

// IsNativeFP8ModelRepo 判断仓库名是否为自带量化配置的原生 FP8 / NVFP4 权重仓（FP8 或 NVFP4 前后为非字母数字边界）。
// 配方层与脚本渲染层共用此判定，避免一侧隐藏量化选项、另一侧仍注入动态 --quantization fp8。
func IsNativeFP8ModelRepo(modelID string) bool {
	return nativeFP8RepoRe.MatchString(strings.TrimSpace(modelID))
}

// inferAudioPipelineKind 在调用方未显式指定工作流类型时，根据仓库名与依赖包统一推断音频家族标识。
// 全包仅维护此一处权威词表，避免 RenderMultimodalLauncher、ResolveMultimodalEnvProfile 与 defaultMultimodalPackages 漂移。
func inferAudioPipelineKind(repoID string, packages []string) string {
	sig := strings.ToLower(strings.TrimSpace(repoID) + " " + strings.Join(packages, " "))
	switch {
	case strings.Contains(sig, "minimax-music"):
		return "modular_minimax_music3"
	case strings.Contains(sig, "cosyvoice3"), strings.Contains(sig, "fun-cosyvoice"):
		return "cosyvoice3"
	case strings.Contains(sig, "indextts-2.5"), strings.Contains(sig, "indextts2.5"), strings.Contains(sig, "indextts-2_5"):
		return "indextts25"
	case strings.Contains(sig, "moss-tts"):
		return "moss_tts"
	case strings.Contains(sig, "acestep-v15-xl-turbo-diffusers"), strings.Contains(sig, "ace-step-v15-xl-turbo-diffusers"):
		return "acestep15_xl_turbo_diffusers"
	case strings.Contains(sig, "ace-step"), strings.Contains(sig, "acestep"):
		return "acestep15"
	case strings.Contains(sig, "dots.tts"), strings.Contains(sig, "dots-tts"):
		return "dots_tts_sglang_omni"
	case strings.Contains(sig, "yue2"):
		return "yue2"
	case strings.Contains(sig, "drama-3"):
		return "drama3_sglang_omni"
	case strings.Contains(sig, "qwen-tts"), strings.Contains(sig, "qwen3-tts"), strings.Contains(sig, "qwen_tts"):
		return "qwen_tts"
	case strings.Contains(sig, "voxcpm"):
		return "voxcpm"
	case strings.Contains(sig, "omnivoice"):
		return "omnivoice"
	case strings.Contains(sig, "chatterbox"):
		return "chatterbox"
	case strings.Contains(sig, "f5-tts"), strings.Contains(sig, "f5_tts"):
		return "f5_tts"
	case strings.Contains(sig, "kokoro"):
		return "kokoro"
	default:
		return ""
	}
}

func defaultMultimodalPackages(modality, pipeKind, modelID string) []string {
	pkgs := []string{"fastapi", "uvicorn", "huggingface_hub"}
	switch modality {
	case "image":
		pkgs = append(pkgs, "diffusers", "transformers", "accelerate", "safetensors", "pillow", "einops", "sentencepiece", "protobuf")
	case "video":
		pkgs = append(pkgs, "diffusers", "transformers", "accelerate", "safetensors", "pillow", "einops", "sentencepiece", "protobuf", "ftfy", "av", "imageio", "imageio-ffmpeg")
	default:
		effKind := strings.ToLower(strings.TrimSpace(pipeKind))
		if effKind == "" {
			effKind = inferAudioPipelineKind(modelID, nil)
		}
		switch effKind {
		case "drama3_sglang_omni", "zonos3_mini", "ming3_tts", "fish_s2_pro", "voxcpm2_sglang_omni", "qwen3_tts_sglang_omni", "qwen3_tts_06b_sglang_omni", "cosyvoice3_sglang_omni", "dots_tts_sglang_omni", "fun_asr_nano_sglang_omni":
			return []string{"huggingface_hub"}
		case "moss_tts":
			return []string{"fastapi", "uvicorn", "huggingface_hub", "accelerate", "safetensors", "soundfile"}
		case "cosyvoice3", "indextts25", "acestep15", "acestep15_xl_turbo", "yue2":
			return []string{"fastapi", "uvicorn", "huggingface_hub", "soundfile"}
		case "qwen_tts", "qwen3_tts", "qwen_tts_base":
			return []string{"fastapi", "uvicorn", "huggingface_hub", "soundfile", "qwen-tts"}
		case "voxcpm":
			return []string{"fastapi", "uvicorn", "huggingface_hub", "soundfile", "voxcpm"}
		case "omnivoice":
			return []string{"fastapi", "uvicorn", "huggingface_hub", "soundfile", "omnivoice"}
		case "kokoro", "chatterbox":
			return []string{"fastapi", "uvicorn", "huggingface_hub", "soundfile"}
		case "f5_tts":
			return []string{"fastapi", "uvicorn", "huggingface_hub", "soundfile", "f5-tts"}
		case "modular_minimax_music3", "acestep15_xl_turbo_diffusers":
			return append(pkgs, "transformers", "accelerate", "soundfile", "diffusers", "safetensors", "einops", "sentencepiece", "protobuf")
		default:
			return append(pkgs, "transformers", "accelerate", "soundfile")
		}
	}
	return pkgs
}

// InferAudioHubSpec 为社区一键导入的非转写音频仓库推断家族工作流与最小无污染依赖包列表（P1-062 / A23-02）。
func InferAudioHubSpec(repoID string) (pipelineKind string, packages []string) {
	kind := inferAudioPipelineKind(repoID, nil)
	switch kind {
	case "drama3_sglang_omni":
		return kind, []string{"huggingface_hub"}
	case "cosyvoice3", "indextts25", "acestep15", "yue2":
		return kind, []string{"soundfile"}
	case "moss_tts":
		return kind, []string{"accelerate", "safetensors", "soundfile"}
	case "qwen_tts":
		return kind, []string{"qwen-tts", "soundfile"}
	case "voxcpm":
		return kind, []string{"voxcpm", "soundfile"}
	case "omnivoice":
		return kind, []string{"omnivoice", "soundfile"}
	case "kokoro", "chatterbox":
		return kind, []string{"soundfile"}
	case "f5_tts":
		return kind, []string{"f5-tts", "soundfile"}
	case "modular_minimax_music3":
		return kind, []string{"diffusers", "transformers", "accelerate", "safetensors", "soundfile", "einops"}
	default:
		return "", []string{"transformers", "soundfile", "accelerate"}
	}
}

func isProtectedTorchExtPkg(low string) bool {
	for _, base := range []string{"torchvision", "torchaudio"} {
		if low == base {
			return true
		}
		if strings.HasPrefix(low, base) && len(low) > len(base) {
			switch low[len(base)] {
			case '=', '>', '<', '!', '~', '[':
				return true
			}
		}
	}
	return false
}

func sanitizePipList(raw []string) []string {
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		s := strings.TrimSpace(p)
		if s == "" || !safePipPkgRe.MatchString(s) {
			continue
		}
		// 严禁把 torchvision/torchaudio（含任意 PEP 440 版本符或可选扩展）放进无保护普通安装列表（由阶段 A.5 防毒锁版本补装）
		if isProtectedTorchExtPkg(strings.ToLower(s)) {
			continue
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func sanitizeIgnorePatterns(raw []string, preferFP16 bool) []string {
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, pat := range raw {
		s := strings.TrimSpace(pat)
		if s == "" || !safeIgnoreRe.MatchString(s) {
			continue
		}
		if preferFP16 && strings.EqualFold(s, "*.fp16.safetensors") {
			continue
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

func quoteShellArgs(items []string) string {
	quoted := make([]string, 0, len(items))
	for _, it := range items {
		quoted = append(quoted, `"`+it+`"`)
	}
	return strings.Join(quoted, " ")
}
