package colab

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestS54S53P219DriveMountExemptsWaitDelayOnZeroExit 验证 S53-P2-19：
// 谷歌云盘挂载子进程正常零退出时，若派生助手持有继承的输出管道超过 WaitDelay（1 秒），
// 在上下文未取消时必须豁免 exec.ErrWaitDelay 不得误判挂载失败；
// 但非零退出或主动取消关闭时仍必须严格报错。
func TestS54S53P219DriveMountExemptsWaitDelayOnZeroExit(t *testing.T) {
	cleanupChild := func(t *testing.T, p *CLIProfile) {
		t.Helper()
		t.Cleanup(func() {
			_ = os.WriteFile(filepath.Join(p.home, "s54-release-drive-child"), []byte("1"), 0600)
			raw, err := os.ReadFile(filepath.Join(p.home, "s54-drive-child-ready"))
			if err != nil {
				return
			}
			// Windows Job Object 与 Linux Setpgid 会在父进程结束时主动回收孙进程树；
			// 若孙进程已被进程树回收终止则无需再等待其主动落盘 s54-drive-child-finished。
			if pid, pErr := strconv.Atoi(strings.TrimSpace(string(raw))); pErr == nil && pid > 0 {
				end := time.Now().Add(time.Second)
				for time.Now().Before(end) {
					if !isTestPIDAlive(pid) {
						return
					}
					if _, fErr := os.Stat(filepath.Join(p.home, "s54-drive-child-finished")); fErr == nil {
						return
					}
					time.Sleep(20 * time.Millisecond)
				}
			}
			if !waitLoginFixtureFile(p.home, "s54-drive-child-finished", 5*time.Second) {
				t.Error("云盘挂载测试派生助手未正常退出")
			}
		})
	}

	t.Run("授权后零退出但助手持管道超WaitDelay应判成功", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		writeCLIState(t, p, "s54-net", "s53-p2-19-auth-ok")
		cleanupChild(t, p)

		m, err := p.StartDriveMount("drive-ok", "/content/drive")
		if err != nil {
			t.Fatalf("启动云盘挂载失败：%v", err)
		}
		defer m.Close()
		if m.AuthURL == "" {
			t.Fatal("应提取到谷歌云盘授权链接")
		}
		if err := m.Continue(5 * time.Second); err != nil {
			t.Fatalf("主进程正常零退出遇继承管道排空延迟不应误判失败：%v", err)
		}
	})

	t.Run("无需授权直接零退出但助手持管道超WaitDelay应判成功", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		writeCLIState(t, p, "s54-net", "s53-p2-19-direct-ok")
		cleanupChild(t, p)

		m, err := p.StartDriveMount("drive-direct", "/content/drive")
		if err != nil {
			t.Fatalf("直接挂载零退出遇继承管道排空延迟不应误判失败：%v", err)
		}
		defer m.Close()
		if m.AuthURL != "" || !m.Finished() {
			t.Fatalf("无需授权直接挂载应已完成且无授权链接：url=%q finished=%v", m.AuthURL, m.Finished())
		}
	})

	t.Run("非零退出即便助手持管道超WaitDelay仍须判失败", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		writeCLIState(t, p, "s54-net", "s53-p2-19-auth-fail")
		cleanupChild(t, p)

		m, err := p.StartDriveMount("drive-fail", "/content/drive")
		if err != nil {
			t.Fatalf("启动云盘挂载失败：%v", err)
		}
		defer m.Close()
		if err := m.Continue(5 * time.Second); err == nil {
			t.Fatal("主进程非零退出绝不得因豁免 WaitDelay 而误判为成功")
		}
	})

	t.Run("主动关闭取消时不得豁免WaitDelay", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		writeCLIState(t, p, "s54-net", "s53-p2-19-auth-close")
		cleanupChild(t, p)

		m, err := p.StartDriveMount("drive-close", "/content/drive")
		if err != nil {
			t.Fatalf("启动云盘挂载失败：%v", err)
		}
		m.Close()
		select {
		case <-m.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("主动关闭后挂载进程未结束")
		}
		if err := m.result(); err == nil {
			t.Fatal("主动取消关闭后 result() 不得返回 nil")
		}
	})
}
