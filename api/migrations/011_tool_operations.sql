-- 工具副作用登记：先记录一次调用，再允许执行器提交 succeeded/failed。
-- arguments_fingerprint 只保存参数摘要，不保存工具参数原文。

CREATE TABLE IF NOT EXISTS tool_operations (
    run_id                VARCHAR(255) NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    call_id               VARCHAR(255) NOT NULL,
    function_name         VARCHAR(255) NOT NULL,
    arguments_fingerprint VARCHAR(255) NOT NULL,
    outcome               VARCHAR(32) NOT NULL DEFAULT 'outcome_unknown',
    created_at            TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at            TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    finished_at           TIMESTAMP(6),
    PRIMARY KEY (run_id, call_id),
    CONSTRAINT chk_tool_operations_outcome CHECK (outcome IN ('outcome_unknown', 'succeeded', 'failed'))
);

CREATE INDEX IF NOT EXISTS idx_tool_operations_run_created_at
    ON tool_operations (run_id, created_at, call_id);

COMMENT ON TABLE tool_operations IS 'Run 工具副作用登记与最终结果，不保存工具参数原文';
COMMENT ON COLUMN tool_operations.arguments_fingerprint IS '工具参数摘要或哈希，用于审计和幂等核对';
