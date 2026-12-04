package slack

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"go.opentelemetry.io/otel/attribute"

	pkga2a "github.com/giantswarm/klaus-gateway/pkg/a2a"
	"github.com/giantswarm/klaus-gateway/pkg/auth/musterlink"
	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store/memory"
	"github.com/giantswarm/klaus-gateway/pkg/workspaces"
)

// ChannelName identifies the Slack adapter in routing keys.
const ChannelName = "slack"

// OBOTokenSource mints a fresh per-request human token (the dex id_token) for a
// linked Slack user and drives the account-linking UX. *musterlink.Linker
// satisfies it. When the adapter's OBO field is non-nil (linking enabled), the
// human token is the only credential forwarded to the agent: a turn without one
// is aborted rather than degraded to the gateway service account (see
// klaus-gateway#116). When OBO is nil (linking disabled), there is no human
// token and the gateway refuses the turn.
type OBOTokenSource interface {
	// TokenFor returns a fresh human token (the dex id_token) for the Slack user,
	// or musterlink.ErrNotLinked when the user has not linked an identity.
	TokenFor(ctx context.Context, slackUserID string) (string, error)
	// LinkURL returns the absolute "Sign in" URL that starts the
	// account-linking flow for the Slack user (signed, single-use state).
	LinkURL(slackUserID string) string
	// Unlink removes any stored link for the Slack user (the /klaus logout
	// path). It returns an error when the link store could not delete the
	// link, so the person is told the sign-out did not happen.
	Unlink(slackUserID string) error
}

// Mode constants for the Slack connection method.
const (
	ModeEvents     = "events"
	ModeSocketMode = "socketmode"
)

// DMMode selects how direct messages to the bot are handled.
type DMMode string

const (
	DMModeServe    DMMode = "serve"    // answer DMs like any served surface
	DMModeRedirect DMMode = "redirect" // point the user to channels, do not answer
	DMModeIgnore   DMMode = "ignore"   // drop DM events silently
)

// ChannelMode selects which channels the bot serves.
type ChannelMode string

const (
	ChannelModeAll       ChannelMode = "all"       // every channel the bot is invited to
	ChannelModeAllowlist ChannelMode = "allowlist" // only channels in ChannelAllowlist
	ChannelModeNone      ChannelMode = "none"      // no channels (DM-only deployments)
)

// Adapter is the Slack channel: main.go starts it with the Gateway facade and
// stops it on shutdown.
type Adapter struct {
	Logger  *slog.Logger
	Mode    string
	Secrets Secrets
	// DefaultAgent is the agentRef the agent picker preselects, the roster
	// lists first and the intro names. Must be non-empty; Start returns an
	// error when it is unset.
	DefaultAgent string
	// SlashCommand is the app's slash command as the manifest declares it
	// ("/swarmgeist"), the way a conversation starts: the help and the
	// notices name it. Slack sends the name only with an invocation, so it is
	// configured. Empty means defaultSlashCommand.
	SlashCommand string
	// Namespace is the platform tenant's namespace (--a2a-namespace). An Agent
	// in it takes the deployment's ref shape (refShape); an Agent of any other
	// namespace is referred to as namespace/name.
	Namespace string
	// APIBase overrides the Slack Web API base URL. Empty uses the default
	// (https://slack.com/api). Set in tests to point at a fake server.
	APIBase string
	// DMMode selects how direct messages are handled: DMModeServe (answer
	// them), DMModeRedirect (point the user to channels), or DMModeIgnore
	// (drop silently). Empty means DMModeServe.
	DMMode DMMode
	// ChannelMode selects which channels are served: ChannelModeAll,
	// ChannelModeAllowlist (only ChannelAllowlist), or ChannelModeNone.
	// Empty means ChannelModeAll.
	ChannelMode ChannelMode
	// ChannelAllowlist lists the Slack channel IDs (C…) served when
	// ChannelMode is ChannelModeAllowlist.
	ChannelAllowlist []string
	// ContextBotIDs lists the Slack bot_ids (B…) whose posts a thread read
	// hands to the agent: the alerting integrations a conversation is opened
	// under. Every human's message is shared; any other bot's post is left out
	// of the thread context and the catch-up of a muted thread. Empty shares
	// no bot's post.
	ContextBotIDs []string
	// ContextBotNames lists patterns (path.Match syntax, case-insensitive)
	// matched against a bot's profile name — its Slack app's configured bot
	// name, never the name a post sets — admitting that bot's posts like a
	// ContextBotIDs entry. One pattern admits an integration that runs one
	// Slack app per installation ("*-alertmanager"), whose bot_ids grow with
	// the fleet.
	ContextBotNames []string
	// DropStaleEvents, when true, ignores events whose Slack ts predates this
	// process. Socket Mode can redeliver events that were queued/unacked while
	// a consumer was disconnected, so without this a restart replays — and
	// re-answers — old messages. Default false (no time-based filtering).
	DropStaleEvents bool
	// OBO, when set, mints a fresh human muster token per turn for linked Slack
	// users so the agent acts on behalf of the human. Nil disables OBO; turns
	// then run as the M2M ServiceAccount identity.
	OBO OBOTokenSource
	// Tools calls a muster tool as a linked person; the team-review Approve
	// click runs the review's tool through it. Nil disables team reviews.
	Tools ToolCaller
	// Grants asks muster, as the linked person, which MCP servers still need
	// their one-time grant and which link starts each (core_auth_status). Set
	// with ConnectorPrompts, it offers the authorize modal: after sign-in,
	// from `/<command> connect` and beside every Connect prompt. Nil, the
	// default, offers none.
	Grants ToolCaller
	// Workspaces asks the workspace-manager, as the linked person, which
	// workspaces they may pick and whether they may start a Session on one.
	// Nil, the default, is workspaces off.
	Workspaces *workspaces.Client
	// Reviews keeps the team reviews posted through PostTeamReview for their
	// TTL: the gateway's routing store, so on a store that outlives the
	// process (valkey, bolt) a review survives a restart. Nil keeps them in
	// process memory, as --store=memory does.
	Reviews store.ReviewStore
	// Dedup shares delivery reservations and accepted delivery markers across replicas.
	// Nil keeps them in process memory.
	Dedup store.DedupStore
	// Locker takes each thread's turn lock across the processes sharing the
	// routing store (valkeystore.Locker), so one turn runs per thread
	// whichever process receives its message. Nil, as on a memory or bolt
	// store one process serves, orders a thread's turns within this process.
	Locker Locker
	// RefusalWindow is how long one egress refusal notice covers its agent
	// and destination; zero is DefaultRefusalWindow.
	RefusalWindow time.Duration
	// Models, when set, resolves the default agent's model id for usage.
	// Nil omits the model line.
	Models AgentModelSource
	// ConnectorPrompts enables the connector surfaces muster's grants feed: with
	// Grants, the authorize modal. Requires OBO.
	ConnectorPrompts bool
	// SignIns answers, as the linked person, a sign-in muster asked one of
	// the gateway's own calls for: accepts it once the person agreed to open
	// its link (muster then waits for the sign-in and runs the call), declines
	// it on their Not now. Nil leaves a Connect prompt's buttons without a
	// continuation.
	SignIns SignInAnswerer
	// MusterURL is muster's base URL: a URL elicitation's link on its origin
	// gets the generic return (ElicitationReturnURL) as its redirect.
	MusterURL string
	// ElicitationReturnURL is the gateway's public return URL
	// (<base>ElicitationReturnPath) muster sends the browser back to after the
	// person acted at an elicitation's link, with its elicitationId. Empty
	// leaves every link as the server gave it; Done still resumes.
	ElicitationReturnURL string

	// WorkingEmoji, DoneEmoji, FailedEmoji override the progress reaction emoji
	// names (no surrounding colons). Empty uses the defaults.
	WorkingEmoji string
	DoneEmoji    string
	FailedEmoji  string
	// ClearReactionOnDone, when true, removes the working reaction on a
	// successful turn without adding a done reaction. When false the working
	// reaction is swapped for DoneEmoji. The failed reaction is unaffected.
	ClearReactionOnDone bool

	// AgentCards resolves an agentRef to how the agent looks, the display name
	// and icon on per-message agent branding. Nil leaves messages icon-less and
	// named by the technical name (agentNameFor). When it also implements the card-info lookup
	// (pkg/a2a.AgentCardClient does), it validates a picked agent; otherwise
	// agent selection is unavailable.
	AgentCards AgentCardResolver
	// Roster lists the agents the `agents` command and the pickers offer, as
	// the caller, from the kagent controller. Nil disables the roster listing.
	Roster AgentRosterSource
	// Turns takes every finished turn's outcome and phase durations (the
	// Prometheus turn counter and phase histograms). Nil records nothing; the
	// turn_complete log record is written either way.
	Turns channels.TurnRecorder
	// Streams counts the lifecycle of the streamed replies (started, stopped,
	// stopped by the user, recovered), which is how the streaming API's tier-2
	// budget on start and stop is watched. Nil records nothing.
	Streams StreamRecorder
	// RateLimits counts the Web API calls Slack answers with a 429, by method
	// and by whether the client retried or gave up. A retried 429 is invisible
	// otherwise, so this is what says a workspace is being throttled. Nil
	// records nothing.
	RateLimits RateLimitRecorder
	// Calls counts every Web API call by method and class: ok, permanent,
	// retryable or converged (slackErrorClass). Nil records nothing.
	Calls CallRecorder

	gw      channels.Gateway
	baseCtx context.Context // adapter lifecycle ctx, captured in Start; OnUserLinked's background work (login-replay dispatch and the sign-in confirmation POST) derives from it so shutdown cancels it
	started atomic.Bool
	// stopping is the Done channel of the context Start was given, which the
	// process signal ends: from then on the thread inboxes hand no message to
	// dispatch (stoppingNow), and the process replacing this one runs them.
	stopping <-chan struct{}

	// bgMu guards the background-goroutine lifecycle. cancel cancels baseCtx,
	// naming channels.ErrShutdown as the cause so a turn cut short can tell the
	// restart from a stop; bgWG tracks every goroutine started via background
	// so Stop can join them, and bgStopped drops late spawns once Stop has
	// begun. Without the join a goroutine outlives the adapter that spawned it.
	bgMu       sync.Mutex
	cancel     context.CancelCauseFunc
	bgStopped  bool
	bgWG       sync.WaitGroup
	startUnix  int64 // process start; events older than this are dropped on reconnect
	evHandler  http.Handler
	ixHandler  http.Handler      // interactions endpoint; nil in socketmode
	cmdHandler http.Handler      // slash commands endpoint; nil in socketmode
	socketMode *socketModeClient // the Socket Mode connection Open runs; nil in Events API mode

	pendingAccessMu sync.Mutex
	pendingAccess   map[store.Key]map[string][]*pendingAccessReq // routing thread key -> userID -> messages parked (in order) while the initiator decides

	pendingLoginMu sync.Mutex
	pendingLogin   map[string]map[store.Key][]*pendingLoginReq // slackUserID -> routing thread key -> messages parked (in order) while the user signs in

	// heldRestored closes once restoreHeld has read back what the previous
	// process held (held.go); nil when no restore runs. persistHeld waits
	// for it.
	heldRestored atomic.Pointer[chan struct{}]

	// signInPromptedMu guards signInPrompted, the (user, thread) pairs already
	// given a parked-message sign-in prompt within the current heldTTL
	// window, so a burst of parked messages nudges once. Entries carry the
	// posted prompt's message coordinates so a completed link can rewrite the
	// prompt in place. Drained for a user when their link completes, so a
	// later logout re-prompts.
	//
	// signInDMs, under the same lock and key, holds the DM card a channel
	// prompt sent to its user: a second anchor for the same (user, thread),
	// refreshed in place by a re-issued prompt and rewritten by the completed
	// link, kept apart so the throttle reservation never overwrites it.
	signInPromptedMu sync.Mutex
	signInPrompted   map[userThread]ttlEntry[signInAnchor]
	signInDMs        map[userThread]ttlEntry[signInAnchor]

	// signInNoticesMu guards signInNotices, the thread notice that anchors a
	// channel's ephemeral sign-in prompts, keyed by (channel, thread). One
	// notice serves every unlinked user in the thread and names them; its
	// lifetime is the thread's, not any one prompt's, which is why it does not
	// live in signInAnchor (a drained anchor would take it with it and the next
	// prompt would post a duplicate).
	signInNoticesMu sync.Mutex
	signInNotices   map[store.Key]ttlEntry[*signInNotice]

	// sessionConnectMu guards sessionConnects, where a Session start's Connect
	// prompt put its button per (user, thread): the thread's waiting line and
	// the person's card, refreshed in place by a re-issued prompt and rewritten
	// by the completed sign-in (session_connect.go).
	sessionConnectMu sync.Mutex
	sessionConnects  map[userThread]ttlEntry[sessionConnectSurfaces]

	// seenThreadsMu guards seenThreads, the threads this process has handled a
	// turn in. Deliberately in-memory: "first sight" means first sight by THIS
	// process, which is what the post-restart checks (a leftover turn to
	// deliver, a session to confirm) are about — the thread record in the
	// store survives the restart and cannot tell.
	seenThreadsMu sync.Mutex
	seenThreads   map[store.Key]ttlEntry[struct{}]

	// Task-ID cooldowns bound repeated recovery attempts during dependency failures.
	deliveryRecoveryCooldownsMu sync.Mutex
	deliveryRecoveryCooldowns   map[string]ttlEntry[struct{}]

	// parkedDropNoticedMu guards parkedDropNoticed, the (user, thread) pairs
	// already told that parked messages past the cap were dropped within the
	// current window.
	parkedDropNoticedMu sync.Mutex
	parkedDropNoticed   map[userThread]ttlEntry[struct{}]

	// mutedDropNoticedMu guards mutedDropNoticed, the (user, thread, mute)
	// triples already told that a mute dropped their parked messages.
	mutedDropNoticedMu sync.Mutex
	mutedDropNoticed   map[string]ttlEntry[struct{}]

	// reactionsUnsupported caches that reactions.add returned missing_scope, so
	// later turns skip the failed call and show progress without reactions.
	reactionsUnsupported atomic.Bool

	// sessionStatusUnsupported caches the downgrade away from the native
	// working indicator (agents.sessions.setStatus) after Slack rejects the
	// call as unavailable on this install (the chat:write scope is missing, the
	// token type disallows it, or agent messaging is disabled for the
	// workspace), so later turns skip the doomed call. The message ticker
	// carries the progress either way. Same auto-downgrade shape as
	// reactionsUnsupported.
	sessionStatusUnsupported atomic.Bool

	// threadsMu guards threads, each thread's whole turn lifecycle (in-flight
	// slot, pending task, idle waiters). Accessed via withThread (thread.go),
	// which owns entry creation and removal.
	threadsMu sync.Mutex
	threads   map[store.Key]*threadState // keyed by the routing thread key

	// inboxMu guards inboxes: per thread, the drainer that runs its inbox
	// (inbox.go). The inbox itself is in the thread's row only.
	inboxMu sync.Mutex
	inboxes map[store.Key]*inboxState

	// memStoreMu guards memStore, the in-process store that stands in for
	// Reviews and Dedup when they are nil.
	memStoreMu sync.Mutex
	memStore   *memory.Store

	emailMu    sync.Mutex
	emailCache map[string]emailEntry // Slack user ID -> resolved email

	// displayNames caches the names a thread transcript puts on its lines
	// (see threadcontext.go), so reading a thread costs one users.info per
	// distinct author rather than one per message.
	displayNameMu sync.Mutex
	displayNames  map[string]ttlEntry[string] // Slack user ID -> display name

	botIDMu     sync.Mutex
	botUserID   string // this bot's own Slack user ID (auth.test), cached; "" until resolved
	botUsername string // this bot's own human-facing name (users.info display name, or auth.test username), cached
	botTeamID   string // the workspace the bot is installed in (auth.test), cached
	botResolved bool   // true once the identity lookup has succeeded once

	// dmRedirectMu guards dmRedirected, the IM channels already given the DM
	// redirect within the current dmRedirectTTL window.
	dmRedirectMu sync.Mutex
	dmRedirected map[string]ttlEntry[struct{}]

	// homeGreetedMu guards homeGreeted, the users already given the assistant
	// pane greeting within the current homeGreetingTTL window, so reopening
	// the pane does not re-greet.
	homeGreetedMu sync.Mutex
	homeGreeted   map[string]ttlEntry[struct{}]

	// notServedMu guards notServedNoticed, the (channel, user) pairs already
	// given the not-served ephemeral notice within the current window, so
	// repeated mentions in an unserved channel nudge once.
	notServedMu      sync.Mutex
	notServedNoticed map[string]ttlEntry[struct{}]

	// usageMu guards both usage maps. threadUsage keys usage by the turn's
	// thread root; channelUsage aggregates DM channels so a top-level usage in
	// a DM (which keys a brand-new thread) still has figures to report.
	usageMu      sync.Mutex
	threadUsage  map[store.Key]ttlEntry[usageTotals] // keyed by the routing thread key
	channelUsage map[string]ttlEntry[usageTotals]    // keyed by Slack channel ID; DMs only

	// resumeChecked records threads whose resume existence-check ran to a
	// conclusive result, so the "starting fresh" notice posts at most once per
	// thread. Values are entry expiries (threadStateTTL).
	resumeMu      sync.Mutex
	resumeChecked map[store.Key]time.Time

	// toolLogMu guards toolLogs: the per-thread retained tool-call log behind
	// the "Inspect agent steps" message shortcut (see inspect.go). Entries are
	// hard-capped per thread and idle threads are evicted past threadStateTTL.
	toolLogMu sync.Mutex
	toolLogs  map[store.Key]ttlEntry[*threadToolLog] // keyed by the routing thread key

	// sessionTitleMu guards sessionTitles: per thread, the title the
	// conversation's first turn creates its agent session with. Dispatch parks
	// it on the opening message and the turn that sends the processing status
	// takes it (storeSessionTitle explains why it is not simply handed to the
	// turn). Entries idle past threadStateTTL are evicted.
	sessionTitleMu sync.Mutex
	sessionTitles  map[store.Key]ttlEntry[string] // keyed by the routing thread key

	// customizeUnsupported records that a branded post was rejected with
	// missing_scope (the workspace's install predates chat:write.customize), so
	// later posts skip the doomed branded attempt and go straight to the app
	// identity. Same auto-downgrade shape as reactionsUnsupported.
	customizeUnsupported atomic.Bool
	// grantsUnsupported is latched when muster refuses core_auth_status as
	// an unknown tool: the authorize modal is then not offered.
	grantsUnsupported atomic.Bool

	// connectorCompletionsMu guards connectorCompletions: short-lived state
	// minted for a Connect prompt, keyed by the opaque ID its link button
	// carries as its value. The first click of the person the prompt is for
	// runs the continuation it holds.
	connectorCompletionsMu sync.Mutex
	connectorCompletions   map[string]ttlEntry[connectorCompletion]

	// authorizeModalsMu guards authorizeModals: the open authorize modals by
	// view ID, so a grant's browser landing can redraw the modal it was
	// started from.
	authorizeModalsMu sync.Mutex
	authorizeModals   map[string]ttlEntry[*authorizeModal]
}

// emailEntry is a cached Slack user email with its expiry.
type emailEntry struct {
	email   string
	expires time.Time
}

// userEmailCacheTTL bounds how long a resolved Slack email is reused. Emails are
// effectively static, so a long TTL keeps users.info (a Tier-4 rate-limited
// endpoint) off the per-turn hot path while still picking up the rare change.
const userEmailCacheTTL = time.Hour

// pendingAccessReq is a newcomer's message parked while the thread initiator is
// asked to approve them. Parked per (thread, user) as an ordered queue and
// replayed in order through dispatch on approval.
type pendingAccessReq struct {
	msg          channels.InboundMessage
	slackChannel string

	storedAt time.Time // set by parkUntilAllowed; drives the TTL sweep
}

// pendingLoginReq is a message parked while its unlinked sender completes the
// sign-in flow. It is replayed through dispatch when the user links, so the
// question they typed is answered without them having to send it again. Parked
// per (user, thread) as an ordered queue: several messages in one thread are
// kept and replayed in order, and messages in other threads are replayed too.
type pendingLoginReq struct {
	msg          channels.InboundMessage
	slackChannel string

	storedAt time.Time // set by parkPendingLogin; drives the TTL sweep
}

// maxParkedMessages bounds a parked queue: per sender and thread for access
// and account linking, or per thread for workspace selection.
const maxParkedMessages = 5

// heldTTL bounds how long anything a thread holds is kept: a parked message,
// a queued one, an interrupted task, a workspace choice. An entry this old is
// abandoned: the interrupted A2A task has long been resumable by nobody. The
// sign-in anchors and notices that a parked message's sign-in rewrites live as
// long, so they outlast the messages they serve.
const heldTTL = 24 * time.Hour

// localStore owns the fallback review and delivery records until Stop.
func (a *Adapter) localStore() *memory.Store {
	a.memStoreMu.Lock()
	defer a.memStoreMu.Unlock()
	if a.memStore == nil {
		a.memStore = memory.New()
	}
	return a.memStore
}

// Start wires the Gateway facade and initialises the chosen connection mode.
// No event is taken before Open.
func (a *Adapter) Start(ctx context.Context, gw channels.Gateway) error {
	if gw == nil {
		return errors.New("slack: nil gateway")
	}
	if a.DefaultAgent == "" {
		return errors.New("slack: DefaultAgent must be set")
	}
	switch a.DMMode {
	case "", DMModeServe, DMModeRedirect, DMModeIgnore:
	default:
		return fmt.Errorf("slack: unknown DMMode %q: want %s, %s, or %s",
			a.DMMode, DMModeServe, DMModeRedirect, DMModeIgnore)
	}
	switch a.ChannelMode {
	case "", ChannelModeAll, ChannelModeAllowlist, ChannelModeNone:
	default:
		return fmt.Errorf("slack: unknown ChannelMode %q: want %s, %s, or %s",
			a.ChannelMode, ChannelModeAll, ChannelModeAllowlist, ChannelModeNone)
	}
	if a.Logger == nil {
		a.Logger = slog.Default()
	}
	a.gw = gw
	a.stopping = ctx.Done()
	// The lifecycle context is detached from ctx's own cancellation: the
	// process signal must not reach the turns before Stop has named the cause.
	// Stop cancels with channels.ErrShutdown, which is how a turn's stop branch
	// (a notice instead of silence) and the facade (the task is left running,
	// not cancelled) tell a restart from a stop. ctx's values are kept.
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	a.baseCtx = ctx
	a.bgMu.Lock()
	a.cancel = cancel
	a.bgStopped = false
	a.bgMu.Unlock()

	switch a.Mode {
	case ModeEvents, "":
		a.evHandler = &eventsHandler{
			signingSecret: a.Secrets.SigningSecret,
			botToken:      a.Secrets.BotToken,
			adapter:       a,
			logger:        a.Logger,
		}
		a.ixHandler = &interactionsHandler{
			signingSecret: a.Secrets.SigningSecret,
			adapter:       a,
		}
		a.cmdHandler = &commandsHandler{
			signingSecret: a.Secrets.SigningSecret,
			adapter:       a,
		}
	case ModeSocketMode:
		if a.Secrets.AppToken == "" {
			return errors.New("slack: app_token is required in socketmode")
		}
		a.socketMode = &socketModeClient{
			apiBase:  a.apiBase(),
			appToken: a.Secrets.AppToken,
			botToken: a.Secrets.BotToken,
			adapter:  a,
			logger:   a.Logger,
		}
	default:
		return fmt.Errorf("slack: unknown mode %q: want %q or %q", a.Mode, ModeEvents, ModeSocketMode)
	}

	a.startUnix = time.Now().Unix()
	a.started.Store(true)
	return nil
}

// acceptEvent decides whether an inbound Slack event should be processed at
// all, before any access-control or command handling. It drops stale events:
// events whose Slack ts predates this process. Socket Mode redelivers events
// queued while a consumer was disconnected, so without this a gateway restart
// replays — and re-answers — old messages. New messages (ts >= start) always
// pass. Surface gating (DM mode, channel mode) happens in handleInbound, which
// has the context needed to post redirect/notice messages.
func (a *Adapter) acceptEvent(inner slackInnerEvent) bool {
	return !a.staleEvent(inner)
}

// dmMode returns the effective DM handling mode (empty means serve).
func (a *Adapter) dmMode() DMMode {
	if a.DMMode == "" {
		return DMModeServe
	}
	return a.DMMode
}

// slashCommand is the app's slash command the help and the notices name.
func (a *Adapter) slashCommand() string {
	if a.SlashCommand == "" {
		return defaultSlashCommand
	}
	return a.SlashCommand
}

// dmRedirectText is the DM redirect, naming the slash command.
func (a *Adapter) dmRedirectText() string {
	return fmt.Sprintf(dmRedirect, a.slashCommand())
}

// channelServed reports whether the bot serves the given (non-DM) channel
// under the configured ChannelMode. Unknown modes are rejected by Start.
func (a *Adapter) channelServed(channel string) bool {
	switch a.ChannelMode {
	case "", ChannelModeAll:
		return true
	case ChannelModeAllowlist:
		return slices.Contains(a.ChannelAllowlist, channel)
	default:
		return false
	}
}

// staleEvent reports whether the event predates this process and DropStaleEvents
// is on. Socket Mode redelivers events queued while a consumer was
// disconnected, so without this a gateway restart replays old events. Uses the
// message ts, falling back to the envelope event_ts (the only timestamp
// events like member_joined_channel and app_home_opened carry).
func (a *Adapter) staleEvent(inner slackInnerEvent) bool {
	if !a.DropStaleEvents || a.startUnix == 0 {
		return false
	}
	ts := inner.TS
	if ts == "" {
		ts = inner.EventTS
	}
	if sec := eventUnix(ts); sec > 0 && sec < a.startUnix {
		a.Logger.Info("slack: dropping stale event from before gateway start",
			"event_ts", ts, "channel", inner.Channel)
		return true
	}
	return false
}

// eventUnix parses the integer second component of a Slack ts ("123.456").
// Returns 0 when the value is missing or unparseable.
func eventUnix(ts string) int64 {
	if ts == "" {
		return 0
	}
	if dot := strings.IndexByte(ts, '.'); dot >= 0 {
		ts = ts[:dot]
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return 0
	}
	return sec
}

// background runs fn on a tracked goroutine so Stop can cancel and join it. The
// goroutine derives from the adapter lifecycle context when Started, or
// context.Background() otherwise (direct-construction tests). A call after Stop
// has begun is dropped: shutdown is under way and there is nothing left to serve.
func (a *Adapter) background(fn func(context.Context)) {
	a.bgMu.Lock()
	if a.bgStopped {
		a.bgMu.Unlock()
		return
	}
	ctx := a.baseCtx
	if ctx == nil {
		ctx = context.Background()
	}
	a.bgWG.Add(1)
	a.bgMu.Unlock()
	go func() {
		defer a.bgWG.Done()
		fn(ctx)
	}()
}

// Stop cancels the adapter lifecycle context with channels.ErrShutdown as the
// cause and joins every goroutine started via background, so no work outlives
// the adapter: an in-flight turn posts its restart notice on the way out and
// leaves its task running for the next process to resubscribe to. The join is
// bounded by ctx: on ctx cancellation Stop returns ctx.Err() with the join
// still pending, while context.Background() waits unbounded. Idempotent.
func (a *Adapter) Stop(ctx context.Context) error {
	a.bgMu.Lock()
	a.bgStopped = true
	cancel := a.cancel
	a.bgMu.Unlock()
	if cancel != nil {
		cancel(channels.ErrShutdown)
	}
	a.started.Store(false)
	done := make(chan struct{})
	go func() {
		a.bgWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		a.memStoreMu.Lock()
		defer a.memStoreMu.Unlock()
		if a.memStore != nil {
			return a.memStore.Close()
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Mount attaches /channels/slack/events, /channels/slack/interactions and
// /channels/slack/commands to r. In socketmode nothing is mounted.
func (a *Adapter) Mount(r chi.Router) {
	if a.evHandler == nil {
		return
	}
	r.Route("/channels/slack", func(r chi.Router) {
		r.Handle("/events", a.evHandler)
		if a.ixHandler != nil {
			r.Handle("/interactions", a.ixHandler)
		}
		if a.cmdHandler != nil {
			r.Handle("/commands", a.cmdHandler)
		}
	})
}

// LookupUserEmail returns the Slack-workspace-verified email for a Slack user
// ID. It is the SlackEmail lookup the OBO linker uses at callback to enforce
// that the linked muster identity's email matches the Slack user's (anti-spoof).
func (a *Adapter) LookupUserEmail(ctx context.Context, slackUserID string) (string, error) {
	return a.cachedUserEmail(ctx, slackUserID)
}

// cachedUserEmail resolves a Slack user ID to an email, memoizing successful
// lookups for userEmailCacheTTL. Errors are not cached so a transient failure
// is retried on the next turn.
func (a *Adapter) cachedUserEmail(ctx context.Context, slackUserID string) (string, error) {
	now := time.Now()
	a.emailMu.Lock()
	if e, ok := a.emailCache[slackUserID]; ok && now.Before(e.expires) {
		a.emailMu.Unlock()
		return e.email, nil
	}
	a.emailMu.Unlock()

	email, err := a.apiClient().lookupUserEmail(ctx, slackUserID)
	if err != nil {
		return "", err
	}
	a.emailMu.Lock()
	if a.emailCache == nil {
		a.emailCache = make(map[string]emailEntry)
	}
	a.emailCache[slackUserID] = emailEntry{email: email, expires: now.Add(userEmailCacheTTL)}
	a.emailMu.Unlock()
	return email, nil
}

func (a *Adapter) resolveSenderEmail(ctx context.Context, msg *channels.InboundMessage) {
	if msg.SenderID == "" {
		return
	}
	email, err := a.cachedUserEmail(ctx, msg.SenderID)
	if err != nil {
		a.Logger.Warn("slack: user email lookup failed", "user", msg.SenderID, "error", err)
		return
	}
	msg.SenderEmail = email
}

// apiBase is the Slack Web API base URL: APIBase, or Slack's own.
func (a *Adapter) apiBase() string {
	if a.APIBase != "" {
		return a.APIBase
	}
	return slackAPIBase
}

// apiClient returns a Slack Web API client using the adapter's bot token and the
// optional test-override base URL. It posts under the app's default identity
// (Swarmgeist); agentClient posts under the agent's identity.
func (a *Adapter) apiClient() *slackAPIClient {
	return &slackAPIClient{botToken: a.Secrets.BotToken, baseURL: a.apiBase(), logger: a.Logger, customizeUnsupported: &a.customizeUnsupported, rateLimits: a.RateLimits, calls: a.Calls, authorizeAll: a.authorizeModalOffered()}
}

// AgentCardResolver yields an agent's display identity from its A2A AgentCard.
// Only the icon is used: the name on a Slack message comes from agentNameFor, so
// a nil resolver leaves messages icon-less rather than unbranded. Implemented by
// pkg/a2a.AgentCardClient.
type AgentCardResolver interface {
	CardIdentity(ctx context.Context, agentRef string) (username, iconURL string)
}

// botID returns this bot's own Slack user ID (via auth.test), caching it. Used
// to recognise the bot's own member_joined_channel event. Returns "" on lookup
// failure (logged); the caller then cannot confirm a self-join and skips the intro.
// A known ID is returned without the display-name lookup resolveIdentity may
// still retry: the inbound path asks for it before Slack is answered.
func (a *Adapter) botID(ctx context.Context) string {
	a.botIDMu.Lock()
	id := a.botUserID
	a.botIDMu.Unlock()
	if id != "" {
		return id
	}
	id, _ = a.resolveIdentity(ctx)
	return id
}

// botName returns this bot's own human-facing Slack name, caching it. It is the
// profile display name (what people see in Slack, e.g. "Swarmgeist"), falling
// back to the auth.test username when the profile carries no name. Used to name
// the bot in help text. Returns "" when the lookup fails; callers then fall back
// to name-free phrasing.
func (a *Adapter) botName(ctx context.Context) string {
	_, name := a.resolveIdentity(ctx)
	return name
}

// resolveIdentity returns the bot's cached (user ID, display name): auth.test
// for the ID and username, then users.info for the profile display name. The
// pair is cached once fully resolved. A users.info failure falls back to the
// auth.test username. A transient failure is not cached — the ID is kept and
// the name lookup retried next call — so it cannot pin the fallback name for
// the process lifetime; a missing_scope refusal (no `users:read`) is final and
// is cached with the fallback, so the lookup is not repeated on every post that
// asks for the name. Both are empty on auth.test failure (logged).
func (a *Adapter) resolveIdentity(ctx context.Context) (id, name string) {
	a.botIDMu.Lock()
	if a.botResolved {
		id, name = a.botUserID, a.botUsername
		a.botIDMu.Unlock()
		return id, name
	}
	gotID, username, teamID := a.botUserID, a.botUsername, a.botTeamID
	a.botIDMu.Unlock()

	client := a.apiClient()
	if gotID == "" {
		var err error
		gotID, username, teamID, err = client.authTest(ctx)
		if err != nil {
			a.Logger.Warn("slack: auth.test failed, cannot resolve bot identity", "error", err)
			return "", ""
		}
	}
	displayName := username
	resolved := true
	if gotID != "" {
		if dn, err := client.lookupUserDisplayName(ctx, gotID); err != nil {
			resolved = hasErrorCode(err, errCodeMissingScope)
			a.Logger.Warn("slack: users.info failed for bot, using auth.test username", "error", err, "final", resolved)
		} else if dn != "" {
			displayName = dn
		}
	}
	a.botIDMu.Lock()
	a.botUserID = gotID
	a.botUsername = displayName
	a.botTeamID = teamID
	a.botResolved = resolved
	a.botIDMu.Unlock()
	return gotID, displayName
}

// botTeam is the workspace the bot is installed in, cached with the rest of the
// bot identity. A streamed reply in a channel must name the team the recipient
// belongs to; "" when the identity cannot be resolved, in which case the
// recipient is left off and Slack decides.
func (a *Adapter) botTeam(ctx context.Context) string {
	a.resolveIdentity(ctx)
	a.botIDMu.Lock()
	defer a.botIDMu.Unlock()
	return a.botTeamID
}

// postChannelIntro posts the one-time Swarmgeist-branded introduction when the
// bot is added to a channel. Best-effort.
func (a *Adapter) postChannelIntro(ctx context.Context, slackChannel string) {
	text, blocks := a.introBlocks(ctx, channelIntroText, channelIntroContext)
	if _, err := a.apiClient().postBlocks(ctx, slackChannel, "", text, blocks); err != nil {
		a.Logger.Warn("slack: post channel intro failed", "channel", slackChannel, "error", err)
	}
}

// introBlocks renders the channel intro or the assistant greeting: the body as a
// section, the command hints as context. The bot is named by its mention, so
// each app shows its own name; the default agent by its roster name, so the
// text names the agent the picker really preselects; the slash command as
// configured. text is the notification fallback. When the bot's ID cannot be
// resolved the hints are left off: they say what to type, and without the
// mention they cannot.
func (a *Adapter) introBlocks(ctx context.Context, body, hints string) (text string, blocks []any) {
	id := a.botID(ctx)
	mention := "the bot"
	if id != "" {
		mention = "<@" + id + ">"
	}
	text = fmt.Sprintf(body, mention, escapeMrkdwn(a.agentNameFor(ctx, a.DefaultAgent)), a.slashCommand(), helpAskAgentShortcut)
	blocks = []any{map[string]any{bkType: bkSection, bkText: map[string]any{bkType: bkMrkdwn, bkText: text}}}
	if id != "" {
		blocks = append(blocks, contextBlock(fmt.Sprintf(hints, mention)))
	}
	return text, blocks
}

// dmRedirectTTL bounds how often the DM redirect is repeated per IM channel,
// so a user replying to the redirect is not answered with another redirect.
const dmRedirectTTL = time.Hour

// postDMRedirect points a user who DMs the bot to a channel (DMs are not a
// supported surface in channel mode). Posted at most once per IM channel per
// dmRedirectTTL window. Best-effort.
func (a *Adapter) postDMRedirect(ctx context.Context, slackChannel string) {
	if !markOnce(&a.dmRedirectMu, &a.dmRedirected, slackChannel, dmRedirectTTL) {
		return
	}
	if _, err := a.apiClient().postMessage(ctx, slackChannel, a.dmRedirectText(), ""); err != nil {
		a.Logger.Warn("slack: post DM redirect failed", "channel", slackChannel, "error", err)
	}
}

// greetAssistantUser posts the assistant-pane greeting, at most once per user
// per homeGreetingTTL window (app_home_opened fires on every pane open). The
// suggested prompts alongside it are declared in the app manifest
// (features.agent_view.suggested_prompts), not set at runtime. Runs off the
// event handler's path. Best-effort.
func (a *Adapter) greetAssistantUser(userID, imChannel string) {
	if !markOnce(&a.homeGreetedMu, &a.homeGreeted, userID, homeGreetingTTL) {
		return
	}
	a.background(func(ctx context.Context) {
		text, blocks := a.introBlocks(ctx, assistantGreetingText, assistantGreetingContext)
		if _, err := a.apiClient().postBlocks(ctx, imChannel, "", text, blocks); err != nil {
			a.Logger.Warn("slack: post assistant greeting failed", "channel", imChannel, "error", err)
		}
	})
}

// postChannelNotServed tells a user who mentioned the bot in an unserved
// channel that the bot is not enabled there. Ephemeral (only the mentioning
// user sees it), at most once per (channel, user) per dmRedirectTTL window.
// Best-effort.
func (a *Adapter) postChannelNotServed(ctx context.Context, slackChannel, userID string) {
	key := slackChannel + "|" + userID
	if !markOnce(&a.notServedMu, &a.notServedNoticed, key, dmRedirectTTL) {
		return
	}
	if err := a.apiClient().postEphemeralText(ctx, slackChannel, userID, "", channelNotServed); err != nil {
		a.Logger.Warn("slack: post channel-not-served notice failed", "channel", slackChannel, "error", err)
	}
}

// agentClient returns a Slack client that posts under the agent's display
// identity, for the agent's own replies and confirmation prompts: the name
// agentNameFor gives and the icon, both from one look-up of how the agent
// looks, so a post costs one look-up at most. When a branded post has been
// rejected with missing_scope, branding is skipped entirely and the agent
// posts under the app identity — unbranded but delivered.
//
// An agent that carries the app's own name posts under the app identity as
// well. To the reader, the app and its namesake agent are one persona; branding
// that agent would put a second face — its icon — next to the app's icon on the
// thread's reply pile, its "is working…" indicator and the sign-in and access
// prompts, all under the same name. Agents named differently keep their own
// name and icon, so a hand-off to them stays visible.
func (a *Adapter) agentClient(ctx context.Context, agentRef string) *slackAPIClient {
	var name, icon string
	if a.AgentCards != nil && agentRef != "" {
		name, icon = a.AgentCards.CardIdentity(ctx, agentRef)
	}
	username := sanitizeDisplayName(name)
	if username == "" {
		username = bareAgentName(agentRef)
	}
	c := a.apiClient()
	if a.customizeUnsupported.Load() || a.isAppName(ctx, username) {
		return c
	}
	c.username, c.iconURL = username, icon
	return c
}

// isAppName reports whether name is the app's own Slack name — the bot user's
// profile name, or its auth.test handle when the profile is not readable —
// compared case-insensitively, so the handle `swarmgeist` matches the display
// name "Swarmgeist". An app name that cannot be resolved matches nothing:
// branding stays on rather than guessing. The name is cached once resolved, so
// this costs a lookup once per process, not once per post.
func (a *Adapter) isAppName(ctx context.Context, name string) bool {
	appName := a.botName(ctx)
	return appName != "" && strings.EqualFold(strings.TrimSpace(name), strings.TrimSpace(appName))
}

// signInAnchor is the message coordinates of a posted sign-in prompt, kept so
// a completed link can confirm on the surface that carries the prompt. threadID
// is filled by takeSignInAnchors from the map key so a failed rewrite can be
// re-recorded under the same (user, thread) key for a later retry.
//
// The two surfaces fill different fields. A DM prompt is a real message: ts
// addresses it and the completed link rewrites it in place (chat.update). A
// channel prompt is ephemeral and has no addressable ts: it is marked by
// ephemeral, and the thread notice that anchors it (klaus-gateway#156) is
// tracked per thread in signInNotices, not here. The DM card a channel prompt
// sends along is a real message too, marked by dm and kept in signInDMs.
//
// The entry plays two roles with different lifetimes: as a rewrite anchor it
// must stay addressable for heldTTL (a link can complete long after the
// prompt posted), while as the nudge throttle it expires with the link URL's
// state lifetime (nudgedAt vs signInNudgeTTL), so a user facing a dead button
// gets a fresh prompt instead of silence.
type signInAnchor struct {
	originChannel string
	channel       string
	ts            string
	threadID      string
	ephemeral     bool
	dm            bool // a channel prompt's DM card, kept in signInDMs
	// promptID names the ephemeral prompt in its button value, so only a click
	// on this card fills responseURL.
	promptID string
	// responseURL is the Sign in click's response_url on an ephemeral prompt:
	// the one handle that can replace it. "" until the click arrives, and for a
	// prompt the click of which reached another process or none at all.
	responseURL string
	nudgedAt    time.Time // when the prompt for this (user, thread) last posted
}

// addressable reports whether the anchor points at a message that was posted,
// as opposed to a bare throttle reservation made before the post.
func (s signInAnchor) addressable() bool { return s.ts != "" || s.ephemeral }

// postSignIn posts the "Sign in" prompt for the account-linking flow and
// records the anchor its surface needs, so the completed link is confirmed
// where the prompt was shown. It is driven by the explicit login command and
// by an unlinked user's first turn (which is aborted, not run as the SA). A
// failure to post is logged and swallowed.
//
// supersedes marks a prompt that replaces an ephemeral one whose link expired.
// Slack cannot rewrite or delete an ephemeral, so the dead button stays on the
// user's screen until their client reloads; the fresh prompt says so itself
// instead, the way a DM prompt's predecessor is rewritten to say it.
//
// trigger is what asked for the prompt; it picks the card's last line.
func (a *Adapter) postSignIn(ctx context.Context, slackChannel, threadID, slackUser string, supersedes bool, trigger signInTrigger) {
	if !a.postSignInCard(ctx, slackChannel, threadID, slackUser, supersedes, trigger) {
		return
	}
	// The post ran outside any lock, so a link callback may have drained the
	// anchors while the prompt was in flight; the just-recorded anchor would
	// then keep a live sign-in button for an already-linked user and suppress
	// re-prompts for the full window. Re-check and converge.
	if _, err := a.OBO.TokenFor(ctx, slackUser); err == nil {
		a.updateSignInAnchors(ctx, slackUser)
	}
}

// postSignInCard posts the sign-in prompt and records its anchor, without the
// re-check postSignIn ends with. It reports whether the prompt was posted. The
// login command calls it directly for a link whose refresh muster's token
// endpoint just failed: the re-check would send that endpoint a second refresh,
// hold the person's lock while it waits, and could present a token muster
// already rotated.
func (a *Adapter) postSignInCard(ctx context.Context, slackChannel, threadID, slackUser string, supersedes bool, trigger signInTrigger) bool {
	url := a.OBO.LinkURL(slackUser)
	if url == "" {
		a.Logger.Warn("slack: empty sign-in link URL, skipping prompt", "user", slackUser)
		a.clearSignInReservation(slackChannel, slackUser, threadID)
		return false
	}
	anchor, err := a.postSignInPrompt(ctx, slackChannel, threadID, slackUser, url, supersedes, trigger)
	if err != nil {
		a.Logger.Warn("slack: post sign-in prompt failed", "user", slackUser, "error", err)
		a.clearSignInReservation(slackChannel, slackUser, threadID)
		return false
	}
	a.recordSignInAnchor(slackChannel, slackUser, threadID, anchor)
	return true
}

// postSignInPrompt posts the prompt on the terms of its surface and returns
// the anchor to record for it.
//
// In a DM the prompt is a real threaded message: the thread has one reader, so
// an ephemeral hides nothing, only thread replies render in the assistant pane,
// and the returned ts lets the completed link rewrite the prompt in place.
//
// In a channel the link is minted for one identity, so the prompt is ephemeral
// and the thread's bystanders never see it (klaus-gateway#185). An ephemeral
// reaches only a Slack client that is open when it is sent, so the same card
// also goes to the person's DM, where it waits (sendSignInDM). Slack does not
// surface a thread-scoped ephemeral in a thread that shows no message, so a
// notice that carries no link is posted first (klaus-gateway#156). One notice
// serves the whole thread, names everyone it is waiting for and says where
// their links are. A prompt outside a thread needs no notice: Slack shows a
// channel-scoped ephemeral on its own.
func (a *Adapter) postSignInPrompt(ctx context.Context, slackChannel, threadID, slackUser, url string, supersedes bool, trigger signInTrigger) (signInAnchor, error) {
	client := a.apiClient()
	if isDMChannelID(slackChannel) {
		ts, err := client.postSignInPrompt(ctx, slackChannel, threadID, url, trigger)
		if err != nil {
			return signInAnchor{}, err
		}
		return signInAnchor{channel: slackChannel, ts: ts}, nil
	}
	dmed := a.sendSignInDM(ctx, client, slackChannel, threadID, slackUser, url, trigger)
	if threadID != "" {
		if err := a.ensureSignInNotice(ctx, client, slackChannel, threadID, slackUser, dmed); err != nil {
			return signInAnchor{}, err
		}
	}
	promptID := rand.Text()
	if err := client.postSignInPromptEphemeral(ctx, slackChannel, threadID, slackUser, url, promptID, supersedes, trigger); err != nil {
		return signInAnchor{}, err
	}
	return signInAnchor{channel: slackChannel, ephemeral: true, promptID: promptID}, nil
}

// sendSignInDM puts a channel prompt's sign-in card into slackUser's DM and
// reports whether it is there. A card already sent for this (user, thread) is
// rewritten to the fresh link, so the DM holds one live card however often the
// prompt is re-issued; a card that cannot be rewritten (deleted, say) is
// replaced by a new one. A failure costs only the DM: the ephemeral still goes
// out, and the thread notice does not point at a DM that is not there.
func (a *Adapter) sendSignInDM(ctx context.Context, client *slackAPIClient, slackChannel, threadID, slackUser, url string, trigger signInTrigger) bool {
	origin := a.signInOrigin(ctx, client, slackChannel, threadID)
	if prev, ok := a.signInDMFor(slackChannel, slackUser, threadID); ok {
		err := client.updateSignInPromptDM(ctx, slackUser, prev.channel, prev.ts, url, origin, trigger)
		if err == nil {
			a.recordSignInDM(slackChannel, slackUser, threadID, prev)
			return true
		}
		a.Logger.Warn("slack: refresh sign-in DM failed, posting a new one", "user", slackUser, "thread", threadID, "error", err)
	}
	channel, ts, err := client.postSignInPromptDM(ctx, slackUser, url, origin, trigger)
	if err != nil {
		a.Logger.Warn("slack: post sign-in DM failed", "user", slackUser, "thread", threadID, "error", err)
		return false
	}
	a.recordSignInDM(slackChannel, slackUser, threadID, signInAnchor{channel: channel, ts: ts, dm: true})
	return true
}

// signInOrigin is the DM card's line naming where the sign-in was asked for:
// the thread, linked when its permalink can be read, or the channel.
func (a *Adapter) signInOrigin(ctx context.Context, client *slackAPIClient, slackChannel, threadID string) string {
	if threadID == "" {
		return fmt.Sprintf(signInOriginChannelFormat, slackChannel)
	}
	link, err := client.permalink(ctx, slackChannel, threadID)
	if err != nil || link == "" {
		a.Logger.Debug("slack: thread permalink for sign-in DM unavailable", "channel", slackChannel, "thread", threadID, "error", err)
		return fmt.Sprintf(signInOriginThreadFormat, slackChannel)
	}
	return fmt.Sprintf(signInOriginThreadLinkFormat, link, slackChannel)
}

// signInDMFor returns the live DM card sent for (slackUser, threadID).
func (a *Adapter) signInDMFor(slackChannel, slackUser, threadID string) (signInAnchor, bool) {
	a.signInPromptedMu.Lock()
	defer a.signInPromptedMu.Unlock()
	entry, ok := a.signInDMs[userThreadKey(slackChannel, threadID, slackUser)]
	if !ok || !time.Now().Before(entry.expires) {
		return signInAnchor{}, false
	}
	return entry.value, true
}

// recordSignInDM stores the DM card sent for (slackUser, threadID) for the
// anchor's heldTTL, so the completed link can rewrite it.
func (a *Adapter) recordSignInDM(slackChannel, slackUser, threadID string, anchor signInAnchor) {
	now := time.Now()
	anchor.threadID = ""
	a.signInPromptedMu.Lock()
	defer a.signInPromptedMu.Unlock()
	if a.signInDMs == nil {
		a.signInDMs = make(map[userThread]ttlEntry[signInAnchor])
	}
	sweepExpired(a.signInDMs, now)
	a.signInDMs[userThreadKey(slackChannel, threadID, slackUser)] = ttlEntry[signInAnchor]{value: anchor, expires: now.Add(heldTTL)}
}

// signInNotice is a thread's sign-in notice: the message, and the people it
// names. mu serialises the notice's post and rewrites, so two users in one
// thread cannot post two notices or land an older text over a newer one; the
// adapter-wide signInNoticesMu is never held across a Slack call.
type signInNotice struct {
	mu       sync.Mutex
	channel  string
	ts       string
	waiting  []string // users with a sign-in prompt in the thread, in order
	noDM     []string // waiting users whose sign-in card did not reach their DM
	signedIn []string // users who signed in while the notice named them
}

// text is the notice for its current people: who the thread is waiting for,
// and where their links are when every one of them has the DM card; or, once
// nobody is waiting, who signed in.
func (n *signInNotice) text() string {
	if len(n.waiting) > 0 {
		text := fmt.Sprintf(signInWaitingFormat, joinMentions(n.waiting))
		if len(n.noDM) == 0 {
			text += signInWaitingDMHint
		}
		return text
	}
	return fmt.Sprintf(signInSignedInFormat, joinMentions(n.signedIn))
}

// joinMentions renders user IDs as a list of mentions: "<@A>", "<@A> and
// <@B>", "<@A>, <@B> and <@C>".
func joinMentions(users []string) string {
	mentions := make([]string, len(users))
	for i, u := range users {
		mentions[i] = "<@" + u + ">"
	}
	if len(mentions) < 2 {
		return strings.Join(mentions, "")
	}
	return strings.Join(mentions[:len(mentions)-1], ", ") + " and " + mentions[len(mentions)-1]
}

// signInNoticeFor returns the thread's notice, created empty when there is
// none, and extends its lifetime.
func (a *Adapter) signInNoticeFor(slackChannel, threadID string) *signInNotice {
	key := slackThreadKey(slackChannel, threadID)
	now := time.Now()
	a.signInNoticesMu.Lock()
	defer a.signInNoticesMu.Unlock()
	if a.signInNotices == nil {
		a.signInNotices = make(map[store.Key]ttlEntry[*signInNotice])
	}
	sweepExpired(a.signInNotices, now)
	n := a.signInNotices[key].value
	if n == nil {
		n = &signInNotice{channel: slackChannel}
	}
	a.signInNotices[key] = ttlEntry[*signInNotice]{value: n, expires: now.Add(heldTTL)}
	return n
}

// ensureSignInNotice makes the thread's notice name slackUser among the people
// it waits for, and whether their card reached their DM (dmed): it posts the
// notice when the thread has none, and rewrites it when either changed. It is
// kept per thread rather than per prompt: the notice outlives any one prompt,
// and a second unlinked user joins the one notice instead of repeating it. A
// failed first post is returned, so the prompt is not posted into a thread
// that would not show it; a failed rewrite only costs the name.
func (a *Adapter) ensureSignInNotice(ctx context.Context, client *slackAPIClient, slackChannel, threadID, slackUser string, dmed bool) error {
	n := a.signInNoticeFor(slackChannel, threadID)
	n.mu.Lock()
	defer n.mu.Unlock()
	isUser := func(u string) bool { return u == slackUser }
	if n.ts != "" && slices.Contains(n.waiting, slackUser) && slices.Contains(n.noDM, slackUser) != dmed {
		return nil
	}
	waiting, noDM := slices.Clone(n.waiting), slices.Clone(n.noDM)
	n.waiting = append(slices.DeleteFunc(n.waiting, isUser), slackUser)
	n.noDM = slices.DeleteFunc(n.noDM, isUser)
	if !dmed {
		n.noDM = append(n.noDM, slackUser)
	}
	n.signedIn = slices.DeleteFunc(n.signedIn, isUser)
	text := n.text()
	if n.ts == "" {
		ts, err := client.postContextMessage(ctx, slackChannel, threadID, text)
		if err != nil {
			n.waiting, n.noDM = waiting, noDM
			return err
		}
		n.ts = ts
		return nil
	}
	if err := client.chatUpdate(ctx, slackChannel, n.ts, text, []any{contextBlock(text)}); err != nil {
		a.Logger.Warn("slack: rewrite sign-in notice failed", "thread", threadID, "user", slackUser, "error", err)
	}
	return nil
}

// noteSignedIn moves slackUser from waiting to signed in on the thread notices
// their prompts were posted under, and rewrites those notices. Only a channel
// prompt in a thread has a notice, and a notice names a user only once their
// prompt posted, so the user's anchors are the notices to look at: a linked
// user's turn, which drains no anchors, touches none.
func (a *Adapter) noteSignedIn(ctx context.Context, slackUser string, anchors []signInAnchor) {
	var notices []*signInNotice
	a.signInNoticesMu.Lock()
	for _, anchor := range anchors {
		if !anchor.ephemeral || anchor.threadID == "" {
			continue
		}
		if n := a.signInNotices[slackThreadKey(anchor.channel, anchor.threadID)].value; n != nil {
			notices = append(notices, n)
		}
	}
	a.signInNoticesMu.Unlock()
	client := a.apiClient()
	for _, n := range notices {
		n.mu.Lock()
		if n.ts != "" && slices.Contains(n.waiting, slackUser) {
			n.waiting = slices.DeleteFunc(n.waiting, func(u string) bool { return u == slackUser })
			n.noDM = slices.DeleteFunc(n.noDM, func(u string) bool { return u == slackUser })
			n.signedIn = append(n.signedIn, slackUser)
			text := n.text()
			if err := client.chatUpdate(ctx, n.channel, n.ts, text, []any{contextBlock(text)}); err != nil {
				a.Logger.Warn("slack: rewrite sign-in notice after link failed", "user", slackUser, "channel", n.channel, "error", err)
			}
		}
		n.mu.Unlock()
	}
}

// clearSignInReservation removes the (user, thread) throttle entry when no
// prompt message exists for it, so a failed post retries on the next parked
// message instead of suppressing the nudge for the full window. An entry with
// a posted anchor is left alone.
func (a *Adapter) clearSignInReservation(slackChannel, slackUser, threadID string) {
	key := userThreadKey(slackChannel, threadID, slackUser)
	a.signInPromptedMu.Lock()
	defer a.signInPromptedMu.Unlock()
	if entry, ok := a.signInPrompted[key]; ok && !entry.value.addressable() {
		delete(a.signInPrompted, key)
	}
}

// recordSignInAnchor stores the posted prompt's coordinates under the (user,
// thread) key. It also arms the nudge throttle (nudgedAt), so an explicit
// login prompt suppresses a redundant parked-message nudge in the same
// thread while its link is alive.
func (a *Adapter) recordSignInAnchor(slackChannel, slackUser, threadID string, anchor signInAnchor) {
	now := time.Now()
	key := userThreadKey(slackChannel, threadID, slackUser)
	anchor.nudgedAt = now
	a.signInPromptedMu.Lock()
	defer a.signInPromptedMu.Unlock()
	if a.signInPrompted == nil {
		a.signInPrompted = make(map[userThread]ttlEntry[signInAnchor])
	}
	sweepExpired(a.signInPrompted, now)
	a.signInPrompted[key] = ttlEntry[signInAnchor]{value: anchor, expires: now.Add(heldTTL)}
}

// recordSignInClick files a Sign in click's response_url under the (user,
// thread) anchor of the ephemeral prompt it came from, so the completed link
// can replace that prompt. The anchor keeps its lifetime and throttle. A click
// that finds no live ephemeral anchor for its prompt (a DM prompt, a drained or
// expired anchor, an older card the thread's anchor has moved on from, another
// process's prompt) is a no-op, and the completed link then posts its
// confirmation as a separate ephemeral.
func (a *Adapter) recordSignInClick(slackChannel, slackUser, value, responseURL string) {
	threadID, promptID, ok := decodeSignInValue(value)
	if !ok || slackUser == "" || responseURL == "" {
		return
	}
	key := userThreadKey(slackChannel, threadID, slackUser)
	a.signInPromptedMu.Lock()
	defer a.signInPromptedMu.Unlock()
	entry, ok := a.signInPrompted[key]
	if !ok || !entry.value.ephemeral || entry.value.promptID != promptID || !time.Now().Before(entry.expires) {
		return
	}
	entry.value.responseURL = responseURL
	a.signInPrompted[key] = entry
}

// takeSignInAnchors returns and clears the user's sign-in prompt entries and
// DM cards, keeping only anchors that are still addressable (posted
// successfully and unexpired). Draining doubles as the throttle reset, so
// becoming unlinked again (e.g. logout) prompts anew.
func (a *Adapter) takeSignInAnchors(slackUser string) []signInAnchor {
	now := time.Now()
	a.signInPromptedMu.Lock()
	defer a.signInPromptedMu.Unlock()
	var anchors []signInAnchor
	for _, entries := range []map[userThread]ttlEntry[signInAnchor]{a.signInPrompted, a.signInDMs} {
		for key, entry := range entries {
			if key.User != slackUser {
				continue
			}
			delete(entries, key)
			if entry.value.addressable() && now.Before(entry.expires) {
				anchor := entry.value
				anchor.threadID = key.Thread.ThreadID
				anchor.originChannel = key.Thread.ChannelID
				anchors = append(anchors, anchor)
			}
		}
	}
	return anchors
}

// updateSignInAnchors confirms the completed account link on every surface that
// prompted the user. A DM prompt is rewritten in place, which folds the
// confirmation into the message the user is already looking at and drops the
// URL button. A channel prompt is ephemeral and has no ts: it is replaced
// through the response_url of its Sign in click when that click reached this
// process, else the confirmation is a fresh ephemeral to the same user. Either
// way the public thread notice stops naming them as waiting (noteSignedIn); it
// keeps waiting for anyone else. The identity the user signed in as is
// confirmed on the private browser success page, not here, so neither form carries an
// email. The text is the same fixed phrase for every anchor, so all paths (the
// link callback and the convergence re-checks) are interchangeable; what
// happens to a parked message is signalled by the replay itself, not by this
// confirmation.
func (a *Adapter) updateSignInAnchors(ctx context.Context, slackUser string) {
	anchors := a.takeSignInAnchors(slackUser)
	if len(anchors) == 0 {
		return
	}
	a.noteSignedIn(ctx, slackUser, anchors)
	client := a.apiClient()
	for _, anchor := range anchors {
		if anchor.ts == "" {
			// The click's response_url replaces the prompt, so its button goes
			// and no second ephemeral is posted.
			if anchor.responseURL != "" {
				err := respondURL(ctx, anchor.responseURL, anchor.threadID, signedInNotice)
				if err == nil {
					continue
				}
				a.Logger.Warn("slack: replace sign-in prompt after link failed", "user", slackUser, "channel", anchor.channel, "error", err)
			}
			// A failed confirmation is not re-recorded: the anchor exists to
			// address a message, and an ephemeral has none. The user is
			// already linked, so the worst a retry would buy back is the
			// wording; the next turn simply runs.
			if err := client.postEphemeralText(ctx, anchor.channel, slackUser, anchor.threadID, signedInNotice); err != nil {
				a.Logger.Warn("slack: confirm sign-in to user failed", "user", slackUser, "channel", anchor.channel, "error", err)
			}
			continue
		}
		if err := client.chatUpdateMarkdown(ctx, anchor.channel, anchor.ts, signedInNotice); err != nil {
			a.Logger.Warn("slack: update sign-in prompt after link failed", "user", slackUser, "channel", anchor.channel, "ts", anchor.ts, "error", err)
			// The anchor was drained before the update; without it the thread
			// would keep a live sign-in button for a linked user forever.
			// Re-recording lets the next convergence pass retry the rewrite.
			if anchor.dm {
				a.recordSignInDM(anchor.originChannel, slackUser, anchor.threadID, signInAnchor{channel: anchor.channel, ts: anchor.ts, dm: true})
				continue
			}
			a.recordSignInAnchor(anchor.originChannel, slackUser, anchor.threadID, signInAnchor{channel: anchor.channel, ts: anchor.ts})
		}
	}
}

// shouldPostSignInNudge reports whether a fresh sign-in prompt may post now
// for a (user, thread) whose throttle entry is entry (exists=false when none
// is recorded). The throttle re-arms on signInNudgeTTL, the link URL's state
// lifetime, not on the entry's own heldTTL expiry: the entry outlives the
// link by design (it doubles as the rewrite anchor), and suppressing the nudge
// for that long would leave the user parked behind a dead button. A channel
// prompt is ephemeral, gone from a client that was closed when it went out, so
// a later message re-issues it after signInReissueAfter; a DM prompt is a
// message that stays.
func shouldPostSignInNudge(entry ttlEntry[signInAnchor], exists bool, now time.Time) bool {
	if !exists || now.After(entry.expires) {
		return true
	}
	since := now.Sub(entry.value.nudgedAt)
	return since >= signInNudgeTTL || entry.value.ephemeral && since >= signInReissueAfter
}

// maybePostSignIn posts the sign-in prompt unless one with a live link was
// already posted for this (user, thread) (see shouldPostSignInNudge), so a
// burst of parked messages nudges once instead of once per message; a later
// message in a channel thread re-issues the ephemeral all the same. The
// explicit login command bypasses it (postSignIn directly); a completed link
// drains the window (takeSignInAnchors) so a logout re-prompts. The entry is
// reserved (with no anchor yet) before posting so concurrent parks nudge once;
// postSignIn overwrites it with the posted message's coordinates. When a
// re-nudge replaces a prompt whose link expired, the old prompt is rewritten
// (best-effort) so its dead button cannot be mistaken for the live one.
func (a *Adapter) maybePostSignIn(ctx context.Context, slackChannel, threadID, slackUser string, trigger signInTrigger) {
	now := time.Now()
	key := userThreadKey(slackChannel, threadID, slackUser)
	a.signInPromptedMu.Lock()
	entry, prompted := a.signInPrompted[key]
	if !shouldPostSignInNudge(entry, prompted, now) {
		a.signInPromptedMu.Unlock()
		return
	}
	var expired signInAnchor
	if prompted && now.Before(entry.expires) && now.Sub(entry.value.nudgedAt) >= signInNudgeTTL {
		expired = entry.value
	}
	if a.signInPrompted == nil {
		a.signInPrompted = make(map[userThread]ttlEntry[signInAnchor])
	}
	sweepExpired(a.signInPrompted, now)
	a.signInPrompted[key] = ttlEntry[signInAnchor]{value: signInAnchor{nudgedAt: now}, expires: now.Add(heldTTL)}
	a.signInPromptedMu.Unlock()
	// A DM prompt is rewritten so its dead button cannot be mistaken for the
	// live one. An ephemeral cannot be rewritten, so the fresh prompt carries
	// that warning itself.
	if expired.ts != "" {
		if err := a.apiClient().chatUpdateMarkdown(ctx, expired.channel, expired.ts, signInLinkExpiredNote); err != nil {
			a.Logger.Warn("slack: rewrite expired sign-in prompt failed", "user", slackUser, "thread", threadID, "error", err)
		}
	}
	a.postSignIn(ctx, slackChannel, threadID, slackUser, expired.ephemeral, trigger)
}

// postAccessPrompt asks the thread initiator (ephemerally) to approve a newcomer
// who wants to instruct the agent, and acks the newcomer (ephemerally) that
// their message is held pending that approval. Both posts are best-effort.
func (a *Adapter) postAccessPrompt(ctx context.Context, slackChannel, threadID, initiator, newcomer string) {
	client := a.apiClient()
	if err := client.postAccessConsentPrompt(ctx, slackChannel, threadID, initiator, newcomer); err != nil {
		a.Logger.Warn("slack: post access prompt failed", "initiator", initiator, "newcomer", newcomer, "error", err)
	}
	const ack = "Your message is waiting for the thread owner to allow you to instruct the agent here."
	if err := client.postEphemeralText(ctx, slackChannel, newcomer, threadID, ack); err != nil {
		a.Logger.Warn("slack: post access waiting-ack failed", "newcomer", newcomer, "error", err)
	}
}

// accessPolicy returns the adapter's AccessPolicy over the thread's row.
func (a *Adapter) accessPolicy() AccessPolicy {
	return &recordAccess{rec: a.gw, channel: ChannelName}
}

// noticeThreadClosed tells the author of an un-mentioned reply that the
// thread's conversation ended after lifetime, so the silence does not read as
// an outage. Ephemeral and unrecorded — every reply in a closed thread gets
// it, which costs no write and no noise in the thread. Best-effort. Slack
// history is never read; the caller has already read the row (threadGate).
func (a *Adapter) noticeThreadClosed(ctx context.Context, slackChannel, threadID, userID string, lifetime time.Duration) {
	if userID == "" {
		return
	}
	a.Logger.Info("slack: reply in a closed thread", "record", "thread_closed",
		"channel_id", slackChannel, "thread", threadID, "user", userID)
	if err := a.apiClient().postEphemeralText(ctx, slackChannel, userID, threadID, threadClosedNotice(lifetime, a.slashCommand())); err != nil {
		a.Logger.Warn("slack: post thread-closed notice failed", "thread", threadID, "error", err)
	}
}

// mentionsBot reports whether text @-mentions this bot. Slack writes a mention
// as the bot's own user ID in a "<@U…>" token (older clients add "|label"),
// which mentionRe reads; the ID is cached, so this costs no Slack call after
// the first. False when the ID could not be resolved — the caller then treats
// the message as un-mentioned, which is what it looks like.
func (a *Adapter) mentionsBot(ctx context.Context, text string) bool {
	id := a.botID(ctx)
	if id == "" {
		return false
	}
	for _, m := range mentionRe.FindAllStringSubmatch(text, -1) {
		if m[1] == id {
			return true
		}
	}
	return false
}

// addressesOtherUser reports whether text opens with a mention of a user who is
// not this bot and mentions the bot nowhere. When the bot's ID could not be
// resolved, a message opening with the bot's own mention reads as addressed to
// someone else too; its app_mention twin still routes it.
func (a *Adapter) addressesOtherUser(ctx context.Context, text string) bool {
	m := mentionRe.FindStringSubmatchIndex(strings.TrimSpace(text))
	if m == nil || m[0] != 0 {
		return false
	}
	return !a.mentionsBot(ctx, text)
}

// threadGate reads the thread's row once and reports what the inactive-thread
// gate needs of it: whether the bot has a conversation in threadID — an agent
// the picker bound to it, or a pending input-required task — and whether that
// conversation is muted, and, when it has not, whether the
// row is still there with its conversation ended, and the lifetime it ended
// after. One read serves all three: this runs for every thread reply in every
// served channel, which under channelMode "all" is the most frequent message
// the gateway sees.
func (a *Adapter) threadGate(ctx context.Context, channelID, threadID string) (active, muted, closed bool, lifetime time.Duration, err error) {
	st, err := a.gw.ThreadState(ctx, ChannelName, channelID, threadID)
	if err != nil {
		a.Logger.Warn("slack: read thread state failed", "thread", threadID, "error", err)
		return false, false, false, 0, err
	}
	// A conversation is a bound agent, not an initiator: a command word (`@bot
	// usage`, a stop) or a shortcut whose echo failed claims a thread for its
	// person without opening one, and a reply in such a thread is nobody's to
	// answer — dispatch would otherwise answer every one with the help.
	if st.Found && st.Entry.AgentRef != "" {
		return true, st.Entry.MutedAt != "", false, 0, nil
	}
	if st.Found && a.heldOf(threadID, st.Entry.Held).interrupted(time.Now()) != nil {
		return true, false, false, 0, nil
	}
	return false, false, st.Closed, st.Lifetime, nil
}

// parkUntilAllowed appends a newcomer's message to their parked queue for the
// thread while the initiator is asked to approve them. Bounded per (thread,
// user) by maxParkedMessages (oldest dropped past the cap). first is true when
// this is the first parked request for the (thread, user), so the caller posts
// the consent prompt once rather than on every parked message (e.g. a burst
// replayed after sign-in); dropped is true when the cap evicted a message, so
// the caller can surface the loss.
func (a *Adapter) parkUntilAllowed(threadID, userID string, req *pendingAccessReq) (first, dropped bool) {
	slackChannel := req.slackChannel
	a.pendingAccessMu.Lock()
	defer a.pendingAccessMu.Unlock()
	if a.pendingAccess == nil {
		a.pendingAccess = make(map[store.Key]map[string][]*pendingAccessReq)
	}
	byUser := a.pendingAccess[slackThreadKey(slackChannel, threadID)]
	if byUser == nil {
		byUser = make(map[string][]*pendingAccessReq)
		a.pendingAccess[slackThreadKey(slackChannel, threadID)] = byUser
	}
	existed := len(byUser[userID]) > 0
	req.storedAt = time.Now()
	queue := append(byUser[userID], req)
	if len(queue) > maxParkedMessages {
		queue = queue[len(queue)-maxParkedMessages:]
		dropped = true
	}
	byUser[userID] = queue
	for thread, users := range a.pendingAccess {
		for user, q := range users {
			kept := q[:0]
			for _, r := range q {
				if time.Since(r.storedAt) <= heldTTL {
					kept = append(kept, r)
				}
			}
			if len(kept) == 0 {
				delete(users, user)
			} else {
				users[user] = kept
			}
		}
		if len(users) == 0 {
			delete(a.pendingAccess, thread)
		}
	}
	a.persistHeld(req.slackChannel, threadID)
	return !existed, dropped
}

// takePendingAccess atomically retrieves and removes a user's parked messages
// for the thread, in arrival order. Entries past heldTTL are dropped.
func (a *Adapter) takePendingAccess(slackChannel string, threadID, userID string) []*pendingAccessReq {
	a.pendingAccessMu.Lock()
	defer a.pendingAccessMu.Unlock()
	byUser := a.pendingAccess[slackThreadKey(slackChannel, threadID)]
	if byUser == nil {
		return nil
	}
	queue := byUser[userID]
	delete(byUser, userID)
	if len(byUser) == 0 {
		delete(a.pendingAccess, slackThreadKey(slackChannel, threadID))
	}
	if len(queue) > 0 {
		a.persistHeld(queue[0].slackChannel, threadID)
	}
	fresh := queue[:0]
	for _, r := range queue {
		if time.Since(r.storedAt) <= heldTTL {
			fresh = append(fresh, r)
		}
	}
	return fresh
}

// parkPendingLogin appends a message to the user's parked queue for its thread
// so it can be replayed once the link completes. Bounded per thread by
// maxParkedMessages (oldest dropped past the cap); dropped reports an
// eviction so the caller can surface the loss. Abandoned entries are swept
// opportunistically.
func (a *Adapter) parkPendingLogin(slackUser string, req *pendingLoginReq) (dropped bool) {
	a.pendingLoginMu.Lock()
	defer a.pendingLoginMu.Unlock()
	if a.pendingLogin == nil {
		a.pendingLogin = make(map[string]map[store.Key][]*pendingLoginReq)
	}
	byThread := a.pendingLogin[slackUser]
	if byThread == nil {
		byThread = make(map[store.Key][]*pendingLoginReq)
		a.pendingLogin[slackUser] = byThread
	}
	req.storedAt = time.Now()
	queue := append(byThread[slackThreadKey(req.slackChannel, req.msg.ThreadID)], req)
	if len(queue) > maxParkedMessages {
		queue = queue[len(queue)-maxParkedMessages:]
		dropped = true
	}
	byThread[slackThreadKey(req.slackChannel, req.msg.ThreadID)] = queue
	for user, threads := range a.pendingLogin {
		for thread, q := range threads {
			kept := q[:0]
			for _, r := range q {
				if time.Since(r.storedAt) <= heldTTL {
					kept = append(kept, r)
				}
			}
			if len(kept) == 0 {
				delete(threads, thread)
			} else {
				threads[thread] = kept
			}
		}
		if len(threads) == 0 {
			delete(a.pendingLogin, user)
		}
	}
	a.persistHeld(req.slackChannel, req.msg.ThreadID)
	return dropped
}

// notifyParkedDrop tells a user (ephemerally, once per (user, thread) per
// window) that parked messages past the cap were dropped, so they know to
// resend rather than assuming everything was held. Best-effort.
func (a *Adapter) notifyParkedDrop(ctx context.Context, slackChannel, threadID, slackUser string) {
	key := userThreadKey(slackChannel, threadID, slackUser)
	if !markOnce(&a.parkedDropNoticedMu, &a.parkedDropNoticed, key, parkedDropNoticeTTL) {
		return
	}
	text := fmt.Sprintf(parkedDropNotice, maxParkedMessages)
	if err := a.apiClient().postEphemeralText(ctx, slackChannel, slackUser, threadID, text); err != nil {
		a.Logger.Warn("slack: post parked-drop notice failed", "user", slackUser, "thread", threadID, "error", err)
	}
}

// parkUntilLinked parks msg for replay after sign-in and posts the (throttled)
// sign-in prompt. The TokenFor miss that brought the caller here and the park
// are not atomic: a link callback firing in between would find nothing to
// drain and leave the parked message stranded until the TTL sweep. Re-checking
// after the park closes that window; when the user turns out to be linked the
// queue is drained immediately through the normal replay path instead of
// prompting.
func (a *Adapter) parkUntilLinked(ctx context.Context, msg channels.InboundMessage, slackChannel, slackUser string) {
	if a.parkPendingLogin(slackUser, &pendingLoginReq{msg: msg, slackChannel: slackChannel}) {
		a.notifyParkedDrop(ctx, slackChannel, msg.ThreadID, slackUser)
	}
	if _, err := a.OBO.TokenFor(ctx, slackUser); err == nil {
		a.OnUserLinked(ctx, slackUser, "")
		return
	}
	// A bare "login" is parked too, but the completed link drops it rather than
	// replaying it (OnUserLinked), so its card must not promise a replay.
	trigger := signInForMessage
	if isBareAuthUtterance(msg.Text) {
		trigger = signInForLogin
	}
	a.maybePostSignIn(ctx, slackChannel, msg.ThreadID, slackUser, trigger)
}

// takePendingLogin atomically retrieves and removes a user's parked messages,
// grouped by thread and kept in arrival order within each thread. Entries past
// heldTTL are dropped, so an abandoned sign-in completed a day later does
// not replay stale questions.
func (a *Adapter) takePendingLogin(slackUser string) map[store.Key][]*pendingLoginReq {
	a.pendingLoginMu.Lock()
	defer a.pendingLoginMu.Unlock()
	byThread := a.pendingLogin[slackUser]
	delete(a.pendingLogin, slackUser)
	for thread, queue := range byThread {
		if len(queue) > 0 {
			a.persistHeld(thread.ChannelID, thread.ThreadID)
		}
		kept := queue[:0]
		for _, r := range queue {
			if time.Since(r.storedAt) <= heldTTL {
				kept = append(kept, r)
			}
		}
		if len(kept) == 0 {
			delete(byThread, thread)
		} else {
			byThread[thread] = kept
		}
	}
	if len(byThread) == 0 {
		return nil
	}
	return byThread
}

// OnUserLinked rewrites the sign-in prompt message(s) into a confirmation and
// replays the messages the user sent before signing in, once their muster
// identity is linked. Registered as the musterlink OnLinked hook, whose contract
// is that it must not block: HandleCallback renders the "signed in, close this
// tab" page only after it returns. So both the prompt rewrite and the replay
// are dispatched on their own goroutines and this returns promptly. Each thread's
// queue is replayed in order on its own goroutine (dispatch serializes per
// thread, so ordering only holds within a sequential drain); threads replay
// concurrently.
//
// The background work runs on the adapter lifecycle context, not the OAuth
// callback context: the callback context is request-scoped, so a shutdown would
// not cancel work dispatched from it, whereas the lifecycle context (via
// background) is cancelled and joined by Stop.
func (a *Adapter) OnUserLinked(_ context.Context, slackUser, _ string) {
	queues := a.takePendingLogin(slackUser)
	// updateSignInAnchors does blocking chat.update round-trips; running them
	// inline would delay the sign-in success page. Ordering against replay is
	// immaterial: the prompt and the agent's thread reply are independent
	// messages.
	a.background(func(ctx context.Context) { a.updateSignInAnchors(ctx, slackUser) })
	a.background(func(ctx context.Context) { a.offerAuthorizeAfterSignIn(ctx, slackUser) })
	for _, queue := range queues {
		a.background(func(ctx context.Context) {
			for _, req := range queue {
				// A bare "login"-style message asked for the sign-in that just
				// completed; replaying it would send a stale request to the agent.
				if isBareAuthUtterance(req.msg.Text) {
					a.Logger.Debug("slack: dropping parked sign-in request, link satisfied it",
						"user", slackUser, "thread", req.msg.ThreadID)
					continue
				}
				if err := a.replayDispatch(ctx, req.msg, req.slackChannel); err != nil && !errors.Is(err, context.Canceled) {
					a.Logger.Log(ctx, failureLogLevel(err), "slack: replay after sign-in failed", "user", slackUser, "thread", req.msg.ThreadID, "failure_class", channels.ClassifyFailure(err), "error", err)
					a.postReplayFailureNote(ctx, req.slackChannel, req.msg.ThreadID, err)
				}
			}
		})
	}
}

// authUtterances are messages that are nothing but a request to sign in. A
// parked one is satisfied by the link completing, so it is dropped at replay
// instead of confusing the agent with a stale "login". The slash spelling is
// in the set although no slash command is served any more: a signed-out person
// who types it means the same thing, and replaying it to the agent would be
// noise. Signed in, it is text like any other and reaches the agent.
var authUtterances = map[string]struct{}{
	cmdLogin:       {},
	"log in":       {},
	"sign in":      {},
	"signin":       {},
	"connect":      {},
	"/" + cmdLogin: {},
}

// isBareAuthUtterance reports whether text, mention-stripped and normalized,
// exactly matches an auth utterance (optionally with trailing punctuation).
// Never a substring match: "login to grafana is broken" must replay.
func isBareAuthUtterance(text string) bool {
	normalized := strings.ToLower(strings.TrimSpace(StripMention(text)))
	normalized = strings.TrimSpace(strings.TrimRight(normalized, ".!?"))
	_, ok := authUtterances[normalized]
	return ok
}

// handleMemberJoined posts the one-time channel intro when the bot itself is
// added to a served channel. Only the bot's own join (user == bot ID) triggers
// the intro.
func (a *Adapter) handleMemberJoined(ctx context.Context, inner slackInnerEvent) {
	if a.staleEvent(inner) {
		return
	}
	if inner.User != "" && inner.User == a.botID(ctx) && a.channelServed(inner.Channel) {
		a.postChannelIntro(ctx, inner.Channel)
	}
}

// handleHomeOpened reacts to the assistant Messages tab being opened (see the
// event constants for the Agent-view lifecycle): greet when DMs are served,
// point at channels when DMs redirect, stay silent when DMs are ignored.
func (a *Adapter) handleHomeOpened(ctx context.Context, inner slackInnerEvent) {
	if a.staleEvent(inner) || inner.Tab != tabMessages || inner.User == "" || inner.Channel == "" {
		return
	}
	switch a.dmMode() {
	case DMModeServe:
		a.greetAssistantUser(inner.User, inner.Channel)
	case DMModeRedirect:
		a.postDMRedirect(ctx, inner.Channel)
	}
}

// handleContextChanged consumes an assistant context change. Log-only: the
// event body carries no user, so the context cannot be attributed to a
// conversation; the per-turn context arrives on message.im instead.
func (a *Adapter) handleContextChanged(inner slackInnerEvent) {
	entity := inner.contextEntity()
	a.Logger.Debug("slack: assistant context changed", "entity_type", entity.Type, "entity", entity.Value)
}

// handleSessionStopped reacts to the user pressing the stop button Slack
// renders on the native working indicator. It is the stop command by another
// route, so it takes the same path: the same per-thread access rule, then
// cancel the thread's in-flight turn and confirm the interruption in the
// thread. The confirmation names the presser, which a stop's does not need to:
// a press leaves no message of its own, so without the name the thread would
// show a turn stopping with no record of who stopped it.
//
// The refusal is ephemeral, unlike a stop's: the presser typed nothing visible,
// so a reply in the thread would be an answer to a question nobody there saw
// being asked. A refused press sends no status — the session stays in
// processing because the turn really is still running, which is correct.
//
// Slack never moves the session out of processing on its own. A press that
// cancels a turn gets the idle status from that turn's own exit path, but a
// press that finds nothing running (a stale indicator, a press racing the
// turn's last exit) has no exit path left to ride, so it sends the idle status
// here — otherwise the indicator spins on for up to an hour.
//
// A thread waiting on an approval prompt is the one case that takes neither
// branch. A stop answers such a thread by falling through to dispatch, which
// rejects the paused task; the button does not, because it cannot normally
// reach a paused thread at all — Slack draws the button only while the session
// is processing, and a paused thread is suspended (#249) or active. The one way
// in is a race: the turn pauses as the press lands, so run() has already
// released the slot and stopThread reports nothing to stop. Writing active
// there would erase the suspended state the exit path just wrote and tell the
// user the thread is idle while a tool call waits on their answer. So a pending
// task means: touch nothing. The prompt is still on screen, and the user
// answers it or types a stop, which does have the reject path.
//
// Stale-event dropping deliberately does not apply: a press older than this
// process is exactly the stranded indicator this handler exists to clear.
func (a *Adapter) handleSessionStopped(ctx context.Context, inner slackInnerEvent) {
	if inner.Channel == "" || inner.ThreadTS == "" {
		a.Logger.Debug("slack: agent session stopped without a channel and thread",
			"channel", inner.Channel, "thread", inner.ThreadTS)
		return
	}
	a.Logger.Debug("slack: agent session stopped", "channel", inner.Channel, "thread", inner.ThreadTS,
		"user", inner.User, "streaming_message_ts", inner.StreamingMessageTS)
	// Same first-sight rule a stop uses: the first caller of any interaction
	// becomes the thread's initiator, and only they (or someone they let in)
	// may interrupt the agent there.
	access := a.accessPolicy()
	initiator := access.SetInitiator(ctx, inner.Channel, inner.ThreadTS, inner.User)
	if !access.Allowed(ctx, inner.Channel, inner.ThreadTS, inner.User) {
		a.Logger.Debug("slack: stop button press refused, presser not permitted in this thread",
			"channel", inner.Channel, "thread", inner.ThreadTS, "user", inner.User)
		if err := a.apiClient().postEphemeralText(ctx, inner.Channel, inner.User, inner.ThreadTS, notPermittedNotice); err != nil {
			a.Logger.Warn("slack: post stop-button refusal failed", "error", err)
		}
		return
	}
	if !a.stopThread(ctx, inner.Channel, inner.ThreadTS) {
		if a.hasInterruptedTask(ctx, inner.Channel, inner.ThreadTS) {
			a.Logger.Debug("slack: stop button pressed on a thread waiting on a prompt, leaving its status alone",
				"channel", inner.Channel, "thread", inner.ThreadTS, "user", inner.User)
			return
		}
		a.Logger.Debug("slack: stop button pressed with nothing running, clearing the indicator",
			"channel", inner.Channel, "thread", inner.ThreadTS, "user", inner.User)
		a.setSessionStatus(ctx, inner.Channel, inner.ThreadTS, sessionActive, initiator)
		return
	}
	notice := fmt.Sprintf(stopStoppedByNotice, inner.User)
	if _, err := a.apiClient().postNote(ctx, inner.Channel, notice, inner.ThreadTS); err != nil {
		a.Logger.Warn("slack: post stop-button notice failed", "error", err)
	}
}

// setSessionStatus drives a thread's agent session status from outside a turn,
// where no batchedWriter exists to own it. It borrows a writer that will never
// write so the downgrade latch, the idle retry and the log lines stay in one
// place — the status call needs nothing of a writer but its channel and thread.
//
// initiator is the thread's owner, which this call names should it be the one
// that creates the session; a caller that does not hold one already passes ""
// rather than spend a store read on it.
func (a *Adapter) setSessionStatus(ctx context.Context, channel, threadTS string, status sessionStatus, initiator string) {
	w := newBatchedWriterWithClient(a.apiClient(), channel, threadTS, a.Logger)
	w.adapter = a
	w.sessionInitiator, w.statusOnly = initiator, true
	w.setSessionStatus(ctx, status)
}

// prepareInbound separates work required before acknowledgement from callbacks.
// A preparation error leaves the delivery retryable.
func (a *Adapter) prepareInbound(ctx context.Context, inner slackInnerEvent, eventID string, dedup *inboundDedup) (func(context.Context), error) {
	duplicate, err := dedup.reserve(ctx, eventID)
	if err != nil {
		return nil, err
	}
	if duplicate {
		a.Logger.Info("slack: dropping duplicate event delivery", "event_id", eventID)
		return nil, nil
	}
	switch inner.Type {
	case evtMemberJoined:
		return func(ctx context.Context) { a.handleMemberJoined(ctx, inner) }, nil
	case evtAppHomeOpened:
		return func(ctx context.Context) { a.handleHomeOpened(ctx, inner) }, nil
	case evtAppContextChanged:
		a.handleContextChanged(inner)
		return nil, nil
	case evtAgentSessionStopped:
		return func(ctx context.Context) { a.handleSessionStopped(ctx, inner) }, nil
	}
	a.Logger.Debug("slack: inbound event", "type", inner.Type, "channel", inner.Channel,
		"ts", inner.TS, "thread_ts", inner.ThreadTS, "user", inner.User,
		"subtype", inner.SubType, "from_bot", inner.BotID != "")
	if !a.acceptEvent(inner) {
		return nil, nil
	}
	// A reply under a decision is an answer, and one under a conversation a
	// message to its agent, in a DM or a channel, served or not: the decision
	// or the conversation went there on purpose.
	if answer, ok, err := a.answerDecisionReply(ctx, inner, dedup); ok || err != nil {
		return answer, err
	}
	if inner.isDM() {
		switch a.dmMode() {
		case DMModeRedirect:
			// Bot messages and non-message subtypes are skipped (no reply
			// loop); a file_share is a human message, so an image-only DM
			// still gets the redirect instead of silence.
			if inner.BotID == "" && routableSubtype(inner.SubType) {
				return func(ctx context.Context) { a.postDMRedirect(ctx, inner.Channel) }, nil
			}
			return nil, nil
		case DMModeIgnore:
			return nil, nil
		}
	} else if !a.channelServed(inner.Channel) {
		// A deliberate mention in an unserved channel gets one ephemeral
		// notice so the silence does not read as an outage; everything else
		// is dropped.
		if inner.Type == evtAppMention && inner.BotID == "" && inner.User != "" {
			return func(ctx context.Context) { a.postChannelNotServed(ctx, inner.Channel, inner.User) }, nil
		}
		return nil, nil
	}
	threadReplyOnly := inner.threadReplyOnly()
	msg, ok := inner.toInboundMessage(threadReplyOnly)
	if !ok {
		a.Logger.Debug("slack: event not routable as a message", "type", inner.Type,
			"channel", inner.Channel, "ts", inner.TS, "thread_reply_only", threadReplyOnly)
		return nil, nil
	}
	// The inactive-thread gate runs before the dedup claim: a mention in a
	// thread arrives as both a message and an app_mention event, and when the
	// message copy lands first, having it claim the dedup slot on its way to
	// being gate-dropped would discard the app_mention copy as a duplicate.
	// Dropped silently: a thread with no conversation is one the bot never
	// joined (a served channel's unrelated threads must not be pinged), one a
	// command word claimed for its person without opening one, or one the
	// store has forgotten entirely, and nothing durable tells them apart. A
	// thread whose row is still there but whose conversation ended after the
	// lifetime is the one case that is known, and its author is told. A
	// mention passes either way, and dispatch answers it with the help, which
	// says how a conversation starts.
	if threadReplyOnly {
		// A reply that opens by mentioning someone else talks to that person,
		// not to the agent, even in the agent's own thread. A mention of the
		// bot anywhere in it still addresses the bot.
		if a.addressesOtherUser(ctx, inner.Text) {
			a.Logger.Debug("slack: reply addressed to another user ignored", "channel", inner.Channel, "thread", msg.ThreadID)
			return nil, nil
		}
		active, muted, closed, lifetime, err := a.threadGate(ctx, inner.Channel, msg.ThreadID)
		if err != nil {
			return nil, err
		}
		if !active {
			a.Logger.Debug("slack: reply in inactive thread ignored", "channel", inner.Channel, "thread", msg.ThreadID)
			// A mention is not told the conversation ended: its app_mention
			// twin gets the help, which says how to start a new one, so the
			// notice would answer the same message twice. Which twin lands
			// first is a race, so the message copy has to recognise the
			// mention itself.
			if closed && !a.mentionsBot(ctx, inner.Text) {
				return func(ctx context.Context) {
					a.noticeThreadClosed(ctx, inner.Channel, msg.ThreadID, inner.User, lifetime)
				}, nil
			}
			return nil, nil
		}
		// A muted thread is the people's: a reply that does not mention the bot
		// is dropped before the access check and the dedup claim, so it starts
		// no turn, parks nothing and asks nobody for consent. A mention passes
		// (its message twin must not take the app_mention twin's dedup slot,
		// as above), and so does a mute command, so a repeat or a stranger's is
		// answered; the word as a caption is no command and is dropped with
		// the rest.
		if muted && !a.mentionsBot(ctx, inner.Text) && !a.isMuteCommand(ctx, msg) {
			a.Logger.Debug("slack: reply in muted thread ignored", "channel", inner.Channel, "thread", msg.ThreadID)
			return nil, nil
		}
	}
	duplicate, err = dedup.reserve(ctx, messageDedupKey(inner.Channel, msg.MessageID))
	if err != nil {
		return nil, err
	}
	if duplicate {
		a.Logger.Info("slack: dropping duplicate message delivery", "channel", inner.Channel, "ts", msg.MessageID)
		return nil, nil
	}
	// A message that is one of the gateway's command words alone is that
	// command: usage, help, login, logout, agents, mute (bareCommands). There is no
	// slash form of any of them: Slack's composer keeps a message that starts
	// with "/" for its own commands, so such a message reached the bot only
	// after a mention, and anything it carries now goes to the agent like any
	// other text. A command runs at once, not behind the thread's turn; one
	// that leaves the message to the agent (a stop or a mute beside an open
	// approval) queues it then. bareCommandFor names the messages that keep
	// the word instead.
	if bare := a.bareCommandFor(ctx, msg); bare != nil {
		bare.Root = msg.MessageID == msg.ThreadID
		bare.TS = msg.MessageID
		return func(ctx context.Context) {
			if bare.Name == cmdAgents {
				// The listing reads the agent catalogue at the kagent controller,
				// which serves it to a human identity, so it runs as the caller.
				a.listAgents(a.withCallerToken(ctx, msg.SenderID), msg, inner.Channel)
				return
			}
			if a.handleCommand(ctx, bare, msg.SenderID, inner.Channel, msg.ThreadID) {
				a.Logger.Debug("slack: command consumed", "command", bare.Name, "channel", inner.Channel, "thread", msg.ThreadID)
				return
			}
			a.queueMessage(ctx, msg, inner.Channel, eventID)
		}, nil
	}
	// A bare "stop" while a turn runs means a stop; an idle thread still hands
	// the word to the agent, or to a paused prompt as a deny.
	if isBareStop(msg.Text) && (a.turnRunning(inner.Channel, msg.ThreadID) || a.lockedElsewhere(ctx, inner.Channel, msg.ThreadID)) {
		return func(ctx context.Context) {
			if a.handleCommand(ctx, &command{Name: cmdStop}, msg.SenderID, inner.Channel, msg.ThreadID) {
				a.Logger.Debug("slack: bare stop consumed as the stop command", "channel", inner.Channel, "thread", msg.ThreadID)
				return
			}
			a.queueMessage(ctx, msg, inner.Channel, eventID)
		}, nil
	}
	return a.prepareQueued(ctx, msg, inner.Channel, eventID)
}

// postDispatchFailureNote posts the failure note of a turn that died with
// cause before its stream started (the agent lookup or the send failed).
// Errors inside a running stream are surfaced by streamResponse; without this
// note a pre-stream failure is invisible to the thread. The controller refuses
// an oversize request here, on the stream's first read. On the replay path the
// caller posts the more specific postReplayFailureNote, except for an oversize
// refusal: sending a parked message again would fail the same way, so the
// oversize note goes out here and the caller stays silent. Best-effort, and
// silent on shutdown (a canceled context means nobody is waiting for it).
func (a *Adapter) postDispatchFailureNote(ctx context.Context, slackChannel, threadID string, attachments []channels.Attachment, cause error) {
	if ctx.Err() != nil || (isReplayContext(ctx) && !errors.Is(cause, pkga2a.ErrPayloadTooLarge)) {
		return
	}
	if _, err := a.apiClient().postNote(ctx, slackChannel, noteBeforeAnswer(cause, attachments), threadID); err != nil {
		a.Logger.Warn("slack: post dispatch failure note failed", "thread", threadID, "error", err)
	}
}

// postReplayFailureNote tells the thread a parked message could not be
// replayed, so a sign-in or access grant that just promised action does not
// end in silence. An oversize refusal already has its note from dispatch, and
// "send it again" would fail the same way. A failure that names its own cause
// (causeNote: an agent the person may not use, a Session that cannot be
// shared with them, a Session start refused with a reason or for a cause
// agent-manager names, the request id of a deleted Session) gets the note of
// a live turn. Best-effort: a post failure is only logged.
func (a *Adapter) postReplayFailureNote(ctx context.Context, slackChannel, threadID string, cause error) {
	if errors.Is(cause, pkga2a.ErrPayloadTooLarge) {
		return
	}
	text := "Your message could not be picked up again. Send it again."
	if note, ok := causeNote(cause); ok {
		text = note
	}
	if _, err := a.apiClient().postNote(ctx, slackChannel, text, threadID); err != nil {
		a.Logger.Warn("slack: post replay failure note failed", "thread", threadID, "error", err)
	}
}

// errThreadBusy reports a turn rejected because another turn holds the
// thread's slot, so the caller chooses between notifying the user and
// requeueing the message.
var errThreadBusy = errors.New("slack: thread busy")

var errInputMoved = errors.New("slack: input moved within thread state")

// replayContextKey marks a dispatch reached through replayDispatch, so the
// pre-stream failure note is left to the replay caller's postReplayFailureNote
// rather than doubled by dispatch's own postDispatchFailureNote.
type replayContextKey struct{}

func isReplayContext(ctx context.Context) bool {
	replaying, _ := ctx.Value(replayContextKey{}).(bool)
	return replaying
}

// replayDispatch delivers a previously parked message through dispatch. The
// parked user never knowingly raced anyone, so a held thread slot does not
// reject the message with the busy notice: the replay waits for the slot and
// retries, including after losing the re-acquire race to a concurrently
// arriving turn. Blocking (a replayed turn runs to completion inside the
// dispatch call), which lets a caller drain a queue in order; run it off any
// latency-sensitive goroutine. A message written before the thread's mute,
// taken just before the mute dropped the rest or waiting here for the slot
// the mute's stop freed, runs nothing (droppedByMute).
func (a *Adapter) replayDispatch(ctx context.Context, msg channels.InboundMessage, slackChannel string) error {
	ctx = context.WithValue(ctx, replayContextKey{}, true)
	again := recoverBackoff()
	for {
		if a.droppedByMute(ctx, msg, slackChannel) {
			return nil
		}
		err := a.dispatch(ctx, msg, slackChannel)
		if errors.Is(err, errInputMoved) {
			return nil
		}
		if errors.Is(err, errTurnRecoveryPending) || errors.Is(err, errHeldUnavailable) {
			if !again(ctx) {
				return err
			}
			continue
		}
		if !errors.Is(err, errThreadBusy) {
			return err
		}
		if err := a.waitThreadIdle(ctx, msg.ChannelID, msg.ThreadID); err != nil {
			return err
		}
	}
}

// threadEngaged reports whether this process holds any trace of the bot
// having interacted in threadID: a sign-in prompt, or recorded usage. The
// active-thread gate already rules out an initiator or pending task, so these
// traces are what distinguishes "the bot was here but the thread never
// activated / expired" from a served channel's unrelated threads.
// Process-local: after a restart there is no trace and no hint.
func (a *Adapter) threadEngaged(slackChannel, threadID string) bool {
	a.usageMu.Lock()
	_, hasUsage := a.threadUsage[slackThreadKey(slackChannel, threadID)]
	a.usageMu.Unlock()
	if hasUsage {
		return true
	}
	a.signInPromptedMu.Lock()
	defer a.signInPromptedMu.Unlock()
	for key := range a.signInPrompted {
		if key.Thread == slackThreadKey(slackChannel, threadID) {
			return true
		}
	}
	return false
}

// dispatch admits an inbound Slack message, binds it to the thread's agent,
// and streams the completion into a streamed message in the thread.
func (a *Adapter) dispatch(ctx context.Context, msg channels.InboundMessage, slackChannel string) error {
	return a.dispatchFrom(ctx, msg, slackChannel, agentSourceReplay)
}

// dispatchFrom is dispatch for a message whose AgentRef the caller already
// stamped; explicitSource is the agent_source the dispatch record carries for
// it (agentSourceReplay for an agent the message already carried, agentSourceCommand for the slash
// command's picker). Ignored when AgentRef is empty: the thread's recorded
// agent is the turn's, recorded as agentSourceThread, and a thread that
// records none has no conversation for the message to join.
func (a *Adapter) dispatchFrom(ctx context.Context, msg channels.InboundMessage, slackChannel, explicitSource string) error {
	if !a.started.Load() {
		return errors.New("slack: adapter not started")
	}

	slackUser := msg.SenderID // raw Slack user ID; keys access control

	// The turn's timeline starts when Slack's event arrived, and its root span
	// is the parent of every call the turn makes. A message that never becomes
	// a turn (parked for a sign-in, bounced busy, refused) leaves no record.
	ctx, _ = a.beginTurn(ctx, msg.ReceivedAt, msg.ChannelID, msg.ThreadID, slackUser)
	defer channels.AbandonTurn(ctx, "not_dispatched")

	// A conversation opens only through the agent picker (the slash command,
	// the Ask an agent here shortcut): its submission carries the agent and
	// binds the thread before it dispatches. A message that carries no agent
	// takes the thread's recorded one, which every later turn of the
	// conversation reads. A row that names none — a mention on a channel
	// message or under an alert, a new chat in the assistant pane, a reply
	// after the conversation ended — starts nothing: the message is answered
	// with the help, which says how to start one, and nothing is written, so
	// the thread stays free for the picker. A row that cannot be read is not
	// "no conversation": the turn is not handled and its author is told, as
	// the access check tells them when the store is down. The agent is read
	// here and stamped on the message only past the access check, so a copy
	// parked there carries none and its replay reads the row again.
	agentSource, bound := explicitSource, ""
	if msg.AgentRef == "" {
		roster := channels.TurnTimerFromContext(ctx).Span(channels.PhaseRoster)
		e, found, err := a.gw.ThreadRecord(ctx, ChannelName, slackChannel, msg.ThreadID)
		roster()
		if err != nil {
			a.Logger.Warn("slack: read thread record failed, turn not handled", "thread", msg.ThreadID, "user", slackUser, "error", err)
			if perr := a.apiClient().postEphemeralText(ctx, slackChannel, slackUser, msg.ThreadID, storeUnavailableNotice); perr != nil {
				a.Logger.Warn("slack: post store-unavailable notice failed", "user", slackUser, "error", perr)
			}
			return nil
		}
		if !found || e.AgentRef == "" {
			a.Logger.Info("slack: message outside a conversation answered with the help", "record", "no_conversation",
				"channel_id", slackChannel, "thread_id", msg.ThreadID, "slack_user", slackUser)
			channels.AbandonTurn(ctx, "no_conversation")
			a.postHelp(ctx, slackChannel, msg.ThreadID, noConversationLead)
			return nil
		}
		bound = e.AgentRef
	}

	// Resume announcements are once per process; a paused HITL task already
	// belongs to this process's active conversation state.
	firstSight := markOnce(&a.seenThreadsMu, &a.seenThreads, slackThreadKey(slackChannel, msg.ThreadID), threadStateTTL) && !a.hasInterruptedTask(ctx, msg.ChannelID, msg.ThreadID)

	// Access control. The first user to interact becomes the thread initiator and
	// instructs freely. A different user is gated: authenticate first (unknown
	// identity -> sign-in), then ask the initiator to approve them (the agent
	// works in the initiator's conversation, so the initiator must consent).
	access := a.accessPolicy()
	initiator := access.SetInitiator(ctx, slackChannel, msg.ThreadID, slackUser)
	if !access.Allowed(ctx, slackChannel, msg.ThreadID, slackUser) {
		if initiator != slackUser && a.refuseNewcomer(ctx, slackChannel, msg.ThreadID, slackUser) {
			return nil
		}
		if initiator == slackUser {
			// The policy names the author as initiator yet does not allow them:
			// only a store that could not be written or read does that. Parking
			// would ask the author to approve themself, so stop the turn instead.
			a.Logger.Warn("slack: thread record unavailable, turn not handled", "thread", msg.ThreadID, "user", slackUser)
			if perr := a.apiClient().postEphemeralText(ctx, slackChannel, slackUser, msg.ThreadID, storeUnavailableNotice); perr != nil {
				a.Logger.Warn("slack: post store-unavailable notice failed", "user", slackUser, "error", perr)
			}
			return nil
		}
		if a.OBO != nil && slackUser != "" {
			if _, err := a.OBO.TokenFor(ctx, slackUser); err != nil {
				if errors.Is(err, musterlink.ErrNotLinked) {
					a.Logger.Info("slack: newcomer not linked, prompting sign-in", "user", slackUser)
					// Hold the message so signing in resumes it (the replay re-enters
					// dispatch, now linked, and falls through to the access prompt).
					a.parkUntilLinked(ctx, msg, slackChannel, slackUser)
					return nil
				}
				// A transient mint failure surfaces to the newcomer now; parking the
				// message would defer it to a confusing error after the initiator's
				// consent.
				a.Logger.Warn("slack: newcomer token unavailable, not parking", "user", slackUser, "error", err)
				if perr := a.apiClient().postEphemeralText(ctx, slackChannel, slackUser, msg.ThreadID, tokenErrorNotice); perr != nil {
					a.Logger.Warn("slack: post token-error message failed", "user", slackUser, "error", perr)
				}
				return nil
			}
		}
		first, dropped := a.parkUntilAllowed(msg.ThreadID, slackUser, &pendingAccessReq{msg: msg, slackChannel: slackChannel})
		if dropped {
			a.notifyParkedDrop(ctx, slackChannel, msg.ThreadID, slackUser)
		}
		if first {
			a.postAccessPrompt(ctx, slackChannel, msg.ThreadID, initiator, slackUser)
		}
		return nil
	}

	// The turn's agent: the one the message carried, else the thread's, read
	// above. opener records whether this message opened its conversation: the
	// picker's submission says so, and nothing else opens one. Root equality
	// cannot tell on the assistant pane, where every message carries the
	// chat's Slack-created anchor as thread_ts. From here on the catalogue
	// reads (branding) run as the caller: the controller serves the roster to
	// a human identity, and a plain context only gets a warm cache.
	// Best-effort — an unlinked caller keeps the plain context, and the turn
	// itself still mints its own token.
	if msg.AgentRef == "" {
		msg.AgentRef, agentSource = bound, agentSourceThread
	}
	ctx = a.withCallerToken(ctx, slackUser)
	opener := msg.Opener

	// The title names the conversation on both surfaces, so every turn carries
	// one: the gateway names a kagent conversation when it creates one, which a
	// turn switching agents does mid-thread. Slack takes one only from the
	// opening message. The picker's flag travels with a held copy of the
	// message, so opener alone decides; root equality stays beside it because
	// the slash command's root is its own thread, and a root inside a
	// conversation is only ever its opener. On the assistant pane only opener
	// can tell, the first message of a chat never being its own thread root.
	msg.Title = sessionTitleFrom(msg.Text)
	if opener || msg.ThreadID == msg.MessageID {
		a.storeSessionTitle(msg.ChannelID, msg.ThreadID, msg.Title)
	}

	// A turn must carry a human token, never the gateway's machine identity.
	// Resolve the sending user's token before the thread slot is taken, so a
	// signed-out user's message is parked for sign-in even while another turn
	// holds the thread, instead of being rejected busy and lost. Every
	// participant must be signed in, including a collaborator whose token is
	// not the one ultimately forwarded, so their identity is known for
	// attribution. Resolved BEFORE consuming any pending task so an abort
	// leaves the pending TaskID intact and the reply stays retryable.
	token, ok, signIn := a.humanToken(ctx, slackChannel, msg.ThreadID, slackUser)
	if signIn {
		// Hold the message so it is answered after the user signs in, rather than
		// dropped and re-typed. msg.SenderID still carries the raw Slack user ID
		// at this point; pin it on the parked copy so the replay keys access
		// control the same way this dispatch did. The resolved agent ref is
		// cleared so the replay re-resolves it (the conversation binding is
		// recorded above) and the dispatch record marks its true source. An
		// immediate drain (already-linked race) replays once the thread slot is
		// free.
		parked := msg
		parked.SenderID = slackUser
		parked.AgentRef = ""
		a.parkUntilLinked(ctx, parked, slackChannel, slackUser)
	}
	if !ok {
		return nil
	}
	msg.BearerToken = token

	// Serialize turns per thread: a thread maps to one kagent session, and
	// concurrent turns on one session interleave its event log into incoherent
	// history. Reject a turn that arrives while another is in flight; its caller
	// (the thread's inbox, a replay) waits for the slot and sends it again.
	// Acquire before taking the pending task so a rejected turn leaves it for
	// later.
	if !a.acquireThread(ctx, msg.ChannelID, msg.ThreadID) {
		return errThreadBusy
	}
	defer a.releaseThread(msg.ChannelID, msg.ThreadID)

	// Retained delivery precedes new input on every store, under the thread slot.
	if a.recoverDeliveryBeforeInput(ctx, msg) != recoverDone {
		return errTurnRecoveryPending
	}

	// A thread whose Session is about to start without a workspace choice
	// asks its initiator for one first; the message waits with the prompt.
	if handled, workspaceErr := a.parkUntilWorkspaceChosen(ctx, msg, slackChannel, slackUser, initiator); handled {
		return workspaceErr
	}
	if msg.Workspace.Chosen() && msg.WorkspaceGrant.IsZero() {
		grant, denial := a.authorizeWorkspace(ctx, slackUser, msg.Workspace.Name, chooserWorkspaceNotes)
		if grant.IsZero() {
			prompt := &workspacePrompt{
				Initiator: slackUser, SlackChannel: slackChannel, StoredAt: time.Now(),
				Messages: []heldMessage{heldMessageOf(msg, slackChannel, time.Now())},
			}
			prompt.Messages[0].Msg.Workspace = nil
			if len(denial.connect) > 0 {
				prompt.Retry = msg.Workspace.Name
			}
			if err := a.openWorkspacePrompt(ctx, msg.ThreadID, prompt); err != nil {
				return err
			}
			a.answerWorkspaceDenial(ctx, slackChannel, msg.ThreadID, slackUser, msg.Workspace.Name, denial, workspaceConnectTail)
			return errInputMoved
		}
		msg.WorkspaceGrant = grant
	}

	// An attachment-only reply into a thread with a paused confirmation cannot
	// express a decision: decisionFromText on empty text would silently reject
	// a generic prompt (or approve an ask_user one with empty answers). Leave
	// the task pending — peek, not take; the held thread slot keeps it from
	// being consumed elsewhere — and ask for a text reply instead.
	if strings.TrimSpace(msg.Text) == "" && a.hasInterruptedTask(ctx, msg.ChannelID, msg.ThreadID) {
		if _, err := a.apiClient().postNote(ctx, slackChannel, hitlTextReplyNeededNote, msg.ThreadID); err != nil {
			a.Logger.Warn("slack: post text-reply-needed note failed", "thread", msg.ThreadID, "error", err)
		}
		return nil
	}

	// Resume a paused input-required task when one exists for this thread.
	// Taken only once the turn is committed to run (thread slot acquired,
	// human token resolved): takeInterruptedTask deletes the entry, so consuming
	// it on a branch that then aborts would strand the paused A2A task. Map
	// the typed reply to a structured HITL decision so the paused tool
	// confirmation is actually resolved (a plain text reply would leave the
	// tool call dangling and corrupt the model history).
	promptRequestID := ""
	if msg.Decision != nil {
		promptRequestID = msg.Decision.RequestID
	}
	task, err := a.takeInterruptedTask(ctx, msg.ChannelID, msg.ThreadID, msg.TaskID, promptRequestID)
	if err != nil {
		a.Logger.Warn("slack: take of the thread's interrupted task failed, turn not handled", "thread", msg.ThreadID, "user", slackUser, "error", err)
		if perr := a.apiClient().postEphemeralText(ctx, slackChannel, slackUser, msg.ThreadID, storeUnavailableNotice); perr != nil {
			a.Logger.Warn("slack: post store-unavailable notice failed", "user", slackUser, "error", perr)
		}
		return err
	}
	if msg.TaskID != "" && task == nil {
		a.postTerminalNote(ctx, a.apiClient(), slackChannel, msg.ThreadID, promptAnsweredElsewhereNote)
		return nil
	}
	if task != nil {
		msg.TaskID = task.TaskID
		msg.Decision = answering(task.Prompt, decisionFromText(task.Prompt, msg.Text))
		a.markPromptDecided(ctx, slackChannel, task, msg.Decision, slackUser)
	}

	// Fetch attachment bytes now that the turn is committed to run (thread slot
	// held, sender authorised): a denied or busy-rejected message never
	// downloads. The bot token, not the human token, authorises the file GET. A
	// HITL reply forwards only its decision, never a new file, so skip the
	// download — but say so, like every other drop path, instead of letting the
	// file vanish silently.
	var dropped []string
	if msg.Decision == nil {
		dropped = a.fetchAttachments(ctx, &msg)
	} else if len(msg.Attachments) > 0 {
		names := make([]string, 0, len(msg.Attachments))
		for _, att := range msg.Attachments {
			names = append(names, att.Filename)
		}
		msg.Attachments = nil
		if _, err := a.apiClient().postNote(ctx, slackChannel, hitlAttachmentsNotForwardedNote(names), msg.ThreadID); err != nil {
			a.Logger.Warn("slack: post decision-attachment note failed", "thread", msg.ThreadID, "error", err)
		}
	}

	// An attachment-only message whose downloads all failed has nothing to send;
	// tell the user rather than dispatching an empty turn. A HITL reply (Decision
	// set) always carries the decision, so it is exempt.
	if msg.Decision == nil && msg.Text == "" && len(msg.Attachments) == 0 {
		if _, err := a.apiClient().postNote(ctx, slackChannel, attachmentsUnavailableNote, msg.ThreadID); err != nil {
			a.Logger.Warn("slack: post attachment-unavailable note failed", "thread", msg.ThreadID, "error", err)
		}
		return nil
	}

	// Some attachments failed to download but the turn still has content to run
	// on. Name the dropped files so an answer computed from partial input is not
	// silently misleading.
	if len(dropped) > 0 {
		if _, err := a.apiClient().postNote(ctx, slackChannel, droppedAttachmentsNote(dropped), msg.ThreadID); err != nil {
			a.Logger.Warn("slack: post dropped-attachment note failed", "thread", msg.ThreadID, "error", err)
		}
	}

	// A message written after the mute that gets this far ends it: in a muted
	// thread that is a mention, or a parked one's replay. Cleared before the
	// turn is sent: a turn that fails leaves the thread answering again, not
	// silent. The word mute that rejects an open approval card (muteThread)
	// never ends it, also in a thread muted earlier; the same word as an
	// upload's caption is a message like any other.
	mutedAt := ""
	if msg.Decision == nil || bareWord(msg.Text) != cmdMute {
		mutedAt = a.endMute(ctx, slackChannel, msg.ThreadID, msg.MessageID)
	}

	// The turn that ended a mute hands the agent what the people wrote while
	// it was muted, the way the picker's opener hands it the thread. Read
	// here, with the attachments, for the same reason: the turn is committed
	// to run, so a message that was parked for a sign-in or bounced busy never
	// spends a Slack call on it.
	a.attachCatchUp(ctx, &msg, slackChannel, slackUser, mutedAt)

	return a.runTurn(ctx, msg, slackChannel, msg.MessageID, initiator, task, agentSource, turnHooks{
		onIdentityResolved: func(msg channels.InboundMessage) {
			// A reply into a thread this process did not start may be resuming a
			// kagent session that has since been evicted. Announce the "starting
			// fresh" degradation up front so the user is not surprised by lost
			// context. Only for genuine replies — never a conversation-opening
			// message: on the assistant pane every first message arrives as a
			// thread reply (the chat's Slack-created anchor is its thread_ts),
			// and greeting each new chat with "starting fresh" reads as an
			// error, so the opener flag decides, not root equality. At most once
			// per thread. Advisory: never aborts the turn, and bounded by a
			// short timeout so a slow REST endpoint cannot stall the first reply.
			if firstSight && !opener {
				a.maybeAnnounceResume(ctx, msg, slackChannel)
			}
		},
		onFailure: func(err error) { a.postDispatchFailureNote(ctx, slackChannel, msg.ThreadID, msg.Attachments, err) },
	})
}

// fetchAttachments downloads each attachment's bytes in place using the bot
// token. A file that fails to download is dropped (with a warning) rather than
// failing the whole turn, so the text and the other attachments still reach the
// agent. It returns the filenames of the dropped attachments so the caller can
// tell the user which files the agent did not see. Files download concurrently
// under an overall time budget: the per-thread slot is held throughout, so a
// multi-file message against a slow files.slack.com must not serialize into
// minutes of every other reply bouncing busy. The kagent payload cap is not
// enforced here: an oversize batch is caught from kagent's rejection and
// surfaced by the turn's error path.
func (a *Adapter) fetchAttachments(ctx context.Context, msg *channels.InboundMessage) []string {
	if len(msg.Attachments) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, attachmentDownloadBudget)
	defer cancel()
	client := a.apiClient()
	type result struct {
		bytes []byte
		err   error
	}
	results := make([]result, len(msg.Attachments))
	sem := make(chan struct{}, attachmentDownloadConcurrency)
	var wg sync.WaitGroup
	for i, att := range msg.Attachments {
		if att.SourceURL == "" {
			continue
		}
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			bytes, err := client.downloadFile(ctx, att.SourceURL, att.ContentType, att.Size)
			results[i] = result{bytes: bytes, err: err}
		})
	}
	wg.Wait()
	var dropped []string
	kept := msg.Attachments[:0]
	for i, att := range msg.Attachments {
		if att.SourceURL == "" {
			dropped = append(dropped, att.Filename)
			continue
		}
		if results[i].err != nil {
			a.Logger.Warn("slack: attachment download failed, dropping",
				"filename", att.Filename, "error", results[i].err)
			dropped = append(dropped, att.Filename)
			continue
		}
		att.Bytes = results[i].bytes
		kept = append(kept, att)
	}
	msg.Attachments = kept
	return dropped
}

// droppedAttachmentsNote renders the notice posted when some (but not all)
// attachments failed to download and the turn runs on the rest, so the user
// knows which files the agent did not receive.
func droppedAttachmentsNote(names []string) string {
	return fmt.Sprintf("These attachments could not be downloaded, so the agent did not receive them: %s. The rest of your message was sent.", strings.Join(names, ", "))
}

// hitlAttachmentsNotForwardedNote renders the notice posted when a file rides
// on a confirmation reply: the reply forwards only the decision, so the agent
// never receives the file and the user must re-share it afterwards.
func hitlAttachmentsNotForwardedNote(names []string) string {
	return fmt.Sprintf("A confirmation reply carries only your decision, so the agent did not receive: %s. Share the files again after this step.", strings.Join(names, ", "))
}

// noteBeforeAnswer is the note of a turn that failed before its answer
// started: the oversize note when the agent refused the turn as too large,
// else the note of the failure's class.
func noteBeforeAnswer(err error, attachments []channels.Attachment) string {
	if errors.Is(err, pkga2a.ErrPayloadTooLarge) {
		return tooLargeNote(attachments)
	}
	return failureNote(err)
}

// tooLargeNote is the note of a turn the agent refused as too large. It names
// the attachments only when the message carried some; a text or history
// overflow gets the generic size notice.
func tooLargeNote(attachments []channels.Attachment) string {
	if len(attachments) > 0 {
		return attachmentsTooLargeNote(attachments)
	}
	return payloadTooLargeNote
}

// attachmentsTooLargeNote renders the notice posted when kagent rejects a turn
// because its attachments exceed the agent's payload cap. It quotes the total
// downloaded size (which we know locally) without naming the cap, which the
// agent owns and may change.
func attachmentsTooLargeNote(attachments []channels.Attachment) string {
	var total int
	for _, att := range attachments {
		total += len(att.Bytes)
	}
	return fmt.Sprintf("Those attachments (%.1f MB in total) were too large for the agent to accept, so they were not sent. Try again with smaller files.", float64(total)/(1<<20))
}

// isCorruptSessionErr reports whether a turn failed because the session's
// persisted history is invalid: an interrupted earlier turn left a tool call
// with no result, and the model API rejects the whole history, so every later
// turn on the session fails identically. The failure arrives as an opaque A2A
// error string, so it is matched on the model API's wording; the
// invalid_request_error class is required so an error that merely quotes
// agent output mentioning tool_use/tool_result cannot trigger the recovery
// (which irreversibly deletes the session).
//
// The match is coupled to the model API's error envelope: if the upstream ever
// reshapes it so this wording is absent, recovery stops and the thread fails
// silently forever again. A typed signal from the A2A layer would remove the
// coupling; until then TestCorruptSession_ResetAndNotice pins the live shape.
func isCorruptSessionErr(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "invalid_request_error") &&
		strings.Contains(s, "tool_use") && strings.Contains(s, "tool_result")
}

// recoverCorruptSession deletes the thread's kagent session after a
// corrupt-history failure so the next message starts a fresh session instead
// of failing forever, and tells the user what happened. Best-effort: when the
// reset is unavailable or fails, the notice advises starting a new thread.
func (a *Adapter) recoverCorruptSession(ctx context.Context, msg channels.InboundMessage, slackChannel string) {
	ok, err := a.gw.ResetSession(ctx, msg)
	if err != nil {
		a.Logger.Warn("slack: corrupt-session reset failed", "thread", msg.ThreadID, "error", err)
	}
	reset := ok && err == nil
	a.Logger.Info("slack: corrupt session detected",
		"record", "session_corrupt",
		"thread", msg.ThreadID,
		"channel_id", msg.ChannelID,
		"reset", reset)
	note := corruptSessionResetNotice
	if !reset {
		note = corruptSessionStuckNotice
	}
	if _, err := a.apiClient().postNote(ctx, slackChannel, note, msg.ThreadID); err != nil {
		a.Logger.Warn("slack: post corrupt-session notice failed", "thread", msg.ThreadID, "error", err)
	}
}

// linkedIdentitySource is the optional OBOTokenSource extension the dispatch
// record uses to attach the muster subject. *musterlink.Linker satisfies it;
// sources without it just log an empty sub.
type linkedIdentitySource interface {
	LinkedIdentity(slackUserID string) (sub, email string, ok bool)
}

// logTurnDispatch emits the per-turn dispatch record: which agent this turn
// invokes for which Slack user under which muster identity. It is the
// gateway-side anchor for joining a turn to muster's per-call log. The muster
// session ID is not derivable client-side from the forwarded token, so the
// join key is (sub, thread_id, task_id, timestamp). agentSource marks how the
// agent was chosen (see the agentSource* constants), making agent routing
// observable.
func (a *Adapter) logTurnDispatch(ctx context.Context, msg channels.InboundMessage, slackUser string, resume bool, agentSource string) {
	var sub string
	if ident, ok := a.OBO.(linkedIdentitySource); ok {
		sub, _, _ = ident.LinkedIdentity(slackUser)
	}
	timer := channels.TurnTimerFromContext(ctx)
	timer.Mark(channels.PhaseDispatch)
	fields := []any{
		"record", "turn_dispatch",
		"agent", msg.AgentRef,
		"agent_source", agentSource,
		"slack_user", slackUser,
		"subject", cmp.Or(msg.SenderEmail, msg.SenderID),
		"sub", sub,
		"channel_id", msg.ChannelID,
		"thread_id", msg.ThreadID,
		"message_id", msg.MessageID,
		"task_id", msg.TaskID,
		"resume", resume,
	}
	if id := timer.TraceID(); id != "" {
		fields = append(fields, "trace_id", id)
	}
	if d, ok := timer.Phase(channels.PhaseDispatch); ok {
		fields = append(fields, "dispatch_ms", d.Milliseconds())
	}
	a.Logger.Info("slack: dispatching turn", fields...)
}

// beginTurn opens the telemetry of a turn on this thread: the timeline from
// receivedAt (zero = now) and the root span every call of the turn hangs off
// (channels.BeginTurn). The turn ends with completeTurn or, for a message that
// never became a turn, channels.AbandonTurn.
func (a *Adapter) beginTurn(ctx context.Context, receivedAt time.Time, slackChannel, threadID, slackUser string) (context.Context, *channels.TurnTimer) {
	return channels.BeginTurn(ctx, ChannelName, receivedAt,
		attribute.String("slack.channel_id", slackChannel),
		attribute.String("slack.thread_id", threadID),
		attribute.String("slack.user", slackUser),
	)
}

// completeTurn writes the turn_complete record of the turn on ctx — the
// audit-join fields of turn_dispatch, the outcome, the task and the phase
// durations — feeds the turn metrics and ends the turn's span.
func (a *Adapter) completeTurn(ctx context.Context, msg channels.InboundMessage, slackUser, outcome string, err error) {
	channels.CompleteTurn(ctx, a.Logger, a.Turns, ChannelName, outcome, err,
		"agent", msg.AgentRef,
		"slack_user", slackUser,
		"subject", cmp.Or(msg.SenderEmail, msg.SenderID),
		"channel_id", msg.ChannelID,
		"thread_id", msg.ThreadID,
		"message_id", msg.MessageID,
	)
}

// humanToken mints the linked Slack user's muster token for a turn. When
// linking is disabled (OBO nil) it returns ("", true): there is no human path
// and the turn proceeds with no per-user credential. When linking is enabled,
// the human's muster token is the only credential forwarded (the agent always
// acts as the human, never as the gateway service account), so a turn without
// a valid one returns ok=false and the caller aborts, not silently degraded to
// the M2M SA identity, which is confusing, masks failures, and is a privilege
// risk (klaus-gateway#116):
//   - unlinked user  -> prompt sign-in and stop;
//   - transient error -> surface it and stop.
//
// Shared by message dispatch and the button-click resume path, so an approved
// tool call always runs under the approver's identity. Returns ok=false when
// the turn must not run. When OBO is disabled the token is empty and ok is
// true.
// The caller drives the sign-in prompt on signIn=true so the message path can
// first park the turn for replay after linking, while the button-resume path
// (which has no message to replay) just prompts. A transient failure is surfaced
// here and returns ok=false, signIn=false.
func (a *Adapter) humanToken(ctx context.Context, slackChannel, threadID, slackUser string) (token string, ok, signIn bool) {
	if a.OBO == nil {
		return "", true, false
	}
	if slackUser == "" {
		a.Logger.Warn("slack: aborting turn without a slack user (no human token possible)")
		return "", false, false
	}
	mint := channels.TurnTimerFromContext(ctx).Span(channels.PhaseTokenMint)
	token, err := a.OBO.TokenFor(ctx, slackUser)
	mint()
	switch {
	case err == nil:
		// A leftover anchor for a user whose token works is a sign-in prompt
		// whose post-link rewrite failed; converge it now so the thread does
		// not keep a live "Sign in" button for a linked user.
		a.background(func(ctx context.Context) { a.updateSignInAnchors(ctx, slackUser) })
		return token, true, false
	case errors.Is(err, musterlink.ErrNotLinked):
		a.Logger.Info("slack: link unavailable (unlinked or refresh token dead), prompting sign-in", "user", slackUser)
		return "", false, true
	default:
		a.Logger.Warn("slack: human token unavailable, aborting turn", "user", slackUser, "error", err)
		if perr := a.apiClient().postEphemeralText(ctx, slackChannel, slackUser, threadID, tokenErrorNotice); perr != nil {
			a.Logger.Warn("slack: post token-error message failed", "user", slackUser, "error", perr)
		}
		return "", false, false
	}
}

// applySessionOwner uses the creator's token for Session management while
// preserving the sender's own token for task calls.
func (a *Adapter) applySessionOwner(ctx context.Context, msg *channels.InboundMessage, threadID, slackUser string) {
	if a.OBO == nil {
		return
	}
	owner := a.accessPolicy().SessionOwner(ctx, msg.ChannelID, threadID, msg.AgentRef)
	if owner == "" || owner == slackUser {
		return
	}
	msg.Collaborator = true
	msg.OwnerID = owner
	msg.Author = cmp.Or(msg.SenderEmail, msg.SenderID)
	mint := channels.TurnTimerFromContext(ctx).Span(channels.PhaseTokenMint)
	ownerToken, err := a.OBO.TokenFor(ctx, owner)
	mint()
	if err != nil || ownerToken == "" {
		a.Logger.Info("slack: session creator token unavailable, collaborator turn relies on the thread's share",
			"owner", owner, "sender", slackUser)
		return
	}
	msg.OwnerToken = ownerToken
}

// streamResponse renders turn progress (reactions on triggerTS), streams deltas
// into one streamed Slack message, and, when the agent pauses for input,
// registers the pending task and posts the HITL prompt. Shared by dispatch (a
// new turn; triggerTS is the user message) and handleDecision (a button-click
// resume; empty triggerTS, so no reaction).
// ctx is the turn context (a stop cancels it); carried seeds the usage counters
// when the turn resumes a paused one so usage reports the whole turn;
// delivered is what a previous process posted of the turn when this one
// continues it after a restart (deliverRecordedTurn), the zero value otherwise.
// slackUser is the channel's stable sender identifier,
// so the ephemeral connector prompt reaches a valid chat.postEphemeral user.
// initiator is the thread's owner as the caller's own access check read it (""
// when the caller holds none); it names the agent session's starter.
func (a *Adapter) streamResponse(ctx context.Context, client *slackAPIClient, deltas <-chan channels.OutboundDelta, msg channels.InboundMessage, slackUser, slackChannel, threadID, triggerTS, initiator string, carried channels.TurnUsage, delivered store.DeliveryProgress, approved []channels.HitlTool) (err error) {
	if err := a.waitHeldRestored(ctx); err != nil {
		return err
	}
	// A turn dispatched here carries its timeline from the events POST on; the
	// delivery of a turn a previous process left running (deliverRecordedTurn) has
	// none yet and gets one from here, so it leaves a turn_complete record too.
	timer := channels.TurnTimerFromContext(ctx)
	if timer == nil {
		ctx, timer = a.beginTurn(ctx, time.Time{}, slackChannel, threadID, slackUser)
	}
	// Every exit below names the outcome; the record and the metrics follow.
	outcome := channels.OutcomeCompleted
	defer func() { a.completeTurn(ctx, msg, slackUser, outcome, err) }()

	prog := a.startProgress(ctx, client, slackChannel, triggerTS)

	w := newBatchedWriterWithClient(client, slackChannel, threadID, a.Logger)
	w.taskID = msg.TaskID
	deliverySettled := false
	defer func() {
		if deliverySettled && !channels.PreserveDeliveryRecord(ctx) {
			if deliveryErr := a.gw.AcknowledgeDelivery(ctx, msg, w.taskID); deliveryErr != nil {
				a.Logger.Warn("slack: delivery completion not recorded", "thread", threadID, "task", w.taskID, "error", deliveryErr)
			}
		}
	}()
	w.turnUsage = carried
	w.approvedCalls = approved
	w.adapter = a
	w.slackUser = slackUser
	w.sessionTitle = a.takeSessionTitle(slackChannel, threadID)
	// Slack attributes a session it creates to the thread root's author unless
	// told otherwise, and the root is the bot's own message when the picker
	// opened the conversation. The thread owner is who actually started it; a
	// thread with no owner in hand is this sender's.
	if w.sessionInitiator = initiator; w.sessionInitiator == "" {
		w.sessionInitiator = slackUser
	}
	// A stream in a channel names the person it answers; a DM stream must not,
	// so the team lookup (cached after the first turn) is skipped there.
	if !isDMChannelID(slackChannel) {
		w.recipientTeam = a.botTeam(ctx)
	}
	w.continueFrom(delivered)
	turnCtx := ctx
	w.onDeliveryProgress = func(_ context.Context, d store.DeliveryProgress) {
		// A process that lost the thread's lock leaves the record to the
		// process that took the turn over.
		if errors.Is(context.Cause(turnCtx), channels.ErrTurnLockLost) {
			return
		}
		a.recordDeliveryProgress(turnCtx, slackChannel, threadID, w.taskID, d)
	}

	// cleanupCtx survives the turn context so a stop-cancelled turn still gets
	// its progress indicator cleared and terminal notes posted.
	cleanupCtx := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	}

	// Drive the turn. A DeltaPrompt pauses the stream waiting on the user: the
	// turn is not over, so its usage so far travels with the pending task and is
	// recorded only when the turn actually ends.
	if err := w.run(ctx, deltas); err != nil {
		timer.Mark(channels.PhaseFinalFlush)
		if errors.Is(context.Cause(ctx), channels.ErrTurnLockLost) {
			outcome = channels.OutcomeLockLost
			a.Logger.Warn("slack: thread lock lost; delivery left recorded for recovery", "thread", threadID)
			return err
		}
		a.recordTurnUsage(threadID, slackChannel, w.turnUsage)
		cctx, cancel := cleanupCtx()
		defer cancel()
		// The agent finished; only Slack refused (part of) the reply. Tell the
		// thread instead of failing a turn that succeeded server-side — a
		// failure here would also cancel the completed task, recording the
		// person's turn as canceled (klaus-gateway#242). What did land stays;
		// the note explains that the reply is incomplete.
		if rerr, ok := errors.AsType[*renderError](err); ok {
			deliverySettled = w.streamFailed != nil
			outcome = channels.OutcomeRenderFailed
			a.Logger.Error("slack: reply could not be delivered in full", "channel", slackChannel, "thread", threadID, "error", rerr.err)
			prog.failed(cctx)
			a.postTerminalNote(cctx, client, slackChannel, threadID, renderFailedNote(rerr.err))
			return nil
		}
		// A cancelled turn context means the stop was intentional (a stop, shutdown):
		// clear the working indicator instead of signalling a failure. A
		// deadline expiry (maxTurnDuration backstop) is a failure, not a stop, and
		// falls through to the failure signalling below.
		if errors.Is(ctx.Err(), context.Canceled) {
			outcome = channels.OutcomeCanceled
			prog.clear(cctx)
			// The gateway is shutting down mid-turn. Nobody asked for this, so
			// the thread is told, unlike on a stop, and told what becomes of
			// the answer.
			if errors.Is(context.Cause(ctx), channels.ErrShutdown) {
				outcome = channels.OutcomeShutdown
				// Land the text still buffered first: the next process continues
				// from where the stream was cut, so what this one holds back would
				// be missing from the thread.
				if ferr := w.finalFlush(cctx); ferr != nil {
					a.Logger.Warn("slack: flush before the restart notice failed", "thread", threadID, "error", ferr)
				}
				a.postTerminalNote(cctx, client, slackChannel, threadID, a.restartedNotice(cctx, msg.AgentRef))
				return err
			}
			deliverySettled = true
			for delta := range deltas {
				if delta.TaskID != "" {
					w.taskID = delta.TaskID
				}
			}
			return err
		}
		outcome = channels.OutcomeFailed
		deliverySettled = true
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			outcome = channels.OutcomeTimeout
		}
		prog.failed(cctx)
		// An oversize-payload rejection is actionable (the user can send a
		// smaller file or shorter message), so it always gets its own explanatory
		// note (noteBeforeAnswer), also after the reply started. Every other
		// failure gets the note of its class: failureNote before the reply
		// started, and once it did (narration, part of the answer)
		// interruptedFailureNote, which says the turn is over and where its
		// progress is.
		oversize := errors.Is(err, pkga2a.ErrPayloadTooLarge)
		note := noteBeforeAnswer(err, msg.Attachments)
		if w.wroteContent() && !oversize {
			note = interruptedFailureNote(err)
		}
		if oversize || !isCorruptSessionErr(err) {
			// The failed emoji alone says nothing about what to do, and it lands
			// on the triggering message — for a conversation the gateway opened
			// itself that is the bot's own root, which nobody watches for
			// reactions; a turn without a reaction has no emoji at all. So the
			// note goes into the thread, under the incomplete reply when one
			// streamed. A corrupt-history failure is left out: runTurn's deferred
			// recoverCorruptSession posts its own notice (reset + "resend"), and
			// a generic "try again" in front of it would only muddle the advice.
			a.postTerminalNote(cctx, client, slackChannel, threadID, note)
		}
		return err
	}
	timer.Mark(channels.PhaseFinalFlush)
	if channels.PreserveDeliveryRecord(ctx) {
		if errors.Is(context.Cause(ctx), channels.ErrTurnLockLost) {
			outcome = channels.OutcomeLockLost
		} else {
			outcome = channels.OutcomeShutdown
		}
		return ctx.Err()
	}

	if pd := w.promptDelta; pd != nil {
		outcome = channels.OutcomeInputRequired
		cctx, cancel := cleanupCtx()
		defer cancel()
		prog.clear(cctx) // drop the working indicator
		storeErr := a.storeInterruptedTask(cctx, threadID, &interruptedTask{
			TaskID:     pd.TaskID,
			AgentRef:   msg.AgentRef,
			Channel:    slackChannel,
			ChannelID:  msg.ChannelID,
			Prompt:     pd.Prompt,
			PromptText: pd.Content,
			Usage:      w.turnUsage,
		})
		promptErr := a.postHitlPrompt(cctx, client, slackChannel, threadID, slackUser, pd)
		// The delivery settles once the prompt is posted over a task the row
		// keeps; otherwise it stays recoverable.
		deliverySettled = promptErr == nil && storeErr == nil
		return promptErr
	}
	deliverySettled = true
	a.recordTurnUsage(threadID, slackChannel, w.turnUsage)
	prog.done(ctx)
	// A turn that produced no output would otherwise be silent (at most a done
	// emoji with no reply). Post a terminal note so the user is not left
	// waiting. A continued turn whose answer had landed in full before the
	// restart did produce its reply; the note says so instead.
	if !w.wroteContent() {
		note := emptyOutputNote
		if w.continued() {
			note = continuedNothingNote
		}
		a.postTerminalNote(ctx, client, slackChannel, threadID, note)
	}
	return nil
}

// postTerminalNote posts note as a new in-thread message. Best-effort: a
// failure is logged, not propagated.
func (a *Adapter) postTerminalNote(ctx context.Context, client *slackAPIClient, slackChannel, threadID, note string) {
	if _, err := client.postNote(ctx, slackChannel, note, threadID); err != nil {
		a.Logger.Warn("slack: post terminal note failed", "thread", threadID, "error", err)
	}
}

// slackInnerEvent is the inner event object present in both Events API
// and Socket Mode payloads.
type slackInnerEvent struct {
	Type        string `json:"type"`
	SubType     string `json:"subtype,omitempty"`
	BotID       string `json:"bot_id,omitempty"`
	User        string `json:"user"`
	Text        string `json:"text"`
	Channel     string `json:"channel"`
	ChannelType string `json:"channel_type,omitempty"`
	TS          string `json:"ts"`
	ThreadTS    string `json:"thread_ts,omitempty"`
	// ParentUserID is the author of a thread reply's root message.
	ParentUserID string `json:"parent_user_id,omitempty"`
	// EventTS is the event envelope timestamp; for events like
	// member_joined_channel and app_home_opened it is the only timestamp carried.
	EventTS string `json:"event_ts,omitempty"`
	// Files are attachments shared with the message. Slack sends metadata only;
	// the bytes live behind an authenticated url_private.
	Files []slackFile `json:"files,omitempty"`
	// Tab is the App Home tab an app_home_opened event targets ("messages"
	// for the assistant pane).
	Tab string `json:"tab,omitempty"`
	// Context carries an app_context_changed event's entity list. Slack sends
	// an empty object when the new context has no entities.
	Context *slackEventContext `json:"context,omitempty"`
	// StreamingMessageTS lists the streams Slack halted on an
	// agent_session_stopped click. Logged, not acted on: the writer learns the
	// same thing from the stopped_by_user its next call is answered with, which
	// also covers the streams of a process this event never reaches.
	StreamingMessageTS []string `json:"streaming_message_ts,omitempty"`

	// receivedAt is when the gateway received the event (the events POST, the
	// Socket Mode frame): the start of the turn's timeline.
	receivedAt time.Time
}

// slackFile is one entry in a message event's files array.
type slackFile struct {
	ID                 string `json:"id"`
	Name               string `json:"name"`
	Mimetype           string `json:"mimetype"`
	Filetype           string `json:"filetype"`
	URLPrivate         string `json:"url_private"`
	URLPrivateDownload string `json:"url_private_download"`
	Size               int    `json:"size"`
}

// downloadURL is the authenticated URL the bytes are fetched from, preferring
// the download variant Slack marks for programmatic retrieval.
func (f slackFile) downloadURL() string {
	if f.URLPrivateDownload != "" {
		return f.URLPrivateDownload
	}
	return f.URLPrivate
}

// slackEventContext is the context object of an app_context_changed event.
type slackEventContext struct {
	// Entities the user is viewing, ordered by relevance.
	Entities []slackContextEntity `json:"entities,omitempty"`
}

// slackContextEntity is one entity in an app_context_changed context.
type slackContextEntity struct {
	Type  string `json:"type,omitempty"`  // e.g. "slack#/types/channel_id"
	Value string `json:"value,omitempty"` // the entity's ID (channel ID for channel entities)
}

// contextEntity returns the most relevant entity of an app_context_changed
// payload, the zero value when the context is empty.
func (e slackInnerEvent) contextEntity() slackContextEntity {
	if e.Context == nil || len(e.Context.Entities) == 0 {
		return slackContextEntity{}
	}
	return e.Context.Entities[0]
}

// isDM reports whether the event originated in a 1:1 direct message. Slack sets
// channel_type "im" for DMs and uses a "D…" channel ID; either is sufficient.
func (e slackInnerEvent) isDM() bool {
	return e.ChannelType == "im" || isDMChannelID(e.Channel)
}

// isDMChannelID reports whether a Slack channel ID names a 1:1 DM
// conversation ("D…"). Used where only the channel ID is available (no event
// carrying channel_type).
func isDMChannelID(channelID string) bool {
	return strings.HasPrefix(channelID, "D")
}

// threadReplyOnly reports whether this event may only be handled as a thread
// reply to an already-active bot thread. A plain "message" in a channel (not a
// DM) qualifies: it must never trigger the bot on its own, so top-level channel
// chatter is dropped by toInboundMessage and only thread replies survive (then
// gated on active-thread state by the caller). app_mention and DMs return false
// and always pass through.
func (e slackInnerEvent) threadReplyOnly() bool {
	return e.Type == evtMessage && !e.isDM()
}

// routableSubtype reports whether a message subtype is a genuine new human
// message. Deny by default: an unknown subtype Slack adds later must not start
// a turn.
func routableSubtype(subtype string) bool {
	switch subtype {
	case "", subtypeThreadBroadcast, subtypeFileShare:
		return true
	}
	return false
}

// toInboundMessage maps a Slack inner event to the normalised InboundMessage.
// Returns false when the event should be ignored (bot message, empty text, …).
// threadReplyOnly, when true, accepts only thread reply messages (thread_ts set
// and different from ts); used for message.channels events where we only want
// to route replies to existing bot threads.
func (e slackInnerEvent) toInboundMessage(threadReplyOnly bool) (channels.InboundMessage, bool) {
	// A thread_broadcast is a human reply the author asked Slack to mirror to
	// the channel, and a file_share is a human message carrying an upload; both
	// route like a plain reply. Every other subtype (message_changed,
	// message_deleted, …) is not a new user instruction.
	if e.BotID != "" || !routableSubtype(e.SubType) {
		return channels.InboundMessage{}, false
	}
	// An event without a Slack user has no subject: it cannot be
	// access-controlled or attributed, so it must never become a turn.
	if e.User == "" {
		return channels.InboundMessage{}, false
	}
	switch e.Type {
	case evtAppMention, evtMessage:
	default:
		return channels.InboundMessage{}, false
	}
	threadID := e.ThreadTS
	if threadID == "" {
		threadID = e.TS
	}
	if threadReplyOnly && e.ThreadTS == "" {
		return channels.InboundMessage{}, false
	}
	text := StripMention(e.Text)
	attachments := e.attachments()
	// An image with no caption has empty text; it is still a turn as long as it
	// carries at least one attachment.
	if text == "" && len(attachments) == 0 {
		return channels.InboundMessage{}, false
	}
	return channels.InboundMessage{
		Channel:     ChannelName,
		ChannelID:   e.Channel,
		ThreadID:    threadID,
		MessageID:   e.TS, // triggering message; progress-reaction target
		Text:        text,
		Attachments: attachments,
		SenderID:    e.User,
		ReceivedAt:  e.receivedAt,
	}, true
}

// attachments maps the event's files to normalised attachments carrying the
// authenticated download URL. Bytes are fetched later, in dispatch, once the
// turn is committed to run. A file whose URL is missing or not a Slack https
// host keeps its entry but loses the URL: the bot token is later sent as a
// bearer credential to that URL, so a non-Slack origin must never reach the
// downloader — but the file must still be named in the dropped-attachments
// notice (fetchAttachments drops URL-less entries) rather than vanish silently.
func (e slackInnerEvent) attachments() []channels.Attachment {
	if len(e.Files) == 0 {
		return nil
	}
	out := make([]channels.Attachment, 0, len(e.Files))
	for _, f := range e.Files {
		fileURL := f.downloadURL()
		if !isSlackFileURL(fileURL) {
			fileURL = ""
		}
		out = append(out, channels.Attachment{
			Filename:    f.Name,
			ContentType: f.Mimetype,
			SourceURL:   fileURL,
			Size:        f.Size,
		})
	}
	return out
}

// isSlackFileURL reports whether raw is an https URL on slack.com or one of its
// subdomains. The bot token is sent as a bearer credential when downloading this
// URL, so a url_private that is not plainly a Slack host is refused rather than
// leaking the token to an arbitrary origin.
func isSlackFileURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" {
		return false
	}
	return isSlackHostname(u.Hostname())
}

// isSlackHostname reports whether host is slack.com or one of its subdomains.
func isSlackHostname(host string) bool {
	host = strings.ToLower(host)
	return host == "slack.com" || strings.HasSuffix(host, ".slack.com")
}

// StripMention removes leading <@USERID> tokens that Slack injects into
// app_mention event text. Only mention tokens are stripped: other leading
// angle-bracket constructs (<https://...> links, <#C...> channel refs) are
// message content and must reach the agent.
func StripMention(text string) string {
	s := text
	for strings.HasPrefix(s, "<@") {
		end := strings.IndexByte(s, '>')
		if end < 0 {
			break
		}
		s = s[end+1:]
		// Consume optional trailing space.
		if len(s) > 0 && s[0] == ' ' {
			s = s[1:]
		}
	}
	return s
}
