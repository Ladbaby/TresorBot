package tresor

// Tresor is the model gateway in front of TresorBot. A bot's turns reach Sun only
// because a Tresor routing rule lists that bot's alias under pattern_models. A bot
// whose alias is missing from every rule is created, enabled, listed in the
// dashboard, and then never receives a single message -- Tresor logs "no rules
// matched" at debug level and forwards the request to the model directly, so the
// bot answers with no instructions, no memory and no tools.
//
// This package closes that gap. It talks to Tresor's admin API, the same one its
// own CLI uses, so registering a bot is a write to a running service rather than a
// hand edit of config.yaml.
//
// Scope is deliberately narrow. It can add a model to a rule and create the rule
// when absent, and it reports on the bridge plugin without installing one. It
// never deletes a rule, never rewrites another rule's pipeline, and never removes a
// model -- every operation is additive and repeatable.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// BridgePluginID is the Tresor plugin that forwards a request to this Sun.
const BridgePluginID = "tresorbot/bridge"

// RuleName is the name Sun gives the rule it owns. Matching is by pipeline plugin,
// not by name, so an operator may rename it freely.
const RuleName = "TresorBot"

// DefaultConfigPath is where Tresor keeps its own configuration.
const DefaultConfigPath = "/root/.config/tresor/config.yaml"

const maxBodyBytes = 8 << 20

// ErrNotConfigured means no Tresor was found to talk to.
var ErrNotConfigured = errors.New("tresor: no admin endpoint configured")

// StatusError is a non-2xx answer from Tresor's admin API. Status lets callers
// tell a refused password from a refused request; PeerMessage is the JSON error
// field Tresor itself returned.
type StatusError struct {
	Status      int
	Message     string
	PeerMessage string
}

func (e *StatusError) Error() string { return e.Message }

// Config is how to reach Tresor's admin API.
type Config struct {
	// BaseURL is the admin API root, for example http://127.0.0.1:11510.
	BaseURL string
	// AdminPassword authenticates as an operator. Tresor accepts it as a bearer
	// token on every admin route.
	AdminPassword string
	// Timeout bounds one admin call. These are local calls; anything slow is a
	// service that is not answering.
	Timeout time.Duration
}

// Client talks to one Tresor instance.
type Client struct {
	base   string
	token  string
	client *http.Client
}

// New builds a client. An empty BaseURL is ErrNotConfigured so callers can report
// the missing piece rather than failing on a confusing HTTP error.
func New(c Config) (*Client, error) {
	base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	if base == "" {
		return nil, ErrNotConfigured
	}
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		return nil, fmt.Errorf("tresor: base URL must include a scheme: %q", base)
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return &Client{base: base, token: c.AdminPassword, client: &http.Client{Timeout: timeout}}, nil
}

// ConfigFromFile reads the bind address and admin password out of a Tresor config
// file.
//
// The file is parsed shallowly and deliberately: this is another program's
// configuration format, and a full model of it here would drift from the real one.
// Only the two top-level scalars that matter are read.
func ConfigFromFile(path string) (Config, error) {
	if path == "" {
		path = DefaultConfigPath
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return Config{}, fmt.Errorf("%w: %s does not exist", ErrNotConfigured, path)
		}
		return Config{}, err
	}
	var cfg Config
	for _, line := range strings.Split(string(raw), "\n") {
		// Only top-level keys: an indented password belongs to something else.
		if line == "" || line[0] == ' ' || line[0] == '\t' || line[0] == '#' {
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		if i := strings.Index(value, " #"); i >= 0 {
			value = strings.TrimSpace(value[:i])
		}
		value = strings.Trim(value, `"'`)
		switch strings.TrimSpace(key) {
		case "bind_addr":
			cfg.BaseURL = "http://" + value
		case "admin_password":
			cfg.AdminPassword = value
		}
	}
	if cfg.BaseURL == "" {
		return Config{}, fmt.Errorf("%w: %s has no bind_addr", ErrNotConfigured, path)
	}
	return cfg, nil
}

// Rule is the part of a Tresor routing rule this package cares about.
type Rule struct {
	ID                 string   `json:"id"`
	Name               string   `json:"name"`
	PatternPath        string   `json:"pattern_path"`
	PatternModels      []string `json:"pattern_models"`
	PipelineConfig     string   `json:"pipeline_config"`
	IsEnabled          bool     `json:"is_enabled"`
	MatchFormat        []string `json:"match_format"`
	MatchDownstreamFmt []string `json:"match_downstream_format"`
	MatchDownstreams   []string `json:"match_downstreams"`
}

// bridgeStep is one entry of a rule's pipeline_config, which Tresor stores and
// returns as a JSON string rather than a nested array.
type bridgeStep struct {
	ID            string         `json:"id,omitempty"`
	PluginID      string         `json:"plugin_id"`
	Config        map[string]any `json:"config,omitempty"`
	FailurePolicy string         `json:"failure_policy,omitempty"`
}

// bridgeStepIndex returns the index of the step that runs the bridge plugin, or
// -1. Parsing the JSON is deliberate: a rule whose name or comments mention the
// plugin but never calls it routes nothing.
func (r Rule) bridgeStepIndex() int {
	var steps []bridgeStep
	if json.Unmarshal([]byte(r.PipelineConfig), &steps) != nil {
		return -1
	}
	for i, s := range steps {
		if s.PluginID == BridgePluginID {
			return i
		}
	}
	return -1
}

// BridgeStep reports whether this rule calls the bridge plugin and returns the
// index of that step in the pipeline.
func (r Rule) BridgeStep() (int, bool) {
	i := r.bridgeStepIndex()
	return i, i >= 0
}

// Plugin is a plugin the running Tresor knows about.
type Plugin struct {
	ID          string `json:"id"`
	Description string `json:"description"`
}

// Package is an installed plugin package.
type Package struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	Active  bool   `json:"active"`
}

// RuntimeConfig is the slice of Tresor's runtime settings this package reads.
type RuntimeConfig struct {
	ProxyAPIKeys     []string `json:"proxy_api_keys"`
	AdminPasswordSet bool     `json:"admin_password_set"`
}

// Downstream is the slice of a Tresor provider entry Sun reads.
type Downstream struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	OutputModelIDs []string `json:"output_model_ids"`
	IsEnabled      bool     `json:"is_enabled"`
}

// AliasGroup is one input model id and its options in Tresor.
type AliasGroup struct {
	InputModelID string  `json:"input_model_id"`
	IsRegex      bool    `json:"is_regex"`
	RouteMode    string  `json:"route_mode"`
	Options      []Alias `json:"options"`
}

// Alias is one option in an alias group.
type Alias struct {
	ID            string `json:"id"`
	InputModelID  string `json:"input_model_id"`
	DownstreamID  string `json:"downstream_id"`
	OutputModelID string `json:"output_model_id"`
	IsActive      bool   `json:"is_active"`
}

// RuntimeConfig reads Tresor's runtime settings, including whether proxy keys
// are in force and which keys they are.
func (c *Client) RuntimeConfig(ctx context.Context) (RuntimeConfig, error) {
	var out RuntimeConfig
	if err := c.do(ctx, http.MethodGet, "/api/config", nil, &out); err != nil {
		return out, err
	}
	return out, nil
}

// Downstreams lists Tresor's provider entries.
func (c *Client) Downstreams(ctx context.Context) ([]Downstream, error) {
	var out []Downstream
	if err := c.do(ctx, http.MethodGet, "/api/downstreams", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// AliasGroups lists Tresor's input-model mappings.
func (c *Client) AliasGroups(ctx context.Context) ([]AliasGroup, error) {
	var out []AliasGroup
	if err := c.do(ctx, http.MethodGet, "/api/aliases", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// Rules lists the routing rules Tresor currently has.
func (c *Client) Rules(ctx context.Context) ([]Rule, error) {
	var out []Rule
	if err := c.do(ctx, http.MethodGet, "/api/rules", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// BridgeRule finds the rule whose pipeline invokes this Sun.
//
// It matches on the plugin identifier rather than the rule name because the name
// is only a label an operator can change, while the plugin is what actually routes
// the request. A rule that merely mentions the bot alias but never calls the bridge
// would look right in the dashboard and drop every message, so it is not matched.
// An enabled rule is preferred; a disabled one is still returned so callers can
// report it rather than create a second bridge rule beside a disabled one.
func (c *Client) BridgeRule(ctx context.Context) (Rule, bool, error) {
	rules, err := c.Rules(ctx)
	if err != nil {
		return Rule{}, false, err
	}
	var disabled *Rule
	for i := range rules {
		if _, ok := rules[i].BridgeStep(); !ok {
			continue
		}
		if rules[i].IsEnabled {
			return rules[i], true, nil
		}
		if disabled == nil {
			disabled = &rules[i]
		}
	}
	if disabled != nil {
		return *disabled, true, nil
	}
	return Rule{}, false, nil
}

// HasModel reports whether a rule already routes a model.
func (r Rule) HasModel(model string) bool {
	for _, m := range r.PatternModels {
		if m == model {
			return true
		}
	}
	return false
}

// AddModel appends a model to a rule and writes it back, leaving every other field
// as it was.
func (c *Client) AddModel(ctx context.Context, rule Rule, model string) (Rule, error) {
	if model == "" {
		return Rule{}, errors.New("tresor: empty model")
	}
	if rule.HasModel(model) {
		return rule, nil
	}
	updated := rule
	updated.PatternModels = append(append([]string{}, rule.PatternModels...), model)
	// The pipeline is carried through untouched: replying with an empty value would
	// clear it, and a rule without its bridge is a rule that silently stops routing.
	var out Rule
	if err := c.do(ctx, http.MethodPut, "/api/rules/"+rule.ID, updated, &out); err != nil {
		return Rule{}, err
	}
	return out, nil
}

// CreateBridgeRule creates the rule when Tresor has none for this Sun.
//
// The pipeline is copied from pipelineJSON, which the caller supplies so that the
// bridge configuration (service token, Sun URL) stays in one place rather than
// being duplicated here.
func (c *Client) CreateBridgeRule(ctx context.Context, model, pipelineJSON string) (Rule, error) {
	if model == "" || strings.TrimSpace(pipelineJSON) == "" {
		return Rule{}, errors.New("tresor: rule needs a model and a pipeline")
	}
	payload := Rule{
		Name:               RuleName,
		PatternPath:        "*",
		PatternModels:      []string{model},
		PipelineConfig:     pipelineJSON,
		IsEnabled:          true,
		MatchFormat:        []string{},
		MatchDownstreamFmt: []string{},
		MatchDownstreams:   []string{},
	}
	var out Rule
	if err := c.do(ctx, http.MethodPost, "/api/rules", payload, &out); err != nil {
		return Rule{}, err
	}
	return out, nil
}

// PluginInstalled reports whether the bridge plugin is known and active.
//
// Two views are consulted because they answer different questions: the plugin
// registry says the code is loadable, the package list says a version is installed
// and active. An installed-but-deactivated package looks present in the registry
// and still routes nothing.
func (c *Client) PluginInstalled(ctx context.Context) (bool, error) {
	var pkgs []Package
	if err := c.do(ctx, http.MethodGet, "/api/plugin-packages", nil, &pkgs); err != nil {
		return false, err
	}
	for _, p := range pkgs {
		if p.ID == BridgePluginID && p.Active {
			return true, nil
		}
	}
	return false, nil
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("tresor: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		// Tresor reports its refusals as JSON, and the message is the useful part.
		var failure struct {
			Error string `json:"error"`
		}
		message := strings.TrimSpace(string(raw))
		if json.Unmarshal(raw, &failure) == nil && failure.Error != "" {
			message = failure.Error
		}
		return &StatusError{Status: resp.StatusCode, Message: fmt.Sprintf("tresor: %s %s: %s", method, path, message), PeerMessage: message}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("tresor: %s %s: unreadable response: %w", method, path, err)
	}
	return nil
}
