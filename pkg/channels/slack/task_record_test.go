package slack

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	a2apkg "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store/memory"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store/storetest"
)

type journalAgent struct {
	channels.AgentClient
	state       a2apkg.TaskState
	canceled    atomic.Int32
	beforeFirst func()
}

func (a *journalAgent) CancelTask(context.Context, a2apkg.TaskID) (*a2apkg.Task, error) {
	a.canceled.Add(1)
	return nil, nil
}

func (a *journalAgent) Stream(ctx context.Context, sessionID string, _ *a2apkg.Message) iter.Seq2[a2apkg.Event, error] {
	return func(yield func(a2apkg.Event, error) bool) {
		if a.beforeFirst != nil {
			a.beforeFirst()
		}
		if yield(&a2apkg.Task{ID: "task-1", ContextID: sessionID, Status: a2apkg.TaskStatus{State: a.state}}, nil) {
			<-ctx.Done()
		}
	}
}

type taskJournalStore struct {
	store.Store
	mu       sync.Mutex
	fail     bool
	attempts int
}

func (s *taskJournalStore) Update(ctx context.Context, key store.Key, mutate func(*store.Entry, bool) bool) error {
	var rejected bool
	err := s.Store.Update(ctx, key, func(entry *store.Entry, found bool) bool {
		if !mutate(entry, found) {
			return false
		}
		if entry.TaskID == "" {
			return true
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.attempts++
		rejected = s.fail
		return !rejected
	})
	if rejected {
		return errors.New("task journal unavailable")
	}
	return err
}

func TestTaskRecordAndInboxTransitionAreAtomic(t *testing.T) {
	for _, scenario := range []struct {
		name         string
		recoverStore bool
		cause        error
		state        a2apkg.TaskState
		cancels      int32
	}{
		{"shutdown with failed journal", false, channels.ErrShutdown, a2apkg.TaskStateWorking, 0},
		{"shutdown after journal recovers", true, channels.ErrShutdown, a2apkg.TaskStateWorking, 0},
		{"stop with failed journal", false, context.Canceled, a2apkg.TaskStateWorking, 1},
		{"completed task with failed journal", false, context.Canceled, a2apkg.TaskStateCompleted, 0},
		{"paused task with failed journal", false, context.Canceled, a2apkg.TaskStateInputRequired, 0},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conflicts := storetest.NewConflictOnceStore(memory.New())
				routes := &taskJournalStore{Store: conflicts, fail: true}
				defer func() { require.NoError(t, routes.Close()) }()
				agent := &journalAgent{state: scenario.state}
				if scenario.recoverStore {
					agent.beforeFirst = func() {
						conflicts.Arm(func(entry *store.Entry, _ bool) bool {
							var held heldState
							if err := json.Unmarshal(entry.Held, &held); err != nil {
								panic(err)
							}
							held.Inbox = append(held.Inbox, queuedMessage{heldMessage: heldMessageOf(channels.InboundMessage{MessageID: "100.002", Text: "second input"}, "D1", time.Now())})
							var err error
							entry.Held, err = held.marshal()
							if err != nil {
								panic(err)
							}
							return true
						})
					}
				}
				facade := &channels.Facade{Agent: agent, Routes: routes, Durable: true, ThreadTTL: channels.DefaultThreadTTL}
				key := store.Key{Channel: ChannelName, ChannelID: "D1", ThreadID: "100.000"}
				held, err := (heldState{Inbox: []queuedMessage{{heldMessage: heldMessageOf(channels.InboundMessage{MessageID: "100.001", Text: "input"}, "D1", time.Now())}}}).marshal()
				require.NoError(t, err)
				require.NoError(t, facade.UpdateThreadRecord(t.Context(), key.Channel, key.ChannelID, key.ThreadID, func(entry *store.Entry, _ bool) bool {
					entry.AgentRef, entry.Initiator, entry.AgentInstanceID, entry.Held = "worker", "U1", "session", held
					return true
				}))
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(channels.ErrShutdown)
				msg := channels.InboundMessage{Channel: key.Channel, ChannelID: key.ChannelID, ThreadID: key.ThreadID, MessageID: "100.001", AgentRef: "worker", Text: "input", SenderID: "U1", BearerToken: "fixture-token", Recovery: map[string]string{recoveryKeyMessage: "100.001"}}
				msg.UpdateTaskRecord = func(entry *store.Entry) error { return removeQueuedInput(entry, msg.MessageID) }
				deltas, err := facade.SendCompletion(ctx, msg)
				require.NoError(t, err)
				synctest.Wait()
				routes.mu.Lock()
				require.Positive(t, routes.attempts)
				routes.mu.Unlock()
				entry, found, err := facade.ThreadRecord(t.Context(), key.Channel, key.ChannelID, key.ThreadID)
				require.NoError(t, err)
				require.True(t, found)
				require.Empty(t, entry.TaskID)
				require.Contains(t, string(entry.Held), "input")
				if scenario.recoverStore {
					routes.mu.Lock()
					routes.fail = false
					routes.mu.Unlock()
					time.Sleep(time.Minute)
					synctest.Wait()
				}
				cancel(scenario.cause)
				for range deltas {
				}
				entry, _, err = facade.ThreadRecord(t.Context(), key.Channel, key.ChannelID, key.ThreadID)
				require.NoError(t, err)
				require.Equal(t, scenario.cancels, agent.canceled.Load())
				if scenario.recoverStore {
					require.Equal(t, "task-1", entry.TaskID)
					require.Equal(t, msg.MessageID, entry.Recovery[recoveryKeyMessage])
					require.Contains(t, string(entry.Held), "second input")
					require.NotContains(t, string(entry.Held), "100.001")
				} else {
					require.Empty(t, entry.TaskID)
					require.Contains(t, string(entry.Held), "input")
				}
			})
		})
	}
}

func TestRecoveryCannotRemoveInputWithoutMatchingTask(t *testing.T) {
	for _, resumeID := range []string{"", "different-message", "100.001"} {
		adapter, _ := newTestAdapter(t)
		held, err := (heldState{Inbox: []queuedMessage{{heldMessage: heldMessageOf(channels.InboundMessage{MessageID: "100.001"}, "D1", time.Now())}}}).marshal()
		require.NoError(t, err)
		require.NoError(t, adapter.gw.UpdateThreadRecord(t.Context(), ChannelName, "D1", "100.000", func(entry *store.Entry, _ bool) bool {
			entry.AgentRef, entry.Held = "worker", held
			if resumeID != "" {
				entry.TaskID = "task"
			}
			entry.Recovery = map[string]string{recoveryKeyMessage: resumeID}
			return true
		}))
		adapter.unqueueTurn(t.Context(), "D1", "100.000", "100.001")
		entry, _, err := adapter.gw.ThreadRecord(t.Context(), ChannelName, "D1", "100.000")
		require.NoError(t, err)
		require.Equal(t, resumeID == "100.001", len(entry.Held) == 0)
	}
}

func (*journalAgent) ListTasks(context.Context, *a2apkg.ListTasksRequest) (*a2apkg.ListTasksResponse, error) {
	return &a2apkg.ListTasksResponse{}, nil
}
