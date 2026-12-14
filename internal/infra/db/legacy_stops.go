package db

import (
	"errors"
	"strings"
)

// LegacyPoolStopsSQL 提取 0032 中只读的停机时间查询，让导入和原地升级始终使用相同的判定规则。
// 标记缺失时中止导入，避免执行迁移文件中的其他语句。
func LegacyPoolStopsSQL() (string, error) {
	raw, err := embeddedMigrations.ReadFile("migrations/0032_stop_times_gpu_revisions.sql")
	if err != nil {
		return "", err
	}
	_, rest, start := strings.Cut(string(raw), "-- BEGIN LEGACY_POOL_STOPS")
	query, _, end := strings.Cut(rest, "-- END LEGACY_POOL_STOPS")
	if !start || !end || strings.Contains(query, ";") {
		return "", errors.New("0032 的历史停机时间查询缺少界标或包含多条语句")
	}
	return query, nil
}
