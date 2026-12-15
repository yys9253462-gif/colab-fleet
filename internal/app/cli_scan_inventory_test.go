package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestCLIScanBusySkipsInventoryAndResumes(t *testing.T) {
	app, dir := cliRuntimeFixture(t)
	trace := filepath.Join(dir, "fixture-command-log")
	if err := os.WriteFile(trace, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"冷启动", "重复扫描"} {
		t.Run(phase, func(t *testing.T) {
			lease, ok, err := colab.TryCLIEnvironmentLease(filepath.Join(dir, ".nexus-operation.lock"))
			if err != nil || !ok {
				t.Fatal("模拟抢卡复核持锁失败")
			}
			defer lease.Close()
			timer := time.AfterFunc(4*time.Second, func() { _ = lease.Close() })
			defer timer.Stop()
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			before, err := os.ReadFile(trace)
			if err != nil {
				t.Fatal(err)
			}
			result, err := app.Pool.ScanAccountsForUntracked(ctx, []string{"acc-cli-rt"}, "test")
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			var data struct {
				Busy int `json:"busy_accounts"`
			}
			if err = json.Unmarshal(raw, &data); err != nil {
				t.Fatal(err)
			}
			after, err := os.ReadFile(trace)
			if err != nil {
				t.Fatal(err)
			}
			if data.Busy != 1 || result.ScannedAccounts != 0 || len(result.Errors) != 0 || result.OrphansFound != 0 || string(before) != string(after) {
				t.Errorf("抢卡复核持锁时应明确稍后扫描，无扫描失败和命令执行，实际忙碌 %d、错误 %d、发出命令 %t", data.Busy, len(result.Errors), len(after) != len(before))
			}
			_ = lease.Close()
			before = after
			result, err = app.Pool.ScanAccountsForUntracked(ctx, []string{"acc-cli-rt"}, "test")
			if err != nil || result.ScannedAccounts != 1 || len(result.Errors) > 0 {
				t.Fatalf("解除持锁后未完成扫描，错误 %d", len(result.Errors))
			}
			after, err = os.ReadFile(trace)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasSuffix(strings.TrimSpace(string(after[len(before):])), "sessions\nusage") {
				t.Error("解除持锁后应依次读取清单和计费")
			}
		})
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture-email"), []byte("other@example.invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	bad, err := app.Pool.ScanAccountsForUntracked(t.Context(), []string{"acc-cli-rt"}, "test")
	if err != nil || bad.ScannedAccounts != 1 || len(bad.Errors) != 1 || !strings.Contains(bad.Errors[0], "账号与登记邮箱不同") {
		t.Error("账号身份不符时应保留真实错误，不能提示锁忙或返回旧缓存")
	}
}

// 在清单读完、用量计时器启动时，另一进程按同一锁申请登记新会话。
// 单次锁覆盖两个命令时它不能插队，分两次锁则能确定性地复现虚假缺口。
type scanInterleaveContext struct {
	context.Context
	dir              string
	t                *testing.T
	checked, entered atomic.Bool
}

func (c *scanInterleaveContext) Deadline() (time.Time, bool) {
	raw, _ := os.ReadFile(filepath.Join(c.dir, "fixture-command-log"))
	if strings.HasSuffix(strings.TrimSpace(string(raw)), "sessions") && c.checked.CompareAndSwap(false, true) {
		lease, ok, err := colab.TryCLIEnvironmentLease(filepath.Join(c.dir, ".nexus-operation.lock"))
		if err != nil {
			c.t.Error(err)
		}
		if ok {
			defer lease.Close()
			c.entered.Store(true)
			if err := os.WriteFile(filepath.Join(c.dir, "fixture-sessions"), []byte("[other] m-s-other | Hardware: G4 | Shape: STANDARD | Variant: GPU\n"), 0600); err != nil {
				c.t.Error(err)
			}
		}
	}
	return c.Context.Deadline()
}

func TestCLIScanInventorySingleAccountLease(t *testing.T) {
	app, dir := cliRuntimeFixture(t)
	if err := os.WriteFile(filepath.Join(dir, "fixture-command-log"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
	ctx := &scanInterleaveContext{Context: t.Context(), dir: dir, t: t}
	list, info, err := bridge.ScanRemoteInventory(ctx, "acc-cli-rt")
	if err != nil || info == nil || !ctx.checked.Load() {
		t.Fatalf("未完成核对，是否检查锁 %t，错误 %v", ctx.checked.Load(), err)
	}
	if ctx.entered.Load() || len(list) != 0 || info.AssignmentsCount != 0 {
		t.Errorf("两次读取之间其他申请成功插队=%t，会话数 %d、官方用量实例数 %d", ctx.entered.Load(), len(list), info.AssignmentsCount)
	}
}
