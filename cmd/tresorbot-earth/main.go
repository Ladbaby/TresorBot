package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
	"tresorbot/internal/agents"
	"tresorbot/internal/agents/hostjs"
	"tresorbot/internal/config"
	"tresorbot/internal/earth"
	"tresorbot/internal/earthexec"
	"tresorbot/internal/earthjournal"
	"tresorbot/internal/earthui"
	"tresorbot/internal/ownerauth"
)

var version = "dev"

func main() {
	if e := run(os.Args[1:]); e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}
func run(a []string) error {
	// `agent` manages the adapter catalogue and needs no config, so it is
	// dispatched before flag parsing: its own subcommands have their own flags.
	if len(a) > 0 && a[0] == "agent" {
		return runAgent(a[1:])
	}
	f := flag.NewFlagSet("tresorbot-earth", flag.ContinueOnError)
	p := f.String("config", "", "YAML config path")
	c := f.Bool("check-config", false, "validate config and exit")
	v := f.Bool("version", false, "print version and exit")
	if e := f.Parse(a); e != nil {
		return e
	}
	if f.NArg() != 0 {
		return fmt.Errorf("unexpected arguments: %v", f.Args())
	}
	if *v {
		fmt.Println(version)
		return nil
	}
	if *p == "" {
		return fmt.Errorf("--config is required")
	}
	cfg, e := config.Load(*p, "earth")
	if e != nil {
		return e
	}
	if cfg.LegacyAgents {
		log.Printf("earth.yaml uses node_path/pi_path/pi_cli_path/pi_tools; these still work but should move under agents.settings.pi")
	}
	if *c {
		fmt.Println("config ok")
		return nil
	}
	if cfg.UIDisabled {
		if e = cfg.ValidateEarthRuntime(); e != nil {
			return e
		}
	}
	if e = cfg.EnsureEarthWorkspace(); e != nil {
		return fmt.Errorf("create default Earth workspace: %w", e)
	}
	if e = os.MkdirAll(cfg.StateDir, 0755); e != nil {
		return e
	}
	journal, e := earthjournal.Open(filepath.Join(cfg.StateDir, "earth.db"), journalCapacity(config.AgentsMaxSessions))
	if e != nil {
		return e
	}
	defer journal.Close()
	agentsDir, e := config.AgentsDir()
	if e != nil {
		return e
	}
	// The host ships inside this binary, so there is nothing to install for Earth
	// itself to run. Only adapters are fetched, and only the ones a user chooses.
	hostDir := filepath.Join(cfg.StateDir, "agent-host")
	hostEntry, e := hostjs.Materialize(hostDir)
	if e != nil {
		return fmt.Errorf("extract agent host: %w", e)
	}
	pool, e := agents.NewPool(agents.PoolConfig{
		Entry: hostEntry,
		// The MCP bridge ships with Earth too, not with each adapter: it adapts
		// this binary's tool gateway to MCP, so it must version with the binary.
		MCPPath:       hostjs.MCPPath(hostDir),
		AgentsDir:     agentsDir,
		StateDir:      hostDir,
		Hosts:         config.AgentsHosts,
		MaxSessions:   config.AgentsMaxSessions,
		CancelTimeout: config.AgentsCancelTimeout,
		Logf:          log.Printf,
	})
	if e != nil {
		return fmt.Errorf("agent adapters: %w", e)
	}
	defer pool.Close(context.Background())
	gateway, e := earthexec.NewToolGateway(context.Background(), cfg.SunURL, cfg.RunnerID, cfg.RunnerToken)
	if e != nil {
		return fmt.Errorf("tool gateway: %w", e)
	}
	defer gateway.Close()
	settings := &settingsState{cfg: cfg, connection: "disconnected", adapters: pool, tools: gateway, enrolled: make(chan struct{}, 1)}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	// The setup page comes up before any Sun connection, because pairing is done
	// through it. A headless Earth is the other way round: it has nobody to type
	// into a page, so an incomplete configuration is a startup error.
	results := make(chan error, 2)
	var server *http.Server
	if !cfg.UIDisabled {
		if e := cfg.ValidateEarthRuntime(); e != nil {
			// Reported on the page, not fatal: this is exactly the state an operator
			// is in before pairing.
			settings.connectionChanged(false, e.Error())
		}
		sessions, err := ownerauth.Open(filepath.Join(cfg.StateDir, "earth-owner.db"), cfg.AdminPassword)
		if err != nil {
			return err
		}
		defer sessions.Close()
		opts := settings.uiOptions(*p)
		opts.Auth = sessions
		opts.Pair = func(ctx context.Context, req earthui.PairRequest) (any, error) {
			return settings.pairEarth(ctx, *p, req)
		}
		listener, err := net.Listen("tcp", cfg.BindAddr)
		if err != nil {
			return err
		}
		server = &http.Server{Handler: earthui.New(opts), ReadHeaderTimeout: 10 * time.Second}
		log.Printf("Earth setup: http://%s", listener.Addr())
		go func() {
			err := server.Serve(listener)
			if errors.Is(err, http.ErrServerClosed) {
				err = nil
			}
			results <- err
		}()
		defer func() {
			shutdown, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			_ = server.Shutdown(shutdown)
		}()
	} else if e := cfg.ValidateEarthRuntime(); e != nil {
		return e
	}

	// One runner loop instead of one connection: pairing can write new credentials
	// while the process runs, so the connection is rebuilt whenever the current
	// ones stop working or a new pairing arrives.
	runnerDone := make(chan struct{})
	go func() {
		defer close(runnerDone)
		runRunner(ctx, settings, journal)
	}()

	select {
	case <-ctx.Done():
		e = nil
	case e = <-results:
	}
	cancel()
	<-runnerDone
	if errors.Is(e, context.Canceled) {
		return nil
	}
	return e
}

// runRunner keeps this Earth connected for as long as it has credentials.
//
// It is a loop rather than a single connection because pairing happens while the
// process is already running: a new Sun address, runner id or token has to take
// effect without an operator restarting the service. Between attempts it waits
// for either a new pairing or a short backoff, so a revoked credential is not
// retried in a tight loop.
func runRunner(ctx context.Context, settings *settingsState, journal *earthjournal.Journal) {
	for ctx.Err() == nil {
		c := settings.snapshot()
		if err := c.ValidateEarthRuntime(); err != nil {
			// Unpaired: wait for the setup page to finish pairing.
			if !waitForEnrollment(ctx, settings) {
				return
			}
			continue
		}
		client, err := earth.New(earth.Options{SunURL: c.SunURL, RunnerID: c.RunnerID, Token: c.RunnerToken, Journal: journal, Executor: settings, DefaultWorkspace: settings.workspace, ConnectionChanged: settings.connectionChanged, ValidateRuntime: settings.validateRuntime, Adapters: settings.advertisedAdapters, DefaultAdapter: settings.defaultAdapter, Logf: log.Printf})
		if err != nil {
			log.Printf("Earth cannot connect: %v", err)
			settings.connectionChanged(false, err.Error())
			if !waitOrBackoff(ctx, settings) {
				return
			}
			continue
		}
		settings.setClient(client)
		// A pairing that lands mid-run stops the current connection so the loop
		// rebuilds it with the new credentials; RefreshSettings on the old client
		// would just retry the old ones.
		runCtx, stopRun := context.WithCancel(ctx)
		paired := make(chan struct{})
		go func() {
			select {
			case <-settings.enrolledCh():
				close(paired)
				stopRun()
			case <-runCtx.Done():
			}
		}()
		err = client.Run(runCtx)
		stopRun()
		settings.setClient(nil)
		if ctx.Err() != nil {
			return
		}
		select {
		case <-paired:
			// A new pairing arrived: rebuild at once with the new credentials.
			continue
		default:
		}
		if err != nil {
			log.Printf("Earth lost its Sun connection: %v", err)
			settings.connectionChanged(false, err.Error())
		}
		if !waitOrBackoff(ctx, settings) {
			return
		}
	}
}

// waitForEnrollment blocks until a pairing arrives or Earth is shut down.
func waitForEnrollment(ctx context.Context, settings *settingsState) bool {
	select {
	case <-ctx.Done():
		return false
	case <-settings.enrolledCh():
		return true
	}
}

// waitOrBackoff waits a few seconds before reconnecting, but wakes at once when
// a new pairing arrives so the operator does not wait out the delay.
func waitOrBackoff(ctx context.Context, settings *settingsState) bool {
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-settings.enrolledCh():
		return true
	case <-timer.C:
		return true
	}
}

// journalCapacity sizes the durable assignment journal. A wide fleet can have
// many admitted assignments between acknowledgements, so the capacity follows
// the configured session ceiling instead of a fixed 1000.
func journalCapacity(maxSessions int) int {
	if maxSessions < 1000 {
		return 1000
	}
	return maxSessions * 2
}
