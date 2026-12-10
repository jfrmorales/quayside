package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jfrmorales/quayside/internal/config"
	"github.com/jfrmorales/quayside/internal/gitops/gitopsfake"
)

type hookFixture struct {
	t         *testing.T
	host      *config.Host
	git       *gitopsfake.Fake
	submitted []Request
	mux       *http.ServeMux
}

const testSecret = "s3cret"

func newHookFixture(t *testing.T) *hookFixture {
	dir := t.TempDir()
	secret := filepath.Join(dir, "shop.secret")
	if err := os.WriteFile(secret, []byte(testSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := &hookFixture{t: t, git: gitopsfake.New()}
	f.host = &config.Host{Projects: map[string]config.Project{
		"shop":   {Path: "/r/shop", WebhookSecretFile: secret},
		"pinned": {Path: "/r/pinned", Branch: "release", WebhookSecretFile: secret},
		"nohook": {Path: "/r/nohook"},
	}}
	f.git.Repos["/r/shop"] = &gitopsfake.Repo{Default: "main"}
	f.mux = http.NewServeMux()
	f.mux.Handle(Pattern, &Webhook{
		Host: func() *config.Host { return f.host }, Git: f.git,
		Submit: func(r Request) (*Job, Disposition) {
			f.submitted = append(f.submitted, r)
			return &Job{ID: int64(len(f.submitted))}, Started
		},
	})
	return f
}

func sign(body, secret string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(body))
	return hex.EncodeToString(m.Sum(nil))
}

func (f *hookFixture) post(project, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/hooks/"+project, strings.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	f.mux.ServeHTTP(w, req)
	return w
}

const pushMain = `{"ref":"refs/heads/main","after":"abc123","deleted":false}`

func TestWebhookForges(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers map[string]string
	}{
		{"forgejo", map[string]string{"X-Forgejo-Event": "push", "X-Forgejo-Signature": sign(pushMain, testSecret)}},
		{"gitea", map[string]string{"X-Gitea-Event": "push", "X-Gitea-Signature": sign(pushMain, testSecret)}},
		{"github", map[string]string{"X-GitHub-Event": "push", "X-Hub-Signature-256": "sha256=" + sign(pushMain, testSecret)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHookFixture(t)
			w := f.post("shop", pushMain, tc.headers)
			if w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), `"started"`) {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
			if len(f.submitted) != 1 || f.submitted[0] != (Request{Project: "shop", Trigger: "webhook", SHA: "abc123"}) {
				t.Errorf("submitted %+v", f.submitted)
			}
		})
	}
}

func TestWebhookRejections(t *testing.T) {
	good := map[string]string{"X-Forgejo-Event": "push", "X-Forgejo-Signature": sign(pushMain, testSecret)}
	for _, tc := range []struct {
		name, project, body string
		headers             map[string]string
		code                int
	}{
		{"unknown project", "nope", pushMain, good, 404},
		{"no secret configured", "nohook", pushMain, good, 404},
		{"no signature", "shop", pushMain, map[string]string{"X-Forgejo-Event": "push"}, 401},
		{"wrong secret", "shop", pushMain, map[string]string{"X-Forgejo-Event": "push", "X-Forgejo-Signature": sign(pushMain, "other")}, 401},
		{"tampered body", "shop", strings.Replace(pushMain, "abc123", "evil00", 1), good, 401},
		{"github without prefix", "shop", pushMain, map[string]string{"X-GitHub-Event": "push", "X-Hub-Signature-256": sign(pushMain, testSecret)}, 401},
		{"other branch", "shop", `{"ref":"refs/heads/dev","after":"x"}`,
			map[string]string{"X-Forgejo-Event": "push", "X-Forgejo-Signature": sign(`{"ref":"refs/heads/dev","after":"x"}`, testSecret)}, 202},
		{"tag push", "shop", `{"ref":"refs/tags/v1","after":"x"}`,
			map[string]string{"X-Forgejo-Event": "push", "X-Forgejo-Signature": sign(`{"ref":"refs/tags/v1","after":"x"}`, testSecret)}, 202},
		{"deleted branch", "shop", `{"ref":"refs/heads/main","after":"0","deleted":true}`,
			map[string]string{"X-Forgejo-Event": "push", "X-Forgejo-Signature": sign(`{"ref":"refs/heads/main","after":"0","deleted":true}`, testSecret)}, 202},
		{"not a push", "shop", pushMain, map[string]string{"X-Forgejo-Event": "issues", "X-Forgejo-Signature": sign(pushMain, testSecret)}, 202},
		{"main on a release-pinned project", "pinned", pushMain, good, 202},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHookFixture(t)
			w := f.post(tc.project, tc.body, tc.headers)
			if w.Code != tc.code {
				t.Errorf("code %d, want %d: %s", w.Code, tc.code, w.Body)
			}
			if len(f.submitted) != 0 {
				t.Errorf("submitted %+v", f.submitted)
			}
		})
	}
}

func TestWebhookPing(t *testing.T) {
	f := newHookFixture(t)
	w := f.post("shop", `{}`, map[string]string{"X-GitHub-Event": "ping", "X-Hub-Signature-256": "sha256=" + sign(`{}`, testSecret)})
	if w.Code != 200 || len(f.submitted) != 0 {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

func TestWebhookBodyCap(t *testing.T) {
	f := newHookFixture(t)
	big := strings.Repeat("x", MaxWebhookBody+1)
	w := f.post("shop", big, map[string]string{"X-Forgejo-Event": "push", "X-Forgejo-Signature": sign(big, testSecret)})
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("code %d", w.Code)
	}
}

func TestWebhookOnlyPOST(t *testing.T) {
	f := newHookFixture(t)
	f.mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(299) })
	w := httptest.NewRecorder()
	f.mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/hooks/shop", nil))
	if w.Code != 299 {
		t.Errorf("GET reached the webhook: %d", w.Code)
	}
}
