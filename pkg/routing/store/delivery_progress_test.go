package store_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

func TestEntryDeliveryProgressPreservesStoredFormat(t *testing.T) {
	raw := `{"agent_ref":"kagent/sre-agent","task_id":"task-7","resume":{"slack_user":"U1"},"delivered":{"text_len":5,"stream_ts":"1.2","stream_len":5,"tool_steps":3,"open_step_id":"step-3","open_step_title":"Kubernetes list"}}`

	var e store.Entry
	require.NoError(t, json.Unmarshal([]byte(raw), &e))
	require.Equal(t, "task-7", e.TaskID)
	require.Equal(t, store.DeliveryProgress{TextLen: 5, StreamTS: "1.2", StreamLen: 5}, e.DeliveryProgress)
	require.Equal(t, map[string]string{"slack_user": "U1"}, e.Recovery)
	encoded, err := json.Marshal(e)
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(encoded, &fields))
	require.JSONEq(t, `{"text_len":5,"stream_ts":"1.2","stream_len":5}`, string(fields["delivered"]))
	require.JSONEq(t, `{"slack_user":"U1"}`, string(fields["resume"]))
}
