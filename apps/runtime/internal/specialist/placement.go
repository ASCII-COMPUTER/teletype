package specialist

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ascii-computer/teletype/apps/runtime/internal/harness"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
	"github.com/ascii-computer/teletype/apps/runtime/internal/tools"
)

// Node is a place a specialist could run.
type Node struct {
	ID           identity.NodeID
	Name         string
	Capabilities []string
}

// probedCommands become capabilities when they're on the PATH.
var probedCommands = []string{
	"docker", "podman", "kubectl", "git", "ssh", "systemctl", "ollama", "go", "node", "python3", "cargo", "nvidia-smi",
}

// DetectCapabilities returns this node's capabilities: "os:<goos>", "arch:<goarch>",
// the probed commands found on the PATH, and any configured extras.
func DetectCapabilities(extra []string) []string {
	caps := []string{"os:" + runtime.GOOS, "arch:" + runtime.GOARCH}
	for _, c := range probedCommands {
		if _, err := exec.LookPath(c); err == nil {
			caps = append(caps, c)
		}
	}
	for _, c := range extra {
		if c = strings.TrimSpace(strings.ToLower(c)); c != "" {
			caps = append(caps, c)
		}
	}
	sort.Strings(caps)
	return slices.Compact(caps)
}

// RunsOn reports whether the specialist can run on n, and if not, why.
func (s *Spec) RunsOn(n Node) (bool, string) {
	if s.Node != "" && s.Node != n.ID.String() && !strings.EqualFold(s.Node, n.Name) {
		return false, fmt.Sprintf("pinned to %s", s.Node)
	}
	var missing []string
	requires := s.Requires
	if h, _, ok := harness.Parse(s.Model); ok {
		// A specialist on an external harness runs where that harness does.
		requires = append(slices.Clip(requires), harness.Capability(h))
	}
	for _, r := range requires {
		if !slices.Contains(n.Capabilities, r) {
			missing = append(missing, r)
		}
	}
	if len(missing) > 0 {
		return false, "missing " + strings.Join(missing, ", ")
	}
	return true, ""
}

// Memory is one remembered note.
type Memory struct {
	Text   string
	Author identity.NodeID
	Time   time.Time
}

// Memories returns a specialist's notes ("" for the general agent), newest first.
func Memories(ctx context.Context, store *kb.Store, specialistID string, limit int) ([]Memory, error) {
	entries, err := store.ListKinds(ctx, tools.MemoryKind)
	if err != nil {
		return nil, err
	}
	var out []Memory
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		var p tools.MemoryPayload
		if json.Unmarshal(e.Payload, &p) != nil || p.Specialist != specialistID || strings.TrimSpace(p.Text) == "" {
			continue
		}
		out = append(out, Memory{Text: p.Text, Author: e.Author, Time: time.UnixMilli(int64(e.HLC >> 16))})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
