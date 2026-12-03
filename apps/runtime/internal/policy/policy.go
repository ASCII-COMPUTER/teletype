// Package policy decides whether a tool call runs: allow, ask the user, or deny.
package policy

import (
	"github.com/ascii-computer/teletype/apps/runtime/internal/tools"
)

// Decision is the outcome for one tool call.
type Decision string

const (
	Allow Decision = "allow"
	Ask   Decision = "ask"
	Deny  Decision = "deny"
)

// Rules lists tool-name patterns ("shell", "fs_*", "*") per decision. When several
// lists match a tool, the most restrictive wins: deny, then ask, then allow.
type Rules struct {
	Allow []string `json:"allow,omitempty"`
	Ask   []string `json:"ask,omitempty"`
	Deny  []string `json:"deny,omitempty"`
}

func matchAny(patterns []string, name string) bool {
	for _, p := range patterns {
		if tools.Match(p, name) {
			return true
		}
	}
	return false
}

// Decide returns the decision for calling t and why. Without a matching rule,
// read-only tools are allowed and everything else asks.
func (r Rules) Decide(t *tools.Tool) (Decision, string) {
	switch {
	case matchAny(r.Deny, t.Name):
		return Deny, "denied by policy"
	case matchAny(r.Ask, t.Name):
		return Ask, "policy requires approval"
	case matchAny(r.Allow, t.Name):
		return Allow, "allowed by policy"
	case t.ReadOnly:
		return Allow, "read-only tool"
	}
	return Ask, "changes things on this node"
}
