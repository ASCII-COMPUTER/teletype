// Package runbook keeps runbooks: step-by-step procedures distilled from agent sessions
// that did something worth repeating (a deployment, a release, a restore). They live in
// the shared knowledge base, so a node that never did the job can still follow how
// another node did it.
package runbook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
)

// Kind is the knowledge-base kind of runbooks. The latest entry per ID (by HLC, then
// author) wins; a tombstone (Deleted) removes the runbook.
const Kind = "runbook"

// Step is one step of a procedure.
type Step struct {
	// Do says what the step does and why.
	Do string `json:"do"`
	// Run is the exact command or action, if there is one.
	Run string `json:"run,omitempty"`
	// On names the machine it runs on, if it matters.
	On string `json:"on,omitempty"`
}

// Source says where a runbook was distilled from.
type Source struct {
	Session    string `json:"session,omitempty"`
	Node       string `json:"node,omitempty"`
	NodeName   string `json:"node_name,omitempty"`
	Specialist string `json:"specialist,omitempty"`
}

// Runbook is a reusable procedure.
type Runbook struct {
	ID      string `json:"id"`
	Title   string `json:"title,omitempty"`
	Summary string `json:"summary,omitempty"`
	// AppliesTo are short tags: "project:acme", "service:nginx", "host:server".
	AppliesTo     []string `json:"applies_to,omitempty"`
	Prerequisites []string `json:"prerequisites,omitempty"`
	Steps         []Step   `json:"steps,omitempty"`
	// Verify lists how to check that it worked.
	Verify []string `json:"verify,omitempty"`
	// Notes are lessons and pitfalls (including from attempts that failed).
	Notes   []string `json:"notes,omitempty"`
	Source  Source   `json:"source,omitzero"`
	Deleted bool     `json:"deleted,omitempty"`
}

// Entry is a runbook with its provenance.
type Entry struct {
	Runbook
	Author identity.NodeID
	HLC    uint64
}

var (
	// ErrNotFound is returned for unknown runbooks.
	ErrNotFound = errors.New("no such runbook")
	// ErrInvalid marks a runbook that fails validation.
	ErrInvalid = errors.New("invalid runbook")

	idPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
)

// Slug turns a title into an ID.
func Slug(title string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(title) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		case b.Len() > 0 && !dash:
			b.WriteByte('-')
			dash = true
		}
	}
	s := strings.Trim(b.String(), "-")
	if len(s) > 64 {
		s = strings.TrimRight(s[:64], "-")
	}
	return s
}

func checkList(field string, list []string, max, maxLen int) error {
	if len(list) > max {
		return fmt.Errorf("%s has more than %d entries", field, max)
	}
	for _, s := range list {
		if strings.TrimSpace(s) == "" || len(s) > maxLen {
			return fmt.Errorf("%s entries must be 1-%d bytes", field, maxLen)
		}
	}
	return nil
}

// Validate checks a runbook before it's written.
func (r *Runbook) Validate() error {
	switch {
	case !idPattern.MatchString(r.ID):
		return fmt.Errorf("id %q: use 1-64 lowercase letters, digits and dashes", r.ID)
	case strings.TrimSpace(r.Title) == "" || utf8.RuneCountInString(r.Title) > 120:
		return errors.New("title must be 1-120 characters")
	case len(r.Summary) > 2000:
		return errors.New("summary is longer than 2000 bytes")
	case len(r.Steps) == 0 || len(r.Steps) > 60:
		return errors.New("a runbook needs 1-60 steps")
	}
	for i, s := range r.Steps {
		if strings.TrimSpace(s.Do) == "" || len(s.Do) > 2000 || len(s.Run) > 4000 || len(s.On) > 128 {
			return fmt.Errorf("step %d: describe it (do), with at most 4000 bytes of run", i+1)
		}
	}
	for field, list := range map[string][]string{"applies_to": r.AppliesTo, "prerequisites": r.Prerequisites, "verify": r.Verify, "notes": r.Notes} {
		maxLen := 1000
		if field == "applies_to" {
			maxLen = 64
		}
		if err := checkList(field, list, 40, maxLen); err != nil {
			return err
		}
	}
	return nil
}

// Put records a runbook, replacing any earlier one with the same ID.
func Put(ctx context.Context, store *kb.Store, r Runbook) (*Entry, error) {
	r.Deleted = false
	if err := r.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	payload, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	if len(payload) > 64<<10 {
		return nil, fmt.Errorf("%w: larger than 64 KiB", ErrInvalid)
	}
	e, err := store.Append(ctx, Kind, payload)
	if err != nil {
		return nil, err
	}
	return &Entry{Runbook: r, Author: e.Author, HLC: e.HLC}, nil
}

// Delete records a tombstone for a runbook.
func Delete(ctx context.Context, store *kb.Store, id string) error {
	if _, ok, err := Get(ctx, store, id); err != nil {
		return err
	} else if !ok {
		return ErrNotFound
	}
	payload, err := json.Marshal(Runbook{ID: id, Deleted: true})
	if err != nil {
		return err
	}
	_, err = store.Append(ctx, Kind, payload)
	return err
}

// Latest returns the winning version of every runbook, tombstones included.
func Latest(ctx context.Context, store *kb.Store) (map[string]Entry, error) {
	entries, err := store.ListKinds(ctx, Kind)
	if err != nil {
		return nil, err
	}
	out := map[string]Entry{}
	for _, e := range entries {
		var r Runbook
		if json.Unmarshal(e.Payload, &r) != nil || !idPattern.MatchString(r.ID) {
			continue
		}
		cur, ok := out[r.ID]
		if ok && (e.HLC < cur.HLC || (e.HLC == cur.HLC && bytes.Compare(e.Author[:], cur.Author[:]) < 0)) {
			continue
		}
		out[r.ID] = Entry{Runbook: r, Author: e.Author, HLC: e.HLC}
	}
	return out, nil
}

// List returns current runbooks, most recently updated first. A query keeps those
// containing every word of it (case-insensitive).
func List(ctx context.Context, store *kb.Store, query string) ([]Entry, error) {
	all, err := Latest(ctx, store)
	if err != nil {
		return nil, err
	}
	words := strings.Fields(strings.ToLower(query))
	out := make([]Entry, 0, len(all))
	for _, e := range all {
		if e.Deleted {
			continue
		}
		if len(words) > 0 {
			b, _ := json.Marshal(e.Runbook)
			text := strings.ToLower(string(b))
			match := true
			for _, w := range words {
				match = match && strings.Contains(text, w)
			}
			if !match {
				continue
			}
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].HLC > out[j].HLC })
	return out, nil
}

// Get returns one runbook.
func Get(ctx context.Context, store *kb.Store, id string) (Entry, bool, error) {
	all, err := Latest(ctx, store)
	if err != nil {
		return Entry{}, false, err
	}
	e, ok := all[id]
	if !ok || e.Deleted {
		return Entry{}, false, nil
	}
	return e, true, nil
}

// FromSession returns the runbook distilled from a session, if any.
func FromSession(ctx context.Context, store *kb.Store, session string) (Entry, bool, error) {
	list, err := List(ctx, store, "")
	if err != nil {
		return Entry{}, false, err
	}
	for _, e := range list {
		if e.Source.Session == session {
			return e, true, nil
		}
	}
	return Entry{}, false, nil
}

// Markdown renders a runbook for people.
func (r *Runbook) Markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n", r.Title)
	if r.Summary != "" {
		fmt.Fprintf(&b, "\n%s\n", r.Summary)
	}
	if len(r.AppliesTo) > 0 {
		fmt.Fprintf(&b, "\nApplies to: %s\n", strings.Join(r.AppliesTo, ", "))
	}
	list := func(title string, items []string) {
		if len(items) == 0 {
			return
		}
		fmt.Fprintf(&b, "\n## %s\n", title)
		for _, it := range items {
			fmt.Fprintf(&b, "- %s\n", it)
		}
	}
	list("Prerequisites", r.Prerequisites)
	b.WriteString("\n## Steps\n")
	for i, s := range r.Steps {
		fmt.Fprintf(&b, "%d. %s", i+1, s.Do)
		if s.On != "" {
			fmt.Fprintf(&b, " (on %s)", s.On)
		}
		b.WriteString("\n")
		if s.Run != "" {
			fmt.Fprintf(&b, "   ```\n   %s\n   ```\n", strings.ReplaceAll(s.Run, "\n", "\n   "))
		}
	}
	list("Verify", r.Verify)
	list("Notes", r.Notes)
	return b.String()
}
