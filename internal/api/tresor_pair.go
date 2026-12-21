package api

// Pairing endpoints: the Connect Tresor form's actions.
//
// These are server-side calls to Tresor's admin API, made on behalf of the owner
// already signed in to Sun's dashboard. Probe reads and reports; Connect writes
// Sun's own settings and then Tresor's plugin, rule and aliases. Both
// authenticate to Tresor with the password typed into the form, never a stored
// value, so a mistyped address cannot be probed with the old password by accident.

import (
	"context"
	"net/http"
	"time"
)

func (a *API) tresorPairing(w http.ResponseWriter, r *http.Request, parts []string) {
	if len(parts) != 2 || r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	if a.o.Pairing == nil {
		writeErr(w, 503, "pairing is unavailable in this build")
		return
	}
	var in struct {
		URL           string `json:"url"`
		AdminPassword string `json:"admin_password"`
		PublicURL     string `json:"public_url"`
		DownstreamID  string `json:"downstream_id"`
		OutputModelID string `json:"output_model_id"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.URL == "" || in.AdminPassword == "" {
		writeErr(w, 400, "Tresor URL and admin password are both required")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	var (
		v   any
		err error
	)
	switch parts[1] {
	case "probe":
		v, err = a.o.Pairing.ProbeTresor(ctx, in.URL, in.AdminPassword)
	case "connect":
		v, err = a.o.Pairing.ConnectTresor(ctx, in.URL, in.AdminPassword, in.PublicURL, in.DownstreamID, in.OutputModelID)
	default:
		writeErr(w, 404, "not found")
		return
	}
	if err != nil {
		// Every failure here is something the operator can fix by changing what
		// they typed or what the other service holds, so it is a 4xx with the
		// sentence the form should show.
		writeErr(w, 400, err.Error())
		return
	}
	respond(w, v, nil)
}

// tresorPairingState serves what the Connect Tresor form shows before the
// operator types anything. The stored password is never returned.
func (a *API) tresorPairingState(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, "method not allowed")
		return
	}
	if a.o.PairingState == nil {
		writeErr(w, 503, "pairing is unavailable in this build")
		return
	}
	respond(w, a.o.PairingState(), nil)
}
