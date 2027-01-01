package recipes

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS91RecipesAPIAndServiceAttachGuideAndCloneIsolation 验证：
// 1. GET /api/recipes 全量 144 款内置配方均返回结构化 guide，未实测项省略 measured_summary；
// 2. GetRecipe 对内置配方深拷贝挂载 guide，修改返回切片不影响底层目录；
// 3. 导入、克隆与局部编辑得到的自定义配方 guide 恒为 nil（JSON 中省略 guide 键）。
func TestS91RecipesAPIAndServiceAttachGuideAndCloneIsolation(t *testing.T) {
	svc, _, _, token, _, router := setupTestEnv(t, core.ModeSimulation)
	ctx := context.Background()

	// 1. GET /api/recipes 全量核验
	reqAll := httptest.NewRequest(http.MethodGet, "/api/recipes", nil)
	reqAll.Header.Set("Authorization", "Bearer "+token)
	recAll := httptest.NewRecorder()
	router.ServeHTTP(recAll, reqAll)
	if recAll.Code != http.StatusOK {
		t.Fatalf("GET /api/recipes 应返 200，实际 %d body=%s", recAll.Code, recAll.Body.String())
	}

	var listResp struct {
		Items []RecipeOut `json:"items"`
		Total int         `json:"total"`
	}
	if err := json.Unmarshal(recAll.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("解析 /api/recipes 响应 JSON 失败: %v", err)
	}
	if listResp.Total != catalog.ExpectedBuiltinCount || len(listResp.Items) != catalog.ExpectedBuiltinCount {
		t.Fatalf("预期返回 %d 款内置配方，实际 total=%d len=%d", catalog.ExpectedBuiltinCount, listResp.Total, len(listResp.Items))
	}

	// 同步校验原始 JSON 结构中 speed_verified=false 时不输出 measured_summary 键
	var rawResp struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(recAll.Body.Bytes(), &rawResp); err != nil {
		t.Fatalf("解析原始 JSON 失败: %v", err)
	}
	rawByID := make(map[string]map[string]any, len(rawResp.Items))
	for _, item := range rawResp.Items {
		if id, ok := item["id"].(string); ok {
			rawByID[id] = item
		}
	}

	for _, item := range listResp.Items {
		if !item.Builtin {
			continue
		}
		if item.Guide == nil {
			t.Fatalf("内置配方 %s 在 /api/recipes 响应中缺少 guide 字段", item.ID)
		}
		if item.Guide.Tier == "" || item.Guide.Badge == "" || len(item.Guide.BestFor) == 0 ||
			item.Guide.WhyChoose == "" || item.Guide.AvoidWhen == "" || item.Guide.CommercialUse == "" ||
			len(item.Guide.RecommendedGPUs) == 0 {
			t.Errorf("内置配方 %s 的 guide 必填字段不完整: %+v", item.ID, item.Guide)
		}
		rawGuide, _ := rawByID[item.ID]["guide"].(map[string]any)
		if !item.Guide.SpeedVerified {
			if _, hasMeasured := rawGuide["measured_summary"]; hasMeasured {
				t.Errorf("未实测配方 %s 的 JSON 中应省略 measured_summary，实际存在: %v", item.ID, rawGuide["measured_summary"])
			}
		} else if strings.TrimSpace(item.Guide.MeasuredSummary) == "" {
			t.Errorf("已实测配方 %s 缺失 measured_summary", item.ID)
		}
	}

	// 2. 按分类筛选 GET /api/recipes?category=video
	reqVid := httptest.NewRequest(http.MethodGet, "/api/recipes?category=video", nil)
	reqVid.Header.Set("Authorization", "Bearer "+token)
	recVid := httptest.NewRecorder()
	router.ServeHTTP(recVid, reqVid)
	if recVid.Code != http.StatusOK {
		t.Fatalf("GET /api/recipes?category=video 应返 200，实际 %d", recVid.Code)
	}
	var vidResp struct {
		Items []RecipeOut `json:"items"`
		Total int         `json:"total"`
	}
	_ = json.Unmarshal(recVid.Body.Bytes(), &vidResp)
	if vidResp.Total != 11 {
		t.Fatalf("视频分类预期 11 款，实际 %d 款", vidResp.Total)
	}
	foundH3 := false
	for _, it := range vidResp.Items {
		if it.Guide == nil {
			t.Fatalf("视频分类配方 %s 缺少 guide", it.ID)
		}
		if it.ID == "model-minimax-h3" {
			foundH3 = true
			if it.Guide.Tier != catalog.GuideTierFlagship || it.Guide.CommercialUse != catalog.CommercialConditional || !it.Guide.SpeedVerified {
				t.Errorf("model-minimax-h3 导购字段异常: %+v", it.Guide)
			}
		}
	}
	if !foundH3 {
		t.Fatal("视频分类列表缺少 model-minimax-h3")
	}

	// 3. GetRecipe 单条详情挂载与深拷贝防篡改验证
	builtinRec, err := svc.GetRecipe(ctx, "model-qwen4-35b-a3b-fp8")
	if err != nil || builtinRec.Guide == nil {
		t.Fatalf("GetRecipe 查询内置配方失败或缺失 guide: err=%v rec=%+v", err, builtinRec)
	}
	origBadge := builtinRec.Guide.Badge
	origTag := builtinRec.Guide.BestFor[0]
	builtinRec.Guide.Badge = "调用方污染测试"
	builtinRec.Guide.BestFor[0] = "调用方污染测试"

	reRead, err := svc.GetRecipe(ctx, "model-qwen4-35b-a3b-fp8")
	if err != nil || reRead.Guide == nil {
		t.Fatalf("二次 GetRecipe 失败: err=%v", err)
	}
	if reRead.Guide.Badge != origBadge || reRead.Guide.BestFor[0] != origTag {
		t.Fatalf("GetRecipe 未对 SelectionGuide 做深拷贝，底层目录已被污染")
	}

	// 4. 导入自定义配方：HTTP 响应与 GetRecipe 均不含 guide
	impPayload := `{"name":"自定义无导购测试","category":"custom","workflow_json":{"engine":"vllm","model_id":"org/custom-guide-test","port":8000}}`
	reqImp := httptest.NewRequest(http.MethodPost, "/api/recipes/import", bytes.NewBufferString(impPayload))
	reqImp.Header.Set("Authorization", "Bearer "+token)
	reqImp.Header.Set("Content-Type", "application/json")
	recImp := httptest.NewRecorder()
	router.ServeHTTP(recImp, reqImp)
	if recImp.Code != http.StatusCreated {
		t.Fatalf("导入自定义配方失败: code=%d body=%s", recImp.Code, recImp.Body.String())
	}
	var impRaw map[string]any
	_ = json.Unmarshal(recImp.Body.Bytes(), &impRaw)
	if _, hasGuide := impRaw["guide"]; hasGuide {
		t.Fatalf("自定义导入配方 JSON 必须省略 guide 键，实际: %v", impRaw["guide"])
	}
	customID, _ := impRaw["id"].(string)
	customRec, err := svc.GetRecipe(ctx, customID)
	if err != nil || customRec.Builtin || customRec.Guide != nil {
		t.Fatalf("GetRecipe 查询自定义配方应返回 Builtin=false 且 Guide=nil，实际 err=%v guide=%+v", err, customRec.Guide)
	}

	// 5. 克隆内置配方：副本必须安全降级 Guide=nil（不伪造官方分级与实测摘要）
	reqClone := httptest.NewRequest(http.MethodPost, "/api/recipes/model-wan22-ti2v-5b/clone", bytes.NewBufferString(`{"name":"视频自定义克隆"}`))
	reqClone.Header.Set("Authorization", "Bearer "+token)
	reqClone.Header.Set("Content-Type", "application/json")
	recClone := httptest.NewRecorder()
	router.ServeHTTP(recClone, reqClone)
	if recClone.Code != http.StatusCreated {
		t.Fatalf("克隆内置配方失败: code=%d body=%s", recClone.Code, recClone.Body.String())
	}
	var cloneResp RecipeCloneResponse
	_ = json.Unmarshal(recClone.Body.Bytes(), &cloneResp)
	if cloneResp.Recipe.Builtin || cloneResp.Recipe.Guide != nil {
		t.Fatalf("克隆内置配方所得自定义副本必须保持 Guide=nil，实际 builtin=%v guide=%+v", cloneResp.Recipe.Builtin, cloneResp.Recipe.Guide)
	}

	// 6. 局部编辑自定义配方 PATCH /api/recipes/{id}：返回仍保持 Guide=nil
	reqPatch := httptest.NewRequest(http.MethodPatch, "/api/recipes/"+customID, bytes.NewBufferString(`{"description":"更新后的自定义描述"}`))
	reqPatch.Header.Set("Authorization", "Bearer "+token)
	reqPatch.Header.Set("Content-Type", "application/json")
	recPatch := httptest.NewRecorder()
	router.ServeHTTP(recPatch, reqPatch)
	if recPatch.Code != http.StatusOK {
		t.Fatalf("PATCH 自定义配方失败: code=%d body=%s", recPatch.Code, recPatch.Body.String())
	}
	var patched RecipeOut
	_ = json.Unmarshal(recPatch.Body.Bytes(), &patched)
	if patched.Guide != nil {
		t.Fatalf("PATCH 自定义配方后必须保持 Guide=nil，实际 %+v", patched.Guide)
	}

	// 7. 混合列表中内置 144 款均有 guide、2 款自定义均为 nil
	allAfter, err := svc.ListRecipes(ctx, "")
	if err != nil {
		t.Fatalf("混合查询 ListRecipes 失败: %v", err)
	}
	builtinWithGuide, customWithoutGuide := 0, 0
	for _, it := range allAfter {
		if it.Builtin {
			if it.Guide == nil {
				t.Fatalf("内置配方 %s 缺失 guide", it.ID)
			}
			builtinWithGuide++
		} else {
			if it.Guide != nil {
				t.Fatalf("自定义配方 %s 不应携带 guide: %+v", it.ID, it.Guide)
			}
			customWithoutGuide++
		}
	}
	if builtinWithGuide != catalog.ExpectedBuiltinCount || customWithoutGuide != 2 {
		t.Fatalf("混合列表统计不符: builtinWithGuide=%d customWithoutGuide=%d", builtinWithGuide, customWithoutGuide)
	}
}

// TestS91RecipesWeakETagG1BustsLegacyCacheAndSupports304 验证新弱实体标签前缀 W/"recipes-g1-r...
// 能穿透历史无导购缓存 W/"recipes-r...，并在命中新标签时正确返回 304 零字节响应体。
func TestS91RecipesWeakETagG1BustsLegacyCacheAndSupports304(t *testing.T) {
	svc, _, _, token, _, router := setupTestEnv(t, core.ModeSimulation)

	rev := svc.CatalogRevision()
	legacyETag := fmt.Sprintf(`W/"recipes-r%d-all"`, rev)

	// 1. 携带历史旧格式弱实体标签请求，必须穿透返 200 并下发新 g1 前缀标签与完整 guide
	reqLegacy := httptest.NewRequest(http.MethodGet, "/api/recipes", nil)
	reqLegacy.Header.Set("Authorization", "Bearer "+token)
	reqLegacy.Header.Set("If-None-Match", legacyETag)
	recLegacy := httptest.NewRecorder()
	router.ServeHTTP(recLegacy, reqLegacy)
	if recLegacy.Code != http.StatusOK {
		t.Fatalf("携带旧版无导购 ETag %s 必须穿透返回 200，实际 %d", legacyETag, recLegacy.Code)
	}
	newETag := recLegacy.Header().Get("ETag")
	wantPrefix := fmt.Sprintf(`W/"recipes-g1-r%d-all"`, rev)
	if newETag != wantPrefix {
		t.Fatalf("新弱实体标签格式偏差: got=%q want=%q", newETag, wantPrefix)
	}
	if !strings.HasPrefix(newETag, `W/"recipes-`) {
		t.Fatalf("新弱实体标签必须兼容既有 W/\"recipes- 前缀，实际 %q", newETag)
	}

	// 2. 携带新 g1 弱实体标签请求，命中 304 且 0 字节响应体
	req304 := httptest.NewRequest(http.MethodGet, "/api/recipes", nil)
	req304.Header.Set("Authorization", "Bearer "+token)
	req304.Header.Set("If-None-Match", newETag)
	rec304 := httptest.NewRecorder()
	router.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified || rec304.Body.Len() != 0 {
		t.Fatalf("命中新 g1 ETag 应返 304 且 0 字节响应体，实际 code=%d len=%d", rec304.Code, rec304.Body.Len())
	}
}
