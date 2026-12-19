package racer

import (
	"errors"
	"log"
	"os"

	"golang.org/x/sys/unix"
)

// 安装器在切换前持有候选程序的排他锁，只有新版健康、就绪和入口全部通过才解除。
// 读取实际运行的 inode，避免替换路径后读到另一版本的锁。安装器异常退出由内核自动放锁。
func detectValidatingUpgrade() bool {
	f, err := os.Open("/proc/self/exe")
	if err != nil {
		log.Printf("[星穹二代] 打开 /proc/self/exe 检测升级验证锁失败：%v", err)
		return false
	}
	defer f.Close()
	err = unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
		return true
	}
	if err != nil {
		log.Printf("[星穹二代] 检测升级验证锁（flock）返回非预期错误：%v", err)
	}
	return false
}
