package accounts

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
)

func manualSyncHTTP(t *testing.T, svc *Service) func(string, string) *httptest.ResponseRecorder {
	t.Helper()
	authSvc := auth.NewService(svc.store, 24)
	token, _, err := authSvc.SetupAdmin(t.Context(), "FAKE-ADMIN-PASS-TEST-ONLY")
	if err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	RegisterRoutes(humachi.New(r, huma.DefaultConfig("手动同步测试", "test")), svc, authSvc)
	return func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/accounts/"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
}

func TestManualSyncCooldownHTTP(t *testing.T) {
	s, p, id, now := hardwareAccount(t)
	post := manualSyncHTTP(t, s)
	// 建档后的内部同步已经调用一次，不能挡住第一次手动核对。
	if r := post(id+"/sync", ""); r.Code != 200 || p.calls != 2 {
		t.Fatalf("首次手动同步 HTTP %d，读取用量 %d 次", r.Code, p.calls)
	}
	start := *now
	for _, tc := range []struct {
		elapsed time.Duration
		seconds int
	}{{0, 30}, {12500 * time.Millisecond, 18}, {30*time.Second - time.Millisecond, 1}} {
		*now = start.Add(tc.elapsed)
		r := post(id+"/sync", "")
		seconds := strconv.Itoa(tc.seconds)
		if r.Code != 429 || r.Header().Get("Retry-After") != seconds || !strings.Contains(r.Body.String(), seconds+" 秒") || p.calls != 2 {
			t.Fatalf("已过 %s，预期 HTTP 429 并剩 %s 秒，实际 HTTP %d、Retry-After=%q，读取用量 %d 次", tc.elapsed, seconds, r.Code, r.Header().Get("Retry-After"), p.calls)
		}
	}
	if _, err := s.store.SQL.Exec("UPDATE accounts SET inventory_observation='{\"assignments_count\":1}' WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	if res, err := s.ReconcileActiveAccountsOnce(t.Context()); err != nil || res.Succeeded != 1 || p.calls != 3 {
		t.Errorf("手动限频期间后台对账异常，读取 %d 次：%v", p.calls, err)
	}
	if _, err := s.SyncAccount(t.Context(), id, "admin"); err != nil || p.calls != 4 {
		t.Errorf("内部自动同步受手动限频影响：%v", err)
	}
	*now = start.Add(30 * time.Second)
	if r := post(id+"/sync", ""); r.Code != 200 || p.calls != 5 {
		t.Errorf("满 30 秒后应恢复，HTTP %d，读取用量 %d 次", r.Code, p.calls)
	}
}

func TestManualSyncBatchAndFailure(t *testing.T) {
	s, p, id, now := hardwareAccount(t)
	b, err := s.CreateAccount(t.Context(), AccountCreateInput{Alias: "独立账号", Email: "other@sample.invalid", Tier: "free", Role: "compute",
		CredentialsJSON: map[string]any{"access_token": "fixture", "expires_at": now.Add(time.Hour).Format(time.RFC3339)}}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	post := manualSyncHTTP(t, s)
	p.listErr = errors.New("模拟同步失败")
	if r := post(id+"/sync", ""); r.Code != 500 || r.Header().Get("Retry-After") != "30" {
		t.Fatalf("首次同步错误被吞掉，HTTP %d", r.Code)
	}
	p.listErr = nil
	*now = now.Add(5 * time.Second)
	if r := post(id+"/sync", ""); r.Code != 429 || r.Header().Get("Retry-After") != "25" {
		t.Fatalf("同步失败也应限频，实际 HTTP %d", r.Code)
	}
	body, _ := json.Marshal(SyncAllInputBody{AccountIDs: []string{id, b.ID}})
	r := post("sync-all", string(body))
	var batch SyncAllResult
	if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &batch) != nil || batch.Succeeded != 1 || batch.Skipped != 1 || batch.Failed != 0 ||
		len(batch.Items) != 2 || !batch.Items[0].Skipped || !strings.Contains(batch.Items[0].Error, "25 秒") || !batch.Items[1].OK ||
		batch.Items[0].RetryAfterSeconds != 25 || batch.Items[1].RetryAfterSeconds != 30 || p.calls != 3 {
		t.Fatalf("批量应只跳过同一账号，HTTP %d，成功 %d、跳过 %d，读取用量 %d 次", r.Code, batch.Succeeded, batch.Skipped, p.calls)
	}
	if r = post(b.ID+"/sync", ""); r.Code != 429 || r.Header().Get("Retry-After") != "30" || p.calls != 3 {
		t.Errorf("批量同步后单号入口未共享冷却，HTTP %d", r.Code)
	}
}

func TestManualSyncConcurrentHTTP(t *testing.T) {
	s, p, id, _ := hardwareAccount(t)
	post := manualSyncHTTP(t, s)
	const clicks = 5
	codes := make(chan int, clicks)
	for range clicks {
		go func() { codes <- post(id+"/sync", "").Code }()
	}
	counts := map[int]int{}
	for range clicks {
		counts[<-codes]++
	}
	if counts[200] != 1 || counts[429] != clicks-1 || p.calls != 2 {
		t.Fatalf("同时点击应只放行一次，实际 HTTP %v，读取用量 %d 次", counts, p.calls)
	}
}
