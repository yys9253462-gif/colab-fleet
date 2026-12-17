package accounts

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS55M1506StartCLIWebLoginForceRestartQuotaAndExpireRace 验证 S55-P2-36（M15-06）：
//  1. 路径甲：强制重启（forceRestart=true）遇并发上限 409 时，绝不能在上限校验前提前取消/销毁既有活跃会话；
//  2. 路径乙：StartWebLogin 期间或写入 cliWebSessions 微窗口内环境被并发删号标为 expired 时，
//     必须及时销毁并移除内存会话、释放锁并立即补调 cleanupExpiredCLIEnvironment 回收物理目录。
func TestS55M1506StartCLIWebLoginForceRestartQuotaAndExpireRace(t *testing.T) {
	ctx := context.Background()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)

	t.Run("路径甲_强制重启遇并发上限409保持既有活跃会话完好无损", func(t *testing.T) {
		svc, _, _, _ := newTestEnv(t, core.ModeLive)
		t.Cleanup(svc.Shutdown)

		targetEnv, err := svc.startCLIEnvironment(ctx, "M1506目标会话")
		if err != nil {
			t.Fatal(err)
		}
		targetDir, err := checkedCLIProfile(svc.settings.DataDir, targetEnv.EnvironmentID)
		if err != nil {
			t.Fatal(err)
		}
		writeCLIReply(t, targetDir, "web-login", "code-m1506-target|target1506@example.test")

		if _, err := svc.StartCLIWebLogin(ctx, targetEnv.EnvironmentID, false); err != nil {
			t.Fatalf("首次启动目标网页登录失败：%v", err)
		}

		// 填满其余 7 个活跃占位会话（总计 8 个）并模拟另一请求正在强制重启中预占 cliWebReserved=1，
		// 此时对 targetEnv 发起 forceRestart=true 算得 activeCount = 8 + 1 - 1 = 8 >= 8 应返回 409。
		svc.cliWebMu.Lock()
		origItem := svc.cliWebSessions[targetEnv.EnvironmentID]
		for i := 1; i < maxActiveCLIWebLogins; i++ {
			placeholderID := "cli-0000000000000000000000000000000" + string(rune('0'+i))
			svc.cliWebSessions[placeholderID] = &managedCLIWebLogin{
				id:          placeholderID,
				submitting:  true,
				expiresTime: svc.now().Add(10 * time.Minute),
				released:    make(chan struct{}),
			}
		}
		svc.cliWebReserved = 1
		svc.cliWebMu.Unlock()

		// 清理前把人工占位项与 reserved 恢复，以免 Shutdown 阻塞在无 session 的占位项。
		t.Cleanup(func() {
			svc.cliWebMu.Lock()
			for i := 1; i < maxActiveCLIWebLogins; i++ {
				placeholderID := "cli-0000000000000000000000000000000" + string(rune('0'+i))
				delete(svc.cliWebSessions, placeholderID)
			}
			svc.cliWebReserved = 0
			svc.cliWebMu.Unlock()
		})

		_, restartErr := svc.StartCLIWebLogin(ctx, targetEnv.EnvironmentID, true)
		if !errors.Is(restartErr, ErrConflict) {
			t.Fatalf("超限强制重启应返回 ErrConflict，实际：%v", restartErr)
		}

		svc.cliWebMu.Lock()
		curItem, stillPresent := svc.cliWebSessions[targetEnv.EnvironmentID]
		cancelled := curItem != nil && curItem.cancelled
		svc.cliWebMu.Unlock()

		if !stillPresent || curItem != origItem {
			t.Fatalf("强制重启遇 409 超限后，原正常活跃会话被提前销毁移除：stillPresent=%v", stillPresent)
		}
		if cancelled {
			t.Fatalf("强制重启遇 409 超限后，原正常活跃会话被提前标为 cancelled=true")
		}
		if !origItem.session.Alive() {
			t.Fatalf("强制重启遇 409 超限后，原正常活跃会话子进程被提前杀死")
		}
	})

	t.Run("路径乙_启动期检出环境过期释锁后立即补调清理物理目录", func(t *testing.T) {
		svc, store, _, _ := newTestEnv(t, core.ModeLive)
		t.Cleanup(svc.Shutdown)

		env, err := svc.startCLIEnvironment(ctx, "M1506启动期过期")
		if err != nil {
			t.Fatal(err)
		}
		dir, err := checkedCLIProfile(svc.settings.DataDir, env.EnvironmentID)
		if err != nil {
			t.Fatal(err)
		}
		writeCLIReply(t, dir, "web-login", "code-m1506-exp|exp1506@example.test")

		// 模拟 StartCLIWebLogin 拿锁进入 authenticating 后，并发删号把该环境标为 expired。
		if _, err := store.SQL.ExecContext(ctx, `
			CREATE TRIGGER trig_m1506_expire_on_auth
			AFTER UPDATE OF result_status ON cli_account_environments
			WHEN NEW.result_status = 'authenticating'
			BEGIN
				UPDATE cli_account_environments SET result_status = 'expired' WHERE id = NEW.id;
			END`); err != nil {
			t.Fatal(err)
		}

		_, startErr := svc.StartCLIWebLogin(ctx, env.EnvironmentID, false)
		if !errors.Is(startErr, ErrConflict) {
			t.Fatalf("启动期环境过期应返回 ErrConflict，实际：%v", startErr)
		}
		if _, statErr := os.Stat(dir); !os.IsNotExist(statErr) {
			t.Fatalf("启动期检出环境过期释锁后未立即补调清理物理目录，目录仍残留：%s (statErr=%v)", dir, statErr)
		}
		svc.cliWebMu.Lock()
		_, leaked := svc.cliWebSessions[env.EnvironmentID]
		svc.cliWebMu.Unlock()
		if leaked {
			t.Fatalf("过期环境不得残留内存网页会话：%s", env.EnvironmentID)
		}
	})

	t.Run("路径丙_并发删号落在写入cliWebSessions微窗口内不残留过期会话并清理目录", func(t *testing.T) {
		svc, store, _, _ := newTestEnv(t, core.ModeLive)
		t.Cleanup(svc.Shutdown)

		env, err := svc.startCLIEnvironment(ctx, "M1506微窗口过期")
		if err != nil {
			t.Fatal(err)
		}
		dir, err := checkedCLIProfile(svc.settings.DataDir, env.EnvironmentID)
		if err != nil {
			t.Fatal(err)
		}
		writeCLIReply(t, dir, "web-login", "code-m1506-race|race1506@example.test")

		// 在 readCLIEnvironment 通过之后、写入 cliWebSessions 之前模拟 DeleteAccount 标过期并 CancelCLIWebLogin 扑空。
		svc.cliWebMu.Lock()
		svc.cliWebBeforeRegisterHook = func(envID string) {
			if _, execErr := store.SQL.ExecContext(ctx, `UPDATE cli_account_environments SET result_status='expired' WHERE id=?`, envID); execErr != nil {
				t.Errorf("模拟并发标过期失败：%v", execErr)
			}
			_, _ = svc.CancelCLIWebLogin(ctx, envID)
		}
		svc.cliWebMu.Unlock()

		_, startErr := svc.StartCLIWebLogin(ctx, env.EnvironmentID, false)
		if !errors.Is(startErr, ErrConflict) {
			t.Fatalf("微窗口并发标过期应被写入后复查拦截并返回 ErrConflict，实际：%v", startErr)
		}
		svc.cliWebMu.Lock()
		_, leaked := svc.cliWebSessions[env.EnvironmentID]
		svc.cliWebMu.Unlock()
		if leaked {
			t.Fatalf("微窗口并发删号后仍向 cliWebSessions 残留了过期会话：%s", env.EnvironmentID)
		}
		if _, statErr := os.Stat(dir); !os.IsNotExist(statErr) {
			t.Fatalf("微窗口复查过期销毁会话后应同步回收物理目录，实际 statErr=%v", statErr)
		}
	})
}
