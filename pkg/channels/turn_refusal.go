package channels

import (
	"errors"
	"strings"

	pkga2a "github.com/giantswarm/klaus-gateway/pkg/a2a"
)

// TurnRefusal names why the platform declined a turn before the agent saw
// it: an answer about the person, the agent or the thread that the thread is
// told about, not a failure of the platform. A refused turn is logged at Info
// and ends with its own outcome.
type TurnRefusal string

const (
	// TurnNotRefused is the refusal of a turn that was not refused: it went
	// through, or it failed.
	TurnNotRefused TurnRefusal = ""
	// RefusedNotPermitted: the person may not use the agent. Its outcome
	// stays send_failed with the policy failure class.
	RefusedNotPermitted TurnRefusal = "not_permitted"
	// RefusedShare: a collaborator's turn the thread's Session could not be
	// opened to: the controller refused to share it, or the share needs the
	// initiator's sign-in.
	RefusedShare TurnRefusal = "share"
	// RefusedStart: the Session start was refused with a reason: the Agent
	// cannot run, it or its organization is not there, or its namespace is
	// in none of the person's organizations.
	RefusedStart TurnRefusal = "start"
)

// ClassifyRefusal returns the refusal err is, TurnNotRefused for nil and for
// a failure. An organization lookup agent-manager did not answer is a
// failure, not a refusal: its cause is the platform's. So is a start refused
// for the request id of a deleted Session (StartRefusalReason) and a start
// agent-manager refused for a cause of its own (pkga2a.StartRefusedError,
// FailureSessionStart).
func ClassifyRefusal(err error) TurnRefusal {
	if err == nil {
		return TurnNotRefused
	}
	if errors.Is(err, pkga2a.ErrAgentNotPermitted) {
		return RefusedNotPermitted
	}
	if _, ok := pkga2a.ShareRefusal(err); ok || errors.Is(err, ErrShareUnavailable) {
		return RefusedShare
	}
	var lookup *pkga2a.OrganizationLookupError
	if errors.As(err, &lookup) && lookup.Cause != nil {
		return TurnNotRefused
	}
	if _, ok := StartRefusalReason(err); ok {
		return RefusedStart
	}
	return TurnNotRefused
}

// Outcome is the outcome a turn whose send ended with refusal r is recorded
// under.
func (r TurnRefusal) Outcome() string {
	switch r {
	case RefusedShare:
		return OutcomeShareRefused
	case RefusedStart:
		return OutcomeStartRefused
	}
	return OutcomeSendFailed
}

// StartRefusalReason is the reason a refused Session start gives, on one
// line and without its final period, when err is one: agent-manager's, the
// controller's or the organization lookup's own sentence. A start refused
// because its request id belongs to a deleted Session is not one: it says
// nothing about the agent, and the thread's next start takes a new request id
// (FailureSessionDeleted).
func StartRefusalReason(err error) (string, bool) {
	if errors.Is(err, pkga2a.ErrRequestOfDeletedSession) {
		return "", false
	}
	var unavailable *pkga2a.AgentUnavailableError
	var notFound *pkga2a.AgentNotFoundError
	var lookup *pkga2a.OrganizationLookupError
	var reason string
	switch {
	case errors.As(err, &unavailable):
		reason = unavailable.Reason
	case errors.As(err, &notFound):
		reason = notFound.Reason
	case errors.As(err, &lookup):
		reason = lookup.Reason
	default:
		return "", false
	}
	reason = strings.TrimSuffix(strings.Join(strings.Fields(reason), " "), ".")
	return reason, reason != ""
}
