package slack

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

func TestURLElicitation_ReadFailureDoesNotRetirePrompt(t *testing.T) {
	a, server := newTestAdapter(t)
	var responses atomic.Int32
	response := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { responses.Add(1) }))
	t.Cleanup(response.Close)
	require.NoError(t, a.gw.UpdateThreadRecord(t.Context(), ChannelName, "C1", "T1", func(entry *store.Entry, _ bool) bool {
		entry.Held = json.RawMessage(`{"pending":{"stored_at":"invalid-time"}}`)
		return true
	}))
	a.handleURLElicitationDecline(t.Context(), "C1", "U1", encodeHitlValue("T1", "task-1", ""), response.URL)
	require.Zero(t, responses.Load())
	server.mu.Lock()
	require.Equal(t, []string{answerStoreUnavailableNotice}, server.ephemeralTexts)
	server.mu.Unlock()
	a.resumeElicitationTask(t.Context(), elicitationContinuation{channel: "C1", threadTS: "T1", slackUser: "U1", taskID: "task-1"})
	server.mu.Lock()
	defer server.mu.Unlock()
	require.Len(t, server.postTexts, 1)
	require.Contains(t, server.postTexts[0], "Reply in this thread to try again.")
}

func TestURLElicitation_DoneDoesNotAnswerAnotherRequest(t *testing.T) {
	a, server := newTestAdapter(t)
	storeTask(t, a, "T1", &interruptedTask{
		TaskID: "task-1", Channel: "C1", ChannelID: "C1",
		Prompt: &channels.HitlPrompt{RequestID: "new-request", URLElicitation: &channels.HitlURLElicitation{ElicitationID: "new-elicitation"}},
	})
	a.resumeElicitationTask(t.Context(), elicitationContinuation{
		channel: "C1", threadTS: "T1", slackUser: "U1", taskID: "task-1",
		requestID: "old-request", elicitationID: "old-elicitation",
	})
	require.Zero(t, server.posts.Load())
	task, err := a.peekInterruptedTask(t.Context(), "C1", "T1")
	require.NoError(t, err)
	require.NotNil(t, task)
	require.Equal(t, "new-request", task.Prompt.RequestID)
}
