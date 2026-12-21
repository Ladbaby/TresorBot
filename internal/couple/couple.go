// Package couple holds the small pieces the pairing flows share with each other:
// the step list an operator reads back, generated tokens, and the loopback test
// that decides when plain HTTP is allowed.
//
// It is a leaf package on purpose: nothing here may import the services that use
// it, so both Sun and Earth can depend on it without a cycle.
package couple

import (
	"crypto/rand"
	"encoding/hex"
	"net"
	"net/url"
	"strings"
)

// Step is one thing a pairing did or found. Action is "created", "updated",
// "ok" or "failed"; Detail is the sentence to show.
type Step struct {
	Action string `json:"action"`
	Detail string `json:"detail"`
}

// Steps is an ordered list of steps, so the report reads top to bottom in the
// order things happened.
type Steps []Step

// Add appends one step.
func (s *Steps) Add(action, detail string) {
	*s = append(*s, Step{Action: action, Detail: detail})
}

// IsLoopbackHost reports whether a host name or literal address means this
// machine. Plain HTTP is allowed only there; everything else needs HTTPS,
// because a password crosses the connection during pairing.
func IsLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// IsLoopbackURL reports whether a URL points at this machine.
func IsLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return IsLoopbackHost(u.Hostname())
}

// RandomHex returns n random bytes as lowercase hexadecimal, the form every
// generated token in this project takes.
func RandomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// IsPlaceholder reports whether a config value is absent or still carries one of
// the values shipped in the examples, meaning no operator ever chose it. Such a
// value is safe to replace; anything else is the operator's and is kept.
func IsPlaceholder(v string) bool {
	v = strings.TrimSpace(v)
	return v == "" || strings.Contains(v, "replace-with-") || v == "change-me" || v == "admin"
}
