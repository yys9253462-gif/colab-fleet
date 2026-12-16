-- +goose Up
-- 纠正 0039 依赖原始时间戳字典序选错旧审计（空格、小数秒、非零时区偏移），
-- 以及精确去空格匹配与 ELSE 0 将一代带空格元数据或无 enabled 键的在线保活节点误覆写为手动关闭的问题。
-- 不改写 accounts.inventory_observation：0035 之后该列由运行时以 InventoryObservation 格式维护
-- （observed_at、unlocated、notified_at 等），用同步审计元数据覆盖会抹掉未定位实例告警。
-- 本迁移严格双库兼容（SQLite / PostgreSQL）且重复执行幂等。

UPDATE pool_nodes SET keep_alive_manual = CASE
    WHEN replace(COALESCE(resolved.metadata_json, ''), ' ', '') LIKE '%"enabled":true%' THEN 1
    WHEN replace(COALESCE(resolved.metadata_json, ''), ' ', '') LIKE '%"enabled":false%' THEN 0
    WHEN pool_nodes.keep_alive_enabled = 1 THEN 1
    ELSE pool_nodes.keep_alive_manual
END
FROM (
WITH base AS (
    SELECT id, resource, metadata_json, trim(created_at) AS stamp
    FROM audit_logs
    WHERE action = 'pool.keep_alive_updated' AND status = 'ok'
), parts AS MATERIALIZED (
    SELECT id, stamp,
        CASE WHEN substr(stamp,20,1) IN ('.',',') THEN ltrim(substr(stamp,21),'0123456789')
             ELSE substr(stamp,20) END AS zone
    FROM base
    WHERE length(stamp)>=19 AND substr(stamp,5,1)='-' AND substr(stamp,8,1)='-'
      AND substr(stamp,11,1) IN ('T','t',' ') AND substr(stamp,14,1)=':' AND substr(stamp,17,1)=':'
      AND ltrim(substr(stamp,1,4)||substr(stamp,6,2)||substr(stamp,9,2)||substr(stamp,12,2)||
                substr(stamp,15,2)||substr(stamp,18,2),'0123456789')=''
      AND substr(stamp,6,2) BETWEEN '01' AND '12' AND substr(stamp,9,2) BETWEEN '01' AND '31'
      AND substr(stamp,12,2)<='23' AND substr(stamp,15,2)<='59' AND substr(stamp,18,2)<='59'
      AND (substr(stamp,20,1) NOT IN ('.',',') OR substr(stamp,21,1) BETWEEN '0' AND '9')
), clock_parts AS MATERIALIZED (
    SELECT id,
        CAST(substr(stamp,1,4) AS INTEGER) AS y,
        CAST(substr(stamp,6,2) AS INTEGER) AS m,
        CAST(substr(stamp,9,2) AS INTEGER) AS d,
        CAST(substr(stamp,12,2) AS INTEGER)*60 + CAST(substr(stamp,15,2) AS INTEGER) -
          CASE WHEN zone IN ('','z','Z') THEN 0 ELSE
           (CASE WHEN substr(zone,1,1)='-' THEN -1 ELSE 1 END) *
            (CAST(substr(zone,2,2) AS INTEGER)*60 +
             CAST(CASE WHEN length(zone)=6 THEN substr(zone,5,2) ELSE substr(zone,4,2) END AS INTEGER)) END AS mins,
        substr(stamp,18,2) || CASE WHEN substr(stamp,20,1) IN ('.',',') THEN
            rtrim('.'||substr(stamp,21,length(stamp)-20-length(zone)),'.0') ELSE '' END AS secs
    FROM parts
    WHERE zone IN ('','z','Z')
       OR (length(zone)=6 AND substr(zone,1,1) IN ('+','-') AND substr(zone,4,1)=':'
           AND ltrim(substr(zone,2,2)||substr(zone,5,2),'0123456789')=''
           AND substr(zone,2,2)<='23' AND substr(zone,5,2)<='59')
       OR (length(zone)=5 AND substr(zone,1,1) IN ('+','-')
           AND ltrim(substr(zone,2,4),'0123456789')=''
           AND substr(zone,2,2)<='23' AND substr(zone,4,2)<='59')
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
    SELECT id, secs, utc_mins,
        y + CASE WHEN m=1 AND utc_day=0 THEN -1 WHEN m=12 AND utc_day>days_in_month THEN 1 ELSE 0 END AS yy,
        (m + 11 + CASE WHEN utc_day=0 THEN -1 WHEN utc_day>days_in_month THEN 1 ELSE 0 END)%12+1 AS mm,
        CASE WHEN utc_day=0 THEN days_before WHEN utc_day>days_in_month THEN 1 ELSE utc_day END AS dd
    FROM shifted
), norm AS (
    SELECT id,
        substr(CAST(10000+yy AS TEXT),2)||'-'||substr(CAST(100+mm AS TEXT),2)||'-'||
        substr(CAST(100+dd AS TEXT),2)||'T'||substr(CAST(100+utc_mins/60 AS TEXT),2)||':'||
        substr(CAST(100+utc_mins%60 AS TEXT),2)||':'||secs AS at_utc
    FROM utc_parts WHERE yy BETWEEN 1 AND 9999
), ranked AS (
    SELECT b.resource, b.metadata_json,
        ROW_NUMBER() OVER (PARTITION BY b.resource ORDER BY COALESCE(n.at_utc, b.stamp) DESC, b.id DESC) AS rn
    FROM base b LEFT JOIN norm n ON n.id = b.id
)
SELECT resource, metadata_json FROM ranked WHERE rn = 1
) AS resolved
WHERE pool_nodes.id = resolved.resource AND pool_nodes.keep_alive_manual IS NOT NULL;

-- +goose Down
-- 本迁移仅修正历史回填数据，不改变表结构，回退时保留修正后的值。
SELECT 1;
