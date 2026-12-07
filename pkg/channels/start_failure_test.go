package channels_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	pkga2a "github.com/giantswarm/klaus-gateway/pkg/a2a"
	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store/memory"
)

// memoryGateway is a gateway in front of agent with a store of its own, one
// that never saw the thread.
func memoryGateway(t *testing.T, agent managedAgent) *channels.Facade {
	routes := memory.New()
	t.Cleanup(func() { _ = routes.Close() })
	return &channels.Facade{Agent: agent, Routes: routes, ThreadTTL: channels.DefaultThreadTTL}
}

// The issue's case: muster does not accept the person's token for the bind of
// the Session's sandbox, so agent-manager refuses the start and deletes the
// Session it created. Every turn while that lasts fails as session_start with
// muster's cause: a failure the turn is recorded with, not a refusal about
// the agent, and still no identity for the callers that ask for one. So does
// the turn that meets the deleted Session's request id and goes again under
// the next one, never as session_deleted. Once muster takes the token, the
// next turn starts a Session.
func TestSendCompletion_AStartAgentManagerRefusedFailsAsSessionStart(t *testing.T) {
	manager := &upgradingManager{receipts: map[string]startedSession{}, bindRefused: true}
	agent := newManagedAgent(t, manager)
	gateway := memoryGateway(t, agent)

	for _, text := range []string{"what failed on prod?", "what failed on prod? (sent again)"} {
		_, err := gateway.SendCompletion(t.Context(), slackMsg(text))
		require.Equal(t, channels.FailureSessionStart, channels.ClassifyFailure(err))
		require.Equal(t, channels.OutcomeSendFailed, channels.ClassifyRefusal(err).Outcome())
		var refused *pkga2a.StartRefusedError
		require.ErrorAs(t, err, &refused)
		require.Contains(t, refused.Reason, "so the session was not started: muster did not accept the caller's token (401 Unauthorized): invalid_token")
		require.ErrorIs(t, err, pkga2a.ErrNoIdentity)
	}
	requests := manager.startRequests()
	require.Len(t, requests, 3, "the first turn starts once; the second meets the deleted Session's request id and goes again once")
	require.Equal(t, requests[0], requests[1])

	manager.refuseBinds(false)
	runTurn(t, gateway, slackMsg("what failed on prod? (once more)"))
	require.Equal(t, "kagent/worker", manager.agentOf(agent.streamedOn[len(agent.streamedOn)-1]))
}

// A thread whose request ids of two generations belong to deleted Sessions,
// and whose row the store dropped, meets the refusal under both: the start
// goes again once, never more, and the turn fails as session_deleted. The
// thread's next start takes a request id no start used and gets a Session.
func TestSendCompletion_ADeletedSessionTheRetryMeetsAgainFailsAsSessionDeleted(t *testing.T) {
	manager := &upgradingManager{receipts: map[string]startedSession{}}
	agent := newManagedAgent(t, manager)
	gateway := memoryGateway(t, agent)
	for range 2 {
		runTurn(t, gateway, slackMsg("hi"))
		reset, err := gateway.ResetSession(t.Context(), slackMsg("resend"))
		require.NoError(t, err)
		require.True(t, reset)
	}

	gateway = memoryGateway(t, agent)
	_, err := gateway.SendCompletion(t.Context(), slackMsg("again"))
	require.Equal(t, channels.FailureSessionDeleted, channels.ClassifyFailure(err))
	require.Equal(t, channels.OutcomeSendFailed, channels.ClassifyRefusal(err).Outcome())
	requests := manager.startRequests()
	require.Len(t, requests, 4)
	require.Equal(t, requests[:2], requests[2:], "the start went out under each deleted Session's request id, once")

	runTurn(t, gateway, slackMsg("again"))
	requests = manager.startRequests()
	require.Len(t, requests, 5)
	require.NotContains(t, requests[:4], requests[4], "the next start takes a request id no start used")
	require.Equal(t, "kagent/worker", manager.agentOf(agent.streamedOn[len(agent.streamedOn)-1]))
}
