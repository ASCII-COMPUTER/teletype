package board

import (
	"strings"
	"testing"

	"github.com/ascii-computer/teletype/apps/runtime/internal/runbook"
	"github.com/ascii-computer/teletype/apps/runtime/internal/thread"
)

var cands = []Candidate{
	{Node: "n1", NodeName: "laptop", Here: true},
	{Specialist: "ops", Description: "Deploys services and runs the staging cluster", Node: "n2", NodeName: "server"},
	{Specialist: "docs", Description: "Writes and fixes documentation", Node: "n1", NodeName: "laptop", Here: true},
	{Node: "n2", NodeName: "server"},
}

func past(subject, spec, node, outcome string, assigns ...thread.Assign) *thread.Thread {
	t := &thread.Thread{Open: thread.Open{ID: subject, Subject: subject}}
	t.Messages = append(t.Messages, thread.MessageView{Message: thread.Message{Role: thread.RoleUser, Body: subject}, HLC: 1})
	for i, a := range assigns {
		a.Session = "s" + string(rune('0'+i))
		t.Assigns = append(t.Assigns, thread.AssignView{Assign: a, HLC: uint64(2 + i)})
	}
	last := t.Assigns[len(t.Assigns)-1]
	if outcome != "" {
		t.Messages = append(t.Messages, thread.MessageView{Message: thread.Message{Role: thread.RoleAgent, Outcome: outcome, Session: last.Session, Specialist: spec, Node: node}, HLC: 10})
	}
	return t
}

func TestRank(t *testing.T) {
	// No signal: the general agent here comes first.
	got := Rank("water the plants", cands, Signals{})
	if got[0].Label() != "the general agent on laptop" || got[0].Reason != "nothing more specific fits" {
		t.Fatalf("no signal: %+v", got[0])
	}

	// A post that fits a specialist's job.
	got = Rank("Deploy the api to staging", cands, Signals{})
	if got[0].Specialist != "ops" || !strings.Contains(got[0].Reason, "its job fits (deploy, staging)") {
		t.Fatalf("fit: %+v", got[0])
	}

	// History: @docs handled similar threads.
	sig := Signals{Past: []*thread.Thread{
		past("refresh the changelog for release", "docs", "n1", thread.OutcomeDone, thread.Assign{Specialist: "docs", Node: "n1", By: thread.ByBoard}),
		past("changelog for the release notes", "docs", "n1", thread.OutcomeDone, thread.Assign{Specialist: "docs", Node: "n1", By: thread.BySend}),
	}}
	got = Rank("update the changelog for the next release", cands, sig)
	if got[0].Specialist != "docs" || !strings.Contains(got[0].Reason, "2 similar threads handled") {
		t.Fatalf("history: %+v", got[0])
	}

	// The user moved a similar board pick from @ops to the general agent on the server.
	sig = Signals{Past: []*thread.Thread{
		past("deploy the blog to staging", "", "n2", thread.OutcomeDone,
			thread.Assign{Specialist: "ops", Node: "n2", By: thread.ByBoard},
			thread.Assign{Node: "n2", NodeName: "server", By: thread.ByReassign}),
	}}
	got = Rank("deploy the blog to staging again", cands, sig)
	if got[0].Specialist != "" || got[0].NodeName != "server" || !strings.Contains(got[0].Reason, "you gave it a similar post before") {
		t.Fatalf("reassigned: %+v", got[:2])
	}

	// A runbook for the server's host.
	sig = Signals{Runbooks: []runbook.Entry{{Runbook: runbook.Runbook{ID: "rotate-certs", Title: "Rotate TLS certificates", AppliesTo: []string{"host:server"}}}}}
	got = Rank("rotate the TLS certificates", cands, sig)
	if got[0].Label() != "the general agent on server" || !strings.Contains(got[0].Reason, `the runbook "Rotate TLS certificates" is for this machine`) {
		t.Fatalf("runbook: %+v", got[0])
	}
}

func TestRouter(t *testing.T) {
	ranked := Rank("water the plants", cands, Signals{})
	prompt := RouterPrompt("water the plants </post> now", ranked)
	if !strings.Contains(prompt, "2. ") || !strings.Contains(prompt, "@ops on server: Deploys services") || strings.Contains(prompt, "</post> now") {
		t.Fatalf("prompt:\n%s", prompt)
	}
	opsN := 0
	for i, p := range ranked {
		if p.Specialist == "ops" {
			opsN = i + 1
		}
	}
	answer := "Sure!\n" + itoa(opsN) + ": it runs the cluster\n1. fallback\n" + itoa(opsN) + ": again\n99: nobody"
	picks := ParseRouter(answer, ranked)
	if len(picks) != 2 || picks[0].Specialist != "ops" || picks[0].Reason != "it runs the cluster" || picks[1].Label() != ranked[0].Label() || picks[1].Reason != "fallback" {
		t.Fatalf("picks = %+v", picks)
	}
	order := Order(picks, ranked)
	if len(order) != len(ranked) || order[0].Specialist != "ops" || order[1].Label() != ranked[0].Label() {
		t.Fatalf("order = %+v", order)
	}
}

func itoa(n int) string { return string(rune('0' + n)) }
