// 包 recipes 的 Basalt v0.12.0（NVIDIA Blackwell 专属单包引擎）资源画像、显存账、系统内存与磁盘核算模块。
package recipes

import (
	"math"
	"strconv"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

const (
	// BasaltNVFP4Bytes 为 jesdga / SC117 Qwen4-35B-A3B-Basalt NVFP4 单包的精确字节数（32.02 GiB，全内置 PLE+视觉+MTP+DFlash 2）。
	BasaltNVFP4Bytes uint64 = 34384266513
	// BasaltMXFP8Bytes 为 jesdga / SC117 Qwen4-35B-A3B-Basalt MXFP8 单包的精确字节数（57.62 GiB，准 BF16 无损）。
	BasaltMXFP8Bytes uint64 = 61871688510
	// BasaltMuseGlimmerNVFP4Bytes 为 Muse Glimmer 1.5 30B Basalt NVFP4 单包的精确字节数（17.98 GiB，全内置主权重+视觉+DFlash 2）。
	BasaltMuseGlimmerNVFP4Bytes uint64 = 19307681427
	// BasaltMuseGlimmerSTQ35Bytes 为 Muse Glimmer 1.5 30B Basalt STQ-3.50bpw 单包的精确字节数（15.33 GiB）。
	BasaltMuseGlimmerSTQ35Bytes uint64 = 16457349867
	// BasaltMuseGlimmerSTQ30Bytes 为 Muse Glimmer 1.5 30B Basalt STQ-3.00bpw 单包的精确字节数（13.86 GiB）。
	BasaltMuseGlimmerSTQ30Bytes uint64 = 14886582970
	// BasaltMuseGlimmerSTQ25Bytes 为 Muse Glimmer 1.5 30B Basalt STQ-2.50bpw 单包的精确字节数（12.40 GiB）。
	BasaltMuseGlimmerSTQ25Bytes uint64 = 13313718850
	// BasaltMuseGlimmerSTQ20Bytes 为 Muse Glimmer 1.5 30B Basalt STQ-2.00bpw 单包的精确字节数（10.94 GiB）。
	BasaltMuseGlimmerSTQ20Bytes uint64 = 11742951883
	// basaltEngineDiskReserveGB 为 Basalt v0.12.0 二进制与运行库（含可选 cuBLAS 13）的保守磁盘占位（GB）。
	basaltEngineDiskReserveGB = 0.5
)

type basaltVariantSpec struct {
	Variant        string
	ExactBytes     uint64
	CoreVRAMGB     float64 // GPU 驻留主体显存（含内置 DFlash 2/MTP 头，不含 KV 与固定开销）
	DrafterVRAMGB  float64 // 关闭投机解码（drafter=off / spec=0）时可回收的草稿头显存（GiB）
	VisionVRAMGB   float64 // 开启 vision=dynamic 时的视觉编码器峰值工作区增量（GiB）
	RuntimeOverGB  float64
	RAMModePLEGB   float64 // ple_io=ram 全表锁内存预估主机内存需求（GiB）
	DirectPLEGB    float64 // ple_io=direct SSD 4KiB 直读预估主机内存需求（GiB）
	DefaultDiskGB  float64
	HasPLE         bool    // 是否具备 Qwen4 等大 n-gram PLE 词表（Muse Glimmer 稠密模型为 false）
}

var basaltVariantSpecs = map[string]basaltVariantSpec{
	"NVFP4": {
		Variant:       "NVFP4",
		ExactBytes:    BasaltNVFP4Bytes,
		CoreVRAMGB:    26.5,
		DrafterVRAMGB: 0.6,
		RuntimeOverGB: 3.0,
		RAMModePLEGB:  16.0,
		DirectPLEGB:   6.0,
		DefaultDiskGB: 36.0,
		HasPLE:        true,
	},
	"MXFP8": {
		Variant:       "MXFP8",
		ExactBytes:    BasaltMXFP8Bytes,
		CoreVRAMGB:    49.5,
		DrafterVRAMGB: 0.6,
		RuntimeOverGB: 3.0,
		RAMModePLEGB:  26.0,
		DirectPLEGB:   6.0,
		DefaultDiskGB: 61.0,
		HasPLE:        true,
	},
}

var basaltMuseGlimmerVariantSpecs = map[string]basaltVariantSpec{
	"NVFP4": {
		Variant:       "NVFP4",
		ExactBytes:    BasaltMuseGlimmerNVFP4Bytes,
		CoreVRAMGB:    16.4,
		DrafterVRAMGB: 1.74,
		VisionVRAMGB:  1.9,
		RuntimeOverGB: 2.65,
		RAMModePLEGB:  6.0,
		DirectPLEGB:   6.0,
		DefaultDiskGB: 20.0,
		HasPLE:        false,
	},
	"STQ-3.50BPW": {
		Variant:       "STQ-3.50BPW",
		ExactBytes:    BasaltMuseGlimmerSTQ35Bytes,
		CoreVRAMGB:    13.7,
		DrafterVRAMGB: 1.74,
		VisionVRAMGB:  1.9,
		RuntimeOverGB: 2.65,
		RAMModePLEGB:  6.0,
		DirectPLEGB:   6.0,
		DefaultDiskGB: 17.0,
		HasPLE:        false,
	},
	"STQ-3.00BPW": {
		Variant:       "STQ-3.00BPW",
		ExactBytes:    BasaltMuseGlimmerSTQ30Bytes,
		CoreVRAMGB:    12.2,
		DrafterVRAMGB: 1.74,
		VisionVRAMGB:  1.9,
		RuntimeOverGB: 2.65,
		RAMModePLEGB:  6.0,
		DirectPLEGB:   6.0,
		DefaultDiskGB: 15.5,
		HasPLE:        false,
	},
	"STQ-2.50BPW": {
		Variant:       "STQ-2.50BPW",
		ExactBytes:    BasaltMuseGlimmerSTQ25Bytes,
		CoreVRAMGB:    10.8,
		DrafterVRAMGB: 1.74,
		VisionVRAMGB:  1.9,
		RuntimeOverGB: 2.65,
		RAMModePLEGB:  6.0,
		DirectPLEGB:   6.0,
		DefaultDiskGB: 14.0,
		HasPLE:        false,
	},
	"STQ-2.00BPW": {
		Variant:       "STQ-2.00BPW",
		ExactBytes:    BasaltMuseGlimmerSTQ20Bytes,
		CoreVRAMGB:    9.3,
		DrafterVRAMGB: 1.74,
		VisionVRAMGB:  1.9,
		RuntimeOverGB: 2.65,
		RAMModePLEGB:  6.0,
		DirectPLEGB:   6.0,
		DefaultDiskGB: 12.5,
		HasPLE:        false,
	},
}

// isBasaltMuseGlimmerRecipe 判断 Basalt 配方是否属于 Muse Glimmer 1.5 30B 稠密家族。
func isBasaltMuseGlimmerRecipe(rec RecipeOut, params map[string]any) bool {
	return runtimes.IsBasaltMuseGlimmerRepo(resolveModelName(rec, params))
}

// isBasaltRecipe 判断配方是否由 Basalt 原生单包引擎承载。
func isBasaltRecipe(rec RecipeOut) bool {
	return ResolveAdapter(rec).EngineKind() == string(catalog.EngineBasalt)
}

// normalizeBasaltVariant 归一化 Basalt 权重档位（空串默认 NVFP4，白名单 NVFP4 / MXFP8 / STQ-*BPW）。
func normalizeBasaltVariant(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "", "NVFP4":
		return "NVFP4"
	case "MXFP8", "STQ-3.50BPW", "STQ-3.00BPW", "STQ-2.50BPW", "STQ-2.00BPW":
		return strings.ToUpper(strings.TrimSpace(raw))
	default:
		return strings.ToUpper(strings.TrimSpace(raw))
	}
}

// normalizeBasaltDrafter 归一化 Basalt 内置投机解码器（空串默认 dflash2，白名单 dflash2 / dmtp / mtp / off）。
func normalizeBasaltDrafter(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "dflash2":
		return "dflash2"
	case "dmtp", "mtp", "off":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// normalizeBasaltPLEIO 归一化 Basalt PLE 词表读取模式（空串默认 ram，白名单 ram / direct）。
func normalizeBasaltPLEIO(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "ram":
		return "ram"
	case "direct":
		return "direct"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// normalizeBasaltKVCache 归一化 Basalt KV 缓存精度（空串或 auto 默认 int8，兼容 k8v4 / k8v5 / fp8 / fp16 / nvfp4）。
func normalizeBasaltKVCache(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto", "int8":
		return "int8"
	case "fp16", "nvfp4", "k8v4", "k8v5", "fp8":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// normalizeBasaltVisionMode 归一化 Basalt 视觉模式（空串默认 off，兼容旧值 on 自动转为 dynamic）。
func normalizeBasaltVisionMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "off":
		return "off"
	case "on", "dynamic":
		return "dynamic"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// basaltKVScale 返回 Basalt 各 KV 缓存精度相对 FP16 的显存缩放比例。
func basaltKVScale(kvType string) float64 {
	switch normalizeBasaltKVCache(kvType) {
	case "nvfp4":
		return 0.30
	case "k8v4":
		return 0.40625
	case "k8v5":
		return 0.44
	case "int8", "fp8":
		return 0.52
	case "fp16":
		return 1.0
	default:
		return 0.52
	}
}

// parseBasaltMaxRunning 解析 Basalt 最大并发推理路数（同时兼容 parallel_slots 与 max_running，默认 4，范围 1..32）。
func parseBasaltMaxRunning(params, wf map[string]any) int {
	for _, src := range []map[string]any{params, wf} {
		if src == nil {
			continue
		}
		for _, key := range []string{"parallel_slots", "max_running"} {
			raw, exists := src[key]
			if !exists || raw == nil {
				continue
			}
			switch v := raw.(type) {
			case int:
				if v >= 1 && v <= 32 {
					return v
				}
			case int64:
				if v >= 1 && v <= 32 {
					return int(v)
				}
			case float64:
				if !math.IsNaN(v) && !math.IsInf(v, 0) && math.Trunc(v) == v && v >= 1 && v <= 32 {
					return int(v)
				}
			case string:
				clean := strings.TrimSpace(v)
				if clean == "" {
					continue
				}
				if n, err := strconv.Atoi(clean); err == nil && n >= 1 && n <= 32 {
					return n
				}
			}
		}
	}
	return 4
}

func resolveBasaltVariantSpec(rec RecipeOut, params map[string]any) basaltVariantSpec {
	raw := extractStringParam(params, rec.WorkflowJSON, "basalt_variant", "")
	if raw == "" {
		raw = extractStringParam(params, rec.WorkflowJSON, "quantization", rec.DefaultQuant)
	}
	norm := normalizeBasaltVariant(raw)
	if isBasaltMuseGlimmerRecipe(rec, params) {
		if spec, ok := basaltMuseGlimmerVariantSpecs[norm]; ok {
			return spec
		}
		return basaltMuseGlimmerVariantSpecs["NVFP4"]
	}
	if spec, ok := basaltVariantSpecs[norm]; ok {
		return spec
	}
	return basaltVariantSpecs["NVFP4"]
}

// basaltRecipeMemory 核算 Basalt v0.12.0 单包引擎在 NVFP4 / MXFP8 / STQ 下的显存明细：
// 综合主体权重、内置投机草稿头（off 减载）、多模态视觉开关（dynamic 增量）、上下文长度、KV 缓存精度与并发路数。
func basaltRecipeMemory(rec RecipeOut, params map[string]any, batch int, extraDelta float64) (VRAMBreakdown, string) {
	spec := resolveBasaltVariantSpec(rec, params)
	ctxTokens := extractIntParam(params, rec.WorkflowJSON, "ctx_size", 131072)
	if ctxTokens <= 0 {
		ctxTokens = 131072
	}
	kvType := normalizeBasaltKVCache(extractStringParam(params, rec.WorkflowJSON, "kv_cache_type", "int8"))
	drafter := normalizeBasaltDrafter(extractStringParam(params, rec.WorkflowJSON, "basalt_drafter", "dflash2"))
	vision := normalizeBasaltVisionMode(extractStringParam(params, rec.WorkflowJSON, "vision_mode", "off"))
	slots := max(max(1, batch), parseBasaltMaxRunning(params, rec.WorkflowJSON))

	weights := spec.CoreVRAMGB
	if drafter == "off" {
		drop := spec.DrafterVRAMGB
		if drop <= 0 {
			drop = 0.6
		}
		weights = maxFloat(1.0, weights-drop)
	}
	if vision == "dynamic" {
		vDelta := spec.VisionVRAMGB
		if vDelta <= 0 {
			vDelta = 1.1
		}
		weights += vDelta
	}

	var kvGiB float64
	if archKV, ok := modelKVCacheGiB(rec, params, ctxTokens, slots); ok {
		kvGiB = archKV
	} else {
		kvGiB = float64(ctxTokens) * 24576.0 * basaltKVScale(kvType) * float64(slots) / (1 << 30)
	}

	overhead := math.Max(1.0, spec.RuntimeOverGB+extraDelta)
	return memoryBreakdown(weights, kvGiB, overhead), "architecture"
}

// basaltRAMRequirement 评估 Basalt 在 ple_io=ram（全表锁内存）与 ple_io=direct（SSD 4KiB 直读）下的主机内存需求（GiB）。
// 对 Muse Glimmer 1.5 等不含 PLE 词表的稠密模型直接返回常规内存基线与 "standard" 模式。
func basaltRAMRequirement(rec RecipeOut, params map[string]any) (requiredRAMGB, directRAMGB float64, mode string) {
	spec := resolveBasaltVariantSpec(rec, params)
	if !spec.HasPLE {
		return roundTo(spec.DirectPLEGB, 1), roundTo(spec.DirectPLEGB, 1), "standard"
	}
	pleIO := normalizeBasaltPLEIO(extractStringParam(params, rec.WorkflowJSON, "basalt_ple_io", "ram"))
	if pleIO == "direct" {
		return roundTo(spec.DirectPLEGB, 1), roundTo(spec.DirectPLEGB, 1), "direct"
	}
	return roundTo(spec.RAMModePLEGB, 1), roundTo(spec.DirectPLEGB, 1), "ram"
}

// basaltDiskBreakdown 计算 Basalt 单包权重与引擎二进制的磁盘明细（GB）。
func basaltDiskBreakdown(rec RecipeOut, params map[string]any) (DiskBreakdown, float64) {
	spec := resolveBasaltVariantSpec(rec, params)
	exactGiB := float64(spec.ExactBytes) / (1 << 30)
	engineGB := basaltEngineDiskReserveGB
	minTotal := roundTo(exactGiB*1.05+engineGB, 1)
	total := roundTo(maxFloat(spec.DefaultDiskGB, minTotal), 1)
	weightsGB := roundTo(maxFloat(0, total-engineGB), 1)
	total = roundTo(weightsGB+engineGB, 1)
	return DiskBreakdown{
		WeightsGB: weightsGB,
		EngineGB:  engineGB,
	}, total
}

// normalizeBasaltDeployParams 将 Basalt 部署/重配参数归一化（兼容旧值 vision_mode=on -> dynamic，统一档位大小写），
// 确保落库 params_json 与远端启动脚本口径一致。
func normalizeBasaltDeployParams(rec RecipeOut, params map[string]any) {
	if params == nil || !isBasaltRecipe(rec) {
		return
	}
	if raw, ok := params["vision_mode"]; ok && raw != nil {
		if s := strings.TrimSpace(toString(raw)); s != "" {
			params["vision_mode"] = normalizeBasaltVisionMode(s)
		}
	}
	if raw, ok := params["basalt_variant"]; ok && raw != nil {
		if s := strings.TrimSpace(toString(raw)); s != "" {
			params["basalt_variant"] = normalizeBasaltVariant(s)
		}
	}
	if raw, ok := params["basalt_drafter"]; ok && raw != nil {
		if s := strings.TrimSpace(toString(raw)); s != "" {
			params["basalt_drafter"] = normalizeBasaltDrafter(s)
		}
	}
	if raw, ok := params["basalt_ple_io"]; ok && raw != nil {
		if s := strings.TrimSpace(toString(raw)); s != "" {
			params["basalt_ple_io"] = normalizeBasaltPLEIO(s)
		}
	}
	if raw, ok := params["kv_cache_type"]; ok && raw != nil {
		if s := strings.TrimSpace(toString(raw)); s != "" {
			params["kv_cache_type"] = normalizeBasaltKVCache(s)
		}
	}
}

// mergeBasaltTopLevelParams 将请求体顶层可选的 basalt_variant / basalt_drafter / basalt_ple_io 安全并入 params 映射（不覆盖 params 中显式提供的非空值）。
func mergeBasaltTopLevelParams(params map[string]any, variant, drafter, pleIO string) map[string]any {
	v := strings.TrimSpace(variant)
	d := strings.TrimSpace(drafter)
	p := strings.TrimSpace(pleIO)
	if v == "" && d == "" && p == "" {
		return params
	}
	out := cloneParamsMap(params)
	if v != "" && strings.TrimSpace(toString(out["basalt_variant"])) == "" {
		out["basalt_variant"] = v
	}
	if d != "" && strings.TrimSpace(toString(out["basalt_drafter"])) == "" {
		out["basalt_drafter"] = d
	}
	if p != "" && strings.TrimSpace(toString(out["basalt_ple_io"])) == "" {
		out["basalt_ple_io"] = p
	}
	return out
}
