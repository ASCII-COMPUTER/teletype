package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
)

// DelegateName is the delegate tool. The agent harness runs it (it needs the calling
// session); this package only defines it.
const DelegateName = "delegate"

// BoardTarget is the delegate tool's "to" for posting work to the board.
const BoardTarget = "board"

// DelegateInput is the delegate tool's input: a task, or one direct tool call.
type DelegateInput struct {
	To    string          `json:"to"`
	Task  string          `json:"task,omitempty"`
	Tool  string          `json:"tool,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`
}

// ParseDelegate decodes and checks delegate input.
func ParseDelegate(raw json.RawMessage) (DelegateInput, error) {
	var in DelegateInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return in, err
	}
	switch {
	case in.To == "":
		return in, errors.New(`"to" must name a specialist, or be "board"`)
	case strings.EqualFold(strings.TrimPrefix(in.To, "@"), BoardTarget) && in.Task == "":
		return in, errors.New(`the board takes a "task", not a tool call`)
	case (in.Task == "") == (in.Tool == ""):
		return in, errors.New(`give either "task" (work for the specialist to do) or "tool" (one tool to call as the specialist), not both`)
	case in.Tool != "" && len(in.Input) == 0:
		in.Input = json.RawMessage(`{}`)
	}
	return in, nil
}

func delegate() *Tool {
	return &Tool{
		Name: DelegateName,
		Description: `Hand work to another of the user's specialists, which may run on a different machine, or post it to the user's board. Three forms:
- {"to": "netadmin", "task": "..."}: a delegated task. The specialist works on it with its own tools, knowledge and memory, and its final answer is returned. Describe the goal and any context it needs; it can't see this conversation.
- {"to": "netadmin", "tool": "shell", "input": {"command": "..."}}: run one tool as that specialist, on its machine, without a model. Use this when you know exactly what to run.
- {"to": "board", "task": "..."}: post work that someone should do, when you don't know who, or it shouldn't hold up your own work. It becomes a new thread in the user's inbox, the best free agent picks it up, and its reply goes to the user, not back to you. Make the task self-contained.
Delegated work runs with your permissions (it can't do anything you couldn't), and its tool calls may still need the user's approval.`,
		Schema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"to": {"type": "string", "description": "The specialist's id (without @), or \"board\"."},
				"task": {"type": "string", "description": "What the specialist should do, with the context it needs."},
				"tool": {"type": "string", "description": "A tool to call directly as the specialist instead of a task."},
				"input": {"type": "object", "description": "The tool's input, for a direct call."}
			},
			"required": ["to"]
		}`),
		Run: func(context.Context, *Env, json.RawMessage) (string, error) {
			return "", errors.New("delegation is only available in agent sessions")
		},
	}
}
