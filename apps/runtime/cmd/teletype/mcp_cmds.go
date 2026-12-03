package main

import (
	"context"
	"flag"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/ascii-computer/teletype/apps/runtime/internal/api"
	"github.com/ascii-computer/teletype/apps/runtime/internal/mcp"
)

// runMCP connects an MCP client that speaks stdio (e.g. `claude mcp add teletype --
// teletype mcp`) to this node's MCP bridge. stdout carries the protocol, so nothing
// else may be printed there.
func runMCP(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("mcp", flag.ExitOnError)
	spec := fs.String("specialist", "", "work as this specialist (or pass @id)")
	_ = fs.Parse(args)
	if a := fs.Arg(0); strings.HasPrefix(a, "@") && *spec == "" {
		*spec = strings.TrimPrefix(a, "@")
	}
	return mcp.Proxy(ctx, os.Stdin, os.Stdout, mcpURL(*spec), &http.Client{})
}

func mcpURL(spec string) string {
	u := apiAddr() + api.MCPPath
	if spec != "" {
		u += "?specialist=" + url.QueryEscape(spec)
	}
	return u
}
