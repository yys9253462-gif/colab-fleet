// 包 runtimes 的安全包名过滤、忽略模式清洗、FP8 原生仓识别与参数转义辅助函数。
package runtimes

import (
	"sort"
	"strings"
)

func isNativeFP8ModelRepo(modelID string) bool {
	low := strings.ToLower(strings.TrimSpace(modelID))
	return strings.Contains(low, "-fp8") || strings.Contains(low, "_fp8") || strings.HasSuffix(low, "fp8")
}

func defaultMultimodalPackages(modality, pipeKind, modelID string) []string {
	pkgs := []string{"fastapi", "uvicorn", "huggingface_hub"}
	switch modality {
	case "image":
		pkgs = append(pkgs, "diffusers", "transformers", "accelerate", "safetensors", "pillow", "einops", "sentencepiece", "protobuf")
	case "video":
		pkgs = append(pkgs, "diffusers", "transformers", "accelerate", "safetensors", "pillow", "einops", "sentencepiece", "protobuf", "ftfy", "av", "imageio", "imageio-ffmpeg")
	default:
		pkgs = append(pkgs, "transformers", "accelerate", "soundfile")
		if pipeKind == "modular_minimax_music3" || strings.Contains(strings.ToLower(modelID), "minimax-music") {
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
