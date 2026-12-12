package recipes

import (
	"context"
	"database/sql"
	"fmt"
	"unicode/utf8"

	"github.com/google/uuid"
)

const maxRecipeNameChars = 100

func validRecipeName(name string) bool {
	return name != "" && utf8.RuneCountInString(name) <= maxRecipeNameChars && !hasDisallowedControl(name, false)
}

func cloneNameWithSuffix(base, suffix string) string {
	runes := []rune(base)
	return string(runes[:min(len(runes), maxRecipeNameChars-utf8.RuneCountInString(suffix))]) + suffix
}

// 调用方持有写锁。一次查询所有候选名共用的前缀，只读取名称，不读取工作流。
func availableCloneName(ctx context.Context, tx *sql.Tx, base string) (string, error) {
	runes := []rune(base)
	// 现有最长后缀为连字符加四位随机编号。
	n := min(len(runes), maxRecipeNameChars-5)
	rows, err := tx.QueryContext(ctx, "SELECT name FROM recipes WHERE substr(name, 1, ?) = ?", n, string(runes[:n]))
	if err != nil {
		return "", err
	}
	defer rows.Close()
	used := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return "", err
		}
		used[name] = true
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if !used[base] {
		return base, nil
	}
	for i := 2; i <= 50; i++ {
		if name := cloneNameWithSuffix(base, fmt.Sprintf(" #%d", i)); !used[name] {
			return name, nil
		}
	}
	for i := 0; i < 16; i++ {
		if name := cloneNameWithSuffix(base, "-"+uuid.NewString()[:4]); !used[name] {
			return name, nil
		}
	}
	return "", fmt.Errorf("%w: 同名副本过多，请指定其他名称", ErrConflict)
}
