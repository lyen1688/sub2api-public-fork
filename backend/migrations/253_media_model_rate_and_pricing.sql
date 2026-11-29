-- 253_media_model_rate_and_pricing.sql
-- 1) groups 增加 model_rate_multipliers JSONB（可空，PG 11+ 元数据级操作，零表重写）
--    用于图片/视频/语音等媒体分组按具体模型配置独立倍率，未配置回退分组默认倍率。
-- 2) channel_model_pricing 增加 per_input_image_price 与 free_input_image_count（可空，零表重写）
--    用于 image 计费模式的「输入图按张 + 输出图按张/分辨率」两段式计费，避免与 token 模式的 image_input_price ($/MTok) 冲突。
-- 3) 全程不修改超大表 usage_logs。

ALTER TABLE groups
    ADD COLUMN IF NOT EXISTS model_rate_multipliers JSONB;

COMMENT ON COLUMN groups.model_rate_multipliers IS
    'Optional per-model rate multiplier overrides within a group (lowercase model_id -> multiplier >= 0); NULL falls back to group rate_multiplier';

ALTER TABLE channel_model_pricing
    ADD COLUMN IF NOT EXISTS per_input_image_price NUMERIC(20,12);

ALTER TABLE channel_model_pricing
    ADD COLUMN IF NOT EXISTS free_input_image_count INTEGER;

COMMENT ON COLUMN channel_model_pricing.per_input_image_price IS
    'Optional per-input-image price (USD per image) for image billing mode (e.g. Seedream 5.5 two-stage billing); distinct from token-mode image_input_price ($/MTok)';

COMMENT ON COLUMN channel_model_pricing.free_input_image_count IS
    'Optional number of free input images per request before per_input_image_price applies; NULL or 0 means all input images are billed';

ALTER TABLE channel_account_stats_model_pricing
    ADD COLUMN IF NOT EXISTS per_input_image_price NUMERIC(20,12);

ALTER TABLE channel_account_stats_model_pricing
    ADD COLUMN IF NOT EXISTS free_input_image_count INTEGER;
