package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestCLIReportsPerAcceleratorFallbackAndWin(t *testing.T) {
	profileDir := privateCLITempDir(t)
	for name, contents := range map[string]string{"fixture-new-mode": "empty-g4", "fixture-sessions": ""} {
		if err := os.WriteFile(filepath.Join(profileDir, name), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	profile, err := colab.NewCLIProfile(bin, profileDir)
	if err != nil {
		t.Fatal(err)
	}
	var events []racer.AllocationAttempt
	result, err := allocateCLI(t.Context(), profile, racer.AllocateRequest{
		GPUPriority: []string{"G4-Blackwell-96GB", "L4-24GB", "T4-16GB"}, OnAttempt: func(e racer.AllocationAttempt) { events = append(events, e) },
	})
	if err != nil || result == nil || result.GPUType != "L4-24GB" {
		t.Fatalf("CLI 未分配预期的 L4: %v", err)
	}
	var order []string
	for _, e := range events {
		order = append(order, fmt.Sprintf("%d/%d %s %s", e.Position, e.Total, e.Accelerator, e.Outcome))
	}
	if !reflect.DeepEqual(order, []string{"1/3 G4 started", "1/3 G4 no_capacity", "2/3 L4 started", "2/3 L4 allocated"}) {
		t.Fatalf("逐档日志不完整: %v", order)
	}
	if events[1].HTTPStatus != 503 || events[1].NextAccelerator != "L4" || events[3].HTTPStatus != 0 || !strings.Contains(events[3].Detail, "官方 CLI 会话确认已分配 L4") || !reflect.DeepEqual(events[3].Remaining, []string{"T4"}) {
		t.Fatalf("无库存回执、下一档、会话核验或未执行卡型不符: %+v", events)
	}
}

func TestCancelBetweenCardAttemptsReportsUnstartedRemainder(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var events []racer.AllocationAttempt
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, `{"token":"fixture"}`)
	}))
	defer provider.Close()
	cli, err := colab.NewClient(colab.ClientOptions{BaseURL: provider.URL, HTTPClient: provider.Client()})
	if err != nil {
		t.Fatal(err)
	}
	_, err = allocateWithColabClient(ctx, cli, "fixture", racer.AllocateRequest{GPUPriority: []string{"G4", "L4", "T4"}, OnAttempt: func(e racer.AllocationAttempt) {
		events = append(events, e)
		if e.Outcome == "no_capacity" {
			cancel()
		}
	}})
	if !errors.Is(err, context.Canceled) || len(events) != 3 {
		t.Fatalf("两档之间取消的逐档回执错误：%+v, %v", events, err)
	}
	last := events[2]
	if last.Outcome != "skipped" || last.Accelerator != "L4" || !reflect.DeepEqual(last.Remaining, []string{"T4"}) {
		t.Fatalf("取消后未准确标注跳过的卡型：%+v", last)
	}
}

func TestProtocolAttemptUsesActualCreateReceipt(t *testing.T) {
	for _, tc := range []struct {
		name            string
		preflight, post int
		public          bool
	}{
		{"legacy-created", 200, 201, false}, {"preflight-error", 503, 0, false}, {"public-uncertain", 200, 503, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodDelete:
					fmt.Fprint(w, "{}")
				case r.Method == http.MethodGet && tc.public:
					fmt.Fprint(w, `{"runtimeSpecs":[{"key":{"variant":"VARIANT_GPU","accelerator":"T4","shape":"SHAPE_STANDARD"},"eligible":true}]}`)
				case r.Method == http.MethodGet:
					w.WriteHeader(tc.preflight)
					fmt.Fprint(w, `{"token":"fixture"}`)
				case r.Method == http.MethodPost:
					w.WriteHeader(tc.post)
					fmt.Fprint(w, `{"endpoint":"fixture-runtime","accelerator":"T4"}`)
				}
			}))
			defer provider.Close()
			cli, err := colab.NewClient(colab.ClientOptions{BaseURL: provider.URL, PublicV1Beta: tc.public, HTTPClient: provider.Client()})
			if err != nil {
				t.Fatal(err)
			}
			var events []racer.AllocationAttempt
			_, err = allocateWithColabClient(t.Context(), cli, "fixture", racer.AllocateRequest{GPUPriority: []string{"T4"}, OnAttempt: func(e racer.AllocationAttempt) { events = append(events, e) }})
			if len(events) != 2 {
				t.Fatalf("单档应有开始与结果，实际 %d 条", len(events))
			}
			if events[1].HTTPStatus != tc.post {
				t.Fatalf("错误归属 HTTP 回执: %+v", events)
			}
			if tc.public && (!errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) || events[1].Outcome != "unconfirmed") {
				t.Fatalf("分配未确定时不得显示无库存: %+v", events)
			}
		})
	}
}
