package pipeline

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jfrmorales/quayside/internal/deploylog"
)

// The deploy of a closed SSH channel must finish: stdout goes away, the log
// file keeps everything. The helper process is this test binary re-executed
// with a stdout pipe whose read end the parent closes before the helper
// writes anything.
const (
	helperEnv     = "QUAYSIDE_TEST_HANGUP_HELPER" // "ignore" or "default"
	helperResults = "QUAYSIDE_TEST_HANGUP_RESULT"
)

func TestHangupHelperProcess(t *testing.T) {
	mode := os.Getenv(helperEnv)
	if mode == "" {
		t.Skip("helper process only")
	}
	if mode == "ignore" {
		deploylog.IgnoreHangup()
	}
	f := newFixture(t)
	f.hook("pre-deploy", "i=0; while [ $i -lt 200 ]; do echo \"output line $i\"; i=$((i+1)); done")
	f.d.Stdout = os.Stdout
	// Wait until the parent has closed the read end of our stdout.
	_, _ = io.Copy(io.Discard, os.Stdin)
	out, err := Deploy(context.Background(), f.d, Request{Project: "shop", Trigger: "test"})
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(os.Getenv(helperResults), []byte(out.Result+"\n"+out.LogPath), 0o600)
	os.Exit(0)
}

func runHangupHelper(t *testing.T, mode string) (resultFile string, waitErr error) {
	t.Helper()
	resultFile = filepath.Join(t.TempDir(), "result")
	cmd := exec.Command(os.Args[0], "-test.run=^TestHangupHelperProcess$")
	cmd.Env = append(os.Environ(), helperEnv+"="+mode, helperResults+"="+resultFile)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stdout.Close() // the reader is gone: every write by the helper is a broken pipe
	stdin.Close()  // go
	return resultFile, cmd.Wait()
}

func TestDeploySurvivesClosedStdout(t *testing.T) {
	resultFile, err := runHangupHelper(t, "ignore")
	if err != nil {
		t.Fatalf("helper did not finish cleanly: %v", err)
	}
	b, rerr := os.ReadFile(resultFile)
	if rerr != nil {
		t.Fatal(rerr)
	}
	result, logPath, _ := strings.Cut(string(b), "\n")
	if result != "succeeded" {
		t.Fatalf("result = %q", result)
	}
	log, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"output line 0", "output line 199", "==> result: succeeded"} {
		if !strings.Contains(string(log), want) {
			t.Errorf("log lacks %q", want)
		}
	}
}

// Control: without the signal handling the same run is killed by SIGPIPE,
// which is what the handling exists to prevent.
func TestClosedStdoutKillsWithoutIgnoreHangup(t *testing.T) {
	if _, err := runHangupHelper(t, "default"); err == nil {
		t.Skip("the helper survived without IgnoreHangup on this platform; the control proves nothing here")
	}
}
