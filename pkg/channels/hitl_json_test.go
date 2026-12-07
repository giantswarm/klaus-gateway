package channels_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
)

func TestHitlPrompt_JSONPreservesStoredURLElicitation(t *testing.T) {
	for name, stored := range map[string]string{
		"URL elicitation": `{"ToolName":"","Hint":"","StatusText":"","OriginalCallID":"","Args":null,"Tools":null,"Questions":null,"SignIn":{"ID":"request-1","Server":"muster","Message":"Approve the tool call.","URL":"https://muster.example/approvals/1","ElicitationID":"elicitation-1"},"RequestID":"request-1"}`,
		"tool approval":   `{"ToolName":"deploy","Hint":"","StatusText":"","OriginalCallID":"","Args":null,"Tools":null,"Questions":null,"SignIn":null,"RequestID":"request-2"}`,
	} {
		t.Run(name, func(t *testing.T) {
			var prompt channels.HitlPrompt
			require.NoError(t, json.Unmarshal([]byte(stored), &prompt))
			if name == "URL elicitation" {
				require.True(t, prompt.IsURLElicitation())
				require.Equal(t, &channels.HitlURLElicitation{
					ID: "request-1", Server: "muster", Message: "Approve the tool call.",
					URL: "https://muster.example/approvals/1", ElicitationID: "elicitation-1",
				}, prompt.URLElicitation)
			} else {
				require.False(t, prompt.IsURLElicitation())
			}
			encoded, err := json.Marshal(prompt)
			require.NoError(t, err)
			require.JSONEq(t, stored, string(encoded))
		})
	}
}
