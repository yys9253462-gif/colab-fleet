package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func gatewayJobRequest(t *testing.T, router http.Handler, method, path, key string, payload any) *httptest.ResponseRecorder {
	t.Helper()
	var b []byte
	if payload != nil {
		var err error
		b, err = json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
	}
	r := httptest.NewRequest(method, path, bytes.NewReader(b))
	r.Header.Set("Authorization", "Bearer "+key)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	return w
}

func gatewayJobDecode(t *testing.T, w *httptest.ResponseRecorder) ImageJobSnapshot {
	t.Helper()
	var snap ImageJobSnapshot
	if err := json.Unmarshal(w.Body.Bytes(), &snap); err != nil {
		t.Fatal(err, w.Body.String())
	}
	return snap
}

func gatewayJobWait(t *testing.T, router http.Handler, key, id string) ImageJobSnapshot {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		w := gatewayJobRequest(t, router, http.MethodGet, "/v1/images/jobs/"+id, key, nil)
		if w.Code != 200 {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		snap := gatewayJobDecode(t, w)
		if imageJobTerminalStatus(snap.Status) {
			return snap
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("image job not terminal")
	return ImageJobSnapshot{}
}

func addGatewayFixtureDeployment(t *testing.T, s *Service, id, model, url string) {
	t.Helper()
	now := core.UTCNowISO()
	_, err := s.store.SQL.Exec(`INSERT INTO pool_nodes(id,name,source_type,account_id,gpu_type,vram_total_gb,vram_used_gb,disk_total_gb,disk_used_gb,gpu_util_percent,cu_per_hour,status,endpoint_url,mode,verified_stopped,last_heartbeat_at,created_at,updated_at)
        VALUES(?,?,'colab','acc-s71','L4-24GB',22,0,100,0,0,1,'running',?,'live',0,?,?,?)`, "node-"+id, id, url, now, now, now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.store.SQL.Exec(`INSERT INTO recipe_deployments(id,recipe_id,recipe_name,node_id,node_name,status,model_name,gateway_base_url,gateway_endpoint_url,gateway_protocol,runtime_tuning_json,mode,created_at)
        VALUES(?,'rcp-s71',?, ?,?,'running',?,?,?,'openai-image','{}','live',?)`, "dep-"+id, model, "node-"+id, id, model, url, url, now)
	if err != nil {
		t.Fatal(err)
	}
}

func TestGatewayImageAuthCacheAndReceiptsRegression(t *testing.T) {
	var hits atomic.Int32
	var seenMu sync.Mutex
	var models []string
	img := base64.StdEncoding.EncodeToString(testTinyPNG)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		model, _ := payload["model"].(string)
		style, _ := payload["style"].(string)
		seenMu.Lock()
		models = append(models, model)
		seenMu.Unlock()
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"b64_json": img, "revised_prompt": model + ":" + style}}})
	}))
	defer up.Close()
	svc, router, _ := setupS71GatewayMux(t, up.URL, "orgA/model", "openai-image")
	addGatewayFixtureDeployment(t, svc, "short", "model", up.URL)
	addGatewayFixtureDeployment(t, svc, "orgB", "orgB/model", up.URL)
	mkKey := func(model string, rpm int) GatewayKeyCreateResult {
		k, err := svc.CreateKey(context.Background(), GatewayKeyCreateInput{Name: model, Scopes: []string{"images"}, AllowedModels: []string{model}, RateLimitRPM: rpm})
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	a := mkKey("orgA/model", 100)
	b := mkKey("orgB/model", 100)
	c := mkKey("orgA/model", 1)
	input := map[string]any{"model": "model", "prompt": "synthetic", "seed": 12, "style": "A", "response_format": "b64_json"}
	first := gatewayJobRequest(t, router, http.MethodPost, "/v1/images/generations", a.RawKey, input)
	if first.Code != 200 || !strings.Contains(first.Body.String(), "orgA/model:A") || first.Header().Get("X-Nexus-Cache") != "MISS" {
		t.Fatalf("A=%s %v", first.Body.String(), first.Header())
	}
	second := gatewayJobRequest(t, router, http.MethodPost, "/v1/images/generations", b.RawKey, input)
	if second.Code != 200 || !strings.Contains(second.Body.String(), "orgB/model:A") || second.Header().Get("X-Nexus-Cache") != "MISS" {
		t.Fatalf("B=%s %v", second.Body.String(), second.Header())
	}
	again := gatewayJobRequest(t, router, http.MethodPost, "/v1/images/generations", a.RawKey, input)
	if again.Header().Get("X-Nexus-Cache") != "HIT" || hits.Load() != 2 {
		t.Fatalf("cache failed, hits=%d", hits.Load())
	}
	var localHits int
	if err := svc.store.Reader().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM gateway_requests WHERE key_id=? AND node_id IS NULL AND status_code=200`, a.Key.ID).Scan(&localHits); err != nil || localHits != 1 {
		t.Fatalf("sync cache hit falsely attributed to node: %d err=%v", localHits, err)
	}
	cachedJobResp := gatewayJobRequest(t, router, http.MethodPost, "/v1/images/jobs", a.RawKey, input)
	if cachedJobResp.Code != 200 || cachedJobResp.Header().Get("X-Nexus-Cache") != "HIT" {
		t.Fatalf("async cache hit failed: %d %s", cachedJobResp.Code, cachedJobResp.Body.String())
	}
	cachedJob := gatewayJobDecode(t, cachedJobResp)
	if !cachedJob.Cached || cachedJob.NodeID == "" {
		t.Fatalf("cache receipt lost source: %+v", cachedJob)
	}
	if err := svc.store.Reader().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM gateway_requests WHERE id=? AND node_id IS NULL AND status_code=200`, "gwr-"+cachedJob.JobID).Scan(&localHits); err != nil || localHits != 1 {
		t.Fatalf("async cache hit falsely attributed to node: %d err=%v", localHits, err)
	}

	input["style"] = "B"
	changed := gatewayJobRequest(t, router, http.MethodPost, "/v1/images/generations", a.RawKey, input)
	if changed.Code != 200 || !strings.Contains(changed.Body.String(), "orgA/model:B") || changed.Header().Get("X-Nexus-Cache") != "MISS" {
		t.Fatalf("changed parameter incorrectly reused: %s", changed.Body.String())
	}
	// Even a one-RPM inference key can read its accepted job receipt.
	jobResp := gatewayJobRequest(t, router, http.MethodPost, "/v1/images/jobs", c.RawKey, map[string]any{"model": "model", "prompt": "synthetic async", "response_format": "b64_json", "nexus_job_id": "injected"})
	if jobResp.Code != 202 {
		t.Fatalf("submit=%d %s", jobResp.Code, jobResp.Body.String())
	}
	j := gatewayJobDecode(t, jobResp)
	done := gatewayJobWait(t, router, c.RawKey, j.JobID)
	if done.Status != "completed" || done.Model != "orgA/model" || !strings.Contains(string(done.Result), "orgA/model:") {
		t.Fatalf("wrong async model: %+v", done)
	}
	seenMu.Lock()
	gotModels := append([]string(nil), models...)
	seenMu.Unlock()
	if strings.Contains(strings.Join(gotModels, ","), ",model") {
		t.Fatalf("unauthorized short-name dispatch: %v", gotModels)
	}
	var count int
	if err := svc.store.Reader().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM gateway_requests WHERE id=? AND model=? AND status_code=200 AND key_id IS NOT NULL`, "gwr-"+j.JobID, "orgA/model").Scan(&count); err != nil || count != 1 {
		t.Fatalf("audit count=%d err=%v", count, err)
	}
	// A different gateway process has only the receipt; no payload replay.
	secondSvc := NewService(svc.store, WithDefaultMode(core.ModeLive))
	defer secondSvc.Close()
	secondRouter := chi.NewRouter()
	MountV1Routes(secondRouter, secondSvc)
	recovered := gatewayJobDecode(t, gatewayJobRequest(t, secondRouter, http.MethodGet, j.StatusURL, c.RawKey, nil))
	if recovered.Status != "completed" || len(recovered.Result) != 0 || recovered.ErrorCode != "result_not_retained" {
		t.Fatalf("receipt=%+v", recovered)
	}
	now := time.Now()
	pending := &imageJobRecord{id: newRandomJobID(), keyID: c.Key.ID, model: "orgA/model", mode: core.ModeLive, status: "running", createdAt: now, updatedAt: now}
	if err := svc.saveImageJobReceipt(pending, 0); err != nil {
		t.Fatal(err)
	}
	uncertain := gatewayJobDecode(t, gatewayJobRequest(t, secondRouter, http.MethodGet, "/v1/images/jobs/"+pending.id, c.RawKey, nil))
	if uncertain.Status != "uncertain" || uncertain.ErrorCode != "job_state_unconfirmed" {
		t.Fatalf("unconfirmed=%+v", uncertain)
	}
}

func TestGatewayImageQueuedRevocationAndCancelConfirmation(t *testing.T) {
	entered := make(chan struct{})
	released := make(chan struct{})
	var enterOnce sync.Once
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(released) }) }
	var hits, cancelHits atomic.Int32
	var actualJobID atomic.Value
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/cancel") {
			cancelHits.Add(1)
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/images/jobs/"), "/cancel")
			if got := actualJobID.Load(); got == nil || got.(string) != id {
				http.Error(w, "incorrect job association", 400)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"job_id": id, "status": "cancelled", "stopped": true})
			return
		}
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		hits.Add(1)
		actualJobID.Store(payload["nexus_job_id"])
		enterOnce.Do(func() { close(entered) })
		select {
		case <-released:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"b64_json": base64.StdEncoding.EncodeToString(testTinyPNG)}}})
	}))
	defer up.Close()
	defer release()
	svc, router, raw := setupS71GatewayMux(t, up.URL, "orgA/model", "openai-image")
	svc.imageJobs.maxWorkers = 1
	revoked, err := svc.CreateKey(context.Background(), GatewayKeyCreateInput{Name: "revoked", Scopes: []string{"images"}, AllowedModels: []string{"orgA/model"}, RateLimitRPM: 60})
	if err != nil {
		t.Fatal(err)
	}
	payload := map[string]any{"model": "orgA/model", "prompt": "synthetic", "nexus_job_id": "client-forged"}
	hold := gatewayJobDecode(t, gatewayJobRequest(t, router, http.MethodPost, "/v1/images/jobs", raw, payload))
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first job never dispatched")
	}
	pending := gatewayJobDecode(t, gatewayJobRequest(t, router, http.MethodPost, "/v1/images/jobs", revoked.RawKey, payload))
	if _, err := svc.store.SQL.Exec("UPDATE gateway_keys SET enabled=0 WHERE id=?", revoked.Key.ID); err != nil {
		t.Fatal(err)
	}
	cancelling := gatewayJobDecode(t, gatewayJobRequest(t, router, http.MethodPost, hold.CancelURL, raw, nil))
	if cancelling.Status != "cancelling" {
		t.Fatalf("unconfirmed cancellation: %+v", cancelling)
	}
	terminal := gatewayJobWait(t, router, raw, hold.JobID)
	if terminal.Status != "cancelled" || cancelHits.Load() == 0 {
		t.Fatalf("cancel not confirmed: %+v, hits=%d", terminal, cancelHits.Load())
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		j, err := svc.readImageJobReceipt(context.Background(), pending.JobID)
		if err == nil && j.status == "failed" {
			if j.errCode != "job_auth_changed" || hits.Load() != 1 {
				t.Fatalf("revoked job executed: %+v hits=%d", j, hits.Load())
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("revoked queued job not rejected")
}

func TestGatewayAudioPartialTrailerAndAuditRegression(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) > 1 {
			http.Error(w, "synthetic segment failure", 502)
			return
		}
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(makeTestPCM16WAV(10))
	}))
	defer up.Close()
	svc, router, key := setupS71GatewayMux(t, up.URL, "openbmb/VoxCPM2", "audio-speech")
	server := httptest.NewServer(router)
	defer server.Close()
	input := strings.Repeat("synthetic sentence for test. ", 12)
	raw, _ := json.Marshal(map[string]any{"model": "openbmb/VoxCPM2", "input": input, "stream": true})
	req, _ := http.NewRequest(http.MethodPost, server.URL+"/v1/audio/speech", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Trailer.Get("X-Nexus-Audio-Stream-Status") != "interrupted" || resp.Trailer.Get("X-Nexus-Audio-Delivered-Chunks") != "1" || hits.Load() != 2 {
		t.Fatalf("stream status=%d trailers=%v hits=%d", resp.StatusCode, resp.Trailer, hits.Load())
	}
	var code int
	if err := svc.store.Reader().QueryRowContext(context.Background(), `SELECT status_code FROM gateway_requests WHERE protocol='openai-audio'`).Scan(&code); err != nil || code != 502 {
		t.Fatalf("audit code=%d err=%v", code, err)
	}
}

func TestGatewayImageCacheBytesAndEvictedArtifact(t *testing.T) {
	c := newImageResultCache(10, time.Minute)
	c.maxBytes = 12
	c.put("a", cachedImageResult{body: []byte("12345678")})
	c.put("b", cachedImageResult{body: []byte("12345678")})
	if _, ok := c.get("a"); ok || c.totalBytes > 12 {
		t.Fatalf("cache byte budget failed: %d", c.totalBytes)
	}
	svc := &Service{imageCache: newImageResultCache(5, time.Minute), imageFiles: newImageFileStore(int64(len(testTinyPNG)+1), time.Minute)}
	name, _, err := svc.imageFiles.put(testTinyPNG)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(fmt.Sprintf(`{"data":[{"url":"/v1/images/files/%s"}]}`, name))
	svc.imageCache.put("old", cachedImageResult{body: body, delivery: "file_url"})
	if _, _, err := svc.imageFiles.put(testTinyPNG); err != nil {
		t.Fatal(err)
	}
	if _, ok := svc.getImageCache("old"); ok {
		t.Fatal("cached result returned invalid artifact")
	}
}

// Ordinary keys must use the mode sampled before routing even if the operator
// changes mode while a fake live upstream finishes the response.
func TestGatewayChatModeSnapshotRegression(t *testing.T) {
	var svc *Service
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := svc.store.SQL.Exec(`INSERT INTO system_settings(key,value_json,updated_at) VALUES ('runtime_mode','"simulation"',?) ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json`, core.UTCNowISO())
		if err != nil {
			t.Error(err)
			http.Error(w, "fixture", 500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "fixture", "object": "chat.completion", "model": "org/text", "choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "synthetic"}, "finish_reason": "stop"}}})
	}))
	defer up.Close()
	var router http.Handler
	var raw string
	svc, router, raw = setupS71GatewayMux(t, up.URL, "org/text", "openai-chat")
	w := gatewayJobRequest(t, router, http.MethodPost, "/v1/chat/completions", raw, map[string]any{"model": "org/text", "messages": []any{map[string]any{"role": "user", "content": "fixture"}}})
	if w.Code != http.StatusOK || w.Header().Get("X-Nexus-Mode") != "live" {
		t.Fatalf("mode corrupted: %d %v %s", w.Code, w.Header(), w.Body.String())
	}
	var mode string
	if err := svc.store.Reader().QueryRowContext(context.Background(), "SELECT mode FROM gateway_requests WHERE protocol='openai-chat'").Scan(&mode); err != nil || mode != "live" {
		t.Fatalf("audit mode=%s err=%v", mode, err)
	}
}

func TestGatewayImageCancelUnknownRuntimeAndShutdownReceipt(t *testing.T) {
	started := make(chan struct{})
	var once sync.Once
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/cancel") {
			http.NotFound(w, r)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		once.Do(func() { close(started) })
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer up.Close()
	svc, router, raw := setupS71GatewayMux(t, up.URL, "orgA/model", "openai-image")
	svc.imageJobs.maxWorkers = 1
	payload := map[string]any{"model": "orgA/model", "prompt": "synthetic"}
	head := gatewayJobDecode(t, gatewayJobRequest(t, router, http.MethodPost, "/v1/images/jobs", raw, payload))
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("fake runtime not entered")
	}
	queued := gatewayJobDecode(t, gatewayJobRequest(t, router, http.MethodPost, "/v1/images/jobs", raw, payload))
	svc.Close()
	current := gatewayJobDecode(t, gatewayJobRequest(t, router, http.MethodGet, head.StatusURL, raw, nil))
	if current.Status != "uncertain" || current.ErrorCode != "job_cancel_unconfirmed" {
		t.Fatalf("old runtime incorrectly confirmed: %+v", current)
	}
	waiting := gatewayJobDecode(t, gatewayJobRequest(t, router, http.MethodGet, queued.StatusURL, raw, nil))
	if waiting.Status != "cancelled" || waiting.ErrorCode != "gateway_shutdown" {
		t.Fatalf("queued job should have safe terminal receipt: %+v", waiting)
	}
	for _, j := range []ImageJobSnapshot{current, waiting} {
		receipt, err := svc.readImageJobReceipt(context.Background(), j.JobID)
		if err != nil || receipt.status != j.Status {
			t.Fatalf("terminal receipt: %+v %v", receipt, err)
		}
	}
}

// The runtime has definitely lost its termination receipt. Even a response
// body which resembles a retryable fatal engine error may not start a backup.
func TestS74ImageTerminationUnconfirmedNoFailover(t *testing.T) {
	var primaryHits, backupHits, cancelHits atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/cancel") {
			cancelHits.Add(1)
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/images/jobs/"), "/cancel")
			_ = json.NewEncoder(w).Encode(map[string]any{"job_id": id, "status": "cancelled", "stopped": true})
			return
		}
		primaryHits.Add(1)
		var p map[string]any
		_ = json.NewDecoder(r.Body).Decode(&p)
		switch p["prompt"] {
		case "marker":
			w.WriteHeader(500)
			// Must override fatal-500 string heuristics using the exact code.
			_, _ = w.Write([]byte(`{"error":{"code":"image_termination_unconfirmed","message":"CUDA error, remote termination unconfirmed"}}`))
		case "ordinary500":
			w.WriteHeader(500)
			_, _ = w.Write([]byte(`{"error":{"message":"ordinary image_termination_unconfirmed string"}}`))
		default:
			w.WriteHeader(503)
			_, _ = w.Write([]byte(`{"error":{"message":"ordinary unavailable"}}`))
		}
	}))
	defer primary.Close()
	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backupHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"b64_json": base64.StdEncoding.EncodeToString(testTinyPNG)}}})
	}))
	defer backup.Close()
	svc, router, raw := setupS71GatewayMux(t, primary.URL, "org/image", "openai-image")
	addGatewayFixtureDeployment(t, svc, "backup", "org/image", backup.URL)
	strategy := "failover"
	if _, err := svc.UpdateConfig(context.Background(), GatewayConfigPatchInput{RoutingStrategy: &strategy}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.store.SQL.Exec("UPDATE recipe_deployments SET created_at=? WHERE id='dep-s71'", "2099-12-31T00:00:00Z"); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{"/v1/images/generations", "/v1/images/jobs"} {
		rec := gatewayJobRequest(t, router, http.MethodPost, path, raw, map[string]any{"model": "org/image", "prompt": "marker"})
		if path == "/v1/images/generations" {
			if rec.Code != 500 || !strings.Contains(rec.Body.String(), imageTerminationUnconfirmedCode) {
				t.Fatalf("sync status=%d body=%s", rec.Code, rec.Body.String())
			}
		} else {
			if rec.Code != 202 {
				t.Fatalf("async submit=%d %s", rec.Code, rec.Body.String())
			}
			j := gatewayJobDecode(t, rec)
			done := gatewayJobWait(t, router, raw, j.JobID)
			if done.Status != "uncertain" || done.ErrorCode != imageTerminationUnconfirmedCode {
				t.Fatalf("async incorrectly confirmed: %+v", done)
			}
			var code int
			if err := svc.store.Reader().QueryRowContext(context.Background(), "SELECT status_code FROM gateway_requests WHERE id=?", "gwr-"+j.JobID).Scan(&code); err != nil || code != 500 {
				t.Fatalf("audit=%d err=%v", code, err)
			}
			receipt, err := svc.readImageJobReceipt(context.Background(), j.JobID)
			if err != nil || receipt.status != "uncertain" || receipt.errCode != imageTerminationUnconfirmedCode {
				t.Fatalf("receipt=%+v err=%v", receipt, err)
			}
		}
	}
	if primaryHits.Load() != 2 || backupHits.Load() != 0 || cancelHits.Load() != 0 {
		t.Fatalf("marker reissued: primary=%d backup=%d cancel=%d", primaryHits.Load(), backupHits.Load(), cancelHits.Load())
	}

	// Merely mentioning the code is not a structured marker; retain the
	// previous ordinary application error behavior.
	ordinary := gatewayJobDecode(t, gatewayJobRequest(t, router, http.MethodPost, "/v1/images/jobs", raw, map[string]any{"model": "org/image", "prompt": "ordinary500"}))
	done := gatewayJobWait(t, router, raw, ordinary.JobID)
	if done.Status != "failed" || done.ErrorCode == imageTerminationUnconfirmedCode || backupHits.Load() != 0 {
		t.Fatalf("ordinary500 changed: %+v", done)
	}

	// A genuine 503 is not the special marker; after the existing cancellation
	// confirmation, async failover to a healthy backup still works.
	ordinary = gatewayJobDecode(t, gatewayJobRequest(t, router, http.MethodPost, "/v1/images/jobs", raw, map[string]any{"model": "org/image", "prompt": "ordinary503"}))
	done = gatewayJobWait(t, router, raw, ordinary.JobID)
	if done.Status != "completed" || backupHits.Load() != 1 || cancelHits.Load() != 1 {
		t.Fatalf("ordinary503 behavior changed: %+v backup=%d cancel=%d", done, backupHits.Load(), cancelHits.Load())
	}
}

func TestS74ImageTerminationMarkerExactClassification(t *testing.T) {
	exact := []byte(`{"error":{"code":"image_termination_unconfirmed","message":"CUDA error"}}`)
	got := classifyImageTerminationUnconfirmed("/v1/images/generations", 500, exact)
	if got == nil || got.ErrorCode != imageTerminationUnconfirmedCode || got.ShouldFailover || got.ShouldTripCircuit || got.ShouldTripDeployment {
		t.Fatalf("unsafe classification: %+v", got)
	}
	for _, tt := range []struct {
		path   string
		status int
		body   []byte
	}{
		{"/v1/images/generations", 503, exact},
		{"/v1/videos/generations", 500, exact},
		{"/v1/images/generations", 500, []byte(`{"error":{"message":"image_termination_unconfirmed"}}`)},
		{"/v1/images/generations", 500, []byte(`{"code":"image_termination_unconfirmed"}`)},
		{"/v1/images/generations", 500, []byte(`{"error":{"code":"image_termination_unconfirmed_suffix"}}`)},
	} {
		if classifyImageTerminationUnconfirmed(tt.path, tt.status, tt.body) != nil {
			t.Fatalf("ordinary response misclassified: %+v", tt)
		}
	}
}
