// Package web is the read-only dashboard: server-rendered pages over the
// deploy store and the deploy logs. It never writes to the store, never takes
// a lock and never starts a deploy.
//
// The HTTP server is shared with the v0.2 webhook: New returns a Server whose
// Mux has the dashboard on "/", and the daemon registers "/hooks/" on the
// same Mux. Only the dashboard's own routes are restricted to GET and HEAD.
package web

import (
	"context"
	"embed"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/jfrmorales/quayside/internal/config"
	"github.com/jfrmorales/quayside/internal/pipeline"
	"github.com/jfrmorales/quayside/internal/store"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static/app.css static/app.js
var staticFS embed.FS

const (
	// MaxLogBytes caps what the dashboard serves of one log file per request.
	MaxLogBytes = 5 << 20
	pageSize    = 50
	maxPages    = 200
)

// Store is the read-only part of store.Store that the dashboard uses.
type Store interface {
	GetProject(ctx context.Context, project string) (*store.Project, error)
	LatestDeploy(ctx context.Context, project string) (*store.Deploy, error)
	GetDeploy(ctx context.Context, id int64) (*store.Deploy, error)
	ListDeploys(ctx context.Context, project string, limit int) ([]store.Deploy, error)
}

var _ Store = (*store.Store)(nil)

// Options configure a Server.
type Options struct {
	Host *config.Host
	// HostFunc, when set, is called on every request instead of reading Host,
	// so that the daemon can swap the host config on reload.
	HostFunc func() *config.Host
	Store    Store
	// Targets lists the rollback targets of a project. It may be slow (it
	// asks docker); nil disables the section.
	Targets func(ctx context.Context, project string) ([]pipeline.Target, error)
	// TargetsTTL caches the result of Targets per project; 0 means no cache.
	TargetsTTL time.Duration

	Version    string
	ConfigPath string
	// Now defaults to time.Now.
	Now func() time.Time
}

// Server is the HTTP side of quayside. Mux is the top-level router.
type Server struct {
	o     Options
	mux   *http.ServeMux
	pages map[string]*template.Template

	mu      sync.Mutex
	targets map[string]cachedTargets
}

type cachedTargets struct {
	at   time.Time
	list []pipeline.Target
	err  error
}

// New builds the Server with the dashboard routes installed.
func New(o Options) (*Server, error) {
	if o.Now == nil {
		o.Now = time.Now
	}
	s := &Server{o: o, mux: http.NewServeMux(), targets: map[string]cachedTargets{}}
	var err error
	if s.pages, err = s.parseTemplates(); err != nil {
		return nil, err
	}

	dash := http.NewServeMux()
	dash.HandleFunc("/{$}", s.overview)
	dash.HandleFunc("/p/{project}", s.project)
	dash.HandleFunc("/p/{project}/deploys/{id}", s.deploy)
	dash.HandleFunc("/p/{project}/deploys/{id}/log", s.logChunk)
	dash.HandleFunc("/api/status", s.apiStatus)
	dash.HandleFunc("/healthz", s.healthz)
	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		return nil, err
	}
	static := http.StripPrefix("/static/", http.FileServerFS(sub))
	dash.HandleFunc("/static/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=300")
		static.ServeHTTP(w, r)
	})
	dash.HandleFunc("/", s.notFound)

	s.mux.Handle("/", securityHeaders(readOnly(dash)))
	return s, nil
}

// Mux returns the router, so that v0.2 can add "/hooks/".
func (s *Server) Mux() *http.ServeMux { return s.mux }

// Handler returns the whole server as an http.Handler.
func (s *Server) Handler() http.Handler { return s.mux }

// securityHeaders sets the headers of every dashboard response.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		next.ServeHTTP(w, r)
	})
}

// readOnly rejects everything but GET and HEAD.
func readOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed: the dashboard is read-only", http.StatusMethodNotAllowed)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) host() *config.Host {
	if s.o.HostFunc != nil {
		return s.o.HostFunc()
	}
	return s.o.Host
}

func (s *Server) projectNames() []string {
	h := s.host()
	names := make([]string, 0, len(h.Projects))
	for n := range h.Projects {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// rollbackTargets returns the targets of a project through the cache.
func (s *Server) rollbackTargets(ctx context.Context, project string) ([]pipeline.Target, error) {
	if s.o.Targets == nil {
		return nil, fmt.Errorf("not available in this setup")
	}
	if s.o.TargetsTTL > 0 {
		s.mu.Lock()
		c, ok := s.targets[project]
		s.mu.Unlock()
		if ok && s.o.Now().Sub(c.at) < s.o.TargetsTTL {
			return c.list, c.err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	list, err := s.o.Targets(ctx, project)
	if s.o.TargetsTTL > 0 {
		s.mu.Lock()
		s.targets[project] = cachedTargets{at: s.o.Now(), list: list, err: err}
		s.mu.Unlock()
	}
	return list, err
}
