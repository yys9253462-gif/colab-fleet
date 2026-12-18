package colab

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestS56DisableCLIUpdateCheckPreservesSettings(t *testing.T) {
	home := t.TempDir()
	cfgDir := filepath.Join(home, ".config", "colab-cli")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(cfgDir, "settings.json")
	seed := `{"enable_update_check": true, "use_public_api": true, "custom_flag": "keep-me"}`
	if err := os.WriteFile(settingsPath, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := EnsureCLIUpdateCheckDisabled(home); err != nil {
		t.Fatalf("关闭更新检测失败：%v", err)
	}
	raw, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("settings.json 格式损坏：%v", err)
	}
	if v, ok := doc["enable_update_check"].(bool); !ok || v {
		t.Fatalf("期望 enable_update_check=false，实际=%v", doc["enable_update_check"])
	}
	if v, ok := doc["use_public_api"].(bool); !ok || !v {
		t.Fatalf("原有字段 use_public_api 丢失：%v", doc)
	}
	if v, ok := doc["custom_flag"].(string); !ok || v != "keep-me" {
		t.Fatalf("原有字段 custom_flag 丢失：%v", doc)
	}
	if runtime.GOOS != "windows" {
		st, err := os.Stat(settingsPath)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("settings.json 权限应为 0600，实际=%o", st.Mode().Perm())
		}
	}
	// 再次调用应命中内存缓存且不修改文件。
	stBefore, _ := os.Stat(settingsPath)
	if err := EnsureCLIUpdateCheckDisabled(home); err != nil {
		t.Fatalf("幂等二次调用失败：%v", err)
	}
	stAfter, _ := os.Stat(settingsPath)
	if !stAfter.ModTime().Equal(stBefore.ModTime()) {
		t.Fatalf("已关闭更新检测后二次调用不应重写文件")
	}
}

func TestS56PreflightBaselineReusedNoDoubleSnapshot(t *testing.T) {
	p := fixtureCLIProfile(t)
	p.SetVerifiedIdentity("owner@example.invalid")
	writeCLIState(t, p, "recheck", "six")

	// 新鲜预检基线（<= 10 秒，且本地 sessions.json 空白一致）：批组 snapshot 不应再发远程 sessions 或 usage。
	receipt := &AllocationReceipt{
		ReviewEndpoints: nil,
		ReviewRate:      0,
		Preflight: &CLIPreflightSnapshot{
			VerifiedAt: time.Now().UTC(),
			Rows:       nil,
			Local:      map[string]CLIListedSession{},
			Info:       &CCUInfo{CurrentBalance: 100, ConsumptionRateHourly: 0, AssignmentsCount: 0},
		},
		RecordClaim: func(string, string) error { return nil },
	}
	g, leave, err := p.joinWithReceipt(t.Context(), "s56-reuse-fast", nil, receipt)
	if err != nil {
		t.Fatalf("复用新鲜基线入组失败：%v", err)
	}
	defer leave()
	if !g.reviewedSnapshot || g.before == nil || len(g.before.known) != 0 {
		t.Fatalf("批组未正确继承新鲜基线：reviewed=%v before=%+v", g.reviewedSnapshot, g.before)
	}
	if got := lenMustRead(p.home, "recheck-sessions"); got != 0 {
		t.Fatalf("S56-T1-1 失败：复用新鲜基线时仍重复发出了 %d 次远程 sessions 子进程", got)
	}
	if got := lenMustRead(p.home, "recheck-usage"); got != 0 {
		t.Fatalf("S56-T1-1 失败：复用新鲜基线时仍重复发出了 %d 次远程 usage 子进程", got)
	}
	leave()

	// 陈旧预检基线（> 10 秒）必须安全回退到远程完整预检。
	stale := &AllocationReceipt{
		Preflight: &CLIPreflightSnapshot{
			VerifiedAt: time.Now().UTC().Add(-15 * time.Second),
			Rows:       nil,
			Local:      map[string]CLIListedSession{},
			Info:       &CCUInfo{CurrentBalance: 100, ConsumptionRateHourly: 0, AssignmentsCount: 0},
		},
		RecordClaim: func(string, string) error { return nil },
	}
	_, leave2, err := p.joinWithReceipt(t.Context(), "s56-reuse-stale", nil, stale)
	if err != nil {
		t.Fatalf("陈旧基线回退远程预检失败：%v", err)
	}
	leave2()
	if lenMustRead(p.home, "recheck-sessions") == 0 || lenMustRead(p.home, "recheck-usage") == 0 {
		t.Fatalf("超过 10 秒陈旧基线未安全回退远程预检：sessions=%d usage=%d",
			lenMustRead(p.home, "recheck-sessions"), lenMustRead(p.home, "recheck-usage"))
	}
}

func TestS56RecheckReaderOrdersHealthyByLatency(t *testing.T) {
	noopDial := func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("unused") }
	g := &cliAllocationGroup{
		healthy: []cliReadRoute{
			{name: "aaa-jp", dial: noopDial, latencyMs: 1521},
			{name: "bbb-unknown", dial: noopDial, latencyMs: 0},
			{name: "ccc-us", dial: noopDial, latencyMs: 668},
			{name: "ddd-se", dial: noopDial, latencyMs: 174},
		},
		pendingRoutes: []cliReadRoute{
			{name: "eee-kr", dial: noopDial, latencyMs: 1673},
		},
	}
	r := g.recheckReader(&CLIProfile{})
	want := []string{"ddd-se", "ccc-us", "aaa-jp", "bbb-unknown", "eee-kr"}
	if len(r.routes) != len(want) {
		t.Fatalf("核对路线数量不符：got=%d want=%d", len(r.routes), len(want))
	}
	for i, w := range want {
		if r.routes[i].name != w {
			t.Fatalf("核对路线排序未按延迟升序：pos=%d got=%s want=%s", i, r.routes[i].name, w)
		}
	}
}
