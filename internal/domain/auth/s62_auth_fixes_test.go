// 本文件为 S62 管理员鉴权领域全量安全加固回归测试（先红后绿）。
package auth

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestS62AuthFullLockoutTableAllowsLoopbackAndAuthenticatedChangePassword 验证 app-core/P1-5：
// 1）当 2048 槽均被公网已锁定攻击源占满时，本机回环（127.0.0.1 / ::1）正常登录不被全表退避锁死，
//
//	同时回环源自身仍受 10 次/5 分钟防爆破保护且绝不淘汰 2048 条已锁定公网记录；
//
// 2）已持有有效管理员会话的 ChangePassword 在 2048 全锁时可经独立预留改密限流池正常修改口令，
//
//	而空会话令牌的公网来源依然被全表保护拦截（100% 兼容既有安全不变量）。
func TestS62AuthFullLockoutTableAllowsLoopbackAndAuthenticatedChangePassword(t *testing.T) {
	ctx := context.Background()
	const adminPass = "FAKE-S62-ADMIN-PASS-0001"
	const nextPass = "FAKE-S62-ADMIN-PASS-0002"

	svc := openTestAuthService(t)
	tok, _, err := svc.SetupAdmin(ctx, adminPass)
	if err != nil {
		t.Fatal(err)
	}

	// 用 2048 个公网已锁定来源填满主表。
	now := time.Now()
	svc.limitMu.Lock()
	for i := 0; i < loginMaxTrackedKeys; i++ {
		k := normalizeLimitKey(fmt.Sprintf("2001:db8:62:%x::1", i))
		ts := make([]time.Time, loginMaxFailures)
		for j := range ts {
			ts[j] = now
		}
		svc.failures[k] = ts
		svc.lockedUntil[k] = now.Add(3 * time.Minute)
	}
	svc.limitMu.Unlock()

	// 1. 陌生公网来源仍应被全局保护退避拦截（确保原有防洗白契约不退化）。
	if _, _, retry, lErr := svc.Login(ctx, adminPass, "2001:db8:99:1::1"); !errors.Is(lErr, ErrRateLimited) || retry <= 0 {
		t.Fatalf("2048 全锁下陌生公网来源应继续触发保护退避，实际 retry=%d err=%v", retry, lErr)
	}

	// 2. 本机回环 127.0.0.1 登录必须成功，不被 2048 个公网已锁定源拖死。
	loopTok, _, _, loopErr := svc.Login(ctx, adminPass, "127.0.0.1")
	if loopErr != nil || loopTok == "" {
		t.Fatalf("2048 全锁下本机回环登录不应被锁死，实际 err=%v", loopErr)
	}

	// 3. 持有有效会话令牌的管理员在公网来源下改密必须成功，且原有 2048 条已锁定公网记录全部完整保留。
	if err := svc.ChangePassword(WithClientSource(ctx, "203.0.113.88"), adminPass, nextPass, tok); err != nil {
		t.Fatalf("2048 全锁下持有有效管理员会话改密不应被匿名洪泛拖死，实际 err=%v", err)
	}
	svc.limitMu.Lock()
	lockedCount := len(svc.failures)
	svc.limitMu.Unlock()
	if lockedCount < loginMaxTrackedKeys {
		t.Fatalf("回环或已认证改密豁免不得淘汰 2048 条公网已锁定记录，实际保留 %d", lockedCount)
	}

	// 4. 验证回环预留防爆破桶同样受 10 次失败锁定保护（并非无上限豁免）。
	for i := 1; i <= loginMaxFailures; i++ {
		_, _, _, err := svc.Login(ctx, "FAKE-WRONG-LOOPBACK-PASS", "127.0.0.1")
		if i < loginMaxFailures && !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("回环来源第 %d 次错密码应返 ErrInvalidCredentials，实际 %v", i, err)
		}
		if i == loginMaxFailures && !errors.Is(err, ErrRateLimited) {
			t.Fatalf("回环来源第 %d 次错密码应触发独立桶锁定 ErrRateLimited，实际 %v", i, err)
		}
	}
}

// TestS62AuthLoginRejectsControlCharsWithoutPBKDF2AndCapsConcurrency 验证 R2-P2-8 与 app-core/P2-2：
// 1）Login 收到含控制字符或超 128 位的畸形口令时，快速拒绝（仍计失败次数）且不耗费 PBKDF2 算力；
// 2）SetupAdmin 在未初始化窗口被并发调用时，通过进程内互斥防止并发重复计算 PBKDF2，仅 1 路成功其余返 ErrAlreadyInitialized。
func TestS62AuthLoginRejectsControlCharsWithoutPBKDF2AndCapsConcurrency(t *testing.T) {
	ctx := context.Background()
	const adminPass = "FAKE-S62-PASS-CTRL-0001"

	// 1. SetupAdmin 并发互斥：8 路同时初始化，仅 1 路成功、其余 7 路返回 ErrAlreadyInitialized，且 PBKDF2 仅耗时 1 次级别。
	svcSetup := openTestAuthService(t)
	var okCount, alreadyCount, otherCount atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, _, err := svcSetup.SetupAdmin(ctx, adminPass)
			switch {
			case err == nil:
				okCount.Add(1)
			case errors.Is(err, ErrAlreadyInitialized):
				alreadyCount.Add(1)
			default:
				otherCount.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if okCount.Load() != 1 || alreadyCount.Load() != 7 || otherCount.Load() != 0 {
		t.Fatalf("并发 SetupAdmin 结果异常：ok=%d already=%d other=%d", okCount.Load(), alreadyCount.Load(), otherCount.Load())
	}

	// 2. Login 含控制字符 / 超长输入：先预检跳过 PBKDF2（10 次连打应极快且第 10 次触发锁定），并检查有界 PBKDF2 信号量存在。
	startBad := time.Now()
	for i := 1; i <= loginMaxFailures; i++ {
		_, _, _, err := svcSetup.Login(ctx, "bad\x00pass"+strings.Repeat("x", 10), "203.0.113.199")
		if i < loginMaxFailures && !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("第 %d 次畸形口令登录应返 ErrInvalidCredentials，实际 %v", i, err)
		}
		if i == loginMaxFailures && !errors.Is(err, ErrRateLimited) {
			t.Fatalf("第 %d 次畸形口令登录应触发 ErrRateLimited，实际 %v", i, err)
		}
	}
	// 若 10 次畸形输入全部跑了 26 万轮 PBKDF2，通常耗时远高于 150ms；跳过 PBKDF2 后仅几毫秒。
	if elapsed := time.Since(startBad); elapsed > 120*time.Millisecond {
		t.Fatalf("10 次含控制字符畸形口令登录耗时 %v（超过 120ms），疑似未前置拦截仍进入高成本 PBKDF2", elapsed)
	}

	// 3. 验证 PBKDF2 并发槽全满且等待超时时返回 ErrRateLimitUnavailable，且归还防爆破预占不误伤合法登录。
	origTimeout := svcSetup.pbkdf2AcquireTimeout
	svcSetup.pbkdf2AcquireTimeout = 30 * time.Millisecond
	t.Cleanup(func() { svcSetup.pbkdf2AcquireTimeout = origTimeout })
	capSlots := cap(svcSetup.pbkdf2Sem)
	for i := 0; i < capSlots; i++ {
		svcSetup.pbkdf2Sem <- struct{}{}
	}
	_, _, _, busyErr := svcSetup.Login(ctx, adminPass, "198.51.100.77")
	for i := 0; i < capSlots; i++ {
		<-svcSetup.pbkdf2Sem
	}
	if !errors.Is(busyErr, ErrRateLimitUnavailable) {
		t.Fatalf("PBKDF2 并发槽满超时应返 ErrRateLimitUnavailable，实际 %v", busyErr)
	}
	// 释放槽位后同一来源用正确口令应可直接登录，且之前繁忙未计入失败次数。
	if tok, _, _, okErr := svcSetup.Login(ctx, adminPass, "198.51.100.77"); okErr != nil || tok == "" {
		t.Fatalf("PBKDF2 并发槽释放后合法登录应成功，实际 err=%v", okErr)
	}
}

// TestS62StreamTicketUnifiedFormatLengthLimitAndRevokeEpoch 验证 app-core/P2-13 与 AC2-P2-02：
// 1）单机与共享模式 IssueStreamTicketContext 均输出严格一致的 RFC3339 UTC 时间格式；
// 2）超长伪造票据（>128 字节）前置拒收；
// 3）单机模式在核验会话发生数据库故障窗口内若会话已被并发注销/吊销，不得将旧代际票据回填占槽。
func TestS62StreamTicketUnifiedFormatLengthLimitAndRevokeEpoch(t *testing.T) {
	ctx := context.Background()
	svc := openTestAuthService(t)
	tok, _, err := svc.SetupAdmin(ctx, "FAKE-S62-TICKET-PASS")
	if err != nil {
		t.Fatal(err)
	}

	// 1. 核验单机签发过期时间可按 time.RFC3339 严格解析且与 UTC 一致。
	ticket, expStr, _, err := svc.IssueStreamTicketContext(ctx, "racer_sse", tok)
	if err != nil || ticket == "" {
		t.Fatalf("签发流票据失败: %v", err)
	}
	if _, err := time.Parse(time.RFC3339, expStr); err != nil {
		t.Fatalf("流票据过期时间格式不合法: %q err=%v", expStr, err)
	}

	// 2. 超长伪造票据直接前置拒收（长度 > 128）。
	hugeTicket := "nxt_" + strings.Repeat("a", 500)
	if _, ok, err := svc.ConsumeStreamTicketSessionWithError(ctx, hugeTicket, "racer_sse"); err != nil || ok {
		t.Fatalf("超长伪造流票据必须直接拒收: ok=%v err=%v", ok, err)
	}

	// 3. 验证单机吊销代际防旧票据回填：
	// 用自定义只读驱动拦截 verifySessionHash 查询，模拟查库期间并发注销驱逐内存票据并遇到数据库瞬时故障。
	t2, _, _, err := svc.IssueStreamTicketContext(ctx, "racer_sse", tok)
	if err != nil {
		t.Fatal(err)
	}
	sessHash := core.HashToken(tok)
	drvName := fmt.Sprintf("s62_auth_ticket_evict_err_%d", time.Now().UnixNano())
	sql.Register(drvName, &s62AuthErrDriver{onQuery: func() error {
		svc.evictMemoryTicketsBySessionHash(sessHash, false)
		return errors.New("模拟数据库瞬时故障")
	}})
	errDB, err := sql.Open(drvName, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = errDB.Close() })
	origRead := svc.store.ReadSQL
	svc.store.ReadSQL = errDB
	t.Cleanup(func() { svc.store.ReadSQL = origRead })

	_, valid, consumeErr := svc.ConsumeStreamTicketSessionWithError(ctx, t2, "racer_sse")
	if consumeErr == nil || valid {
		t.Fatalf("期望返回数据库瞬时故障且 valid=false，实际 valid=%v err=%v", valid, consumeErr)
	}
	svc.ticketMu.Lock()
	remaining := len(svc.tickets)
	svc.ticketMu.Unlock()
	if remaining != 0 {
		t.Fatalf("并发注销吊销后，瞬时库错分支不得将旧代际票据回填占槽，实际残留 %d 张", remaining)
	}
}

type s62AuthErrDriver struct{ onQuery func() error }

func (d *s62AuthErrDriver) Open(string) (driver.Conn, error) {
	return &s62AuthErrConn{onQuery: d.onQuery}, nil
}

type s62AuthErrConn struct{ onQuery func() error }

func (c *s62AuthErrConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *s62AuthErrConn) Close() error                        { return nil }
func (c *s62AuthErrConn) Begin() (driver.Tx, error)           { return nil, errors.New("unused") }
func (c *s62AuthErrConn) QueryContext(_ context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	return nil, c.onQuery()
}

var _ = db.DialectSQLite
