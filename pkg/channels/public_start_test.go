package channels_test

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	a2apkg "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/stretchr/testify/require"

	pkga2a "github.com/giantswarm/klaus-gateway/pkg/a2a"
	"github.com/giantswarm/klaus-gateway/pkg/agentmanager"
	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/muster"
	"github.com/giantswarm/klaus-gateway/pkg/muster/mustertest"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
	"github.com/giantswarm/klaus-gateway/pkg/workspaces"
)

// managedAgent is the kagent client at the facade's seam with its Session
// starts made through the gateway's agent-manager Starter, as pkga2a.Client
// makes them: the target as the person, then the start by that target. Its
// Session reads and deletes reach the controller behind manager, as
// pkga2a.Client's reach kagent.
type managedAgent struct {
	*fakeAgent
	starter *agentmanager.Starter
	manager *upgradingManager
}

// newManagedAgent is a managedAgent whose starts reach manager's
// start_session through a fake muster. Every turn completes at once.
func newManagedAgent(t *testing.T, manager *upgradingManager) managedAgent {
	srv := mustertest.New(nil)
	srv.CallTools = map[string]func(mustertest.Call) mustertest.Answer{"x_agent-manager_start_session": manager.startSession}
	t.Cleanup(srv.Close)
	return managedAgent{
		fakeAgent: newFakeAgent(a2apkg.NewStatusUpdateEvent(taskInfo, a2apkg.TaskStateCompleted, nil)),
		starter: agentmanager.New(muster.NewClient(srv.URL), "x_agent-manager_",
			agentmanager.Options{PlatformNamespaces: []string{"kagent"}, Directory: acmeDirectory{}}),
		manager: manager,
	}
}

func (a managedAgent) StartSession(ctx context.Context, agentRef, requestID, name string, grant workspaces.Grant) (pkga2a.Session, error) {
	namespace, agent, _ := strings.Cut(agentRef, "/")
	bearer := pkga2a.ForwardedTokenFromContext(ctx)
	target, err := a.starter.Target(ctx, bearer, namespace, agent)
	if err != nil {
		return pkga2a.Session{}, err
	}
	return a.starter.StartSession(ctx, bearer, target, requestID, name, grant)
}

// Stream answers a new task's send into a Session agent-manager's controller
// no longer has as kagent does, with TaskNotFound; any other send plays the
// fake's turn.
func (a managedAgent) Stream(ctx context.Context, sessionID string, msg *a2apkg.Message) iter.Seq2[a2apkg.Event, error] {
	if msg.TaskID == "" && !a.manager.live(sessionID) {
		return func(yield func(a2apkg.Event, error) bool) { yield(nil, a2apkg.ErrTaskNotFound) }
	}
	return a.fakeAgent.Stream(ctx, sessionID, msg)
}

func (a managedAgent) GetSession(_ context.Context, id string) (pkga2a.Session, error) {
	if !a.manager.live(id) {
		return pkga2a.Session{}, fmt.Errorf("%w: %s", pkga2a.ErrSessionNotFound, id)
	}
	return pkga2a.Session{ID: id, State: "RUNTIME_STATE_READY"}, nil
}

func (a managedAgent) DeleteSession(_ context.Context, id string) error {
	a.manager.deleteSession(id)
	return nil
}

// acmeDirectory is the gateway's directory of organization namespaces:
// acme's own namespace agents-acme and its public namespace
// public-agents-acme.
type acmeDirectory struct{}

func (acmeDirectory) Organization(namespace string) (string, string, bool) {
	if namespace == "agents-acme" || namespace == "public-agents-acme" {
		return "acme", "", true
	}
	return "", "", false
}

func (acmeDirectory) Public(namespace string) bool { return namespace == "public-agents-acme" }

// startedSession is a Session agent-manager started: its id and its Agent,
// namespace/name.
type startedSession struct{ id, agent string }

// upgradingManager is agent-manager's start_session in front of a controller
// that keeps a start's request id, per caller, for the Session the start
// created: the same request id gets that Session back for the same Agent and
// is refused for any other, as kagent's create is. A Session deleted on
// request keeps its request id too, and a start under it is refused: nothing
// releases it. Until upgrade it
// is an agent-manager older than v4.2.0-rc.2: it drops public and starts the
// organization's own Agent of that name.
type upgradingManager struct {
	mu       sync.Mutex
	upgraded bool
	// bindRefused is muster refusing the person's token when agent-manager
	// binds a Session's sandbox to them: agent-manager deletes the Session
	// the start created or got back, and refuses the start.
	bindRefused bool
	receipts    map[string]startedSession
	// deleted are the ids of the Sessions deleted on request.
	deleted map[string]bool
	// requests are the request ids of every start, in order.
	requests []string
}

// deleteSession deletes the Session id on request, keeping its receipt.
func (m *upgradingManager) deleteSession(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deleteLocked(id)
}

func (m *upgradingManager) deleteLocked(id string) {
	if m.deleted == nil {
		m.deleted = map[string]bool{}
	}
	m.deleted[id] = true
}

// refuseBinds turns muster's refusal of the bind on or off.
func (m *upgradingManager) refuseBinds(on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.bindRefused = on
}

// live reports whether the controller has the Session id.
func (m *upgradingManager) live(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.deleted[id] {
		return false
	}
	for _, started := range m.receipts {
		if started.id == id {
			return true
		}
	}
	return false
}

func (m *upgradingManager) upgrade() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.upgraded = true
}

func (m *upgradingManager) startRequests() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.requests)
}

// agentOf is the Agent of the Session id.
func (m *upgradingManager) agentOf(id string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, started := range m.receipts {
		if started.id == id {
			return started.agent
		}
	}
	return ""
}

func (m *upgradingManager) startSession(call mustertest.Call) mustertest.Answer {
	m.mu.Lock()
	defer m.mu.Unlock()
	str := func(key string) string { s, _ := call.Args[key].(string); return s }
	requestID, organization := str("requestId"), str("organization")
	public := call.Args["public"] == true && m.upgraded
	m.requests = append(m.requests, requestID)
	namespace := str("namespace")
	switch {
	case public:
		namespace = "public-agents-" + organization
	case organization != "":
		namespace = "agents-" + organization
	}
	agent := namespace + "/" + str("name")
	receipt := call.Bearer + "|" + requestID
	started, ok := m.receipts[receipt]
	switch {
	case ok && m.deleted[started.id]:
		// agent-manager's answer to kagent's FailedPrecondition "request_id
		// belongs to a deleted Session" (internal/agents/sessions.go).
		return mustertest.Answer{IsError: true, Text: fmt.Sprintf("conflict: requestId %q belongs to a session that no longer exists: "+
			"the start that used it was refused and its session deleted again, or the session was deleted since; "+
			"a start with that requestId cannot create another, so start again with a new requestId (or none)", requestID)}
	case ok && started.agent != agent:
		return mustertest.Answer{IsError: true, Text: "conflict: kagent: a session of agent " + agent + ": request_id was already used for a different Session"}
	case !ok:
		started = startedSession{id: fmt.Sprintf("session-%d", len(m.receipts)+1), agent: agent}
		m.receipts[receipt] = started
	}
	if m.bindRefused {
		// agent-manager's abandonSession after bindingError
		// (internal/agents/sessions.go).
		m.deleteLocked(started.id)
		return mustertest.Answer{IsError: true, Text: "unauthenticated: binding session " + started.id + "'s sandbox to you in muster failed, " +
			"so the session was not started: muster did not accept the caller's token (401 Unauthorized): invalid_token"}
	}
	answer := map[string]any{"session": map[string]any{"id": started.id, "state": "RUNTIME_STATE_READY"}}
	if organization != "" {
		answer["organization"] = organization
	}
	if public {
		answer["public"] = true
	}
	text, _ := json.Marshal(answer)
	return mustertest.Answer{Text: string(text)}
}

// An agent-manager older than v4.2.0-rc.2 answers a public agent's start in a
// thread with a Session of the organization's own agent, which the gateway
// refuses, and the controller keeps the start's request id for that Session.
// Once agent-manager is upgraded, here across a gateway restart, the same
// thread starts the public agent under a request id no refused start spent, a
// second refused try's included, and keeps it after its conversation ended.
// The thread's first start, and its start of another agent, keep the request
// id every start had before.
func TestSessionFor_APublicAgentStartsInTheThreadAnOlderAgentManagerRefused(t *testing.T) {
	// printf '5:slack|2:C1|0:|9:1700.0001|26:public-agents-acme/billing|' | shasum -a 256
	const firstPublicRequest = "faa4d3a38b957d76b68c19eea93f87cbdb6c2eb27fc8e551ba470190d54e9ee4"
	// printf '5:slack|2:C1|0:|9:1700.0001|13:kagent/worker|' | shasum -a 256
	const workerRequest = "84393e8104d7c8645e2f4e69d95afc4613c1c8ebe488e0d64a4c382c0c9a654c"
	for name, open := range durableStores {
		t.Run(name, func(t *testing.T) {
			manager := &upgradingManager{receipts: map[string]startedSession{}}
			agent := newManagedAgent(t, manager)
			public := slackMsg("hi")
			public.AgentRef = "public-agents-acme/billing"
			reopen := open(t)

			before := reopen()
			gateway := &channels.Facade{Agent: agent, Routes: before, ThreadTTL: channels.DefaultThreadTTL, Durable: true}
			for range 2 {
				_, err := gateway.SendCompletion(t.Context(), public)
				require.ErrorIs(t, err, pkga2a.ErrAgentUnavailable, "the organization's own agent's Session is refused")
			}
			require.NoError(t, before.Close())

			manager.upgrade()
			after := reopen()
			t.Cleanup(func() { _ = after.Close() })
			gateway = &channels.Facade{Agent: agent, Routes: after, ThreadTTL: channels.DefaultThreadTTL, Durable: true}
			runTurn(t, gateway, public)
			require.Len(t, agent.streamedOn, 1, "no refused start's Session got a turn")
			require.Equal(t, "public-agents-acme/billing", manager.agentOf(agent.streamedOn[0]), "the turn runs on the public agent")

			runTurn(t, gateway, slackMsg("and you?"))

			// The conversation ends after the thread's lifetime of silence, and
			// the controller still holds the spent request ids.
			gateway.SetNowFunc(func() time.Time { return time.Now().Add(channels.DefaultThreadTTL + time.Hour) })
			runTurn(t, gateway, public)

			requests := manager.startRequests()
			require.Len(t, requests, 5)
			require.Equal(t, firstPublicRequest, requests[0], "the thread's first start keys as every start did")
			require.NotEqual(t, requests[0], requests[1], "the second try does not reuse the spent request id")
			require.NotContains(t, requests[:2], requests[2], "the start after the upgrade uses a request id no refused start spent")
			require.Equal(t, workerRequest, requests[3], "another agent of the thread keeps its request id")
			require.Equal(t, requests[2], requests[4], "the conversation's end keeps the generation")
			require.Equal(t, agent.streamedOn[0], agent.streamedOn[2], "the public agent's Session comes back")
		})
	}
}

// kagent keeps the request id of a Session deleted on request and refuses a
// start under it. A thread whose Session is gone, deleted by the gateway's
// reset or from another surface, starts its next conversation with that agent
// and workspace under a request id no earlier start used, also after a
// gateway restart. Another agent of the thread keeps its request id and its
// Session, and the thread's starts before the deletion key as every start did.
func TestSessionFor_AThreadStartsAFreshSessionAfterItsSessionWasDeleted(t *testing.T) {
	// printf '5:slack|2:C1|0:|9:1700.0001|12:kagent/other|' | shasum -a 256
	const otherRequest = "dad878ae3314f28913f7093215f9a3ec22e3496f0395d4a013688db5208be244"
	// printf '5:slack|2:C1|0:|9:1700.0001|13:kagent/worker|6:kagent|9:klaus-dev|' | shasum -a 256
	const workerRequest = "0226bb21c6dffaa630bfcf16123a80d25ff88f2f8bd01542eec7f0ecc97c97ec"
	deletions := map[string]func(t *testing.T, gateway *channels.Facade, manager *upgradingManager, session string){
		"reset": func(t *testing.T, gateway *channels.Facade, _ *upgradingManager, _ string) {
			reset, err := gateway.ResetSession(t.Context(), slackMsg("resend"))
			require.NoError(t, err)
			require.True(t, reset)
		},
		"deleted elsewhere": func(_ *testing.T, _ *channels.Facade, manager *upgradingManager, session string) {
			manager.deleteSession(session)
		},
	}
	for deletion, deleteSession := range deletions {
		for backend, open := range durableStores {
			t.Run(deletion+"/"+backend, func(t *testing.T) {
				manager := &upgradingManager{receipts: map[string]startedSession{}}
				agent := newManagedAgent(t, manager)
				other := slackMsg("hi")
				other.AgentRef = "kagent/other"
				reopen := open(t)

				before := reopen()
				gateway := &channels.Facade{Agent: agent, Routes: before, ThreadTTL: channels.DefaultThreadTTL, Durable: true}
				runTurn(t, gateway, other)
				runTurn(t, gateway, withWorkspace(t, slackMsg("you then"), klausDev))
				deleteSession(t, gateway, manager, agent.streamedOn[1])
				require.NoError(t, before.Close())

				after := reopen()
				t.Cleanup(func() { _ = after.Close() })
				gateway = &channels.Facade{Agent: agent, Routes: after, ThreadTTL: channels.DefaultThreadTTL, Durable: true}
				// The binding's workspace choice went with it: the thread chose it
				// again.
				runTurn(t, gateway, withWorkspace(t, slackMsg("again"), klausDev))
				runTurn(t, gateway, other)

				requests := manager.startRequests()
				require.Len(t, requests, 4)
				require.Equal(t, []string{otherRequest, workerRequest}, requests[:2], "the thread's starts key as every start did")
				require.NotContains(t, requests[:2], requests[2], "the start after the deletion uses a request id no earlier start used")
				require.NotContains(t, agent.streamedOn[:2], agent.streamedOn[2], "the turn runs on a fresh Session")
				require.Equal(t, "kagent/worker", manager.agentOf(agent.streamedOn[2]))
				require.Equal(t, otherRequest, requests[3], "the other agent keeps its request id")
				require.Equal(t, agent.streamedOn[0], agent.streamedOn[3], "and its Session")
			})
		}
	}
}

// kagent keeps the request id of a Session deleted on request, whoever
// deleted it, and refuses a start under it. A thread whose store keeps no
// record of the deletion starts under that request id, meets the refusal,
// and starts once more under a request id no earlier start used, so the turn
// runs on a fresh Session: after agent-manager deleted the Session of the
// thread's first start, which it refused (the message a workspace prompt held
// is replayed with no workspace, which keys its start as the refused one), after
// a gateway that kept no record reset the thread's Session, and after the
// store dropped the thread's row with its record. The thread keeps the fresh
// Session, and its next conversation starts under the new request id at once.
func TestSessionFor_AStartUnderTheRequestIDOfADeletedSessionStartsAFreshSession(t *testing.T) {
	// Each case deletes the thread's Session in its own way and returns the
	// gateway that then serves the thread and the message it gets next.
	deletions := map[string]func(t *testing.T, agent managedAgent, open func() store.Store) (*channels.Facade, channels.InboundMessage){
		"agent-manager refused the first start, and the held message is replayed": func(t *testing.T, agent managedAgent, open func() store.Store) (*channels.Facade, channels.InboundMessage) {
			gateway := durableGateway(t, agent, open())
			agent.manager.refuseBinds(true)
			_, err := gateway.SendCompletion(t.Context(), slackMsg("what failed on prod?"))
			require.Error(t, err)
			agent.manager.refuseBinds(false)
			replay := slackMsg("what failed on prod?")
			replay.Workspace = &store.WorkspaceChoice{None: true}
			return gateway, replay
		},
		"a gateway without the record reset the Session": func(t *testing.T, agent managedAgent, open func() store.Store) (*channels.Facade, channels.InboundMessage) {
			routes := open()
			gateway := durableGateway(t, agent, routes)
			runTurn(t, gateway, slackMsg("hi"))
			agent.manager.deleteSession(agent.streamedOn[0])
			require.NoError(t, routes.Update(t.Context(), threadKey, func(e *store.Entry, found bool) bool {
				e.AgentInstanceID, e.Workspace = "", nil
				return found
			}))
			return gateway, slackMsg("again")
		},
		"the store dropped the row after a reset": func(t *testing.T, agent managedAgent, open func() store.Store) (*channels.Facade, channels.InboundMessage) {
			gateway := durableGateway(t, agent, open())
			runTurn(t, gateway, slackMsg("hi"))
			reset, err := gateway.ResetSession(t.Context(), slackMsg("resend"))
			require.NoError(t, err)
			require.True(t, reset)
			return durableGateway(t, agent, open()), slackMsg("again")
		},
	}
	for deletion, deleteSession := range deletions {
		for backend, open := range durableStores {
			t.Run(deletion+"/"+backend, func(t *testing.T) {
				manager := &upgradingManager{receipts: map[string]startedSession{}}
				agent := newManagedAgent(t, manager)
				// A store that never saw the thread, each time it is opened: the
				// last one a case opens has no record of its deletion.
				gateway, next := deleteSession(t, agent, func() store.Store { return open(t)() })
				deleted := manager.startRequests()
				require.Len(t, deleted, 1)

				runTurn(t, gateway, next)
				requests := manager.startRequests()
				require.Len(t, requests, 3, "the start went again once")
				require.Equal(t, deleted[0], requests[1], "the start went out under the deleted Session's request id")
				require.NotEqual(t, deleted[0], requests[2], "and again under one no earlier start used")
				session := agent.streamedOn[len(agent.streamedOn)-1]
				require.NotContains(t, agent.streamedOn[:len(agent.streamedOn)-1], session, "the turn runs on a fresh Session")
				require.Equal(t, "kagent/worker", manager.agentOf(session))

				runTurn(t, gateway, slackMsg("and then?"))
				require.Len(t, manager.startRequests(), 3, "the thread keeps the fresh Session")
				require.Equal(t, session, agent.streamedOn[len(agent.streamedOn)-1])

				gateway.SetNowFunc(func() time.Time { return time.Now().Add(channels.DefaultThreadTTL + time.Hour) })
				runTurn(t, gateway, slackMsg("much later"))
				requests = manager.startRequests()
				require.Len(t, requests, 4)
				require.Equal(t, requests[2], requests[3], "the next conversation starts under the new request id at once")
				require.Equal(t, session, agent.streamedOn[len(agent.streamedOn)-1], "and gets the Session back")
			})
		}
	}
}

// durableGateway is the gateway serving the thread from routes, which it
// closes at the test's end.
func durableGateway(t *testing.T, agent managedAgent, routes store.Store) *channels.Facade {
	t.Cleanup(func() { _ = routes.Close() })
	return &channels.Facade{Agent: agent, Routes: routes, ThreadTTL: channels.DefaultThreadTTL, Durable: true}
}
