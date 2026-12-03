package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"
)

// MemoryKind is the knowledge-base kind of agent memory notes. The payload is a
// MemoryPayload. Notes replicate like every entry, so a specialist remembers across
// sessions and nodes.
const MemoryKind = "specialist.memory"

// MemoryPayload is one memory note.
type MemoryPayload struct {
	// Specialist is whose memory this is; empty for the general agent.
	Specialist string `json:"specialist"`
	Text       string `json:"text"`
}

const maxMemoryText = 2000

func memorySave() *Tool {
	return &Tool{
		Name: "memory_save",
		Description: "Save a short note to your long-term memory. Notes are shown to you at the start of " +
			"future sessions, on every node. Use it for durable lessons and preferences that will matter " +
			"later (how the user likes things done, pitfalls you hit, where things live), not for facts " +
			"about the user's systems (record those with kb_record) or for this session's progress. " +
			"One idea per note, under 2000 characters. Never save secrets.",
		Schema: schema(`{"type":"object","properties":{
			"text":{"type":"string","description":"The note"}},"required":["text"]}`),
		AutoAllow: true,
		Run: func(ctx context.Context, env *Env, input json.RawMessage) (string, error) {
			var in struct {
				Text string `json:"text"`
			}
			if err := json.Unmarshal(input, &in); err != nil {
				return "", err
			}
			text := strings.TrimSpace(in.Text)
			switch {
			case text == "":
				return "", errors.New("text is empty")
			case utf8.RuneCountInString(text) > maxMemoryText:
				return "", errors.New("note is longer than 2000 characters; save one idea per note")
			}
			payload, err := json.Marshal(MemoryPayload{Specialist: env.Specialist, Text: text})
			if err != nil {
				return "", err
			}
			if _, err := env.Store.Append(ctx, MemoryKind, payload); err != nil {
				return "", err
			}
			if env.OnAppend != nil {
				env.OnAppend()
			}
			return "Saved to memory.", nil
		},
	}
}
