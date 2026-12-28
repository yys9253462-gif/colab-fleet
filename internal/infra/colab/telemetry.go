// 包 colab 的远端显卡、磁盘与主机系统内存轻量遥测命令及解析器（供保活心跳与自有安全外壳节点实时采集显存/利用率/温度/磁盘/内存）。
package colab

import (
	"math"
	"strconv"
	"strings"
)

// TelemetryProbeCommand 为 8 秒短超时单次采集 nvidia-smi 显存/利用率/温度、磁盘占用与主机系统内存（含容器 cgroup v1/v2 限额）的纯 POSIX 命令。
// 严格避免 bash 专有语法以兼容 dash/sh，且 df -P 禁止超长设备名折行。
const TelemetryProbeCommand = `nvidia-smi --query-gpu=memory.total,memory.used,utilization.gpu,temperature.gpu,name --format=csv,noheader,nounits 2>/dev/null | head -n 1; echo "__NEXUS_DISK__"; df -P -BG /content 2>/dev/null || df -P -BG / 2>/dev/null; echo "__NEXUS_MEM__"; if [ -r /proc/meminfo ]; then while read -r k v _; do case "$k" in MemTotal:) printf 'mem_total_kb=%s\n' "$v";; MemAvailable:) printf 'mem_avail_kb=%s\n' "$v";; MemFree:) printf 'mem_free_kb=%s\n' "$v";; esac; done < /proc/meminfo; fi; for f in cg2_max:/sys/fs/cgroup/memory.max cg2_cur:/sys/fs/cgroup/memory.current cg1_max:/sys/fs/cgroup/memory/memory.limit_in_bytes cg1_cur:/sys/fs/cgroup/memory/memory.usage_in_bytes; do k=${f%%:*}; p=${f#*:}; v=""; if [ -r "$p" ]; then read -r v < "$p" 2>/dev/null || true; [ -n "$v" ] && printf '%s=%s\n' "$k" "$v"; fi; done`

const bytesPerGiB = 1024.0 * 1024.0 * 1024.0

// NodeTelemetry 表示一次远端轻探针解析出的显卡、磁盘与主机系统内存实时遥测数据。
type NodeTelemetry struct {
	GPUName         string
	VRAMTotalGB     float64
	VRAMUsedGB      float64
	GPUUtilPercent  float64
	GPUTemperatureC *float64
	DiskTotalGB     float64
	DiskUsedGB      float64
	RAMTotalGB      float64
	RAMAvailGB      float64
	RAMObserved     bool
}

// ParseTelemetryProbeOutput 解析 TelemetryProbeCommand 的标准输出，无法解析时返回 nil（绝不报错阻断保活）。
// 若旧探针输出不含 __NEXUS_MEM__ 分段，保持 RAMObserved=false 零报错向下兼容。
func ParseTelemetryProbeOutput(stdout string) *NodeTelemetry {
	raw := strings.TrimSpace(stdout)
	if raw == "" {
		return nil
	}
	beforeMem, memPart, hasMemSection := strings.Cut(raw, "__NEXUS_MEM__")
	gpuPart, diskPart, _ := strings.Cut(beforeMem, "__NEXUS_DISK__")
	gpuPart = strings.TrimSpace(gpuPart)
	diskPart = strings.TrimSpace(diskPart)
	memPart = strings.TrimSpace(memPart)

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

	// 解析 __NEXUS_MEM__ 系统内存与容器控制组（cgroup v1/v2）限额防虚报钳位。
	if hasMemSection && memPart != "" {
		if totalGB, availGB, ok := parseMemorySection(memPart); ok {
			out.RAMTotalGB = totalGB
			out.RAMAvailGB = availGB
			out.RAMObserved = true
			hasAny = true
		}
	}

	if !hasAny {
		return nil
	}
	return &out
}

// parseMemorySection 解析 __NEXUS_MEM__ 键值段，将宿主机 /proc/meminfo 与 cgroup v2/v1 限额联合钳位后返回总内存与可用内存（GiB）。
func parseMemorySection(memPart string) (float64, float64, bool) {
	var (
		hostTotalKB uint64
		hostAvailKB uint64
		hostFreeKB  uint64
		hasTotal    bool
		hasAvail    bool
		hasFree     bool

		cg2Max uint64
		cg2Cur uint64
		hasCG2Max bool
		hasCG2Cur bool

		cg1Max uint64
		cg1Cur uint64
		hasCG1Max bool
		hasCG1Cur bool
	)

	for _, rawLine := range strings.Split(memPart, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		var key, valStr string
		if k, v, ok := strings.Cut(line, "="); ok {
			key = strings.TrimSpace(k)
			valStr = strings.TrimSpace(v)
		} else if k, v, ok := strings.Cut(line, ":"); ok {
			key = strings.TrimSpace(k)
			fields := strings.Fields(v)
			if len(fields) > 0 {
				valStr = fields[0]
			}
		} else {
			continue
		}
		if valStr == "" {
			continue
		}
		switch strings.ToLower(key) {
		case "mem_total_kb", "memtotal":
			if v, err := strconv.ParseUint(valStr, 10, 64); err == nil && v > 0 {
				hostTotalKB = v
				hasTotal = true
			}
		case "mem_avail_kb", "memavailable":
			if v, err := strconv.ParseUint(valStr, 10, 64); err == nil {
				hostAvailKB = v
				hasAvail = true
			}
		case "mem_free_kb", "memfree":
			if v, err := strconv.ParseUint(valStr, 10, 64); err == nil {
				hostFreeKB = v
				hasFree = true
			}
		case "cg2_max", "cgroup_v2_max":
			if v, err := strconv.ParseUint(valStr, 10, 64); err == nil && v > 0 {
				cg2Max = v
				hasCG2Max = true
			}
		case "cg2_cur", "cgroup_v2_cur":
			if v, err := strconv.ParseUint(valStr, 10, 64); err == nil {
				cg2Cur = v
				hasCG2Cur = true
			}
		case "cg1_max", "cgroup_v1_max":
			if v, err := strconv.ParseUint(valStr, 10, 64); err == nil && v > 0 {
				cg1Max = v
				hasCG1Max = true
			}
		case "cg1_cur", "cgroup_v1_cur":
			if v, err := strconv.ParseUint(valStr, 10, 64); err == nil {
				cg1Cur = v
				hasCG1Cur = true
			}
		}
	}

	if !hasTotal || hostTotalKB == 0 {
		return 0, 0, false
	}
	if !hasAvail && !hasFree {
		return 0, 0, false
	}

	const maxSafeKB = math.MaxUint64 / 1024
	if hostTotalKB > maxSafeKB {
		return 0, 0, false
	}
	hostTotalBytes := hostTotalKB * 1024
	rawAvailKB := hostAvailKB
	if !hasAvail {
		rawAvailKB = hostFreeKB
	}
	var hostAvailBytes uint64
	if rawAvailKB >= hostTotalKB {
		hostAvailBytes = hostTotalBytes
	} else {
		hostAvailBytes = rawAvailKB * 1024
	}

	effTotal := hostTotalBytes
	effAvail := hostAvailBytes

	// 对有效容器限额（正整数且严格小于宿主机总量）执行防虚报钳位，同时兼顾 cgroup v2 与 v1。
	clampCgroup := func(limitBytes uint64, hasLimit bool, curBytes uint64, hasCur bool) {
		if !hasLimit || limitBytes == 0 || limitBytes >= hostTotalBytes {
			return
		}
		if limitBytes < effTotal {
			effTotal = limitBytes
		}
		if hasCur {
			var cgAvail uint64
			if limitBytes > curBytes {
				cgAvail = limitBytes - curBytes
			}
			if cgAvail < effAvail {
				effAvail = cgAvail
			}
		}
		if effAvail > effTotal {
			effAvail = effTotal
		}
	}
	clampCgroup(cg2Max, hasCG2Max, cg2Cur, hasCG2Cur)
	clampCgroup(cg1Max, hasCG1Max, cg1Cur, hasCG1Cur)

	totalGB := round2(float64(effTotal) / bytesPerGiB)
	availGB := round2(float64(effAvail) / bytesPerGiB)
	if totalGB <= 0 {
		return 0, 0, false
	}
	if availGB > totalGB {
		availGB = totalGB
	}
	return totalGB, availGB, true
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
