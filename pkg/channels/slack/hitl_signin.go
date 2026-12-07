package slack

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/muster"
)

// signInDecline is the "Not now" button of a sign-in prompt; its value is the
// hitlValue of the paused task.
const signInDecline = "sign_in_decline"

// signInDeclineText is the message a "Not now" click resumes the paused task
// with; decisionFromText reads it as a decline.
const signInDeclineText = "Not now"

// postMCPSignInPrompt renders a task paused on an MCP server's URL
// elicitation: a sign-in, a tool approval or any later one, all alike. The
// link is minted for slackUser, the person whose turn asked for it, so the
// prompt is theirs alone; the thread gets a note naming whom the turn waits
// on, which also anchors the ephemeral there (klaus-gateway#156). The
// server's own message is the heading, attributed to the server, and the
// whole link is shown with its host before the person opens it. The link
// button (Open, labelled with the host) opens it and decides nothing; Done,
// or muster's return with the elicitation's id, resumes the task with
// accept, "Not now" with decline, and a typed reply decides as
// decisionFromText reads it. A link that cannot be shown as written is not
// offered: the prompt says so, and only "Not now" or a reply answers it.
func (a *Adapter) postMCPSignInPrompt(ctx context.Context, client *slackAPIClient, slackChannel, threadID, slackUser string, pd *channels.OutboundDelta) error {
	signIn := pd.Prompt.SignIn
	server := signIn.Server
	if server == "" {
		server = "An MCP server"
	}
	if ts, err := client.postMessage(ctx, slackChannel, fmt.Sprintf(signInWaitingNote, slackUser, shownServerName(server)), threadID); err != nil {
		a.Logger.Warn("slack: post sign-in waiting note failed", "thread", threadID, "error", err)
	} else {
		a.notePromptTS(ctx, slackChannel, threadID, pd.TaskID, pd.Prompt.RequestID, ts)
	}

	decline := map[string]any{
		bkType:     bkButton,
		bkText:     map[string]any{bkType: bkPlainText, bkText: "Not now"},
		bkActionID: signInDecline,
		bkValue:    encodeHitlValue(threadID, pd.TaskID, pd.Prompt.RequestID),
	}
	lead := elicitationHeading(server, signIn.Message)
	if err := muster.ValidateSignInURL(signIn.URL); err != nil {
		a.Logger.Warn("slack: elicitation link not offered", "server", server, "thread", threadID, "error", err)
		text := lead + "\n" + signInLinkUnusableNotice
		blocks := []any{
			map[string]any{bkType: bkSection, bkText: verbatimMrkdwn(text)},
			map[string]any{bkType: bkActions, bkElements: []any{decline}},
		}
		return client.postConnectEphemeral(ctx, slackChannel, threadID, slackUser, text, blocks)
	}

	promptID, link, err := a.mintPrompt(ctx, elicitationContinuation{slackUser: slackUser, channel: slackChannel, threadTS: threadID, taskID: pd.TaskID, elicitationID: signIn.ElicitationID, requestID: pd.Prompt.RequestID}, signIn.URL)
	if err != nil {
		return err
	}
	text := lead + "\n" + fmt.Sprintf(signInAskedBy, shownServerName(server)) + "\n" + signInLinkText(link) + "\n" + signInPromptTail
	blocks := connectPromptBlocks(text, elicitationOpenButtonLabel(link), link, promptID, false, client.authorizeAll)
	actions, _ := blocks[len(blocks)-1].(map[string]any)
	elements := actions[bkElements].([]any)
	// Open, Done, Not now, then Authorize all when offered.
	actions[bkElements] = append([]any{elements[0], elicitationDoneButton(promptID), decline}, elements[1:]...)
	return client.postConnectEphemeral(ctx, slackChannel, threadID, slackUser, text, blocks)
}

// elicitationHeading is a URL elicitation prompt's heading: the server's own
// message in bold, on one line and capped, or, when it sent none, a line
// naming the server.
func elicitationHeading(server, message string) string {
	message = oneLine(plainMrkdwn(message))
	if message == "" {
		return fmt.Sprintf(signInPromptLead, shownServerName(server))
	}
	return "*" + escapeMrkdwnCapped(message, signInMessageMaxRunes) + "*"
}

// elicitationPromptText is the text of the prompt for a URL elicitation
// muster answered one of the gateway's own calls with, laid out as a
// runtime's: muster's message as the heading, then context, the flow's line
// on what waits for it, the link as signInLinkText shows it, and tail.
func elicitationPromptText(message, context, link, tail string) string {
	return elicitationHeading(musterServerName, message) + "\n" + context + "\n" + signInLinkText(link) + "\n" + tail
}

// musterServerName names muster as the server that asked.
const musterServerName = "muster"

// shownServerName is the name of the server that asked, as the prompt and
// the thread show it: on one line, as written (plainMrkdwn), escaped and
// capped.
func shownServerName(server string) string {
	return escapeMrkdwnCapped(oneLine(plainMrkdwn(server)), signInServerNameMaxRunes)
}

// oneLine collapses every run of whitespace in s to one space.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// signInDecided is the line a sign-in prompt's thread note is rewritten to
// once the paused task resumes.
func signInDecided(decision *channels.HitlDecision, slackUser string) string {
	if decision.Type == channels.DecisionApprove {
		return fmt.Sprintf(signInAcceptedLine, slackUser)
	}
	return fmt.Sprintf(signInDeclinedLine, slackUser)
}

// signInDecision reads a typed reply to a sign-in prompt: a refusal declines,
// anything else says the person signed in. A reply that comes before the
// sign-in did resumes the task all the same; the server then asks again.
func signInDecision(text string) *channels.HitlDecision {
	if isDenyWord(text) || strings.EqualFold(strings.TrimSpace(text), signInDeclineText) {
		return &channels.HitlDecision{Type: channels.DecisionReject}
	}
	return &channels.HitlDecision{Type: channels.DecisionApprove}
}

// interruptedOnURLElicitation returns the thread's interrupted task when it is
// still the URL elicitation taskID named, nil when another prompt or no task
// is waiting. A read failure leaves the prompt's status unknown.
func (a *Adapter) interruptedOnURLElicitation(ctx context.Context, slackChannel string, threadID, taskID string) (*interruptedTask, error) {
	task, err := a.peekInterruptedTask(ctx, slackChannel, threadID)
	if err != nil {
		return nil, err
	}
	if task == nil || task.TaskID != taskID || !task.Prompt.IsSignIn() {
		return nil, nil
	}
	return task, nil
}

// handleSignInDecline resumes a task paused on a sign-in with decline, for
// the "Not now" click of its prompt.
func (a *Adapter) handleSignInDecline(ctx context.Context, slackChannel, slackUser, value, responseURL string) {
	v := decodeHitlValue(value)
	task, err := a.interruptedOnURLElicitation(ctx, slackChannel, v.Thread, v.Task)
	if err != nil {
		a.Logger.Warn("slack: URL elicitation state unavailable, decline not sent", "thread", v.Thread, "error", err)
		if noticeErr := a.apiClient().postEphemeralText(ctx, slackChannel, slackUser, v.Thread, answerStoreUnavailableNotice); noticeErr != nil {
			a.Logger.Warn("slack: post store-unavailable notice failed", "thread", v.Thread, "error", noticeErr)
		}
		return
	}
	if task == nil {
		if err := respondURL(ctx, responseURL, v.Thread, promptAnsweredNotice); err != nil {
			a.Logger.Warn("slack: update sign-in prompt (answered) failed", "thread", v.Thread, "error", err)
		}
		return
	}
	if v.RequestID == "" || v.RequestID != task.Prompt.RequestID {
		_ = respondURL(ctx, responseURL, v.Thread, promptSupersededNotice)
		return
	}
	if err := respondURL(ctx, responseURL, v.Thread, signInDismissedNotice); err != nil {
		a.Logger.Warn("slack: update sign-in prompt (declined) failed", "thread", v.Thread, "error", err)
	}
	msg := channels.InboundMessage{
		Channel:   ChannelName,
		ChannelID: task.ChannelID,
		ThreadID:  v.Thread,
		Text:      signInDeclineText,
		SenderID:  slackUser,
		TaskID:    task.TaskID,
		Decision:  &channels.HitlDecision{Type: channels.DecisionReject, RequestID: v.RequestID},
	}
	a.background(func(ctx context.Context) {
		if err := a.replayDispatch(ctx, msg, task.Channel); err != nil && !errors.Is(err, context.Canceled) {
			a.Logger.Log(ctx, failureLogLevel(err), "slack: sign-in decline resume failed", "user", slackUser, "thread", v.Thread, "failure_class", channels.ClassifyFailure(err), "error", err)
			a.postReplayFailureNote(ctx, task.Channel, v.Thread, err)
		}
	})
}
