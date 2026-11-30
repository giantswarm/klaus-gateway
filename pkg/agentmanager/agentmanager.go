// Package agentmanager starts kagent Sessions through agent-manager's
// start_session tool, called through muster as the person behind the turn.
// agent-manager creates the Session as that person, after the checks every
// surface shares (a workspace grant names its caller), so the gateway never
// creates a Session at the controller itself.
//
// The tool is reached by its aggregated name, the configured prefix joined
// with the tool's own name (x_agent-manager_start_session).
//
// An organization's agent is started by the organization's name, which
// agent-manager 4.0.0 and later take: the Starter's Target learns the
// organization from agent-manager's list_organizations, as the person, once
// for each start.
package agentmanager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	pkga2a "github.com/giantswarm/klaus-gateway/pkg/a2a"
	"github.com/giantswarm/klaus-gateway/pkg/muster"
	"github.com/giantswarm/klaus-gateway/pkg/workspaces"
)

// agent-manager's tools, by their own names.
const (
	toolStartSession      = "start_session"
	toolListOrganizations = "list_organizations"
)

// ToolCaller calls a muster tool as the person whose bearer token it is
// given. *muster.Client satisfies it.
type ToolCaller interface {
	CallTool(ctx context.Context, bearer, tool string, args map[string]any) (muster.Result, error)
}

// idempotentCaller is a ToolCaller that hands the answer of an accepted
// retry to the identical call that follows it. *muster.Client satisfies it.
type idempotentCaller interface {
	CallIdempotent(ctx context.Context, bearer, tool string, args map[string]any) (muster.Result, error)
}

// Starter starts Sessions through agent-manager's start_session. It satisfies
// pkga2a.SessionStarter.
type Starter struct {
	tools             ToolCaller
	tool              string
	listOrganizations string
	platform          []string
}

var _ pkga2a.SessionStarter = (*Starter)(nil)

// Options are a Starter's settings beyond its tools.
type Options struct {
	// PlatformNamespaces are the installation's own platform namespaces: an
	// Agent there is no organization's, so its Session starts by namespace
	// without asking agent-manager for the person's organizations.
	PlatformNamespaces []string
}

// New returns a Starter that calls prefix + start_session through tools.
func New(tools ToolCaller, prefix string, opts Options) *Starter {
	return &Starter{
		tools:             tools,
		tool:              prefix + toolStartSession,
		listOrganizations: prefix + toolListOrganizations,
		platform:          slices.Clone(opts.PlatformNamespaces),
	}
}

// Target is how a start names the Agent namespace/name, asked as the person
// bearer belongs to: the Agent of a platform namespace by its namespace, any
// other Agent by the name of its organization (organizationOf). Its refusals
// are those of organizationOf.
func (s *Starter) Target(ctx context.Context, bearer, namespace, name string) (pkga2a.SessionTarget, error) {
	organization, err := s.organizationOf(ctx, bearer, namespace, name)
	if err != nil {
		return pkga2a.SessionTarget{}, err
	}
	return pkga2a.SessionTarget{Namespace: namespace, Name: name, Organization: organization}, nil
}

// StartSession starts the Session of a conversation with the Agent target
// names as the person bearer belongs to, keyed by requestID and
// named name (empty: unnamed), in the workspace a non-zero grant admits the
// person to (start_session's workspaceGrant), else in none (noWorkspace). It sends no message: the gateway
// sends the turn itself. agent-manager's refusals map onto the a2a errors a channel
// renders: an Agent that cannot run onto pkga2a.AgentUnavailableError, a
// caller muster or the controller does not know onto pkga2a.ErrNoIdentity, an
// unknown Agent onto pkga2a.ErrAgentUnknown, an Agent the caller may not use
// onto pkga2a.ErrAgentNotPermitted, a refused name onto
// pkga2a.ErrInvalidSessionName. The sign-in muster asks for first (the person
// has not connected a server the start goes through) is a
// pkga2a.ConnectRequiredError.
//
// A target with an organization names the Agent by the organization's name
// and its own (start_session's organization and name); any other by namespace
// and name.
func (s *Starter) StartSession(ctx context.Context, bearer string, target pkga2a.SessionTarget, requestID, sessionName string, grant workspaces.Grant) (pkga2a.Session, error) {
	ref := target.Namespace + "/" + target.Name
	organization := target.Organization
	args := map[string]any{"name": target.Name, "requestId": requestID}
	if organization != "" {
		args["organization"] = organization
	} else {
		args["namespace"] = target.Namespace
	}
	if sessionName != "" {
		args["sessionName"] = sessionName
	}
	// A start without a grant says so: agent-manager otherwise starts it in
	// the Agent's default workspace, which only a grant the gateway asked for
	// as the person may do.
	if grant.IsZero() {
		args["noWorkspace"] = true
	} else {
		args["workspaceGrant"] = grant.Token()
	}
	// start_session is idempotent per request id, and the held message is
	// replayed after the accepted retry of a start muster asked approval for
	// already ran it: that replay gets the retry's answer, not a second ask.
	call := s.tools.CallTool
	if idempotent, ok := s.tools.(idempotentCaller); ok {
		call = idempotent.CallIdempotent
	}
	res, err := call(ctx, bearer, s.tool, args)
	if err != nil {
		if tokenRefused(err) {
			return pkga2a.Session{}, fmt.Errorf("%w: muster refused the caller's token for %s: %v", pkga2a.ErrNoIdentity, s.tool, err)
		}
		return pkga2a.Session{}, fmt.Errorf("agentmanager: start a Session of %s: %w", ref, err)
	}
	if res.SignIn != nil {
		return pkga2a.Session{}, &pkga2a.ConnectRequiredError{SignIn: res.SignIn}
	}
	if callerUnauthenticated(res) {
		return pkga2a.Session{}, &pkga2a.TokenRefusedError{Reason: res.Text}
	}
	if !res.Dispatched {
		return pkga2a.Session{}, fmt.Errorf("agentmanager: start a Session of %s: muster did not run %s: %s", ref, s.tool, res.Text)
	}
	if res.IsError {
		return pkga2a.Session{}, refusal(ref, res.Text)
	}
	var out struct {
		// Organization is the organization agent-manager started the
		// Session in, when it started it by one.
		Organization string `json:"organization"`
		Session      *struct {
			ID        string `json:"id"`
			State     string `json:"state"`
			ContextID string `json:"contextId"`
			Failure   *struct {
				Reason  string `json:"reason"`
				Message string `json:"message"`
			} `json:"failure"`
		} `json:"session"`
	}
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		return pkga2a.Session{}, fmt.Errorf("agentmanager: start a Session of %s: decode the answer of %s: %w", ref, s.tool, err)
	}
	if out.Session == nil || out.Session.ID == "" {
		return pkga2a.Session{}, fmt.Errorf("agentmanager: start a Session of %s: %s answered no session id", ref, s.tool)
	}
	// An agent-manager that does not take organization (another replica
	// mid-rollout, a rollback since the lookup) drops it and starts the Agent
	// of that name in its default namespace: the answer then names no
	// organization, and the turn must not go to that Session.
	if organization != "" && out.Organization != organization {
		return pkga2a.Session{}, fmt.Errorf("agentmanager: start a Session of %s: %s started Session %s not in organization %s but in %q; nothing is sent to it", ref, s.tool, out.Session.ID, organization, out.Organization)
	}
	// The routing store keeps the session id alone and every later turn names
	// it as the message's context id, so the two must be the same.
	if c := out.Session.ContextID; c != "" && c != out.Session.ID {
		return pkga2a.Session{}, fmt.Errorf("agentmanager: start a Session of %s: the controller returned context id %s for session %s", ref, c, out.Session.ID)
	}
	session := pkga2a.Session{ID: out.Session.ID, State: out.Session.State}
	if f := out.Session.Failure; f != nil {
		session.Failure = f.Message
		if session.Failure == "" {
			session.Failure = f.Reason
		}
	}
	return session, nil
}

// organizationOf is the name of the organization whose Agent Platform
// namespace namespace is, for the start of the Agent namespace/name; "" for a
// platform namespace, which starts by namespace and asks nothing.
//
// The organizations are agent-manager's list_organizations, asked as the
// person, never derived from the namespace's name. Nothing is cached: an
// organization is looked up again for every Session start (the gateway's
// unnamed retry of a start takes the start's Target), so a namespace that
// changed hands never sends a start to another organization.
//
// A lookup that does not answer, or whose answer lists no organization of the
// person's with namespace, refuses the start with a
// pkga2a.OrganizationLookupError: agent-manager takes namespace for its
// platform namespaces only. A refused token (muster's or agent-manager's) and
// a sign-in muster asks for are returned as the start would meet them.
func (s *Starter) organizationOf(ctx context.Context, bearer, namespace, name string) (string, error) {
	if namespace == "" || slices.Contains(s.platform, namespace) {
		return "", nil
	}
	ref := namespace + "/" + name
	unanswered := func(cause error) error {
		return &pkga2a.OrganizationLookupError{Ref: ref, Reason: "the organization of the agent's namespace " + namespace + " could not be looked up at agent-manager", Cause: cause}
	}
	res, err := s.tools.CallTool(ctx, bearer, s.listOrganizations, nil)
	switch {
	case err != nil && tokenRefused(err):
		return "", fmt.Errorf("%w: muster refused the caller's token for %s: %v", pkga2a.ErrNoIdentity, s.listOrganizations, err)
	case err != nil:
		return "", unanswered(err)
	case res.SignIn != nil:
		return "", &pkga2a.ConnectRequiredError{SignIn: res.SignIn}
	case callerUnauthenticated(res):
		return "", &pkga2a.TokenRefusedError{Reason: res.Text}
	case res.Dispatched && res.IsError && errors.Is(refusal(ref, res.Text), pkga2a.ErrNoIdentity):
		// agent-manager's own refusal of the caller is a sign-in, as on the
		// start.
		return "", refusal(ref, res.Text)
	case !res.Dispatched || res.IsError:
		return "", unanswered(fmt.Errorf("%s answered: %s", s.listOrganizations, res.Text))
	}
	var listing struct {
		Organizations []struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
		} `json:"organizations"`
	}
	if err := json.Unmarshal([]byte(res.Text), &listing); err != nil {
		return "", unanswered(fmt.Errorf("decode the answer of %s: %w", s.listOrganizations, err))
	}
	for _, organization := range listing.Organizations {
		if organization.Namespace == namespace && organization.Name != "" {
			return organization.Name, nil
		}
	}
	return "", &pkga2a.OrganizationLookupError{Ref: ref, Reason: "the agent's namespace " + namespace + " is in none of your organizations"}
}

func callerUnauthenticated(result muster.Result) bool {
	if result.Dispatched || !result.IsError {
		return false
	}
	var refusal struct {
		Status string `json:"status"`
	}
	return json.Unmarshal(result.Structured, &refusal) == nil && refusal.Status == "unauthenticated"
}

// tokenRefused reports whether muster refused the caller's token.
func tokenRefused(err error) bool {
	var httpErr *muster.HTTPError
	return errors.As(err, &httpErr) && (httpErr.Status == http.StatusUnauthorized || httpErr.Status == http.StatusForbidden)
}

// refusal maps start_session's error answer, "<code>: <reason>", onto the a2a
// errors. The codes are agent-manager's: conflict is the controller's
// FailedPrecondition (the Agent has no ready revision) or an organization
// that cannot take Sessions (its Agent Platform is not enabled, or not ready
// yet), not_found an unknown Agent or organization, forbidden its
// PermissionDenied (the caller may not use the Agent), unauthenticated and
// auth_required a caller it cannot act as.
func refusal(ref, text string) error {
	code, reason, _ := strings.Cut(text, ": ")
	switch code {
	case "conflict":
		return &pkga2a.AgentUnavailableError{Ref: ref, Reason: controllerReason(reason)}
	case "unauthenticated", "auth_required":
		return fmt.Errorf("%w: agent-manager: %s", pkga2a.ErrNoIdentity, reason)
	case "not_found":
		return &pkga2a.AgentNotFoundError{Ref: ref, Reason: reason}
	case "forbidden":
		return fmt.Errorf("%w: agent-manager: %s", pkga2a.ErrAgentNotPermitted, reason)
	case "invalid_request":
		return fmt.Errorf("%w: agent-manager: %s", pkga2a.ErrInvalidSessionName, reason)
	}
	return fmt.Errorf("agentmanager: start a Session of %s: %s", ref, text)
}

// controllerReason is the controller's own sentence out of agent-manager's
// "conflict: kagent: a session of agent <ref>: <sentence>".
func controllerReason(reason string) string {
	if i := strings.LastIndex(reason, ": "); i >= 0 && strings.Contains(reason[:i], "kagent: ") {
		return reason[i+2:]
	}
	return reason
}
