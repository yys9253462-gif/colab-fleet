-- +goose Up
-- O-07：消除模型部署分页列表与后台启动巡检的临时排序树（SQLite 与 PostgreSQL 通用）。
CREATE INDEX IF NOT EXISTS idx_deployments_mode_created_id ON recipe_deployments(mode, created_at DESC, id DESC);

-- O-08：为常规干净库的非规范时间前置探针与慢路径读取补建双库通用 0/1 表达式索引，消除全量历史行线性扫描。
-- 表达式须与 internal/domain/ledger/timeline_order.go 中 utcTimelineCanonicalFlagSQL 逐字保持一致。
CREATE INDEX IF NOT EXISTS idx_ledger_canonical_flag_mode ON ledger_records((
CASE WHEN (CASE WHEN length(created_at) >= 19
 AND substr(created_at,5,1)='-' AND substr(created_at,8,1)='-'
 AND substr(created_at,11,1) IN ('T',' ') AND substr(created_at,14,1)=':' AND substr(created_at,17,1)=':'
 AND ltrim(substr(created_at,1,4)||substr(created_at,6,2)||substr(created_at,9,2)||
           substr(created_at,12,2)||substr(created_at,15,2)||substr(created_at,18,2), '0123456789')=''
 AND substr(created_at,6,2) BETWEEN '01' AND '12' AND substr(created_at,9,2) BETWEEN '01' AND '31'
 AND substr(created_at,12,2)<='23' AND substr(created_at,15,2)<='59' AND substr(created_at,18,2)<='59'
 AND (substr(created_at,20) IN ('','Z','+00:00','-00:00') OR
      (substr(created_at,20,1) IN ('.',',') AND substr(created_at,21,1) BETWEEN '0' AND '9'
       AND ltrim(substr(created_at,21),'0123456789') IN ('','Z','+00:00','-00:00')))
 THEN NOT (substr(created_at,6,2) IN ('04','06','09','11') AND substr(created_at,9,2)='31')
 AND NOT (substr(created_at,6,2)='02' AND (substr(created_at,9,2)>'29' OR
     (substr(created_at,9,2)='29' AND (CAST(substr(created_at,1,4) AS INTEGER)%4<>0 OR
         (substr(created_at,3,2)='00' AND CAST(substr(created_at,1,4) AS INTEGER)%400<>0))))) ELSE FALSE END) THEN 1 ELSE 0 END
), mode);

CREATE INDEX IF NOT EXISTS idx_audit_canonical_flag_action ON audit_logs((
CASE WHEN (CASE WHEN length(created_at) >= 19
 AND substr(created_at,5,1)='-' AND substr(created_at,8,1)='-'
 AND substr(created_at,11,1) IN ('T',' ') AND substr(created_at,14,1)=':' AND substr(created_at,17,1)=':'
 AND ltrim(substr(created_at,1,4)||substr(created_at,6,2)||substr(created_at,9,2)||
           substr(created_at,12,2)||substr(created_at,15,2)||substr(created_at,18,2), '0123456789')=''
 AND substr(created_at,6,2) BETWEEN '01' AND '12' AND substr(created_at,9,2) BETWEEN '01' AND '31'
 AND substr(created_at,12,2)<='23' AND substr(created_at,15,2)<='59' AND substr(created_at,18,2)<='59'
 AND (substr(created_at,20) IN ('','Z','+00:00','-00:00') OR
      (substr(created_at,20,1) IN ('.',',') AND substr(created_at,21,1) BETWEEN '0' AND '9'
       AND ltrim(substr(created_at,21),'0123456789') IN ('','Z','+00:00','-00:00')))
 THEN NOT (substr(created_at,6,2) IN ('04','06','09','11') AND substr(created_at,9,2)='31')
 AND NOT (substr(created_at,6,2)='02' AND (substr(created_at,9,2)>'29' OR
     (substr(created_at,9,2)='29' AND (CAST(substr(created_at,1,4) AS INTEGER)%4<>0 OR
         (substr(created_at,3,2)='00' AND CAST(substr(created_at,1,4) AS INTEGER)%400<>0))))) ELSE FALSE END) THEN 1 ELSE 0 END
), action);

-- +goose Down
DROP INDEX IF EXISTS idx_audit_canonical_flag_action;
DROP INDEX IF EXISTS idx_ledger_canonical_flag_mode;
DROP INDEX IF EXISTS idx_deployments_mode_created_id;
