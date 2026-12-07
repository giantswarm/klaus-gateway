package channels

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	pkga2a "github.com/giantswarm/klaus-gateway/pkg/a2a"
)

func TestClassifyRefusal(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		want    TurnRefusal
		outcome string
	}{
		{"nil", nil, TurnNotRefused, OutcomeSendFailed},
		{"failure", errors.New("rpc error: code = Unavailable desc = connection refused"), TurnNotRefused, OutcomeSendFailed},
		{"not permitted", fmt.Errorf("send: %w", &pkga2a.AgentNotPermittedError{Ref: "org-acme/billing"}), RefusedNotPermitted, OutcomeSendFailed},
		{"share refused", &pkga2a.ShareRefusedError{SessionID: "s-1", Reason: "cannot be shared"}, RefusedShare, OutcomeShareRefused},
		{"share unavailable", fmt.Errorf("send: %w", ErrShareUnavailable), RefusedShare, OutcomeShareRefused},
		{"agent unavailable", &pkga2a.AgentUnavailableError{Ref: "billing", Reason: "not ready"}, RefusedStart, OutcomeStartRefused},
		{"agent not found", fmt.Errorf("start: %w", &pkga2a.AgentNotFoundError{Ref: "agents-acme/billing", Reason: "organization acme not found"}), RefusedStart, OutcomeStartRefused},
		{"no organization of the caller's", &pkga2a.OrganizationLookupError{Ref: "agents-acme/billing", Reason: "not one of your organizations"}, RefusedStart, OutcomeStartRefused},
		{"organization lookup unanswered", &pkga2a.OrganizationLookupError{Ref: "agents-acme/billing", Reason: "could not be looked up", Cause: errors.New("connection refused")}, TurnNotRefused, OutcomeSendFailed},
		{"start refused without a reason", &pkga2a.AgentNotFoundError{Ref: "billing"}, TurnNotRefused, OutcomeSendFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ClassifyRefusal(tc.err)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.outcome, got.Outcome())
		})
	}
}

func TestStartRefusalReason(t *testing.T) {
	reason, ok := StartRefusalReason(fmt.Errorf("start: %w", &pkga2a.AgentUnavailableError{Ref: "billing", Reason: "organization acme is not ready yet:\n try again shortly."}))
	require.True(t, ok)
	require.Equal(t, "organization acme is not ready yet: try again shortly", reason)

	_, ok = StartRefusalReason(&pkga2a.AgentUnavailableError{Ref: "billing", Reason: " \n"})
	require.False(t, ok)
	_, ok = StartRefusalReason(errors.New("session busy"))
	require.False(t, ok)
}
