package channels_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
)

func TestInboundMessagePreservesStoredSenderAndRecovery(t *testing.T) {
	var message channels.InboundMessage
	require.NoError(t, json.Unmarshal([]byte(`{"Subject":"U1","SenderID":"","Resume":{"slack_user":"U1","message_ts":"100.001"}}`), &message))
	require.Equal(t, "U1", message.SenderID)
	require.Equal(t, "100.001", message.Recovery["message_ts"])
	message.SenderEmail = "person@example.com"
	message.BearerToken = "fixture-person-credential"
	message.OwnerToken = "fixture-owner-credential"
	encoded, err := json.Marshal(message)
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(encoded, &fields))
	require.JSONEq(t, `"U1"`, string(fields["Subject"]))
	require.JSONEq(t, `{"slack_user":"U1","message_ts":"100.001"}`, string(fields["Resume"]))
	require.NotContains(t, fields, "SenderEmail")
	require.NotContains(t, fields, "BearerToken")
	require.NotContains(t, fields, "OwnerToken")
}
