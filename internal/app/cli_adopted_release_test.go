package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
)

// 两张卡都由别的控制台创建，测试从账号同步到单卡核对、释放及异地停卡的完整流程。
func TestAdoptedCardsSyncReconcileAndRelease(t *testing.T) {
	application, dir := cliRuntimeFixture(t)
	application.Accounts.SetOnRuntimeSync(nil)
	ctx := t.Context()
	write := func(file, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "fixture-"+file), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const first = "[?] endpoint-first | Hardware: T4 | Shape: STANDARD | Variant: GPU\n"
	const second = "[?] endpoint-second | Hardware: G4 | Shape: STANDARD | Variant: GPU\n"
	write("sessions", first+second)
	write("command-log", "")
	if _, err := application.Accounts.SyncAccount(ctx, "acc-cli-rt", "test"); err != nil {
		t.Fatal(err)
	}
	idFor := func(endpoint string) string {
		t.Helper()
		var id string
		err := application.Store.Reader().QueryRow(`SELECT id FROM pool_nodes WHERE account_id='acc-cli-rt'
			AND colab_endpoint=? AND status='running' AND COALESCE(cli_session_name,'')=''`, endpoint).Scan(&id)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	firstID, secondID := idFor("endpoint-first"), idFor("endpoint-second")
	if res, err := application.Pool.ReconcileNode(ctx, firstID, "test"); err != nil || !res.Online || res.Removed {
		t.Fatalf("在线实例应保留，回执 %+v，错误 %v", res, err)
	}
	if res, err := application.Pool.StopNode(ctx, firstID, pool.StopNodeRequest{Force: true}, "test"); err != nil || !res.VerifiedStopped {
		t.Fatalf("单卡释放未通过，回执 %+v，错误 %v", res, err)
	}
	sessions, err := os.ReadFile(filepath.Join(dir, "fixture-sessions"))
	if err != nil || string(sessions) != second || idFor("endpoint-second") != secondID {
		t.Fatal("同账号另一张卡被更改")
	}
	write("sessions", "")
	write("email", "unrelated@example.invalid")
	if res, err := application.Pool.ReconcileNode(ctx, secondID, "test"); err == nil || res.Removed {
		t.Fatal("不能使用其他账号的空清单清卡")
	}
	write("email", "cli-fixture@example.invalid")
	if res, err := application.Pool.ReconcileNode(ctx, secondID, "test"); err != nil || !res.Removed {
		t.Fatalf("未清理异地停机记录：%+v %v", res, err)
	}
	var activeOrUnverified int
	if err := application.Store.Reader().QueryRow(
		"SELECT COUNT(*) FROM pool_nodes WHERE account_id='acc-cli-rt' AND (status<>'stopped' OR verified_stopped=0)",
	).Scan(&activeOrUnverified); err != nil || activeOrUnverified != 0 {
		t.Fatalf("显卡池仍有 %d 条活跃或未核实停机记录（err=%v）", activeOrUnverified, err)
	}
	var firstStatus string
	var firstVerified int
	if err := application.Store.Reader().QueryRow(
		"SELECT status, verified_stopped FROM pool_nodes WHERE id=?",
		firstID,
	).Scan(&firstStatus, &firstVerified); err != nil || firstStatus != "stopped" || firstVerified != 1 {
		t.Fatalf("首卡在 72 小时结算窗内应保留为已核实停机，实际 status=%q verified=%d err=%v", firstStatus, firstVerified, err)
	}
	log, err := os.ReadFile(filepath.Join(dir, "fixture-command-log"))
	if err != nil || strings.Count(string(log), "stop\n") != 1 {
		t.Fatal("只允许释放时下发一次停机命令")
	}
}

func TestReleaseAdoptedCLIEndpoint(t *testing.T) {
	const target = "[?] endpoint-target | Hardware: T4 | Shape: STANDARD | Variant: GPU\n"
	const other = "[?] endpoint-other | Hardware: G4 | Shape: STANDARD | Variant: GPU\n"
	const named = "[mine] endpoint-owned | Hardware: L4 | Shape: STANDARD | Variant: GPU\n"
	const collision = "[endpoint-target] endpoint-owned | Hardware: G4 | Shape: STANDARD | Variant: GPU\n"
	for _, tc := range []struct {
		name, inventory, after string
		stop, verified         bool
	}{
		{"仅释放目标端点", other + target + named, other + named, true, true},
		{"端点已消失", other, other, false, true},
		{"其他别名占用目标端点", target + collision, target + collision, false, false},
		{"本地别名占用目标端点", target, target, false, false},
		{"端点重复", target + target, target + target, false, false},
		{"原会话已丢失别名", target, target, false, false},
		{"原会话已改名", named, named, false, false},
		{"缓存期间身份变更", target, target, false, false},
		{"身份变更后返回空清单", "", "", false, false},
		{"节点归属不匹配", target, target, false, false},
		{"竞速回收不走端点", target, target, false, false},
		{"关闭严格双查仍走纳管双查释放", target, "", true, true},
		{"停后仍在线", target, target, true, false},
		{"用量未同步", target + other, other, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _, dir, id := driveMountFixture(t)
			if _, err := b.store.SQL.Exec("UPDATE pool_nodes SET colab_endpoint='endpoint-target',cli_session_name=NULL WHERE id=?", id); err != nil {
				t.Fatal(err)
			}
			write := func(name, data string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, "fixture-"+name), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			read := func(name string) string {
				t.Helper()
				data, err := os.ReadFile(filepath.Join(dir, "fixture-"+name))
				if err != nil {
					t.Fatal(err)
				}
				return strings.TrimSpace(string(data))
			}
			write("command-log", "")
			write("sessions", tc.inventory)
			write("email", "fixture@example.invalid")
			req := pool.ReleaseRuntimeRequest{Mode: "live", AccountID: "a", NodeID: id, ColabEndpoint: "endpoint-target", EnforceDoubleCheck: true}
			switch tc.name {
			case "缓存期间身份变更", "身份变更后返回空清单":
				write("email", "different@example.invalid")
			case "原会话已改名":
				req.ColabEndpoint = "endpoint-owned"
				req.CLISessionName = "previous"
			case "原会话已丢失别名":
				req.CLISessionName = "previous"
			case "本地别名占用目标端点":
				if err := os.WriteFile(filepath.Join(dir, "sessions.json"), []byte(`{"endpoint-target":{"endpoint":"endpoint-other"}}`), 0600); err != nil {
					t.Fatal(err)
				}
			case "节点归属不匹配":
				req.NodeID = "other"
			case "关闭严格双查仍走纳管双查释放":
				req.EnforceDoubleCheck = false
			case "停后仍在线":
				write("still-active", "")
			case "用量未同步":
				write("usage-lag", "")
			}
			var ok bool
			var err error
			if tc.name == "竞速回收不走端点" {
				ok, err = b.Release(t.Context(), racer.ReleaseRequest{RuntimeID: id, AccountID: "a", ColabEndpoint: req.ColabEndpoint, Mode: req.Mode, EnforceDoubleCheck: true})
			} else {
				ok, err = b.ReleaseRuntime(t.Context(), req)
			}
			commands := read("command-log")
			if ok != tc.verified || (err == nil) != tc.verified {
				t.Fatalf("释放确认=%v，错误=%v，命令=%q", ok, err, commands)
			}
			if got := read("sessions"); got != strings.TrimSpace(tc.after) {
				t.Fatalf("剩余清单不匹配：%s", got)
			}
			if stops := strings.Count(commands, "stop"); (stops == 1) != tc.stop || stops > 1 {
				t.Fatalf("错误释放调用：%q", commands)
			}
			if tc.verified && (!strings.Contains(commands, "whoami") || strings.Count(commands, "usage") != 2) {
				t.Fatalf("身份和双重复核不完整：%q", commands)
			}
		})
	}
}
