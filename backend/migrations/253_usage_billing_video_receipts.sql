-- Direct video charges have no upstream account.
ALTER TABLE usage_logs ALTER COLUMN account_id DROP NOT NULL;

-- A receipt survives both usage log cleanup and dedup archival. Keep its
-- original response fields and ID independently of their mutable sources.
CREATE TABLE IF NOT EXISTS usage_billing_video_receipts (
    request_id VARCHAR(255) NOT NULL,
    api_key_id BIGINT NOT NULL,
    receipt JSONB NOT NULL,
    PRIMARY KEY (request_id, api_key_id)
);
