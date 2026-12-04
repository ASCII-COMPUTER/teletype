package api

import (
	"net"
	"net/http"
	"strings"

	"github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1/teletypev1connect"
)

// NewHandler builds the HTTP handler: Connect services, a health check, and the web UI
// for everything else.
// network may be nil (e.g. in tests that only exercise the knowledge base).
func NewHandler(node *NodeService, knowledge *KnowledgeService, network *NetworkService, agents *AgentService, threads *ThreadService, surfaces *SurfaceService, webUI http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle(teletypev1connect.NewNodeServiceHandler(node))
	mux.Handle(teletypev1connect.NewKnowledgeServiceHandler(knowledge))
	if network != nil {
		mux.Handle(teletypev1connect.NewNetworkServiceHandler(network))
	}
	if agents != nil {
		mux.Handle(teletypev1connect.NewAgentServiceHandler(agents))
		if agents.Agents != nil {
			mux.Handle(MCPPath, NewMCP(agents.Agents))
		}
	}
	if threads != nil {
		mux.Handle(teletypev1connect.NewThreadServiceHandler(threads))
	}
	if surfaces != nil {
		mux.Handle(teletypev1connect.NewSurfaceServiceHandler(surfaces))
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok\n"))
	})
	if webUI != nil {
		mux.Handle("/", webUI)
	}
	return localHostOnly(mux)
}

// localHostOnly rejects requests whose Host header isn't a loopback name or address.
// This defeats DNS-rebinding attacks, where a malicious website points its own domain
// at 127.0.0.1 so the victim's browser can call the local API "same-origin".
func localHostOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackHost(r.Host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isLoopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
