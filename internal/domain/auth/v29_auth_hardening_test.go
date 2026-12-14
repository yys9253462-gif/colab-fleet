// 本文件覆盖 v2.2.29 认证鉴权、共享防爆破、匿名注销防写与流票据全量行为回归测试。
package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestV29_A01_SharedTableFullConcurrentBruteForceNeverBypassesLimit(t *testing.T) {
	ctx := context.Background()
	const adminPass = "FAKE-V29-A01-PASS-2026-TEST-ONLY"
	svc := openTestAuthService(t)
	if _, _, err := svc.SetupAdmin(ctx, adminPass); err != nil {
		t.Fatalf("初始化管理员失败: %v", err)
	}
	svc.store.Dialect = db.DialectPostgres

	// 预先填满 2048 条未过期低危未锁定记录，制造满表竞争场景。
	nowMS := time.Now().UnixMilli()
	fill := make([]struct {
		key       string
		attempts  int
		expiresMS int64
	}, loginMaxTrackedKeys)
	for i := range fill {
		fill[i] = struct {
			key       string
			attempts  int
			expiresMS int64
		}{
			key:       fmt.Sprintf("198.18.%d.%d", i/250, i%250+1),
			attempts:  1,
			expiresMS: nowMS + 120_000 + int64(i)*10,
		}
	}
	seedSharedLoginLimitRows(t, svc, fill)

	// 1. 同一攻击源在表满条件下 32 并发暴打：进入口令校验总次数绝不得超过 loginMaxFailures-1（第 10 次触发锁定）。
	const attacker = "203.0.113.101"
	var invalidCreds atomic.Int64
	var rateLimited atomic.Int64
	var otherErrs atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, _, retrySec, err := svc.Login(ctx, "WRONG-V29-A01-FAKE", attacker)
			switch {
			case errors.Is(err, ErrInvalidCredentials):
				invalidCreds.Add(1)
			case errors.Is(err, ErrRateLimited) && retrySec > 0:
				rateLimited.Add(1)
			default:
				otherErrs.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if otherErrs.Load() != 0 {
		t.Fatalf("满表并发测试出现预期外错误数: %d", otherErrs.Load())
	}
	// 严格验证：第 1~9 次返回 ErrInvalidCredentials，第 10 次及后续返回 ErrRateLimited，彻底杜绝零计数穿透。
	if got := invalidCreds.Load(); got > int64(loginMaxFailures-1) {
		t.Fatalf("满表并发竞争触发防爆破穿透：返回口令错误 %d 次（上限 %d）", got, loginMaxFailures-1)
	}
	if rateLimited.Load() == 0 {
		t.Fatal("满表并发超过 10 次后未触发 ErrRateLimited")
	}
	if total := countTableRows(t, svc, "SELECT COUNT(*) FROM control_login_limits"); total > loginMaxTrackedKeys {
		t.Fatalf("共享限流表超出容量上限: got=%d max=%d", total, loginMaxTrackedKeys)
	}

	// 2. 多个全新来源在表满条件下并发预占：任何返回 ErrInvalidCredentials 的来源必然已在表内完成记账。
	var wg2 sync.WaitGroup
	start2 := make(chan struct{})
	verifiedKeys := make(chan string, 16)
	for i := 0; i < 16; i++ {
		src := fmt.Sprintf("203.0.113.%d", 150+i)
		wg2.Add(1)
		go func(source string) {
			defer wg2.Done()
			<-start2
			_, _, _, err := svc.Login(ctx, "WRONG-V29-A01-NEW", source)
			if errors.Is(err, ErrInvalidCredentials) {
				verifiedKeys <- source
			}
		}(src)
	}
	close(start2)
	wg2.Wait()
	close(verifiedKeys)

	for src := range verifiedKeys {
		var attempts int
		err := svc.store.SQL.QueryRowContext(ctx,
			"SELECT attempts FROM control_login_limits WHERE source_hash = ?",
			core.HashToken(normalizeLimitKey(src)),
		).Scan(&attempts)
		if err != nil || attempts < 1 {
			t.Fatalf("新来源 %s 放行进入口令校验却未在共享表记账: attempts=%d err=%v", src, attempts, err)
		}
	}
}

func TestV29_A02_SlidingWindowExtendsAtWindowEdgeAndEvictionProtectsHighAttemptAndLocked(t *testing.T) {
	ctx := context.Background()
	const adminPass = "FAKE-V29-A02-PASS-2026-TEST-ONLY"

	// --- 子测试 1：PG 共享表窗口末秒滑动续期 + 锁定完整 5 分钟 ---
	pgSvc := openTestAuthService(t)
	if _, _, err := pgSvc.SetupAdmin(ctx, adminPass); err != nil {
		t.Fatal(err)
	}
	pgSvc.store.Dialect = db.DialectPostgres

	nowMS := time.Now().UnixMilli()
	edgeAttacker := "198.51.100.200"
	seedSharedLoginLimitRows(t, pgSvc, []struct {
		key       string
		attempts  int
		expiresMS int64
	}{{
		key:       edgeAttacker,
		attempts:  loginMaxFailures - 1,
		expiresMS: nowMS + 400, // 窗口末秒：仅剩 400ms 即过期
	}})
	_, _, retrySec, err := pgSvc.Login(ctx, "WRONG-EDGE-FAKE", edgeAttacker)
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("窗口末秒第 10 次失败应立即触发锁定，实际 err=%v", err)
	}
	if retrySec < int(loginWindowDuration.Seconds())-5 {
		t.Fatalf("窗口末秒触发锁定后未延长至完整 5 分钟窗口（发生 1 秒闪解漏洞）: retrySec=%d", retrySec)
	}

	// --- 子测试 2：PG 满表淘汰优先级保护 high-attempt (9) 与 locked (10) ---
	if _, err := pgSvc.store.SQL.ExecContext(ctx, "DELETE FROM control_login_limits"); err != nil {
		t.Fatal(err)
	}
	lockedKey := "198.51.200.10"
	highAttemptKey := "198.51.200.9"
	oldestLowVictim := "198.51.200.1"
	rows := make([]struct {
		key       string
		attempts  int
		expiresMS int64
	}, 0, loginMaxTrackedKeys)
	rows = append(rows,
		struct {
			key       string
			attempts  int
			expiresMS int64
		}{key: lockedKey, attempts: loginMaxFailures, expiresMS: nowMS + 30_000},
		struct {
			key       string
			attempts  int
			expiresMS int64
		}{key: highAttemptKey, attempts: loginMaxFailures - 1, expiresMS: nowMS + 40_000},
		struct {
			key       string
			attempts  int
			expiresMS int64
		}{key: oldestLowVictim, attempts: 1, expiresMS: nowMS + 60_000},
	)
	for i := 0; i < loginMaxTrackedKeys-3; i++ {
		rows = append(rows, struct {
			key       string
			attempts  int
			expiresMS int64
		}{
			key:       fmt.Sprintf("198.51.%d.%d", (i/250)+10, (i%250)+1),
			attempts:  2,
			expiresMS: nowMS + 90_000 + int64(i)*10,
		})
	}
	seedSharedLoginLimitRows(t, pgSvc, rows)

	if retry, lErr := pgSvc.reserveLoginAttemptCtx(ctx, "203.0.113.222"); lErr != nil || retry != 0 {
		t.Fatalf("有可淘汰低危未锁定行时新来源预占失败: retry=%d err=%v", retry, lErr)
	}
	if cnt := countTableRows(t, pgSvc, "SELECT COUNT(*) FROM control_login_limits WHERE source_hash = ?", core.HashToken(lockedKey)); cnt != 1 {
		t.Fatal("已锁定攻击源被满表淘汰误删")
	}
	if cnt := countTableRows(t, pgSvc, "SELECT COUNT(*) FROM control_login_limits WHERE source_hash = ?", core.HashToken(highAttemptKey)); cnt != 1 {
		t.Fatal("已累计 9 次失败的高危活跃攻击源被满表淘汰误洗白")
	}
	if cnt := countTableRows(t, pgSvc, "SELECT COUNT(*) FROM control_login_limits WHERE source_hash = ?", core.HashToken(oldestLowVictim)); cnt != 0 {
		t.Fatal("最低失败次数且最老未锁定行应优先被淘汰")
	}

	// --- 子测试 3：单机内存模式滑动窗口末秒延长 + 满表保护高危与已锁定行免受 IPv6 /64 刷满自洗白 ---
	memSvc := openTestAuthService(t)
	if _, _, err := memSvc.SetupAdmin(ctx, adminPass); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	memEdge := "198.51.100.201"
	memSvc.limitMu.Lock()
	memSvc.failures[memEdge] = []time.Time{
		now.Add(-loginWindowDuration + 500*time.Millisecond),
		now.Add(-time.Second), now.Add(-time.Second), now.Add(-time.Second),
		now.Add(-time.Second), now.Add(-time.Second), now.Add(-time.Second),
		now.Add(-time.Second), now.Add(-time.Second),
	}
	memSvc.limitMu.Unlock()
	_, _, memRetry, memErr := memSvc.Login(ctx, "WRONG-MEM-EDGE", memEdge)
	if !errors.Is(memErr, ErrRateLimited) || memRetry < int(loginWindowDuration.Seconds())-5 {
		t.Fatalf("单机模式窗口末秒第 10 次失败应完整锁定 5 分钟，实际 retry=%d err=%v", memRetry, memErr)
	}

	// 单机模式填满 2048 条全为已锁定 IPv6 /64 记录，再用新 IPv6 /64 刷表绝不得淘汰任何已锁定记录。
	memSvc.ClearAllLockouts()
	memSvc.limitMu.Lock()
	for i := 0; i < loginMaxTrackedKeys; i++ {
		k := normalizeLimitKey(fmt.Sprintf("2001:db8:1:%x::1", i))
		ts := make([]time.Time, loginMaxFailures)
		for j := range ts {
			ts[j] = now
		}
		memSvc.failures[k] = ts
		memSvc.lockedUntil[k] = now.Add(2*time.Minute + time.Duration(i)*time.Millisecond)
	}
	memSvc.limitMu.Unlock()

	_, _, floodRetry, floodErr := memSvc.Login(ctx, adminPass, "2001:db8:2:ffff::1")
	if !errors.Is(floodErr, ErrRateLimited) || floodRetry <= 0 {
		t.Fatalf("单机全表 2048 条已锁定时新来源应触发失效关闭保护退避而非淘汰洗白: retry=%d err=%v", floodRetry, floodErr)
	}
	firstLocked := normalizeLimitKey("2001:db8:1:0::1")
	if r := memSvc.CheckRateLimit(firstLocked); r <= 0 {
		t.Fatal("单机全表锁定下最早的 IPv6 /64 已锁定记录遭到刷满自洗白")
	}
}

func TestV29_A03_DBFailureReturns500Not429AndWritesNoFakeAudit(t *testing.T) {
	ctx := context.Background()
	const adminPass = "FAKE-V29-A03-PASS-2026-TEST-ONLY"
	svc := openTestAuthService(t)
	tok, _, err := svc.SetupAdmin(ctx, adminPass)
	if err != nil {
		t.Fatal(err)
	}
	svc.store.Dialect = db.DialectPostgres

	router := chi.NewRouter()
	RegisterRoutes(humachi.New(router, huma.DefaultConfig("A03测试", "1")), svc, ReadinessProvider{StartedAt: time.Now()})

	doReq := func(method, path string, body any, token string) *httptest.ResponseRecorder {
		var rd *bytes.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			rd = bytes.NewReader(raw)
		} else {
			rd = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rd)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 重命名 control_login_limits 模拟共享防爆破数据库不可用故障。
	if _, err := svc.store.SQL.ExecContext(ctx, `ALTER TABLE control_login_limits RENAME TO broken_login_limits`); err != nil {
		t.Fatal(err)
	}

	// 1. Login 遇 DB 故障必须返回 HTTP 500，绝不得伪装成 HTTP 429。
	loginRec := doReq(http.MethodPost, "/api/auth/login", map[string]string{"password": adminPass}, "")
	if loginRec.Code != http.StatusInternalServerError {
		t.Fatalf("登录限流表故障时应返回 500 而非伪装 429，实际 %d body=%s", loginRec.Code, loginRec.Body.String())
	}

	// 2. ChangePassword 遇 DB 故障必须返回 HTTP 500，绝不得伪装成 HTTP 429。
	chgRec := doReq(http.MethodPost, "/api/auth/change-password", map[string]string{
		"current_password": adminPass,
		"new_password":     "FAKE-V29-A03-NEXT-PASS",
	}, tok)
	if chgRec.Code != http.StatusInternalServerError {
		t.Fatalf("改密限流表故障时应返回 500 而非伪装 429，实际 %d body=%s", chgRec.Code, chgRec.Body.String())
	}

	// 3. GET /api/auth/lockouts 遇 DB 故障必须返回 HTTP 500，绝不得吞错返 200 空列表。
	snapRec := doReq(http.MethodGet, "/api/auth/lockouts", nil, tok)
	if snapRec.Code != http.StatusInternalServerError {
		t.Fatalf("LockoutsSnapshot 遇库错应返回 500，实际 %d body=%s", snapRec.Code, snapRec.Body.String())
	}

	// 4. POST /api/auth/lockouts/clear 遇 DB 故障必须返回 HTTP 500，且绝不得写入 status='ok' 假审计！
	clearRec := doReq(http.MethodPost, "/api/auth/lockouts/clear", nil, tok)
	if clearRec.Code != http.StatusInternalServerError {
		t.Fatalf("ClearAllLockouts 遇库错应返回 500，实际 %d body=%s", clearRec.Code, clearRec.Body.String())
	}
	var fakeOkAudit int
	if err := svc.store.SQL.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM audit_logs WHERE action = 'auth.lockouts_cleared' AND status = 'ok'`,
	).Scan(&fakeOkAudit); err != nil {
		t.Fatal(err)
	}
	if fakeOkAudit != 0 {
		t.Fatalf("ClearAllLockouts 失败时严禁落盘 status='ok' 假审计，实际写入 %d 条", fakeOkAudit)
	}

	// 5. 恢复表后操作恢复正常。
	if _, err := svc.store.SQL.ExecContext(ctx, `ALTER TABLE broken_login_limits RENAME TO control_login_limits`); err != nil {
		t.Fatal(err)
	}
	svc.RecordLoginFailure("198.51.100.77")
	okClear := doReq(http.MethodPost, "/api/auth/lockouts/clear", nil, tok)
	if okClear.Code != http.StatusOK {
		t.Fatalf("表恢复后清除锁定应成功，实际 %d body=%s", okClear.Code, okClear.Body.String())
	}
}

func TestV29_A04_AnonymousLogoutDoesNotTouchWriterOrScanTickets(t *testing.T) {
	ctx := context.Background()
	svc := openTestAuthService(t)
	tok, _, err := svc.SetupAdmin(ctx, "FAKE-V29-A04-PASS-2026-TEST-ONLY")
	if err != nil {
		t.Fatal(err)
	}

	router := chi.NewRouter()
	RegisterRoutes(humachi.New(router, huma.DefaultConfig("A04测试", "1")), svc, ReadinessProvider{StartedAt: time.Now()})

	// 1. 占用 SQLite 唯一写连接：匿名携带非法格式或随机 nxs_ 伪造令牌调 POST /api/auth/logout 必须走预检/只读立即返 200，绝不阻塞写连接。
	tx, err := svc.store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	fakePlausible, err := core.GenerateSessionToken()
	if err != nil {
		t.Fatal(err)
	}
	for _, bearer := range []string{"", "not-a-valid-token", "nxs_short", fakePlausible} {
		reqCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		req := httptest.NewRequestWithContext(reqCtx, http.MethodPost, "/api/auth/logout", nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		cancel()
		if rec.Code != http.StatusOK {
			t.Fatalf("写连接忙时伪造令牌(%q)注销应不占写锁并快速返 200，实际 %d body=%s", bearer, rec.Code, rec.Body.String())
		}
	}
	_ = tx.Rollback()

	// 2. PG 共享模式下对 control_stream_tickets 挂 DELETE 拦截触发器，验证伪造与重复注销绝不触发票据表删行。
	svc.store.Dialect = db.DialectPostgres
	if _, err := svc.store.SQL.ExecContext(ctx, `CREATE TRIGGER forbid_ticket_delete BEFORE DELETE ON control_stream_tickets
		BEGIN SELECT RAISE(ABORT, 'ticket_delete_must_not_run'); END`); err != nil {
		t.Fatal(err)
	}
	if err := svc.Logout(ctx, fakePlausible); err != nil {
		t.Fatalf("伪造 nxs_ 令牌 Logout 触发了不应发生的流票据删表: %v", err)
	}
	if err := svc.Logout(ctx, "arbitrary-junk-token"); err != nil {
		t.Fatalf("非法格式令牌 Logout 触发了不应发生的数据库操作: %v", err)
	}

	// 清理触发器后真实注销有效令牌一次，再挂回触发器验证重复注销也不触碰票据表。
	if _, err := svc.store.SQL.ExecContext(ctx, `DROP TRIGGER forbid_ticket_delete`); err != nil {
		t.Fatal(err)
	}
	if err := svc.Logout(ctx, tok); err != nil {
		t.Fatalf("真实有效会话注销失败: %v", err)
	}
	if _, err := svc.store.SQL.ExecContext(ctx, `CREATE TRIGGER forbid_ticket_delete BEFORE DELETE ON control_stream_tickets
		BEGIN SELECT RAISE(ABORT, 'ticket_delete_must_not_run'); END`); err != nil {
		t.Fatal(err)
	}
	if err := svc.Logout(ctx, tok); err != nil {
		t.Fatalf("已吊销会话重复注销触发了不应发生的流票据删表: %v", err)
	}
}

func TestV29_VER_P2_09_SingleNodeStreamTicketCapReturns429WithoutClearingExisting(t *testing.T) {
	ctx := context.Background()
	svc := openTestAuthService(t)
	tok, _, err := svc.SetupAdmin(ctx, "FAKE-V29-P209-PASS-2026-TEST-ONLY")
	if err != nil {
		t.Fatal(err)
	}

	router := chi.NewRouter()
	RegisterRoutes(humachi.New(router, huma.DefaultConfig("P209测试", "1")), svc, ReadinessProvider{StartedAt: time.Now()})

	// 先签 2 张真实票据 + 填满剩余 2046 张未过期票据至 2048 上限。
	firstTicket, _, _, err := svc.IssueStreamTicketContext(ctx, "racer_sse", tok)
	if err != nil {
		t.Fatal(err)
	}
	secondTicket, _, _, err := svc.IssueStreamTicketContext(ctx, "workbench_ws", tok)
	if err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Minute)
	svc.ticketMu.Lock()
	for i := len(svc.tickets); i < streamTicketMaxItems; i++ {
		svc.tickets[fmt.Sprintf("synthetic-fill-%04d", i)] = streamTicketEntry{
			purpose:     "racer_sse",
			expiresAt:   future,
			sessionHash: core.HashToken(tok),
		}
	}
	svc.ticketMu.Unlock()

	// 第 2049 次必须返回 HTTP 429，且绝不能清空原有 2048 张票据！
	req := httptest.NewRequest(http.MethodPost, "/api/auth/stream-ticket", bytes.NewReader([]byte(`{"purpose":"racer_sse"}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("单机流票据满 2048 时应返 429，实际 %d body=%s", rec.Code, rec.Body.String())
	}

	svc.ticketMu.Lock()
	remaining := len(svc.tickets)
	svc.ticketMu.Unlock()
	if remaining != streamTicketMaxItems {
		t.Fatalf("单机票据池触顶时严禁清空原有票据，预期保留 %d 张，实际 %d 张", streamTicketMaxItems, remaining)
	}
	if !svc.ConsumeStreamTicket(ctx, firstTicket, "racer_sse") || !svc.ConsumeStreamTicket(ctx, secondTicket, "workbench_ws") {
		t.Fatal("单机票据池触顶后原有合法票据遭到误删")
	}
}

func TestV29_VER_P2_10_RecoveryLockOrderAndPre0027LegacyCompatibility(t *testing.T) {
	ctx := context.Background()
	svc := openTestAuthService(t)
	svc.store.Dialect = db.DialectPostgres

	// 1. 未初始化库执行恢复：应因先检 admin_auth 返回 ErrNotInitialized，不得提前清空控制表。
	seedSharedLoginLimitRows(t, svc, []struct {
		key       string
		attempts  int
		expiresMS int64
	}{{
		key:       "198.51.100.33",
		attempts:  3,
		expiresMS: time.Now().Add(time.Minute).UnixMilli(),
	}})
	if _, err := RecoverAdminPassword(ctx, svc.store, "FAKE-RECOVER-UNINIT-1234"); !errors.Is(err, ErrNotInitialized) {
		t.Fatalf("未初始化恢复应返回 ErrNotInitialized，实际 %v", err)
	}
	if got := countTableRows(t, svc, "SELECT COUNT(*) FROM control_login_limits"); got != 1 {
		t.Fatalf("未初始化恢复不应清空控制表，实际剩余 %d 行", got)
	}

	// 2. 模拟尚未升至迁移 0027 的历史 PG 库（缺失 control_stream_tickets 与 control_login_limits 表）。
	if _, _, err := svc.SetupAdmin(ctx, "FAKE-LEGACY-INIT-12345"); err != nil {
		t.Fatal(err)
	}
	// 写入一条已过期的未吊销会话，验证恢复时一并置 revoked=1 防时钟回拨复活，且不污染活跃吊销计数。
	past := time.Now().UTC().Add(-time.Hour).Format("2006-01-02T15:04:05Z")
	if _, err := svc.store.SQL.ExecContext(ctx,
		`INSERT INTO admin_sessions (token_hash, created_at, expires_at, revoked) VALUES ('expired-unrevoked-hash', ?, ?, 0)`,
		past, past,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.store.SQL.ExecContext(ctx, `DROP TABLE control_stream_tickets`); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.store.SQL.ExecContext(ctx, `DROP TABLE control_login_limits`); err != nil {
		t.Fatal(err)
	}

	revoked, err := RecoverAdminPassword(ctx, svc.store, "FAKE-LEGACY-RECOVER-99999")
	if err != nil {
		t.Fatalf("未升 0027 历史库执行离线口令恢复失败: %v", err)
	}
	if revoked != 1 {
		t.Fatalf("活跃吊销计数应仅统计 1 条未过期会话，实际 %d", revoked)
	}
	var stillUnrevoked int
	if err := svc.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM admin_sessions WHERE revoked = 0`).Scan(&stillUnrevoked); err != nil || stillUnrevoked != 0 {
		t.Fatalf("恢复后不应残留任何 revoked=0 会话，实际 %d err=%v", stillUnrevoked, err)
	}
	var auditID string
	if err := svc.store.SQL.QueryRowContext(ctx, `SELECT id FROM audit_logs WHERE action = 'auth.password_reset_cli' ORDER BY created_at DESC LIMIT 1`).Scan(&auditID); err != nil || !strings.HasPrefix(auditID, "aud-") {
		t.Fatalf("恢复审计 ID 应遵循 aud- 统一前缀规范，实际 %q err=%v", auditID, err)
	}
}

func TestV29_AUTH_P2_01_ChangePasswordSingleSharedTicketClearNoRedundantDelete(t *testing.T) {
	ctx := context.Background()
	svc := openTestAuthService(t)
	tok, _, err := svc.SetupAdmin(ctx, "FAKE-P201-FIRST-PASS")
	if err != nil {
		t.Fatal(err)
	}
	svc.store.Dialect = db.DialectPostgres
	if _, _, _, err := svc.IssueStreamTicketContext(ctx, "racer_sse", tok); err != nil {
		t.Fatal(err)
	}

	// 在首次删除旧票据后模拟「改密事务刚提交瞬间新签发的合法共享票据」：
	// 若改密在事务提交后冗余二次执行 DELETE FROM control_stream_tickets，该新票据将被误杀；
	// 修复后仅清理进程内内存票据，该共享票据必须完好存活。
	if _, err := svc.store.SQL.ExecContext(ctx, `CREATE TABLE test_ticket_del_log (ticket_hash TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.store.SQL.ExecContext(ctx, `CREATE TRIGGER inject_post_commit_ticket AFTER DELETE ON control_stream_tickets
		WHEN OLD.ticket_hash <> 'post-change-fresh-ticket'
		BEGIN
			INSERT INTO test_ticket_del_log (ticket_hash) VALUES (OLD.ticket_hash);
			INSERT INTO control_stream_tickets(ticket_hash, session_hash, purpose, expires_ms)
				VALUES ('post-change-fresh-ticket', OLD.session_hash, 'racer_sse', OLD.expires_ms);
		END`); err != nil {
		t.Fatal(err)
	}
	if err := svc.ChangePassword(WithClientSource(ctx, "203.0.113.50"), "FAKE-P201-FIRST-PASS", "FAKE-P201-SECOND-PASS", tok); err != nil {
		t.Fatalf("改密失败: %v", err)
	}
	var delEvents int
	if err := svc.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM test_ticket_del_log`).Scan(&delEvents); err != nil {
		t.Fatal(err)
	}
	if delEvents != 1 {
		t.Fatalf("改密应仅在事务内删票据 1 次（预期 1 行删除事件），实际 %d", delEvents)
	}
	if fresh := countTableRows(t, svc, `SELECT COUNT(*) FROM control_stream_tickets WHERE ticket_hash = 'post-change-fresh-ticket'`); fresh != 1 {
		t.Fatal("改密事务提交后冗余执行了二次全表删共享票据，误杀了新签发合法票据")
	}
	// 同步验证 AUTH-P2-09：auth.password_changed 审计记录包含脱敏来源与吊销会话数。
	var metaJSON string
	if err := svc.store.SQL.QueryRowContext(ctx, `SELECT metadata_json FROM audit_logs WHERE action = 'auth.password_changed' ORDER BY created_at DESC LIMIT 1`).Scan(&metaJSON); err != nil {
		t.Fatalf("查询改密审计元数据失败: %v", err)
	}
	if !strings.Contains(metaJSON, `"source":"203.0.113.*"`) || !strings.Contains(metaJSON, `"revoked_sessions":`) {
		t.Fatalf("改密审计元数据缺少脱敏来源或吊销会话数: %s", metaJSON)
	}
}

func TestV29_AUTH_P2_02_NormalizeLimitKeyConsistentAcrossMethods(t *testing.T) {
	for _, tc := range []struct {
		name   string
		shared bool
	}{
		{"single-node", false},
		{"pg-shared", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := openTestAuthService(t)
			if tc.shared {
				svc.store.Dialect = db.DialectPostgres
			}
			for range loginMaxFailures {
				svc.RecordLoginFailure("2001:db8:1:2::1")
			}
			// 同 /64 网段不同主机地址应命中同一锁定桶。
			if retry := svc.CheckRateLimit("2001:db8:1:2:ffff::99"); retry <= 0 {
				t.Fatal("同 IPv6 /64 网段不同地址调用 CheckRateLimit 未命中同一限流桶")
			}
			// 用同 /64 另一地址清除失败计数应准确清空原桶。
			svc.ClearLoginFailures("2001:db8:1:2::abcd")
			if retry := svc.CheckRateLimit("2001:db8:1:2::1"); retry != 0 {
				t.Fatalf("同 IPv6 /64 清除失败后原地址仍处于锁定: retry=%d", retry)
			}

			// IPv4 映射地址与标准 IPv4 地址应完全互通。
			for range loginMaxFailures {
				svc.RecordLoginFailure("::ffff:198.51.100.7")
			}
			if retry := svc.CheckRateLimit("198.51.100.7"); retry <= 0 {
				t.Fatal("IPv4 映射地址与纯 IPv4 未归并到同一限流桶")
			}
			svc.ClearLoginFailures("198.51.100.7")
			if retry := svc.CheckRateLimit("::ffff:198.51.100.7"); retry != 0 {
				t.Fatal("清除纯 IPv4 后映射地址仍处于锁定")
			}
		})
	}
}

func TestV29_AUTH_P2_03_ChangePasswordRateLimitBeforeDBRetryAfterAndErrors(t *testing.T) {
	ctx := context.Background()
	const firstPass = "FAKE-P203-FIRST-PASS"
	svc := openTestAuthService(t)
	tok, _, err := svc.SetupAdmin(ctx, firstPass)
	if err != nil {
		t.Fatal(err)
	}

	router := chi.NewRouter()
	RegisterRoutes(humachi.New(router, huma.DefaultConfig("P203测试", "1")), svc, ReadinessProvider{StartedAt: time.Now()})

	postChange := func(source, cur, next, bearer string) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(map[string]string{"current_password": cur, "new_password": next})
		req := httptest.NewRequest(http.MethodPost, "/api/auth/change-password", bytes.NewReader(raw))
		req = req.WithContext(WithClientSource(req.Context(), source))
		req.Header.Set("Content-Type", "application/json")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 1. 连续 10 次传错旧口令：第 1~9 次返 400，第 10 次即返 429 并携带正整数 Retry-After 头。
	const src = "203.0.113.77"
	for i := 1; i < loginMaxFailures; i++ {
		rec := postChange(src, "wrong-old-pass", "FAKE-P203-NEXT-PASS", tok)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("改密第 %d 次错旧口令应返 400，实际 %d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	rec10 := postChange(src, "wrong-old-pass", "FAKE-P203-NEXT-PASS", tok)
	if rec10.Code != http.StatusTooManyRequests {
		t.Fatalf("改密第 10 次错旧口令应触发 429，实际 %d body=%s", rec10.Code, rec10.Body.String())
	}
	retryVal, convErr := strconv.Atoi(strings.TrimSpace(rec10.Header().Get("Retry-After")))
	if convErr != nil || retryVal <= 0 {
		t.Fatalf("改密 429 响应缺少合法 Retry-After 头: got=%q", rec10.Header().Get("Retry-After"))
	}

	// 2. 已被锁定来源再次调用服务层 ChangePassword：必须先限流拦截，不读库直接返 RateLimitError。
	if err := svc.ChangePassword(WithClientSource(ctx, src), firstPass, "FAKE-P203-NEXT-PASS", tok); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("已锁定来源改密应直接限流，实际 %v", err)
	}

	// 3. 超长口令与控制字符必须返回各自准确错误而非误报 ErrWeakPassword。
	if err := svc.ChangePassword(WithClientSource(ctx, "203.0.113.78"), firstPass, strings.Repeat("x", 129), tok); !errors.Is(err, ErrPasswordTooLong) {
		t.Fatalf("超长新口令应返回 ErrPasswordTooLong，实际 %v", err)
	}
	if err := svc.ChangePassword(WithClientSource(ctx, "203.0.113.78"), firstPass, "bad\x00password123", tok); !errors.Is(err, ErrInvalidPasswordChars) {
		t.Fatalf("含控制字符新口令应返回 ErrInvalidPasswordChars，实际 %v", err)
	}
}

func TestV29_AUTH_P2_04_LoginPreserves7DayRevokedAuditWindow(t *testing.T) {
	ctx := context.Background()
	const pass = "FAKE-P204-ADMIN-PASS"
	svc := openTestAuthService(t)
	if _, _, err := svc.SetupAdmin(ctx, pass); err != nil {
		t.Fatal(err)
	}

	// 写入一条 2 天前创建、刚刚被吊销的未过期会话（仍在 7 天审计窗口内）。
	twoDaysAgo := time.Now().UTC().Add(-48 * time.Hour).Format("2006-01-02T15:04:05Z")
	future := time.Now().UTC().Add(5 * 24 * time.Hour).Format("2006-01-02T15:04:05Z")
	const revokedHash = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb0001"
	if _, err := svc.store.SQL.ExecContext(ctx,
		`INSERT INTO admin_sessions (token_hash, created_at, expires_at, revoked) VALUES (?, ?, ?, 1)`,
		revokedHash, twoDaysAgo, future,
	); err != nil {
		t.Fatal(err)
	}

	if _, _, _, err := svc.Login(ctx, pass, "203.0.113.80"); err != nil {
		t.Fatalf("正常登录失败: %v", err)
	}
	if cnt := countTableRows(t, svc, `SELECT COUNT(*) FROM admin_sessions WHERE token_hash = ?`, revokedHash); cnt != 1 {
		t.Fatal("正常登录热路径过早清除了 7 天审计窗口内的已吊销会话")
	}
}

func TestV29_AUTH_P2_05_StreamTicketConsumeErrorPreservesTicketAndBlocksEmptyPurpose(t *testing.T) {
	for _, tc := range []struct {
		name   string
		shared bool
	}{
		{"single-node", false},
		{"pg-shared", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			svc := openTestAuthService(t)
			tok, _, err := svc.SetupAdmin(ctx, "FAKE-P205-ADMIN-PASS")
			if err != nil {
				t.Fatal(err)
			}
			if tc.shared {
				svc.store.Dialect = db.DialectPostgres
			}

			ticket, _, _, err := svc.IssueStreamTicketContext(ctx, "racer_sse", tok)
			if err != nil {
				t.Fatal(err)
			}

			// 1. 传入空用途必须被拒绝且不销毁合法票据。
			if _, valid, cErr := svc.ConsumeStreamTicketSessionWithError(ctx, ticket, ""); cErr != nil || valid {
				t.Fatalf("空用途必须被拒绝: valid=%v err=%v", valid, cErr)
			}

			// 2. 模拟核验 admin_sessions 时发生数据库故障：必须返回错误且不得毁掉合法票据！
			if _, err := svc.store.SQL.ExecContext(ctx, `ALTER TABLE admin_sessions RENAME TO broken_sessions_p205`); err != nil {
				t.Fatal(err)
			}
			_, valid, cErr := svc.ConsumeStreamTicketSessionWithError(ctx, ticket, "racer_sse")
			if cErr == nil || valid {
				t.Fatalf("会话表故障时必须返回明确错误而非误吞为无效票据: valid=%v err=%v", valid, cErr)
			}

			// 3. 数据库恢复后，同一张合法票据仍应可成功消费一次。
			if _, err := svc.store.SQL.ExecContext(ctx, `ALTER TABLE broken_sessions_p205 RENAME TO admin_sessions`); err != nil {
				t.Fatal(err)
			}
			sessHash, valid, cErr := svc.ConsumeStreamTicketSessionWithError(ctx, ticket, "racer_sse")
			if cErr != nil || !valid || sessHash != core.HashToken(tok) {
				t.Fatalf("数据库瞬时故障恢复后原未过期票据应可正常消费: valid=%v err=%v", valid, cErr)
			}
		})
	}
}

func TestV29_AUTH_P2_07_08_09_And_P3_Hardening(t *testing.T) {
	ctx := context.Background()
	const firstPass = "FAKE-P207-FIRST-PASS"
	svc := openTestAuthService(t)

	// 1. AUTH-P2-07：SetupAdmin 拒绝超长与控制字符口令。
	if _, _, err := svc.SetupAdmin(ctx, strings.Repeat("p", 129)); !errors.Is(err, ErrPasswordTooLong) {
		t.Fatalf("SetupAdmin 未拒绝超长口令: %v", err)
	}
	if _, _, err := svc.SetupAdmin(ctx, "validlen\ncontrol"); !errors.Is(err, ErrInvalidPasswordChars) {
		t.Fatalf("SetupAdmin 未拒绝含控制字符口令: %v", err)
	}

	tok, _, err := svc.SetupAdmin(WithClientSource(ctx, "203.0.113.91"), firstPass)
	if err != nil {
		t.Fatal(err)
	}

	// 已初始化后在写连接被占用期间调用 SetupAdmin 应经只读连接立即返 ErrAlreadyInitialized。
	tx, err := svc.store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	quickCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	_, _, dupErr := svc.SetupAdmin(quickCtx, "AnotherValidPass123")
	cancel()
	_ = tx.Rollback()
	if !errors.Is(dupErr, ErrAlreadyInitialized) {
		t.Fatalf("写连接忙时重复 SetupAdmin 应走读库直接返 ErrAlreadyInitialized，实际 %v", dupErr)
	}

	// 2. AUTH-P2-08：缺失 Authorization 访问 change-password 与 stream-ticket 必须返回 401 而非 422。
	router := chi.NewRouter()
	RegisterRoutes(humachi.New(router, huma.DefaultConfig("P208测试", "1")), svc, ReadinessProvider{StartedAt: time.Now()})

	for _, tc := range []struct {
		path string
		body string
	}{
		{"/api/auth/change-password", `{"current_password":"a","new_password":"validpassword123"}`},
		{"/api/auth/stream-ticket", `{"purpose":"racer_sse"}`},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("缺失 Authorization 调用 %s 应返回 401 而非 422，实际 %d body=%s", tc.path, rec.Code, rec.Body.String())
		}
	}

	// 3. P3-01：DELETE /api/auth/sessions/%20%20%20%20%20%20%20%20（8 空格）应先格式校验返 400 而非误返 409 自踢。
	spaceReq := httptest.NewRequest(http.MethodDelete, "/api/auth/sessions/%20%20%20%20%20%20%20%20", nil)
	spaceReq.Header.Set("Authorization", "Bearer "+tok)
	spaceRec := httptest.NewRecorder()
	router.ServeHTTP(spaceRec, spaceReq)
	if spaceRec.Code != http.StatusBadRequest {
		t.Fatalf("8 个空格会话前缀应先格式校验返回 400，实际 %d body=%s", spaceRec.Code, spaceRec.Body.String())
	}

	// 4. P3-02：RegisterRoutes 传入 nil service 时不注册空指针鉴权路由。
	nilRouter := chi.NewRouter()
	RegisterRoutes(humachi.New(nilRouter, huma.DefaultConfig("P302测试", "1")), nil, ReadinessProvider{
		StartedAt: time.Now(),
		Settings:  core.Settings{Role: core.RoleControl},
	})
	nilRec := httptest.NewRecorder()
	nilRouter.ServeHTTP(nilRec, httptest.NewRequest(http.MethodGet, "/api/auth/status", nil))
	if nilRec.Code != http.StatusNotFound {
		t.Fatalf("空服务注册控制面路由应安全跳过返回 404，实际 %d", nilRec.Code)
	}

	// 5. AUTH-P2-09：单机 SQLite 触发内存锁定后经 CLI 离线恢复，运行中进程应自动解除内存锁定并允许新口令立即登录。
	const lockedIP = "198.51.100.199"
	for range loginMaxFailures {
		_, _, _, _ = svc.Login(ctx, "WRONG-PASS-BEFORE-RECOVER", lockedIP)
	}
	if r := svc.CheckRateLimit(lockedIP); r <= 0 {
		t.Fatal("前置条件失败：来源应处于单机内存锁定态")
	}
	const recoveredPass = "FAKE-P209-RECOVERED-PASS-1234"
	if _, err := RecoverAdminPassword(ctx, svc.store, recoveredPass); err != nil {
		t.Fatalf("CLI 离线恢复失败: %v", err)
	}
	if _, _, retrySec, err := svc.Login(ctx, recoveredPass, lockedIP); err != nil {
		t.Fatalf("单机离线恢复后内存防爆破锁定未自动解除: retry=%d err=%v", retrySec, err)
	}
}
