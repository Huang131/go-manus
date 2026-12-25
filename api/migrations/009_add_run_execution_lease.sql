-- 跨实例执行租约：同一 Run 同一时刻只能由一个实例持有执行权。
-- execution_fence 单调递增，用于拒绝租约过期后的迟到写入。

ALTER TABLE runs
    ADD COLUMN IF NOT EXISTS execution_owner VARCHAR(255),
    ADD COLUMN IF NOT EXISTS execution_lease_until TIMESTAMP(6),
    ADD COLUMN IF NOT EXISTS execution_fence BIGINT NOT NULL DEFAULT 0;

CREATE INDEX IF NOT EXISTS idx_runs_execution_lease
    ON runs (status, execution_lease_until);
