// Package sun composes durable owner services. Runner transport is deliberately separate.
package sun

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"tresorbot/internal/api"
	"tresorbot/internal/bottools"
	"tresorbot/internal/bridge"
	"tresorbot/internal/channels"
	"tresorbot/internal/config"
	"tresorbot/internal/directchat"
	"tresorbot/internal/environments"
	"tresorbot/internal/gateway"
	"tresorbot/internal/memory"
	"tresorbot/internal/ownerauth"
	"tresorbot/internal/runnertransport"
	"tresorbot/internal/store"
	"tresorbot/internal/tresor"
)

type Application struct {
	Handler  http.Handler
	store    *store.Store
	memory   *memory.Store
	bottools *bottools.Handler
	// bridge is the environment tool catalog, created lazily by newTools so the
	// Application literal does not need to know whether environments are enabled.
	bridge       *environmentBridge
	sessions     *ownerauth.Store
	hub          *runnertransport.Hub
	dispatch     *dispatchLoop
	followups    *followUpPump
	environments *environments.Manager
	// channels runs channel rounds. Nil when the channel schema could not be
	// reached at startup; the API then answers 503 rather than half-working.
	channels *channels.Service

	// mu guards the pairing-swappable pieces and the current config snapshot.
	// The Connect Tresor and Connect to Sun forms replace these while Sun runs,
	// so every consumer reads them under this lock instead of capturing copies.
	mu        sync.RWMutex
	cfg       config.Config
	localchat *localChat
	// bridgeService is the handler mounted at /integration/; nil means no
	// integration is configured (404) rather than no route (404 from the mux).
	bridgeService atomic.Pointer[bridge.Service]
	// registry is the current active gateway registry, consulted by cleanup.
	registry atomic.Pointer[gateway.Registry]
	// tresorClient and tresorPipeline are the current gateway admin client and
	// bridge pipeline, read by the dashboard's Make reachable action.
	tresorClient   atomic.Pointer[tresor.Client]
	tresorPipeline atomic.Value // string

	closeOnce sync.Once
	closeErr  error
}

func Open(c config.Config) (*Application, error) {
	if err := c.ValidateIntegration(); err != nil {
		return nil, err
	}
	if c.Role != "" && c.Role != "sun" {
		return nil, fmt.Errorf("Sun requires sun configuration")
	}
	if c.DBPath == "" || c.MemoryRoot == "" {
		return nil, fmt.Errorf("Sun requires database and memory paths")
	}
	s, err := store.Open(c.DBPath)
	if err != nil {
		return nil, fmt.Errorf("open task store: %w", err)
	}
	// Seed the built-in Worker bot and guarantee it is a contact of every
	// enabled bot before any request is served.
	if err = s.EnsureWorkerForAll(); err != nil {
		s.Close()
		return nil, fmt.Errorf("seed worker: %w", err)
	}
	m, err := memory.Open(c.MemoryRoot, func(botID string) (bool, error) {
		b, err := s.GetBot(botID)
		if err != nil {
			return false, err
		}
		if !b.Enabled {
			return false, store.ErrDisabled
		}
		return b.SharedWrite, nil
	})
	if err != nil {
		s.Close()
		return nil, fmt.Errorf("open memory: %w", err)
	}
	if err = s.RecoverActiveTasks(); err != nil {
		m.Close()
		s.Close()
		return nil, fmt.Errorf("recover tasks: %w", err)
	}
	if err = s.RecoverDirectParents(); err != nil {
		m.Close()
		s.Close()
		return nil, fmt.Errorf("recover direct parents: %w", err)
	}
	if err = s.RecoverOrphanedChildren(); err != nil {
		m.Close()
		s.Close()
		return nil, fmt.Errorf("recover orphaned children: %w", err)
	}
	authPath := c.DBPath + ".owner-sessions.db"
	if c.DBPath == ":memory:" {
		authPath = ":memory:"
	}
	sessions, err := ownerauth.Open(authPath, c.AdminPassword)
	if err != nil {
		m.Close()
		s.Close()
		return nil, fmt.Errorf("open owner sessions: %w", err)
	}
	// bottools is replaced by newTools() once environments are open, because the
	// bridge needs the Application it belongs to. It is set here so any path that
	// runs before that point still has a working handler.
	app := &Application{store: s, memory: m, sessions: sessions, bottools: bottools.New(s, m), cfg: c}
	registry, service, err := app.integration(c)
	if err != nil {
		sessions.Close()
		m.Close()
		s.Close()
		return nil, err
	}
	// Registered through pointers so pairing can swap them while Sun runs. The
	// cleanup closure resolves the registry at call time for the same reason.
	if registry != nil {
		app.registry.Store(registry)
	}
	if service != nil {
		app.bridgeService.Store(service)
	}
	// A settled task can be a delegated child whose answer the follow-up pump
	// owes a conversation, so the same nudge wakes both workers. app.followups
	// is read at call time because the pump is built after the hub.
	app.hub = runnertransport.New(runnertransport.Options{Store: s, Reconciler: reconcileStore{s}, Changed: func() { app.dispatch.Wake(); app.followups.Wake() }, Disconnected: func(id string) { app.dispatch.Wake() }, Instructions: app.earthInstructions})
	app.dispatch = newDispatchLoop(s, app.hub, func(ctx context.Context, a store.Assignment) error {
		return app.hub.Cancel(ctx, a.RunnerID, a.ID, a.Epoch)
	}, func(ctx context.Context) error {
		if r := app.registry.Load(); r != nil {
			return r.Cleanup(ctx)
		}
		return nil
	})
	// Inputs come up after the store, recovery and the dispatcher, because intake
	// admits tasks and the reply pump reads settled ones. A failure here is logged
	// and the subsystem stays off: a missing node binary or a broken input
	// catalogue must not stop the owner's dashboard from starting.
	// Chat is answered here, not on an Earth. A bot is a conversation identity; an
	// Earth runs work that needs a machine. When no chat endpoint is configured the
	// worker stays nil and every turn is dispatched to a runner exactly as before,
	// so an existing deployment is unchanged.
	if chatCfg, ok := directChatConfig(c); ok {
		client, cerr := directchat.New(chatCfg)
		if cerr != nil {
			log.Printf("chat will be sent to an Earth: %v", cerr)
			app.localchat = nil
		} else {
			app.localchat = newLocalChat(s, client, log.Printf)
			// Everything that can produce work must know chat is Sun's to answer:
			// the dispatcher so it does not hand the turn to a runner, and the
			// admission path so a new message wakes the worker immediately.
			app.dispatch.setLocalChat(true)
			app.dispatch.Wake()
		}
	}
	// Admission wakes both workers. The dispatcher handles queued work and the
	// chat worker answers turns; waking only the dispatcher left a fresh message
	// waiting up to a couple of seconds for the chat worker's own sweep, which the
	// user experiences as the bot being slow to start typing.
	wakeAll := func() {
		app.dispatch.Wake()
		app.wakeChat()
	}
	// Channels decide who answers an owner's message and assemble the transcript
	// each member reads; the answers themselves still go through the ordinary
	// chat pipeline, so wakeAll is all the round worker needs.
	app.channels, err = channels.Open(channels.Options{Store: s, Wake: wakeAll, Logf: log.Printf})
	if err != nil {
		log.Printf("channels disabled: %v", err)
		app.channels = nil
	}
	app.environments, err = environments.Open(environments.OptionsFromConfig(c, s, wakeAll))
	if err != nil {
		log.Printf("environments disabled: %v", err)
		app.environments = nil
	}
	// A delegated answer that outlives the turn that asked for it is handed back
	// to the conversation here. Without it a long task finishes and nobody is told.
	// The pump runs even with no environments configured: a direct conversation
	// still needs its results queued for the next request, and that path uses no
	// environment at all.
	var intake *environments.Intake
	if app.environments != nil {
		intake = app.environments.Intake
	}
	app.followups = newFollowUpPump(s, intake, log.Printf)
	// Rebuilt now that environments may exist: this is the handler every path
	// shares, and it must carry the tool bridge or the meta-tools would claim no
	// environments are enabled.
	app.bottools = app.newTools()

	// The dashboard can make a bot routable in Tresor. This is the only place the
	// gateway is contacted: no bot tool may change routing, because that would let a
	// bot widen its own reach. When Tresor is not on this machine the dashboard says
	// so plainly instead of offering an action that cannot work.
	app.refreshTresorAdmin(c)

	h := api.New(s, m, api.Options{OwnerAuth: sessions, AdminPassword: c.AdminPassword, BindAddr: c.BindAddr, MemoryRoot: c.MemoryRoot, RunnerStatus: app.hub.Status, RunnerChanged: app.hub.Invalidate, TasksChanged: app.dispatch.Wake, Environments: app.environments, EnvironmentsDir: environmentDir(c), Tresor: app.tresorAdminGetter(), Pairing: app, PairingState: app.PairingState, Channels: app.channels})
	mux := http.NewServeMux()
	// Mounted unconditionally so a pair made after startup is reachable without a
	// restart; no integration configured answers 404 not_configured.
	mux.Handle("/integration/", app.integrationHandler())
	if app.environments != nil {
		mux.Handle(environments.IngressPrefix, app.environments.Ingress)
	}
	mux.Handle("/api/runner/tools/", app.nativeTools())
	mux.Handle("/api/runner/connect", app.hub)
	mux.Handle("/", h)
	app.Handler = mux
	// Retry durable cleanup after restart even before a runner reconnects.
	app.dispatch.Wake()
	if app.environments != nil {
		app.environments.Start(context.Background())
	}
	return app, nil
}

// wakeChat nudges the current chat worker, if any.
func (a *Application) wakeChat() {
	a.mu.RLock()
	l := a.localchat
	a.mu.RUnlock()
	if l != nil {
		l.Wake()
	}
}

// integrationHandler serves the current integration service, or 404 when none
// is configured. The pointer read per request is what makes a pairing that
// happens after startup take effect.
func (a *Application) integrationHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := a.bridgeService.Load()
		if s == nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"not_configured","message":"not_configured","retryable":false}}`))
			return
		}
		s.ServeHTTP(w, r)
	})
}

// IngressHandler serves only the webhook ingress prefix, for the optional
// dedicated listener.
//
// A separate listener exists so the port an upstream posts to can be exposed to
// the internet without exposing the owner dashboard and the integration bridge: a
// listener that mounted the full handler would quietly undo that, so this one
// answers 404 for everything else.
func (a *Application) IngressHandler() http.Handler {
	mux := http.NewServeMux()
	if a.environments != nil {
		mux.Handle(environments.IngressPrefix, a.environments.Ingress)
	}
	return mux
}

// tresorAdmin reaches the model gateway so the dashboard can register a bot.
//
// Everything here is optional. A Sun without Tresor beside it is a working system
// whose bots are routed by hand, so an unreachable gateway disables one dashboard
// button rather than failing to start.
//
// Two sources are consulted in order: the values the Connect Tresor form stored
// (gateway_url + tresor_admin_password), then Tresor's own config file beside
// Sun, which is how deployments predating the form were wired. The result is
// stored on the Application so the dashboard always uses the current pair.
func (a *Application) refreshTresorAdmin(c config.Config) {
	a.mu.Lock()
	a.cfg = c
	a.mu.Unlock()
	a.tresorClient.Store(nil)
	a.tresorPipeline.Store("")
	var cfg tresor.Config
	if c.GatewayURL != "" && c.TresorAdminPassword != "" {
		cfg = tresor.Config{BaseURL: c.GatewayURL, AdminPassword: c.TresorAdminPassword}
	} else {
		path := c.TresorConfigPath
		if path == "" {
			path = tresor.DefaultConfigPath
		}
		fromFile, err := tresor.ConfigFromFile(path)
		if err != nil {
			log.Printf("Tresor routing cannot be managed from the dashboard: %v", err)
			return
		}
		cfg = fromFile
	}
	client, err := tresor.New(cfg)
	if err != nil {
		log.Printf("Tresor routing cannot be managed from the dashboard: %v", err)
		return
	}
	a.tresorClient.Store(client)
	// The pipeline is only worth building when Sun actually has an access token and
	// a control token: without them there is nothing for a created rule to call, so
	// this is not a problem worth logging on a Sun that was never paired.
	if isPlaceholderToken(c.IntegrationToken) || isPlaceholderToken(c.GatewayControlToken) {
		return
	}
	pipeline, err := tresor.PipelineJSON(sunPublicURL(c), c.IntegrationToken, c.GatewayControlToken)
	if err != nil {
		// A rule can still be updated without a pipeline, so this only blocks creating
		// one from scratch; the client is still worth having.
		log.Printf("Tresor cannot create a routing rule for you: %v", err)
		return
	}
	a.tresorPipeline.Store(pipeline)
}

// tresorAdminGetter returns the current admin client and pipeline as a getter so
// the dashboard reads the values in force at click time, not at startup.
func (a *Application) tresorAdminGetter() func() (api.TresorAdmin, string) {
	return func() (api.TresorAdmin, string) {
		var out api.TresorAdmin
		if c := a.tresorClient.Load(); c != nil {
			out = c
		}
		pipeline, _ := a.tresorPipeline.Load().(string)
		return out, pipeline
	}
}

// sunPublicURL is where Tresor should call Sun, decided in one place so the
// dashboard's pairing form and the routing rule cannot disagree.
func sunPublicURL(c config.Config) string { return sunBindURL(c) }

// directChatConfig decides whether Sun can answer a chat itself.
//
// The endpoint is Tresor's HTTP root and the key is an ordinary proxy key: this
// is a client request, not the integration's signed control channel. Both must be
// present, because half a configuration is a mistake worth reporting rather than
// a reason to silently fall back to an Earth.
func directChatConfig(c config.Config) (directchat.Config, bool) {
	if c.ChatURL == "" && c.ChatAPIKey == "" {
		return directchat.Config{}, false
	}
	return directchat.Config{BaseURL: c.ChatURL, APIKey: c.ChatAPIKey}, true
}

func (a *Application) Close() error {
	a.closeOnce.Do(func() {
		// Inputs stop first: the host holds upstream connections and in-flight
		// admissions that read the store, so tearing the store down underneath them
		// would turn an orderly shutdown into a burst of misleading errors.
		var environmentsErr error
		if a.environments != nil {
			ctx, cancel := context.WithTimeout(context.Background(), environmentsShutdownTimeout)
			environmentsErr = a.environments.Close(ctx)
			cancel()
		}
		hubErr := a.hub.Close()
		// Channel rounds admit chat turns, so they stop before the chat worker does:
		// a round still asking a member would otherwise be abandoned mid-turn.
		if a.channels != nil {
			a.channels.Close()
		}
		// Chat stops before the store closes: an answer being written must finish
		// or be abandoned, not race the database shutting down. The follow-up pump
		// is in the same position, and stops after the inputs so it cannot admit a
		// turn against an intake that is already shut.
		a.followups.Close()
		a.mu.Lock()
		chat := a.localchat
		a.localchat = nil
		a.mu.Unlock()
		if chat != nil {
			chat.Close()
		}
		a.dispatch.Close()
		a.closeErr = errors.Join(environmentsErr, hubErr, a.sessions.Close(), a.memory.Close(), a.store.Close())
	})
	return a.closeErr
}

// environmentsShutdownTimeout bounds adapter shutdown. An adapter that ignores its stop
// notification is killed rather than allowed to hold Sun open.
const environmentsShutdownTimeout = 20 * time.Second

// environmentDir reports the input catalogue path for the dashboard, without requiring
// inputs to be enabled.
func environmentDir(c config.Config) string {
	if c.Environments != nil && c.Environments.Dir != "" {
		return c.Environments.Dir
	}
	dir, err := environments.Dir()
	if err != nil {
		return ""
	}
	return dir
}
