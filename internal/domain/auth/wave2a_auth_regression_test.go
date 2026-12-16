// 本文件为波次 2A 认证域三项缺陷的行为回归测试（先红后绿）：
// 1）PostgreSQL 共享防爆破满表并发下禁止自我淘汰计数行绕过 10 次锁定；
// 2）ChangePassword、RevokeOtherSessions 与 DELETE /api/auth/sessions/{prefix} 事务内调用方会话存活复核（TOCTOU 防护）；
// 3）clearSharedLoginFailures 脱离父请求取消信号，防止客户端瞬断导致合法管理员被反锁 5 分钟。
package auth

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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

// TestWave2A_P1_SharedFullTableNeverSelfEvictsOrBypassesLockout 复现并验证满表并发下共享防爆破不会自我淘汰绕过 10 次锁定。
func TestWave2A_P1_SharedFullTableNeverSelfEvictsOrBypassesLockout(t *testing.T) {
	t.Run("确定性满表冷路径不自淘汰", func(t *testing.T) {
		ctx := context.Background()
		svc := openTestAuthService(t)
		svc.store.Dialect = db.DialectPostgres

		nowMS := time.Now().UnixMilli()
		attacker := "203.0.113.188"
		attackerHash := core.HashToken(normalizeLimitKey(attacker))
		masked := MaskClientSource(attacker)

		// 构造关键满表状态：2047 条失败次数均为 2 的其他来源 + 1 条刚入表失败次数为 1 的攻击者本身（共 2048 条）。
		// 该状态与并发突发请求中第 1 条入表后、第 2~N 条依次排队进入 evictAndReserveSharedLimit 时的库表完全一致。
		rows := make([]struct {
			key       string
			attempts  int
			expiresMS int64
		}, 0, loginMaxTrackedKeys)
		rows = append(rows, struct {
			key       string
			attempts  int
			expiresMS int64
		}{
			key:       attacker,
			attempts:  1,
			expiresMS: nowMS + 120_000,
		})
		for i := 0; i < loginMaxTrackedKeys-1; i++ {
			rows = append(rows, struct {
				key       string
				attempts  int
				expiresMS int64
			}{
				key:       fmt.Sprintf("198.18.%d.%d", i/250, i%250+1),
				attempts:  2,
				expiresMS: nowMS + 180_000 + int64(i)*10,
			})
		}
		seedSharedLoginLimitRows(t, svc, rows)

		// 连续 12 次直接进入冷路径：前 9 次应将攻击者从 1 累加至 10，后 3 次必须返回锁定等待秒数而非自淘汰重置为 1。
		var reservedCount, lockedCount int
		for i := 0; i < 12; i++ {
			curNow := time.Now().UnixMilli()
			expMS := curNow + loginWindowDuration.Milliseconds()
			reserved, retrySec, err := svc.evictAndReserveSharedLimit(ctx, attackerHash, masked, curNow, expMS)
			if err != nil {
				t.Fatalf("第 %d 次冷路径预占返回异常: %v", i+1, err)
			}
			if reserved {
				reservedCount++
			} else if retrySec > 0 {
				lockedCount++
			} else {
				t.Fatalf("第 %d 次冷路径既未预占成功也未返回锁定等待秒数", i+1)
			}
		}

		if reservedCount != loginMaxFailures-1 {
			t.Fatalf("满表冷路径发生自我淘汰绕过：预期仅放行 %d 次达到 10 次锁定，实际放行 %d 次（锁定 %d 次）",
				loginMaxFailures-1, reservedCount, lockedCount)
		}
		if lockedCount != 3 {
			t.Fatalf("达到 10 次锁定后后续 3 次冷路径应全部返回锁定等待，实际锁定 %d 次", lockedCount)
		}

		var finalAttempts int
		if err := svc.store.SQL.QueryRowContext(
			ctx,
			"SELECT attempts FROM control_login_limits WHERE source_hash = ?",
			attackerHash,
		).Scan(&finalAttempts); err != nil {
			t.Fatalf("查询攻击者最终计数失败: %v", err)
		}
		if finalAttempts != loginMaxFailures {
			t.Fatalf("攻击者最终失败计数应为 %d，实际 %d", loginMaxFailures, finalAttempts)
		}
		if total := countTableRows(t, svc, "SELECT COUNT(*) FROM control_login_limits"); total != loginMaxTrackedKeys {
			t.Fatalf("满表冷路径处理后总行数应保持 %d，实际 %d", loginMaxTrackedKeys, total)
		}
	})

	t.Run("满表全员高计数下新来源30并发突击严守10次锁定", func(t *testing.T) {
		ctx := context.Background()
		const adminPass = "FAKE-WAVE2A-BURST-PASS-2026-TEST"
		svc := openTestAuthService(t)
		if _, _, err := svc.SetupAdmin(ctx, adminPass); err != nil {
			t.Fatalf("初始化管理员失败: %v", err)
		}
		svc.store.Dialect = db.DialectPostgres

		// 填满 2048 条 attempts=2 的活跃记录，使全新来源首次入表时 attempts=1 成为全表最小计数行。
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
				key:       fmt.Sprintf("198.19.%d.%d", i/250, i%250+1),
				attempts:  2,
				expiresMS: nowMS + 180_000 + int64(i)*10,
			}
		}
		seedSharedLoginLimitRows(t, svc, fill)

		const attacker = "203.0.113.199"
		const concurrency = 30
		var invalidCreds atomic.Int64
		var rateLimited atomic.Int64
		var otherErrs atomic.Int64
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < concurrency; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, _, retrySec, err := svc.Login(ctx, "WRONG-WAVE2A-BURST-FAKE", attacker)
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
			t.Fatalf("满表并发突击出现预期外错误数: %d", otherErrs.Load())
		}
		if got := invalidCreds.Load(); got > int64(loginMaxFailures-1) {
			t.Fatalf("满表并发突击自我淘汰穿透防爆破：口令校验放行 %d 次（上限 %d 次）", got, loginMaxFailures-1)
		}
		if rateLimited.Load() < int64(concurrency-loginMaxFailures+1) {
			t.Fatalf("满表并发突击未及时触发锁定：rateLimited=%d invalidCreds=%d", rateLimited.Load(), invalidCreds.Load())
		}

		var attempts int
		if err := svc.store.SQL.QueryRowContext(
			ctx,
			"SELECT attempts FROM control_login_limits WHERE source_hash = ?",
			core.HashToken(normalizeLimitKey(attacker)),
		).Scan(&attempts); err != nil {
			t.Fatalf("查询并发突击后攻击者计数失败: %v", err)
		}
		if attempts != loginMaxFailures {
			t.Fatalf("并发突击结束后攻击者计数应锁定在 %d，实际 %d", loginMaxFailures, attempts)
		}
		if total := countTableRows(t, svc, "SELECT COUNT(*) FROM control_login_limits"); total > loginMaxTrackedKeys {
			t.Fatalf("共享防爆破表超过上限 %d，实际 %d", loginMaxTrackedKeys, total)
		}
	})

	t.Run("满表淘汰语句排除当前来源本身防自删", func(t *testing.T) {
		ctx := context.Background()
		svc := openTestAuthService(t)
		svc.store.Dialect = db.DialectPostgres

		nowMS := time.Now().UnixMilli()
		selfKey := "203.0.113.201"
		selfHash := core.HashToken(normalizeLimitKey(selfKey))
		otherKey := "198.51.100.202"
		otherHash := core.HashToken(normalizeLimitKey(otherKey))

		// 故意让当前来源 attempts=1（全表最低且最早到期），其他来源 attempts=2；直接执行淘汰 SQL 也绝不得删掉当前来源。
		seedSharedLoginLimitRows(t, svc, []struct {
			key       string
			attempts  int
			expiresMS int64
		}{
			{key: selfKey, attempts: 1, expiresMS: nowMS + 60_000},
			{key: otherKey, attempts: 2, expiresMS: nowMS + 180_000},
		})
		res, err := svc.store.SQL.ExecContext(ctx, sqlSharedEvictUnlockedLimits, loginMaxFailures, selfHash, 1)
		if err != nil {
			t.Fatalf("执行满表淘汰 SQL 失败: %v", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			t.Fatalf("预期淘汰 1 条其他来源记录，实际 %d", n)
		}
		if selfRemain := countTableRows(t, svc, "SELECT COUNT(*) FROM control_login_limits WHERE source_hash = ?", selfHash); selfRemain != 1 {
			t.Fatalf("淘汰语句误删了当前来源自身计数行，残留 %d", selfRemain)
		}
		if otherRemain := countTableRows(t, svc, "SELECT COUNT(*) FROM control_login_limits WHERE source_hash = ?", otherHash); otherRemain != 0 {
			t.Fatalf("预期淘汰其他来源记录，实际仍残留 %d", otherRemain)
		}
	})
}

// attachStaleReadSnapshot 为测试服务注入独立只读库快照，使 MustAuth 仍可见调用方会话有效，
// 而主写库中调用方会话已被吊销或过期，从而零抖动确定性复现鉴权与写事务间的 TOCTOU 竞态窗口。
func attachStaleReadSnapshot(t *testing.T, svc *Service, activeRawTokens ...string) {
	t.Helper()
	ctx := context.Background()
	snapStore, err := db.Open(ctx, filepath.Join(t.TempDir(), "stale_read_snapshot.db"), "")
	if err != nil {
		t.Fatalf("创建只读快照库失败: %v", err)
	}
	t.Cleanup(func() { _ = snapStore.Close() })

	// 同步 admin_auth 行，确保改密等路径中经只读连接读取口令哈希正常命中。
	var hash, salt, updatedAt string
	var usingDefault int
	if err := svc.store.SQL.QueryRowContext(
		ctx,
		`SELECT password_hash, password_salt, using_default_password, updated_at FROM admin_auth WHERE id = 1`,
	).Scan(&hash, &salt, &usingDefault, &updatedAt); err == nil {
		if _, err := snapStore.SQL.ExecContext(
			ctx,
			`INSERT INTO admin_auth (id, password_hash, password_salt, using_default_password, updated_at) VALUES (1, ?, ?, ?, ?)`,
			hash, salt, usingDefault, updatedAt,
		); err != nil {
			t.Fatalf("同步快照库管理员口令行失败: %v", err)
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("读取主库管理员口令行失败: %v", err)
	}

	now := time.Now().UTC()
	createdISO := now.Add(-time.Minute).Format("2006-01-02T15:04:05Z")
	expISO := now.Add(time.Hour).Format("2006-01-02T15:04:05Z")
	for _, raw := range activeRawTokens {
		if _, err := snapStore.SQL.ExecContext(
			ctx,
			`INSERT INTO admin_sessions (token_hash, created_at, expires_at, revoked) VALUES (?, ?, ?, 0)`,
			core.HashToken(raw), createdISO, expISO,
		); err != nil {
			t.Fatalf("写入快照库会话失败: %v", err)
		}
	}

	origRead := svc.store.ReadSQL
	svc.store.ReadSQL = snapStore.SQL
	t.Cleanup(func() {
		svc.store.ReadSQL = origRead
	})
}

// TestWave2A_P1_CallerSessionLivenessTOCTOU 验证改密与会话吊销事务内复核调用方会话存活，阻断已吊销或过期会话反杀正常会话。
func TestWave2A_P1_CallerSessionLivenessTOCTOU(t *testing.T) {
	t.Run("改密事务内复核已吊销与已过期调用方会话并回滚返401", func(t *testing.T) {
		ctx := context.Background()
		const oldPass = "FAKE-WAVE2A-OLD-PASS-2026"
		const newPass = "FAKE-WAVE2A-NEW-PASS-2026"

		for _, tc := range []struct {
			name        string
			invalidate  func(t *testing.T, svc *Service, tokA string)
		}{
			{
				name: "调用方会话已被吊销",
				invalidate: func(t *testing.T, svc *Service, tokA string) {
					if _, err := svc.store.SQL.ExecContext(ctx, `UPDATE admin_sessions SET revoked = 1, revoked_at = ? WHERE token_hash = ?`,
						core.UTCNowISO(), core.HashToken(tokA)); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name: "调用方会话已自然过期",
				invalidate: func(t *testing.T, svc *Service, tokA string) {
					expiredISO := time.Now().UTC().Add(-time.Minute).Format("2006-01-02T15:04:05Z")
					if _, err := svc.store.SQL.ExecContext(ctx, `UPDATE admin_sessions SET expires_at = ? WHERE token_hash = ?`,
						expiredISO, core.HashToken(tokA)); err != nil {
						t.Fatal(err)
					}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				svc := openTestAuthService(t)
				tokA, _, err := svc.SetupAdmin(ctx, oldPass)
				if err != nil {
					t.Fatal(err)
				}
				tokB, _, _, err := svc.Login(ctx, oldPass, "203.0.113.10")
				if err != nil {
					t.Fatal(err)
				}

				var hookCalled atomic.Int64
				svc.SetSessionRevokedHook(func(string, bool) {
					hookCalled.Add(1)
				})

				// 在主写库使设备 A 失效，但只读快照仍视为有效以精准触发 MustAuth -> ChangePassword 之间的 TOCTOU 窗口。
				tc.invalidate(t, svc, tokA)
				attachStaleReadSnapshot(t, svc, tokA, tokB)

				router := chi.NewRouter()
				RegisterRoutes(humachi.New(router, huma.DefaultConfig("改密TOCTOU测试", "1")), svc, ReadinessProvider{StartedAt: time.Now()})

				rawBody, _ := json.Marshal(map[string]string{
					"current_password": oldPass,
					"new_password":     newPass,
				})
				req := httptest.NewRequest(http.MethodPost, "/api/auth/change-password", bytes.NewReader(rawBody))
				req = req.WithContext(WithClientSource(req.Context(), "203.0.113.11"))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+tokA)
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)

				if rec.Code != http.StatusUnauthorized {
					t.Fatalf("失效调用方在 TOCTOU 窗口改密必须返回 401，实际 %d body=%s", rec.Code, rec.Body.String())
				}
				if hookCalled.Load() != 0 {
					t.Fatalf("改密回滚后绝不得触发长连接吊销回调，实际触发 %d 次", hookCalled.Load())
				}

				// 验证主写库：设备 B 必须存活、口令必须未变、限流预占已归还、未写入成功改密审计。
				svc.store.ReadSQL = nil
				if ok, vErr := svc.VerifySession(ctx, tokB); vErr != nil || !ok {
					t.Fatalf("改密回滚后合法设备 B 会话遭到误杀: ok=%v err=%v", ok, vErr)
				}
				if _, _, _, lErr := svc.Login(ctx, oldPass, "203.0.113.12"); lErr != nil {
					t.Fatalf("改密回滚后原口令应仍可登录，实际报错: %v", lErr)
				}
				if _, _, _, lErr := svc.Login(ctx, newPass, "203.0.113.13"); !errors.Is(lErr, ErrInvalidCredentials) {
					t.Fatalf("改密回滚后新口令不应生效，实际报错: %v", lErr)
				}
				if snap := svc.LockoutsSnapshot(); len(snap) != 1 || snap[0].MaskedSource != "203.0.113.*" || snap[0].FailedAttempts != 1 {
					// 仅有上面 203.0.113.13 试新口令产生的 1 次失败，203.0.113.11 的改密预占必须已归还。
					t.Fatalf("改密返回 ErrUnauthorized 后未归还来源 203.0.113.11 的限流预占: %+v", snap)
				}
				if auditCnt := countTableRows(t, svc, `SELECT COUNT(*) FROM audit_logs WHERE action = 'auth.password_changed'`); auditCnt != 0 {
					t.Fatalf("改密回滚后不应写入改密成功审计，实际 %d 条", auditCnt)
				}
			})
		}
	})

	t.Run("RevokeOtherSessions事务内复核调用方并防止双向互踢归零", func(t *testing.T) {
		ctx := context.Background()
		const pass = "FAKE-WAVE2A-REVOKE-OTHERS-2026"
		svc := openTestAuthService(t)
		tokA, _, err := svc.SetupAdmin(ctx, pass)
		if err != nil {
			t.Fatal(err)
		}
		tokB, _, _, err := svc.Login(ctx, pass, "203.0.113.21")
		if err != nil {
			t.Fatal(err)
		}

		// 空令牌必须直接拒绝，绝不得把全库活跃会话一锅端清空。
		if n, err := svc.RevokeOtherSessions(ctx, "   "); !errors.Is(err, ErrUnauthorized) || n != 0 {
			t.Fatalf("空令牌调用 RevokeOtherSessions 应返 ErrUnauthorized，实际 n=%d err=%v", n, err)
		}

		// 吊销设备 A 后，经只读快照模拟 TOCTOU 调 POST /api/auth/sessions/revoke-others，必须返 401 且保留设备 B。
		if _, err := svc.store.SQL.ExecContext(ctx, `UPDATE admin_sessions SET revoked = 1, revoked_at = ? WHERE token_hash = ?`,
			core.UTCNowISO(), core.HashToken(tokA)); err != nil {
			t.Fatal(err)
		}
		attachStaleReadSnapshot(t, svc, tokA, tokB)

		router := chi.NewRouter()
		RegisterRoutes(humachi.New(router, huma.DefaultConfig("踢出他端TOCTOU测试", "1")), svc, ReadinessProvider{StartedAt: time.Now()})

		req := httptest.NewRequest(http.MethodPost, "/api/auth/sessions/revoke-others", nil)
		req.Header.Set("Authorization", "Bearer "+tokA)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("已吊销调用方在 TOCTOU 窗口调用 revoke-others 必须返 401，实际 %d body=%s", rec.Code, rec.Body.String())
		}

		svc.store.ReadSQL = nil
		if ok, vErr := svc.VerifySession(ctx, tokB); vErr != nil || !ok {
			t.Fatalf("已吊销设备 A 反杀了正常设备 B: ok=%v err=%v", ok, vErr)
		}

		// 并发双向互踢：两台活跃设备并发执行 RevokeOtherSessions，必须恰好 1 胜 1 败且至少 1 台存活，严禁活跃会话归零。
		tokC, _, _, err := svc.Login(ctx, pass, "203.0.113.22")
		if err != nil {
			t.Fatal(err)
		}
		var errB, errC error
		var cntB, cntC int64
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			cntB, errB = svc.RevokeOtherSessions(ctx, tokB)
		}()
		go func() {
			defer wg.Done()
			<-start
			cntC, errC = svc.RevokeOtherSessions(ctx, tokC)
		}()
		close(start)
		wg.Wait()

		okCount := 0
		unauthCount := 0
		for _, rErr := range []error{errB, errC} {
			if rErr == nil {
				okCount++
			} else if errors.Is(rErr, ErrUnauthorized) {
				unauthCount++
			} else {
				t.Fatalf("并发互踢出现预期外错误: %v", rErr)
			}
		}
		if okCount != 1 || unauthCount != 1 {
			t.Fatalf("并发互踢应恰好 1 胜 1 败（ErrUnauthorized），实际 ok=%d unauth=%d cntB=%d errB=%v cntC=%d errC=%v",
				okCount, unauthCount, cntB, errB, cntC, errC)
		}
		activeSessions, err := svc.ListSessions(ctx, tokB)
		if err != nil || len(activeSessions) != 1 {
			t.Fatalf("并发互踢后必须保留唯一胜出活跃会话（严禁归零），实际剩余 %d 条 err=%v", len(activeSessions), err)
		}
	})

	t.Run("DELETE按前缀吊销会话事务内复核调用方并返401", func(t *testing.T) {
		ctx := context.Background()
		const pass = "FAKE-WAVE2A-DELETE-PREFIX-2026"
		svc := openTestAuthService(t)
		tokA, _, err := svc.SetupAdmin(ctx, pass)
		if err != nil {
			t.Fatal(err)
		}
		tokB, _, _, err := svc.Login(ctx, pass, "203.0.113.31")
		if err != nil {
			t.Fatal(err)
		}
		prefixB := core.HashToken(tokB)[:12]

		// 主写库吊销设备 A，但只读快照仍视为有效以精准触发 MustAuth -> DELETE 之间的 TOCTOU 窗口。
		if _, err := svc.store.SQL.ExecContext(ctx, `UPDATE admin_sessions SET revoked = 1, revoked_at = ? WHERE token_hash = ?`,
			core.UTCNowISO(), core.HashToken(tokA)); err != nil {
			t.Fatal(err)
		}
		attachStaleReadSnapshot(t, svc, tokA, tokB)

		router := chi.NewRouter()
		RegisterRoutes(humachi.New(router, huma.DefaultConfig("按前缀踢出TOCTOU测试", "1")), svc, ReadinessProvider{StartedAt: time.Now()})

		req := httptest.NewRequest(http.MethodDelete, "/api/auth/sessions/"+prefixB, nil)
		req.Header.Set("Authorization", "Bearer "+tokA)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("已吊销调用方在 TOCTOU 窗口按前缀吊销他端会话必须返 401，实际 %d body=%s", rec.Code, rec.Body.String())
		}

		svc.store.ReadSQL = nil
		if ok, vErr := svc.VerifySession(ctx, tokB); vErr != nil || !ok {
			t.Fatalf("已吊销设备 A 通过按前缀接口反杀了正常设备 B: ok=%v err=%v", ok, vErr)
		}
		if auditCnt := countTableRows(t, svc, `SELECT COUNT(*) FROM audit_logs WHERE action = 'auth.session_revoked'`); auditCnt != 0 {
			t.Fatalf("按前缀吊销因调用方失效回滚后不应写入成功审计，实际 %d 条", auditCnt)
		}
	})

	t.Run("RevokeSessionByPrefixWithCaller过期空令牌双向互踢与共享票据回滚保护", func(t *testing.T) {
		ctx := context.Background()
		const pass = "FAKE-WAVE2A-PREFIX-RACE-2026"
		svc := openTestAuthService(t)
		tokA, _, err := svc.SetupAdmin(ctx, pass)
		if err != nil {
			t.Fatal(err)
		}
		tokB, _, _, err := svc.Login(ctx, pass, "203.0.113.41")
		if err != nil {
			t.Fatal(err)
		}
		tokExpired, _, _, err := svc.Login(ctx, pass, "203.0.113.42")
		if err != nil {
			t.Fatal(err)
		}
		svc.store.Dialect = db.DialectPostgres

		// 为设备 B 签发共享流票据，验证失效调用方回滚时不会误删设备 B 的共享流票据。
		ticketB, _, _, err := svc.IssueStreamTicketContext(ctx, "racer_sse", tokB)
		if err != nil {
			t.Fatal(err)
		}
		prefixA := core.HashToken(tokA)[:12]
		prefixB := core.HashToken(tokB)[:12]

		// 空调用方令牌必须被拒绝。
		if n, rErr := svc.RevokeSessionByPrefixWithCaller(ctx, "", prefixB); !errors.Is(rErr, ErrUnauthorized) || n != 0 {
			t.Fatalf("空调用方令牌应返 ErrUnauthorized，实际 n=%d err=%v", n, rErr)
		}
		// 已过期调用方令牌必须被拒绝且不误删设备 B 与其流票据。
		pastISO := time.Now().UTC().Add(-time.Minute).Format("2006-01-02T15:04:05Z")
		if _, err := svc.store.SQL.ExecContext(ctx, `UPDATE admin_sessions SET expires_at = ? WHERE token_hash = ?`,
			pastISO, core.HashToken(tokExpired)); err != nil {
			t.Fatal(err)
		}
		if n, rErr := svc.RevokeSessionByPrefixWithCaller(ctx, tokExpired, prefixB); !errors.Is(rErr, ErrUnauthorized) || n != 0 {
			t.Fatalf("已过期调用方应返 ErrUnauthorized，实际 n=%d err=%v", n, rErr)
		}
		// 共享模式下失效调用方改密也必须回滚，不得清空设备 B 的共享流票据。
		if cErr := svc.ChangePassword(WithClientSource(ctx, "203.0.113.43"), pass, "FAKE-WAVE2A-NEW-PG-2026", tokExpired); !errors.Is(cErr, ErrUnauthorized) {
			t.Fatalf("共享模式下过期调用方改密应返 ErrUnauthorized，实际 %v", cErr)
		}
		if got := countTableRows(t, svc, `SELECT COUNT(*) FROM control_stream_tickets WHERE session_hash = ?`, core.HashToken(tokB)); got != 1 {
			t.Fatalf("失效调用方操作回滚后不应删除设备 B 的共享流票据，实际剩余 %d", got)
		}

		// 并发互相按前缀踢出：A 踢 B 与 B 踢 A 并发执行，必须恰好 1 胜 1 败且保留 1 台存活会话。
		var errA, errB error
		var cntA, cntB int64
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			cntA, errA = svc.RevokeSessionByPrefixWithCaller(ctx, tokA, prefixB)
		}()
		go func() {
			defer wg.Done()
			<-start
			cntB, errB = svc.RevokeSessionByPrefixWithCaller(ctx, tokB, prefixA)
		}()
		close(start)
		wg.Wait()

		okCount := 0
		unauthCount := 0
		for _, rErr := range []error{errA, errB} {
			if rErr == nil {
				okCount++
			} else if errors.Is(rErr, ErrUnauthorized) {
				unauthCount++
			} else {
				t.Fatalf("按前缀并发互踢出现预期外错误: %v", rErr)
			}
		}
		if okCount != 1 || unauthCount != 1 {
			t.Fatalf("按前缀并发互踢应恰好 1 胜 1 败，实际 ok=%d unauth=%d cntA=%d errA=%v cntB=%d errB=%v",
				okCount, unauthCount, cntA, errA, cntB, errB)
		}
		activeSessions, err := svc.ListSessions(ctx, tokA)
		if err != nil || len(activeSessions) != 1 {
			t.Fatalf("按前缀并发互踢后必须保留唯一胜出会话，实际剩余 %d 条 err=%v", len(activeSessions), err)
		}
		// 若设备 B 胜出则其票据仍可消费；若设备 A 胜出则设备 B 票据必须已同步删除。
		if errB == nil {
			if !svc.ConsumeStreamTicket(ctx, ticketB, "racer_sse") {
				t.Fatal("胜出设备 B 的共享流票据应可正常消费")
			}
		} else {
			if svc.ConsumeStreamTicket(ctx, ticketB, "racer_sse") {
				t.Fatal("被踢出设备 B 的共享流票据不应再可消费")
			}
		}
	})
}

// TestWave2A_P2_ClearSharedLoginFailuresSurvivesCanceledRequestContext 验证客户端瞬断触发上下文取消时，
// clearSharedLoginFailures 仍能脱离父取消信号清空共享防爆破记录，绝不将合法管理员反锁 5 分钟。
func TestWave2A_P2_ClearSharedLoginFailuresSurvivesCanceledRequestContext(t *testing.T) {
	ctx := context.Background()
	const adminPass = "FAKE-WAVE2A-CLEAR-CANCEL-2026"
	svc := openTestAuthService(t)
	if _, _, err := svc.SetupAdmin(ctx, adminPass); err != nil {
		t.Fatalf("初始化管理员失败: %v", err)
	}
	svc.store.Dialect = db.DialectPostgres

	const adminSource = "203.0.113.66"
	// 累计 9 次失败后，第 10 次预占将 attempts 推升至 10（立即进入 5 分钟锁定窗口）。
	for i := 0; i < loginMaxFailures-1; i++ {
		if _, _, _, err := svc.Login(ctx, "WRONG-WAVE2A-CANCEL-FAKE", adminSource); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("第 %d 次预置失败结果异常: %v", i+1, err)
		}
	}
	if retry, err := svc.reserveLoginAttemptCtx(ctx, adminSource); err != nil || retry != 0 {
		t.Fatalf("第 10 次预占应成功推升计数至 10: retry=%d err=%v", retry, err)
	}
	if retry := svc.CheckRateLimit(adminSource); retry <= 0 {
		t.Fatalf("第 10 次预占后该来源应处于活跃锁定窗口，实际 retry=%d", retry)
	}

	// 模拟登录/改密提交成功瞬间客户端断连导致请求 ctx 已被取消。
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := svc.clearSharedLoginFailures(canceledCtx, adminSource); err != nil {
		t.Fatalf("父请求上下文取消时 clearSharedLoginFailures 不应失败，实际报错: %v", err)
	}
	if retry := svc.CheckRateLimit(adminSource); retry != 0 {
		t.Fatalf("清零后该合法管理员来源仍残留锁定状态（被反锁 5 分钟）: retry=%d", retry)
	}
	if remaining := countTableRows(t, svc, "SELECT COUNT(*) FROM control_login_limits WHERE source_hash = ?", core.HashToken(normalizeLimitKey(adminSource))); remaining != 0 {
		t.Fatalf("共享防爆破表中仍残留 %d 条未清除记录", remaining)
	}

	// 管理员重试正确登录必须立即成功。
	if tok, _, retrySec, err := svc.Login(ctx, adminPass, adminSource); err != nil || retrySec != 0 || tok == "" {
		t.Fatalf("客户端瞬断恢复后合法管理员重试登录失败: retry=%d err=%v", retrySec, err)
	}

	// 额外验证传入 nil 上下文时不会空指针异常。
	if err := svc.clearSharedLoginFailures(nil, adminSource); err != nil {
		t.Fatalf("传入 nil 上下文调用 clearSharedLoginFailures 失败: %v", err)
	}

	// 验证新增及修改后的 PostgreSQL 语句满足占位符转换与方言兼容性。
	if !strings.Contains(sqlSharedEvictUnlockedLimitsPG, "source_hash <> ?") ||
		!strings.Contains(sqlSharedEvictUnlockedLimits, "source_hash <> ?") {
		t.Fatalf("共享满表淘汰 SQL 缺少防自我淘汰条件 source_hash <> ?")
	}
	for _, q := range []string{
		sqlSharedEvictUnlockedLimitsPG,
		sqlVerifyCallerSessionPGUpdate,
		sqlVerifyCallerSessionPGShare,
		`UPDATE admin_sessions SET revoked = 1, revoked_at=? WHERE revoked = 0 AND expires_at > ? AND token_hash LIKE ? AND token_hash <> ? RETURNING token_hash`,
	} {
		rebound := db.RebindQuery(db.DialectPostgres, q)
		if err := db.ValidateDialectCompatibility(db.DialectPostgres, rebound); err != nil {
			t.Fatalf("新增/修改 SQL 未通过 PostgreSQL 方言兼容校验: err=%v sql=%s", err, rebound)
		}
		if strings.Contains(rebound, "?") {
			t.Fatalf("PostgreSQL 占位符转换后残留问号: %s", rebound)
		}
	}
}
