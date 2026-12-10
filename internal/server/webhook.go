package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jfrmorales/quayside/internal/config"
	"github.com/jfrmorales/quayside/internal/gitops"
)

// MaxWebhookBody caps the request body of a webhook.
const MaxWebhookBody = 1 << 20

// Webhook handles POST /hooks/{project} from Forgejo, Gitea and GitHub. A
// valid request only asks for a deploy of that project: the branch comes from
// the host config and the sha from the fetch.
type Webhook struct {
	Host   func() *config.Host
	Git    gitops.Git // resolves the default branch when the host config has none
	Submit func(Request) (*Job, Disposition)
	Log    *log.Logger
}

// Pattern is the route the webhook is mounted on.
const Pattern = "POST /hooks/{project}"

type pushPayload struct {
	Ref     string `json:"ref"`
	After   string `json:"after"`
	Deleted bool   `json:"deleted"`
}

type hookReply struct {
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
	Job    int64  `json:"job,omitempty"`
}

func (wh *Webhook) logf(format string, args ...any) {
	if wh.Log != nil {
		wh.Log.Printf(format, args...)
	}
}

func reply(w http.ResponseWriter, code int, r hookReply) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(r)
}

func (wh *Webhook) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("project")
	host := wh.Host()
	proj, ok := host.Projects[name]
	// Unknown projects and projects without a webhook secret look the same
	// from outside.
	if !ok || proj.WebhookSecretFile == "" {
		reply(w, http.StatusNotFound, hookReply{Status: "not found"})
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxWebhookBody))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			reply(w, http.StatusRequestEntityTooLarge, hookReply{Status: "too large"})
			return
		}
		reply(w, http.StatusBadRequest, hookReply{Status: "bad request"})
		return
	}
	secret, err := readSecret(proj.WebhookSecretFile)
	if err != nil {
		wh.logf("webhook %s: %v", name, err)
		reply(w, http.StatusInternalServerError, hookReply{Status: "server error"})
		return
	}
	if !validSignature(r.Header, body, secret) {
		wh.logf("webhook %s: bad or missing signature from %s", name, r.RemoteAddr)
		reply(w, http.StatusUnauthorized, hookReply{Status: "bad signature"})
		return
	}

	switch ev := event(r.Header); ev {
	case "ping":
		reply(w, http.StatusOK, hookReply{Status: "pong"})
		return
	case "push":
	default:
		reply(w, http.StatusAccepted, hookReply{Status: "ignored", Detail: fmt.Sprintf("event %q is not a push", ev)})
		return
	}
	var p pushPayload
	if err := json.Unmarshal(body, &p); err != nil {
		reply(w, http.StatusBadRequest, hookReply{Status: "bad payload"})
		return
	}
	if p.Deleted {
		reply(w, http.StatusAccepted, hookReply{Status: "ignored", Detail: "branch deleted"})
		return
	}

	branch := proj.Branch
	if branch == "" {
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		branch, err = wh.Git.DefaultBranch(ctx, proj.Path)
		cancel()
		if err != nil {
			// The fetch resolves the branch again and fails loudly if it
			// cannot; a queued deploy of an unchanged head is cheap.
			wh.logf("webhook %s: cannot resolve the default branch (%v); queueing anyway", name, err)
		}
	}
	if branch != "" && p.Ref != "refs/heads/"+branch {
		reply(w, http.StatusAccepted, hookReply{Status: "ignored", Detail: "push to " + p.Ref + ", deploying refs/heads/" + branch})
		return
	}

	j, disp := wh.Submit(Request{Project: name, Trigger: "webhook", SHA: p.After})
	if disp == Draining {
		reply(w, http.StatusServiceUnavailable, hookReply{Status: "draining", Detail: "the daemon is stopping; the poller will pick this up"})
		return
	}
	wh.logf("webhook %s: %s %.12s -> %s (job %d)", name, p.Ref, p.After, disp, j.ID)
	reply(w, http.StatusAccepted, hookReply{Status: string(disp), Job: j.ID})
}

// readSecret reads a webhook secret file; surrounding whitespace is ignored.
// It is read on every request, so a rotated secret applies at once.
func readSecret(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read webhook secret: %w", err)
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return nil, fmt.Errorf("webhook secret %s is empty", path)
	}
	return []byte(s), nil
}

// validSignature checks the HMAC-SHA256 of body. Forgejo and Gitea send the
// hex digest in X-Forgejo-Signature or X-Gitea-Signature; GitHub (and
// Forgejo too) sends "sha256=<hex>" in X-Hub-Signature-256. One valid header
// is enough.
func validSignature(h http.Header, body, secret []byte) bool {
	m := hmac.New(sha256.New, secret)
	m.Write(body)
	want := m.Sum(nil)
	check := func(hexSig string) bool {
		got, err := hex.DecodeString(strings.TrimSpace(hexSig))
		return err == nil && hmac.Equal(got, want)
	}
	for _, k := range []string{"X-Forgejo-Signature", "X-Gitea-Signature"} {
		if v := h.Get(k); v != "" && check(v) {
			return true
		}
	}
	if v, ok := strings.CutPrefix(h.Get("X-Hub-Signature-256"), "sha256="); ok && check(v) {
		return true
	}
	return false
}

// event returns the forge event name, lowercased.
func event(h http.Header) string {
	for _, k := range []string{"X-Forgejo-Event", "X-Gitea-Event", "X-GitHub-Event"} {
		if v := h.Get(k); v != "" {
			return strings.ToLower(v)
		}
	}
	return ""
}
