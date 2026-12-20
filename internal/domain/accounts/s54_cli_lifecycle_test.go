package accounts

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func waitForFixtureFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("等待夹具标记文件超时: %s", path)
}

func TestS54P237SubmitCodeInFlightCancelShutdownAndConcurrencyLimit(t *testing.T) {
	ctx := context.Background()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)

	t.Run("在途换证期间可被CancelCLIWebLogin中止且不登记账号", func(t *testing.T) {
		svc, store, _, _ := newTestEnv(t, core.ModeLive)
		t.Cleanup(svc.Shutdown)

		env, err := svc.startCLIEnvironment(ctx, "P237取消测试")
		if err != nil {
			t.Fatal(err)
		}
		dir, err := checkedCLIProfile(svc.settings.DataDir, env.EnvironmentID)
		if err != nil {
			t.Fatal(err)
		}
		writeCLIReply(t, dir, "web-login", "code-p237-cancel|cancel237@example.test|hold")
		if _, err := svc.StartCLIWebLogin(ctx, env.EnvironmentID, false); err != nil {
			t.Fatal(err)
		}

		submitDone := make(chan error, 1)
		go func() {
			_, submitErr := svc.SubmitCLIWebLoginCode(ctx, env.EnvironmentID, "code-p237-cancel")
			submitDone <- submitErr
		}()
		waitForFixtureFile(t, filepath.Join(dir, "fixture-submit-entered"), 10*time.Second)

		// 重入并发提交必须报 ErrConflict 拦截，不能误报会话不存在。
		if _, dupErr := svc.SubmitCLIWebLoginCode(ctx, env.EnvironmentID, "code-p237-cancel"); !errors.Is(dupErr, ErrConflict) || !strings.Contains(dupErr.Error(), "换证") {
			t.Fatalf("在途换证重复提交应返回正在换证冲突提示，实际: %v", dupErr)
		}

		cancelRes, err := svc.CancelCLIWebLogin(ctx, env.EnvironmentID)
		if err != nil {
			t.Fatalf("取消在途换证失败: %v", err)
		}
		if !strings.Contains(cancelRes.Message, "已关闭并回收") {
			t.Fatalf("取消在途换证被误报无活跃会话: %+v", cancelRes)
		}

		// 若旧代码未终止子进程，此处释放后会继续入库；已修复代码在取消时已杀死子进程。
		_ = os.WriteFile(filepath.Join(dir, "fixture-submit-release"), []byte("1"), 0600)
		select {
		case submitErr := <-submitDone:
			if submitErr == nil {
				t.Fatalf("已被取消的在途换证不得返回成功并入库")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("等待被取消的 SubmitCLIWebLoginCode 返回超时")
		}

		var count int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM accounts WHERE email='cancel237@example.test'`).Scan(&count); err != nil || count != 0 {
			t.Fatalf("取消在途换证后不得自动入库账号，实际 count=%d err=%v", count, err)
		}
		st, err := svc.cliEnvironmentStatus(ctx, env.EnvironmentID)
		if err != nil || st.Status != "pending" {
			t.Fatalf("取消在途换证后环境状态应归位 pending，实际: %+v err=%v", st, err)
		}
		lease, ok, leaseErr := colab.TryCLIEnvironmentLease(dir + ".login.lock")
		if leaseErr != nil || !ok {
			t.Fatalf("取消在途换证后应已释放目录租约锁: ok=%v err=%v", ok, leaseErr)
		}
		_ = lease.Close()
	})

	t.Run("优雅停服可终止在途换证子进程并等待释放锁", func(t *testing.T) {
		svc, _, _, _ := newTestEnv(t, core.ModeLive)
		t.Cleanup(svc.Shutdown)

		env, err := svc.startCLIEnvironment(ctx, "P237停服测试")
		if err != nil {
			t.Fatal(err)
		}
		dir, err := checkedCLIProfile(svc.settings.DataDir, env.EnvironmentID)
		if err != nil {
			t.Fatal(err)
		}
		writeCLIReply(t, dir, "web-login", "code-p237-stop|stop237@example.test|hold")
		if _, err := svc.StartCLIWebLogin(ctx, env.EnvironmentID, false); err != nil {
			t.Fatal(err)
		}

		submitDone := make(chan error, 1)
		go func() {
			_, submitErr := svc.SubmitCLIWebLoginCode(ctx, env.EnvironmentID, "code-p237-stop")
			submitDone <- submitErr
		}()
		waitForFixtureFile(t, filepath.Join(dir, "fixture-submit-entered"), 10*time.Second)

		svc.ShutdownCLIWebLogins()

		// 停服返回后，目录租约锁必须已释放、环境已归位 pending，且在途提交已迅速结束。
		lease, ok, leaseErr := colab.TryCLIEnvironmentLease(dir + ".login.lock")
		if leaseErr != nil || !ok {
			t.Fatalf("优雅停服返回后在途换证目录租约锁仍被占用: ok=%v err=%v", ok, leaseErr)
		}
		_ = lease.Close()

		select {
		case submitErr := <-submitDone:
			if submitErr == nil {
				t.Fatalf("优雅停服中止的在途换证不得返回成功")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("等待停服中止的 SubmitCLIWebLoginCode 返回超时")
		}
	})

	t.Run("并发上限计入在途换证子进程", func(t *testing.T) {
		svc, _, _, _ := newTestEnv(t, core.ModeLive)
		t.Cleanup(svc.Shutdown)

		envIDs := make([]string, 0, maxActiveCLIWebLogins+1)
		var firstDir string
		for i := range maxActiveCLIWebLogins + 1 {
			env, err := svc.startCLIEnvironment(ctx, fmt.Sprintf("P237上限-%d", i))
			if err != nil {
				t.Fatal(err)
			}
			dir, err := checkedCLIProfile(svc.settings.DataDir, env.EnvironmentID)
			if err != nil {
				t.Fatal(err)
			}
			writeCLIReply(t, dir, "web-login", fmt.Sprintf("code-%d|cap%d@example.test|hold", i, i))
			envIDs = append(envIDs, env.EnvironmentID)
			if i == 0 {
				firstDir = dir
			}
		}
		for i := range maxActiveCLIWebLogins {
			if _, err := svc.StartCLIWebLogin(ctx, envIDs[i], false); err != nil {
				t.Fatalf("启动第 %d 个会话失败: %v", i+1, err)
			}
		}

		// 将第 1 个会话推入在途阻塞换证，总占用仍为 maxActiveCLIWebLogins=8，第 9 个发起必须被限流拦截。
		submitDone := make(chan error, 1)
		go func() {
			_, submitErr := svc.SubmitCLIWebLoginCode(ctx, envIDs[0], "code-0")
			submitDone <- submitErr
		}()
		waitForFixtureFile(t, filepath.Join(firstDir, "fixture-submit-entered"), 10*time.Second)

		if _, err := svc.StartCLIWebLogin(ctx, envIDs[maxActiveCLIWebLogins], false); !errors.Is(err, ErrConflict) {
			t.Fatalf("在途换证会话应计入并发上限，第 9 个会话应返回 ErrConflict，实际: %v", err)
		}

		svc.ShutdownCLIWebLogins()
		<-submitDone
	})
}

func TestS54S53P231NativeCLIReauthorizeInPlaceAndTerminalRefresh(t *testing.T) {
	ctx := context.Background()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)

	fixedNow := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
	nowISO := formatISOUTC(fixedNow)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return fixedNow }))
	t.Cleanup(svc.Shutdown)

	authSvc := auth.NewService(store, 24)
	tok, _, err := authSvc.SetupAdmin(ctx, "FAKE-S54-P231-PASS-TEST-ONLY")
	if err != nil {
		t.Fatalf("初始化口令失败: %v", err)
	}
	router := chi.NewRouter()
	api := humachi.New(router, huma.DefaultConfig("S54 CLI 重授权测试", "2.0.0"))
	RegisterRoutes(api, svc, authSvc)

	doPost := func(path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 1. 注册一个原生 CLI 账号，并挂上一张活跃运行中云端显卡（无法删号）与状态 expired。
	origEnv, err := svc.startCLIEnvironment(ctx, "持卡原生号")
	if err != nil {
		t.Fatal(err)
	}
	origDir, err := checkedCLIProfile(svc.settings.DataDir, origEnv.EnvironmentID)
	if err != nil {
		t.Fatal(err)
	}
	writeCLIReply(t, origDir, "web-login", "orig-code|reauth31@example.test")
	writeCLIReply(t, origDir, "usage", "Current balance: 100.00 compute units\nUsage rate: 2.00/hr\nActive assignments: 1")
	writeCLIReply(t, origDir, "sessions", "[sess-31] ep-31 | Hardware: L4 | Shape: Normal | Variant: GPU")

	if _, err := svc.StartCLIWebLogin(ctx, origEnv.EnvironmentID, false); err != nil {
		t.Fatal(err)
	}
	reg, err := svc.SubmitCLIWebLoginCode(ctx, origEnv.EnvironmentID, "orig-code")
	if err != nil || reg.Status != "registered" || reg.AccountID == "" {
		t.Fatalf("初始注册原生 CLI 账号失败: out=%+v err=%v", reg, err)
	}
	accID := reg.AccountID

	// 确认名下持卡被删号保护拦截，同时模拟令牌过期（status='expired'）。
	if err := svc.DeleteAccount(ctx, accID, "admin"); !errors.Is(err, ErrConflict) {
		t.Fatalf("持卡账号应被删号保护拦截，实际: %v", err)
	}
	if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET status='expired', last_error='refresh token revoked', updated_at=? WHERE id=?`, nowISO, accID); err != nil {
		t.Fatal(err)
	}

	// 2. 路径甲：持卡不可删号时通过 POST /api/accounts/cli/environments 携带 reauthorize_account_id 发起定向重授权。
	startRec := doPost("/api/accounts/cli/environments", map[string]any{
		"alias":                  "持卡原生号",
		"reauthorize_account_id": accID,
	})
	if startRec.Code != http.StatusOK {
		t.Fatalf("创建定向重授权环境失败 (%d): %s", startRec.Code, startRec.Body.String())
	}
	var reauthEnv CLIEnvironmentStart
	if err := json.Unmarshal(startRec.Body.Bytes(), &reauthEnv); err != nil || reauthEnv.EnvironmentID == "" {
		t.Fatalf("解析定向重授权环境失败: %v body=%s", err, startRec.Body.String())
	}
	newDir, err := checkedCLIProfile(svc.settings.DataDir, reauthEnv.EnvironmentID)
	if err != nil {
		t.Fatal(err)
	}
	writeCLIReply(t, newDir, "web-login", "reauth-code|reauth31@example.test")
	writeCLIReply(t, newDir, "usage", "Current balance: 98.00 compute units\nUsage rate: 2.00/hr\nActive assignments: 1")
	writeCLIReply(t, newDir, "sessions", "[sess-31] ep-31 | Hardware: L4 | Shape: Normal | Variant: GPU")

	// 模拟旧目录正被在途任务持有 .nexus-operation.lock（B04-P1-02）：
	// 定向重授权必须在有界等待后返回 ErrConflict 拒绝强切，完整保留旧目录与原 cli_profile_dir。
	prevWait := cliOperationLeaseWait
	cliOperationLeaseWait = 150 * time.Millisecond
	t.Cleanup(func() { cliOperationLeaseWait = prevWait })

	oldOpLock, ok, err := colab.TryCLIEnvironmentLease(filepath.Join(origDir, ".nexus-operation.lock"))
	if err != nil || !ok {
		t.Fatalf("模拟占用旧目录操作锁失败: ok=%v err=%v", ok, err)
	}
	if _, err := svc.StartCLIWebLogin(ctx, reauthEnv.EnvironmentID, false); err != nil {
		_ = oldOpLock.Close()
		t.Fatalf("启动定向重授权网页登录失败: %v", err)
	}
	if _, err := svc.SubmitCLIWebLoginCode(ctx, reauthEnv.EnvironmentID, "reauth-code"); !errors.Is(err, ErrConflict) {
		_ = oldOpLock.Close()
		t.Fatalf("旧目录操作锁忙时定向重授权应返回 ErrConflict 拒绝强切，实际: %v", err)
	}
	// 释放旧目录操作锁后，重授权正常完成切换并原子回收旧目录。
	_ = oldOpLock.Close()
	if _, err := svc.StartCLIWebLogin(ctx, reauthEnv.EnvironmentID, false); err != nil {
		t.Fatalf("释锁后重启定向重授权网页登录失败: %v", err)
	}
	done, err := svc.SubmitCLIWebLoginCode(ctx, reauthEnv.EnvironmentID, "reauth-code")
	if err != nil {
		t.Fatalf("释锁后提交定向重授权码失败: %v", err)
	}
	if done.Status != "registered" || done.AccountID != accID {
		t.Fatalf("定向重授权应原地更新并返回 status=registered 与原账号 ID，实际: %+v", done)
	}

	// 新凭据目录必须保留且 accounts.cli_profile_dir 已原子切换到新环境。
	var curProfile, curStatus string
	if err := store.Reader().QueryRowContext(ctx, `SELECT cli_profile_dir, status FROM accounts WHERE id=?`, accID).Scan(&curProfile, &curStatus); err != nil {
		t.Fatal(err)
	}
	if curProfile != reauthEnv.EnvironmentID || curStatus != "active" {
		t.Fatalf("定向重授权未原地切换 cli_profile_dir 或未恢复 active: profile=%s want=%s status=%s", curProfile, reauthEnv.EnvironmentID, curStatus)
	}
	if _, err := os.Stat(newDir); err != nil {
		t.Fatalf("新凭据目录不应被物理删除: %v", err)
	}
	if err := svc.cleanupCLIEnvironments(ctx); err != nil {
		t.Fatalf("回收旧环境失败: %v", err)
	}
	if _, err := os.Stat(origDir); !os.IsNotExist(err) {
		t.Fatalf("旧凭据目录在锁释放后应被安全回收，实际 stat err=%v", err)
	}
	// 验证原账号审计表记录了 account.reauthorize。
	var reauthAudit int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE resource=? AND action='account.reauthorize'`, accID).Scan(&reauthAudit); err != nil || reauthAudit != 1 {
		t.Fatalf("原生 CLI 定向重授权应写入 account.reauthorize 审计，实际 count=%d err=%v", reauthAudit, err)
	}

	// 3. 路径乙：定向重授权登录了错误谷歌邮箱时必须返回 409、保留原环境并清理污染临时目录。
	badRec := doPost("/api/accounts/cli/environments", map[string]any{
		"alias":                  "持卡原生号",
		"reauthorize_account_id": accID,
	})
	if badRec.Code != http.StatusOK {
		t.Fatalf("创建错邮箱对照环境失败 (%d): %s", badRec.Code, badRec.Body.String())
	}
	var badEnv CLIEnvironmentStart
	_ = json.Unmarshal(badRec.Body.Bytes(), &badEnv)
	badDir, err := checkedCLIProfile(svc.settings.DataDir, badEnv.EnvironmentID)
	if err != nil {
		t.Fatal(err)
	}
	writeCLIReply(t, badDir, "web-login", "wrong-mail-code|other31@example.test")
	if _, err := svc.StartCLIWebLogin(ctx, badEnv.EnvironmentID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SubmitCLIWebLoginCode(ctx, badEnv.EnvironmentID, "wrong-mail-code"); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "请重新创建") {
		t.Fatalf("定向重授权邮箱不匹配应返回 409 且提示请重新创建，实际: %v", err)
	}
	if _, err := os.Stat(badDir); !os.IsNotExist(err) {
		t.Fatalf("邮箱不匹配的临时凭据目录应被立即清理，实际 err=%v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT cli_profile_dir FROM accounts WHERE id=?`, accID).Scan(&curProfile); err != nil || curProfile != reauthEnv.EnvironmentID {
		t.Fatalf("邮箱不匹配失败后不得改动原 cli_profile_dir: got=%s want=%s", curProfile, reauthEnv.EnvironmentID)
	}

	// 4. 路径丙：终端对已注册原生 CLI 环境执行 BeginCLIProfileLogin，应允许原地刷新且保持 registered 状态与锁互斥。
	termDir, termFinish, err := BeginCLIProfileLogin(ctx, store, svc.settings.DataDir, reauthEnv.EnvironmentID)
	if err != nil {
		t.Fatalf("已注册原生 CLI 环境应允许终端原地刷新登录态，实际: %v", err)
	}
	if termDir != newDir {
		_ = termFinish()
		t.Fatalf("终端刷新返回目录不符: got=%s want=%s", termDir, newDir)
	}
	// 并发第二个终端必须被租约锁拦截。
	if _, _, dupErr := BeginCLIProfileLogin(ctx, store, svc.settings.DataDir, reauthEnv.EnvironmentID); !errors.Is(dupErr, ErrConflict) {
		_ = termFinish()
		t.Fatalf("已注册环境终端刷新期间并发二次进入应返回 ErrConflict，实际: %v", dupErr)
	}
	// 期间数据库状态必须保持 registered（不破坏账号纳管），且 .nexus-operation.lock 可由 InteractiveWhoAmI 获取而不自死锁。
	stDuring, err := svc.cliEnvironmentStatus(ctx, reauthEnv.EnvironmentID)
	if err != nil || stDuring.Status != "registered" {
		_ = termFinish()
		t.Fatalf("终端刷新期间环境状态必须保持 registered，实际: %+v err=%v", stDuring, err)
	}
	opDuring, opOK, opErr := colab.TryCLIEnvironmentLease(filepath.Join(termDir, ".nexus-operation.lock"))
	if opErr != nil || !opOK {
		_ = termFinish()
		t.Fatalf("BeginCLIProfileLogin 不应提前死锁 .nexus-operation.lock，实际 ok=%v err=%v", opOK, opErr)
	}
	_ = opDuring.Close()
	if err := termFinish(); err != nil {
		t.Fatalf("结束终端刷新失败: %v", err)
	}

	// 5. 对比：网页 OAuth 绑定的 CLI 环境（CLIWebOAuth）仍不允许终端原生登录。
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO google_account_bindings(account_id,mode,email_key) VALUES(?,'live','reauth31@example.test')`, accID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := BeginCLIProfileLogin(ctx, store, svc.settings.DataDir, reauthEnv.EnvironmentID); !errors.Is(err, ErrConflict) {
		t.Fatalf("网页 OAuth 绑定的 CLI 环境不应允许终端原生登录，实际: %v", err)
	}
}

func TestS54REV201DeleteAccountExpiresPendingAndAuthenticatingReauthEnvs(t *testing.T) {
	ctx := context.Background()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)

	registerNativeCLI := func(t *testing.T, svc *Service, alias, email string) string {
		t.Helper()
		env, err := svc.startCLIEnvironment(ctx, alias)
		if err != nil {
			t.Fatalf("创建初始 CLI 环境失败: %v", err)
		}
		dir, err := checkedCLIProfile(svc.settings.DataDir, env.EnvironmentID)
		if err != nil {
			t.Fatalf("解析初始 CLI 目录失败: %v", err)
		}
		writeCLIReply(t, dir, "web-login", "init-code|"+email)
		writeCLIReply(t, dir, "usage", "Current balance: 10.00 compute units\nUsage rate: 0.00/hr\nActive assignments: 0")
		writeCLIReply(t, dir, "sessions", "No active assignments.")
		if _, err := svc.StartCLIWebLogin(ctx, env.EnvironmentID, false); err != nil {
			t.Fatalf("启动初始网页登录失败: %v", err)
		}
		reg, err := svc.SubmitCLIWebLoginCode(ctx, env.EnvironmentID, "init-code")
		if err != nil || reg.Status != "registered" || reg.AccountID == "" {
			t.Fatalf("注册初始原生 CLI 账号失败: out=%+v err=%v", reg, err)
		}
		return reg.AccountID
	}

	t.Run("删号使待完成定向重授权环境过期回收且不降级新建无关邮箱账号", func(t *testing.T) {
		svc, store, _, _ := newTestEnv(t, core.ModeLive)
		t.Cleanup(svc.Shutdown)

		accID := registerNativeCLI(t, svc, "待删原生号", "owner-rev201@example.test")
		reauthEnv, err := svc.startCLIEnvironmentForAccount(ctx, "待删原生号", accID)
		if err != nil {
			t.Fatalf("创建定向重授权环境失败: %v", err)
		}
		reauthDir, err := checkedCLIProfile(svc.settings.DataDir, reauthEnv.EnvironmentID)
		if err != nil {
			t.Fatal(err)
		}
		// 预先写入第三方邮箱身份应答，模拟若外键抹空 account_id 后未标过期被继续完成时将凭空建号。
		writeCLIReply(t, reauthDir, "whoami", "stranger-rev201@example.test")

		if err := svc.DeleteAccount(ctx, accID, "admin"); err != nil {
			t.Fatalf("删除无卡账号失败: %v", err)
		}
		if _, statErr := os.Stat(reauthDir); !os.IsNotExist(statErr) {
			t.Fatalf("删号后待完成定向重授权目录应已回收，实际 stat err=%v", statErr)
		}
		var leftoverStatus string
		scanErr := store.Reader().QueryRowContext(ctx, `SELECT result_status FROM cli_account_environments WHERE id=?`, reauthEnv.EnvironmentID).Scan(&leftoverStatus)
		if !errors.Is(scanErr, sql.ErrNoRows) {
			t.Fatalf("删号回收后定向重授权环境记录应已删除（或绝不可保持 pending），实际 status=%q err=%v", leftoverStatus, scanErr)
		}

		// 尝试继续完成该旧环境不得降级新建账号。
		if comp, compErr := svc.completeCLIEnvironment(ctx, reauthEnv.EnvironmentID); compErr == nil {
			t.Fatalf("已随删号失效的定向重授权环境不得完成并新建账号，实际: %+v", comp)
		}
		var accCount int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM accounts`).Scan(&accCount); err != nil || accCount != 0 {
			t.Fatalf("删号后数据库中不应凭空新建账号，实际 count=%d err=%v", accCount, err)
		}

		// 同名新建环境必须分配全新编号，不得经 ON CONFLICT(alias) 复用旧目录。
		freshEnv, err := svc.startCLIEnvironment(ctx, "待删原生号")
		if err != nil {
			t.Fatalf("同名新建环境失败: %v", err)
		}
		if freshEnv.EnvironmentID == reauthEnv.EnvironmentID {
			t.Fatalf("新建环境不得复用已删账号遗留的定向重授权环境编号: %s", freshEnv.EnvironmentID)
		}
	})

	t.Run("删号取消在途网页重授权会话释放锁并清理目录", func(t *testing.T) {
		svc, store, _, _ := newTestEnv(t, core.ModeLive)
		t.Cleanup(svc.Shutdown)

		accID := registerNativeCLI(t, svc, "在途网页重授权号", "owner-web201@example.test")
		reauthEnv, err := svc.startCLIEnvironmentForAccount(ctx, "在途网页重授权号", accID)
		if err != nil {
			t.Fatalf("创建定向重授权环境失败: %v", err)
		}
		reauthDir, err := checkedCLIProfile(svc.settings.DataDir, reauthEnv.EnvironmentID)
		if err != nil {
			t.Fatal(err)
		}
		writeCLIReply(t, reauthDir, "web-login", "evil-code|stranger-web201@example.test")

		if _, err := svc.StartCLIWebLogin(ctx, reauthEnv.EnvironmentID, false); err != nil {
			t.Fatalf("启动定向重授权网页登录失败: %v", err)
		}

		if err := svc.DeleteAccount(ctx, accID, "admin"); err != nil {
			t.Fatalf("删除账号失败: %v", err)
		}

		// 内存网页会话必须已被主动取消移除。
		svc.cliWebMu.Lock()
		_, stillAlive := svc.cliWebSessions[reauthEnv.EnvironmentID]
		svc.cliWebMu.Unlock()
		if stillAlive {
			t.Fatalf("删号后定向重授权内存网页会话仍残留未取消: %s", reauthEnv.EnvironmentID)
		}
		if _, statErr := os.Stat(reauthDir); !os.IsNotExist(statErr) {
			t.Fatalf("删号取消会话后定向重授权目录应已物理清理，实际 stat err=%v", statErr)
		}

		// 事后再提交第三方邮箱授权码必须失败，且不得凭空新建账号。
		if comp, subErr := svc.SubmitCLIWebLoginCode(ctx, reauthEnv.EnvironmentID, "evil-code"); subErr == nil {
			t.Fatalf("删号后向旧重授权环境提交授权码不得成功，实际: %+v", comp)
		}
		var accCount int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM accounts`).Scan(&accCount); err != nil || accCount != 0 {
			t.Fatalf("删号后不应因重授权会话残留而新建账号，实际 count=%d err=%v", accCount, err)
		}
	})

	t.Run("多条定向重授权环境遇外部锁占用时先原子标过期并在锁释放后阻断降级", func(t *testing.T) {
		svc, store, _, _ := newTestEnv(t, core.ModeLive)
		t.Cleanup(svc.Shutdown)

		accID := registerNativeCLI(t, svc, "多环境重授权号", "owner-multi201@example.test")
		envIdle, err := svc.startCLIEnvironmentForAccount(ctx, "重授权别名甲", accID)
		if err != nil {
			t.Fatal(err)
		}
		envLocked, err := svc.startCLIEnvironmentForAccount(ctx, "重授权别名乙", accID)
		if err != nil {
			t.Fatal(err)
		}
		idleDir, err := checkedCLIProfile(svc.settings.DataDir, envIdle.EnvironmentID)
		if err != nil {
			t.Fatal(err)
		}
		lockedDir, err := checkedCLIProfile(svc.settings.DataDir, envLocked.EnvironmentID)
		if err != nil {
			t.Fatal(err)
		}
		writeCLIReply(t, lockedDir, "whoami", "stranger-locked201@example.test")

		// 模拟外部终端进程正持有 envLocked 的租约锁。
		extLease, ok, err := colab.TryCLIEnvironmentLease(lockedDir + ".login.lock")
		if err != nil || !ok {
			t.Fatalf("占用外部租约锁失败: ok=%v err=%v", ok, err)
		}

		if err := svc.DeleteAccount(ctx, accID, "admin"); err != nil {
			_ = extLease.Close()
			t.Fatalf("删号失败: %v", err)
		}
		if _, statErr := os.Stat(idleDir); !os.IsNotExist(statErr) {
			_ = extLease.Close()
			t.Fatalf("空闲的定向重授权目录应立清，实际 stat err=%v", statErr)
		}

		// 持锁环境虽暂缓删目录，但数据库状态必须已在事务内原子标为 expired（而非保留 pending）。
		var lockedStatus string
		var lockedAccID sql.NullString
		if err := store.Reader().QueryRowContext(ctx, `SELECT result_status, account_id FROM cli_account_environments WHERE id=?`, envLocked.EnvironmentID).Scan(&lockedStatus, &lockedAccID); err != nil {
			_ = extLease.Close()
			t.Fatalf("读取持锁环境行失败: %v", err)
		}
		if lockedStatus != "expired" {
			_ = extLease.Close()
			t.Fatalf("持锁定向重授权环境在删号事务内必须已标为 expired，实际 status=%q account_id=%v", lockedStatus, lockedAccID)
		}

		// 释放外部锁后调用核验必须拒绝并回收目录，绝不能降级新建账号。
		_ = extLease.Close()
		if comp, compErr := svc.completeCLIEnvironment(ctx, envLocked.EnvironmentID); !errors.Is(compErr, ErrConflict) {
			t.Fatalf("锁释放后核验已过期定向重授权环境应返回 ErrConflict，实际 out=%+v err=%v", comp, compErr)
		}
		if _, statErr := os.Stat(lockedDir); !os.IsNotExist(statErr) {
			t.Fatalf("锁释放后过期目录应已回收，实际 stat err=%v", statErr)
		}
		var accCount int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM accounts`).Scan(&accCount); err != nil || accCount != 0 {
			t.Fatalf("锁释放后核验不得降级新建账号，实际 count=%d err=%v", accCount, err)
		}
	})
}
