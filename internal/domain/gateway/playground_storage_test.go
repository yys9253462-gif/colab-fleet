package gateway_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
)

const archiveHistoryPath = "/api/gateway/playground/tasks"

func archiveRequest(h *testHarness, ctx context.Context, method, body string) *httptest.ResponseRecorder {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequestWithContext(ctx, method, archiveHistoryPath, reader)
	req.Header.Set("Authorization", "Bearer "+h.adminToken)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)
	return rec
}

func committedArchiveFixture(t *testing.T) (*testHarness, string) {
	t.Helper()
	// 启动默认值刻意与实际配置不同；所有数据仅属于本用例的新临时库。
	h := newGatewayHarness(t, core.ModeLive)
	_, err := h.store.SQL.ExecContext(t.Context(), `INSERT INTO system_settings(key,value_json,updated_at)
		VALUES('runtime_mode','"simulation"','') ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json`)
	if err != nil {
		t.Fatal(err)
	}
	res := archiveRequest(h, t.Context(), http.MethodPost, `{"task_type":"chat","model":"fixture","prompt":"本地历史记录"}`)
	if res.Code != http.StatusCreated {
		t.Fatalf("准备演练历史失败：HTTP %d", res.Code)
	}
	var task gateway.PlaygroundTask
	if err := json.Unmarshal(res.Body.Bytes(), &task); err != nil || task.ID == "" || task.Mode != string(core.ModeSimulation) {
		t.Fatalf("初始记录未归入演练模式，状态 %d，错误 %v", res.Code, err)
	}
	return h, task.ID
}

func TestPlaygroundHistoryReadsCommittedModeWhileWriting(t *testing.T) {
	h, id := committedArchiveFixture(t)
	tx, err := h.store.SQL.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	// 后台正在调整设置但还未提交，读端应及时返回已提交的演练记录。
	if _, err := tx.ExecContext(t.Context(), `UPDATE system_settings SET value_json='"live"' WHERE key='runtime_mode'`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	res := archiveRequest(h, ctx, http.MethodGet, "")
	if res.Code != http.StatusOK {
		t.Fatalf("占用写连接时无法读取已提交历史：HTTP %d", res.Code)
	}
	var page struct {
		Items []gateway.PlaygroundTask
		Total int
	}
	if err := json.Unmarshal(res.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 || len(page.Items) != 1 || page.Items[0].ID != id || page.Items[0].Mode != string(core.ModeSimulation) {
		t.Fatalf("应返回原有的演练归档，回执总数 %d、条数 %d", page.Total, len(page.Items))
	}
}

func TestPlaygroundHistoryModeReadFailureDoesNotFakeSuccess(t *testing.T) {
	h, _ := committedArchiveFixture(t)
	// 仅置本用例的模式表暂不可读，保留会话表、归档表及其已有数据。
	if _, err := h.store.SQL.ExecContext(t.Context(), "ALTER TABLE system_settings RENAME TO fixture_unavailable_settings"); err != nil {
		t.Fatal(err)
	}
	for _, req := range []struct{ method, body string }{
		{http.MethodGet, ""},
		{http.MethodPost, `{"task_type":"chat","model":"fixture","prompt":"不可归到错误模式"}`},
	} {
		res := archiveRequest(h, t.Context(), req.method, req.body)
		if res.Code != http.StatusInternalServerError {
			t.Errorf("运行模式读取失败时 %s 返回 HTTP %d，期望 500", req.method, res.Code)
		}
	}
	var count, wrongMode int
	err := h.store.Reader().QueryRowContext(t.Context(), `SELECT COUNT(*),COUNT(CASE WHEN mode<>'simulation' THEN 1 END) FROM playground_tasks`).
		Scan(&count, &wrongMode)
	if err != nil {
		t.Fatal(err)
	}
	if count != 1 || wrongMode != 0 {
		t.Errorf("失败归档造成额外记录：实际 %d 条，其中 %d 条在错误模式；期望原有 1 条演练记录", count, wrongMode)
	}
}
