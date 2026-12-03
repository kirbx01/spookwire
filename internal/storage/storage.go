package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/kirbx01/spookwire/internal/compare"
)

var ErrNotFound = errors.New("not found")

type Capture struct {
	ID                int64
	RequestID         string
	CapturedAt        time.Time
	Method            string
	Host              string
	Path              string
	Query             string
	RequestHeaders    http.Header
	RequestBody       []byte
	RequestTruncated  bool
	Status            int
	ResponseHeaders   http.Header
	ResponseBody      []byte
	ResponseTruncated bool
	Latency           time.Duration
	Error             string
}

func (c Capture) PathWithQuery() string {
	if c.Query == "" {
		return c.Path
	}
	return c.Path + "?" + c.Query
}

type Run struct {
	ID         int64
	Kind       string
	Target     string
	StartedAt  time.Time
	FinishedAt time.Time
	Report     json.RawMessage
}

type Result struct {
	ID               int64
	RunID            int64
	CaptureID        int64
	Method           string
	Path             string
	BaselineStatus   int
	CandidateStatus  int
	BaselineLatency  time.Duration
	CandidateLatency time.Duration
	Error            string
	Diff             compare.Diff
	CreatedAt        time.Time
}

type Filter struct {
	Method string
	Path   string
	Status int
	Since  time.Time
	Limit  int
	Offset int
	Desc   bool
	Bodies bool
}

type Store struct {
	db *sql.DB
}

var migrations = [][]string{
	{
		`CREATE TABLE captures (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			request_id TEXT NOT NULL,
			captured_at INTEGER NOT NULL,
			method TEXT NOT NULL,
			host TEXT NOT NULL,
			path TEXT NOT NULL,
			query TEXT NOT NULL,
			req_headers TEXT NOT NULL,
			req_body BLOB,
			req_truncated INTEGER NOT NULL,
			status INTEGER NOT NULL,
			resp_headers TEXT NOT NULL,
			resp_body BLOB,
			resp_truncated INTEGER NOT NULL,
			latency_ns INTEGER NOT NULL,
			error TEXT NOT NULL
		)`,
		`CREATE INDEX idx_captures_time ON captures(captured_at)`,
		`CREATE INDEX idx_captures_endpoint ON captures(method, path)`,
		`CREATE INDEX idx_captures_status ON captures(status)`,
		`CREATE INDEX idx_captures_request_id ON captures(request_id)`,
	},
	{
		`CREATE TABLE runs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			kind TEXT NOT NULL,
			target TEXT NOT NULL,
			started_at INTEGER NOT NULL,
			finished_at INTEGER,
			report TEXT
		)`,
		`CREATE TABLE results (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			run_id INTEGER NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
			capture_id INTEGER NOT NULL,
			method TEXT NOT NULL,
			path TEXT NOT NULL,
			baseline_status INTEGER NOT NULL,
			candidate_status INTEGER NOT NULL,
			baseline_latency_ns INTEGER NOT NULL,
			candidate_latency_ns INTEGER NOT NULL,
			error TEXT NOT NULL,
			diff TEXT NOT NULL,
			created_at INTEGER NOT NULL
		)`,
		`CREATE INDEX idx_results_run ON results(run_id)`,
		`CREATE INDEX idx_results_capture ON results(capture_id)`,
	},
}

func Open(path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("database path is empty")
	}
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("connect to database %q: %w", path, err)
	}
	s := &Store{db: db}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		return fmt.Errorf("create migrations table: %w", err)
	}
	var current int
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&current); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	for i, statements := range migrations {
		version := i + 1
		if version <= current {
			continue
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin migration %d: %w", version, err)
		}
		for _, stmt := range statements {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				tx.Rollback()
				return fmt.Errorf("migration %d: %w", version, err)
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, version, time.Now().UnixNano()); err != nil {
			tx.Rollback()
			return fmt.Errorf("record migration %d: %w", version, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration %d: %w", version, err)
		}
	}
	return nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *Store) SaveCapture(ctx context.Context, c *Capture) (int64, error) {
	reqHeaders, err := json.Marshal(c.RequestHeaders)
	if err != nil {
		return 0, fmt.Errorf("encode request headers: %w", err)
	}
	respHeaders, err := json.Marshal(c.ResponseHeaders)
	if err != nil {
		return 0, fmt.Errorf("encode response headers: %w", err)
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO captures
		(request_id, captured_at, method, host, path, query, req_headers, req_body, req_truncated,
		 status, resp_headers, resp_body, resp_truncated, latency_ns, error)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.RequestID, c.CapturedAt.UnixNano(), c.Method, c.Host, c.Path, c.Query,
		string(reqHeaders), c.RequestBody, boolInt(c.RequestTruncated),
		c.Status, string(respHeaders), c.ResponseBody, boolInt(c.ResponseTruncated),
		int64(c.Latency), c.Error)
	if err != nil {
		return 0, fmt.Errorf("insert capture: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("read capture id: %w", err)
	}
	c.ID = id
	return id, nil
}

const captureColumns = `id, request_id, captured_at, method, host, path, query, req_headers, req_body, req_truncated, status, resp_headers, resp_body, resp_truncated, latency_ns, error`

const captureColumnsNoBody = `id, request_id, captured_at, method, host, path, query, req_headers, NULL, req_truncated, status, resp_headers, NULL, resp_truncated, latency_ns, error`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanCapture(sc rowScanner) (Capture, error) {
	var c Capture
	var capturedAt, latency int64
	var reqHeaders, respHeaders string
	var reqTruncated, respTruncated int
	err := sc.Scan(&c.ID, &c.RequestID, &capturedAt, &c.Method, &c.Host, &c.Path, &c.Query,
		&reqHeaders, &c.RequestBody, &reqTruncated, &c.Status, &respHeaders, &c.ResponseBody,
		&respTruncated, &latency, &c.Error)
	if err != nil {
		return Capture{}, err
	}
	c.CapturedAt = time.Unix(0, capturedAt)
	c.Latency = time.Duration(latency)
	c.RequestTruncated = reqTruncated != 0
	c.ResponseTruncated = respTruncated != 0
	if err := json.Unmarshal([]byte(reqHeaders), &c.RequestHeaders); err != nil {
		return Capture{}, fmt.Errorf("decode request headers: %w", err)
	}
	if err := json.Unmarshal([]byte(respHeaders), &c.ResponseHeaders); err != nil {
		return Capture{}, fmt.Errorf("decode response headers: %w", err)
	}
	return c, nil
}

func (s *Store) GetCapture(ctx context.Context, id int64) (Capture, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+captureColumns+` FROM captures WHERE id = ?`, id)
	c, err := scanCapture(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Capture{}, fmt.Errorf("capture %d: %w", id, ErrNotFound)
	}
	return c, err
}

func likePattern(glob string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`, `*`, `%`).Replace(glob)
}

func (f Filter) where() (string, []any) {
	var conds []string
	var args []any
	if f.Method != "" {
		conds = append(conds, "method = ?")
		args = append(args, strings.ToUpper(f.Method))
	}
	if f.Path != "" {
		if strings.Contains(f.Path, "*") {
			conds = append(conds, `path LIKE ? ESCAPE '\'`)
			args = append(args, likePattern(f.Path))
		} else {
			conds = append(conds, "path = ?")
			args = append(args, f.Path)
		}
	}
	if f.Status != 0 {
		conds = append(conds, "status = ?")
		args = append(args, f.Status)
	}
	if !f.Since.IsZero() {
		conds = append(conds, "captured_at >= ?")
		args = append(args, f.Since.UnixNano())
	}
	if len(conds) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

func (s *Store) ListCaptures(ctx context.Context, f Filter) ([]Capture, error) {
	columns := captureColumnsNoBody
	if f.Bodies {
		columns = captureColumns
	}
	where, args := f.where()
	order := "ASC"
	if f.Desc {
		order = "DESC"
	}
	limit := f.Limit
	if limit <= 0 {
		limit = -1
	}
	args = append(args, limit, f.Offset)
	rows, err := s.db.QueryContext(ctx, `SELECT `+columns+` FROM captures`+where+` ORDER BY id `+order+` LIMIT ? OFFSET ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("list captures: %w", err)
	}
	defer rows.Close()
	var out []Capture
	for rows.Next() {
		c, err := scanCapture(rows)
		if err != nil {
			return nil, fmt.Errorf("scan capture: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) CountCaptures(ctx context.Context, f Filter) (int64, error) {
	where, args := f.where()
	var n int64
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM captures`+where, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("count captures: %w", err)
	}
	return n, nil
}

func (s *Store) CreateRun(ctx context.Context, kind, target string) (int64, error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO runs (kind, target, started_at) VALUES (?, ?, ?)`, kind, target, time.Now().UnixNano())
	if err != nil {
		return 0, fmt.Errorf("create run: %w", err)
	}
	return res.LastInsertId()
}

func (s *Store) FinishRun(ctx context.Context, id int64, report json.RawMessage) error {
	res, err := s.db.ExecContext(ctx, `UPDATE runs SET finished_at = ?, report = ? WHERE id = ?`, time.Now().UnixNano(), string(report), id)
	if err != nil {
		return fmt.Errorf("finish run: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("run %d: %w", id, ErrNotFound)
	}
	return nil
}

func scanRun(sc rowScanner) (Run, error) {
	var r Run
	var started int64
	var finished sql.NullInt64
	var report sql.NullString
	if err := sc.Scan(&r.ID, &r.Kind, &r.Target, &started, &finished, &report); err != nil {
		return Run{}, err
	}
	r.StartedAt = time.Unix(0, started)
	if finished.Valid {
		r.FinishedAt = time.Unix(0, finished.Int64)
	}
	if report.Valid && report.String != "" {
		r.Report = json.RawMessage(report.String)
	}
	return r, nil
}

func (s *Store) GetRun(ctx context.Context, id int64) (Run, error) {
	row := s.db.QueryRowContext(ctx, `SELECT id, kind, target, started_at, finished_at, report FROM runs WHERE id = ?`, id)
	r, err := scanRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Run{}, fmt.Errorf("run %d: %w", id, ErrNotFound)
	}
	return r, err
}

func (s *Store) ListRuns(ctx context.Context, limit int) ([]Run, error) {
	if limit <= 0 {
		limit = -1
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, kind, target, started_at, finished_at, report FROM runs ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("list runs: %w", err)
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, fmt.Errorf("scan run: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

const resultInsert = `INSERT INTO results
	(run_id, capture_id, method, path, baseline_status, candidate_status,
	 baseline_latency_ns, candidate_latency_ns, error, diff, created_at)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

func resultArgs(r *Result) ([]any, error) {
	diff, err := json.Marshal(r.Diff)
	if err != nil {
		return nil, fmt.Errorf("encode diff: %w", err)
	}
	created := r.CreatedAt
	if created.IsZero() {
		created = time.Now()
	}
	return []any{r.RunID, r.CaptureID, r.Method, r.Path, r.BaselineStatus, r.CandidateStatus,
		int64(r.BaselineLatency), int64(r.CandidateLatency), r.Error, string(diff), created.UnixNano()}, nil
}

func (s *Store) SaveResult(ctx context.Context, r *Result) (int64, error) {
	args, err := resultArgs(r)
	if err != nil {
		return 0, err
	}
	res, err := s.db.ExecContext(ctx, resultInsert, args...)
	if err != nil {
		return 0, fmt.Errorf("insert result: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	r.ID = id
	return id, nil
}

func (s *Store) SaveResults(ctx context.Context, runID int64, results []Result) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin results: %w", err)
	}
	stmt, err := tx.PrepareContext(ctx, resultInsert)
	if err != nil {
		tx.Rollback()
		return fmt.Errorf("prepare results: %w", err)
	}
	defer stmt.Close()
	for i := range results {
		results[i].RunID = runID
		args, err := resultArgs(&results[i])
		if err != nil {
			tx.Rollback()
			return err
		}
		if _, err := stmt.ExecContext(ctx, args...); err != nil {
			tx.Rollback()
			return fmt.Errorf("insert result: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit results: %w", err)
	}
	return nil
}

func scanResult(sc rowScanner) (Result, error) {
	var r Result
	var baselineLatency, candidateLatency, created int64
	var diff string
	err := sc.Scan(&r.ID, &r.RunID, &r.CaptureID, &r.Method, &r.Path, &r.BaselineStatus, &r.CandidateStatus,
		&baselineLatency, &candidateLatency, &r.Error, &diff, &created)
	if err != nil {
		return Result{}, err
	}
	r.BaselineLatency = time.Duration(baselineLatency)
	r.CandidateLatency = time.Duration(candidateLatency)
	r.CreatedAt = time.Unix(0, created)
	if diff != "" {
		if err := json.Unmarshal([]byte(diff), &r.Diff); err != nil {
			return Result{}, fmt.Errorf("decode diff: %w", err)
		}
	}
	return r, nil
}

func (s *Store) ListResults(ctx context.Context, runID int64) ([]Result, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, run_id, capture_id, method, path, baseline_status, candidate_status,
		baseline_latency_ns, candidate_latency_ns, error, diff, created_at
		FROM results WHERE run_id = ? ORDER BY id`, runID)
	if err != nil {
		return nil, fmt.Errorf("list results: %w", err)
	}
	defer rows.Close()
	var out []Result
	for rows.Next() {
		r, err := scanResult(rows)
		if err != nil {
			return nil, fmt.Errorf("scan result: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
