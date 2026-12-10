package web

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jfrmorales/quayside/internal/config"
	"github.com/jfrmorales/quayside/internal/deploylog"
	"github.com/jfrmorales/quayside/internal/pipeline"
	"github.com/jfrmorales/quayside/internal/store"
)

type fixture struct {
	t      *testing.T
	state  string
	host   *config.Host
	st     *store.Store
	srv    *Server
	h      http.Handler
	target func(context.Context, string) ([]pipeline.Target, error)
}

const secretValue = "s3cr3t-value-do-not-leak"

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	state := filepath.Join(root, "state")
	shopDir := filepath.Join(root, "shop")
	apiDir := filepath.Join(root, "api")
	for _, d := range []string{shopDir, apiDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// The secret source file holds a value that must never be shown.
	if err := os.WriteFile(filepath.Join(shopDir, "app.env.sops"), []byte("PASSWORD="+secretValue), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shopDir, ".quayside.yaml"), []byte("compose:\n  dir: deploy\n  files: [compose.yaml]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(shopDir, "deploy"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shopDir, "deploy", "compose.yaml"), []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	host := &config.Host{
		StateDir: state,
		Projects: map[string]config.Project{
			"shop": {Path: shopDir, Branch: "release", Secrets: []config.Secret{
				{Source: "repo", File: "app.env.sops", Dest: ".env", Mode: "0600"},
			}},
			"api": {Path: apiDir},
		},
	}
	st, err := store.Open(context.Background(), state)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f := &fixture{t: t, state: state, host: host, st: st}
	f.target = func(context.Context, string) ([]pipeline.Target, error) {
		return []pipeline.Target{{SHA: "aaaaaaaaaaaa", Tag: "qs-aaaaaaaaaaaa", Time: time.Now().Add(-time.Hour)}}, nil
	}
	srv, err := New(Options{
		Host: host, Store: st, Version: "test-1", ConfigPath: "/cfg/config.yaml",
		Targets: func(ctx context.Context, p string) ([]pipeline.Target, error) { return f.target(ctx, p) },
	})
	if err != nil {
		t.Fatal(err)
	}
	f.srv, f.h = srv, srv.Handler()
	return f
}

// deploy records a finished (or running, when result is "") deploy with a log.
func (f *fixture) deploy(project, sha, result, step, logText string) int64 {
	f.t.Helper()
	ctx := context.Background()
	id, err := f.st.StartDeploy(ctx, project, sha, "", "manual", "")
	if err != nil {
		f.t.Fatal(err)
	}
	lg, err := deploylog.Create(f.state, project, id, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	lg.Write([]byte(logText))
	lg.Close()
	if err := f.st.SetLogPath(ctx, id, lg.Path()); err != nil {
		f.t.Fatal(err)
	}
	if result != "" {
		if err := f.st.FinishDeploy(ctx, id, result, step, ""); err != nil {
			f.t.Fatal(err)
		}
	}
	return id
}

func (f *fixture) get(method, path string) (int, string, http.Header) {
	f.t.Helper()
	req := httptest.NewRequest(method, path, nil)
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	body, _ := io.ReadAll(rec.Result().Body)
	return rec.Code, string(body), rec.Header()
}

func TestOverviewRendersProjectsAndBadges(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.deploy("shop", strings.Repeat("a", 40), store.ResultSucceeded, "", "==> sync\n")
	f.deploy("api", strings.Repeat("b", 40), store.ResultFailed, "build", "==> build\n")
	f.st.SetCurrent(ctx, "shop", strings.Repeat("a", 40), true)
	f.st.SetHold(ctx, "api", strings.Repeat("c", 40))

	code, body, _ := f.get("GET", "/")
	if code != 200 {
		t.Fatalf("code %d", code)
	}
	for _, want := range []string{
		`href="/p/shop"`, `href="/p/api"`, "aaaaaaaaaaaa",
		`badge succeeded`, `badge failed`, `badge hold`, "cccccccccccc",
		"test-1", "/cfg/config.yaml", f.state, "Recent deploys",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("overview lacks %q", want)
		}
	}
	if strings.Contains(body, strings.Repeat("a", 40)) {
		t.Error("overview shows a full sha, want the short form")
	}
}

func TestOverviewEmptyStore(t *testing.T) {
	f := newFixture(t)
	code, body, _ := f.get("GET", "/")
	if code != 200 || !strings.Contains(body, "no deploys") || !strings.Contains(body, "No deploys recorded yet") {
		t.Errorf("code=%d", code)
	}
}

func TestProjectPage(t *testing.T) {
	f := newFixture(t)
	f.deploy("shop", strings.Repeat("a", 40), store.ResultWarning, "", "==> sync\n")
	code, body, _ := f.get("GET", "/p/shop")
	if code != 200 {
		t.Fatalf("code %d", code)
	}
	for _, want := range []string{
		"release", "compose.yaml", ".env", "qs-aaaaaaaaaaaa", "quayside rollback shop &lt;sha&gt;",
		"quayside release shop", "badge warning", "/p/shop/deploys/1",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("project page lacks %q", want)
		}
	}
	if _, body, _ := f.get("GET", "/p/api"); !strings.Contains(body, "remote HEAD") {
		t.Error("project without branch should say remote HEAD")
	}
}

func TestProjectPageDockerErrorIsInline(t *testing.T) {
	f := newFixture(t)
	f.target = func(context.Context, string) ([]pipeline.Target, error) {
		return nil, errors.New("Cannot connect to the Docker daemon")
	}
	code, body, _ := f.get("GET", "/p/shop")
	if code != 200 || !strings.Contains(body, "Rollback targets unavailable") || !strings.Contains(body, "Cannot connect") {
		t.Errorf("code=%d, want 200 with an inline notice", code)
	}
}

func TestProjectPagePagination(t *testing.T) {
	f := newFixture(t)
	for i := 0; i < 55; i++ {
		f.deploy("shop", "abc", store.ResultSucceeded, "", "x\n")
	}
	_, p1, _ := f.get("GET", "/p/shop")
	if !strings.Contains(p1, "older") || strings.Contains(p1, `href="/p/shop/deploys/5"`) {
		t.Error("page 1 should link to older and hold ids 55..6")
	}
	_, p2, _ := f.get("GET", "/p/shop?page=2")
	if !strings.Contains(p2, `href="/p/shop/deploys/5"`) || strings.Contains(p2, "older") || !strings.Contains(p2, "newer") {
		t.Error("page 2 should hold ids 5..1 with only a newer link")
	}
	if code, _, _ := f.get("GET", "/p/shop?page=zero"); code != 400 {
		t.Errorf("bad page: %d", code)
	}
}

func TestUnknownProjectAndDeploy404(t *testing.T) {
	f := newFixture(t)
	id := f.deploy("shop", "abc", store.ResultSucceeded, "", "x\n")
	for _, p := range []string{
		"/p/nope", "/p/nope/deploys/1", "/p/shop/deploys/999", "/p/shop/deploys/abc",
		"/p/shop/deploys/-1", "/p/api/deploys/" + itoa(id), "/p/nope/deploys/1/log", "/elsewhere", "/p/shop/x",
	} {
		if code, _, _ := f.get("GET", p); code != 404 {
			t.Errorf("%s: got %d, want 404", p, code)
		}
	}
}

func itoa(i int64) string { return strconv.FormatInt(i, 10) }

func TestDeployPageShowsLogWithSteps(t *testing.T) {
	f := newFixture(t)
	id := f.deploy("shop", strings.Repeat("a", 40), store.ResultFailed, "build",
		"==> sync\nfetched <b>x</b>\n==> build\nWARNING: slow\nboom\n")
	code, body, _ := f.get("GET", "/p/shop/deploys/"+itoa(id))
	if code != 200 {
		t.Fatalf("code %d", code)
	}
	for _, want := range []string{
		`id="step-1"`, `id="step-2"`, `==&gt; build`, `class="warn"`, "fetched &lt;b&gt;x&lt;/b&gt;",
		"badge failed", strings.Repeat("a", 40),
	} {
		if !strings.Contains(body, want) {
			t.Errorf("deploy page lacks %q", want)
		}
	}
	if strings.Contains(body, "data-follow") {
		t.Error("finished deploy must not follow")
	}
}

func TestRunningDeployFollowsAndLogOffset(t *testing.T) {
	f := newFixture(t)
	id := f.deploy("shop", "abc", "", "", "==> sync\nline two\npartial")
	path := "/p/shop/deploys/" + itoa(id)
	_, body, _ := f.get("GET", path)
	if !strings.Contains(body, `data-follow="`+path+`/log"`) || !strings.Contains(body, `data-offset="18"`) {
		t.Errorf("running deploy should follow from the last complete line:\n%s", body)
	}
	if strings.Contains(body, "partial") {
		t.Error("a partial last line must wait for its newline")
	}

	code, chunk, h := f.get("GET", path+"/log?offset=0")
	if code != 200 || chunk != "==> sync\nline two\n" || h.Get("X-Next-Offset") != "18" || h.Get("X-Deploy-Running") != "1" {
		t.Errorf("first chunk: %d %q %v", code, chunk, h)
	}
	// Nothing new yet.
	_, chunk, h = f.get("GET", path+"/log?offset=18")
	if chunk != "" || h.Get("X-Next-Offset") != "18" {
		t.Errorf("no new bytes expected, got %q next=%s", chunk, h.Get("X-Next-Offset"))
	}
	// The deploy appends and finishes: only the new bytes come back.
	lf, err := os.OpenFile(deploylog.Path(f.state, "shop", id), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	lf.WriteString(" line\n==> record\n")
	lf.Close()
	f.st.FinishDeploy(context.Background(), id, store.ResultSucceeded, "", "")
	_, chunk, h = f.get("GET", path+"/log?offset=18")
	if chunk != "partial line\n==> record\n" || h.Get("X-Deploy-Running") != "0" || h.Get("X-Next-Offset") != "42" {
		t.Errorf("tail chunk: %q %v", chunk, h)
	}
	if code, _, _ := f.get("GET", path+"/log?offset=-5"); code != 400 {
		t.Errorf("negative offset: %d", code)
	}
	_, chunk, _ = f.get("GET", path+"/log?offset=99999")
	if chunk != "" {
		t.Errorf("offset past the end should be empty, got %q", chunk)
	}
}

func TestLogPathOutsideStateIsRefused(t *testing.T) {
	f := newFixture(t)
	outside := filepath.Join(t.TempDir(), "passwd")
	os.WriteFile(outside, []byte("root:x:0:0 TOPSECRET"), 0o600)
	id := f.deploy("shop", "abc", store.ResultSucceeded, "", "ok\n")
	if err := f.st.SetLogPath(context.Background(), id, outside); err != nil {
		t.Fatal(err)
	}
	path := "/p/shop/deploys/" + itoa(id)
	code, body, _ := f.get("GET", path)
	if code != 200 || strings.Contains(body, "TOPSECRET") || !strings.Contains(body, "outside the state directory") {
		t.Errorf("page: code=%d, secret leaked=%v", code, strings.Contains(body, "TOPSECRET"))
	}
	code, body, _ = f.get("GET", path+"/log")
	if code != 403 || strings.Contains(body, "TOPSECRET") {
		t.Errorf("log endpoint: code=%d body=%q", code, body)
	}

	// Dot-dot and relative paths, and a symlink inside logs pointing out.
	for _, p := range []string{
		filepath.Join(f.state, "logs", "shop", "..", "..", "..", filepath.Base(filepath.Dir(outside)), "passwd"),
		"relative/path.log",
	} {
		f.st.SetLogPath(context.Background(), id, p)
		if code, body, _ := f.get("GET", path+"/log"); code == 200 || strings.Contains(body, "TOPSECRET") {
			t.Errorf("%q served: %d", p, code)
		}
	}
	link := filepath.Join(f.state, "logs", "shop", "link.log")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	f.st.SetLogPath(context.Background(), id, link)
	if code, body, _ := f.get("GET", path+"/log"); code != 403 || strings.Contains(body, "TOPSECRET") {
		t.Errorf("symlink escape: %d", code)
	}
}

func TestMissingLogFile(t *testing.T) {
	f := newFixture(t)
	id, _ := f.st.StartDeploy(context.Background(), "shop", "abc", "", "manual", "")
	f.st.FinishDeploy(context.Background(), id, store.ResultRejected, "hold", "in hold")
	path := "/p/shop/deploys/" + itoa(id)
	if code, body, _ := f.get("GET", path); code != 200 || !strings.Contains(body, "No log file") || !strings.Contains(body, "in hold") {
		t.Errorf("code=%d", code)
	}
	if code, _, _ := f.get("GET", path+"/log"); code != 404 {
		t.Errorf("log of a deploy without file: %d", code)
	}
}

func TestLogIsCapped(t *testing.T) {
	f := newFixture(t)
	line := strings.Repeat("x", 99) + "\n"
	big := strings.Repeat(line, MaxLogBytes/100+1000)
	id := f.deploy("shop", "abc", store.ResultSucceeded, "", big)
	code, body, _ := f.get("GET", "/p/shop/deploys/"+itoa(id))
	if code != 200 || !strings.Contains(body, "Log truncated") || len(body) > MaxLogBytes+MaxLogBytes/10 {
		t.Errorf("code=%d len=%d", code, len(body))
	}
	_, chunk, h := f.get("GET", "/p/shop/deploys/"+itoa(id)+"/log")
	if len(chunk) > MaxLogBytes || !strings.HasSuffix(chunk, "\n") || h.Get("X-Next-Offset") == "" {
		t.Errorf("chunk len=%d", len(chunk))
	}
}

func TestOnlyGetAndHead(t *testing.T) {
	f := newFixture(t)
	for _, m := range []string{"POST", "PUT", "DELETE", "PATCH"} {
		for _, p := range []string{"/", "/p/shop", "/api/status", "/healthz", "/nope"} {
			code, _, h := f.get(m, p)
			if code != 405 || h.Get("Allow") != "GET, HEAD" {
				t.Errorf("%s %s: %d allow=%q", m, p, code, h.Get("Allow"))
			}
		}
	}
	if code, _, _ := f.get("HEAD", "/healthz"); code != 200 {
		t.Errorf("HEAD: %d", code)
	}
}

func TestSecurityHeaders(t *testing.T) {
	f := newFixture(t)
	for _, p := range []string{"/", "/p/shop", "/nope", "/healthz", "/static/app.js", "/api/status"} {
		_, _, h := f.get("GET", p)
		csp := h.Get("Content-Security-Policy")
		if !strings.Contains(csp, "default-src 'self'") || !strings.Contains(csp, "script-src 'self'") ||
			strings.Contains(csp, "unsafe-inline") {
			t.Errorf("%s CSP: %q", p, csp)
		}
		if h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Referrer-Policy") != "no-referrer" || h.Get("X-Frame-Options") != "DENY" {
			t.Errorf("%s headers: %v", p, h)
		}
	}
}

func TestPagesHaveNoInlineScriptOrExternalResources(t *testing.T) {
	f := newFixture(t)
	f.deploy("shop", "abc", store.ResultSucceeded, "", "x\n")
	for _, p := range []string{"/", "/p/shop", "/p/shop/deploys/1"} {
		_, body, _ := f.get("GET", p)
		for _, bad := range []string{"http://", "https://", "<style", "onclick=", "javascript:"} {
			if strings.Contains(body, bad) {
				t.Errorf("%s contains %q", p, bad)
			}
		}
		if strings.Contains(body, "<script>") {
			t.Errorf("%s has an inline script", p)
		}
	}
}

func TestSecretValuesNeverAppear(t *testing.T) {
	f := newFixture(t)
	f.deploy("shop", "abc", store.ResultSucceeded, "", "==> secrets\n")
	for _, p := range []string{"/", "/p/shop", "/p/shop/deploys/1", "/api/status"} {
		_, body, _ := f.get("GET", p)
		if strings.Contains(body, secretValue) {
			t.Errorf("%s leaks a secret value", p)
		}
	}
	_, body, _ := f.get("GET", "/p/shop")
	if !strings.Contains(body, ".env") || !strings.Contains(body, "0600") {
		t.Error("secret destination and mode should be listed")
	}
}

func TestInvalidProjectFileIsNoticeNotError(t *testing.T) {
	f := newFixture(t)
	os.WriteFile(filepath.Join(f.host.Projects["api"].Path, ".quayside.yaml"), []byte("bogus: 1\n"), 0o644)
	code, body, _ := f.get("GET", "/p/api")
	if code != 200 || !strings.Contains(body, "Invalid .quayside.yaml") {
		t.Errorf("code=%d", code)
	}
}

func TestAPIStatusAndHealthz(t *testing.T) {
	f := newFixture(t)
	f.deploy("shop", strings.Repeat("a", 40), store.ResultSucceeded, "", "x\n")
	f.st.SetCurrent(context.Background(), "shop", strings.Repeat("a", 40), true)
	code, body, h := f.get("GET", "/api/status")
	if code != 200 || !strings.HasPrefix(h.Get("Content-Type"), "application/json") {
		t.Fatalf("code=%d %v", code, h)
	}
	for _, want := range []string{`"name":"shop"`, `"name":"api"`, `"result":"succeeded"`, `"current_sha":"` + strings.Repeat("a", 40)} {
		if !strings.Contains(body, want) {
			t.Errorf("api lacks %q: %s", want, body)
		}
	}
	if code, body, _ := f.get("GET", "/healthz"); code != 200 || body != "ok" {
		t.Errorf("healthz: %d %q", code, body)
	}
}

func TestTargetsCache(t *testing.T) {
	f := newFixture(t)
	calls := 0
	now := time.Now()
	srv, err := New(Options{Host: f.host, Store: f.st, TargetsTTL: time.Minute, Now: func() time.Time { return now },
		Targets: func(context.Context, string) ([]pipeline.Target, error) { calls++; return nil, nil }})
	if err != nil {
		t.Fatal(err)
	}
	get := func() {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/p/shop", nil))
	}
	get()
	get()
	now = now.Add(2 * time.Minute)
	get()
	if calls != 2 {
		t.Errorf("targets called %d times, want 2", calls)
	}
}

func TestMuxAcceptsOtherRoutes(t *testing.T) {
	f := newFixture(t)
	f.srv.Mux().HandleFunc("POST /hooks/{p}", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(202) })
	if code, _, _ := f.get("POST", "/hooks/shop"); code != 202 {
		t.Errorf("a route added to the mux must not be caught by the read-only guard: %d", code)
	}
}

func TestServeShutsDownOnCancel(t *testing.T) {
	f := newFixture(t)
	ln, err := Listen(context.Background(), "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, ln, f.h, nil) }()
	resp, err := http.Get("http://" + ln.Addr().String() + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after cancel")
	}
}
