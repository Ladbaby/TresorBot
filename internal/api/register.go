package api

// Registering a bot with the model gateway.
//
// A bot reaches Sun only because Tresor routes its alias into the bridge. Nothing
// in TresorBot can tell whether that is true: an unrouted bot is created, enabled,
// listed, and then answers every message with no instructions and no memory,
// because Tresor sent the request to the model directly. This endpoint closes that
// gap from the dashboard, where the owner is already standing when they create a
// bot.
//
// It is deliberately not a bot tool. Letting a bot edit routing would let it widen
// its own reach, which is exactly the escalation the owner ruled out.

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"tresorbot/internal/tresor"
)

func (a *API) registerBot(w http.ResponseWriter, r *http.Request, botID string) {
	var q struct {
		DryRun bool `json:"dry_run"`
	}
	// An empty body is a real request: register for real. Only an explicit true is a
	// preview, so a caller that forgets the field does not silently get a no-op.
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&q)
	}
	var client TresorAdmin
	var pipeline string
	if a.o.Tresor != nil {
		client, pipeline = a.o.Tresor()
	}
	if client == nil {
		writeErr(w, 503, "Tresor was not found on this machine, so routing cannot be checked. Start Tresor beside Sun, or add the bot's alias to the TresorBot rule by hand.")
		return
	}
	bot, err := a.s.GetBot(botID)
	if err != nil {
		respond(w, nil, err)
		return
	}
	// A generous bound: these are local admin calls, but Tresor may be busy writing
	// its config. The dashboard shows progress rather than hanging indefinitely.
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	report, err := client.Register(ctx, tresor.Request{
		Alias:        bot.Alias,
		PipelineJSON: pipeline,
		DryRun:       q.DryRun,
	})
	if err != nil {
		writeErr(w, 502, err.Error())
		return
	}
	respond(w, report, nil)
}
