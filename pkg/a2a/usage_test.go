package a2a_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	pkga2a "github.com/giantswarm/klaus-gateway/pkg/a2a"
)

func TestUsageFromMetadata(t *testing.T) {
	usage, ok := pkga2a.UsageFromMetadata(map[string]any{pkga2a.UsageExtensionURI: map[string]any{
		"inputTokens": float64(1300), "outputTokens": float64(210), "reasoningTokens": float64(40),
		"cachedInputTokens": float64(800), "totalTokens": float64(1550),
		"models": []any{map[string]any{"model": "m", "inputTokens": float64(1300)}},
	}})
	require.True(t, ok)
	require.Equal(t, pkga2a.TaskUsage{InputTokens: 1300, OutputTokens: 210, ReasoningTokens: 40, CachedInputTokens: 800, TotalTokens: 1550}, usage)

	_, ok = pkga2a.UsageFromMetadata(map[string]any{"kagent.dev/a2a/usage": map[string]any{"promptTokenCount": float64(3)}})
	require.False(t, ok, "the per-call key is not the extension")
	_, ok = pkga2a.UsageFromMetadata(map[string]any{pkga2a.UsageExtensionURI: map[string]any{"inputTokens": "many"}})
	require.False(t, ok, "a payload that does not decode is none")
	_, ok = pkga2a.UsageFromMetadata(nil)
	require.False(t, ok)
}
