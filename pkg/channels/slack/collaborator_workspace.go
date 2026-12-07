package slack

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

// A thread's Session in a workspace works on clones of repositories its
// initiator was allowed to read when they chose it. A collaborator's turn runs
// on that Session through its share, so the agent would show them those
// repositories whether they may read them or not: their first turn asks the
// workspace-manager, as them, whether they may (authorize_workspace, the check
// the initiator's choice passed). A pass is remembered in the thread's row
// (store.Entry.WorkspaceReaders), a name and never the grant, for as long as
// the thread keeps that workspace; anything else is answered to them alone and
// asked again on their next turn. A provider they connect first parks their
// messages in the thread's row (heldState.AwaitingWorkspaceAccess) for
// heldTTL: their next turn that passes, on any process, runs them, in order,
// before itself.

// refuseCollaboratorWorkspace refuses slackUser's turn when the thread's
// Session works in a workspace the workspace-manager does not find them able
// to read, and tells them why. Reports whether the turn was refused. The
// initiator, whose choice was authorized, a turn that makes its own workspace
// choice, a turn for another agent and a thread without a workspace are not
// asked.
func (a *Adapter) refuseCollaboratorWorkspace(ctx context.Context, msg channels.InboundMessage, slackChannel, slackUser string) (bool, error) {
	if !a.Workspaces.Enabled() || a.gw == nil || msg.Workspace != nil {
		return false, nil
	}
	row, ok, err := a.gw.ThreadRecord(ctx, ChannelName, slackChannel, msg.ThreadID)
	if err != nil {
		// A row that cannot be read is no proof of access.
		a.Logger.Warn("slack: read thread record failed, collaborator turn not passed on", "thread", msg.ThreadID, "user", slackUser, "error", err)
		a.postRefusal(ctx, slackChannel, slackUser, msg.ThreadID, storeUnavailableNotice)
		return true, nil
	}
	if !ok || !row.Workspace.Chosen() || row.AgentRef != msg.AgentRef || row.Initiator == "" || slackUser == row.Initiator ||
		slices.Contains(row.WorkspaceReaders, slackUser) {
		return a.queueWorkspaceAccessMessages(ctx, msg, slackChannel, slackUser)
	}

	workspace := row.Workspace.Name
	grant, denial := a.authorizeWorkspace(ctx, slackUser, workspace, collaboratorWorkspaceNotes)
	if !grant.IsZero() {
		a.rememberWorkspaceReader(ctx, slackChannel, msg.ThreadID, slackUser, row.Workspace)
		return a.queueWorkspaceAccessMessages(ctx, msg, slackChannel, slackUser)
	}
	a.Logger.Info("slack: collaborator turn refused on the thread's workspace", "record", "workspace_collaborator_refused", "thread", msg.ThreadID, "user", slackUser, "workspace", workspace)
	if len(denial.connect) == 0 {
		text := denial.text
		if denial.refused {
			text += fmt.Sprintf(collaboratorWorkspaceOwnTail, a.slashCommand())
		}
		held, err := a.takeWorkspaceAccessMessages(ctx, slackChannel, msg.ThreadID, slackUser)
		if err != nil {
			a.Logger.Warn("slack: collaborator's parked messages not dropped; they expire", "thread", msg.ThreadID, "user", slackUser, "error", err)
		}
		if len(held) > 0 {
			text += collaboratorWorkspaceHeldDroppedTail
		}
		a.postRefusal(ctx, slackChannel, slackUser, msg.ThreadID, text)
		return true, nil
	}
	dropped, err := a.parkForWorkspaceAccess(ctx, msg, slackChannel, slackUser)
	if err != nil {
		a.Logger.Warn("slack: collaborator's message not parked, the thread state could not be written", "thread", msg.ThreadID, "user", slackUser, "error", err)
		a.postRefusal(ctx, slackChannel, slackUser, msg.ThreadID, storeUnavailableNotice)
		return true, err
	}
	if dropped {
		a.notifyParkedDrop(ctx, slackChannel, msg.ThreadID, slackUser)
	}
	a.postWorkspaceConnectPrompts(ctx, slackChannel, msg.ThreadID, slackUser, workspace, denial.connect, collaboratorWorkspaceConnectTail)
	return true, errInputMoved
}

// parkForWorkspaceAccess parks msg of slackUser in the thread's row until
// their turn passes the workspace check. Past maxParkedMessages their oldest
// parked messages go (dropped).
func (a *Adapter) parkForWorkspaceAccess(ctx context.Context, msg channels.InboundMessage, slackChannel, slackUser string) (dropped bool, err error) {
	now := time.Now()
	err = a.updateHeld(ctx, slackChannel, msg.ThreadID, func(_ store.Entry, _ bool, h *heldState) bool {
		dropped = h.AwaitingWorkspaceAccess.park(slackUser, heldMessageOf(msg, slackChannel, now))
		h.unqueue(msg.MessageID)
		return true
	})
	return dropped, err
}

// takeWorkspaceAccessMessages takes slackUser's messages parked until they
// pass the workspace check out of the thread's row and returns them, in
// arrival order, without the expired ones. Of two processes taking them, one
// gets them.
func (a *Adapter) takeWorkspaceAccessMessages(ctx context.Context, slackChannel, threadID, slackUser string) ([]heldMessage, error) {
	now := time.Now()
	var held []heldMessage
	err := a.updateHeld(ctx, slackChannel, threadID, func(_ store.Entry, _ bool, h *heldState) bool {
		held = nil
		if len(h.AwaitingWorkspaceAccess[slackUser]) == 0 {
			return false
		}
		held = h.AwaitingWorkspaceAccess.take(slackUser, now)
		return true
	})
	return held, err
}

// queueWorkspaceAccessMessages atomically moves the sender's parked messages
// and msg into the inbox. errInputMoved prevents settling the requeued input.
func (a *Adapter) queueWorkspaceAccessMessages(ctx context.Context, msg channels.InboundMessage, slackChannel, slackUser string) (bool, error) {
	queued := false
	now := time.Now()
	err := a.updateHeld(ctx, slackChannel, msg.ThreadID, func(_ store.Entry, _ bool, h *heldState) bool {
		queued = false
		hadParked := len(h.AwaitingWorkspaceAccess[slackUser]) > 0
		held := h.AwaitingWorkspaceAccess.take(slackUser, now)
		if len(held) == 0 {
			return hadParked
		}
		held = append(held, heldMessageOf(msg, slackChannel, now))
		h.prependHeld(held, "")
		queued = true
		return true
	})
	if err != nil {
		a.Logger.Warn("slack: collaborator's parked messages not read; they wait for the next turn", "thread", msg.ThreadID, "user", slackUser, "error", err)
		return true, err
	}
	if !queued {
		return false, nil
	}
	a.Logger.Info("slack: collaborator's held messages queued after connecting", "record", "workspace_collaborator_held_run", "thread", msg.ThreadID, "user", slackUser)
	a.kickInbox(slackChannel, msg.ThreadID)
	return true, errInputMoved
}

// rememberWorkspaceReader records slackUser as able to read the thread's
// workspace, unless the thread changed it meanwhile.
func (a *Adapter) rememberWorkspaceReader(ctx context.Context, slackChannel, threadID, slackUser string, checked *store.WorkspaceChoice) {
	err := a.gw.UpdateThreadRecord(ctx, ChannelName, slackChannel, threadID, func(e *store.Entry, found bool) bool {
		if !found || !e.Workspace.Equal(checked) || slices.Contains(e.WorkspaceReaders, slackUser) {
			return false
		}
		e.WorkspaceReaders = append(e.WorkspaceReaders, slackUser)
		return true
	})
	if err != nil {
		// Their next turn asks again.
		a.Logger.Warn("slack: remember workspace reader failed", "thread", threadID, "user", slackUser, "error", err)
	}
}
