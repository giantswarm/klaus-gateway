package slack

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

func TestThreadIdentity_IndependentTurnsAndStops(t *testing.T) {
	adapter, _ := newTestAdapter(t)
	const thread = "100.000"
	require.True(t, adapter.acquireThread(t.Context(), "C1", thread))
	require.True(t, adapter.acquireThread(t.Context(), "C2", thread))
	first, finishFirst := adapter.registerTurn(t.Context(), "C1", thread)
	defer finishFirst()
	second, finishSecond := adapter.registerTurn(t.Context(), "C2", thread)
	defer finishSecond()
	require.True(t, adapter.stopThread(t.Context(), "C1", thread))
	require.Error(t, first.Err())
	require.NoError(t, second.Err())
	ready := make(chan struct{})
	adapter.whenThreadIdle("C2", thread, func() { close(ready) })
	adapter.releaseThread("C1", thread)
	select {
	case <-ready:
		t.Fatal("releasing C1 released C2's turn")
	default:
	}
	adapter.releaseThread("C2", thread)
	select {
	case <-ready:
	case <-time.After(flowWait):
		t.Fatal("C2's waiter did not run")
	}
}

func TestThreadIdentity_PendingStatePersistsOnlyInItsChannel(t *testing.T) {
	adapter, _ := newTestAdapter(t)
	const thread = "100.000"
	for _, channel := range []string{"C1", "C2"} {
		message := channels.InboundMessage{Channel: ChannelName, ChannelID: channel, ThreadID: thread, SenderID: "U1", Text: "input-" + channel}
		storeTask(t, adapter, thread, &interruptedTask{TaskID: "task-" + channel, Channel: channel, ChannelID: channel})
		require.NoError(t, adapter.openWorkspaceChoice(t.Context(), thread, &workspaceChoice{SlackChannel: channel, StoredAt: time.Now(), Messages: []heldMessage{heldMessageOf(message, channel, time.Now())}}))
		adapter.parkPendingLogin("U1", &pendingLoginReq{msg: message, slackChannel: channel})
		adapter.parkUntilAllowed(thread, "U2", &pendingAccessReq{msg: message, slackChannel: channel})
		_, err := adapter.parkUntilWorkspaceReader(t.Context(), message, channel, "U1")
		require.NoError(t, err)
	}
	for _, channel := range []string{"C1", "C2"} {
		require.NoError(t, adapter.writeHeld(t.Context(), channel, thread))
		entry, found, err := adapter.gw.ThreadRecord(t.Context(), ChannelName, channel, thread)
		require.NoError(t, err)
		require.True(t, found)
		var held heldState
		require.NoError(t, json.Unmarshal(entry.Held, &held))
		require.Equal(t, "task-"+channel, held.Interrupted.Task.TaskID)
		require.Equal(t, "input-"+channel, held.AwaitingLink["U1"][0].Msg.Text)
		require.Equal(t, "input-"+channel, held.AwaitingAccess["U2"][0].Msg.Text)
		require.Equal(t, channel, held.AwaitingWorkspace.SlackChannel)
		require.Equal(t, channel, held.AwaitingWorkspaceReader["U1"][0].SlackChannel)
	}
	require.Equal(t, "task-C1", takeTask(t, adapter, "C1", thread).TaskID)
	require.True(t, adapter.hasInterruptedTask(t.Context(), "C2", thread))
	require.Len(t, adapter.takePendingAccess("C1", thread, "U2"), 1)
	require.Len(t, adapter.takePendingAccess("C2", thread, "U2"), 1)
	require.Len(t, adapter.takePendingLogin("U1"), 2)
	for _, channel := range []string{"C1", "C2"} {
		held, err := adapter.takeAwaitingWorkspaceReader(t.Context(), channel, thread, "U1")
		require.NoError(t, err)
		require.Len(t, held, 1)
	}
	first, err := adapter.peekWorkspaceChoice(t.Context(), "C1", thread)
	require.NoError(t, err)
	require.NotNil(t, first)
	_, taken, err := adapter.takeWorkspaceChoice(t.Context(), thread, first)
	require.NoError(t, err)
	require.True(t, taken)
	second, err := adapter.peekWorkspaceChoice(t.Context(), "C2", thread)
	require.NoError(t, err)
	require.NotNil(t, second)
}

func TestThreadIdentity_PromptAnchorsAndSessionConnectsAreIndependent(t *testing.T) {
	adapter := &Adapter{}
	const thread = "100.000"
	for _, channel := range []string{"C1", "C2"} {
		adapter.recordSignInAnchor(channel, "U1", thread, signInAnchor{channel: channel, ephemeral: true, promptID: channel})
		adapter.recordSignInDM(channel, "U1", thread, signInAnchor{channel: "D1", ts: channel, dm: true})
		adapter.recordSessionConnect("U1", thread, sessionConnectSurfaces{channel: channel, lineTS: channel})
	}
	adapter.recordSignInClick("C1", "U1", encodeSignInValue(thread, "C1"), "https://example.test/response")
	anchors := adapter.takeSignInAnchors("U1")
	require.Len(t, anchors, 4)
	for _, anchor := range anchors {
		if anchor.ephemeral {
			require.Equal(t, anchor.originChannel == "C1", anchor.responseURL != "")
		}
	}
	first, found := adapter.takeSessionConnect("C1", "U1", thread)
	require.True(t, found)
	require.Equal(t, "C1", first.channel)
	second, found := adapter.takeSessionConnect("C2", "U1", thread)
	require.True(t, found)
	require.Equal(t, "C2", second.channel)
}

func TestThreadIdentity_UsageTitlesAndToolLogsAreIndependent(t *testing.T) {
	adapter := &Adapter{}
	const thread = "100.000"
	for index, channel := range []string{"C1", "C2"} {
		adapter.recordTurnUsage(thread, channel, channels.TurnUsage{TotalTokens: index + 1})
		adapter.storeSessionTitle(channel, thread, "title-"+channel)
		require.Equal(t, 1, adapter.beginToolLogTurn(channel, thread))
		adapter.appendToolLog(channel, thread, toolLogEntry{name: channel, turn: 1})
		require.True(t, markOnce(&adapter.seenThreadsMu, &adapter.seenThreads, slackThreadKey(channel, thread), threadStateTTL))
	}
	for index, channel := range []string{"C1", "C2"} {
		require.Equal(t, index+1, adapter.threadUsage[slackThreadKey(channel, thread)].value.session.TotalTokens)
		require.Equal(t, "title-"+channel, adapter.takeSessionTitle(channel, thread))
		entries, _ := adapter.toolLogSnapshot(channel, thread)
		require.Len(t, entries, 1)
		require.Equal(t, channel, entries[0].name)
	}
	view := inspectionView("C2", thread, nil, nil)
	var state inspectViewState
	require.NoError(t, json.Unmarshal([]byte(view[bkPrivateMetadata].(string)), &state))
	require.Equal(t, "C2", state.Channel)
}

func TestThreadIdentity_RestorationDiscardsForeignState(t *testing.T) {
	adapter, _ := newTestAdapter(t)
	const thread = "100.000"
	message := channels.InboundMessage{Channel: ChannelName, ChannelID: "C2", ThreadID: thread, SenderID: "U1", Text: "foreign input"}
	held := heldMessageOf(message, "C2", time.Now())
	state := heldState{
		AwaitingLink:            map[string][]heldMessage{"U1": {held}},
		AwaitingAccess:          map[string][]heldMessage{"U1": {held}},
		Interrupted:             &heldTask{Task: interruptedTask{TaskID: "foreign-task", Channel: "C2", ChannelID: "C2"}, StoredAt: time.Now()},
		AwaitingWorkspace:       &workspaceChoice{SlackChannel: "C2", StoredAt: time.Now(), Messages: []heldMessage{held}},
		AwaitingWorkspaceReader: map[string][]heldMessage{"U1": {held}},
	}
	raw, err := state.marshal()
	require.NoError(t, err)
	require.NoError(t, adapter.gw.UpdateThreadRecord(t.Context(), ChannelName, "C1", thread, func(entry *store.Entry, _ bool) bool {
		entry.AgentRef, entry.Held = "worker", raw
		return true
	}))
	adapter.Open()
	select {
	case <-*adapter.heldRestored.Load():
	case <-time.After(flowWait):
		t.Fatal("held state was not restored")
	}
	require.True(t, adapter.heldSnapshot("C1", thread).empty())
	require.True(t, adapter.heldSnapshot("C2", thread).empty())
}
