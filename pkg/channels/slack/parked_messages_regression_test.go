package slack

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

type interceptedThreadGateway struct {
	channels.Gateway
	afterRead  func()
	listError  bool
	writeError bool
}

func (g *interceptedThreadGateway) ThreadRecord(ctx context.Context, channel, channelID, threadID string) (store.Entry, bool, error) {
	entry, found, err := g.Gateway.ThreadRecord(ctx, channel, channelID, threadID)
	if g.afterRead != nil {
		afterRead := g.afterRead
		g.afterRead = nil
		afterRead()
	}
	return entry, found, err
}

func (g *interceptedThreadGateway) ThreadRecords(ctx context.Context, channel string) ([]store.KeyEntry, error) {
	if g.listError {
		g.listError = false
		return nil, errors.New("store unavailable")
	}
	return g.Gateway.ThreadRecords(ctx, channel)
}

func (g *interceptedThreadGateway) UpdateThreadRecord(ctx context.Context, channel, channelID, threadID string, change func(*store.Entry, bool) bool) error {
	if g.writeError {
		g.writeError = false
		return errors.New("store unavailable")
	}
	return g.Gateway.UpdateThreadRecord(ctx, channel, channelID, threadID, change)
}

func TestParkedMessages_AllowBeforeParkingReleasesInput(t *testing.T) {
	a, b, sends, _ := parkedReplicaPair(t)
	b.accessPolicy().Grant(t.Context(), "C001", "T001", "U_NEW")
	parking, err := a.parkUntilAllowed(t.Context(), replicaMessage("U_NEW", "1.1", "already allowed"), "C001", "U_NEW")
	require.NoError(t, err)
	require.False(t, parking.PromptNeeded, "current permission avoids another consent prompt")
	require.True(t, parking.Queued)
	require.Zero(t, sends(), "persistence leaves scheduling to its caller")
	a.kickInbox("C001", "T001")
	require.Eventually(t, func() bool { return sends() == 1 }, flowWait, 10*time.Millisecond)
}

func TestParkedMessages_AccessDecisionRechecksInitiator(t *testing.T) {
	for _, allow := range []bool{false, true} {
		t.Run(map[bool]string{false: "decline", true: "allow"}[allow], func(t *testing.T) {
			a, b, sends, responseURL := parkedReplicaPair(t)
			_, err := a.parkUntilAllowed(t.Context(), replicaMessage("U_NEW", "1.1", "new conversation"), "C001", "U_NEW")
			require.NoError(t, err)
			b.gw = &interceptedThreadGateway{Gateway: b.gw, afterRead: func() {
				require.NoError(t, a.gw.UpdateThreadRecord(t.Context(), ChannelName, "C001", "T001", func(entry *store.Entry, _ bool) bool {
					entry.Initiator, entry.Granted = "U_OTHER", nil
					return true
				}))
			}}

			b.handleAccessDecision(t.Context(), "C001", "T001", "U_NEW", "U_LINKED", responseURL, allow)

			held, err := a.readHeld(t.Context(), "C001", "T001")
			require.NoError(t, err)
			require.Len(t, held.AwaitingAccess["U_NEW"], 1)
			require.False(t, a.accessPolicy().Allowed(t.Context(), "C001", "T001", "U_NEW"))
			require.Zero(t, sends())
		})
	}
}

type blockedTokenSource struct {
	OBOTokenSource
	once             sync.Once
	entered, proceed chan struct{}
}

func (s *blockedTokenSource) TokenFor(ctx context.Context, user string) (string, error) {
	s.once.Do(func() { close(s.entered); <-s.proceed })
	return s.OBOTokenSource.TokenFor(ctx, user)
}

func TestParkedMessages_CompetingInboxReadersSendOnce(t *testing.T) {
	a, b, sends, _ := parkedReplicaPair(t)
	locker := &memLocker{}
	a.Locker, b.Locker = locker, locker
	message := replicaMessage("U_LINKED", "1.1", "run once")
	require.Equal(t, queueRunsNext, a.appendQueued(t.Context(), message, "C001", "event-1"))
	source := &blockedTokenSource{OBOTokenSource: b.OBO, entered: make(chan struct{}), proceed: make(chan struct{})}
	b.OBO = source
	finished := make(chan struct{})
	go func() { defer close(finished); b.drainInbox(t.Context(), "C001", "T001") }()
	<-source.entered
	a.drainInbox(t.Context(), "C001", "T001")
	require.Equal(t, 1, sends())
	close(source.proceed)
	<-finished
	require.Equal(t, 1, sends(), "the stale snapshot cannot start a second turn")
}

func TestParkedMessages_LinkCallbackRetriesStoreFailures(t *testing.T) {
	SetRecoverBackoff(t, time.Millisecond, time.Millisecond, time.Second)
	for _, operation := range []string{"list", "update"} {
		t.Run(operation, func(t *testing.T) {
			a, b, sends, _ := parkedReplicaPair(t)
			_, err := a.parkForAccountLink(t.Context(), replicaMessage("U_LINKED", "1.1", "after sign-in"), "C001", "U_LINKED")
			require.NoError(t, err)
			b.gw = &interceptedThreadGateway{Gateway: b.gw, listError: operation == "list", writeError: operation == "update"}
			b.queueLinkedMessages(t.Context(), "U_LINKED")
			require.Eventually(t, func() bool { return sends() == 1 }, flowWait, 10*time.Millisecond)
		})
	}
}

func TestParkedMessages_PeriodicPassReleasesMissedCallback(t *testing.T) {
	a, b, sends, _ := parkedReplicaPair(t)
	_, err := a.parkForAccountLink(t.Context(), replicaMessage("U_LINKED", "1.1", "missed callback"), "C001", "U_LINKED")
	require.NoError(t, err)

	b.reconcileHeldState(t.Context(), time.Now())

	require.Eventually(t, func() bool { return sends() == 1 }, flowWait, 10*time.Millisecond)
}

func TestParkedMessages_ReleaseDiscardsForeignChannel(t *testing.T) {
	for _, accountLink := range []bool{false, true} {
		t.Run(map[bool]string{false: "thread access", true: "account link"}[accountLink], func(t *testing.T) {
			a, b, sends, responseURL := parkedReplicaPair(t)
			message := replicaMessage("U_NEW", "1.1", "foreign channel")
			message.ChannelID = "C_OTHER"
			require.NoError(t, a.updateHeld(t.Context(), "C001", "T001", func(_ store.Entry, _ bool, held *heldState) bool {
				parked := parkedBySender{"U_NEW": {heldMessageOf(message, "C_OTHER", time.Now())}}
				if accountLink {
					held.AwaitingLink = parked
				} else {
					held.AwaitingAccess = parked
				}
				return true
			}))

			if accountLink {
				b.queueLinkedMessages(t.Context(), "U_NEW")
			} else {
				b.handleAccessDecision(t.Context(), "C001", "T001", "U_NEW", "U_LINKED", responseURL, true)
			}

			held, err := a.readHeld(t.Context(), "C001", "T001")
			require.NoError(t, err)
			require.Empty(t, held.AwaitingLink)
			require.Empty(t, held.AwaitingAccess)
			require.Empty(t, held.Inbox)
			require.Zero(t, sends())
		})
	}
}

func TestParkedMessages_MuteRechecksPermission(t *testing.T) {
	a, b, _, _ := parkedReplicaPair(t)
	b.gw = &interceptedThreadGateway{Gateway: b.gw, afterRead: func() {
		require.NoError(t, a.gw.UpdateThreadRecord(t.Context(), ChannelName, "C001", "T001", func(entry *store.Entry, _ bool) bool {
			entry.Initiator = "U_OTHER"
			return true
		}))
	}}
	var notes []string
	require.True(t, b.muteThread(t.Context(), "1.5", "U_LINKED", "C001", "T001", func(text string) { notes = append(notes, text) }, func(string) {}))
	row, _, err := a.gw.ThreadRecord(t.Context(), ChannelName, "C001", "T001")
	require.NoError(t, err)
	require.Empty(t, row.MutedAt)
	require.Equal(t, []string{notPermittedNotice}, notes)
}

func TestParkedMessages_MutePreservesUnreadableRow(t *testing.T) {
	a, b, _, _ := parkedReplicaPair(t)
	require.NoError(t, a.gw.UpdateThreadRecord(t.Context(), ChannelName, "C001", "T001", func(entry *store.Entry, _ bool) bool {
		entry.Held = []byte(`{"login":`)
		return true
	}))
	var notices []string
	require.True(t, b.muteThread(t.Context(), "1.5", "U_LINKED", "C001", "T001", func(string) {}, func(text string) { notices = append(notices, text) }))
	row, _, err := a.gw.ThreadRecord(t.Context(), ChannelName, "C001", "T001")
	require.NoError(t, err)
	require.Empty(t, row.MutedAt)
	require.Equal(t, `{"login":`, string(row.Held))
	require.Equal(t, []string{storeUnavailableNotice}, notices)
}
