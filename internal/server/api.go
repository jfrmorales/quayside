package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/jfrmorales/quayside/internal/config"
	"github.com/jfrmorales/quayside/internal/pipeline"
	"github.com/jfrmorales/quayside/internal/store"
)

// SocketPath is where the daemon listens for the CLI: in the state dir, so
// that every process that reads the same host config finds it, SSH sessions
// without XDG_RUNTIME_DIR included.
func SocketPath(stateDir string) string { return filepath.Join(stateDir, "quayside.sock") }

// Event is one line of the NDJSON stream that POST /v1/deploy returns.
type Event struct {
	Type        string            `json:"type"` // "accepted", "started", "done"
	Disposition Disposition       `json:"disposition,omitempty"`
	Job         int64             `json:"job,omitempty"`
	DeployID    int64             `json:"deploy_id,omitempty"`
	LogPath     string            `json:"log_path,omitempty"`
	Outcome     *pipeline.Outcome `json:"outcome,omitempty"`
	Error       string            `json:"error,omitempty"`
}

// DeployRequest is the body of POST /v1/deploy.
type DeployRequest struct {
	Project string `json:"project"`
	Trigger string `json:"trigger"`
	Force   bool   `json:"force"`
}

// API is the daemon's unix-socket HTTP API. The socket is mode 0600 and lives
// in the state dir, so only the daemon's user can talk to it.
type API struct {
	Host   func() *config.Host
	Submit func(Request) (*Job, Disposition)
	Queue  func() []Entry
	// Reload rereads the host config; it returns the problems that made it
	// keep the old one.
	Reload func() error
}

// clientTriggers are the trigger names a CLI may record.
var clientTriggers = map[string]bool{"manual": true, "ssh": true}

// Handler returns the API routes.
func (a *API) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/deploy", a.deploy)
	mux.HandleFunc("GET /v1/queue", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, a.Queue())
	})
	mux.HandleFunc("POST /v1/reload", func(w http.ResponseWriter, _ *http.Request) {
		if err := a.Reload(); err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "reloaded"})
	})
	return mux
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// deploy queues a deploy and streams its progress until it is over. A client
// that disconnects does not stop the deploy.
func (a *API) deploy(w http.ResponseWriter, r *http.Request) {
	var req DeployRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, Event{Type: "done", Error: "bad request: " + err.Error()})
		return
	}
	if !clientTriggers[req.Trigger] {
		req.Trigger = "manual"
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	enc := json.NewEncoder(w)
	flush := func(e Event) {
		_ = enc.Encode(e)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	if _, ok := a.Host().Projects[req.Project]; !ok {
		flush(Event{Type: "done", Outcome: &pipeline.Outcome{Project: req.Project, Result: store.ResultRejected,
			FailedStep: pipeline.StepValidate, Message: fmt.Sprintf("unknown project %q", req.Project)}})
		return
	}
	j, disp := a.Submit(Request{Project: req.Project, Trigger: req.Trigger, Force: req.Force})
	if disp == Draining {
		flush(Event{Type: "done", Error: "the daemon is stopping"})
		return
	}
	flush(Event{Type: "accepted", Disposition: disp, Job: j.ID})

	started := j.Started()
	for {
		select {
		case <-started:
			id, path := j.Deploy()
			flush(Event{Type: "started", DeployID: id, LogPath: path})
			started = nil
		case <-j.Done():
			out, err := j.Result()
			e := Event{Type: "done", Outcome: &out}
			if err != nil {
				e.Error = err.Error()
			}
			flush(e)
			return
		case <-r.Context().Done():
			return
		}
	}
}

// ListenSocket opens the API socket with mode 0600. A stale socket file left
// by a dead daemon is removed; a live one is an error, so that two daemons
// never share a state dir.
func ListenSocket(path string) (net.Listener, error) {
	if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
		c.Close()
		return nil, fmt.Errorf("another quayside daemon is listening on %s", path)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

// ServeSocket serves the API on ln until ctx is done. Streams in progress are
// cut when it returns; their deploys go on.
func ServeSocket(ctx context.Context, ln net.Listener, h http.Handler) error {
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	srv.Close()
	if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
