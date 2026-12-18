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

func defaultMultimodalPackages(modality, pipeKind, modelID string) []string {
	pkgs := []string{"fastapi", "uvicorn", "huggingface_hub"}
	switch modality {
	case "image":
		pkgs = append(pkgs, "diffusers", "transformers", "accelerate", "safetensors", "pillow", "einops", "sentencepiece", "protobuf")
	case "video":
		pkgs = append(pkgs, "diffusers", "transformers", "accelerate", "safetensors", "pillow", "einops", "sentencepiece", "protobuf", "ftfy", "av", "imageio", "imageio-ffmpeg")
	default:
		lowID := strings.ToLower(modelID)
		if pipeKind == "drama3_sglang_omni" || strings.Contains(lowID, "drama-3") {
			return []string{"huggingface_hub"}
		}
		if pipeKind == "moss_tts" || strings.Contains(lowID, "moss-tts") {
			return []string{"fastapi", "uvicorn", "huggingface_hub", "accelerate", "safetensors", "soundfile"}
		}
		if pipeKind == "cosyvoice3" || pipeKind == "indextts25" || pipeKind == "acestep15" || pipeKind == "yue2" ||
			strings.Contains(lowID, "cosyvoice3") || strings.Contains(lowID, "indextts-2.5") ||
			strings.Contains(lowID, "ace-step") || strings.Contains(lowID, "yue2") {
			return []string{"fastapi", "uvicorn", "huggingface_hub", "soundfile"}
		}
		pkgs = append(pkgs, "transformers", "accelerate", "soundfile")
		if pipeKind == "modular_minimax_music3" || strings.Contains(lowID, "minimax-music") {
			pkgs = append(pkgs, "diffusers", "safetensors", "einops", "sentencepiece", "protobuf")
		}
	}
	return pkgs
}

func sanitizePipList(raw []string) []string {
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		s := strings.TrimSpace(p)
		if s == "" || !safePipPkgRe.MatchString(s) {
			continue
		}
		// 严禁把 torchvision/torchaudio 放进无保护普通安装列表（由阶段 A.5 防毒锁版本补装）
		low := strings.ToLower(s)
		if low == "torchvision" || low == "torchaudio" || strings.HasPrefix(low, "torchvision==") || strings.HasPrefix(low, "torchaudio==") {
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
