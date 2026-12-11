//go:build linux

package app

import (
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

func TestLinuxPanelUpdatePublishesOneCompleteRequest(t *testing.T) {
	root := t.TempDir()
	var ok atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Go(func() {
			if queueLinuxPanelUpdate(t.Context(), root, "v2.0.1") == nil {
				ok.Add(1)
			}
		})
	}
	wg.Wait()
	b, err := os.ReadFile(filepath.Join(root, "request"))
	if err != nil || string(b) != "v2.0.1\n" || ok.Load() != 1 {
		t.Fatalf("并发更新队列：%d %q %v", ok.Load(), b, err)
	}
	files, err := os.ReadDir(root)
	if err != nil || len(files) != 1 {
		t.Fatal("有未清理的临时请求")
	}
}
