package channels_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	pkga2a "github.com/giantswarm/klaus-gateway/pkg/a2a"
	"github.com/giantswarm/klaus-gateway/pkg/channels"
)

// The classes are read off the wording of the layer that reported the
// failure; each case is the text that layer produces.
func TestClassifyFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want channels.FailureClass
	}{
		{"none", nil, channels.FailureNone},
		{"tool set init reset", errors.New(toolSetFailure), channels.FailureTools},
		{"tool set listing", errors.New(`failed to extract tools from the tool set "mcp_tool_set": failed to list MCP tools: connection lost again after reconnection`), channels.FailureTools},
		{"tool set refused by policy", errors.New(`failed to extract tools from the tool set "mcp_tool_set": failed to list MCP tools: failed to init MCP session: calling "initialize": 403 authorization failed`), channels.FailureTools},
		{"MCP server asks for authorization", errors.New("calling \"tools/list\": authorization required"), channels.FailureTools},
		{"stream reset by a controller restart", errors.New("stream terminated by RST_STREAM with error code: INTERNAL_ERROR"), channels.FailurePlatform},
		{"controller unreachable", fmt.Errorf("slack: send completion: %w", errors.New(`rpc error: code = Unavailable desc = connection error: desc = "transport: Error while dialing: dial tcp 10.0.0.3:8083: connect: connection refused"`)), channels.FailurePlatform},
		{"runtime connection reset", errors.New("runtime stream failed: read: connection reset by peer"), channels.FailurePlatform},
		{"anthropic overloaded", errors.New(`anthropic API error: POST "https://api.anthropic.com/v1/messages": 529 {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`), channels.FailureModel},
		{"model call reset", errors.New(`OpenAI chat completion request failed: Post "http://agentgateway/v1/chat/completions": read: connection reset by peer`), channels.FailureModel},
		{"gemini quota", errors.New("failed to call model: Error 429, Message: quota, Status: RESOURCE_EXHAUSTED"), channels.FailureModel},
		{"corrupt history", errors.New(`anthropic API error: 400 {"type":"error","error":{"type":"invalid_request_error","message":"tool_use ids were found without tool_result blocks"}}`), channels.FailureModel},
		{"provider refuses the API key", errors.New(authRefusal), channels.FailureModel},
		{"provider refuses the key's permissions", errors.New(`anthropic API error: 403 {"type":"error","error":{"type":"permission_error","message":"Your API key does not have permission to use the specified resource."}}`), channels.FailureModel},
		{"failed model response", errors.New(`llm error response (code STREAM_ERROR): "unexpected EOF"`), channels.FailureModel},
		{"model call unreachable", errors.New(`llm error response (code STREAM_ERROR): "Post \"http://agentgateway.agent-platform.svc:8081/v1/messages\": dial tcp 10.0.0.4:8081: connect: connection refused"`), channels.FailureModel},
		{"gateway authorization of a model call", errors.New(gatewayRefusedModelCall), channels.FailurePolicy},
		{"agent not the sender's", fmt.Errorf("slack: send completion: %w", &pkga2a.AgentNotPermittedError{Ref: "org-acme/billing", Cause: errors.New("permission denied")}), channels.FailurePolicy},
		{"start refused, its request id left to a deleted Session", fmt.Errorf("%w: %w", pkga2a.ErrRequestSpent, &pkga2a.StartRefusedError{
			Reason: "binding session s-1's sandbox to you in muster failed, so the session was not started: muster: invalid request: dial tcp: connection refused",
			Err:    fmt.Errorf("%w: agent-manager: binding session s-1's sandbox …: connection refused", pkga2a.ErrInvalidSessionName),
		}), channels.FailureSessionStart},
		{"prompt guard", errors.New(`OpenAI chat completion request failed: 403 The request was rejected due to inappropriate content`), channels.FailurePolicy},
		{"gateway authorization", errors.New(`OpenAI chat completion request failed: 403 Forbidden: authorization failed`), channels.FailurePolicy},
		{"gateway rate limit", errors.New(`OpenAI chat completion request failed: 429 rate limit exceeded`), channels.FailurePolicy},
		{"runtime reason connection_required", reasonedFailure{reason: "connection_required", text: "Codex execution failed: stream disconnected"}, channels.FailureConnectionRequired},
		{"runtime reason wrapped", fmt.Errorf("slack: stream: %w", reasonedFailure{reason: "connection_required", text: "boom"}), channels.FailureConnectionRequired},
		{"runtime reason the gateway does not know", reasonedFailure{reason: "something_new", text: "failed to call model: x"}, channels.FailureModel},
		{"egress credential refusal", errors.New(credentialRefusal), channels.FailureConnectionRequired},
		{"credential provider without a denial", errors.New("credential provider muster.giantswarm.io: lookup timed out: connection refused"), channels.FailurePlatform},
		{"unknown", errors.New("a2a: task ended with state failed"), channels.FailureUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, channels.ClassifyFailure(tc.err))
		})
	}
}

// reasonedFailure is a failure that carries the runtime's own class of it,
// as a task ended with kagent's failure reason does.
type reasonedFailure struct{ reason, text string }

func (f reasonedFailure) Error() string         { return f.text }
func (f reasonedFailure) FailureReason() string { return f.reason }

// The egress gateway's refusal of a codex model call for a person who has
// not connected their ChatGPT subscription, as kagent's codex Harness
// reports it.
const credentialRefusal = `Codex execution failed: unexpected status 403 Forbidden: credential provider muster.giantswarm.io denied: the person holds no grant for the provider`

// The text kagent's runtime reported on graveler on 2026-10-05 when the
// provider refused agentgateway's Anthropic API key.
const authRefusal = `llm error response (code STREAM_ERROR): "POST \"http://agentgateway.agent-platform.svc:8081/v1/messages\": 401 Unauthorized {\"type\":\"error\",\"error\":{\"type\":\"authentication_error\",\"message\":\"API key is invalid.\"},\"request_id\":null}"`

// agentgateway's authorization policy refusing the runtime's model call, as
// the Go ADK reports it.
const gatewayRefusedModelCall = `llm error response (code STREAM_ERROR): "POST \"http://agentgateway.agent-platform.svc:8081/v1/messages\": 403 Forbidden: authorization failed"`

// A credentials refusal is told apart from the model's other failures; a
// policy's refusal on the way to the model is not one.
func TestModelCredentialsRefused(t *testing.T) {
	require.True(t, channels.ModelCredentialsRefused(errors.New(authRefusal)))
	require.True(t, channels.ModelCredentialsRefused(errors.New(`anthropic API error: 403 {"type":"error","error":{"type":"permission_error"}}`)))
	require.False(t, channels.ModelCredentialsRefused(errors.New(`anthropic API error: 529 {"type":"error","error":{"type":"overloaded_error"}}`)))
	require.False(t, channels.ModelCredentialsRefused(errors.New(`OpenAI chat completion request failed: 403 Forbidden: authorization failed`)))
	require.False(t, channels.ModelCredentialsRefused(errors.New(gatewayRefusedModelCall)))
	require.False(t, channels.ModelCredentialsRefused(nil))
}

// Only a broken connection is worth a second attempt.
func TestFailureClass_Retryable(t *testing.T) {
	for class, want := range map[channels.FailureClass]bool{
		channels.FailureNone:     false,
		channels.FailureTools:    true,
		channels.FailurePlatform: true,
		channels.FailureModel:    false,
		channels.FailurePolicy:   false,
		channels.FailureUnknown:  false,

		channels.FailureConnectionRequired: false,
		channels.FailureSessionStart:       false,
		channels.FailureSessionDeleted:     false,
	} {
		require.Equal(t, want, class.Retryable(), class)
	}
}
