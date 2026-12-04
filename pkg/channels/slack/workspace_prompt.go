package slack

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	pkga2a "github.com/giantswarm/klaus-gateway/pkg/a2a"
	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/muster"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
	"github.com/giantswarm/klaus-gateway/pkg/workspaces"
)

// A thread whose Session is about to start without a workspace choice asks
// its initiator once which workspace the Session works in, or none. Nothing is
// read from the message: the offer is the initiator's workspaces, the choice is
// their click. The messages that arrive meanwhile are held with the prompt in
// the thread's row (heldState.AwaitingWorkspace), so a restart between the prompt and
// the click loses none of them.
//
// An agent with a default workspace asks nobody: its Session starts in the
// default, through the same choice the initiator's click makes, with no
// prompt posted. The `/swarmgeist` picker chooses another.

// workspaceChoice is a thread's open workspace choice: whose choice it is, the
// message it was posted in, and the messages held until the choice, the first
// of them the one that started the thread. StoredAt runs heldTTL, across a
// restart too.
//
// ChoosingSince is set from the initiator's click until the first message
// has run: the prompt stays open meanwhile, so what arrives before the
// Session is bound waits behind it instead of being asked again. A choice
// whose process died stays claimed for workspaceChoosingTimeout at most.
type workspaceChoice struct {
	Initiator    string        `json:"initiator"`
	SlackChannel string        `json:"slack_channel"`
	PromptTS     string        `json:"prompt_ts,omitempty"`
	Messages     []heldMessage `json:"messages"`
	StoredAt     time.Time     `json:"stored_at"`
	// Retry is the workspace that waited on a provider the initiator had not
	// connected: their next mention chooses it again.
	Retry string `json:"retry,omitempty"`
	// Default is the agent's default workspace this prompt chooses without
	// being posted; "" for a prompt the initiator answers.
	Default       string    `json:"default,omitempty"`
	ChoosingSince time.Time `json:"choosing_since,omitzero"`
}

// workspaceChoosingTimeout bounds a claimed choice: the workspace check and
// the first message's turn.
const workspaceChoosingTimeout = workspaceAuthorizeTimeout + maxTurnDuration

// choosing reports whether a click claimed p and may still be making the
// choice.
func (p *workspaceChoice) choosing(now time.Time) bool {
	return !p.ChoosingSince.IsZero() && now.Sub(p.ChoosingSince) <= workspaceChoosingTimeout
}

func (p *workspaceChoice) expired(now time.Time) bool {
	return !p.choosing(now) && now.Sub(p.StoredAt) > heldTTL
}

// is reports whether p is the choice opened as other: a choice is known by
// the time it was opened.
func (p *workspaceChoice) is(other *workspaceChoice) bool {
	return p != nil && other != nil && p.StoredAt.Equal(other.StoredAt)
}

// park appends m to p; past maxParkedPerSender the oldest messages but the
// first go, and dropped says so.
func (p *workspaceChoice) park(m heldMessage) (dropped bool) {
	p.Messages = append(p.Messages, m)
	if len(p.Messages) > maxParkedPerSender {
		p.Messages = append(p.Messages[:1], lastN(p.Messages[1:], maxParkedPerSender-1)...)
		return true
	}
	return false
}

// workspaceListTimeout bounds the listing of the initiator's workspaces, which
// sits before the thread's first turn.
const workspaceListTimeout = 10 * time.Second

// workspaceAuthorizeTimeout bounds authorize_workspace on a choice.
const workspaceAuthorizeTimeout = 15 * time.Second

// workspaceOptionsMax is Slack's bound on the options of one static select.
const workspaceOptionsMax = 100

// parkUntilWorkspaceChosen parks msg behind the thread's workspace prompt and reports
// whether it did. A prompt that is open holds every message of the thread. A
// message of the initiator whose thread has no Session and no choice yet, and
// that makes no choice itself, chooses the agent's default workspace when it
// has one, and otherwise opens one when the initiator has workspaces to pick
// from; without any, or when they cannot be listed, the Session starts
// without one and nobody is asked. A listing muster answers with its sign-in
// challenge for the workspace-manager (the person has not granted its App)
// holds msg behind that server's Connect prompt instead, as a Session start's
// challenge does; once connected, the replay lists again. The caller holds
// the thread's slot.
func (a *Adapter) parkUntilWorkspaceChosen(ctx context.Context, msg channels.InboundMessage, slackChannel, slackUser, initiator string) bool {
	if !a.Workspaces.Enabled() || msg.Workspace != nil || msg.TaskID != "" {
		return false
	}
	now := time.Now()
	open, parked, dropped, err := a.parkBehindWorkspaceChoice(ctx, msg, slackChannel, now)
	if err != nil {
		a.Logger.Warn("slack: read of the thread's workspace choice failed, the message runs without it", "thread", msg.ThreadID, "error", err)
		return false
	}
	if parked {
		if dropped {
			a.notifyParkedDrop(ctx, slackChannel, msg.ThreadID, slackUser)
		}
		// A mention of the initiator retries the workspace that waited on a
		// provider they connect, as their sign-in retries a held message. It
		// runs beside this message's slot, which the start waits for.
		if slackUser == open.Initiator && !open.choosing(now) && open.Retry != "" {
			retry := open.Retry
			a.Logger.Info("slack: workspace retried on a mention", "thread", msg.ThreadID, "user", slackUser, "workspace", retry)
			a.background(func(ctx context.Context) { a.chooseWorkspace(ctx, msg.ThreadID, open, retry) })
		}
		return true
	}
	if slackUser != initiator {
		return false
	}
	row, ok, err := a.gw.ThreadRecord(ctx, ChannelName, slackChannel, msg.ThreadID)
	if err != nil {
		a.Logger.Warn("slack: read thread record failed, workspace not asked", "thread", msg.ThreadID, "error", err)
		return false
	}
	if ok && (row.AgentInstanceID != "" || row.Workspace != nil) {
		return false
	}
	if def := a.agentDefaultWorkspace(ctx, msg); def != "" {
		return a.chooseDefaultWorkspace(ctx, msg, slackChannel, initiator, def, now)
	}

	lctx, cancel := context.WithTimeout(ctx, workspaceListTimeout)
	list, err := a.Workspaces.List(lctx, msg.BearerToken)
	cancel()
	if challenge := workspaceChallenge(err); challenge != nil {
		a.promptSessionConnect(ctx, msg, slackChannel, slackUser, initiator, false, &pkga2a.ConnectRequiredError{SignIn: challenge})
		return true
	}
	if err != nil {
		a.Logger.Warn("slack: workspaces not listed, the Session starts without one", "thread", msg.ThreadID, "user", slackUser, "error", err)
		if _, perr := a.apiClient().postNote(ctx, slackChannel, workspacesUnavailableNote, msg.ThreadID); perr != nil {
			a.Logger.Warn("slack: post workspaces-unavailable note failed", "thread", msg.ThreadID, "error", perr)
		}
		return false
	}
	offered := offeredWorkspaces(list)
	if len(offered) == 0 {
		return false
	}

	p := &workspaceChoice{
		Initiator:    initiator,
		SlackChannel: slackChannel,
		Messages:     []heldMessage{heldMessageOf(msg, slackChannel, now)},
		StoredAt:     now,
	}
	if err := a.openWorkspaceChoice(ctx, msg.ThreadID, p); err != nil {
		a.Logger.Warn("slack: workspace choice not written, the Session starts without one", "thread", msg.ThreadID, "error", err)
		return false
	}
	text, blocks := workspacePromptBlocks(msg.ThreadID, initiator, offered, now)
	ts, err := a.apiClient().postBlocks(ctx, slackChannel, msg.ThreadID, text, blocks)
	if err != nil {
		// A prompt nobody sees would hold the message for a day: the Session
		// starts without a workspace instead.
		a.Logger.Warn("slack: post workspace prompt failed, the Session starts without one", "thread", msg.ThreadID, "error", err)
		if _, _, terr := a.takeWorkspaceChoice(ctx, msg.ThreadID, p); terr != nil {
			a.Logger.Warn("slack: unposted workspace choice not closed", "thread", msg.ThreadID, "error", terr)
		}
		return false
	}
	if err := a.notePromptPosted(ctx, msg.ThreadID, p, ts); err != nil {
		a.Logger.Warn("slack: workspace prompt message not recorded; a choice leaves the prompt as posted", "thread", msg.ThreadID, "error", err)
	}
	a.Logger.Info("slack: workspace asked", "thread", msg.ThreadID, "user", initiator, "offered", len(offered))
	return true
}

// agentDefaultWorkspace is the default workspace of the agent msg is for, as
// the caller's roster lists it; "" when it has none or the roster cannot be
// read, and the initiator is then asked as for an agent without one.
func (a *Adapter) agentDefaultWorkspace(ctx context.Context, msg channels.InboundMessage) string {
	return a.defaultWorkspaceOf(pkga2a.WithForwardedToken(ctx, msg.BearerToken), msg.AgentRef)
}

// defaultWorkspaceOf is agentRef's default workspace in the roster of the
// caller ctx carries the token of; "" when it has none or the roster cannot
// be read.
func (a *Adapter) defaultWorkspaceOf(ctx context.Context, agentRef string) string {
	if a.Roster == nil || agentRef == "" {
		return ""
	}
	agents, err := a.rosterAgents(ctx)
	if err != nil {
		a.Logger.Warn("slack: roster not read, the agent's default workspace is not known", "agent", agentRef, "error", err)
		return ""
	}
	for _, ag := range agents {
		if a.agentInfoRef(ag) == agentRef {
			return ag.DefaultWorkspace
		}
	}
	return ""
}

// chooseDefaultWorkspace holds msg behind a prompt nobody sees and chooses the
// agent's default workspace def on it, as the initiator's click would. The
// choice runs beside the caller's slot, which the start waits for. Retry
// starts as def, so a mention of the initiator chooses it again should the
// choice not finish, across a restart too. It reports whether msg was held;
// a choice the row does not take leaves msg to start without a workspace.
func (a *Adapter) chooseDefaultWorkspace(ctx context.Context, msg channels.InboundMessage, slackChannel, initiator, def string, now time.Time) bool {
	p := &workspaceChoice{
		Initiator:    initiator,
		SlackChannel: slackChannel,
		Messages:     []heldMessage{heldMessageOf(msg, slackChannel, now)},
		StoredAt:     now,
		Retry:        def,
		Default:      def,
	}
	if err := a.openWorkspaceChoice(ctx, msg.ThreadID, p); err != nil {
		a.Logger.Warn("slack: default workspace choice not written, the Session starts without one", "thread", msg.ThreadID, "error", err)
		return false
	}
	a.Logger.Info("slack: the agent's default workspace chosen", "thread", msg.ThreadID, "user", initiator, "agent", msg.AgentRef, "workspace", def)
	a.background(func(ctx context.Context) { a.chooseWorkspace(ctx, msg.ThreadID, p, def) })
	return true
}

// parkBehindWorkspaceChoice appends msg to the thread's open choice in its
// row. parked is false when none is open; an expired one is dropped on the
// way. open is the choice as the write left it.
func (a *Adapter) parkBehindWorkspaceChoice(ctx context.Context, msg channels.InboundMessage, slackChannel string, now time.Time) (open *workspaceChoice, parked, dropped bool, err error) {
	err = a.updateHeld(ctx, slackChannel, msg.ThreadID, func(_ store.Entry, _ bool, h *heldState) bool {
		open, parked, dropped = nil, false, false
		p := h.AwaitingWorkspace
		if p == nil {
			return false
		}
		if p.expired(now) {
			h.AwaitingWorkspace = nil
			return true
		}
		parked, dropped = true, p.park(heldMessageOf(msg, slackChannel, now))
		choice := *p
		open = &choice
		return true
	})
	return open, parked, dropped, err
}

// openWorkspaceChoice opens p on threadID in its row, replacing any choice
// there.
func (a *Adapter) openWorkspaceChoice(ctx context.Context, threadID string, p *workspaceChoice) error {
	return a.updateHeld(ctx, p.SlackChannel, threadID, func(_ store.Entry, _ bool, h *heldState) bool {
		choice := *p
		choice.Messages = slices.Clone(p.Messages)
		h.AwaitingWorkspace = &choice
		return true
	})
}

// notePromptPosted records the message p's prompt was posted in, while p is
// still the thread's open choice.
func (a *Adapter) notePromptPosted(ctx context.Context, threadID string, p *workspaceChoice, ts string) error {
	return a.updateHeld(ctx, p.SlackChannel, threadID, func(_ store.Entry, _ bool, h *heldState) bool {
		if !h.AwaitingWorkspace.is(p) {
			return false
		}
		h.AwaitingWorkspace.PromptTS = ts
		return true
	})
}

// peekWorkspaceChoice is the thread's open choice, nil when none is open or
// it expired.
func (a *Adapter) peekWorkspaceChoice(ctx context.Context, slackChannel, threadID string) (*workspaceChoice, error) {
	h, err := a.readHeld(ctx, slackChannel, threadID)
	if err != nil || h.AwaitingWorkspace == nil || h.AwaitingWorkspace.expired(time.Now()) {
		return nil, err
	}
	return h.AwaitingWorkspace, nil
}

// takeWorkspaceChoice closes p on threadID and returns the messages it still
// holds; ok is false when p was not open.
func (a *Adapter) takeWorkspaceChoice(ctx context.Context, threadID string, p *workspaceChoice) (held []heldMessage, ok bool, err error) {
	err = a.updateHeld(ctx, p.SlackChannel, threadID, func(_ store.Entry, _ bool, h *heldState) bool {
		held, ok = nil, false
		if !h.AwaitingWorkspace.is(p) {
			return false
		}
		held, ok, h.AwaitingWorkspace = h.AwaitingWorkspace.Messages, true, nil
		return true
	})
	return held, ok, err
}

// queueWorkspaceChoice closes p on threadID and queues the messages it still
// holds into the thread's inbox, in their order, then runs the inbox.
func (a *Adapter) queueWorkspaceChoice(ctx context.Context, threadID string, p *workspaceChoice) error {
	queued := false
	err := a.updateHeld(ctx, p.SlackChannel, threadID, func(_ store.Entry, _ bool, h *heldState) bool {
		queued = h.queueWorkspaceChoice(p)
		return h.AwaitingWorkspace == nil
	})
	if err == nil && queued {
		a.kickInbox(p.SlackChannel, threadID)
	}
	return err
}

// queueWorkspaceChoice closes p on h and queues the messages it holds into
// h's inbox, in their order; it reports whether it queued any. A choice that
// is not p is left alone.
func (h *heldState) queueWorkspaceChoice(p *workspaceChoice) (queued bool) {
	if !h.AwaitingWorkspace.is(p) {
		return false
	}
	for _, m := range h.AwaitingWorkspace.Messages {
		h.queue(m)
	}
	queued, h.AwaitingWorkspace = len(h.AwaitingWorkspace.Messages) > 0, nil
	return queued
}

// claimWorkspaceChoice starts the initiator's choice on p and hands over the
// message that started the thread; ok is false when p is not open or another
// click is choosing already: of two clicks racing on one prompt, on any
// process, one claims it.
func (a *Adapter) claimWorkspaceChoice(ctx context.Context, threadID string, p *workspaceChoice) (first heldMessage, ok bool, err error) {
	now := time.Now()
	err = a.updateHeld(ctx, p.SlackChannel, threadID, func(_ store.Entry, _ bool, h *heldState) bool {
		first, ok = heldMessage{}, false
		open := h.AwaitingWorkspace
		if !open.is(p) || open.choosing(now) || len(open.Messages) == 0 {
			return false
		}
		open.ChoosingSince, ok = now, true
		first, open.Messages = open.Messages[0], slices.Clone(open.Messages[1:])
		return true
	})
	return first, ok, err
}

// unclaimWorkspaceChoice gives first back to p after a choice that could not
// start the Session, so the initiator can pick again; retry is the workspace
// their next mention tries again, "" for none.
func (a *Adapter) unclaimWorkspaceChoice(ctx context.Context, threadID string, p *workspaceChoice, first heldMessage, retry string) error {
	return a.updateHeld(ctx, p.SlackChannel, threadID, func(_ store.Entry, _ bool, h *heldState) bool {
		open := h.AwaitingWorkspace
		if !open.is(p) {
			return false
		}
		open.ChoosingSince, open.Retry = time.Time{}, retry
		open.Messages = append([]heldMessage{first}, open.Messages...)
		return true
	})
}

// offeredWorkspaces are the workspaces a Session can be started on, by
// Organization and name, at most workspaceOptionsMax.
func offeredWorkspaces(list []workspaces.Workspace) []workspaces.Workspace {
	offered := slices.DeleteFunc(slices.Clone(list), func(w workspaces.Workspace) bool { return w.Deleting })
	slices.SortFunc(offered, func(x, y workspaces.Workspace) int {
		return cmp.Or(cmp.Compare(x.Organization, y.Organization), cmp.Compare(x.Name, y.Name))
	})
	return offered[:min(len(offered), workspaceOptionsMax)]
}

// workspaceValue is a workspace option's value: the thread and the workspace.
type workspaceValue struct {
	Thread    string `json:"t"`
	Workspace string `json:"w"`
}

func encodeWorkspaceValue(threadID, workspace string) string {
	b, _ := json.Marshal(workspaceValue{Thread: threadID, Workspace: workspace})
	return string(b)
}

// decodeWorkspaceValue reads an option's value; it is attacker-shaped input,
// so anything but both fields is refused.
func decodeWorkspaceValue(s string) (workspaceValue, bool) {
	var v workspaceValue
	if err := json.Unmarshal([]byte(s), &v); err != nil || v.Thread == "" || v.Workspace == "" {
		return workspaceValue{}, false
	}
	return v, true
}

// workspacePromptBlocks is the prompt: a select of the offered workspaces
// grouped by Organization, each with the age of its last sync, and the No
// workspace button.
func workspacePromptBlocks(threadID, initiator string, offered []workspaces.Workspace, now time.Time) (string, []any) {
	text := fmt.Sprintf(workspacePromptText, initiator)
	var groups []any
	var options []any
	org := ""
	flush := func() {
		if len(options) > 0 {
			label := org
			if label == "" {
				label = workspaceNoOrganization
			}
			groups = append(groups, map[string]any{
				bkLabel:   map[string]any{bkType: bkPlainText, bkText: truncateRunes(label, slackOptionTextMax)},
				bkOptions: options,
			})
		}
		options = nil
	}
	for _, w := range offered {
		if w.Organization != org || len(options) == 0 {
			flush()
			org = w.Organization
		}
		options = append(options, map[string]any{
			bkText:  map[string]any{bkType: bkPlainText, bkText: workspaceOptionText(w, now)},
			bkValue: encodeWorkspaceValue(threadID, w.Name),
		})
	}
	flush()
	return text, []any{
		map[string]any{bkType: bkSection, bkText: map[string]any{bkType: bkMrkdwn, bkText: text}},
		map[string]any{
			bkType:    bkActions,
			bkBlockID: workspacePromptBlockID,
			bkElements: []any{
				map[string]any{
					bkType:         bkStaticSelect,
					bkActionID:     workspaceSelectAction,
					bkPlaceholder:  map[string]any{bkType: bkPlainText, bkText: "Pick a workspace"},
					bkOptionGroups: groups,
				},
				map[string]any{
					bkType:     bkButton,
					bkText:     map[string]any{bkType: bkPlainText, bkText: workspaceNoneLabel},
					bkActionID: workspaceNoneAction,
					bkValue:    threadID,
				},
			},
		},
	}
}

// workspaceOptionText is an option's label: the workspace and how long ago its
// volume last caught up with its repositories.
func workspaceOptionText(w workspaces.Workspace, now time.Time) string {
	age := " · " + syncAge(w.SyncedAt, now)
	return truncateRunes(w.Name, slackOptionTextMax-len([]rune(age))) + age
}

// syncAge says how long ago at was, for a person choosing a workspace.
func syncAge(at, now time.Time) string {
	if at.IsZero() {
		return "never synced"
	}
	d := now.Sub(at)
	switch {
	case d < time.Minute:
		return "synced just now"
	case d < time.Hour:
		return fmt.Sprintf("synced %d min ago", int(d/time.Minute))
	case d < 48*time.Hour:
		return fmt.Sprintf("synced %d h ago", int(d/time.Hour))
	}
	return fmt.Sprintf("synced %d days ago", int(d/(24*time.Hour)))
}

// handleWorkspaceChoice is a click on a workspace prompt: a workspace from the
// select, or none (workspace ""). Only the initiator's click counts. A
// workspace is authorized as them first; a refusal leaves the prompt open and
// starts nothing. The choice closes the prompt, which then names it, and the
// held messages go to the agent in order, the first carrying the choice and
// the grant its Session starts with.
func (a *Adapter) handleWorkspaceChoice(ctx context.Context, payload interactionPayload, threadID, workspace string) {
	slackChannel, clicker := payload.Channel.ID, payload.User.ID
	client := a.apiClient()
	p, err := a.peekWorkspaceChoice(ctx, slackChannel, threadID)
	if err != nil {
		a.Logger.Warn("slack: read of the thread's workspace choice failed, the click starts nothing", "thread", threadID, "error", err)
		if perr := client.postEphemeralText(ctx, slackChannel, clicker, threadID, answerStoreUnavailableNotice); perr != nil {
			a.Logger.Warn("slack: post store-unavailable notice failed", "thread", threadID, "error", perr)
		}
		return
	}
	if p == nil {
		a.Logger.Info("slack: workspace choice for no open prompt", "thread", threadID, "user", clicker)
		if err := client.postEphemeralText(ctx, slackChannel, clicker, threadID, workspacePromptExpiredNotice); err != nil {
			a.Logger.Warn("slack: post workspace-expired notice failed", "thread", threadID, "error", err)
		}
		if ts := payload.Container.MessageTS; ts != "" {
			if err := client.chatUpdate(ctx, slackChannel, ts, workspacePromptClosedText, []any{contextBlock(workspacePromptClosedText)}); err != nil {
				a.Logger.Warn("slack: rewrite closed workspace prompt failed", "thread", threadID, "error", err)
			}
		}
		return
	}
	if clicker != p.Initiator {
		a.Logger.Info("slack: workspace choice from another user ignored", "thread", threadID, "user", clicker, "initiator", p.Initiator)
		if err := client.postEphemeralText(ctx, slackChannel, clicker, threadID, fmt.Sprintf(workspaceChoiceRefusal, p.Initiator)); err != nil {
			a.Logger.Warn("slack: post workspace-choice refusal failed", "thread", threadID, "error", err)
		}
		return
	}
	a.chooseWorkspace(ctx, threadID, p, workspace)
}

// chooseWorkspace makes the initiator's choice on the open prompt p: a
// workspace, or none (workspace ""). A workspace is authorized as them first;
// a denial is answered to them, leaves the prompt open and starts nothing, and
// one that waits on a provider they connect is retried on their next mention.
// The agent's default (p.Default) is chosen the same way, but a denial other
// than a provider to connect closes its unposted prompt: the initiator starts
// again from the picker.
func (a *Adapter) chooseWorkspace(ctx context.Context, threadID string, p *workspaceChoice, workspace string) {
	client := a.apiClient()
	initiator := p.Initiator
	first, ok, err := a.claimWorkspaceChoice(ctx, threadID, p)
	if err != nil {
		a.Logger.Warn("slack: workspace choice not claimed, the click starts nothing", "thread", threadID, "error", err)
		if perr := client.postEphemeralText(ctx, p.SlackChannel, initiator, threadID, answerStoreUnavailableNotice); perr != nil {
			a.Logger.Warn("slack: post store-unavailable notice failed", "thread", threadID, "error", perr)
		}
		return
	}
	if !ok {
		return
	}

	isDefault := workspace != "" && workspace == p.Default
	choice := &store.WorkspaceChoice{None: true}
	var grant workspaces.Grant
	if workspace != "" {
		notes := chooserWorkspaceNotes
		if isDefault {
			notes = defaultWorkspaceNotes
		}
		var denial *workspaceDenial
		grant, denial = a.authorizeWorkspace(ctx, initiator, workspace, notes)
		if grant.IsZero() {
			a.Logger.Info("slack: workspace choice started nothing", "thread", threadID, "user", initiator, "workspace", workspace, "default", isDefault)
			if isDefault && len(denial.connect) == 0 {
				if _, _, err := a.takeWorkspaceChoice(ctx, threadID, p); err != nil {
					a.Logger.Warn("slack: refused default workspace choice not closed", "thread", threadID, "error", err)
				}
				a.answerDefaultWorkspaceDenial(ctx, p.SlackChannel, threadID, initiator, first.Msg.Text, denial)
				return
			}
			retry := ""
			if len(denial.connect) > 0 {
				retry = workspace
			}
			if err := a.unclaimWorkspaceChoice(ctx, threadID, p, first, retry); err != nil {
				a.Logger.Warn("slack: refused workspace choice not reopened; the first message is lost", "thread", threadID, "error", err)
			}
			connectTail := workspaceConnectTail
			if isDefault {
				connectTail = workspaceDefaultConnectTail
			}
			a.answerWorkspaceDenial(ctx, p.SlackChannel, threadID, initiator, workspace, denial, connectTail)
			return
		}
		choice = &store.WorkspaceChoice{Name: workspace}
	}
	a.Logger.Info("slack: workspace chosen", "record", "workspace_chosen", "thread", threadID, "user", initiator, "workspace", choice.String())

	notice := fmt.Sprintf(workspaceNoneNotice, initiator)
	if choice.Chosen() {
		notice = fmt.Sprintf(workspaceChosenNotice, escapeMrkdwn(workspace), initiator)
	}
	if p.PromptTS != "" {
		if err := client.chatUpdate(ctx, p.SlackChannel, p.PromptTS, notice, []any{contextBlock(notice)}); err != nil {
			a.Logger.Warn("slack: rewrite workspace prompt failed", "thread", threadID, "error", err)
		}
	} else if isDefault {
		notice = fmt.Sprintf(workspaceDefaultNotice, escapeMrkdwn(workspace), a.slashCommand())
		if _, err := client.postNote(ctx, p.SlackChannel, notice, threadID); err != nil {
			a.Logger.Warn("slack: post default-workspace notice failed", "thread", threadID, "error", err)
		}
	}

	// replayDispatch waits for the thread's slot and runs the turn to its end;
	// this is the click's own goroutine. The first message starts the Session
	// in the choice, carrying the grant no row keeps, while the choice still
	// holds what arrives meanwhile; the rest then go to the thread's inbox and
	// find the Session bound, in the order they came.
	msg := first.Msg
	msg.Workspace, msg.WorkspaceGrant = choice, grant
	a.replayHeld(ctx, threadID, msg, first.SlackChannel)
	if err := a.queueWorkspaceChoice(ctx, threadID, p); err != nil {
		a.Logger.Warn("slack: messages held behind the workspace choice not queued", "thread", threadID, "error", err)
	}
}

// replayHeld runs a message the workspace prompt held, saying so in the thread
// when it fails.
func (a *Adapter) replayHeld(ctx context.Context, threadID string, msg channels.InboundMessage, slackChannel string) {
	if err := a.replayDispatch(ctx, msg, slackChannel); err != nil && !errors.Is(err, context.Canceled) {
		a.Logger.Log(ctx, failureLogLevel(err), "slack: replay after workspace choice failed", "thread", threadID, "failure_class", channels.ClassifyFailure(err), "error", err)
		a.postReplayFailureNote(ctx, slackChannel, threadID, err)
	}
}

// workspaceDenial is why a workspace choice starts nothing: the answer for the
// person, without the way on, and the providers they connect first when that
// is why.
type workspaceDenial struct {
	text    string
	connect []providerConnect
	// refused is a denial on the repositories the person cannot read: the
	// workspace is not theirs to work in, as opposed to a check that could
	// not decide.
	refused bool
}

// workspaceChallenge is the sign-in muster asks for before it runs the
// workspace-manager's tool, in err; nil for any other error.
func workspaceChallenge(err error) *muster.SignIn {
	var challenge *workspaces.AuthRequiredError
	if !errors.As(err, &challenge) || challenge.SignIn == nil {
		return nil
	}
	return challenge.SignIn
}

// providerConnect is a sign-in the person gives before the workspace is
// theirs: a provider they grant in muster, with the workspace-manager's word
// on how (signIn) and the link muster issued for it, empty when it issued
// none; or, with no provider, muster's own sign-in for the workspace-manager,
// with its message.
type providerConnect struct {
	provider, signIn, link, message string
}

// workspaceNotes are the answers to a denial, worded for whoever asked: the
// refusal naming the workspace and the repositories, the workspace unavailable
// and why, and the check that could not be made.
type workspaceNotes struct {
	refused, unavailable, checkFailed string
}

// chooserWorkspaceNotes answer the initiator choosing a workspace;
// defaultWorkspaceNotes the initiator whose agent's default it is;
// collaboratorWorkspaceNotes a collaborator on a thread's workspace.
var (
	chooserWorkspaceNotes      = workspaceNotes{workspaceRefusedNote, workspaceUnavailableNote, workspaceCheckFailedNote}
	defaultWorkspaceNotes      = workspaceNotes{workspaceDefaultRefusedNote, workspaceDefaultUnavailableNote, workspaceDefaultCheckFailedNote}
	collaboratorWorkspaceNotes = workspaceNotes{collaboratorWorkspaceRefusedNote, collaboratorWorkspaceUnavailableNote, collaboratorWorkspaceCheckFailedNote}
)

// authorizeWorkspace asks the workspace-manager, as slackUser, for a grant on
// workspace. A zero grant comes with the denial that says why there is none,
// in notes. Repository names reach the log at debug only: a refusal must not
// tell anyone else which repositories exist.
func (a *Adapter) authorizeWorkspace(ctx context.Context, slackUser, workspace string, notes workspaceNotes) (workspaces.Grant, *workspaceDenial) {
	name := escapeMrkdwn(workspace)
	failed := &workspaceDenial{text: fmt.Sprintf(notes.checkFailed, name)}
	if a.OBO == nil {
		return workspaces.Grant{}, failed
	}
	token, err := a.OBO.TokenFor(ctx, slackUser)
	if err != nil {
		a.Logger.Warn("slack: token for workspace authorization unavailable", "record", "workspace_check_failed", "user", slackUser, "error", err)
		return workspaces.Grant{}, &workspaceDenial{text: tokenErrorNotice}
	}
	actx, cancel := context.WithTimeout(ctx, workspaceAuthorizeTimeout)
	defer cancel()
	auth, err := a.Workspaces.Authorize(actx, token, workspace)
	if challenge := workspaceChallenge(err); challenge != nil {
		a.Logger.Info("slack: workspace needs the person's sign-in", "record", "workspace_connect_required", "user", slackUser, "workspace", workspace)
		return workspaces.Grant{}, &workspaceDenial{text: fmt.Sprintf(workspaceSignInNote, name),
			connect: []providerConnect{{link: challenge.URL, message: challenge.Message}}}
	}
	if err != nil {
		a.Logger.Warn("slack: workspace authorization failed", "record", "workspace_check_failed", "user", slackUser, "workspace", workspace, "error", err)
		return workspaces.Grant{}, failed
	}
	switch auth.Outcome {
	case workspaces.Granted:
		a.Logger.Info("slack: workspace granted", "record", "workspace_granted", "user", slackUser, "workspace", workspace)
		return auth.Grant, nil
	case workspaces.Refused:
		a.Logger.Info("slack: workspace refused", "record", "workspace_refused", "user", slackUser, "workspace", workspace, "unreadable", len(auth.Unreadable))
		a.Logger.Debug("slack: workspace refused", "record", "workspace_refused", "user", slackUser, "workspace", workspace, "repositories", auth.Unreadable)
		repos := make([]string, len(auth.Unreadable))
		for i, r := range auth.Unreadable {
			repos[i] = "`" + strings.ReplaceAll(r, "`", "'") + "`"
		}
		return workspaces.Grant{}, &workspaceDenial{text: fmt.Sprintf(notes.refused, name, strings.Join(repos, ", ")), refused: true}
	case workspaces.ConnectRequired:
		providers := make([]string, len(auth.Connect))
		for i, c := range auth.Connect {
			providers[i] = c.Provider
		}
		a.Logger.Info("slack: workspace needs a provider connected", "record", "workspace_connect_required", "user", slackUser, "workspace", workspace, "providers", providers)
		var text strings.Builder
		connect := make([]providerConnect, len(auth.Connect))
		for i, c := range auth.Connect {
			if text.Len() > 0 {
				text.WriteString(" ")
			}
			fmt.Fprintf(&text, workspaceConnectNote, escapeMrkdwn(c.Provider), name)
			link, err := a.Workspaces.SignInLink(actx, token, c.SignIn)
			if err != nil {
				a.Logger.Warn("slack: provider sign-in link unavailable", "user", slackUser, "workspace", workspace, "provider", c.Provider, "error", err)
			}
			connect[i] = providerConnect{provider: c.Provider, signIn: c.SignIn, link: link}
		}
		return workspaces.Grant{}, &workspaceDenial{text: text.String(), connect: connect}
	}
	a.Logger.Info("slack: workspace unavailable", "record", "workspace_unavailable", "user", slackUser, "workspace", workspace)
	a.Logger.Debug("slack: workspace unavailable", "record", "workspace_unavailable", "user", slackUser, "workspace", workspace, "reason", auth.Reason)
	reason := strings.TrimSuffix(strings.TrimSpace(auth.Reason), ".")
	if reason == "" {
		reason = workspaceNotSyncedReason
	}
	return workspaces.Grant{}, &workspaceDenial{text: fmt.Sprintf(notes.unavailable, name, escapeMrkdwn(reason))}
}

// answerWorkspaceDenial tells user, alone where Slack allows it, why their
// choice of workspace started nothing, in the thread. Providers to connect get
// the connect prompt, one per provider, ending in connectTail, and the held
// message waits for the next click or mention; any other denial offers the choice again: the
// prompt's select stays open above, and the answer carries No workspace.
func (a *Adapter) answerWorkspaceDenial(ctx context.Context, slackChannel, threadID, user, workspace string, d *workspaceDenial, connectTail string) {
	client := a.apiClient()
	if len(d.connect) > 0 {
		a.postWorkspaceConnectPrompts(ctx, slackChannel, threadID, user, workspace, d.connect, connectTail)
		return
	}
	text := truncateRunes(d.text+workspacePickAgainTail, slackSectionTextMax)
	blocks := []any{
		map[string]any{bkType: bkSection, bkText: map[string]any{bkType: bkMrkdwn, bkText: text}},
		map[string]any{bkType: bkActions, bkElements: []any{map[string]any{
			bkType:     bkButton,
			bkText:     map[string]any{bkType: bkPlainText, bkText: workspaceNoneLabel},
			bkActionID: workspaceNoneAction,
			bkValue:    threadID,
		}}},
	}
	var err error
	if isDMChannelID(slackChannel) {
		// A DM thread has one reader, and only its real replies render in the
		// assistant pane.
		_, err = client.postBlocks(ctx, slackChannel, threadID, text, blocks)
	} else {
		err = client.postEphemeralBlocks(ctx, slackChannel, user, threadID, text, blocks)
	}
	if err != nil {
		a.Logger.Warn("slack: post workspace refusal failed", "thread", threadID, "error", err)
	}
}

// answerDefaultWorkspaceDenial tells user, alone where Slack allows it, why
// the agent's default workspace started nothing, and that the picker starts
// in another or in none; the message it held (text) is quoted, as nothing
// keeps it.
func (a *Adapter) answerDefaultWorkspaceDenial(ctx context.Context, slackChannel, threadID, user, text string, d *workspaceDenial) {
	note := d.text + fmt.Sprintf(workspaceDefaultPickTail, a.slashCommand())
	if quoted := strings.TrimSpace(text); quoted != "" {
		note += fmt.Sprintf(askAgentWorkspacePromptQuote, strings.ReplaceAll(escapeMrkdwn(quoted), "\n", "\n>"))
	}
	note = truncateRunes(note, slackSectionTextMax)
	var err error
	if isDMChannelID(slackChannel) {
		_, err = a.apiClient().postNote(ctx, slackChannel, note, threadID)
	} else {
		err = a.apiClient().postEphemeralText(ctx, slackChannel, user, threadID, note)
	}
	if err != nil {
		a.Logger.Warn("slack: post default-workspace refusal failed", "thread", threadID, "error", err)
	}
}

// postWorkspaceConnectPrompts asks user, privately in the thread, to connect
// each provider workspace waits on: with muster's sign-in link when it issued
// one, else with the workspace-manager's word on why there is none; tail says
// how their message goes on.
func (a *Adapter) postWorkspaceConnectPrompts(ctx context.Context, slackChannel, threadID, user, workspace string, connect []providerConnect, tail string) {
	client := a.apiClient()
	name := escapeMrkdwn(workspace)
	for _, c := range connect {
		var err error
		if c.provider == "" {
			text := signInPromptText(fmt.Sprintf(workspaceSignInNote, name), c.message, c.link, strings.TrimSpace(tail))
			err = client.postProviderConnectPrompt(ctx, slackChannel, threadID, user, text, "", c.link)
			if err != nil {
				a.Logger.Warn("slack: post workspace sign-in prompt failed", "thread", threadID, "error", err)
			}
			continue
		}
		text := fmt.Sprintf(workspaceConnectNote, escapeMrkdwn(c.provider), name)
		if c.link != "" {
			err = client.postProviderConnectPrompt(ctx, slackChannel, threadID, user, signInPromptText(text, "", c.link, strings.TrimSpace(tail)), c.provider, c.link)
		} else {
			if how := strings.TrimSuffix(strings.TrimSpace(c.signIn), "."); how != "" {
				text += fmt.Sprintf(workspaceConnectHow, escapeMrkdwn(how))
			}
			err = client.postEphemeralText(ctx, slackChannel, user, threadID, text+tail)
		}
		if err != nil {
			a.Logger.Warn("slack: post workspace connect prompt failed", "thread", threadID, "provider", c.provider, "error", err)
		}
	}
}
