package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func healthPanel(started time.Time, store *db.Store) http.Handler {
	router := chi.NewRouter()
	RegisterRoutes(humachi.New(router, huma.DefaultConfig("实例检测", "1")), nil, ReadinessProvider{
		StartedAt: started, Store: store, Settings: core.Settings{Mode: core.ModeLive, Role: core.RoleControl},
	})
	return router
}

func readHealthPanel(t *testing.T, ctx context.Context, h http.Handler) (string, string) {
	t.Helper()
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/health", nil))
	var info struct {
		Instance string `json:"instance_id"`
		Mode     string `json:"mode"`
	}
	if resp.Code != http.StatusOK || json.Unmarshal(resp.Body.Bytes(), &info) != nil {
		t.Fatalf("无法读取实例健康状态，HTTP %d", resp.Code)
	}
	return info.Instance, info.Mode
}

func TestHealthDistinguishesPanelsStartedTogether(t *testing.T) {
	start := time.Now()
	first, second := healthPanel(start, nil), healthPanel(start, nil)
	a, _ := readHealthPanel(t, t.Context(), first)
	again, _ := readHealthPanel(t, t.Context(), first)
	b, _ := readHealthPanel(t, t.Context(), second)
	if a == "" || b == "" || a != again || a == b {
		t.Fatal("同一面板的健康编号须稳定，独立启动的面板须可区别")
	}
}

func TestHealthReadsCommittedModeWhileWriterIsBusy(t *testing.T) {
	store, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "health.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.SQL.Exec(`INSERT INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"simulation"','')
		ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json`); err != nil {
		t.Fatal(err)
	}
	tx, err := store.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE system_settings SET value_json='"live"' WHERE key='runtime_mode'`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, mode := readHealthPanel(t, ctx, healthPanel(time.Now(), store))
	if ctx.Err() != nil || mode != "simulation" {
		t.Fatalf("写连接忙时健康探针应及时返回已提交的演练模式，实际 %q，错误 %v", mode, ctx.Err())
	}
}
