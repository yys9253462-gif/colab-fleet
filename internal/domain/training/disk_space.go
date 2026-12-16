// 本文件提供控制面磁盘剩余空间校验与容量格式化工具，防止大模型权重导出或下载打满数据盘。
package training

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
)

// minControlDiskReserveBytes 控制面数据盘默认安全保留空间（512 MiB），避免与数据库同盘时因写满崩溃。
const minControlDiskReserveBytes uint64 = 512 << 20

// existingDirForDiskCheck 沿目标路径向上定位最近已存在的目录，避免新建目录尚未落盘时磁盘空间查询报错。
func existingDirForDiskCheck(path string) string {
	cur := filepath.Clean(path)
	for {
		info, err := os.Stat(cur)
		if err == nil {
			if info.IsDir() {
				return cur
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				return cur
			}
			return parent
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return cur
		}
		cur = parent
	}
}

func (s *Service) diskFreeBytes(path string) (uint64, error) {
	if s != nil && s.diskFreeBytesFn != nil {
		return s.diskFreeBytesFn(path)
	}
	return availableDiskBytes(existingDirForDiskCheck(path))
}

func (s *Service) diskReserve() uint64 {
	if s != nil && s.diskReserveBytes > 0 {
		return s.diskReserveBytes
	}
	return minControlDiskReserveBytes
}

// checkDiskSpace 校验目标卷可用空间是否满足本次预期写入量与控制面安全保留阈值之和。
func (s *Service) checkDiskSpace(path string, needed uint64) error {
	avail, err := s.diskFreeBytes(path)
	if err != nil {
		return fmt.Errorf("核查控制面磁盘剩余空间失败：%w", err)
	}
	reserve := s.diskReserve()
	required := reserve
	if needed > math.MaxUint64-reserve {
		required = math.MaxUint64
	} else {
		required = needed + reserve
	}
	if avail < required {
		return fmt.Errorf("控制面磁盘剩余空间不足（可用 %s，本次写入与安全预留至少需要 %s），请清理磁盘后重试", formatDiskBytes(avail), formatDiskBytes(required))
	}
	return nil
}

func formatDiskBytes(n uint64) string {
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
	)
	switch {
	case n >= gib:
		return fmt.Sprintf("%.2f GiB", float64(n)/float64(gib))
	case n >= mib:
		return fmt.Sprintf("%.1f MiB", float64(n)/float64(mib))
	case n >= kib:
		return fmt.Sprintf("%.1f KiB", float64(n)/float64(kib))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
