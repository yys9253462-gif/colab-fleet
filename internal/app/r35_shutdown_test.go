package app

import (
	"context"
	"errors"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"path/filepath"
	"testing"
	"time"
)

func TestR35VerificationStopsBeforeDrain(t *testing.T) {
	a, dir := cliRuntimeFixture(t)
	lock, ok, err := colab.TryCLIEnvironmentLease(filepath.Join(dir, ".nexus-operation.lock"))
	if err != nil || !ok {
		t.Fatal("未获取测试环境锁")
	}
	defer lock.Close()
	done := make(chan error, 1)
	go func() { _, err := a.bridge.accountCLI(t.Context(), "acc-cli-rt"); done <- err }()
	deadline := time.Now().Add(time.Second)
	for {
		a.bridge.cliVerifyMu.Lock()
		pending := len(a.bridge.cliVerifyInflight)
		a.bridge.cliVerifyMu.Unlock()
		if pending > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("未启动验证")
		}
		time.Sleep(time.Millisecond)
	}
	a.MarkShuttingDown()
	select {
	case e := <-done:
		if !errors.Is(e, context.Canceled) {
			t.Fatalf("未返回取消 %v", e)
		}
	case <-time.After(time.Second):
		t.Fatal("停机后验证仍等待锁")
	}
}
