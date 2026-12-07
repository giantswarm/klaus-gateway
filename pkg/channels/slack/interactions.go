package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
)

// slackOption is one selected option in a radio_buttons/checkboxes state entry.
type slackOption struct {
	Value string `json:"value"`
}

// blockActionState is the state of one action inside a block, as reported under
// state.values on a block_actions payload. selected_option is set for a
// radio_buttons group; selected_options for a checkboxes group.
type blockActionState struct {
	SelectedOption  *slackOption  `json:"selected_option"`
	SelectedOptions []slackOption `json:"selected_options"`
	// Value is the text of a plain_text_input, reported on a view_submission
	// and, for a form's text input, on the Submit click.
	Value string `json:"value"`
}

// interactionPayload is the subset of the Slack interactions payload we need.
type interactionPayload struct {
	Type string `json:"type"`
	// CallbackID identifies a shortcut on a message_action payload.
	CallbackID string `json:"callback_id"`
	// TriggerID opens a modal in response to the interaction; Slack
	// invalidates it 3 seconds after issuing it.
	TriggerID string `json:"trigger_id"`
	User      struct {
		ID string `json:"id"`
	} `json:"user"`
	Channel struct {
		ID string `json:"id"`
	} `json:"channel"`
	Container struct {
		MessageTS   string `json:"message_ts"`
		ThreadTS    string `json:"thread_ts"`
		IsEphemeral bool   `json:"is_ephemeral"`
	} `json:"container"`
	// Message carries the source message of a block_actions click or a
	// message_action shortcut. TS is set on message_action payloads; ThreadTS
	// only when the message sits in a thread.
	Message struct {
		TS       string `json:"ts"`
		ThreadTS string `json:"thread_ts"`
		// Blocks are the clicked message's blocks, read to keep an approval
		// card's section when the click finds its task gone.
		Blocks []map[string]any `json:"blocks"`
	} `json:"message"`
	// ResponseURL updates the source message. Ephemeral messages (the
	// access-consent prompt) have no addressable ts, so they are updated this way.
	ResponseURL string              `json:"response_url"`
	Actions     []interactionAction `json:"actions"`
	// State carries the current selection of stateful widgets (radio/checkbox),
	// keyed state.values[block_id][action_id]. Read on a Submit click.
	State struct {
		Values map[string]map[string]blockActionState `json:"values"`
	} `json:"state"`
	// View is the submitted modal on a view_submission payload: its callback_id
	// names the form, private_metadata carries what the opener stashed, and
	// state.values holds every input, keyed like State above.
	View struct {
		ID string `json:"id"`
		// Title, Submit, Close and Blocks are the open view as Slack holds
		// it, sent back by a redraw (the agent picker's change of agent).
		Title  map[string]any   `json:"title"`
		Submit map[string]any   `json:"submit"`
		Close  map[string]any   `json:"close"`
		Blocks []map[string]any `json:"blocks"`
		// Hash is the view's version, which views.update checks so a redraw
		// cannot overwrite a newer one.
		Hash            string `json:"hash"`
		CallbackID      string `json:"callback_id"`
		PrivateMetadata string `json:"private_metadata"`
		State           struct {
			Values map[string]map[string]blockActionState `json:"values"`
		} `json:"state"`
	} `json:"view"`
}

// interactionAction is one action of a block_actions payload.
type interactionAction struct {
	ActionID string `json:"action_id"`
	// Value carries the button payload: a raw threadID for approve/deny/submit,
	// or JSON for choice ({t,c}) and access ({t,u}) buttons.
	Value string `json:"value"`
	// SelectedOption is a select's pick; its value is the option's.
	SelectedOption struct {
		Value string `json:"value"`
	} `json:"selected_option"`
}

// questionIndexFromBlockID extracts the question index from a multi-question
// form widget's block_id (hitlQGroupPrefix + "_<qi>"). It returns false for any
// block that is not a form group, so the single-question widget/section blocks
// are ignored.
func questionIndexFromBlockID(blockID string) (int, bool) {
	rest, ok := strings.CutPrefix(blockID, hitlQGroupPrefix+"_")
	if !ok {
		return 0, false
	}
	i, err := strconv.Atoi(rest)
	if err != nil || i < 0 {
		return 0, false
	}
	return i, true
}

// submitState reads a Submit's widget and text input state in a single pass.
// flat is the de-duplicated choice indices selected across every radio/checkbox
// block, used for the single-question decision and the nothing-selected check;
// the section multi-select layout spreads one checkbox per block, so every
// block counts. byQuestion groups the indices per question for a multi-question
// form, and texts holds a form's trimmed, non-empty typed answers per question;
// both read only blocks whose block_id encodes a question index (see
// questionIndexFromBlockID). Option values are choice indices; a value that is
// not an index is ignored. Indices are de-duplicated and ordered throughout.
func submitState(state struct {
	Values map[string]map[string]blockActionState `json:"values"`
}) (flat []int, byQuestion map[int][]int, texts map[int]string) {
	flatSet := map[int]struct{}{}
	perQuestion := map[int]map[int]struct{}{}
	texts = map[int]string{}
	record := func(qi int, isForm bool, v string) {
		ci, err := strconv.Atoi(v)
		if err != nil {
			return
		}
		flatSet[ci] = struct{}{}
		if isForm {
			if perQuestion[qi] == nil {
				perQuestion[qi] = map[int]struct{}{}
			}
			perQuestion[qi][ci] = struct{}{}
		}
	}
	for blockID, actions := range state.Values {
		qi, isForm := questionIndexFromBlockID(blockID)
		if text := strings.TrimSpace(actions[hitlText].Value); isForm && text != "" {
			texts[qi] = text
		}
		for _, st := range actions {
			if st.SelectedOption != nil {
				record(qi, isForm, st.SelectedOption.Value)
			}
			for _, opt := range st.SelectedOptions {
				record(qi, isForm, opt.Value)
			}
		}
	}
	byQuestion = make(map[int][]int, len(perQuestion))
	for qi, set := range perQuestion {
		byQuestion[qi] = slices.Sorted(maps.Keys(set))
	}
	return slices.Sorted(maps.Keys(flatSet)), byQuestion, texts
}

// interactionsHandler serves POST /channels/slack/interactions.
type interactionsHandler struct {
	signingSecret string
	adapter       *Adapter
}

func (h *interactionsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}

	if err := VerifySignature(h.signingSecret, r.Header, body); err != nil {
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}

	// Slack encodes the payload as a form field named "payload".
	form, err := url.ParseQuery(string(body))
	if err != nil {
		http.Error(w, "invalid body", http.StatusBadRequest)
		return
	}
	raw := form.Get("payload")
	if raw == "" {
		http.Error(w, "missing payload", http.StatusBadRequest)
		return
	}

	var payload interactionPayload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		http.Error(w, "invalid payload JSON", http.StatusBadRequest)
		return
	}

	// Acknowledge immediately so Slack doesn't show a timeout spinner.
	w.WriteHeader(http.StatusOK)
	h.adapter.background(func(ctx context.Context) { h.adapter.routeInteraction(ctx, payload) })
}

// routeInteraction dispatches a parsed Slack interaction payload: a
// message_action (the "Inspect agent steps" and "Ask an agent here" shortcuts)
// to the shortcut router, a view_submission of the agent picker to the
// conversation opener,
// a block_actions click to the pending HITL task. Shared by the HTTP
// interactions endpoint (Events API mode) and the Socket Mode
// interactive-envelope handler (dev mode), so both work identically in both
// deployments.
func (a *Adapter) routeInteraction(ctx context.Context, payload interactionPayload) {
	if payload.Type == payloadTypeMessageAction {
		a.handleMessageAction(ctx, payload)
		return
	}
	if payload.Type == payloadTypeViewSubmission {
		switch payload.View.CallbackID {
		case askAgentCallbackID:
			a.handleAskAgentSubmission(ctx, payload)
		case teamReviewDenyCallbackID:
			a.handleTeamReviewDenial(ctx, payload)
		case decisionAnswerCallbackID:
			a.handleDecisionAnswerSubmission(ctx, payload)
		}
		return
	}
	if payload.Type != payloadTypeBlockActions || len(payload.Actions) == 0 {
		return
	}

	action := payload.Actions[0]

	switch action.ActionID {
	case inspectToggleAction:
		a.handleInspectToggle(ctx, payload)
		return
	case inspectOpenAction:
		a.handleInspectOpen(ctx, payload)
		return
	case agentSelectAction:
		a.handleRosterSelect(ctx, payload, action.Value)
		return
	case askAgentAgentActionID:
		// The picker's agent select dispatches its change only while the
		// picker shows a Workspace select.
		if payload.View.CallbackID == askAgentCallbackID {
			a.handleAskAgentAgentChange(ctx, payload, action.SelectedOption.Value)
		}
		return
	case workspaceSelectAction:
		if v, ok := decodeWorkspaceValue(action.SelectedOption.Value); ok {
			a.handleWorkspaceChoice(ctx, payload, v.Thread, v.Workspace)
		}
		return
	case workspaceNoneAction:
		if action.Value != "" {
			a.handleWorkspaceChoice(ctx, payload, action.Value, "")
		}
		return
	case oboSignIn:
		// URL button: the browser opens the link itself. A DM prompt is
		// rewritten by its ts once the link completes; a channel prompt is an
		// ephemeral, and the click's response_url is the only handle that can
		// replace it, so it is associated with that prompt's identity.
		a.recordSignInClick(ctx, payload.Channel.ID, payload.User.ID, action.Value, payload.ResponseURL)
		return
	case urlElicitationDecline:
		a.handleURLElicitationDecline(ctx, payload.Channel.ID, payload.User.ID, action.Value, payload.ResponseURL)
		return
	case authorizeAllOpen:
		a.openAuthorizeModal(ctx, payload.User.ID, payload.TriggerID)
		return
	case authorizeGrantOpen:
		// URL button: the browser opens the grant flow itself; Refresh
		// redraws the modal.
		return
	case authorizeRefresh:
		if err := a.handleAuthorizeRefresh(ctx, payload.User.ID, payload.View.ID); err != nil {
			a.Logger.Warn("slack: authorize modal refresh refused", "user", payload.User.ID, "error", err)
		}
		return
	case connectorConnect:
		// URL button: the browser opens the link itself. Opening it decides
		// nothing; the prompt continues on Done or muster's return.
		return
	case elicitationDone:
		a.handleElicitationDone(ctx, promptClickOf(payload, action.Value))
		return
	case connectorDecline:
		a.handleConnectorDecline(ctx, promptClickOf(payload, action.Value))
		return
	case teamReviewOpen, refusalOpenAgent:
		// URL button: the browser opens the link itself.
		return
	case teamReviewApprove:
		// A team review has no thread and no initiator: the decision rule is
		// the team's, resolved against the review record, not the thread.
		a.handleTeamReviewDecision(ctx, payload.Channel.ID, payload.Container.MessageTS, payload.User.ID, action.Value)
		return
	case teamReviewDeny:
		// The Deny click opens the reason modal; the decision is made on its
		// submission (teamReviewDenyCallbackID above).
		a.handleTeamReviewDenyClick(ctx, payload.Channel.ID, payload.Container.MessageTS, payload.User.ID, payload.TriggerID, action.Value)
		return
	case decisionChoose:
		// A decision is its message: the click's channel and message name it.
		a.handleDecisionChoose(ctx, payload.Channel.ID, payload.Container.MessageTS, payload.User.ID, action.Value)
		return
	case decisionOwnWords:
		a.handleDecisionOwnWordsClick(ctx, payload.Channel.ID, payload.Container.MessageTS, payload.User.ID, payload.TriggerID)
		return
	}

	act, ok := classifyAction(action.ActionID)
	if !ok {
		return
	}

	// Access-consent buttons resolve to a grant decision, not an A2A task. They
	// carry an encoded thread+newcomer (one initiator may have several pending).
	if act.kind == accessAllow || act.kind == accessDeny {
		av, ok := decodeAccessValue(action.Value)
		if !ok {
			return
		}
		a.handleAccessDecision(ctx, payload.Channel.ID, av.Thread, av.User, payload.User.ID, payload.ResponseURL, act.kind == accessAllow)
		return
	}

	// The button value carries the thread (routing) and the task the prompt
	// renders (staleness check). Choice buttons add the choice index.
	hv := decodeHitlValue(action.Value)
	threadID := hv.Thread
	act.taskID = hv.Task
	act.requestID = hv.RequestID
	act.sections = promptSections(payload.Message.Blocks)
	switch act.kind {
	case hitlChoice:
		cv, ok := decodeChoiceValue(action.Value)
		if !ok {
			return
		}
		threadID = cv.Thread
		act.taskID = cv.Task
		act.requestID = cv.RequestID
		act.choice = cv
	case hitlSubmit:
		// choices is the flat selection across every widget (used for the
		// single-question decision); answers keeps selections grouped per question
		// for a multi-question form. handleDecision gates completeness once the
		// pending prompt is known, so the right nudge is chosen per layout.
		act.choices, act.answers, act.texts = submitState(payload.State)
	}

	if err := a.handleDecision(ctx, payload.Channel.ID, threadID, payload.Container.MessageTS, payload.User.ID, act); err != nil {
		if !errors.Is(err, context.Canceled) {
			a.Logger.Log(ctx, failureLogLevel(err), "slack interactions: decision error", "thread", threadID, "error", err)
		}
	}
}

// hitlAction is a decoded Block Kit button click.
type hitlAction struct {
	kind      string // hitlApprove, hitlDeny, hitlChat, hitlChoice, or hitlSubmit
	taskID    string // task the clicked prompt renders; "" on legacy buttons (no check)
	requestID string
	// sections are the clicked prompt's text sections (the approval card's, a
	// question's), kept when a click that decides nothing retires the prompt.
	sections []any
	choice   choiceValue
	choices  []int          // selected choice indices, for a single-question hitlSubmit
	answers  map[int][]int  // selected choice indices per question, for a multi-question form hitlSubmit
	texts    map[int]string // typed answers per question without choices, for a multi-question form hitlSubmit
}

// classifyAction maps a Block Kit action_id to a hitlAction.
func classifyAction(actionID string) (hitlAction, bool) {
	switch {
	case actionID == hitlApprove:
		return hitlAction{kind: hitlApprove}, true
	case actionID == hitlDeny:
		return hitlAction{kind: hitlDeny}, true
	case actionID == hitlChat:
		return hitlAction{kind: hitlChat}, true
	case actionID == hitlSubmit:
		return hitlAction{kind: hitlSubmit}, true
	case actionID == accessAllow:
		return hitlAction{kind: accessAllow}, true
	case actionID == accessDeny:
		return hitlAction{kind: accessDeny}, true
	case strings.HasPrefix(actionID, hitlChoice):
		return hitlAction{kind: hitlChoice}, true
	}
	return hitlAction{}, false
}

// handleAccessDecision resolves the initiator's Yes/No on a newcomer's request
// to instruct the agent. On Yes the newcomer is granted (additively) and their
// parked messages move into the thread's inbox, in one write
// (approveThreadAccess); on No they are dropped. The
// ephemeral prompt is updated in place via the interaction response_url.
//
// Only the thread initiator may decide. The prompt is ephemeral to the
// initiator, but the grant authorises another user to instruct the agent in
// the initiator's thread, so the clicker's identity is checked here too rather
// than trusting ephemeral delivery alone (fail closed on any mismatch). A
// thread with no recorded initiator (restart, TTL sweep) cannot honour the
// click; the prompt is rewritten so the clicker is not left with a dead
// button.
func (a *Adapter) handleAccessDecision(ctx context.Context, slackChannel, threadID, newcomerID, clickerID, responseURL string, allow bool) {
	initiator := a.accessPolicy().Initiator(ctx, slackChannel, threadID)
	if initiator == "" {
		a.Logger.Info("slack: access decision for a thread with no initiator, prompt expired",
			"thread", threadID, "clicker", clickerID, "newcomer", newcomerID)
		if err := respondURL(ctx, responseURL, threadID, fmt.Sprintf(accessPromptExpiredNotice, newcomerID)); err != nil {
			a.Logger.Warn("slack: update access prompt (expired) failed", "thread", threadID, "error", err)
		}
		return
	}
	if initiator != clickerID {
		a.Logger.Warn("slack: access decision from non-initiator ignored",
			"thread", threadID, "clicker", clickerID, "newcomer", newcomerID)
		if err := a.apiClient().postEphemeralText(ctx, slackChannel, clickerID, threadID, accessDecisionRefusal); err != nil {
			a.Logger.Warn("slack: post access decision refusal failed", "thread", threadID, "error", err)
		}
		return
	}

	if !allow {
		parked, err := a.takeMessagesAwaitingThreadAccess(ctx, slackChannel, threadID, newcomerID, clickerID)
		if err != nil {
			a.respondAccessDecisionError(ctx, responseURL, threadID, newcomerID, err)
			return
		}
		if err := respondURL(ctx, responseURL, threadID, "Declined."); err != nil {
			a.Logger.Warn("slack: update access prompt (declined) failed", "thread", threadID, "error", err)
		}
		// The newcomer was told their message is waiting; without this the
		// decline is invisible to them and they wait forever.
		noticeChannel := slackChannel
		if noticeChannel == "" && len(parked) > 0 {
			noticeChannel = parked[0].SlackChannel
		}
		if noticeChannel != "" {
			if err := a.apiClient().postEphemeralText(ctx, noticeChannel, newcomerID, threadID, fmt.Sprintf(accessDeniedNewcomerNotice, a.slashCommand())); err != nil {
				a.Logger.Warn("slack: post access denied notice failed", "thread", threadID, "newcomer", newcomerID, "error", err)
			}
		}
		return
	}

	// The grant and the move of the newcomer's parked messages into the
	// thread's inbox are one write; the inbox runs them under the thread's
	// turn lock, after a turn in flight. With nothing parked (expired, or taken
	// by another click) the grant still stands, so their next message routes
	// without a prompt.
	queued, err := a.approveThreadAccess(ctx, slackChannel, threadID, newcomerID, clickerID)
	if err != nil {
		a.respondAccessDecisionError(ctx, responseURL, threadID, newcomerID, err)
		return
	}
	if queued {
		a.kickInbox(slackChannel, threadID)
	}
	allowed := fmt.Sprintf("<@%s> allowed.", newcomerID)
	if a.Workspaces.Enabled() && a.gw != nil {
		if row, ok, err := a.gw.ThreadRecord(ctx, ChannelName, slackChannel, threadID); err == nil && ok && row.Workspace.Chosen() {
			allowed += fmt.Sprintf(collaboratorWorkspaceAllowedTail, escapeMrkdwn(row.Workspace.Name))
		}
	}
	if err := respondURL(ctx, responseURL, threadID, allowed); err != nil {
		a.Logger.Warn("slack: update access prompt (allowed) failed", "thread", threadID, "error", err)
	}
}

func (a *Adapter) respondAccessDecisionError(ctx context.Context, responseURL, threadID, newcomerID string, err error) {
	text := storeUnavailableNotice
	if errors.Is(err, errAccessDecisionExpired) {
		text = fmt.Sprintf(accessPromptExpiredNotice, newcomerID)
	} else {
		a.Logger.Warn("slack: thread access decision not stored", "thread", threadID, "newcomer", newcomerID, "error", err)
	}
	if err := respondURL(ctx, responseURL, threadID, text); err != nil {
		a.Logger.Warn("slack: update access prompt failed", "thread", threadID, "error", err)
	}
}

// postResumeFailureNote tells the thread a button decision could not be
// delivered to the agent. The task was re-stored, so a typed reply still
// resumes it; the note is what makes that recovery discoverable. Best-effort.
func (a *Adapter) postResumeFailureNote(ctx context.Context, client *slackAPIClient, slackChannel, threadID string, cause error) {
	if ctx.Err() != nil {
		return
	}
	text := "The decision did not reach the agent. Reply in this thread to try again."
	if note, ok := shareNote(cause); ok {
		text = note
	}
	if _, err := client.postNote(ctx, slackChannel, text, threadID); err != nil {
		a.Logger.Warn("slack: post resume failure note failed", "thread", threadID, "error", err)
	}
}

// handleDecision processes a button click: updates the prompt message to show
// the decision, then resumes (or cancels) the pending A2A task with a
// structured HITL decision.
func (a *Adapter) handleDecision(ctx context.Context, slackChannel, threadID, messageTS, slackUser string, act hitlAction) error {
	client := a.apiClient()

	// The approval buttons are posted in-thread and visible to everyone, but
	// only a permitted user (the initiator or a granted collaborator) may
	// approve or cancel the tool call. An onlooker
	// click is refused ephemerally and the pending task is left intact.
	if !a.accessPolicy().Allowed(ctx, slackChannel, threadID, slackUser) {
		if err := client.postEphemeralText(ctx, slackChannel, slackUser, threadID, accessDecisionRefusal); err != nil {
			a.Logger.Warn("slack: post decision refusal failed", "thread", threadID, "user", slackUser, "error", err)
		}
		return nil
	}

	// A click that resumes the task is a turn: its timeline starts here, its
	// span parents the resumed stream. A click that resumes nothing (busy,
	// already answered, an incomplete form) leaves no record.
	ctx, _ = a.beginTurn(ctx, time.Time{}, slackChannel, threadID, slackUser)
	defer channels.AbandonTurn(ctx, "not_resumed")

	// Serialize the resume with any concurrent turn on this thread (typed reply
	// or another click). Acquire before taking the pending task so a rejected
	// click leaves the task and the button intact for a retry. Unlike dispatch,
	// the clicker's token is minted AFTER the slot: the peek/take pair below
	// must run under it, and a click has no message to park, so nothing is
	// gained by mirroring dispatch's mint-before-slot ordering here.
	if !a.acquireThread(ctx, slackChannel, threadID) {
		if _, err := client.postNote(ctx, slackChannel, busyNotice, threadID); err != nil {
			a.Logger.Warn("slack: post busy notice failed", "thread", threadID, "error", err)
		}
		return nil
	}
	released := false
	release := func() {
		if !released {
			released = true
			a.releaseThread(slackChannel, threadID)
		}
	}
	defer release()

	// Peek without consuming: the completeness gate and the human-token gate both
	// run before the task is taken, so an incomplete form or a failed mint leaves
	// the pending task (and its buttons) intact. The thread lock is held, so the
	// task cannot be consumed between this peek and takeInterruptedTask below.
	pending, err := a.peekInterruptedTask(ctx, slackChannel, threadID)
	if err != nil {
		a.Logger.Warn("slack: read of the thread's interrupted task failed, the click is not answered", "thread", threadID, "error", err)
		if perr := client.postEphemeralText(ctx, slackChannel, slackUser, threadID, answerStoreUnavailableNotice); perr != nil {
			a.Logger.Warn("slack: post store-unavailable notice failed", "thread", threadID, "error", perr)
		}
		return nil
	}
	if pending == nil {
		// Nothing pending: already answered, the TTL dropped it, or a restart
		// lost it. Tidy up the buttons, and hand the session back as idle —
		// this click is the only moment the gateway learns of a thread whose
		// prompt died with the task, and its session would otherwise keep
		// saying "waiting for you" over a prompt nobody can answer.
		_ = retirePrompt(ctx, client, slackChannel, messageTS, act, promptAnsweredNotice)
		a.setSessionStatus(ctx, slackChannel, threadID, sessionActive, "")
		return nil
	}

	// A click routes to the thread's CURRENT pending task, but the clicked
	// message may render an earlier prompt (its task was resumed another way
	// and the thread paused again on a new one). Selections are raw indices,
	// so answering the newer prompt with them would deliver choices the user
	// never saw. Refuse the stale message and leave the pending task intact.
	// A Chat button exists only on cards an earlier gateway version posted,
	// whose task died with that process, so a Chat click is always stale.
	requestID := ""
	if pending.Prompt != nil {
		requestID = pending.Prompt.RequestID
	}
	staleRequest := act.requestID != "" && act.requestID != requestID
	staleMessage := act.requestID == "" && pending.PromptTS != "" && pending.PromptTS != messageTS
	if act.kind == hitlChat || (act.taskID != "" && act.taskID != pending.TaskID) || staleRequest || staleMessage {
		_ = retirePrompt(ctx, client, slackChannel, messageTS, act, promptSupersededNotice)
		return nil
	}
	if act.requestID == "" && pending.Prompt != nil && pending.PromptTS == "" {
		_ = client.postEphemeralText(ctx, slackChannel, slackUser, threadID, promptNotReadyNotice)
		return nil
	}

	// A Submit must resolve to a complete answer before it resumes: a
	// multi-question form needs every question with choices answered and, when
	// none has choices, one typed answer; a single-question widget needs at
	// least one selectable choice. Otherwise the Submit would reach the agent as
	// an empty answer. Nudge and leave the form pending,
	// without minting a token or taking the task.
	if act.kind == hitlSubmit {
		if nudge := submitIncompleteNudge(pending.Prompt, act); nudge != "" {
			if err := client.postEphemeralText(ctx, slackChannel, slackUser, threadID, nudge); err != nil {
				a.Logger.Warn("slack: post submit-incomplete nudge failed", "thread", threadID, "error", err)
			}
			return nil
		}
	}

	// A button-click resume is a turn like any other: it must carry the clicking
	// user's human token, never the gateway's machine identity. Resolve it BEFORE
	// consuming the task or rewriting the message, so a mint failure leaves the
	// task and buttons untouched and the click stays retryable.
	token, ok, signIn := a.humanToken(ctx, slackChannel, threadID, slackUser)
	if signIn {
		// A button resume has no message to replay, so just prompt; the clicker
		// signs in and clicks again.
		a.promptAccountLink(ctx, slackChannel, threadID, slackUser, false, signInForClick)
	}
	if !ok {
		return nil
	}

	// Taking the interrupted task is atomic across processes.
	task, err := a.takeInterruptedTask(ctx, slackChannel, threadID, pending.TaskID, requestID)
	if err != nil {
		a.Logger.Warn("slack: take of the thread's interrupted task failed, the click is not answered", "thread", threadID, "error", err)
		if perr := client.postEphemeralText(ctx, slackChannel, slackUser, threadID, answerStoreUnavailableNotice); perr != nil {
			a.Logger.Warn("slack: post store-unavailable notice failed", "thread", threadID, "error", perr)
		}
		return nil
	}
	if task == nil {
		// A concurrent reply consumed it between the peek and here.
		_ = retirePrompt(ctx, client, slackChannel, messageTS, act, promptAnsweredNotice)
		return nil
	}

	decision, resumeText := buildButtonDecision(act, task.Prompt)
	decision = answering(task.Prompt, decision)

	// Replace the controls with the decision: an approval card keeps its
	// section and names who decided; a question keeps its question and names
	// the answer, who gave it and when.
	now := time.Now()
	var uerr error
	if line := approvalDecisionLine(act.kind, slackUser, now); line != "" {
		card := approvalCard(task.Prompt, task.PromptText)
		uerr = client.chatUpdate(ctx, slackChannel, messageTS, line, approvalCardBlocks(card, line))
	} else {
		line, blocks := questionAnsweredBlocks(task.Prompt, decision.AskUserAnswers, slackUser, now)
		uerr = client.chatUpdate(ctx, slackChannel, messageTS, line, blocks)
	}
	if uerr != nil {
		a.Logger.Warn("slack: update approval message failed", "error", uerr)
	}

	msg := channels.InboundMessage{
		Channel:     ChannelName,
		ChannelID:   task.ChannelID,
		ThreadID:    threadID,
		SenderID:    slackUser,
		AgentRef:    task.AgentRef,
		TaskID:      task.TaskID,
		Text:        resumeText,
		Decision:    decision,
		BearerToken: token,
	}

	// runTurn resolves the clicker's email, marks a collaborator's decision
	// (it resumes the initiator's session through the thread's share, under
	// the clicker's own token, just like a typed turn), and re-stores the taken
	// task on a pre-stream failure: the buttons already show the decision, so
	// the failure note tells the user a typed reply can still resume it. The
	// empty triggerTS means no reaction: a button resume has no user
	// message to react to.
	return a.runTurn(ctx, msg, slackChannel, "", "", task, agentSourceTask, turnHooks{
		onFailure: func(err error) { a.postResumeFailureNote(ctx, client, slackChannel, threadID, err) },
	})
}

// retirePrompt rewrites a prompt whose click cannot decide anything. The
// prompt keeps its text sections, taken from the clicked message, and the note
// replaces its controls; a prompt without them becomes the note alone.
func retirePrompt(ctx context.Context, client *slackAPIClient, channel, ts string, act hitlAction, note string) error {
	if len(act.sections) == 0 {
		return client.chatUpdateBlocks(ctx, channel, ts, note)
	}
	return client.chatUpdate(ctx, channel, ts, note, append(act.sections, contextBlock(note)))
}

// promptSections returns a prompt message's text sections: the approval card's
// section, a question's, each question of a form. A section with an accessory
// is a control (a long choice with its Select button) and is left out.
func promptSections(blocks []map[string]any) []any {
	var sections []any
	for _, b := range blocks {
		if _, control := b[bkAccessory]; b[bkType] == bkSection && !control {
			sections = append(sections, b)
		}
	}
	return sections
}

// buildButtonDecision turns a Block Kit click into a structured HITL decision
// and the human-readable resume label. The prompt's rewrite is built from the
// decision (approvalDecisionLine, questionAnsweredBlocks).
func buildButtonDecision(act hitlAction, prompt *channels.HitlPrompt) (*channels.HitlDecision, string) {
	switch act.kind {
	case hitlChoice:
		label := choiceLabel(prompt, act.choice)
		decision := &channels.HitlDecision{
			Type:           channels.DecisionApprove,
			AskUserAnswers: [][]string{{label}},
		}
		return decision, label
	case hitlSubmit:
		if prompt != nil && len(prompt.Questions) > 1 {
			answers := answersByQuestion(prompt, act.answers, act.texts)
			decision := &channels.HitlDecision{
				Type:           channels.DecisionApprove,
				AskUserAnswers: answers,
			}
			return decision, formResumeText(answers)
		}
		labels := choiceLabels(prompt, act.choices)
		decision := &channels.HitlDecision{
			Type:           channels.DecisionApprove,
			AskUserAnswers: [][]string{labels},
		}
		return decision, strings.Join(labels, ", ")
	case hitlDeny:
		return &channels.HitlDecision{Type: channels.DecisionReject}, "denied"
	default: // hitlApprove
		return &channels.HitlDecision{Type: channels.DecisionApprove}, labelApproved
	}
}

// choiceLabel resolves a choice button's option label from the stored prompt's
// single question, falling back to a generic label when it is unavailable.
func choiceLabel(prompt *channels.HitlPrompt, cv choiceValue) string {
	if prompt != nil && len(prompt.Questions) > 0 {
		q := prompt.Questions[0]
		if cv.Choice >= 0 && cv.Choice < len(q.Choices) {
			return q.Choices[cv.Choice]
		}
	}
	return "selected option"
}

// choiceLabels resolves the option labels for a set of selected choice indices
// against the stored prompt's single question, dropping out-of-range indices.
// Falls back to a generic label when no index resolves.
func choiceLabels(prompt *channels.HitlPrompt, indices []int) []string {
	var choices []string
	if prompt != nil && len(prompt.Questions) > 0 {
		choices = prompt.Questions[0].Choices
	}
	labels := make([]string, 0, len(indices))
	for _, i := range indices {
		if i >= 0 && i < len(choices) {
			labels = append(labels, choices[i])
		}
	}
	if len(labels) == 0 {
		return []string{"selected option"}
	}
	return labels
}

// submitIncompleteNudge returns the ephemeral nudge for a Submit that cannot
// resolve to a complete answer, or "" when it is complete. A multi-question form
// needs every question with choices answered (formIncompleteNudge) and, when
// none has choices, a typed answer (formBlankNudge); any other Submit
// (single-question widget or section) needs at least one selectable choice
// (choiceSelectNudge).
func submitIncompleteNudge(prompt *channels.HitlPrompt, act hitlAction) string {
	if prompt != nil && len(prompt.Questions) > 1 {
		if unansweredQuestions(prompt, act.answers) {
			return formIncompleteNudge
		}
		if blankForm(prompt, act.texts) {
			return formBlankNudge
		}
		return ""
	}
	var choices []string
	if prompt != nil && len(prompt.Questions) > 0 {
		choices = prompt.Questions[0].Choices
	}
	if !hasResolvableChoice(choices, act.choices) {
		return choiceSelectNudge
	}
	return ""
}

// unansweredQuestions reports whether any question of a multi-question form with
// choices lacks a selection that resolves to one of them; a question without
// choices is optional. An index out of range for the currently pending prompt
// (e.g. a Submit on a stale form message) counts as unanswered, so the form is
// nudged rather than resumed with an empty slot.
func unansweredQuestions(prompt *channels.HitlPrompt, selected map[int][]int) bool {
	for qi, q := range prompt.Questions {
		if len(q.Choices) > 0 && !hasResolvableChoice(q.Choices, selected[qi]) {
			return true
		}
	}
	return false
}

// blankForm reports whether a form whose questions all lack choices was
// submitted with every text input empty.
func blankForm(prompt *channels.HitlPrompt, texts map[int]string) bool {
	for qi, q := range prompt.Questions {
		if len(q.Choices) > 0 || texts[qi] != "" {
			return false
		}
	}
	return true
}

// hasResolvableChoice reports whether any index is in range for choices.
func hasResolvableChoice(choices []string, indices []int) bool {
	for _, i := range indices {
		if i >= 0 && i < len(choices) {
			return true
		}
	}
	return false
}

// answersByQuestion resolves each question's selected choice indices into option
// labels, or a question without choices to its typed text, one slot per
// question in order. Out-of-range indices are dropped; a question with no
// resolvable selection or no text yields an empty slot.
func answersByQuestion(prompt *channels.HitlPrompt, selected map[int][]int, texts map[int]string) [][]string {
	answers := make([][]string, len(prompt.Questions))
	for qi, q := range prompt.Questions {
		if len(q.Choices) == 0 {
			answers[qi] = []string{}
			if text, ok := texts[qi]; ok {
				answers[qi] = []string{text}
			}
			continue
		}
		labels := make([]string, 0, len(selected[qi]))
		for _, ci := range selected[qi] {
			if ci >= 0 && ci < len(q.Choices) {
				labels = append(labels, q.Choices[ci])
			}
		}
		answers[qi] = labels
	}
	return answers
}

// formResumeText builds the human-readable resume label (msg.Text) of a form:
// each question's answer, in order.
func formResumeText(answers [][]string) string {
	parts := make([]string, len(answers))
	for qi, a := range answers {
		parts[qi] = strings.Join(a, ", ")
	}
	return strings.Join(parts, "; ")
}

// promptClickOf is a block_actions click on a URL elicitation prompt's Done
// or Not now carrying promptID. Only an ephemeral prompt is rewritten through
// the click's response_url; a card, a real message, is rewritten in place by
// its own flow.
func promptClickOf(payload interactionPayload, promptID string) promptClick {
	threadTS := payload.Container.ThreadTS
	if threadTS == "" {
		threadTS = payload.Message.ThreadTS
	}
	return promptClick{
		slackUser:   payload.User.ID,
		promptID:    promptID,
		responseURL: payload.ResponseURL,
		ephemeral:   payload.Container.IsEphemeral,
		threadTS:    threadTS,
	}
}
