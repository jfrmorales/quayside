package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jfrmorales/quayside/internal/config"
	"github.com/jfrmorales/quayside/internal/pipeline"
	"github.com/jfrmorales/quayside/internal/store"
)

func (s *Server) healthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	io.WriteString(w, "ok")
}

type projectRow struct {
	Name  string
	State *store.Project // nil: never deployed
	Last  *store.Deploy  // nil: no deploys
}

// projectRows reads the state and the latest deploy of every configured
// project.
func (s *Server) projectRows(ctx context.Context) ([]projectRow, error) {
	var rows []projectRow
	for _, n := range s.projectNames() {
		r := projectRow{Name: n}
		p, err := s.o.Store.GetProject(ctx, n)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		r.State = p
		d, err := s.o.Store.LatestDeploy(ctx, n)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		r.Last = d
		rows = append(rows, r)
	}
	return rows, nil
}

func (s *Server) overview(w http.ResponseWriter, r *http.Request) {
	rows, err := s.projectRows(r.Context())
	if err != nil {
		s.serverError(w, err)
		return
	}
	recent, err := s.o.Store.ListDeploys(r.Context(), "", 20)
	if err != nil {
		s.serverError(w, err)
		return
	}
	s.render(w, http.StatusOK, "overview", struct {
		base
		Rows   []projectRow
		Recent []store.Deploy
	}{s.base(true), rows, recent})
}

type secretView struct{ Source, Dest, Mode string }

type configView struct {
	Path            string
	Branch          string
	Secrets         []secretView
	ProjectFileOK   bool
	ComposeDir      string
	ComposeFiles    []string
	ProjectFileNote string
}

// configSummary describes the project's configuration. Secrets show their
// destination only, never a value (nothing here reads them).
func (s *Server) configSummary(proj config.Project) configView {
	v := configView{Path: proj.Path, Branch: proj.Branch}
	for _, sec := range proj.Secrets {
		v.Secrets = append(v.Secrets, secretView{Source: sec.Source, Dest: sec.Dest, Mode: sec.Mode})
	}
	pf, _, ps, err := config.LoadProjectFile(proj.Path)
	switch {
	case err != nil:
		v.ProjectFileNote = "Cannot read " + config.ProjectFileName + ": " + err.Error()
	case len(ps) > 0:
		lines := make([]string, len(ps))
		for i, p := range ps {
			lines[i] = p.String()
		}
		v.ProjectFileNote = "Invalid " + config.ProjectFileName + ": " + strings.Join(lines, "; ")
	default:
		v.ProjectFileOK = true
		v.ComposeDir = pf.Compose.Dir
		v.ComposeFiles = pf.Compose.Files
	}
	return v
}

func (s *Server) project(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("project")
	proj, ok := s.host().Projects[name]
	if !ok {
		s.errorPage(w, http.StatusNotFound, "Unknown project.")
		return
	}
	page := 1
	if v := r.URL.Query().Get("page"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxPages {
			s.errorPage(w, http.StatusBadRequest, "Invalid page.")
			return
		}
		page = n
	}
	state, err := s.o.Store.GetProject(r.Context(), name)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.serverError(w, err)
		return
	}
	// ListDeploys has no offset: read up to the end of the page, plus one row
	// to know whether there is a next page.
	all, err := s.o.Store.ListDeploys(r.Context(), name, page*pageSize+1)
	if err != nil {
		s.serverError(w, err)
		return
	}
	start := (page - 1) * pageSize
	var deploys []store.Deploy
	if start < len(all) {
		deploys = all[start:min(start+pageSize, len(all))]
	}
	hasMore := len(all) > page*pageSize

	var targets []pipeline.Target
	var targetsErr string
	if ts, err := s.rollbackTargets(r.Context(), name); err != nil {
		targetsErr = err.Error()
	} else {
		targets = ts
	}
	s.render(w, http.StatusOK, "project", struct {
		base
		Name       string
		State      *store.Project
		Config     configView
		Deploys    []store.Deploy
		Page       int
		HasMore    bool
		Targets    []pipeline.Target
		TargetsErr string
	}{s.base(true), name, state, s.configSummary(proj), deploys, page, hasMore, targets, targetsErr})
}

// lookupDeploy validates the path parameters and loads the deploy; it writes
// the 404 itself and returns nil when there is nothing to show.
func (s *Server) lookupDeploy(w http.ResponseWriter, r *http.Request) *store.Deploy {
	name := r.PathValue("project")
	if _, ok := s.host().Projects[name]; !ok {
		s.errorPage(w, http.StatusNotFound, "Unknown project.")
		return nil
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		s.errorPage(w, http.StatusNotFound, "Unknown deploy.")
		return nil
	}
	d, err := s.o.Store.GetDeploy(r.Context(), id)
	if err == nil && d.Project != name {
		err = store.ErrNotFound
	}
	if errors.Is(err, store.ErrNotFound) {
		s.errorPage(w, http.StatusNotFound, "Unknown deploy.")
		return nil
	}
	if err != nil {
		s.serverError(w, err)
		return nil
	}
	return d
}

var errLogRefused = errors.New("log path is outside the state directory")

// safeLogPath returns the log file to serve for a recorded path. The path
// must be absolute and, after resolving symlinks, inside <state_dir>/logs and
// a regular file. Anything else is refused: the database is not trusted to
// name arbitrary files.
func (s *Server) safeLogPath(recorded string) (string, error) {
	if recorded == "" {
		return "", os.ErrNotExist
	}
	if !filepath.IsAbs(recorded) {
		return "", errLogRefused
	}
	root, err := filepath.EvalSymlinks(filepath.Join(s.host().StateDir, "logs"))
	if err != nil {
		return "", err
	}
	p, err := filepath.EvalSymlinks(recorded)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(root, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", errLogRefused
	}
	fi, err := os.Stat(p)
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", errLogRefused
	}
	return p, nil
}

// readLog reads up to limit bytes of the file from offset. When complete
// lines are wanted (a running deploy, or a read cut by the limit) the result
// ends at the last newline, so offsets always fall on line starts. truncated
// reports that more data was left behind only because of the limit.
func readLog(path string, offset, limit int64, wholeLines bool) (data []byte, size int64, truncated bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, 0, false, err
	}
	size = fi.Size()
	if offset > size {
		offset = size
	}
	data, err = io.ReadAll(io.NewSectionReader(f, offset, limit))
	if err != nil {
		return nil, size, false, err
	}
	truncated = int64(len(data)) == limit && offset+limit < size
	if wholeLines || truncated {
		if i := bytes.LastIndexByte(data, '\n'); i >= 0 {
			data = data[:i+1]
		} else if wholeLines {
			data = nil
		}
	}
	return data, size, truncated, nil
}

func (s *Server) deploy(w http.ResponseWriter, r *http.Request) {
	d := s.lookupDeploy(w, r)
	if d == nil {
		return
	}
	data := struct {
		base
		Deploy  store.Deploy
		Running bool
		HasLog  bool
		LogNote string
		LogBad  bool
		Lines   []logLine
		Steps   []stepRef
		Follow  bool
		Offset  int64
		Limit   int
	}{base: s.base(false), Deploy: *d, Running: d.Result == store.ResultRunning, Limit: MaxLogBytes}

	path, err := s.safeLogPath(d.LogPath)
	switch {
	case errors.Is(err, errLogRefused):
		data.LogNote, data.LogBad = "The recorded log path is outside the state directory; the log is not served.", true
	case err != nil:
		data.LogNote = "No log file is available for this deploy."
	default:
		running := data.Running
		raw, size, truncated, rerr := readLog(path, 0, MaxLogBytes, running)
		if rerr != nil {
			data.LogNote = "The log file cannot be read."
			break
		}
		data.HasLog = true
		data.Lines, data.Steps = splitLog(string(raw))
		data.Offset = int64(len(raw))
		data.Follow = running && !truncated
		if truncated {
			data.LogNote = fmt.Sprintf("Log truncated: showing the first %d MiB of %d bytes.", MaxLogBytes>>20, size)
		}
		if len(raw) == 0 && !running {
			data.LogNote = "The log is empty."
			data.HasLog = false
		}
		if len(raw) == 0 && running {
			data.Follow = true
		}
	}
	s.render(w, http.StatusOK, "deploy", data)
}

// logChunk serves the log of a deploy as plain text from ?offset=N. The
// X-Next-Offset header says where the next request should start, and
// X-Deploy-Running whether more output may come.
func (s *Server) logChunk(w http.ResponseWriter, r *http.Request) {
	d := s.lookupDeploy(w, r)
	if d == nil {
		return
	}
	var offset int64
	if v := r.URL.Query().Get("offset"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			http.Error(w, "invalid offset", http.StatusBadRequest)
			return
		}
		offset = n
	}
	// Read the row's state before the file: if the deploy ends in between,
	// the worst case is one more poll.
	running := d.Result == store.ResultRunning
	path, err := s.safeLogPath(d.LogPath)
	switch {
	case errors.Is(err, errLogRefused):
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	case err != nil:
		http.Error(w, "no log", http.StatusNotFound)
		return
	}
	data, _, _, err := readLog(path, offset, MaxLogBytes, running)
	if err != nil {
		http.Error(w, "cannot read log", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Next-Offset", strconv.FormatInt(offset+int64(len(data)), 10))
	if running {
		h.Set("X-Deploy-Running", "1")
	} else {
		h.Set("X-Deploy-Running", "0")
	}
	w.Write(data)
}

type apiDeploy struct {
	ID              int64      `json:"id"`
	SHA             string     `json:"sha"`
	PrevSHA         string     `json:"prev_sha,omitempty"`
	Trigger         string     `json:"trigger"`
	Result          string     `json:"result"`
	FailedStep      string     `json:"failed_step,omitempty"`
	Message         string     `json:"message,omitempty"`
	StartedAt       time.Time  `json:"started_at"`
	FinishedAt      *time.Time `json:"finished_at,omitempty"`
	DurationSeconds *float64   `json:"duration_seconds,omitempty"`
}

type apiHold struct {
	SHA   string     `json:"sha"`
	Since *time.Time `json:"since,omitempty"`
}

type apiProject struct {
	Name        string     `json:"name"`
	CurrentSHA  string     `json:"current_sha"`
	LastGoodSHA string     `json:"last_good_sha"`
	Hold        *apiHold   `json:"hold,omitempty"`
	LastDeploy  *apiDeploy `json:"last_deploy,omitempty"`
}

func (s *Server) apiStatus(w http.ResponseWriter, r *http.Request) {
	rows, err := s.projectRows(r.Context())
	if err != nil {
		http.Error(w, "cannot read the state", http.StatusInternalServerError)
		return
	}
	out := struct {
		Time     time.Time    `json:"time"`
		Version  string       `json:"version"`
		Projects []apiProject `json:"projects"`
	}{Time: s.o.Now().UTC(), Version: s.o.Version, Projects: []apiProject{}}
	for _, row := range rows {
		p := apiProject{Name: row.Name}
		if row.State != nil {
			p.CurrentSHA, p.LastGoodSHA = row.State.CurrentSHA, row.State.LastGoodSHA
			if row.State.Hold {
				p.Hold = &apiHold{SHA: row.State.HoldSHA, Since: row.State.HoldSince}
			}
		}
		if d := row.Last; d != nil {
			ad := &apiDeploy{ID: d.ID, SHA: d.SHA, PrevSHA: d.PrevSHA, Trigger: d.Trigger, Result: d.Result,
				FailedStep: d.FailedStep, Message: d.Message, StartedAt: d.StartedAt, FinishedAt: d.FinishedAt}
			if d.FinishedAt != nil {
				secs := d.FinishedAt.Sub(d.StartedAt).Seconds()
				ad.DurationSeconds = &secs
			}
			p.LastDeploy = ad
		}
		out.Projects = append(out.Projects, p)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(out)
}
