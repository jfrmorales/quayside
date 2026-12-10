// Package forge reads and writes commit statuses on Forgejo, Gitea and
// GitHub. quayside uses it for the CI gate (are the commit's checks green?)
// and to report its own deploys as a "quayside/deploy" status.
package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jfrmorales/quayside/internal/config"
)

// Context is the status context quayside writes. Statuses whose context
// starts with ContextPrefix are quayside's own and never count for the gate.
const (
	Context       = "quayside/deploy"
	ContextPrefix = "quayside/"
)

// Verdict is the combined CI state of a commit, quayside's own statuses left
// out.
type Verdict string

const (
	Green   Verdict = "green"   // at least one status, all success
	Pending Verdict = "pending" // some still running, none failed
	Red     Verdict = "red"     // some failure or error
	None    Verdict = "none"    // no CI status at all (CI skipped the commit, or has not started)
)

// State of a status quayside writes.
type State string

const (
	StatePending State = "pending"
	StateSuccess State = "success"
	StateFailure State = "failure"
	StateError   State = "error"
)

// Client talks to one forge.
type Client struct {
	Type      string // config.ForgeForgejo, ForgeGitea, ForgeGitHub
	URL       string // web root; for github, empty means https://api.github.com
	TokenFile string // read on every call, so a rotated token applies at once
	HTTP      *http.Client
}

// New returns the client of the host's forge, or nil when none is set up.
func New(f config.Forge) *Client {
	if !f.Configured() {
		return nil
	}
	return &Client{Type: f.Type, URL: f.URL, TokenFile: f.TokenFile, HTTP: &http.Client{Timeout: 20 * time.Second}}
}

func (c *Client) api(path string) string {
	if c.Type == config.ForgeGitHub {
		base := strings.TrimRight(c.URL, "/")
		if base == "" {
			base = "https://api.github.com"
		}
		return base + path
	}
	return strings.TrimRight(c.URL, "/") + "/api/v1" + path
}

func (c *Client) token() (string, error) {
	b, err := os.ReadFile(c.TokenFile)
	if err != nil {
		return "", fmt.Errorf("read forge token: %w", err)
	}
	t := strings.TrimSpace(string(b))
	if t == "" {
		return "", fmt.Errorf("forge token %s is empty", c.TokenFile)
	}
	return t, nil
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	tok, err := c.token()
	if err != nil {
		return err
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.api(path), rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "token "+tok)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode/100 != 2 {
		msg := strings.TrimSpace(string(data))
		if len(msg) > 200 {
			msg = msg[:200] + "..."
		}
		return fmt.Errorf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, msg)
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("%s %s: %w", method, path, err)
		}
	}
	return nil
}

func repoPath(repo string) (string, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" {
		return "", fmt.Errorf("bad forge repo %q", repo)
	}
	return url.PathEscape(owner) + "/" + url.PathEscape(name), nil
}

type status struct {
	Context string `json:"context"`
	State   string `json:"state"`  // GitHub
	Status  string `json:"status"` // Gitea, Forgejo
}

func (s status) state() string {
	if s.Status != "" {
		return s.Status
	}
	return s.State
}

// Check returns the CI verdict of a commit and a short summary such as
// "deploy/test (push): failure".
func (c *Client) Check(ctx context.Context, repo, sha string) (Verdict, string, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return "", "", err
	}
	var combined struct {
		Statuses []status `json:"statuses"`
	}
	if err := c.do(ctx, http.MethodGet, "/repos/"+rp+"/commits/"+url.PathEscape(sha)+"/status", nil, &combined); err != nil {
		return "", "", err
	}
	all := combined.Statuses
	if c.Type == config.ForgeGitHub {
		// GitHub Actions report check runs, not commit statuses.
		var runs struct {
			CheckRuns []struct {
				Name       string `json:"name"`
				Status     string `json:"status"`
				Conclusion string `json:"conclusion"`
			} `json:"check_runs"`
		}
		if err := c.do(ctx, http.MethodGet, "/repos/"+rp+"/commits/"+url.PathEscape(sha)+"/check-runs?per_page=100", nil, &runs); err != nil {
			return "", "", err
		}
		for _, r := range runs.CheckRuns {
			st := "pending"
			if r.Status == "completed" {
				switch r.Conclusion {
				case "success", "neutral", "skipped":
					st = "success"
				default:
					st = "failure"
				}
			}
			all = append(all, status{Context: r.Name, State: st})
		}
	}
	return combine(all)
}

// combine folds a list of statuses (the latest per context) into a verdict.
func combine(statuses []status) (Verdict, string, error) {
	var pending, red []string
	n := 0
	for _, s := range statuses {
		if strings.HasPrefix(s.Context, ContextPrefix) {
			continue
		}
		n++
		switch st := s.state(); st {
		case "success":
		case "pending", "running", "queued", "waiting", "":
			pending = append(pending, s.Context)
		case "warning":
			// Gitea's warning does not fail a commit.
		default: // failure, error, cancelled, skipped...
			red = append(red, s.Context+": "+st)
		}
	}
	switch {
	case len(red) > 0:
		return Red, strings.Join(red, ", "), nil
	case len(pending) > 0:
		return Pending, "waiting for " + strings.Join(pending, ", "), nil
	case n == 0:
		return None, "no CI status on this commit", nil
	}
	return Green, fmt.Sprintf("%d check(s) green", n), nil
}

// SetStatus writes a commit status with quayside's context.
func (c *Client) SetStatus(ctx context.Context, repo, sha string, state State, description, targetURL string) error {
	rp, err := repoPath(repo)
	if err != nil {
		return err
	}
	if sha == "" {
		return errors.New("no sha")
	}
	if len(description) > 140 {
		description = description[:137] + "..."
	}
	body := map[string]string{"state": string(state), "context": Context, "description": description}
	if targetURL != "" {
		body["target_url"] = targetURL
	}
	return c.do(ctx, http.MethodPost, "/repos/"+rp+"/statuses/"+url.PathEscape(sha), body, nil)
}
