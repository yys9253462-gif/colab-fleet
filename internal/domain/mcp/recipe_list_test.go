package mcp

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestMCPRecipeListPagination(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "recipes.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	tx, err := store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	// 同名配方逆序写入，分页须靠唯一编号稳定排序。
	for i := 100; i >= 0; i-- {
		category := "audio"
		if i == 100 {
			category = "viDEo"
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO recipes(id,name,category,description,created_at,updated_at)
			VALUES(?,'演练配方',?,'','','')`, fmt.Sprintf("r-%03d", i), category)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	svc := NewService(store)
	check := func(name string, args map[string]any, total, first, count int) {
		t.Run(name, func(t *testing.T) {
			result, err := svc.toolListRecipes(ctx, args)
			if err != nil {
				t.Fatal(err)
			}
			items, _ := result["items"].([]map[string]any)
			if items == nil || len(items) != count || fmt.Sprint(result["total"]) != fmt.Sprint(total) {
				t.Fatalf("返回 %d 条、总数 %v，期望 %d 条、总数 %d", len(items), result["total"], count, total)
			}
			if _, ok := result["mode"]; ok || result["gpu_reference_matrix"] == nil {
				t.Fatal("配方列表不应按模式区分，且应保留显卡参考矩阵")
			}
			for i, row := range items {
				if want := fmt.Sprintf("r-%03d", first+i); row["id"] != want {
					t.Fatalf("第 %d 项编号 %v，期望 %s", i, row["id"], want)
				}
			}
		})
	}
	check("默认页", nil, 101, 0, 100)
	check("第101条", map[string]any{"offset": float64(100)}, 101, 100, 1)
	check("全部分类", map[string]any{"category": " ALL ", "limit": float64(200)}, 101, 0, 101)
	check("分类大小写", map[string]any{"category": " Video "}, 1, 100, 1)
	check("同名跨页", map[string]any{"category": "audio", "offset": float64(50), "limit": float64(3)}, 100, 50, 3)
	check("越过末页", map[string]any{"category": "audio", "offset": float64(101)}, 100, 0, 0)
	check("未知分类", map[string]any{"category": "other"}, 0, 0, 0)
	for _, args := range []map[string]any{{"limit": float64(0)}, {"limit": float64(201)}, {"offset": 1.5}, {"offset": float64(-1)}} {
		if _, err := svc.toolListRecipes(ctx, args); err == nil {
			t.Errorf("应拒绝无效分页参数 %v", args)
		}
	}
}

func TestMCPRecipeListSchema(t *testing.T) {
	for _, tool := range ToolsSchemaForScope(true) {
		if tool.Name == "list_recipes" {
			props := tool.InputSchema["properties"].(map[string]any)
			limit, _ := props["limit"].(map[string]any)
			offset, _ := props["offset"].(map[string]any)
			if limit["default"] != 100 || limit["maximum"] != maxListPageSize || offset["default"] != 0 {
				t.Errorf("配方分页声明与默认行为不一致：%v", props)
			}
			return
		}
	}
	t.Fatal("缺少 list_recipes")
}
