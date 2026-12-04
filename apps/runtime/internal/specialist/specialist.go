// Package specialist manages specialists: permanent, named agent definitions (Coding,
// Net Admin, ...) kept in the shared knowledge base, so every node knows them. It also
// decides where they can run and recalls their memory.
//
// Trust: any member node can write a definition. Definitions are treated as the
// user's own instructions (every member is one of the user's machines), but they can't
// grant permissions: a specialist's tool list and policy only narrow what the running
// node's own policy allows.
package specialist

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

	"github.com/ascii-computer/teletype/apps/runtime/internal/harness"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
	"github.com/ascii-computer/teletype/apps/runtime/internal/policy"
)

// DefKind is the knowledge-base kind of specialist definitions. The latest entry per ID
// (by HLC, then author) wins; a tombstone (Deleted) removes the specialist.
const DefKind = "specialist.def"

// Spec is a specialist definition.
type Spec struct {
	// ID is how users address the specialist: @ID.
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
	// Description says what the specialist is for; routing uses it.
	Description string `json:"description,omitempty"`
	// Instructions are the specialist's standing orders from the user.
	Instructions string `json:"instructions,omitempty"`
	// Model is provider:model; empty uses the node's default.
	Model string `json:"model,omitempty"`
	// Tools are tool-name patterns the specialist may use; empty means all.
	Tools []string `json:"tools,omitempty"`
	// Requires lists capabilities a node needs to run the specialist.
	Requires []string `json:"requires,omitempty"`
	// Node pins the specialist to one node (its ID or name).
	Node string `json:"node,omitempty"`
	// Policy tightens the node's policy for this specialist; it can't loosen it.
	Policy  policy.Rules `json:"policy,omitzero"`
	Deleted bool         `json:"deleted,omitempty"`
}

// Def is a specialist definition with its provenance.
type Def struct {
	Spec
	Author identity.NodeID
	HLC    uint64
}

// DisplayName is the specialist's name, or its ID.
func (s *Spec) DisplayName() string {
	if s.Name != "" {
		return s.Name
	}
	return s.ID
}

var (
	idPattern      = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	toolPattern    = regexp.MustCompile(`^[a-zA-Z0-9_*-]{1,64}$`)
	capPattern     = regexp.MustCompile(`^[a-z0-9][a-z0-9:._-]{0,63}$`)
	mentionPattern = regexp.MustCompile(`^@([a-z][a-z0-9-]{0,31})(?:\s+|$)`)
)

// ErrNotFound is returned for unknown specialists.
var ErrNotFound = errors.New("no such specialist")

// ErrInvalid marks a definition that fails validation.
var ErrInvalid = errors.New("invalid specialist")

func isHarness(model string) bool {
	_, _, ok := harness.Parse(model)
	return ok
}

// Validate checks a definition before it's written.
func (s *Spec) Validate() error {
	if !idPattern.MatchString(s.ID) {
		return fmt.Errorf("id %q: use 1-32 lowercase letters, digits and dashes, starting with a letter", s.ID)
	}
	if s.ID == "board" {
		return errors.New(`"board" is reserved: it's where work with no addressee goes`)
	}
	switch {
	case utf8.RuneCountInString(s.Name) > 64:
		return errors.New("name is longer than 64 characters")
	case utf8.RuneCountInString(s.Description) > 500:
		return errors.New("description is longer than 500 characters")
	case len(s.Instructions) > 32<<10:
		return errors.New("instructions are longer than 32 KiB")
	case len(s.Model) > 128 || (s.Model != "" && !strings.Contains(s.Model, ":") && !isHarness(s.Model)):
		return fmt.Errorf("model %q: use provider:model, or a harness (claude-code[:model])", s.Model)
	case len(s.Node) > 128:
		return errors.New("node is too long")
	}
	lists := map[string][]string{"tools": s.Tools, "policy.allow": s.Policy.Allow, "policy.ask": s.Policy.Ask, "policy.deny": s.Policy.Deny}
	for field, list := range lists {
		if len(list) > 64 {
			return fmt.Errorf("%s has more than 64 entries", field)
		}
		for _, p := range list {
			if !toolPattern.MatchString(p) {
				return fmt.Errorf("%s: %q isn't a tool name or pattern", field, p)
			}
		}
	}
	if len(s.Requires) > 32 {
		return errors.New("requires has more than 32 entries")
	}
	for _, c := range s.Requires {
		if !capPattern.MatchString(c) {
			return fmt.Errorf("requires: %q isn't a capability name", c)
		}
	}
	return nil
}

// Put records a definition, replacing any earlier one with the same ID.
func Put(ctx context.Context, store *kb.Store, s Spec) (*Def, error) {
	s.Deleted = false
	if err := s.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	payload, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	e, err := store.Append(ctx, DefKind, payload)
	if err != nil {
		return nil, err
	}
	return &Def{Spec: s, Author: e.Author, HLC: e.HLC}, nil
}

// Delete records a tombstone for a specialist.
func Delete(ctx context.Context, store *kb.Store, id string) error {
	if _, ok, err := Get(ctx, store, id); err != nil {
		return err
	} else if !ok {
		return ErrNotFound
	}
	payload, err := json.Marshal(Spec{ID: id, Deleted: true})
	if err != nil {
		return err
	}
	_, err = store.Append(ctx, DefKind, payload)
	return err
}

// latest returns the winning definition per ID, tombstones included.
func latest(ctx context.Context, store *kb.Store) (map[string]Def, error) {
	entries, err := store.ListKinds(ctx, DefKind)
	if err != nil {
		return nil, err
	}
	out := map[string]Def{}
	for _, e := range entries {
		var s Spec
		if json.Unmarshal(e.Payload, &s) != nil || !idPattern.MatchString(s.ID) {
			continue
		}
		cur, ok := out[s.ID]
		if ok && (e.HLC < cur.HLC || (e.HLC == cur.HLC && bytes.Compare(e.Author[:], cur.Author[:]) < 0)) {
			continue
		}
		out[s.ID] = Def{Spec: s, Author: e.Author, HLC: e.HLC}
	}
	return out, nil
}

// List returns the current specialists, sorted by ID.
func List(ctx context.Context, store *kb.Store) ([]Def, error) {
	all, err := latest(ctx, store)
	if err != nil {
		return nil, err
	}
	out := make([]Def, 0, len(all))
	for _, d := range all {
		if !d.Deleted {
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// Get returns one specialist.
func Get(ctx context.Context, store *kb.Store, id string) (Def, bool, error) {
	all, err := latest(ctx, store)
	if err != nil {
		return Def{}, false, err
	}
	d, ok := all[id]
	if !ok || d.Deleted {
		return Def{}, false, nil
	}
	return d, true, nil
}

// ParseMention splits "@id rest" into id and rest. ok is false if text doesn't start
// with a mention.
func ParseMention(text string) (id, rest string, ok bool) {
	text = strings.TrimSpace(text)
	m := mentionPattern.FindStringSubmatch(text)
	if m == nil {
		return "", text, false
	}
	return m[1], strings.TrimSpace(text[len(m[0]):]), true
}
