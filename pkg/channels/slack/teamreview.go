package slack

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/muster"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

// The team review is the prompt kind a manager posts into a team's channel
// through POST /reviews (pkg/reviews): the change spelled out, the pull
// requests it lands as, an Approve button, a Deny button when the manager
// names a deny tool, and a link for anything else. It has no thread
// initiator; the decision rule is the team's — any Slack user with a linked
// identity may click, and the click calls the review's tool as that person.
// Membership of the named team is the tool's to check (it holds the person's
// GitHub grant); a refusal there leaves the review open for another member.
// A review that names its actor is an action's approval: the actor's own
// Approve is refused here — a second person decides — while their Deny
// withdraws the action. One decision closes it: a later click is told who
// decided.
//
// A review is a channel message, not a thread. What happened to the latest
// attempt that did not decide it — who is connecting, whose approval the
// manager refused and why, whose could not be submitted — is a status line
// on the message itself, replaced on every attempt and gone once the review
// is decided: the clicker and the team read it in the same place, once. A
// channel-level ephemeral, which Slack shows right where they clicked, is
// reserved for what is the clicker's alone: a sign-in or Connect button, or a
// click on a review somebody else decided. The action's results, which the
// manager posts through POST /reviews/{id}/results, are replies in the
// message's thread, so one thread carries the whole action.
//
// The record — the ask, where its message is, the decision state and the
// status line (store.Review) — lives in the gateway's store (Adapter.Reviews)
// for the review's TTL, so on a store that outlives the process a review
// posted before a restart is decided by a click after it. Every transition
// (claim, release, finish, status) is one atomic update of the record, and
// the claim is what makes one decision close the review across replicas.

// Team-review action IDs.
const (
	teamReviewApprove = "team_review_approve" // the Approve button
	teamReviewDeny    = "team_review_deny"    // the Deny button; opens the reason modal
	teamReviewOpen    = "team_review_open"    // the URL button; the browser opens it, no handling
)

// The Deny modal: its callback_id, and the block and action the typed reason
// is read from on submission.
const (
	teamReviewDenyCallbackID     = "team_review_deny"
	teamReviewDenyReasonBlockID  = "team_review_deny_reason"
	teamReviewDenyReasonActionID = "reason"
	teamReviewDenyTitle          = "Deny"
	teamReviewDenyReasonLabel    = "Why is this denied?"
	teamReviewDenyReasonHint     = "The reason is passed to the manager and shown to the team."
	teamReviewDenySubmitLabel    = "Deny"
	teamReviewDenyCloseLabel     = "Cancel"
)

// teamReviewTTL bounds how long an undecided review stays clickable. A click
// past it rewrites the message to say so; the manager may post the ask again.
const teamReviewTTL = 7 * 24 * time.Hour

// teamReviewClaimLease bounds how long a claim without an outcome holds the
// review. A click's tool call is bounded by the muster client's timeouts, an
// accepted sign-in's wait included (muster.AcceptTimeout), so a claim older
// than this was left behind by a process that died mid-call — a restart
// during the call — and the next click may take the review over instead of
// being told for seven days that a decision is in flight.
const teamReviewClaimLease = muster.AcceptTimeout + time.Minute

// Team-review notices to one clicker.
const (
	teamReviewExpiredNotice  = "_This review has expired. Ask for it to be posted again._"
	teamReviewApprovedNotice = "This review was already approved by <@%s>."
	teamReviewDeniedNotice   = "This review was already denied by <@%s>."
	teamReviewClosedNotice   = "This review is closed: %s."
	teamReviewPendingNotice  = "<@%s>'s %s is being submitted right now."
	// teamReviewUnavailableNotice answers a click the gateway could not
	// resolve because its store did not answer; the message keeps its buttons.
	teamReviewUnavailableNotice = "_The review could not be looked up right now. Click the button again in a moment._"
	// teamReviewUnrecordedNotice replaces a review the gateway posted but
	// could not record: its button would never resolve.
	teamReviewUnrecordedNotice = "_This review could not be recorded and cannot be decided here. Ask for it to be posted again._"
	// teamReviewConnectNotice heads the Connect prompt, above muster's message
	// and the link, and teamReviewConnectTail follows them. The verbs are the
	// decision's: approve/approval, deny/denial.
	teamReviewConnectNotice = "%s before your %s goes through."
	teamReviewConnectTail   = "Open it, then choose *Done*: your %s is submitted."
)

// Team-review status lines, under the buttons, read by the clicker and the
// team alike. Each replaces the previous one; the decision's outcome replaces
// them all. The noun is the decision's: approval or denial.
const (
	teamReviewStatusConnecting = "<@%s> is finishing a step at muster to %s as themselves."
	teamReviewStatusRefused    = "<@%s>'s %s was not accepted: %s"
	teamReviewStatusFailed     = "<@%s>'s %s could not be submitted to the manager; another click may do."
	teamReviewStatusStillAsked = "<@%s> is not done at muster's link yet; their %s waits for it."
	teamReviewStatusActor      = "<@%s>'s approval was not accepted: the action is theirs, a second person decides."
)

// teamReviewReasonMax bounds a tool's text — its refusal in the status line,
// its answer in the outcome — and the reason a member types into the Deny
// modal.
const teamReviewReasonMax = 500

// ToolCaller calls a muster tool as the person whose bearer token it is
// given. *muster.Client satisfies it.
type ToolCaller interface {
	CallTool(ctx context.Context, bearer, tool string, args map[string]any) (muster.Result, error)
}

// teamReviewDecision is what a click decides: an approval, or a denial with
// the reason the member typed.
type teamReviewDecision struct {
	deny   bool
	reason string
}

func (d teamReviewDecision) verb() string {
	if d.deny {
		return "deny"
	}
	return "approve"
}

func (d teamReviewDecision) noun() string {
	if d.deny {
		return "denial"
	}
	return "approval"
}

// call is the tool call the decision makes on rv: the approve tool with its
// arguments, or the deny tool with its arguments and the reason.
func (d teamReviewDecision) call(rv store.Review) (tool string, args map[string]any) {
	if !d.deny {
		return rv.Tool, rv.Arguments
	}
	args = maps.Clone(rv.DenyArguments)
	if args == nil {
		args = map[string]any{}
	}
	args["reason"] = d.reason
	return rv.DenyTool, args
}

// teamReviewValue is the value of the review's buttons and the Deny modal's
// private metadata: the review id, and for the modal the channel the click
// came from, so a submission the store cannot resolve can still be answered
// where the person clicked.
type teamReviewValue struct {
	Review  string `json:"r"`
	Channel string `json:"c,omitempty"`
}

func encodeTeamReviewValue(id string) string {
	return encodeTeamReviewValueIn(id, "")
}

func encodeTeamReviewValueIn(id, channel string) string {
	b, _ := json.Marshal(teamReviewValue{Review: id, Channel: channel})
	return string(b)
}

func decodeTeamReviewValue(raw string) (teamReviewValue, bool) {
	var v teamReviewValue
	if err := json.Unmarshal([]byte(raw), &v); err != nil || v.Review == "" {
		return teamReviewValue{}, false
	}
	return v, true
}

func newTeamReviewID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// PostTeamReview posts the ask into its channel and records it so a click can
// be resolved. A review naming a second channel posts the notice there
// first: a notice that cannot be posted fails the request before anything
// with buttons is up, and a notice about an ask that then fails to post is
// harmless where a second ask is not. It implements channels.TeamReviewPoster.
func (a *Adapter) PostTeamReview(ctx context.Context, review channels.TeamReview) (channels.PostReceipt, error) {
	if a.Tools == nil || a.OBO == nil {
		return channels.PostReceipt{}, errors.New("slack: team reviews need a tool caller and account linking")
	}
	id, err := newTeamReviewID()
	if err != nil {
		return channels.PostReceipt{}, fmt.Errorf("slack: team review id: %w", err)
	}
	var noticeTS string
	if review.NoticeChannel != "" {
		notice, err := a.PostTeamNotice(ctx, channels.TeamNotice{
			Team: review.Team, Channel: review.NoticeChannel, Text: review.Text, Link: review.Link, PullRequests: review.PullRequests,
		})
		if err != nil {
			return channels.PostReceipt{}, fmt.Errorf("slack: notice to %s: %w", review.NoticeChannel, err)
		}
		noticeTS = notice.TS
	}
	rv := newTeamReviewRecord(review, id)
	ts, err := a.apiClient().postJSON(ctx, methodChatPostMessage, map[string]any{
		paramChannel: rv.Channel,
		paramText:    teamMessageFallback(rv.Team, rv.Text),
		paramBlocks:  teamReviewBlocks(rv),
	})
	if err != nil {
		return channels.PostReceipt{}, err
	}
	rv.TS = ts
	if err := a.reviews().PutReview(ctx, rv); err != nil {
		// The message is up but nothing will resolve its buttons: say so in
		// its place rather than leave a button that reads "expired" on the
		// first click.
		a.Logger.Error("slack: team review could not be recorded", "review", id, "team", rv.Team, "error", err)
		if uerr := a.apiClient().chatUpdateBlocks(ctx, rv.Channel, ts, teamReviewUnrecordedNotice); uerr != nil {
			a.Logger.Warn("slack: team review unrecorded rewrite failed", "review", id, "error", uerr)
		}
		return channels.PostReceipt{}, fmt.Errorf("slack: record team review: %w", err)
	}
	return channels.PostReceipt{ID: id, Channel: rv.Channel, TS: ts, NoticeTS: noticeTS}, nil
}

// newTeamReviewRecord is the record of review as posted now, before its
// message exists (TS is set once Slack names it).
func newTeamReviewRecord(review channels.TeamReview, id string) store.Review {
	return store.Review{
		ID:           id,
		Channel:      review.Channel,
		Team:         review.Team,
		Text:         review.Text,
		Summary:      review.Summary,
		Link:         review.Link,
		Actor:        strings.TrimSpace(review.Actor),
		PullRequests: review.PullRequests,
		Tool:         review.Approve.Tool, Arguments: review.Approve.Arguments,
		DenyTool: review.Deny.Tool, DenyArguments: review.Deny.Arguments,
		PostedAt: time.Now(),
		TTL:      teamReviewTTL,
	}
}

// PostTeamNotice posts a message that asks for nothing: no buttons, the pull
// requests and the link (when given) inline. It implements
// channels.TeamReviewPoster.
func (a *Adapter) PostTeamNotice(ctx context.Context, notice channels.TeamNotice) (channels.PostReceipt, error) {
	ts, err := a.apiClient().postJSON(ctx, methodChatPostMessage, map[string]any{
		paramChannel: notice.Channel,
		paramText:    teamMessageFallback(notice.Team, notice.Text),
		paramBlocks:  teamNoticeBlocks(notice),
	})
	if err != nil {
		return channels.PostReceipt{}, err
	}
	return channels.PostReceipt{Channel: notice.Channel, TS: ts}, nil
}

// PostTeamReviewResult posts an action's outcome as a reply in the review's
// thread. A result with an outcome closes a review nobody decided first:
// the message is shortened to the outcome and its details go into the thread
// ahead of the result. It implements channels.TeamReviewPoster; a review the
// gateway holds no record of is channels.ErrReviewNotFound.
func (a *Adapter) PostTeamReviewResult(ctx context.Context, id string, result channels.TeamReviewResult) (channels.PostReceipt, error) {
	rv, found, err := a.reviews().GetReview(ctx, id)
	if err != nil {
		return channels.PostReceipt{}, fmt.Errorf("slack: look up team review: %w", err)
	}
	if !found || rv.Decision != nil {
		return channels.PostReceipt{}, channels.ErrReviewNotFound
	}
	if outcome := strings.TrimRight(strings.TrimSpace(result.Outcome), "."); outcome != "" {
		closed, ok, err := a.closeTeamReview(ctx, id, outcome)
		if err != nil {
			return channels.PostReceipt{}, fmt.Errorf("slack: close team review: %w", err)
		}
		if ok {
			a.Logger.Info("slack: team review closed by a result", "record", "team_review_closed", "review", id, "team", closed.Team, "outcome", outcome)
			a.shortenTeamReview(ctx, closed, closedHead(closed), "")
		}
	}
	blocks := []any{
		map[string]any{bkType: bkSection, bkText: map[string]any{bkType: bkMrkdwn, bkText: truncateRunes(result.Text, slackSectionTextMax)}},
	}
	if result.Link != "" {
		blocks = append(blocks, contextBlock(openLink(result.Link)))
	}
	ts, err := a.apiClient().postJSON(ctx, methodChatPostMessage, map[string]any{
		paramChannel:  rv.Channel,
		paramThreadTS: rv.TS,
		paramText:     teamMessageFallback(rv.Team, result.Text),
		paramBlocks:   blocks,
	})
	if err != nil {
		return channels.PostReceipt{}, err
	}
	a.Logger.Info("slack: team review result posted", "record", "team_review_result_posted", "review", id, "team", rv.Team, "channel", rv.Channel, "ts", ts)
	return channels.PostReceipt{ID: id, Channel: rv.Channel, TS: ts}, nil
}

// teamMessageFallback is the notification text of a review or notice.
func teamMessageFallback(team, text string) string {
	return truncateRunes(fmt.Sprintf("%s: %s", team, text), slackSectionTextMax)
}

// teamHeading is the line naming the team the message is for. The manager's
// text is trusted mrkdwn (an allow-listed service wrote it); the team name is
// escaped since it is quoted, not authored.
func teamHeading(team, text string) string {
	return truncateRunes(fmt.Sprintf("*Review for %s*\n%s", escapeMrkdwn(team), text), slackSectionTextMax)
}

// teamReviewBlocks renders an open review: the ask, the pull requests, the
// buttons and, when the record carries a status line, that line under them
// for the team to read.
func teamReviewBlocks(rv store.Review) []any {
	elements := []any{
		map[string]any{
			bkType:     bkButton,
			bkText:     map[string]any{bkType: bkPlainText, bkText: "Approve"},
			bkStyle:    bkPrimary,
			bkActionID: teamReviewApprove,
			bkValue:    encodeTeamReviewValue(rv.ID),
		},
	}
	if rv.DenyTool != "" {
		elements = append(elements, map[string]any{
			bkType:     bkButton,
			bkText:     map[string]any{bkType: bkPlainText, bkText: "Deny"},
			bkStyle:    bkDanger,
			bkActionID: teamReviewDeny,
			bkValue:    encodeTeamReviewValue(rv.ID),
		})
	}
	if rv.Link != "" {
		elements = append(elements, map[string]any{
			bkType:     bkButton,
			bkText:     map[string]any{bkType: bkPlainText, bkText: linkLabel(rv.Link)},
			bkActionID: teamReviewOpen,
			bkURL:      rv.Link,
			bkValue:    encodeTeamReviewValue(rv.ID),
		})
	}
	blocks := []any{
		map[string]any{bkType: bkSection, bkText: map[string]any{bkType: bkMrkdwn, bkText: teamHeading(rv.Team, rv.Text)}},
	}
	blocks = appendPullRequests(blocks, rv.PullRequests)
	blocks = append(blocks, map[string]any{bkType: bkActions, bkElements: elements})
	if rv.Status != "" {
		blocks = append(blocks, contextBlock(rv.Status))
	}
	return blocks
}

func teamNoticeBlocks(notice channels.TeamNotice) []any {
	text := truncateRunes(fmt.Sprintf("*For %s*\n%s", escapeMrkdwn(notice.Team), notice.Text), slackSectionTextMax)
	blocks := []any{
		map[string]any{bkType: bkSection, bkText: map[string]any{bkType: bkMrkdwn, bkText: text}},
	}
	blocks = appendPullRequests(blocks, notice.PullRequests)
	if notice.Link != "" {
		blocks = append(blocks, contextBlock(openLink(notice.Link)))
	}
	return blocks
}

// appendPullRequests adds the pull requests as one section of links, one per
// line, named by repository and number; nothing for none.
func appendPullRequests(blocks []any, pullRequests []string) []any {
	if len(pullRequests) == 0 {
		return blocks
	}
	lines := make([]string, 0, len(pullRequests))
	for _, pr := range pullRequests {
		lines = append(lines, fmt.Sprintf("• <%s|%s>", pr, escapeMrkdwn(pullRequestLabel(pr))))
	}
	return append(blocks, map[string]any{bkType: bkSection, bkText: map[string]any{bkType: bkMrkdwn, bkText: truncateRunes(strings.Join(lines, "\n"), slackSectionTextMax)}})
}

// GitHub URL shapes the link and pull-request labels read.
var (
	githubPullPath  = regexp.MustCompile(`^/([^/]+)/([^/]+)/pull/(\d+)/?$`)
	githubIssuePath = regexp.MustCompile(`^/[^/]+/[^/]+/issues/\d+/?$`)
	githubRunPath   = regexp.MustCompile(`^/[^/]+/[^/]+/actions/runs/\d+(/.*)?$`)
	repositoryPath  = regexp.MustCompile(`^/[^/]+/[^/]+/?$`)
)

// pullRequestLabel names a pull request by repository and number
// (owner/repo#n) when its URL has GitHub's shape, and by the URL itself
// otherwise.
func pullRequestLabel(link string) string {
	u, err := url.Parse(link)
	if err != nil {
		return link
	}
	if m := githubPullPath.FindStringSubmatch(u.Path); m != nil {
		return fmt.Sprintf("%s/%s#%s", m[1], m[2], m[3])
	}
	return link
}

// linkLabel names the link button by what its URL points to: a pull request,
// a workflow run, an issue, a repository, or a link.
func linkLabel(link string) string {
	u, err := url.Parse(link)
	if err != nil {
		return "Open link"
	}
	switch {
	case githubPullPath.MatchString(u.Path):
		return "Open PR"
	case githubRunPath.MatchString(u.Path):
		return "Open run"
	case githubIssuePath.MatchString(u.Path):
		return "Open issue"
	case repositoryPath.MatchString(u.Path):
		return "Open repository"
	}
	return "Open link"
}

// openLink is the link of a review, notice or result as inline mrkdwn.
func openLink(link string) string {
	return fmt.Sprintf("<%s|%s>", link, linkLabel(link))
}

// lookupTeamReview resolves a click's value against the review record. An
// unknown or expired review rewrites the dead buttons; a store that does not
// answer tells the clicker to try again and leaves the message alone: not
// knowing is not "expired". ok is true only for a review the click may go
// on with.
func (a *Adapter) lookupTeamReview(ctx context.Context, slackChannel, messageTS, clicker, id string) (store.Review, bool) {
	rv, found, err := a.reviews().GetReview(ctx, id)
	if err != nil {
		a.Logger.Warn("slack: team review lookup failed", "record", "team_review_store_failed", "review", id, "slack_user", clicker, "error", err)
		a.tellClickerIn(ctx, slackChannel, id, clicker, teamReviewUnavailableNotice)
		return store.Review{}, false
	}
	if !found || rv.Decision != nil {
		if err := a.apiClient().chatUpdateBlocks(ctx, slackChannel, messageTS, teamReviewExpiredNotice); err != nil {
			a.Logger.Warn("slack: team review expired rewrite failed", "review", id, "error", err)
		}
		return store.Review{}, false
	}
	if a.Tools == nil {
		a.Logger.Error("slack: team review click without a tool caller", "review", id)
		return store.Review{}, false
	}
	return rv, true
}

// handleTeamReviewDecision resolves an Approve click against the review
// record and decides the review as the clicker.
func (a *Adapter) handleTeamReviewDecision(ctx context.Context, slackChannel, messageTS, clicker, value string) {
	v, ok := decodeTeamReviewValue(value)
	if !ok {
		return
	}
	rv, ok := a.lookupTeamReview(ctx, slackChannel, messageTS, clicker, v.Review)
	if !ok {
		return
	}
	a.decideTeamReview(ctx, rv, clicker, teamReviewDecision{}, nil)
}

// handleTeamReviewDenyClick answers a Deny click with the reason modal. The
// clicker must be linked (an unlinked one is asked to sign in) and the review
// still open (a click on a decided one is told who decided); the claim is
// taken on submission, so a modal left open holds nothing. Everything before
// views.open shares Slack's three-second trigger budget: a store read and a
// cached token.
func (a *Adapter) handleTeamReviewDenyClick(ctx context.Context, slackChannel, messageTS, clicker, triggerID, value string) {
	v, ok := decodeTeamReviewValue(value)
	if !ok {
		return
	}
	rv, ok := a.lookupTeamReview(ctx, slackChannel, messageTS, clicker, v.Review)
	if !ok || rv.DenyTool == "" {
		return
	}
	if decided := a.tellIfDecided(ctx, rv, clicker); decided {
		return
	}
	_, ok, signIn := a.humanToken(ctx, rv.Channel, "", clicker)
	if signIn {
		a.promptAccountLink(ctx, rv.Channel, "", clicker, false, signInForClick)
	}
	if !ok {
		return
	}
	if err := a.apiClient().viewsOpen(ctx, triggerID, teamReviewDenyView(rv)); err != nil {
		a.Logger.Warn("slack: team review deny modal failed", "review", rv.ID, "user", clicker, "error", err)
		a.tellClicker(ctx, rv, clicker, teamReviewUnavailableNotice)
	}
}

// teamReviewDenyView is the Deny modal: one required reason box, the review
// in the private metadata.
func teamReviewDenyView(rv store.Review) map[string]any {
	reason := map[string]any{
		bkType:        bkPlainTextInput,
		bkActionID:    teamReviewDenyReasonActionID,
		bkMultiline:   true,
		bkMaxLength:   teamReviewReasonMax,
		bkPlaceholder: plainTextObj(teamReviewDenyReasonHint),
	}
	return map[string]any{
		bkType:            bkModal,
		bkCallbackID:      teamReviewDenyCallbackID,
		bkPrivateMetadata: encodeTeamReviewValueIn(rv.ID, rv.Channel),
		bkTitle:           plainTextObj(teamReviewDenyTitle),
		bkSubmit:          plainTextObj(teamReviewDenySubmitLabel),
		bkClose:           plainTextObj(teamReviewDenyCloseLabel),
		bkBlocks: []any{
			map[string]any{bkType: bkSection, bkText: map[string]any{bkType: bkMrkdwn, bkText: teamHeading(rv.Team, rv.Text)}},
			map[string]any{bkType: bkInput, bkBlockID: teamReviewDenyReasonBlockID, bkLabel: plainTextObj(teamReviewDenyReasonLabel), bkElement: reason},
		},
	}
}

// handleTeamReviewDenial decides the review as the member who submitted the
// Deny modal, with the reason they typed. The modal is closed by the time
// this runs; what the person is told goes where they clicked.
func (a *Adapter) handleTeamReviewDenial(ctx context.Context, payload interactionPayload) {
	v, ok := decodeTeamReviewValue(payload.View.PrivateMetadata)
	if !ok {
		return
	}
	reason := strings.TrimSpace(payload.View.State.Values[teamReviewDenyReasonBlockID][teamReviewDenyReasonActionID].Value)
	if reason == "" {
		// Slack requires the input before it submits; a submission without
		// it did not come from the modal.
		return
	}
	clicker := payload.User.ID
	rv, found, err := a.reviews().GetReview(ctx, v.Review)
	if err != nil {
		a.Logger.Warn("slack: team review lookup failed", "record", "team_review_store_failed", "review", v.Review, "slack_user", clicker, "error", err)
		a.tellClickerIn(ctx, v.Channel, v.Review, clicker, teamReviewUnavailableNotice)
		return
	}
	if !found {
		a.tellClickerIn(ctx, v.Channel, v.Review, clicker, teamReviewExpiredNotice)
		return
	}
	if a.Tools == nil || rv.DenyTool == "" {
		a.Logger.Error("slack: team review denial without a deny tool", "review", rv.ID)
		return
	}
	a.decideTeamReview(ctx, rv, clicker, teamReviewDecision{deny: true, reason: truncateRunes(reason, teamReviewReasonMax)}, nil)
}

// decideTeamReview submits the decision as clicker: the clicker must have a
// linked identity (an unlinked one is asked to sign in, the review stays
// open), an approval must not be the actor's own, the review must still be
// open (a second click is told who decided), and the decision's tool is
// called as the clicker.
//
// A URL elicitation becomes a Connect prompt; its accept retries the call
// (accepted set). A refusal or failure reopens the review and records the
// reason under its buttons. A success records the decision in the message.
func (a *Adapter) decideTeamReview(ctx context.Context, rv store.Review, clicker string, decision teamReviewDecision, accepted *muster.URLElicitation) {
	// The person's own token is the identity the tool runs under; without a
	// link there is nobody to act as, so the click is turned into a sign-in.
	token, ok, signIn := a.humanToken(ctx, rv.Channel, "", clicker)
	if signIn {
		a.promptAccountLink(ctx, rv.Channel, "", clicker, false, signInForClick)
	}
	if !ok {
		return
	}
	// A decided review answers every click the same way, the actor's too.
	if a.tellIfDecided(ctx, rv, clicker) {
		return
	}
	if !decision.deny && a.isTeamReviewActor(rv, clicker) {
		a.Logger.Info("slack: team review approval by the actor refused", "record", "team_review_actor_refused",
			"review", rv.ID, "team", rv.Team, "slack_user", clicker, "subject", a.linkedSubject(clicker))
		a.showTeamReviewStatus(ctx, rv, fmt.Sprintf(teamReviewStatusActor, clicker))
		return
	}

	current, found, claimed, err := a.claimTeamReview(ctx, rv.ID, clicker, decision.deny)
	switch {
	case err != nil:
		a.Logger.Warn("slack: team review claim failed", "record", "team_review_store_failed", "review", rv.ID, "slack_user", clicker, "error", err)
		a.tellClicker(ctx, rv, clicker, teamReviewUnavailableNotice)
		return
	case !found:
		a.tellClicker(ctx, rv, clicker, teamReviewExpiredNotice)
		return
	case !claimed:
		a.tellClicker(ctx, rv, clicker, decidedNotice(current))
		return
	}

	tool, args := decision.call(rv)
	res, err := a.callOrAccept(ctx, token, tool, args, accepted)
	if err != nil {
		if a.reopenTeamReview(ctx, rv.ID) {
			return
		}
		a.Logger.Warn("slack: team review tool call failed", "review", rv.ID, "team", rv.Team, "tool", tool, "user", clicker, "error", err)
		a.showTeamReviewStatus(ctx, rv, fmt.Sprintf(teamReviewStatusFailed, clicker, decision.noun()))
		return
	}
	if res.URLElicitation != nil {
		// Asked again after Done, the person gets the prompt again: a new
		// call happens only on their next Done, never on their behalf.
		if a.reopenTeamReview(ctx, rv.ID) {
			return
		}
		a.promptTeamReviewConnect(ctx, rv, clicker, decision, res.URLElicitation, accepted != nil)
		return
	}
	if res.IsError {
		if a.reopenTeamReview(ctx, rv.ID) {
			return
		}
		a.Logger.Info("slack: team review decision refused by the tool", "record", "team_review_refused",
			"review", rv.ID, "team", rv.Team, "tool", tool, "slack_user", clicker, "denial", decision.deny, "reason", res.Text)
		reason := "the manager refused it"
		if res.Text != "" {
			reason = truncateRunes(escapeMrkdwn(res.Text), teamReviewReasonMax)
		}
		a.showTeamReviewStatus(ctx, rv, fmt.Sprintf(teamReviewStatusRefused, clicker, decision.noun(), reason))
		return
	}

	a.finishTeamReview(ctx, rv.ID, decision.deny)
	a.Logger.Info("slack: team review decided", "record", decision.record(),
		"review", rv.ID, "team", rv.Team, "tool", tool, "slack_user", clicker, "subject", a.linkedSubject(clicker), "resumed", accepted != nil)
	a.shortenTeamReview(ctx, rv, decidedHead(rv, clicker, decision), teamReviewDecisionNote(decision, res.Text))
}

// shortenTeamReview rewrites the review's message to one line in the
// channel — head and the summary — and moves the ask, note, the pull
// requests and the link into a reply in the message's thread. The reply is
// posted first: when Slack refuses it, the message is rewritten to the whole
// outcome instead, so nothing of the ask is lost. A failure Slack gave no
// verdict on may have posted the reply, so the message is shortened then all
// the same.
func (a *Adapter) shortenTeamReview(ctx context.Context, rv store.Review, head, note string) {
	text, blocks := teamReviewOneLine(rv, head), []any(nil)
	if err := a.postTeamReviewDetails(ctx, rv, note); err != nil && slackErrorClass(methodChatPostMessage, err) == classPermanent {
		a.Logger.Warn("slack: team review details reply refused; the message keeps them", "review", rv.ID, "error", err)
		text, blocks = teamReviewOutcome(rv, head, note), teamReviewOutcomeBlocks(rv, head, note)
	} else {
		if err != nil {
			a.Logger.Warn("slack: team review details reply failed; it may be posted", "review", rv.ID, "error", err)
		}
		blocks = []any{sectionBlock(text)}
	}
	if err := a.apiClient().chatUpdate(ctx, rv.Channel, rv.TS, text, blocks); err != nil {
		a.Logger.Warn("slack: team review outcome rewrite failed", "review", rv.ID, "error", err)
	}
}

// postTeamReviewDetails posts the decided review's details into its thread.
// The review notified the people its ask mentions already, and a mention
// notifies only when the message is posted, so the reply is posted with its
// mentions as plain text and then rewritten to the details as written.
func (a *Adapter) postTeamReviewDetails(ctx context.Context, rv store.Review, note string) error {
	fallback := teamMessageFallback(rv.Team, rv.Text)
	quietText, quietAsk := quietMentions(fallback), quietMentions(rv.Text)
	ts, err := a.apiClient().postJSON(ctx, methodChatPostMessage, map[string]any{
		paramChannel:  rv.Channel,
		paramThreadTS: rv.TS,
		paramText:     quietText,
		paramBlocks:   teamReviewDetailsBlocks(rv, quietAsk, note),
	})
	if err != nil || (quietText == fallback && quietAsk == rv.Text) {
		return err
	}
	if err := a.apiClient().chatUpdate(ctx, rv.Channel, ts, fallback, teamReviewDetailsBlocks(rv, rv.Text, note)); err != nil {
		a.Logger.Warn("slack: team review details mentions rewrite failed", "review", rv.ID, "error", err)
	}
	return nil
}

// notifyingMentionRe matches what notifies when posted: a user, a user
// group, and @here, @channel and @everyone, each with or without a label.
var notifyingMentionRe = regexp.MustCompile(`<(@[UWB][A-Z0-9]+|!subteam\^[A-Z0-9]+|!here|!channel|!everyone)(?:\|([^>]*))?>`)

// quietMentions writes every mention in s as plain text: its label, or what
// it names.
func quietMentions(s string) string {
	return notifyingMentionRe.ReplaceAllStringFunc(s, func(m string) string {
		groups := notifyingMentionRe.FindStringSubmatch(m)
		if groups[2] != "" {
			return groups[2]
		}
		return "@" + strings.TrimLeft(strings.TrimPrefix(groups[1], "!subteam^"), "@!")
	})
}

// decidedHead names a decision that went through: the outcome, the decider
// and the team.
func decidedHead(rv store.Review, decider string, decision teamReviewDecision) string {
	return fmt.Sprintf("*%s* by <@%s> for %s", decision.outcome(), decider, escapeMrkdwn(rv.Team))
}

// closedHead names the outcome a manager's result closed the review with,
// and the team. The outcome is quoted as plain text.
func closedHead(rv store.Review) string {
	return fmt.Sprintf("*%s* for %s", escapeMrkdwn(rv.Closed), escapeMrkdwn(rv.Team))
}

// teamReviewOneLine is the one line a decided or closed review is shortened
// to: its head and the summary.
func teamReviewOneLine(rv store.Review, head string) string {
	if summary := reviewSummary(rv); summary != "" {
		return head + ": " + summary
	}
	return head + "."
}

// reviewSummary is the review's summary, or the first line of its text when
// the manager gave none. A first line too long for the summary is left out
// rather than cut: a cut can fall inside a link or a mention and leave its
// markup bare.
func reviewSummary(rv store.Review) string {
	if s := strings.TrimSpace(rv.Summary); s != "" {
		return s
	}
	first, _, _ := strings.Cut(strings.TrimSpace(rv.Text), "\n")
	if utf8.RuneCountInString(first) > channels.TeamSummaryMax {
		return ""
	}
	return first
}

// teamReviewDecisionNote is what a decision adds to the ask: the reason of a
// denial, and what the tool said.
func teamReviewDecisionNote(decision teamReviewDecision, result string) string {
	var lines []string
	if decision.deny {
		lines = append(lines, "> "+escapeMrkdwn(decision.reason))
	}
	if said := toolMessage(result); said != "" {
		lines = append(lines, "_"+truncateRunes(escapeMrkdwn(said), teamReviewReasonMax)+"_")
	}
	return truncateRunes(strings.Join(lines, "\n"), slackSectionTextMax)
}

// teamReviewDetailsBlocks renders the details reply: the ask, the decision's
// note in a section of its own so a long ask cannot cut it off, the pull
// requests and the link as small print.
func teamReviewDetailsBlocks(rv store.Review, ask, note string) []any {
	blocks := []any{sectionBlock(truncateRunes(ask, slackSectionTextMax))}
	if note != "" {
		blocks = append(blocks, sectionBlock(note))
	}
	blocks = appendPullRequests(blocks, rv.PullRequests)
	if rv.Link != "" {
		blocks = append(blocks, contextBlock(openLink(rv.Link)))
	}
	return blocks
}

// outcome names a decision that went through, as the message shows it.
func (d teamReviewDecision) outcome() string {
	if d.deny {
		return "Denied"
	}
	return "Approved"
}

// record names the log record of a decision that went through.
func (d teamReviewDecision) record() string {
	if d.deny {
		return "team_review_denied"
	}
	return "team_review_approved"
}

// isTeamReviewActor reports whether clicker is the person whose action the
// review decides: the review names the actor by email, and the clicker's
// linked identity carries the email their Slack account was linked to. A
// review without an actor, or an identity source that exposes none, names
// nobody; the manager's own author check under the person's GitHub grant
// stands regardless.
func (a *Adapter) isTeamReviewActor(rv store.Review, clicker string) bool {
	if rv.Actor == "" {
		return false
	}
	ident, ok := a.OBO.(linkedIdentitySource)
	if !ok {
		return false
	}
	_, email, linked := ident.LinkedIdentity(clicker)
	return linked && email != "" && strings.EqualFold(email, rv.Actor)
}

// tellIfDecided answers a click on a decided review with who decided, or on
// one whose decision is in flight with whose; it reports whether it did. A
// decision closed without an answer here (defaulted, withdrawn, answered
// elsewhere) is decided too.
func (a *Adapter) tellIfDecided(ctx context.Context, rv store.Review, clicker string) bool {
	if !reviewHeld(rv, time.Now()) {
		return false
	}
	a.tellClicker(ctx, rv, clicker, decidedNotice(rv))
	return true
}

// reviewHeld reports whether a review or decision takes no further click:
// done, or claimed by a decision still within its lease.
func reviewHeld(rv store.Review, now time.Time) bool {
	return rv.Done || (rv.DecidedBy != "" && now.Sub(rv.ClaimedAt) <= teamReviewClaimLease)
}

// decidedNotice tells a clicker who decided the review, or whose decision is
// in flight.
func decidedNotice(rv store.Review) string {
	if rv.Decision != nil {
		return decisionNotice(rv)
	}
	switch {
	case rv.Done && rv.Closed != "":
		return fmt.Sprintf(teamReviewClosedNotice, escapeMrkdwn(rv.Closed))
	case !rv.Done:
		return fmt.Sprintf(teamReviewPendingNotice, rv.DecidedBy, teamReviewDecision{deny: rv.Denied}.noun())
	case rv.Denied:
		return fmt.Sprintf(teamReviewDeniedNotice, rv.DecidedBy)
	}
	return fmt.Sprintf(teamReviewApprovedNotice, rv.DecidedBy)
}

// promptTeamReviewConnect answers the URL elicitation muster asked a
// decision for: the review is reopened for the team, the team sees who is at
// muster's link, and the clicker gets a prompt. Its continuation
// remembers the review and the decision, so its Done submits the decision as
// the person. stillAsked is set when muster asked again on the retry of an
// earlier prompt's Done: the prompt is posted again, saying so.
func (a *Adapter) promptTeamReviewConnect(ctx context.Context, rv store.Review, clicker string, decision teamReviewDecision, elicitation *muster.URLElicitation, stillAsked bool) {
	a.Logger.Info("slack: team review waits for the person at muster's link", "record", "team_review_connect",
		"review", rv.ID, "team", rv.Team, "tool", rv.Tool, "slack_user", clicker, "denial", decision.deny, "still_asked", stillAsked)
	status := fmt.Sprintf(teamReviewStatusConnecting, clicker, decision.verb())
	if stillAsked {
		status = fmt.Sprintf(teamReviewStatusStillAsked, clicker, decision.noun())
	}
	a.showTeamReviewStatus(ctx, rv, status)

	promptID, link, err := a.mintPrompt(ctx, elicitationContinuation{slackUser: clicker, channel: rv.Channel, elicitation: elicitation, review: rv.ID, decision: decision}, elicitation.URL)
	if err != nil {
		a.Logger.Warn("slack: team review connect prompt failed", "review", rv.ID, "user", clicker, "error", err)
		a.tellPromptUnavailable(ctx, rv.Channel, clicker, "")
		return
	}
	text := elicitationPromptText(elicitation.Message, fmt.Sprintf(teamReviewConnectNotice, elicitationLead(stillAsked), decision.noun()), link, fmt.Sprintf(teamReviewConnectTail, decision.noun()))
	if err := a.apiClient().postConnectPrompt(ctx, rv.Channel, "", clicker, text, link, promptID); err != nil {
		a.Logger.Warn("slack: team review connect prompt failed", "review", rv.ID, "user", clicker, "error", err)
	}
}

// resumeTeamReviewDecision is the continuation of a Connect prompt posted for
// a review: the person agreed to open the link, so the decision they clicked
// for is submitted again as them, accepting the URL elicitation. A review gone
// meanwhile (its TTL passed) is told to the person alone; so is a store that
// does not answer.
func (a *Adapter) resumeTeamReviewDecision(ctx context.Context, entry elicitationContinuation) {
	rv, found, err := a.reviews().GetReview(ctx, entry.review)
	if err != nil {
		a.Logger.Warn("slack: team review lookup failed", "record", "team_review_store_failed", "review", entry.review, "slack_user", entry.slackUser, "error", err)
		a.tellClickerIn(ctx, entry.channel, entry.review, entry.slackUser, teamReviewUnavailableNotice)
		return
	}
	if !found {
		a.tellClickerIn(ctx, entry.channel, entry.review, entry.slackUser, teamReviewExpiredNotice)
		return
	}
	if a.Tools == nil {
		a.Logger.Error("slack: team review resume without a tool caller", "review", entry.review)
		return
	}
	a.decideTeamReview(ctx, rv, entry.slackUser, entry.decision, entry.elicitation)
}

// callOrAccept calls tool as the person whose token it is, or, with accepted
// set, retries the elicitation's saved call with their accept.
func (a *Adapter) callOrAccept(ctx context.Context, token, tool string, args map[string]any, accepted *muster.URLElicitation) (muster.Result, error) {
	if accepted == nil {
		return a.Tools.CallTool(ctx, token, tool, args)
	}
	if a.URLElicitations == nil {
		return muster.Result{}, errors.New("slack: no URL elicitation answerer")
	}
	return a.URLElicitations.Accept(ctx, token, accepted)
}

// teamReviewOutcome is the text the review message is rewritten to once it is
// decided or closed and its details could not go into the thread: the head,
// the ask, and the note (the reason of a denial, what the tool said).
func teamReviewOutcome(rv store.Review, head, note string) string {
	text := teamReviewOutcomeHead(rv, head)
	if note != "" {
		text += "\n" + note
	}
	return truncateRunes(text, slackSectionTextMax)
}

// teamReviewOutcomeHead is the head and the ask.
func teamReviewOutcomeHead(rv store.Review, head string) string {
	return truncateRunes(head+".\n"+rv.Text, slackSectionTextMax)
}

// toolMessage is what of a tool's answer is shown to people: a plain text as
// written; of a JSON object its "message" field — a tool that answers agents
// with structured data puts the sentence for a channel there — and nothing of
// a JSON object without one. Structured data is for the caller, not the team.
func toolMessage(result string) string {
	result = strings.TrimSpace(result)
	if result == "" {
		return ""
	}
	var object map[string]any
	if err := json.Unmarshal([]byte(result), &object); err != nil {
		if strings.HasPrefix(result, "[") || strings.HasPrefix(result, "{") {
			return "" // structured, but not an object with a message
		}
		return result
	}
	message, _ := object["message"].(string)
	return strings.TrimSpace(message)
}

// teamReviewOutcomeBlocks renders the decided review: the outcome, the pull
// requests, and the link kept as small print so the change stays one click
// away.
func teamReviewOutcomeBlocks(rv store.Review, head, note string) []any {
	blocks := []any{sectionBlock(teamReviewOutcomeHead(rv, head))}
	if note != "" {
		blocks = append(blocks, sectionBlock(note))
	}
	blocks = appendPullRequests(blocks, rv.PullRequests)
	if rv.Link != "" {
		blocks = append(blocks, contextBlock(openLink(rv.Link)))
	}
	return blocks
}

// showTeamReviewStatus records status as the review's current status line and
// rewrites the message with it, buttons kept. A review decided meanwhile, or a
// store that cannot say, leaves the message alone: it must never be rewritten
// back to its buttons over a decision.
func (a *Adapter) showTeamReviewStatus(ctx context.Context, rv store.Review, status string) {
	if !a.setTeamReviewStatus(ctx, rv.ID, status) {
		return
	}
	rv.Status = status
	if err := a.apiClient().chatUpdate(ctx, rv.Channel, rv.TS, teamMessageFallback(rv.Team, rv.Text), teamReviewBlocks(rv)); err != nil {
		a.Logger.Warn("slack: team review status rewrite failed", "review", rv.ID, "error", err)
		return
	}
	// A decision or a close that lands between the record and this rewrite
	// is overwritten by the buttons: put its line back.
	if now, found, err := a.reviews().GetReview(ctx, rv.ID); err == nil && found && now.Done {
		a.restoreTeamReviewLine(ctx, now)
	}
}

// restoreTeamReviewLine rewrites a decided or closed review's message to its
// one line again; its details are in the thread already.
func (a *Adapter) restoreTeamReviewLine(ctx context.Context, rv store.Review) {
	head := closedHead(rv)
	if rv.Closed == "" {
		head = decidedHead(rv, rv.DecidedBy, teamReviewDecision{deny: rv.Denied})
	}
	text := teamReviewOneLine(rv, head)
	if err := a.apiClient().chatUpdate(ctx, rv.Channel, rv.TS, text, []any{sectionBlock(text)}); err != nil {
		a.Logger.Warn("slack: team review line restore failed", "review", rv.ID, "error", err)
	}
}

// tellClicker answers a click on a review somebody else decided, visibly only
// to the clicker, in the channel where they clicked: the message itself says
// nothing new to them.
func (a *Adapter) tellClicker(ctx context.Context, rv store.Review, clicker, text string) {
	a.tellClickerIn(ctx, rv.Channel, rv.ID, clicker, text)
}

// tellClickerIn is tellClicker for a review the gateway holds no record of,
// located by the channel the click came from.
func (a *Adapter) tellClickerIn(ctx context.Context, channel, id, clicker, text string) {
	if err := a.apiClient().postEphemeralText(ctx, channel, clicker, "", text); err != nil {
		a.Logger.Warn("slack: team review notice failed", "review", id, "user", clicker, "error", err)
	}
}

// linkedSubject is the muster subject of a linked Slack user, for the record;
// empty when the token source does not expose identities.
func (a *Adapter) linkedSubject(slackUser string) string {
	if ident, ok := a.OBO.(linkedIdentitySource); ok {
		sub, _, _ := ident.LinkedIdentity(slackUser)
		return sub
	}
	return ""
}

// --- review records: one atomic update of the store's record per transition ---

// reviews returns the store the review records live in: Adapter.Reviews, the
// gateway's store, or localStore for an adapter given none.
func (a *Adapter) reviews() store.ReviewStore {
	if a.Reviews != nil {
		return a.Reviews
	}
	return a.localStore()
}

// claimTeamReview marks the review as being decided by user, as one atomic
// update of the record, so of two clicks — on one replica or two — exactly
// one takes it. It reports the record as it stands after the attempt: found
// is false for a review that is gone, claimed false when another decision is
// in flight or done (current.DecidedBy says whose, current.Denied which). A
// claim without an outcome older than teamReviewClaimLease is taken over: the
// process that held it died mid-call.
func (a *Adapter) claimTeamReview(ctx context.Context, id, user string, deny bool) (current store.Review, found, claimed bool, err error) {
	now := time.Now()
	found, err = a.reviews().UpdateReview(ctx, id, func(r *store.Review) bool {
		claimed = false
		if reviewHeld(*r, now) {
			current = *r
			return false
		}
		r.DecidedBy, r.ClaimedAt, r.Denied = user, now, deny
		current, claimed = *r, true
		return true
	})
	return current, found, claimed, err
}

// releaseTeamReview reopens a review whose decision did not go through; one
// a result closed while the decision was in flight is closed instead, and
// reported. A store that does not answer is logged: the lease frees the claim
// in time.
func (a *Adapter) releaseTeamReview(ctx context.Context, id string) (store.Review, bool) {
	var closed store.Review
	ok := false
	if _, err := a.reviews().UpdateReview(ctx, id, func(r *store.Review) bool {
		ok = false
		if r.Done {
			return false
		}
		r.DecidedBy, r.ClaimedAt, r.Denied = "", time.Time{}, false
		if r.Closed != "" {
			r.Done, r.Status = true, ""
			closed, ok = *r, true
		}
		return true
	}); err != nil {
		a.Logger.Warn("slack: team review release failed", "record", "team_review_store_failed", "review", id, "error", err)
	}
	return closed, ok
}

// reopenTeamReview releases the review after a decision that did not go
// through. It reports true when a result closed the review meanwhile: the
// message is then shortened to that outcome, and the caller says nothing
// more about the click.
func (a *Adapter) reopenTeamReview(ctx context.Context, id string) bool {
	closed, ok := a.releaseTeamReview(ctx, id)
	if ok {
		a.Logger.Info("slack: team review closed by a result", "record", "team_review_closed", "review", id, "team", closed.Team, "outcome", closed.Closed)
		a.shortenTeamReview(ctx, closed, closedHead(closed), "")
	}
	return ok
}

// finishTeamReview records the decision as done; the record stays until its
// TTL so a late click is told who decided, and how.
func (a *Adapter) finishTeamReview(ctx context.Context, id string, denied bool) {
	if _, err := a.reviews().UpdateReview(ctx, id, func(r *store.Review) bool {
		r.Done, r.Denied, r.Status, r.Closed = true, denied, "", ""
		return true
	}); err != nil {
		a.Logger.Warn("slack: team review finish failed", "record", "team_review_store_failed", "review", id, "error", err)
	}
}

// closeTeamReview records outcome as what closed the review, nobody having
// decided it, and reports the closed review. A review decided or closed
// already is left alone. One claimed by a click in flight keeps the outcome
// for that click to settle: a decision that goes through wins, one that does
// not closes the review instead of reopening it (reopenTeamReview).
func (a *Adapter) closeTeamReview(ctx context.Context, id, outcome string) (store.Review, bool, error) {
	now := time.Now()
	var closed store.Review
	ok := false
	found, err := a.reviews().UpdateReview(ctx, id, func(r *store.Review) bool {
		ok = false
		if r.Decision != nil || r.Done {
			return false
		}
		r.Closed = outcome
		if reviewHeld(*r, now) {
			return true
		}
		r.Done, r.Status = true, ""
		r.DecidedBy, r.ClaimedAt, r.Denied = "", time.Time{}, false
		closed, ok = *r, true
		return true
	})
	if err != nil {
		return store.Review{}, false, err
	}
	return closed, found && ok, nil
}

// setTeamReviewStatus records the status line of an open review. It reports
// false for a review that is unknown or decided already — whose message must
// not be rewritten back to the buttons — and for a store that cannot say.
func (a *Adapter) setTeamReviewStatus(ctx context.Context, id, status string) bool {
	set := false
	found, err := a.reviews().UpdateReview(ctx, id, func(r *store.Review) bool {
		set = false
		if r.Done {
			return false
		}
		r.Status, set = status, true
		return true
	})
	if err != nil {
		a.Logger.Warn("slack: team review status update failed", "record", "team_review_store_failed", "review", id, "error", err)
		return false
	}
	return found && set
}
