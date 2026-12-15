package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
)

// 子进程只读写测试沙盒。三路必须全部进入 new 才能拿到首卡，另外两路等到引擎已取消才返回。
func runRacerCLINewFixture(dir, name, accel string) int {
	direct := os.Getenv("NO_PROXY") == "*"
	if !direct && os.Getenv("NO_PROXY") != "localhost,127.0.0.1,::1" {
		return 2
	}
	if err := os.WriteFile(filepath.Join(dir, "pending-"+name), nil, 0600); err != nil {
		return 2
	}
	until := time.Now().Add(12 * time.Second)
	for {
		if time.Now().After(until) {
			return 2
		}
		files, _ := filepath.Glob(filepath.Join(dir, "pending-*"))
		_, released := os.Stat(filepath.Join(dir, "late"))
		if len(files) == 3 && (direct || released == nil) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	ep := "endpoint-" + name
	if direct {
		ep = "winner-direct"
	}
	f, err := os.OpenFile(filepath.Join(dir, "fixture-sessions"), os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return 2
	}
	_, err = fmt.Fprintf(f, "[%s] %s | Hardware: %s | Shape: STANDARD | Variant: GPU\n", name, ep, accel)
	if f.Close() != nil || err != nil {
		return 2
	}
	if direct {
		body := fmt.Sprintf(`{"%s":{"name":"%s","endpoint":"%s","accelerator":"%s"}}`, name, name, ep, accel)
		if os.WriteFile(filepath.Join(dir, "sessions.json"), []byte(body), 0600) != nil {
			return 2
		}
	}
	return 0
}

type isolatedRacerRegions struct{}

func (isolatedRacerRegions) PickRegionDialer(ctx context.Context, code string) (racer.DialFunc, *racer.RegionCandidate, error) {
	return func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("测试禁止联网") }, nil, nil
}

func TestNativeCLIParallelRoundEndToEnd(t *testing.T) {
	app, dir := cliRuntimeFixture(t)
	for k, v := range map[string]string{"fixture-new-mode": "parallel-round", "fixture-command-log": ""} {
		if err := os.WriteFile(filepath.Join(dir, k), []byte(v), 0600); err != nil {
			t.Fatal(err)
		}
	}
	bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
	svc := racer.NewService(app.Store, app.Vault, nil, core.ModeLive, bridge, isolatedRacerRegions{})
	defer svc.Shutdown()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	task, err := svc.StartTask(ctx, racer.StartRacerRequest{AccountIDs: []string{"acc-cli-rt"}, MultiRegionEnabled: true, RegionCodes: []string{"US", "JP"}, RegionProbeConcurrency: 3, GPUPriority: []string{"G4-Blackwell-96GB"}, MaxAttempts: 1}, "test")
	if err != nil {
		t.Fatal(err)
	}
	var seen bool
	for !seen {
		for _, ev := range svc.RecentEvents(50) {
			if ev.Type == "winner_pending" && ev.TaskID == task.ID {
				if ev.InFlight == nil || *ev.InFlight != 2 || ev.PeakConcurrency != 3 {
					t.Fatal("胜出后应有两路仍在等待回执")
				}
				seen = true
				break
			}
			if ev.Type == "task_failed" || ev.Type == "release_unconfirmed" {
				t.Fatalf("模拟并发失败：%s", ev.Message)
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("未及时确认首胜")
		case <-time.After(15 * time.Millisecond):
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "late"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for {
		got, err := svc.GetTask(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status == "failed" || got.Status == "cancelled" {
			t.Fatalf("未保留胜卡：%s", got.Status)
		}
		if got.Status == "succeeded" && got.ReleasedDuplicatesCount == 2 {
			if got.InFlight == nil || *got.InFlight != 0 || got.PeakConcurrency != 3 || got.WinnerNodeID == nil {
				t.Fatal("任务结果未归零或缺少胜卡")
			}
			var endpoint string
			if err := app.Store.Reader().QueryRow("SELECT colab_endpoint FROM pool_nodes WHERE id=?", *got.WinnerNodeID).Scan(&endpoint); err != nil || endpoint != "winner-direct" {
				t.Fatal("入池的实例不正确")
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("未收齐两张重复卡的释放回执")
		case <-time.After(20 * time.Millisecond):
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, "fixture-sessions"))
	if err != nil || !strings.Contains(string(raw), "] winner-direct |") || strings.Count(string(raw), "Hardware:") != 1 {
		t.Fatal("最终清单应只剩下胜卡")
	}
	commands, err := os.ReadFile(filepath.Join(dir, "fixture-command-log"))
	if err != nil || strings.Count(string(commands), "new\n") != 3 || strings.Count(string(commands), "stop\n") != 2 || strings.Count(string(commands), "usage\n") != 5 || !strings.Contains(string(commands), "sessions\nusage\nnew\n") {
		t.Fatalf("期望一次共享用量预检、三次创建、两次停止和四次用量复核，实际命令：%s", commands)
	}
}

func TestNativeCLITaskCleansLateAllocationAcrossRounds(t *testing.T) {
	app, dir := cliRuntimeFixture(t)
	for k, v := range map[string]string{"fixture-new-mode": "late-after-timeout", "fixture-command-log": ""} {
		if err := os.WriteFile(filepath.Join(dir, k), []byte(v), 0600); err != nil {
			t.Fatal(err)
		}
	}
	bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
	svc := racer.NewService(app.Store, app.Vault, nil, core.ModeLive, bridge, isolatedRacerRegions{})
	defer svc.Shutdown()
	task, err := svc.StartTask(t.Context(), racer.StartRacerRequest{AccountIDs: []string{"acc-cli-rt"}, GPUPriority: []string{"G4-Blackwell-96GB"}, MaxAttempts: 2, IntervalSeconds: 0.05, ExecuteSync: true}, "test")
	if err != nil {
		t.Fatal(err)
	}
	calls, err := os.ReadFile(filepath.Join(dir, "fixture-command-log"))
	if err != nil {
		t.Fatal(err)
	}
	stops := strings.Count(string(calls), "stop\n")
	if task.Status != "succeeded" || task.ReleasedDuplicatesCount != 1 || stops != 1 || strings.Count(string(calls), "new\n") != 2 {
		t.Fatalf("跨轮次迟到卡状态 %s，停止 %d 次，任务核销 %d 台", task.Status, stops, task.ReleasedDuplicatesCount)
	}
	events := 0
	for _, l := range task.Logs {
		if l.Type == "duplicate_released" {
			events++
		}
		if l.Type == "release_unconfirmed" || l.NodeID == "late-before-round" || strings.Contains(l.Message, "late-before-round") {
			t.Error("已核销迟到卡仍待核对或日志暴露端点")
		}
	}
	if events != 1 {
		t.Fatalf("迟到卡核销事件 %d，预期一次", events)
	}
}
