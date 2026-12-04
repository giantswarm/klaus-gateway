package channels_test

import (
	"testing"

	a2apkg "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store/storetest"
)

func TestRecoverTurnDeliveryReadsTerminalTaskWithoutSubscribing(t *testing.T) {
	for _, scenario := range []string{"already completed", "completed before subscription"} {
		t.Run(scenario, func(t *testing.T) {
			agent := newFakeAgent()
			completed := &a2apkg.Task{
				ID: "task-7", ContextID: "inst-1", Status: a2apkg.TaskStatus{State: a2apkg.TaskStateCompleted},
				Artifacts: []*a2apkg.Artifact{{ID: "answer", Parts: a2apkg.ContentParts{a2apkg.NewTextPart("the answer")}}},
			}
			agent.tasks[completed.ID] = completed
			agent.subscribeErr = a2apkg.ErrUnsupportedOperation
			if scenario == "completed before subscription" {
				agent.reads = []taskRead{
					{task: &a2apkg.Task{ID: completed.ID, ContextID: completed.ContextID, Status: a2apkg.TaskStatus{State: a2apkg.TaskStateWorking}}},
					{task: completed},
				}
			}
			facade, routes := newA2AFacade(agent)
			t.Cleanup(func() { _ = routes.Close() })
			message := slackMsg("")
			key := store.Key{Channel: message.Channel, ChannelID: message.ChannelID, ThreadID: message.ThreadID}
			require.NoError(t, storetest.Put(t.Context(), routes, key, store.Entry{
				AgentRef: "kagent/worker", AgentInstanceID: string(completed.ContextID), TaskID: string(completed.ID),
			}))
			deltas, err := facade.RecoverTurnDelivery(t.Context(), message, string(completed.ID))
			require.NoError(t, err)
			require.Equal(t, []channels.OutboundDelta{{Content: "the answer"}, {Done: true}}, drain(t, deltas))
			agent.mu.Lock()
			defer agent.mu.Unlock()
			if scenario == "already completed" {
				require.Empty(t, agent.subscribed)
				require.Len(t, agent.gotTasks, 1)
			} else {
				require.Equal(t, []a2apkg.TaskID{completed.ID}, agent.subscribed)
				require.Len(t, agent.gotTasks, 2)
			}
		})
	}
}
