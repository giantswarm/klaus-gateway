package slack

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

// parkedReplicaPair is newReplicaPair whose replicas both know the newcomer
// U_NEW's link, and the response URL an access prompt's click answers on.
func parkedReplicaPair(t *testing.T) (a, b *Adapter, sends func() int, responseURL string) {
	t.Helper()
	a, b, gwA, gwB := newReplicaPair(t, "test-secret")
	locker := &memLocker{}
	a.Locker, b.Locker = locker, locker
	obo := multiUserOBO{"U_LINKED": "human-token", "U_NEW": "newcomer-token"}
	a.OBO, b.OBO = obo, obo
	require.NoError(t, a.bindThreadAgent(t.Context(), "C001", "T001", "worker"))
	response := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(response.Close)
	return a, b, func() int { return gwA.sendCount() + gwB.sendCount() }, response.URL
}

func replicaMessage(sender, ts, text string) channels.InboundMessage {
	return channels.InboundMessage{Channel: ChannelName, ChannelID: "C001", ThreadID: "T001", MessageID: ts, SenderID: sender, Text: text}
}

// A sign-in served by another process than the one that parked the messages
// runs them, once, though both processes serve a link callback; a bare
// "login" is dropped.
func TestHeldReplicas_SignInOnAnotherReplicaRunsParkedMessagesOnce(t *testing.T) {
	a, b, sends, _ := parkedReplicaPair(t)
	for _, m := range []channels.InboundMessage{replicaMessage("U_LINKED", "1.1", "login"), replicaMessage("U_LINKED", "1.2", "what failed?")} {
		_, err := a.parkForAccountLink(t.Context(), m, "C001", "U_LINKED")
		require.NoError(t, err)
	}

	var links sync.WaitGroup
	for _, replica := range []*Adapter{a, b} {
		links.Go(func() { replica.OnUserLinked(t.Context(), "U_LINKED", "") })
	}
	links.Wait()

	require.Eventually(t, func() bool { return sends() == 1 }, flowWait, 10*time.Millisecond, "the parked question runs")
	require.Never(t, func() bool { return sends() > 1 }, 200*time.Millisecond, 10*time.Millisecond, "it runs once, and the bare login not at all")
	h, err := a.readHeld(t.Context(), "C001", "T001")
	require.NoError(t, err)
	require.Empty(t, h.AwaitingLink)
	require.Empty(t, h.Inbox)
}

// An Allow clicked on another process than the one that parked the
// newcomer's messages runs them, once, though the initiator clicks on both.
func TestHeldReplicas_AllowOnAnotherReplicaRunsParkedMessagesOnce(t *testing.T) {
	a, b, sends, responseURL := parkedReplicaPair(t)
	parking, err := a.parkUntilAllowed(t.Context(), replicaMessage("U_NEW", "1.1", "can I ask too?"), "C001", "U_NEW")
	require.NoError(t, err)
	require.True(t, parking.PromptNeeded)
	parking, err = b.parkUntilAllowed(t.Context(), replicaMessage("U_NEW", "1.2", "hello?"), "C001", "U_NEW")
	require.NoError(t, err)
	require.False(t, parking.PromptNeeded, "the second replica does not prompt the initiator again")

	var clicks sync.WaitGroup
	for _, replica := range []*Adapter{a, b} {
		clicks.Go(func() {
			replica.handleAccessDecision(t.Context(), "C001", "T001", "U_NEW", "U_LINKED", responseURL, true)
		})
	}
	clicks.Wait()

	require.Eventually(t, func() bool { return sends() == 2 }, flowWait, 10*time.Millisecond, "both parked messages run")
	require.Never(t, func() bool { return sends() > 2 }, 200*time.Millisecond, 10*time.Millisecond, "each runs once")
	require.True(t, b.accessPolicy().Allowed(t.Context(), "C001", "T001", "U_NEW"))
}

// A Deny on another process drops what the first one parked.
func TestHeldReplicas_DenyOnAnotherReplicaDropsParkedMessages(t *testing.T) {
	a, b, sends, responseURL := parkedReplicaPair(t)
	_, err := a.parkUntilAllowed(t.Context(), replicaMessage("U_NEW", "1.1", "can I ask too?"), "C001", "U_NEW")
	require.NoError(t, err)

	b.handleAccessDecision(t.Context(), "C001", "T001", "U_NEW", "U_LINKED", responseURL, false)

	h, err := a.readHeld(t.Context(), "C001", "T001")
	require.NoError(t, err)
	require.Empty(t, h.AwaitingAccess)
	require.Never(t, func() bool { return sends() > 0 }, 200*time.Millisecond, 10*time.Millisecond)
	require.False(t, a.accessPolicy().Allowed(t.Context(), "C001", "T001", "U_NEW"))
}

// A mute on another process drops, in the write that mutes the thread, what
// the first one parked before the mute, and keeps what came after it.
func TestHeldReplicas_MuteOnAnotherReplicaDropsWhatWasParkedBefore(t *testing.T) {
	a, b, _, _ := parkedReplicaPair(t)
	_, err := a.parkUntilAllowed(t.Context(), replicaMessage("U_NEW", "1.1", "before"), "C001", "U_NEW")
	require.NoError(t, err)
	_, err = a.parkForAccountLink(t.Context(), replicaMessage("U_LINKED", "1.2", "before"), "C001", "U_LINKED")
	require.NoError(t, err)
	_, err = a.parkUntilAllowed(t.Context(), replicaMessage("U_NEW", "1.9", "after"), "C001", "U_NEW")
	require.NoError(t, err)

	var notes []string
	require.True(t, b.muteThread(t.Context(), "1.5", "U_LINKED", "C001", "T001", func(s string) { notes = append(notes, s) }, func(string) {}))

	require.Equal(t, []string{muteNotice}, notes)
	e, found, err := a.gw.ThreadRecord(t.Context(), ChannelName, "C001", "T001")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "1.5", e.MutedAt)
	h := a.heldOf("T001", e.Held)
	require.Empty(t, h.AwaitingLink)
	require.Len(t, h.AwaitingAccess["U_NEW"], 1)
	require.Equal(t, "1.9", h.AwaitingAccess["U_NEW"][0].Msg.MessageID)
}

// Stored login and access sections retain their wire representation.
func TestHeldReplicas_PreviousReleaseRowsAreReleased(t *testing.T) {
	a, _, sends, responseURL := parkedReplicaPair(t)
	raw := []byte(`{"login":{"U_LINKED":[{"msg":{"Channel":"slack","ChannelID":"C001","ThreadID":"T001","MessageID":"1.1","Text":"from before","Subject":"U_LINKED"},"slack_channel":"C001","stored_at":"` +
		time.Now().UTC().Format(time.RFC3339Nano) + `"}]},"access":{"U_NEW":[{"msg":{"Channel":"slack","ChannelID":"C001","ThreadID":"T001","MessageID":"1.2","Text":"me too","Subject":"U_NEW"},"slack_channel":"C001","stored_at":"` +
		time.Now().UTC().Format(time.RFC3339Nano) + `"}]}}`)
	require.NoError(t, a.gw.UpdateThreadRecord(t.Context(), ChannelName, "C001", "T001", func(e *store.Entry, _ bool) bool {
		e.Held = raw
		return true
	}))

	a.OnUserLinked(t.Context(), "U_LINKED", "")
	a.handleAccessDecision(t.Context(), "C001", "T001", "U_NEW", "U_LINKED", responseURL, true)

	require.Eventually(t, func() bool { return sends() == 2 }, flowWait, 10*time.Millisecond, "both rows' messages run")
}
