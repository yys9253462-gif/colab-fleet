// 包 colab 提供谷歌协作笔记本（Google Colab）开放授权、隧道控制面客户端、显卡规格表与原生 WebSocket-SSH 隧道管理器。
package colab

import (
	"crypto/rand"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

const (
	// 加速器类别常量：云端显卡、张量处理器、无卡处理器、自有远程主机显卡。
	AcceleratorKindGPU = "gpu"
	AcceleratorKindTPU = "tpu"
	AcceleratorKindCPU = "cpu"
	AcceleratorKindSSH = "ssh"

	// 默认单卡合理计算单元费率围栏上下界比例（用于账单滞后过渡保护与合理区间判定）。
	DefaultMinRateRatio = 0.5
	DefaultMaxRateRatio = 1.6
)

// GPUSpec 描述单档谷歌协作笔记本或自有显卡的标准硬件、真实物理可用显存/内存/磁盘与权威计算单元参考费率规格。
type GPUSpec struct {
	Label           string  `json:"label"`
	CanonicalTier   string  `json:"canonical_tier"`
	Accelerator     string  `json:"accelerator"`
	AcceleratorKind string  `json:"accelerator_kind"`
	VRAMGB          float64 `json:"vram_gb"`
	UsableVRAMGB    float64 `json:"usable_vram_gb"`
	UsableRAMGB     float64 `json:"usable_ram_gb"`
	DiskGB          float64 `json:"disk_gb"`
	UsableDiskGB    float64 `json:"usable_disk_gb"`
	CUPerHour       float64 `json:"cu_per_hour"`
	MinRateRatio    float64 `json:"min_rate_ratio"`
	MaxRateRatio    float64 `json:"max_rate_ratio"`
	SupportsHighMem bool    `json:"supports_high_mem"`
}

var (
	specT4 = GPUSpec{
		Label:           "T4-16GB",
		CanonicalTier:   "T4-16GB",
		Accelerator:     "T4",
		AcceleratorKind: AcceleratorKindGPU,
		VRAMGB:          16.0,
		UsableVRAMGB:    15.00,
		UsableRAMGB:     12.0,
		DiskGB:          195.0,
		UsableDiskGB:    175.0,
		CUPerHour:       1.32,
		MinRateRatio:    DefaultMinRateRatio,
		MaxRateRatio:    DefaultMaxRateRatio,
		SupportsHighMem: true,
	}
	specL4 = GPUSpec{
		Label:           "L4-24GB",
		CanonicalTier:   "L4-24GB",
		Accelerator:     "L4",
		AcceleratorKind: AcceleratorKindGPU,
		VRAMGB:          24.0,
		UsableVRAMGB:    22.49,
		UsableRAMGB:     50.0,
		DiskGB:          195.0,
		UsableDiskGB:    195.0,
		CUPerHour:       2.73,
		MinRateRatio:    DefaultMinRateRatio,
		MaxRateRatio:    DefaultMaxRateRatio,
		SupportsHighMem: false,
	}
	specA100_40 = GPUSpec{
		Label:           "A100-40GB",
		CanonicalTier:   "A100-40GB",
		Accelerator:     "A100",
		AcceleratorKind: AcceleratorKindGPU,
		VRAMGB:          40.0,
		UsableVRAMGB:    39.59,
		UsableRAMGB:     80.0,
		DiskGB:          195.0,
		UsableDiskGB:    195.0,
		CUPerHour:       11.77,
		MinRateRatio:    DefaultMinRateRatio,
		MaxRateRatio:    DefaultMaxRateRatio,
		SupportsHighMem: true,
	}
	specA100_80 = GPUSpec{
		Label:           "A100-80GB",
		CanonicalTier:   "A100-80GB",
		Accelerator:     "A100",
		AcceleratorKind: AcceleratorKindGPU,
		VRAMGB:          80.0,
		UsableVRAMGB:    79.15,
		UsableRAMGB:     160.0,
		DiskGB:          195.0,
		UsableDiskGB:    195.0,
		CUPerHour:       14.50,
		MinRateRatio:    DefaultMinRateRatio,
		MaxRateRatio:    DefaultMaxRateRatio,
		SupportsHighMem: true,
	}
	specH100 = GPUSpec{
		Label:           "H100-80GB",
		CanonicalTier:   "H100-80GB",
		Accelerator:     "H100",
		AcceleratorKind: AcceleratorKindGPU,
		VRAMGB:          80.0,
		UsableVRAMGB:    79.15,
		UsableRAMGB:     160.0,
		DiskGB:          195.0,
		UsableDiskGB:    195.0,
		CUPerHour:       19.60,
		MinRateRatio:    DefaultMinRateRatio,
		MaxRateRatio:    DefaultMaxRateRatio,
		SupportsHighMem: false,
	}
	specG4 = GPUSpec{
		Label:           "G4-Blackwell-96GB",
		CanonicalTier:   "G4-Blackwell-96GB",
		Accelerator:     "G4",
		AcceleratorKind: AcceleratorKindGPU,
		VRAMGB:          96.0,
		UsableVRAMGB:    95.59,
		UsableRAMGB:     170.0,
		DiskGB:          195.0,
		UsableDiskGB:    195.0,
		CUPerHour:       12.35,
		MinRateRatio:    DefaultMinRateRatio,
		MaxRateRatio:    DefaultMaxRateRatio,
		SupportsHighMem: false,
	}
	specV5E1 = GPUSpec{
		Label:           "V5E1",
		CanonicalTier:   "V5E1",
		Accelerator:     "V5E1",
		AcceleratorKind: AcceleratorKindTPU,
		VRAMGB:          16.0,
		UsableVRAMGB:    16.00,
		UsableRAMGB:     45.0,
		DiskGB:          195.0,
		UsableDiskGB:    195.0,
		CUPerHour:       2.00,
		MinRateRatio:    DefaultMinRateRatio,
		MaxRateRatio:    DefaultMaxRateRatio,
		SupportsHighMem: false,
	}
	specV6E1 = GPUSpec{
		Label:           "V6E1",
		CanonicalTier:   "V6E1",
		Accelerator:     "V6E1",
		AcceleratorKind: AcceleratorKindTPU,
		VRAMGB:          32.0,
		UsableVRAMGB:    32.00,
		UsableRAMGB:     90.0,
		DiskGB:          195.0,
		UsableDiskGB:    195.0,
		CUPerHour:       3.50,
		MinRateRatio:    DefaultMinRateRatio,
		MaxRateRatio:    DefaultMaxRateRatio,
		SupportsHighMem: false,
	}
	specRTX4090 = GPUSpec{
		Label:           "RTX-4090",
		CanonicalTier:   "RTX-4090",
		Accelerator:     "NONE",
		AcceleratorKind: AcceleratorKindSSH,
		VRAMGB:          24.0,
		UsableVRAMGB:    24.00,
		UsableRAMGB:     32.0,
		DiskGB:          500.0,
		UsableDiskGB:    450.0,
		CUPerHour:       0.0,
		MinRateRatio:    DefaultMinRateRatio,
		MaxRateRatio:    DefaultMaxRateRatio,
		SupportsHighMem: false,
	}
	specCPU = GPUSpec{
		Label:           "CPU",
		CanonicalTier:   "CPU",
		Accelerator:     "CPU",
		AcceleratorKind: AcceleratorKindCPU,
		VRAMGB:          0.0,
		UsableVRAMGB:    0.0,
		UsableRAMGB:     0.0,
		DiskGB:          0.0,
		UsableDiskGB:    0.0,
		CUPerHour:       0.0,
		MinRateRatio:    DefaultMinRateRatio,
		MaxRateRatio:    DefaultMaxRateRatio,
		SupportsHighMem: false,
	}

	// canonicalGPUSpecs 按档位顺序存放全仓唯一权威规范硬件规格（供 AllCanonicalSpecs 返回隔离副本）。
	canonicalGPUSpecs = []GPUSpec{
		specT4,
		specL4,
		specA100_40,
		specA100_80,
		specH100,
		specG4,
		specV5E1,
		specV6E1,
		specRTX4090,
		specCPU,
	}
)

// OfficialGPUSpecs 定义全仓唯一权威硬件规格与计算单元基准费率注册表（覆盖规范档位与常用别名查询）。
var OfficialGPUSpecs = map[string]GPUSpec{
	"T4":                                    specT4,
	"T4-16GB":                               specT4,
	"L4":                                    specL4,
	"L4-24GB":                               specL4,
	"A100":                                  specA100_40,
	"A100-40GB":                             specA100_40,
	"A100-80GB":                             specA100_80,
	"H100":                                  specH100,
	"H100-80GB":                             specH100,
	"A100/H100-80GB":                        specH100,
	"G4":                                    specG4,
	"G4-Blackwell-96GB":                     specG4,
	"G4-BLACKWELL-96GB":                     specG4,
	"RTX PRO 6000 BLACKWELL SERVER EDITION": specG4,
	"V5E1":                                  specV5E1,
	"V5E":                                   specV5E1,
	"V5P":                                   specV5E1,
	"V2-8":                                  specV5E1,
	"V28":                                   specV5E1,
	"TPU":                                   specV5E1,
	"V6E1":                                  specV6E1,
	"V6E":                                   specV6E1,
	"RTX-4090":                              specRTX4090,
	"CPU":                                   specCPU,
	"NONE":                                  specCPU,
	"VARIANT_CPU":                           specCPU,
}

// AllCanonicalSpecs 按档位顺序返回全仓唯一权威规范硬件规格列表副本，防止调用方修改全局注册表。
func AllCanonicalSpecs() []GPUSpec {
	out := make([]GPUSpec, len(canonicalGPUSpecs))
	copy(out, canonicalGPUSpecs)
	return out
}

// GetGPUSpec 根据显卡档位或硬件名查询标准显存、磁盘与每小时计算单元参考费率。
// 未知型号不再回退 T4：返回仅带原始标签、显存与费率为零的规格，调用方需按零值处理；
// 需要区分已知与未知时改用 LookupGPUSpec。
func GetGPUSpec(gpuType string) GPUSpec {
	if spec, ok := LookupGPUSpec(gpuType); ok {
		return spec
	}
	trimmed := strings.TrimSpace(gpuType)
	return GPUSpec{Label: trimmed, Accelerator: strings.ToUpper(trimmed)}
}

// LookupGPUSpec 查询权威注册表中的已知硬件规格（含 GPU、TPU、自有显卡与显式 CPU 标识）；
// 空字符串或无法识别的新型硬件返回 false，绝不静默回退为 T4。
func LookupGPUSpec(name string) (GPUSpec, bool) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return GPUSpec{}, false
	}
	if spec, ok := OfficialGPUSpecs[trimmed]; ok {
		return spec, true
	}
	upper := strings.ToUpper(trimmed)
	if spec, ok := OfficialGPUSpecs[upper]; ok {
		return spec, true
	}
	compact := strings.NewReplacer("-", "", "_", "", " ", "").Replace(upper)
	switch {
	case IsCPUAccelerator(upper):
		return specCPU, true
	case strings.Contains(upper, "G4") || strings.Contains(upper, "BLACKWELL"):
		return specG4, true
	case strings.Contains(upper, "H100"):
		return specH100, true
	case strings.Contains(upper, "A100") && strings.Contains(upper, "80"):
		return specA100_80, true
	case strings.Contains(upper, "A100"):
		return specA100_40, true
	case strings.Contains(upper, "L4"):
		return specL4, true
	case strings.Contains(upper, "T4"):
		return specT4, true
	case strings.Contains(compact, "V6E"):
		return specV6E1, true
	case strings.Contains(compact, "V5E") || strings.Contains(compact, "V5P") || strings.Contains(compact, "V28") ||
		compact == "TPU" || compact == "GOOGLETPU" || compact == "CLOUDTPU":
		return specV5E1, true
	case strings.Contains(upper, "4090"):
		return specRTX4090, true
	default:
		return GPUSpec{}, false
	}
}

// CanonicalGPUTier 将任意显卡/张量处理器/无卡别名归一化为权威规范档位名；
// 空串与 CPU 别名统一返回 "CPU"，未知新型号原样返回去空白后的输入。
func CanonicalGPUTier(name string) string {
	if IsCPUAccelerator(name) {
		return specCPU.CanonicalTier
	}
	if spec, ok := LookupGPUSpec(name); ok {
		return spec.CanonicalTier
	}
	return strings.TrimSpace(name)
}

// DefaultCURateForGPU 返回指定硬件档位在权威注册表中的计算单元基准费率（计算单元/时）；未知或无卡返回 0。
func DefaultCURateForGPU(name string) float64 {
	if spec, ok := LookupGPUSpec(name); ok {
		return spec.CUPerHour
	}
	return 0.0
}

// UsableVRAMForGPU 返回指定硬件档位在谷歌协作笔记本真机上的保守物理可用显存（GiB）；未知或无卡返回 0。
func UsableVRAMForGPU(name string) float64 {
	if spec, ok := LookupGPUSpec(name); ok {
		return spec.UsableVRAMGB
	}
	return 0.0
}

// UsableRAMForGPU 返回指定硬件档位在谷歌协作笔记本真机上的保守可用系统内存基线（GiB）；未知或无卡返回 0。
func UsableRAMForGPU(name string) float64 {
	if spec, ok := LookupGPUSpec(name); ok {
		return spec.UsableRAMGB
	}
	return 0.0
}

// UsableDiskForGPU 返回指定硬件档位在谷歌协作笔记本真机上的保守净可用磁盘容量基线（GiB）；未知或无卡返回 0。
func UsableDiskForGPU(name string) float64 {
	if spec, ok := LookupGPUSpec(name); ok {
		return spec.UsableDiskGB
	}
	return 0.0
}

// IsTPUAccelerator 判断输入硬件名是否属于张量处理器（V5E1/V6E1/V5E/V5P/V2-8/V28/TPU 等）。
func IsTPUAccelerator(name string) bool {
	if spec, ok := LookupGPUSpec(name); ok {
		return spec.AcceleratorKind == AcceleratorKindTPU
	}
	compact := strings.NewReplacer("-", "", "_", "", " ", "").Replace(strings.ToUpper(strings.TrimSpace(name)))
	return strings.Contains(compact, "TPU") ||
		strings.Contains(compact, "V5E") ||
		strings.Contains(compact, "V6E") ||
		strings.Contains(compact, "V5P") ||
		strings.Contains(compact, "V28")
}

// IsCPUAccelerator 判断旧网页清单的加速器字段是否表示无显卡的 CPU 会话（NONE、CPU、VARIANT_CPU 或空）。
func IsCPUAccelerator(accelerator string) bool {
	switch strings.ToUpper(strings.TrimSpace(accelerator)) {
	case "", "NONE", "CPU", "VARIANT_CPU":
		return true
	default:
		return false
	}
}

// NormalizeGPULabel 将云端接口或显卡探针返回的原始型号归一化为系统标准档位名。
func NormalizeGPULabel(rawName string, vramGB float64) string {
	upper := strings.ToUpper(strings.TrimSpace(rawName))
	compact := strings.NewReplacer("-", "", "_", "", " ", "").Replace(upper)
	switch {
	case strings.Contains(upper, "BLACKWELL") || strings.Contains(upper, "G4"):
		return "G4-Blackwell-96GB"
	case strings.Contains(upper, "H100"):
		return "H100-80GB"
	case strings.Contains(upper, "A100"):
		if vramGB >= 64.0 || strings.Contains(upper, "80") {
			return "A100-80GB"
		}
		return "A100-40GB"
	case strings.Contains(upper, "L4"):
		return "L4-24GB"
	case strings.Contains(upper, "T4"):
		return "T4-16GB"
	case strings.Contains(compact, "V6E"):
		return "V6E1"
	case strings.Contains(compact, "V5E") || strings.Contains(compact, "V5P") || strings.Contains(compact, "V28") ||
		compact == "TPU" || compact == "GOOGLETPU" || compact == "CLOUDTPU":
		return "V5E1"
	default:
		if clean := strings.TrimSpace(rawName); clean != "" {
			return clean
		}
		return "T4-16GB"
	}
}

// ToAccelerator 将显卡名称转换为谷歌 /tun/m/assign 接受的标准加速器枚举（G4/H100/A100/L4/T4/V5E1/V6E1/V28/TPU/NONE）。
func ToAccelerator(gpuType string) string {
	upper := strings.ToUpper(strings.TrimSpace(gpuType))
	compact := strings.NewReplacer("-", "", "_", "", " ", "").Replace(upper)
	switch {
	case strings.Contains(upper, "G4") || strings.Contains(upper, "BLACKWELL"):
		return "G4"
	case strings.Contains(upper, "H100"):
		return "H100"
	case strings.Contains(upper, "A100"):
		return "A100"
	case strings.Contains(upper, "L4"):
		return "L4"
	case strings.Contains(compact, "V5E"):
		return "V5E1"
	case strings.Contains(compact, "V6E"):
		return "V6E1"
	case strings.Contains(compact, "V28"):
		return "V28"
	case strings.Contains(compact, "TPU"):
		return "TPU"
	case IsCPUAccelerator(upper) || strings.Contains(upper, "NONE"):
		return "NONE"
	default:
		return "T4"
	}
}

// SupportsHighMem 判断指定加速器是否支持高内存形态（shape=hm）。
// 实测验证：G4、H100、L4 与 TPU 均为谷歌单规格形态，传入 shape=hm 会直接触发 HTTP 400；
// 仅 T4 与 A100 支持可选高内存形态。
func SupportsHighMem(accelerator string) bool {
	switch strings.ToUpper(strings.TrimSpace(accelerator)) {
	case "T4", "A100":
		return true
	default:
		return false
	}
}

// GenerateNotebookHash 生成谷歌协作笔记本协议要求的 44 字符安全笔记本标识（nbh）。
// 规则：取随机 UUID 将连字符替换为下划线，并在末尾补齐点号至精确 44 字符。
func GenerateNotebookHash() string {
	u, err := uuid.NewRandomFromReader(rand.Reader)
	if err != nil {
		u = uuid.New()
	}
	return FormatNotebookHashFromUUID(u)
}

// FormatNotebookHashFromUUID 将指定 UUID 格式化为 44 字符安全笔记本标识（nbh）。
func FormatNotebookHashFromUUID(u uuid.UUID) string {
	transformed := strings.ReplaceAll(u.String(), "-", "_")
	if len(transformed) >= 44 {
		return transformed[:44]
	}
	return transformed + strings.Repeat(".", 44-len(transformed))
}

// ValidateNotebookHash 校验给定的笔记本标识（nbh）是否为合法的 44 字符安全串。
func ValidateNotebookHash(nbh string) error {
	if len(nbh) != 44 {
		return fmt.Errorf("笔记本标识（nbh）长度必须为 44 字符，当前为 %d", len(nbh))
	}
	for i := 0; i < len(nbh); i++ {
		c := nbh[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.'
		if !ok {
			return fmt.Errorf("笔记本标识（nbh）包含非法字符 %q", c)
		}
	}
	return nil
}

// StripXSSIPrefix 剥离谷歌接口响应头部常见的防跨站脚本包含（XSSI）前缀 )]}'\n。
func StripXSSIPrefix(raw []byte) []byte {
	trimmed := strings.TrimLeft(string(raw), " \t\r\n")
	if strings.HasPrefix(trimmed, ")]}'") {
		if idx := strings.IndexByte(trimmed, '\n'); idx >= 0 {
			return []byte(strings.TrimSpace(trimmed[idx+1:]))
		}
		return nil
	}
	return []byte(strings.TrimSpace(trimmed))
}
