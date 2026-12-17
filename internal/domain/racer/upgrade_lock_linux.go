package racer

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// 安装器在切换前持有候选程序的排他锁，只有新版健康、就绪和入口全部通过才解除。
// 读取实际运行的 inode，避免替换路径后读到另一版本的锁。安装器异常退出由内核自动放锁。
func detectValidatingUpgrade() bool {
	f, err := os.Open("/proc/self/exe")
	if err != nil {
		return false
	}
	defer f.Close()
	err = unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB)
	return errors.Is(err, unix.EWOULDBLOCK)
}
