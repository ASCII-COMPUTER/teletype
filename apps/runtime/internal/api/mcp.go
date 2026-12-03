package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"

	"github.com/ascii-computer/teletype/apps/runtime/internal/agent"
	"github.com/ascii-computer/teletype/apps/runtime/internal/mcp"
	"github.com/ascii-computer/teletype/apps/runtime/internal/version"
)

// MCPPath is where the node serves its MCP bridge.
const MCPPath = "/mcp"

// NewMCP serves TELETYPE's tools (knowledge base, memory, delegation) to other agents
// over MCP. "?specialist=ID" makes the client work as that specialist. A client's
// calls run in a session of their own, created at its first call, so they show up,
// ask for approval and are audited like any other session's.
//
// An external harness that TELETYPE runs (Claude Code) authenticates with the bearer
// token of its turn instead: its calls run in its own session.
func NewMCP(agents *agent.Manager) *mcp.Server {
	return &mcp.Server{
		Name:    "teletype",
		Version: version.String(),
		Open: func(r *http.Request, client mcp.ClientInfo) (mcp.Conn, error) {
			if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
				id, b, err := agents.BridgeSession(r.Context(), strings.TrimSpace(token))
				if err != nil {
					return nil, err
				}
				return &clientConn{agents: agents, bridge: b, session: id}, nil
			}
			spec := strings.TrimPrefix(strings.TrimSpace(r.URL.Query().Get("specialist")), "@")
			b, err := agents.BridgeFor(r.Context(), spec)
			if err != nil {
				return nil, err
			}
			return &clientConn{agents: agents, client: client.Name, specialist: spec, bridge: b}, nil
		},
	}
}

type clientConn struct {
	agents     *agent.Manager
	client     string
	specialist string
	bridge     agent.Bridge

	mu      sync.Mutex
	session string
}

func (c *clientConn) Instructions() string { return c.bridge.Instructions }

func (c *clientConn) Tools(context.Context) ([]mcp.Tool, error) {
	out := make([]mcp.Tool, 0, len(c.bridge.Tools))
	for _, t := range c.bridge.Tools {
		mt := mcp.Tool{Name: t.Name, Description: t.Description, InputSchema: t.Schema}
		if t.ReadOnly {
			mt.Annotations = &mcp.Annotations{ReadOnlyHint: true}
		}
		out = append(out, mt)
	}
	return out, nil
}

func (c *clientConn) Call(ctx context.Context, name string, args json.RawMessage) (mcp.Result, error) {
	known := false
	for _, t := range c.bridge.Tools {
		known = known || t.Name == name
	}
	if !known {
		return mcp.Result{}, mcp.UnknownTool(name)
	}
	id, err := c.sessionID(ctx)
	if err != nil {
		return mcp.Result{Text: err.Error(), IsError: true}, nil
	}
	out, isErr, err := c.agents.CallBridged(ctx, id, name, args)
	switch {
	case errors.Is(err, agent.ErrUnknownTool):
		return mcp.Result{}, mcp.UnknownTool(name)
	case err != nil:
		return mcp.Result{Text: err.Error(), IsError: true}, nil
	}
	return mcp.Result{Text: out, IsError: isErr}, nil
}

// sessionID returns the client's session, creating it at the first call (clients
// connect at startup whether or not they use the tools).
func (c *clientConn) sessionID(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.session != "" {
		return c.session, nil
	}
	in, err := c.agents.OpenClient(ctx, c.client, c.specialist)
	if err != nil {
		return "", err
	}
	c.session = in.ID
	return in.ID, nil
}

func (c *clientConn) Close() {}
