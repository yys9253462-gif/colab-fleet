package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestCLIScanDatesOnlyCurrentSessionLifecycle(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	home := privateCLITempDir(t)
	profile, err := colab.NewCLIProfile(exe, home)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "fixture-sessions"),
		[]byte("[worker] ep-current | Hardware: T4 | Shape: STANDARD | Variant: GPU"), 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".config", "colab-cli", "history")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	const old = `{"timestamp":"2026-12-01T08:00:00Z","event_type":"session_created","endpoint":"ep-old"}`
	const newSession = `{"timestamp":"2026-12-08T18:21:19.123456+08:00","event_type":"session_created","endpoint":"ep-current"}`
	const stopped = `{"timestamp":"2026-12-08T09:00:00Z","event_type":"session_terminated","reason":"user_requested"}`
	const unnamed = `{"timestamp":"2026-12-11T00:00:00Z","event_type":"session_created"}`
	const badTime = `{"timestamp":"invalid","event_type":"session_created","endpoint":"ep-current"}`
	const expected = "2026-12-08T10:21:19Z"
	longExecution := `{"event_type":"execution","outputs":"` + strings.Repeat("x", 180000) + `"}`
	for _, tc := range []struct{ label, lines, want string }{
		{"同名重建和合法末行", strings.Join([]string{old, stopped, newSession}, "\n"), expected},
		{"先前端点后来被另一个创建替代", newSession + "\n" + old + "\n", ""},
		{"终止后还有普通或损坏记录", newSession + "\n" + stopped + "\n" + longExecution + "\n" + "坏行", ""},
		{"最新创建无端点", newSession + "\n" + unnamed, ""},
		{"最新匹配创建的时间无法确认", newSession + "\n" + badTime, ""},
		{"独立过期端点", old, ""},
		{"跳过损坏行和超长执行输出", old + "\n" + longExecution + "\n" + newSession + "\r\n" + longExecution + "\n{invalid", expected},
		{"普通事件内部的字段不是创建", newSession + "\n" + `{"event_type":"execution","outputs":{"event_type":"session_terminated"}}`, expected},
	} {
		t.Run(tc.label, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(dir, "worker.jsonl"), []byte(tc.lines), 0600); err != nil {
				t.Fatal(err)
			}
			list, err := scanCLI(t.Context(), profile)
			if err != nil || len(list) != 1 {
				t.Fatalf("本地模拟清单异常，条数 %d，错误 %v", len(list), err)
			}
			if list[0].ColabEndpoint != "ep-current" || list[0].CreatedAt != tc.want {
				t.Errorf("当前端点的创建时间为 %q，期望 %q", list[0].CreatedAt, tc.want)
			}
		})
	}
}
