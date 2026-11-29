-- 254_create_media_creation_records.sql
-- 独立持久化表：存储新媒体类目（如 Seedream）同步/异步创作记录与全站异步媒体任务记录。
-- 完全独立于高频超大表 usage_logs，异步写入，不阻塞网关转发。

CREATE TABLE IF NOT EXISTS media_creation_records (
    id                BIGSERIAL PRIMARY KEY,
    user_id           BIGINT NOT NULL,
    api_key_id        BIGINT NOT NULL,
    group_id          BIGINT,
    platform          VARCHAR(50) NOT NULL,
    media_type        VARCHAR(20) NOT NULL DEFAULT 'image', -- image | video | audio
    mode              VARCHAR(16) NOT NULL DEFAULT 'sync',  -- sync | async
    task_id           VARCHAR(128) NOT NULL DEFAULT '',
    request_id        VARCHAR(128) NOT NULL DEFAULT '',
    requested_model   VARCHAR(150) NOT NULL,
    upstream_model    VARCHAR(150) NOT NULL DEFAULT '',
    prompt_summary    TEXT NOT NULL DEFAULT '',
    size              VARCHAR(64) NOT NULL DEFAULT '',
    input_image_count INTEGER NOT NULL DEFAULT 0,
    output_count      INTEGER NOT NULL DEFAULT 0,
    status            VARCHAR(24) NOT NULL DEFAULT 'processing', -- queued | processing | succeeded | failed | indeterminate
    progress          SMALLINT NOT NULL DEFAULT 0,
    assets            JSONB NOT NULL DEFAULT '[]'::jsonb,
    duration_ms       INTEGER,
    rate_multiplier   NUMERIC(10,4) NOT NULL DEFAULT 1.0,
    total_cost        NUMERIC(20,10) NOT NULL DEFAULT 0,
    actual_cost       NUMERIC(20,10) NOT NULL DEFAULT 0,
    error_message     TEXT NOT NULL DEFAULT '',
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    completed_at      TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_media_creation_records_user_created
    ON media_creation_records (user_id, created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_media_creation_records_user_type_created
    ON media_creation_records (user_id, media_type, created_at DESC, id DESC);

CREATE UNIQUE INDEX IF NOT EXISTS idx_media_creation_records_task_id
    ON media_creation_records (task_id)
    WHERE task_id <> '';

CREATE INDEX IF NOT EXISTS idx_media_creation_records_created_at
    ON media_creation_records (created_at);
