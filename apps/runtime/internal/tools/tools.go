// Package tools defines the tools agents can call on a node: files, shell and the
// knowledge base. Every call goes through the policy engine before it runs.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
	"github.com/ascii-computer/teletype/apps/runtime/internal/llm"
)

// Env is what tools can reach.
type Env struct {
	// WorkDir is the directory relative paths and shell commands start from.
	WorkDir string
	// Store is the node's knowledge base.
	Store *kb.Store
	// OnAppend is called after a tool writes to the knowledge base.
	OnAppend func()
	// Specialist is the ID of the specialist the session runs as ("" for the
	// general agent); memory is kept per specialist.
	Specialist string
}

// Resolve turns a tool path into an absolute path, relative to WorkDir.
func (e *Env) Resolve(p string) string {
	if p == "" {
		p = "."
	}
	if strings.HasPrefix(p, "~/") || p == "~" {
		if home, err := userHome(); err == nil {
			p = filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(e.WorkDir, p)
	}
	return filepath.Clean(p)
}

// Tool is one callable tool.
type Tool struct {
	Name        string
	Description string
	// Schema is the JSON Schema for the input object.
	Schema json.RawMessage
	// ReadOnly tools don't change anything; the default policy allows them.
	ReadOnly bool
	// AutoAllow tools change only the agent's own state (e.g. its memory); the
	// default policy allows them too. Calls are still audited.
	AutoAllow bool
	Run       func(ctx context.Context, env *Env, input json.RawMessage) (string, error)
}

// Def is the tool's definition for a model.
func (t *Tool) Def() llm.ToolDef {
	return llm.ToolDef{Name: t.Name, Description: t.Description, Schema: t.Schema}
}

// ErrInvalidInput marks input that doesn't match a tool's schema.
var ErrInvalidInput = errors.New("invalid input")

// Validate checks input against the tool's schema: it must be a JSON object with the
// required properties, and properties of the declared basic types. Models can emit
// truncated or malformed arguments, so this runs before every call.
func (t *Tool) Validate(input json.RawMessage) error {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(input, &obj); err != nil || obj == nil {
		return fmt.Errorf("%w: arguments must be a JSON object", ErrInvalidInput)
	}
	var schema struct {
		Properties map[string]struct {
			Type string `json:"type"`
		} `json:"properties"`
		Required []string `json:"required"`
	}
	if err := json.Unmarshal(t.Schema, &schema); err != nil {
		return err
	}
	for _, r := range schema.Required {
		if v, ok := obj[r]; !ok || string(v) == "null" {
			return fmt.Errorf("%w: missing %q", ErrInvalidInput, r)
		}
	}
	for name, raw := range obj {
		prop, ok := schema.Properties[name]
		if !ok || prop.Type == "" || string(raw) == "null" {
			continue
		}
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("%w: %s: %v", ErrInvalidInput, name, err)
		}
		okType := true
		switch prop.Type {
		case "string":
			_, okType = v.(string)
		case "integer":
			f, isNum := v.(float64)
			okType = isNum && f == float64(int64(f))
		case "number":
			_, okType = v.(float64)
		case "boolean":
			_, okType = v.(bool)
		case "array":
			_, okType = v.([]any)
		case "object":
			_, okType = v.(map[string]any)
		}
		if !okType {
			return fmt.Errorf("%w: %s must be %s", ErrInvalidInput, name, prop.Type)
		}
	}
	return nil
}

// Set is a collection of tools by name.
type Set struct{ tools map[string]*Tool }

// NewSet builds a set.
func NewSet(ts ...*Tool) *Set {
	s := &Set{tools: map[string]*Tool{}}
	for _, t := range ts {
		s.tools[t.Name] = t
	}
	return s
}

// Default is every built-in tool.
func Default() *Set {
	return NewSet(fsRead(), fsList(), fsWrite(), fsEdit(), shell(), kbSearch(), kbRecord(), memorySave(), delegate())
}

// Get looks a tool up by name.
func (s *Set) Get(name string) (*Tool, bool) {
	t, ok := s.tools[name]
	return t, ok
}

// Names lists tool names, sorted.
func (s *Set) Names() []string {
	out := make([]string, 0, len(s.tools))
	for n := range s.tools {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Defs returns definitions for every tool, sorted by name so requests are stable (and
// cacheable).
func (s *Set) Defs() []llm.ToolDef {
	names := s.Names()
	out := make([]llm.ToolDef, len(names))
	for i, n := range names {
		out[i] = s.tools[n].Def()
	}
	return out
}

// Filter keeps the tools whose names match any pattern (see Match).
func (s *Set) Filter(patterns []string) *Set {
	out := NewSet()
	for n, t := range s.tools {
		for _, p := range patterns {
			if Match(p, n) {
				out.tools[n] = t
				break
			}
		}
	}
	return out
}

// Without returns the set minus the named tools.
func (s *Set) Without(names ...string) *Set {
	out := NewSet()
	for n, t := range s.tools {
		if !slices.Contains(names, n) {
			out.tools[n] = t
		}
	}
	return out
}

// Match reports whether a tool name matches a pattern: an exact name, "*", or a
// prefix ending in "*" ("fs_*").
func Match(pattern, name string) bool {
	if pattern == "*" || pattern == name {
		return true
	}
	if p, ok := strings.CutSuffix(pattern, "*"); ok {
		return strings.HasPrefix(name, p)
	}
	return false
}

// truncate shortens long output, noting how much was cut.
func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + fmt.Sprintf("\n… [truncated %d bytes]", len(s)-max)
}

func schema(s string) json.RawMessage { return json.RawMessage(s) }
