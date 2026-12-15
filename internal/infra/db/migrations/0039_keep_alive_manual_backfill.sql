-- +goose Up
-- 0038 按节点当前的保活值回填手动选择。节点停机时保活会被清零，
-- 用户开过保活、之后停机的节点因此被误记成「手动关闭」。
-- 改按该节点最新一条手动开关审计重新回填。元数据由 Go 的 json.Marshal 写入，
-- 键按字母序且无空格，可用文本匹配兼容 SQLite 与 PostgreSQL。
UPDATE pool_nodes SET keep_alive_manual = CASE WHEN (
    SELECT a.metadata_json FROM audit_logs a
    WHERE a.resource = pool_nodes.id AND a.action = 'pool.keep_alive_updated' AND a.status = 'ok'
    ORDER BY a.created_at DESC, a.id DESC LIMIT 1
) LIKE '%"enabled":true%' THEN 1 ELSE 0 END
WHERE keep_alive_manual IS NOT NULL AND id IN (
    SELECT resource FROM audit_logs WHERE action = 'pool.keep_alive_updated' AND status = 'ok'
);

-- +goose Down
-- 回填只修正数据，不改变结构，回退时保留修正后的值。
SELECT 1;
