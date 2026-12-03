package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

const maxReadBytes = 256 << 10

func userHome() (string, error) { return os.UserHomeDir() }

func fsRead() *Tool {
	return &Tool{
		Name:        "fs_read",
		Description: "Read a text file on this node. Returns numbered lines. Use offset and limit (in lines) to page through large files.",
		Schema: schema(`{"type":"object","properties":{
			"path":{"type":"string","description":"File path, absolute or relative to the working directory"},
			"offset":{"type":"integer","description":"First line to return, 1-based (default 1)"},
			"limit":{"type":"integer","description":"Maximum lines to return (default 2000)"}},
			"required":["path"]}`),
		ReadOnly: true,
		Run: func(ctx context.Context, env *Env, input json.RawMessage) (string, error) {
			var in struct {
				Path   string `json:"path"`
				Offset int    `json:"offset"`
				Limit  int    `json:"limit"`
			}
			if err := json.Unmarshal(input, &in); err != nil {
				return "", err
			}
			path := env.Resolve(in.Path)
			data, err := os.ReadFile(path)
			if err != nil {
				return "", err
			}
			if !utf8.Valid(data[:min(len(data), 8192)]) {
				return "", fmt.Errorf("%s looks like a binary file (%d bytes)", path, len(data))
			}
			lines := strings.Split(string(data), "\n")
			start := max(in.Offset, 1)
			limit := in.Limit
			if limit <= 0 {
				limit = 2000
			}
			if start > len(lines) {
				return fmt.Sprintf("(%s has %d lines)", path, len(lines)), nil
			}
			end := min(start-1+limit, len(lines))
			var b strings.Builder
			for i := start - 1; i < end; i++ {
				fmt.Fprintf(&b, "%6d\t%s\n", i+1, lines[i])
			}
			if end < len(lines) {
				fmt.Fprintf(&b, "… %d more lines (use offset %d)\n", len(lines)-end, end+1)
			}
			return truncate(b.String(), maxReadBytes), nil
		},
	}
}

func fsList() *Tool {
	return &Tool{
		Name:        "fs_list",
		Description: "List a directory on this node: names, with a trailing / for directories, and file sizes.",
		Schema: schema(`{"type":"object","properties":{
			"path":{"type":"string","description":"Directory path (default: the working directory)"}}}`),
		ReadOnly: true,
		Run: func(ctx context.Context, env *Env, input json.RawMessage) (string, error) {
			var in struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal(input, &in); err != nil {
				return "", err
			}
			dir := env.Resolve(in.Path)
			entries, err := os.ReadDir(dir)
			if err != nil {
				return "", err
			}
			sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
			var b strings.Builder
			fmt.Fprintf(&b, "%s:\n", dir)
			for i, e := range entries {
				if i == 1000 {
					fmt.Fprintf(&b, "… %d more entries\n", len(entries)-i)
					break
				}
				if e.IsDir() {
					fmt.Fprintf(&b, "%s/\n", e.Name())
					continue
				}
				size := int64(-1)
				if info, err := e.Info(); err == nil {
					size = info.Size()
				}
				fmt.Fprintf(&b, "%s\t%d\n", e.Name(), size)
			}
			return b.String(), nil
		},
	}
}

func fsWrite() *Tool {
	return &Tool{
		Name:        "fs_write",
		Description: "Create or overwrite a file on this node with the given content. Parent directories are created.",
		Schema: schema(`{"type":"object","properties":{
			"path":{"type":"string","description":"File path, absolute or relative to the working directory"},
			"content":{"type":"string","description":"The complete new file content"}},
			"required":["path","content"]}`),
		Run: func(ctx context.Context, env *Env, input json.RawMessage) (string, error) {
			var in struct {
				Path    string `json:"path"`
				Content string `json:"content"`
			}
			if err := json.Unmarshal(input, &in); err != nil {
				return "", err
			}
			path := env.Resolve(in.Path)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				return "", err
			}
			if err := os.WriteFile(path, []byte(in.Content), 0o644); err != nil {
				return "", err
			}
			return fmt.Sprintf("wrote %d bytes to %s", len(in.Content), path), nil
		},
	}
}

func fsEdit() *Tool {
	return &Tool{
		Name: "fs_edit",
		Description: "Replace text in a file on this node. old_text must occur exactly once in the file " +
			"(include surrounding lines to make it unique); it is replaced with new_text.",
		Schema: schema(`{"type":"object","properties":{
			"path":{"type":"string","description":"File path, absolute or relative to the working directory"},
			"old_text":{"type":"string","description":"Exact text to replace; must occur once"},
			"new_text":{"type":"string","description":"Replacement text"}},
			"required":["path","old_text","new_text"]}`),
		Run: func(ctx context.Context, env *Env, input json.RawMessage) (string, error) {
			var in struct {
				Path    string `json:"path"`
				OldText string `json:"old_text"`
				NewText string `json:"new_text"`
			}
			if err := json.Unmarshal(input, &in); err != nil {
				return "", err
			}
			if in.OldText == "" {
				return "", errors.New("old_text is empty")
			}
			path := env.Resolve(in.Path)
			info, err := os.Stat(path)
			if err != nil {
				return "", err
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return "", err
			}
			switch n := strings.Count(string(data), in.OldText); n {
			case 0:
				return "", fmt.Errorf("old_text not found in %s", path)
			case 1:
			default:
				return "", fmt.Errorf("old_text occurs %d times in %s; include more context", n, path)
			}
			out := strings.Replace(string(data), in.OldText, in.NewText, 1)
			if err := os.WriteFile(path, []byte(out), info.Mode().Perm()); err != nil {
				return "", err
			}
			return fmt.Sprintf("edited %s", path), nil
		},
	}
}
