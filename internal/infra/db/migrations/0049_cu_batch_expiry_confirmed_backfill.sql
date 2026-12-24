-- +goose Up
-- 补齐迁移 0048 对真实历史截止日的证据核实回填（SQLite 与 PostgreSQL 双库兼容、重复执行幂等）：
-- 仅在存在可信证据时将历史批次确认标记置为 1；所有官方自动同步批、同秒伴生结转批、
-- 建号默认批、失败审计及未知来源历史批均保持 0（待核实），严禁盲目确认导致误清零。
-- 可信证据（须同时满足非系统盲写备注且 expires_at 非空）：
-- 1. audit_logs 存在同账号、同 UTC 秒且 status='ok' 的 account.batch_add 审计记录；
-- 2. 批次编号显式记录在所属账号 last_cu_official_snapshot 的 manual_batch_ids 数组中。
UPDATE cu_batches
SET expiry_confirmed = 1
WHERE expiry_confirmed = 0
  AND trim(COALESCE(expires_at, '')) <> ''
  AND note NOT IN (
      '谷歌官方首次同步余额',
      '谷歌官方余额增额同步',
      '谷歌官方余额回补同步',
      '初始余额结转批次',
      '账号初始余额批次'
  )
  AND (
      (
          length(trim(COALESCE(granted_at, ''))) >= 19
          AND EXISTS (
              SELECT 1
              FROM audit_logs a
              WHERE a.action = 'account.batch_add'
                AND a.status = 'ok'
                AND a.resource = cu_batches.account_id
                AND length(trim(COALESCE(a.created_at, ''))) >= 19
                AND substr(replace(trim(a.created_at), ' ', 'T'), 1, 19) = substr(replace(trim(cu_batches.granted_at), ' ', 'T'), 1, 19)
          )
      )
      OR (
          trim(COALESCE(cu_batches.id, '')) <> ''
          AND EXISTS (
              SELECT 1
              FROM accounts acc
              WHERE acc.id = cu_batches.account_id
                AND (
                    replace(COALESCE(acc.last_cu_official_snapshot, ''), ' ', '')
                        LIKE '%"manual_batch_ids":[%"' || replace(replace(replace(cu_batches.id, '!', '!!'), '%', '!%'), '_', '!_') || '",%' ESCAPE '!'
                    OR replace(COALESCE(acc.last_cu_official_snapshot, ''), ' ', '')
                        LIKE '%"manual_batch_ids":[%"' || replace(replace(replace(cu_batches.id, '!', '!!'), '%', '!%'), '_', '!_') || '"]%' ESCAPE '!'
                )
                AND replace(COALESCE(acc.last_cu_official_snapshot, ''), ' ', '')
                    NOT LIKE '%"manual_batch_ids":[%]%"' || replace(replace(replace(cu_batches.id, '!', '!!'), '%', '!%'), '_', '!_') || '",%' ESCAPE '!'
                AND replace(COALESCE(acc.last_cu_official_snapshot, ''), ' ', '')
                    NOT LIKE '%"manual_batch_ids":[%]%"' || replace(replace(replace(cu_batches.id, '!', '!!'), '%', '!%'), '_', '!_') || '"]%' ESCAPE '!'
          )
      )
  );

-- +goose Down
-- 本迁移仅按可信证据回填历史确认标记，不改变表结构，回退时保留已核实状态。
SELECT 1;
