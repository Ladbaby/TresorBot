package tresor

// Pairing operations: everything Sun needs to make a running Tresor route bots
// into this Sun, using the same admin API Tresor's own CLI and dashboard use.
//
// Every write here is additive or idempotent, the same rule the per-bot
// "Make reachable" path follows: an existing rule's other steps and fields are
// carried through untouched, an installed plugin is never replaced with a
// different version, and a bot alias that already maps to a model is left alone.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ProbeResult describes the state of a Tresor relevant to pairing, without
// writing anything. The dashboard renders it before the operator commits.
type ProbeResult struct {
	PluginInstalled bool   `json:"plugin_installed"`
	PluginActive    bool   `json:"plugin_active"`
	PluginVersion   string `json:"plugin_version,omitempty"`
	// LatestVersion is the newest bridge published for Tresor, when that could be
	// looked up. The probe stays useful without it: an already-installed bridge
	// still routes, and an install attempt resolves the release itself.
	LatestVersion string `json:"latest_version,omitempty"`
	// Rule reports whether a rule already runs the bridge, and RuleID names it.
	BridgeRuleID string   `json:"bridge_rule_id,omitempty"`
	RuleRouted   []string `json:"rule_routed,omitempty"`
	RuleEnabled  bool     `json:"rule_enabled"`
	// RoutedBots lists the bot aliases the bridge rule already routes.
	RoutedBots []string `json:"routed_bots,omitempty"`
	// Missing lists the bot aliases the bridge rule does not route yet.
	Missing []string `json:"missing,omitempty"`
	// HasAlias reports, per bot alias, whether Tresor already maps it to a model.
	AliasKnown []string `json:"alias_known,omitempty"`
	// NeedsAlias lists bot aliases that have neither an alias group nor match a
	// downstream's output model id, so a chat client naming them finds nothing.
	NeedsAlias []string `json:"needs_alias,omitempty"`
	// ProxyKeysSet reports whether Tresor requires proxy API keys. Chat settings
	// are only written when it does; otherwise adding a key would turn auth on.
	ProxyKeysSet bool `json:"proxy_keys_set"`
	// Models lists the model ids an alias could point at, for the form's picker.
	Models []ModelOption `json:"models,omitempty"`
	// Warnings are sentences for the operator.
	Warnings []string `json:"warnings,omitempty"`
}

// ModelOption is one selectable downstream model for new aliases.
type ModelOption struct {
	DownstreamID   string `json:"downstream_id"`
	DownstreamName string `json:"downstream_name"`
	OutputModelID  string `json:"output_model_id"`
}

// Probe reads Tresor's configuration. aliases are the bot aliases to check.
func (c *Client) Probe(ctx context.Context, aliases []string) (ProbeResult, error) {
	res := ProbeResult{}
	cfg, err := c.RuntimeConfig(ctx)
	if err != nil {
		return res, err
	}
	res.ProxyKeysSet = len(cfg.ProxyAPIKeys) > 0

	pkgs, err := c.Packages(ctx)
	if err != nil {
		return res, err
	}
	for _, p := range pkgs {
		if p.ID == BridgePluginID {
			res.PluginInstalled = true
			res.PluginActive = p.Active
			res.PluginVersion = p.Version
		}
	}
	// Only the version number is read here, so the form can say what an install
	// would bring in. A failure to reach GitHub is not a probe failure: the
	// operator can still connect, and the install step reports the real problem
	// if it turns out to need the download.
	if latest, lerr := latestPublishedBridge(ctx, &http.Client{Timeout: 20 * time.Second}); lerr == nil {
		res.LatestVersion = latest.Version
	} else {
		res.Warnings = append(res.Warnings, "Could not check which bridge version is published: "+lerr.Error())
	}

	rules, err := c.Rules(ctx)
	if err != nil {
		return res, err
	}
	for _, r := range rules {
		if _, ok := r.BridgeStep(); !ok {
			continue
		}
		res.BridgeRuleID = r.ID
		res.RuleEnabled = r.IsEnabled
		res.RuleRouted = append([]string{}, r.PatternModels...)
		break
	}
	missing := map[string]bool{}
	if res.BridgeRuleID != "" {
		for _, a := range aliases {
			if !hasString(res.RuleRouted, a) {
				res.Missing = append(res.Missing, a)
				missing[a] = true
			} else {
				res.RoutedBots = append(res.RoutedBots, a)
			}
		}
	} else {
		res.Missing = append(res.Missing, aliases...)
		for _, a := range aliases {
			missing[a] = true
		}
	}

	groups, err := c.AliasGroups(ctx)
	if err != nil {
		return res, err
	}
	known := map[string]bool{}
	for _, g := range groups {
		known[g.InputModelID] = true
	}
	downstreams, err := c.Downstreams(ctx)
	if err != nil {
		return res, err
	}
	outputModels := map[string]bool{}
	for _, d := range downstreams {
		if !d.IsEnabled {
			continue
		}
		for _, m := range d.OutputModelIDs {
			outputModels[m] = true
			res.Models = append(res.Models, ModelOption{DownstreamID: d.ID, DownstreamName: d.Name, OutputModelID: m})
		}
	}
	for _, a := range aliases {
		if known[a] || outputModels[a] {
			res.AliasKnown = append(res.AliasKnown, a)
		} else {
			res.NeedsAlias = append(res.NeedsAlias, a)
		}
	}
	return res, nil
}

// Packages lists installed plugin packages.
func (c *Client) Packages(ctx context.Context) ([]Package, error) {
	var out []Package
	if err := c.do(ctx, http.MethodGet, "/api/plugin-packages", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// EnablePackage turns an installed package version on.
func (c *Client) EnablePackage(ctx context.Context, id, version string) error {
	return c.do(ctx, http.MethodPost, "/api/plugin-packages/enabled", map[string]any{"id": id, "version": version, "enabled": true}, nil)
}

// InstallPackage uploads a package as a map of relative file paths.
func (c *Client) InstallPackage(ctx context.Context, files map[string]string) error {
	return c.do(ctx, http.MethodPost, "/api/plugin-packages/install", map[string]any{"files": files}, nil)
}

// EnsureBridgePlugin makes sure the bridge plugin is installed and active,
// returning the version now in force.
//
// An installed, active version is kept and used, even when a newer one is
// published: changing it is the operator's call, and Tresor refuses to replace
// an id@version it already holds. When nothing usable is installed, the newest
// published bundle is resolved from the plugin repository's latest release and
// installed through Tresor's own install-remote endpoint, so Tresor performs
// the download, digest check and activation exactly as it does for an operator
// typing the URL in.
func (c *Client) EnsureBridgePlugin(ctx context.Context) (version string, changed bool, note string, err error) {
	pkgs, err := c.Packages(ctx)
	if err != nil {
		return "", false, "", err
	}
	for _, p := range pkgs {
		if p.ID != BridgePluginID {
			continue
		}
		if p.Active {
			return p.Version, false, note, nil
		}
		if err := c.EnablePackage(ctx, p.ID, p.Version); err != nil {
			return "", false, "", err
		}
		return p.Version, true, fmt.Sprintf("enabled the installed %s %s", BridgePluginID, p.Version), nil
	}
	bundle, err := FindLatestBridge(ctx)
	if err != nil {
		return "", false, "", err
	}
	// Verified before Tresor is asked: the bundle Sun read is the bundle the
	// release says it is, and Tresor re-checks the same digest on arrival.
	if err := c.InstallBridgeBundle(ctx, bundle); err != nil {
		return "", false, "", err
	}
	return bundle.Version, true, fmt.Sprintf("installed %s %s", BridgePluginID, bundle.Version), nil
}

// InstallBridgeBundle asks Tresor to install a published bundle by URL, pinned
// to the digest the release publishes. Tresor downloads the file, verifies it
// against that digest and enables the package in one step.
func (c *Client) InstallBridgeBundle(ctx context.Context, bundle BridgeBundle) error {
	return c.do(ctx, http.MethodPost, "/api/plugin-packages/install-remote", map[string]any{
		"url":    bundle.URL,
		"sha256": bundle.Digest,
		// expect_id refuses a URL that serves a different package before anything
		// is written or enabled.
		"expect_id": bundle.ID,
	}, nil)
}

// BridgeConfig is what the bridge plugin's rule step must carry.
type BridgeConfig struct {
	SunURL       string
	ServiceToken string
	ControlToken string
}

// EnsureBridgeRule makes Tresor route the given bot aliases into this Sun.
//
// When a bridge rule exists its bridge step's config is refreshed in place and
// missing aliases are appended to pattern_models; nothing else about the rule
// changes. Otherwise a rule is created with the corrected pipeline keys.
func (c *Client) EnsureBridgeRule(ctx context.Context, cfg BridgeConfig, aliases []string) (Rule, bool, error) {
	if cfg.SunURL == "" || cfg.ServiceToken == "" || cfg.ControlToken == "" {
		return Rule{}, false, errors.New("tresor: the bridge needs a Sun URL and both tokens")
	}
	if cfg.ControlToken == cfg.ServiceToken {
		return Rule{}, false, errors.New("tresor: service and control tokens must differ")
	}
	rule, found, err := c.BridgeRule(ctx)
	if err != nil {
		return Rule{}, false, err
	}
	if !found {
		pipeline, err := PipelineJSON(cfg.SunURL, cfg.ServiceToken, cfg.ControlToken)
		if err != nil {
			return Rule{}, false, err
		}
		payload := Rule{
			Name:               RuleName,
			PatternPath:        "*",
			PatternModels:      append([]string{}, aliases...),
			PipelineConfig:     pipeline,
			IsEnabled:          true,
			MatchFormat:        []string{},
			MatchDownstreamFmt: []string{},
			MatchDownstreams:   []string{},
		}
		var created Rule
		if err := c.do(ctx, http.MethodPost, "/api/rules", payload, &created); err != nil {
			return Rule{}, false, err
		}
		return created, true, nil
	}

	updated := rule
	steps, err := decodeSteps(rule.PipelineConfig)
	if err != nil {
		return Rule{}, false, err
	}
	idx := rule.bridgeStepIndex()
	if idx < 0 {
		return Rule{}, false, errors.New("tresor: bridge rule has no bridge step")
	}
	step := steps[idx]
	if raw, ok := step["id"]; !ok || string(raw) == `""` || string(raw) == "null" {
		id, _ := json.Marshal(uuid.NewString())
		step["id"] = id
	}
	config, _ := json.Marshal(map[string]string{
		"sun_url":       cfg.SunURL,
		"service_token": cfg.ServiceToken,
		"control_token": cfg.ControlToken,
	})
	step["config"] = config
	steps[idx] = step
	encoded, err := json.Marshal(steps)
	if err != nil {
		return Rule{}, false, err
	}
	updated.PipelineConfig = string(encoded)
	for _, a := range aliases {
		if !updated.HasModel(a) {
			updated.PatternModels = append(updated.PatternModels, a)
		}
	}
	// The PUT handler preserves fields that arrive empty, but pattern_models,
	// match_format and the downstream filters are all sent as-is so an operator's
	// narrowing is never silently widened or cleared.
	var out Rule
	if err := c.do(ctx, http.MethodPut, "/api/rules/"+rule.ID, updated, &out); err != nil {
		return Rule{}, false, err
	}
	// false: the rule already existed and was updated, not created.
	return out, false, nil
}

// decodeSteps parses a rule's stored pipeline_config JSON string into generic
// step objects, preserving fields this package does not know about.
func decodeSteps(raw string) ([]map[string]json.RawMessage, error) {
	var steps []map[string]json.RawMessage
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	if err := json.Unmarshal([]byte(raw), &steps); err != nil {
		return nil, fmt.Errorf("tresor: unreadable pipeline_config: %w", err)
	}
	return steps, nil
}

// EnsureAliases creates Tresor alias entries for bot aliases that have none, so
// naming the bot as the model in a chat client resolves to a real downstream.
// Aliases that already have a group or match a downstream model are skipped.
func (c *Client) EnsureAliases(ctx context.Context, aliases []string, downstreamID, outputModelID string) (created []string, skipped []string, err error) {
	if len(aliases) == 0 {
		return nil, nil, nil
	}
	groups, err := c.AliasGroups(ctx)
	if err != nil {
		return nil, nil, err
	}
	known := map[string]bool{}
	for _, g := range groups {
		known[g.InputModelID] = true
	}
	downstreams, err := c.Downstreams(ctx)
	if err != nil {
		return nil, nil, err
	}
	models := map[string]bool{}
	for _, d := range downstreams {
		for _, m := range d.OutputModelIDs {
			models[m] = true
		}
	}
	for _, a := range aliases {
		if a == "" || known[a] || models[a] {
			skipped = append(skipped, a)
			continue
		}
		payload := map[string]any{
			"input_model_id":  a,
			"downstream_id":   downstreamID,
			"output_model_id": outputModelID,
			"is_active":       true,
		}
		if err := c.do(ctx, http.MethodPost, "/api/aliases", payload, nil); err != nil {
			return created, skipped, err
		}
		known[a] = true
		created = append(created, a)
	}
	return created, skipped, nil
}

// AddProxyKey appends a key to Tresor's proxy_api_keys list through
// PUT /api/config. The field replaces the whole list, so every existing key is
// sent back beside the new one. It returns the list now in force.
func (c *Client) AddProxyKey(ctx context.Context, key string) ([]string, error) {
	if key == "" {
		return nil, errors.New("tresor: empty proxy key")
	}
	cfg, err := c.RuntimeConfig(ctx)
	if err != nil {
		return nil, err
	}
	if hasString(cfg.ProxyAPIKeys, key) {
		return cfg.ProxyAPIKeys, nil
	}
	next := append(append([]string{}, cfg.ProxyAPIKeys...), key)
	body := map[string]any{"proxy_api_keys": next}
	if err := c.do(ctx, http.MethodPut, "/api/config", body, nil); err != nil {
		return nil, err
	}
	return next, nil
}

func hasString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// SortedAliases returns the unique non-empty aliases in a stable order, so the
// rule's pattern_models and the report read the same on every pairing.
func SortedAliases(aliases []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(aliases))
	for _, a := range aliases {
		a = strings.TrimSpace(a)
		if a == "" || seen[a] {
			continue
		}
		seen[a] = true
		out = append(out, a)
	}
	sort.Strings(out)
	return out
}
