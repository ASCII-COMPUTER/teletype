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

// Match returns the most restrictive rule matching a tool name, if any.
func (r Rules) Match(name string) (Decision, bool) {
	switch {
	case matchAny(r.Deny, name):
		return Deny, true
	case matchAny(r.Ask, name):
		return Ask, true
	case matchAny(r.Allow, name):
		return Allow, true
	}
	return "", false
}

// Decide returns the decision for calling t and why. Without a matching rule,
// read-only (and auto-allowed) tools are allowed and everything else asks.
func (r Rules) Decide(t *tools.Tool) (Decision, string) {
	if d, ok := r.Match(t.Name); ok {
		switch d {
		case Deny:
			return Deny, "denied by policy"
		case Ask:
			return Ask, "policy requires approval"
		}
		return Allow, "allowed by policy"
	}
	switch {
	case t.ReadOnly:
		return Allow, "read-only tool"
	case t.AutoAllow:
		return Allow, "only changes the agent's own memory"
	}
	return Ask, "changes things on this node"
}

func rank(d Decision) int {
	switch d {
	case Deny:
		return 2
	case Ask:
		return 1
	}
	return 0
}

// Stricter reports whether a is more restrictive than b.
func Stricter(a, b Decision) bool { return rank(a) > rank(b) }

// Narrowed applies extra rules (a specialist's, remote_policy, a delegation's) on top
// of the node's decision. They can make a decision stricter but never looser: rules
// that other nodes can write can't grant what this node's own policy doesn't.
func Narrowed(node Rules, extra Rules, t *tools.Tool) (Decision, string) {
	d, reason := node.Decide(t)
	if e, ok := extra.Match(t.Name); ok && Stricter(e, d) {
		if e == Deny {
			return Deny, "denied for this session (specialist, remote or delegation rules)"
		}
		return Ask, "this session's rules require approval (specialist, remote or delegation)"
	}
	return d, reason
}
