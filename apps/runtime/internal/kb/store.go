package kb

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite driver, registered as "sqlite"

	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
)

// Errors returned by Ingest.
var (
	// ErrGap: the entry isn't the next one in its author's log. Pull earlier entries first.
	ErrGap = errors.New("kb: entry does not follow the author's current head")
	// ErrBrokenChain: the entry's prev hash doesn't match the entry before it.
	ErrBrokenChain = errors.New("kb: entry prev hash does not match the author's head")
	// ErrFork: the author signed two different entries with the same sequence number.
	// A healthy node never does this; it indicates a cloned key or a compromised node.
	ErrFork = errors.New("kb: author signed conflicting entries for the same seq")
	// ErrOwnLog: a peer sent entries for this node's own log. Only this node writes it.
	ErrOwnLog = errors.New("kb: refusing foreign copy of our own log")
)

const schema = `
CREATE TABLE IF NOT EXISTS entries (
	author      BLOB    NOT NULL,
	seq         INTEGER NOT NULL,
	prev        BLOB    NOT NULL,
	hlc         INTEGER NOT NULL,
	kind        TEXT    NOT NULL,
	payload     BLOB    NOT NULL,
	signature   BLOB    NOT NULL,
	hash        BLOB    NOT NULL,
	received_at INTEGER NOT NULL,
	PRIMARY KEY (author, seq)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS entries_by_hlc  ON entries (hlc);
CREATE INDEX IF NOT EXISTS entries_by_kind ON entries (kind, hlc);

CREATE TABLE IF NOT EXISTS heads (
	author BLOB    PRIMARY KEY,
	seq    INTEGER NOT NULL,
	hash   BLOB    NOT NULL
) WITHOUT ROWID;
`

// Store is a node's local copy of the knowledge base.
type Store struct {
	db    *sql.DB
	self  *identity.Identity
	clock *Clock
	// mu serializes writes so seq assignment and head updates are atomic.
	mu sync.Mutex
}

// Open opens (creating if needed) the store at path. Use ":memory:" for tests.
func Open(path string, self *identity.Identity) (*Store, error) {
	// modernc.org/sqlite takes a plain filename followed by driver options after "?".
	q := url.Values{}
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_txlock", "immediate")
	db, err := sql.Open("sqlite", path+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	// One connection: SQLite has a single writer anyway, and ":memory:" databases are
	// per-connection.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("kb: init schema: %w", err)
	}
	s := &Store{db: db, self: self, clock: NewClock()}
	// Make sure new local timestamps sort after everything already stored.
	var maxHLC sql.NullInt64
	if err := db.QueryRow(`SELECT MAX(hlc) FROM entries`).Scan(&maxHLC); err != nil {
		db.Close()
		return nil, err
	}
	if maxHLC.Valid {
		s.clock.Observe(uint64(maxHLC.Int64))
	}
	return s, nil
}

// Close closes the underlying database.
func (s *Store) Close() error { return s.db.Close() }

// Self returns this node's ID.
func (s *Store) Self() identity.NodeID { return s.self.ID() }

type head struct {
	seq  uint64
	hash Hash
}

func getHead(ctx context.Context, tx *sql.Tx, author identity.NodeID) (head, error) {
	var h head
	var hash []byte
	err := tx.QueryRowContext(ctx, `SELECT seq, hash FROM heads WHERE author = ?`, author[:]).Scan(&h.seq, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return head{}, nil
	}
	if err != nil {
		return h, err
	}
	copy(h.hash[:], hash)
	return h, nil
}

func insert(ctx context.Context, tx *sql.Tx, e *Entry) error {
	hash := e.Hash()
	_, err := tx.ExecContext(ctx,
		`INSERT INTO entries (author, seq, prev, hlc, kind, payload, signature, hash, received_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.Author[:], e.Seq, e.Prev[:], e.HLC, e.Kind, e.Payload, e.Signature, hash[:], time.Now().UnixMilli())
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO heads (author, seq, hash) VALUES (?, ?, ?)
		 ON CONFLICT (author) DO UPDATE SET seq = excluded.seq, hash = excluded.hash`,
		e.Author[:], e.Seq, hash[:])
	return err
}

// Append signs and writes a new entry to this node's own log.
func (s *Store) Append(ctx context.Context, kind string, payload []byte) (*Entry, error) {
	if err := ValidateContent(kind, payload); err != nil {
		return nil, err
	}
	if payload == nil {
		payload = []byte{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	h, err := getHead(ctx, tx, s.self.ID())
	if err != nil {
		return nil, err
	}
	e := &Entry{
		Author:  s.self.ID(),
		Seq:     h.seq + 1,
		Prev:    h.hash,
		HLC:     s.clock.Now(),
		Kind:    kind,
		Payload: payload,
	}
	e.Signature = s.self.Sign(e.SignedBytes())
	if err := insert(ctx, tx, e); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return e, nil
}

// Ingest verifies and stores an entry received from another node. It reports whether
// the entry was new. Entries must arrive in order per author (see ErrGap).
func (s *Store) Ingest(ctx context.Context, e *Entry) (bool, error) {
	if err := e.Verify(); err != nil {
		return false, err
	}
	if e.Author == s.self.ID() {
		return false, ErrOwnLog
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	h, err := getHead(ctx, tx, e.Author)
	if err != nil {
		return false, err
	}
	switch {
	case e.Seq <= h.seq:
		var existing []byte
		err := tx.QueryRowContext(ctx, `SELECT hash FROM entries WHERE author = ? AND seq = ?`, e.Author[:], e.Seq).Scan(&existing)
		if err != nil {
			return false, err
		}
		if hash := e.Hash(); !bytes.Equal(existing, hash[:]) {
			return false, fmt.Errorf("%w: %s seq %d", ErrFork, e.Author.Short(), e.Seq)
		}
		return false, nil // already have it
	case e.Seq != h.seq+1:
		return false, fmt.Errorf("%w: %s has seq %d, got %d", ErrGap, e.Author.Short(), h.seq, e.Seq)
	case e.Prev != h.hash:
		return false, fmt.Errorf("%w: %s seq %d", ErrBrokenChain, e.Author.Short(), e.Seq)
	}
	if err := insert(ctx, tx, e); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	s.clock.Observe(e.HLC)
	return true, nil
}

// VersionVector returns the highest sequence number held for each author.
func (s *Store) VersionVector(ctx context.Context) (map[identity.NodeID]uint64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT author, seq FROM heads`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	vv := make(map[identity.NodeID]uint64)
	for rows.Next() {
		var author []byte
		var seq uint64
		if err := rows.Scan(&author, &seq); err != nil {
			return nil, err
		}
		id, err := identity.NodeIDFromBytes(author)
		if err != nil {
			return nil, err
		}
		vv[id] = seq
	}
	return vv, rows.Err()
}

// EntriesAfter returns up to limit entries from author's log with seq > after, in order.
func (s *Store) EntriesAfter(ctx context.Context, author identity.NodeID, after uint64, limit int) ([]*Entry, error) {
	return s.query(ctx,
		`SELECT author, seq, prev, hlc, kind, payload, signature FROM entries
		 WHERE author = ? AND seq > ? ORDER BY seq ASC LIMIT ?`,
		author[:], after, limit)
}

// Filter selects entries for List.
type Filter struct {
	Author *identity.NodeID
	Kind   string
	// KindPrefix matches kinds starting with it (e.g. "service.").
	KindPrefix string
	// ExcludeKindPrefixes leaves out kinds starting with any of these.
	ExcludeKindPrefixes []string
	// Text keeps entries whose kind or payload contains every word of it
	// (case-insensitive substring match).
	Text  string
	Limit int
}

// List returns entries from all logs, newest first.
func (s *Store) List(ctx context.Context, f Filter) ([]*Entry, error) {
	var where []string
	var args []any
	if f.Author != nil {
		where = append(where, "author = ?")
		args = append(args, f.Author[:])
	}
	if f.Kind != "" {
		where = append(where, "kind = ?")
		args = append(args, f.Kind)
	}
	if f.KindPrefix != "" {
		where = append(where, "kind LIKE ? ESCAPE '!'")
		args = append(args, likeEscape(f.KindPrefix)+"%")
	}
	for _, p := range f.ExcludeKindPrefixes {
		where = append(where, "kind NOT LIKE ? ESCAPE '!'")
		args = append(args, likeEscape(p)+"%")
	}
	for _, word := range strings.Fields(strings.ToLower(f.Text)) {
		where = append(where, "(lower(kind) LIKE ? ESCAPE '!' OR lower(CAST(payload AS TEXT)) LIKE ? ESCAPE '!')")
		pat := "%" + likeEscape(word) + "%"
		args = append(args, pat, pat)
	}
	q := `SELECT author, seq, prev, hlc, kind, payload, signature FROM entries`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY hlc DESC LIMIT ?"
	args = append(args, f.Limit)
	return s.query(ctx, q, args...)
}

// ListKinds returns every entry of the given kinds, oldest first (by HLC). Intended for
// small, structural kinds such as network membership.
func (s *Store) ListKinds(ctx context.Context, kinds ...string) ([]*Entry, error) {
	if len(kinds) == 0 {
		return nil, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(kinds)), ",")
	args := make([]any, len(kinds))
	for i, k := range kinds {
		args[i] = k
	}
	return s.query(ctx,
		`SELECT author, seq, prev, hlc, kind, payload, signature FROM entries
		 WHERE kind IN (`+placeholders+`) ORDER BY hlc ASC, author ASC, seq ASC`, args...)
}

// Count returns the total number of entries stored.
func (s *Store) Count(ctx context.Context) (uint64, error) {
	var n uint64
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM entries`).Scan(&n)
	return n, err
}

func (s *Store) query(ctx context.Context, q string, args ...any) ([]*Entry, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Entry
	for rows.Next() {
		var e Entry
		var author, prev []byte
		if err := rows.Scan(&author, &e.Seq, &prev, &e.HLC, &e.Kind, &e.Payload, &e.Signature); err != nil {
			return nil, err
		}
		if e.Author, err = identity.NodeIDFromBytes(author); err != nil {
			return nil, err
		}
		copy(e.Prev[:], prev)
		out = append(out, &e)
	}
	return out, rows.Err()
}

// likeEscape escapes LIKE wildcards in s.
func likeEscape(s string) string {
	return strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(s)
}
