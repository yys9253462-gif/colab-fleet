// 本文件回归验证 PostgreSQL 多副本共享认证修复：
// 1）共享防爆破表满 2048 条时优先淘汰最老未锁定行且绝不误锁新合法来源，归还预占清零即删行；
// 2）流票据签发底层库错按 HTTP 500 脱敏返回，区分 400 非法用途与 429 票据池满；
// 3）注销、按前缀踢出、踢出他端及改密吊销会话时同步清理共享流票据表。
package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func seedSharedLoginLimitRows(t *testing.T, svc *Service, rows []struct {
	key       string
	attempts  int
	expiresMS int64
}) {
	t.Helper()
	ctx := context.Background()
	tx, err := svc.store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("开启批量填充限流表事务失败: %v", err)
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO control_login_limits(source_hash, masked, attempts, expires_ms) VALUES (?, ?, ?, ?)`)
	if err != nil {
		t.Fatalf("预编译限流表写入语句失败: %v", err)
	}
	defer stmt.Close()
	for _, row := range rows {
		if _, err := stmt.ExecContext(ctx, core.HashToken(row.key), MaskClientSource(row.key), row.attempts, row.expiresMS); err != nil {
			t.Fatalf("写入限流表测试行失败: %v", err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("提交限流表测试行失败: %v", err)
	}
}

func countTableRows(t *testing.T, svc *Service, query string, args ...any) int {
	t.Helper()
	var n int
	if err := svc.store.SQL.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("统计表行数失败(%s): %v", query, err)
	}
	return n
}

func TestSharedLoginLimitsTableFullEvictsOldestUnlockedAndAllowsLegitAdmin(t *testing.T) {
	ctx := context.Background()
	const adminPass = "FAKE-PG-LIMITS-PASS-2026-TEST-ONLY"
	base := openTestAuthService(t)
	if _, _, err := base.SetupAdmin(ctx, adminPass); err != nil {
		t.Fatalf("初始化管理员失败: %v", err)
	}
	// 使用临时 SQLite 模拟 PostgreSQL 多副本共享 SQL 路径，不连接任何线上数据库。
	base.store.Dialect = db.DialectPostgres
	nodeA := NewService(base.store, 24)
	nodeB := NewService(base.store, 24)

	nowMS := time.Now().UnixMilli()

	// 场景 1：表满 2048 条已过期记录时，先清过期行再放行新合法管理员（reserveLoginAttempt 返回 0，ChangePassword 正常成功）。
	expiredRows := make([]struct {
		key       string
		attempts  int
		expiresMS int64
	}, loginMaxTrackedKeys)
	for i := range expiredRows {
		expiredRows[i] = struct {
			key       string
			attempts  int
			expiresMS int64
		}{
			key:       fmt.Sprintf("198.18.%d.%d", i/250, i%250+1),
			attempts:  1,
			expiresMS: nowMS - 5_000,
		}
	}
	seedSharedLoginLimitRows(t, nodeA, expiredRows)
	if retrySec := nodeB.reserveLoginAttempt("203.0.113.10"); retrySec != 0 {
		t.Fatalf("表满已过期记录时新合法来源不应被误锁: retry=%d", retrySec)
	}
	nodeB.ClearLoginFailures("203.0.113.10")
	if got := countTableRows(t, nodeA, "SELECT COUNT(*) FROM control_login_limits"); got != 0 {
		t.Fatalf("过期限流记录未清理且成功登录后应清零占位，实际残留 %d 行", got)
	}

	// 场景 2：表满 2048 条未过期记录（1 条最早过期的已锁定攻击者 + 2047 条未锁定来源）。
	// 新合法管理员通过 ChangePassword / reserveLoginAttempt 必须淘汰最老未锁定行，绝不误返 429，且必须完整保留已锁定攻击者。
	lockedAttacker := "198.51.100.99"
	oldestUnlocked := "198.51.0.1"
	mixedRows := make([]struct {
		key       string
		attempts  int
		expiresMS int64
	}, 0, loginMaxTrackedKeys)
	mixedRows = append(mixedRows, struct {
		key       string
		attempts  int
		expiresMS int64
	}{
		key:       lockedAttacker,
		attempts:  loginMaxFailures,
		expiresMS: nowMS + 60_000, // 故意让已锁定行到期最早，检验淘汰优先级
	})
	for i := 0; i < loginMaxTrackedKeys-1; i++ {
		key := oldestUnlocked
		if i > 0 {
			key = fmt.Sprintf("198.51.%d.%d", (i/250)+1, (i%250)+1)
		}
		mixedRows = append(mixedRows, struct {
			key       string
			attempts  int
			expiresMS int64
		}{
			key:       key,
			attempts:  1,
			expiresMS: nowMS + 120_000 + int64(i)*10,
		})
	}
	seedSharedLoginLimitRows(t, nodeA, mixedRows)

	if retrySec := nodeB.reserveLoginAttempt("203.0.113.20"); retrySec != 0 {
		t.Fatalf("共享防爆破表满 2048 条时新合法来源被误锁: retry=%d", retrySec)
	}
	nodeB.ClearLoginFailures("203.0.113.20")
	if lockedRetry := nodeA.CheckRateLimit(lockedAttacker); lockedRetry <= 0 {
		t.Fatal("淘汰未锁定行时误删了已锁定攻击者记录")
	}
	if remaining := countTableRows(t, nodeA, "SELECT COUNT(*) FROM control_login_limits WHERE source_hash = ?", core.HashToken(oldestUnlocked)); remaining != 0 {
		t.Fatalf("最老的未锁定来源应优先被淘汰，实际仍残留 %d 行", remaining)
	}
	if total := countTableRows(t, nodeA, "SELECT COUNT(*) FROM control_login_limits"); total > loginMaxTrackedKeys {
		t.Fatalf("共享限流表超出容量上限: got=%d max=%d", total, loginMaxTrackedKeys)
	}

	// 场景 3：补满回 2048 条后，新攻击来源连续通过 Login 输错 10 次仍应正常计数并锁定，表行数不超过上限。
	seedSharedLoginLimitRows(t, nodeA, []struct {
		key       string
		attempts  int
		expiresMS int64
	}{{
		key:       "198.51.250.250",
		attempts:  1,
		expiresMS: nowMS + 180_000,
	}})
	newAttacker := "203.0.113.88"
	for i := 1; i < loginMaxFailures; i++ {
		_, _, rSec, lErr := nodeB.Login(ctx, "WRONG-PASS-FAKE", newAttacker)
		if !errors.Is(lErr, ErrInvalidCredentials) || rSec != 0 {
			t.Fatalf("满表时新来源第 %d 次输错应返回口令错误而非误锁: retry=%d err=%v", i, rSec, lErr)
		}
	}
	_, _, rSec, lErr := nodeB.Login(ctx, "WRONG-PASS-FAKE", newAttacker)
	if !errors.Is(lErr, ErrRateLimited) || rSec <= 0 {
		t.Fatalf("满表时新来源第 %d 次输错应触发真实锁定: retry=%d err=%v", loginMaxFailures, rSec, lErr)
	}
	if total := countTableRows(t, nodeA, "SELECT COUNT(*) FROM control_login_limits"); total > loginMaxTrackedKeys {
		t.Fatalf("新来源入表后共享限流表超出容量上限: got=%d max=%d", total, loginMaxTrackedKeys)
	}

	// 场景 4：2048 条全为有效已锁定行时，严禁淘汰任何已锁定行（堵死 IPv6 /64 刷满自洗白），新来源返回保护性限流且不零计数放行。
	if _, err := nodeA.store.SQL.ExecContext(ctx, "DELETE FROM control_login_limits"); err != nil {
		t.Fatal(err)
	}
	allLocked := make([]struct {
		key       string
		attempts  int
		expiresMS int64
	}, loginMaxTrackedKeys)
	for i := range allLocked {
		allLocked[i] = struct {
			key       string
			attempts  int
			expiresMS int64
		}{
			key:       fmt.Sprintf("192.0.%d.%d", i/250, i%250+1),
			attempts:  loginMaxFailures,
			expiresMS: nowMS + 120_000 + int64(i)*10,
		}
	}
	seedSharedLoginLimitRows(t, nodeA, allLocked)
	if err := nodeB.ChangePassword(WithClientSource(ctx, "203.0.113.90"), adminPass, adminPass, ""); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("全表 2048 条均已锁定时必须失效关闭保护锁定行而非淘汰洗白或零计数放行: err=%v", err)
	}
	// 最早与最新已锁定攻击者必须全部完整保留，绝不允许因新来源请求被提前洗白。
	for _, victim := range []string{allLocked[0].key, allLocked[len(allLocked)-1].key} {
		if _, _, retrySec, err := nodeB.Login(ctx, adminPass, victim); !errors.Is(err, ErrRateLimited) || retrySec <= 0 {
			t.Fatalf("已锁定攻击者 %s 被非法淘汰或绕过限流: retry=%d err=%v", victim, retrySec, err)
		}
	}
	if total := countTableRows(t, nodeA, "SELECT COUNT(*) FROM control_login_limits"); total != loginMaxTrackedKeys {
		t.Fatalf("全表锁定保护期间已锁定行数不应减少，预期 %d 实际 %d", loginMaxTrackedKeys, total)
	}
}

func TestSharedReleaseLoginReservationDeletesZeroAttemptRow(t *testing.T) {
	ctx := context.Background()
	svc := openTestAuthService(t)
	svc.store.Dialect = db.DialectPostgres

	// 未初始化状态下多来源反复调用登录：归还预占后 attempts=0 占位行必须立即删除，不得残留垃圾行。
	for i := 0; i < 15; i++ {
		source := fmt.Sprintf("203.0.113.%d", i+1)
		if _, _, _, err := svc.Login(ctx, "FAKE-UNINIT-PASS", source); !errors.Is(err, ErrNotInitialized) {
			t.Fatalf("未初始化登录应返回 ErrNotInitialized，实际 %v", err)
		}
	}
	if got := countTableRows(t, svc, "SELECT COUNT(*) FROM control_login_limits"); got != 0 {
		t.Fatalf("归还预占后 attempts=0 占位行未删除，残留 %d 行垃圾数据", got)
	}

	// 同来源已有累计失败次数时，归还单次预占仅减 1 不误删；减至 0 时删除占位行。
	key := "198.51.100.66"
	if got := svc.RecordLoginFailure(key); got != 1 {
		t.Fatalf("共享模式首次记录失败应返回 1，实际 %d", got)
	}
	if got := svc.RecordLoginFailure(key); got != 2 {
		t.Fatalf("共享模式二次记录失败应返回 2，实际 %d", got)
	}
	svc.releaseLoginReservation(key)
	var attempts int
	if err := svc.store.SQL.QueryRowContext(ctx, "SELECT attempts FROM control_login_limits WHERE source_hash = ?", core.HashToken(key)).Scan(&attempts); err != nil || attempts != 1 {
		t.Fatalf("attempts=2 归还一次后应保留 attempts=1，实际 attempts=%d err=%v", attempts, err)
	}
	svc.releaseLoginReservation(key)
	if got := countTableRows(t, svc, "SELECT COUNT(*) FROM control_login_limits WHERE source_hash = ?", core.HashToken(key)); got != 0 {
		t.Fatalf("attempts 归零后必须删除占位行，实际残留 %d 行", got)
	}
}

func TestStreamTicketEndpointHidesDBErrorAsHTTP500(t *testing.T) {
	ctx := context.Background()
	svc := openTestAuthService(t)
	token, _, err := svc.SetupAdmin(ctx, "FAKE-TICKET-ERR-PASS-TEST-ONLY")
	if err != nil {
		t.Fatalf("初始化管理员失败: %v", err)
	}
	svc.store.Dialect = db.DialectPostgres

	router := chi.NewRouter()
	RegisterRoutes(humachi.New(router, huma.DefaultConfig("流票据错误脱敏测试", "1")), svc, ReadinessProvider{StartedAt: time.Now()})

	postTicket := func(purpose string) *httptest.ResponseRecorder {
		t.Helper()
		raw, _ := json.Marshal(map[string]string{"purpose": purpose})
		req := httptest.NewRequest(http.MethodPost, "/api/auth/stream-ticket", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 1. 非法用途仍返回 HTTP 400。
	badPurpose := postTicket("unsupported_channel")
	if badPurpose.Code != http.StatusBadRequest {
		t.Fatalf("非法流票据用途应返回 400，实际 %d body=%s", badPurpose.Code, badPurpose.Body.String())
	}

	// 2. 底层数据库写入失败必须返回 HTTP 500 且脱敏，绝不得按 400 暴露数据库原始报错。
	const secretDBErr = "pg_driver_internal_secret_err_9f8e7d"
	if _, err := svc.store.SQL.ExecContext(ctx, fmt.Sprintf(`CREATE TRIGGER fail_ticket_insert BEFORE INSERT ON control_stream_tickets
		BEGIN SELECT RAISE(ABORT, '%s'); END`, secretDBErr)); err != nil {
		t.Fatalf("创建模拟写库故障触发器失败: %v", err)
	}
	dbFail := postTicket("racer_sse")
	if dbFail.Code != http.StatusInternalServerError {
		t.Fatalf("流票据写库失败应返回 500，实际 %d body=%s", dbFail.Code, dbFail.Body.String())
	}
	if strings.Contains(dbFail.Body.String(), secretDBErr) {
		t.Fatalf("流票据接口泄露了底层数据库报错原文: %s", dbFail.Body.String())
	}

	if _, err := svc.store.SQL.ExecContext(ctx, `DROP TRIGGER fail_ticket_insert`); err != nil {
		t.Fatalf("清理故障触发器失败: %v", err)
	}

	// 3. 共享票据表达到配额上限时应返回 HTTP 429 而非 400 或 500。
	expMS := time.Now().Add(time.Minute).UnixMilli()
	tx, err := svc.store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO control_stream_tickets(ticket_hash, session_hash, purpose, expires_ms) VALUES (?, ?, 'racer_sse', ?)`)
	if err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	for i := 0; i < streamTicketMaxItems; i++ {
		if _, err := stmt.ExecContext(ctx, fmt.Sprintf("fill-ticket-%04d", i), core.HashToken(token), expMS); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	fullRec := postTicket("racer_sse")
	if fullRec.Code != http.StatusTooManyRequests {
		t.Fatalf("流票据池满应返回 429，实际 %d body=%s", fullRec.Code, fullRec.Body.String())
	}
	if !strings.Contains(fullRec.Body.String(), ErrStreamTicketLimitReached.Error()) {
		t.Fatalf("流票据池满回执缺少预期中文提示: %s", fullRec.Body.String())
	}
}

func TestSharedStreamTicketsEvictedOnLogoutRevokeAndPasswordChange(t *testing.T) {
	ctx := context.Background()
	const firstPass = "FAKE-PG-TICKET-EVICT-1-TEST-ONLY"
	const nextPass = "FAKE-PG-TICKET-EVICT-2-TEST-ONLY"

	base := openTestAuthService(t)
	tok1, _, err := base.SetupAdmin(ctx, firstPass)
	if err != nil {
		t.Fatalf("初始化管理员失败: %v", err)
	}
	// 先在 SQLite 模式下签发多台设备会话，随后切换 PostgreSQL 方言模拟多副本共享控制面表。
	tok2, _, _, err := base.Login(ctx, firstPass, "203.0.113.31")
	if err != nil {
		t.Fatalf("登录会话 2 失败: %v", err)
	}
	tok3, _, _, err := base.Login(ctx, firstPass, "203.0.113.32")
	if err != nil {
		t.Fatalf("登录会话 3 失败: %v", err)
	}
	tok4, _, _, err := base.Login(ctx, firstPass, "203.0.113.33")
	if err != nil {
		t.Fatalf("登录会话 4 失败: %v", err)
	}
	tok5, _, _, err := base.Login(ctx, firstPass, "203.0.113.35")
	if err != nil {
		t.Fatalf("登录会话 5 失败: %v", err)
	}
	base.store.Dialect = db.DialectPostgres
	nodeA := NewService(base.store, 24)
	nodeB := NewService(base.store, 24)

	t1, _, _, err := nodeA.IssueStreamTicket("racer_sse", tok1)
	if err != nil {
		t.Fatal(err)
	}
	t2, _, _, err := nodeA.IssueStreamTicket("racer_sse", tok2)
	if err != nil {
		t.Fatal(err)
	}
	t3, _, _, err := nodeA.IssueStreamTicket("workbench_ws", tok3)
	if err != nil {
		t.Fatal(err)
	}
	t4, _, _, err := nodeA.IssueStreamTicket("workbench_ws", tok4)
	if err != nil {
		t.Fatal(err)
	}
	if got := countTableRows(t, nodeA, "SELECT COUNT(*) FROM control_stream_tickets"); got != 4 {
		t.Fatalf("预期共享流票据表有 4 条未过期票据，实际 %d 条", got)
	}

	// 1. 注销 tok4：必须立即删除共享表中 tok4 的未过期票据，且保留其余 3 个会话票据。
	if err := nodeB.Logout(ctx, tok4); err != nil {
		t.Fatalf("注销 tok4 失败: %v", err)
	}
	if got := countTableRows(t, nodeA, "SELECT COUNT(*) FROM control_stream_tickets WHERE session_hash = ?", core.HashToken(tok4)); got != 0 {
		t.Fatalf("Logout 后共享流票据表仍残留已注销会话票据 %d 条", got)
	}
	if got := countTableRows(t, nodeA, "SELECT COUNT(*) FROM control_stream_tickets"); got != 3 {
		t.Fatalf("Logout tok4 不应误删其他会话票据，预期剩余 3 条，实际 %d 条", got)
	}
	if nodeA.ConsumeStreamTicket(ctx, t4, "workbench_ws") {
		t.Fatal("已注销会话的共享流票据仍可消费")
	}

	// 2. 按脱敏前缀吊销 tok3：必须立即删除共享表中 tok3 的未过期票据，且保留 tok1/tok2。
	revoked, err := nodeB.RevokeSessionByPrefix(ctx, core.HashToken(tok3)[:12])
	if err != nil || revoked != 1 {
		t.Fatalf("按前缀吊销 tok3 失败: revoked=%d err=%v", revoked, err)
	}
	if got := countTableRows(t, nodeA, "SELECT COUNT(*) FROM control_stream_tickets WHERE session_hash = ?", core.HashToken(tok3)); got != 0 {
		t.Fatalf("RevokeSessionByPrefix 后共享流票据表仍残留 %d 条", got)
	}
	if got := countTableRows(t, nodeA, "SELECT COUNT(*) FROM control_stream_tickets"); got != 2 {
		t.Fatalf("按前缀吊销后预期剩余 2 条票据，实际 %d 条", got)
	}
	if nodeA.ConsumeStreamTicket(ctx, t3, "workbench_ws") {
		t.Fatal("被按前缀吊销会话的共享流票据仍可消费")
	}

	// 3. 一键踢出其余会话（保留 tok1）：必须删除共享表中 tok2 的未过期票据，同时保留 tok1 的票据可正常消费。
	revokedOthers, err := nodeB.RevokeOtherSessions(ctx, tok1)
	if err != nil || revokedOthers != 2 {
		t.Fatalf("踢出其余会话失败: revoked=%d err=%v", revokedOthers, err)
	}
	if got := countTableRows(t, nodeA, "SELECT COUNT(*) FROM control_stream_tickets WHERE session_hash = ?", core.HashToken(tok2)); got != 0 {
		t.Fatalf("RevokeOtherSessions 后共享流票据表仍残留被踢会话票据 %d 条", got)
	}
	if got := countTableRows(t, nodeA, "SELECT COUNT(*) FROM control_stream_tickets WHERE session_hash = ?", core.HashToken(tok1)); got != 1 {
		t.Fatalf("RevokeOtherSessions 误删了当前保留会话的共享流票据，实际 %d 条", got)
	}
	if nodeA.ConsumeStreamTicket(ctx, t2, "racer_sse") {
		t.Fatal("被踢出他端会话的共享流票据仍可消费")
	}
	if !nodeB.ConsumeStreamTicket(ctx, t1, "racer_sse") {
		t.Fatal("当前保留会话的共享流票据应可跨副本正常消费")
	}

	// 4. 改密吊销历史会话：重新激活 tok5 模拟另一台设备会话并签发共享票据，改密时同步清空共享流票据表。
	if _, err := nodeA.store.SQL.ExecContext(ctx, `UPDATE admin_sessions SET revoked = 0 WHERE token_hash = ?`, core.HashToken(tok5)); err != nil {
		t.Fatal(err)
	}
	t5, _, _, err := nodeA.IssueStreamTicket("racer_sse", tok5)
	if err != nil {
		t.Fatal(err)
	}
	t1New, _, _, err := nodeA.IssueStreamTicket("racer_sse", tok1)
	if err != nil {
		t.Fatal(err)
	}
	if got := countTableRows(t, nodeA, "SELECT COUNT(*) FROM control_stream_tickets"); got != 2 {
		t.Fatalf("改密前预期共享表有 2 条未过期票据，实际 %d 条", got)
	}
	if err := nodeB.ChangePassword(WithClientSource(ctx, "203.0.113.31"), firstPass, nextPass, tok1); err != nil {
		t.Fatalf("改密失败: %v", err)
	}
	if got := countTableRows(t, nodeA, "SELECT COUNT(*) FROM control_stream_tickets"); got != 0 {
		t.Fatalf("改密后共享流票据表应全部清空，实际残留 %d 条", got)
	}
	if nodeA.ConsumeStreamTicket(ctx, t5, "racer_sse") || nodeA.ConsumeStreamTicket(ctx, t1New, "racer_sse") {
		t.Fatal("改密前签发的共享流票据不应再可消费")
	}
}

func TestSingleNodeRevokeSessionByPrefixEvictsMemoryStreamTicket(t *testing.T) {
	ctx := context.Background()
	const pass = "FAKE-SQLITE-PREFIX-TICKET-TEST-ONLY"
	svc := openTestAuthService(t)
	tok1, _, err := svc.SetupAdmin(ctx, pass)
	if err != nil {
		t.Fatal(err)
	}
	tok2, _, _, err := svc.Login(ctx, pass, "203.0.113.41")
	if err != nil {
		t.Fatal(err)
	}
	t1, _, _, err := svc.IssueStreamTicket("racer_sse", tok1)
	if err != nil {
		t.Fatal(err)
	}
	t2, _, _, err := svc.IssueStreamTicket("workbench_ws", tok2)
	if err != nil {
		t.Fatal(err)
	}
	revoked, err := svc.RevokeSessionByPrefix(ctx, core.HashToken(tok2)[:12])
	if err != nil || revoked != 1 {
		t.Fatalf("单机模式按前缀吊销失败: revoked=%d err=%v", revoked, err)
	}
	svc.ticketMu.Lock()
	_, stillExists := svc.tickets[core.HashToken(t2)]
	svc.ticketMu.Unlock()
	if stillExists {
		t.Fatal("单机模式按前缀吊销会话后，内存流票据未立即驱逐")
	}
	if !svc.ConsumeStreamTicket(ctx, t1, "racer_sse") {
		t.Fatal("按前缀吊销他端会话不应影响当前存活会话票据")
	}
}

func TestSharedSQLPostgresDialectCompatibility(t *testing.T) {
	queries := []string{
		sqlSharedDeleteExpiredLimitsOrderedPG,
		sqlSharedReserveLimit,
		sqlSharedEvictUnlockedLimitsPG,
		sqlSharedClearActiveLimitsOrderedPG,
		sqlSharedDeleteExpiredTicketsOrderedPG,
		`SELECT pg_advisory_xact_lock(?, ?)`,
		`SELECT to_regclass(?) IS NOT NULL`,
		`DELETE FROM control_stream_tickets WHERE ticket_hash = ? RETURNING session_hash, purpose, expires_ms`,
		`UPDATE admin_sessions SET revoked = 1 WHERE revoked = 0 AND expires_at > ? AND token_hash LIKE ? RETURNING token_hash`,
		`DELETE FROM control_stream_tickets WHERE session_hash = ?`,
		`DELETE FROM control_stream_tickets WHERE session_hash <> ?`,
		`UPDATE control_login_limits SET attempts = attempts - 1 WHERE source_hash = ? AND attempts > 0`,
		`DELETE FROM control_login_limits WHERE source_hash = ? AND attempts <= 0`,
	}
	for _, q := range queries {
		rebound := db.RebindQuery(db.DialectPostgres, q)
		if err := db.ValidateDialectCompatibility(db.DialectPostgres, rebound); err != nil {
			t.Fatalf("SQL 语句未通过 PostgreSQL 方言兼容校验: err=%v sql=%s", err, rebound)
		}
		if strings.Contains(rebound, "?") {
			t.Fatalf("PostgreSQL 占位符转换后残留问号: %s", rebound)
		}
	}
}
