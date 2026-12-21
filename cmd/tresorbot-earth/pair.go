package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/google/uuid"
	"tresorbot/internal/config"
	"tresorbot/internal/earthui"
	"tresorbot/internal/sunadmin"
)

// pairEarth is the server side of the dashboard's Connect to Sun form.
//
// It signs in to Sun with the typed password, reuses this Earth's existing
// registration when Sun still lists it, otherwise registers a new one, and
// writes the result into earth.yaml. Nothing is written until Sun has answered
// with a working credential: a mistyped address must not leave an Earth that
// cannot start.
func (s *settingsState) pairEarth(ctx context.Context, path string, req earthui.PairRequest) (any, error) {
	client, err := sunadmin.New(req.SunURL)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.AdminPassword) == "" {
		return nil, errors.New("enter Sun's admin password")
	}
	if err := client.Login(ctx, req.AdminPassword); err != nil {
		return nil, err
	}
	defer client.Close(context.Background())

	// A second Earth pairing with the same name would show up as a duplicate and
	// split assignments between two machines, so an existing registration is reused
	// when Sun still lists it unrevoked.
	earthID := s.snapshot().RunnerID
	reused := false
	if _, err := uuid.Parse(earthID); err == nil {
		runners, lerr := client.Runners(ctx)
		if lerr != nil {
			return nil, lerr
		}
		for _, r := range runners {
			if r.ID == earthID && !r.Revoked {
				reused = true
				break
			}
		}
	}
	if !reused {
		name := strings.TrimSpace(req.EarthName)
		if name == "" {
			name, _ = os.Hostname()
		}
		if name == "" {
			name = "Earth"
		}
		earthID, err = client.CreateRunner(ctx, name)
		if err != nil {
			return nil, err
		}
	}

	credential, err := client.IssueCredential(ctx, earthID)
	if err != nil {
		return nil, err
	}

	// Sun is ready to accept this Earth, so now the settings file changes.
	revision, err := config.FileRevision(path)
	if err != nil {
		return nil, err
	}
	sunURL := strings.TrimRight(strings.TrimSpace(req.SunURL), "/")
	fields := map[string]string{
		"sun_url":      sunURL,
		"runner_id":    credential.RunnerID,
		"runner_token": credential.RunnerToken,
	}
	if _, _, err := config.UpdateEarthEnrollment(path, revision, fields); err != nil {
		return nil, err
	}

	if err := s.enroll(fields); err != nil {
		return nil, err
	}
	message := "This Earth is now connected to Sun and will start working shortly."
	if reused {
		message = "This Earth is now reconnected to Sun and will start working shortly."
	}
	return map[string]any{
		"earth_id":   credential.RunnerID,
		"sun_url":    sunURL,
		"reused":     reused,
		"generation": credential.Generation,
		"message":    message,
	}, nil
}

// enroll applies newly written pairing to this running Earth: the in-memory
// settings, the tool gateway's credentials, and the runner loop.
func (s *settingsState) enroll(fields map[string]string) error {
	s.mu.Lock()
	s.cfg.SunURL = fields["sun_url"]
	s.cfg.RunnerID = fields["runner_id"]
	s.cfg.RunnerToken = fields["runner_token"]
	tools := s.tools
	notify := s.enrolled
	s.mu.Unlock()
	if tools != nil {
		if err := tools.Update(fields["sun_url"], fields["runner_id"], fields["runner_token"]); err != nil {
			return fmt.Errorf("the new connection was saved but Earth could not use it: %w", err)
		}
	}
	// Woken rather than called: the runner loop rebuilds itself on its own
	// goroutine, so this request returns as soon as the file is safely written.
	select {
	case notify <- struct{}{}:
	default:
	}
	return nil
}
