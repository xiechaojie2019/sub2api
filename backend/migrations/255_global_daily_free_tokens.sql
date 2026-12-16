CREATE TABLE IF NOT EXISTS global_daily_free_token_usage (
    user_id BIGINT NOT NULL,
    model TEXT COLLATE "C" NOT NULL,
    quota_day DATE NOT NULL,
    used_tokens BIGINT NOT NULL DEFAULT 0 CHECK (used_tokens >= 0),
    PRIMARY KEY (user_id, model, quota_day)
);
