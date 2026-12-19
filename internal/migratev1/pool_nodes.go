package migratev1

import (
	"context"
	"slices"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 按一代源库的同一只读快照取节点与审计，绝不借用目标库同编号节点的审计。
// 即使源表没有 stopped_at 也把它纳入本次 UPSERT，避免活动卡沿用旧一轮的停机时间。
func legacyPoolNodeSelect(ctx context.Context, src sqlQuerier, cols []string) (string, []string, error) {
	times, err := db.LegacyPoolStopsSQL()
	if err != nil {
		return "", nil, err
	}
	auditCols, _, err := inspectTableColumns(ctx, src, "audit_logs")
	if err != nil {
		return "", nil, err
	}
	audit := "SELECT resource, action, status, created_at FROM main.audit_logs"
	for _, col := range []string{"resource", "action", "status", "created_at"} {
		if !slices.Contains(auditCols, col) {
			// 无审计表或缺少核验字段，只能采用本行已有的停机时间或最后更新上界。
			audit = "SELECT NULL AS resource, NULL AS action, NULL AS status, NULL AS created_at WHERE 0"
			break
		}
	}
	known := "''"
	if slices.Contains(cols, "stopped_at") {
		known = "stopped_at"
	} else {
		cols = append(slices.Clone(cols), "stopped_at")
	}
	fields := make([]string, len(cols))
	for i, col := range cols {
		switch col {
		case "stopped_at":
			fields[i] = "COALESCE(s.stopped_at, '')"
		case "created_at", "updated_at":
			fields[i] = "COALESCE(n." + quoteSQLIdent(col) + ", '')"
		default:
			fields[i] = "n." + quoteSQLIdent(col)
		}
	}
	// 一代部分表没有时钟列，目标表要求非空。保留未知时间为空串，不借用导入时刻。
	clock := func(col string) string {
		if slices.Contains(cols, col) {
			return "COALESCE(" + quoteSQLIdent(col) + ",'') AS " + quoteSQLIdent(col)
		}
		cols = append(cols, col)
		fields = append(fields, "''")
		return "'' AS " + quoteSQLIdent(col)
	}
	created, updated := clock("created_at"), clock("updated_at")
	query := `WITH pool_nodes AS (
        SELECT id, status, ` + created + ", " + updated + `, ` + known + ` AS stopped_at FROM main.pool_nodes
    ), audit_logs AS (` + audit + `)
    SELECT ` + strings.Join(fields, ", ") + ` FROM main.pool_nodes AS n
    LEFT JOIN (` + times + `) AS s ON s.id=n.id`
	return query, cols, nil
}
