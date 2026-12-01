package a2aserver_test

import (
	"errors"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/stretchr/testify/require"
)

func continuation(contextID string, taskID a2a.TaskID) *a2a.SendMessageRequest {
	message := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("and now with prices"))
	message.ContextID, message.TaskID = contextID, taskID
	return &a2a.SendMessageRequest{Tenant: tenant, Message: message}
}

func TestTaskContinuationUsesTheTasksContext(t *testing.T) {
	agents := &fakeAgents{}
	_, card := serve(t, agents)
	_, err := client(t, card, clientToken).SendMessage(t.Context(), continuation("", "task-1"))
	require.NoError(t, err)
	require.Empty(t, agents.started)
	require.Equal(t, []string{newSessionID}, agents.streamed)
}

func TestTaskContinuationRefusesAnotherContext(t *testing.T) {
	agents := &fakeAgents{}
	_, card := serve(t, agents)
	_, err := client(t, card, clientToken).SendMessage(t.Context(), continuation("session-of-someone-else", "task-1"))
	require.ErrorIs(t, err, a2a.ErrInvalidParams)
	require.Empty(t, agents.started)
	require.Empty(t, agents.streamed)
}

// A continuation is sent as the caller to the context it names: whether the
// caller owns that context is the agent runtime's decision, and a refusal
// never turns into a new Session.
func TestContextContinuationIsSentAsTheCallerWithoutANewSession(t *testing.T) {
	agents := &fakeAgents{streamErr: errors.New("session not found")}
	_, card := serve(t, agents)
	_, err := client(t, card, clientToken).SendMessage(t.Context(), continuation("session-of-someone-else", ""))
	require.Error(t, err)
	require.Empty(t, agents.started)
	require.Equal(t, []string{"session-of-someone-else"}, agents.streamed)
	for _, token := range agents.tokens {
		require.Equal(t, clientToken, token)
	}
}
