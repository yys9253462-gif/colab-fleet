// Package deployments 负责节点停机和模型服务共用的部署状态与密钥回收事务。
package deployments

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// StopTarget 只携带确认要停止的部署。LogsJSON 为空时保留原日志。
type StopTarget struct {
	ID       string
	LogsJSON string
}

// StopActiveInTx 只处理回写时仍活跃的目标。密钥绑定以本次事务为准，不能使用远端清理之前的快照。
func StopActiveInTx(ctx context.Context, tx *sql.Tx, targets []StopTarget) (int, error) {
	total := 0
	// 每个目标最多 3 个参数，分批限制占位符和 CASE 长度。
	for batch := range slices.Chunk(targets, 128) {
		ids, err := stopBatch(ctx, tx, batch)
		if err != nil {
			return 0, fmt.Errorf("停止部署失败: %w", err)
		}
		if err := DisableEndedKeysInTx(ctx, tx, ids...); err != nil {
			return 0, err
		}
		total += len(ids)
	}
	return total, nil
}

func stopBatch(ctx context.Context, tx *sql.Tx, batch []StopTarget) ([]string, error) {
	var cases strings.Builder
	args := make([]any, 0, 3*len(batch))
	for _, target := range batch {
		if target.LogsJSON != "" {
			cases.WriteString(" WHEN ? THEN ?")
			args = append(args, target.ID, target.LogsJSON)
		}
	}
	query := "UPDATE recipe_deployments SET status='stopped'"
	if cases.Len() > 0 {
		query += ", logs_json=CASE id" + cases.String() + " ELSE logs_json END"
	}
	for _, target := range batch {
		args = append(args, target.ID)
	}
	query += " WHERE id IN (" + placeholders(len(batch)) + ") AND status IN (" + core.ActiveDeploymentStatusSQLIn + ") RETURNING id"
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := make([]string, 0, len(batch))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// DisableEndedKeysInTx 只接收本次已下线或失败的部署编号。密钥可能被其他节点或模式下的活跃部署继承。
func DisableEndedKeysInTx(ctx context.Context, tx *sql.Tx, ids ...string) error {
	if len(ids) == 0 {
		return nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	_, err := tx.ExecContext(ctx, `
UPDATE gateway_keys SET enabled=0
WHERE enabled=1 AND fixed_model='' AND id IN (
	SELECT api_key_id FROM recipe_deployments
	WHERE id IN (`+placeholders(len(ids))+`) AND status IN ('stopped','failed') AND api_key_id<>''
) AND NOT EXISTS (
	SELECT 1 FROM recipe_deployments d
	WHERE d.api_key_id=gateway_keys.id AND d.status IN (`+core.ActiveDeploymentStatusSQLIn+`)
)`, args...)
	if err != nil {
		return fmt.Errorf("停用部署专属网关密钥失败: %w", err)
	}
	return nil
}

func placeholders(n int) string {
	return strings.Repeat("?,", n-1) + "?"
}
