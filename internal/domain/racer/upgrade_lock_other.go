//go:build !linux

package racer

// 非 Linux 运行器不使用 install.sh，恢复时仍遵守库中的升级租约。
func detectValidatingUpgrade() bool { return false }
