package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestR44CLIClaimBeforeUsage(t *testing.T) {
	app, dir := cliRuntimeFixture(t)
	bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
	req := racer.ReviewRequest{AccountID: "acc-cli-rt", Mode: "live"}
	before, err := bridge.ReviewAllocation(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	req.Baseline = &before
	req.Claims = []racer.ReviewClaim{{Kind: "cli", Name: "owned", Accelerator: "G4", ObservedAt: time.Now()}}
	if err := os.WriteFile(filepath.Join(dir, "fixture-usage-behind"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, endpoint string
		want           bool
	}{{"owned", "", true}, {"owned", "late-ep", true}, {"owned", "different", false}, {"other", "", false}, {"?", "", false}, {"?", "late-ep", false}} {
		req.Claims[0].Endpoint = tc.endpoint
		if err := os.WriteFile(filepath.Join(dir, "fixture-sessions"), []byte("["+tc.name+"] late-ep | Hardware: G4 | Shape: STANDARD | Variant: GPU\n"), 0600); err != nil {
			t.Fatal(err)
		}
		snap, err := bridge.ReviewAllocation(t.Context(), req)
		if tc.want {
			if err != nil || len(snap.Owned) != 1 || len(snap.BoundClaims) != 1 || snap.Owned[0].CLISessionName != "owned" || snap.Owned[0].ColabEndpoint != "late-ep" {
				t.Errorf("精确匹配却未认领，拥有 %d，端点 %d，读取失败 %v", len(snap.Owned), len(snap.Endpoints), errors.Is(err, colab.ErrCLIUsageRead))
			}
		} else if len(snap.Owned) > 0 || err == nil && !snap.Uncertain {
			t.Error("未精确匹配的会话不能认领或当作稳定空读")
		}
	}
}

func history44(t *testing.T, dir string, age time.Duration) {
	t.Helper()
	hist := filepath.Join(dir, ".config", "colab-cli", "history")
	if err := os.MkdirAll(hist, 0700); err != nil {
		t.Fatal(err)
	}
	raw := fmt.Sprintf(`{"timestamp":%q,"event_type":"session_created","endpoint":"old-remote"}`, time.Now().Add(-age).UTC().Format(time.RFC3339Nano))
	if err := os.WriteFile(filepath.Join(hist, "stale.jsonl"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestR44LocalAliasAge(t *testing.T) {
	for _, parallel := range []bool{false, true} {
		for _, age := range []time.Duration{time.Minute, 0, -time.Minute, 11 * time.Minute} {
			t.Run(fmt.Sprintf("并行%t年龄%s", parallel, age), func(t *testing.T) {
				app, dir := cliRuntimeFixture(t)
				b := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
				if age != 0 {
					history44(t, dir, age)
				}
				for name, data := range map[string]string{"fixture-command-log": "", "sessions.json": `{"stale":{"endpoint":"old-remote","accelerator":"T4"}}`} {
					if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
						t.Fatal(err)
					}
				}
				q := racer.ReviewRequest{AccountID: "acc-cli-rt", Mode: "live"}
				_, reviewErr := b.ReviewAllocation(t.Context(), q)
				n := 0
				req := racer.AllocateRequest{Mode: q.Mode, AccountID: q.AccountID, GPUPriority: []string{"T4"}, ConcurrentCLI: parallel, ReviewBaseline: &racer.ReviewSnapshot{Kind: "cli"}, OnReviewClaim: func(racer.ReviewClaim) error { n++; return nil }}
				card, allocErr := b.Allocate(t.Context(), req)
				calls, err := os.ReadFile(filepath.Join(dir, "fixture-command-log"))
				if err != nil {
					t.Fatal(err)
				}
				news := strings.Count(string(calls), "new\n")
				if age > 10*time.Minute {
					if allocErr != nil || card == nil || reviewErr != nil || news != 1 {
						t.Errorf("已过期且云端无此别名时仍拦截，实际 new=%d", news)
					}
				} else if allocErr == nil || card != nil || reviewErr == nil || news != 0 || n != 0 {
					t.Errorf("近期或未知年龄的别名未拦截，复核拒绝 %t、派发拒绝 %t、new=%d", reviewErr != nil, allocErr != nil, news)
				}
			})
		}
	}
}

func TestR44CLIExactClaimDespiteUnlistedPeer(t *testing.T) {
	app, dir := cliRuntimeFixture(t)
	bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
	req := racer.ReviewRequest{AccountID: "acc-cli-rt", Mode: "live"}
	before, err := bridge.ReviewAllocation(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	req.Baseline = &before
	req.Claims = []racer.ReviewClaim{{Kind: "cli", Name: "owned", Accelerator: "G4", ObservedAt: time.Now()}, {Kind: "cli", Name: "pending", Accelerator: "G4", ObservedAt: time.Now()}}
	for name, raw := range map[string]string{"fixture-usage-behind": "", "fixture-sessions": "[owned] late-ep | Hardware: G4 | Shape: STANDARD | Variant: GPU\n", "sessions.json": `{"pending":{"endpoint":"pending-ep","accelerator":"G4"}}`} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
	}
	snap, err := bridge.ReviewAllocation(t.Context(), req)
	if err != nil || len(snap.Owned) != 1 || snap.Owned[0].ColabEndpoint != "late-ep" || !snap.Uncertain {
		t.Errorf("另一条新别名尚未可见时，精确回执被丢弃或错误放行，已核对 %d，不确定 %v", len(snap.Owned), snap.Uncertain)
	}
}
