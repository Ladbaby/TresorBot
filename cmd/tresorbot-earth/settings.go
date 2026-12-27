package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"tresorbot/internal/agent"
	"tresorbot/internal/agents"
	"tresorbot/internal/config"
	"tresorbot/internal/contracts"
	"tresorbot/internal/earth"
	"tresorbot/internal/earthexec"
	"tresorbot/internal/runnertransport"
)

// settingsState captures settings per assignment, never changes an active executor.
type settingsState struct {
	mu         sync.RWMutex
	cfg        config.Config
	connected  bool
	connection string
	client     *earth.Client
	// adapters is shared by every snapshot: the pool owns processes, while each
	// snapshot freezes the configuration a turn runs with.
	adapters *agents.Pool
	// tools is the one loopback gateway for this Earth.
	tools *earthexec.ToolGateway
	// enrolled is nudged when a pairing wrote new Sun credentials, so the runner
	// loop drops its current connection and starts one with the new credentials.
	enrolled chan struct{}
}

// enrolledCh is the channel the runner loop waits on between attempts.
func (s *settingsState) enrolledCh() <-chan struct{} { return s.enrolled }

// setClient records the current Earth client so a settings save can nudge it.
func (s *settingsState) setClient(c *earth.Client) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.client = c
}

func (s *settingsState) snapshot() config.Config { s.mu.RLock(); defer s.mu.RUnlock(); return s.cfg }

// pool returns the shared adapter runtime.
func (s *settingsState) pool() *agents.Pool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.adapters
}

func (s *settingsState) workspace() string {
	c := s.snapshot()
	if !filepath.IsAbs(c.DefaultWorkspace) {
		return ""
	}
	info, e := os.Stat(c.DefaultWorkspace)
	if e != nil || !info.IsDir() {
		return ""
	}
	return c.DefaultWorkspace
}

// defaultAdapter is the adapter this Earth runs when the bot elected none. It
// is reported at hello so Sun can fill it in at claim time, and it is only
// offered when an adapter with that name is actually installed: advertising one
// that is not there would turn a clear refusal into a failed task later.
func (s *settingsState) defaultAdapter() string {
	name := strings.TrimSpace(s.snapshot().DefaultAdapter)
	if name == "" {
		return ""
	}
	dir, err := config.AgentsDir()
	if err != nil {
		return ""
	}
	installed, _, err := agents.Discover(dir)
	if err != nil {
		return ""
	}
	for _, a := range installed {
		if a.Name == name {
			return name
		}
	}
	return ""
}

func (s *settingsState) connectionChanged(connected bool, state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.connected = connected
	s.connection = state
}
func (s *settingsState) SnapshotExecutor() earth.Executor {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return &settingsState{cfg: s.cfg, adapters: s.adapters, tools: s.tools}
}
func (s *settingsState) Execute(ctx context.Context, a contracts.Assign, progress func(int, string) error, started func(agent.Progress)) (agent.Result, error) {
	c := s.snapshot()
	if err := c.ValidateEarthRuntime(); err != nil {
		return agent.Result{}, err
	}
	var input runnertransport.ExecutionInput
	var bot struct {
		Workspace string `json:"workspace"`
	}
	if json.Unmarshal(a.Input, &input) != nil || json.Unmarshal(input.Snapshot, &bot) != nil {
		return agent.Result{}, errors.New("invalid execution workspace snapshot")
	}
	info, e := os.Stat(bot.Workspace)
	if !filepath.IsAbs(bot.Workspace) || e != nil || !info.IsDir() {
		return agent.Result{}, errors.New("task workspace must be an existing absolute directory on Earth")
	}
	ex := earthexec.New(earthexec.Config{
		StateDir:    c.StateDir,
		SunURL:      c.SunURL,
		RunnerID:    c.RunnerID,
		RunnerToken: c.RunnerToken,
		Adapters:    s.pool(),
		Tools:       s.tools,
	})
	return ex.Execute(ctx, a, progress, started)
}

// advertisedAdapters reports the adapters this Earth can run, in the wire shape
// Sun stores. It degrades to an empty list rather than failing the connection.
func (s *settingsState) advertisedAdapters(ctx context.Context) ([]contracts.RunnerAdapter, error) {
	pool := s.pool()
	if pool == nil {
		return nil, nil
	}
	list, err := pool.Adapters(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]contracts.RunnerAdapter, 0, len(list))
	for _, a := range list {
		out = append(out, contracts.RunnerAdapter{
			Name:         a.Name,
			Version:      a.Version,
			DisplayName:  a.DisplayName,
			Healthy:      a.Healthy,
			Capabilities: a.Capabilities,
		})
	}
	return out, nil
}

// Steer delivers a mid-run update to one running assignment on this Earth.
//
// The pool is reached, not the executor wrapper: the live session belongs to
// the pool for the whole Earth process, and the settings snapshot a turn was
// launched with does not own it.
func (s *settingsState) Steer(ctx context.Context, assignmentID, text string) error {
	pool := s.pool()
	if pool == nil {
		return errors.New("agent adapters are not configured")
	}
	return pool.Steer(ctx, assignmentID, text)
}
