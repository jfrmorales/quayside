package web

import (
	"bytes"
	"fmt"
	"html/template"
	"net/http"
	"strings"
	"time"

	"github.com/jfrmorales/quayside/internal/store"
)

// base is embedded in the data of every page.
type base struct {
	Version    string
	StateDir   string
	ConfigPath string
	Now        time.Time
	Refresh    bool
}

func (s *Server) base(refresh bool) base {
	return base{
		Version:    s.o.Version,
		StateDir:   s.host().StateDir,
		ConfigPath: s.o.ConfigPath,
		Now:        s.o.Now(),
		Refresh:    refresh,
	}
}

func (s *Server) parseTemplates() (map[string]*template.Template, error) {
	funcs := template.FuncMap{
		"short": func(sha string) string {
			if len(sha) > 12 {
				return sha[:12]
			}
			return sha
		},
		"dash": func(v string) string {
			if v == "" {
				return "-"
			}
			return v
		},
		"ts":  func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05Z") },
		"iso": func(t time.Time) string { return t.UTC().Format(time.RFC3339) },
		"rel": func(t time.Time) string { return relTime(s.o.Now(), t) },
		"dur": func(d store.Deploy) string { return s.duration(d) },
		"add": func(a, b int) int { return a + b },
		"sub": func(a, b int) int { return a - b },
		"isProject": func(name string) bool {
			_, ok := s.host().Projects[name]
			return ok
		},
	}
	pages := map[string]*template.Template{}
	for _, name := range []string{"overview", "project", "deploy", "error"} {
		t, err := template.New(name).Funcs(funcs).ParseFS(templateFS, "templates/layout.html", "templates/"+name+".html")
		if err != nil {
			return nil, fmt.Errorf("parse template %s: %w", name, err)
		}
		pages[name] = t
	}
	return pages, nil
}

// render executes a page into a buffer first, so a template error becomes a
// clean 500 instead of a half-written page.
func (s *Server) render(w http.ResponseWriter, status int, name string, data any) {
	var buf bytes.Buffer
	if err := s.pages[name].ExecuteTemplate(&buf, "layout", data); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	buf.WriteTo(w)
}

type errorPage struct {
	base
	Status     int
	StatusText string
	Message    string
}

func (s *Server) errorPage(w http.ResponseWriter, status int, msg string) {
	s.render(w, status, "error", errorPage{base: s.base(false), Status: status, StatusText: http.StatusText(status), Message: msg})
}

func (s *Server) notFound(w http.ResponseWriter, _ *http.Request) {
	s.errorPage(w, http.StatusNotFound, "There is nothing here.")
}

func (s *Server) serverError(w http.ResponseWriter, err error) {
	s.errorPage(w, http.StatusInternalServerError, "Cannot read the state: "+err.Error())
}

// duration is the elapsed time of a deploy; a running one counts up to now.
func (s *Server) duration(d store.Deploy) string {
	switch {
	case d.FinishedAt != nil:
		return fmtDuration(d.FinishedAt.Sub(d.StartedAt))
	case d.Result == store.ResultRunning:
		return fmtDuration(s.o.Now().Sub(d.StartedAt)) + " (running)"
	}
	return "-"
}

func fmtDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Second:
		return fmt.Sprintf("%dms", d.Milliseconds())
	case d < time.Minute:
		return fmt.Sprintf("%.1fs", d.Seconds())
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
}

// relTime is the server-side fallback of the relative times that app.js keeps
// fresh.
func relTime(now, t time.Time) string {
	d := now.Sub(t)
	future := d < 0
	if future {
		d = -d
	}
	var u string
	switch {
	case d < 5*time.Second:
		return "just now"
	case d < time.Minute:
		u = fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		u = fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		u = fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		u = fmt.Sprintf("%dd %dh", int(d.Hours())/24, int(d.Hours())%24)
	}
	if future {
		return "in " + u
	}
	return u + " ago"
}

// logLine is one line of a log as rendered.
type logLine struct {
	Text string
	Step bool
	Warn bool
	ID   string
}

type stepRef struct{ ID, Name string }

// splitLog turns log text into lines, marking step lines ("==> name") with
// anchors numbered from firstStep+1.
func splitLog(text string) (lines []logLine, steps []stepRef) {
	text = strings.TrimSuffix(text, "\n")
	if text == "" {
		return nil, nil
	}
	for _, l := range strings.Split(text, "\n") {
		ll := logLine{Text: l}
		switch {
		case strings.HasPrefix(l, "==> "):
			ll.Step = true
			ll.ID = fmt.Sprintf("step-%d", len(steps)+1)
			steps = append(steps, stepRef{ID: ll.ID, Name: strings.TrimPrefix(l, "==> ")})
		case strings.HasPrefix(l, "WARNING:"):
			ll.Warn = true
		}
		lines = append(lines, ll)
	}
	return lines, steps
}
