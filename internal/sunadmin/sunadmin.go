// Package sunadmin is Earth's client for Sun's owner API.
//
// Earth uses it for one thing: to register itself with a Sun and obtain its own
// runner credential, so an operator can pair the two by typing Sun's address and
// admin password into Earth's dashboard instead of editing two YAML files.
//
// The flow mirrors what the dashboard does: sign in to get a session cookie, read
// the CSRF token the API demands on every write, create the Earth, then issue its
// credential. The password is used for that sign-in and never stored or logged.
package sunadmin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"time"
)

// maxBodyBytes bounds a response. These are small JSON documents, so anything
// larger is a wrong address answering HTML rather than a Sun.
const maxBodyBytes = 1 << 20

// Error is a refusal or failure from Sun, carrying Sun's own sentence so Earth's
// dashboard can show what the operator actually has to fix.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("Sun answered %d", e.Status)
}

// IsPasswordRefusal reports whether Sun rejected the admin password.
func (e *Error) IsPasswordRefusal() bool { return e.Status == http.StatusUnauthorized }

// Runner is one Earth as Sun lists it.
type Runner struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Revoked bool   `json:"revoked"`
	Status  string `json:"status"`
}

// Credential is what Sun hands back when a runner credential is issued.
type Credential struct {
	RunnerID    string `json:"runner_id"`
	RunnerToken string `json:"runner_token"`
	Generation  int    `json:"generation"`
}

// Client is one Earth's authenticated conversation with one Sun.
type Client struct {
	base   string
	http   *http.Client
	csrf   string
	origin string
}

// New builds a client for a Sun at base. The address rule is the same one
// earth.yaml enforces: HTTPS anywhere, plain HTTP only on loopback, because the
// admin password crosses this connection during pairing.
func New(base string) (*Client, error) {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, errors.New("enter Sun's address as a full URL, for example https://sun.example.com")
	}
	if u.Scheme == "http" && !isLoopback(u.Hostname()) {
		return nil, errors.New("Sun is on another machine, so its address has to be HTTPS")
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	origin := u.Scheme + "://" + u.Host
	return &Client{base: base, http: &http.Client{Timeout: 20 * time.Second, Jar: jar}, origin: origin}, nil
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Close ends the session it opened. Best effort: a session left to expire on its
// own is not a problem worth failing a pairing over.
func (c *Client) Close(ctx context.Context) {
	if c.csrf == "" {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/api/auth/logout", nil)
	if err != nil {
		return
	}
	c.addHeaders(req)
	_, _ = c.http.Do(req)
}

// Login signs in with the admin password and reads the CSRF token Sun requires
// on writes. A wrong password is reported as such rather than as a failure to
// reach Sun, because the two need different fixes.
func (c *Client) Login(ctx context.Context, password string) error {
	body, _ := json.Marshal(map[string]string{"password": password})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/api/auth/login", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", c.origin)
	resp, err := c.http.Do(req)
	if err != nil {
		return unreachable(c.base)
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return errors.New("Sun refused that admin password")
	}
	if resp.StatusCode == http.StatusForbidden {
		return errors.New("this Sun needs an admin password before an Earth can pair with it")
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &Error{Status: resp.StatusCode, Message: message(raw, "Sun refused the sign-in")}
	}
	// The CSRF token is issued by the status call, not by the sign-in, so it is
	// read after the session cookie is in the jar.
	status, err := c.get(ctx, "/api/auth/status")
	if err != nil {
		return err
	}
	var st struct {
		Authenticated bool   `json:"authenticated"`
		CSRF          string `json:"csrf_token"`
		PasswordReq   bool   `json:"password_required"`
	}
	if err := json.Unmarshal(status, &st); err != nil {
		return errors.New("Sun answered with something that is not a TresorBot dashboard; check the address")
	}
	if !st.Authenticated {
		return errors.New("Sun did not accept the sign-in; check the admin password")
	}
	if st.CSRF == "" {
		return errors.New("Sun did not hand back the token needed to pair; is it an older TresorBot?")
	}
	c.csrf = st.CSRF
	return nil
}

// Runners lists the Earths Sun already knows, so re-pairing can reuse this
// Earth's identity instead of leaving a duplicate entry behind.
func (c *Client) Runners(ctx context.Context) ([]Runner, error) {
	raw, err := c.get(ctx, "/api/runners")
	if err != nil {
		return nil, err
	}
	var out []Runner
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, errors.New("Sun answered with something this Earth could not read")
	}
	return out, nil
}

// CreateRunner registers a new Earth and returns its id.
func (c *Client) CreateRunner(ctx context.Context, name string) (string, error) {
	raw, err := c.post(ctx, "/api/runners", map[string]string{"name": name})
	if err != nil {
		return "", err
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.ID == "" {
		return "", errors.New("Sun did not answer with the new Earth's id")
	}
	return out.ID, nil
}

// IssueCredential mints a runner token for a registered Earth. The token is the
// only thing Earth needs to connect, and Sun shows it only here.
func (c *Client) IssueCredential(ctx context.Context, runnerID string) (Credential, error) {
	raw, err := c.post(ctx, "/api/runners/"+url.PathEscape(runnerID)+"/credential", map[string]any{})
	if err != nil {
		return Credential{}, err
	}
	var out Credential
	if err := json.Unmarshal(raw, &out); err != nil || out.RunnerToken == "" {
		return Credential{}, errors.New("Sun did not answer with an Earth credential")
	}
	return out, nil
}

func (c *Client) get(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return nil, err
	}
	c.addHeaders(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, unreachable(c.base)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &Error{Status: resp.StatusCode, Message: message(raw, "Sun refused the request")}
	}
	return raw, nil
}

func (c *Client) post(ctx context.Context, path string, payload any) ([]byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	c.addHeaders(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, unreachable(c.base)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &Error{Status: resp.StatusCode, Message: message(raw, "Sun refused the request")}
	}
	return raw, nil
}

// addHeaders sends the CSRF token and Origin Sun requires on a write. A missing
// one is refused, which is the point: this is the same protection the dashboard
// gets from its own browser.
func (c *Client) addHeaders(req *http.Request) {
	req.Header.Set("Origin", c.origin)
	if c.csrf != "" {
		req.Header.Set("X-CSRF-Token", c.csrf)
	}
}

// message pulls Sun's own error sentence out of a JSON body, falling back to a
// plain statement when the answer was not JSON.
func message(raw []byte, fallback string) string {
	var failure struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &failure) == nil {
		if failure.Message != "" {
			return failure.Message
		}
		if failure.Error != "" {
			return failure.Error
		}
	}
	return fallback
}

func unreachable(base string) error {
	return fmt.Errorf("nothing answered at %s; check Sun's address and that it is running", base)
}
