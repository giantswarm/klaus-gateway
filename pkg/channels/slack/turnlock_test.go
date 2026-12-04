package slack

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"
	"github.com/valkey-io/valkey-go/valkeylock"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
	valkeystore "github.com/giantswarm/klaus-gateway/pkg/routing/store/valkey"
)

// memLocker is a Locker the adapters of one test share the way the
// processes of one deployment share a Valkey: one holder per name. lose
// takes a lock away from its holder, as a lapsed lease does.
type memLocker struct {
	mu   sync.Mutex
	held map[string]*context.CancelFunc
}

func (l *memLocker) TryWithContext(ctx context.Context, name string) (context.Context, context.CancelFunc, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, taken := l.held[name]; taken {
		return nil, nil, valkeylock.ErrNotLocked
	}
	held, cancel := context.WithCancel(ctx)
	if l.held == nil {
		l.held = make(map[string]*context.CancelFunc)
	}
	entry := &cancel
	l.held[name] = entry
	return held, func() {
		l.mu.Lock()
		if l.held[name] == entry {
			delete(l.held, name)
		}
		l.mu.Unlock()
		cancel()
	}, nil
}

func (l *memLocker) WithContext(ctx context.Context, name string) (context.Context, context.CancelFunc, error) {
	for {
		held, release, err := l.TryWithContext(ctx, name)
		if err == nil {
			return held, release, nil
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (l *memLocker) lose(name string) {
	l.mu.Lock()
	entry := l.held[name]
	delete(l.held, name)
	l.mu.Unlock()
	if entry != nil {
		(*entry)()
	}
}

// turnGateway is the routing store of a thread with turn's task recorded,
// and the controller's side of resuming and cancelling it.
type turnGateway struct {
	channels.Gateway
	turn channels.TurnDeliveryRecord

	mu             sync.Mutex
	canceled       []channels.InboundMessage
	resumed        int
	resumeMessages []channels.InboundMessage
}

func (g *turnGateway) TurnDeliveryRecords(context.Context, string) ([]channels.TurnDeliveryRecord, error) {
	return []channels.TurnDeliveryRecord{g.turn}, nil
}

func (g *turnGateway) TurnDeliveryRecord(context.Context, channels.InboundMessage) (channels.TurnDeliveryRecord, bool, error) {
	return g.turn, true, nil
}

func (g *turnGateway) CancelTurn(_ context.Context, msg channels.InboundMessage, taskID string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	msg.Recovery = map[string]string{"task": taskID}
	g.canceled = append(g.canceled, msg)
	return nil
}

func (g *turnGateway) RecoverTurnDelivery(_ context.Context, msg channels.InboundMessage, _ string) (<-chan channels.OutboundDelta, error) {
	g.mu.Lock()
	g.resumed++
	g.resumeMessages = append(g.resumeMessages, msg)
	g.mu.Unlock()
	out := make(chan channels.OutboundDelta, 2)
	out <- channels.OutboundDelta{Content: "the answer"}
	out <- channels.OutboundDelta{Done: true}
	close(out)
	return out, nil
}

func (g *turnGateway) resumes() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.resumed
}

func newTurnGateway() *turnGateway {
	return &turnGateway{
		Gateway: newMemoryRecorder(),
		turn: channels.TurnDeliveryRecord{
			Msg: channels.InboundMessage{
				Channel: ChannelName, ChannelID: "C1", ThreadID: "100.000", AgentRef: "worker",
				Recovery: map[string]string{recoveryKeyUser: "U1", recoveryKeyMessage: "100.001"},
			},
			TaskID: "task-1",
		},
	}
}

// Two stores on one Valkey are two gateway processes: a thread's turn is
// taken by one of them at a time.
func TestAcquireThread_OneTurnPerThreadAcrossProcesses(t *testing.T) {
	server := miniredis.RunT(t)
	process := func() *Adapter {
		s, err := valkeystore.New(valkeystore.Options{URL: server.Addr(), Timeout: time.Second})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })
		return &Adapter{Locker: s.Locker(), Logger: slog.New(slog.DiscardHandler)}
	}
	first, second := process(), process()

	require.True(t, first.acquireThread(t.Context(), "C1", "100.000"))
	require.False(t, second.acquireThread(t.Context(), "C1", "100.000"), "the thread is busy on the other process")
	require.True(t, second.lockedElsewhere(t.Context(), "C1", "100.000"))
	require.False(t, second.turnRunning("C1", "100.000"), "a refused take leaves no slot behind")
	require.True(t, second.acquireThread(t.Context(), "C1", "200.000"), "another thread is free")

	first.releaseThread("C1", "100.000")
	require.True(t, second.acquireThread(t.Context(), "C1", "100.000"))
}

func TestRegisterTurn_LostLockCancelsTheTurn(t *testing.T) {
	locker := &memLocker{}
	adapter := &Adapter{Locker: locker, Logger: slog.New(slog.DiscardHandler)}
	require.True(t, adapter.acquireThread(t.Context(), "C1", "100.000"))
	turnCtx, done := adapter.registerTurn(t.Context(), "C1", "100.000")

	locker.lose(turnLockName("C1", "100.000"))
	<-turnCtx.Done()
	require.ErrorIs(t, context.Cause(turnCtx), channels.ErrTurnLockLost)
	require.True(t, channels.PreserveDeliveryRecord(turnCtx), "another process delivers the task")
	done()
	adapter.releaseThread("C1", "100.000")
}

func TestRegisterTurn_StopIsNotALostLock(t *testing.T) {
	adapter := &Adapter{Locker: &memLocker{}, Logger: slog.New(slog.DiscardHandler)}
	require.True(t, adapter.acquireThread(t.Context(), "C1", "100.000"))
	turnCtx, done := adapter.registerTurn(t.Context(), "C1", "100.000")
	require.True(t, adapter.stopLocalTurn("C1", "100.000"))
	<-turnCtx.Done()
	require.False(t, channels.PreserveDeliveryRecord(turnCtx), "a stop cancels the task")
	done()
	adapter.releaseThread("C1", "100.000")
}

// A stop on a process that does not run the thread's turn cancels the task
// at the controller, as the person the turn runs for; the process that runs
// it sees the task end.
func TestStopThread_CancelsTheTurnAnotherProcessRuns(t *testing.T) {
	locker := &memLocker{}
	gateway := newTurnGateway()
	running := &Adapter{Locker: locker, Logger: slog.New(slog.DiscardHandler)}
	stopping := &Adapter{Locker: locker, Logger: slog.New(slog.DiscardHandler), gw: gateway}

	require.False(t, stopping.stopThread(t.Context(), "C1", "100.000"), "no process runs a turn")
	require.Empty(t, gateway.canceled)

	require.True(t, running.acquireThread(t.Context(), "C1", "100.000"))
	require.True(t, stopping.stopThread(t.Context(), "C1", "100.000"))
	require.Len(t, gateway.canceled, 1)
	require.Equal(t, "task-1", gateway.canceled[0].Recovery["task"])
	require.Equal(t, "U1", gateway.canceled[0].SenderID, "the cancel runs as the person the turn runs for")
	require.Equal(t, "100.000", gateway.canceled[0].ThreadID)
}

// A turn recorded in the store is taken over only once no process holds its
// thread, and delivered once.
func TestDeliveryRecoveryTurn_DeliversATurnNoProcessHolds(t *testing.T) {
	locker := &memLocker{}
	gateway := newTurnGateway()
	running := &Adapter{Locker: locker, Logger: slog.New(slog.DiscardHandler)}
	takingOver, _ := newTestAdapter(t)
	takingOver.Locker, takingOver.gw = locker, gateway

	require.True(t, running.acquireThread(t.Context(), "C1", "100.000"))
	takingOver.recoverAvailableDelivery(t.Context(), gateway.turn)
	require.Zero(t, gateway.resumes(), "a turn another process holds is left to it")

	running.releaseThread("C1", "100.000")
	takingOver.recoverAvailableDelivery(t.Context(), gateway.turn)
	require.Equal(t, 1, gateway.resumes(), "a turn no process holds is delivered")
	require.False(t, takingOver.turnRunning("C1", "100.000"), "the delivery released the thread")

	takingOver.recoverAvailableDelivery(t.Context(), gateway.turn)
	require.Equal(t, 1, gateway.resumes(), "the same task is not tried again within deliveryRecoveryCooldown")
}

func TestWaitThreadIdle_WaitsForAnotherProcess(t *testing.T) {
	locker := &memLocker{}
	running := &Adapter{Locker: locker, Logger: slog.New(slog.DiscardHandler)}
	waiting := &Adapter{Locker: locker, Logger: slog.New(slog.DiscardHandler)}
	require.True(t, running.acquireThread(t.Context(), "C1", "100.000"))

	idle := make(chan error, 1)
	go func() { idle <- waiting.waitThreadIdle(t.Context(), "C1", "100.000") }()
	select {
	case err := <-idle:
		t.Fatalf("the thread is busy on the other process, yet the wait returned (%v)", err)
	case <-time.After(50 * time.Millisecond):
	}
	running.releaseThread("C1", "100.000")
	require.NoError(t, <-idle)
	require.True(t, waiting.acquireThread(t.Context(), "C1", "100.000"))
}
