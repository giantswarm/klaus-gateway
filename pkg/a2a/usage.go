package a2a

import "encoding/json"

// UsageExtensionURI identifies kagent's token usage A2A extension. The kagent
// (ADK), claude and codex runtimes store the task's token usage under this key
// in the metadata of the status update that ends an execution (completed,
// input-required, failed or canceled), and a2a-go merges it into the stored
// task's metadata. A BYO runtime reports none unless it implements the
// extension. The value covers
// the whole task lifetime: a task that pauses and resumes continues from the
// total persisted on it, so a later value replaces an earlier one.
const UsageExtensionURI = "https://kagent.dev/extensions/usage/v1"

// TaskUsage is the payload stored under UsageExtensionURI. CachedInputTokens
// is a subset of InputTokens; OutputTokens excludes ReasoningTokens.
// TotalTokens is the provider-reported total when there is one, so it can
// exceed the sum of the other counts.
type TaskUsage struct {
	InputTokens       int64 `json:"inputTokens"`
	OutputTokens      int64 `json:"outputTokens"`
	ReasoningTokens   int64 `json:"reasoningTokens"`
	CachedInputTokens int64 `json:"cachedInputTokens"`
	TotalTokens       int64 `json:"totalTokens"`
}

// UsageFromMetadata decodes the payload stored under UsageExtensionURI. It
// reports false when the key is missing or does not decode as a TaskUsage.
func UsageFromMetadata(metadata map[string]any) (TaskUsage, bool) {
	raw, ok := metadata[UsageExtensionURI].(map[string]any)
	if !ok {
		return TaskUsage{}, false
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return TaskUsage{}, false
	}
	var usage TaskUsage
	if err := json.Unmarshal(encoded, &usage); err != nil {
		return TaskUsage{}, false
	}
	return usage, true
}
