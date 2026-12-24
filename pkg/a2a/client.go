// Package a2a is klaus-gateway's client for a kagent API v2 controller: the
// A2A v1 protocol over gRPC for the agent turns, and kagent's own gRPC
// services (kagent.api.v1) for the Agent roster, the Session that holds
// a conversation, and the model behind an agent.
//
// Every call is made as the person behind the channel turn: the caller's Dex
// id_token rides as the `authorization` metadata entry. An A2A call names the
// Agent it is for as the request's tenant (`namespace/name`, the agent ref
// WithAgentRef put on the context) and the conversation as the message's
// context id, the Session's. The gateway never presents its own machine
// identity to the controller.
package a2a

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	a2apkg "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2aext"
	a2agrpc "github.com/a2aproject/a2a-go/v2/a2agrpc/v1"
	a2apb "github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	apiv1 "github.com/giantswarm/klaus-gateway/pkg/kagent/gen/kagent/api/v1"
	"github.com/giantswarm/klaus-gateway/pkg/muster"
	"github.com/giantswarm/klaus-gateway/pkg/workspaces"
)

// ShareTokenHeader is the gRPC metadata entry that presents a Session share
// token. The controller authorizes a call carrying it on the shared session
// while the caller stays authenticated as themselves.
const ShareTokenHeader = "x-share-token"

// maxMessageBytes is the largest message the client receives: the
// controller's own gRPC limit (MaxMessageBytes, 16 MiB), so any event the
// controller can send arrives. gRPC's default is 4 MiB.
const maxMessageBytes = 16 << 20

// Target schemes accepted by ParseTarget.
const (
	SchemePlaintext = "grpc"  // h2c, the in-cluster agentgateway Service
	SchemeTLS       = "grpcs" // TLS, the public hostname
)

var (
	// ErrNoIdentity is returned when a call needs the caller's bearer token and
	// the request context carries none. The controller is only ever spoken to
	// as a person; there is no machine-identity fallback.
	ErrNoIdentity = errors.New("a2a: no caller identity for the kagent controller")

	// ErrPayloadTooLarge is returned when the controller rejects a turn because
	// its request exceeds the message size it accepts (gRPC's size limit, on the
	// stream's first read). Channels match it with errors.Is to render an
	// actionable "too large" notice instead of the generic turn-failed message.
	ErrPayloadTooLarge = errors.New("a2a: request payload too large")

	// ErrTaskTooLarge is returned by GetTask when the task does not fit in a
	// gRPC message, on the controller's send side or this client's receive
	// side. Reading it again does not get past the limit.
	ErrTaskTooLarge = errors.New("a2a: task larger than a gRPC message")

	// ErrSessionBusy is returned when the controller refuses a new task because
	// the Session already has an active one. One task runs per session;
	// channels map it to their "still working" notice.
	ErrSessionBusy = errors.New("a2a: the conversation's agent is still working on a previous message")

	// ErrSessionNotFound is returned when the Session a thread is bound to no
	// longer exists at the controller.
	ErrSessionNotFound = errors.New("a2a: session not found")

	// ErrAgentUnknown is returned for an agent ref that is not name or
	// namespace/name (a call that carries none among them), and for
	// agent-manager's not_found. An Agent the caller's roster does not list is
	// ErrAgentNotPermitted.
	ErrAgentUnknown = errors.New("a2a: unknown agent")

	// ErrInvalidSessionName is returned by a SessionStarter whose start was
	// refused as an invalid request: the display name is the only free text
	// of a start, so StartSession goes again unnamed.
	ErrInvalidSessionName = errors.New("a2a: session start refused as invalid")

	// ErrRequestSpent is returned by a SessionStarter whose start spent its
	// request id: the conversation's next start names a new one. The start
	// was answered with a Session of another Agent than the one it named (an
	// agent-manager older than v4.2.0-rc.2 drops public and starts the
	// organization's own Agent of that name, and one older than 4.0.0 drops
	// organization and starts the Agent of that name in its default
	// namespace), and the controller keeps the request id for that Session
	// and refuses it for any other Agent; or the request id belongs to a
	// Session deleted since (ErrRequestOfDeletedSession). It wraps the
	// refusal the start ends with (for public, an AgentUnavailableError).
	ErrRequestSpent = errors.New("a2a: the start's request id is spent")

	// ErrRequestOfDeletedSession is returned by a SessionStarter whose start
	// was refused because its request id belongs to a Session deleted since:
	// agent-manager's conflict "requestId … belongs to a session that no
	// longer exists", kagent's "request_id belongs to a deleted Session"
	// through an older one. kagent keeps the request id of a Session deleted
	// on request, whoever deleted it (agent-manager after a start it refused,
	// a reset, another surface), and nothing releases it. It is
	// ErrRequestSpent, and wraps the refusal as an AgentUnavailableError.
	ErrRequestOfDeletedSession = fmt.Errorf("%w: it belongs to a deleted Session", ErrRequestSpent)

	// ErrNoStarter is returned by StartSession on a Client configured without
	// a SessionStarter: the gateway starts a Session only through
	// agent-manager.
	ErrNoStarter = errors.New("a2a: no session starter configured (agent-manager's start_session through muster)")

	// ErrAgentUnavailable is returned when an Agent exists but cannot be
	// selected: its Ready condition is not True, so it has no revision a
	// Session can be created from. The error message carries the reason.
	ErrAgentUnavailable = errors.New("a2a: agent unavailable")

	// ErrAgentNotPermitted is returned when the caller may not use an Agent:
	// their roster does not list it, or the controller refused the call with
	// PermissionDenied. The two are one answer, since the controller lists
	// only the Agents a caller may use.
	ErrAgentNotPermitted = errors.New("a2a: agent not permitted for the caller")
)

// AgentNotPermittedError names the Agent and its tenant a caller may not use.
// It matches ErrAgentNotPermitted in errors.Is.
type AgentNotPermittedError struct {
	// Ref is the agent ref as selected.
	Ref string
	// Name is the Agent's name, and DisplayName its display name when the
	// gateway has seen one.
	Name, DisplayName string
	// Tenant is the tenant of the Agent's namespace (Tenant), and Admin who
	// grants access to it, as a refusal names them ("the organization acme");
	// an empty Admin is "the " and the tenant.
	Tenant, Admin string
	// Cause is the controller's or agent-manager's refusal, nil for an Agent
	// the caller's roster does not list.
	Cause error
}

func (e *AgentNotPermittedError) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("%s: %s: %v", ErrAgentNotPermitted.Error(), e.Ref, e.Cause)
	}
	return fmt.Sprintf("%s: %s is not in the caller's roster", ErrAgentNotPermitted.Error(), e.Ref)
}

func (e *AgentNotPermittedError) Is(target error) bool { return target == ErrAgentNotPermitted }

func (e *AgentNotPermittedError) Unwrap() error { return e.Cause }

// PlatformTenant is the tenant of the served namespace: the platform's own
// agents, which every signed-in person may use.
const PlatformTenant = "platform"

// organizationPrefix is the prefix of a Giant Swarm Organization's namespace.
const organizationPrefix = "org-"

// AgentUnavailableError says why an Agent that exists cannot start a
// conversation: its Ready condition is not True, or the platform cannot start
// it (an agent-manager too old for a public Agent). It matches
// ErrAgentUnavailable in errors.Is, so a channel can render the reason instead
// of parsing the message.
type AgentUnavailableError struct {
	// Ref is the agent ref as selected.
	Ref string
	// Reason is the sentence the roster readiness check, the controller or
	// the SessionStarter gave.
	Reason string
}

func (e *AgentUnavailableError) Error() string {
	return fmt.Sprintf("%s: %s: %s", ErrAgentUnavailable.Error(), e.Ref, e.Reason)
}

func (e *AgentUnavailableError) Is(target error) bool { return target == ErrAgentUnavailable }

// AgentNotFoundError is agent-manager's not_found to a Session start: the
// Agent, or the organization it was named by, is not there. Reason is
// agent-manager's own sentence. It matches ErrAgentUnknown in errors.Is.
type AgentNotFoundError struct {
	Ref    string
	Reason string
}

func (e *AgentNotFoundError) Error() string {
	return fmt.Sprintf("%s: %s: %s", ErrAgentUnknown.Error(), e.Ref, e.Reason)
}

func (e *AgentNotFoundError) Is(target error) bool { return target == ErrAgentUnknown }

// StartRefusedError is agent-manager's refusal of a Session start for a
// cause it names that no other error here does: a caller it cannot act as
// (muster refused to bind the Session's sandbox to the person, and
// agent-manager deleted the Session it had created), a start it takes as
// invalid, a start it cannot make (the controller mounts no toolchains). A
// retry does not get past it while the cause lasts. Reason is
// agent-manager's own sentence. Err is the error the refusal also is
// (ErrNoIdentity for a caller it cannot act as, ErrInvalidSessionName for an
// invalid start), whose text it keeps.
type StartRefusedError struct {
	Reason string
	Err    error
}

func (e *StartRefusedError) Error() string { return e.Err.Error() }

func (e *StartRefusedError) Unwrap() error { return e.Err }

// OrganizationLookupError refuses the Session start of an Agent outside the
// installation's platform namespace before anything is started: agent-manager's
// list_organizations, asked as the person, did not answer (Cause), or named
// no organization of theirs whose namespace is the Agent's. Reason is the
// sentence a channel shows the person.
type OrganizationLookupError struct {
	Ref    string
	Reason string
	Cause  error
}

func (e *OrganizationLookupError) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("a2a: no organization for %s: %s: %v", e.Ref, e.Reason, e.Cause)
	}
	return fmt.Sprintf("a2a: no organization for %s: %s", e.Ref, e.Reason)
}

func (e *OrganizationLookupError) Unwrap() error { return e.Cause }

// ConnectRequiredError carries a URL mode elicitation muster requires before
// running a controller call. The caller has an identity; a channel presents
// its Connect prompt and retries the call when they accept.
type ConnectRequiredError struct {
	URLElicitation *muster.URLElicitation
}

func (e *ConnectRequiredError) Error() string {
	return "a2a: muster requires a URL elicitation"
}

// TokenRefusedError is muster refusing to run a call as the caller's token
// itself: the token lacks an audience muster needs, or the Kubernetes API
// rejects it. Reason is muster's own explanation. It is ErrNoIdentity.
type TokenRefusedError struct {
	Reason string
}

func (e *TokenRefusedError) Error() string {
	return "a2a: muster refused the caller's token: " + e.Reason
}

// Is makes a refused token ErrNoIdentity for every caller that checks for it.
func (e *TokenRefusedError) Is(target error) bool {
	return target == ErrNoIdentity
}

// Config configures a Client.
type Config struct {
	// Target is the controller's gRPC endpoint, reached through agentgateway:
	// grpc://host:port (plaintext h2c) or grpcs://host:port (TLS).
	Target string
	// CAFile optionally names a PEM bundle trusted for a grpcs target in
	// addition to the system roots.
	CAFile string
	// Namespace is the platform tenant's namespace; a bare agent ref is
	// resolved in it. The roster spans every namespace the controller lets the
	// caller list.
	Namespace string
	// FallbackIconURLTemplate supplies an agent icon when neither the Agent
	// nor its AgentTemplate carries an icon-URL annotation. "{agent}" is replaced with the agent's
	// technical name. Empty leaves the icon empty.
	FallbackIconURLTemplate string
	// Starter starts a thread's Session: agent-manager's start_session,
	// called through muster as the person. Without one StartSession refuses
	// with ErrNoStarter.
	Starter SessionStarter
	// Organizations names an Agent Platform organization namespace by its
	// organization. Nil, or a namespace it does not know, leaves the
	// namespace's own label (Tenant).
	Organizations OrganizationNames
	Logger        *slog.Logger
}

// OrganizationNames names an organization namespace, and an organization's
// public namespace, by its organization. *orgnamespaces.Directory satisfies
// it.
type OrganizationNames interface {
	// Organization is the name of the organization whose namespace namespace
	// is, its public namespace included, and the parent namespace the
	// organization lives in (empty when not known); ok is false when it is not
	// one, or is not known yet.
	Organization(namespace string) (name, parent string, ok bool)
	// Public is true when namespace is the public namespace of the
	// organization Organization names, where the organization shares agents
	// with every person on the installation.
	Public(namespace string) bool
	// Shared is true when more than one organization the source knows is
	// named name.
	Shared(name string) bool
}

// SessionStarter starts the Session of a conversation as the person bearer
// belongs to. Target resolves how a start names the Agent namespace/name;
// StartSession starts the Session with that target, keyed by requestID (a
// retried start answers the Session the first one created) and named
// sessionName (empty: unnamed), in the workspace grant admits it to (zero:
// none), and returns it as created, ready or not. Client.StartSession
// resolves the target once for each start, and its unnamed retry takes the
// same target. Their refusals are the errors a channel renders:
// AgentUnavailableError, ErrNoIdentity, ErrAgentUnknown,
// ErrInvalidSessionName, OrganizationLookupError, and ErrAgentNotPermitted
// for a caller the controller refuses the Agent to; a StartRefusedError
// carries agent-manager's cause. A refusal that is also ErrRequestSpent
// spent requestID: it started a Session of another Agent under it, or it
// belongs to a deleted Session (ErrRequestOfDeletedSession).
// *agentmanager.Starter satisfies it.
type SessionStarter interface {
	Target(ctx context.Context, bearer, namespace, name string) (SessionTarget, error)
	StartSession(ctx context.Context, bearer string, target SessionTarget, requestID, sessionName string, grant workspaces.Grant) (Session, error)
}

// SessionTarget is the Agent namespace/name as SessionStarter.Target resolved
// it for one start: named by Organization, the name of the organization whose
// namespace Namespace is, when that is set, else by Namespace (a platform
// namespace of the installation). It is not
// Config.Target, the controller's address, and Organization is the Agent
// Platform organization the Agent's namespace is of. Public is true when
// Namespace is that organization's public namespace.
type SessionTarget struct {
	Namespace    string
	Name         string
	Organization string
	Public       bool
}

// Client speaks to one kagent controller. It is safe for concurrent use.
type Client struct {
	a2a       *a2aclient.Client
	agents    apiv1.AgentServiceClient
	templates apiv1.AgentTemplateServiceClient
	sessions  apiv1.SessionServiceClient
	models    apiv1.ModelServiceClient
	starter   SessionStarter

	organizations OrganizationNames
	namespace     string
	iconTemplate  string
	logger        *slog.Logger
	closeConn     func() error

	looks agentLooks
}

// ParseTarget splits a grpc:// or grpcs:// target into the host:port the gRPC
// client dials and whether the connection uses TLS.
func ParseTarget(target string) (hostPort string, useTLS bool, err error) {
	u, err := url.Parse(target)
	if err != nil {
		return "", false, fmt.Errorf("a2a: parse target %q: %w", target, err)
	}
	switch u.Scheme {
	case SchemePlaintext:
	case SchemeTLS:
		useTLS = true
	default:
		return "", false, fmt.Errorf("a2a: target %q must use the %s:// or %s:// scheme", target, SchemePlaintext, SchemeTLS)
	}
	if u.Host == "" || u.Path != "" || u.RawQuery != "" {
		return "", false, fmt.Errorf("a2a: target %q must be %s://host[:port] with no path", target, u.Scheme)
	}
	if u.Port() != "" {
		return u.Host, useTLS, nil
	}
	// A TLS target without a port is the edge on 443, the way an https URL is;
	// plaintext gRPC has no conventional port, so it must name one.
	if !useTLS {
		return "", false, fmt.Errorf("a2a: target %q must name a port", target)
	}
	return net.JoinHostPort(u.Hostname(), "443"), useTLS, nil
}

// Dial builds a Client for cfg.Target. The connection is established lazily
// on the first call.
func Dial(cfg Config) (*Client, error) {
	hostPort, useTLS, err := ParseTarget(cfg.Target)
	if err != nil {
		return nil, err
	}
	creds, err := transportCredentials(useTLS, hostPort, cfg.CAFile)
	if err != nil {
		return nil, err
	}
	// Every call is a client span under the caller's (the channel turn's)
	// span, and carries its trace context to the controller as traceparent,
	// so the controller's own SendStreamingMessage trace continues the
	// gateway's instead of starting a new one.
	conn, err := grpc.NewClient(hostPort, grpc.WithTransportCredentials(creds), grpc.WithStatsHandler(otelgrpc.NewClientHandler()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(maxMessageBytes)))
	if err != nil {
		return nil, fmt.Errorf("a2a: dial %s: %w", cfg.Target, err)
	}
	c, err := NewClient(conn, cfg)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	c.closeConn = conn.Close
	return c, nil
}

// NewClient builds a Client on an existing connection (tests use bufconn).
func NewClient(conn grpc.ClientConnInterface, cfg Config) (*Client, error) {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	transport := a2agrpc.NewGRPCTransportFromClient(skillFillingClient{a2apb.NewA2AServiceClient(conn)})
	// NewFromEndpoints does no I/O: the factory below hands back the transport
	// on the shared connection, so the only error source is a configuration
	// mismatch between the endpoint and the registered transport.
	a2aClient, err := a2aclient.NewFromEndpoints(context.Background(),
		[]*a2apkg.AgentInterface{{URL: cfg.Target, ProtocolBinding: a2apkg.TransportProtocolGRPC, ProtocolVersion: a2apkg.Version}},
		a2aclient.WithDefaultsDisabled(),
		a2aclient.WithCallInterceptors(metadataPropagator()),
		a2aclient.WithTransport(a2apkg.TransportProtocolGRPC, a2aclient.TransportFactoryFn(
			func(context.Context, *a2apkg.AgentCard, *a2apkg.AgentInterface) (a2aclient.Transport, error) {
				return transport, nil
			})),
	)
	if err != nil {
		return nil, fmt.Errorf("a2a: build A2A client: %w", err)
	}
	return &Client{
		a2a:           a2aClient,
		agents:        apiv1.NewAgentServiceClient(conn),
		templates:     apiv1.NewAgentTemplateServiceClient(conn),
		sessions:      apiv1.NewSessionServiceClient(conn),
		models:        apiv1.NewModelServiceClient(conn),
		starter:       cfg.Starter,
		organizations: cfg.Organizations,
		namespace:     cfg.Namespace,
		iconTemplate:  cfg.FallbackIconURLTemplate,
		logger:        logger,
		closeConn:     func() error { return nil },
	}, nil
}

// Close releases the connection.
func (c *Client) Close() error {
	return c.closeConn()
}

// Namespace is the platform tenant's namespace, the one a bare ref names.
func (c *Client) Namespace() string { return c.namespace }

// Tenant is the tenant an Agent of namespace belongs to: PlatformTenant for
// the served namespace, "organization <name>" for a Giant Swarm
// Organization's org-<name> namespace, the organization's name alone for an
// Agent Platform organization namespace Organizations knows (its public
// namespace too: AgentInfo.Public tells the two apart), and "namespace
// <namespace>" otherwise. An Agent Platform organization's name is unique
// only in its parent namespace: when two organizations Organizations knows
// share the name, the parent follows it without its org- prefix
// ("payments, acme"), so the two never read the same. An organization named
// like PlatformTenant gets its parent too, so it never reads like the
// platform.
func (c *Client) Tenant(namespace string) string {
	tenant, _ := c.tenantOf(namespace)
	return tenant
}

// tenantOf is Tenant, and who grants access to it as a refusal names them.
func (c *Client) tenantOf(namespace string) (tenant, admin string) {
	if namespace == c.namespace {
		return PlatformTenant, "the platform"
	}
	if org, ok := strings.CutPrefix(namespace, organizationPrefix); ok && org != "" {
		return "organization " + org, "the organization " + org
	}
	if c.organizations != nil {
		if org, parent, ok := c.organizations.Organization(namespace); ok {
			if parent == "" || (org != PlatformTenant && !c.organizations.Shared(org)) {
				return org, "the organization " + org
			}
			parent = strings.TrimPrefix(parent, organizationPrefix)
			return org + ", " + parent, "the organization " + org + " (" + parent + ")"
		}
	}
	return "namespace " + namespace, "the namespace " + namespace
}

func transportCredentials(useTLS bool, hostPort, caFile string) (credentials.TransportCredentials, error) {
	if !useTLS {
		return insecure.NewCredentials(), nil
	}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if caFile != "" {
		pem, err := os.ReadFile(caFile) //nolint:gosec // G304: the CA bundle path is operator configuration (a chart value), not user input
		if err != nil {
			return nil, fmt.Errorf("a2a: read CA bundle: %w", err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("a2a: CA bundle %s holds no certificate", caFile)
		}
		tlsCfg.RootCAs = pool
	}
	_ = hostPort // the gRPC client derives ServerName from the dialled authority
	return credentials.NewTLS(tlsCfg), nil
}

// bearer returns the caller's forwarded token from ctx, or ErrNoIdentity: the
// controller is spoken to as the person behind the call only, never as the
// gateway's own identity.
func (c *Client) bearer(ctx context.Context) (string, error) {
	token := ForwardedTokenFromContext(ctx)
	if token == "" {
		return "", ErrNoIdentity
	}
	return token, nil
}

// serviceCtx attaches the caller's bearer, and the share token ctx carries,
// to a kagent service call.
func (c *Client) serviceCtx(ctx context.Context) (context.Context, error) {
	token, err := c.bearer(ctx)
	if err != nil {
		return nil, err
	}
	kv := []string{"authorization", "Bearer " + token}
	if share := ShareTokenFromContext(ctx); share != "" {
		kv = append(kv, ShareTokenHeader, share)
	}
	return metadata.AppendToOutgoingContext(ctx, kv...), nil
}

type clientExtensionsKey struct{}

// WithClientExtensions marks ctx as a call made for an A2A client, which
// requests the extensions it implements itself (A2A-Extensions, forwarded by
// the metadata propagator): the gateway then requests none of its own.
func WithClientExtensions(ctx context.Context) context.Context {
	return context.WithValue(ctx, clientExtensionsKey{}, true)
}

// ClientExtensionsFromContext reports whether ctx is marked by
// WithClientExtensions.
func ClientExtensionsFromContext(ctx context.Context) bool {
	marked, _ := ctx.Value(clientExtensionsKey{}).(bool)
	return marked
}

// a2aCtx attaches the A2A service parameters of a call: the caller's bearer,
// the share token ctx carries, and, unless an A2A client requests its own
// (WithClientExtensions), the HITL extension the channels implement and the
// usage extension they read. The gRPC transport carries them as metadata (keys
// lower-cased), so the extension request lands as `a2a-extensions`.
func (c *Client) a2aCtx(ctx context.Context) (context.Context, error) {
	token, err := c.bearer(ctx)
	if err != nil {
		return nil, err
	}
	params := a2aclient.ServiceParams{"authorization": {"Bearer " + token}}
	if !ClientExtensionsFromContext(ctx) {
		params[a2apkg.SvcParamExtensions] = []string{HITLExtensionURI, UsageExtensionURI}
	}
	if share := ShareTokenFromContext(ctx); share != "" {
		params[ShareTokenHeader] = []string{share}
	}
	return a2aclient.AttachServiceParams(ctx, params), nil
}

// tenant is the A2A tenant of the agent ref ctx carries (WithAgentRef):
// `namespace/name` of the Agent, which the controller routes the call by.
func (c *Client) tenant(ctx context.Context) (string, error) {
	namespace, name, err := c.splitRef(AgentRefFromContext(ctx))
	if err != nil {
		return "", err
	}
	return namespace + "/" + name, nil
}

// Stream sends msg to the Session and yields the task's events. A message
// without a TaskID starts a new task; one carrying the id of a paused task
// resumes it. The message's ContextID is set to the session's: the controller
// owns the conversation's context id, equal to the session id, and rejects any
// other value. An idle session's runtime is resumed by the send itself, and a
// send the controller did not accept goes out again (retryUnaccepted).
func (c *Client) Stream(ctx context.Context, sessionID string, msg *a2apkg.Message) iter.Seq2[a2apkg.Event, error] {
	return c.StreamWithConfig(ctx, sessionID, msg, nil)
}

// SendMessage delegates task execution and blocking behavior to the controller.
func (c *Client) SendMessage(ctx context.Context, sessionID string, message *a2apkg.Message, configuration *a2apkg.SendMessageConfig) (a2apkg.SendMessageResult, error) {
	callCtx, err := c.a2aCtx(ctx)
	if err != nil {
		return nil, err
	}
	tenant, err := c.tenant(ctx)
	if err != nil {
		return nil, err
	}
	messageCopy := *message
	messageCopy.ContextID = sessionID
	request := &a2apkg.SendMessageRequest{Tenant: tenant, Message: &messageCopy, Config: configuration}
	var result a2apkg.SendMessageResult
	err = c.retryUnaccepted(ctx, sessionID, func() error {
		var sendErr error
		result, sendErr = c.a2a.SendMessage(callCtx, request)
		return sendErr
	})
	if err != nil {
		return nil, c.mapA2AError(ctx, err)
	}
	return result, nil
}

// StreamWithConfig sends a turn with the caller's response configuration.
func (c *Client) StreamWithConfig(ctx context.Context, sessionID string, msg *a2apkg.Message, configuration *a2apkg.SendMessageConfig) iter.Seq2[a2apkg.Event, error] {
	return func(yield func(a2apkg.Event, error) bool) {
		callCtx, err := c.a2aCtx(ctx)
		if err != nil {
			yield(nil, err)
			return
		}
		tenant, err := c.tenant(ctx)
		if err != nil {
			yield(nil, err)
			return
		}
		messageCopy := *msg
		messageCopy.ContextID = sessionID
		request := &a2apkg.SendMessageRequest{Tenant: tenant, Message: &messageCopy, Config: configuration}
		err = c.retryUnaccepted(ctx, sessionID, func() error {
			first := true
			for event, err := range c.a2a.SendStreamingMessage(callCtx, request) {
				if err != nil {
					if first {
						return err
					}
					// An event arrived, so the message was accepted and never
					// goes out again.
					yield(nil, c.mapA2AError(ctx, err))
					return nil
				}
				first = false
				if !yield(event, nil) {
					return nil
				}
			}
			return nil
		})
		if err == nil {
			return
		}
		// The controller refuses an oversize request on the stream's first read.
		// The same refusal later is an event too large for this client, which is
		// not the person's message.
		if isSizeRefusal(err) {
			err = fmt.Errorf("%w: %s", ErrPayloadTooLarge, err.Error())
		}
		yield(nil, c.mapA2AError(ctx, err))
	}
}

// The waits of retryUnaccepted, those of kagent's own chat: the controller's
// retryAfterMs, doubled up to the longest wait, for sendRetryWindow.
const (
	sendRetryWindow    = 30 * time.Second
	sendRetryFirstWait = 100 * time.Millisecond
	sendRetryMaxWait   = 2 * time.Second
)

// retryUnaccepted runs send, and runs it again while the controller answers
// that it did not accept the message (reasonSendNotAccepted): the Session's
// runtime was busy with idle work, or it had crashed and the controller is
// recovering it. That answer proves nothing ran, so the same message, with the
// same message id, may go out again; no other error does. The window bounds
// the retries, not an accepted turn. Past it, the refusal is returned.
func (c *Client) retryUnaccepted(ctx context.Context, sessionID string, send func() error) error {
	deadline := time.Now().Add(sendRetryWindow)
	wait := sendRetryFirstWait
	for {
		err := send()
		if err == nil {
			return nil
		}
		metadata := refusalMetadata(err)
		if metadata["reason"] != reasonSendNotAccepted {
			return err
		}
		if ms, parseErr := strconv.Atoi(metadata["retryAfterMs"]); parseErr == nil && ms > 0 {
			wait = max(wait, time.Duration(ms)*time.Millisecond)
		}
		wait = min(wait, sendRetryMaxWait)
		if time.Now().Add(wait).After(deadline) {
			return err
		}
		c.logger.Info("a2a: the controller did not accept the message, sending it again", "session", sessionID, "state", metadata["state"], "wait", wait)
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), err)
		case <-time.After(wait):
		}
		wait *= 2
	}
}

// Subscribe yields updates for a nonterminal task. A terminal task is read
// with GetTask; SubscribeToTask may refuse it with ErrUnsupportedOperation.
func (c *Client) Subscribe(ctx context.Context, taskID a2apkg.TaskID) iter.Seq2[a2apkg.Event, error] {
	return func(yield func(a2apkg.Event, error) bool) {
		callCtx, err := c.a2aCtx(ctx)
		if err != nil {
			yield(nil, err)
			return
		}
		tenant, err := c.tenant(ctx)
		if err != nil {
			yield(nil, err)
			return
		}
		for event, err := range c.a2a.SubscribeToTask(callCtx, &a2apkg.SubscribeToTaskRequest{Tenant: tenant, ID: taskID}) {
			if err != nil {
				yield(nil, c.mapA2AError(ctx, err))
				return
			}
			if !yield(event, nil) {
				return
			}
		}
	}
}

// ListTasks lists the tasks of the agent ctx names (WithAgentRef) that the
// caller may read, filtered and paged as req asks. req's tenant is replaced by
// the agent's.
func (c *Client) ListTasks(ctx context.Context, req *a2apkg.ListTasksRequest) (*a2apkg.ListTasksResponse, error) {
	callCtx, err := c.a2aCtx(ctx)
	if err != nil {
		return nil, err
	}
	tenant, err := c.tenant(ctx)
	if err != nil {
		return nil, err
	}
	request := a2apkg.ListTasksRequest{}
	if req != nil {
		request = *req
	}
	request.Tenant = tenant
	listed, err := c.a2a.ListTasks(callCtx, &request)
	if err != nil {
		return nil, c.mapA2AError(ctx, err)
	}
	return listed, nil
}

// GetTask returns a task of the agent's, found by its id.
func (c *Client) GetTask(ctx context.Context, taskID a2apkg.TaskID) (*a2apkg.Task, error) {
	return c.GetTaskWithHistory(ctx, taskID, nil)
}

// GetTaskWithHistory retrieves at most historyLength recent task messages.
func (c *Client) GetTaskWithHistory(ctx context.Context, taskID a2apkg.TaskID, historyLength *int) (*a2apkg.Task, error) {
	callCtx, err := c.a2aCtx(ctx)
	if err != nil {
		return nil, err
	}
	tenant, err := c.tenant(ctx)
	if err != nil {
		return nil, err
	}
	task, err := c.a2a.GetTask(callCtx, &a2apkg.GetTaskRequest{Tenant: tenant, ID: taskID, HistoryLength: historyLength})
	if err != nil {
		if isMessageSizeLimit(err) {
			return nil, fmt.Errorf("%w: %s", ErrTaskTooLarge, err.Error())
		}
		return nil, c.mapA2AError(ctx, err)
	}
	return task, nil
}

// AgentCard returns the Agent Card of the Agent ctx names (WithAgentRef), as
// the caller: the controller's extended card for the Agent's tenant.
func (c *Client) AgentCard(ctx context.Context) (*a2apkg.AgentCard, error) {
	callCtx, err := c.a2aCtx(ctx)
	if err != nil {
		return nil, err
	}
	tenant, err := c.tenant(ctx)
	if err != nil {
		return nil, err
	}
	card, err := c.a2a.GetExtendedAgentCard(callCtx, &a2apkg.GetExtendedAgentCardRequest{Tenant: tenant})
	if err != nil {
		return nil, c.mapA2AError(ctx, err)
	}
	return card, nil
}

// CancelTask requests server-side cancellation and returns the updated task.
func (c *Client) CancelTask(ctx context.Context, taskID a2apkg.TaskID) (*a2apkg.Task, error) {
	callCtx, err := c.a2aCtx(ctx)
	if err != nil {
		return nil, err
	}
	tenant, err := c.tenant(ctx)
	if err != nil {
		return nil, err
	}
	task, err := c.a2a.CancelTask(callCtx, &a2apkg.CancelTaskRequest{Tenant: tenant, ID: taskID})
	if err != nil {
		return nil, c.mapA2AError(ctx, err)
	}
	return task, nil
}

// mapA2AError translates the controller's refusals into the sentinels
// channels act on; everything else passes through. A PermissionDenied is the
// caller's lack of access to the Agent ctx names (WithAgentRef) only when
// their roster does not list it: the controller reviews every turn's sender
// against the Agent, but answers a session the caller cannot reach (deleted,
// another Agent's, a share that did not come through) the same way.
func (c *Client) mapA2AError(ctx context.Context, err error) error {
	switch {
	case err == nil:
		return nil
	case refusalMetadata(err)["reason"] == reasonTurnActive:
		return fmt.Errorf("%w: %s", ErrSessionBusy, err.Error())
	case errors.Is(err, a2apkg.ErrUnauthorized):
		ref := AgentRefFromContext(ctx)
		if _, lerr := c.Agent(ctx, ref); !errors.Is(lerr, ErrAgentNotPermitted) {
			return err
		}
		return c.notPermitted(ref, err)
	default:
		return err
	}
}

// The reasons kagent gives in the ErrorInfo metadata of an
// UnsupportedOperation refusal of a send.
const (
	// reasonTurnActive: an earlier turn of the Session is still open.
	reasonTurnActive = "KAGENT_TURN_ACTIVE"
	// reasonSendNotAccepted: the message never reached the runtime and may be
	// sent again after the metadata's retryAfterMs.
	reasonSendNotAccepted = "KAGENT_SEND_NOT_ACCEPTED"
)

// refusalMetadata is the ErrorInfo metadata of an UnsupportedOperation refusal
// err, nil for any other error. The ErrorInfo's own reason is the A2A
// protocol's (UNSUPPORTED_OPERATION); kagent refines it in the metadata.
func refusalMetadata(err error) map[string]string {
	var refusal *a2apkg.Error
	if !errors.Is(err, a2apkg.ErrUnsupportedOperation) || !errors.As(err, &refusal) {
		return nil
	}
	info := refusal.ErrorInfo().Value
	if info["domain"] != a2apkg.ProtocolDomain {
		return nil
	}
	metadata, _ := info["metadata"].(map[string]string)
	return metadata
}

// isSizeRefusal reports whether err is gRPC's receive-side message-size limit.
// a2a-go turns a gRPC status it has no A2A error for, ResourceExhausted among
// them, into ErrInternalError with the status message alone, so the limit is
// known by gRPC's text. A quota or rate-limit refusal carries the same code and
// is not about size, and the controller failing to send its own first event (a
// resumed task's snapshot over its send limit, "trying to send message larger
// than max") is not the person's message either. A first event over this
// client's own receive limit would match too; the controller's send limit is
// the same 16 MiB, so it cannot send one.
func isSizeRefusal(err error) bool {
	msg := err.Error()
	return errors.Is(err, a2apkg.ErrInternalError) &&
		(strings.Contains(msg, "grpc: received message") || strings.Contains(msg, "grpc: message after decompression"))
}

// isMessageSizeLimit reports whether err is gRPC's message-size limit on
// either side of the call. a2a-go keeps only the status message of a
// ResourceExhausted, under ErrInternalError, and gRPC's text for each of its
// size limits says "larger than max".
func isMessageSizeLimit(err error) bool {
	return errors.Is(err, a2apkg.ErrInternalError) && strings.Contains(err.Error(), "larger than max")
}

// metadataPropagator forwards the request metadata and the requested
// extensions (A2A-Extensions) the server propagator recorded.
func metadataPropagator() a2aclient.CallInterceptor {
	return a2aext.NewClientPropagator(&a2aext.ClientPropagatorConfig{
		MetadataPredicate: func(context.Context, *a2apkg.AgentCard, string) bool { return true },
		HeaderPredicate: func(_ context.Context, _ *a2apkg.AgentCard, key, _ string) bool {
			return strings.EqualFold(key, a2apkg.SvcParamExtensions)
		},
	})
}
