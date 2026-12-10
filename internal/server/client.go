package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"syscall"
	"time"

	"github.com/jfrmorales/quayside/internal/pipeline"
)

// ErrNoDaemon means no daemon listens on the socket: the CLI then does the
// work itself, under the same file locks.
var ErrNoDaemon = errors.New("no quayside daemon is running")

// Client talks to the daemon over its unix socket.
type Client struct {
	Path string
	// FollowEvery is how often a followed log is read; 200ms when 0.
	FollowEvery time.Duration
}

func (c *Client) http() *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			conn, err := d.DialContext(ctx, "unix", c.Path)
			if err != nil && (errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED)) {
				return nil, ErrNoDaemon
			}
			return conn, err
		},
	}}
}

func (c *Client) do(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://quayside"+path, rd)
	if err != nil {
		return nil, err
	}
	resp, err := c.http().Do(req)
	if errors.Is(err, ErrNoDaemon) {
		return nil, ErrNoDaemon
	}
	return resp, err
}

// Deploy asks the daemon for a deploy and waits for it, copying its log to
// out as it is written. If ctx is cancelled the client detaches; the deploy
// goes on in the daemon.
func (c *Client) Deploy(ctx context.Context, req DeployRequest, out io.Writer) (pipeline.Outcome, error) {
	resp, err := c.do(ctx, http.MethodPost, "/v1/deploy", req)
	if err != nil {
		return pipeline.Outcome{}, err
	}
	defer resp.Body.Close()

	var f *follower
	defer func() {
		if f != nil {
			f.stop()
		}
	}()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var e Event
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			return pipeline.Outcome{}, fmt.Errorf("daemon: bad event: %w", err)
		}
		switch e.Type {
		case "accepted":
			switch e.Disposition {
			case Queued:
				fmt.Fprintf(out, "%s is busy: queued behind the running deploy (job %d)\n", req.Project, e.Job)
			case Coalesced, Duplicate:
				fmt.Fprintf(out, "%s already has a deploy waiting: joined it (job %d)\n", req.Project, e.Job)
			}
		case "started":
			if out != nil && e.LogPath != "" {
				f = follow(e.LogPath, out, c.FollowEvery)
			}
		case "done":
			if f != nil {
				f.stop()
				f = nil
			}
			if e.Error != "" {
				return outcomeOf(e), errors.New(e.Error)
			}
			o := outcomeOf(e)
			if o.Message == pipeline.MessageUpToDate && o.LogPath == "" {
				fmt.Fprintf(out, "%s is up to date at %.12s; use --force to redeploy it\n", o.Project, o.SHA)
			}
			return o, nil
		}
	}
	if ctx.Err() != nil {
		return pipeline.Outcome{}, fmt.Errorf("detached; the deploy goes on in the daemon (see quayside logs %s)", req.Project)
	}
	if err := sc.Err(); err != nil {
		return pipeline.Outcome{}, fmt.Errorf("lost the daemon: %w", err)
	}
	return pipeline.Outcome{}, errors.New("lost the daemon before the deploy ended")
}

func outcomeOf(e Event) pipeline.Outcome {
	if e.Outcome == nil {
		return pipeline.Outcome{}
	}
	return *e.Outcome
}

// Queue returns the daemon's running and pending jobs.
func (c *Client) Queue(ctx context.Context) ([]Entry, error) {
	resp, err := c.do(ctx, http.MethodGet, "/v1/queue", nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var es []Entry
	return es, json.NewDecoder(resp.Body).Decode(&es)
}

// Reload asks the daemon to reread the host config.
func (c *Client) Reload(ctx context.Context) error {
	resp, err := c.do(ctx, http.MethodPost, "/v1/reload", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var r struct{ Error string }
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return err
	}
	if r.Error != "" {
		return errors.New(r.Error)
	}
	return nil
}

// follower copies a growing log file to a writer.
type follower struct {
	quit chan struct{}
	done chan struct{}
}

func follow(path string, out io.Writer, every time.Duration) *follower {
	if every <= 0 {
		every = 200 * time.Millisecond
	}
	f := &follower{quit: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(f.done)
		file, err := os.Open(path)
		if err != nil {
			fmt.Fprintf(out, "cannot follow the log (%v); it is at %s\n", err, path)
			return
		}
		defer file.Close()
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			_, _ = io.Copy(out, file)
			select {
			case <-f.quit:
				_, _ = io.Copy(out, file) // what was written last
				return
			case <-t.C:
			}
		}
	}()
	return f
}

// stop drains the rest of the file and waits for the copy to end.
func (f *follower) stop() {
	close(f.quit)
	<-f.done
}
