# OpenAI group video charges

`POST /v1/sub2api/video/charges` records usage and charges for a video generated outside Sub2API. Use an API key assigned to a native OpenAI group. Call the endpoint after generation succeeds and report the completed video's duration and resolution.

## Request

Send a JSON object and one `Idempotency-Key` header. Use a different key for each video. A key must contain 1 to 128 visible ASCII characters without spaces.

| Field | Value |
| --- | --- |
| `model` | Model that generated the video. Use the model name configured for billing. |
| `duration_seconds` | Completed video duration as a positive integer, up to 2,147,483,647. |
| `resolution` | Billing tier `100p`, `480p`, `720p`, or `1080p`. |

```bash
curl https://sub2api.example.com/v1/sub2api/video/charges \
  -H "Authorization: Bearer $SUB2API_API_KEY" \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: video-job-123' \
  -d '{"model":"my-video-model","duration_seconds":5,"resolution":"720p"}'
```

## Receipt and retries

A successful charge or replay returns HTTP `200` with a receipt. `request_id` and `usage_log_id` identify the charge and its usage record. `billing_type` is `balance` or `subscription`.

```json
{
  "request_id": "video-charge:a97a986c7a7d515234758392cd338a3cc865b0946dd9e98b93",
  "usage_log_id": 12345,
  "model": "my-video-model",
  "duration_seconds": 5,
  "resolution": "720p",
  "unit_price_usd_per_second": 0.2,
  "rate_multiplier": 0.8,
  "charged_usd": 0.8,
  "billing_type": "balance"
}
```

If a response is lost, retry with the same API key, `Idempotency-Key`, and parameters. A completed charge returns the stored receipt without a second charge, even if the balance or quota has since been exhausted or pricing has changed. The API key, user, group, and IP access checks still apply. Reusing an idempotency key with different charge parameters returns HTTP `409` with `error.code` set to `IDEMPOTENCY_KEY_CONFLICT`.

## Pricing

In the admin **Channels** page, edit the channel assigned to the OpenAI group. Under **Model Pricing**, add or edit the entry for the model and select **Video** billing. Set a positive USD-per-second price for each supported resolution in the video tiers section. A matching **Model Pricing** override on the group takes precedence when that configuration is available.

When configuring model pricing via the admin API, use `billing_mode: "video"` and a named entry in `intervals`. The tier name is sent as `tier_label` and the per-second USD amount as `per_request_price`.

```json
{
  "platform": "openai",
  "models": ["my-video-model"],
  "billing_mode": "video",
  "intervals": [
    {"tier_label": "480p", "per_request_price": 0.1},
    {"tier_label": "720p", "per_request_price": 0.2},
    {"tier_label": "1080p", "per_request_price": 0.3}
  ]
}
```

Each new charge requires an explicit price for the requested resolution. A missing tier returns HTTP `400` with `VIDEO_PRICE_NOT_CONFIGURED`. Default prices and other tiers are unused. `charged_usd` is the per-second price multiplied by `duration_seconds` and the effective `rate_multiplier`, rounded to the billing precision.
