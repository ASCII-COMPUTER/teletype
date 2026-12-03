package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeConn has an "echo" tool and a "wait" tool that blocks until cancelled.
type fakeConn struct {
	client  ClientInfo
	closed  chan struct{}
	started chan struct{}
}

func (c *fakeConn) Instructions() string { return "be nice" }

func (c *fakeConn) Tools(context.Context) ([]Tool, error) {
	return []Tool{
		{Name: "echo", InputSchema: json.RawMessage(`{"type":"object"}`), Annotations: &Annotations{ReadOnlyHint: true}},
		{Name: "wait", InputSchema: json.RawMessage(`{"type":"object"}`)},
	}, nil
}

func (c *fakeConn) Call(ctx context.Context, name string, args json.RawMessage) (Result, error) {
	switch name {
	case "echo":
		return Result{Text: c.client.Name + " said " + string(args)}, nil
	case "wait":
		close(c.started)
		<-ctx.Done()
		return Result{Text: "cancelled", IsError: true}, nil
	}
	return Result{}, UnknownTool(name)
}

func (c *fakeConn) Close() { close(c.closed) }

type testServer struct {
	*httptest.Server
	srv   *Server
	mu    sync.Mutex
	conns []*fakeConn
}

func newTestServer(t *testing.T) *testServer {
	ts := &testServer{}
	ts.srv = &Server{Name: "test", Version: "1", Open: func(r *http.Request, c ClientInfo) (Conn, error) {
		fc := &fakeConn{client: c, closed: make(chan struct{}), started: make(chan struct{})}
		ts.mu.Lock()
		ts.conns = append(ts.conns, fc)
		ts.mu.Unlock()
		return fc, nil
	}}
	ts.Server = httptest.NewServer(ts.srv)
	t.Cleanup(ts.Close)
	return ts
}

func (ts *testServer) conn(i int) *fakeConn {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.conns[i]
}

func post(t *testing.T, url, session, body string, headers ...string) (*http.Response, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if session != "" {
		req.Header.Set(SessionHeader, session)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	if b, _ := io.ReadAll(res.Body); len(b) > 0 {
		json.Unmarshal(b, &out)
	}
	return res, out
}

const initReq = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"claude-code","version":"2"}}}`

func TestServerLifecycle(t *testing.T) {
	ts := newTestServer(t)

	res, body := post(t, ts.URL, "", initReq)
	session := res.Header.Get(SessionHeader)
	result, _ := body["result"].(map[string]any)
	if res.StatusCode != 200 || session == "" || result["protocolVersion"] != "2025-06-18" || result["instructions"] != "be nice" {
		t.Fatalf("initialize: %d %q %v", res.StatusCode, session, body)
	}
	if info, _ := result["serverInfo"].(map[string]any); info["name"] != "test" {
		t.Fatalf("serverInfo = %v", result["serverInfo"])
	}
	// An unknown version gets the newest one.
	_, body = post(t, ts.URL, "", strings.Replace(initReq, "2025-06-18", "1999-01-01", 1))
	if v := body["result"].(map[string]any)["protocolVersion"]; v != Versions[0] {
		t.Fatalf("negotiated %v", v)
	}

	if res, _ := post(t, ts.URL, session, `{"jsonrpc":"2.0","method":"notifications/initialized"}`); res.StatusCode != http.StatusAccepted {
		t.Fatalf("notification: %d", res.StatusCode)
	}
	_, body = post(t, ts.URL, session, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	tools := body["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 2 || tools[0].(map[string]any)["annotations"].(map[string]any)["readOnlyHint"] != true {
		t.Fatalf("tools/list = %v", body)
	}
	_, body = post(t, ts.URL, session, `{"jsonrpc":"2.0","id":"three","method":"tools/call","params":{"name":"echo","arguments":{"x":1}}}`)
	content := body["result"].(map[string]any)["content"].([]any)[0].(map[string]any)
	if body["id"] != "three" || content["text"] != `claude-code said {"x":1}` || body["result"].(map[string]any)["isError"] != false {
		t.Fatalf("tools/call = %v", body)
	}
	_, body = post(t, ts.URL, session, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"nope"}}`)
	if e, _ := body["error"].(map[string]any); e["code"] != float64(codeInvalidParams) {
		t.Fatalf("unknown tool = %v", body)
	}
	_, body = post(t, ts.URL, session, `{"jsonrpc":"2.0","id":5,"method":"resources/list"}`)
	if e, _ := body["error"].(map[string]any); e["code"] != float64(codeMethodNotFound) {
		t.Fatalf("unsupported method = %v", body)
	}
	_, body = post(t, ts.URL, session, `{"jsonrpc":"2.0","id":6,"method":"ping"}`)
	if _, ok := body["result"]; !ok {
		t.Fatalf("ping = %v", body)
	}

	// Session errors: missing, unknown.
	if res, _ := post(t, ts.URL, "", `{"jsonrpc":"2.0","id":7,"method":"ping"}`); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("no session: %d", res.StatusCode)
	}
	if res, _ := post(t, ts.URL, "nope", `{"jsonrpc":"2.0","id":7,"method":"ping"}`); res.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown session: %d", res.StatusCode)
	}
	// Batches aren't part of the protocol any more.
	if res, _ := post(t, ts.URL, session, `[{"jsonrpc":"2.0","id":8,"method":"ping"}]`); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("batch: %d", res.StatusCode)
	}
	// Browser pages from other origins are refused.
	if res, _ := post(t, ts.URL, session, `{"jsonrpc":"2.0","id":9,"method":"ping"}`, "Origin", "https://evil.example"); res.StatusCode != http.StatusForbidden {
		t.Fatalf("foreign origin: %d", res.StatusCode)
	}
	if res, _ := post(t, ts.URL, session, `{"jsonrpc":"2.0","id":9,"method":"ping"}`, "Origin", "http://localhost:5173"); res.StatusCode != http.StatusOK {
		t.Fatalf("local origin: %d", res.StatusCode)
	}
	// No server-to-client stream.
	if res, err := http.Get(ts.URL); err != nil || res.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET: %v %v", res.StatusCode, err)
	}

	// DELETE ends the session.
	req, _ := http.NewRequest(http.MethodDelete, ts.URL, nil)
	req.Header.Set(SessionHeader, session)
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE: %v", err)
	}
	select {
	case <-ts.conn(0).closed:
	case <-time.After(time.Second):
		t.Fatal("conn not closed")
	}
	if res, _ := post(t, ts.URL, session, `{"jsonrpc":"2.0","id":10,"method":"ping"}`); res.StatusCode != http.StatusNotFound {
		t.Fatalf("after DELETE: %d", res.StatusCode)
	}
}

func TestServerCancellation(t *testing.T) {
	ts := newTestServer(t)
	res, _ := post(t, ts.URL, "", initReq)
	session := res.Header.Get(SessionHeader)

	done := make(chan map[string]any)
	go func() {
		_, body := post(t, ts.URL, session, `{"jsonrpc":"2.0","id":42,"method":"tools/call","params":{"name":"wait"}}`)
		done <- body
	}()
	<-ts.conn(0).started
	post(t, ts.URL, session, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":42}}`)
	select {
	case body := <-done:
		if body["result"].(map[string]any)["isError"] != true {
			t.Fatalf("cancelled call = %v", body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("call wasn't cancelled")
	}
}

func TestServerSessionCap(t *testing.T) {
	ts := newTestServer(t)
	ts.srv.MaxSessions = 2
	var ids []string
	for range 3 {
		res, _ := post(t, ts.URL, "", initReq)
		ids = append(ids, res.Header.Get(SessionHeader))
		time.Sleep(2 * time.Millisecond)
	}
	if res, _ := post(t, ts.URL, ids[0], `{"jsonrpc":"2.0","id":1,"method":"ping"}`); res.StatusCode != http.StatusNotFound {
		t.Fatalf("oldest session kept: %d", res.StatusCode)
	}
	if res, _ := post(t, ts.URL, ids[2], `{"jsonrpc":"2.0","id":1,"method":"ping"}`); res.StatusCode != http.StatusOK {
		t.Fatalf("newest session dropped: %d", res.StatusCode)
	}
}

// lines reads newline-delimited JSON messages from r.
func lines(r io.Reader) <-chan map[string]any {
	ch := make(chan map[string]any, 16)
	go func() {
		defer close(ch)
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			var m map[string]any
			json.Unmarshal(sc.Bytes(), &m)
			ch <- m
		}
	}()
	return ch
}

func next(t *testing.T, ch <-chan map[string]any) map[string]any {
	t.Helper()
	select {
	case m := <-ch:
		return m
	case <-time.After(5 * time.Second):
		t.Fatal("no message from the proxy")
	}
	return nil
}

func TestProxy(t *testing.T) {
	ts := newTestServer(t)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	out := lines(outR)
	errc := make(chan error, 1)
	go func() {
		errc <- Proxy(context.Background(), inR, outW, ts.URL, nil)
		outW.Close()
	}()
	send := func(s string) { io.WriteString(inW, s+"\n") }

	send(initReq)
	if m := next(t, out); m["id"] != float64(1) || m["result"].(map[string]any)["instructions"] != "be nice" {
		t.Fatalf("initialize = %v", m)
	}
	send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"echo","arguments":{}}}`)
	if m := next(t, out); m["id"] != float64(2) {
		t.Fatalf("call = %v", m)
	}

	// A long call doesn't hold up the next one.
	send(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"wait"}}`)
	<-ts.conn(0).started
	send(`{"jsonrpc":"2.0","id":4,"method":"ping"}`)
	if m := next(t, out); m["id"] != float64(4) {
		t.Fatalf("ping = %v", m)
	}
	send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":3}}`)
	if m := next(t, out); m["id"] != float64(3) {
		t.Fatalf("cancelled call = %v", m)
	}

	// The server forgets the session (a restart): the proxy starts a new one.
	ts.srv.Close()
	send(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"echo","arguments":{"again":true}}}`)
	m := next(t, out)
	text := m["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"]
	if m["id"] != float64(5) || text != `claude-code said {"again":true}` || ts.count() != 2 {
		t.Fatalf("after restart = %v (%d conns)", m, ts.count())
	}

	// Garbage gets a parse error; EOF ends the proxy and its session.
	send(`not json`)
	if m := next(t, out); m["error"].(map[string]any)["code"] != float64(codeParse) {
		t.Fatalf("garbage = %v", m)
	}
	inW.Close()
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	select {
	case <-ts.conn(1).closed:
	case <-time.After(time.Second):
		t.Fatal("proxy didn't end its session")
	}
}

// The proxy answers requests it can't deliver, so the client doesn't hang.
func TestProxyServerDown(t *testing.T) {
	var out bytes.Buffer
	in := strings.NewReader(initReq + "\n")
	if err := Proxy(context.Background(), in, &out, "http://127.0.0.1:1/mcp", nil); err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	json.Unmarshal(out.Bytes(), &m)
	if m["id"] != float64(1) || !strings.Contains(m["error"].(map[string]any)["message"].(string), "teletype:") {
		t.Fatalf("got %s", out.String())
	}
}

func (ts *testServer) count() int {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return len(ts.conns)
}
