-- +goose Up
-- 与心跳签发和令牌刷新独立，跨进程排序显卡采样。
ALTER TABLE pool_nodes ADD COLUMN gpu_revision BIGINT NOT NULL DEFAULT 0;
ALTER TABLE pool_nodes ADD COLUMN gpu_sample_revision BIGINT NOT NULL DEFAULT 0;
-- 0031 缺少时间证据时使用 updated_at 兜底。只纠正有成功审计支持的兜底值，
-- 不重新结算、不写流水或余额。导入使用 stopped_at，优先保留源库有效时间。
UPDATE pool_nodes SET stopped_at=resolved.corrected FROM (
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
    FROM bounds b LEFT JOIN timeline t ON t.id=b.id AND t.kind='restart' AND (b.edited IS NULL OR b.started>b.edited OR t.at_utc<=b.edited)
    GROUP BY b.id,b.started,b.edited
), stops AS (
    -- 筛选保留小数秒。落库与停机写入和官方流水统一采用 UTC 整秒，避免同秒的 .250Z 排在 Z 之前。
    SELECT s.id, s.edited,
           MAX(CASE WHEN t.kind='known' THEN t.at_utc END) AS known,
           COALESCE(MIN(CASE WHEN t.kind='stop' AND (s.restarted IS NULL OR t.at_utc>s.restarted)
                             THEN t.at_utc END),
                    MIN(CASE WHEN t.kind='stop' AND t.at_utc=s.restarted THEN t.at_utc END)) AS confirmed
    FROM sessions s LEFT JOIN timeline t ON t.id=s.id AND t.kind IN ('known','stop')
       AND (s.started IS NULL OR t.at_utc>=s.started)
       AND (s.edited IS NULL OR s.started>s.edited OR t.at_utc<=s.edited)
       AND (s.restarted IS NULL OR t.at_utc>=s.restarted)
    GROUP BY s.id,s.edited
)
SELECT n.id, COALESCE(substr(COALESCE(s.known,s.confirmed,s.edited),1,19)||'Z',n.updated_at) AS stopped_at,
       CASE WHEN s.known IS NULL OR substr(s.known,1,19)=substr(s.edited,1,19)
            THEN substr(s.confirmed,1,19)||'Z' END AS corrected
FROM stopped n LEFT JOIN stops s ON s.id=n.id
-- END LEGACY_POOL_STOPS
) AS resolved WHERE pool_nodes.id=resolved.id AND resolved.corrected IS NOT NULL
    AND pool_nodes.stopped_at<>resolved.corrected;

-- +goose Down
-- 纠正过的停机时间仍兼容 0031；回退不重新引入错误时间。
ALTER TABLE pool_nodes DROP COLUMN gpu_sample_revision;
ALTER TABLE pool_nodes DROP COLUMN gpu_revision;
