package slack

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	a2apkg "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/stretchr/testify/require"

	pkga2a "github.com/giantswarm/klaus-gateway/pkg/a2a"
	"github.com/giantswarm/klaus-gateway/pkg/channels"
)

// usageGateway answers SessionUsage as a Session's controller would, over the
// memory-store facade the rest of the adapter reads.
type usageGateway struct {
	*channels.Facade
	usage channels.SessionUsage
	ok    bool
	err   error
	asked []channels.InboundMessage
}

func (g *usageGateway) SessionUsage(_ context.Context, msg channels.InboundMessage) (channels.SessionUsage, bool, error) {
	g.asked = append(g.asked, msg)
	return g.usage, g.ok, g.err
}

func newUsageAdapter(gw *usageGateway) *Adapter {
	gw.Facade = newMemoryRecorder()
	a := &Adapter{DefaultAgent: "kagent/sre-agent", Logger: testLogger()}
	a.gw = gw
	return a
}

// The report shows what the controller records for the thread's Session, read
// as the person asking: any replica answers the same.
func TestUsageReport_FromTheSession(t *testing.T) {
	gw := &usageGateway{ok: true, usage: channels.SessionUsage{
		LastTask: channels.TokenUsage{InputTokens: 30, OutputTokens: 20, TotalTokens: 50},
		Session:  channels.TokenUsage{InputTokens: 130, OutputTokens: 70, TotalTokens: 200},
	}}
	a := newUsageAdapter(gw)
	ctx := pkga2a.WithForwardedToken(t.Context(), "fixture-person-token")

	report := a.usageReport(ctx, "U1", "T1", "C1")
	require.Contains(t, report, "Last turn — in 30 · out 20")
	require.Contains(t, report, "Session — in 130 · out 70")
	require.NotContains(t, report, "total", "the card shows no total: Anthropic models report none")
	require.NotContains(t, report, "at least")

	require.Len(t, gw.asked, 1)
	asked := gw.asked[0]
	require.Equal(t, ChannelName, asked.Channel)
	require.Equal(t, "C1", asked.ChannelID)
	require.Equal(t, "T1", asked.ThreadID)
	require.Equal(t, "U1", asked.SenderID)
	require.Equal(t, "fixture-person-token", asked.BearerToken)
	require.Equal(t, "kagent/sre-agent", asked.AgentRef)
}

// A Session with more tasks than one report reads shows a lower bound and no
// last turn: whether the unread tasks are the oldest or the newest depends on
// the controller's listing order.
func TestUsageReport_PartialSession(t *testing.T) {
	a := newUsageAdapter(&usageGateway{ok: true, usage: channels.SessionUsage{
		Session: channels.TokenUsage{InputTokens: 10, OutputTokens: 5}, TasksRead: 2000, TasksTotal: 2400, Partial: true,
	}})
	report := a.usageReport(t.Context(), "U1", "T1", "C1")
	require.Contains(t, report, "Session — at least in 10 · out 5, from 2000 of its 2400 tasks")
	require.NotContains(t, report, "Last turn")
}

// A thread without a Session, a top-level DM message among them, gets the
// guidance in a DM and in a channel alike; a controller failure says so.
func TestUsageReport_NoSessionOrNoAnswer(t *testing.T) {
	for _, channel := range []string{"C1", "D1"} {
		a := newUsageAdapter(&usageGateway{})
		report := a.usageReport(t.Context(), "U1", "300.000", channel)
		require.Contains(t, report, "counts the agent's answers in the thread it is sent in", channel)
	}
	a := newUsageAdapter(&usageGateway{err: errors.New("controller unavailable")})
	require.Equal(t, usageUnavailableNotice, a.usageReport(t.Context(), "U1", "T1", "C1"))
	a = newUsageAdapter(&usageGateway{err: fmt.Errorf("channels: list session tasks: %w", a2apkg.ErrUnauthorized)})
	require.Equal(t, usageNotPermittedNotice, a.usageReport(t.Context(), "U1", "T1", "C1"), "a refusal is not an outage")
}

// TestBatchedWriter_SumsUsageAcrossTurn verifies the run loop sums the per-call
// usage kagent reports into the turn's timeline.
func TestBatchedWriter_SumsUsageAcrossTurn(t *testing.T) {
	w := newBatchedWriterWithClient(&slackAPIClient{}, "C1", "T1", nil)
	ctx, timer := channels.BeginTurn(t.Context(), ChannelName, time.Now())

	ch := make(chan channels.OutboundDelta, 3)
	ch <- channels.OutboundDelta{Usage: &channels.TokenUsage{InputTokens: 100, OutputTokens: 50, TotalTokens: 150}}
	ch <- channels.OutboundDelta{Usage: &channels.TokenUsage{InputTokens: 30, OutputTokens: 20, TotalTokens: 50}}
	ch <- channels.OutboundDelta{Done: true}
	close(ch)

	require.NoError(t, w.run(ctx, ch))
	require.Equal(t, channels.TokenUsage{InputTokens: 130, OutputTokens: 70, TotalTokens: 200}, timer.Usage())
}

// A tool storm puts nothing on the thread: no message, no post, however many
// calls stream. Every call and result still reaches the tool log the "Inspect
// agent steps" shortcut shows.
func TestBatchedWriter_ToolCallsPutNothingOnTheThread(t *testing.T) {
	ft := &fakeThread{}
	srv := httptest.NewServer(ft.handler())
	t.Cleanup(srv.Close)

	a := &Adapter{Logger: testLogger()}
	w := newBatchedWriterWithClient(&slackAPIClient{baseURL: srv.URL}, "C1", "T1", nil)
	w.adapter = a

	const calls = 50
	ch := make(chan channels.OutboundDelta, 2*calls+1)
	for i := range calls {
		id := fmt.Sprintf("c%d", i)
		ch <- channels.OutboundDelta{Kind: channels.DeltaToolActivity, Tool: &channels.ToolActivity{
			Name: "list_pods", Kind: channels.ToolCall, CallID: id,
		}}
		ch <- channels.OutboundDelta{Kind: channels.DeltaToolActivity, Tool: &channels.ToolActivity{
			Name: "list_pods", Kind: channels.ToolResult, CallID: id, Response: map[string]any{"output": "ok"},
		}}
	}
	ch <- channels.OutboundDelta{Done: true}
	close(ch)

	require.NoError(t, w.run(t.Context(), ch))

	require.Empty(t, ft.streams(), "no message is opened for tool calls")
	require.Equal(t, 0, ft.postCount(), "and none is posted")
	entries, dropped := a.toolLogSnapshot("C1", "T1")
	require.Zero(t, dropped)
	require.Len(t, entries, calls, "every call is recorded for the inspection shortcut")
	for _, e := range entries {
		require.Equal(t, toolDone, e.state, "with its result")
	}
}

func TestIndentJSON_TruncatesAndEmpty(t *testing.T) {
	require.Equal(t, "", indentJSON(nil, 100))
	require.Equal(t, "", indentJSON(map[string]any{}, 100))
	require.Equal(t, "{\n  \"a\": \"b\"\n}", indentJSON(map[string]any{"a": "b"}, 100))
	require.Equal(t, "[\n  1,\n  2\n]", indentJSONValue([]any{1, 2}, 100), "an array indents like an object")
	require.Contains(t, indentJSON(map[string]any{"q": "x > 0.5 && y < 1"}, 100), `"q": "x > 0.5 && y < 1"`,
		"the real characters, not JSON's HTML escapes")

	out := indentJSON(map[string]any{"k": "0123456789"}, 8)
	require.Len(t, []rune(out), 8, "7 runes + ellipsis")
	require.Contains(t, out, "…")
}

// fakeModelSource counts lookups and returns a fixed model.
type fakeModelSource struct {
	calls    atomic.Int32
	model    string
	provider string
}

func (f *fakeModelSource) AgentModel(_ context.Context, _ string) (string, string, error) {
	f.calls.Add(1)
	return f.model, f.provider, nil
}

// The model is looked up as the caller on every report: whether the agent is
// theirs is the controller's answer to them.
func TestUsageReport_IncludesModelLineAsTheCaller(t *testing.T) {
	source := &fakeModelSource{model: "gpt-5", provider: "OpenAI"}
	a := newUsageAdapter(&usageGateway{ok: true})
	a.Models = source

	report := a.usageReport(t.Context(), "U1", "T1", "C1")
	require.Contains(t, report, "Model — OpenAI/gpt-5")

	_ = a.usageReport(t.Context(), "U1", "T1", "C1")
	require.Equal(t, int32(2), source.calls.Load(), "no label is kept for another report")
}

// perRefModelSource returns a distinct model per agentRef, so a test can tell
// which agent's model a report resolved.
type perRefModelSource struct{}

func (perRefModelSource) AgentModel(_ context.Context, agentRef string) (string, string, error) {
	return "model-of-" + agentRef, "", nil
}

// In a thread bound to a non-default agent (/agent selection), the /usage
// model line names the bound agent's model, not the default's, and the usage
// is read from that agent.
func TestUsageReport_ModelLineFollowsThreadBinding(t *testing.T) {
	gw := &usageGateway{ok: true}
	a := newUsageAdapter(gw)
	a.DefaultAgent, a.Models = "kagent/default-agent", perRefModelSource{}
	require.NoError(t, a.bindThreadAgent(t.Context(), "C1", "T1", "kagent/sre-agent"))

	require.Contains(t, a.usageReport(t.Context(), "U1", "T1", "C1"), "Model — model-of-kagent/sre-agent")
	require.Equal(t, "kagent/sre-agent", gw.asked[0].AgentRef)

	// An unbound thread still reports the default agent's model.
	require.Contains(t, a.usageReport(t.Context(), "U1", "T2", "C1"), "Model — model-of-kagent/default-agent")
}

// A BYO agent exposes no model; the line is omitted rather than rendered empty.
func TestUsageReport_OmitsModelLineWhenUnavailable(t *testing.T) {
	a := newUsageAdapter(&usageGateway{ok: true})
	a.Models = &fakeModelSource{}
	require.NotContains(t, a.usageReport(t.Context(), "U1", "T1", "C1"), "Model")

	noSource := newUsageAdapter(&usageGateway{ok: true})
	require.NotContains(t, noSource.usageReport(t.Context(), "U1", "T1", "C1"), "Model")
}

// An idle thread's agent session title is swept on insert once past
// threadStateTTL, so a long-lived pod does not accumulate one entry per thread
// forever. synctest fakes time.Now inside the bubble.
func TestThreadState_EvictedAfterTTL(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &Adapter{Logger: slog.New(slog.DiscardHandler)}
		a.storeAgentSessionTitle("D-old", "T-old", "old")

		time.Sleep(threadStateTTL + time.Minute)

		// Inserts sweep the expired entries.
		a.storeAgentSessionTitle("D-new", "T-new", "new")

		a.agentSessionTitleMu.Lock()
		require.NotContains(t, a.agentSessionTitles, slackThreadKey("D-old", "T-old"))
		require.Contains(t, a.agentSessionTitles, slackThreadKey("D-new", "T-new"))
		a.agentSessionTitleMu.Unlock()
	})
}
