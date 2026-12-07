package slack

import (
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	pkga2a "github.com/giantswarm/klaus-gateway/pkg/a2a"
)

// The notice names the lifetime an operator configured, never a shorter one:
// spellDuration counts the largest unit the duration is a whole multiple of,
// so 36 hours is not "1 day" and 90 minutes is not "1 hour".
func TestSpellDuration(t *testing.T) {
	for _, tc := range []struct {
		d    time.Duration
		want string
	}{
		{90 * 24 * time.Hour, "90 days"},
		{24 * time.Hour, "1 day"},
		{48 * time.Hour, "2 days"},
		{36 * time.Hour, "36 hours"},
		{12 * time.Hour, "12 hours"},
		{time.Hour, "1 hour"},
		{90 * time.Minute, "90 minutes"},
		{30 * time.Minute, "30 minutes"},
		{time.Minute, "1 minute"},
		{45 * time.Second, "45 seconds"},
		{time.Second, "1 second"},
		{1500 * time.Millisecond, "1.5s"},
	} {
		require.Equal(t, tc.want, spellDuration(tc.d), "%s", tc.d)
	}
}

func TestCountOf(t *testing.T) {
	require.Equal(t, "1 day", countOf(1, "day"))
	require.Equal(t, "2 days", countOf(2, "day"))
	require.Equal(t, "1 hour", countOf(1, "hour"))
	require.Equal(t, "36 hours", countOf(36, "hour"))
	require.Equal(t, "1 minute", countOf(1, "minute"))
	require.Equal(t, "90 minutes", countOf(90, "minute"))
	require.Equal(t, "1 second", countOf(1, "second"))
	require.Equal(t, "45 seconds", countOf(45, "second"))
	require.Equal(t, "0 days", countOf(0, "day"))
}

// The notice names the configured lifetime and the two ways to start again:
// the app's slash command and the shortcut on a message of the thread.
func TestThreadClosedNotice(t *testing.T) {
	require.Equal(t,
		"This conversation ended after 90 days without messages. Start a new one with `/swarmgeist`, or with *Ask an agent here* on a message in this thread.",
		threadClosedNotice(90*24*time.Hour, "/swarmgeist"))
	require.Contains(t, threadClosedNotice(36*time.Hour, "/agent"), "after 36 hours without messages")
	require.Contains(t, threadClosedNotice(36*time.Hour, "/agent"), "`/agent`")
}

// A terminal note is mrkdwn: Slack's error text in it is escaped.
func TestRenderFailedNote_EscapesTheReason(t *testing.T) {
	require.Equal(t, "The agent finished, but Slack refused the rest of the reply: a &lt;b&gt; &amp; c.",
		renderFailedNote(errors.New("a <b> & c")))
}

// A credentials refusal is a platform problem a retry does not fix, so its
// note says that instead of the model note's "try again in a minute".
func TestFailureNote_ModelCredentials(t *testing.T) {
	require.Equal(t, modelAuthFailedNote,
		failureNote(errors.New(`llm error response (code STREAM_ERROR): "401 Unauthorized {\"type\":\"authentication_error\"}"`)))
	require.Equal(t, modelFailedNote,
		failureNote(errors.New(`anthropic API error: 529 {"type":"overloaded_error"}`)))
}

// A Session start refused with a reason (an organization that is not there,
// not enabled or not ready, an Agent that cannot run, an organization the
// gateway could not look up) shows that reason, escaped, instead of the
// generic failed note.
func TestFailureNote_StartRefusedInTheToolsWords(t *testing.T) {
	require.Equal(t, "The conversation did not start: organization acme not found; list_organizations lists yours. Nothing was sent to the agent.",
		failureNote(fmt.Errorf("channels: start: %w", &pkga2a.AgentNotFoundError{Ref: "agents-acme/billing", Reason: "organization acme not found; list_organizations lists yours"})))
	require.Equal(t, "The conversation did not start: organization acme is not ready yet: try &lt;again&gt; shortly. Nothing was sent to the agent.",
		failureNote(&pkga2a.AgentUnavailableError{Ref: "agents-acme/billing", Reason: "organization acme is not ready yet:\n try <again> shortly."}))
	require.Equal(t, "The conversation did not start: the organization of the agent's namespace agents-acme could not be looked up at agent-manager. Nothing was sent to the agent.",
		failureNote(fmt.Errorf("channels: start: %w", &pkga2a.OrganizationLookupError{Ref: "agents-acme/billing",
			Reason: "the organization of the agent's namespace agents-acme could not be looked up at agent-manager", Cause: errors.New("dial tcp: connect: connection refused")})),
		"the lookup's own sentence, not the note of its cause's class")
}

// A Session start agent-manager refused for a cause of its own shows that
// cause, escaped, and says that sending the message again does not help. The
// request id of a deleted Session, still refused after the start went again,
// is not shown in agent-manager's words about request ids: the note says that
// sending the message again starts a new session. Both are failures, logged
// as errors.
func TestFailureNote_SessionStartRefusedAndSessionDeleted(t *testing.T) {
	refused := &pkga2a.StartRefusedError{
		Reason: "binding session s-1's sandbox to you in muster failed, so the session was not started:\n muster did not accept the caller's <token>.",
		Err:    fmt.Errorf("%w: agent-manager: binding session s-1's sandbox …", pkga2a.ErrNoIdentity),
	}
	require.Equal(t, "The agent platform refused to start the conversation: binding session s-1's sandbox to you in muster failed, so the session was not started: "+
		"muster did not accept the caller's &lt;token&gt;. Nothing was sent to the agent, and sending the message again does not help until this is fixed.",
		failureNote(fmt.Errorf("slack: send completion: %w", refused)))
	require.Equal(t, slog.LevelError, failureLogLevel(refused))

	deleted := fmt.Errorf("%w: %w", pkga2a.ErrRequestOfDeletedSession, &pkga2a.AgentUnavailableError{Ref: "sre-agent",
		Reason: `requestId "abc" belongs to a session that no longer exists: start again with a new requestId (or none)`})
	require.Equal(t, "This thread's earlier session with the agent was deleted, so the conversation did not start again. Nothing was sent to the agent. "+
		"Send your message again to start a new session.", failureNote(fmt.Errorf("slack: send completion: %w", deleted)))
	require.Equal(t, slog.LevelError, failureLogLevel(deleted))
}

// A refused start is the person's state and is logged at Info; a lookup
// agent-manager did not answer is the platform's failure.
func TestFailureLogLevel_StartRefusal(t *testing.T) {
	require.Equal(t, slog.LevelInfo, failureLogLevel(&pkga2a.AgentUnavailableError{Ref: "billing", Reason: "not ready"}))
	require.Equal(t, slog.LevelInfo, failureLogLevel(fmt.Errorf("start: %w", &pkga2a.AgentNotFoundError{Ref: "billing", Reason: "not found"})))
	require.Equal(t, slog.LevelInfo, failureLogLevel(&pkga2a.OrganizationLookupError{Ref: "agents-acme/billing", Reason: "not one of yours"}))
	require.Equal(t, slog.LevelError, failureLogLevel(&pkga2a.OrganizationLookupError{Ref: "agents-acme/billing", Reason: "could not be looked up", Cause: errors.New("connection refused")}))
	require.Equal(t, slog.LevelError, failureLogLevel(errors.New("rpc error: code = Unavailable")))
}

// An agent the sender may not use is refused by name and tenant, wrapped or
// not, and is logged as the person's state rather than a platform error.
func TestFailureNote_AgentNotPermitted(t *testing.T) {
	acme := &pkga2a.AgentNotPermittedError{Ref: "org-acme/billing", Name: "billing", DisplayName: "Billing <ops>", Tenant: "organization acme"}
	require.Equal(t, "You cannot use *Billing &lt;ops&gt;* (organization acme): it is not one of the agents you have access to. Nothing was sent to it. Ask an admin of the organization acme for access, or mention the bot with `agents` to list the agents you can use.",
		failureNote(fmt.Errorf("slack: send completion: %w", acme)))
	require.Equal(t, "You cannot use *sre-agent* (platform): it is not one of the agents you have access to. Nothing was sent to it. Ask an admin of the platform for access, or mention the bot with `agents` to list the agents you can use.",
		failureNote(&pkga2a.AgentNotPermittedError{Ref: "sre-agent", Name: "sre-agent", Tenant: pkga2a.PlatformTenant}),
		"no display name seen: the technical name")
	require.Equal(t, "You cannot use *Cluster Manager* (bumblebee): it is not one of the agents you have access to. Nothing was sent to it. Ask an admin of the organization bumblebee for access, or mention the bot with `agents` to list the agents you can use.",
		failureNote(&pkga2a.AgentNotPermittedError{Ref: "agents-bumblebee-x7k2p/cluster-manager", Name: "cluster-manager", DisplayName: "Cluster Manager", Tenant: "bumblebee", Admin: "the organization bumblebee"}),
		"an Agent Platform organization's agent: its name in brackets, its admin named as an organization's")
	require.Equal(t, slog.LevelInfo, failureLogLevel(acme))
}

// A turn that failed after its reply started says it is over and names what
// broke by its class only, never by the error's text.
func TestInterruptedFailureNote(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{errors.New("stream terminated by RST_STREAM with error code: INTERNAL_ERROR"), "a platform error"},
		{errors.New(`anthropic API error: 529 {"type":"overloaded_error"}`), "a model error"},
		{errors.New(`llm error response (code STREAM_ERROR): "401 Unauthorized {\"type\":\"authentication_error\"}"`), "a model error"},
		{errors.New("failed to list MCP tools: connection reset by peer"), "a tool connection error"},
		{errors.New("403 authorization failed"), "a policy refusal"},
		{errors.New("credential provider muster.giantswarm.io denied: the person holds no grant for the provider"), "an unconnected ChatGPT subscription"},
		{errors.New("boom"), "an error"},
	} {
		note := interruptedFailureNote(tc.err)
		require.Contains(t, note, "The turn ended with "+tc.want+" before the agent finished", "%v", tc.err)
		require.Contains(t, note, "Dev Portal")
		require.NotContains(t, note, tc.err.Error(), "the error's text stays out of the thread")
	}
}
