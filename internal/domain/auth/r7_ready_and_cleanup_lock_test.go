// 本文件验证第 7 轮管理员会话定时清理分布式锁互斥与就绪探针 Redis 验活 503 诚实报错。
package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestScheduledSessionCleanupRespectsDistLock(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "auth_lock.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer store.Close()

	memBus := bus.NewMemoryBus()
	defer memBus.Close()

	svc := NewService(store, 24)
	svc.SetDistLock(memBus)

	past := time.Now().UTC().Add(-2 * time.Hour).Format("2006-01-02T15:04:05Z")
	_, err = store.SQL.ExecContext(ctx, `INSERT INTO admin_sessions (token_hash, created_at, expires_at, revoked) VALUES ('expired-hash-001', ?, ?, 0)`, past, past)
	if err != nil {
		t.Fatalf("写入过期会话失败: %v", err)
	}

	// 1. 预占分布式锁时必须跳过本轮清理，过期行保留原样。
	release, ok, err := memBus.TryLock(ctx, "auth:session_cleanup", time.Minute)
	if err != nil || !ok {
		t.Fatalf("预占锁失败: ok=%v err=%v", ok, err)
	}
	affected, ran, err := svc.runScheduledSessionCleanupOnce(ctx)
	if err != nil || ran || affected != 0 {
		t.Fatalf("锁被占用时应跳过清理: ran=%v affected=%d err=%v", ran, affected, err)
	}

	// 2. 释放锁后正常执行并清理掉过期会话。
	release()
	affected, ran, err = svc.runScheduledSessionCleanupOnce(ctx)
	if err != nil || !ran || affected != 1 {
		t.Fatalf("锁释放后应清理 1 条过期会话: ran=%v affected=%d err=%v", ran, affected, err)
	}
}

func TestReadyEndpointReportsRedisPingHealthAndFailure503(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "auth_ready.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer store.Close()

	svc := NewService(store, 24)
	var pingErr error
	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("测试", "2.0.0"))
	RegisterRoutes(api, svc, ReadinessProvider{
		StartedAt: time.Now(),
		Settings:  core.Settings{Role: core.RoleControl, Mode: core.ModeLive, RedisURL: "redis://127.0.0.1:6379/0"},
		Store:     store,
		BusKind:   "redis",
		BusPing:   func(context.Context) error { return pingErr },
	})

	// 1. Redis 健康时 /api/ready 返回 200 且 checks 包含 "redis":"ok"。
	recOK := httptest.NewRecorder()
	r.ServeHTTP(recOK, httptest.NewRequest(http.MethodGet, "/api/ready", nil))
	if recOK.Code != http.StatusOK || !strings.Contains(recOK.Body.String(), `"redis":"ok"`) {
		t.Fatalf("Redis 正常时 /api/ready 应返 200 含 redis:ok，实际 code=%d body=%s", recOK.Code, recOK.Body.String())
	}

	// 2. Redis 失联时 /api/ready 必须诚实返 503 并提示 Redis 异常。
	pingErr = errors.New("connection refused")
	recFail := httptest.NewRecorder()
	r.ServeHTTP(recFail, httptest.NewRequest(http.MethodGet, "/api/ready", nil))
	if recFail.Code != http.StatusServiceUnavailable || !strings.Contains(recFail.Body.String(), "Redis") {
		t.Fatalf("Redis 失联时 /api/ready 应返 503 且注明 Redis 异常，实际 code=%d body=%s", recFail.Code, recFail.Body.String())
	}
}
