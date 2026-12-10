package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jfrmorales/quayside/internal/config"
	"github.com/jfrmorales/quayside/internal/pipeline"
	"github.com/jfrmorales/quayside/internal/store"
)

// cliFixture is a host config with one project and a recording deploy.
type cliFixture struct {
	home, state, cfg string
	deployed         []string
	app              *app
}

func newCLIFixture(t *testing.T, getenv map[string]string) *cliFixture {
	t.Helper()
	home := t.TempDir()
	f := &cliFixture{home: home, state: filepath.Join(home, "state"), cfg: filepath.Join(home, "c.yaml")}
	write(t, f.cfg, "state_dir: "+f.state+"\nprojects:\n  shop: {repo: r, path: "+filepath.Join(home, "shop")+"}\n  blog: {repo: r, path: "+filepath.Join(home, "blog")+"}\n")
	f.app = newApp(testEnv(home), func(k string) string { return getenv[k] })
	f.app.runDeploy = func(_ context.Context, _ io.Writer, _ *config.Host, req pipeline.Request, force bool) (pipeline.Outcome, error) {
		f.deployed = append(f.deployed, req.Project+"/"+req.Trigger)
		return pipeline.Outcome{Project: req.Project, Result: store.ResultSucceeded}, nil
	}
	return f
}

func (f *cliFixture) run(args ...string) (stdout, stderr string, code int) {
	root := f.app.rootCmd()
	var out, errb bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errb)
	root.SetArgs(append(args, "--config", f.cfg))
	err := root.Execute()
	if err == nil {
		return out.String(), errb.String(), 0
	}
	var ee *exitError
	if errors.As(err, &ee) {
		return out.String(), errb.String() + ee.Error(), ee.code
	}
	return out.String(), errb.String() + err.Error(), exitFailed
}

func TestSSHDispatchInputValidation(t *testing.T) {
	for _, tc := range []struct {
		name, cmd string
		code      int
		deployed  string
	}{
		{"empty", "", 3, ""},
		{"blank", "   ", 3, ""},
		{"two tokens", "shop blog", 3, ""},
		{"project and flag", "shop --force", 3, ""},
		{"unknown project", "nope", 3, ""},
		{"injection", ";rm -rf /", 3, ""},
		{"injection glued", "shop;id", 3, ""},
		{"substitution", "$(id)", 3, ""},
		{"path", "../shop", 3, ""},
		{"valid", "shop", 0, "shop/ssh"},
		{"valid with newline", "blog\n", 0, "blog/ssh"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCLIFixture(t, map[string]string{"SSH_ORIGINAL_COMMAND": tc.cmd})
			_, stderr, code := f.run("ssh-dispatch")
			if code != tc.code {
				t.Fatalf("code = %d, want %d (stderr %q)", code, tc.code, stderr)
			}
			if got := strings.Join(f.deployed, ","); got != tc.deployed {
				t.Errorf("deployed = %q, want %q", got, tc.deployed)
			}
			if tc.code == 3 {
				b, err := os.ReadFile(filepath.Join(f.state, "logs", "ssh-dispatch.log"))
				if err != nil || !strings.Contains(string(b), "rejected") {
					t.Errorf("rejection not logged: %q, %v", b, err)
				}
			}
		})
	}
}

func TestSSHDispatchWithoutEnvironmentVariable(t *testing.T) {
	f := newCLIFixture(t, nil)
	if _, _, code := f.run("ssh-dispatch"); code != 3 || len(f.deployed) != 0 {
		t.Errorf("code=%d deployed=%v", code, f.deployed)
	}
}

func TestDeployExitCodes(t *testing.T) {
	for res, want := range map[string]int{
		store.ResultSucceeded: 0, store.ResultWarning: 2, store.ResultFailed: 1,
		store.ResultRejected: 3, store.ResultAborted: 1,
	} {
		f := newCLIFixture(t, nil)
		f.app.runDeploy = func(context.Context, io.Writer, *config.Host, pipeline.Request, bool) (pipeline.Outcome, error) {
			return pipeline.Outcome{Result: res}, nil
		}
		if _, _, code := f.run("deploy", "shop"); code != want {
			t.Errorf("%s: code = %d, want %d", res, code, want)
		}
	}
}

func TestDeployForceFlagReachesTheRunner(t *testing.T) {
	f := newCLIFixture(t, nil)
	var forced []bool
	f.app.runDeploy = func(_ context.Context, _ io.Writer, _ *config.Host, _ pipeline.Request, force bool) (pipeline.Outcome, error) {
		forced = append(forced, force)
		return pipeline.Outcome{Result: store.ResultSucceeded}, nil
	}
	f.run("deploy", "shop")
	f.run("deploy", "shop", "--force")
	if len(forced) != 2 || forced[0] || !forced[1] {
		t.Errorf("forced = %v", forced)
	}
}

func TestDeployUnknownProjectIsRejected(t *testing.T) {
	// The real runner: an unknown project is rejected before git or docker.
	f := newCLIFixture(t, nil)
	f.app.runDeploy = f.app.realDeploy
	_, stderr, code := f.run("deploy", "nope")
	if code != 3 || !strings.Contains(stderr, `unknown project "nope"`) {
		t.Errorf("code=%d stderr=%q", code, stderr)
	}
}

func TestStatusHistoryLogs(t *testing.T) {
	f := newCLIFixture(t, nil)
	ctx := context.Background()
	st, err := store.Open(ctx, f.state)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := st.StartDeploy(ctx, "shop", "aaaaaaaaaaaaaaaaaaaa", "", "ssh", "")
	logPath := filepath.Join(f.state, "logs", "shop", "1.log")
	write(t, logPath, "==> result: succeeded\n")
	_ = st.SetLogPath(ctx, id, logPath)
	_ = st.FinishDeploy(ctx, id, store.ResultSucceeded, "", "")
	_ = st.SetCurrent(ctx, "shop", "aaaaaaaaaaaaaaaaaaaa", true)
	_ = st.SetHold(ctx, "shop", "bbbbbbbbbbbbbbbbbbbb")
	st.Close()

	out, _, code := f.run("status")
	if code != 0 || !strings.Contains(out, "PROJECT") || !strings.Contains(out, "hold@bbbbbbbbbbbb") ||
		!strings.Contains(out, "succeeded") || !strings.Contains(out, "blog") {
		t.Errorf("status code=%d:\n%s", code, out)
	}
	out, _, code = f.run("history", "shop")
	if code != 0 || !strings.Contains(out, "ssh") || !strings.Contains(out, "aaaaaaaaaaaa") {
		t.Errorf("history code=%d:\n%s", code, out)
	}
	out, _, code = f.run("logs", "shop")
	if code != 0 || out != "==> result: succeeded\n" {
		t.Errorf("logs code=%d: %q", code, out)
	}
	if _, _, code = f.run("logs", "shop", "99"); code != 1 {
		t.Errorf("logs of a missing deploy: code=%d", code)
	}
	if _, _, code = f.run("logs", "nope"); code != 3 {
		t.Errorf("logs of an unknown project: code=%d", code)
	}
}

func TestInvalidHostConfigIsRejected(t *testing.T) {
	f := newCLIFixture(t, nil)
	write(t, f.cfg, "bogus: 1\n")
	if _, _, code := f.run("status"); code != 3 {
		t.Errorf("code = %d", code)
	}
}
