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
	specialist TEXT    NOT NULL DEFAULT '',
	origin     TEXT    NOT NULL DEFAULT '',
	delegation TEXT    NOT NULL DEFAULT '',
	-- harness_session is an external harness's own session ID, for resuming it.
	harness_session TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS remote_sessions (
	id         TEXT PRIMARY KEY,
	node       TEXT    NOT NULL,
	data       BLOB    NOT NULL,
	updated_at INTEGER NOT NULL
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
	// Origin is the ID of the node that started the session, if it wasn't this one.
	Origin string
	// Delegation is set when another session delegated this one.
	Delegation *Delegation
	WorkDir    string
	Status     Status
	CreatedAt  time.Time
	UpdatedAt  time.Time
	// Thread is the inbox thread the session works on ("" for none). Its replies are
	// recorded in the knowledge base, and any member node may follow it.
	Thread string
	// Activity says what a running turn is doing ("shell: pnpm test"). Live only.
	Activity string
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
	for _, col := range []string{"specialist", "origin", "delegation", "harness_session", "thread"} {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('sessions') WHERE name = ?`, col).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			if _, err := db.Exec(`ALTER TABLE sessions ADD COLUMN ` + col + ` TEXT NOT NULL DEFAULT ''`); err != nil {
				return err
			}
		}
	}
	return nil
}

const infoColumns = `id, title, model, workdir, status, created_at, updated_at, specialist, origin, delegation, thread`

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) create(ctx context.Context, in Info) error {
	var deleg string
	if in.Delegation != nil {
		b, err := json.Marshal(in.Delegation)
		if err != nil {
			return err
		}
		deleg = string(b)
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO sessions (`+infoColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		in.ID, in.Title, in.Model, in.WorkDir, string(in.Status), in.CreatedAt.UnixMilli(), in.UpdatedAt.UnixMilli(), in.Specialist, in.Origin, deleg, in.Thread)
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

func (s *Store) harnessSession(ctx context.Context, id string) (string, error) {
	var hs string
	err := s.db.QueryRowContext(ctx, `SELECT harness_session FROM sessions WHERE id = ?`, id).Scan(&hs)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return hs, err
}

func (s *Store) setHarnessSession(ctx context.Context, id, hs string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET harness_session = ? WHERE id = ?`, hs, id)
	return err
}

func scanInfo(row interface{ Scan(...any) error }) (Info, error) {
	var in Info
	var status string
	var created, updated int64
	var deleg string
	if err := row.Scan(&in.ID, &in.Title, &in.Model, &in.WorkDir, &status, &created, &updated, &in.Specialist, &in.Origin, &deleg, &in.Thread); err != nil {
		return in, err
	}
	if deleg != "" {
		in.Delegation = &Delegation{}
		if err := json.Unmarshal([]byte(deleg), in.Delegation); err != nil {
			return in, fmt.Errorf("session %s: delegation: %w", in.ID, err)
		}
	}
	in.Status = Status(status)
	in.CreatedAt, in.UpdatedAt = time.UnixMilli(created), time.UnixMilli(updated)
	return in, nil
}

func (s *Store) get(ctx context.Context, id string) (Info, error) {
	in, err := scanInfo(s.db.QueryRowContext(ctx,
		`SELECT `+infoColumns+` FROM sessions WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return in, ErrNotFound
	}
	return in, err
}

// list returns recent sessions; with origin set, only sessions that node started.
func (s *Store) list(ctx context.Context, origin string, limit int) ([]Info, error) {
	q := `SELECT ` + infoColumns + ` FROM sessions ORDER BY updated_at DESC LIMIT ?`
	args := []any{limit}
	if origin != "" {
		q = `SELECT ` + infoColumns + ` FROM sessions WHERE origin = ? ORDER BY updated_at DESC LIMIT ?`
		args = []any{origin, limit}
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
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

// byIDs returns the sessions with these IDs that exist here.
func (s *Store) byIDs(ctx context.Context, ids []string) ([]Info, error) {
	var out []Info
	for _, id := range ids {
		in, err := s.get(ctx, id)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, in)
	}
	return out, nil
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

// RemoteRef points at a session this node started on another node. Data is the
// session as that node last described it (opaque to this package).
type RemoteRef struct {
	ID        string
	Node      string
	Data      []byte
	UpdatedAt time.Time
}

// PutRemote records or refreshes a reference to a session on another node.
func (s *Store) PutRemote(ctx context.Context, r RemoteRef) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO remote_sessions (id, node, data, updated_at) VALUES (?, ?, ?, ?)
		 ON CONFLICT (id) DO UPDATE SET node = excluded.node, data = excluded.data, updated_at = excluded.updated_at`,
		r.ID, r.Node, r.Data, r.UpdatedAt.UnixMilli())
	return err
}

// Remote returns the reference for a session id, if it's a remote session.
func (s *Store) Remote(ctx context.Context, id string) (RemoteRef, bool, error) {
	var r RemoteRef
	var updated int64
	err := s.db.QueryRowContext(ctx, `SELECT id, node, data, updated_at FROM remote_sessions WHERE id = ?`, id).
		Scan(&r.ID, &r.Node, &r.Data, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return r, false, nil
	}
	r.UpdatedAt = time.UnixMilli(updated)
	return r, err == nil, err
}

// Remotes lists references to remote sessions, most recently active first.
func (s *Store) Remotes(ctx context.Context, limit int) ([]RemoteRef, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, node, data, updated_at FROM remote_sessions ORDER BY updated_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RemoteRef
	for rows.Next() {
		var r RemoteRef
		var updated int64
		if err := rows.Scan(&r.ID, &r.Node, &r.Data, &updated); err != nil {
			return nil, err
		}
		r.UpdatedAt = time.UnixMilli(updated)
		out = append(out, r)
	}
	return out, rows.Err()
}
