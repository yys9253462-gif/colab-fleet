// 包 workbench 的自定义常用运维命令书签库 CRUD 实现。
package workbench

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// Snippet 表示用户保存的常用运维命令书签。
type Snippet struct {
	ID          string `json:"id" doc:"书签编号"`
	Title       string `json:"title" doc:"书签标题"`
	Command     string `json:"command" doc:"常用命令正文"`
	Category    string `json:"category" doc:"分类（general/gpu/model/network/cleanup）"`
	Description string `json:"description" doc:"中文用途说明"`
	CreatedAt   string `json:"created_at" doc:"创建时间"`
	UpdatedAt   string `json:"updated_at" doc:"更新时间"`
}

// SnippetCreateInput 新增常用命令书签入参。
type SnippetCreateInput struct {
	Title       string `json:"title" minLength:"1" maxLength:"80" doc:"书签标题"`
	Command     string `json:"command" minLength:"1" maxLength:"4096" doc:"常用命令内容"`
	Category    string `json:"category,omitempty" default:"general" doc:"分类标识"`
	Description string `json:"description,omitempty" maxLength:"240" doc:"用途说明"`
}

// SnippetPatchInput 局部修改常用命令书签入参。
type SnippetPatchInput struct {
	Title       *string `json:"title,omitempty" doc:"新书签标题"`
	Command     *string `json:"command,omitempty" doc:"新命令正文"`
	Category    *string `json:"category,omitempty" doc:"新分类标识"`
	Description *string `json:"description,omitempty" doc:"新用途说明"`
}

var snippetCategoryAliasMap = map[string]string{
	"运维诊断": "general",
	"通用":   "general",
	"常用":   "general",
	"常规":   "general",
	"系统":   "general",
	"显卡监控": "gpu",
	"显卡":   "gpu",
	"算力":   "gpu",
	"模型调试": "model",
	"模型":   "model",
	"环境依赖": "model",
	"依赖":   "model",
	"推理":   "model",
	"网络排查": "network",
	"网络":   "network",
	"代理":   "network",
	"磁盘清理": "cleanup",
	"清理":   "cleanup",
	"维护":   "cleanup",
}

func normalizeSnippetCategory(raw string) string {
	clean := strings.TrimSpace(raw)
	if clean == "" {
		return "general"
	}
	lower := strings.ToLower(clean)
	if validSnippetCategories[lower] {
		return lower
	}
	if mapped, ok := snippetCategoryAliasMap[clean]; ok {
		return mapped
	}
	return lower
}

// ListSnippets 查询自定义常用命令书签列表（支持按分类筛选）。
func (s *Service) ListSnippets(ctx context.Context, category string) ([]Snippet, error) {
	rawCat := strings.ToLower(strings.TrimSpace(category))
	query := `SELECT id, title, command, category, description, created_at, updated_at FROM workbench_snippets`
	args := make([]any, 0, 1)
	if rawCat != "" && rawCat != "all" && rawCat != "全部" {
		cleanCat := normalizeSnippetCategory(category)
		if !validSnippetCategories[cleanCat] {
			return nil, fmt.Errorf("%w: 不支持的书签分类「%s」", ErrInvalidInput, cleanCat)
		}
		query += ` WHERE category = ?`
		args = append(args, cleanCat)
	}
	query += ` ORDER BY updated_at DESC`

	rows, err := s.store.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]Snippet, 0)
	for rows.Next() {
		var item Snippet
		if scanErr := rows.Scan(
			&item.ID, &item.Title, &item.Command, &item.Category,
			&item.Description, &item.CreatedAt, &item.UpdatedAt,
		); scanErr != nil {
			return nil, scanErr
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// CreateSnippet 新增一条自定义常用命令书签（单库上限 100 条）。
func (s *Service) CreateSnippet(ctx context.Context, in SnippetCreateInput) (Snippet, error) {
	title := strings.TrimSpace(in.Title)
	cmd := strings.TrimSpace(in.Command)
	if title == "" || cmd == "" {
		return Snippet{}, fmt.Errorf("%w: 书签标题与命令正文均不能为空", ErrInvalidInput)
	}
	cat := normalizeSnippetCategory(in.Category)
	if !validSnippetCategories[cat] {
		return Snippet{}, fmt.Errorf("%w: 不支持的书签分类「%s」", ErrInvalidInput, cat)
	}

	var cnt int
	if err := s.store.SQL.QueryRowContext(ctx, `SELECT COUNT(1) FROM workbench_snippets`).Scan(&cnt); err != nil {
		return Snippet{}, err
	}
	if cnt >= MaxSnippetsCount {
		return Snippet{}, ErrSnippetLimitReached
	}

	nowISO := core.UTCNowISO()
	item := Snippet{
		ID:          "snp-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
		Title:       title,
		Command:     cmd,
		Category:    cat,
		Description: strings.TrimSpace(in.Description),
		CreatedAt:   nowISO,
		UpdatedAt:   nowISO,
	}
	err := db.RunWithRetry(ctx, 5, func() error {
		_, e := s.store.SQL.ExecContext(
			ctx,
			`INSERT INTO workbench_snippets (id, title, command, category, description, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			item.ID, item.Title, item.Command, item.Category, item.Description, item.CreatedAt, item.UpdatedAt,
		)
		return e
	})
	if err != nil {
		return Snippet{}, fmt.Errorf("保存命令书签失败: %w", err)
	}
	return item, nil
}

// UpdateSnippet 局部编辑指定命令书签。
func (s *Service) UpdateSnippet(ctx context.Context, id string, patch SnippetPatchInput) (Snippet, error) {
	cleanID := strings.TrimSpace(id)
	var cur Snippet
	err := s.store.SQL.QueryRowContext(
		ctx,
		`SELECT id, title, command, category, description, created_at, updated_at
		 FROM workbench_snippets WHERE id = ?`,
		cleanID,
	).Scan(&cur.ID, &cur.Title, &cur.Command, &cur.Category, &cur.Description, &cur.CreatedAt, &cur.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Snippet{}, ErrSnippetNotFound
	}
	if err != nil {
		return Snippet{}, err
	}

	if patch.Title != nil {
		t := strings.TrimSpace(*patch.Title)
		if t == "" {
			return Snippet{}, fmt.Errorf("%w: 书签标题不能为空", ErrInvalidInput)
		}
		cur.Title = t
	}
	if patch.Command != nil {
		c := strings.TrimSpace(*patch.Command)
		if c == "" {
			return Snippet{}, fmt.Errorf("%w: 命令正文不能为空", ErrInvalidInput)
		}
		cur.Command = c
	}
	if patch.Category != nil {
		cat := normalizeSnippetCategory(*patch.Category)
		if !validSnippetCategories[cat] {
			return Snippet{}, fmt.Errorf("%w: 不支持的书签分类「%s」", ErrInvalidInput, cat)
		}
		cur.Category = cat
	}
	if patch.Description != nil {
		cur.Description = strings.TrimSpace(*patch.Description)
	}
	cur.UpdatedAt = core.UTCNowISO()

	err = db.RunWithRetry(ctx, 5, func() error {
		_, e := s.store.SQL.ExecContext(
			ctx,
			`UPDATE workbench_snippets SET title = ?, command = ?, category = ?, description = ?, updated_at = ? WHERE id = ?`,
			cur.Title, cur.Command, cur.Category, cur.Description, cur.UpdatedAt, cur.ID,
		)
		return e
	})
	if err != nil {
		return Snippet{}, fmt.Errorf("更新命令书签失败: %w", err)
	}
	return cur, nil
}

// DeleteSnippet 删除指定常用命令书签。
func (s *Service) DeleteSnippet(ctx context.Context, id string) error {
	cleanID := strings.TrimSpace(id)
	var affected int64
	err := db.RunWithRetry(ctx, 5, func() error {
		res, e := s.store.SQL.ExecContext(ctx, `DELETE FROM workbench_snippets WHERE id = ?`, cleanID)
		if e != nil {
			return e
		}
		affected, _ = res.RowsAffected()
		return nil
	})
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrSnippetNotFound
	}
	return nil
}
