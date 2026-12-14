-- +goose Up
-- 为 pool_nodes 新增不可变停机时间列，避免 72 小时护账与延迟出账归属复用易变列 updated_at；
-- 同步为共享流票据与共享登录防爆破表补充精准索引，消除全表扫描与高并发锁争用。
-- 以下语句均采用 SQLite 与 PostgreSQL 共同支持的标准结构变更语法，经 Goose 版本追踪保证双库幂等兼容。
ALTER TABLE pool_nodes ADD COLUMN stopped_at TEXT NOT NULL DEFAULT '';
-- 旧版备注也会改写 updated_at。只在本轮登记或重新启用后、最后更新前寻找首次停机，
-- 二次核实不延长停机窗口。保活会话回收的成功记录为 warning，普通心跳和失败事件都不算。
-- 缺乏可靠证据时固定升级前的 updated_at 作为估算上界，不修改任何已有流水。
UPDATE pool_nodes SET stopped_at=resolved.stopped_at FROM (
-- 一代导入器通过下列标记复用同一段只读查询，在源库内确定本批节点的停机时间。
-- BEGIN LEGACY_POOL_STOPS
WITH stopped AS (
    SELECT id, created_at, updated_at, stopped_at FROM pool_nodes WHERE status='stopped'
), events(id, kind, stamp) AS (
    SELECT id, 'created', trim(created_at) FROM stopped
    UNION ALL SELECT id, 'updated', trim(updated_at) FROM stopped
    UNION ALL SELECT id, 'known', trim(stopped_at) FROM stopped WHERE stopped_at<>''
    UNION ALL
    SELECT s.id, CASE WHEN a.action IN ('pool.ssh_node_started','pool.node_revived') THEN 'restart' ELSE 'stop' END,
           trim(a.created_at)
    FROM stopped s JOIN audit_logs a ON a.resource=s.id
    WHERE (a.status='ok' AND a.action IN ('pool.node_stopped','pool.node_vanished','pool.node_reconciled',
                                        'pool.ssh_node_started','pool.node_revived'))
       OR (a.status='warning' AND a.action='pool.keep_alive_session_gone')
),
-- SQLite 与 PostgreSQL 的日期转换函数不同，且标准时间文本的字典顺序受小数秒和偏移影响。
-- 先校验数字再转型，保留原始精度。无时区的旧 SQLite 时间按 UTC 解释。
parts AS MATERIALIZED (
    SELECT id, kind, stamp,
        CASE WHEN substr(stamp,20,1) IN ('.',',') THEN ltrim(substr(stamp,21),'0123456789')
             ELSE substr(stamp,20) END AS zone
    FROM events
    WHERE length(stamp)>=19 AND substr(stamp,5,1)='-' AND substr(stamp,8,1)='-'
      AND substr(stamp,11,1) IN ('T','t',' ') AND substr(stamp,14,1)=':' AND substr(stamp,17,1)=':'
      AND ltrim(substr(stamp,1,4)||substr(stamp,6,2)||substr(stamp,9,2)||substr(stamp,12,2)||
                substr(stamp,15,2)||substr(stamp,18,2),'0123456789')=''
      AND substr(stamp,6,2) BETWEEN '01' AND '12' AND substr(stamp,9,2) BETWEEN '01' AND '31'
      AND substr(stamp,12,2)<='23' AND substr(stamp,15,2)<='59' AND substr(stamp,18,2)<='59'
      AND (substr(stamp,20,1) NOT IN ('.',',') OR substr(stamp,21,1) BETWEEN '0' AND '9')
), clock_parts AS MATERIALIZED (
    SELECT id, kind, CAST(substr(stamp,1,4) AS INTEGER) AS y,
        CAST(substr(stamp,6,2) AS INTEGER) AS m, CAST(substr(stamp,9,2) AS INTEGER) AS d,
        CAST(substr(stamp,12,2) AS INTEGER)*60 + CAST(substr(stamp,15,2) AS INTEGER) -
          CASE WHEN zone IN ('','z','Z') THEN 0 ELSE
           (CASE WHEN substr(zone,1,1)='-' THEN -1 ELSE 1 END) *
            (CAST(substr(zone,2,2) AS INTEGER)*60 + CAST(substr(zone,5,2) AS INTEGER)) END AS mins,
        substr(stamp,18,2) || CASE WHEN substr(stamp,20,1) IN ('.',',') THEN
            rtrim('.'||substr(stamp,21,length(stamp)-20-length(zone)),'.0') ELSE '' END AS secs
    FROM parts
    WHERE zone IN ('','z','Z') OR (length(zone)=6 AND substr(zone,1,1) IN ('+','-') AND substr(zone,4,1)=':'
        AND ltrim(substr(zone,2,2)||substr(zone,5,2),'0123456789')=''
        AND substr(zone,2,2)<='23' AND substr(zone,5,2)<='59')
), calendar AS (
    SELECT *, CASE WHEN y%4=0 AND (y%100<>0 OR y%400=0) THEN 29 ELSE 28 END AS feb
    FROM clock_parts
), month_days AS (
    SELECT *, CASE WHEN m=2 THEN feb WHEN m IN (4,6,9,11) THEN 30 ELSE 31 END AS days_in_month,
           CASE WHEN m=3 THEN feb WHEN m IN (5,7,10,12) THEN 30 ELSE 31 END AS days_before
    FROM calendar
), shifted AS (
    SELECT *, d + CASE WHEN mins<0 THEN -1 WHEN mins>=1440 THEN 1 ELSE 0 END AS utc_day,
           (mins+1440)%1440 AS utc_mins
    FROM month_days WHERE d<=days_in_month
), utc_parts AS (
    SELECT id,kind,secs,utc_mins,
        y + CASE WHEN m=1 AND utc_day=0 THEN -1 WHEN m=12 AND utc_day>days_in_month THEN 1 ELSE 0 END AS yy,
        (m + 11 + CASE WHEN utc_day=0 THEN -1 WHEN utc_day>days_in_month THEN 1 ELSE 0 END)%12+1 AS mm,
        CASE WHEN utc_day=0 THEN days_before WHEN utc_day>days_in_month THEN 1 ELSE utc_day END AS dd
    FROM shifted
), timeline AS (
    SELECT id, kind, substr(CAST(10000+yy AS TEXT),2)||'-'||substr(CAST(100+mm AS TEXT),2)||'-'||
        substr(CAST(100+dd AS TEXT),2)||'T'||substr(CAST(100+utc_mins/60 AS TEXT),2)||':'||
        substr(CAST(100+utc_mins%60 AS TEXT),2)||':'||secs AS at_utc
    FROM utc_parts WHERE yy BETWEEN 1 AND 9999
), bounds AS (
    SELECT id, MAX(CASE WHEN kind='created' THEN at_utc END) AS started,
        MAX(CASE WHEN kind='updated' THEN at_utc END) AS edited FROM timeline GROUP BY id
), sessions AS (
    SELECT b.id,b.started,b.edited,MAX(t.at_utc) AS restarted
    FROM bounds b LEFT JOIN timeline t ON t.id=b.id AND t.kind='restart' AND t.at_utc<=b.edited
    GROUP BY b.id,b.started,b.edited
), stops AS (
    -- 筛选保留小数秒。落库与停机写入和官方流水统一采用 UTC 整秒，避免同秒的 .250Z 排在 Z 之前。
    SELECT s.id, substr(COALESCE(MAX(CASE WHEN t.kind='known' THEN t.at_utc END),
                                 MIN(CASE WHEN t.kind='stop' THEN t.at_utc END),s.edited),1,19)||'Z' AS stopped_at
    FROM sessions s LEFT JOIN timeline t ON t.id=s.id AND t.kind IN ('known','stop')
       AND t.at_utc BETWEEN s.started AND s.edited AND (s.restarted IS NULL OR t.at_utc>s.restarted)
    GROUP BY s.id,s.edited
)
SELECT n.id, COALESCE(s.stopped_at,n.updated_at) AS stopped_at
FROM stopped n LEFT JOIN stops s ON s.id=n.id
-- END LEGACY_POOL_STOPS
) AS resolved WHERE pool_nodes.id=resolved.id;
CREATE INDEX IF NOT EXISTS idx_control_stream_tickets_session_hash ON control_stream_tickets (session_hash);
CREATE INDEX IF NOT EXISTS idx_control_login_limits_attempts_expires ON control_login_limits (attempts, expires_ms);

-- +goose Down
DROP INDEX IF EXISTS idx_control_login_limits_attempts_expires;
DROP INDEX IF EXISTS idx_control_stream_tickets_session_hash;
ALTER TABLE pool_nodes DROP COLUMN stopped_at;
