package app

import (
	"context"
	"errors"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestR33CLISharedLifetime(t *testing.T) {
	a, dir := cliRuntimeFixture(t)
	f, ok, err := colab.TryCLIEnvironmentLease(filepath.Join(dir, ".nexus-operation.lock"))
	if err != nil || !ok {
		t.Fatal(err)
	}
	defer f.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := a.bridge.accountCLI(ctx, "acc-cli-rt"); done <- err }()
	deadline := time.Now().Add(3 * time.Second)
	var flight *cliVerifyFlight
	for flight == nil && time.Now().Before(deadline) {
		a.bridge.cliVerifyMu.Lock()
		flight = a.bridge.cliVerifyInflight["acc-cli-rt"]
		a.bridge.cliVerifyMu.Unlock()
		time.Sleep(time.Millisecond)
	}
	if flight == nil {
		t.Fatal("未登记核验")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("未响应原调用取消")
	}
	select {
	case <-flight.done:
		t.Fatal("首个调用取消导致共享核验结束")
	default:
	}
	f.Close()
	if p, err := a.bridge.accountCLI(t.Context(), "acc-cli-rt"); err != nil || p == nil {
		t.Fatalf("并发等待方失败 %v", err)
	}
}

type interimRecorder struct {
	*httptest.ResponseRecorder
	codes []int
}

func (w *interimRecorder) WriteHeader(code int) { w.codes = append(w.codes, code) }
func TestR33InterimResponse(t *testing.T) {
	for _, zip := range []bool{true, false} {
		rec := &interimRecorder{ResponseRecorder: httptest.NewRecorder()}
		var w http.ResponseWriter
		if zip {
			z := &apiGzipResponseWriter{ResponseWriter: rec}
			w = z
		} else {
			w = &apiVaryResponseWriter{ResponseWriter: rec}
		}
		w.WriteHeader(http.StatusEarlyHints)
		w.WriteHeader(http.StatusProcessing)
		w.WriteHeader(http.StatusOK)
		if z, ok := w.(*apiGzipResponseWriter); ok {
			z.finish()
		}
		if !slices.Equal(rec.codes, []int{103, 102, 200}) {
			t.Errorf("gzip=%v %v", zip, rec.codes)
		}
	}
}
func TestR33ShutdownControlFence(t *testing.T) {
	a := &Application{bridge: &colabRuntimeBridge{cliVerifyCache: map[string]cliVerifyCacheEntry{"x": {}}}}
	a.MarkShuttingDown()
	a.handleClusterControl(bus.ClusterControlMessage{Action: bus.ControlInvalidateAccount, Target: "x"})
	if len(a.bridge.cliVerifyCache) != 1 {
		t.Error("停机后仍派发控制消息")
	}
	b, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Index(string(b), "a.controlCancel()") > strings.Index(string(b), "a.Tunnels.CloseAll()") {
		t.Error("控制循环应先于关闭隧道取消")
	}
	b, err = os.ReadFile("cluster_control.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "SetOnNodeReset(invalidateNode)") {
		t.Error("重置未复用本机隧道失效通道")
	}
}

func TestR33ShutdownWaitsRacerReceipt(t *testing.T) {
	a := &Application{closeDrainTimeout: time.Millisecond, racerDone: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- a.Close() }()
	select {
	case <-done:
		t.Fatal("抢卡收尾前应用已关闭")
	case <-time.After(50 * time.Millisecond):
	}
	close(a.racerDone)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("未在抢卡回执后正常退出")
	}
}
