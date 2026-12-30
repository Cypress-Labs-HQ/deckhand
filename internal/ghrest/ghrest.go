// Package ghrest is the minimal GitHub REST client for classic self-hosted
// runners: JIT runner configs, listing/deleting runners and registration
// tokens, scoped to one repo or org. The scale-set API (internal/broker via
// actions/scaleset) is a different protocol and does not cover these.
package ghrest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// TokenSource yields a bearer token for each request.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

type staticToken string

func (s staticToken) Token(context.Context) (string, error) { return string(s), nil }

// StaticToken wraps a PAT / gh CLI token.
func StaticToken(token string) TokenSource { return staticToken(token) }

// Client talks to one repo's or org's self-hosted runner endpoints.
type Client struct {
	base  string // API root, e.g. https://api.github.com
	scope string // "/repos/{owner}/{repo}" or "/orgs/{org}"
	ts    TokenSource
	http  *http.Client
}

// Option customizes a Client.
type Option func(*Client)

// WithAPIBase overrides the API root (tests, unusual GHES layouts).
func WithAPIBase(base string) Option {
	return func(c *Client) { c.base = strings.TrimSuffix(base, "/") }
}

// New builds a client for a GitHub org or repo URL.
func New(githubURL string, ts TokenSource, opts ...Option) (*Client, error) {
	base, scope, err := parseTarget(githubURL)
	if err != nil {
		return nil, err
	}
	c := &Client{base: base, scope: scope, ts: ts, http: &http.Client{Timeout: 30 * time.Second}}
	for _, o := range opts {
		o(c)
	}
	return c, nil
}

// parseTarget maps a github.com or GHES org/repo URL to its API root and
// runner-endpoint scope.
func parseTarget(raw string) (base, scope string, err error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return "", "", fmt.Errorf("github url %q is not a full URL", raw)
	}
	path := strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git")
	parts := strings.Split(path, "/")
	switch {
	case path == "" || len(parts) > 2 || parts[0] == "enterprises":
		return "", "", fmt.Errorf("github url %q: want an org or repo URL", raw)
	case len(parts) == 1:
		scope = "/orgs/" + parts[0]
	default:
		scope = "/repos/" + parts[0] + "/" + parts[1]
	}
	if strings.EqualFold(u.Host, "github.com") {
		base = "https://api.github.com"
	} else {
		base = u.Scheme + "://" + u.Host + "/api/v3"
	}
	return base, scope, nil
}

// Runner is a registered self-hosted runner.
type Runner struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"` // "online" | "offline"
	Busy   bool   `json:"busy"`
}

// JITRequest describes a just-in-time (single-job, auto-deregistering) runner.
type JITRequest struct {
	Name          string   `json:"name"`
	RunnerGroupID int      `json:"runner_group_id"`
	Labels        []string `json:"labels"`
	WorkFolder    string   `json:"work_folder,omitempty"`
}

// JITConfig is the minted runner: its ID and the config the runner consumes.
type JITConfig struct {
	RunnerID         int64
	EncodedJITConfig string
}

// GenerateJITConfig registers a JIT runner and returns its encoded config.
func (c *Client) GenerateJITConfig(ctx context.Context, req JITRequest) (*JITConfig, error) {
	var out struct {
		Runner  Runner `json:"runner"`
		Encoded string `json:"encoded_jit_config"`
	}
	if err := c.do(ctx, http.MethodPost, c.scope+"/actions/runners/generate-jitconfig", req, &out); err != nil {
		return nil, fmt.Errorf("generate jit config: %w", err)
	}
	if out.Encoded == "" {
		return nil, errors.New("generate jit config: empty encoded_jit_config in response")
	}
	return &JITConfig{RunnerID: out.Runner.ID, EncodedJITConfig: out.Encoded}, nil
}

const perPage = 100

// ListRunners returns every self-hosted runner registered on the target.
func (c *Client) ListRunners(ctx context.Context) ([]Runner, error) {
	return c.listRunners(ctx, nil)
}

func (c *Client) listRunners(ctx context.Context, extra url.Values) ([]Runner, error) {
	var all []Runner
	for page := 1; ; page++ {
		q := url.Values{"per_page": {strconv.Itoa(perPage)}, "page": {strconv.Itoa(page)}}
		for k, v := range extra {
			q[k] = v
		}
		var out struct {
			Runners []Runner `json:"runners"`
		}
		if err := c.do(ctx, http.MethodGet, c.scope+"/actions/runners?"+q.Encode(), nil, &out); err != nil {
			return nil, fmt.Errorf("list runners: %w", err)
		}
		all = append(all, out.Runners...)
		if len(out.Runners) < perPage {
			return all, nil
		}
	}
}

// RunnerByName returns the runner with exactly this name, or (nil, nil).
func (c *Client) RunnerByName(ctx context.Context, name string) (*Runner, error) {
	// The name filter narrows server-side; exact matching stays client-side
	// so a looser server match can never pick the wrong runner.
	list, err := c.listRunners(ctx, url.Values{"name": {name}})
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i].Name == name {
			return &list[i], nil
		}
	}
	return nil, nil
}

// DeleteRunner removes a runner registration; an already-gone runner is not
// an error.
func (c *Client) DeleteRunner(ctx context.Context, id int64) error {
	err := c.do(ctx, http.MethodDelete, c.scope+"/actions/runners/"+strconv.FormatInt(id, 10), nil, nil)
	var se *StatusError
	if errors.As(err, &se) && se.Code == http.StatusNotFound {
		return nil
	}
	if err != nil {
		return fmt.Errorf("delete runner %d: %w", id, err)
	}
	return nil
}

// RegistrationToken mints (and discards) a runner registration token — a
// side-effect-free proof that the credential may register runners here.
func (c *Client) RegistrationToken(ctx context.Context) (time.Time, error) {
	var out struct {
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := c.do(ctx, http.MethodPost, c.scope+"/actions/runners/registration-token", nil, &out); err != nil {
		return time.Time{}, fmt.Errorf("registration token: %w", err)
	}
	return out.ExpiresAt, nil
}

// StatusError is a non-2xx API response.
type StatusError struct {
	Code    int
	Message string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("github api %d: %s", e.Code, e.Message)
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	token, err := c.ts.Token(ctx)
	if err != nil {
		return err
	}
	return doJSON(ctx, c.http, method, c.base+path, "Bearer "+token, in, out)
}

func doJSON(ctx context.Context, hc *http.Client, method, url, auth string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("Authorization", auth)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var msg struct {
			Message string `json:"message"`
		}
		text := strings.TrimSpace(string(raw))
		if json.Unmarshal(raw, &msg) == nil && msg.Message != "" {
			text = msg.Message
		}
		if len(text) > 200 {
			text = text[:200]
		}
		return &StatusError{Code: resp.StatusCode, Message: text}
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}
