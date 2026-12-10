// Package store keeps deploy history and per-project state in SQLite.
//
// Several CLI processes may write at once, so the database runs in WAL mode
// with a busy timeout, and every write is a single statement (no read to
// write lock upgrades, which SQLite refuses to wait for).
package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite" // driver "sqlite"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// Deploy results.
const (
	ResultRunning   = "running"
	ResultSucceeded = "succeeded"
	ResultWarning   = "warning"
	ResultFailed    = "failed"
	ResultAborted   = "aborted"
	ResultRejected  = "rejected"
)

// ErrNotFound is returned when a row does not exist.
var ErrNotFound = errors.New("not found")

// Deploy is one row of the deploys table.
type Deploy struct {
	ID         int64
	Project    string
	SHA        string
	PrevSHA    string
	Trigger    string
	StartedAt  time.Time
	FinishedAt *time.Time
	Result     string
	FailedStep string
	Message    string
	LogPath    string
}

// Project is the per-project state.
type Project struct {
	Name        string
	CurrentSHA  string
	LastGoodSHA string
	Hold        bool
	HoldSHA     string
	HoldSince   *time.Time
	UpdatedAt   time.Time
}

// Store is a handle on quayside.db.
type Store struct {
	db *sql.DB
}

// Open creates stateDir if needed, opens <stateDir>/quayside.db and applies
// pending migrations.
func Open(ctx context.Context, stateDir string) (*Store, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(stateDir, "quayside.db")
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	s := &Store{db: db}
	// Two processes opening a fresh database at once can race on the
	// switch to WAL, which SQLite reports as BUSY without waiting.
	var merr error
	for attempt := 0; attempt < 50; attempt++ {
		if merr = s.migrate(ctx); merr == nil || !isBusy(merr) {
			break
		}
		select {
		case <-ctx.Done():
			merr = ctx.Err()
		case <-time.After(50 * time.Millisecond):
			continue
		}
		break
	}
	if merr != nil {
		db.Close()
		return nil, fmt.Errorf("migrate %s: %w", path, merr)
	}
	return s, nil
}

func isBusy(err error) bool {
	m := err.Error()
	return strings.Contains(m, "SQLITE_BUSY") || strings.Contains(m, "database is locked")
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate(ctx context.Context) error {
	entries, err := migrationFS.ReadDir("migrations")
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)

	// Each migration runs in an immediate transaction and re-reads
	// user_version inside it, so two processes migrating at once are safe.
	for i, name := range names {
		want := i + 1
		if n, _ := strconv.Atoi(strings.SplitN(name, "_", 2)[0]); n != want {
			return fmt.Errorf("migration %s: expected number %03d", name, want)
		}
		body, err := migrationFS.ReadFile("migrations/" + name)
		if err != nil {
			return err
		}
		if err := s.applyMigration(ctx, want, string(body)); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}

func (s *Store) applyMigration(ctx context.Context, version int, body string) error {
	tx, err := s.db.BeginTx(ctx, nil) // _txlock=immediate
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var cur int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&cur); err != nil {
		return err
	}
	if cur >= version {
		return nil
	}
	if _, err := tx.ExecContext(ctx, body); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", version)); err != nil {
		return err
	}
	return tx.Commit()
}

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func parseTS(s string) (time.Time, error) { return time.Parse(time.RFC3339Nano, s) }

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// StartDeploy inserts a deploy in state running and returns its id.
func (s *Store) StartDeploy(ctx context.Context, project, sha, prevSHA, trigger, logPath string) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO deploys (project, sha, prev_sha, "trigger", started_at, result, log_path)
		 VALUES (?, ?, ?, ?, ?, 'running', ?)`,
		project, sha, prevSHA, trigger, ts(time.Now()), logPath)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// SetLogPath records the log file of a deploy (the id is only known after
// StartDeploy, and the log name contains it).
func (s *Store) SetLogPath(ctx context.Context, id int64, logPath string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE deploys SET log_path = ? WHERE id = ?`, logPath, id)
	return err
}

// SetDeploySHA records the sha (and the one it replaces) once the deploy
// knows them: the row is created before the sync that produces them.
func (s *Store) SetDeploySHA(ctx context.Context, id int64, sha, prevSHA string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE deploys SET sha = ?, prev_sha = ? WHERE id = ?`, sha, prevSHA, id)
	return err
}

// FinishDeploy sets the final result of a deploy.
func (s *Store) FinishDeploy(ctx context.Context, id int64, result, failedStep, msg string) error {
	if result == ResultRunning {
		return errors.New("FinishDeploy: result cannot be running")
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE deploys SET result = ?, failed_step = ?, message = ?, finished_at = ? WHERE id = ?`,
		result, nullStr(failedStep), nullStr(msg), ts(time.Now()), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

const deployCols = `id, project, sha, prev_sha, "trigger", started_at, finished_at, result, failed_step, message, log_path`

type scanner interface{ Scan(...any) error }

func scanDeploy(r scanner) (*Deploy, error) {
	var d Deploy
	var started string
	var fin, step, msg sql.NullString
	if err := r.Scan(&d.ID, &d.Project, &d.SHA, &d.PrevSHA, &d.Trigger, &started, &fin, &d.Result, &step, &msg, &d.LogPath); err != nil {
		return nil, err
	}
	var err error
	if d.StartedAt, err = parseTS(started); err != nil {
		return nil, err
	}
	if fin.Valid {
		t, err := parseTS(fin.String)
		if err != nil {
			return nil, err
		}
		d.FinishedAt = &t
	}
	d.FailedStep, d.Message = step.String, msg.String
	return &d, nil
}

// GetDeploy returns one deploy or ErrNotFound.
func (s *Store) GetDeploy(ctx context.Context, id int64) (*Deploy, error) {
	d, err := scanDeploy(s.db.QueryRowContext(ctx, `SELECT `+deployCols+` FROM deploys WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return d, err
}

// LatestDeploy returns the newest deploy of a project or ErrNotFound.
func (s *Store) LatestDeploy(ctx context.Context, project string) (*Deploy, error) {
	d, err := scanDeploy(s.db.QueryRowContext(ctx,
		`SELECT `+deployCols+` FROM deploys WHERE project = ? ORDER BY id DESC LIMIT 1`, project))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return d, err
}

// ListDeploys returns the newest deploys first. An empty project means all
// projects; limit <= 0 means no limit.
func (s *Store) ListDeploys(ctx context.Context, project string, limit int) ([]Deploy, error) {
	q := `SELECT ` + deployCols + ` FROM deploys`
	var args []any
	if project != "" {
		q += ` WHERE project = ?`
		args = append(args, project)
	}
	q += ` ORDER BY id DESC`
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Deploy
	for rows.Next() {
		d, err := scanDeploy(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

// AbortStale marks as aborted every running deploy whose project lock is
// free (isLocked reports false), and returns how many it changed.
func (s *Store) AbortStale(ctx context.Context, isLocked func(project string) bool) (int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, project FROM deploys WHERE result = 'running'`)
	if err != nil {
		return 0, err
	}
	type row struct {
		id      int64
		project string
	}
	var stale []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.project); err != nil {
			rows.Close()
			return 0, err
		}
		stale = append(stale, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, r := range stale {
		if isLocked != nil && isLocked(r.project) {
			continue
		}
		res, err := s.db.ExecContext(ctx,
			`UPDATE deploys SET result = 'aborted', finished_at = ?, message = 'interrupted: process died before finishing'
			 WHERE id = ? AND result = 'running'`, ts(time.Now()), r.id)
		if err != nil {
			return n, err
		}
		c, _ := res.RowsAffected()
		n += int(c)
	}
	return n, nil
}

// SetCurrent records the sha now deployed; good also moves last_good_sha.
func (s *Store) SetCurrent(ctx context.Context, project, sha string, good bool) error {
	g := 0
	if good {
		g = 1
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO projects (name, current_sha, last_good_sha, updated_at)
		 VALUES (?1, ?2, CASE WHEN ?3 THEN ?2 ELSE '' END, ?4)
		 ON CONFLICT(name) DO UPDATE SET
		   current_sha = excluded.current_sha,
		   last_good_sha = CASE WHEN ?3 THEN ?2 ELSE last_good_sha END,
		   updated_at = excluded.updated_at`,
		project, sha, g, ts(time.Now()))
	return err
}

// SetHold puts the project on hold at sha (the sha rolled back to).
func (s *Store) SetHold(ctx context.Context, project, sha string) error {
	now := ts(time.Now())
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO projects (name, hold, hold_sha, hold_since, updated_at)
		 VALUES (?1, 1, ?2, ?3, ?3)
		 ON CONFLICT(name) DO UPDATE SET hold = 1, hold_sha = ?2, hold_since = ?3, updated_at = ?3`,
		project, sha, now)
	return err
}

// ReleaseHold clears the hold of a project.
func (s *Store) ReleaseHold(ctx context.Context, project string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE projects SET hold = 0, hold_sha = NULL, hold_since = NULL, updated_at = ? WHERE name = ?`,
		ts(time.Now()), project)
	return err
}

// GetProject returns the state of a project, or ErrNotFound if it never
// deployed.
func (s *Store) GetProject(ctx context.Context, project string) (*Project, error) {
	var p Project
	var hold sql.NullString
	var since sql.NullString
	var updated string
	err := s.db.QueryRowContext(ctx,
		`SELECT name, current_sha, last_good_sha, hold, hold_sha, hold_since, updated_at FROM projects WHERE name = ?`,
		project).Scan(&p.Name, &p.CurrentSHA, &p.LastGoodSHA, &p.Hold, &hold, &since, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	p.HoldSHA = hold.String
	if since.Valid {
		t, err := parseTS(since.String)
		if err != nil {
			return nil, err
		}
		p.HoldSince = &t
	}
	if p.UpdatedAt, err = parseTS(updated); err != nil {
		return nil, err
	}
	return &p, nil
}
