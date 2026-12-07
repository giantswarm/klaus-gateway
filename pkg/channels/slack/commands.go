package slack

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	pkga2a "github.com/giantswarm/klaus-gateway/pkg/a2a"
	"github.com/giantswarm/klaus-gateway/pkg/auth/musterlink"
	"github.com/giantswarm/klaus-gateway/pkg/channels"
)

const (
	cmdHelp   = "help"
	cmdStop   = "stop"
	cmdLogin  = "login"  // OBO account linking: sign in
	cmdLogout = "logout" // OBO account linking: sign out
	cmdUsage  = "usage"
	cmdAgents = "agents" // the roster listing; listAgents serves it, not handleCommand
	cmdMute   = "mute"   // mute the thread until the next mention (mute.go)
)

// command is an in-thread command: one word, no arguments.
type command struct {
	Name string // lower-case command name, e.g. "stop", "usage"
	// Root is set when the command message is its thread's root: a top-level
	// message, whose thread has no replies yet. Slack does not show a
	// thread-scoped ephemeral in such a thread (klaus-gateway#156), so a
	// private reply goes to the channel instead.
	Root bool
	// TS is the command message's own timestamp.
	TS string
}

// bareCommands are the verbs the gateway answers. A command is the word alone:
// Slack's composer keeps a message that starts with "/" for its own commands,
// in a DM too, so a slash form would reach the bot only after a mention, and
// none is served any more. "stop" is not one of them: it is a command only
// while a turn runs, which dispatch decides (see isBareStop).
var bareCommands = map[string]struct{}{
	cmdLogin:  {},
	cmdLogout: {},
	cmdUsage:  {},
	cmdHelp:   {},
	cmdAgents: {},
	cmdMute:   {},
}

// clientSuffix matches the footer a client appends to what it sends for a
// person, on a line of its own: "Sent using Claude", in plain, emphasised or
// link form ("_Sent using <https://claude.ai|Claude>_").
var clientSuffix = regexp.MustCompile(`(?i)^[\s_*~>]*sent (?:using|via|from)\W.*claude.*$`)

// firstLine returns the message's first non-blank line, provided every other
// line is blank or a known client suffix. A message with more content is not
// a command: its extra lines are the person's words for the agent.
func firstLine(text string) string {
	first, found := "", false
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "" || clientSuffix.MatchString(line):
		case !found:
			first, found = line, true
		default:
			return text
		}
	}
	return first
}

// bareWord normalises a message that may be a one-word command: the word
// alone, in any case, with trailing sentence punctuation and a client suffix
// allowed. Anything longer comes back unchanged apart from the trim, so it
// matches no verb.
func bareWord(text string) string {
	text = strings.TrimRight(strings.TrimSpace(firstLine(text)), ".!?")
	return strings.ToLower(strings.TrimSpace(text))
}

// parseBareCommand returns the command a message carries as a plain word, or
// nil when it carries none. The whole message must be that word: a sentence
// around it is a message for the agent.
func parseBareCommand(text string) *command {
	word := bareWord(text)
	if _, ok := bareCommands[word]; !ok {
		return nil
	}
	return &command{Name: word}
}

// bareCommandFor returns the command msg runs as a plain word, or nil when the
// message is something else. Three messages keep the word for what they
// carry, since a consumed message is one the agent never sees.
func (a *Adapter) bareCommandFor(ctx context.Context, msg channels.InboundMessage) *command {
	cmd := parseBareCommand(msg.Text)
	if cmd == nil {
		return nil
	}
	// A word this gateway cannot serve belongs to the agent. usage and help it
	// answers from itself, always.
	switch cmd.Name {
	case cmdLogin, cmdLogout:
		if a.OBO == nil {
			return nil
		}
	case cmdAgents:
		if !a.agentSelectionReady() {
			return nil
		}
	case cmdMute:
		// A direct message has nobody else to talk to: the word is for the
		// agent there.
		if isDMChannelID(msg.ChannelID) {
			return nil
		}
	}
	// A word beside an upload is that file's caption. Consuming it would drop
	// the file without a word to its sender.
	if len(msg.Attachments) > 0 {
		return nil
	}
	// A thread paused on a question keeps the word for its answer: one word
	// is the shape the question asks for, and the paused task must be
	// resolved or the tool call dangles. The command waits until the question
	// is answered: with no slash form left, the word alone is that answer
	// whether or not it addresses the bot. Both kinds of question count: the ask_user card, and a
	// pause with no structured prompt, whose typed reply reaches the agent as
	// the answer itself (decisionFromText maps a nil prompt to no decision).
	// An approval card is not a question: any text beside it is read as a
	// rejection carrying that text, so the word stays the command and the
	// card stays open. mute stays the command beside a question too, only to
	// refuse: muting would leave the question unanswered (muteThread), so
	// mute reads no row here. A row that cannot be read keeps the word for
	// the command.
	if cmd.Name == cmdMute {
		return cmd
	}
	if task := a.peekQuestion(ctx, msg.ChannelID, msg.ThreadID); task != nil {
		return nil
	}
	return cmd
}

// peekQuestion is threadID's interrupted task when it asks a question: an
// ask_user card, or an interruption with no structured prompt. nil for an
// approval, for no task, and when the row cannot be read.
func (a *Adapter) peekQuestion(ctx context.Context, slackChannel, threadID string) *interruptedTask {
	task, err := a.peekInterruptedTask(ctx, slackChannel, threadID)
	if err != nil {
		a.Logger.Warn("slack: read of the thread's interrupted task failed", "thread", threadID, "error", err)
		return nil
	}
	if task == nil || (task.Prompt != nil && !task.Prompt.IsAskUser()) {
		return nil
	}
	return task
}

// isBareStop reports whether text is the word "stop" on its own — the natural
// reply in a thread the bot answers in without a mention — allowing case and
// trailing punctuation. Only a thread with a running turn reads it as stop;
// anywhere else it stays what it is today: a message for the agent, or a deny
// word for a paused prompt.
func isBareStop(text string) bool {
	return bareWord(text) == cmdStop
}

// helpCommand is one command in the help reply: the command as it is typed,
// and what it does. A shortcut is clicked, not typed: it is shown as a name,
// not as a code label, and left out of the notification fallback.
type helpCommand struct {
	command, effect string
	shortcut        bool
}

// helpGroup is one group of the help reply, named by what the person is doing.
type helpGroup struct {
	title    string
	commands []helpCommand
}

// helpAskAgentShortcut is the name the app manifest gives the message
// shortcut that opens the agent picker on a thread; like the Inspect
// shortcut's, it is per app and the gateway routes on the callback id.
const helpAskAgentShortcut = "Ask an agent here"

// helpGroups lists what the gateway serves, grouped by what the person is
// doing: first how a conversation starts, since the two entry points are the
// only ones (a mention and a new chat start nothing), then the command words,
// with agent selection and sign-in only when this gateway has them.
func helpGroups(slashCommand string, agents, signIn bool) []helpGroup {
	groups := []helpGroup{
		{title: "Start a conversation", commands: []helpCommand{
			{command: slashCommand + " [question]", effect: "Pick an agent and ask it; in a channel or in a direct message, not inside a thread"},
			{command: helpAskAgentShortcut, effect: "Open the ⋯ menu on a message, then Apps: the conversation starts in that message's thread", shortcut: true},
		}},
		{title: "In a thread", commands: []helpCommand{
			{command: cmdStop, effect: "Interrupt the turn that is running, or deny an open approval; with neither it is a message for the agent"},
			{command: cmdUsage, effect: "Tokens for the last turn and the session"},
			{command: cmdMute, effect: "Stop replying to messages here; the next mention brings the bot back with what was said meanwhile"},
		}},
	}
	if agents {
		groups = append(groups, helpGroup{title: "Agents", commands: []helpCommand{
			{command: cmdAgents, effect: "List the agents; in a new thread each row starts a conversation"},
		}})
	}
	if signIn {
		groups = append(groups, helpGroup{title: "Account", commands: []helpCommand{
			{command: cmdLogin, effect: "Sign in to Giant Swarm; the agent then acts with your permissions"},
			{command: cmdLogout, effect: "Sign out"},
		}})
	}
	return groups
}

// helpShortcutNote names the one feature that is a shortcut, not a command.
const helpShortcutNote = "Inspect agent steps: open the ⋯ menu on any message in the thread, then Apps. Visible only to you."

// noConversationLead opens the help reply of a message that found no
// conversation in its thread: a mention on a channel message or under an
// alert, a new chat in the assistant pane, a reply after the conversation
// ended. It says why nothing was answered before the help says how to start.
const noConversationLead = "No conversation is open here, so your message did not reach an agent. Here is how to start one."

// helpBlocks builds the help reply: a header, an optional lead line, one
// group per activity with the command as a code label (a shortcut by its
// name) and its effect as the text, how the command words reach the bot, and
// the Inspect shortcut. slashCommand is the app's slash command, the way a
// conversation starts; botName is the bot's own display name; when known the
// mention names it, otherwise it says "the bot" rather than hardcoding one.
// The returned text is the notification fallback.
func helpBlocks(botName, slashCommand string, agents, signIn bool, lead string) (string, []any) {
	// A command word reaches the bot wherever it reads messages, which is a DM
	// and a thread it is in; a top-level channel message reaches it only with
	// a mention. No command word carries a slash: Slack's composer takes a
	// message that starts with / as one of Slack's own commands, in a DM too,
	// which is also why the slash command is a command of the app.
	who := "the bot"
	if botName != "" {
		who = "@" + botName
	}
	address := fmt.Sprintf("Send a command word as the word alone, in a direct message or in a thread %s is in; anywhere else mention %s first.", who, who)
	var lines []string
	var elements []any
	for _, g := range helpGroups(slashCommand, agents, signIn) {
		elements = append(elements, map[string]any{
			bkType:     "rich_text_section",
			bkElements: []any{map[string]any{bkType: bkText, bkText: g.title, bkStyle: map[string]any{"bold": true}}},
		})
		items := make([]any, 0, len(g.commands))
		for _, c := range g.commands {
			style := map[string]any{"code": true}
			if c.shortcut {
				style = map[string]any{"bold": true}
			} else {
				lines = append(lines, c.command)
			}
			items = append(items, map[string]any{
				bkType: "rich_text_section",
				bkElements: []any{
					map[string]any{bkType: bkText, bkText: c.command, bkStyle: style},
					map[string]any{bkType: bkText, bkText: "  " + c.effect},
				},
			})
		}
		elements = append(elements, map[string]any{bkType: "rich_text_list", bkStyle: "bullet", bkElements: items})
	}
	blocks := []any{map[string]any{bkType: bkHeader, bkText: plainTextObj("Commands")}}
	if lead != "" {
		blocks = append(blocks, map[string]any{bkType: bkSection, bkText: map[string]any{bkType: bkMrkdwn, bkText: lead}})
	}
	blocks = append(blocks,
		map[string]any{bkType: "rich_text", bkElements: elements},
		contextBlock(address),
		contextBlock(helpShortcutNote),
	)
	text := "Commands: " + strings.Join(lines, ", ")
	if lead != "" {
		text = lead + " " + text
	}
	return text, blocks
}

// postHelp posts the help reply in the thread, led by lead when it is not
// empty: the help command posts it bare, and a message that found no
// conversation in its thread posts it with noConversationLead.
func (a *Adapter) postHelp(ctx context.Context, slackChannel, threadID, lead string) {
	_, agents := a.AgentCards.(agentCardChecker)
	text, blocks := helpBlocks(a.botName(ctx), a.slashCommand(), agents, a.OBO != nil, lead)
	if _, err := a.apiClient().postBlocks(ctx, slackChannel, threadID, text, blocks); err != nil {
		a.Logger.Warn("slack: post help failed", "thread", threadID, "error", err)
	}
}

// handleCommand runs a command and posts a reply in-thread.
// Returns true when the command was consumed (caller should not dispatch).
// login and logout need a.OBO: bareCommandFor makes them commands only then,
// and a caller that builds them itself must check it too.
func (a *Adapter) handleCommand(ctx context.Context, cmd *command, slackUser, slackChannel, threadID string) bool {
	client := a.apiClient()
	reply := func(text string) {
		if _, err := client.postMessage(ctx, slackChannel, text, threadID); err != nil {
			a.Logger.Warn("slack: post command reply failed", "error", err)
		}
	}
	// note answers a command whose reply is one short gateway line (a stop, a
	// refusal) in the metadata register.
	note := func(text string) {
		if _, err := client.postNote(ctx, slackChannel, text, threadID); err != nil {
			a.Logger.Warn("slack: post command note failed", "error", err)
		}
	}
	// Sign-in state is caller-only information; a shared thread must not see
	// the linked email, so login and logout confirm ephemerally.
	ephemeralReply := func(text string) {
		ephemeralThread := threadID
		if cmd.Root {
			ephemeralThread = ""
		}
		if err := client.postEphemeralText(ctx, slackChannel, slackUser, ephemeralThread, text); err != nil {
			a.Logger.Warn("slack: post ephemeral command reply failed", "error", err)
		}
	}

	// permittedOnly verifies the caller may instruct the agent in this thread
	// (the initiator, or a user the initiator granted), replying with a refusal
	// otherwise. It gates the state-changing / info commands (#124) so a pure
	// onlooker cannot flip thread-wide verbosity, read usage, or cancel a turn.
	// SetInitiator makes the first caller of any interaction the initiator, the
	// same first-sight rule dispatch uses.
	permittedOnly := func() bool {
		access := a.accessPolicy()
		access.SetInitiator(ctx, slackChannel, threadID, slackUser)
		if !access.Allowed(ctx, slackChannel, threadID, slackUser) {
			note(notPermittedNotice)
			return false
		}
		return true
	}

	switch cmd.Name {
	case cmdHelp:
		a.postHelp(ctx, slackChannel, threadID, "")
		return true

	case cmdLogin:
		return a.handleLoginCommand(ctx, slackUser, slackChannel, threadID, ephemeralReply)

	case cmdLogout:
		return a.handleLogoutCommand(slackUser, ephemeralReply)

	case cmdStop:
		if !permittedOnly() {
			return true
		}
		if a.stopThread(ctx, slackChannel, threadID) {
			note(stopStoppedNotice)
			return true
		}
		if a.lockedElsewhere(ctx, slackChannel, threadID) {
			note(stopUnconfirmedNotice)
			return true
		}
		// A thread paused on input-required has no in-flight turn to cancel; the
		// paused task must be resolved with a rejection or the tool call dangles.
		// Falling through to dispatch routes "stop" like a typed "stop" reply,
		// which decisionFromText maps to a structured reject.
		if a.hasInterruptedTask(ctx, slackChannel, threadID) {
			return false
		}
		note(stopNothingRunningNotice)
		return true

	case cmdMute:
		return a.muteThread(ctx, cmd.TS, slackUser, slackChannel, threadID, note, ephemeralReply)

	case cmdUsage:
		if !permittedOnly() {
			return true
		}
		// The usage and the model line are read from the kagent controller as
		// the caller: the controller serves nothing to the gateway's own
		// identity.
		if a.OBO != nil {
			token, err := a.OBO.TokenFor(ctx, slackUser)
			switch {
			case errors.Is(err, musterlink.ErrNotLinked):
				ephemeralReply(usageSignInNotice)
				return true
			case err != nil:
				a.Logger.Warn("slack: usage token lookup failed", "user", slackUser, "error", err)
				ephemeralReply(tokenErrorNotice)
				return true
			}
			ctx = pkga2a.WithForwardedToken(ctx, token)
		}
		reply(a.usageReport(ctx, slackUser, threadID, slackChannel))
		return true
	}

	return false
}

// handleLoginCommand handles the login command. It always consumes it; the
// word is a command only when OBO is enabled (bareCommandFor). An unlinked
// user gets the sign-in prompt; a linked user gets a confirmation of their
// signed-in identity. reply is ephemeral: the identity confirmation carries
// the caller's email, which a shared thread must not see.
func (a *Adapter) handleLoginCommand(ctx context.Context, slackUser, slackChannel, threadID string, reply func(string)) bool {
	if slackUser == "" {
		reply(noSlackUserNotice)
		return true
	}
	// Probe the link for real rather than trusting a store entry: the identity
	// provider may have revoked the token family since (the linker reports that
	// as ErrNotLinked once it has dropped the link), so a dead link re-prompts
	// instead of confirming a sign-in that fails on the next turn. A link store
	// that is briefly away is neither: the person is most likely signed in and
	// is told to retry, not sent through a new sign-in the same store could not
	// take. A token endpoint that refuses to renew the stored refresh token is
	// different: a new sign-in issues a new one, so login offers it.
	if _, err := a.OBO.TokenFor(ctx, slackUser); err != nil {
		if errors.Is(err, musterlink.ErrRefreshFailed) {
			a.Logger.Warn("slack: login probe could not refresh, prompting sign-in", "user", slackUser, "error", err)
			reply(loginRefreshFailedNotice)
			a.postAccountLinkPrompt(ctx, slackChannel, threadID, slackUser, false, signInForLogin, false)
			return true
		}
		if !errors.Is(err, musterlink.ErrNotLinked) {
			a.Logger.Warn("slack: login probe failed", "user", slackUser, "error", err)
			reply(tokenErrorNotice)
			return true
		}
		// Explicit request: post the sign-in prompt without the nudge throttle.
		a.promptAccountLink(ctx, slackChannel, threadID, slackUser, false, signInForLogin)
		return true
	}
	if email := a.linkedEmail(slackUser); email != "" {
		reply(fmt.Sprintf(loginSignedInAsNotice, escapeMrkdwn(email)))
	} else {
		reply(loginSignedInNotice)
	}
	return true
}

// linkedEmail is the linked email of slackUser when the OBO source exposes
// identities, else "".
func (a *Adapter) linkedEmail(slackUser string) string {
	if ident, ok := a.OBO.(linkedIdentitySource); ok {
		_, email, _ := ident.LinkedIdentity(slackUser)
		return email
	}
	return ""
}

// handleLogoutCommand handles the logout command: it signs the user out of their muster
// link, so the gateway asks them to sign in again before acting as them.
func (a *Adapter) handleLogoutCommand(slackUser string, reply func(string)) bool {
	if slackUser == "" {
		reply(noSlackUserNotice)
		return true
	}

	if err := a.OBO.Unlink(slackUser); err != nil {
		a.Logger.Warn("slack: logout could not remove the link", "user", slackUser, "error", err)
		reply(logoutFailedNotice)
		return true
	}
	reply(logoutNotice)
	return true
}

// withCallerToken seeds ctx with the caller's human token when one can be
// minted, so a read-only lookup at the kagent controller runs as the caller.
// Best-effort: an unlinked caller keeps the plain ctx and the lookup degrades
// the way the reader documents (a cached or omitted value).
func (a *Adapter) withCallerToken(ctx context.Context, slackUser string) context.Context {
	if a.OBO == nil || slackUser == "" {
		return ctx
	}
	token, err := a.OBO.TokenFor(ctx, slackUser)
	if err != nil {
		return ctx
	}
	return pkga2a.WithForwardedToken(ctx, token)
}
