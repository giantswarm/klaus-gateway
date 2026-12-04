package slack

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInterruptedTaskSharedRow(t *testing.T) {
	first, _ := newTestAdapter(t)
	second, _ := newTestAdapter(t)
	first.bgStopped, second.bgStopped = true, true
	second.gw = first.gw
	require.NoError(t, first.storeInterruptedTask(t.Context(), "T1", &interruptedTask{TaskID: "task-1", Channel: "C1", ChannelID: "C1"}))
	task, err := second.peekInterruptedTask(t.Context(), "C1", "T1")
	require.NoError(t, err)
	require.NotNil(t, task)
	require.Equal(t, "task-1", task.TaskID)
}
