package agent

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestActivity(t *testing.T) {
	for _, c := range []struct{ tool, input, want string }{
		{"shell", `{"command":"pnpm test\necho more"}`, "shell: pnpm test"},
		{"read_file", `{"path":"go.mod"}`, "read_file: go.mod"},
		{"kb_search", `{"query":"deploy api"}`, "kb_search: deploy api"},
		{"think", `{}`, "think"},
		{"shell", `not json`, "shell"},
		{"shell", `{"command":"` + strings.Repeat("x", 100) + `"}`, "shell: " + strings.Repeat("x", 79) + "…"},
	} {
		if got := activity(c.tool, json.RawMessage(c.input)); got != c.want {
			t.Errorf("activity(%s, %s) = %q, want %q", c.tool, c.input, got, c.want)
		}
	}
}
