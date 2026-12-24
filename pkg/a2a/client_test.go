package a2a_test

import (
	"context"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	a2apkg "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aext"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pkga2a "github.com/giantswarm/klaus-gateway/pkg/a2a"
	apiv1 "github.com/giantswarm/klaus-gateway/pkg/kagent/gen/kagent/api/v1"
	"github.com/giantswarm/klaus-gateway/pkg/workspaces"
)

const (
	sessionID = "0192f1c2-7d1e-7a3b-9c4d-000000000001"
	userToken = "user-jwt"
	// sreTenant is the A2A tenant of the ready fake's agent.
	sreTenant = "kagent/sre-agent"
)

// readyFake is a fake with one ready Agent ("sre-agent") and one session of
// it, the shape most transport tests start from.
func readyFake(t *testing.T) *fakeKagent {
	t.Helper()
	f := newFakeKagent()
	f.agents = []*apiv1.Agent{
		agent(t, "sre-agent", map[string]any{
			pkga2a.DisplayNameAnnotation: "SRE Agent",
			pkga2a.IconURLAnnotation:     "https://icons.example/sre.png",
		}, "sre-template", "kagent", readyCondition(true, "Ready", "")),
	}
	f.templates = []*apiv1.AgentTemplate{template(t, "sre-template", nil, "default-model-config")}
	f.sessions[sessionID] = &apiv1.Session{
		Id: sessionID, Creator: "Bearer " + userToken, ContextId: sessionID,
		Agent:     &apiv1.AgentProvenance{Ref: &apiv1.ResourceReference{Namespace: "kagent", Name: "sre-agent"}},
		State:     apiv1.RuntimeState_RUNTIME_STATE_READY,
		Operation: apiv1.RuntimeOperation_RUNTIME_OPERATION_NONE,
	}
	return f
}

func TestParseTarget(t *testing.T) {
	host, tls, err := pkga2a.ParseTarget("grpc://agentgateway.agent-platform.svc.cluster.local:8080")
	require.NoError(t, err)
	require.Equal(t, "agentgateway.agent-platform.svc.cluster.local:8080", host)
	require.False(t, tls)

	host, tls, err = pkga2a.ParseTarget("grpcs://kagent.example.com:443")
	require.NoError(t, err)
	require.Equal(t, "kagent.example.com:443", host)
	require.True(t, tls)

	// A TLS target without a port is the edge on 443, as an https URL would be
	// (agentlab's klaus-gateway proof passes the edge that way).
	host, tls, err = pkga2a.ParseTarget("grpcs://agentgateway.127.0.0.1.nip.io")
	require.NoError(t, err)
	require.Equal(t, "agentgateway.127.0.0.1.nip.io:443", host)
	require.True(t, tls)

	for _, bad := range []string{
		"http://kagent-controller.kagent.svc.cluster.local:8083/api/a2a/kagent", // the 0.x REST shape
		"grpc://kagent.example.com",             // no port: plaintext gRPC has no conventional one
		"grpc://kagent.example.com:8080/kagent", // a path
		"kagent.example.com:8080",               // no scheme
	} {
		_, _, err := pkga2a.ParseTarget(bad)
		require.Error(t, err, bad)
	}
}

// Every A2A call rides the caller's bearer and the HITL extension request as
// gRPC metadata, names the Agent as its tenant and the session as the
// message's context id; the events come back as the SDK types the channels
// map.
func TestClient_Stream_WireContractAndEvents(t *testing.T) {
	f := readyFake(t)
	info := a2apkg.TaskInfo{TaskID: "task-1", ContextID: sessionID}
	f.events = []a2apkg.Event{
		&a2apkg.Task{ID: info.TaskID, ContextID: info.ContextID, Status: a2apkg.TaskStatus{State: a2apkg.TaskStateSubmitted}},
		a2apkg.NewArtifactEvent(info, a2apkg.NewTextPart("pong")),
		a2apkg.NewStatusUpdateEvent(info, a2apkg.TaskStateCompleted, nil),
	}
	client := f.serve(t, pkga2a.Config{})

	msg := a2apkg.NewMessage(a2apkg.MessageRoleUser, a2apkg.NewTextPart("ping"))
	var events []a2apkg.Event
	for ev, err := range client.Stream(asUser(t.Context(), userToken), sessionID, msg) {
		require.NoError(t, err)
		events = append(events, ev)
	}
	require.Len(t, events, 3)
	_, isTask := events[0].(*a2apkg.Task)
	require.True(t, isTask, "the stored submitted task opens the stream")
	artifact, isArtifact := events[1].(*a2apkg.TaskArtifactUpdateEvent)
	require.True(t, isArtifact)
	require.Equal(t, "pong", artifact.Artifact.Parts[0].Text())
	final, isStatus := events[2].(*a2apkg.TaskStatusUpdateEvent)
	require.True(t, isStatus)
	require.Equal(t, a2apkg.TaskStateCompleted, final.Status.State)

	md := f.lastMD("SendStreamingMessage")
	require.Equal(t, []string{"Bearer " + userToken}, md.Get("authorization"))
	require.Contains(t, md.Get("a2a-extensions"), pkga2a.HITLExtensionURI, "the HITL extension is requested on every turn")
	require.Equal(t, []string{"1.0"}, md.Get("a2a-version"))

	require.Equal(t, []string{sreTenant}, f.tenants, "the Agent is the request's tenant")
	require.Len(t, f.sent, 1)
	require.Equal(t, sessionID, f.sent[0].ContextID, "the session is the message's context id")
	require.Equal(t, "ping", f.sent[0].Parts[0].Text())
}

// The tenant is the agent ref the context carries; a bare name is resolved in
// the served namespace, so it and the namespaced ref name the same Agent. An
// Agent of another namespace goes to the controller as it is, which refuses
// it here: the caller may not use it.
func TestClient_Stream_TenantIsTheContextsAgent(t *testing.T) {
	f := readyFake(t)
	f.events = []a2apkg.Event{&a2apkg.Task{ID: "task-1", ContextID: sessionID, Status: a2apkg.TaskStatus{State: a2apkg.TaskStateCompleted}}}
	client := f.serve(t, pkga2a.Config{})

	for _, err := range client.Stream(asUserOf(t.Context(), userToken, "kagent/sre-agent"), sessionID, a2apkg.NewMessage(a2apkg.MessageRoleUser)) {
		require.NoError(t, err)
	}
	require.Equal(t, []string{sreTenant}, f.tenants)

	for _, err := range client.Stream(asUserOf(t.Context(), userToken, "other/sre-agent"), sessionID, a2apkg.NewMessage(a2apkg.MessageRoleUser)) {
		var refused *pkga2a.AgentNotPermittedError
		require.ErrorAs(t, err, &refused)
		require.Equal(t, "namespace other", refused.Tenant)
	}
	require.Equal(t, []string{sreTenant, "other/sre-agent"}, f.tenants)
	for _, err := range client.Stream(pkga2a.WithForwardedToken(t.Context(), userToken), sessionID, a2apkg.NewMessage(a2apkg.MessageRoleUser)) {
		require.ErrorIs(t, err, pkga2a.ErrAgentUnknown, "a call without an agent ref names no tenant")
	}
	require.Len(t, f.tenants, 2, "a call without a tenant does not reach the controller")

	// A session of another Agent is not reachable under this tenant.
	f.sessions["other"] = &apiv1.Session{
		Id: "other", Creator: "Bearer " + userToken, ContextId: "other",
		Agent: &apiv1.AgentProvenance{Ref: &apiv1.ResourceReference{Namespace: "kagent", Name: "other-agent"}},
		State: apiv1.RuntimeState_RUNTIME_STATE_READY,
	}
	for _, err := range client.Stream(asUser(t.Context(), userToken), "other", a2apkg.NewMessage(a2apkg.MessageRoleUser)) {
		require.ErrorIs(t, err, a2apkg.ErrUnauthorized)
		require.NotErrorIs(t, err, pkga2a.ErrAgentNotPermitted, "the caller may use the Agent: the session is what they cannot reach")
	}
}

func TestClient_Stream_RequiresTheCallerIdentity(t *testing.T) {
	client := readyFake(t).serve(t, pkga2a.Config{})
	for _, err := range client.Stream(t.Context(), sessionID, a2apkg.NewMessage(a2apkg.MessageRoleUser)) {
		require.ErrorIs(t, err, pkga2a.ErrNoIdentity)
	}
	_, err := client.GetTask(t.Context(), "task-1")
	require.ErrorIs(t, err, pkga2a.ErrNoIdentity)
	_, err = client.ListAgents(t.Context())
	require.ErrorIs(t, err, pkga2a.ErrNoIdentity, "no cache and no token: nothing to serve")
}

func TestClient_Stream_OneActiveTaskRefusalIsErrSessionBusy(t *testing.T) {
	f := readyFake(t)
	f.busy = true
	client := f.serve(t, pkga2a.Config{})

	var got error
	for _, err := range client.Stream(asUser(t.Context(), userToken), sessionID, a2apkg.NewMessage(a2apkg.MessageRoleUser, a2apkg.NewTextPart("again"))) {
		got = err
	}
	require.ErrorIs(t, got, pkga2a.ErrSessionBusy)
	require.Equal(t, 1, f.callCount("SendStreamingMessage"), "a busy session's refusal is not sent again")
}

// Busy is the controller's ErrorInfo reason KAGENT_TURN_ACTIVE, not its text:
// any other unsupported-operation refusal, whatever it says, is the caller's,
// and is not sent again.
func TestClient_Stream_OnlyTheTurnActiveReasonIsBusy(t *testing.T) {
	f := readyFake(t)
	f.refuse = unsupportedOperation("session already has an active task: resource conflict")
	client := f.serve(t, pkga2a.Config{})

	var got error
	for _, err := range client.Stream(asUser(t.Context(), userToken), sessionID, a2apkg.NewMessage(a2apkg.MessageRoleUser)) {
		got = err
	}
	require.ErrorIs(t, got, a2apkg.ErrUnsupportedOperation)
	require.NotErrorIs(t, got, pkga2a.ErrSessionBusy)

	f.refuse = nil
	f.sessions[sessionID].State = apiv1.RuntimeState_RUNTIME_STATE_FAILED
	got = nil
	for _, err := range client.Stream(asUser(t.Context(), userToken), sessionID, a2apkg.NewMessage(a2apkg.MessageRoleUser)) {
		got = err
	}
	require.ErrorIs(t, got, a2apkg.ErrUnsupportedOperation)
	require.NotErrorIs(t, got, pkga2a.ErrSessionBusy)
	require.Equal(t, 2, f.callCount("SendStreamingMessage"), "each refusal is the send's only attempt")
	require.Zero(t, f.callCount("GetSession"), "a refused send asks nothing more of the controller")
}

// A send the controller did not accept never reached the runtime, so the same
// message goes out again, under the same message id, until it is accepted.
func TestClient_ResendsWhatTheControllerDidNotAccept(t *testing.T) {
	message := a2apkg.NewMessage(a2apkg.MessageRoleUser, a2apkg.NewTextPart("hi"))
	for name, send := range map[string]func(*pkga2a.Client) error{
		"stream": func(client *pkga2a.Client) error {
			_, err := streamMessage(asUser(t.Context(), userToken), client, message)
			return err
		},
		"send": func(client *pkga2a.Client) error {
			_, err := client.SendMessage(asUser(t.Context(), userToken), sessionID, message, nil)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := readyFake(t)
			f.refuseSends = []error{sendNotAccepted(), sendNotAccepted()}
			require.NoError(t, send(f.serve(t, pkga2a.Config{})))
			require.Len(t, f.sent, 3)
			for _, sent := range f.sent {
				require.Equal(t, message.ID, sent.ID)
			}
		})
	}
}

func streamMessage(ctx context.Context, client *pkga2a.Client, message *a2apkg.Message) ([]a2apkg.Event, error) {
	var events []a2apkg.Event
	for event, err := range client.Stream(ctx, sessionID, message) {
		if err != nil {
			return events, err
		}
		events = append(events, event)
	}
	return events, nil
}

// streamErr runs one turn and returns the events before the error, and the
// error.
func streamErr(t *testing.T, client *pkga2a.Client, text string) ([]a2apkg.Event, error) {
	t.Helper()
	var events []a2apkg.Event
	for ev, err := range client.Stream(asUser(t.Context(), userToken), sessionID, a2apkg.NewMessage(a2apkg.MessageRoleUser, a2apkg.NewTextPart(text))) {
		if err != nil {
			return events, err
		}
		events = append(events, ev)
	}
	return events, nil
}

// The controller refuses a request over its gRPC size limit on the stream's
// first read: the person's message was too large.
func TestClient_Stream_OversizeRequestIsErrPayloadTooLarge(t *testing.T) {
	f := readyFake(t)
	f.serverOpts = []grpc.ServerOption{grpc.MaxRecvMsgSize(1 << 10)}
	client := f.serve(t, pkga2a.Config{})

	_, err := streamErr(t, client, strings.Repeat("x", 4<<10))
	require.ErrorIs(t, err, pkga2a.ErrPayloadTooLarge)
}

// Only gRPC's size limit is about size: a quota or rate-limit refusal with
// the same code reaches the channel as the error it is.
func TestClient_ResourceExhaustedWithoutTheSizeLimitIsNotTooLarge(t *testing.T) {
	f := readyFake(t)
	f.tasks["task-1"] = &a2apkg.Task{ID: "task-1", ContextID: sessionID, Status: a2apkg.TaskStatus{State: a2apkg.TaskStateWorking}}
	f.refuse = status.Error(codes.ResourceExhausted, "quota exceeded for the caller")
	client := f.serve(t, pkga2a.Config{})

	_, err := streamErr(t, client, "hi")
	require.ErrorContains(t, err, "quota exceeded for the caller", "the refusal reaches the channel as it was")
	require.NotErrorIs(t, err, pkga2a.ErrPayloadTooLarge)

	// A subscribe sends no message of the person's, so not even gRPC's size
	// text makes it "too large".
	f.refuse = status.Error(codes.ResourceExhausted, "grpc: received message larger than max (5 vs. 4)")
	var subErr error
	for _, err := range client.Subscribe(asUser(t.Context(), userToken), "task-1") {
		subErr = err
	}
	require.ErrorContains(t, subErr, "larger than max")
	require.NotErrorIs(t, subErr, pkga2a.ErrPayloadTooLarge)
}

// The controller can fail to send its own first event: a resumed task's
// snapshot carries its whole history. The person's message was accepted, so
// that is not "too large".
func TestClient_Stream_ControllerSendRefusalIsNotTooLarge(t *testing.T) {
	f := readyFake(t)
	info := a2apkg.TaskInfo{TaskID: "task-1", ContextID: sessionID}
	history := a2apkg.NewMessage(a2apkg.MessageRoleAgent, a2apkg.NewTextPart(strings.Repeat("x", 4<<10)))
	f.events = []a2apkg.Event{
		&a2apkg.Task{ID: info.TaskID, ContextID: info.ContextID, Status: a2apkg.TaskStatus{State: a2apkg.TaskStateWorking}, History: []*a2apkg.Message{history}},
	}
	f.serverOpts = []grpc.ServerOption{grpc.MaxSendMsgSize(1 << 10)}
	client := f.serve(t, pkga2a.Config{})

	_, err := streamErr(t, client, "approve")
	require.ErrorContains(t, err, "trying to send message larger than max")
	require.NotErrorIs(t, err, pkga2a.ErrPayloadTooLarge)
}

// An event over this client's receive limit fails in the middle of the turn.
// That is the agent's reply, not the person's message.
func TestClient_Stream_OversizeEventMidStreamIsNotTooLarge(t *testing.T) {
	f := readyFake(t)
	info := a2apkg.TaskInfo{TaskID: "task-1", ContextID: sessionID}
	f.events = []a2apkg.Event{
		&a2apkg.Task{ID: info.TaskID, ContextID: info.ContextID, Status: a2apkg.TaskStatus{State: a2apkg.TaskStateSubmitted}},
		a2apkg.NewArtifactEvent(info, a2apkg.NewTextPart(strings.Repeat("x", 4<<10))),
	}
	f.clientOpts = []grpc.DialOption{grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(1 << 10))}
	client := f.serve(t, pkga2a.Config{})

	events, err := streamErr(t, client, "hi")
	require.Len(t, events, 1, "the submitted task arrived")
	require.ErrorContains(t, err, "larger than max", "gRPC refused the event on this side")
	require.NotErrorIs(t, err, pkga2a.ErrPayloadTooLarge)
}

// Dial receives an event up to the controller's own limit (16 MiB), past
// gRPC's default of 4 MiB, and no larger.
func TestDial_ReceivesEventsUpToTheControllerLimit(t *testing.T) {
	f := readyFake(t)
	info := a2apkg.TaskInfo{TaskID: "task-1", ContextID: sessionID}
	f.events = []a2apkg.Event{
		&a2apkg.Task{ID: info.TaskID, ContextID: info.ContextID, Status: a2apkg.TaskStatus{State: a2apkg.TaskStateSubmitted}},
		a2apkg.NewArtifactEvent(info, a2apkg.NewTextPart(strings.Repeat("x", 5<<20))),
		a2apkg.NewArtifactEvent(info, a2apkg.NewTextPart(strings.Repeat("x", 17<<20))),
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	f.serveOn(t, lis)
	client, err := pkga2a.Dial(pkga2a.Config{Target: "grpc://" + lis.Addr().String(), Namespace: "kagent"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	events, err := streamErr(t, client, "hi")
	require.Len(t, events, 2, "the 5 MiB event arrived")
	require.ErrorContains(t, err, "grpc: received message larger than max", "the 17 MiB event is over the limit")
	require.NotErrorIs(t, err, pkga2a.ErrPayloadTooLarge)
}

func TestClient_GetAndCancelTask(t *testing.T) {
	f := readyFake(t)
	prompt := a2apkg.NewMessage(a2apkg.MessageRoleAgent, a2apkg.NewTextPart("Delete the pod?"))
	require.NoError(t, pkga2a.AttachHITL(prompt, pkga2a.ToolApprovalRequest{Type: pkga2a.HITLTypeToolApprovalRequest, Tools: []pkga2a.HITLTool{{ID: "approval-1", Name: "kubectl_delete"}}}))
	f.tasks["task-1"] = &a2apkg.Task{ID: "task-1", ContextID: sessionID, Status: a2apkg.TaskStatus{State: a2apkg.TaskStateInputRequired, Message: prompt}}
	client := f.serve(t, pkga2a.Config{})
	ctx := asUser(t.Context(), userToken)

	task, err := client.GetTask(ctx, "task-1")
	require.NoError(t, err)
	require.Equal(t, a2apkg.TaskStateInputRequired, task.Status.State)
	request, err := pkga2a.ParseHITLRequest(task.Status.Message)
	require.NoError(t, err)
	require.NotNil(t, request.ToolApproval, "the HITL payload survives the proto round trip")
	require.Equal(t, "approval-1", request.ToolApproval.Tools[0].ID)
	require.Equal(t, []string{sreTenant}, f.tenants, "the read names the Agent as its tenant")

	canceled, err := client.CancelTask(ctx, "task-1")
	require.NoError(t, err)
	require.Equal(t, a2apkg.TaskStateCanceled, canceled.Status.State)
	require.Equal(t, []string{"task-1"}, f.canceled)
	require.Equal(t, []string{"Bearer " + userToken}, f.lastMD("CancelTask").Get("authorization"))
	require.Equal(t, []string{sreTenant, sreTenant}, f.tenants)

	_, err = client.GetTask(ctx, "no-such-task")
	require.ErrorIs(t, err, a2apkg.ErrTaskNotFound)
}

func TestClient_AgentCard_IsTheAgentsOwnAsTheCaller(t *testing.T) {
	f := readyFake(t)
	extension := a2apkg.AgentExtension{URI: pkga2a.HITLExtensionURI, Params: map[string]any{"kinds": []any{"tool_approval"}}}
	f.cards = map[string]*a2apkg.AgentCard{sreTenant: {
		Name:               "sre-agent",
		Description:        "Runs the platform.",
		Version:            "1",
		DefaultInputModes:  []string{"text/plain"},
		DefaultOutputModes: []string{"text/plain"},
		Skills:             []a2apkg.AgentSkill{{ID: "sre", Name: "SRE", Description: "Operates clusters.", Tags: []string{"sre"}}},
		Capabilities:       a2apkg.AgentCapabilities{Streaming: true, Extensions: []a2apkg.AgentExtension{extension}},
		SupportedInterfaces: []*a2apkg.AgentInterface{
			{URL: "http://kagent-controller.kagent:8083/agents/kagent/sre-agent", ProtocolBinding: a2apkg.TransportProtocolJSONRPC, ProtocolVersion: a2apkg.Version},
		},
	}}
	f.permitted = map[string][]string{"Bearer " + userToken: {"kagent"}}
	client := f.serve(t, pkga2a.Config{})

	card, err := client.AgentCard(asUser(t.Context(), userToken))
	require.NoError(t, err)
	require.Equal(t, "sre-agent", card.Name)
	require.Len(t, card.Skills, 1)
	require.Equal(t, "sre", card.Skills[0].ID, "an Agent's own skills are kept")
	require.Equal(t, []a2apkg.AgentExtension{extension}, card.Capabilities.Extensions)
	require.Equal(t, []string{sreTenant}, f.tenants, "the card is read for the Agent's tenant")
	require.Equal(t, []string{"Bearer " + userToken}, f.lastMD("GetExtendedAgentCard").Get("authorization"))

	_, err = client.AgentCard(asUser(t.Context(), "stranger"))
	require.ErrorIs(t, err, pkga2a.ErrAgentNotPermitted, "a caller who may not use the Agent gets no card")
}

// kagent gives an Agent without A2A skills a card with an empty skill list,
// which a2a-go's conversion refuses; the card then carries one skill named
// after the Agent, and a card with skills keeps them.
func TestClient_AgentCard_WithoutSkillsGetsOneNamedAfterTheAgent(t *testing.T) {
	f := readyFake(t)
	f.cards = map[string]*a2apkg.AgentCard{sreTenant: {
		Name:               "sre-agent",
		Description:        "Runs the platform.",
		Version:            "1",
		DefaultInputModes:  []string{"text/plain"},
		DefaultOutputModes: []string{"text/plain"},
		Skills:             []a2apkg.AgentSkill{},
		SupportedInterfaces: []*a2apkg.AgentInterface{
			{URL: "http://kagent-controller.kagent:8083/agents/kagent/sre-agent", ProtocolBinding: a2apkg.TransportProtocolJSONRPC, ProtocolVersion: a2apkg.Version},
		},
	}}
	f.permitted = map[string][]string{"Bearer " + userToken: {"kagent"}}
	client := f.serve(t, pkga2a.Config{})

	card, err := client.AgentCard(asUser(t.Context(), userToken))
	require.NoError(t, err)
	require.Len(t, card.Skills, 1)
	skill := card.Skills[0]
	require.Equal(t, "agent", skill.ID)
	require.NotContains(t, skill.ID, "kagent")
	require.Equal(t, "sre-agent", skill.Name)
	require.Equal(t, "Runs the platform.", skill.Description)
	require.Equal(t, []string{"agent"}, skill.Tags)
}

// A task over gRPC's message size, on the controller's send side or this
// client's receive side, is ErrTaskTooLarge: reading it again does not help.
func TestClient_GetTask_OverTheMessageSizeIsErrTaskTooLarge(t *testing.T) {
	cases := map[string]func(f *fakeKagent){
		"controller send limit": func(f *fakeKagent) { f.serverOpts = []grpc.ServerOption{grpc.MaxSendMsgSize(1 << 10)} },
		"client receive limit": func(f *fakeKagent) {
			f.clientOpts = []grpc.DialOption{grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(1 << 10))}
		},
	}
	for name, limit := range cases {
		t.Run(name, func(t *testing.T) {
			f := readyFake(t)
			answer := &a2apkg.Artifact{ID: "a1", Parts: a2apkg.ContentParts{a2apkg.NewTextPart(strings.Repeat("x", 4<<10))}}
			f.tasks["task-1"] = &a2apkg.Task{ID: "task-1", ContextID: sessionID, Status: a2apkg.TaskStatus{State: a2apkg.TaskStateCompleted}, Artifacts: []*a2apkg.Artifact{answer}}
			limit(f)
			client := f.serve(t, pkga2a.Config{})

			_, err := client.GetTask(asUser(t.Context(), userToken), "task-1")
			require.ErrorIs(t, err, pkga2a.ErrTaskTooLarge)
			require.ErrorContains(t, err, "larger than max")
		})
	}
}

// An Agent's default workspace is the name its annotation gives in the
// Agent's own namespace; one of another namespace is none.
func TestClient_ListAgents_DefaultWorkspace(t *testing.T) {
	f := newFakeKagent()
	f.agents = []*apiv1.Agent{
		agent(t, "sre-agent", map[string]any{pkga2a.DefaultWorkspaceAnnotation: "kagent/platform"}, "sre-template", "kagent", readyCondition(true, "Ready", "")),
		agent(t, "elsewhere", map[string]any{pkga2a.DefaultWorkspaceAnnotation: "org-acme/platform"}, "sre-template", "kagent", readyCondition(true, "Ready", "")),
		agent(t, "malformed", map[string]any{pkga2a.DefaultWorkspaceAnnotation: "platform"}, "sre-template", "kagent", readyCondition(true, "Ready", "")),
		agent(t, "plain", nil, "sre-template", "kagent", readyCondition(true, "Ready", "")),
	}
	f.templates = []*apiv1.AgentTemplate{template(t, "sre-template", nil, "default-model-config")}
	client := f.serve(t, pkga2a.Config{})

	agents, err := client.ListAgents(asUser(t.Context(), userToken))
	require.NoError(t, err)
	defaults := map[string]string{}
	for _, a := range agents {
		defaults[a.Name] = a.DefaultWorkspace
	}
	require.Equal(t, map[string]string{"sre-agent": "platform", "elsewhere": "", "malformed": "", "plain": ""}, defaults)
}

// The controller pages its Agent and AgentTemplate listings; the roster holds
// every page, and an Agent whose template is on a later page still takes the
// template's description.
func TestClient_ListAgents_ReadsEveryPage(t *testing.T) {
	f := newFakeKagent()
	f.pageLimit = 2
	for i := range 5 {
		f.agents = append(f.agents, agent(t, fmt.Sprintf("agent-%d", i), nil, "template-4", "kagent", readyCondition(true, "Ready", "")))
		f.templates = append(f.templates, template(t, fmt.Sprintf("template-%d", i), nil, "default-model-config"))
	}
	client := f.serve(t, pkga2a.Config{})

	agents, err := client.ListAgents(asUser(t.Context(), userToken))
	require.NoError(t, err)
	require.Len(t, agents, 5)
	for _, a := range agents {
		require.Equal(t, "Investigates template-4", a.Description, a.Name)
	}
	require.Equal(t, 3, f.callCount("ListAgents"))
	require.Equal(t, 3, f.callCount("ListAgentTemplates"))
}

func TestClient_ListAgents_ReadinessAndAnnotations(t *testing.T) {
	f := newFakeKagent()
	f.agents = []*apiv1.Agent{
		agent(t, "sre-agent", map[string]any{pkga2a.DisplayNameAnnotation: "SRE Agent", pkga2a.IconURLAnnotation: "https://icons.example/sre.png"},
			"sre-template", "kagent", readyCondition(true, "Ready", "")),
		agent(t, "compiling", nil, "sre-template", "kagent", readyCondition(false, "Preparing", "golden snapshot not taken yet")),
		agent(t, "no-status-yet", nil, "sre-template", "kagent", nil),
		agent(t, "branded-template", nil, "branded", "kagent", readyCondition(true, "Ready", "")),
		withLatestSuccessfulRevision(agent(t, "updating", nil, "sre-template", "kagent",
			readyCondition(false, "ActorTemplatePending", "waiting for the ActorTemplate golden snapshot")), "updating-rev-1"),
	}
	f.templates = []*apiv1.AgentTemplate{
		template(t, "sre-template", nil, "default-model-config"),
		template(t, "branded", map[string]any{pkga2a.DisplayNameAnnotation: "Branded", pkga2a.IconURLAnnotation: "https://icons.example/branded.png"}, "other-model-config"),
	}
	client := f.serve(t, pkga2a.Config{FallbackIconURLTemplate: "https://avatars.example/{agent}.png"})
	ctx := asUser(t.Context(), userToken)

	agents, err := client.ListAgents(ctx)
	require.NoError(t, err)
	require.Len(t, agents, 3, "only an Agent with a ready revision is offered")
	require.Equal(t, pkga2a.AgentInfo{
		Name: "sre-agent", Namespace: "kagent", Tenant: pkga2a.PlatformTenant, DisplayName: "SRE Agent", IconURL: "https://icons.example/sre.png",
		Description: "Investigates sre-template", ModelConfig: "default-model-config", Harness: "kagent",
	}, agents[0])
	require.Equal(t, "kagent/sre-agent", agents[0].Ref())
	require.Equal(t, pkga2a.AgentInfo{
		Name: "branded-template", Namespace: "kagent", Tenant: pkga2a.PlatformTenant, DisplayName: "Branded", IconURL: "https://icons.example/branded.png",
		Description: "Investigates branded", ModelConfig: "other-model-config", Harness: "kagent",
	}, agents[1], "an Agent without annotations of its own is branded by its AgentTemplate's")
	require.Equal(t, "updating", agents[2].Name,
		"an Agent preparing a new revision stays offered: kagent starts its Sessions on the latest successful one")
	require.Empty(t, agents[2].Unavailable)
	require.Equal(t, []string{"Bearer " + userToken}, f.lastMD("ListAgents").Get("authorization"))
	require.Equal(t, []string{"Bearer " + userToken}, f.lastMD("ListAgentTemplates").Get("authorization"))

	// Selection by name is refused with the reason for anything not offered.
	_, _, err = client.CardInfo(ctx, "compiling")
	require.ErrorIs(t, err, pkga2a.ErrAgentUnavailable)
	require.ErrorContains(t, err, "Agent compiling is not ready: golden snapshot not taken yet")
	// The reason is readable without parsing the message, so a channel can
	// render it instead of calling the agent unknown.
	var unavailable *pkga2a.AgentUnavailableError
	require.ErrorAs(t, err, &unavailable)
	require.Equal(t, "compiling", unavailable.Ref)
	require.Equal(t, "Agent compiling is not ready: golden snapshot not taken yet", unavailable.Reason)
	_, _, err = client.CardInfo(ctx, "no-status-yet")
	require.ErrorIs(t, err, pkga2a.ErrAgentUnavailable)
	require.ErrorContains(t, err, "no Ready condition reported yet")
	_, _, err = client.CardInfo(ctx, "nobody")
	require.ErrorIs(t, err, pkga2a.ErrAgentNotPermitted, "an Agent the roster does not list is not the caller's")
	_, _, err = client.CardInfo(ctx, "other-namespace/sre-agent")
	require.ErrorIs(t, err, pkga2a.ErrAgentNotPermitted)

	_, _, err = client.CardInfo(ctx, "updating")
	require.NoError(t, err, "an Agent preparing a new revision is selectable by name")

	name, description, err := client.CardInfo(ctx, "sre-agent")
	require.NoError(t, err)
	require.Equal(t, "SRE Agent", name)
	require.Equal(t, "Investigates sre-template", description)

	// Branding: the annotation's icon, or the fallback template for an agent
	// without one, and the fallback even for an agent nobody knows.
	username, icon := client.CardIdentity(ctx, "kagent/sre-agent")
	require.Equal(t, "SRE Agent", username)
	require.Equal(t, "https://icons.example/sre.png", icon)
	_, icon = client.CardIdentity(ctx, "compiling")
	require.Equal(t, "https://avatars.example/compiling.png", icon)
	_, icon = client.CardIdentity(ctx, "kagent/nobody")
	require.Equal(t, "https://avatars.example/nobody.png", icon)
}

// An Agent that embeds its template supplies its own description and
// ModelConfig.
func TestClient_ListAgents_InlineTemplate(t *testing.T) {
	f := newFakeKagent()
	inline := agent(t, "inline", nil, "", "kagent", readyCondition(true, "Ready", ""))
	spec := inline.GetResource().GetValue().GetFields()["spec"].GetStructValue()
	delete(spec.GetFields(), "templateRef")
	spec.GetFields()["template"] = structValue(t, map[string]any{"description": "Embedded", "modelConfig": map[string]any{"name": "embedded-model"}})
	f.agents = []*apiv1.Agent{inline}
	client := f.serve(t, pkga2a.Config{})

	agents, err := client.ListAgents(asUser(t.Context(), userToken))
	require.NoError(t, err)
	require.Len(t, agents, 1)
	require.Equal(t, "Embedded", agents[0].Description)
	require.Equal(t, "embedded-model", agents[0].ModelConfig)
}

// tenantsFake is a fake controller with an Agent in the platform tenant and
// one in each of two organizations, alice permitted the platform and acme,
// bob the platform and beta.
func tenantsFake(t *testing.T) *fakeKagent {
	t.Helper()
	f := newFakeKagent()
	f.agents = []*apiv1.Agent{
		agent(t, "sre-agent", nil, "sre-template", "kagent", readyCondition(true, "Ready", "")),
		inNamespace(agent(t, "billing", map[string]any{pkga2a.DisplayNameAnnotation: "Billing"}, "acme-template", "kagent", readyCondition(true, "Ready", "")), "org-acme"),
		inNamespace(agent(t, "billing", nil, "beta-template", "kagent", readyCondition(true, "Ready", "")), "org-beta"),
	}
	f.templates = []*apiv1.AgentTemplate{
		template(t, "sre-template", nil, "default-model-config"),
		inNamespace(template(t, "acme-template", nil, "acme-model"), "org-acme"),
		inNamespace(template(t, "beta-template", nil, "beta-model"), "org-beta"),
	}
	f.permitted = map[string][]string{
		"Bearer alice": {"kagent", "org-acme"},
		"Bearer bob":   {"kagent", "org-beta"},
	}
	f.organizations = map[string]string{"acme": "org-acme", "beta": "org-beta"}
	return f
}

func refsOf(agents []pkga2a.AgentInfo) []string {
	refs := make([]string, len(agents))
	for i, a := range agents {
		refs[i] = a.Ref() + " " + a.Tenant
	}
	return refs
}

// Each person's roster is the controller's answer to them, across every
// namespace they may list, and is asked for on every call: one person's
// answer is never served to another.
func TestClient_ListAgents_IsEachCallersOwn(t *testing.T) {
	f := tenantsFake(t)
	client := f.serve(t, pkga2a.Config{})

	alice, err := client.ListAgents(asUser(t.Context(), "alice"))
	require.NoError(t, err)
	bob, err := client.ListAgents(asUser(t.Context(), "bob"))
	require.NoError(t, err)
	again, err := client.ListAgents(asUser(t.Context(), "alice"))
	require.NoError(t, err)

	require.Equal(t, []string{"kagent/sre-agent platform", "org-acme/billing organization acme"}, refsOf(alice))
	require.Equal(t, []string{"kagent/sre-agent platform", "org-beta/billing organization beta"}, refsOf(bob))
	require.Equal(t, alice, again)
	require.Equal(t, 3, f.callCount("ListAgents"), "every roster is asked for")
}

// An Agent of another tenant is refused to the caller with the Agent and its
// tenant named, and no Session is started for it.
func TestClient_StartSession_RefusesAnotherTenantsAgent(t *testing.T) {
	f := tenantsFake(t)
	client := f.serve(t, pkga2a.Config{})
	_, err := client.ListAgents(asUser(t.Context(), "alice"))
	require.NoError(t, err)

	_, err = client.StartSession(asUser(t.Context(), "bob"), "org-acme/billing", "req-1", "", workspaces.Grant{})
	var refused *pkga2a.AgentNotPermittedError
	require.ErrorAs(t, err, &refused)
	require.Equal(t, pkga2a.AgentNotPermittedError{Ref: "org-acme/billing", Name: "billing", Tenant: "organization acme", Admin: "the organization acme"}, *refused,
		"no display name another caller's roster listed: the refusal does not say the Agent exists")
	require.Empty(t, f.muster.Calls(), "nothing is started")

	_, err = client.StartSession(asUser(t.Context(), "bob"), "org-beta/billing", "req-1", "", workspaces.Grant{})
	require.NoError(t, err, "bob's own organization's Agent of the same name")
}

// The controller's refusal through agent-manager, an Agent the roster listed
// but whose access went away before the start, is the same refusal.
func TestClient_StartSession_MapsTheControllersRefusal(t *testing.T) {
	f := tenantsFake(t)
	f.createDenied = true
	client := f.serve(t, pkga2a.Config{})

	_, err := client.StartSession(asUser(t.Context(), "alice"), "org-acme/billing", "req-1", "", workspaces.Grant{})
	var refused *pkga2a.AgentNotPermittedError
	require.ErrorAs(t, err, &refused)
	require.Equal(t, "organization acme", refused.Tenant)
	require.Equal(t, "Billing", refused.DisplayName)
	require.ErrorContains(t, err, "not authorized", "the controller's reason is kept for the log")
	var starts int
	for _, call := range f.muster.Calls() {
		if call.Tool == startSessionTool {
			starts++
		}
	}
	require.Equal(t, 1, starts, "agent-manager was asked to start once")
}

// organizationNames is a fixed OrganizationNames: organization namespace to
// the organization's name, its parent namespace and, for the organization's
// public namespace, "public".
type organizationNames map[string][3]string

func (o organizationNames) Organization(namespace string) (string, string, bool) {
	org, ok := o[namespace]
	return org[0], org[1], ok
}

func (o organizationNames) Public(namespace string) bool { return o[namespace][2] == "public" }

func (o organizationNames) Shared(name string) bool {
	parents := map[string]bool{}
	for _, org := range o {
		if org[0] == name && org[2] != "public" {
			parents[org[1]] = true
		}
	}
	return len(parents) > 1
}

// knownOrganizations names the organization namespaces of organizationsFake:
// payments in org-acme and payments in org-beta, two organizations of one
// name, and acme, named like its parent's Giant Swarm organization.
var knownOrganizations = organizationNames{
	"agents-payments-x7k2p": {"payments", "org-acme"},
	"agents-payments-b3c4d": {"payments", "org-beta"},
	"agents-acme-q9w8e":     {"acme", "org-acme"},
}

// organizationsFake is a fake controller with alice permitted an Agent of
// the parent namespace org-acme, one of each of the organization namespaces
// agents-payments-x7k2p, agents-payments-b3c4d and agents-acme-q9w8e, and
// one of a plain namespace.
func organizationsFake(t *testing.T) *fakeKagent {
	t.Helper()
	f := newFakeKagent()
	f.agents = []*apiv1.Agent{
		inNamespace(agent(t, "billing", nil, "acme-template", "kagent", readyCondition(true, "Ready", "")), "org-acme"),
		inNamespace(agent(t, "ledger", nil, "payments-template", "kagent", readyCondition(true, "Ready", "")), "agents-payments-x7k2p"),
		inNamespace(agent(t, "ledger", nil, "payments-template", "kagent", readyCondition(true, "Ready", "")), "agents-payments-b3c4d"),
		inNamespace(agent(t, "billing", nil, "acme-template", "kagent", readyCondition(true, "Ready", "")), "agents-acme-q9w8e"),
		inNamespace(agent(t, "helper", nil, "other-template", "kagent", readyCondition(true, "Ready", "")), "other"),
	}
	f.permitted = map[string][]string{"Bearer alice": {"org-acme", "agents-payments-x7k2p", "agents-payments-b3c4d", "agents-acme-q9w8e", "other"}}
	return f
}

// An Agent of an organization namespace is labelled by its organization's
// name alone, never by the namespace; two organizations of one name add
// their parent without its org- prefix, so they never read the same. The
// parent namespace org-<name> and any other namespace keep their labels, and
// so does an organization namespace whose organization is not known. An
// organization named like the platform tenant adds its parent too.
func TestClient_ListAgents_NamesAnOrganizationNamespaceByItsOrganization(t *testing.T) {
	for _, tc := range []struct {
		name          string
		organizations pkga2a.OrganizationNames
		want          []string
	}{
		{"organizations known", knownOrganizations, []string{
			"org-acme/billing organization acme",
			"agents-payments-x7k2p/ledger payments, acme",
			"agents-payments-b3c4d/ledger payments, beta",
			"agents-acme-q9w8e/billing acme",
			"other/helper namespace other",
		}},
		{"name not shared", organizationNames{"agents-payments-x7k2p": {"payments", "org-acme"}, "agents-acme-q9w8e": {"acme", "org-acme"}}, []string{
			"org-acme/billing organization acme",
			"agents-payments-x7k2p/ledger payments",
			"agents-payments-b3c4d/ledger namespace agents-payments-b3c4d",
			"agents-acme-q9w8e/billing acme",
			"other/helper namespace other",
		}},
		{"parent not known", organizationNames{"agents-payments-x7k2p": {"payments", ""}, "agents-payments-b3c4d": {"payments", "beta"}}, []string{
			"org-acme/billing organization acme",
			"agents-payments-x7k2p/ledger payments",
			"agents-payments-b3c4d/ledger payments, beta",
			"agents-acme-q9w8e/billing namespace agents-acme-q9w8e",
			"other/helper namespace other",
		}},
		{"organization named like the platform", organizationNames{"agents-payments-x7k2p": {pkga2a.PlatformTenant, "org-acme"}}, []string{
			"org-acme/billing organization acme",
			"agents-payments-x7k2p/ledger platform, acme",
			"agents-payments-b3c4d/ledger namespace agents-payments-b3c4d",
			"agents-acme-q9w8e/billing namespace agents-acme-q9w8e",
			"other/helper namespace other",
		}},
		{"organization not known", organizationNames{}, []string{
			"org-acme/billing organization acme",
			"agents-payments-x7k2p/ledger namespace agents-payments-x7k2p",
			"agents-payments-b3c4d/ledger namespace agents-payments-b3c4d",
			"agents-acme-q9w8e/billing namespace agents-acme-q9w8e",
			"other/helper namespace other",
		}},
		{"no source", nil, []string{
			"org-acme/billing organization acme",
			"agents-payments-x7k2p/ledger namespace agents-payments-x7k2p",
			"agents-payments-b3c4d/ledger namespace agents-payments-b3c4d",
			"agents-acme-q9w8e/billing namespace agents-acme-q9w8e",
			"other/helper namespace other",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := organizationsFake(t).serve(t, pkga2a.Config{Organizations: tc.organizations})
			agents, err := client.ListAgents(asUser(t.Context(), "alice"))
			require.NoError(t, err)
			require.Equal(t, tc.want, refsOf(agents))
		})
	}
}

// An Agent of an organization's public namespace is named by its
// organization, as the organization's own Agent is, and is marked Public; the
// organization's own Agent of the same name is not.
func TestClient_ListAgents_MarksAPublicNamespacesAgentPublic(t *testing.T) {
	f := organizationsFake(t)
	f.agents = append(f.agents, inNamespace(agent(t, "billing", nil, "acme-template", "kagent", readyCondition(true, "Ready", "")), "public-agents-acme"))
	f.permitted["Bearer alice"] = append(f.permitted["Bearer alice"], "public-agents-acme")
	organizations := maps.Clone(knownOrganizations)
	organizations["public-agents-acme"] = [3]string{"acme", "", "public"}
	client := f.serve(t, pkga2a.Config{Organizations: organizations})

	agents, err := client.ListAgents(asUser(t.Context(), "alice"))
	require.NoError(t, err)
	type row struct {
		ref, tenant string
		public      bool
	}
	var billing []row
	for _, a := range agents {
		if a.Name == "billing" {
			billing = append(billing, row{a.Ref(), a.Tenant, a.Public})
		}
	}
	require.Equal(t, []row{
		{"org-acme/billing", "organization acme", false},
		{"agents-acme-q9w8e/billing", "acme", false},
		{"public-agents-acme/billing", "acme", true},
	}, billing)
}

// The refusal of an organization's Agent names it as the roster does, and
// sends the person to an admin of the organization.
func TestClient_StartSession_RefusesAnOrganizationsAgentByItsName(t *testing.T) {
	client := organizationsFake(t).serve(t, pkga2a.Config{Organizations: knownOrganizations})

	for ref, want := range map[string]pkga2a.AgentNotPermittedError{
		"agents-acme-q9w8e/billing":    {Ref: "agents-acme-q9w8e/billing", Name: "billing", Tenant: "acme", Admin: "the organization acme"},
		"agents-payments-b3c4d/ledger": {Ref: "agents-payments-b3c4d/ledger", Name: "ledger", Tenant: "payments, beta", Admin: "the organization payments (beta)"},
		"other/helper":                 {Ref: "other/helper", Name: "helper", Tenant: "namespace other", Admin: "the namespace other"},
	} {
		_, err := client.StartSession(asUser(t.Context(), "bob"), ref, "req-1", "", workspaces.Grant{})
		var refused *pkga2a.AgentNotPermittedError
		require.ErrorAs(t, err, &refused, ref)
		require.Equal(t, want, *refused, ref)
	}
}

// How an Agent looks is the one thing kept between calls: it labels a reply
// where no caller is at hand, and says nothing of who may use the Agent.
func TestClient_CardIdentity_WithoutACaller(t *testing.T) {
	f := tenantsFake(t)
	client := f.serve(t, pkga2a.Config{FallbackIconURLTemplate: "https://avatars.example/{agent}.png"})

	username, icon := client.CardIdentity(t.Context(), "org-acme/billing")
	require.Empty(t, username, "nothing is known before any roster")
	require.Equal(t, "https://avatars.example/billing.png", icon)

	_, err := client.ListAgents(asUser(t.Context(), "alice"))
	require.NoError(t, err)
	username, _ = client.CardIdentity(t.Context(), "org-acme/billing")
	require.Equal(t, "Billing", username)
	require.Equal(t, 1, f.callCount("ListAgents"), "a known look asks nothing")

	_, err = client.ListAgents(t.Context())
	require.ErrorIs(t, err, pkga2a.ErrNoIdentity, "the look is no roster")
	_, _, err = client.CardInfo(asUser(t.Context(), "bob"), "org-acme/billing")
	require.ErrorIs(t, err, pkga2a.ErrAgentNotPermitted, "nor any access")
}

func TestClient_AgentModel(t *testing.T) {
	f := readyFake(t)
	f.modelConfigs["default-model-config"] = map[string]any{"model": "claude-sonnet-4-6", "provider": "Anthropic"}
	client := f.serve(t, pkga2a.Config{})
	ctx := asUser(t.Context(), userToken)

	model, provider, err := client.AgentModel(ctx, "kagent/sre-agent")
	require.NoError(t, err)
	require.Equal(t, "claude-sonnet-4-6", model)
	require.Equal(t, "Anthropic", provider)
	require.Equal(t, []string{"Bearer " + userToken}, f.lastMD("GetModelConfig").Get("authorization"))

	_, _, err = client.AgentModel(ctx, "nobody")
	require.ErrorIs(t, err, pkga2a.ErrAgentNotPermitted)
}

// Every Session starts through agent-manager's start_session, called through
// muster as the person: the controller's create runs under the person's token,
// with the thread's request id and name, and nothing else of the gateway's.
func TestClient_StartSession_ThroughAgentManagerIdempotentPerRequestID(t *testing.T) {
	f := readyFake(t)
	client := f.serve(t, pkga2a.Config{})
	ctx := asUser(t.Context(), userToken)
	requestID := "1d2c7a1e5e1a4b7b8c9d0e1f2a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d"

	first, err := client.StartSession(ctx, "sre-agent", requestID, "restart the kong pods on gazelle", workspaces.Grant{})
	require.NoError(t, err)
	require.True(t, first.Ready())
	again, err := client.StartSession(ctx, "sre-agent", requestID, "restart the kong pods on gazelle", workspaces.Grant{})
	require.NoError(t, err)
	require.Equal(t, first.ID, again.ID, "a retried start returns the same session")

	calls := f.muster.Calls()
	require.Len(t, calls, 2, "one start_session per start, no other muster call")
	require.Equal(t, "x_agent-manager_start_session", calls[0].Tool)
	require.Equal(t, "Bearer "+userToken, calls[0].Bearer, "start_session runs as the person behind the turn")
	require.Equal(t, map[string]any{
		"namespace":   "kagent",
		"name":        "sre-agent",
		"requestId":   requestID,
		"sessionName": "restart the kong pods on gazelle",
		"noWorkspace": true,
	}, calls[0].Args, "the agent, the request id, the name and no workspace; no message: the gateway sends the turn itself")
	require.Len(t, f.created, 2, "agent-manager's create at the controller, once per start")
	require.Equal(t, "Bearer "+userToken, f.sessions[first.ID].GetCreator(), "the session is the person's")

	// A different creator with the same request id is a different conversation.
	other, err := client.StartSession(asUser(t.Context(), "someone-else"), "sre-agent", requestID, "", workspaces.Grant{})
	require.NoError(t, err)
	require.NotEqual(t, first.ID, other.ID)
	_, named := f.muster.Calls()[2].Args["sessionName"]
	require.False(t, named, "an unnamed conversation sends no sessionName")
}

func TestClient_StartSession_WaitsForReady(t *testing.T) {
	f := readyFake(t)
	f.createState = apiv1.RuntimeState_RUNTIME_STATE_CREATING
	client := f.serve(t, pkga2a.Config{})

	session, err := client.StartSession(asUser(t.Context(), userToken), "sre-agent", "req-1", "", workspaces.Grant{})
	require.NoError(t, err)
	require.True(t, session.Ready())
	require.GreaterOrEqual(t, f.callCount("GetSession"), 1, "a CREATING session is polled until READY")
}

// A name agent-manager will not take costs the name, never the conversation:
// the refused start reserved nothing, so the same request id goes again
// unnamed, naming the Agent as the refused start did. The person's
// organizations are asked for once for each start, not for each attempt, and
// again for the next start: nothing of the lookup is kept between starts.
func TestClient_StartSession_FallsBackWhenTheNameIsRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		fake   func(*testing.T) *fakeKagent
		user   string
		agent  string
		target map[string]any // how start_session names the Agent
		tools  []string       // the muster calls of a refused start, its retry and the next start
	}{
		"the platform's agent": {
			fake: readyFake, user: userToken, agent: "sre-agent",
			target: map[string]any{"namespace": "kagent", "name": "sre-agent"},
			tools:  []string{startSessionTool, startSessionTool, startSessionTool},
		},
		"an organization's agent": {
			fake: func(t *testing.T) *fakeKagent {
				f := organizationsFake(t)
				f.organizations = map[string]string{"acme": "agents-acme-q9w8e"}
				return f
			},
			user: "alice", agent: "agents-acme-q9w8e/billing",
			target: map[string]any{"organization": "acme", "name": "billing"},
			tools:  []string{listOrganizationsTool, startSessionTool, startSessionTool, listOrganizationsTool, startSessionTool},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := tc.fake(t)
			client := f.serve(t, pkga2a.Config{})
			ctx := asUser(t.Context(), tc.user)
			tooLong := strings.Repeat("x", 201)

			session, err := client.StartSession(ctx, tc.agent, "req-1", tooLong, workspaces.Grant{})
			require.NoError(t, err)
			require.True(t, session.Ready())
			_, err = client.StartSession(ctx, tc.agent, "req-2", "", workspaces.Grant{})
			require.NoError(t, err)

			calls := f.muster.Calls()
			tools := make([]string, len(calls))
			for i, call := range calls {
				tools[i] = call.Tool
			}
			require.Equal(t, tc.tools, tools)
			first := slices.Index(tools, startSessionTool)
			want := map[string]any{"requestId": "req-1", "noWorkspace": true}
			maps.Copy(want, tc.target)
			require.Equal(t, want, calls[first+1].Args, "the retry reuses the request id, so no second conversation, and names the Agent as the refused start did")
			want["sessionName"] = tooLong
			require.Equal(t, want, calls[first].Args)
			require.Len(t, f.created, 2, "one Session for each start")
		})
	}
}

// agent-manager refuses a start as invalid when muster refuses the bind of the
// Session's sandbox to the person as invalid, after it deleted the Session the
// start created. The start's unnamed retry then meets that Session's request
// id, so the start ends with the bind's refusal, which names the cause, and
// with its request id spent: never as the request id of a deleted Session,
// which would have the conversation start again into the same refusal.
func TestClient_StartSession_ABindRefusedAsInvalidEndsWithItsCause(t *testing.T) {
	const cause = "'s sandbox to you in muster failed, so the session was not started: muster: invalid request: the actor token is malformed"
	f := readyFake(t)
	f.bindRefusal = "invalid_request: binding session %s" + cause
	client := f.serve(t, pkga2a.Config{})

	_, err := client.StartSession(asUser(t.Context(), userToken), "sre-agent", "req-1", "what failed on prod?", workspaces.Grant{})
	require.Len(t, f.deleted, 1, "agent-manager deleted the Session the start created")
	var refused *pkga2a.StartRefusedError
	require.ErrorAs(t, err, &refused)
	require.Equal(t, "binding session "+f.deleted[0]+cause, refused.Reason)
	require.NotErrorIs(t, err, pkga2a.ErrRequestOfDeletedSession)
	require.ErrorIs(t, err, pkga2a.ErrRequestSpent, "the request id belongs to the deleted Session")
	calls := f.muster.Calls()
	require.Len(t, calls, 2, "the start and its unnamed retry")
	_, named := calls[1].Args["sessionName"]
	require.False(t, named)
}

func TestClient_StartSession_RefusesAnUnavailableAgent(t *testing.T) {
	f := readyFake(t)
	f.agents = append(f.agents,
		agent(t, "compiling", nil, "sre-template", "kagent", readyCondition(false, "Preparing", "not yet")),
		agent(t, "racy", nil, "sre-template", "kagent", readyCondition(true, "Ready", "")),
	)
	client := f.serve(t, pkga2a.Config{})
	ctx := asUser(t.Context(), userToken)

	_, err := client.StartSession(ctx, "compiling", "req-1", "", workspaces.Grant{})
	require.ErrorIs(t, err, pkga2a.ErrAgentUnavailable)
	require.Empty(t, f.muster.Calls(), "an Agent that is not ready is refused before agent-manager is asked")

	_, err = client.StartSession(ctx, "nobody", "req-1", "", workspaces.Grant{})
	require.ErrorIs(t, err, pkga2a.ErrAgentNotPermitted)

	// The controller's own refusal through agent-manager (the revision went
	// away between the roster read and the start) maps the same way, with the
	// controller's sentence as the reason and the ref as selected.
	_, err = client.StartSession(ctx, "racy", "req-2", "", workspaces.Grant{})
	require.ErrorIs(t, err, pkga2a.ErrAgentUnavailable)
	var unavailable *pkga2a.AgentUnavailableError
	require.ErrorAs(t, err, &unavailable)
	require.Equal(t, "racy", unavailable.Ref)
	require.Equal(t, "Agent has no successful revision", unavailable.Reason)
}

// A caller without a token is refused before anything is asked: the channel's
// sign-in prompt, as before.
func TestClient_StartSession_RefusesWithoutIdentity(t *testing.T) {
	f := readyFake(t)
	client := f.serve(t, pkga2a.Config{})
	ctx := pkga2a.WithAgentRef(t.Context(), "sre-agent")

	_, err := client.StartSession(ctx, "sre-agent", "req-1", "", workspaces.Grant{})
	require.ErrorIs(t, err, pkga2a.ErrNoIdentity)
	require.Empty(t, f.muster.Calls())
}

func TestClient_GetAndDeleteSession(t *testing.T) {
	f := readyFake(t)
	client := f.serve(t, pkga2a.Config{})
	ctx := asUser(t.Context(), userToken)

	session, err := client.GetSession(ctx, sessionID)
	require.NoError(t, err)
	require.Equal(t, sessionID, session.ID)
	require.True(t, session.Ready())

	require.NoError(t, client.RevertSession(ctx, sessionID))
	require.Equal(t, 1, f.callCount("RevertSession"))

	require.NoError(t, client.DeleteSession(ctx, sessionID))
	require.Equal(t, []string{sessionID}, f.deleted)
	_, err = client.GetSession(ctx, sessionID)
	require.ErrorIs(t, err, pkga2a.ErrSessionNotFound)
	require.True(t, pkga2a.IsNotFound(err))
	require.NoError(t, client.DeleteSession(ctx, sessionID), "a missing session is gone either way")
}

func TestClient_GetSessionBeingDeletedIsNotFound(t *testing.T) {
	f := readyFake(t)
	client := f.serve(t, pkga2a.Config{})
	ctx := asUser(t.Context(), userToken)
	f.mu.Lock()
	f.sessions[sessionID].State = apiv1.RuntimeState_RUNTIME_STATE_DELETING
	f.mu.Unlock()

	_, err := client.GetSession(ctx, sessionID)
	require.True(t, pkga2a.IsNotFound(err), "got %v", err)
}

func TestClient_CreateAndRevokeShare(t *testing.T) {
	f := readyFake(t)
	client := f.serve(t, pkga2a.Config{})
	ctx := asUser(t.Context(), userToken)

	share, err := client.CreateShare(ctx, sessionID, 0)
	require.NoError(t, err)
	require.NotEmpty(t, share.ID)
	require.NotEmpty(t, share.Token)
	require.Nil(t, f.sharedTTL[0], "no ttl asks for a share that never expires")
	require.True(t, share.ExpiresAt.IsZero())
	require.Equal(t, []apiv1.SessionSharePermission{apiv1.SessionSharePermission_SESSION_SHARE_PERMISSION_READ_WRITE}, f.sharedAs,
		"a collaborator sends and cancels turns, which a read-only share refuses")
	require.Equal(t, []string{"Bearer " + userToken}, f.lastMD("CreateSessionShare").Get("authorization"))

	_, err = client.CreateShare(asUser(t.Context(), "someone-else"), sessionID, 0)
	require.ErrorIs(t, err, pkga2a.ErrSessionNotFound, "only the session's creator may share it")

	require.NoError(t, client.RevokeShare(ctx, share.ID))
	require.Equal(t, []string{share.ID}, f.revoked)
	require.NoError(t, client.RevokeShare(ctx, share.ID), "a share already gone is revoked either way")
}

func TestClient_CreateShare_AsksForAnExpiry(t *testing.T) {
	f := readyFake(t)
	client := f.serve(t, pkga2a.Config{})
	before := time.Now()

	share, err := client.CreateShare(asUser(t.Context(), userToken), sessionID, time.Hour)
	require.NoError(t, err)
	require.Equal(t, time.Hour, f.sharedTTL[0].AsDuration())
	require.WithinRange(t, share.ExpiresAt, before.Add(time.Hour), time.Now().Add(time.Hour), "the controller's expiry is handed back")
}

// The controller's refusal to share a session reaches the caller as a
// ShareRefusedError carrying the controller's own text; a session the caller
// did not create stays ErrSessionNotFound.
func TestClient_CreateShare_RefusedByTheController(t *testing.T) {
	const reason = "This Session cannot be shared: its agent runs code from each turn. Ask the others to start a Session of their own."
	f := readyFake(t)
	f.shareRefusal = reason
	client := f.serve(t, pkga2a.Config{})

	_, err := client.CreateShare(asUser(t.Context(), userToken), sessionID, time.Hour)
	got, refused := pkga2a.ShareRefusal(err)
	require.True(t, refused, "got %v", err)
	require.Equal(t, reason, got)
	require.False(t, pkga2a.IsNotFound(err))

	_, err = client.CreateShare(asUser(t.Context(), "collaborator-jwt"), sessionID, time.Hour)
	require.True(t, pkga2a.IsNotFound(err), "got %v", err)
	_, refused = pkga2a.ShareRefusal(err)
	require.False(t, refused)
}

// A share token in the context rides on every call as x-share-token, next to
// the caller's own bearer, and is what lets a caller other than the session's
// creator reach it; without one no such entry is sent.
func TestClient_ShareTokenRidesEveryCall(t *testing.T) {
	f := readyFake(t)
	f.tasks["task-1"] = &a2apkg.Task{ID: "task-1", ContextID: sessionID, Status: a2apkg.TaskStatus{State: a2apkg.TaskStateWorking}}
	f.events = []a2apkg.Event{&a2apkg.Task{ID: "task-1", ContextID: sessionID, Status: a2apkg.TaskStatus{State: a2apkg.TaskStateCompleted}}}
	client := f.serve(t, pkga2a.Config{})

	plain := asUser(t.Context(), userToken)
	for _, err := range client.Stream(plain, sessionID, a2apkg.NewMessage(a2apkg.MessageRoleUser, a2apkg.NewTextPart("hi"))) {
		require.NoError(t, err)
	}
	require.Empty(t, f.lastMD("SendStreamingMessage").Get(pkga2a.ShareTokenHeader))

	share, err := client.CreateShare(plain, sessionID, 0)
	require.NoError(t, err)
	shared := pkga2a.WithShareToken(asUser(t.Context(), "collaborator-jwt"), share.Token)
	for _, err := range client.Stream(shared, sessionID, a2apkg.NewMessage(a2apkg.MessageRoleUser, a2apkg.NewTextPart("hi"))) {
		require.NoError(t, err)
	}
	_, err = client.GetTask(shared, "task-1")
	require.NoError(t, err)
	_, err = client.CancelTask(shared, "task-1")
	require.NoError(t, err)
	_, err = client.GetSession(shared, sessionID)
	require.NoError(t, err)

	for _, method := range []string{"SendStreamingMessage", "GetTask", "CancelTask", "GetSession"} {
		md := f.lastMD(method)
		require.Equal(t, []string{"Bearer collaborator-jwt"}, md.Get("authorization"), method)
		require.Equal(t, []string{share.Token}, md.Get(pkga2a.ShareTokenHeader), method)
	}

	// Without the share the collaborator's own token reaches nothing.
	_, err = client.GetSession(asUser(t.Context(), "collaborator-jwt"), sessionID)
	require.ErrorIs(t, err, pkga2a.ErrSessionNotFound)
}

func TestAttachAndParseHITL_RoundTrip(t *testing.T) {
	msg := a2apkg.NewMessage(a2apkg.MessageRoleUser, a2apkg.NewTextPart("approve"))
	require.NoError(t, pkga2a.AttachHITL(msg, pkga2a.ToolApprovalResponse{
		Type:      pkga2a.HITLTypeToolApprovalResponse,
		Approvals: []pkga2a.ToolApproval{{ID: "approval-1", Approved: true}},
	}))
	require.Equal(t, []string{pkga2a.HITLExtensionURI}, msg.Extensions)
	payload, ok := msg.Metadata[pkga2a.HITLExtensionURI].(map[string]any)
	require.True(t, ok)
	require.Equal(t, pkga2a.HITLTypeToolApprovalResponse, payload["type"])

	// A response is not a request.
	request, err := pkga2a.ParseHITLRequest(msg)
	require.NoError(t, err)
	require.Nil(t, request)

	ask := a2apkg.NewMessage(a2apkg.MessageRoleAgent, a2apkg.NewTextPart("Which one?"))
	require.NoError(t, pkga2a.AttachHITL(ask, pkga2a.AskUserRequest{Type: pkga2a.HITLTypeAskUserRequest, ID: "q-1", Questions: []pkga2a.HITLQuestion{{Question: "Which one?", Choices: []string{"a", "b"}}}}))
	request, err = pkga2a.ParseHITLRequest(ask)
	require.NoError(t, err)
	require.NotNil(t, request.AskUser)
	require.Equal(t, "q-1", request.AskUser.ResponseID())

	nested := a2apkg.NewMessage(a2apkg.MessageRoleAgent, a2apkg.NewTextPart("child asks"))
	require.NoError(t, pkga2a.AttachHITL(nested, pkga2a.AskUserRequest{Type: pkga2a.HITLTypeAskUserRequest, ID: "parent-1",
		Nested: &pkga2a.NestedHITLRequest{SubagentName: "child", TaskID: "ct", Tools: []pkga2a.HITLTool{{ID: "child-q-1", Name: "ask_user"}}}}))
	request, err = pkga2a.ParseHITLRequest(nested)
	require.NoError(t, err)
	require.Equal(t, "child-q-1", request.AskUser.ResponseID(), "a propagated question is answered under the child's id")
}

func TestParseHITLRequest_URLElicitation(t *testing.T) {
	elicitation := pkga2a.URLElicitationRequest{
		Type: pkga2a.HITLTypeURLElicitationRequest, ID: "sign-in-1", Server: "github",
		Message: "Sign in to github", URL: "https://gateway.example/oauth/proxy/start?s=1", ElicitationID: "e1",
	}
	msg := a2apkg.NewMessage(a2apkg.MessageRoleAgent, a2apkg.NewTextPart("Sign in to github"))
	require.NoError(t, pkga2a.AttachHITL(msg, elicitation))
	request, err := pkga2a.ParseHITLRequest(msg)
	require.NoError(t, err)
	require.Equal(t, &elicitation, request.URLElicitation)

	for name, broken := range map[string]pkga2a.URLElicitationRequest{
		"no id":          {Type: pkga2a.HITLTypeURLElicitationRequest, URL: elicitation.URL},
		"no URL":         {Type: pkga2a.HITLTypeURLElicitationRequest, ID: "sign-in-1"},
		"a relative URL": {Type: pkga2a.HITLTypeURLElicitationRequest, ID: "sign-in-1", URL: "/oauth/start"},
		"another scheme": {Type: pkga2a.HITLTypeURLElicitationRequest, ID: "sign-in-1", URL: "javascript:alert(1)"},
	} {
		t.Run(name, func(t *testing.T) {
			msg := a2apkg.NewMessage(a2apkg.MessageRoleAgent)
			require.NoError(t, pkga2a.AttachHITL(msg, broken))
			_, err := pkga2a.ParseHITLRequest(msg)
			require.Error(t, err)
		})
	}
}

// Subscribe resubscribes to a task of the session: the controller serves a
// task that has quiesced whole, as the only event, and the call names the
// same tenant and caller identity as every other A2A call.
func TestClient_Subscribe_ServesAQuiescentTaskWhole(t *testing.T) {
	f := readyFake(t)
	f.tasks["task-1"] = &a2apkg.Task{
		ID: "task-1", ContextID: sessionID,
		Status:    a2apkg.TaskStatus{State: a2apkg.TaskStateCompleted},
		Artifacts: []*a2apkg.Artifact{{ID: "a1", Parts: a2apkg.ContentParts{a2apkg.NewTextPart("done")}}},
	}
	client := f.serve(t, pkga2a.Config{})
	ctx := asUser(t.Context(), userToken)

	var events []a2apkg.Event
	for event, err := range client.Subscribe(ctx, "task-1") {
		require.NoError(t, err)
		events = append(events, event)
	}
	require.Len(t, events, 1)
	task, ok := events[0].(*a2apkg.Task)
	require.True(t, ok, "a quiescent task arrives whole")
	require.Equal(t, a2apkg.TaskStateCompleted, task.Status.State)
	require.Len(t, task.Artifacts, 1)
	require.Equal(t, "done", task.Artifacts[0].Parts[0].Text(), "the artifacts survive the proto round trip")
	require.Equal(t, []string{sreTenant}, f.tenants)
	require.Equal(t, []string{"Bearer " + userToken}, f.lastMD("SubscribeToTask").Get("authorization"))

	for _, err := range client.Subscribe(ctx, "no-such-task") {
		require.ErrorIs(t, err, a2apkg.ErrTaskNotFound)
	}
}

// A collaborator's turn runs as the collaborator through the share, and the
// controller reviews them against the Agent: the share opens the session,
// never the Agent the owner may use and they may not.
func TestClient_Stream_RefusesACollaboratorWithoutTheAgent(t *testing.T) {
	f := readyFake(t)
	f.events = []a2apkg.Event{&a2apkg.Task{ID: "task-1", ContextID: sessionID, Status: a2apkg.TaskStatus{State: a2apkg.TaskStateCompleted}}}
	f.permitted = map[string][]string{"Bearer " + userToken: {"kagent"}, "Bearer colleague": {"kagent"}}
	client := f.serve(t, pkga2a.Config{})
	share, err := client.CreateShare(asUser(t.Context(), userToken), sessionID, 0)
	require.NoError(t, err)

	for _, err := range client.Stream(pkga2a.WithShareToken(asUser(t.Context(), "outsider"), share.Token), sessionID, a2apkg.NewMessage(a2apkg.MessageRoleUser)) {
		var refused *pkga2a.AgentNotPermittedError
		require.ErrorAs(t, err, &refused)
		require.Equal(t, "sre-agent", refused.Name)
		require.Equal(t, pkga2a.PlatformTenant, refused.Tenant)
	}
	require.Empty(t, f.sent, "no turn reached the agent")

	for _, err := range client.Stream(pkga2a.WithShareToken(asUser(t.Context(), "colleague"), share.Token), sessionID, a2apkg.NewMessage(a2apkg.MessageRoleUser)) {
		require.NoError(t, err, "a collaborator who may use the Agent is served")
	}
	require.Len(t, f.sent, 1)
}

func TestClientStreamPassesRequestMetadataAndRequestedExtensions(t *testing.T) {
	const requested = "https://example.com/extensions/other/v1"
	fake := readyFake(t)
	client := fake.serve(t, pkga2a.Config{})
	ctx, callContext := a2asrv.NewCallContext(asUser(t.Context(), userToken), a2asrv.NewServiceParams(map[string][]string{a2apkg.SvcParamExtensions: {requested}}))
	values := map[string]any{"com.example/session": "ref-1", "plain": "y", "options": map[string]any{"any field": true}}
	ctx, _, err := a2aext.NewServerPropagator(&a2aext.ServerPropagatorConfig{
		MetadataPredicate: func(context.Context, string) bool { return true },
		HeaderPredicate:   func(_ context.Context, key string) bool { return strings.EqualFold(key, a2apkg.SvcParamExtensions) },
	}).Before(ctx, callContext, &a2asrv.Request{Payload: &a2apkg.SendMessageRequest{Message: a2apkg.NewMessage(a2apkg.MessageRoleUser), Metadata: values}})
	require.NoError(t, err)
	for _, err := range client.StreamWithConfig(ctx, sessionID, a2apkg.NewMessage(a2apkg.MessageRoleUser, a2apkg.NewTextPart("ping")), nil) {
		require.NoError(t, err)
	}
	require.Equal(t, values, fake.requestMetadata)
	require.Equal(t, []string{pkga2a.HITLExtensionURI, pkga2a.UsageExtensionURI, requested}, fake.requestExtensions, "the caller's extensions are requested next to the gateway's")
	for _, err := range client.StreamWithConfig(asUser(t.Context(), userToken), sessionID, a2apkg.NewMessage(a2apkg.MessageRoleUser, a2apkg.NewTextPart("ping")), nil) {
		require.NoError(t, err)
	}
	require.Empty(t, fake.requestMetadata)
	require.Equal(t, []string{pkga2a.HITLExtensionURI, pkga2a.UsageExtensionURI}, fake.requestExtensions, "a call without a caller requests the gateway's extensions alone")
	for _, err := range client.StreamWithConfig(pkga2a.WithClientExtensions(ctx), sessionID, a2apkg.NewMessage(a2apkg.MessageRoleUser, a2apkg.NewTextPart("ping")), nil) {
		require.NoError(t, err)
	}
	require.Equal(t, []string{requested}, fake.requestExtensions, "an A2A client's call requests its own extensions only")
}

// ListTasks asks the controller as the caller, for the Agent the context
// names, with the caller's filters and page.
func TestClient_ListTasksAsksForTheAgentsTasksAsTheCaller(t *testing.T) {
	f := readyFake(t)
	f.tasks["task-1"] = &a2apkg.Task{ID: "task-1", ContextID: sessionID, Status: a2apkg.TaskStatus{State: a2apkg.TaskStateCompleted}}
	client := f.serve(t, pkga2a.Config{})

	listed, err := client.ListTasks(asUser(t.Context(), userToken), &a2apkg.ListTasksRequest{Tenant: "acme/sre-agent", ContextID: sessionID, PageSize: 10, PageToken: "next"})
	require.NoError(t, err)
	require.Len(t, listed.Tasks, 1)
	require.Equal(t, a2apkg.TaskID("task-1"), listed.Tasks[0].ID)
	require.Equal(t, sreTenant, f.listRequest.GetTenant(), "the Agent is the tenant, not the caller's address")
	require.Equal(t, sessionID, f.listRequest.GetContextId())
	require.EqualValues(t, 10, f.listRequest.GetPageSize())
	require.Equal(t, "next", f.listRequest.GetPageToken())
	require.Equal(t, []string{"Bearer " + userToken}, f.lastMD("ListTasks").Get("authorization"))

	_, err = client.ListTasks(asUser(t.Context(), "stranger-jwt"), &a2apkg.ListTasksRequest{ContextID: sessionID})
	require.Error(t, err, "another caller's context is refused by the controller")
}
