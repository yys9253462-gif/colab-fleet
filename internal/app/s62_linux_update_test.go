//go:build linux

package app

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestS62LinuxQueuePreservesPermissionError 验证 R3-AR-P2-4 与 APP-RACER-15：
// Linux 队列写入因目录权限不足失败时必须保留 os.ErrPermission 错误链，使路由层准确返回 HTTP 500 而非 409。
func TestS62LinuxQueuePreservesPermissionError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 用户无视目录只读权限位，跳过权限拒绝子测试")
	}
	roDir := filepath.Join(t.TempDir(), "ro-inbox")
	if err := os.Mkdir(roDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(roDir, 0o700) })

	err := queueLinuxPanelUpdate(t.Context(), roDir, "v2.2.62")
	if err == nil {
		t.Fatal("只读目录写入更新队列应返回错误")
	}
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("queueLinuxPanelUpdate 丢弃了底层 os.ErrPermission 错误链，导致路由层 500 分支成死代码：%v", err)
	}
}
