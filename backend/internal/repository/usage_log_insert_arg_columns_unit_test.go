//go:build unit

package repository

import "testing"

// usageLogInsertArgColumns 与 usageLogInsertArgTypes 同序，供单测按列名定位参数下标。
// 运行时代码不依赖这份名字；它只为测试服务，避免测试写死绝对下标或「倒数第 N 个」——
// 在末尾追加字段（视频直扣、用量体捕获）后这类偏移会悄悄失效：有的直接失败，有的碰巧
// 仍然通过但校验的已是另一列。
//
// 新增 usage_logs 列时，与 usageLogInsertArgTypes 一起同步更新。
var usageLogInsertArgColumns = [...]string{
	"user_id",
	"api_key_id",
	"account_id",
	"request_id",
	"model",
	"requested_model",
	"upstream_model",
	"upstream_response_model",
	"upstream_model_mismatch",
	"group_id",
	"subscription_id",
	"input_tokens",
	"output_tokens",
	"cache_creation_tokens",
	"cache_read_tokens",
	"cache_creation_5m_tokens",
	"cache_creation_1h_tokens",
	"image_output_tokens",
	"image_output_cost",
	"image_input_tokens",
	"image_input_cost",
	"input_cost",
	"output_cost",
	"cache_creation_cost",
	"cache_read_cost",
	"total_cost",
	"actual_cost",
	"rate_multiplier",
	"account_rate_multiplier",
	"billing_type",
	"request_type",
	"stream",
	"openai_ws_mode",
	"duration_ms",
	"first_token_ms",
	"user_agent",
	"ip_address",
	"image_count",
	"image_size",
	"image_input_size",
	"image_output_size",
	"image_size_source",
	"image_size_breakdown",
	"video_count",
	"video_resolution",
	"video_duration_seconds",
	"service_tier",
	"reasoning_effort",
	"requested_reasoning_effort",
	"inbound_endpoint",
	"upstream_endpoint",
	"cache_ttl_overridden",
	"long_context_billing_applied",
	"channel_id",
	"model_mapping_chain",
	"billing_tier",
	"billing_mode",
	"account_stats_cost",
	"upstream_request_id",
	"session_id",
	"native_compaction_v2",
	"cache_creation_30m_tokens",
	"cache_creation_12h_tokens",
	"created_at",
	"request_body",
	"response_body",
	"request_body_truncated",
	"response_body_truncated",
}

// usageLogInsertArgIndex 返回列名对应的参数下标；列名不存在时让测试失败。
func usageLogInsertArgIndex(t *testing.T, column string) int {
	t.Helper()
	for i, col := range usageLogInsertArgColumns {
		if col == column {
			return i
		}
	}
	t.Fatalf("usageLogInsertArgColumns has no column named %q", column)
	return -1
}

// TestUsageLogInsertArgColumnsMatchTypeTable 钉住列名表与类型表的对应关系，使按名字
// 取到的下标确实指向类型表里的那一列：长度一致、无重名，且各列的类型符合预期。
func TestUsageLogInsertArgColumnsMatchTypeTable(t *testing.T) {
	if len(usageLogInsertArgColumns) != len(usageLogInsertArgTypes) {
		t.Fatalf("usageLogInsertArgColumns has %d entries but usageLogInsertArgTypes has %d; update both together", len(usageLogInsertArgColumns), len(usageLogInsertArgTypes))
	}
	seen := make(map[string]struct{}, len(usageLogInsertArgColumns))
	for i, col := range usageLogInsertArgColumns {
		if _, dup := seen[col]; dup {
			t.Fatalf("usageLogInsertArgColumns lists %q more than once", col)
		}
		seen[col] = struct{}{}
		if usageLogInsertArgTypes[i] == "" {
			t.Fatalf("usageLogInsertArgTypes[%d] (%s) is empty", i, col)
		}
	}
	for col, want := range map[string]string{
		"upstream_request_id":        "text",
		"session_id":                 "text",
		"native_compaction_v2":       "boolean",
		"cache_creation_30m_tokens":  "integer",
		"cache_creation_12h_tokens":  "integer",
		"created_at":                 "timestamptz",
		"request_type":               "smallint",
		"reasoning_effort":           "text",
		"requested_reasoning_effort": "text",
		"video_count":                "integer",
		"video_resolution":           "text",
		"video_duration_seconds":     "integer",
		"billing_mode":               "text",
	} {
		if got := usageLogInsertArgTypes[usageLogInsertArgIndex(t, col)]; got != want {
			t.Fatalf("usageLogInsertArgTypes[%s] = %q, want %q", col, got, want)
		}
	}
}
