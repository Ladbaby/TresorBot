package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"github.com/google/uuid"
	"gopkg.in/yaml.v3"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

var ErrConfigConflict = errors.New("configuration changed; reload settings before saving")
var configWriteMu sync.Mutex

func FileRevision(path string) (string, error) {
	b, e := os.ReadFile(path)
	if e != nil {
		return "", e
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// fieldCheck validates one key/value before it is written, and may normalize
// the value. nil accepts the value as it is.
type fieldCheck func(key, value string) (string, error)

// updateSettingsFile rewrites the allowed scalar keys of a YAML config in
// place, preserving comments and unknown keys, then validates the result by
// loading it as role before atomically replacing the file.
func updateSettingsFile(path, role, revision string, fields map[string]string, allow map[string]fieldCheck) (Config, string, error) {
	configWriteMu.Lock()
	defer configWriteMu.Unlock()
	b, err := os.ReadFile(path)
	if err != nil {
		return Config{}, "", err
	}
	sum := sha256.Sum256(b)
	if revision != hex.EncodeToString(sum[:]) {
		return Config{}, "", ErrConfigConflict
	}
	var doc yaml.Node
	if err = yaml.Unmarshal(b, &doc); err != nil {
		return Config{}, "", err
	}
	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return Config{}, "", errors.New("configuration must be a YAML mapping")
	}
	mapping := doc.Content[0]
	for key, value := range fields {
		check, ok := allow[key]
		if !ok {
			return Config{}, "", errors.New("unsupported setting")
		}
		if strings.ContainsAny(value, "\r\n\x00") {
			return Config{}, "", errors.New("invalid setting value")
		}
		if check != nil {
			value, err = check(key, value)
			if err != nil {
				return Config{}, "", err
			}
		}
		found := false
		for i := 0; i < len(mapping.Content); i += 2 {
			if mapping.Content[i].Value == key {
				mapping.Content[i+1].Kind = yaml.ScalarNode
				mapping.Content[i+1].Tag = "!!str"
				mapping.Content[i+1].Value = value
				found = true
				break
			}
		}
		if !found {
			mapping.Content = append(mapping.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value})
		}
	}
	out, err := yaml.Marshal(&doc)
	if err != nil {
		return Config{}, "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tresorbot-settings-*.yaml")
	if err != nil {
		return Config{}, "", err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err = tmp.Write(out); err != nil {
		tmp.Close()
		return Config{}, "", err
	}
	if err = tmp.Sync(); err != nil {
		tmp.Close()
		return Config{}, "", err
	}
	if err = tmp.Close(); err != nil {
		return Config{}, "", err
	}
	cfg, err := Load(name, role)
	if err != nil {
		return Config{}, "", err
	}
	cfg.ConfigPath = path

	// Catch external modifications during validation as well as stale browser drafts.
	current, err := FileRevision(path)
	if err != nil {
		return Config{}, "", err
	}
	if current != revision {
		return Config{}, "", ErrConfigConflict
	}
	if role == "earth" {
		if err = cfg.EnsureEarthWorkspace(); err != nil {
			return Config{}, "", err
		}
	}
	if err = os.Rename(name, path); err != nil {
		return Config{}, "", err
	}
	next := sha256.Sum256(out)
	return cfg, hex.EncodeToString(next[:]), nil
}

// UpdateEarthSettings preserves enrollment and unknown/commented YAML content.
func UpdateEarthSettings(path, revision string, fields map[string]string) (Config, string, error) {
	allow := map[string]fieldCheck{
		"default_workspace": earthWorkspaceCheck,
		"default_adapter":   earthAdapterCheck,
		"agents_dir":        nil,
		"node_path":         nil,
		"pi_path":           nil,
		"pi_cli_path":       nil,
	}
	return updateSettingsFile(path, "earth", revision, fields, allow)
}

// UpdateEarthEnrollment writes the three keys that connect this Earth to Sun.
// They are kept out of UpdateEarthSettings on purpose: the ordinary settings
// form must never be able to change which Sun this machine trusts.
func UpdateEarthEnrollment(path, revision string, fields map[string]string) (Config, string, error) {
	allow := map[string]fieldCheck{
		"sun_url":      earthSunURLCheck,
		"runner_id":    earthRunnerIDCheck,
		"runner_token": nil,
	}
	return updateSettingsFile(path, "earth", revision, fields, allow)
}

// UpdateSunSettings writes the gateway keys that pairing with Tresor fills in.
// Comments and unrelated keys survive; the file is validated as a Sun config
// before it replaces sun.yaml.
func UpdateSunSettings(path, revision string, fields map[string]string) (Config, string, error) {
	allow := map[string]fieldCheck{
		"gateway_url":           nil,
		"integration_token":     nil,
		"gateway_control_token": nil,
		"chat_url":              nil,
		"chat_api_key":          nil,
		"tresor_admin_password": nil,
		"tresor_config_path":    nil,
		"sun_public_url":        nil,
	}
	return updateSettingsFile(path, "sun", revision, fields, allow)
}

func earthWorkspaceCheck(_, value string) (string, error) {
	if value == "" {
		return value, nil
	}
	resolved, err := EarthWorkspace(value)
	if err != nil {
		return "", err
	}
	fallback, err := EarthWorkspace("")
	if err != nil {
		return "", err
	}
	info, e := os.Stat(resolved)
	if !filepath.IsAbs(resolved) || (filepath.Clean(resolved) != filepath.Clean(fallback) && (e != nil || !info.IsDir())) {
		return "", errors.New("default workspace must be an existing absolute directory on Earth")
	}
	return value, nil
}

// earthAdapterCheck rejects a value that could never match an installed adapter,
// so a typo is caught here instead of surfacing later as a task that cannot run.
func earthAdapterCheck(_, value string) (string, error) {
	if value == "" {
		return value, nil
	}
	if len(value) > 64 {
		return "", errors.New("default adapter must be a lowercase slug such as pi")
	}
	for i, ch := range value {
		if !(ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || (ch == '-' || ch == '_') && i > 0) {
			return "", errors.New("default adapter must be a lowercase slug such as pi")
		}
	}
	return value, nil
}

func earthSunURLCheck(_, value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errors.New("Sun URL is required")
	}
	if _, err := CheckEarthSunURL(value); err != nil {
		return "", err
	}
	return value, nil
}

func earthRunnerIDCheck(_, value string) (string, error) {
	value = strings.TrimSpace(value)
	if _, err := uuid.Parse(value); err != nil {
		return "", errors.New("earth config requires a UUID runner_id")
	}
	return value, nil
}
