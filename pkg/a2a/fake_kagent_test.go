package a2a_test

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	a2apkg "github.com/a2aproject/a2a-go/v2/a2a"
	a2apb "github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"github.com/a2aproject/a2a-go/v2/a2apb/v1/pbconv"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	pkga2a "github.com/giantswarm/klaus-gateway/pkg/a2a"
	apiv1 "github.com/giantswarm/klaus-gateway/pkg/kagent/gen/kagent/api/v1"
	"github.com/giantswarm/klaus-gateway/pkg/muster/mustertest"
)

// fakeKagent is an in-process kagent API v2 controller: the A2A v1 service
// and the Agent, AgentTemplate, Harness, Session and Model services, served over gRPC
// on a bufconn. It records the metadata of every call so tests can assert the
// wire contract, and implements the controller's idempotent create, its
// tenant and context-id routing, its one-active-task refusal and its error
// shapes.
type fakeKagent struct {
	a2apb.UnimplementedA2AServiceServer
	apiv1.UnimplementedAgentServiceServer
	apiv1.UnimplementedAgentTemplateServiceServer
	apiv1.UnimplementedSessionServiceServer
	apiv1.UnimplementedModelServiceServer

	mu sync.Mutex

	agents       []*apiv1.Agent
	templates    []*apiv1.AgentTemplate
	modelConfigs map[string]map[string]any // name -> spec
	sessions     map[string]*apiv1.Session
	byRequest    map[string]string // creator|request_id -> session id
	tasks        map[string]*a2apkg.Task
	cards        map[string]*a2apkg.AgentCard // tenant -> the Agent's card
	events       []a2apkg.Event               // played back by SendStreamingMessage
	// requestMetadata and requestExtensions are the metadata and the
	// a2a-extensions values of the last SendStreamingMessage.
	requestMetadata   map[string]any
	requestExtensions []string
	sendRequest       *a2apb.SendMessageRequest
	taskRequest       *a2apb.GetTaskRequest
	listRequest       *a2apb.ListTasksRequest
	busy              bool // refuse a new task: one is active
	pageLimit         int  // the most items one roster page holds; 0 for the request's limit
	// shareRefusal, when set, is the controller's refusal to share any
	// session, answered to its creator as FailedPrecondition.
	shareRefusal string
	refuse       error // returned by SendStreamingMessage and SubscribeToTask
	// refuseSends are returned by the next sends, one each, before refuse.
	refuseSends []error
	createState apiv1.RuntimeState
	// permitted, when set, is the controller's RBAC answer: per caller (the
	// authorization metadata, "Bearer <token>"), the namespaces whose Agents
	// they may list and use. A caller it does not name may use none. Unset,
	// every caller may use every namespace.
	permitted map[string][]string
	// createDenied refuses every Session create with PermissionDenied: access
	// revoked between the roster read and the start.
	createDenied bool
	// organizations are the organizations the fake agent-manager's
	// list_organizations lists and its start_session takes by name,
	// organization name -> namespace. Unset, list_organizations is not behind
	// muster, so only an Agent of kagent starts.
	organizations map[string]string
	// bindRefusal, when set, is the fake agent-manager's answer to every
	// start whose Session the controller created: muster refused the bind of
	// its sandbox to the person, so agent-manager deletes the Session again
	// and refuses the start. %s is the Session's id.
	bindRefusal string

	serverOpts []grpc.ServerOption // the controller's gRPC options (size limits)
	clientOpts []grpc.DialOption   // the client connection's extra options

	calls     map[string][]metadata.MD // method -> incoming metadata per call
	sent      []*a2apkg.Message
	tenants   []string // the tenant of every A2A call, in order
	created   []*apiv1.CreateSessionRequest
	muster    *mustertest.Server // the fake agent-manager behind muster (agentManager)
	canceled  []string
	deleted   []string
	shares    map[string]string // share id -> session id
	tokens    map[string]string // share token -> session id
	sharedAs  []apiv1.SessionSharePermission
	sharedTTL []*durationpb.Duration
	revoked   []string
}

func newFakeKagent() *fakeKagent {
	return &fakeKagent{
		modelConfigs: map[string]map[string]any{},
		sessions:     map[string]*apiv1.Session{},
		byRequest:    map[string]string{},
		tasks:        map[string]*a2apkg.Task{},
		shares:       map[string]string{},
		tokens:       map[string]string{},
		calls:        map[string][]metadata.MD{},
		createState:  apiv1.RuntimeState_RUNTIME_STATE_READY,
	}
}

// serve starts the fake on a bufconn and returns a client dialled to it.
func (f *fakeKagent) serve(t *testing.T, cfg pkga2a.Config) *pkga2a.Client {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	f.serveOn(t, lis)

	// The stats handler is the one Dial installs: the wire the tests assert is
	// the wire an installation sees, trace context included.
	conn, err := grpc.NewClient("passthrough:///bufnet", append([]grpc.DialOption{
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithStatsHandler(otelgrpc.NewClientHandler()),
	}, f.clientOpts...)...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	if cfg.Target == "" {
		cfg.Target = "grpc://bufnet:8080"
	}
	if cfg.Namespace == "" {
		cfg.Namespace = "kagent"
	}
	if cfg.Starter == nil {
		cfg.Starter = f.agentManager(t)
	}
	client, err := pkga2a.NewClient(conn, cfg)
	require.NoError(t, err)
	return client
}

// serveOn serves the fake's services on lis until the test ends.
func (f *fakeKagent) serveOn(t *testing.T, lis net.Listener) {
	t.Helper()
	srv := grpc.NewServer(f.serverOpts...)
	a2apb.RegisterA2AServiceServer(srv, f)
	apiv1.RegisterAgentServiceServer(srv, f)
	apiv1.RegisterAgentTemplateServiceServer(srv, f)
	apiv1.RegisterSessionServiceServer(srv, f)
	apiv1.RegisterModelServiceServer(srv, f)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
}

func (f *fakeKagent) record(ctx context.Context, method string) {
	md, _ := metadata.FromIncomingContext(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[method] = append(f.calls[method], md)
}

// lastMD returns the metadata of the last call of method.
func (f *fakeKagent) lastMD(method string) metadata.MD {
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := f.calls[method]
	if len(calls) == 0 {
		return nil
	}
	return calls[len(calls)-1]
}

func (f *fakeKagent) callCount(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls[method])
}

// creator mirrors the controller: the caller is whoever the bearer says.
func creator(ctx context.Context) (string, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	auth := md.Get("authorization")
	if len(auth) != 1 || auth[0] == "" {
		return "", status.Error(codes.Unauthenticated, "invalid credentials")
	}
	return auth[0], nil
}

// permits mirrors the controller's authorizer: whether the caller of ctx may
// list and use the Agents of namespace. The caller holds f.mu.
func (f *fakeKagent) permits(ctx context.Context, namespace string) bool {
	if f.permitted == nil {
		return true
	}
	who, err := creator(ctx)
	if err != nil {
		return false
	}
	for _, ns := range f.permitted[who] {
		if ns == namespace {
			return true
		}
	}
	return false
}

// listed mirrors a collection read: the namespace a request names, or every
// namespace when it names none, narrowed to the ones the caller may list.
func (f *fakeKagent) listed(ctx context.Context, requested, namespace string) bool {
	return (requested == "" || requested == namespace) && f.permits(ctx, namespace)
}

// reaches mirrors the controller's ownership check: a session is reachable
// by its creator, and by anyone presenting one of its share tokens. The
// caller holds f.mu.
func (f *fakeKagent) reaches(ctx context.Context, session *apiv1.Session) bool {
	who, err := creator(ctx)
	if err != nil {
		return false
	}
	if session.GetCreator() == who {
		return true
	}
	for _, token := range metadata.ValueFromIncomingContext(ctx, pkga2a.ShareTokenHeader) {
		if f.tokens[token] == session.GetId() {
			return true
		}
	}
	return false
}

// routedSession mirrors the A2A gateway's routing: the tenant names the
// Agent, the message's context id (or its task) the session, which must be
// the Agent's and READY.
func (f *fakeKagent) routedSession(ctx context.Context, tenant, contextID, taskID string) (*apiv1.Session, error) {
	if _, err := creator(ctx); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tenants = append(f.tenants, tenant)
	namespace, name, ok := strings.Cut(tenant, "/")
	if !ok || namespace == "" || name == "" {
		return nil, invalidRequest("Agent tenant must be namespace/name")
	}
	if contextID == "" && taskID != "" {
		task, ok := f.tasks[taskID]
		if !ok {
			return nil, status.Error(codes.NotFound, "task not found")
		}
		contextID = string(task.ContextID)
	}
	// A conversation the controller does not have, or hides from the caller,
	// is A2A's not-found, as kagent answers it.
	session, ok := f.sessions[contextID]
	if !ok || !f.reaches(ctx, session) {
		return nil, protocolError(codes.NotFound, "TASK_NOT_FOUND", "task not found")
	}
	if session.GetAgent().GetRef().GetNamespace() != namespace || session.GetAgent().GetRef().GetName() != name || !f.permits(ctx, namespace) {
		return nil, status.Error(codes.PermissionDenied, "not authorized")
	}
	return session, nil
}

// --- lf.a2a.v1.A2AService ---

func (f *fakeKagent) SendMessage(ctx context.Context, request *a2apb.SendMessageRequest) (*a2apb.SendMessageResponse, error) {
	f.record(ctx, "SendMessage")
	message, err := pbconv.FromProtoMessage(request.GetMessage())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	session, err := f.routedSession(ctx, request.GetTenant(), message.ContextID, string(message.TaskID))
	if err != nil {
		return nil, err
	}
	if session.GetState() != apiv1.RuntimeState_RUNTIME_STATE_READY {
		return nil, unsupportedOperation("Session cannot accept work during a lifecycle operation")
	}
	f.mu.Lock()
	f.sendRequest = request
	f.requestMetadata = request.GetMetadata().AsMap()
	metadataValues, _ := metadata.FromIncomingContext(ctx)
	f.requestExtensions = metadataValues.Get("a2a-extensions")
	f.sent = append(f.sent, message)
	refusal, busy := f.nextRefusal(), f.busy
	f.mu.Unlock()
	if refusal != nil {
		return nil, refusal
	}
	if busy && message.TaskID == "" {
		return nil, turnActive()
	}
	task, err := pbconv.ToProtoTask(&a2apkg.Task{ID: "native-task", ContextID: session.GetId(), Status: a2apkg.TaskStatus{State: a2apkg.TaskStateSubmitted}})
	if err != nil {
		return nil, err
	}
	return &a2apb.SendMessageResponse{Payload: &a2apb.SendMessageResponse_Task{Task: task}}, nil
}

func (f *fakeKagent) SendStreamingMessage(req *a2apb.SendMessageRequest, stream grpc.ServerStreamingServer[a2apb.StreamResponse]) error {
	ctx := stream.Context()
	f.record(ctx, "SendStreamingMessage")
	f.mu.Lock()
	f.sendRequest = req
	f.requestMetadata = req.GetMetadata().AsMap()
	md, _ := metadata.FromIncomingContext(ctx)
	f.requestExtensions = md.Get("a2a-extensions")
	f.mu.Unlock()
	msg, err := pbconv.FromProtoMessage(req.GetMessage())
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	session, err := f.routedSession(ctx, req.GetTenant(), string(msg.ContextID), string(msg.TaskID))
	if err != nil {
		return err
	}
	if msg.ContextID != "" && msg.ContextID != session.GetContextId() {
		return invalidRequest("message context does not match task")
	}
	if session.GetState() != apiv1.RuntimeState_RUNTIME_STATE_READY {
		return unsupportedOperation("Session cannot accept work during a lifecycle operation")
	}
	f.mu.Lock()
	f.sent = append(f.sent, msg)
	busy, events, refuse := f.busy, f.events, f.nextRefusal()
	f.mu.Unlock()
	if refuse != nil {
		return refuse
	}
	if busy && msg.TaskID == "" {
		return turnActive()
	}
	for _, ev := range events {
		pb, err := pbconv.ToProtoStreamResponse(ev)
		if err != nil {
			return status.Error(codes.Internal, err.Error())
		}
		if err := stream.Send(pb); err != nil {
			return err
		}
	}
	return nil
}

// nextRefusal is what the send in hand is refused with, nil for none. The
// caller holds f.mu.
func (f *fakeKagent) nextRefusal() error {
	if len(f.refuseSends) == 0 {
		return f.refuse
	}
	next := f.refuseSends[0]
	f.refuseSends = f.refuseSends[1:]
	return next
}

// unsupportedOperation mirrors the a2a-go gRPC error shape of
// a2a.ErrUnsupportedOperation: FailedPrecondition with the protocol's
// ErrorInfo reason.
func unsupportedOperation(msg string) error {
	return protocolError(codes.FailedPrecondition, "UNSUPPORTED_OPERATION", msg)
}

// turnActive mirrors kagent's refusal of a send while an earlier turn is
// open.
func turnActive() error {
	return kagentRefusal("resource conflict", map[string]string{"reason": "KAGENT_TURN_ACTIVE"})
}

// sendNotAccepted mirrors kagent's refusal of a send that never reached the
// runtime, because it is recovering from a crash.
func sendNotAccepted() error {
	return kagentRefusal("input was not accepted; the runtime is recovering from a crash",
		map[string]string{"reason": "KAGENT_SEND_NOT_ACCEPTED", "state": "RECOVERING", "retryAfterMs": "1"})
}

// kagentRefusal is the protocol's unsupported operation, refined by the
// ErrorInfo metadata kagent sets.
func kagentRefusal(msg string, metadata map[string]string) error {
	st, err := status.New(codes.FailedPrecondition, msg).WithDetails(&errdetails.ErrorInfo{
		Reason:   "UNSUPPORTED_OPERATION",
		Domain:   a2apkg.ProtocolDomain,
		Metadata: metadata,
	})
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	return st.Err()
}

// invalidRequest mirrors the a2a-go gRPC error shape of
// a2a.ErrInvalidRequest.
func invalidRequest(msg string) error {
	return protocolError(codes.InvalidArgument, "INVALID_REQUEST", msg)
}

func protocolError(code codes.Code, reason, msg string) error {
	st, err := status.New(code, msg).WithDetails(&errdetails.ErrorInfo{Reason: reason, Domain: a2apkg.ProtocolDomain})
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	return st.Err()
}

func (f *fakeKagent) GetTask(ctx context.Context, req *a2apb.GetTaskRequest) (*a2apb.Task, error) {
	f.record(ctx, "GetTask")
	if _, err := f.routedSession(ctx, req.GetTenant(), "", req.GetId()); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.taskRequest = req
	task := f.tasks[req.GetId()]
	f.mu.Unlock()
	return pbconv.ToProtoTask(task)
}

// ListTasks mirrors the controller: the tasks of the tenant's Agent in the
// sessions the caller reaches, those of req's context only when it names one.
func (f *fakeKagent) ListTasks(ctx context.Context, req *a2apb.ListTasksRequest) (*a2apb.ListTasksResponse, error) {
	f.record(ctx, "ListTasks")
	if req.GetContextId() != "" {
		if _, err := f.routedSession(ctx, req.GetTenant(), req.GetContextId(), ""); err != nil {
			return nil, err
		}
	}
	f.mu.Lock()
	f.listRequest = req
	var tasks []*a2apkg.Task
	for _, task := range f.tasks {
		session, ok := f.sessions[string(task.ContextID)]
		if !ok || !f.reaches(ctx, session) || session.GetAgent().GetRef().GetNamespace()+"/"+session.GetAgent().GetRef().GetName() != req.GetTenant() {
			continue
		}
		if req.GetContextId() == "" || string(task.ContextID) == req.GetContextId() {
			tasks = append(tasks, task)
		}
	}
	f.mu.Unlock()
	return pbconv.ToProtoListTasksResponse(&a2apkg.ListTasksResponse{Tasks: tasks, TotalSize: len(tasks), PageSize: len(tasks)})
}

// SubscribeToTask serves a stored quiescent task whole, as the controller does,
// and plays the configured events for one still running.
func (f *fakeKagent) SubscribeToTask(req *a2apb.SubscribeToTaskRequest, stream grpc.ServerStreamingServer[a2apb.StreamResponse]) error {
	ctx := stream.Context()
	f.record(ctx, "SubscribeToTask")
	if _, err := f.routedSession(ctx, req.GetTenant(), "", req.GetId()); err != nil {
		return err
	}
	f.mu.Lock()
	task, ok := f.tasks[req.GetId()]
	events, refuse := f.events, f.refuse
	f.mu.Unlock()
	if refuse != nil {
		return refuse
	}
	if !ok {
		return status.Error(codes.NotFound, "task not found")
	}
	if task.Status.State.Terminal() || task.Status.State == a2apkg.TaskStateInputRequired {
		resp, err := pbconv.ToProtoStreamResponse(task)
		if err != nil {
			return err
		}
		return stream.Send(resp)
	}
	for _, ev := range events {
		resp, err := pbconv.ToProtoStreamResponse(ev)
		if err != nil {
			return err
		}
		if err := stream.Send(resp); err != nil {
			return err
		}
	}
	return nil
}

func (f *fakeKagent) CancelTask(ctx context.Context, req *a2apb.CancelTaskRequest) (*a2apb.Task, error) {
	f.record(ctx, "CancelTask")
	if _, err := f.routedSession(ctx, req.GetTenant(), "", req.GetId()); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	task := f.tasks[req.GetId()]
	f.canceled = append(f.canceled, req.GetId())
	canceled := *task
	canceled.Status = a2apkg.TaskStatus{State: a2apkg.TaskStateCanceled}
	f.tasks[req.GetId()] = &canceled
	return pbconv.ToProtoTask(&canceled)
}

// GetExtendedAgentCard mirrors the A2A gateway's per-Agent card: the tenant
// names the Agent, which the caller must be allowed to use.
func (f *fakeKagent) GetExtendedAgentCard(ctx context.Context, req *a2apb.GetExtendedAgentCardRequest) (*a2apb.AgentCard, error) {
	f.record(ctx, "GetExtendedAgentCard")
	if _, err := creator(ctx); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tenants = append(f.tenants, req.GetTenant())
	namespace, _, ok := strings.Cut(req.GetTenant(), "/")
	if !ok {
		return nil, invalidRequest("Agent tenant must be namespace/name")
	}
	card, ok := f.cards[req.GetTenant()]
	if !ok || !f.permits(ctx, namespace) {
		return nil, status.Error(codes.PermissionDenied, "not authorized")
	}
	return pbconv.ToProtoAgentCard(card)
}

// --- kagent.api.v1.AgentService ---

func (f *fakeKagent) ListAgents(ctx context.Context, req *apiv1.ListAgentsRequest) (*apiv1.ListAgentsResponse, error) {
	f.record(ctx, "ListAgents")
	if _, err := creator(ctx); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*apiv1.Agent
	for _, a := range f.agents {
		if f.listed(ctx, req.GetNamespace(), a.GetRef().GetNamespace()) {
			out = append(out, a)
		}
	}
	out, page, err := fakePage(out, req.GetPage(), f.pageLimit)
	if err != nil {
		return nil, err
	}
	return &apiv1.ListAgentsResponse{Agents: out, Page: page}, nil
}

// --- kagent.api.v1.AgentTemplateService ---

func (f *fakeKagent) ListAgentTemplates(ctx context.Context, req *apiv1.ListAgentTemplatesRequest) (*apiv1.ListAgentTemplatesResponse, error) {
	f.record(ctx, "ListAgentTemplates")
	if _, err := creator(ctx); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*apiv1.AgentTemplate
	for _, t := range f.templates {
		if f.listed(ctx, req.GetNamespace(), t.GetRef().GetNamespace()) {
			out = append(out, t)
		}
	}
	out, page, err := fakePage(out, req.GetPage(), f.pageLimit)
	if err != nil {
		return nil, err
	}
	return &apiv1.ListAgentTemplatesResponse{AgentTemplates: out, Page: page}, nil
}

// fakePage cuts items to the page req asks for, as kagent pages a listing:
// at most the request's limit, capped by the fake's own pageLimit when set,
// with the offset of the next page as its token.
func fakePage[T any](items []T, req *apiv1.PageRequest, pageLimit int) ([]T, *apiv1.PageResponse, error) {
	if req.GetLimit() > 100 {
		return nil, nil, status.Error(codes.InvalidArgument, "page.limit must be at most 100")
	}
	limit := int(req.GetLimit())
	if limit == 0 {
		limit = 50
	}
	if pageLimit > 0 {
		limit = min(limit, pageLimit)
	}
	start := 0
	if token := req.GetPageToken(); token != "" {
		n, err := strconv.Atoi(token)
		if err != nil || n < 0 || n > len(items) {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid page token")
		}
		start = n
	}
	end := min(start+limit, len(items))
	page := &apiv1.PageResponse{}
	if end < len(items) {
		page.NextPageToken = strconv.Itoa(end)
	}
	return items[start:end], page, nil
}

// --- kagent.api.v1.ModelService ---

func (f *fakeKagent) GetModelConfig(ctx context.Context, req *apiv1.GetModelConfigRequest) (*apiv1.GetModelConfigResponse, error) {
	f.record(ctx, "GetModelConfig")
	if _, err := creator(ctx); err != nil {
		return nil, err
	}
	f.mu.Lock()
	spec, ok := f.modelConfigs[req.GetRef().GetName()]
	f.mu.Unlock()
	if !ok {
		return nil, status.Error(codes.NotFound, "ModelConfig not found")
	}
	value, err := structpb.NewStruct(map[string]any{"spec": spec})
	if err != nil {
		return nil, err
	}
	return &apiv1.GetModelConfigResponse{ModelConfig: &apiv1.ModelConfig{
		Ref:      req.GetRef(),
		Resource: &apiv1.StructuredObject{ApiVersion: "kagent.dev/v1alpha3", Kind: "ModelConfig", Value: value},
	}}, nil
}

// --- kagent.api.v1.SessionService ---

func (f *fakeKagent) CreateSession(ctx context.Context, req *apiv1.CreateSessionRequest) (*apiv1.CreateSessionResponse, error) {
	f.record(ctx, "CreateSession")
	who, err := creator(ctx)
	if err != nil {
		return nil, err
	}
	if len(req.GetRequestId()) == 0 || len(req.GetRequestId()) > 128 {
		return nil, status.Error(codes.InvalidArgument, "request_id must be 1-128 characters")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created = append(f.created, req)
	if f.createDenied || !f.permits(ctx, req.GetAgent().GetNamespace()) {
		return nil, status.Error(codes.PermissionDenied, "not authorized")
	}
	// The controller's display-name contract, as protovalidate enforces it:
	// at most 200 characters, no control characters, no leading or trailing
	// whitespace. Checked after the attempt is recorded so a test can see both
	// the refused create and what the client sent instead.
	if name := req.GetName(); name != "" {
		if utf8.RuneCountInString(name) > 200 || strings.TrimSpace(name) != name || strings.ContainsFunc(name, unicode.IsControl) {
			return nil, status.Error(codes.InvalidArgument, "name must be at most 200 characters and hold no control characters")
		}
	}
	key := who + "|" + req.GetRequestId()
	if id, ok := f.byRequest[key]; ok {
		existing, live := f.sessions[id]
		if !live {
			// kagent keeps the request id of a Session deleted on request.
			return nil, status.Error(codes.FailedPrecondition, "request_id belongs to a deleted Session")
		}
		if existing.GetAgent().GetRef().GetName() != req.GetAgent().GetName() {
			return nil, status.Error(codes.AlreadyExists, "request_id was already used for a different Session")
		}
		return &apiv1.CreateSessionResponse{Session: existing}, nil
	}
	if req.GetAgent().GetName() == "racy" {
		return nil, status.Error(codes.FailedPrecondition, "Agent has no successful revision")
	}
	id := fmt.Sprintf("0192f1c2-7d1e-7a3b-9c4d-%012d", len(f.sessions)+1)
	session := &apiv1.Session{
		Id:        id,
		Creator:   who,
		Agent:     &apiv1.AgentProvenance{Ref: req.GetAgent(), Uid: "uid-" + req.GetAgent().GetName()},
		State:     f.createState,
		Operation: apiv1.RuntimeOperation_RUNTIME_OPERATION_NONE,
		Name:      req.GetName(),
		ContextId: id,
	}
	f.sessions[id] = session
	f.byRequest[key] = id
	return &apiv1.CreateSessionResponse{Session: session}, nil
}

// ownedSession mirrors the controller's owner-scoped lookup: the creator, or
// a share holder, sees the session; anyone else gets NotFound. The caller
// holds f.mu.
func (f *fakeKagent) ownedSession(ctx context.Context, id string) (*apiv1.Session, error) {
	session, ok := f.sessions[id]
	if !ok || !f.reaches(ctx, session) {
		return nil, status.Error(codes.NotFound, "Session not found")
	}
	return session, nil
}

func (f *fakeKagent) GetSession(ctx context.Context, req *apiv1.GetSessionRequest) (*apiv1.GetSessionResponse, error) {
	f.record(ctx, "GetSession")
	if _, err := creator(ctx); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	session, err := f.ownedSession(ctx, req.GetSessionId())
	if err != nil {
		return nil, err
	}
	// A CREATING session converges on the next look.
	if session.GetState() == apiv1.RuntimeState_RUNTIME_STATE_CREATING {
		session.State = apiv1.RuntimeState_RUNTIME_STATE_READY
	}
	return &apiv1.GetSessionResponse{Session: session}, nil
}

func (f *fakeKagent) RevertSession(ctx context.Context, req *apiv1.RevertSessionRequest) (*apiv1.RevertSessionResponse, error) {
	f.record(ctx, "RevertSession")
	if _, err := creator(ctx); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	session, err := f.ownedSession(ctx, req.GetSessionId())
	if err != nil {
		return nil, err
	}
	return &apiv1.RevertSessionResponse{Session: session}, nil
}

func (f *fakeKagent) DeleteSession(ctx context.Context, req *apiv1.DeleteSessionRequest) (*apiv1.DeleteSessionResponse, error) {
	f.record(ctx, "DeleteSession")
	if _, err := creator(ctx); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	session, err := f.ownedSession(ctx, req.GetSessionId())
	if err != nil {
		return nil, err
	}
	f.deleted = append(f.deleted, req.GetSessionId())
	delete(f.sessions, req.GetSessionId())
	return &apiv1.DeleteSessionResponse{Session: session}, nil
}

// CreateSessionShare mirrors the controller's owner-scoped insert: only the
// session's creator may share it, and anyone else gets NotFound.
func (f *fakeKagent) CreateSessionShare(ctx context.Context, req *apiv1.CreateSessionShareRequest) (*apiv1.CreateSessionShareResponse, error) {
	f.record(ctx, "CreateSessionShare")
	who, err := creator(ctx)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	session, ok := f.sessions[req.GetSessionId()]
	if !ok || session.GetCreator() != who {
		return nil, status.Error(codes.NotFound, "Session not found")
	}
	if f.shareRefusal != "" {
		return nil, status.Error(codes.FailedPrecondition, f.shareRefusal)
	}
	id := fmt.Sprintf("share-%d", len(f.shares)+1)
	f.shares[id] = session.GetId()
	f.tokens["token-"+id] = session.GetId()
	f.sharedAs = append(f.sharedAs, req.GetPermission())
	f.sharedTTL = append(f.sharedTTL, req.GetTtl())
	share := &apiv1.SessionShare{Id: id, SessionId: session.GetId(), Permission: req.GetPermission()}
	if req.GetTtl() != nil {
		share.ExpiresAt = timestamppb.New(time.Now().Add(req.GetTtl().AsDuration()))
	}
	return &apiv1.CreateSessionShareResponse{Share: share, Token: "token-" + id}, nil
}

func (f *fakeKagent) RevokeSessionShare(ctx context.Context, req *apiv1.RevokeSessionShareRequest) (*apiv1.RevokeSessionShareResponse, error) {
	f.record(ctx, "RevokeSessionShare")
	if _, err := creator(ctx); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.shares[req.GetShareId()]; !ok {
		return nil, status.Error(codes.NotFound, "Session share not found")
	}
	delete(f.tokens, "token-"+req.GetShareId())
	delete(f.shares, req.GetShareId())
	f.revoked = append(f.revoked, req.GetShareId())
	return &apiv1.RevokeSessionShareResponse{}, nil
}

// agent builds an Agent the way the controller serves it: the whole CR as a
// StructuredObject. It references the AgentTemplate template and the Harness
// harness by name, and reports the Ready condition given.
func agent(t *testing.T, name string, annotations map[string]any, template, harness string, conditions []any) *apiv1.Agent {
	t.Helper()
	metadata := map[string]any{"name": name, "namespace": "kagent"}
	if annotations != nil {
		metadata["annotations"] = annotations
	}
	resource := map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "Agent",
		"metadata":   metadata,
		"spec":       map[string]any{"templateRef": map[string]any{"name": template}, "harnessRef": map[string]any{"name": harness}},
		"status":     map[string]any{"observedGeneration": 1},
	}
	if conditions != nil {
		resource["status"].(map[string]any)["conditions"] = conditions
	}
	value, err := structpb.NewStruct(resource)
	require.NoError(t, err)
	return &apiv1.Agent{
		Ref:      &apiv1.ResourceReference{Namespace: "kagent", Name: name},
		Resource: &apiv1.StructuredObject{ApiVersion: "api.kagent.dev/v1alpha3", Kind: "Agent", Value: value},
	}
}

// inNamespace moves an Agent or AgentTemplate the helpers above build into
// namespace, in its ref and in its metadata.
func inNamespace[T interface {
	GetRef() *apiv1.ResourceReference
	GetResource() *apiv1.StructuredObject
}](obj T, namespace string) T {
	obj.GetRef().Namespace = namespace
	obj.GetResource().GetValue().GetFields()["metadata"].GetStructValue().GetFields()["namespace"] = structpb.NewStringValue(namespace)
	return obj
}

// withLatestSuccessfulRevision records the revision the controller keeps
// starting Sessions on while a newer one prepares.
func withLatestSuccessfulRevision(a *apiv1.Agent, revision string) *apiv1.Agent {
	a.GetResource().GetValue().GetFields()["status"].GetStructValue().GetFields()["latestSuccessfulRevision"] = structpb.NewStringValue(revision)
	return a
}

// readyCondition is the Ready condition of an Agent's status as the
// controller writes it.
func readyCondition(ready bool, reason, message string) []any {
	st := "False"
	if ready {
		st = "True"
	}
	return []any{map[string]any{"type": "Ready", "status": st, "reason": reason, "message": message}}
}

// template builds an AgentTemplate the way the controller serves it: the
// whole CR as a StructuredObject plus the denormalised fields.
func template(t *testing.T, name string, annotations map[string]any, modelConfig string) *apiv1.AgentTemplate {
	t.Helper()
	metadata := map[string]any{"name": name, "namespace": "kagent"}
	if annotations != nil {
		metadata["annotations"] = annotations
	}
	resource := map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "AgentTemplate",
		"metadata":   metadata,
		"spec":       map[string]any{"description": "Investigates " + name, "modelConfig": map[string]any{"name": modelConfig}},
		"status":     map[string]any{"observedGeneration": 1},
	}
	value, err := structpb.NewStruct(resource)
	require.NoError(t, err)
	var modelRef *apiv1.ResourceReference
	if modelConfig != "" {
		modelRef = &apiv1.ResourceReference{Namespace: "kagent", Name: modelConfig}
	}
	return &apiv1.AgentTemplate{
		Ref:            &apiv1.ResourceReference{Namespace: "kagent", Name: name},
		Resource:       &apiv1.StructuredObject{ApiVersion: "api.kagent.dev/v1alpha3", Kind: "AgentTemplate", Value: value},
		ModelConfigRef: modelRef,
		Description:    "Investigates " + name,
	}
}

// asUser is a context carrying a forwarded person token, addressed to agent.
func asUser(ctx context.Context, token string) context.Context {
	return asUserOf(ctx, token, "sre-agent")
}

// asUserOf is a context carrying a forwarded person token, addressed to
// agentRef.
func asUserOf(ctx context.Context, token, agentRef string) context.Context {
	return pkga2a.WithAgentRef(pkga2a.WithForwardedToken(ctx, token), agentRef)
}

// structValue converts m to a protobuf struct value.
func structValue(t *testing.T, m map[string]any) *structpb.Value {
	t.Helper()
	value, err := structpb.NewValue(m)
	require.NoError(t, err)
	return value
}
