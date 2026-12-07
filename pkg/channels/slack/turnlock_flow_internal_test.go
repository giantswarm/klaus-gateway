package slack

import (
	"context"
	"iter"
	"log/slog"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	a2apkg "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
	valkeystore "github.com/giantswarm/klaus-gateway/pkg/routing/store/valkey"
)

type sharedTaskAgent struct {
	channels.AgentClient
	mu         sync.Mutex
	state      a2apkg.TaskState
	changed    chan struct{}
	subscribed chan struct{}
	cancels    int
}

func (a *sharedTaskAgent) task() *a2apkg.Task {
	a.mu.Lock()
	defer a.mu.Unlock()
	task := &a2apkg.Task{ID: "task-1", ContextID: "session", Status: a2apkg.TaskStatus{State: a.state}}
	if a.state == a2apkg.TaskStateCompleted {
		task.Artifacts = []*a2apkg.Artifact{{ID: "answer", Parts: a2apkg.ContentParts{a2apkg.NewTextPart("the recovered answer")}}}
	}
	return task
}

func (a *sharedTaskAgent) GetTask(context.Context, a2apkg.TaskID) (*a2apkg.Task, error) {
	return a.task(), nil
}

func (a *sharedTaskAgent) Subscribe(ctx context.Context, _ a2apkg.TaskID) iter.Seq2[a2apkg.Event, error] {
	return func(yield func(a2apkg.Event, error) bool) {
		task := a.task()
		select {
		case a.subscribed <- struct{}{}:
		default:
		}
		if !yield(task, nil) || task.Status.State != a2apkg.TaskStateWorking {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-a.changed:
			yield(a.task(), nil)
		}
	}
}

func (a *sharedTaskAgent) finish(state a2apkg.TaskState) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.state = state
	close(a.changed)
}

func (a *sharedTaskAgent) CancelTask(context.Context, a2apkg.TaskID) (*a2apkg.Task, error) {
	a.mu.Lock()
	a.cancels++
	a.mu.Unlock()
	a.finish(a2apkg.TaskStateCanceled)
	return a.task(), nil
}

func TestSharedValkeyTurnCancellationAndCrashRecovery(t *testing.T) {
	for _, scenario := range []string{"remote stop", "lost process"} {
		t.Run(scenario, func(t *testing.T) {
			server := miniredis.RunT(t)
			thread := &fakeThread{}
			slackAPI := httptest.NewServer(thread.handler())
			t.Cleanup(slackAPI.Close)
			agent := &sharedTaskAgent{state: a2apkg.TaskStateWorking, changed: make(chan struct{}), subscribed: make(chan struct{}, 2)}
			newReplica := func() (*Adapter, *valkeystore.Store) {
				adapter := &Adapter{APIBase: slackAPI.URL, Secrets: Secrets{BotToken: "fixture-token"}, Logger: slog.New(slog.DiscardHandler)}
				t.Cleanup(func() { _ = adapter.Stop(context.WithoutCancel(t.Context())) })
				routes := newValkeyStore(t, server.Addr())
				adapter.gw = &channels.Facade{Agent: agent, Routes: routes, Durable: true}
				adapter.Locker = routes.Locker()
				return adapter, routes
			}
			first, firstStore := newReplica()
			second, secondStore := newReplica()
			key := slackThreadKey("C1", "100.000")
			require.NoError(t, first.gw.UpdateThreadRecord(t.Context(), key.Channel, key.ChannelID, key.ThreadID, func(entry *store.Entry, _ bool) bool {
				entry.AgentRef, entry.AgentInstanceID, entry.TaskID = "worker", "session", "task-1"
				entry.Initiator = "U1"
				entry.Recovery = recoveryData("U1", "")
				return true
			}))
			turn, found, err := first.gw.TurnDeliveryRecord(t.Context(), channels.InboundMessage{Channel: key.Channel, ChannelID: key.ChannelID, ThreadID: key.ThreadID})
			require.NoError(t, err)
			require.True(t, found)
			require.True(t, first.acquireThread(t.Context(), key.ChannelID, key.ThreadID))
			finished := make(chan recoverOutcome, 1)
			go func() {
				outcome := first.deliverRecordedTurn(t.Context(), turn)
				first.releaseThread(key.ChannelID, key.ThreadID)
				finished <- outcome
			}()
			select {
			case <-agent.subscribed:
			case <-time.After(flowWait):
				t.Fatal("first replica did not subscribe")
			}
			require.False(t, second.acquireThread(t.Context(), key.ChannelID, key.ThreadID))
			if scenario == "remote stop" {
				require.True(t, second.stopThread(t.Context(), key.ChannelID, key.ThreadID))
			} else {
				firstStore.Locker().Close()
			}
			select {
			case <-finished:
			case <-time.After(flowWait):
				t.Fatal("first replica did not release its turn")
			}
			if scenario == "lost process" {
				server.FastForward(5 * time.Second)
				agent.finish(a2apkg.TaskStateCompleted)
				second.recoverAvailableDelivery(t.Context(), turn)
				require.Equal(t, []capturedMessage{{"the recovered answer"}}, thread.finalMessages())
			}
			entry, found, err := secondStore.Get(t.Context(), key)
			require.NoError(t, err)
			require.True(t, found)
			require.Empty(t, entry.TaskID, "delivery is acknowledged through the shared store")
			agent.mu.Lock()
			if scenario == "remote stop" {
				require.Equal(t, 1, agent.cancels)
			} else {
				require.Zero(t, agent.cancels, "losing a process does not cancel its A2A task")
			}
			agent.mu.Unlock()
			second.recoverAvailableDelivery(t.Context(), turn)
			if scenario == "lost process" {
				require.Equal(t, []capturedMessage{{"the recovered answer"}}, thread.finalMessages(), "a stale scan cannot post the answer again")
			}
			require.False(t, second.turnRunning(key.ChannelID, key.ThreadID))
		})
	}
}

func (*sharedTaskAgent) ListTasks(context.Context, *a2apkg.ListTasksRequest) (*a2apkg.ListTasksResponse, error) {
	return &a2apkg.ListTasksResponse{}, nil
}
