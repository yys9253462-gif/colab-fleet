package accounts

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestCL64_B04_P1_02_ReauthLockBusyRejectsAndRefreshHasNoDisappearWindow 验证 B04-P1-02：
// 1）网页定向重授权在旧目录 .nexus-operation.lock 被占用时，有界等待超时必须返回 ErrConflict，
//
//	严禁锁忙静默强切 accounts.cli_profile_dir；
//
// 2）终端原地刷新期间运行态三件套与历史目录全程原地保留（0 消失空窗），
//
//	且并发经旁路锁写入的新映射绝不被旧备份反写覆盖。
func TestCL64_B04_P1_02_ReauthLockBusyRejectsAndRefreshHasNoDisappearWindow(t *testing.T) {
	ctx := context.Background()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)

	prevWait := cliOperationLeaseWait
	cliOperationLeaseWait = 120 * time.Millisecond
	t.Cleanup(func() { cliOperationLeaseWait = prevWait })

	t.Run("网页定向重授权遇旧目录操作锁忙拒绝强切目录", func(t *testing.T) {
		svc, store, _, _ := newTestEnv(t, core.ModeLive)
		t.Cleanup(svc.Shutdown)

		env1, err := svc.startCLIEnvironment(ctx, "锁忙保护号")
		if err != nil {
			t.Fatal(err)
		}
		origDir, err := checkedCLIProfile(svc.settings.DataDir, env1.EnvironmentID)
		if err != nil {
			t.Fatal(err)
		}
		writeCLIReply(t, origDir, "whoami", "Email: lockbusy@example.test\nScopes:\n - https://www.googleapis.com/auth/colaboratory\n - https://www.googleapis.com/auth/userinfo.email\n")
		writeCLIReply(t, origDir, "usage", "Current balance: 100.00 compute units\nUsage rate: 0.00/hr\nActive assignments: 0")
		writeCLIReply(t, origDir, "sessions", "[colab] No active sessions found on server.")
		comp1, err := svc.completeCLIEnvironment(ctx, env1.EnvironmentID)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(origDir, ".nexus-public-runtimes.json"), []byte(`{"gpu-g4-s-busy":"nexus-busy-rt"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		// 模拟后台保活/抢卡正在持有旧目录 .nexus-operation.lock。
		heldLease, ok, lErr := colab.TryCLIEnvironmentLease(filepath.Join(origDir, ".nexus-operation.lock"))
		if lErr != nil || !ok {
			t.Fatalf("测试预占旧目录操作锁失败：ok=%v err=%v", ok, lErr)
		}
		defer func() { _ = heldLease.Close() }()

		env2, err := svc.startCLIEnvironmentForAccount(ctx, "锁忙保护号", comp1.AccountID)
		if err != nil {
			t.Fatal(err)
		}
		newDir, err := checkedCLIProfile(svc.settings.DataDir, env2.EnvironmentID)
		if err != nil {
			t.Fatal(err)
		}
		writeCLIReply(t, newDir, "web-login", "code-busy|lockbusy@example.test")
		if _, err := svc.StartCLIWebLogin(ctx, env2.EnvironmentID, false); err != nil {
			t.Fatal(err)
		}
		_, subErr := svc.SubmitCLIWebLoginCode(ctx, env2.EnvironmentID, "code-busy")
		if !errors.Is(subErr, ErrConflict) {
			t.Fatalf("B04-P1-02 复现：旧目录操作锁忙时应返回 ErrConflict 拒绝强切，实际=%v", subErr)
		}

		var curDir string
		if err := store.Reader().QueryRowContext(ctx, `SELECT cli_profile_dir FROM accounts WHERE id=?`, comp1.AccountID).Scan(&curDir); err != nil {
			t.Fatal(err)
		}
		if curDir != env1.EnvironmentID {
			t.Fatalf("锁忙拒切后 accounts.cli_profile_dir 不应改变：got=%s want=%s", curDir, env1.EnvironmentID)
		}
	})

	t.Run("终端原地刷新全程无物理消失空窗且不以旧备份覆盖并发新写入", func(t *testing.T) {
		svc, store, _, _ := newTestEnv(t, core.ModeLive)
		env, err := svc.startCLIEnvironment(ctx, "无空窗刷新号")
		if err != nil {
			t.Fatal(err)
		}
		dir, err := checkedCLIProfile(svc.settings.DataDir, env.EnvironmentID)
		if err != nil {
			t.Fatal(err)
		}
		writeCLIReply(t, dir, "whoami", "Email: nogap@example.test\nScopes:\n - https://www.googleapis.com/auth/colaboratory\n - https://www.googleapis.com/auth/userinfo.email\n")
		writeCLIReply(t, dir, "usage", "Current balance: 100.00 compute units\nUsage rate: 0.00/hr\nActive assignments: 0")
		writeCLIReply(t, dir, "sessions", "[colab] No active sessions found on server.")
		if _, err := svc.completeCLIEnvironment(ctx, env.EnvironmentID); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".nexus-public-runtimes.json"), []byte(`{"gpu-g4-s-old":"nexus-old"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "sessions.json"), []byte(`{"s1":{"endpoint":"gpu-g4-s-old"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		histDir := filepath.Join(dir, ".config", "colab-cli", "history")
		if err := os.MkdirAll(histDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(histDir, "s1.jsonl"), []byte(`{"event_type":"session_created"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		staging, cleanup, err := PrepareRegisteredCLIRefreshStaging(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		if err := os.MkdirAll(filepath.Join(staging, ".config", "colab-cli"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(staging, ".config", "colab-cli", "token.json"), []byte(`{"token":"FAKE-NEW-TOK-TEST-ONLY"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		// 劫持 copyCLIProfileTreeFn：在 clearCLIProfileTreeExceptLocks 完成、写入 stagingDir 之前断言运行态文件仍物理存在，
		// 并模拟并发保活在旁路锁下写入一条新旁路映射，验证后续流程绝不会用旧备份把它覆写抹除。
		origCopy := copyCLIProfileTreeFn
		t.Cleanup(func() { copyCLIProfileTreeFn = origCopy })
		var checkedDuringWindow bool
		copyCLIProfileTreeFn = func(src, dst string) error {
			if src == staging && dst == dir {
				checkedDuringWindow = true
				for _, rel := range []string{
					".nexus-public-runtimes.json",
					"sessions.json",
					filepath.Join(".config", "colab-cli", "history", "s1.jsonl"),
				} {
					if _, stErr := os.Stat(filepath.Join(dir, rel)); stErr != nil {
						return errors.New("B04-P1-02 复现：清理旧凭据后运行态文件物理消失: " + rel)
					}
				}
				// 并发在旁路锁下更新旁路映射，模拟在途保活/抢卡落盘新映射。
				if lErr := colab.WithPublicRuntimeSidecarLock(dir, func() error {
					return os.WriteFile(filepath.Join(dir, ".nexus-public-runtimes.json"), []byte(`{"gpu-g4-s-old":"nexus-old","gpu-g4-s-new":"nexus-concurrent-new"}`), 0o600)
				}); lErr != nil {
					return lErr
				}
			}
			return origCopy(src, dst)
		}

		if _, err := FinalizeRegisteredCLIRefresh(ctx, store, dir, staging, env.EnvironmentID, "nogap@example.test"); err != nil {
			t.Fatalf("原地刷新失败：%v", err)
		}
		if !checkedDuringWindow {
			t.Fatal("未触发清理与写入窗口检查钩子")
		}
		rawSidecar, err := os.ReadFile(filepath.Join(dir, ".nexus-public-runtimes.json"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(rawSidecar), "nexus-concurrent-new") {
			t.Fatalf("B04-P1-02 复现：并发新写入的旁路映射被旧备份反写抹除，实际=%s", string(rawSidecar))
		}
	})
}

type cl64MockColabAPI struct {
	info        *colab.CCUInfo
	assignments []colab.ListedAssignment
}

func (m *cl64MockColabAPI) GetCCUInfo(context.Context, string) (*colab.CCUInfo, error) {
	return m.info, nil
}
func (m *cl64MockColabAPI) ListAssignments(context.Context, string) ([]colab.ListedAssignment, error) {
	return m.assignments, nil
}
func (m *cl64MockColabAPI) UsesPublicAPI() bool { return false }

// TestCL64_B04_P2_01_SyncExcludesNonPublicCPUSessionsFromObservationAndReconciler 验证 B04-P2-01：
// 旧网页/原生命令行中仅有免费无卡纯 CPU 会话（Accelerator="NONE", Rate=0）时，
// InventoryObservation.Count 必须为 0，且 reconcileDueAccounts 绝不持续拉起该零燃速空闲号循环对账。
func TestCL64_B04_P2_01_SyncExcludesNonPublicCPUSessionsFromObservationAndReconciler(t *testing.T) {
	ctx := context.Background()
	curNow := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive,
		WithClock(func() time.Time { return curNow }),
		WithColabClientFactory(func(string) (ColabAPI, error) {
			return &cl64MockColabAPI{
				info: &colab.CCUInfo{CurrentBalance: 100, ConsumptionRateHourly: 0, AssignmentsCount: 1},
				assignments: []colab.ListedAssignment{
					{Endpoint: "cpu-only-ep-01", Accelerator: "NONE"},
				},
			}, nil
		}),
	)

	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "纯CPU空闲号", Email: "cpu-idle@example.invalid", Role: "compute",
		CredentialsJSON: map[string]any{"access_token": "FAKE-CL64-CPU-TEST-ONLY", "expires_at": curNow.Add(time.Hour).Format(time.RFC3339)},
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}

	res, err := svc.SyncAccount(ctx, acc.ID, "admin")
	if err != nil {
		t.Fatalf("同步失败：%v", err)
	}
	if res.CCUInfo.AssignmentsCount != 0 {
		t.Fatalf("B04-P2-01 复现：无卡纯 CPU 会话计入了 AssignmentsCount=%d", res.CCUInfo.AssignmentsCount)
	}
	var obsRaw string
	if err := store.Reader().QueryRowContext(ctx, `SELECT COALESCE(inventory_observation,'') FROM accounts WHERE id=?`, acc.ID).Scan(&obsRaw); err != nil {
		t.Fatal(err)
	}
	obs := pool.ReadInventoryObservation(obsRaw)
	if obs.Count != 0 {
		t.Fatalf("B04-P2-01 复现：无卡纯 CPU 会话计入了 InventoryObservation.Count=%d", obs.Count)
	}

	// 推进 20 分钟后检查后台对账名单：零燃速且无计费卡的空闲号不应被拉入循环对账。
	curNow = curNow.Add(20 * time.Minute)
	due, _, err := svc.reconcileSchedule(ctx, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(due, acc.ID) {
		t.Fatalf("B04-P2-01 复现：仅含纯 CPU 会话的零燃速空闲号仍被列入高频对账名单：%v", due)
	}
}

// TestCL64_B04_P2_03_SyncMatchesTrimmedEndpointAndAuditsVanishedNode 验证 B04-P2-03：
// 1）pool_nodes.colab_endpoint 含首尾空白时，同步按 TRIM 精准复用现有节点而非制造重复行；
// 2）云端节点消失标停后，在同一事务内补写 pool.node_vanished 审计记录。
func TestCL64_B04_P2_03_SyncMatchesTrimmedEndpointAndAuditsVanishedNode(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 13, 0, 0, 0, time.UTC)
	api := &cl64MockColabAPI{
		info: &colab.CCUInfo{CurrentBalance: 100, ConsumptionRateHourly: 1.96, AssignmentsCount: 1},
		assignments: []colab.ListedAssignment{
			{Endpoint: "gpu-t4-s-trim01", Accelerator: "T4", RuntimeProxyInfo: colab.RuntimeProxyInfo{URL: "https://8080-trim.prod.colab.dev", Token: "FAKE-TRIM-TOK-TEST-ONLY", TokenExpiresInSeconds: 3600}},
		},
	}
	svc, store, _, _ := newTestEnv(t, core.ModeLive,
		WithClock(func() time.Time { return now }),
		WithColabClientFactory(func(string) (ColabAPI, error) { return api, nil }),
	)

	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "空白端点审计号", Email: "trim-vanish@example.invalid", Role: "compute",
		CredentialsJSON: map[string]any{"access_token": "FAKE-CL64-TRIM-TEST-ONLY", "expires_at": now.Add(time.Hour).Format(time.RFC3339)},
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	createdISO := formatISOUTC(now.Add(-10 * time.Minute))
	// 故意插入带首尾空白的在池节点 + 一张即将消失的旧节点。
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, mode, name, source_type, account_id, colab_endpoint, gpu_type, status, cu_per_hour, last_heartbeat_at, created_at, updated_at)
		VALUES
		  ('node-trim-1', 'live', '空白端点卡', 'colab', ?, '  gpu-t4-s-trim01  ', 'T4-16GB', 'running', 1.96, ?, ?, ?),
		  ('node-vanish-1', 'live', '已消失旧卡', 'colab', ?, 'gpu-t4-s-gone01', 'T4-16GB', 'running', 1.96, ?, ?, ?)`,
		acc.ID, createdISO, createdISO, createdISO, acc.ID, createdISO, createdISO, createdISO); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.SyncAccount(ctx, acc.ID, "admin"); err != nil {
		t.Fatalf("同步失败：%v", err)
	}

	var activeCnt int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM pool_nodes WHERE account_id=? AND status!='stopped'`, acc.ID).Scan(&activeCnt); err != nil {
		t.Fatal(err)
	}
	if activeCnt != 1 {
		t.Fatalf("B04-P2-03 复现：含空白的 colab_endpoint 未被 TRIM 匹配复用，活跃节点数=%d（期望 1）", activeCnt)
	}

	var vanishedStatus string
	if err := store.Reader().QueryRowContext(ctx, `SELECT status FROM pool_nodes WHERE id='node-vanish-1'`).Scan(&vanishedStatus); err != nil {
		t.Fatal(err)
	}
	if vanishedStatus != "stopped" {
		t.Fatalf("消失节点应已标停，实际 status=%s", vanishedStatus)
	}

	var auditDetail, auditMeta string
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT detail, metadata_json FROM audit_logs WHERE action='pool.node_vanished' AND resource='node-vanish-1'`).Scan(&auditDetail, &auditMeta); err != nil {
		t.Fatalf("B04-P2-03 复现：缺少单卡 pool.node_vanished 停机审计：%v", err)
	}
	if !strings.Contains(auditMeta, `"verified_stopped":true`) || !strings.Contains(auditMeta, `"gpu-t4-s-gone01"`) {
		t.Fatalf("pool.node_vanished 审计元数据不完整：%s", auditMeta)
	}
}

// TestCL64_B04_P2_04_ImportChecksBindingsEmailAndClearRespectsSingleflight 验证 B04-P2-04：
// 1）迁移导入查重覆盖 google_account_bindings.email_key，目标库残留同邮箱绑定时幂等 skipped 而非回滚报错 failed；
// 2）SetupAccountAsyncQuota(action="clear") 纳入 asyncQuotaFlights 单飞互斥，等待在途旧引导退出后再清空，不被旧结果反写覆盖。
func TestCL64_B04_P2_04_ImportChecksBindingsEmailAndClearRespectsSingleflight(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)

	t.Run("迁移导入命中绑定表同邮箱返回skipped而非报错", func(t *testing.T) {
		svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
		// 先创建一个不同邮箱的占位账号，但给 google_account_bindings 写入目标导入邮箱的残留绑定行。
		holder, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "占位号", Email: "holder@example.invalid", Role: "compute",
		}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.ExecContext(ctx,
			`INSERT INTO google_account_bindings(account_id, mode, email_key) VALUES (?, 'live', 'dup-bind@example.invalid')`,
			holder.ID); err != nil {
			t.Fatal(err)
		}

		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()

		accID, msg, impErr := svc.importTransferAccount(ctx, tx, transferAccount{
			Email: "DUP-BIND@example.invalid",
		}, &preparedTransferAccount{
			email:  "dup-bind@example.invalid",
			alias:  "导入冲突号",
			role:   "compute",
			status: "active",
		})
		if impErr != nil {
			t.Fatalf("B04-P2-04 复现：命中绑定表同邮箱应返回幂等跳过而非报错：%v", impErr)
		}
		if accID != "" || !strings.Contains(msg, "已有同一邮箱") {
			t.Fatalf("期望幂等跳过提示，实际 accID=%q msg=%q", accID, msg)
		}
	})

	t.Run("clear分支等待在途单飞完成后独占清空不被旧引导反写", func(t *testing.T) {
		svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
		accID, _ := seedS58CLIAccount(t, svc, store, "清空单飞测试号", "clear-sf@example.invalid", "compute")

		inFlightEntered := make(chan struct{})
		releaseOldFlight := make(chan struct{})
		var callCount int
		var mu sync.Mutex
		svc.SetAsyncQuotaBootstrapper(&s58MockBootstrapper{
			fn: func(callCtx context.Context, id, preferred string) (*AsyncQuotaBootstrapResult, error) {
				mu.Lock()
				callCount++
				cur := callCount
				mu.Unlock()
				if cur == 1 {
					close(inFlightEntered)
					<-releaseOldFlight
					// 旧引导即将写回旧项目编号 colab-nexus-stale01。
					return &AsyncQuotaBootstrapResult{
						ProjectID: "colab-nexus-stale01",
						Source:    AsyncQuotaSourceAuto,
						Status:    AsyncQuotaStatusReady,
						Message:   "旧引导就绪",
					}, nil
				}
				// clear 排空旧引导并清空后重新引导返回新项目编号 colab-nexus-fresh02。
				return &AsyncQuotaBootstrapResult{
					ProjectID: "colab-nexus-fresh02",
					Source:    AsyncQuotaSourceAuto,
					Status:    AsyncQuotaStatusReady,
					Message:   "清空后重建就绪",
				}, nil
			},
		})

		oldDone := make(chan error, 1)
		go func() {
			_, err := svc.EnsureAccountAsyncQuota(ctx, accID, true)
			oldDone <- err
		}()

		select {
		case <-inFlightEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("等待在途旧单飞进入超时")
		}

		clearDone := make(chan *AsyncQuotaSetupOutputBody, 1)
		clearErrCh := make(chan error, 1)
		go func() {
			// 在旧单飞仍在途时触发 clear：必须等待旧单飞退出后再清空并重建，绝不并发抢跑被旧结果反写。
			out, err := svc.SetupAccountAsyncQuota(ctx, accID, AsyncQuotaSetupInputBody{Action: "clear"}, "admin")
			clearDone <- out
			clearErrCh <- err
		}()

		// 稍等确认 clear 正阻塞在单飞队列而非抢先清空写库。
		time.Sleep(60 * time.Millisecond)
		close(releaseOldFlight)

		if err := <-oldDone; err != nil {
			t.Fatalf("旧单飞意外失败：%v", err)
		}
		out := <-clearDone
		if err := <-clearErrCh; err != nil {
			t.Fatalf("clear 执行失败：%v", err)
		}
		if out == nil || out.AsyncQuotaProject != "colab-nexus-fresh02" {
			t.Fatalf("B04-P2-04 复现：clear 最终结果被旧引导反写或未重建：out=%+v", out)
		}
		var savedRights string
		if err := store.Reader().QueryRowContext(ctx, `SELECT colab_entitlements FROM accounts WHERE id=?`, accID).Scan(&savedRights); err != nil {
			t.Fatal(err)
		}
		c := decodeEntitlements(savedRights)
		if c.AsyncQuotaProject != "colab-nexus-fresh02" {
			t.Fatalf("数据库持久化结果被旧单飞反写覆盖：got=%q want=colab-nexus-fresh02", c.AsyncQuotaProject)
		}
	})
}
