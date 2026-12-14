// 包 workbench 的自定义常用运维命令书签库 CRUD 实现。
package workbench

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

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
	ExpectedUpdatedAt string  `json:"expected_updated_at,omitempty" maxLength:"64" doc:"编辑前的更新时间，如已变更返回 409"`
	Title             *string `json:"title,omitempty" maxLength:"80" doc:"新书签标题"`
	Command           *string `json:"command,omitempty" maxLength:"4096" doc:"新命令正文"`
	Category          *string `json:"category,omitempty" doc:"新分类标识"`
	Description       *string `json:"description,omitempty" maxLength:"240" doc:"新用途说明"`
}

const snippetTimeFormat = "2006-01-02T15:04:05.000000000Z"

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
	query += " ORDER BY id"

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
	// 历史记录有整秒和不同小数位，按解析时间排序；同时间戳沿用编号顺序。
	sort.SliceStable(items, func(i, j int) bool {
		a, _ := core.ParseUTCTimestamp(items[i].UpdatedAt)
		b, _ := core.ParseUTCTimestamp(items[j].UpdatedAt)
		return a.After(b)
	})
	return items, rows.Err()
}

// CreateSnippet 新增一条自定义常用命令书签（单库上限 100 条）。
func (s *Service) CreateSnippet(ctx context.Context, in SnippetCreateInput) (Snippet, error) {
	title := strings.TrimSpace(in.Title)
	cmd := strings.TrimSpace(in.Command)
	if title == "" || cmd == "" {
		return Snippet{}, fmt.Errorf("%w: 书签标题与命令正文均不能为空", ErrInvalidInput)
	}
	if utf8.RuneCountInString(title) > 80 || utf8.RuneCountInString(cmd) > 4096 || utf8.RuneCountInString(strings.TrimSpace(in.Description)) > 240 {
		return Snippet{}, fmt.Errorf("%w: 标题、命令和用途说明分别最多 80、4096、240 个字符", ErrInvalidInput)
	}
	cat := normalizeSnippetCategory(in.Category)
	if !validSnippetCategories[cat] {
		return Snippet{}, fmt.Errorf("%w: 不支持的书签分类「%s」", ErrInvalidInput, cat)
	}

	now, clockErr := s.store.SharedUTC(ctx)
	if clockErr != nil {
		return Snippet{}, clockErr
	}
	nowISO := now.Format(snippetTimeFormat)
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
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		// SQLite 的写事务串行。PostgreSQL 先锁书签表，让名额检查与实际新增不可分割。
		// 备份按 ID 恢复时持有的表写锁也与此锁互斥。
		if s.store.Dialect == db.DialectPostgres {
			if _, err := tx.ExecContext(ctx, "LOCK TABLE workbench_snippets IN SHARE ROW EXCLUSIVE MODE"); err != nil {
				return err
			}
		}
		var count int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM workbench_snippets").Scan(&count); err != nil {
			return err
		}
		if count >= MaxSnippetsCount {
			return ErrSnippetLimitReached
		}
		_, err = tx.ExecContext(
			ctx,
			`INSERT INTO workbench_snippets (id, title, command, category, description, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			item.ID, item.Title, item.Command, item.Category, item.Description, item.CreatedAt, item.UpdatedAt,
		)
		if err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		if errors.Is(err, ErrSnippetLimitReached) {
			return Snippet{}, ErrSnippetLimitReached
		}
		return Snippet{}, fmt.Errorf("保存命令书签失败: %w", err)
	}
	return item, nil
}

// UpdateSnippet 局部编辑指定命令书签。
func (s *Service) UpdateSnippet(ctx context.Context, id string, patch SnippetPatchInput) (Snippet, error) {
	cleanID := strings.TrimSpace(id)
	var title, command, category, description any
	if patch.Title != nil {
		t := strings.TrimSpace(*patch.Title)
		if t == "" {
			return Snippet{}, s.invalidSnippetPatch(ctx, cleanID, "书签标题不能为空")
		}
		if utf8.RuneCountInString(t) > 80 {
			return Snippet{}, s.invalidSnippetPatch(ctx, cleanID, "书签标题长度不能超过 80 个字符")
		}
		title = t
	}
	if patch.Command != nil {
		c := strings.TrimSpace(*patch.Command)
		if c == "" {
			return Snippet{}, s.invalidSnippetPatch(ctx, cleanID, "命令正文不能为空")
		}
		if utf8.RuneCountInString(c) > 4096 {
			return Snippet{}, s.invalidSnippetPatch(ctx, cleanID, "命令正文长度不能超过 4096 个字符")
		}
		command = c
	}
	if patch.Category != nil {
		cat := normalizeSnippetCategory(*patch.Category)
		if !validSnippetCategories[cat] {
			return Snippet{}, s.invalidSnippetPatch(ctx, cleanID, fmt.Sprintf("不支持的书签分类「%s」", cat))
		}
		category = cat
	}
	if patch.Description != nil {
		d := strings.TrimSpace(*patch.Description)
		if utf8.RuneCountInString(d) > 240 {
			return Snippet{}, s.invalidSnippetPatch(ctx, cleanID, "书签用途说明长度不能超过 240 个字符")
		}
		description = d
	}
	expected := strings.TrimSpace(patch.ExpectedUpdatedAt)
	var cur Snippet
	err := db.RunWithRetry(ctx, 5, func() error {
		now, err := s.store.SharedUTC(ctx)
		if err != nil {
			return err
		}
		if prev, ok := core.ParseUTCTimestamp(expected); ok && !now.After(prev) {
			now = prev.Add(time.Nanosecond)
		}
		return s.store.SQL.QueryRowContext(ctx, `UPDATE workbench_snippets SET
			title=COALESCE(?,title), command=COALESCE(?,command), category=COALESCE(?,category),
			description=COALESCE(?,description), updated_at=? WHERE id=? AND (?='' OR updated_at=?)
			RETURNING id,title,command,category,description,created_at,updated_at`,
			title, command, category, description, now.Format(snippetTimeFormat), cleanID, expected, expected).
			Scan(&cur.ID, &cur.Title, &cur.Command, &cur.Category, &cur.Description, &cur.CreatedAt, &cur.UpdatedAt)
	})
	if errors.Is(err, sql.ErrNoRows) {
		if expected != "" {
			var exists bool
			if err := s.store.Reader().QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM workbench_snippets WHERE id=?)", cleanID).Scan(&exists); err != nil {
				return Snippet{}, err
			}
			if exists {
				return Snippet{}, ErrSnippetConflict
			}
		}
		return Snippet{}, ErrSnippetNotFound
	}
	if err != nil {
		return Snippet{}, fmt.Errorf("更新命令书签失败: %w", err)
	}
	return cur, nil
}

// 旧调用先报告目标不存在；仅在字段无效时查询这一点，正常编辑只需一次 UPDATE。
func (s *Service) invalidSnippetPatch(ctx context.Context, id, message string) error {
	var exists bool
	if err := s.store.Reader().QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM workbench_snippets WHERE id=?)", id).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return ErrSnippetNotFound
	}
	return fmt.Errorf("%w: %s", ErrInvalidInput, message)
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
