package sun

import (
	"context"
	"sync"

	"tresorbot/internal/scheduler"
	"tresorbot/internal/store"
)

// dispatchLoop wakes on committed work or runner activity, not execution timers.
// Connectivity never releases an occupied slot or replaces an assignment.
type dispatchLoop struct {
	store            *store.Store
	transport        scheduler.Transport
	cancelAssignment func(context.Context, store.Assignment) error
	cleanupGateway   func(context.Context) error
	// handlesLocally reports whether Sun will answer this bot's queued chat turn
	// itself. Without it the dispatcher and the local worker race for the same
	// row, and whichever wins decides whether the user's message is answered by
	// the bot they picked or by an Earth they did not. Read under mu because
	// pairing with Tresor can turn local chat on while Sun is running.
	mu             sync.RWMutex
	handlesLocally func(botID string) bool
	wake           chan struct{}
	cleanupWake    chan struct{}
	cleanupDone    chan struct{}
	cancel         context.CancelFunc
	done           chan struct{}
	once           sync.Once
}

// setLocalChat records whether Sun answers chat itself. Kept behind a method so
// the dispatcher's readers never hold a stale function value.
func (d *dispatchLoop) setLocalChat(on bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if on {
		d.handlesLocally = func(string) bool { return true }
	} else {
		d.handlesLocally = nil
	}
}

func (d *dispatchLoop) locally(botID string) bool {
	d.mu.RLock()
	fn := d.handlesLocally
	d.mu.RUnlock()
	return fn != nil && fn(botID)
}

func newDispatchLoop(s *store.Store, t scheduler.Transport, cancelAssignment func(context.Context, store.Assignment) error, cleanup ...func(context.Context) error) *dispatchLoop {
	ctx, cancel := context.WithCancel(context.Background())
	d := &dispatchLoop{store: s, transport: t, cancelAssignment: cancelAssignment, wake: make(chan struct{}, 1), cancel: cancel, done: make(chan struct{})}
	if len(cleanup) > 0 {
		d.cleanupGateway = cleanup[0]
	}
	d.cleanupWake = make(chan struct{}, 1)
	d.cleanupDone = make(chan struct{})
	go d.runCleanup(ctx)
	go d.run(ctx)
	return d
}
func (d *dispatchLoop) Wake() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}
func (d *dispatchLoop) Close() { d.once.Do(d.cancel); <-d.done; <-d.cleanupDone }

// External revocation must not block delivery of runner cancellation or unrelated
// queue progress. One joined worker retains durable retries on future wakes.
func (d *dispatchLoop) runCleanup(ctx context.Context) {
	defer close(d.cleanupDone)
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.cleanupWake:
			if d.cleanupGateway != nil {
				_ = d.cleanupGateway(ctx)
			}
		}
	}
}
func (d *dispatchLoop) run(ctx context.Context) {
	defer close(d.done)
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.wake:
			d.pass(ctx)
		}
	}
}
func (d *dispatchLoop) pass(ctx context.Context) {
	select {
	case d.cleanupWake <- struct{}{}:
	default:
	}
	runners, err := d.store.ListRunners()
	if err != nil {
		return
	}
	for _, r := range runners {
		if r.Revoked || !d.transport.Available(r.ID) {
			continue
		}
		assignments, err := d.store.CurrentRunnerAssignments(r.ID)
		if err != nil {
			continue
		}
		for _, a := range assignments {
			if a.CancelRequested && a.State != "completed" && a.State != "failed" && a.State != "cancelled" && d.cancelAssignment != nil {
				_ = d.cancelAssignment(ctx, a.Assignment)
			}
		}
	}
	bots, err := d.store.ListBots()
	if err != nil {
		return
	}
	s := scheduler.Scheduler{Store: d.store, Transport: d.transport}
	for _, b := range bots {
		if d.locally(b.ID) {
			s.LocalBots = append(s.LocalBots, b.ID)
		}
	}
	// First present each available runner with the tasks it can claim: SendToEarth
	// pins and unowned defaults (e.g. runner-less bots like the Worker). This runs
	// before the bot-default loop so a pin wins before default dispatch consumes
	// the bot's single active slot.
	for _, r := range runners {
		if ctx.Err() != nil {
			return
		}
		if r.Revoked || !d.transport.Available(r.ID) {
			continue
		}
		for {
			if _, err := s.DispatchNextForRunner(ctx, r.ID); err != nil {
				break
			}
		}
	}
	for _, b := range bots {
		if ctx.Err() != nil {
			return
		}
		if !b.Enabled || b.RunnerID == "" {
			continue
		}
		// A locally-answered bot is not skipped: DispatchNext withholds only its
		// chat turns (Sun's local chat worker claims those), while cron ticks,
		// webhooks and delegated children still go to its Earth.
		// A bot may run several tasks at once (the Worker runs hundreds), so keep
		// claiming while it has room. ErrConflict is the stop condition: the bot is
		// at its max_concurrency, so further passes cannot help.
		for {
			if ctx.Err() != nil {
				return
			}
			if _, err := s.DispatchNext(ctx, b.ID, b.RunnerID); err != nil {
				break
			}
		}
	}
}
