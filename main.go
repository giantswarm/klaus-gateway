// klaus-gateway is the Slack channel gateway for the Agent Platform's kagent agents.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"

	"github.com/go-chi/chi/v5"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/giantswarm/klaus-gateway/internal/config"
	"github.com/giantswarm/klaus-gateway/internal/version"
	pkga2a "github.com/giantswarm/klaus-gateway/pkg/a2a"
	"github.com/giantswarm/klaus-gateway/pkg/agentmanager"
	"github.com/giantswarm/klaus-gateway/pkg/auth/musterlink"
	"github.com/giantswarm/klaus-gateway/pkg/auth/satoken"
	"github.com/giantswarm/klaus-gateway/pkg/channels"
	slackchannel "github.com/giantswarm/klaus-gateway/pkg/channels/slack"
	"github.com/giantswarm/klaus-gateway/pkg/muster"
	"github.com/giantswarm/klaus-gateway/pkg/observability"
	"github.com/giantswarm/klaus-gateway/pkg/orgnamespaces"
	"github.com/giantswarm/klaus-gateway/pkg/refusals"
	"github.com/giantswarm/klaus-gateway/pkg/reviews"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
	boltstore "github.com/giantswarm/klaus-gateway/pkg/routing/store/bolt"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store/memory"
	valkeystore "github.com/giantswarm/klaus-gateway/pkg/routing/store/valkey"
	"github.com/giantswarm/klaus-gateway/pkg/seal"
	"github.com/giantswarm/klaus-gateway/pkg/server"
	"github.com/giantswarm/klaus-gateway/pkg/workspaces"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "klaus-gateway:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	cfg, err := config.Load(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	if cfg.ShowVersion {
		fmt.Printf("klaus-gateway %s (%s)\n", version.Version(), version.GitSHA())
		return nil
	}

	if err := cfg.Validate(); err != nil {
		return err
	}

	logger := newLogger(cfg.LogLevel)
	slog.SetDefault(logger)

	logger.Info("klaus-gateway starting",
		"version", version.Version(),
		"git_sha", version.GitSHA(),
		"listen_address", cfg.ListenAddress,
		"admin_address", cfg.AdminAddress,
		"store", cfg.Store,
	)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	otlpHeaders, err := observability.ParseHeaders(cfg.OTLPHeaders)
	if err != nil {
		return fmt.Errorf("setup tracing: %w", err)
	}
	shutdownTraces, err := observability.SetupTracing(ctx, observability.TracingConfig{
		Endpoint:       cfg.OTLPEndpoint,
		Headers:        otlpHeaders,
		ServiceVersion: version.Version(),
	})
	if err != nil {
		return fmt.Errorf("setup tracing: %w", err)
	}
	if cfg.OTLPEndpoint != "" {
		logger.Info("trace export enabled", "otlp_endpoint", cfg.OTLPEndpoint, "otlp_header_count", len(otlpHeaders))
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), server.DefaultShutdownTimeout)
		defer cancel()
		if err := shutdownTraces(shutdownCtx); err != nil {
			logger.Warn("tracer provider shutdown", "error", err)
		}
	}()

	metrics := observability.NewMetrics()

	routeStore, err := buildStore(cfg)
	if err != nil {
		return fmt.Errorf("build store: %w", err)
	}
	defer func() {
		if err := routeStore.Close(); err != nil {
			logger.Warn("route store close", "error", err)
		}
	}()

	facade := &channels.Facade{
		Routes:    routeStore,
		ThreadTTL: cfg.ThreadTTL,
		// A turn a shutdown cuts short is delivered after the restart only when
		// the thread's record of it outlives the process.
		Durable: cfg.Store != config.StoreMemory,
	}
	facade.Sealer, err = buildShareSealer(cfg.OBO, logger)
	if err != nil {
		return fmt.Errorf("share sealer: %w", err)
	}

	publicMux := chi.NewRouter()

	// The Kubernetes clients are built on the first feature's ask and shared by
	// every feature after it: the link store's Secret, the team-review
	// endpoint, the refusal watcher and the organization directory.
	kube := newKubeClients(buildKubeConfig)

	// One muster client serves every tool the gateway calls as the linked
	// person: agent-manager's start_session, the workspace-manager's tools and
	// a team review's approval.
	var musterClient *muster.Client
	elicitationReturnURL := ""
	if cfg.OBO.Enabled || cfg.A2AServer.Enabled {
		musterClient = muster.NewClient(cfg.OBO.MusterURL)
		// muster sends the browser back here after the person acted at a URL
		// elicitation's link on its origin (a sign-in, a tool approval).
		if cfg.OBO.Enabled {
			elicitationReturnURL = strings.TrimRight(cfg.OBO.CallbackBaseURL, "/") + slackchannel.ElicitationReturnPath
		}
	}

	var slackAdapter *slackchannel.Adapter
	if cfg.Slack.Enabled {
		secrets, err := slackchannel.LoadSecrets(cfg.Slack.SecretsFile)
		if err != nil {
			return fmt.Errorf("slack secrets: %w", err)
		}
		slackAdapter = &slackchannel.Adapter{
			Logger:              logger,
			Mode:                cfg.Slack.Mode,
			Secrets:             secrets,
			APIBase:             cfg.Slack.APIBase,
			DMMode:              slackchannel.DMMode(cfg.Slack.DMMode),
			ChannelMode:         slackchannel.ChannelMode(cfg.Slack.ChannelMode),
			ChannelAllowlist:    cfg.Slack.ChannelAllowlist,
			ContextBotIDs:       cfg.Slack.ContextBotIDs,
			ContextBotNames:     cfg.Slack.ContextBotNames,
			SlashCommand:        cfg.Slack.SlashCommand,
			DropStaleEvents:     cfg.Slack.DropStaleEvents,
			WorkingEmoji:        cfg.Slack.WorkingEmoji,
			DoneEmoji:           cfg.Slack.DoneEmoji,
			FailedEmoji:         cfg.Slack.FailedEmoji,
			ClearReactionOnDone: cfg.Slack.ClearReactionOnDone,
			Turns:               metrics,
			Streams:             metrics,
			RateLimits:          metrics,
			Calls:               metrics,
		}
		if cfg.A2A.Enabled {
			slackAdapter.DefaultAgent = cfg.A2A.DefaultAgent
			slackAdapter.Namespace = cfg.A2A.Namespace
		}
		// Reviews, delivery deduplication and elicitation prompts share the routing store's durability.
		slackAdapter.Reviews = routeStore
		slackAdapter.Dedup = routeStore
		slackAdapter.ElicitationPrompts = routeStore
		// Only Valkey is shared by processes: the slot orders a thread's turns
		// within the one process a memory or bolt store serves.
		if shared, ok := routeStore.(*valkeystore.Store); ok {
			slackAdapter.Locker = shared.Locker()
		}
		if cfg.Store == config.StoreMemory {
			logger.Warn("slack: the routing store is memory, so every thread's agent, initiator, grants and session binding, and every open team review, are lost on a restart; installations run routing.store: valkey")
		}
		if err := slackAdapter.Start(ctx, facade); err != nil {
			return fmt.Errorf("start slack adapter: %w", err)
		}
		slackAdapter.Mount(publicMux)
		logger.Info("slack adapter started", "mode", cfg.Slack.Mode)
	}

	if cfg.OBO.Enabled {
		var slackEmail func(context.Context, string) (string, error)
		var onLinked func(context.Context, string, string)
		if slackAdapter != nil {
			slackEmail = slackAdapter.LookupUserEmail
			onLinked = slackAdapter.OnUserLinked
		}
		linker, closeLinker, err := buildOBOLinker(cfg.OBO, kube, logger, slackEmail, onLinked)
		if err != nil {
			return fmt.Errorf("build obo linker: %w", err)
		}
		defer func() {
			if err := closeLinker(); err != nil {
				logger.Warn("obo link store close", "error", err)
			}
		}()
		linker.RegisterRoutes(publicMux)
		// Wire the linker into the Slack adapter so dispatch mints a fresh human
		// muster token per turn for linked users (OBO). An unlinked user's turn
		// is aborted with a sign-in prompt; it never runs as the M2M
		// ServiceAccount identity.
		if slackAdapter != nil {
			slackAdapter.OBO = linker
			slackAdapter.URLElicitations = musterClient
			slackAdapter.MusterURL = cfg.OBO.MusterURL
			slackAdapter.ElicitationReturnURL = elicitationReturnURL
			publicMux.Get(slackchannel.ElicitationReturnPath, slackAdapter.HandleElicitationReturn)
		}
		logger.Info("obo linking routes mounted",
			"link_path", musterlink.LinkPath,
			"callback_path", musterlink.CallbackPath,
			"elicitation_return", elicitationReturnURL,
			"muster_url", cfg.OBO.MusterURL,
			"email_match", slackEmail != nil,
		)

		if cfg.OBO.ConnectorsEnabled && slackAdapter != nil {
			slackAdapter.ConnectorPrompts = true
			// The authorize modal reads the person's grant status from muster
			// (core_auth_status) and links every missing grant.
			slackAdapter.Grants = musterClient
			logger.Info("slack connector prompts enabled")
		}
	}

	if cfg.Workspaces.ToolsPrefix != "" && slackAdapter != nil {
		slackAdapter.Workspaces = workspaces.New(musterClient, cfg.Workspaces.ToolsPrefix)
		logger.Info("workspaces enabled", "tools_prefix", cfg.Workspaces.ToolsPrefix, "muster_url", cfg.OBO.MusterURL)
	}

	if cfg.Reviews.Enabled {
		// The team-review endpoint: a manager posts an ask as its own
		// ServiceAccount (verified through TokenReview); the Approve click calls
		// the manager's tool through muster as the clicking, linked member. The
		// same surface puts decisions to a person or a team (POST /decisions)
		// and holds conversations with a person (POST /conversations).
		kclient, err := kube.Clientset()
		if err != nil {
			return fmt.Errorf("team reviews: %w", err)
		}
		slackAdapter.Tools = musterClient
		reviewsHandler := &reviews.Handler{
			Logger:         logger,
			Auth:           &satoken.Authenticator{Reviews: kclient.AuthenticationV1().TokenReviews(), Audiences: []string{cfg.Reviews.ResolvedAudience()}},
			AllowedCallers: cfg.Reviews.AllowedCallers,
			Poster:         slackAdapter,
			Decisions:      slackAdapter,
			Conversations:  slackAdapter,
			Receipts:       routeStore,
			Groups:         slackAdapter,
		}
		reviewsHandler.Mount(publicMux)
		logger.Info("team-review endpoint mounted",
			"audience", cfg.Reviews.ResolvedAudience(),
			"allowed_callers", cfg.Reviews.AllowedCallers,
			"muster_url", cfg.OBO.MusterURL,
		)
	}

	if cfg.Refusals.Enabled {
		slackAdapter.RefusalWindow = cfg.Refusals.Window
		watcher, closeWatcher, err := refusalWatcher(cfg.Refusals, kube, slackAdapter, metrics, logger)
		if err != nil {
			return fmt.Errorf("egress refusals: %w", err)
		}
		defer closeWatcher()
		go watcher.Run(ctx)
		logger.Info("egress refusal notices enabled",
			"egress_service", cfg.Refusals.EgressService,
			"kagent_target", cfg.Refusals.KagentTarget,
			"window", cfg.Refusals.Window,
			"interval", cfg.Refusals.Interval,
		)
	}

	if cfg.A2A.Enabled {
		// The controller is spoken to as the person behind the turn only: the
		// forwarded Dex id_token is the sole credential. A turn without one is
		// refused instead of running as the gateway's machine identity.
		// A Session is started through agent-manager's start_session, as the
		// person: the checks every surface shares run there. Without OBO there
		// is no person to start it as, and no turn would run either. The
		// directory that names the roster's organizations also names the
		// organization of a public namespace for its start.
		organizations := organizationNames(ctx, kube, logger)
		var starter pkga2a.SessionStarter
		if musterClient != nil {
			starter = agentmanager.New(musterClient, cfg.A2A.AgentManagerToolsPrefix, agentmanager.Options{
				PlatformNamespaces: []string{cfg.A2A.Namespace},
				Directory:          organizations,
			})
		} else {
			logger.Warn("kagent client without obo: no Session can be started (agent-manager's start_session runs as the linked person)")
		}
		kagentClient, err := pkga2a.Dial(pkga2a.Config{
			Target:                  cfg.A2A.URL,
			Starter:                 starter,
			Organizations:           organizations,
			CAFile:                  cfg.A2A.CAFile,
			Namespace:               cfg.A2A.Namespace,
			FallbackIconURLTemplate: cfg.A2A.FallbackIconURLTemplate,
			Logger:                  logger,
		})
		if err != nil {
			return fmt.Errorf("kagent client: %w", err)
		}
		defer func() {
			if err := kagentClient.Close(); err != nil {
				logger.Warn("kagent client close", "error", err)
			}
		}()
		facade.Agent = kagentClient
		if slackAdapter != nil {
			slackAdapter.Models = kagentClient
			slackAdapter.Roster = kagentClient
			slackAdapter.AgentCards = kagentClient
		}
		logger.Info("kagent client enabled",
			"a2a_url", cfg.A2A.URL,
			"namespace", cfg.A2A.Namespace,
			"default_agent", cfg.A2A.DefaultAgent,
			"ca_file", cfg.A2A.CAFile,
			"agent_manager_tools_prefix", cfg.A2A.AgentManagerToolsPrefix,
		)
		if cfg.A2AServer.Enabled {
			if err := mountA2AServer(ctx, cfg.A2AServer, kagentClient, organizations, cfg.A2A.Namespace, publicMux, logger); err != nil {
				return fmt.Errorf("a2a server: %w", err)
			}
		}
	}

	// Everything an event, a resubscription and a replay need is wired now:
	// the adapter takes events and picks up the turns the previous process
	// left running from here.
	if slackAdapter != nil {
		slackAdapter.Open()
	}

	srv := server.New(server.Options{
		PublicAddress: cfg.ListenAddress,
		AdminAddress:  cfg.AdminAddress,
		Logger:        logger,
		Metrics:       metrics,
		Ready:         readiness(routeStore),
		Public:        publicMux,
	})

	err = srv.Run(ctx)
	stopSlack(slackAdapter, logger)
	return err
}

// stopSlack stops the Slack adapter, when one runs, once the servers have
// drained and before the deferred closes take the kagent client, the link
// store and the routing store away: a Slack turn the shutdown cuts short still
// posts its notice, and a stop-issued cancel still reaches the controller. The
// pod's termination grace has to cover the server drain plus this stop (both
// DefaultShutdownTimeout).
func stopSlack(a *slackchannel.Adapter, logger *slog.Logger) {
	if a == nil {
		return
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), server.DefaultShutdownTimeout)
	defer cancel()
	if err := a.Stop(stopCtx); err != nil {
		logger.Warn("slack adapter stop", "error", err)
	}
}

func newLogger(level string) *slog.Logger {
	var l slog.Level
	switch level {
	case "debug":
		l = slog.LevelDebug
	case "warn":
		l = slog.LevelWarn
	case "error":
		l = slog.LevelError
	default:
		l = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: l}))
}

func buildStore(cfg config.Config) (store.Store, error) {
	switch cfg.Store {
	case config.StoreMemory:
		return memory.New(), nil
	case config.StoreBolt:
		return boltstore.Open(cfg.BoltPath)
	case config.StoreValkey:
		password, err := valkeyPassword(cfg.Valkey)
		if err != nil {
			return nil, fmt.Errorf("valkey store: %w", err)
		}
		var tlsCfg *tls.Config
		if cfg.Valkey.TLS {
			tlsCfg = &tls.Config{MinVersion: tls.VersionTLS12, ServerName: cfg.Valkey.TLSServerName}
		}
		return valkeystore.New(valkeystore.Options{
			URL:       cfg.Valkey.URL,
			Username:  cfg.Valkey.Username,
			Password:  password,
			DB:        cfg.Valkey.DB,
			TLS:       tlsCfg,
			KeyPrefix: cfg.Valkey.KeyPrefix,
			Timeout:   cfg.Valkey.Timeout,
		})
	default:
		return nil, fmt.Errorf("unknown store %q", cfg.Store)
	}
}

// valkeyPassword is the store's password: the file when one is named (a Secret
// mount; surrounding whitespace trimmed), otherwise the environment's value.
func valkeyPassword(cfg config.ValkeyConfig) (string, error) {
	if cfg.PasswordFile == "" {
		return cfg.Password, nil
	}
	raw, err := os.ReadFile(cfg.PasswordFile)
	if err != nil {
		return "", fmt.Errorf("read password file: %w", err)
	}
	return strings.TrimSpace(string(raw)), nil
}

// buildOBOLinker constructs the muster account-linking Linker for Slack OBO. It
// returns a cleanup func that closes the link store (a no-op for the in-memory
// store). slackEmail is the anti-spoof email lookup; nil skips the email-match
// check at callback. onLinked is invoked after a successful link (nil to skip);
// the Slack adapter uses it to replace the sign-in prompt. The OAuth client_id
// and redirect URI are derived from CallbackBaseURL by musterlink (CIMD); an
// explicit cfg.ClientID overrides it.
func buildOBOLinker(cfg config.OBOConfig, kube *kubeClients, logger *slog.Logger,
	slackEmail func(context.Context, string) (string, error),
	onLinked func(ctx context.Context, slackUserID, email string),
) (*musterlink.Linker, func() error, error) {
	stateKey, err := os.ReadFile(cfg.StateKeyFile)
	if err != nil {
		return nil, nil, fmt.Errorf("read obo state key: %w", err)
	}

	store, cleanup, err := buildOBOStore(cfg, kube, logger)
	if err != nil {
		return nil, nil, err
	}

	linker, err := musterlink.New(musterlink.Config{
		BaseURL:          cfg.MusterURL,
		ClientID:         cfg.ClientID,
		ClientSecret:     cfg.ClientSecret,
		PublicBaseURL:    cfg.CallbackBaseURL,
		StateKey:         stateKey,
		MinTokenLifetime: cfg.MinTokenLifetime,
		Store:            store,
		SlackEmail:       slackEmail,
		OnLinked:         onLinked,
		Logger:           logger,
	})
	if err != nil {
		_ = cleanup()
		return nil, nil, err
	}
	closeAll := func() error {
		// Write the links the store has not taken yet before the store closes.
		if err := linker.Close(); err != nil {
			logger.Warn("obo: closing linker", "err", err)
		}
		return cleanup()
	}
	return linker, closeAll, nil
}

// shareSealInfo derives the key the thread rows' Session shares are
// sealed under from the link-store key, so neither secret is encrypted under
// the other's key.
const shareSealInfo = "klaus-gateway agent instance share token"

// buildShareSealer returns the sealer for the Session share a thread's
// collaborators run their turns through. Collaborators exist only with account
// linking, so without it there is none. A link store with no key (memory) gets
// a key for this process alone: a share stored before a restart then no longer
// opens, and the next collaborator turn mints a new one.
func buildShareSealer(cfg config.OBOConfig, logger *slog.Logger) (*seal.Sealer, error) {
	if !cfg.Enabled {
		return nil, nil
	}
	if cfg.ResolvedStore() == config.OBOStoreMemory {
		logger.Info("obo: the link store keeps no key, so thread shares are sealed under a key for this process only")
		return seal.Ephemeral()
	}
	key, err := os.ReadFile(cfg.StoreKeyFile)
	if err != nil {
		return nil, fmt.Errorf("read obo store key: %w", err)
	}
	return seal.Derive(key, shareSealInfo)
}

// buildOBOStore opens the link store cfg selects (see config.OBOConfig.Store)
// and returns it with its close func. The Secret backend is checked once here
// so a missing Secret or Role fails the start instead of leaving every user
// unlinked; when a bolt file is configured next to it, its links are imported
// first (the file is read, never written) so nobody signs in again after the
// move off the volume.
func buildOBOStore(cfg config.OBOConfig, kube *kubeClients, logger *slog.Logger) (musterlink.Store, func() error, error) {
	noop := func() error { return nil }
	switch backend := cfg.ResolvedStore(); backend {
	case config.OBOStoreMemory:
		return musterlink.NewMemStore(), noop, nil
	case config.OBOStoreBolt:
		key, err := os.ReadFile(cfg.StoreKeyFile)
		if err != nil {
			return nil, nil, fmt.Errorf("read obo store key: %w", err)
		}
		bs, err := musterlink.OpenBoltStore(cfg.StorePath, key, logger)
		if err != nil {
			return nil, nil, err
		}
		return bs, bs.Close, nil
	case config.OBOStoreSecret:
		key, err := os.ReadFile(cfg.StoreKeyFile)
		if err != nil {
			return nil, nil, fmt.Errorf("read obo store key: %w", err)
		}
		kclient, err := kube.Clientset()
		if err != nil {
			return nil, nil, fmt.Errorf("obo secret store: %w", err)
		}
		namespace := cfg.StoreSecretNamespace
		if namespace == "" {
			namespace = podNamespace()
		}
		ss, err := musterlink.NewSecretStore(kclient, key, musterlink.SecretStoreOptions{Namespace: namespace, Name: cfg.StoreSecretName}, logger)
		if err != nil {
			return nil, nil, err
		}
		if _, err := ss.Check(); err != nil {
			return nil, nil, fmt.Errorf("obo secret store: %w (the chart renders the Secret and a Role granting get/update/patch on it)", err)
		}
		importBoltLinks(cfg.StorePath, key, ss, logger)
		links, err := ss.Check()
		if err != nil {
			return nil, nil, fmt.Errorf("obo secret store: %w", err)
		}
		logger.Info("obo link store ready", "backend", backend, "secret", ss.Ref(), "links", links)
		return ss, noop, nil
	default:
		return nil, nil, fmt.Errorf("unknown obo store %q", backend)
	}
}

// importBoltLinks runs the one-time bolt -> Secret import when a bolt file is
// configured and present. A failure is logged, not fatal: the Secret backend
// works without it and the file stays for the next start to try again.
func importBoltLinks(path string, key []byte, dst *musterlink.SecretStore, logger *slog.Logger) {
	if path == "" {
		return
	}
	if _, err := os.Stat(path); err != nil {
		logger.Info("obo link store: no bolt file to import", "path", path)
		return
	}
	added, total, err := musterlink.ImportBoltFile(path, key, dst, logger)
	if err != nil {
		logger.Error("obo link store: bolt import failed", "path", path, "err", err)
		return
	}
	logger.Info("obo link store: imported links from bolt file", "path", path, "imported", added, "total", total, "secret", dst.Ref())
}

// podNamespace is the namespace this pod runs in per the mounted ServiceAccount
// token, or "default" outside a cluster.
func podNamespace() string {
	if ns, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace"); err == nil {
		if v := strings.TrimSpace(string(ns)); v != "" {
			return v
		}
	}
	return "default"
}

// refusalWatcher builds the egress refusal watcher: the egress pods read
// through the Kubernetes API, the kagent controller asked as this gateway's
// ServiceAccount, the notices posted by the Slack adapter.
func refusalWatcher(cfg config.RefusalsConfig, kube *kubeClients, notifier channels.RefusalNotifier, metrics *observability.Metrics, logger *slog.Logger) (*refusals.Watcher, func(), error) {
	kclient, err := kube.Clientset()
	if err != nil {
		return nil, nil, err
	}
	dclient, err := kube.Dynamic()
	if err != nil {
		return nil, nil, err
	}
	conn, err := grpc.NewClient(cfg.KagentTarget, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, nil, fmt.Errorf("dial kagent %s: %w", cfg.KagentTarget, err)
	}
	namespace, service, _ := strings.Cut(cfg.EgressService, "/")
	return &refusals.Watcher{
		Source:   &refusals.EgressPods{Client: kclient, Namespace: namespace, Service: service, Port: cfg.StatsPort, Path: cfg.MetricsPath},
		Sessions: &refusals.KagentSessions{Conn: conn, TokenFile: cfg.KagentTokenFile},
		Agents:   &refusals.KubeAgents{Client: dclient, Logger: logger},
		Notifier: notifier,
		AgentURL: cfg.AgentURLTemplate,
		Interval: cfg.Interval,
		Logger:   logger,
		Record:   metrics.RecordRefusal,
	}, func() { _ = conn.Close() }, nil
}

// organizationNames watches the organization namespaces, so the roster names
// their Agents by the organization and marks a public namespace's Agents, and
// their start names the organization. Without a Kubernetes client it returns
// nil: those Agents keep their namespace's label, and a public namespace's
// Agent does not start.
func organizationNames(ctx context.Context, kube *kubeClients, logger *slog.Logger) pkga2a.OrganizationNames {
	kclient, err := kube.Clientset()
	if err != nil {
		logger.Warn("organization namespaces are labelled by namespace: no Kubernetes client", "error", err)
		return nil
	}
	dir := orgnamespaces.New(kclient)
	dir.Start(ctx)
	return dir
}

// kubeClients builds the gateway's Kubernetes configuration and clients on the
// first ask, once, and hands the same ones to every feature that needs them. A
// gateway whose features never ask makes no Kubernetes access at all. A build
// that fails fails every ask the same way; each feature decides whether that
// stops the start.
type kubeClients struct {
	clientset func() (kubernetes.Interface, error)
	dynamic   func() (dynamic.Interface, error)
}

func newKubeClients(load func() (*rest.Config, error)) *kubeClients {
	config := sync.OnceValues(load)
	return &kubeClients{
		clientset: sync.OnceValues(func() (kubernetes.Interface, error) {
			cfg, err := config()
			if err != nil {
				return nil, err
			}
			return kubernetes.NewForConfig(cfg)
		}),
		dynamic: sync.OnceValues(func() (dynamic.Interface, error) {
			cfg, err := config()
			if err != nil {
				return nil, err
			}
			return dynamic.NewForConfig(cfg)
		}),
	}
}

// Clientset is the shared typed client.
func (k *kubeClients) Clientset() (kubernetes.Interface, error) { return k.clientset() }

// Dynamic is the shared dynamic client, built from the same configuration.
func (k *kubeClients) Dynamic() (dynamic.Interface, error) { return k.dynamic() }

// buildKubeConfig returns a *rest.Config using in-cluster config when running
// inside Kubernetes, falling back to the local kubeconfig otherwise.
func buildKubeConfig() (*rest.Config, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		if !errors.Is(err, rest.ErrNotInCluster) {
			return nil, err
		}
		loader := clientcmd.NewDefaultClientConfigLoadingRules()
		cc := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loader, &clientcmd.ConfigOverrides{})
		cfg, err = cc.ClientConfig()
		if err != nil {
			return nil, err
		}
	}
	return cfg, nil
}

// readiness returns 200 once the store is responsive: a store that can ping
// its server (valkey) is pinged, any other is listed.
func readiness(s store.Store) server.ReadinessFunc {
	return func(ctx context.Context) error {
		if p, ok := s.(interface{ Ping(context.Context) error }); ok {
			if err := p.Ping(ctx); err != nil {
				return fmt.Errorf("store: %w", err)
			}
			return nil
		}
		if _, err := s.List(ctx); err != nil {
			return fmt.Errorf("store: %w", err)
		}
		return nil
	}
}
