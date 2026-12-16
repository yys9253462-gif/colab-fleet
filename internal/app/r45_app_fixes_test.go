// 本文件提供波次 2B-2（应用层装配、桥接、告警、更新、中间件）的红变绿行为回归测试。
package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/ledger"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestR45P1PanelUpdateBlocksPendingWinnerTasks 验证升级前空闲检查、挂起核验与挂起写入均拦截待登记胜卡任务且不冻结待登记胜卡。
func TestR45P1PanelUpdateBlocksPendingWinnerTasks(t *testing.T) {
	ctx := t.Context()
	pendingReview := `{"Owned":{"AccountID":"acc-1","Claim":{"Kind":"cli","Endpoint":"m-s-win-1"}}}`

	t.Run("手停无心跳待登记胜卡拦截升级并拒收挂起核验", func(t *testing.T) {
		a := newTestApp(t, core.RoleAll, core.ModeSimulation)
		if _, err := a.Store.SQL.ExecContext(ctx,
			`INSERT INTO racer_tasks(id,name,status,max_attempts,zero_cu_t4,created_at,owner_heartbeat_at,owner_id,review_json)
			 VALUES('pw-cancel','手停待登记胜卡','cancelled',0,0,?,NULL,'',?)`,
			core.UTCNowISO(), pendingReview,
		); err != nil {
			t.Fatal(err)
		}
		if err := panelUpdateTasksIdle(ctx, a.Store); err == nil {
			t.Fatal("手停无心跳但仍含待登记胜卡的任务必须拦截面板升级")
		}
		if err := verifyPanelRacesSuspended(ctx, a.Store); err == nil {
			t.Fatal("手停无心跳但仍含待登记胜卡的任务不得通过挂起核验")
		}
	})

	t.Run("活跃与排队待登记胜卡拦截升级且挂起不冻结", func(t *testing.T) {
		a := newTestApp(t, core.RoleAll, core.ModeSimulation)
		futureLease := time.Now().Add(5 * time.Minute).Unix()
		if _, err := a.Store.SQL.ExecContext(ctx,
			`INSERT INTO racer_tasks(id,name,status,max_attempts,zero_cu_t4,created_at,owner_heartbeat_at,owner_id,suspend_requested,review_json)
			 VALUES('pw-running','活跃待登记胜卡','running',0,0,?,?, 'owner-a', 0, ?)`,
			core.UTCNowISO(), core.UTCNowISO(), pendingReview,
		); err != nil {
			t.Fatal(err)
		}
		if err := panelUpdateTasksIdle(ctx, a.Store); err == nil {
			t.Fatal("活跃待登记胜卡任务必须被升级前空闲检查直接拦截")
		}
		// 模拟上次挂起残留为排队态但含待登记胜卡的任务，同样必须拒绝挂起核验放行。
		if _, err := a.Store.SQL.ExecContext(ctx,
			`UPDATE racer_tasks SET status='queued', owner_id='', owner_heartbeat_at=NULL, suspend_requested=? WHERE id='pw-running'`,
			futureLease,
		); err != nil {
			t.Fatal(err)
		}
		if err := verifyPanelRacesSuspended(ctx, a.Store); err == nil {
			t.Fatal("排队态待登记胜卡任务绝不能被挂起核验误放行")
		}
		if err := panelUpdateTasksIdle(ctx, a.Store); err == nil {
			t.Fatal("排队态待登记胜卡任务必须拦截面板升级")
		}
	})
}

// TestR45P1AlertsSplitDedupAndPersistAcrossRestart 验证拆细核对去重键防吞终态告警及单机跨重启去重持久化。
func TestR45P1AlertsSplitDedupAndPersistAcrossRestart(t *testing.T) {
	// 1. 过程核对/隔离提醒不得与同账号一次性终态胜卡扣费告警、首胜中断补查告警冲突。
	progressRaw, _ := json.Marshal(racer.RacerLogEntry{
		Type:      "review_alert",
		TaskID:    "task-r45-1",
		AccountID: "acc-dup-1",
		Message:   "仍在核对已获得的胜卡端点 m-s-ep-win1，暂不释放或重新申请。请核对显卡池与官方会话。",
	})
	terminalRaw, _ := json.Marshal(racer.RacerLogEntry{
		Type:      "review_alert",
		TaskID:    "task-r45-1",
		AccountID: "acc-dup-1",
		Message:   "胜卡端点 m-s-ep-win1，已达 30 分钟核对上限。未确认云端已停止，请到 Colab 管理会话人工核对计费。",
	})
	postWinRaw, _ := json.Marshal(racer.RacerLogEntry{
		Type:      "review_alert",
		TaskID:    "task-r45-1",
		AccountID: "acc-dup-1",
		Message:   "账号「主号」有创建请求在首胜时被中断或回执不完整，云端可能已建出实例并计费。请到 Colab 管理会话核对，或在显卡池扫描游离卡。",
	})
	postWinRelRaw, _ := json.Marshal(racer.RacerLogEntry{
		Type:      "review_alert",
		TaskID:    "task-r45-1",
		AccountID: "acc-dup-1",
		Message:   "账号「主号」首胜后补查到的实例释放结果尚未确认（m-s-ep-extra）。请在 Colab 管理会话核对计费。",
	})

	jProg, ok1 := racerAlert(progressRaw)
	jTerm, ok2 := racerAlert(terminalRaw)
	jPost, ok3 := racerAlert(postWinRaw)
	jRel, ok4 := racerAlert(postWinRelRaw)
	if !ok1 || !ok2 || !ok3 || !ok4 {
		t.Fatalf("四类核对告警均应识别成功: ok=%v,%v,%v,%v", ok1, ok2, ok3, ok4)
	}
	if jProg.dedupKey == jTerm.dedupKey {
		t.Fatalf("过程核对提醒与一次性终态胜卡扣费告警共享去重键，会吞掉终态告警: %q", jTerm.dedupKey)
	}
	if jProg.dedupKey == jPost.dedupKey {
		t.Fatalf("过程核对提醒与首胜中断创建补查告警共享去重键，会吞掉补查告警: %q", jPost.dedupKey)
	}
	if jProg.dedupKey == jRel.dedupKey || jTerm.dedupKey == jPost.dedupKey {
		t.Fatalf("不同终态/补查告警去重键冲突: prog=%q term=%q post=%q rel=%q", jProg.dedupKey, jTerm.dedupKey, jPost.dedupKey, jRel.dedupKey)
	}

	// 2. 单机模式下重启重建 Application 后，3 分钟内重复触发的相同告警应跨重启持久化去重。
	ctx := t.Context()
	tmp := t.TempDir()
	settings := core.Settings{
		Host:                 "127.0.0.1",
		Port:                 0,
		Role:                 core.RoleAll,
		Mode:                 core.ModeSimulation,
		DataDir:              tmp,
		DBPath:               filepath.Join(tmp, "alert_restart.db"),
		VaultDir:             filepath.Join(tmp, "vault"),
		AdminSessionTTLHours: 24,
		MasterKeyEnv:         "FAKE-R45-ALERT-KEY-TEST-ONLY",
	}
	app1, err := New(ctx, settings)
	if err != nil {
		t.Fatalf("首次初始化应用失败: %v", err)
	}
	job, ok := poolAlert([]byte(`{"type":"keep_alive_session_gone","node_id":"node-restart-1","message":"会话已被回收"}`))
	if !ok {
		t.Fatal("解析会话回收告警失败")
	}
	if !app1.claimAlertDedup(ctx, job) {
		t.Fatal("首次告警去重判定应放行")
	}
	if err := app1.Close(); err != nil {
		t.Fatalf("关闭首次应用失败: %v", err)
	}

	// 模拟进程重启：新建独立内存总线与数据库连接指向同一 SQLite 文件。
	app2, err := New(ctx, settings)
	if err != nil {
		t.Fatalf("重启后初始化应用失败: %v", err)
	}
	defer app2.Close()
	if app2.claimAlertDedup(ctx, job) {
		t.Fatal("单机重启后 3 分钟内相同告警未持久去重，导致重复推送")
	}
}

// TestR45P1StartWorkersSubscribesBeforeRecoveryAndCloseDrainsAlerts 验证启动先订阅后恢复且停机排水不丢失抢卡终态告警。
func TestR45P1StartWorkersSubscribesBeforeRecoveryAndCloseDrainsAlerts(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "startup_alert.db")
	vaultDir := filepath.Join(tmp, "vault")

	var mu sync.Mutex
	var received []string
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		raw, _ := json.Marshal(body)
		mu.Lock()
		received = append(received, string(raw))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer hookSrv.Close()

	settings := core.Settings{
		Host:                 "127.0.0.1",
		Port:                 0,
		Role:                 core.RoleAll,
		Mode:                 core.ModeLive,
		DataDir:              tmp,
		DBPath:               dbPath,
		VaultDir:             vaultDir,
		AdminSessionTTLHours: 24,
		MasterKeyEnv:         "FAKE-R45-STARTUP-ALERT-KEY-TEST-ONLY",
	}

	// 先初始化库并写入测试告警通道与一条已超期的异模式待登记胜卡任务（simulation 模式下，当前服务为 live）。
	seedApp, err := New(ctx, settings)
	if err != nil {
		t.Fatalf("初始化种子应用失败: %v", err)
	}
	seedApp.Ledger.SetAllowPrivateWebhooksForTest(true)
	hooks := []ledger.WebhookItem{{
		ID:      "wh-r45-startup",
		Name:    "启停告警测试通道",
		Channel: "generic",
		URL:     hookSrv.URL,
		Enabled: true,
		Events:  []string{"*"},
	}}
	if _, err := seedApp.Ledger.UpdateSettings(ctx, ledger.UpdateSettingsRequest{Webhooks: &hooks}, "admin"); err != nil {
		t.Fatalf("写入测试告警通道失败: %v", err)
	}
	expiredAt := time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339)
	expiredReview := fmt.Sprintf(`{"Owned":{"AccountID":"acc-old","WonAt":%q,"Claim":{"Kind":"cli","Endpoint":"m-s-expired-win"}}}`, expiredAt)
	if _, err := seedApp.Store.SQL.ExecContext(ctx,
		`INSERT INTO racer_tasks(id,name,status,mode,max_attempts,zero_cu_t4,created_at,owner_heartbeat_at,owner_id,review_json)
		 VALUES('task-expired-oldmode','异模式超期胜卡','cancelled','simulation',0,0,?,?,'dead-owner',?)`,
		expiredAt, expiredAt, expiredReview,
	); err != nil {
		t.Fatalf("写入异模式超期胜卡任务失败: %v", err)
	}
	if err := seedApp.Close(); err != nil {
		t.Fatal(err)
	}

	// 重启进入应用：在 StartWorkers 阶段应先同步订阅告警总线再执行 RecoverInterruptedTasks，使唯一一次终态 review_alert 不丢失。
	appInst, err := New(ctx, settings)
	if err != nil {
		t.Fatalf("重启应用失败: %v", err)
	}
	t.Cleanup(func() { _ = appInst.Close() })
	appInst.Ledger.SetAllowPrivateWebhooksForTest(true)
	appInst.StartWorkers(ctx)

	deadline := time.Now().Add(3 * time.Second)
	gotRecoveryAlert := false
	for time.Now().Before(deadline) {
		mu.Lock()
		for _, item := range received {
			if strings.Contains(item, "m-s-expired-win") {
				gotRecoveryAlert = true
				break
			}
		}
		mu.Unlock()
		if gotRecoveryAlert {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !gotRecoveryAlert {
		mu.Lock()
		snap := append([]string(nil), received...)
		mu.Unlock()
		t.Fatalf("启动期异模式超期胜卡结清发出的 review_alert 在订阅前丢失，已收告警: %v", snap)
	}

	// 停机侧：模拟在 MarkShuttingDown 之后、racerDone 完成前抢卡收尾发布的终态告警，Close() 必须完成排水投递。
	appInst.racerStopOnce.Do(func() {
		appInst.racerDone = make(chan struct{})
		go func() {
			defer close(appInst.racerDone)
			time.Sleep(80 * time.Millisecond)
			ev, _ := json.Marshal(racer.RacerLogEntry{
				Type:      "task_failed",
				TaskID:    "task-shutdown-drain-1",
				AccountID: "acc-drain",
				Message:   "停机排水期终态失败告警",
			})
			_ = appInst.Bus.Publish(context.Background(), racer.TopicRacerEvents, ev)
		}()
	})
	if err := appInst.Close(); err != nil {
		t.Fatalf("优雅关闭失败: %v", err)
	}
	mu.Lock()
	gotShutdownAlert := false
	for _, item := range received {
		if strings.Contains(item, "task-shutdown-drain-1") {
			gotShutdownAlert = true
			break
		}
	}
	snap := append([]string(nil), received...)
	mu.Unlock()
	if !gotShutdownAlert {
		t.Fatalf("停机排水期间抢卡产出的终态告警被提前杀掉的转发器丢弃，已收告警: %v", snap)
	}
}

// TestR45P1ClusteredModeDetectsPostgresWithoutRedis 验证外部 PostgreSQL 即使未配置 Redis 也按集群模式运行（不误杀他机任务并启用失联回收）。
func TestR45P1ClusteredModeDetectsPostgresWithoutRedis(t *testing.T) {
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)
	// 模拟外部 PostgreSQL 方言且未配置 RedisURL。
	a.Settings.RedisURL = ""
	a.Store.Dialect = db.DialectPostgres
	defer func() { a.Store.Dialect = db.DialectSQLite }()

	staleTime := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	recentTime := core.UTCNowISO()
	for id, beat := range map[string]string{
		"pg-live-peer": recentTime,
		"pg-dead-peer": staleTime,
	} {
		if _, err := a.Store.SQL.Exec(
			`INSERT INTO racer_tasks(id,name,status,mode,max_attempts,created_at,owner_heartbeat_at,owner_id)
			 VALUES(?,?,'running','simulation',3,?,?,'other-replica')`,
			id, id, recentTime, beat,
		); err != nil {
			t.Fatal(err)
		}
	}
	// 用方言为 Postgres 的 store 构造的 racer 服务，且无 Redis 总线。
	pgRacer := racer.NewService(a.Store, a.Vault, a.Bus, core.ModeSimulation, a.bridge, a.proxyAdapter)
	a.Racer = pgRacer

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a.StartWorkers(ctx)

	// 1. 绝不能把其他存活副本（心跳新鲜）的有限轮数任务当成单机遗留任务强杀为 cancelled；
	// 2. 同时必须启用 RunOwnerRecovery 回收心跳已超期的失联任务。
	deadline := time.Now().Add(3 * time.Second)
	for {
		var liveStatus, deadStatus string
		if err := a.Store.Reader().QueryRow(`SELECT status FROM racer_tasks WHERE id='pg-live-peer'`).Scan(&liveStatus); err != nil {
			t.Fatal(err)
		}
		if err := a.Store.Reader().QueryRow(`SELECT status FROM racer_tasks WHERE id='pg-dead-peer'`).Scan(&deadStatus); err != nil {
			t.Fatal(err)
		}
		if liveStatus != "running" {
			t.Fatalf("外部 PostgreSQL 无 Redis 时误将其他存活副本的抢卡任务强杀为 %q", liveStatus)
		}
		if deadStatus == "cancelled" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("外部 PostgreSQL 无 Redis 时未启动失联任务回收（live=%s dead=%s）", liveStatus, deadStatus)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// TestR45P1CLIKeepAliveAndReleaseRejectAccountSwitchUnderCachedVerify 验证 60 秒缓存期内本机 CLI 切号至空账号时，保活与释放绝不误判已离线/已停机。
func TestR45P1CLIKeepAliveAndReleaseRejectAccountSwitchUnderCachedVerify(t *testing.T) {
	ctx := t.Context()
	appInst, profileDir := cliRuntimeFixture(t)
	bridge := newColabRuntimeBridge(appInst.Store, appInst.Vault, appInst.Accounts, appInst.Tunnels)

	// 1. 先预热 60 秒身份核验缓存，并记录本账号正在计费的云端实例。
	if _, err := bridge.accountCLI(ctx, "acc-cli-rt"); err != nil {
		t.Fatalf("预热 accountCLI 缓存失败: %v", err)
	}
	// 2. 模拟外部切号至空账号（不触发 EvictAccountCLICache）：邮箱已变更，会话清单为空。
	if err := os.WriteFile(filepath.Join(profileDir, "fixture-email"), []byte("switched-empty@example.invalid"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileDir, "fixture-sessions"), []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. 保活心跳不得误判 SessionGone=true。
	kaRes, kaErr := bridge.PingKeepAlive(ctx, pool.KeepAliveRequest{
		NodeID:        "node-cli-switch",
		AccountID:     "acc-cli-rt",
		ColabEndpoint: "m-s-billing-gpu",
		Mode:          string(core.ModeLive),
	})
	if kaErr == nil || kaRes.SessionGone {
		t.Fatalf("外部切号至空账号后保活不得误判 SessionGone=true: res=%+v err=%v", kaRes, kaErr)
	}

	// 重新预热错误场景前的缓存不成立；若切回原邮箱预热后再切号测 ReleaseRuntime。
	if err := os.WriteFile(filepath.Join(profileDir, "fixture-email"), []byte("cli-fixture@example.invalid"), 0o600); err != nil {
		t.Fatal(err)
	}
	bridge.EvictAccountCLICache("acc-cli-rt")
	if _, err := bridge.accountCLI(ctx, "acc-cli-rt"); err != nil {
		t.Fatalf("二次预热缓存失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(profileDir, "fixture-email"), []byte("switched-empty@example.invalid"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileDir, "fixture-sessions"), []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}

	// 4. 常规释放不得误判 verifiedStopped=true。
	verified, relErr := bridge.ReleaseRuntime(ctx, pool.ReleaseRuntimeRequest{
		NodeID:             "node-cli-switch",
		AccountID:          "acc-cli-rt",
		ColabEndpoint:      "m-s-billing-gpu",
		CLISessionName:     "nexus-billing",
		Mode:               string(core.ModeLive),
		EnforceDoubleCheck: true,
	})
	if relErr == nil || verified {
		t.Fatalf("外部切号至空账号后常规释放不得返回 verifiedStopped=true: verified=%v err=%v", verified, relErr)
	}
}

// TestR45P1CLIUnforwardedProxyTripsRouteWithoutIsolatingAccountAndCheckedIdleReachable 验证无限轮数模式下离线死代理安全闭合线索并返回 ProxyRouteError，且 checked_idle 分支可达。
func TestR45P1CLIUnforwardedProxyTripsRouteWithoutIsolatingAccountAndCheckedIdleReachable(t *testing.T) {
	ctx := t.Context()
	_, profileDir := cliRuntimeFixture(t)
	profile, err := colab.NewCLIProfile(os.Getenv("COLAB_NEXUS_CLI_BIN"), profileDir)
	if err != nil {
		t.Fatalf("构造 CLIProfile 失败: %v", err)
	}
	if _, err := profile.WhoAmI(ctx); err != nil {
		t.Fatalf("初始化身份失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(profileDir, "fixture-new-mode"), []byte("proxy-dial-fail"), 0o600); err != nil {
		t.Fatal(err)
	}

	var recorded, resolved atomic.Int32
	deadDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		return nil, errors.New("connection refused by dead proxy")
	}
	req := racer.AllocateRequest{
		AccountID:     "acc-cli-rt",
		Mode:          string(core.ModeLive),
		GPUPriority:   []string{"L4-24GB"},
		ConcurrentCLI: true,
		RegionLabel:   "新加坡-死代理",
		DialContext:   deadDial,
		ReviewBaseline: &racer.ReviewSnapshot{
			Kind: "cli",
		},
		OnReviewClaim: func(c racer.ReviewClaim) error {
			if c.Resolved {
				resolved.Add(1)
			} else {
				recorded.Add(1)
			}
			return nil
		},
	}
	_, allocErr := allocateCLI(ctx, profile, req)
	var proxyErr *racer.ProxyRouteError
	if !errors.As(allocErr, &proxyErr) {
		t.Fatalf("未转发上游的离线死代理必须返回 *racer.ProxyRouteError 触发代理熔断，实际: %T %v", allocErr, allocErr)
	}
	if errors.Is(allocErr, colab.ErrRuntimeCleanupUnconfirmed) {
		t.Fatalf("未转发上游的离线死代理不得返回 ErrRuntimeCleanupUnconfirmed 误隔离健康账号: %v", allocErr)
	}
	if recorded.Load() != 1 || resolved.Load() != 1 {
		t.Fatalf("未转发上游的线索必须先登记并安全闭合: recorded=%d resolved=%d", recorded.Load(), resolved.Load())
	}

	// 验证无限轮数模式下 ErrCLIProxyIdle 经 resolveErr 包装后，观测器仍能正确命中 checked_idle 分支。
	var observed racer.AllocationAttempt
	attempt := cardAttempt{
		emit:  func(a racer.AllocationAttempt) { observed = a },
		cards: []string{"L4"},
		index: 0,
	}
	mark := &allocationClaim{recorded: true, claim: racer.ReviewClaim{Kind: "cli", Name: "idle-peer"}}
	resolveErr := mark.resolve(req, colab.AllocationReceipt{Started: true}, colab.ErrCLIProxyIdle)
	if resolveErr == nil {
		t.Fatal("已转发上游的代理中断在无限轮数下应保留复核错误")
	}
	attempt.failed(resolveErr, false)
	if observed.Outcome != "checked_idle" {
		t.Fatalf("无限轮数模式下 ErrCLIProxyIdle 应命中 checked_idle 分支，实际 outcome=%q detail=%q", observed.Outcome, observed.Detail)
	}
}

// TestR45P1XRealIPRightToLeftSkipsTrustedProxies 验证 X-Real-IP 多行伪造首行、空首行与多级可信代理均从右向左安全解析。
func TestR45P1XRealIPRightToLeftSkipsTrustedProxies(t *testing.T) {
	settings := core.Settings{
		TrustProxyHeaders: true,
		TrustedProxies:    []string{"127.0.0.1", "10.0.0.0/8"},
	}

	cases := []struct {
		name   string
		values []string
		want   string
	}{
		{
			name:   "伪造首行不得绕过可信代理追加行",
			values: []string{"198.51.100.77", "203.0.113.19"},
			want:   "203.0.113.19",
		},
		{
			name:   "空首行不得反锁代理桶",
			values: []string{"", "203.0.113.25"},
			want:   "203.0.113.25",
		},
		{
			name:   "跳过右端可信代理地址取真实客户端地址",
			values: []string{"198.51.100.88", "203.0.113.42", "10.1.2.3"},
			want:   "203.0.113.42",
		},
		{
			name:   "右端非法值安全回退直连对端",
			values: []string{"203.0.113.42", "bad-ip"},
			want:   "127.0.0.1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
			req.RemoteAddr = "127.0.0.1:45678"
			for _, v := range tc.values {
				req.Header.Add("X-Real-IP", v)
			}
			if got := extractClientSource(req, settings); got != tc.want {
				t.Fatalf("extractClientSource=%q，期望 %q（X-Real-IP=%v）", got, tc.want, tc.values)
			}
		})
	}
}

type r45RoundTripFunc func(*http.Request) (*http.Response, error)

func (f r45RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestR45P2PanelUpdateCheckAndInstallShutdownGuard 验证停机期 baseCtx 取消时 check 不吞错，且 requestPanelInstall 返回 503。
func TestR45P2PanelUpdateCheckAndInstallShutdownGuard(t *testing.T) {
	baseCtx, baseCancel := context.WithCancel(context.Background())
	entered := make(chan struct{})
	checker := &panelUpdateChecker{
		baseCtx: baseCtx,
		current: "v2.2.45",
		client: &http.Client{
			Transport: r45RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				close(entered)
				<-req.Context().Done()
				return nil, req.Context().Err()
			}),
		},
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- checker.check(context.Background(), 0)
	}()
	<-entered
	baseCancel()
	if err := <-errCh; err == nil {
		t.Fatal("停机取消 baseCtx 时 panelUpdateChecker.check 吞掉取消错误返回了 nil")
	}

	a := newTestApp(t, core.RoleAll, core.ModeSimulation)
	a.shuttingDown.Store(true)
	_, err := a.requestPanelInstall(t.Context(), "v2.2.46")
	if err == nil || !strings.Contains(err.Error(), "退出") {
		t.Fatalf("服务停机期调用 requestPanelInstall 应直接拒绝返回 503，实际 err=%v", err)
	}
}

// TestR45P2CLIMultiTierAcceleratorRejectedFallsBackAndPreservesError 验证原生 CLI 多档抢卡遇卡型拒绝顺延下档，全档被拒保留真实错。
func TestR45P2CLIMultiTierAcceleratorRejectedFallsBackAndPreservesError(t *testing.T) {
	ctx := t.Context()
	_, profileDir := cliRuntimeFixture(t)
	profile, err := colab.NewCLIProfile(os.Getenv("COLAB_NEXUS_CLI_BIN"), profileDir)
	if err != nil {
		t.Fatal(err)
	}

	// 1. 首档 H100 被拒，次档 L4 应顺延成功。
	if err := os.WriteFile(filepath.Join(profileDir, "fixture-new-mode"), []byte("reject-h100"), 0o600); err != nil {
		t.Fatal(err)
	}
	var attempts []racer.AllocationAttempt
	res, err := allocateCLI(ctx, profile, racer.AllocateRequest{
		AccountID:   "acc-cli-rt",
		Mode:        string(core.ModeLive),
		GPUPriority: []string{"H100-80GB", "L4-24GB"},
		IsDirect:    true,
		OnAttempt: func(a racer.AllocationAttempt) {
			attempts = append(attempts, a)
		},
	})
	if err != nil || res == nil || !strings.Contains(res.GPUType, "L4") {
		t.Fatalf("首档 H100 卡型被拒后应顺延成功拿到 L4: res=%+v err=%v", res, err)
	}

	// 2. 全档均被拒时，应保留 ErrAcceleratorRejected 而非误报 ErrNoCapacity。
	if err := os.WriteFile(filepath.Join(profileDir, "fixture-new-mode"), []byte("reject-all"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = allocateCLI(ctx, profile, racer.AllocateRequest{
		AccountID:   "acc-cli-rt",
		Mode:        string(core.ModeLive),
		GPUPriority: []string{"H100-80GB", "A100-40GB"},
		IsDirect:    true,
	})
	if !errors.Is(err, colab.ErrAcceleratorRejected) {
		t.Fatalf("全档卡型被拒应保留 ErrAcceleratorRejected，实际: %v", err)
	}
}

type writeHeaderCountingRecorder struct {
	*httptest.ResponseRecorder
	writeHeaderCalls int
}

func (r *writeHeaderCountingRecorder) WriteHeader(code int) {
	r.writeHeaderCalls++
	r.ResponseRecorder.WriteHeader(code)
}

// TestR45P2APIGzipMultilineHeadersZeroWeightAndPreFlush 验证多行协商头、q=0. 零权重及前置 Flush 后不再重复写头。
func TestR45P2APIGzipMultilineHeadersZeroWeightAndPreFlush(t *testing.T) {
	// 1. q=0. 与 q=0.0000 均必须拒绝 gzip 压缩。
	for _, hdr := range []string{"gzip;q=0.", "gzip;q=0.0000", "gzip;q=-0.1", "gzip;q=bad"} {
		if requestAcceptsGzip(hdr) {
			t.Fatalf("协商头 %q 应拒绝 gzip 压缩", hdr)
		}
	}
	if !requestAcceptsGzip("br, gzip;q=0.5") {
		t.Fatal("合法正权重 gzip;q=0.5 应允许压缩")
	}

	// 2. 多行 Accept / Upgrade / Accept-Encoding 均应被完整识别。
	reqSSE := httptest.NewRequest(http.MethodGet, "/api/custom-stream", nil)
	reqSSE.Header.Add("Accept", "*/*")
	reqSSE.Header.Add("Accept", "text/event-stream")
	if isAPIGzipEligibleRequest(reqSSE) {
		t.Fatal("多行 Accept 包含 text/event-stream 时必须绕开 gzip 中间件")
	}

	reqWS := httptest.NewRequest(http.MethodGet, "/api/custom-upgrade", nil)
	reqWS.Header.Add("Upgrade", "")
	reqWS.Header.Add("Upgrade", "websocket")
	if isAPIGzipEligibleRequest(reqWS) {
		t.Fatal("多行 Upgrade 包含非空协议升级头时必须绕开 gzip 中间件")
	}

	reqEnc := httptest.NewRequest(http.MethodGet, "/api/recipes", nil)
	reqEnc.Header.Add("Accept-Encoding", "br")
	reqEnc.Header.Add("Accept-Encoding", "gzip")
	if !shouldTryAPIGzip(reqEnc) {
		t.Fatal("多行 Accept-Encoding 第二行含 gzip 时应启用压缩")
	}

	// 3. 前置 Flush() 提交响应头后，再调用 WriteHeader(204) 不得重复调用底层 WriteHeader。
	appInst := &Application{}
	rec := &writeHeaderCountingRecorder{ResponseRecorder: httptest.NewRecorder()}
	h := appInst.apiGzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.(http.Flusher).Flush()
		w.WriteHeader(http.StatusNoContent)
	}))
	req := httptest.NewRequest(http.MethodGet, "/api/flush-test", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	h.ServeHTTP(rec, req)
	if rec.writeHeaderCalls != 1 {
		t.Fatalf("前置 Flush 后再次 WriteHeader 不得重复写入底层响应头，实际写入 %d 次", rec.writeHeaderCalls)
	}
}
