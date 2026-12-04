package slack

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
)

func TestHandleDecision_RejectsPreviousRequestInSameTask(t *testing.T) {
	for _, kind := range []string{hitlApprove, hitlSubmit, hitlChoice} {
		t.Run(kind, func(t *testing.T) {
			a, _ := newTestAdapter(t)
			a.accessPolicy().SetInitiator(t.Context(), "C1", "T1", "U1")
			storeTask(t, a, "T1", &interruptedTask{
				TaskID: "task-1", Channel: "C1", ChannelID: "C1", PromptTS: "new-message",
				Prompt: &channels.HitlPrompt{RequestID: "new-request"},
			})
			require.NoError(t, a.handleDecision(t.Context(), "C1", "T1", "old-message", "U1", hitlAction{
				kind: kind, taskID: "task-1", requestID: "old-request",
			}))
			task, err := a.peekInterruptedTask(t.Context(), "C1", "T1")
			require.NoError(t, err)
			require.NotNil(t, task)
			require.Equal(t, "new-request", task.Prompt.RequestID)
		})
	}
}

func TestHandleDecision_LegacyControlCannotAnswerAnotherMessage(t *testing.T) {
	a, _ := newTestAdapter(t)
	gateway := &fakeGateway{Facade: newMemoryRecorder(), deltas: []channels.OutboundDelta{{Content: "done", Done: true}}}
	a.gw = gateway
	a.accessPolicy().SetInitiator(t.Context(), "C1", "T1", "U1")
	storeTask(t, a, "T1", &interruptedTask{
		TaskID: "task-1", Channel: "C1", ChannelID: "C1", PromptTS: "new-message",
		Prompt: &channels.HitlPrompt{RequestID: "new-request"},
	})
	require.NoError(t, a.handleDecision(t.Context(), "C1", "T1", "old-message", "U1", hitlAction{kind: hitlApprove, taskID: "task-1"}))
	task, err := a.peekInterruptedTask(t.Context(), "C1", "T1")
	require.NoError(t, err)
	require.NotNil(t, task)
	require.Equal(t, "new-request", task.Prompt.RequestID)
	require.Zero(t, gateway.sendCount())
}

func TestHandleDecision_RequestIDWorksBeforeMessageRecorded(t *testing.T) {
	a, _ := newTestAdapter(t)
	gateway := &fakeGateway{Facade: newMemoryRecorder(), deltas: []channels.OutboundDelta{{Content: "done", Done: true}}}
	a.gw = gateway
	a.accessPolicy().SetInitiator(t.Context(), "C1", "T1", "U1")
	storeTask(t, a, "T1", &interruptedTask{
		TaskID: "task-1", Channel: "C1", ChannelID: "C1", AgentRef: "worker",
		Prompt: &channels.HitlPrompt{RequestID: "request-1"},
	})
	require.NoError(t, a.handleDecision(t.Context(), "C1", "T1", "message-1", "U1", hitlAction{
		kind: hitlApprove, taskID: "task-1", requestID: "request-1",
	}))
	require.Equal(t, 1, gateway.sendCount())
	require.Equal(t, "request-1", gateway.lastCompletion().Decision.RequestID)
}

func TestTakeInterruptedTask_MatchesRequestID(t *testing.T) {
	a, _ := newTestAdapter(t)
	storeTask(t, a, "T1", &interruptedTask{TaskID: "task-1", Channel: "C1", Prompt: &channels.HitlPrompt{RequestID: "new-request"}})
	task, err := a.takeInterruptedTask(t.Context(), "C1", "T1", "task-1", "old-request")
	require.NoError(t, err)
	require.Nil(t, task)
	task, err = a.takeInterruptedTask(t.Context(), "C1", "T1", "task-1", "new-request")
	require.NoError(t, err)
	require.NotNil(t, task)
}

func TestPromptControlValuesCarryRequestID(t *testing.T) {
	value := decodeHitlValue(encodeHitlValue("T1", "task-1", "request-1"))
	require.Equal(t, "request-1", value.RequestID)
	choice, ok := decodeChoiceValue(encodeChoiceValue("T1", "task-1", "request-1", 2))
	require.True(t, ok)
	require.Equal(t, "request-1", choice.RequestID)
}

func TestHandleDecision_UnrecordedStructuredPromptNeedsRequestID(t *testing.T) {
	for _, requestID := range []string{"", "request-1"} {
		t.Run(requestID, func(t *testing.T) {
			a, server := newTestAdapter(t)
			a.accessPolicy().SetInitiator(t.Context(), "C1", "T1", "U1")
			storeTask(t, a, "T1", &interruptedTask{TaskID: "task-1", Channel: "C1", Prompt: &channels.HitlPrompt{RequestID: requestID}})
			require.NoError(t, a.handleDecision(t.Context(), "C1", "T1", "message-1", "U1", hitlAction{kind: hitlApprove, taskID: "task-1"}))
			task, err := a.peekInterruptedTask(t.Context(), "C1", "T1")
			require.NoError(t, err)
			require.NotNil(t, task)
			server.mu.Lock()
			defer server.mu.Unlock()
			require.Equal(t, []string{promptNotReadyNotice}, server.ephemeralTexts)
		})
	}
}
