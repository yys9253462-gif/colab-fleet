// 包 colab 的远端显卡与磁盘轻量遥测命令及解析器（供保活心跳与自有 SSH 节点实时采集显存/利用率/温度/磁盘）。
package colab

import (
	"math"
	"strconv"
	"strings"
)

// TelemetryProbeCommand 为 8 秒短超时单次采集 nvidia-smi 显存/利用率/温度与磁盘占用的极简命令（df -P 禁止超长设备名折行）。
const TelemetryProbeCommand = `nvidia-smi --query-gpu=memory.total,memory.used,utilization.gpu,temperature.gpu,name --format=csv,noheader,nounits 2>/dev/null | head -n 1; echo "__NEXUS_DISK__"; df -P -BG /content 2>/dev/null || df -P -BG / 2>/dev/null`

// NodeTelemetry 表示一次远端轻探针解析出的显卡与磁盘实时遥测数据。
type NodeTelemetry struct {
	GPUName         string
	VRAMTotalGB     float64
	VRAMUsedGB      float64
	GPUUtilPercent  float64
	GPUTemperatureC *float64
	DiskTotalGB     float64
	DiskUsedGB      float64
}

// ParseTelemetryProbeOutput 解析 TelemetryProbeCommand 的标准输出，无法解析时返回 nil（绝不报错阻断保活）。
func ParseTelemetryProbeOutput(stdout string) *NodeTelemetry {
	raw := strings.TrimSpace(stdout)
	if raw == "" {
		return nil
	}
	parts := strings.SplitN(raw, "__NEXUS_DISK__", 2)
	gpuPart := strings.TrimSpace(parts[0])
	diskPart := ""
	if len(parts) > 1 {
		diskPart = strings.TrimSpace(parts[1])
	}

	var out NodeTelemetry
	hasAny := false

	// 解析第一行 nvidia-smi CSV：memory.total(MiB), memory.used(MiB), utilization.gpu(%), temperature.gpu(C)
	for _, line := range strings.Split(gpuPart, "\n") {
		clean := strings.TrimSpace(line)
		if clean == "" {
			continue
		}
		cols := strings.Split(clean, ",")
		if len(cols) < 3 {
			continue
		}
		totMiB, err1 := parseFloatCell(cols[0])
		usedMiB, err2 := parseFloatCell(cols[1])
		utilPct, err3 := parseFloatCell(cols[2])
		if err1 == nil && totMiB > 0 {
			out.VRAMTotalGB = round2(totMiB / 1024.0)
			hasAny = true
		}
		if err2 == nil && usedMiB >= 0 {
			out.VRAMUsedGB = round2(usedMiB / 1024.0)
			hasAny = true
		}
		if err3 == nil && utilPct >= 0 && utilPct <= 100 {
			out.GPUUtilPercent = round1(utilPct)
			hasAny = true
		}
		if len(cols) >= 4 {
			if tempC, err4 := parseFloatCell(cols[3]); err4 == nil && tempC >= 0 && tempC <= 130 {
				v := round1(tempC)
				out.GPUTemperatureC = &v
				hasAny = true
			}
		}
		if len(cols) >= 5 {
			out.GPUName = strings.TrimSpace(cols[4])
		}
		break
	}

	// 解析 df -P -BG 输出的数据行，同时兼容传统折行格式（首行仅设备名、次行接容量列）。
	var pendingDevice string
	for _, line := range strings.Split(diskPart, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || strings.EqualFold(fields[0], "Filesystem") {
			pendingDevice = ""
			continue
		}
		if len(fields) == 1 {
			pendingDevice = fields[0]
			continue
		}
		if pendingDevice != "" && len(fields) >= 3 {
			fields = append([]string{pendingDevice}, fields...)
		}
		pendingDevice = ""
		if len(fields) < 4 {
			continue
		}
		totGB, err1 := parseGBToken(fields[1])
		usedGB, err2 := parseGBToken(fields[2])
		if err1 == nil && totGB > 0 {
			out.DiskTotalGB = round2(totGB)
			hasAny = true
		}
		if err2 == nil && usedGB >= 0 {
			out.DiskUsedGB = round2(usedGB)
			hasAny = true
		}
		if hasAny && out.DiskTotalGB > 0 {
			break
		}
	}

	if !hasAny {
		return nil
	}
	return &out
}

func parseFloatCell(raw string) (float64, error) {
	clean := strings.TrimSpace(raw)
	if clean == "" || strings.EqualFold(clean, "n/a") || strings.EqualFold(clean, "[n/a]") {
		return 0, strconv.ErrSyntax
	}
	return strconv.ParseFloat(clean, 64)
}

func parseGBToken(raw string) (float64, error) {
	clean := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(raw), "G"), "g")
	return strconv.ParseFloat(clean, 64)
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}
