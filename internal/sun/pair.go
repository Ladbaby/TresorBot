package sun

// Sun-side pairing: one form that connects Sun to Tresor, plus the probe the
// dashboard shows before anything is written.
//
// Everything here is reachable only from the owner's own dashboard, behind the
// same session authentication as the rest of the API. The Tresor admin password
// typed into the form is used for that request, and once it works it is stored in
// sun.yaml so later dashboard actions ("Make reachable") keep working from any
// machine, including after a restart.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"

	"tresorbot/internal/config"
	"tresorbot/internal/couple"
	"tresorbot/internal/directchat"
	"tresorbot/internal/tresor"
)

// PairingState is what the Connect Tresor form shows before the operator types
// anything. The stored password is never part of it.
type PairingState struct {
	// GatewayURL is the address already on file, if any.
	GatewayURL string `json:"gateway_url,omitempty"`
	// SelfURL is where Sun listens, offered as the address Tresor should call.
	// Empty when the listener is wildcard and so not dialable as written.
	SelfURL string `json:"self_url,omitempty"`
	// Configured reports whether Sun already talks to a gateway.
	Configured bool `json:"configured"`
	// PasswordStored reports whether a Tresor admin password is on file.
	PasswordStored bool `json:"password_stored"`
	// ChatConfigured reports whether Sun answers chat itself.
	ChatConfigured bool `json:"chat_configured"`
	// CanPersist is false when Sun has no settings file to write, so the form
	// can say the pairing will not survive a restart.
	CanPersist bool `json:"can_persist"`
}

// PairingState reports the starting point for the Connect Tresor form.
func (a *Application) PairingState() any {
	c := a.currentConfig()
	return PairingState{
		GatewayURL:     c.GatewayURL,
		SelfURL:        sunBindURL(c),
		Configured:     c.GatewayURL != "" && c.IntegrationToken != "",
		PasswordStored: !isPlaceholderToken(c.TresorAdminPassword),
		ChatConfigured: a.localChatConfigured(),
		CanPersist:     c.ConfigPath != "",
	}
}

// ProbeResult is what a pairing would do: what Tresor holds now, and what Sun
// would write. Nothing is written when producing it.
type ProbeResult struct {
	Tresor tresor.ProbeResult `json:"tresor"`
	// PublicURL is the address Tresor will call Sun at.
	PublicURL string `json:"public_url"`
	// TokenState is "kept" or "generated": kept means addresses already handed
	// out keep working.
	TokenState string `json:"token_state"`
	// ChatWillBeConfigured reports whether Sun will answer chat itself after.
	ChatWillBeConfigured bool     `json:"chat_will_be_configured"`
	Warnings             []string `json:"warnings,omitempty"`
}

// ProbeTresor reads the gateway over the credentials typed into the form and
// reports what a pairing would change.
func (a *Application) ProbeTresor(ctx context.Context, rawURL, adminPassword string) (any, error) {
	client, normalized, err := gatewayClient(ctx, rawURL, adminPassword)
	if err != nil {
		return nil, err
	}
	c := a.currentConfig()
	res, err := client.Probe(ctx, a.botAliases())
	if err != nil {
		return nil, describeGatewayError(err, normalized)
	}
	out := ProbeResult{Tresor: res, PublicURL: a.publicURL(c, ""), TokenState: a.tokenPlan(c)}
	out.ChatWillBeConfigured = res.ProxyKeysSet
	if !res.ProxyKeysSet {
		out.Warnings = append(out.Warnings, "Tresor does not ask clients for an API key, so Sun will not be given one and will keep sending chat to an Earth. Set an API key in Tresor first if you want Sun to answer chat itself.")
	}
	if !isLoopbackHost(normalized) && couple.IsLoopbackURL(out.PublicURL) {
		out.Warnings = append(out.Warnings, "Tresor is on another machine, so it cannot call Sun at the local address shown. Type Sun's reachable HTTPS address in the Sun URL field.")
	}
	return out, nil
}

// ConnectTresor configures Sun and Tresor in one go and reports each step.
//
// The order matters: Sun's settings are written and applied first, so by the time
// Tresor routes a request into Sun the bridge endpoint and tokens already work. A
// failure on the Tresor side is reported and leaves Sun configured, because half
// a pairing is easier to finish than one that silently undid itself.
func (a *Application) ConnectTresor(ctx context.Context, rawURL, adminPassword, publicURL, downstreamID, outputModelID string) (any, error) {
	client, normalized, err := gatewayClient(ctx, rawURL, adminPassword)
	if err != nil {
		return nil, err
	}
	c := a.currentConfig()
	aliases := a.botAliases()

	// Read first: whether Tresor requires proxy keys decides whether chat settings
	// may be touched at all.
	probe, err := client.Probe(ctx, aliases)
	if err != nil {
		return nil, describeGatewayError(err, normalized)
	}

	report := &PairReport{OK: true}
	sunURL := a.publicURL(c, publicURL)
	if _, err := config.CheckEarthSunURL(sunURL); err != nil {
		return nil, errors.New("the Sun URL Tresor should call must be a full http or https address, and one on another machine needs HTTPS")
	}
	if !isLoopbackHost(normalized) && couple.IsLoopbackURL(sunURL) {
		// Tresor is elsewhere, so a local address would be a rule that can never
		// reach Sun. Better to stop here than to write a rule that silently fails.
		return nil, errors.New("Tresor is on another machine, so it cannot call Sun at that local address; type Sun's reachable HTTPS address in the Sun URL field")
	}
	report.SunURL = sunURL

	// Tokens: keep what is already there. Regenerating the access token would
	// invalidate every environment address derived from it, which is a silent
	// breakage the day after pairing.
	serviceToken := c.IntegrationToken
	controlToken := c.GatewayControlToken
	if isPlaceholderToken(serviceToken) {
		serviceToken = ""
	}
	if isPlaceholderToken(controlToken) {
		controlToken = ""
	}
	if serviceToken == "" {
		if serviceToken, err = newToken(); err != nil {
			return nil, err
		}
		report.add("created", "Generated a fresh access token for the bridge between Tresor and Sun.")
		if a.environments != nil {
			// Environment webhook addresses are derived from this token, so they
			// change the next time Sun starts. Saying so now is better than an
			// upstream suddenly posting to an address Sun no longer recognises.
			report.Warnings = append(report.Warnings, "Environment webhook addresses are derived from Sun's access token, so any you have already handed out will change after Sun restarts.")
		}
	}
	if controlToken == "" {
		if controlToken, err = newToken(); err != nil {
			return nil, err
		}
		report.add("created", "Generated a fresh control token for the bridge between Tresor and Sun.")
	}
	if controlToken == serviceToken {
		if controlToken, err = newToken(); err != nil {
			return nil, err
		}
	}
	if serviceToken == c.IntegrationToken && controlToken == c.GatewayControlToken {
		report.add("ok", "Kept Sun's existing access tokens so addresses already handed out keep working.")
	}

	fields := map[string]string{
		"gateway_url":           normalized,
		"integration_token":     serviceToken,
		"gateway_control_token": controlToken,
		"tresor_admin_password": adminPassword,
		"sun_public_url":        sunURL,
	}
	if probe.ProxyKeysSet {
		key := c.ChatAPIKey
		if key == "" {
			if key, err = newToken(); err != nil {
				return nil, err
			}
			// Putting a key into Tresor writes the whole list back, so Tresor keeps
			// the keys it already has and only gains Sun's.
			if _, err := client.AddProxyKey(ctx, key); err != nil {
				report.add("failed", "Could not add Sun's API key to Tresor: "+peerSentence(err))
				report.OK = false
				return report, nil
			}
			report.add("updated", "Gave Sun its own API key in Tresor.")
		}
		fields["chat_url"] = normalized
		fields["chat_api_key"] = key
		report.ChatConfigured = true
	} else if c.ChatURL != "" && c.ChatAPIKey != "" {
		// Chat was configured before and Tresor has since dropped its API keys.
		// Left alone, because adding a key now would turn authentication on in
		// Tresor unasked; the operator is told what that means.
		report.add("ok", "Left chat settings as they are: Tresor does not ask clients for an API key, so it will now accept chat from Sun without one.")
		report.ChatConfigured = true
	} else {
		report.add("ok", "Left chat settings alone: Tresor does not ask clients for an API key, so Sun keeps sending chat to an Earth.")
	}

	// Save before touching anything live, so a failed write leaves the running Sun
	// exactly as it was. The revision check is what stops this form from
	// overwriting an edit made to sun.yaml while the operator was typing.
	if c.ConfigPath == "" {
		report.add("ok", "Sun has no settings file, so this pairing will not survive a restart.")
	} else {
		revision, rerr := config.FileRevision(c.ConfigPath)
		if rerr != nil {
			report.add("failed", "Could not read Sun's settings file: "+rerr.Error())
			report.OK = false
			return report, nil
		}
		if _, _, uerr := config.UpdateSunSettings(c.ConfigPath, revision, fields); uerr != nil {
			report.add("failed", "Could not save Sun's settings: "+uerr.Error())
			report.OK = false
			return report, nil
		}
		report.add("updated", "Saved the Tresor connection in "+c.ConfigPath+".")
	}

	// Apply live, then write Tresor's side, so the first routed request already
	// finds a working bridge.
	next := c
	next.GatewayURL = normalized
	next.IntegrationToken = serviceToken
	next.GatewayControlToken = controlToken
	next.TresorAdminPassword = adminPassword
	next.SunPublicURL = sunURL
	if report.ChatConfigured {
		next.ChatURL = normalized
		next.ChatAPIKey = fields["chat_api_key"]
	}
	if err := a.applyConfig(next); err != nil {
		// The settings file is already correct, so a restart applies this pairing.
		report.add("failed", "Saved the connection, but Sun could not start using it until it restarts: "+err.Error())
		report.OK = false
		return report, nil
	}
	report.add("ok", "Sun now accepts bot traffic from Tresor.")

	version, changed, note, perr := client.EnsureBridgePlugin(ctx)
	if perr != nil {
		report.add("failed", "Could not install or enable the bridge in Tresor: "+peerSentence(perr))
		report.OK = false
		return report, nil
	}
	switch {
	case changed:
		report.add("created", "Installed the bridge in Tresor (version "+version+").")
	case note != "":
		report.add("ok", note+".")
	default:
		report.add("ok", "Tresor already runs the bridge (version "+version+").")
	}

	rule, created, rerr := client.EnsureBridgeRule(ctx, tresor.BridgeConfig{SunURL: sunURL, ServiceToken: serviceToken, ControlToken: controlToken}, aliases)
	if rerr != nil {
		report.add("failed", "Could not write the routing rule in Tresor: "+peerSentence(rerr))
		report.OK = false
		return report, nil
	}
	report.RuleID = rule.ID
	if created {
		report.add("created", "Created a routing rule that sends "+plural(len(aliases), "bot", "bots")+" into Sun.")
	} else {
		report.add("updated", "Updated the existing routing rule so it covers "+plural(len(aliases), "bot", "bots")+".")
	}

	connector := strings.Join(aliases, ", ")
	if downstreamID != "" && outputModelID != "" {
		made, skipped, aerr := client.EnsureAliases(ctx, aliases, downstreamID, outputModelID)
		if aerr != nil {
			report.add("failed", "Could not create model names in Tresor: "+peerSentence(aerr))
			report.OK = false
			return report, nil
		}
		if len(made) > 0 {
			report.add("created", "Made "+plural(len(made), "bot name", "bot names")+" selectable as a model, answered by "+outputModelID+": "+strings.Join(made, ", ")+".")
		}
		if len(skipped) > 0 {
			report.add("ok", "Already selectable as a model: "+strings.Join(skipped, ", ")+".")
		}
	} else if len(probe.NeedsAlias) > 0 {
		report.Warnings = append(report.Warnings, "These bot names cannot be selected as a model yet: "+connector+". Pick a model in the form and connect again, or add them in Tresor by hand.")
	}
	return report, nil
}

// PairReport is the outcome of a pairing, as a list of steps an operator reads.
type PairReport struct {
	OK             bool         `json:"ok"`
	Steps          couple.Steps `json:"steps"`
	Warnings       []string     `json:"warnings,omitempty"`
	SunURL         string       `json:"sun_url,omitempty"`
	RuleID         string       `json:"rule_id,omitempty"`
	ChatConfigured bool         `json:"chat_configured"`
}

func (r *PairReport) add(action, detail string) {
	r.Steps.Add(action, detail)
}

// gatewayClient validates the typed address and credentials and returns a client
// proven to answer. One cheap read happens here so a wrong password or address
// is reported as such and never reaches a write step.
func gatewayClient(ctx context.Context, rawURL, adminPassword string) (*tresor.Client, string, error) {
	normalized := strings.TrimRight(strings.TrimSpace(rawURL), "/")
	if normalized == "" {
		return nil, "", errors.New("enter the Tresor address, for example http://127.0.0.1:11510")
	}
	if err := config.CheckGatewayURL(normalized); err != nil {
		if strings.HasPrefix(strings.ToLower(normalized), "http://") {
			return nil, "", errors.New("Tresor is on another machine, so its address has to be HTTPS")
		}
		return nil, "", errors.New("enter the Tresor address as a full URL, for example https://host:port")
	}
	if strings.TrimSpace(adminPassword) == "" {
		return nil, normalized, errors.New("enter Tresor's admin password")
	}
	client, err := tresor.New(tresor.Config{BaseURL: normalized, AdminPassword: adminPassword})
	if err != nil {
		return nil, normalized, err
	}
	if _, err := client.RuntimeConfig(ctx); err != nil {
		return nil, normalized, describeGatewayError(err, normalized)
	}
	return client, normalized, nil
}

// describeGatewayError turns a failed admin call into the sentence the form
// should show, telling a refused password from an address that did not answer.
func describeGatewayError(err error, base string) error {
	var se *tresor.StatusError
	if errors.As(err, &se) {
		if se.Status == http.StatusUnauthorized || se.Status == http.StatusForbidden {
			return errors.New("Tresor refused that admin password")
		}
		return errors.New("Tresor refused the request: " + peerSentence(err))
	}
	if errors.Is(err, tresor.ErrNotConfigured) {
		return errors.New("enter the Tresor address, for example http://127.0.0.1:11510")
	}
	return fmt.Errorf("nothing answered at %s; check the address and that Tresor is running", base)
}

// peerSentence is the readable reason out of a Tresor refusal.
func peerSentence(err error) string {
	var se *tresor.StatusError
	if errors.As(err, &se) && se.PeerMessage != "" {
		return se.PeerMessage
	}
	return err.Error()
}

// currentConfig is the settings in force, which pairing replaces while running.
func (a *Application) currentConfig() config.Config {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.cfg
}

// localChatConfigured reports whether a chat worker is running.
func (a *Application) localChatConfigured() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.localchat != nil
}

// botAliases lists the enabled non-worker bot aliases: the names a chat client
// selects a bot by. The built-in Worker is not routable, it only runs tasks.
func (a *Application) botAliases() []string {
	bots, err := a.store.ListBots()
	if err != nil {
		log.Printf("pairing could not list bots: %v", err)
		return nil
	}
	var out []string
	for _, b := range bots {
		if !b.Enabled || b.IsWorker() {
			continue
		}
		out = append(out, b.Alias)
	}
	return tresor.SortedAliases(out)
}

// publicURL is the address Tresor should call Sun at: the operator's field, else
// the saved override, else Sun's own address when that is dialable.
func (a *Application) publicURL(c config.Config, override string) string {
	if v := strings.TrimRight(strings.TrimSpace(override), "/"); v != "" {
		return v
	}
	return sunBindURL(c)
}

// tokenPlan says whether a pairing would keep or regenerate Sun's tokens, so the
// probe can say that existing addresses are about to change.
func (a *Application) tokenPlan(c config.Config) string {
	if isPlaceholderToken(c.IntegrationToken) || isPlaceholderToken(c.GatewayControlToken) {
		return "generated"
	}
	return "kept"
}

// isPlaceholderToken reports whether a token is absent or still carries a value
// from the shipped example, meaning no operator ever chose one.
func isPlaceholderToken(v string) bool { return couple.IsPlaceholder(v) }

func newToken() (string, error) { return couple.RandomHex(32) }

// sunBindURL is where Tresor should call Sun: an explicit sun_public_url wins,
// otherwise the bind address with a wildcard listener rewritten to loopback,
// because a wildcard address is not something another service can dial.
func sunBindURL(c config.Config) string {
	if v := strings.TrimRight(strings.TrimSpace(c.SunPublicURL), "/"); v != "" {
		return v
	}
	return "http://" + loopbackBind(c.BindAddr)
}

// loopbackBind rewrites a wildcard listener to loopback so the address is one
// another service on this machine can dial.
func loopbackBind(addr string) string {
	for _, prefix := range []string{"0.0.0.0:", "[::]:", ":::"} {
		if strings.HasPrefix(addr, prefix) {
			return "127.0.0.1:" + strings.TrimPrefix(addr, prefix)
		}
	}
	return addr
}

func isLoopbackHost(rawURL string) bool { return couple.IsLoopbackURL(rawURL) }

// applyConfig swaps Sun's live settings: the bridge endpoint, the chat worker and
// the gateway admin client. A failure returns without changing anything.
func (a *Application) applyConfig(next config.Config) error {
	if err := next.ValidateIntegration(); err != nil {
		return err
	}
	registry, service, err := a.integration(next)
	if err != nil {
		return err
	}
	// The chat worker is built before the live one is touched, so a bad chat
	// address leaves the previous worker answering rather than leaving chat broken.
	var chat *localChat
	if chatCfg, ok := directChatConfig(next); ok {
		client, cerr := directchat.New(chatCfg)
		if cerr != nil {
			return fmt.Errorf("chat settings were saved but Sun cannot use them: %w", cerr)
		}
		chat = newLocalChat(a.store, client, log.Printf)
	}
	a.mu.Lock()
	old := a.localchat
	a.localchat = chat
	a.cfg = next
	a.mu.Unlock()
	if service != nil {
		a.bridgeService.Store(service)
	}
	if registry != nil {
		a.registry.Store(registry)
	}
	if old != nil {
		// Closed before the new worker wakes, so two workers never claim the same
		// queued turn.
		old.Close()
	}
	if chat != nil {
		a.dispatch.setLocalChat(true)
	}
	a.refreshTresorAdmin(next)
	a.dispatch.Wake()
	if chat != nil {
		chat.Wake()
	}
	return nil
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}
