// 本文件验证阶段二认证与会话治理修复：失败登录写审计、一键清除防爆破锁定、按脱敏前缀踢单会话（含自踢 409 与防通配符注入 400）及旧会话清理。
package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestPhase2FailedLoginAuditClearLockoutsSessionRevokeAndCleanup(t *testing.T) {
	ctx := context.Background()
	svc := openTestAuthService(t)
	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("认证阶段二测试", "2.0.0"))
	RegisterRoutes(api, svc, ReadinessProvider{StartedAt: time.Now()})

	doJSON := func(method, path string, body any, token string) *httptest.ResponseRecorder {
		t.Helper()
		var buf *bytes.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			buf = bytes.NewReader(raw)
		} else {
			buf = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, buf)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	tok1, _, err := svc.SetupAdmin(ctx, "FAKE-AUTH-PHASE2-PASS-01")
	if err != nil {
		t.Fatalf("初始化口令失败: %v", err)
	}
	tok2, _, _, err := svc.Login(ctx, "FAKE-AUTH-PHASE2-PASS-01", "203.0.113.20")
	if err != nil {
		t.Fatalf("第二设备登录失败: %v", err)
	}

	// 1. 触发错误密码登录：必须写入 audit_logs(action='auth.login_failed') 且 5 次后锁定
	for i := 0; i < loginMaxFailures; i++ {
		_, _, _, _ = svc.Login(ctx, "WRONG-PASS-FAKE", "198.51.100.55")
	}
	var failedAuditCnt int
	if err := svc.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE action = 'auth.login_failed'`).Scan(&failedAuditCnt); err != nil {
		t.Fatalf("查询失败登录审计失败: %v", err)
	}
	if failedAuditCnt < loginMaxFailures {
		t.Fatalf("失败登录未落库审计日志，预期 >=%d 实际 %d", loginMaxFailures, failedAuditCnt)
	}

	// 2. 一键清除全部防爆破锁定记录
	clearRec := doJSON(http.MethodPost, "/api/auth/lockouts/clear", nil, tok1)
	if clearRec.Code != http.StatusOK {
		t.Fatalf("清除防爆破锁定失败: %d %s", clearRec.Code, clearRec.Body.String())
	}
	var clearOut struct {
		OK             bool `json:"ok"`
		ClearedSources int  `json:"cleared_sources"`
	}
	_ = json.Unmarshal(clearRec.Body.Bytes(), &clearOut)
	if !clearOut.OK || clearOut.ClearedSources < 1 {
		t.Fatalf("清除防爆破锁定回执异常: %+v", clearOut)
	}
	if len(svc.LockoutsSnapshot()) != 0 {
		t.Fatal("清除锁定后 LockoutsSnapshot 仍非空")
	}

	// 3. 按脱敏前缀踢单会话：踢自己必须返 409、传非法通配符前缀必须返 400、踢不存在会话返 404、踢他端会话成功 200
	tok1Prefix := core.HashToken(tok1)[:12]
	tok2Prefix := core.HashToken(tok2)[:12]

	selfKick := doJSON(http.MethodDelete, "/api/auth/sessions/"+tok1Prefix, nil, tok1)
	if selfKick.Code != http.StatusConflict {
		t.Fatalf("尝试踢出当前会话应返 409，实际 %d %s", selfKick.Code, selfKick.Body.String())
	}

	badWildcard := doJSON(http.MethodDelete, "/api/auth/sessions/abcd%25123456", nil, tok1)
	if badWildcard.Code != http.StatusBadRequest {
		t.Fatalf("含通配符/非十六进制前缀应返 400 防注入，实际 %d %s", badWildcard.Code, badWildcard.Body.String())
	}

	missingKick := doJSON(http.MethodDelete, "/api/auth/sessions/deadbeef0000", nil, tok1)
	if missingKick.Code != http.StatusNotFound {
		t.Fatalf("不存在会话前缀应返 404，实际 %d %s", missingKick.Code, missingKick.Body.String())
	}

	peerKick := doJSON(http.MethodDelete, "/api/auth/sessions/"+tok2Prefix, nil, tok1)
	if peerKick.Code != http.StatusOK {
		t.Fatalf("吊销他端会话失败: %d %s", peerKick.Code, peerKick.Body.String())
	}
	if ok, _ := svc.VerifySession(ctx, tok2); ok {
		t.Fatal("已被按前缀吊销的 tok2 不应再通过校验")
	}
	if ok, _ := svc.VerifySession(ctx, tok1); !ok {
		t.Fatal("吊销他端会话不应误伤当前会话 tok1")
	}

	// 4. 清理超过 24 小时已过期/已吊销的历史旧会话，保留活跃会话
	staleTime := time.Now().UTC().Add(-48 * time.Hour).Format("2006-01-02T15:04:05Z")
	_, _ = svc.store.SQL.ExecContext(ctx, `
		INSERT INTO admin_sessions (token_hash, created_at, expires_at, revoked)
		VALUES ('000000000000000000000000000000000000000000000000000000000000stale', ?, ?, 1)`,
		staleTime, staleTime)
	cleaned, err := svc.CleanupStaleSessions(ctx)
	if err != nil || cleaned < 1 {
		t.Fatalf("清理超 24 小时历史旧会话失败: cleaned=%d err=%v", cleaned, err)
	}
	if ok, _ := svc.VerifySession(ctx, tok1); !ok {
		t.Fatal("清理旧会话误删了当前有效会话")
	}

	// 5. 第 1 轮加严验证：7 天保留期策略（清理已自然过期 + 已吊销超 7 天；保留近 7 天吊销留痕及有效会话）与后台协程优雅退出
	now := time.Now().UTC()
	recentRevokedAt := now.Add(-2 * 24 * time.Hour).Format("2006-01-02T15:04:05Z")
	oldRevokedAt := now.Add(-9 * 24 * time.Hour).Format("2006-01-02T15:04:05Z")
	expiredAt := now.Add(-1 * time.Hour).Format("2006-01-02T15:04:05Z")
	futureAt := now.Add(24 * time.Hour).Format("2006-01-02T15:04:05Z")
	_, _ = svc.store.SQL.ExecContext(ctx, `
		INSERT INTO admin_sessions (token_hash, created_at, expires_at, revoked) VALUES
		('aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa0001', ?, ?, 0),
		('aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa0002', ?, ?, 1),
		('aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa0003', ?, ?, 1)`,
		recentRevokedAt, expiredAt,
		recentRevokedAt, futureAt,
		oldRevokedAt, futureAt,
	)

	workerCtx, cancelWorker := context.WithCancel(ctx)
	doneCh := make(chan struct{})
	go func() {
		svc.StartSessionCleanupWorker(workerCtx, 10*time.Millisecond)
		close(doneCh)
	}()
	time.Sleep(40 * time.Millisecond)
	cancelWorker()
	select {
	case <-doneCh:
	case <-time.After(time.Second):
		t.Fatal("后台会话清理协程收到取消信号后未优雅退出")
	}

	countHash := func(h string) int {
		var c int
		_ = svc.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM admin_sessions WHERE token_hash = ?`, h).Scan(&c)
		return c
	}
	if countHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa0001") != 0 {
		t.Fatal("已自然过期的会话未被后台协程清理")
	}
	if countHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa0002") != 1 {
		t.Fatal("近 7 天内已吊销会话应保留审计窗口，不应被过早删除")
	}
	if countHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa0003") != 0 {
		t.Fatal("已吊销超过 7 天的旧会话未被后台协程清理")
	}
	if ok, _ := svc.VerifySession(ctx, tok1); !ok {
		t.Fatal("后台清理协程误删了活跃有效会话")
	}
}
