package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"time"

	_ "modernc.org/sqlite"

	"github.com/ascii-computer/teletype/apps/runtime/internal/llm"
)

// Sessions are local to the node that runs them: they hold the full transcript, tool
// output included, so they aren't replicated. The knowledge base gets an audit entry
// per tool call instead.
const schema = `
CREATE TABLE IF NOT EXISTS sessions (
	id         TEXT PRIMARY KEY,
	title      TEXT NOT NULL,
	model      TEXT NOT NULL,
	workdir    TEXT NOT NULL,
	status     TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	specialist TEXT    NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS messages (
	session_id TEXT    NOT NULL,
	idx        INTEGER NOT NULL,
	message    TEXT    NOT NULL,
	PRIMARY KEY (session_id, idx)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS events (
	session_id TEXT    NOT NULL,
	seq        INTEGER NOT NULL,
	event      TEXT    NOT NULL,
	PRIMARY KEY (session_id, seq)
) WITHOUT ROWID;
`

// ErrNotFound is returned for unknown sessions.
var ErrNotFound = errors.New("session not found")

// Status is a session's state.
type Status string

const (
	StatusIdle    Status = "idle"
	StatusRunning Status = "running"
	StatusWaiting Status = "waiting"
)

// Info describes a session.
type Info struct {
	ID    string
	Title string
	Model string
	// Specialist is the ID of the specialist the session runs as ("" for the general agent).
	Specialist string
	WorkDir    string
	Status     Status
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// Store persists sessions in SQLite.
type Store struct{ db *sql.DB }

// OpenStore opens (or creates) the session database.
func OpenStore(path string) (*Store, error) {
	q := url.Values{}
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_txlock", "immediate")
	db, err := sql.Open("sqlite", path+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("agent store: init schema: %w", err)
	}
	if err := migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("agent store: migrate: %w", err)
	}
	return &Store{db: db}, nil
}

// migrate brings databases created by older versions up to the current schema.
func migrate(db *sql.DB) error {
	var n int
	err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('sessions') WHERE name = 'specialist'`).Scan(&n)
	if err != nil || n > 0 {
		return err
	}
	_, err = db.Exec(`ALTER TABLE sessions ADD COLUMN specialist TEXT NOT NULL DEFAULT ''`)
	return err
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) create(ctx context.Context, in Info) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO sessions (id, title, model, workdir, status, created_at, updated_at, specialist) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		in.ID, in.Title, in.Model, in.WorkDir, string(in.Status), in.CreatedAt.UnixMilli(), in.UpdatedAt.UnixMilli(), in.Specialist)
	return err
}

func (s *Store) setStatus(ctx context.Context, id string, st Status) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET status = ?, updated_at = ? WHERE id = ?`,
		string(st), time.Now().UnixMilli(), id)
	return err
}

func (s *Store) setTitle(ctx context.Context, id, title string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET title = ? WHERE id = ?`, title, id)
	return err
}

func scanInfo(row interface{ Scan(...any) error }) (Info, error) {
	var in Info
	var status string
	var created, updated int64
	if err := row.Scan(&in.ID, &in.Title, &in.Model, &in.WorkDir, &status, &created, &updated, &in.Specialist); err != nil {
		return in, err
	}
	in.Status = Status(status)
	in.CreatedAt, in.UpdatedAt = time.UnixMilli(created), time.UnixMilli(updated)
	return in, nil
}

func (s *Store) get(ctx context.Context, id string) (Info, error) {
	in, err := scanInfo(s.db.QueryRowContext(ctx,
		`SELECT id, title, model, workdir, status, created_at, updated_at, specialist FROM sessions WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return in, ErrNotFound
	}
	return in, err
}

func (s *Store) list(ctx context.Context, limit int) ([]Info, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, title, model, workdir, status, created_at, updated_at, specialist FROM sessions ORDER BY updated_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Info
	for rows.Next() {
		in, err := scanInfo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, in)
	}
	return out, rows.Err()
}

// unfinished returns sessions left running or waiting (e.g. by a crash).
func (s *Store) unfinished(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM sessions WHERE status != ?`, string(StatusIdle))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Store) appendMessage(ctx context.Context, id string, idx int, m llm.Message) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO messages (session_id, idx, message) VALUES (?, ?, ?)`, id, idx, string(data))
	return err
}

func (s *Store) messages(ctx context.Context, id string) ([]llm.Message, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT message FROM messages WHERE session_id = ? ORDER BY idx`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []llm.Message
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var m llm.Message
		if err := json.Unmarshal([]byte(data), &m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) appendEvent(ctx context.Context, id string, ev Event) error {
	data, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO events (session_id, seq, event) VALUES (?, ?, ?)`, id, ev.Seq, string(data))
	return err
}

func (s *Store) events(ctx context.Context, id string, after int64) ([]Event, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT event FROM events WHERE session_id = ? AND seq > ? ORDER BY seq`, id, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var ev Event
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

func (s *Store) lastSeq(ctx context.Context, id string) (int64, error) {
	var seq sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT MAX(seq) FROM events WHERE session_id = ?`, id).Scan(&seq)
	return seq.Int64, err
}
