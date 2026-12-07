package slack

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/muster"
)

// urlElicitationDecline is the "Not now" action for a paused task's URL elicitation.
const urlElicitationDecline = "sign_in_decline"

// urlElicitationDeclineText is the message a "Not now" click resumes the paused task
// with; decisionFromText reads it as a decline.
const urlElicitationDeclineText = "Not now"

// postURLElicitationPrompt presents the server's message and full URL to the
// person whose turn requested it. Opening the link decides nothing; Done
// accepts and Not now declines. An unsafe URL is never offered.
func (a *Adapter) postURLElicitationPrompt(ctx context.Context, client *slackAPIClient, slackChannel, threadID, slackUser string, pd *channels.OutboundDelta) error {
	elicitation := pd.Prompt.URLElicitation
	server := elicitation.Server
	if server == "" {
		server = "An MCP server"
	}
	if ts, err := client.postMessage(ctx, slackChannel, fmt.Sprintf(elicitationWaitingNote, slackUser, shownServerName(server)), threadID); err != nil {
		a.Logger.Warn("slack: post URL elicitation waiting note failed", "thread", threadID, "error", err)
	} else {
		a.notePromptTS(ctx, slackChannel, threadID, pd.TaskID, pd.Prompt.RequestID, ts)
	}

	decline := map[string]any{
		bkType:     bkButton,
		bkText:     map[string]any{bkType: bkPlainText, bkText: "Not now"},
		bkActionID: urlElicitationDecline,
		bkValue:    encodeHitlValue(threadID, pd.TaskID, pd.Prompt.RequestID),
	}
	lead := elicitationHeading(server, elicitation.Message)
	if err := muster.ValidateElicitationURL(elicitation.URL); err != nil {
		a.Logger.Warn("slack: elicitation link not offered", "server", server, "thread", threadID, "error", err)
		text := lead + "\n" + elicitationLinkUnusableNotice
		blocks := []any{
			map[string]any{bkType: bkSection, bkText: verbatimMrkdwn(text)},
			map[string]any{bkType: bkActions, bkElements: []any{decline}},
		}
		return client.postConnectEphemeral(ctx, slackChannel, threadID, slackUser, text, blocks)
	}

	promptID, link, err := a.mintPrompt(ctx, elicitationContinuation{slackUser: slackUser, channel: slackChannel, threadTS: threadID, taskID: pd.TaskID, elicitationID: elicitation.ElicitationID, requestID: pd.Prompt.RequestID}, elicitation.URL)
	if err != nil {
		return err
	}
	text := lead + "\n" + fmt.Sprintf(elicitationAskedBy, shownServerName(server)) + "\n" + externalLinkText(link) + "\n" + elicitationPromptTail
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
		return fmt.Sprintf(elicitationPromptLead, shownServerName(server))
	}
	return "*" + escapeMrkdwnCapped(message, elicitationMessageMaxRunes) + "*"
}

// elicitationPromptText is the text of the prompt for a URL elicitation
// muster answered one of the gateway's own calls with, laid out as a
// runtime's: muster's message as the heading, then context, the flow's line
// on what waits for it, the link as externalLinkText shows it, and tail.
func elicitationPromptText(message, context, link, tail string) string {
	return elicitationHeading(musterServerName, message) + "\n" + context + "\n" + externalLinkText(link) + "\n" + tail
}

// musterServerName names muster as the server that asked.
const musterServerName = "muster"

// shownServerName is the name of the server that asked, as the prompt and
// the thread show it: on one line, as written (plainMrkdwn), escaped and
// capped.
func shownServerName(server string) string {
	return escapeMrkdwnCapped(oneLine(plainMrkdwn(server)), elicitationServerNameMaxRunes)
}

// oneLine collapses every run of whitespace in s to one space.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// urlElicitationDecided is the thread note once the paused task resumes.
func urlElicitationDecided(decision *channels.HitlDecision, slackUser string) string {
	if decision.Type == channels.DecisionApprove {
		return fmt.Sprintf(elicitationAcceptedLine, slackUser)
	}
	return fmt.Sprintf(elicitationDeclinedLine, slackUser)
}

// urlElicitationDecision maps a typed reply to decline or accept. Accept
// requests a retry without asserting an outcome at the URL.
func urlElicitationDecision(text string) *channels.HitlDecision {
	if isDenyWord(text) || strings.EqualFold(strings.TrimSpace(text), urlElicitationDeclineText) {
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
	if task == nil || task.TaskID != taskID || !task.Prompt.IsURLElicitation() {
		return nil, nil
	}
	return task, nil
}

// handleURLElicitationDecline resumes a task's URL elicitation with decline.
func (a *Adapter) handleURLElicitationDecline(ctx context.Context, slackChannel, slackUser, value, responseURL string) {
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
			a.Logger.Warn("slack: update URL elicitation prompt (answered) failed", "thread", v.Thread, "error", err)
		}
		return
	}
	if v.RequestID == "" || v.RequestID != task.Prompt.RequestID {
		_ = respondURL(ctx, responseURL, v.Thread, promptSupersededNotice)
		return
	}
	if err := respondURL(ctx, responseURL, v.Thread, elicitationDismissedNotice); err != nil {
		a.Logger.Warn("slack: update URL elicitation prompt (declined) failed", "thread", v.Thread, "error", err)
	}
	msg := channels.InboundMessage{
		Channel:   ChannelName,
		ChannelID: task.ChannelID,
		ThreadID:  v.Thread,
		Text:      urlElicitationDeclineText,
		SenderID:  slackUser,
		TaskID:    task.TaskID,
		Decision:  &channels.HitlDecision{Type: channels.DecisionReject, RequestID: v.RequestID},
	}
	a.background(func(ctx context.Context) {
		if err := a.replayDispatch(ctx, msg, task.Channel); err != nil && !errors.Is(err, context.Canceled) {
			a.Logger.Log(ctx, failureLogLevel(err), "slack: URL elicitation decline resume failed", "user", slackUser, "thread", v.Thread, "failure_class", channels.ClassifyFailure(err), "error", err)
			a.postReplayFailureNote(ctx, task.Channel, v.Thread, err)
		}
	})
}
