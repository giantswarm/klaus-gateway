package channels

import (
	"context"
	"errors"
	"iter"
	"testing"
	"testing/synctest"

	a2apkg "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/stretchr/testify/require"

	pkga2a "github.com/giantswarm/klaus-gateway/pkg/a2a"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store/memory"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store/storetest"
)

func TestTaskRegistrationRespectsReplacementAndLockLoss(t *testing.T) {
	for _, scenario := range []string{"replacement", "lock loss"} {
		t.Run(scenario, func(t *testing.T) {
			routes := storetest.NewConflictOnceStore(memory.New())
			t.Cleanup(func() { _ = routes.Close() })
			key := store.Key{Channel: "slack", ChannelID: "C1", ThreadID: "T1"}
			require.NoError(t, storetest.Put(t.Context(), routes, key, store.Entry{}))
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			routes.Arm(func(entry *store.Entry, _ bool) bool {
				if scenario == "replacement" {
					entry.TaskID = "task-2"
				} else {
					cancel(ErrTurnLockLost)
				}
				return true
			})
			facade := &Facade{Routes: routes}
			require.False(t, facade.rememberTask(ctx, key, "task-1", nil, nil))
			entry, found, err := routes.Get(t.Context(), key)
			require.NoError(t, err)
			require.True(t, found)
			require.NotEqual(t, "task-1", entry.TaskID)
		})
	}
}

type cancelResponseAgent struct {
	AgentClient
	result    *a2apkg.Task
	err       error
	called    bool
	bearer    string
	reference string
}

func (a *cancelResponseAgent) CancelTask(ctx context.Context, _ a2apkg.TaskID) (*a2apkg.Task, error) {
	a.called = true
	a.bearer, a.reference = pkga2a.ForwardedTokenFromContext(ctx), pkga2a.AgentRefFromContext(ctx)
	return a.result, a.err
}

func TestCancelTurnRequiresConfirmedCancellationOfCurrentTask(t *testing.T) {
	for _, scenario := range []struct {
		name   string
		result *a2apkg.Task
		err    error
		taskID string
	}{
		{"canceled", &a2apkg.Task{Status: a2apkg.TaskStatus{State: a2apkg.TaskStateCanceled}}, nil, "task-1"},
		{"still working", &a2apkg.Task{Status: a2apkg.TaskStatus{State: a2apkg.TaskStateWorking}}, nil, "task-1"},
		{"missing response", nil, nil, "task-1"},
		{"refused", nil, errors.New("controller unavailable"), "task-1"},
		{"stale task", nil, nil, "task-2"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			routes := memory.New()
			t.Cleanup(func() { _ = routes.Close() })
			key := store.Key{Channel: "slack", ChannelID: "C1", ThreadID: "T1"}
			require.NoError(t, storetest.Put(t.Context(), routes, key, store.Entry{AgentRef: "worker", AgentInstanceID: "session", TaskID: "task-1"}))
			agent := &cancelResponseAgent{result: scenario.result, err: scenario.err}
			facade := &Facade{Agent: agent, Routes: routes}
			msg := InboundMessage{Channel: key.Channel, ChannelID: key.ChannelID, ThreadID: key.ThreadID, AgentRef: "worker", BearerToken: "fixture-person-token"}
			err := facade.CancelTurn(t.Context(), msg, scenario.taskID)
			if scenario.name == "canceled" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			if scenario.name == "stale task" {
				require.False(t, agent.called)
			} else {
				require.Equal(t, msg.BearerToken, agent.bearer)
				require.Equal(t, msg.AgentRef, agent.reference)
			}
			entry, _, err := routes.Get(t.Context(), key)
			require.NoError(t, err)
			require.Equal(t, "task-1", entry.TaskID, "cancellation does not acknowledge delivery")
		})
	}
}

func TestLockLossPreservesTerminalTaskBlockedOnDelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		routes := memory.New()
		t.Cleanup(func() { _ = routes.Close() })
		key := store.Key{Channel: "slack", ChannelID: "C1", ThreadID: "T1"}
		require.NoError(t, storetest.Put(t.Context(), routes, key, store.Entry{}))
		facade := &Facade{Routes: routes}
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		terminalReached := make(chan struct{})
		events := iter.Seq2[a2apkg.Event, error](func(yield func(a2apkg.Event, error) bool) {
			info := a2apkg.TaskInfo{TaskID: "task-1", ContextID: "session"}
			if !yield(&a2apkg.Task{ID: info.TaskID, ContextID: info.ContextID, Status: a2apkg.TaskStatus{State: a2apkg.TaskStateWorking}}, nil) {
				return
			}
			for range 16 {
				if !yield(&a2apkg.TaskArtifactUpdateEvent{TaskID: info.TaskID, ContextID: info.ContextID, Append: true, Artifact: &a2apkg.Artifact{ID: "answer", Parts: a2apkg.ContentParts{a2apkg.NewTextPart("x")}}}, nil) {
					return
				}
			}
			close(terminalReached)
			yield(a2apkg.NewStatusUpdateEvent(info, a2apkg.TaskStateCompleted, nil), nil)
		})
		deltas, err := facade.streamTask(ctx, key, "session", "", nil, nil, events)
		require.NoError(t, err)
		synctest.Wait()
		select {
		case <-terminalReached:
		default:
			t.Fatal("terminal event was not reached")
		}
		cancel(ErrTurnLockLost)
		for range deltas {
		}
		entry, found, err := routes.Get(t.Context(), key)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, "task-1", entry.TaskID)
	})
}

func TestAcknowledgeDeliveryKeepsAnotherTaskAndPreservesRecovery(t *testing.T) {
	for _, cause := range []error{nil, ErrShutdown, ErrTurnLockLost} {
		for _, taskID := range []string{"task-1", "task-2"} {
			t.Run(taskID+"/"+stringCause(cause), func(t *testing.T) {
				routes := memory.New()
				t.Cleanup(func() { _ = routes.Close() })
				key := store.Key{Channel: "slack", ChannelID: "C1", ThreadID: "T1"}
				require.NoError(t, storetest.Put(t.Context(), routes, key, store.Entry{TaskID: taskID}))
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				if cause != nil {
					cancel(cause)
				}
				facade := &Facade{Routes: routes}
				require.NoError(t, facade.AcknowledgeDelivery(ctx, InboundMessage{Channel: key.Channel, ChannelID: key.ChannelID, ThreadID: key.ThreadID}, "task-1"))
				entry, _, err := routes.Get(t.Context(), key)
				require.NoError(t, err)
				if cause == nil && taskID == "task-1" {
					require.Empty(t, entry.TaskID)
				} else {
					require.Equal(t, taskID, entry.TaskID)
				}
			})
		}
	}
}

func stringCause(cause error) string {
	if cause == nil {
		return "delivered"
	}
	return cause.Error()
}
