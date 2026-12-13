package accounts

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestCLISyncRecoversRuntimeStartWithoutBackdatingBilling(t *testing.T) {
	ctx := t.Context()
	s, store, _, _ := newTestEnv(t, core.ModeLive)
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)
	seen := time.Now().UTC().Truncate(time.Second)
	now := seen
	s.clock = func() time.Time { return now }
	env, err := s.startCLIEnvironment(ctx, "时间核对")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := checkedCLIProfile(s.settings.DataDir, env.EnvironmentID)
	if err != nil {
		t.Fatal(err)
	}
	history := filepath.Join(dir, ".config", "colab-cli", "history")
	if err := os.MkdirAll(history, 0700); err != nil {
		t.Fatal(err)
	}
	created := func(name, endpoint string, at time.Time) {
		t.Helper()
		event := fmt.Sprintf(`{"timestamp":%q,"event_type":"session_created","endpoint":%q}`, formatISOUTC(at), endpoint)
		if err := os.WriteFile(filepath.Join(history, name+".jsonl"), []byte(event+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	inventory := func(pairs ...string) {
		t.Helper()
		rows := make([]string, 0, len(pairs))
		for _, pair := range pairs {
			name, ep, _ := strings.Cut(pair, "/")
			rows = append(rows, fmt.Sprintf("[%s] %s | Hardware: T4 | Shape: Normal | Variant: GPU", name, ep))
		}
		writeCLIReply(t, dir, "sessions", strings.Join(rows, "\n"))
		writeCLIReply(t, dir, "usage", fmt.Sprintf("Current balance: 100 compute units\nUsage rate: 8.00/hr\nActive assignments: %d", len(rows)))
	}
	writeCLIReply(t, dir, "whoami", "Email: time@example.invalid\nScopes: https://www.googleapis.com/auth/colaboratory https://www.googleapis.com/auth/userinfo.email")
	early, late := seen.Add(-3*time.Hour), seen.Add(-time.Hour)
	created("first", "ep-first", early)
	created("late", "ep-late", late)
	created("reuse", "ep-old", early)
	created("future", "ep-future", seen.Add(time.Hour))
	inventory("first/ep-first", "?/ep-late", "reuse/ep-reuse", "future/ep-future")
	triggered := make(chan string, 8)
	s.SetOnRuntimeSync(func(accountID string) { triggered <- accountID })
	result, err := s.completeCLIEnvironment(ctx, env.EnvironmentID)
	if err != nil || result.Status != "registered" {
		t.Fatalf("模拟注册失败 %v", err)
	}
	select {
	case got := <-triggered:
		if got != result.AccountID {
			t.Fatal("通知了其他账号的运行时")
		}
	case <-time.After(time.Second):
		t.Error("登录后没有自动触发纳管运行时核对")
	}
	check := func(ep, want string, observed time.Time) string {
		t.Helper()
		var id, recorded, actual string
		err := store.Reader().QueryRowContext(ctx, `SELECT id,created_at,COALESCE(runtime_started_at,'') FROM pool_nodes
			WHERE account_id=? AND colab_endpoint=? AND status='running'`, result.AccountID, ep).Scan(&id, &recorded, &actual)
		if err != nil {
			t.Fatal(err)
		}
		if recorded != formatISOUTC(observed) || actual != want {
			t.Errorf("%s 的纳管时间 %s，开卡时间 %q，期望分别为 %s 和 %q", ep, recorded, actual, formatISOUTC(observed), want)
		}
		return id
	}
	first := check("ep-first", formatISOUTC(early), seen)
	unknown := check("ep-late", "", seen)
	check("ep-reuse", "", seen)
	check("ep-future", "", seen)
	syncNow := func() {
		t.Helper()
		now = now.Add(5 * time.Minute)
		got, err := s.SyncAccount(ctx, result.AccountID, "test")
		if err != nil || got.CCUInfo.LoggedCUConsumed != 0 {
			t.Fatalf("补证不应导致同步失败或生成扣款流水 %v", err)
		}
	}
	created("first", "ep-first", early.Add(-time.Hour))
	created("future", "ep-future", seen.Add(2*time.Minute))
	inventory("first/ep-first", "late/ep-late", "reuse/ep-reuse", "future/ep-future")
	syncNow()
	if check("ep-first", formatISOUTC(early), seen) != first || check("ep-late", formatISOUTC(late), seen) != unknown {
		t.Error("补证不应替换节点")
	}
	check("ep-reuse", "", seen)
	check("ep-future", "", seen)
	// 已经确认消失的端点再次出现，不能继承上一张卡的创建记录。
	inventory("late/ep-late")
	syncNow()
	inventory("first/ep-first", "late/ep-late")
	syncNow()
	if check("ep-first", "", now) == first {
		t.Error("复用端点应当创建新记录")
	}
	syncNow()
	check("ep-first", "", now.Add(-5*time.Minute))
}
