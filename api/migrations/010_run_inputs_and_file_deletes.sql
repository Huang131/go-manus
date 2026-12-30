-- 保存客户端本次选择，空串代表 Auto。旧消息没有可追溯的显式选择。
ALTER TABLE messages ADD COLUMN IF NOT EXISTS requested_model_id TEXT NOT NULL DEFAULT '';

-- 文件行和删除任务在同一条 SQL 里变更。对象 key 由不可复用的文件 UUID 构成。
CREATE TABLE IF NOT EXISTS pending_object_deletes (
    object_key TEXT PRIMARY KEY,
    last_attempt_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_pending_object_deletes_attempt ON pending_object_deletes(last_attempt_at, object_key);
