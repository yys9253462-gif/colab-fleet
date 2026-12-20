// Package deployments 负责节点停机和模型服务共用的部署状态与密钥回收事务。
package deployments

import (
	"context"
	"database/sql"
	"encoding/json"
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

// UpgradedKeyConditionSQL 识别已被管理员放宽升级为全模型、多模型或含 MCP/通配权限的密钥，
// 这类密钥可能同时服务其他模型或外部智能体客户端，原部署结束或固定密钥合并时不得自动停用。
// 兼容空格/换行/回车/制表符格式化 JSON（使用跨 SQLite/PostgreSQL 通用的单引号字面量），并对 scopes_json 执行大小写不敏感匹配。
const UpgradedKeyConditionSQL = "(" +
	"REPLACE(REPLACE(REPLACE(REPLACE(TRIM(COALESCE(gateway_keys.allowed_models_json,'')),' ',''),'\t',''),'\n',''),'\r','') IN ('','[]')" +
	" OR REPLACE(REPLACE(REPLACE(REPLACE(COALESCE(gateway_keys.allowed_models_json,''),' ',''),'\t',''),'\n',''),'\r','') LIKE '%\",\"%'" +
	" OR LOWER(REPLACE(REPLACE(REPLACE(REPLACE(COALESCE(gateway_keys.scopes_json,''),' ',''),'\t',''),'\n',''),'\r','')) LIKE '%\"mcp\"%'" +
	" OR LOWER(REPLACE(REPLACE(REPLACE(REPLACE(COALESCE(gateway_keys.scopes_json,''),' ',''),'\t',''),'\n',''),'\r','')) LIKE '%\"mcp_read\"%'" +
	" OR LOWER(REPLACE(REPLACE(REPLACE(REPLACE(COALESCE(gateway_keys.scopes_json,''),' ',''),'\t',''),'\n',''),'\r','')) LIKE '%\"*\"%'" +
	")"

// SingleModelAllowedNormalized 返回单模型白名单 JSON 去空白转小写后的规范串，
// 使用标准 JSON 编码安全转义含引号或反斜杠的模型名，与 SQL 侧单模型白名单比对保持同源口径。
func SingleModelAllowedNormalized(model string) string {
	clean := strings.ReplaceAll(strings.TrimSpace(model), " ", "")
	raw, err := json.Marshal([]string{clean})
	if err != nil {
		return strings.ToLower(`["` + clean + `"]`)
	}
	return strings.ToLower(string(raw))
}

// UpgradedOrReboundKeyConditionSQL 在 UpgradedKeyConditionSQL 基础上额外识别白名单已不再仅授权当前模型的密钥，
// 调用方须在条件位置绑定一个由 SingleModelAllowedNormalized 生成的规范字符串参数。
const UpgradedOrReboundKeyConditionSQL = "(" + UpgradedKeyConditionSQL +
	" OR LOWER(REPLACE(REPLACE(REPLACE(REPLACE(TRIM(COALESCE(gateway_keys.allowed_models_json,'')),' ',''),'\t',''),'\n',''),'\r','')) <> ?" +
	")"

// DisableEndedKeysInTx 只接收本次已下线或失败的部署编号。密钥可能被其他节点或模式下的活跃部署继承，
// 也可能已被管理员放宽为全模型、多模型白名单、改绑他模型或追加 MCP 权限而脱离单模型专属回收范围。
// 单条原子 UPDATE 同步解决 P1-041（S64-A16-01）三重缺陷并严控批量回写 SQL 次数：
// 1. 要求存在至少一条非空 model_name 的已结束部署命中白名单，空 model_name 不得绕过改绑保护误停改绑他模型的活跃密钥；
// 2. 剥离空白符时同步覆盖空格、制表符、换行与回车（兼容多行格式化白名单）；
// 3. 兼容 json.Marshal 生成的 \u0026/\u003c/\u003e 与反斜杠/双引号转义，避免含 & 等特殊字符的单模型密钥漏停。
func DisableEndedKeysInTx(ctx context.Context, tx *sql.Tx, ids ...string) error {
	if len(ids) == 0 {
		return nil
	}
	const normAllowedSQL = "REPLACE(REPLACE(REPLACE(LOWER(REPLACE(REPLACE(REPLACE(REPLACE(TRIM(COALESCE(gateway_keys.allowed_models_json,'')),' ',''),'\t',''),'\n',''),'\r','')),'\\u0026','&'),'\\u003c','<'),'\\u003e','>')"
	const normDepModelSQL = `LOWER('["' || REPLACE(REPLACE(REPLACE(TRIM(d.model_name),' ',''),'\','\\'),'"','\"') || '"]')`
	for batch := range slices.Chunk(ids, 128) {
		args := make([]any, 0, len(batch)*3)
		for range 3 {
			for _, id := range batch {
				args = append(args, id)
			}
		}
		inList := placeholders(len(batch))
		_, err := tx.ExecContext(ctx, `
UPDATE gateway_keys SET enabled=0
WHERE enabled=1 AND fixed_model='' AND NOT `+UpgradedKeyConditionSQL+`
AND id IN (
	SELECT api_key_id FROM recipe_deployments
	WHERE id IN (`+inList+`) AND status IN ('stopped','failed') AND api_key_id<>''
) AND NOT EXISTS (
	SELECT 1 FROM recipe_deployments d
	WHERE d.api_key_id=gateway_keys.id AND d.status IN (`+core.ActiveDeploymentStatusSQLIn+`)
) AND EXISTS (
	SELECT 1 FROM recipe_deployments d
	WHERE d.id IN (`+inList+`) AND d.api_key_id=gateway_keys.id
	  AND d.status IN ('stopped','failed') AND TRIM(COALESCE(d.model_name,''))<>''
	  AND `+normAllowedSQL+` = `+normDepModelSQL+`
) AND NOT EXISTS (
	SELECT 1 FROM recipe_deployments d
	WHERE d.id IN (`+inList+`) AND d.api_key_id=gateway_keys.id
	  AND d.status IN ('stopped','failed') AND TRIM(COALESCE(d.model_name,''))<>''
	  AND `+normAllowedSQL+` <> `+normDepModelSQL+`
)`, args...)
		if err != nil {
			return fmt.Errorf("停用部署专属网关密钥失败: %w", err)
		}
	}
	return nil
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?,", n-1) + "?"
}
