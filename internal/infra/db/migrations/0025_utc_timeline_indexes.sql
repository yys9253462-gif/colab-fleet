-- +goose Up
-- 不改历史原文。账本按模式和 UTC 排序键检索；审计不区分模式。
CREATE INDEX IF NOT EXISTS idx_ledger_mode_timeline ON ledger_records(mode, (
CASE WHEN length(created_at) >= 19
 AND substr(created_at,5,1)='-' AND substr(created_at,8,1)='-'
 AND substr(created_at,11,1) IN ('T',' ') AND substr(created_at,14,1)=':' AND substr(created_at,17,1)=':'
 AND ltrim(substr(created_at,1,4)||substr(created_at,6,2)||substr(created_at,9,2)||
           substr(created_at,12,2)||substr(created_at,15,2)||substr(created_at,18,2), '0123456789')=''
 AND substr(created_at,6,2) BETWEEN '01' AND '12' AND substr(created_at,9,2) BETWEEN '01' AND '31'
 AND substr(created_at,12,2)<='23' AND substr(created_at,15,2)<='59' AND substr(created_at,18,2)<='59'
 AND (substr(created_at,20) IN ('','Z','+00:00','-00:00') OR
      (substr(created_at,20,1) IN ('.',',') AND substr(created_at,21,1) BETWEEN '0' AND '9'
       AND ltrim(substr(created_at,21),'0123456789') IN ('','Z','+00:00','-00:00')))
 THEN CASE
      WHEN substr(created_at,6,2) IN ('04','06','09','11') AND substr(created_at,9,2)='31' THEN created_at
      WHEN substr(created_at,6,2)='02' AND (substr(created_at,9,2)>'29' OR
          (substr(created_at,9,2)='29' AND (CAST(substr(created_at,1,4) AS INTEGER)%4<>0 OR
              (substr(created_at,3,2)='00' AND CAST(substr(created_at,1,4) AS INTEGER)%400<>0)))) THEN created_at
      ELSE replace(substr(created_at,1,19),' ','T') ||
           rtrim(replace(replace(replace(replace(substr(created_at,20),'Z',''),'+00:00',''),'-00:00',''),',','.'),'.0') END
 ELSE created_at END
) DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_audit_timeline ON audit_logs((
CASE WHEN length(created_at) >= 19
 AND substr(created_at,5,1)='-' AND substr(created_at,8,1)='-'
 AND substr(created_at,11,1) IN ('T',' ') AND substr(created_at,14,1)=':' AND substr(created_at,17,1)=':'
 AND ltrim(substr(created_at,1,4)||substr(created_at,6,2)||substr(created_at,9,2)||
           substr(created_at,12,2)||substr(created_at,15,2)||substr(created_at,18,2), '0123456789')=''
 AND substr(created_at,6,2) BETWEEN '01' AND '12' AND substr(created_at,9,2) BETWEEN '01' AND '31'
 AND substr(created_at,12,2)<='23' AND substr(created_at,15,2)<='59' AND substr(created_at,18,2)<='59'
 AND (substr(created_at,20) IN ('','Z','+00:00','-00:00') OR
      (substr(created_at,20,1) IN ('.',',') AND substr(created_at,21,1) BETWEEN '0' AND '9'
       AND ltrim(substr(created_at,21),'0123456789') IN ('','Z','+00:00','-00:00')))
 THEN CASE
      WHEN substr(created_at,6,2) IN ('04','06','09','11') AND substr(created_at,9,2)='31' THEN created_at
      WHEN substr(created_at,6,2)='02' AND (substr(created_at,9,2)>'29' OR
          (substr(created_at,9,2)='29' AND (CAST(substr(created_at,1,4) AS INTEGER)%4<>0 OR
              (substr(created_at,3,2)='00' AND CAST(substr(created_at,1,4) AS INTEGER)%400<>0)))) THEN created_at
      ELSE replace(substr(created_at,1,19),' ','T') ||
           rtrim(replace(replace(replace(replace(substr(created_at,20),'Z',''),'+00:00',''),'-00:00',''),',','.'),'.0') END
 ELSE created_at END
) DESC, id DESC);

-- +goose Down
DROP INDEX IF EXISTS idx_audit_timeline;
DROP INDEX IF EXISTS idx_ledger_mode_timeline;
