// 包 colab 提供谷歌协作笔记本（Google Colab）开放授权、隧道控制面客户端、显卡规格表与原生 WebSocket-SSH 隧道管理器。
package colab

import (
	"crypto/rand"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// GPUSpec 描述单档谷歌协作笔记本或自有显卡的标准硬件与参考计费规格。
type GPUSpec struct {
	Label           string  `json:"label"`
	Accelerator     string  `json:"accelerator"`
	VRAMGB          float64 `json:"vram_gb"`
	DiskGB          float64 `json:"disk_gb"`
	CUPerHour       float64 `json:"cu_per_hour"`
	SupportsHighMem bool    `json:"supports_high_mem"`
}

// OfficialGPUSpecs 定义官方基准显卡规格与参考费率表（支持简称与带显存全称查询）。
var OfficialGPUSpecs = map[string]GPUSpec{
	"T4": {
		Label:           "T4-16GB",
		Accelerator:     "T4",
		VRAMGB:          16.0,
		DiskGB:          195.0,
		CUPerHour:       1.96,
		SupportsHighMem: true,
	},
	"T4-16GB": {
		Label:           "T4-16GB",
		Accelerator:     "T4",
		VRAMGB:          16.0,
		DiskGB:          195.0,
		CUPerHour:       1.96,
		SupportsHighMem: true,
	},
	"L4": {
		Label:           "L4-24GB",
		Accelerator:     "L4",
		VRAMGB:          24.0,
		DiskGB:          195.0,
		CUPerHour:       4.82,
		SupportsHighMem: false,
	},
	"L4-24GB": {
		Label:           "L4-24GB",
		Accelerator:     "L4",
		VRAMGB:          24.0,
		DiskGB:          195.0,
		CUPerHour:       4.82,
		SupportsHighMem: false,
	},
	"A100": {
		Label:           "A100-40GB",
		Accelerator:     "A100",
		VRAMGB:          40.0,
		DiskGB:          195.0,
		CUPerHour:       13.08,
		SupportsHighMem: true,
	},
	"A100-40GB": {
		Label:           "A100-40GB",
		Accelerator:     "A100",
		VRAMGB:          40.0,
		DiskGB:          195.0,
		CUPerHour:       13.08,
		SupportsHighMem: true,
	},
	"A100-80GB": {
		Label:           "A100-80GB",
		Accelerator:     "A100",
		VRAMGB:          80.0,
		DiskGB:          195.0,
		CUPerHour:       13.08,
		SupportsHighMem: true,
	},
	"H100": {
		Label:           "H100-80GB",
		Accelerator:     "H100",
		VRAMGB:          80.0,
		DiskGB:          195.0,
		CUPerHour:       22.0,
		SupportsHighMem: false,
	},
	"H100-80GB": {
		Label:           "H100-80GB",
		Accelerator:     "H100",
		VRAMGB:          80.0,
		DiskGB:          195.0,
		CUPerHour:       22.0,
		SupportsHighMem: false,
	},
	"A100/H100-80GB": {
		Label:           "H100-80GB",
		Accelerator:     "H100",
		VRAMGB:          80.0,
		DiskGB:          195.0,
		CUPerHour:       22.0,
		SupportsHighMem: false,
	},
	"G4": {
		Label:           "G4-Blackwell-96GB",
		Accelerator:     "G4",
		VRAMGB:          96.0,
		DiskGB:          195.0,
		CUPerHour:       12.35,
		SupportsHighMem: false,
	},
	"G4-Blackwell-96GB": {
		Label:           "G4-Blackwell-96GB",
		Accelerator:     "G4",
		VRAMGB:          96.0,
		DiskGB:          195.0,
		CUPerHour:       12.35,
		SupportsHighMem: false,
	},
	"RTX-4090": {
		Label:           "RTX-4090",
		Accelerator:     "NONE",
		VRAMGB:          24.0,
		DiskGB:          500.0,
		CUPerHour:       0.0,
		SupportsHighMem: false,
	},
}

// GetGPUSpec 根据显卡档位或硬件名查询标准显存、磁盘与每小时计算单元参考费率。
// 未知型号与 CPU 不再回退 T4：返回仅带原始标签、显存与费率为零的规格，调用方需按零值处理；
// 需要区分已知与未知时改用 LookupGPUSpec。
func GetGPUSpec(gpuType string) GPUSpec {
	if spec, ok := LookupGPUSpec(gpuType); ok {
		return spec
	}
	trimmed := strings.TrimSpace(gpuType)
	return GPUSpec{Label: trimmed, Accelerator: strings.ToUpper(trimmed)}
}

// LookupGPUSpec 查询已知显卡规格；第二个返回值为 false 表示 CPU 或无法识别的型号。
func LookupGPUSpec(gpuType string) (GPUSpec, bool) {
	trimmed := strings.TrimSpace(gpuType)
	if spec, ok := OfficialGPUSpecs[trimmed]; ok {
		return spec, true
	}
	upper := strings.ToUpper(trimmed)
	if spec, ok := OfficialGPUSpecs[upper]; ok {
		return spec, true
	}
	switch {
	case strings.Contains(upper, "G4") || strings.Contains(upper, "BLACKWELL"):
		return OfficialGPUSpecs["G4-Blackwell-96GB"], true
	case strings.Contains(upper, "H100"):
		return OfficialGPUSpecs["H100-80GB"], true
	case strings.Contains(upper, "A100") && strings.Contains(upper, "80"):
		return OfficialGPUSpecs["A100-80GB"], true
	case strings.Contains(upper, "A100"):
		return OfficialGPUSpecs["A100-40GB"], true
	case strings.Contains(upper, "L4"):
		return OfficialGPUSpecs["L4-24GB"], true
	case strings.Contains(upper, "T4"):
		return OfficialGPUSpecs["T4-16GB"], true
	case strings.Contains(upper, "4090"):
		return OfficialGPUSpecs["RTX-4090"], true
	default:
		return GPUSpec{}, false
	}
}

// IsCPUAccelerator 判断旧网页清单的加速器字段是否表示无显卡的 CPU 会话（NONE、CPU 或空）。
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
