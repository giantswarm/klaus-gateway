package slack

import (
	"context"
	"errors"
	"log/slog"
	"net/http/httptest"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store/memory"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store/storetest"
)

type unavailableTurnLocker struct{ err error }

func (l unavailableTurnLocker) TryWithContext(context.Context, string) (context.Context, context.CancelFunc, error) {
	return nil, nil, l.err
}

func TestRecoveryRefreshesIdentityBeforeMinting(t *testing.T) {
	gateway := &currentTurnGateway{turnGateway: newTurnGateway(), found: true}
	gateway.current = gateway.turn
	gateway.current.Msg.Recovery = recoveryData("U2", "")
	adapter, _ := newTestAdapter(t)
	adapter.gw = gateway
	adapter.OBO = multiUserOBO{"U1": "fixture-user-one", "U2": "fixture-user-two"}
	require.True(t, adapter.acquireThread(t.Context(), "C1", "100.000"))
	defer adapter.releaseThread("C1", "100.000")
	adapter.deliverRecordedTurn(t.Context(), gateway.turn)
	require.Len(t, gateway.resumeMessages, 1)
	require.Equal(t, "U2", gateway.resumeMessages[0].SenderID)
	require.Equal(t, "fixture-user-two", gateway.resumeMessages[0].BearerToken)
}

func TestRecoveryWaitsForHeldRestoration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gateway := newTurnGateway()
		t.Cleanup(func() { _ = gateway.Gateway.(*channels.Facade).Routes.Close() })
		adapter := &Adapter{gw: gateway, Locker: &memLocker{}, Logger: slog.New(slog.DiscardHandler)}
		restored := make(chan struct{})
		adapter.heldRestored.Store(&restored)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			adapter.retryDeliveryRecovery(ctx, gateway.turn)
		}()
		synctest.Wait()
		require.Zero(t, gateway.resumes())
		cancel()
		<-finished
		require.Zero(t, gateway.resumes())
	})
}

func TestLockLossDuringRestorationRemainsRetryable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gateway := newTurnGateway()
		t.Cleanup(func() { _ = gateway.Gateway.(*channels.Facade).Routes.Close() })
		locker := &memLocker{}
		adapter := &Adapter{gw: gateway, Locker: locker, Logger: slog.New(slog.DiscardHandler)}
		restored := make(chan struct{})
		adapter.heldRestored.Store(&restored)
		require.True(t, adapter.acquireThread(t.Context(), "C1", "100.000"))
		defer adapter.releaseThread("C1", "100.000")
		result := make(chan recoverOutcome, 1)
		go func() { result <- adapter.deliverRecordedTurn(t.Context(), gateway.turn) }()
		synctest.Wait()
		locker.lose(turnLockName("C1", "100.000"))
		require.Equal(t, recoverRetry, <-result)
		require.NoError(t, t.Context().Err())
		require.Zero(t, gateway.resumes())
	})
}

type unfinishedDeliveryGateway struct {
	*turnGateway
	sends int
}

func (g *unfinishedDeliveryGateway) RecoverTurnDelivery(context.Context, channels.InboundMessage, string) (<-chan channels.OutboundDelta, error) {
	return nil, errors.New("controller temporarily unavailable")
}

func (g *unfinishedDeliveryGateway) SendCompletion(context.Context, channels.InboundMessage) (<-chan channels.OutboundDelta, error) {
	g.sends++
	return nil, errors.New("unexpected new turn")
}

func TestKnownMemoryThreadRetriesDeliveryBeforeNewInput(t *testing.T) {
	adapter, _ := newTestAdapter(t)
	gateway := &unfinishedDeliveryGateway{turnGateway: newTurnGateway()}
	adapter.gw = gateway
	adapter.started.Store(true)
	adapter.accessPolicy().SetInitiator(t.Context(), "C1", "100.000", "U1")
	require.NoError(t, adapter.bindThreadAgent(t.Context(), "C1", "100.000", "worker"))
	message := channels.InboundMessage{Channel: ChannelName, ChannelID: "C1", ThreadID: "100.000", SenderID: "U1", Text: "next input"}
	for range 2 {
		require.ErrorIs(t, adapter.dispatch(t.Context(), message, "C1"), errTurnRecoveryPending)
	}
	require.Zero(t, gateway.sends)
}

func TestRemoteStopDoesNotReportIdleBeforeTaskRegistration(t *testing.T) {
	adapter, server := newTestAdapter(t)
	gateway := &currentTurnGateway{turnGateway: newTurnGateway()}
	adapter.gw = gateway
	locker := &memLocker{}
	adapter.Locker = locker
	holder := &Adapter{Locker: locker, Logger: slog.New(slog.DiscardHandler)}
	require.True(t, holder.acquireThread(t.Context(), "C1", "100.000"))
	defer holder.releaseThread("C1", "100.000")
	adapter.accessPolicy().SetInitiator(t.Context(), "C1", "100.000", "U1")
	require.True(t, adapter.handleCommand(t.Context(), &command{Name: cmdStop}, "U1", "C1", "100.000"))
	server.mu.Lock()
	defer server.mu.Unlock()
	require.Contains(t, server.postTexts, stopUnconfirmedNotice)
	require.NotContains(t, server.postTexts, stopNothingRunningNotice)
}

func TestLockLossDoesNotFlushOrChangeSessionStatus(t *testing.T) {
	thread := &fakeThread{}
	server := httptest.NewServer(thread.handler())
	t.Cleanup(server.Close)
	writer := newBatchedWriterWithClient(&slackAPIClient{baseURL: server.URL}, "C1", "T1", slog.New(slog.DiscardHandler))
	writer.adapter = &Adapter{}
	writer.queueAnswer("buffered reply")
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(channels.ErrTurnLockLost)
	writer.endStream(ctx)
	writer.setSessionStatus(ctx, sessionActive)
	require.Empty(t, thread.streamMethods())
	require.Empty(t, thread.statuses())
}

func TestRecoveryRequiresTheRecordedUsersIdentity(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		source  OBOTokenSource
		user    string
		outcome recoverOutcome
	}{
		{"signed out", deadLinkOBO{}, "U1", recoverSkip},
		{"mint unavailable", storeDownOBO{}, "U1", recoverRetry},
		{"missing identity", identOBO{}, "", recoverSkip},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			adapter := &Adapter{OBO: scenario.source, Logger: slog.New(slog.DiscardHandler)}
			token, outcome := adapter.recoveryToken(t.Context(), scenario.user)
			require.Empty(t, token)
			require.Equal(t, scenario.outcome, outcome)
		})
	}
}

func TestDeliveryCursorCannotOverwriteAnotherTask(t *testing.T) {
	for _, scenario := range []string{"replacement", "lock loss"} {
		t.Run(scenario, func(t *testing.T) {
			routes := storetest.NewConflictOnceStore(memory.New())
			t.Cleanup(func() { _ = routes.Close() })
			key := slackThreadKey("C1", "100.000")
			require.NoError(t, storetest.Put(t.Context(), routes, key, store.Entry{TaskID: "task-1"}))
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			expected := store.DeliveryProgress{TextLen: 42}
			routes.Arm(func(entry *store.Entry, _ bool) bool {
				if scenario == "replacement" {
					entry.TaskID = "task-2"
				} else {
					cancel(channels.ErrTurnLockLost)
				}
				entry.DeliveryProgress = expected
				return true
			})
			adapter := &Adapter{gw: &channels.Facade{Routes: routes}, Logger: slog.New(slog.DiscardHandler)}
			adapter.recordDeliveryProgress(ctx, key.ChannelID, key.ThreadID, "task-1", store.DeliveryProgress{TextLen: 1})
			entry, found, err := routes.Get(t.Context(), key)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, expected, entry.DeliveryProgress)
		})
	}
}

func TestLockLostBeforeTurnRegistrationPreventsWork(t *testing.T) {
	locker := &memLocker{}
	adapter := &Adapter{Locker: locker, Logger: slog.New(slog.DiscardHandler)}
	require.True(t, adapter.acquireThread(t.Context(), "C1", "100.000"))
	t.Cleanup(func() { adapter.releaseThread("C1", "100.000") })
	locker.lose(turnLockName("C1", "100.000"))
	ctx, done := adapter.registerTurn(t.Context(), "C1", "100.000")
	defer done()
	require.ErrorIs(t, context.Cause(ctx), channels.ErrTurnLockLost)
}

func (l unavailableTurnLocker) WithContext(context.Context, string) (context.Context, context.CancelFunc, error) {
	return nil, nil, l.err
}

func TestTurnLockFailureDoesNotRunUnlocked(t *testing.T) {
	failure := errors.New("lock ACL denied")
	adapter := &Adapter{Locker: unavailableTurnLocker{err: failure}, Logger: slog.New(slog.DiscardHandler)}
	require.False(t, adapter.acquireThread(t.Context(), "C1", "100.000"))
	require.False(t, adapter.turnRunning("C1", "100.000"))
	require.ErrorIs(t, adapter.waitThreadIdle(t.Context(), "C1", "100.000"), failure)
}

type currentTurnGateway struct {
	*turnGateway
	current channels.TurnDeliveryRecord
	found   bool
}

func (g *currentTurnGateway) TurnDeliveryRecord(context.Context, channels.InboundMessage) (channels.TurnDeliveryRecord, bool, error) {
	return g.current, g.found, nil
}

func TestRecoverySkipsStaleTaskSnapshots(t *testing.T) {
	for _, recovery := range []string{"startup", "periodic"} {
		for _, currentTask := range []string{"", "replacement-task"} {
			t.Run(recovery+"/"+currentTask, func(t *testing.T) {
				gateway := &currentTurnGateway{turnGateway: newTurnGateway(), found: currentTask != ""}
				gateway.current = gateway.turn
				gateway.current.TaskID = currentTask
				adapter, _ := newTestAdapter(t)
				adapter.Locker, adapter.gw = &memLocker{}, gateway
				if recovery == "startup" {
					adapter.retryDeliveryRecovery(t.Context(), gateway.turn)
				} else {
					adapter.recoverAvailableDelivery(t.Context(), gateway.turn)
				}
				require.Zero(t, gateway.resumes())
			})
		}
	}
}
