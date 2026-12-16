package channels_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	a2apkg "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/stretchr/testify/require"

	pkga2a "github.com/giantswarm/klaus-gateway/pkg/a2a"
	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store/memory"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store/storetest"
)

// usageTask is a completed task whose stored usage total is the sum of
// counts, each an input and an output count; without counts it records none.
func usageTask(id string, at time.Time, counts ...[2]int) *a2apkg.Task {
	task := &a2apkg.Task{ID: a2apkg.TaskID(id), Status: a2apkg.TaskStatus{State: a2apkg.TaskStateCompleted, Timestamp: &at}}
	if len(counts) == 0 {
		return task
	}
	var input, output int
	for _, count := range counts {
		input, output = input+count[0], output+count[1]
	}
	task.Metadata = map[string]any{pkga2a.UsageExtensionURI: map[string]any{
		"inputTokens": float64(input), "outputTokens": float64(output), "totalTokens": float64(input + output),
	}}
	return task
}

func usageFacade(t *testing.T, entry store.Entry, agent *fakeAgent) (*channels.Facade, channels.InboundMessage) {
	t.Helper()
	routes := memory.New()
	t.Cleanup(func() { _ = routes.Close() })
	key := store.Key{Channel: "slack", ChannelID: "C1", ThreadID: "T1"}
	require.NoError(t, storetest.Put(t.Context(), routes, key, entry))
	msg := channels.InboundMessage{Channel: key.Channel, ChannelID: key.ChannelID, ThreadID: key.ThreadID, BearerToken: "fixture-person-token"}
	return &channels.Facade{Agent: agent, Routes: routes}, msg
}

// The Session's usage is summed from every listed task's stored total, across
// pages, as the caller; the last task is the most recently updated one.
func TestSessionUsage_SumsTheSessionTasks(t *testing.T) {
	base := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	agent := newFakeAgent()
	agent.taskPages = [][]*a2apkg.Task{
		{usageTask("t2", base.Add(2*time.Minute), [2]int{30, 20}, [2]int{5, 5}), usageTask("t0", base)},
		{usageTask("t1", base.Add(time.Minute), [2]int{100, 50})},
	}
	facade, msg := usageFacade(t, store.Entry{AgentRef: "worker", AgentInstanceID: "session-1"}, agent)

	usage, ok, err := facade.SessionUsage(t.Context(), msg)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, channels.TokenUsage{InputTokens: 35, OutputTokens: 25, TotalTokens: 60}, usage.LastTask)
	require.Equal(t, channels.TokenUsage{InputTokens: 135, OutputTokens: 75, TotalTokens: 210}, usage.Session)
	require.False(t, usage.Partial)
	require.Equal(t, 3, usage.TasksRead)
	require.Equal(t, 3, usage.TasksTotal)

	require.Len(t, agent.listed, 2)
	first := agent.listed[0]
	require.Equal(t, "session-1", first.ContextID)
	require.False(t, first.IncludeArtifacts, "the usage is on the task, not its artifacts")
	require.Equal(t, 0, *first.HistoryLength)
	require.Equal(t, "1", agent.listed[1].PageToken)
	require.Equal(t, []string{"fixture-person-token", "fixture-person-token"}, agent.listedAs)
}

// A Session listing past the page cap reports what it read as partial.
func TestSessionUsage_PartialPastThePageCap(t *testing.T) {
	agent := newFakeAgent()
	for i := range 25 {
		agent.taskPages = append(agent.taskPages, []*a2apkg.Task{usageTask(fmt.Sprint("t", i), time.Now(), [2]int{1, 1})})
	}
	facade, msg := usageFacade(t, store.Entry{AgentRef: "worker", AgentInstanceID: "session-1"}, agent)

	usage, ok, err := facade.SessionUsage(t.Context(), msg)
	require.NoError(t, err)
	require.True(t, ok)
	require.True(t, usage.Partial)
	require.Len(t, agent.listed, 20)
	require.Equal(t, 20, usage.Session.InputTokens)
	require.Equal(t, 20, usage.TasksRead)
	require.Equal(t, 25, usage.TasksTotal)
	require.Zero(t, usage.LastTask, "the unread tasks may hold the last turn")
}

func TestSessionUsage_NothingToReport(t *testing.T) {
	t.Run("no session", func(t *testing.T) {
		agent := newFakeAgent()
		facade, msg := usageFacade(t, store.Entry{AgentRef: "worker"}, agent)
		_, ok, err := facade.SessionUsage(t.Context(), msg)
		require.NoError(t, err)
		require.False(t, ok)
		require.Empty(t, agent.listed, "a thread without a Session lists nothing")
	})
	t.Run("no usage recorded", func(t *testing.T) {
		agent := newFakeAgent()
		agent.taskPages = [][]*a2apkg.Task{{usageTask("t0", time.Now())}}
		facade, msg := usageFacade(t, store.Entry{AgentRef: "worker", AgentInstanceID: "session-1"}, agent)
		_, ok, err := facade.SessionUsage(t.Context(), msg)
		require.NoError(t, err)
		require.False(t, ok)
	})
	t.Run("listing refused", func(t *testing.T) {
		agent := newFakeAgent()
		agent.listErr = errors.New("controller unavailable")
		facade, msg := usageFacade(t, store.Entry{AgentRef: "worker", AgentInstanceID: "session-1"}, agent)
		_, ok, err := facade.SessionUsage(t.Context(), msg)
		require.Error(t, err)
		require.False(t, ok)
	})
}
