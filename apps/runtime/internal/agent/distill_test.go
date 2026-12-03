package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ascii-computer/teletype/apps/runtime/internal/policy"
	"github.com/ascii-computer/teletype/apps/runtime/internal/runbook"
)

func TestDistillRunbook(t *testing.T) {
	ctx := context.Background()
	h := newHarnessCfg(t, policy.Rules{Allow: []string{"shell"}}, func(c *Config) { c.DisableAutoRunbooks = false },
		toolCall("c1", "shell", `{"command":"echo deployed"}`),
		text("Deployed."),
		text("Here it is:\n```json\n"+`{"action":"save","runbook":{"id":"deploy-x","title":"Deploy x","applies_to":["project:x"],"steps":[{"do":"Run it","run":"echo deployed"}]}}`+"\n```"),
		toolCall("c2", "shell", `{"command":"echo again"}`),
		text("Done again."),
		text(`{"action":"save","runbook":{"id":"another-id","title":"Deploy x (v2)","steps":[{"do":"Run it twice"}]}}`),
		toolCall("c3", "fs_list", `{}`),
		text("Listed."),
		text(`{"action":"skip","reason":"nothing new"}`),
	)
	s, _ := h.m.Create(ctx, CreateOptions{})

	// A turn that changed something is distilled when it ends.
	h.m.Send(ctx, s.ID, "deploy x")
	evs := collect(t, h.m, s.ID, func(e Event) bool { return e.Kind == EventRunbook })
	if last := evs[len(evs)-1]; last.Text != `Saved runbook "Deploy x" (deploy-x)` {
		t.Fatalf("runbook event = %+v", last)
	}
	rb, ok, _ := runbook.Get(ctx, h.kb, "deploy-x")
	if !ok || rb.Source.Session != s.ID || rb.Source.NodeName != "test" || rb.Steps[0].Run != "echo deployed" {
		t.Fatalf("runbook = %+v", rb)
	}
	h.p.mu.Lock()
	distillReq := h.p.requests[2]
	h.p.mu.Unlock()
	if !strings.Contains(distillReq.System, "into a runbook") || !strings.Contains(distillReq.Messages[0].Text(), `CALL: shell {"command":"echo deployed"}`) {
		t.Fatalf("distill request:\n%s\n%s", distillReq.System, distillReq.Messages[0].Text())
	}

	// A later turn updates the same runbook, even if the model picks another id.
	h.m.Send(ctx, s.ID, "deploy it again")
	collect(t, h.m, s.ID, func(e Event) bool { return e.Kind == EventRunbook && strings.HasPrefix(e.Text, "Updated") })
	if list, _ := runbook.List(ctx, h.kb, ""); len(list) != 1 || list[0].Title != "Deploy x (v2)" {
		t.Fatalf("runbooks = %+v", list)
	}
	h.p.mu.Lock()
	update := h.p.requests[5].Messages[0].Text()
	h.p.mu.Unlock()
	if !strings.Contains(update, "already produced the runbook") || !strings.Contains(update, "- deploy-x: Deploy x") {
		t.Fatalf("update request:\n%s", update)
	}

	// A read-only turn isn't distilled.
	h.m.Send(ctx, s.ID, "list files")
	collect(t, h.m, s.ID, func(e Event) bool { return e.Kind == EventAssistant && e.Text == "Listed." })
	waitStatus(t, h.m, s.ID, StatusIdle)
	time.Sleep(100 * time.Millisecond)
	h.p.mu.Lock()
	n := len(h.p.requests)
	h.p.mu.Unlock()
	if n != 8 {
		t.Fatalf("%d model calls; a read-only turn was distilled", n)
	}

	// Distilling on request can come back empty, with the model's reason.
	e, reason, err := h.m.DistillRunbook(ctx, s.ID)
	if err != nil || e != nil || reason != "nothing new" {
		t.Fatalf("manual distill = %v, %q, %v", e, reason, err)
	}
}

func TestParseDistilled(t *testing.T) {
	for _, bad := range []string{"no json here", "{not json}"} {
		if _, _, err := parseDistilled(bad); err == nil {
			t.Errorf("parseDistilled(%q) succeeded", bad)
		}
	}
	if rb, reason, err := parseDistilled(`{"action":"skip"}`); rb != nil || reason == "" || err != nil {
		t.Errorf("skip = %v, %q, %v", rb, reason, err)
	}
}

func TestTranscript(t *testing.T) {
	out := transcript([]Event{
		{Kind: EventUser, Text: "deploy"},
		{Kind: EventThinking, Text: "hmm"},
		{Kind: EventToolCall, Tool: "shell", Input: []byte(`{"command":"make"}`), Decision: policy.Deny},
		{Kind: EventToolResult, Text: strings.Repeat("x", 3000), IsError: true},
		{Kind: EventToolCall, Tool: "shell", Input: []byte(`{}`), Via: &Via{Specialist: "ops", Node: "server"}},
	})
	for _, want := range []string{"USER: deploy", `CALL (denied): shell {"command":"make"}`, "FAILED: xxx", "[truncated]", "CALL [by @ops on server]: shell {}"} {
		if !strings.Contains(out, want) {
			t.Errorf("transcript is missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "hmm") {
		t.Error("thinking is in the transcript")
	}
}
