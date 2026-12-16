CREATE TABLE IF NOT EXISTS daily_free_token_usage (
    user_id BIGINT NOT NULL,
    group_id BIGINT NOT NULL,
    quota_day DATE NOT NULL,
    used_tokens BIGINT NOT NULL DEFAULT 0 CHECK (used_tokens >= 0),
    reserved_tokens BIGINT NOT NULL DEFAULT 0 CHECK (reserved_tokens >= 0),
    PRIMARY KEY (user_id, group_id, quota_day)
);

CREATE TABLE IF NOT EXISTS daily_free_token_reservations (
    request_id TEXT PRIMARY KEY,
    user_id BIGINT NOT NULL,
    group_id BIGINT NOT NULL,
    quota_day DATE NOT NULL,
    tokens BIGINT NOT NULL CHECK (tokens > 0)
);
