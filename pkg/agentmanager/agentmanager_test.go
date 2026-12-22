package agentmanager_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	pkga2a "github.com/giantswarm/klaus-gateway/pkg/a2a"
	"github.com/giantswarm/klaus-gateway/pkg/agentmanager"
	"github.com/giantswarm/klaus-gateway/pkg/muster"
	"github.com/giantswarm/klaus-gateway/pkg/muster/mustertest"
	"github.com/giantswarm/klaus-gateway/pkg/workspaces"
)

const (
	prefix    = "x_agent-manager_"
	tool      = prefix + "start_session"
	bearer    = "id-token-alice"
	sessionID = "0192f1c2-7d1e-7a3b-9c4d-000000000001"
)

// options name kagent the installation's platform namespace, as the gateway
// does with its own, and the gateway's directory of organization namespaces.
var options = agentmanager.Options{PlatformNamespaces: []string{"kagent"}, Directory: directory{}}

// directory is the gateway's directory of organization namespaces: acme's
// own namespace agents-acme, and beta's public namespace public-agents-beta.
type directory struct{}

func (directory) Organization(namespace string) (string, string, bool) {
	switch namespace {
	case "agents-acme":
		return "acme", "", true
	case "public-agents-beta":
		return "beta", "", true
	}
	return "", "", false
}

func (directory) Public(namespace string) bool { return namespace == "public-agents-beta" }

func starterAnswering(t *testing.T, answer mustertest.Answer) (*agentmanager.Starter, *mustertest.Server) {
	t.Helper()
	return starterWith(t, map[string]func(map[string]any) mustertest.Answer{
		tool: func(map[string]any) mustertest.Answer { return answer },
	})
}

func starterWith(t *testing.T, tools map[string]func(map[string]any) mustertest.Answer) (*agentmanager.Starter, *mustertest.Server) {
	t.Helper()
	srv := mustertest.New(tools)
	t.Cleanup(srv.Close)
	return agentmanager.New(muster.NewClient(srv.URL), prefix, options), srv
}

// start starts a Session of the Agent namespace/name as the gateway does, as
// bearer with request id req-1: its target, then the start by that target.
func start(starter *agentmanager.Starter, namespace, name, sessionName string, grant workspaces.Grant) (pkga2a.Session, error) {
	ctx := context.Background()
	target, err := starter.Target(ctx, bearer, namespace, name)
	if err != nil {
		return pkga2a.Session{}, err
	}
	return starter.StartSession(ctx, bearer, target, "req-1", sessionName, grant)
}

// An organization's Agent starts by the organization's name, which the
// person's list_organizations gives for the Agent's namespace, even though the
// directory knows the namespace too; an Agent of an organization's public
// namespace starts by the organization the directory names and public, and
// asks for none, so a person of none of its organizations starts it; an Agent
// of the installation's platform namespace starts by namespace and asks for
// none.
func TestStartSession_NamesAnOrganizationsAgentByTheOrganization(t *testing.T) {
	for name, tc := range map[string]struct {
		namespace string
		want      map[string]any
		calls     int
	}{
		"an organization's agent": {
			namespace: "agents-acme",
			want:      map[string]any{"organization": "acme", "name": "billing", "requestId": "req-1", "noWorkspace": true},
			calls:     2,
		},
		"another organization's public agent": {
			namespace: "public-agents-beta",
			want:      map[string]any{"organization": "beta", "public": true, "name": "billing", "requestId": "req-1", "noWorkspace": true},
			calls:     1,
		},
		"the installation's platform namespace": {
			namespace: "kagent",
			want:      map[string]any{"namespace": "kagent", "name": "billing", "requestId": "req-1", "noWorkspace": true},
			calls:     1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			starter, srv := starterWith(t, map[string]func(map[string]any) mustertest.Answer{
				tool: startedAsAgentManagerAnswers,
				prefix + "list_organizations": func(map[string]any) mustertest.Answer {
					return mustertest.Answer{Text: `{"organizations":[` +
						`{"name":"payments","namespace":"agents-payments","permissions":{"manage":false,"member":true}},` +
						`{"name":"acme","namespace":"agents-acme","permissions":{"manage":true,"member":true}},` +
						`{"name":"platform","namespace":"kagent"}]}`}
				},
			})

			_, err := start(starter, tc.namespace, "billing", "", workspaces.Grant{})
			require.NoError(t, err)
			calls := srv.Calls()
			require.Len(t, calls, tc.calls)
			last := calls[len(calls)-1]
			require.Equal(t, tool, last.Tool)
			require.Equal(t, tc.want, last.Args)
			for _, call := range calls {
				require.Equal(t, "Bearer "+bearer, call.Bearer, "every call is the person's")
			}
		})
	}
}

// An Agent outside the platform namespace whose organization the lookup does
// not name is never started, by namespace or otherwise: the start fails with
// a sentence for the person, after the lookup alone.
func TestStartSession_RefusesAnAgentWhoseOrganizationIsNotNamed(t *testing.T) {
	const (
		noneOfYours = "the agent's namespace agents-acme is in none of your organizations"
		notLooked   = "the organization of the agent's namespace agents-acme could not be looked up at agent-manager"
	)
	for name, tc := range map[string]struct {
		organizations *mustertest.Answer
		reason        string
	}{
		"a namespace of none of the person's organizations": {
			organizations: &mustertest.Answer{Text: `{"organizations":[{"name":"payments","namespace":"agents-payments"}]}`},
			reason:        noneOfYours,
		},
		"a person of no organization": {
			organizations: &mustertest.Answer{Text: `{"organizations":[],"none":"you manage and belong to no organization"}`},
			reason:        noneOfYours,
		},
		"an agent-manager without organizations": {
			organizations: &mustertest.Answer{IsError: true, Text: "unsupported: organization management is not configured"},
			reason:        notLooked,
		},
		"list_organizations not behind muster": {
			reason: notLooked,
		},
		"an answer that is no listing": {
			organizations: &mustertest.Answer{Text: "acme"},
			reason:        notLooked,
		},
	} {
		t.Run(name, func(t *testing.T) {
			tools := map[string]func(map[string]any) mustertest.Answer{tool: startedAsAgentManagerAnswers}
			if tc.organizations != nil {
				tools[prefix+"list_organizations"] = func(map[string]any) mustertest.Answer { return *tc.organizations }
			}
			starter, srv := starterWith(t, tools)

			_, err := start(starter, "agents-acme", "billing", "", workspaces.Grant{})
			var lookup *pkga2a.OrganizationLookupError
			require.ErrorAs(t, err, &lookup)
			require.Equal(t, tc.reason, lookup.Reason)
			require.Len(t, srv.Calls(), 1, "nothing is started after the lookup")
		})
	}

	// muster's call itself failing is a lookup that did not answer too.
	tools := &unreachableMuster{}
	_, err := start(agentmanager.New(tools, prefix, options), "agents-acme", "billing", "", workspaces.Grant{})
	var lookup *pkga2a.OrganizationLookupError
	require.ErrorAs(t, err, &lookup)
	require.Equal(t, notLooked, lookup.Reason)
	require.Equal(t, []string{prefix + "list_organizations"}, tools.called)
}

// unreachableMuster is a muster whose every call fails before it reaches a
// tool.
type unreachableMuster struct{ called []string }

func (m *unreachableMuster) CallTool(_ context.Context, _, tool string, _ map[string]any) (muster.Result, error) {
	m.called = append(m.called, tool)
	return muster.Result{}, errors.New("dial tcp 10.0.0.1:8090: connect: connection refused")
}

// startedAsAgentManagerAnswers is start_session's answer: a ready Session,
// naming the organization it was started in when it was started by one, and
// public when in the organization's public namespace.
func startedAsAgentManagerAnswers(args map[string]any) mustertest.Answer {
	answer := map[string]any{"session": map[string]any{"id": sessionID, "state": "RUNTIME_STATE_READY"}}
	if org, ok := args["organization"]; ok {
		answer["organization"] = org
	}
	if public, ok := args["public"]; ok {
		answer["public"] = public
	}
	text, _ := json.Marshal(answer)
	return mustertest.Answer{Text: string(text)}
}

// An agent-manager older than v4.2.0-rc.2 does not take public: it drops the
// argument and starts the Agent of that name in the organization's own
// namespace, answering without public, or, checking its arguments, refuses
// it. Either way the person is told which release a public agent needs, and
// no Session is handed on for the turn. Only the dropped argument started a
// Session under the request id, which spends it.
func TestStartSession_APublicAgentNeedsAnAgentManagerThatTakesPublic(t *testing.T) {
	const reason = "starting a public agent needs agent-manager v4.2.0-rc.2 or later, and this installation runs an older one"
	for name, tc := range map[string]struct {
		answer mustertest.Answer
		spent  bool
	}{
		"the argument dropped": {
			answer: mustertest.Answer{Text: `{"organization":"beta","session":{"id":"` + sessionID + `","state":"RUNTIME_STATE_READY"}}`},
			spent:  true,
		},
		"the argument refused": {
			answer: mustertest.Answer{IsError: true, Text: "invalid_request: start_session does not take public: argument names are exact and case-sensitive (describe the tool for its arguments)"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			starter, srv := starterAnswering(t, tc.answer)
			_, err := start(starter, "public-agents-beta", "billing", "a name", workspaces.Grant{})
			var unavailable *pkga2a.AgentUnavailableError
			require.ErrorAs(t, err, &unavailable)
			require.Equal(t, reason, unavailable.Reason)
			require.NotErrorIs(t, err, pkga2a.ErrInvalidSessionName, "not a refused name: going again unnamed would not help")
			require.Equal(t, tc.spent, errors.Is(err, pkga2a.ErrRequestSpent), "the request id is spent only when a Session was started under it")
			require.Len(t, srv.Calls(), 1)
		})
	}

	// v4.2.0-rc.2's own refusal of a public Agent names its namespace,
	// public-agents-beta: it is the controller's reason, not an older
	// agent-manager, and keeps the start's unnamed retry.
	starter, _ := starterAnswering(t, mustertest.Answer{IsError: true, Text: "invalid_request: kagent: a session of agent public-agents-beta/billing: tool image egress destinations conflict with the Agent's"})
	_, err := start(starter, "public-agents-beta", "billing", "a name", workspaces.Grant{})
	require.ErrorIs(t, err, pkga2a.ErrInvalidSessionName)
	require.NotErrorIs(t, err, pkga2a.ErrAgentUnavailable)
}

// A start by organization that an agent-manager without organization
// answered (another replica mid-rollout: it drops the argument and starts the
// Agent of that name in its default namespace) is no Session of the
// organization's Agent, and spends the request id it was started under.
func TestStartSession_RefusesASessionOutsideTheOrganization(t *testing.T) {
	starter, _ := starterWith(t, map[string]func(map[string]any) mustertest.Answer{
		prefix + "list_organizations": func(map[string]any) mustertest.Answer {
			return mustertest.Answer{Text: `{"organizations":[{"name":"acme","namespace":"agents-acme"}]}`}
		},
		tool: func(map[string]any) mustertest.Answer {
			return mustertest.Answer{Text: `{"session":{"id":"` + sessionID + `","state":"RUNTIME_STATE_READY","agent":{"namespace":"kagent","name":"billing"}}}`}
		},
	})
	_, err := start(starter, "agents-acme", "billing", "", workspaces.Grant{})
	require.ErrorContains(t, err, "not in organization acme")
	require.ErrorIs(t, err, pkga2a.ErrRequestSpent)
}

// An organization agent-manager cannot start a Session in is refused in
// agent-manager's own words, which the channel shows the person.
func TestStartSession_CarriesTheOrganizationsRefusal(t *testing.T) {
	const listed = `{"organizations":[{"name":"acme","namespace":"agents-acme"}]}`
	for name, tc := range map[string]struct {
		answer string
		is     error
		reason string
	}{
		"not found": {
			answer: "not_found: organization acme not found; list_organizations lists yours",
			is:     pkga2a.ErrAgentUnknown,
			reason: "organization acme not found; list_organizations lists yours",
		},
		"not enabled": {
			answer: "conflict: the Agent Platform is not enabled for organization acme (its Organization's spec.agentPlatform.enabled is not true); nothing was written",
			is:     pkga2a.ErrAgentUnavailable,
			reason: "the Agent Platform is not enabled for organization acme (its Organization's spec.agentPlatform.enabled is not true); nothing was written",
		},
		"not ready": {
			answer: "conflict: organization acme is not ready yet: agent-platform-operator has not reported its namespace (status.agentPlatform.namespace); nothing was written, try again shortly",
			is:     pkga2a.ErrAgentUnavailable,
			reason: "organization acme is not ready yet: agent-platform-operator has not reported its namespace (status.agentPlatform.namespace); nothing was written, try again shortly",
		},
	} {
		t.Run(name, func(t *testing.T) {
			starter, _ := starterWith(t, map[string]func(map[string]any) mustertest.Answer{
				prefix + "list_organizations": func(map[string]any) mustertest.Answer { return mustertest.Answer{Text: listed} },
				tool:                          func(map[string]any) mustertest.Answer { return mustertest.Answer{IsError: true, Text: tc.answer} },
			})
			_, err := start(starter, "agents-acme", "billing", "", workspaces.Grant{})
			require.ErrorIs(t, err, tc.is)
			var unavailable *pkga2a.AgentUnavailableError
			var notFound *pkga2a.AgentNotFoundError
			switch {
			case errors.As(err, &unavailable):
				require.Equal(t, tc.reason, unavailable.Reason)
			case errors.As(err, &notFound):
				require.Equal(t, tc.reason, notFound.Reason)
			default:
				t.Fatalf("%v carries no reason", err)
			}
		})
	}
}

// The answer is agent-manager's SessionStart as start_session encodes it
// without a message: the session as proto3 JSON, no turn.
func TestStartSession_CallsStartSessionAsThePerson(t *testing.T) {
	starter, srv := starterAnswering(t, mustertest.Answer{
		Text: `{"session":{"id":"` + sessionID + `","contextId":"` + sessionID + `","state":"RUNTIME_STATE_READY","agent":{"namespace":"kagent","name":"sre-agent"}}}`,
	})

	session, err := start(starter, "kagent", "sre-agent", "restart kong", workspaces.Grant{})
	require.NoError(t, err)
	require.Equal(t, pkga2a.Session{ID: sessionID, State: "RUNTIME_STATE_READY"}, session)
	require.True(t, session.Ready())

	calls := srv.Calls()
	require.Len(t, calls, 1)
	require.Equal(t, tool, calls[0].Tool)
	require.Equal(t, "Bearer "+bearer, calls[0].Bearer)
	require.Equal(t, map[string]any{"namespace": "kagent", "name": "sre-agent", "requestId": "req-1", "sessionName": "restart kong", "noWorkspace": true}, calls[0].Args,
		"a start without a grant says so: agent-manager would otherwise start it in the agent's default workspace")
}

// A Session started in a workspace carries the grant authorize_workspace
// answered as workspaceGrant, and nothing else changes.
func TestStartSession_PassesTheWorkspaceGrant(t *testing.T) {
	starter, srv := starterAnswering(t, mustertest.Answer{
		Text: `{"session":{"id":"` + sessionID + `","contextId":"` + sessionID + `","state":"RUNTIME_STATE_READY"}}`,
	})
	wm := mustertest.New(map[string]func(map[string]any) mustertest.Answer{
		"x_workspace-manager_authorize_workspace": func(map[string]any) mustertest.Answer {
			return mustertest.Answer{Structured: map[string]any{"workspace": "platform", "outcome": "granted", "grant": "signed-grant", "expiresAt": "2026-10-13T12:00:00Z"}}
		},
	})
	t.Cleanup(wm.Close)
	auth, err := workspaces.New(muster.NewClient(wm.URL), "x_workspace-manager_").Authorize(context.Background(), bearer, "platform")
	require.NoError(t, err)

	_, err = start(starter, "kagent", "sre-agent", "", auth.Grant)
	require.NoError(t, err)
	calls := srv.Calls()
	require.Len(t, calls, 1)
	require.Equal(t, map[string]any{"namespace": "kagent", "name": "sre-agent", "requestId": "req-1", "workspaceGrant": "signed-grant"}, calls[0].Args)
}

func TestStartSession_CarriesAFailedSessionsReason(t *testing.T) {
	starter, _ := starterAnswering(t, mustertest.Answer{
		Text: `{"session":{"id":"` + sessionID + `","state":"RUNTIME_STATE_FAILED","failure":{"reason":"ImagePullBackOff"}}}`,
	})

	session, err := start(starter, "kagent", "sre-agent", "", workspaces.Grant{})
	require.NoError(t, err)
	require.Equal(t, "ImagePullBackOff", session.Failure)
}

func TestStartSession_MapsRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		answer mustertest.Answer
		is     error
	}{
		"agent not runnable": {
			answer: mustertest.Answer{IsError: true, Text: "conflict: conflict: kagent: a session of agent kagent/sre-agent: Agent has no ready revision"},
			is:     pkga2a.ErrAgentUnavailable,
		},
		"caller unknown to the controller": {
			answer: mustertest.Answer{IsError: true, Text: "unauthenticated: unauthenticated: kagent: a session of agent kagent/sre-agent: invalid credentials"},
			is:     pkga2a.ErrNoIdentity,
		},
		"no such agent": {
			answer: mustertest.Answer{IsError: true, Text: "not_found: not found: kagent: a session of agent kagent/gone: agent not found"},
			is:     pkga2a.ErrAgentUnknown,
		},
		"agent not the caller's": {
			answer: mustertest.Answer{IsError: true, Text: "forbidden: forbidden: kagent: a session of agent org-acme/billing: not authorized"},
			is:     pkga2a.ErrAgentNotPermitted,
		},
		"name refused": {
			answer: mustertest.Answer{IsError: true, Text: "invalid_request: invalid request: sessionName is longer than 200 characters"},
			is:     pkga2a.ErrInvalidSessionName,
		},
		"request id of a deleted Session": {
			answer: mustertest.Answer{IsError: true, Text: `conflict: requestId "req-1" belongs to a session that no longer exists: the start that used it was refused and its session deleted again, ` +
				"or the session was deleted since; a start with that requestId cannot create another, so start again with a new requestId (or none)"},
			is: pkga2a.ErrRequestOfDeletedSession,
		},
		"request id of a deleted Session, through an agent-manager older than 4.1.0": {
			answer: mustertest.Answer{IsError: true, Text: "conflict: conflict: kagent: a session of agent kagent/sre-agent: request_id belongs to a deleted Session"},
			is:     pkga2a.ErrRequestOfDeletedSession,
		},
	} {
		t.Run(name, func(t *testing.T) {
			starter, _ := starterAnswering(t, tc.answer)
			_, err := start(starter, "kagent", "sre-agent", "", workspaces.Grant{})
			require.ErrorIs(t, err, tc.is)
		})
	}

	starter, _ := starterAnswering(t, mustertest.Answer{IsError: true, Text: "conflict: conflict: kagent: a session of agent kagent/sre-agent: Agent has no ready revision"})
	_, err := start(starter, "kagent", "sre-agent", "", workspaces.Grant{})
	var unavailable *pkga2a.AgentUnavailableError
	require.ErrorAs(t, err, &unavailable)
	require.Equal(t, "Agent has no ready revision", unavailable.Reason, "the controller's own sentence, for the agent-not-runnable notice")
	require.NotErrorIs(t, err, pkga2a.ErrRequestSpent, "an Agent that cannot run spends no request id")

	starter, _ = starterAnswering(t, mustertest.Answer{IsError: true, Text: "conflict: conflict: kagent: a session of agent kagent/sre-agent: request_id belongs to a deleted Session"})
	_, err = start(starter, "kagent", "sre-agent", "", workspaces.Grant{})
	require.ErrorAs(t, err, &unavailable)
	require.Equal(t, "request_id belongs to a deleted Session", unavailable.Reason, "the refusal of a deleted Session's request id keeps its text")
}

// A start agent-manager refuses for a cause no other error names carries its
// sentence as the reason, which the thread shows the person: a caller it
// cannot act as (muster refused the bind of the Session's sandbox), a start it
// cannot make, an invalid start. A backend it could not reach is a failure,
// and so is a text that is not agent-manager's "<code>: <reason>" (muster's
// own answer in the tool's envelope, which a resend may get past); a refusal
// another error names (an Agent that cannot run) carries no such reason.
func TestStartSession_ARefusalForACauseOfAgentManagersCarriesIt(t *testing.T) {
	for name, tc := range map[string]struct {
		answer string
		reason string
	}{
		"bind refused": {
			answer: "unauthenticated: binding session s-1's sandbox to you in muster failed, so the session was not started: muster did not accept the caller's token (401 Unauthorized): invalid_token",
			reason: "binding session s-1's sandbox to you in muster failed, so the session was not started: muster did not accept the caller's token (401 Unauthorized): invalid_token",
		},
		"caller's token refused": {
			answer: "invalid_token: the Kubernetes API refused your token",
			reason: "the Kubernetes API refused your token",
		},
		"no toolchains": {
			answer: "unsupported: the kagent controller created the session without its toolchains: it mounts no session tool images, so the session was deleted again",
			reason: "the kagent controller created the session without its toolchains: it mounts no session tool images, so the session was deleted again",
		},
		"invalid start": {
			answer: "invalid_request: workspaceGrant and noWorkspace exclude each other",
			reason: "workspaceGrant and noWorkspace exclude each other",
		},
		"backend unreachable": {
			answer: "backend_error: binding session s-1's sandbox to you in muster failed, so the session was not started: dial tcp 10.0.0.5:8090: connect: connection refused",
		},
		"muster's retry of a fresh token": {
			// muster's refusedFreshForward (internal/aggregator/fresh_token_forward.go).
			answer: "Server 'agent-manager' refused a token issued moments ago: it may not know the identity provider's new signing key yet. The session stays connected; retry the call in a minute.",
		},
		"muster without a session": {
			// muster's errMissingSession (internal/aggregator/connection_helper.go).
			answer: "Error: authentication context missing — no active session",
		},
		"agent not runnable": {
			answer: "conflict: kagent: a session of agent kagent/sre-agent: Agent has no ready revision",
		},
	} {
		t.Run(name, func(t *testing.T) {
			starter, _ := starterAnswering(t, mustertest.Answer{IsError: true, Text: tc.answer})
			_, err := start(starter, "kagent", "sre-agent", "", workspaces.Grant{})
			require.Error(t, err)
			var refused *pkga2a.StartRefusedError
			if tc.reason == "" {
				require.False(t, errors.As(err, &refused), "%v carries a cause of agent-manager's", err)
				return
			}
			require.ErrorAs(t, err, &refused)
			require.Equal(t, tc.reason, refused.Reason)
		})
	}
}

// muster refusing the person's token is the same as no identity: the
// channel's sign-in prompt.
func TestStartSession_MusterRefusingTheTokenIsNoIdentity(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "invalid token", http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)

	_, err := start(agentmanager.New(muster.NewClient(srv.URL), prefix, options), "kagent", "sre-agent", "", workspaces.Grant{})
	require.ErrorIs(t, err, pkga2a.ErrNoIdentity)
}

// muster answers a call it cannot run as the caller's token (it lacks an
// audience muster needs, or the Kubernetes API rejects it) with its re-login
// error instead of dispatching the tool: a refused token, with muster's reason.
func TestStartSession_MusterAuthenticationRefusalIsTokenRefused(t *testing.T) {
	const reason = "The forwarded token cannot authenticate at the Kubernetes API."
	structured := map[string]any{"status": "unauthenticated"}
	starter, _ := starterAnswering(t, mustertest.Answer{Undispatched: true, IsError: true, Text: reason, Structured: structured})
	_, err := start(starter, "kagent", "sre-agent", "", workspaces.Grant{})
	var refused *pkga2a.TokenRefusedError
	require.ErrorAs(t, err, &refused)
	require.Equal(t, reason, refused.Reason)
	require.ErrorIs(t, err, pkga2a.ErrNoIdentity)

	starter, srv := starterWith(t, map[string]func(map[string]any) mustertest.Answer{
		prefix + "list_organizations": func(map[string]any) mustertest.Answer {
			return mustertest.Answer{Undispatched: true, IsError: true, Text: reason, Structured: structured}
		},
		tool: func(map[string]any) mustertest.Answer {
			return mustertest.Answer{Text: `{"session":{"id":"` + sessionID + `"}}`}
		},
	})
	_, err = start(starter, "agents-acme", "billing", "", workspaces.Grant{})
	require.ErrorAs(t, err, &refused)
	require.Len(t, srv.Calls(), 1)
}

func TestStartSession_OnlyMusterAuthenticationErrorsAreTokenRefusals(t *testing.T) {
	const reason = "A re-login is required"
	for name, answer := range map[string]mustertest.Answer{
		"text alone":         {Undispatched: true, IsError: true, Text: reason},
		"backend status":     {IsError: true, Text: reason, Structured: map[string]any{"status": "unauthenticated"}},
		"non-error status":   {Undispatched: true, Text: reason, Structured: map[string]any{"status": "unauthenticated"}},
		"other status":       {Undispatched: true, IsError: true, Text: reason, Structured: map[string]any{"status": "auth_required"}},
		"non-object content": {Undispatched: true, IsError: true, Text: reason, Structured: "unauthenticated"},
		"non-string status":  {Undispatched: true, IsError: true, Text: reason, Structured: map[string]any{"status": 401}},
	} {
		t.Run(name, func(t *testing.T) {
			starter, _ := starterAnswering(t, answer)
			_, err := start(starter, "kagent", "sre-agent", "", workspaces.Grant{})
			require.Error(t, err)
			var refused *pkga2a.TokenRefusedError
			require.False(t, errors.As(err, &refused))
			require.NotErrorIs(t, err, pkga2a.ErrNoIdentity)
		})
	}
}

// The sign-in muster asks for (the person is signed in but has not connected
// a server the start goes through) is a URL elicitation: the channel's
// Connect prompt, not the sign-in prompt.
func TestStartSession_MusterSignInIsConnectRequired(t *testing.T) {
	const link = "https://muster.example/oauth/proxy/start?state=abc"
	starter, _ := starterAnswering(t, mustertest.Answer{URLElicitation: &mustertest.URLElicitation{Message: "Sign in to agent-manager to continue.", URL: link}})
	_, err := start(starter, "kagent", "sre-agent", "", workspaces.Grant{})
	var connect *pkga2a.ConnectRequiredError
	require.ErrorAs(t, err, &connect)
	require.Equal(t, link, connect.URLElicitation.URL)
	require.Equal(t, "Sign in to agent-manager to continue.", connect.URLElicitation.Message)
	require.NotErrorIs(t, err, pkga2a.ErrNoIdentity, "a consent the person can give is not a missing identity")

	// The sign-in asked for the lookup of the person's organizations is the
	// same Connect prompt, and nothing is started before it.
	starter, srv := starterWith(t, map[string]func(map[string]any) mustertest.Answer{
		prefix + "list_organizations": func(map[string]any) mustertest.Answer {
			return mustertest.Answer{URLElicitation: &mustertest.URLElicitation{Message: "Sign in to agent-manager to continue.", URL: link}}
		},
		tool: func(map[string]any) mustertest.Answer {
			return mustertest.Answer{Text: `{"session":{"id":"` + sessionID + `"}}`}
		},
	})
	_, err = start(starter, "agents-acme", "billing", "", workspaces.Grant{})
	require.ErrorAs(t, err, &connect)
	require.Equal(t, link, connect.URLElicitation.URL)
	require.Len(t, srv.Calls(), 1)

	// agent-manager's own auth_required, without a link, is a caller the
	// gateway cannot act for: no identity, as before.
	starter, _ = starterAnswering(t, mustertest.Answer{IsError: true, Text: "auth_required: auth required: a commit without the caller's GitHub authorization"})
	_, err = start(starter, "kagent", "sre-agent", "", workspaces.Grant{})
	require.ErrorIs(t, err, pkga2a.ErrNoIdentity)

	// The same refusal of the lookup of the person's organizations (the API
	// server refused the token muster passed on) is no identity too, and
	// nothing is started.
	starter, srv = starterWith(t, map[string]func(map[string]any) mustertest.Answer{
		prefix + "list_organizations": func(map[string]any) mustertest.Answer {
			return mustertest.Answer{IsError: true, Text: "unauthenticated: the API server refused your token (401): sign in again"}
		},
		tool: startedAsAgentManagerAnswers,
	})
	_, err = start(starter, "agents-acme", "billing", "", workspaces.Grant{})
	require.ErrorIs(t, err, pkga2a.ErrNoIdentity)
	require.Len(t, srv.Calls(), 1)

	// A refusal that names a server and carries a link, without muster's
	// sign-in markers, is no challenge: the person gets no Connect prompt.
	starter, _ = starterAnswering(t, mustertest.Answer{IsError: true, Text: "rate limited by server 'agent-manager', see https://docs.example/limits"})
	_, err = start(starter, "kagent", "sre-agent", "", workspaces.Grant{})
	require.Error(t, err)
	require.NotErrorAs(t, err, &connect)
}

func TestStartSession_RefusesWhatIsNoSession(t *testing.T) {
	for name, answer := range map[string]mustertest.Answer{
		"tool not behind muster": {Undispatched: true, IsError: true, Text: "Tool execution failed: tool not found: " + tool},
		"no session id":          {Text: `{"session":{}}`},
		"not json":               {Text: "started"},
		"context id differs":     {Text: `{"session":{"id":"` + sessionID + `","contextId":"another"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			starter, _ := starterAnswering(t, answer)
			_, err := start(starter, "kagent", "sre-agent", "", workspaces.Grant{})
			require.Error(t, err)
			require.NotErrorIs(t, err, pkga2a.ErrAgentUnavailable)
		})
	}
}

// A start muster asks approval for, approved and run by the accepted retry
// after Done, is not asked a second time when the held message is replayed
// (code review M1-KG-N-02): muster used the approval up when the retry ran,
// so the replayed start gets the retry's answer instead of calling muster.
// The fake is muster on protocol 2025-11-25 with the approval bound to the
// person's token (muster #81: person and client), used once.
func TestStartSession_ReplayAfterAnApprovedRetryDoesNotAskAgain(t *testing.T) {
	var mu sync.Mutex
	approved := map[string]bool{}
	var asked []string
	srv := mustertest.New(nil)
	srv.Legacy = true
	t.Cleanup(srv.Close)
	srv.CallTools = map[string]func(mustertest.Call) mustertest.Answer{tool: func(c mustertest.Call) mustertest.Answer {
		mu.Lock()
		defer mu.Unlock()
		if approved[c.Bearer] {
			delete(approved, c.Bearer)
			return mustertest.Answer{Text: `{"session":{"id":"` + sessionID + `","contextId":"` + sessionID + `","state":"RUNTIME_STATE_READY"}}`}
		}
		asked = append(asked, c.Bearer)
		return mustertest.Answer{URLElicitation: &mustertest.URLElicitation{Message: "Confirm Start session in agent-manager.", URL: "https://muster.example/approvals/1"}}
	}}
	client := muster.NewClient(srv.URL)
	starter := agentmanager.New(client, prefix, options)

	_, err := start(starter, "kagent", "sre-agent", "", workspaces.Grant{})
	var challenge *pkga2a.ConnectRequiredError
	require.ErrorAs(t, err, &challenge)

	mu.Lock()
	approved[asked[len(asked)-1]] = true
	mu.Unlock()
	res, err := client.Accept(context.Background(), bearer, challenge.URLElicitation)
	require.NoError(t, err)
	require.True(t, res.Dispatched, "the accepted retry ran the start")

	session, err := start(starter, "kagent", "sre-agent", "", workspaces.Grant{})
	require.NoError(t, err, "the replayed start is not asked again")
	require.Equal(t, sessionID, session.ID)
	require.Len(t, srv.Calls(), 2, "the replay did not call muster")

	_, err = start(starter, "kagent", "sre-agent", "", workspaces.Grant{})
	require.ErrorAs(t, err, &challenge, "the answer is handed over once: a later start asks as muster would")
}
