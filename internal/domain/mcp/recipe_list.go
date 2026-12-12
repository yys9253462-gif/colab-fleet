package mcp

import (
	"context"
	"database/sql"
	"maps"
	"strings"
)

const defaultRecipePageSize = 100

func (s *Service) readRecipePage(ctx context.Context, args map[string]any) (map[string]any, error) {
	q := listQuery{
		columns: "id, name, category, default_gpu, estimated_vram_gb, estimated_disk_gb, model_repo",
		from:    " FROM recipes",
		orderBy: "category ASC, name ASC, id ASC",
	}
	category, _ := args["category"].(string)
	if cat := strings.ToLower(strings.TrimSpace(category)); cat != "" && cat != "all" {
		q.from += " WHERE lower(category) = ?"
		q.args = []any{cat}
	}
	// 配方列表原来最多返回 100 条，保留未指定 limit 时的页大小。
	page := map[string]any{"limit": float64(defaultRecipePageSize)}
	maps.Copy(page, args)
	result, err := s.readListPage(ctx, "", page, q, func(rows *sql.Rows) (map[string]any, error) {
		var id, name, category, gpu, repo string
		var vram, disk float64
		if err := rows.Scan(&id, &name, &category, &gpu, &vram, &disk, &repo); err != nil {
			return nil, err
		}
		return map[string]any{
			"id":                id,
			"name":              name,
			"category":          category,
			"default_gpu":       gpu,
			"estimated_vram_gb": vram,
			"estimated_disk_gb": disk,
			"model_repo":        repo,
		}, nil
	})
	if err != nil {
		return nil, err
	}
	// 真实模式与仿真共用配方目录。
	delete(result, "mode")
	return result, nil
}
