// Package scheduler connects durable queue claims to a caller-provided runner transport.
// Sun does not install a production transport until Earth connections are available.
package scheduler

import (
	"context"
	"errors"

	"tresorbot/internal/store"
)

var ErrUnavailable = errors.New("runner transport unavailable")

type Transport interface {
	Available(runnerID string) bool
	Dispatch(context.Context, store.Assignment) error
}
type Scheduler struct {
	Store     *store.Store
	Transport Transport
	// LocalBots are bots whose chat turns are answered by Sun itself. Their queued
	// chat turns must not be claimed by a runner, or the same message gets two
	// answers. Non-chat work for the same bot (a cron tick, a webhook) still runs
	// on an Earth and is not withheld.
	LocalBots []string
}

func (s Scheduler) DispatchNext(ctx context.Context, botID, runnerID string) (store.Assignment, error) {
	if err := ctx.Err(); err != nil {
		return store.Assignment{}, err
	}
	if s.Transport == nil || !s.Transport.Available(runnerID) {
		return store.Assignment{}, ErrUnavailable
	}
	// A locally-answered bot still has Earth work: cron ticks, webhooks, delegated
	// children. Only its chat turns belong to Sun's local chat worker.
	var assignment store.Assignment
	var err error
	if containsString(s.LocalBots, botID) {
		assignment, err = s.Store.ClaimNextNonChat(botID, runnerID)
	} else {
		assignment, err = s.Store.ClaimNext(botID, runnerID)
	}
	if err != nil {
		return assignment, err
	}
	if err = s.Transport.Dispatch(ctx, assignment); err != nil {
		// A failed send may already have reached Earth. Never release or automatically retry.
		return assignment, errors.Join(err, s.Store.SetTaskState(assignment.TaskID, "dispatching", "needs_attention"))
	}
	return assignment, nil
}

func containsString(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

// DispatchNextForRunner claims and dispatches the next task eligible for a
// specific runner (SendToEarth pins and unowned defaults), regardless of the
// bot's configured default runner.
func (s Scheduler) DispatchNextForRunner(ctx context.Context, runnerID string) (store.Assignment, error) {
	if err := ctx.Err(); err != nil {
		return store.Assignment{}, err
	}
	if s.Transport == nil || !s.Transport.Available(runnerID) {
		return store.Assignment{}, ErrUnavailable
	}
	assignment, err := s.Store.ClaimNextForRunner(runnerID, s.LocalBots...)
	if err != nil {
		return assignment, err
	}
	if err = s.Transport.Dispatch(ctx, assignment); err != nil {
		return assignment, errors.Join(err, s.Store.SetTaskState(assignment.TaskID, "dispatching", "needs_attention"))
	}
	return assignment, nil
}
