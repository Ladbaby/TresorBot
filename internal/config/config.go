package config

import (
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"gopkg.in/yaml.v3"
)

// EarthWorkspace resolves the dedicated default on the Earth machine without creating it.
func EarthWorkspace(path string) (string, error) {
	if path == "" || path == "~" || strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve Earth home: %w", err)
		}
		if path == "" {
			return filepath.Join(home, ".tresorbot", "workspace"), nil
		}
		if path == "~" {
			return home, nil
		}
		return filepath.Join(home, path[2:]), nil
	}
	return path, nil
}

// EnsureEarthWorkspace creates only the dedicated application default, never custom projects.
func (c Config) EnsureEarthWorkspace() error {
	fallback, err := EarthWorkspace("")
	if err != nil {
		return err
	}
	if filepath.Clean(c.DefaultWorkspace) == filepath.Clean(fallback) {
		return os.MkdirAll(fallback, 0755)
	}
	return nil
}

// ValidateEarthRuntime checks execution-only requirements without creating state.
// Load permits incomplete enrollment so the local dashboard can open and the
// operator can connect this Earth to Sun from a form instead of editing YAML.
func (c Config) ValidateEarthRuntime() error {
	if c.Role != "earth" {
		return fmt.Errorf("Earth runtime requires earth configuration")
	}
	if strings.TrimSpace(c.SunURL) == "" {
		return fmt.Errorf("Earth is not connected to Sun yet; open this Earth's dashboard and connect it, or set sun_url in earth.yaml")
	}
	if _, err := uuid.Parse(c.RunnerID); err != nil {
		return fmt.Errorf("Earth is not connected to Sun yet; open this Earth's dashboard and connect it, or set runner_id in earth.yaml")
	}
	if strings.TrimSpace(c.RunnerToken) == "" {
		return fmt.Errorf("Earth is not connected to Sun yet; open this Earth's dashboard and connect it, or set runner_token in earth.yaml")
	}
	// Adapter settings (including the pi CLI path) live beside the installed
	// adapter, so Earth validates only what it needs to run itself. A missing or
	// broken adapter is reported by the host when a bot using it is dispatched.
	if c.PiCLIPath != "" && c.PiPath != "" {
		return fmt.Errorf("choose pi_path or pi_cli_path, not both")
	}
	return nil
}

type Config struct {
	Role             string `yaml:"role"`
	BindAddr         string `yaml:"bind_addr"`
	DBPath           string `yaml:"db_path"`
	SunURL           string `yaml:"sun_url"`
	RunnerID         string `yaml:"runner_id"`
	StateDir         string `yaml:"state_dir"`
	MemoryRoot       string `yaml:"memory_root"`
	AdminPassword    string `yaml:"admin_password"`
	RunnerToken      string `yaml:"runner_token"`
	NodePath         string `yaml:"node_path"`
	PiCLIPath        string `yaml:"pi_cli_path"`
	PiPath           string `yaml:"pi_path"`
	DefaultWorkspace string `yaml:"default_workspace"`
	// DefaultAdapter is the agent this Earth runs when the bot elected none. A
	// bot has no agent runtime of its own by default, so work that lands on an
	// Earth without one still needs an adapter to run. Empty means this Earth
	// offers no fallback and such work fails with a message naming both sides.
	DefaultAdapter   string   `yaml:"default_adapter"`
	UIDisabled       bool     `yaml:"ui_disabled"`
	PiTools          []string `yaml:"pi_tools"`
	IntegrationToken string   `yaml:"integration_token"`
	GatewayURL       string   `yaml:"gateway_url"`
	// ChatURL is Tresor's HTTP root used to answer a chat message directly,
	// the way a desktop client would. With it set, a chat turn is not dispatched
	// to an Earth: Sun asks the model itself under the bot's alias. Leave it
	// empty to keep sending every message to a runner.
	ChatURL string `yaml:"chat_url"`
	// ChatAPIKey is a Tresor proxy key, not the integration token. It only ever
	// authenticates ordinary chat completions.
	ChatAPIKey          string `yaml:"chat_api_key"`
	GatewayBindingID    string `yaml:"gateway_binding_id"` // Deprecated: accepted for old YAML; resolved IDs are never taken from this field.
	GatewayControlToken string `yaml:"gateway_control_token"`
	// TresorConfigPath is where the gateway keeps its own configuration. Sun reads
	// two values from it so the dashboard can register bots without anyone copying
	// an admin password around. Empty means the default location.
	TresorConfigPath string `yaml:"tresor_config_path"`

	// LegacyAgents reports that flat node_path/pi_path/pi_cli_path/pi_tools keys
	// were present. They are now ignored: adapter settings live beside the
	// adapter. Earth logs one diagnostic pointing at `agent install`.
	LegacyAgents bool `yaml:"-"`
	// ConfigPath is the file this configuration was loaded from, so a running
	// Sun can persist the pairing form's answers back to sun.yaml. Not YAML.
	ConfigPath string `yaml:"-"`
	// SunPublicURL is where Tresor should call Sun, when that differs from the
	// listen address (for example a loopback bind on a machine Tresor reaches by
	// another address). Empty means http://<bind_addr>.
	SunPublicURL string `yaml:"sun_public_url,omitempty"`
	// TresorAdminPassword is the gateway's admin password, stored by the
	// Connect Tresor form so later dashboard actions work without re-entering it.
	TresorAdminPassword string `yaml:"tresor_admin_password,omitempty"`
	// Inputs configures Sun's input-side extensions. They are on by default, with
	// or without this section: a product whose headline feature needs a config
	// edit to appear is a product that looks broken on first run. Set
	// `environments: { enabled: false }` to turn them off.
	Environments *EnvironmentsConfig `yaml:"environments,omitempty"`
}

// EnvironmentsConfig describes Sun's input-side extension runtime.
//
// Instances are deliberately NOT configured here. They are plural per input
// adapter and are edited from the dashboard, which needs a per-instance revision
// so two browser tabs cannot overwrite each other; a nested YAML map cannot
// express that. This section configures the runtime only.
type EnvironmentsConfig struct {
	// Enabled defaults to true when absent, which is why it is a pointer: an
	// omitted key and `enabled: false` mean different things, and a plain bool
	// cannot tell them apart.
	Enabled *bool `yaml:"enabled,omitempty"`
	// Dir is the input catalogue. Empty resolves to ~/.tresorbot/inputs.
	Dir string `yaml:"dir,omitempty"`
	// StateDir holds the materialized host. Empty resolves beside the catalogue.
	StateDir string `yaml:"state_dir,omitempty"`
	// NodePath runs the host. Empty means "node" from PATH.
	NodePath string `yaml:"node_path,omitempty"`
	// IngressAddr gives webhook ingress its own listener, so a port can be exposed
	// to the internet without also exposing the owner dashboard and the
	// integration bridge that share bind_addr.
	IngressAddr string `yaml:"ingress_addr,omitempty"`
	// MaxPendingPerBot bounds queued input work per bot. An upstream firehose must
	// not be able to queue unbounded work behind a slow runner.
	MaxPendingPerBot int `yaml:"max_pending_per_bot,omitempty"`
}

// InputsEnabled reports whether Sun's input-side extensions should run.
//
// Absent section or absent `enabled` both mean on. The only way to get false is
// to ask for it.
func (e *EnvironmentsConfig) InputsEnabled() bool {
	if e == nil || e.Enabled == nil {
		return true
	}
	return *e.Enabled
}

// AgentsDir is where installed adapters live. It is not configurable: adapters
// are installed with `tresorbot-earth agent install`, which needs one place to
// put them, and a per-file override would only make that harder to reason about.
func AgentsDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve agents directory: %w", err)
	}
	return filepath.Join(home, ".tresorbot", "agents"), nil
}

const (
	// AgentsHosts is the number of host processes Earth runs. One is enough for a
	// 500-session Worker fleet (measured ~411 MB); more trade memory for crash
	// isolation, which is not worth it at the current ceiling.
	AgentsHosts = 1
	// AgentsMaxSessions allows a 500-wide Worker fleet plus headroom.
	AgentsMaxSessions = 600
	// AgentsCancelTimeout leaves room for a provider to unwind a tool call before
	// the host is killed and its sessions are reported uncertified.
	AgentsCancelTimeout = 30 * time.Second
)

// CheckEarthSunURL validates the Sun URL an Earth connects to. Remote hosts
// require HTTPS; plain HTTP is accepted only for loopback.
func CheckEarthSunURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") {
		return "", fmt.Errorf("invalid sun_url")
	}
	if u.Scheme == "http" {
		host := u.Hostname()
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return "", fmt.Errorf("remote sun_url requires HTTPS")
		}
	}
	return strings.TrimRight(raw, "/"), nil
}

// CheckGatewayURL validates a gateway_url the same way Sun's config does.
func CheckGatewayURL(raw string) error {
	u, e := url.Parse(raw)
	if e != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("invalid gateway_url")
	}
	ip := net.ParseIP(u.Hostname())
	if u.Scheme == "http" && u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return fmt.Errorf("remote gateway_url requires HTTPS")
	}
	return nil
}

func (c Config) ValidateIntegration() error {
	configured := c.IntegrationToken != "" || c.GatewayURL != "" || c.GatewayControlToken != ""
	if !configured {
		return nil
	}
	if c.IntegrationToken == "" || c.GatewayURL == "" || c.GatewayControlToken == "" {
		return fmt.Errorf("incomplete gateway integration configuration")
	}
	if len(c.IntegrationToken) > 4096 || len(c.GatewayControlToken) > 4096 {
		return fmt.Errorf("integration credential or binding exceeds limit")
	}
	if c.IntegrationToken == c.GatewayControlToken {
		return fmt.Errorf("integration and control credentials must be distinct")
	}
	for _, v := range []string{c.IntegrationToken, c.GatewayControlToken} {
		if strings.TrimSpace(v) != v || strings.ContainsAny(v, "\r\n\x00") {
			return fmt.Errorf("invalid integration credential or binding")
		}
	}
	u, e := url.Parse(c.GatewayURL)
	if e != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("invalid gateway_url")
	}
	ip := net.ParseIP(u.Hostname())
	if u.Scheme == "http" && u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return fmt.Errorf("remote gateway_url requires HTTPS")
	}
	return nil
}

func Load(path, role string) (Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	var c Config
	d := yaml.NewDecoder(strings.NewReader(string(b)))
	d.KnownFields(true)
	if err := d.Decode(&c); err != nil {
		return Config{}, fmt.Errorf("decode config: %w", err)
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return Config{}, fmt.Errorf("decode config: expected exactly one valid YAML document")
	}
	if role != "sun" && role != "earth" {
		return Config{}, fmt.Errorf("unknown role %q", role)
	}
	if c.Role != "" && c.Role != role {
		return Config{}, fmt.Errorf("config role %q does not match %q", c.Role, role)
	}
	c.Role = role
	c.ConfigPath = path
	if c.BindAddr == "" {
		if role == "earth" {
			c.BindAddr = "127.0.0.1:11521"
		} else {
			c.BindAddr = "127.0.0.1:11520"
		}
	}
	if c.DBPath == "" {
		c.DBPath = "tresorbot.db"
	}
	if !filepath.IsAbs(c.DBPath) && c.DBPath != ":memory:" {
		c.DBPath = filepath.Join(filepath.Dir(path), c.DBPath)
	}
	if role == "sun" {
		if err := c.ValidateIntegration(); err != nil {
			return Config{}, err
		}
		if c.MemoryRoot == "" {
			c.MemoryRoot = "memory"
		}
		if !filepath.IsAbs(c.MemoryRoot) {
			c.MemoryRoot = filepath.Join(filepath.Dir(path), c.MemoryRoot)
		}
		host, port, err := net.SplitHostPort(c.BindAddr)
		n, e := strconv.Atoi(port)
		if err != nil || e != nil || n < 1 || n > 65535 || strings.ContainsAny(host, " \r\n") {
			return Config{}, fmt.Errorf("invalid bind_addr")
		}
		ip := net.ParseIP(host)
		loopback := host == "localhost" || (ip != nil && ip.IsLoopback())
		if !loopback && c.AdminPassword == "" {
			return Config{}, fmt.Errorf("non-loopback bind_addr requires admin_password")
		}
		if err := c.validateEnvironments(filepath.Dir(path), loopback); err != nil {
			return Config{}, err
		}
	}
	if role == "earth" {
		// sun_url, runner_id and runner_token may be absent on a fresh install:
		// the operator connects from the Earth dashboard instead of editing YAML,
		// and ValidateEarthRuntime refuses to run until the pairing is complete.
		if strings.TrimSpace(c.SunURL) != "" {
			if _, err := CheckEarthSunURL(c.SunURL); err != nil {
				return Config{}, err
			}
		}
		if strings.TrimSpace(c.RunnerID) != "" {
			if _, err := uuid.Parse(c.RunnerID); err != nil {
				return Config{}, fmt.Errorf("earth config requires a UUID runner_id")
			}
		}
		if strings.TrimSpace(c.RunnerToken) != c.RunnerToken || strings.ContainsAny(c.RunnerToken, "\r\n\x00") {
			return Config{}, fmt.Errorf("invalid runner_token")
		}
		if !c.UIDisabled {
			host, port, err := net.SplitHostPort(c.BindAddr)
			n, e := strconv.Atoi(port)
			if err != nil || e != nil || n < 1 || n > 65535 {
				return Config{}, fmt.Errorf("invalid Earth bind_addr")
			}
			ip := net.ParseIP(host)
			if host != "localhost" && (ip == nil || !ip.IsLoopback()) && c.AdminPassword == "" {
				return Config{}, fmt.Errorf("non-loopback Earth bind_addr requires admin_password")
			}
		}
		// Flat Pi keys are obsolete: an adapter's settings live in its own
		// config.json beside the installed adapter. Their presence is still
		// reported so an operator knows to move them and re-install.
		if c.NodePath != "" || c.PiCLIPath != "" || c.PiPath != "" || len(c.PiTools) > 0 {
			c.LegacyAgents = true
		}
		for _, p := range []*string{&c.NodePath, &c.PiCLIPath, &c.PiPath} {
			if strings.ContainsAny(*p, "\r\n\x00") {
				return Config{}, fmt.Errorf("invalid runtime path")
			}
			if *p != "" && !filepath.IsAbs(*p) && strings.ContainsAny(*p, "/\\") {
				*p = filepath.Join(filepath.Dir(path), *p)
			}
		}
		if strings.ContainsAny(c.DefaultWorkspace, "\r\n\x00") || len(c.DefaultWorkspace) > 4096 {
			return Config{}, fmt.Errorf("invalid default_workspace")
		}
		// A default adapter that is not a slug could never match an installed
		// adapter's name, so it is refused here rather than at the first task that
		// needed it.
		if c.DefaultAdapter != "" {
			if len(c.DefaultAdapter) > 64 {
				return Config{}, fmt.Errorf("invalid default_adapter")
			}
			for i, ch := range c.DefaultAdapter {
				ok := ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || (ch == '-' || ch == '_') && i > 0
				if !ok {
					return Config{}, fmt.Errorf("default_adapter must be a lowercase slug such as pi")
				}
			}
		}
		c.DefaultWorkspace, err = EarthWorkspace(c.DefaultWorkspace)
		if err != nil {
			return Config{}, err
		}
		if c.DefaultWorkspace != "" && !filepath.IsAbs(c.DefaultWorkspace) {
			return Config{}, fmt.Errorf("default_workspace must be absolute")
		}
		allowed := map[string]bool{"read": true, "bash": true, "powershell": true, "edit": true, "write": true, "grep": true, "find": true, "ls": true}
		seen := map[string]bool{}
		for _, tool := range c.PiTools {
			if !allowed[tool] || seen[tool] {
				return Config{}, fmt.Errorf("invalid or duplicate pi_tools entry %q", tool)
			}
			seen[tool] = true
		}
		if strings.TrimSpace(c.StateDir) == "" {
			return Config{}, fmt.Errorf("earth config requires state_dir")
		}
		if !filepath.IsAbs(c.StateDir) {
			c.StateDir = filepath.Join(filepath.Dir(path), c.StateDir)
		}

	}
	return c, nil
}

// validateEnvironments normalizes and checks Sun's input-side configuration.
//
// An absent section still yields defaults, because inputs are on by default:
// Sun has to resolve its catalogue directory and node path either way. A
// present-but-disabled section is normalized too, so an operator can prepare the
// paths before turning the feature on and see one clear error rather than two.
func (c *Config) validateEnvironments(baseDir string, loopback bool) error {
	if c.Environments == nil {
		c.Environments = &EnvironmentsConfig{}
	}
	in := c.Environments
	if in.MaxPendingPerBot < 0 {
		return fmt.Errorf("environments.max_pending_per_bot cannot be negative")
	}
	if in.MaxPendingPerBot == 0 {
		in.MaxPendingPerBot = 100
	}
	// The cap is bounded from above as well: a number this large is a typo, and
	// the point of the setting is to bound a queue.
	if in.MaxPendingPerBot > 10000 {
		return fmt.Errorf("environments.max_pending_per_bot must be at most 10000")
	}
	for _, field := range []struct {
		name  string
		value *string
	}{
		{"dir", &in.Dir},
		{"state_dir", &in.StateDir},
		{"node_path", &in.NodePath},
		{"ingress_addr", &in.IngressAddr},
	} {
		if strings.ContainsAny(*field.value, "\r\n\x00") || len(*field.value) > 4096 {
			return fmt.Errorf("invalid environments.%s", field.name)
		}
	}
	for _, field := range []*string{&in.Dir, &in.StateDir} {
		if *field != "" && !filepath.IsAbs(*field) {
			*field = filepath.Join(baseDir, *field)
		}
	}
	if strings.TrimSpace(in.IngressAddr) != "" {
		host, port, err := net.SplitHostPort(in.IngressAddr)
		if err != nil {
			return fmt.Errorf("invalid environments.ingress_addr")
		}
		n, e := strconv.Atoi(port)
		if e != nil || n < 1 || n > 65535 || strings.ContainsAny(host, " \r\n") {
			return fmt.Errorf("invalid environments.ingress_addr")
		}
		// A public ingress port with a password-free owner dashboard on the same
		// host is a foot-gun, but ingress has its own per-instance credentials, so
		// only the loopback requirement for a password-free bind_addr applies — and
		// that was already enforced above for bind_addr itself.
		_ = loopback
	}
	return nil
}
