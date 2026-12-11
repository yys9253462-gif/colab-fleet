package training_test

import (
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/training"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestTrainingDownloadValidatesArchivedWeight(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dir, "download.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	registry := gateway.NewService(store, gateway.WithVoiceLoras(filepath.Join(dir, "voices"), nil))
	svc := training.NewService(store, nil, nil, gwAdapter{gw: registry}, dir, core.ModeSimulation)
	defer svc.Shutdown()
	authSvc := auth.NewService(store, 24)
	token, _, err := authSvc.SetupAdmin(ctx, "fixture-download-password")
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	training.MountDownloads(router, svc, authSvc)
	const payload = "local fixture bytes"
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	count := 0
	create := func(t *testing.T, model, name string, expected int64) (id, weight string) {
		t.Helper()
		count++
		id = fmt.Sprintf("train-%012x", count)
		voice := fmt.Sprintf("voice-%012x", count)
		_, err := store.SQL.ExecContext(ctx, `INSERT INTO training_jobs(id,name,node_id,model,status,voice_id,lora_bytes,created_at,updated_at)
			VALUES(?,?,'local',?,'done',?,?,'','')`, id, name, model, voice, expected)
		if err != nil {
			t.Fatal(err)
		}
		path := registry.VoiceLoraDir(voice)
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		return id, filepath.Join(path, training.Models[model].WeightFile)
	}
	get := func(id string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/training/jobs/"+id+"/lora", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	for _, model := range []string{"voxcpm2", "omnivoice", "qwen3tts"} {
		t.Run(model, func(t *testing.T) {
			expected := int64(len(payload))
			if model == "omnivoice" {
				expected = 0
			}
			id, weight := create(t, model, "演练音色", expected)
			if err := os.WriteFile(weight, []byte(payload), 0600); err != nil {
				t.Fatal(err)
			}
			if model == "qwen3tts" {
				// 完整模型目录可含额外配置；lora_bytes 记录的只是可下载权重大小。
				if err := os.WriteFile(filepath.Join(filepath.Dir(weight), training.Models[model].ConfigFile), []byte("{}"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Chtimes(weight, at, at); err != nil {
				t.Fatal(err)
			}
			r := get(id, nil)
			kind, params, err := mime.ParseMediaType(r.Header().Get("Content-Disposition"))
			if r.Code != 200 || r.Body.String() != payload || r.Header().Get("Content-Length") != strconv.Itoa(len(payload)) || err != nil || kind != "attachment" || params["filename"] != "演练音色-"+model+"-"+filepath.Base(weight) {
				t.Errorf("完整权重下载失败：状态 %d，大小 %d，文件名 %q", r.Code, r.Body.Len(), params["filename"])
			}
			partial := get(id, map[string]string{"Range": "bytes=1-4"})
			if partial.Code != 206 || partial.Body.String() != payload[1:5] || partial.Header().Get("Content-Range") != fmt.Sprintf("bytes 1-4/%d", len(payload)) {
				t.Errorf("分段下载错误：状态 %d，大小 %d", partial.Code, partial.Body.Len())
			}
			cached := get(id, map[string]string{"If-Modified-Since": at.Format(http.TimeFormat)})
			if cached.Code != 304 || cached.Body.Len() != 0 {
				t.Errorf("条件下载错误：状态 %d，大小 %d", cached.Code, cached.Body.Len())
			}
		})
	}
	for _, tc := range []struct {
		name       string
		size, want int
	}{
		{"缺少权重", -1, 404}, {"目录", -2, 409}, {"零字节", 0, 409}, {"截短", 3, 409}, {"大小超过记录", 20, 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, weight := create(t, "voxcpm2", "测试", int64(len(payload)))
			switch {
			case tc.size == -2:
				err = os.Mkdir(weight, 0700)
			case tc.size >= 0:
				err = os.WriteFile(weight, []byte(strings.Repeat("x", tc.size)), 0600)
			default:
				err = nil
			}
			if err != nil {
				t.Fatal(err)
			}
			r := get(id, nil)
			var detail struct{ Detail string }
			_ = json.Unmarshal(r.Body.Bytes(), &detail)
			if r.Code != tc.want || detail.Detail == "" || r.Header().Get("Content-Disposition") != "" || (tc.want == 409 && !strings.Contains(detail.Detail, "不完整")) {
				t.Errorf("%s产物应返回清晰的 HTTP %d 错误，实际 %d，下载头=%v", tc.name, tc.want, r.Code, r.Header().Get("Content-Disposition") != "")
			}
		})
	}
	t.Run("读取训练记录失败", func(t *testing.T) {
		if _, err := store.SQL.ExecContext(ctx, "ALTER TABLE training_jobs RENAME TO fixture_unavailable_jobs"); err != nil {
			t.Fatal(err)
		}
		r := get("train-000000000001", nil)
		if r.Code != 500 || !strings.Contains(r.Body.String(), "读取") {
			t.Errorf("查询失败应返回读取错误，实际 HTTP %d", r.Code)
		}
	})
}
