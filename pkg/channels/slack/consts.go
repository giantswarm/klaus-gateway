package slack

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	pkga2a "github.com/giantswarm/klaus-gateway/pkg/a2a"
	"github.com/giantswarm/klaus-gateway/pkg/auth/musterlink"
	"github.com/giantswarm/klaus-gateway/pkg/channels"
)

// Slack event type strings. Slack's current Agent view no longer sends
// assistant_thread_started; app_home_opened (tab "messages") and
// app_context_changed are its replacement lifecycle events
// (docs.slack.dev/ai/developing-ai-apps).
const (
	evtMessage           = "message"
	evtAppMention        = "app_mention"
	evtMemberJoined      = "member_joined_channel"
	evtAppHomeOpened     = "app_home_opened"
	evtAppContextChanged = "app_context_changed"
	// evtAgentSessionStopped is the user clicking the stop button Slack renders
	// on the native working indicator. Slack only offers that button to apps
	// subscribed to this event, so the subscription is what creates the button.
	evtAgentSessionStopped = "agent_session_stopped"
)

// tabMessages is the app_home_opened tab value for the assistant Messages tab;
// the home and about tabs are not surfaces the adapter serves.
const tabMessages = "messages"

// subtypeThreadBroadcast marks a thread reply the author asked Slack to also
// send to the channel. It is a normal human reply (its payload carries user,
// text, ts, and thread_ts); every subtype other than it and subtypeFileShare
// (message_changed, message_deleted, bot_message, …) is not a new user
// instruction and is never routed.
const subtypeThreadBroadcast = "thread_broadcast"

// subtypeFileShare marks a message carrying an uploaded file. Slack sets it on
// every human message with an attachment, so it must route like a plain
// message: without it, an image sent as a bare thread reply or a DM (no
// app_mention twin to carry the files) never reaches the agent.
const subtypeFileShare = "file_share"

// HITL Block Kit action IDs.
const (
	hitlApprove = "hitl_approve"
	hitlDeny    = "hitl_deny"
	hitlChat    = "hitl_chat"   // reply with a follow-up question instead of yes/no
	hitlChoice  = "hitl_choice" // ask_user single long-text choice (section accessory button, per index)
	hitlSubmit  = "hitl_submit" // ask_user radio/checkbox Submit button
	hitlGroup   = "hitl_group"  // ask_user radio_buttons/checkboxes element action_id
	hitlText    = "hitl_text"   // ask_user form plain_text_input element action_id, for a question without choices
)

// hitlGroupBlock is the block_id of an ask_user radio/checkbox block. The
// interaction handler reads the selection out of state.values[block_id][action_id]
// on Submit; a per-choice checkbox layout appends "_<index>" for a stable id per block.
const hitlGroupBlock = "hitl_group_block"

// hitlQGroupPrefix prefixes the block_id of one question's widget in a
// multi-question ask_user form: the full id is hitlQGroupPrefix + "_<question
// index>". The handler maps each selection back to its question by parsing the
// index out of the block_id (see submitState). The prefix is
// distinct from hitlGroupBlock so the single-question and form readers never
// cross-read one another's state.
const hitlQGroupPrefix = "hitl_q"

// Access-consent Block Kit action IDs. The button value encodes the thread and
// the newcomer being decided (see encodeAccessValue), since one initiator can
// have several pending approvals at once.
const (
	accessAllow = "access_allow"
	accessDeny  = "access_deny"
)

// oboSignIn is the action_id on the OBO "Sign in" URL button. The button opens
// its url directly; the interaction payload Slack still sends is acked without
// action. The completed link is confirmed by OnUserLinked from the recorded
// anchor, not by the click.
const oboSignIn = "obo_sign_in"

// connectorConnect is the Connect prompt's Block Kit action ID: a URL button
// opening the server's link in the browser. On a URL elicitation's prompt
// its click continues nothing: the person is done there only once they say
// so with elicitationDone (or muster sends their browser to the return).
const connectorConnect = "connector_connect"

// elicitationDone is a URL elicitation prompt's Done button: the person is
// done at the link. Its value is the prompt's completion state; its first
// click by the person the prompt is for runs what the prompt holds (the
// elicitation's accept), and muster decides the outcome on the retry.
const elicitationDone = "elicitation_done"

// Labels of a URL elicitation prompt's buttons. The link button is neutral,
// the same for a sign-in, a tool approval or any later elicitation, and
// names the host it opens (elicitationOpenLabel + " " + host).
const (
	elicitationOpenLabel = "Open ↗"
	elicitationDoneLabel = "Done"
)

// connectorDecline is a Connect prompt's Not now button: the person will not
// open the link. Its value is the prompt's completion state.
const connectorDecline = "connector_decline"

// signInButtonLabel labels a workspace's muster sign-in button, which is no
// URL elicitation.
const signInButtonLabel = "Sign in"

// musterCallToolMetaTool is muster's aggregating meta-tool. Agents typically
// reach muster's tools through it, so the inner tool name arrives in the
// call's arguments ({"name": "<tool>", ...}) rather than as the stream's tool
// name.
const musterCallToolMetaTool = "call_tool"

// connectorCompletionTTL bounds a URL elicitation prompt's completion state:
// the window between the prompt posting and the person's Done or muster's
// return. Matched to the longest a muster approval can be decided
// (approval.ttl, at most 30m); past it Done says the prompt can no longer
// continue.
const connectorCompletionTTL = 30 * time.Minute

// What a Done or Not now that continues nothing tells the person: the prompt
// was answered already (an earlier click, muster's return, or its flow
// settled otherwise), or no completion state of it is here (past
// connectorCompletionTTL, a restart, or another replica posted it; the state
// lives in the process that posted the prompt).
const (
	promptAlreadyContinuedNotice = "This prompt was already answered."
	promptGoneNotice             = "This prompt can no longer continue: it is older than 30 minutes, or the app restarted or runs as more than one instance and another one posted it. Ask again (send your message again or click again where you started) to get a new prompt."
)

// Texts of a task paused on an MCP server's URL elicitation
// (postMCPSignInPrompt): a sign-in, a tool approval or any later one, which
// the gateway does not tell apart. The server's own message is the heading,
// followed by who asked (the MCP server, muster for a platform agent).
// signInWaitingNote names the person (a Slack user ID) and the server;
// signInPromptLead stands in for a server that sent no message.
const (
	signInWaitingNote        = "Waiting for <@%s> (asked by *%s*)."
	signInPromptLead         = "*%s* asks you to open a link so the agent can continue."
	signInAskedBy            = "Asked by *%s*."
	signInPromptTail         = "Open it, then choose *Done* here: the agent continues."
	signInLinkUnusableNotice = "Its link is not one the app opens (it must be https, short enough to show whole, and written out without spaces, hidden characters or credentials). Reply here or choose *Not now*."
	signInAcceptedLine       = "<@%s> is done."
	signInDeclinedLine       = "<@%s> chose not now."
	signInDismissedNotice    = "Not now. The agent continues without it."
	signInContinuingNotice   = "Done. The agent continues."
	signInResumeText         = "Done, continue"
	signInMessageMaxRunes    = 500
	signInServerNameMaxRunes = 100
)

// sessionConnectNote is the context line of the prompt that answers a
// Session start muster asked a URL elicitation for (a sign-in a server the
// start goes through waits for, an approval of the start), under muster's
// message as the heading; the link follows, then sessionConnectTail.
const (
	sessionConnectNote = "%s before the conversation can start."
	sessionConnectTail = "Open it, then choose *Done*: your message goes to the agent."
)

// The first words of the context line of a prompt for a URL elicitation
// muster answered one of the gateway's own calls with: who asked, or, on the
// prompt posted again when muster still asks after Done (an approval not
// decided yet, which muster does not wait for; a sign-in not finished while
// it waited), that the person is not done there yet.
const (
	elicitationAskedLead      = "Asked by *muster*"
	elicitationStillAskedLead = "Not done yet: *muster* still asks"
)

// elicitationLead is the context line's first words for a prompt posted
// first (stillAsked false) or again after Done.
func elicitationLead(stillAsked bool) string {
	if stillAsked {
		return elicitationStillAskedLead
	}
	return elicitationAskedLead
}

// sessionConnectOwnerNote answers a collaborator whose turn would start the
// thread owner's Session: the consent is the owner's to give, so no link for
// the sender; %s is the owner's Slack user ID.
const sessionConnectOwnerNote = "The conversation can't start yet: *muster* asks <@%s> first. Ask them to mention the agent here, then send your message again."

// The waiting line a Session start's Connect prompt posts in a channel
// thread, which everyone sees: whom the thread waits for and, while their DM
// holds the card, where the button is; it never carries the link, which is
// the person's alone. Once the person is done it says so. %s is the person's
// Slack user ID. The card is rewritten once the consent is
// settled: sessionConnectCardDone when the prompt's own click continued and
// the held message runs, sessionConnectCardConnected when the person's next
// turn found muster no longer asking and the held message stays unsent.
const (
	sessionConnectWaitingFormat   = "Waiting for <@%s> at *muster*'s link"
	sessionConnectWaitingDMHint   = " (the prompt is in a direct message from the app)"
	sessionConnectConnectedFormat = "<@%s> is done."
	sessionConnectDeclinedFormat  = "<@%s> chose not now."
	sessionConnectCardDone        = "Done. Your message is on its way to the agent."
	sessionConnectCardConnected   = "Done."
)

// What a Session start's surfaces say when muster refused the retry of its
// Done (the person declined the approval on muster's page, it expired):
// the held message was not sent. %s in sessionConnectRefusedFormat is the
// person's Slack user ID, in sessionConnectCardRefused muster's words.
const (
	sessionConnectRefusedFormat = "<@%s> is done; the conversation did not start."
	sessionConnectCardRefused   = "Your message was not sent: %s"
)

// sessionConnectSupersededNote replaces the earlier card of a DM
// conversation when a later message gets a card of its own, so one button is
// live.
const sessionConnectSupersededNote = "Use the newer prompt below."

// connectorContinuingNotice replaces a Connect prompt on its Done;
// connectorDeclinedNotice once the person chose Not now, which dropped what
// it held.
const (
	connectorContinuingNotice = "Done. What waited for it goes ahead."
	connectorDeclinedNotice   = "Not now. What waited for it was not sent; try again when you're ready."
)

// signInLinkOpensLead leads the domain a sign-in link opens, shown in bold
// above the whole link; signInLinkPunycodeWarning follows an
// internationalized domain, shown in its punycode form.
const (
	signInLinkOpensLead       = "Opens "
	signInLinkPunycodeWarning = ":warning: This domain is internationalized (shown in its `xn--` punycode form) and may imitate another one. Open it only if you expected this address."
)

// payloadTypeBlockActions is the interaction payload type for Block Kit button
// clicks; payloadTypeMessageAction is the type for message shortcuts (the ⋯ →
// Apps menu); payloadTypeViewSubmission is the type for a submitted modal (the
// agent picker). Other payload types (global shortcuts) are not routed.
const (
	payloadTypeBlockActions   = "block_actions"
	payloadTypeMessageAction  = "message_action"
	payloadTypeViewSubmission = "view_submission"
)

// Agent picker modal (slashcmd.go): callback and block/action ids, labels,
// and the notices its two steps post through the slash command's response_url.
const (
	askAgentCallbackID       = "ask_agent"
	askAgentAgentBlockID     = "ask_agent_agent"
	askAgentAgentActionID    = "agent"
	askAgentQuestionBlockID  = "ask_agent_question"
	askAgentQuestionActionID = "question"
	askAgentContextBlockID   = "ask_agent_context"
	askAgentContextActionID  = "context"
	askAgentContextValue     = "include"
	// askAgentWorkspaceBlockID prefixes the Workspace input's block_id, which
	// gains a revision on every redraw for a new agent: Slack keeps what a
	// person picked in an input whose block_id stays, so only a new one takes
	// the new preset.
	askAgentWorkspaceBlockID  = "ask_agent_workspace"
	askAgentWorkspaceActionID = "workspace"
	// askAgentWorkspaceNoneValue is the No workspace option's value; no
	// workspace name (a Kubernetes name) can be it.
	askAgentWorkspaceNoneValue = "*none*"

	askAgentModalTitle           = "New conversation" // modal titles and button labels are capped at 24 chars
	askAgentSubmitLabel          = "Start thread"
	askAgentShortcutSubmitLabel  = "Start conversation" // the shortcut's thread exists already
	askAgentCloseLabel           = "Cancel"
	askAgentAgentLabel           = "Agent"
	askAgentAgentPlaceholder     = "Type to search or pick an agent"
	askAgentWorkspaceLabel       = "Workspace"
	askAgentWorkspacePlaceholder = "Type to search or pick a workspace"
	// askAgentWorkspaceNoneGroup heads the No workspace option when the
	// workspaces are grouped by Organization.
	askAgentWorkspaceNoneGroup = "Without a workspace"
	// askAgentWorkspaceLastHint sits under the Workspace select when its
	// preset is the workspace the person last started the agent with; %s is
	// the agent's display name.
	askAgentWorkspaceLastHint = "Last used with %s."
	// askAgentWorkspaceDefaultHint sits under it when its preset is the
	// agent's default workspace; %s is the agent's name.
	askAgentWorkspaceDefaultHint = "The default of %s."
	// askAgentWorkspacePromptQuote follows a workspace refusal sent privately
	// after a submission: the modal is gone, so the prompt is handed back,
	// quoted.
	askAgentWorkspacePromptQuote = "\nYour prompt:\n>%s"
	// askAgentWorkspaceConnectTail follows the connect links of a submission
	// whose workspace waits on a provider: nothing holds the prompt, so the
	// person starts again once connected.
	askAgentWorkspaceConnectTail = " Nothing was started; once connected, start again with the workspace."
	askAgentQuestionLabel        = "Prompt"
	askAgentQuestionPlaceholder  = "What should the agent look into?"
	// askAgentDefaultHint sits under the agent select when the default agent
	// is on the list; %s is its display name. "Workspace" is the agent's
	// workspace beside it, so the hint does not call Slack's one that.
	askAgentDefaultHint = "%s is the default agent."
	// The line that opens the modal: where the conversation lands. %s is the
	// channel, rendered by Slack from its <#id> mention. In a channel the line
	// ends with askAgentLeadAudience; a DM has no other readers and no one else
	// to instruct the agent, so its line says less.
	askAgentLeadNewThread     = "Starts a thread in <#%s> under the agent's name."
	askAgentLeadMessageThread = "Starts this message's thread in <#%s> under the agent's name."
	askAgentLeadThread        = "Continues this thread in <#%s> under the agent's name."
	askAgentLeadAudience      = " Anyone in the channel can read it; you decide who may instruct the agent."
	askAgentLeadDMMessage     = "Starts this message's thread under the agent's name."
	askAgentLeadDM            = "Continues this thread under the agent's name."
	askAgentLeadDMNew         = "Starts a conversation here under the agent's name."
	// askAgentContextLabel titles the thread-context checkbox and
	// askAgentContextOption is its one option. Deliberately without a count:
	// counting the thread would mean reading it before views.open, and the
	// trigger the modal opens on dies three seconds after Slack issued it.
	askAgentContextLabel  = "Thread context"
	askAgentContextOption = "Include the earlier messages in this thread"

	// modalMaxAgents is Slack's static_select option cap; modalOptionLabelMax
	// its option label cap; plainTextInputMax the plain_text_input max_length.
	modalMaxAgents      = 100
	modalOptionLabelMax = 75
	plainTextInputMax   = 3000
	modalHintMax        = 2000 // an input block's hint text

	// askAgentAskedBy is the first line of the question the gateway posts on
	// submit, above the quoted question: who asked, and which agent.
	askAgentAskedBy = "<@%s> asked *%s*:"

	// The command runs in a channel and in a direct message, so its sign-in
	// notice names neither: the bot answers `login` on both surfaces.
	slashCommandSignInNotice     = rosterSignInLead + ", then run the command again."
	slashCommandSlowNotice       = "Listing the agents took too long for Slack's picker. Run the command again."
	slashCommandOpenFailedNotice = "The agent picker did not open. Run the command again."
	askAgentIncompleteNotice     = "Pick an agent and type a prompt, then submit again."
	// askAgentThreadBoundNotice refuses the shortcut in a thread that already
	// talks to an agent: the picker opens conversations, and a second one in
	// the same thread would fork it. %s is the bound agent's display name.
	askAgentThreadBoundNotice = "This thread already talks to *%s*. Reply in the thread to ask it: the picker starts conversations only in threads without one."
	// askAgentThreadOwnedNotice refuses the shortcut in a thread that already
	// has an owner other than the invoker: the picker would make the owner's
	// delegated identity act on the invoker's word without the owner's consent.
	// A reply in the thread takes the normal path, where the owner is asked.
	// %s is the owner's Slack user id.
	askAgentThreadOwnedNotice = "This thread belongs to <@%s>. Reply in the thread, and they are asked to allow you, or start a new thread."
	askAgentInviteNotice      = "The bot is not a member of this channel, so the conversation did not start. Invite the bot to the channel and try again."
	askAgentPostFailedNotice  = "Your question was not posted in this channel. Try again."
	// askAgentForeignDMNotice answers a picker opened in somebody else's direct
	// message — Slack offers the command in every conversation the person is
	// in, and the shortcut reaches any message they can see; the bot is in
	// neither. Trying again cannot help, so the notice says where a
	// conversation does start. It names no entry point, because both reach it.
	askAgentForeignDMNotice = "This is a direct message the bot is not part of, so the conversation did not start. Start it in a channel, or in your own direct message with the bot."
	// threadContextFailedNotice tells the person who opened the conversation
	// that the thread could not be read, so they know the agent is answering
	// without what the thread already said. %s is Slack's reason. The turn
	// itself runs regardless, which is why this is a notice and not a refusal.
	threadContextFailedNotice = "The earlier messages in this thread could not be read (`%s`), so the agent sees only your question."
	// catchUpFailedNotice tells the person whose message ended a thread's
	// mute that what was written while it was muted could not be read, so the
	// agent answers without it. %s is Slack's reason.
	catchUpFailedNotice = "The messages written while the agent was muted could not be read (`%s`), so the agent sees only your message."
)

// pickerOpenBudget bounds the work between a slash command arriving and
// views.open: Slack invalidates the trigger_id after 3 seconds.
const pickerOpenBudget = 2500 * time.Millisecond

// inspectShortcutCallbackID is the callback_id of the "Inspect agent steps"
// message shortcut registered in deploy/slack/manifest.yaml. Invoked from any
// message in a thread, it replies with an ephemeral rendering of the thread's
// retained tool-call log (see inspect.go).
const inspectShortcutCallbackID = "inspect_agent_steps"

// inspectViewCallbackID names the inspection modal, and inspectToggleAction
// its "Show details" / "Hide" buttons, whose value is the call's entry id.
const (
	inspectViewCallbackID = "inspect_agent_steps_view"
	inspectToggleAction   = "inspect_toggle"
)

// inspectOpenAction is the "Show tool calls" button a reply with failed tool
// calls ends with; a click opens the thread's inspection modal, as the
// shortcut does.
const inspectOpenAction = "inspect_open"

// askAgentShortcutCallbackID is the callback_id of the "Ask an agent here"
// message shortcut registered in deploy/slack/manifest.yaml. Invoked on any
// message, it opens the agent picker and starts the conversation inside that
// message's thread — the one thing the slash command cannot do, since Slack
// sends no thread with it (see slashcmd.go).
const askAgentShortcutCallbackID = "ask_agent_here"

// labelApproved is the human-readable resume text / approve keyword shared by
// the button and free-text decision paths.
const labelApproved = "approved"

// wordYes is the plain-affirmative approve keyword.
const wordYes = "yes"

// maxChoiceOptions caps how many ask_user choices render as an interactive
// widget (radio_buttons/checkboxes cap at 10 options; the section-per-choice
// long-text layout stays under the 50-blocks-per-message limit). Beyond this,
// choices render as text and the user replies free-text in-thread.
const maxChoiceOptions = 10

// choiceLabelWidgetMax is the Block Kit option-object text limit (75 runes for
// select/overflow and radio/checkbox alike). A choice longer than this cannot
// render in a widget without truncation, so the renderer falls back to the
// section-per-choice layout, which carries the full text in a 3000-char section.
const choiceLabelWidgetMax = 75

// maxFormQuestions caps how many questions a multi-question ask_user prompt
// renders as a single interactive form. Each question costs a section plus a
// widget or text input block, and the form adds the Submit and the reply hint
// (2N+2 blocks), so this keeps a full form under the 50-blocks-per-message
// limit. A prompt with more questions
// renders as text.
const maxFormQuestions = 20

// formTextAnswerLabel labels the text input of a form question without
// choices; the question itself is the section above it.
const formTextAnswerLabel = "Your answer"

// formReplyHint closes a form: a reply in the thread answers it too, read one
// line per question (answersFromText).
const formReplyHint = "Or reply in this thread, one line per question."

// Default progress reaction emoji names (no surrounding colons). Overridable
// via config so a workspace can pick emoji its members recognise.
const (
	defaultWorkingEmoji = "eyes"
	defaultDoneEmoji    = "white_check_mark"
	defaultFailedEmoji  = "x"
)

// busyNotice is posted when a button click is rejected because another turn
// is already in flight on its thread (per-thread serialization); a message
// waits in the thread's inbox instead.
const busyNotice = "Still answering the previous message. Send this one again once the reply has landed, or reply `stop` to interrupt it."

// tokenErrorNotice is shown (ephemerally) when minting a user's muster token
// fails for a reason other than not being linked (a transient refresh failure).
// storeUnavailableNotice tells the author of a message that the routing store
// could not record the thread, so the turn was not run. Ephemeral, in-thread.
const storeUnavailableNotice = "The thread state could not be read, so your message was not sent to the agent. Try again in a moment."

// answerStoreUnavailableNotice tells a person who clicked a prompt that the
// thread's row could not be read or written, so their answer did not reach
// the agent; the prompt stays as it is.
const answerStoreUnavailableNotice = "The thread state could not be accessed, so your answer was not sent to the agent. Try again in a moment."

const promptNotReadyNotice = "This prompt is not ready to accept an answer. Try again in a moment."

const tokenErrorNotice = "Your Giant Swarm sign-in could not be refreshed. Try again in a moment. If it keeps failing, mention the bot with `login` to sign in again."

// loginRefreshFailedNotice is shown (ephemerally) before the sign-in prompt
// when login finds a sign-in that muster's token endpoint would not renew.
const loginRefreshFailedNotice = "Your Giant Swarm sign-in could not be refreshed, so here is a new sign-in link."

// logoutFailedNotice is shown (ephemerally) when logout could not remove the
// link from the store, so the person does not believe they are signed out.
const logoutFailedNotice = "The sign-out failed: your sign-in could not be removed. Mention the bot with `logout` again in a moment."

// accessDecisionRefusal is shown (ephemerally) when a user who is not permitted
// in the thread clicks an in-thread tool Approve/Deny button.
const accessDecisionRefusal = "Only the thread owner and the people they allowed can approve or deny this action."

// Workspace prompt (workspace_prompt.go): the select of the initiator's
// workspaces and the No workspace button a new thread's Session waits on.
const (
	workspaceSelectAction  = "workspace_select"
	workspaceNoneAction    = "workspace_none"
	workspacePromptBlockID = "workspace_prompt"
	workspaceNoneLabel     = "No workspace"
	// workspaceNoOrganization groups the workspaces that name no
	// Organization.
	workspaceNoOrganization = "Other"
)

// workspacePromptText asks the initiator (%s) for the thread's workspace.
const workspacePromptText = "*Which workspace should this conversation work in?*\nThe agent starts once <@%s> picks one, or *No workspace*. The list shows when each workspace last synced its repositories."

// workspaceChosenNotice replaces the prompt once a workspace (%s) is chosen,
// by the initiator (%s); workspaceNoneNotice once none is.
const (
	workspaceChosenNotice = "Working in workspace *%s*, chosen by <@%s>."
	workspaceNoneNotice   = "Working without a workspace, chosen by <@%s>."
)

// workspaceChoiceRefusal answers a click on another person's prompt; %s is
// the initiator.
const workspaceChoiceRefusal = "Only <@%s>, who started this thread, chooses its workspace."

// workspacePromptExpiredNotice answers a click on a prompt that is no longer
// open, and workspacePromptClosedText replaces that prompt.
const (
	workspacePromptExpiredNotice = "This workspace choice has expired. Mention me again to start; you will be asked again."
	workspacePromptClosedText    = "This workspace choice has expired."
)

// The answers to a workspace (the first %s) authorize_workspace did not grant,
// told to the initiator alone; the choice stays open and nothing starts.
// workspaceRefusedNote names the repositories they cannot read (%s);
// workspaceUnavailableNote says why no Session can start on it yet (%s),
// workspaceNotSyncedReason when the workspace-manager gives no reason;
// workspaceConnectNote asks them to connect a provider (%s) first, and
// workspaceConnectHow adds the workspace-manager's word on how (%s) when
// muster issued no sign-in link for it; workspaceSignInNote leads muster's own
// sign-in before the workspace-manager answers for them;
// workspaceCheckFailedNote is the answer when nobody could be asked.
// workspacePickAgainTail offers the choice again, and workspaceConnectTail
// says how the held message goes on once connected.
const (
	workspaceRefusedNote     = "You cannot start in workspace *%s*: you cannot read %s."
	workspaceUnavailableNote = "Cannot start in workspace *%s* yet: %s."
	workspaceNotSyncedReason = "it has not synced yet"
	workspaceConnectNote     = "Connect *%s* first, so the agent can work in workspace *%s* as you."
	workspaceSignInNote      = "*muster* asks you to sign in before the agent can work in workspace *%s* as you:"
	workspaceConnectHow      = " The workspace-manager says: %s."
	workspaceCheckFailedNote = "Could not check workspace *%s* right now."
	workspacePickAgainTail   = " Nothing was started; pick another workspace or *No workspace*."
	workspaceConnectTail     = " Your message is kept: once connected, pick the workspace again or mention me."
)

// The answers when the agent's default workspace (the first %s) starts
// nothing, told to the initiator alone, as the workspaceRefusedNote family
// is: workspaceDefaultPickTail follows any but a provider to connect with
// the slash command (%s) that starts in another workspace or none, and
// workspaceDefaultConnectTail follows the connect prompts. Once it starts,
// workspaceDefaultNotice names it in the thread, with the slash command
// (%s) that picks another.
const (
	workspaceDefaultRefusedNote     = "You cannot start in workspace *%s*, this agent's default: you cannot read %s."
	workspaceDefaultUnavailableNote = "Cannot start in workspace *%s*, this agent's default, yet: %s."
	workspaceDefaultCheckFailedNote = "Could not check workspace *%s*, this agent's default, right now."
	workspaceDefaultPickTail        = " Nothing was started; pick another workspace or *No workspace* in `%s`."
	workspaceDefaultConnectTail     = " Your message is kept: once connected, mention me and it runs."
	workspaceDefaultNotice          = "Working in workspace *%s*, this agent's default. To work in another, start with `%s` and pick it."
)

// The answers to a collaborator whose turn on a thread's workspace (the first
// %s) authorize_workspace did not grant, told to them alone; the turn does not
// run. collaboratorWorkspaceRefusedNote names the repositories they cannot
// read (%s), collaboratorWorkspaceOwnTail follows it with the slash command
// that starts a conversation of their own (%s), collaboratorWorkspaceUnavailableNote says why the check could
// not decide (%s), collaboratorWorkspaceCheckFailedNote is the answer when
// nobody could be asked, and collaboratorWorkspaceConnectTail follows the
// connect prompt, whose message is held for heldTTL;
// collaboratorWorkspaceHeldDroppedTail follows any other answer that drops
// the messages held meanwhile. collaboratorWorkspaceAllowedTail follows the
// initiator's
// "allowed" on a thread with a workspace (%s).
const (
	collaboratorWorkspaceRefusedNote     = "This thread works in workspace *%s*, which holds repositories you cannot read: %s. The agent does not act on your messages here."
	collaboratorWorkspaceOwnTail         = " Start your own conversation with `%s`."
	collaboratorWorkspaceUnavailableNote = "Could not check your access to workspace *%s*, which this thread works in: %s. Your message was not passed on; send it again later."
	collaboratorWorkspaceCheckFailedNote = "Could not check your access to workspace *%s*, which this thread works in, right now. Your message was not passed on; send it again later."
	collaboratorWorkspaceConnectTail     = " Your message is kept for a day: once connected, mention me here and it runs."
	collaboratorWorkspaceHeldDroppedTail = " The messages held while you were asked to connect were not passed on either."
	collaboratorWorkspaceAllowedTail     = " This thread works in workspace *%s*: the agent acts on their messages once the workspace-manager confirms they can read its repositories."
)

// workspacesUnavailableNote is the thread note when the initiator's
// workspaces cannot be listed: the Session starts without one.
const workspacesUnavailableNote = "Your workspaces could not be listed right now, so this conversation starts without one."

// accessPromptExpiredNotice replaces an access-consent prompt whose thread
// state this process no longer holds (restart or TTL sweep), so the clicker is
// not left with a button that silently does nothing.
const accessPromptExpiredNotice = "This request expired because the thread state was lost. Ask <@%s> to send their message again."

// accessDeniedNewcomerNotice is shown (ephemerally) to a parked newcomer when
// the thread owner declines them, closing the loop opened by the waiting ack.
// %s is the slash command, the way to start a conversation of their own.
const accessDeniedNewcomerNotice = "The thread owner declined, so the agent does not act on your messages in this thread. Start your own conversation with `%s`."

// parkedDropNotice is shown (ephemerally) to a user whose parked messages
// overflowed the per-thread cap, so the drop is visible and the user knows to
// resend. %d is maxParkedMessages.
const parkedDropNotice = "Only your last %d messages are held here; earlier ones were dropped. Send them again when the agent can act on your messages."

// parkedDropNoticeTTL bounds how often the parked-drop notice repeats per
// (user, thread), so a long burst past the cap nudges once instead of once per
// dropped message.
const parkedDropNoticeTTL = time.Hour

// stopNothingRunningNotice replies to a stop in a thread with no in-flight
// turn and no pending prompt, instead of falsely confirming a stop.
const stopNothingRunningNotice = "Nothing is running in this thread."

const stopUnconfirmedNotice = "The running turn could not be stopped. Try again."

// stopStoppedNotice confirms a turn interrupted by the stop command. The
// command's own message is in the thread above it, so the thread can already
// see who asked.
const stopStoppedNotice = "Stopped."

// stopStoppedByNotice confirms a turn interrupted with the native stop button.
// %s is the presser's Slack user ID. The press leaves no message of its own, so
// unlike a stop this notice is the thread's only record of who stopped the turn.
const stopStoppedByNotice = "Stopped by <@%s>"

// notPermittedNotice refuses a caller who may read the thread but was never let
// in to instruct the agent there. Shared by the gated commands and the native
// stop button, which enforce the same per-thread rule.
const notPermittedNotice = "You can read this thread, but only the people the thread owner allowed can instruct the agent, and that includes commands. Post a message, and the owner can let you in."

// signInLinkExpiredNote replaces a sign-in prompt whose link outlived its
// state TTL once a fresh prompt is posted, so the dead button cannot be
// mistaken for the live one. Only a DM prompt is rewritten this way; a channel
// prompt is ephemeral and has no addressable ts.
const signInLinkExpiredNote = "This sign-in link expired. Use the newer one below."

// signInLinkSupersededNote leads a channel sign-in prompt that replaces one
// whose link expired. Slack cannot rewrite or delete an ephemeral, so the dead
// button stays on the user's screen until their client reloads; the fresh
// prompt carries the warning that a DM's predecessor is rewritten to carry.
const signInLinkSupersededNote = "The earlier sign-in link expired. Use this one."

// The sign-in card: its title, its body (%d is the link's lifetime in
// minutes), the line each trigger adds, and the context line under the button.
// The card names no one: it reaches its user through the message's audience
// (an ephemeral in a channel, a DM thread otherwise).
const (
	signInPromptTitle      = "Sign in to Giant Swarm"
	signInPromptBodyFormat = "The agent runs its tools with your own permissions, so it needs your sign-in once. The link is valid for %d minutes."
	signInForMessageLine   = "Your message runs as soon as you sign in."
	signInForClickLine     = "Sign in, then click the button again."
	signInForReplyLine     = "Sign in, then send your answer again."
	signInSessionHint      = "Signed in before? Your session may have expired."
)

// The thread notice anchors a channel thread's ephemeral sign-in prompts:
// Slack does not surface a thread-scoped ephemeral in a thread with no
// messages (klaus-gateway#156). It names who the thread is waiting for, and
// after the last of them signs in, who signed in. It never carries the link,
// which is minted for one identity and stays in the ephemeral and the DM
// (klaus-gateway#185); while everyone it waits for has the DM it says so, for a
// person whose Slack client was closed when the ephemeral went out. %s is the
// people, as mentions.
const (
	signInWaitingFormat  = "Waiting for %s to sign in to Giant Swarm"
	signInWaitingDMHint  = " (the sign-in link is in a direct message from the app)"
	signInSignedInFormat = "%s signed in to Giant Swarm"
)

// The context line that leads a channel prompt's DM card: where the sign-in was
// asked for. The thread is linked when its permalink could be read.
const (
	signInOriginThreadLinkFormat = "Asked in <%s|a thread> in <#%s>."
	signInOriginThreadFormat     = "Asked in a thread in <#%s>."
	signInOriginChannelFormat    = "Asked in <#%s>."
)

// signInReissueAfter is how soon a later message from a person still waiting
// in a channel thread re-issues their sign-in prompt while its link is alive:
// an ephemeral reaches only a Slack client that was open when it went out, so
// writing again is how a person asks for it again. A burst of messages inside
// it still prompts once.
const signInReissueAfter = 30 * time.Second

// noSlackUserNotice answers login and logout when the sender's Slack user
// cannot be read, so sign-in cannot run at all.
const noSlackUserNotice = "Your Slack user could not be read, so sign-in is not available."

// The login and logout replies. They are ephemeral: the first carries the
// caller's email, which a shared thread must not see.
const (
	loginSignedInAsNotice = "Signed in as %s."
	loginSignedInNotice   = "Signed in."
	logoutNotice          = "Signed out. The agent asks you to sign in again before it acts for you."
)

// signedInNotice confirms a completed account link. It names no identity: the
// email the user signed in as is shown on the private browser success page.
const signedInNotice = "Signed in to Giant Swarm. The agent now acts with your permissions."

// signInNudgeTTL bounds how long a posted sign-in prompt suppresses a fresh
// nudge for the same (user, thread). It is the sign-in link's state lifetime:
// past it the posted button's URL is dead, so re-prompting with a fresh URL
// beats staying silent behind it.
const signInNudgeTTL = musterlink.DefaultStateTTL

// choiceSelectNudge is shown (ephemerally) when a user clicks Submit on an
// ask_user choice widget without selecting anything; the task stays pending.
const choiceSelectNudge = "Pick at least one option, then click Submit."

// promptSupersededNotice replaces a prompt message whose button was clicked
// after its task was already resumed and the thread paused on a newer prompt,
// so the click cannot deliver answers the user never saw.
const promptSupersededNotice = "A newer prompt replaced this one. Answer the latest one in this thread."

// promptAnsweredNotice replaces a prompt whose task is no longer pending:
// answered, dropped by the TTL, or lost in a restart.
const promptAnsweredNotice = "Already answered."

// promptAnsweredElsewhereNote tells the thread an answer reached a task that
// no longer waits on the prompt it answered: someone answered it elsewhere
// first.
const promptAnsweredElsewhereNote = "This was already answered elsewhere, so this answer was not sent to the agent."

// formIncompleteNudge is shown (ephemerally) when a user clicks Submit on a
// multi-question ask_user form with a question with choices still unanswered;
// the form stays pending so the user can complete it and submit again. A text
// input is optional, so the nudge names only the questions with choices.
const formIncompleteNudge = "Choose an answer for every question with options, then click Submit."

// formBlankNudge is shown (ephemerally) when a form whose questions all lack
// choices is submitted with every text input empty.
const formBlankNudge = "Type at least one answer, then click Submit."

// The line that replaces a question prompt's controls once it is answered:
// the answer (a single question) or nothing (a form, whose answers sit under
// their questions), who answered, and a Slack date token for when.
const (
	questionAnsweredFormat = "%s · answered by <@%s> · %s"
	formAnsweredFormat     = "Answered by <@%s> · %s"
	// formNoAnswer stands under a form question left without an answer (an
	// empty text input, or a typed reply without a line for it), so the thread
	// sees what the agent got.
	formNoAnswer = "No answer"
)

// The approval card: its title, the context line naming who may decide, the
// button labels, and the line that replaces the buttons after a decision. The
// decision lines end with a Slack date token, so each reader sees the time in
// their own time zone. The card has no "Ask a question" button: the Go ADK
// runtime drops a rejection's reason, so the model never sees the question
// (giantswarm/kagent-upstream#71).
const (
	approvalRequiredTitle = "Approval required"
	approvalDeciders      = "<@%s> or the people they allowed can decide"
	approvalApproveLabel  = "Approve"
	approvalDenyLabel     = "Deny"
	approvalApprovedBy    = "Approved by <@%s> · %s"
	approvalDeniedBy      = "Denied by <@%s> · %s"
)

// emptyOutputNote is posted when a turn completes without producing any
// output, so the thread is not left silent.
const emptyOutputNote = "The agent finished without a reply."

// failedNote is posted into the thread when a turn ends in error before any
// answer text: the failed emoji, when there is one, alone would leave the user
// guessing whether a retry helps.
const failedNote = "The turn failed before an answer. Send the message again to retry."

// The notes of a turn that failed on something the gateway can name
// (channels.ClassifyFailure). They replace failedNote because they say what
// broke and whether trying again helps: a tools or platform failure was
// already retried once and is not the person's to fix, a model error usually
// passes (except a credentials refusal, which stays until the platform fixes
// it), a policy refusal stays, and an unconnected provider account is the
// person's to connect.
const (
	toolsFailedNote    = "The agent could not connect to its tools, so it did not work on your message. The problem is on the platform side, not in your message, and a retry right now does not help."
	platformFailedNote = "The agent platform could not be reached, so the agent did not work on your message. The problem is on the platform side, not in your message, and a retry right now does not help."
	modelFailedNote    = "The model behind this agent returned an error instead of an answer. This is usually temporary: try again in a minute."
	policyFailedNote   = "A platform policy refused this request, so the agent did not answer it. Sending it again does not change that."

	connectionRequiredNote = "Connect your ChatGPT subscription in the Dev Portal to talk to this agent, then send the message again."

	modelAuthFailedNote = "The model provider refused the platform's credentials, so the agent did not work on your message. The problem is on the platform side, not in your message, and a retry does not help."
)

// shareUnavailableNote is posted when a collaborator's turn cannot reach the
// thread's conversation: it is not shared with collaborators yet, and the
// initiator's sign-in, which shares it, has lapsed.
const shareUnavailableNote = "This conversation belongs to the person who started it, and it can only be opened to you while they are signed in. Ask them to send a message here, which signs them in again if needed, then send yours again."

// shareNote is the note of a collaborator's turn the thread's Session could
// not be opened to: the controller's reason when it refuses to share the
// Session, or shareUnavailableNote when the share needs the initiator's
// sign-in.
func shareNote(err error) (string, bool) {
	if reason, refused := pkga2a.ShareRefusal(err); refused {
		return reason, true
	}
	if errors.Is(err, channels.ErrShareUnavailable) {
		return shareUnavailableNote, true
	}
	return "", false
}

// agentNotPermittedNotice refuses a turn or a selection on an agent the
// person may not use; %s are the agent's name and its tenant.
const agentNotPermittedNotice = "You cannot use *%s* (%s): it is not one of the agents you have access to. Nothing was sent to it. Ask an admin of %s for access, or mention the bot with `agents` to list the agents you can use."

// notPermittedNote is the refusal of an agent err names that the person may
// not use, when err is one.
func notPermittedNote(err error) (string, bool) {
	var np *pkga2a.AgentNotPermittedError
	if !errors.As(err, &np) {
		return "", false
	}
	name := sanitizeDisplayName(np.DisplayName)
	if name == "" {
		name = bareAgentName(np.Name)
	}
	tenant := np.Tenant
	if tenant == "" {
		tenant = pkga2a.PlatformTenant
	}
	admin := np.Admin
	if admin == "" {
		admin = "the " + tenant
	}
	return fmt.Sprintf(agentNotPermittedNotice, escapeMrkdwn(name), escapeMrkdwn(tenant), escapeMrkdwn(admin)), true
}

// failureLogLevel is the level a turn's err is logged at: Info for a turn
// the platform refused (channels.ClassifyRefusal), Error for anything else.
func failureLogLevel(err error) slog.Level {
	if channels.ClassifyRefusal(err) != channels.TurnNotRefused {
		return slog.LevelInfo
	}
	return slog.LevelError
}

// startRefusedNoteFormat is the refusal of a Session start that names its
// reason: an Agent that cannot run, one (or its organization) that is not
// there, or one whose organization the gateway could not look up. The reason
// is agent-manager's, the controller's or the lookup's own sentence.
const startRefusedNoteFormat = "The conversation did not start: %s. Nothing was sent to the agent."

// startRefusedNote is the note of a Session start refused with a reason, when
// err is one.
func startRefusedNote(err error) (string, bool) {
	reason, ok := channels.StartRefusalReason(err)
	if !ok {
		return "", false
	}
	return fmt.Sprintf(startRefusedNoteFormat, escapeMrkdwn(reason)), true
}

// sessionStartRefusedNoteFormat is the note of a Session start agent-manager
// refused for a cause it names (channels.FailureSessionStart), such as muster
// refusing to bind the Session to the person. The cause is agent-manager's
// own sentence; sending the message again meets it again.
const sessionStartRefusedNoteFormat = "The agent platform refused to start the conversation: %s. Nothing was sent to the agent, and sending the message again does not help until this is fixed."

// sessionStartRefusedNote is the note of a Session start agent-manager
// refused for a cause it names, when err is one.
func sessionStartRefusedNote(err error) (string, bool) {
	var refused *pkga2a.StartRefusedError
	if !errors.As(err, &refused) {
		return "", false
	}
	reason := strings.TrimSuffix(strings.Join(strings.Fields(refused.Reason), " "), ".")
	if reason == "" {
		return "", false
	}
	return fmt.Sprintf(sessionStartRefusedNoteFormat, escapeMrkdwn(reason)), true
}

// sessionDeletedNote is the note of a Session start refused because its
// request id belongs to a Session deleted since, under the next request id
// too (channels.FailureSessionDeleted). The thread's next start takes a new
// one, so sending the message again starts a new Session.
const sessionDeletedNote = "This thread's earlier session with the agent was deleted, so the conversation did not start again. Nothing was sent to the agent. Send your message again to start a new session."

// causeNote is the note of a turn that failed with err before the agent saw
// it, when err names its own cause: an agent the person may not use, a
// Session that cannot be shared with them, a Session start refused with a
// reason or for a cause agent-manager names, or the request id of a deleted
// Session. A held message whose replay failed gets it too, in place of
// "send it again".
func causeNote(err error) (string, bool) {
	if note, ok := notPermittedNote(err); ok {
		return note, true
	}
	if note, ok := shareNote(err); ok {
		return note, true
	}
	if note, ok := startRefusedNote(err); ok {
		return note, true
	}
	if channels.ClassifyFailure(err) == channels.FailureSessionDeleted {
		return sessionDeletedNote, true
	}
	return sessionStartRefusedNote(err)
}

// failureNote is the note of a turn that failed with err before the agent
// answered: the note of its cause or its class, or failedNote when neither
// names it.
func failureNote(err error) string {
	if note, ok := causeNote(err); ok {
		return note
	}
	switch channels.ClassifyFailure(err) {
	case channels.FailureTools:
		return toolsFailedNote
	case channels.FailurePlatform:
		return platformFailedNote
	case channels.FailureModel:
		if channels.ModelCredentialsRefused(err) {
			return modelAuthFailedNote
		}
		return modelFailedNote
	case channels.FailurePolicy:
		return policyFailedNote
	case channels.FailureConnectionRequired:
		return connectionRequiredNote
	}
	return failedNote
}

// interruptedNote is posted when a turn fails after its reply had started:
// the narration or part of the answer on screen do not say that the turn is
// over, and the failed emoji alone is easy to miss under them. It names what
// broke by its class, never by the error's text.
const interruptedNote = "The turn ended with %s before the agent finished. What it did so far is in the Dev Portal; reply here to try again."

// interruptedFailureNote is the note of a turn that failed with err after its
// reply had started.
func interruptedFailureNote(err error) string {
	cause := "an error"
	switch channels.ClassifyFailure(err) {
	case channels.FailureTools:
		cause = "a tool connection error"
	case channels.FailurePlatform:
		cause = "a platform error"
	case channels.FailureModel:
		cause = "a model error"
	case channels.FailurePolicy:
		cause = "a policy refusal"
	case channels.FailureConnectionRequired:
		cause = "an unconnected ChatGPT subscription"
	}
	return fmt.Sprintf(interruptedNote, cause)
}

// renderFailedNote is posted when the agent completed its turn but Slack kept
// refusing the reply's final rendering, so the thread knows the text above is
// incomplete rather than the whole answer. It names Slack's error code when
// there is one.
func renderFailedNote(err error) string {
	reason := apiErrorCode(err)
	if reason == "" {
		reason = err.Error()
	}
	return fmt.Sprintf("The agent finished, but Slack refused the rest of the reply: %s.", escapeMrkdwn(reason))
}

// attachmentsUnavailableNote is posted when a message carried only attachments
// and none of them could be downloaded, so there is nothing to send the agent.
const attachmentsUnavailableNote = "Your attachments could not be downloaded, so nothing was sent to the agent. Try again."

// hitlTextReplyNeededNote is posted when a reply into a thread with a paused
// confirmation carries no text (attachment only): no decision can be read from
// an empty reply, so the task stays pending and the user is asked to answer in
// words.
const hitlTextReplyNeededNote = "This thread waits for the confirmation above, and a file alone is not a decision. Reply with text, for example `approve` or `deny`. The file was not sent to the agent."

// payloadTooLargeNote is posted when the agent rejects a turn as too large and
// the message carried no attachments, so the size is the text/history rather
// than a file the user can shrink.
const payloadTooLargeNote = "That was too large for the agent to accept, so it was not sent. Try a shorter message, or start a new thread."

// corruptSessionResetNotice is posted after a corrupt-history failure when the
// broken kagent session was deleted, so the user knows to resend rather than
// retry into the same failure.
const corruptSessionResetNotice = "An earlier interrupted turn corrupted this conversation's history, and the agent could no longer read it. The session is reset: send your message again to continue. The earlier context of this thread is lost."

// corruptSessionStuckNotice is posted after a corrupt-history failure when the
// session could not be deleted; the thread cannot recover.
const corruptSessionStuckNotice = "An earlier interrupted turn corrupted this conversation's history, and the session could not be reset. Start a new thread."

// resumeStartingFreshNotice is posted when a reply lands in a thread whose
// kagent session no longer exists, so the user is not confused by lost context.
const resumeStartingFreshNotice = "The earlier conversation in this thread was not found, so the agent starts fresh."

// threadClosedNotice tells the author of a reply in a thread whose
// conversation ended — no message for the whole thread lifetime — why nobody
// answers, and how to start again: the slash command, or the shortcut on a
// message of this thread, which the picker takes since the thread has no agent
// any more. Ephemeral: the rest of the thread does not need it.
func threadClosedNotice(lifetime time.Duration, slashCommand string) string {
	return fmt.Sprintf("This conversation ended after %s without messages. Start a new one with `%s`, or with *%s* on a message in this thread.", spellDuration(lifetime), slashCommand, helpAskAgentShortcut)
}

// spellDuration writes a thread lifetime the way the notice reads it, and
// never shorter than it is: the count of the largest unit the duration is a
// whole multiple of. 90 days is "90 days", 36 hours is "36 hours" (not "1
// day"), 90 minutes is "90 minutes" (not "1 hour"). A duration that is no
// whole number of seconds is written as Go writes it ("1.5s"): exact, and
// nobody configures a thread lifetime like that.
func spellDuration(d time.Duration) string {
	for _, u := range []struct {
		size time.Duration
		name string
	}{
		{24 * time.Hour, "day"},
		{time.Hour, "hour"},
		{time.Minute, "minute"},
		{time.Second, "second"},
	} {
		if d >= u.size && d%u.size == 0 {
			return countOf(int64(d/u.size), u.name)
		}
	}
	return d.String()
}

func countOf(n int64, unit string) string {
	if n == 1 {
		return "1 " + unit
	}
	return fmt.Sprintf("%d %ss", n, unit)
}

// The channel intro is posted once when the bot is added to a channel, and the
// assistant greeting into a user's assistant pane the first time they open it
// (app_home_opened, Messages tab). Both describe the product, say how a
// conversation starts (the slash command, whose picker preselects the default
// agent; in a channel also the shortcut), and say how to reach the commands
// and the roster. The %[1]s verbs take the bot's mention, %[2]s the default
// agent's name, %[3]s the slash command, %[4]s the shortcut's name.
const (
	channelIntroText    = "Swarmgeist connects this channel to Giant Swarm's agents. Start a conversation with `%[3]s`, which lets you pick an agent (*%[2]s* is preselected), or with *%[4]s* on a message to start one in its thread. Agents work with your permissions and ask before making changes."
	channelIntroContext = "%[1]s `help` lists the commands"

	assistantGreetingText    = "Ask about a cluster, an alert or a deployment. Swarmgeist routes each conversation to an agent: start one with `%[3]s`, which lets you pick the agent (*%[2]s* is preselected). Agents work with your permissions and ask before making changes."
	assistantGreetingContext = "%[1]s `help` lists the commands · %[1]s `agents` lists the agents"
)

// homeGreetingTTL bounds how often the assistant-pane greeting repeats per
// user: app_home_opened fires on every pane open, not once per thread.
const homeGreetingTTL = 24 * time.Hour

// dmRedirect is posted when a user DMs the bot while DMs are in redirect mode,
// pointing them to a channel instead; %s is the slash command.
const dmRedirect = "Swarmgeist works in channels, not in direct messages. Invite it to a channel and start a conversation there with `%s`."

// defaultSlashCommand is the slash command deploy/slack/manifest.yaml
// declares. The gateway learns the command's name from no Slack API (Slack
// sends it only with an invocation), so the help and the notices name the
// configured one (Adapter.SlashCommand), and this one when none is set — an
// Adapter built without main.go, as the tests do. config.DefaultSlashCommand
// is the same value for the flag; the config package is a leaf and cannot
// import this one.
const defaultSlashCommand = "/swarmgeist"

// channelNotServed tells a user the channel is outside the configured
// allowlist: ephemerally on a mention, through the response_url on a slash
// command.
const channelNotServed = "This channel is not enabled yet. Ask a platform admin to add it to the channel allowlist."

// Slack Web API parameter keys (form-encoded and JSON body).
const (
	paramChannel   = "channel"
	paramText      = "text"
	paramTS        = "ts"
	paramThreadTS  = "thread_ts"
	paramUser      = "user"
	paramBlocks    = "blocks"
	paramTimestamp = "timestamp"  // reactions.* target message ts
	paramName      = "name"       // reactions.* emoji name
	paramUsername  = "username"   // chat:write.customize display name
	paramIconURL   = "icon_url"   // chat:write.customize display icon
	paramChannelID = "channel_id" // agents.sessions.setStatus channel
	paramStatus    = "status"     // agents.sessions.setStatus lifecycle state
	paramTitle     = "title"      // agents.sessions.setStatus session name (create only)
	// agents.sessions.setStatus session starter (create only)
	paramInitiatorUserID = "initiator_user_id"

	// Streamed reply parameters (chat.startStream / appendStream / stopStream).
	// chunks carries everything the reply adds — the agent's narration and
	// answer as markdown_text chunks — in one ordered array. It is the
	// alternative to the plain markdown_text field, and the two may not be
	// combined; a message uses one of them from its first call to its last.
	paramChunks = "chunks"
	// recipient_user_id and recipient_team_id name the person the streamed
	// answer is for; Slack requires both when the stream is in a channel and
	// refuses them in a DM.
	paramRecipientUserID = "recipient_user_id"
	paramRecipientTeamID = "recipient_team_id"
	// session_status is the agent session state chat.stopStream leaves the
	// thread in. Slack defaults it to active, so it is always sent explicitly.
	paramSessionStatus = "session_status"
	// unfurl_links / unfurl_media are forced to false on every chat.postMessage:
	// bot posts relay agent- and tool-controlled links, and an unfurl has
	// Slack's crawler fetch them (fatal for single-use auth links).
	paramUnfurlLinks = "unfurl_links"
	paramUnfurlMedia = "unfurl_media"

	paramTriggerID = "trigger_id" // views.open
	paramView      = "view"       // views.open, views.update
	paramViewID    = "view_id"    // views.update
	paramHash      = "hash"       // views.update

	paramLimit  = "limit"  // conversations.replies page size
	paramCursor = "cursor" // conversations.replies paging cursor
	paramOldest = "oldest" // conversations.replies: only messages after this ts
)

// bkURL is the Block Kit button "url" field (opens a link on click).
const bkURL = "url"

// Block Kit JSON field keys.
const (
	bkType      = "type"
	bkText      = "text"
	bkActionID  = "action_id"
	bkValue     = "value"
	bkStyle     = "style"
	bkElements  = "elements"
	bkOptions   = "options"
	bkBlockID   = "block_id"
	bkAccessory = "accessory"
	// bkVerbatim on a mrkdwn text object stops Slack from turning URL-like
	// text (a host, host:port) into links.
	bkVerbatim = "verbatim"

	// Modal / input block keys (the agent picker).
	bkCallbackID      = "callback_id"
	bkPrivateMetadata = "private_metadata"
	bkTitle           = "title"
	bkSubmit          = "submit"
	bkClose           = "close"
	bkBlocks          = "blocks"
	bkLabel           = "label"
	bkElement         = "element"
	bkPlaceholder     = "placeholder"
	bkInitialOption   = "initial_option"
	bkInitialOptions  = "initial_options"
	bkOptional        = "optional"
	bkInitialValue    = "initial_value"
	bkMultiline       = "multiline"
	bkMaxLength       = "max_length"
	bkHint            = "hint"
	bkOptionGroups    = "option_groups"
	bkDispatchAction  = "dispatch_action"
)

// Block Kit type values.
const (
	bkSection        = "section"
	bkContext        = "context" // small muted text
	bkHeader         = "header"
	bkDivider        = "divider"
	bkActions        = "actions"
	bkButton         = "button"
	bkRadioButtons   = "radio_buttons"
	bkCheckboxes     = "checkboxes"
	bkModal          = "modal"
	bkInput          = "input"
	bkStaticSelect   = "static_select"
	bkPlainTextInput = "plain_text_input"
	bkMrkdwn         = "mrkdwn"
	bkMarkdown       = "markdown" // top-level Slack markdown block
	bkPlainText      = "plain_text"
	bkPrimary        = "primary"
	bkDanger         = "danger"
)
