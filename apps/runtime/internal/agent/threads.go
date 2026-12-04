package agent

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/ascii-computer/teletype/apps/runtime/internal/thread"
)

// recordReply appends the agent's reply to the session's inbox thread when a turn ends,
// so the user finds it in their inbox on any device, even if the node they sent from
// is offline.
func (m *Manager) recordReply(s *session) {
	s.mu.Lock()
	in, reply, kind, last := s.info, strings.TrimSpace(s.reply), s.lastKind, s.lastText
	s.mu.Unlock()
	if in.Thread == "" || m.cfg.KB == nil {
		return
	}
	msg := thread.Message{
		Thread:     in.Thread,
		Role:       thread.RoleAgent,
		Body:       reply,
		Session:    in.ID,
		Node:       m.cfg.KB.Self().String(),
		NodeName:   m.cfg.NodeName,
		Specialist: in.Specialist,
		Outcome:    thread.OutcomeDone,
	}
	switch {
	case kind == EventError:
		msg.Outcome = thread.OutcomeError
		if msg.Body == "" {
			msg.Body = "The turn failed: " + last
		}
		msg.Summary = thread.Summarize("Failed: " + last)
	case kind == EventDone && last == "cancelled":
		msg.Outcome = thread.OutcomeCancelled
		if msg.Body == "" {
			msg.Body = "Cancelled."
		}
		msg.Summary = "Cancelled."
	}
	if msg.Summary == "" {
		msg.Summary = thread.Summarize(msg.Body)
	}
	if msg.Body == "" {
		msg.Body, msg.Summary = "(The agent finished without a reply.)", "Finished without a reply."
	}
	if _, err := thread.Append(context.Background(), m.cfg.KB, thread.KindMessage, msg); err != nil {
		m.log.Warn("recording the reply in the thread", "session", in.ID, "thread", in.Thread, "err", err)
		return
	}
	if m.cfg.OnAppend != nil {
		m.cfg.OnAppend()
	}
}

// activity describes a tool call for an inbox's live status line.
func activity(tool string, input json.RawMessage) string {
	var args map[string]any
	_ = json.Unmarshal(input, &args)
	detail := ""
	for _, k := range []string{"command", "cmd", "path", "file_path", "query", "url", "task", "pattern"} {
		if v, ok := args[k].(string); ok && strings.TrimSpace(v) != "" {
			detail = v
			break
		}
	}
	if i := strings.IndexByte(detail, '\n'); i >= 0 {
		detail = detail[:i]
	}
	if r := []rune(detail); len(r) > 80 {
		detail = string(r[:79]) + "…"
	}
	if detail == "" {
		return tool
	}
	return tool + ": " + detail
}
