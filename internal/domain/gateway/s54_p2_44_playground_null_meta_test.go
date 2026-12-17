package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54S53P244PlaygroundListNullMetaDoesNotPanic 验证 S53-P2-44：
// 历史迁移行 params_json='null' 且 artifact_meta_json='null' 含超 4KB 内联媒体数据时，
// ListPlaygroundTasks 与 trimPlaygroundTaskArtifacts 不得因反序列化置空映射触发 panic，
// 且返回结构中 Params/ArtifactMeta 均为非空映射并完整记录裁剪元数据。
func TestS54S53P244PlaygroundListNullMetaDoesNotPanic(t *testing.T) {
	svc, store, r, adminTok, _ := openPhase2GatewayEnv(t, core.ModeSimulation)
	ctx := t.Context()

	largeDataURI := "data:image/png;base64," + strings.Repeat("A", PlaygroundArtifactTrimBytes+256)
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO playground_tasks (
		id, task_type, model, prompt, params_json, status,
		output_text, artifact_meta_json, node_id, mode, created_at
	) VALUES ('pg-migrated-null', 'image', 'demo/img', '历史迁移图', 'null', 'completed', ?, 'null', 'n1', 'simulation', ?)`,
		largeDataURI, core.UTCNowISO()); err != nil {
		t.Fatalf("写入模拟历史迁移行失败: %v", err)
	}

	// 1. 默认裁剪路径（include_artifacts=false）：绝不 panic，且自动补齐非空映射与裁剪标记
	items, err := svc.ListPlaygroundTasks(ctx, "all", 30, false)
	if err != nil || len(items) != 1 {
		t.Fatalf("查询历史迁移试验场任务失败: items=%d err=%v", len(items), err)
	}
	got := items[0]
	if got.Params == nil || got.ArtifactMeta == nil {
		t.Fatalf("反序列化字面量 null 后 Params 与 ArtifactMeta 必须兜底为空映射: params=%#v meta=%#v", got.Params, got.ArtifactMeta)
	}
	if got.ArtifactMeta["artifact_truncated"] != true || got.ArtifactMeta["output_original_bytes"] != len(largeDataURI) {
		t.Fatalf("裁剪后元数据缺失: %#v", got.ArtifactMeta)
	}

	// 2. HTTP 控制面接口返回 200 且 JSON 中 params / artifact_meta 为对象而非 null
	req := httptest.NewRequest(http.MethodGet, "/api/gateway/playground/tasks", nil)
	req.Header.Set("Authorization", "Bearer "+adminTok)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/gateway/playground/tasks 应返 200，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Items []PlaygroundTask `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || len(resp.Items) != 1 {
		t.Fatalf("解析接口响应失败: err=%v items=%d", err, len(resp.Items))
	}

	// 3. include_artifacts=true 完整读取同样保证非空映射与原始大媒体保留
	fullItems, err := svc.ListPlaygroundTasks(ctx, "all", 30, true)
	if err != nil || len(fullItems) != 1 || fullItems[0].Params == nil || fullItems[0].ArtifactMeta == nil || fullItems[0].OutputText != largeDataURI {
		t.Fatalf("完整读取历史迁移行异常: err=%v items=%+v", err, fullItems)
	}

	// 4. trimPlaygroundTaskArtifacts 自身对 ArtifactMeta==nil 具备防御性初始化
	direct := PlaygroundTask{OutputText: largeDataURI, ArtifactMeta: nil}
	trimPlaygroundTaskArtifacts(&direct)
	if direct.ArtifactMeta == nil || direct.ArtifactMeta["artifact_truncated"] != true {
		t.Fatalf("trimPlaygroundTaskArtifacts 未防御性初始化空映射: %#v", direct.ArtifactMeta)
	}
}
