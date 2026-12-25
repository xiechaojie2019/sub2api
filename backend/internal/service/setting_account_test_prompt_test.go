//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

type accountTestPromptSettingsRepo struct {
	authSourceDefaultsRepoStub
}

func (r *accountTestPromptSettingsRepo) GetValue(_ context.Context, key string) (string, error) {
	value, ok := r.values[key]
	if !ok {
		return "", ErrSettingNotFound
	}
	return value, nil
}

func TestParseSettingsAccountTestDefaultPrompt(t *testing.T) {
	svc := NewSettingService(&authSourceDefaultsRepoStub{values: map[string]string{}}, &config.Config{})

	require.Equal(t, "叮咚鸡", svc.parseSettings(map[string]string{}).AccountTestDefaultPrompt)
	require.Equal(t, "叮咚鸡", svc.parseSettings(map[string]string{
		SettingKeyAccountTestDefaultPrompt: "   ",
	}).AccountTestDefaultPrompt)
	require.Equal(t, "hello", svc.parseSettings(map[string]string{
		SettingKeyAccountTestDefaultPrompt: "  hello  ",
	}).AccountTestDefaultPrompt)
}

func TestUpdateSettingsAccountTestDefaultPromptRoundTrip(t *testing.T) {
	ctx := context.Background()
	repo := &accountTestPromptSettingsRepo{authSourceDefaultsRepoStub{values: map[string]string{}}}
	svc := NewSettingService(repo, &config.Config{})

	require.Equal(t, "叮咚鸡", svc.GetAccountTestDefaultPrompt(ctx))

	settings := &SystemSettings{AccountTestDefaultPrompt: "  custom prompt  "}
	require.NoError(t, svc.UpdateSettings(ctx, settings))
	require.Equal(t, "custom prompt", repo.values[SettingKeyAccountTestDefaultPrompt])
	require.Equal(t, "custom prompt", svc.GetAccountTestDefaultPrompt(ctx))

	// 清空后归一化为内置默认值。
	settings.AccountTestDefaultPrompt = "   "
	require.NoError(t, svc.UpdateSettings(ctx, settings))
	require.Equal(t, "叮咚鸡", repo.values[SettingKeyAccountTestDefaultPrompt])
	require.Equal(t, "叮咚鸡", svc.GetAccountTestDefaultPrompt(ctx))
}

func TestAccountTestPayloadsUseDefaultPrompt(t *testing.T) {
	payload, err := createTestPayload("claude-sonnet-4-6", "")
	require.NoError(t, err)
	require.Equal(t, []map[string]any{{
		"role": "user",
		"content": []map[string]any{{
			"type":          "text",
			"text":          "叮咚鸡",
			"cache_control": map[string]string{"type": "ephemeral"},
		}},
	}}, payload["messages"])

	responsesPayload := createOpenAITestPayload("gpt-5", false, "")
	require.Equal(t, []map[string]any{{
		"role": "user",
		"content": []map[string]any{{
			"type": "input_text",
			"text": "叮咚鸡",
		}},
	}}, responsesPayload["input"])

	chatPayload := createOpenAIChatCompletionsTestPayload("gpt-5", "")
	require.Equal(t, []map[string]any{{
		"role":    "user",
		"content": "叮咚鸡",
	}}, chatPayload["messages"])

	require.Equal(t, "custom", createOpenAIChatCompletionsTestPayload("gpt-5", "custom")["messages"].([]map[string]any)[0]["content"])
}

func TestAccountTestServiceResolvePromptUsesConfiguredSetting(t *testing.T) {
	repo := &accountTestPromptSettingsRepo{authSourceDefaultsRepoStub{values: map[string]string{
		SettingKeyAccountTestDefaultPrompt: "配置提示词",
	}}}
	svc := &AccountTestService{}
	svc.SetSettingService(NewSettingService(repo, &config.Config{}))

	require.Equal(t, "配置提示词", svc.resolveAccountTestPrompt(context.Background(), ""))
	require.Equal(t, "手动提示词", svc.resolveAccountTestPrompt(context.Background(), " 手动提示词 "))
}
