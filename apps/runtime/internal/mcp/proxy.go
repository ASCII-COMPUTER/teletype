package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
)

// Proxy bridges an MCP client speaking the stdio transport (newline-delimited
// JSON-RPC on in and out) to a Streamable HTTP server at url. Requests run
// concurrently, so a long tool call doesn't hold up others or their cancellation.
// If the server forgets the session (e.g. it restarted), Proxy initializes a new one
// with the client's original initialize request and retries.
func Proxy(ctx context.Context, in io.Reader, out io.Writer, url string, client *http.Client) error {
	if client == nil {
		client = http.DefaultClient
	}
	p := &proxy{url: url, client: client, out: out}
	r := bufio.NewReaderSize(in, 1<<20)
	var wg sync.WaitGroup
	defer func() {
		wg.Wait()
		p.close()
	}()
	for {
		line, err := r.ReadBytes('\n')
		if line = bytes.TrimSpace(line); len(line) > 0 {
			var msg message
			if jerr := json.Unmarshal(line, &msg); jerr != nil {
				p.write(response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: errorf(codeParse, "%v", jerr)})
			} else if msg.Method == "initialize" {
				// Everything else needs the session it creates.
				p.mu.Lock()
				p.init = line
				p.mu.Unlock()
				p.forward(ctx, line, msg)
			} else {
				wg.Add(1)
				go func() {
					defer wg.Done()
					p.forward(ctx, line, msg)
				}()
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

type proxy struct {
	url    string
	client *http.Client

	outMu sync.Mutex
	out   io.Writer

	mu      sync.Mutex
	session string
	version string
	init    []byte // the client's initialize request, replayed for a new session
}

func (p *proxy) forward(ctx context.Context, line []byte, msg message) {
	isRequest := len(msg.ID) > 0 && msg.Method != ""
	fail := func(err error) {
		if isRequest {
			p.write(response{JSONRPC: "2.0", ID: msg.ID, Error: errorf(codeInternal, "teletype: %v", err)})
		}
	}
	res, err := p.post(ctx, line)
	if err == nil && res.StatusCode == http.StatusNotFound && msg.Method != "initialize" {
		res.Body.Close()
		if err = p.reinitialize(ctx); err == nil {
			res, err = p.post(ctx, line)
		}
	}
	if err != nil {
		fail(err)
		return
	}
	defer res.Body.Close()
	if msg.Method == "initialize" && res.StatusCode == http.StatusOK {
		p.mu.Lock()
		p.session = res.Header.Get(SessionHeader)
		p.mu.Unlock()
	}
	switch {
	case res.StatusCode == http.StatusAccepted:
	case strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream"):
		p.relaySSE(res.Body)
	case strings.HasPrefix(res.Header.Get("Content-Type"), "application/json"):
		body, err := io.ReadAll(res.Body)
		if err != nil {
			fail(err)
			return
		}
		if msg.Method == "initialize" {
			var r struct {
				Result struct {
					ProtocolVersion string `json:"protocolVersion"`
				} `json:"result"`
			}
			if json.Unmarshal(body, &r) == nil {
				p.mu.Lock()
				p.version = r.Result.ProtocolVersion
				p.mu.Unlock()
			}
		}
		p.writeRaw(bytes.TrimSpace(body))
	default:
		body, _ := io.ReadAll(io.LimitReader(res.Body, 1024))
		fail(fmt.Errorf("%s: %s", res.Status, strings.TrimSpace(string(body))))
	}
}

func (p *proxy) post(ctx context.Context, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	p.mu.Lock()
	if p.session != "" {
		req.Header.Set(SessionHeader, p.session)
	}
	if p.version != "" {
		req.Header.Set("MCP-Protocol-Version", p.version)
	}
	p.mu.Unlock()
	return p.client.Do(req)
}

// reinitialize starts a new server session after the old one was lost.
func (p *proxy) reinitialize(ctx context.Context) error {
	p.mu.Lock()
	init := p.init
	p.session = ""
	p.mu.Unlock()
	if init == nil {
		return errors.New("the server lost the session and the client never initialized")
	}
	res, err := p.post(ctx, init)
	if err != nil {
		return err
	}
	io.Copy(io.Discard, res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || res.Header.Get(SessionHeader) == "" {
		return fmt.Errorf("re-initializing: %s", res.Status)
	}
	p.mu.Lock()
	p.session = res.Header.Get(SessionHeader)
	p.mu.Unlock()
	res, err = p.post(ctx, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	if err != nil {
		return err
	}
	res.Body.Close()
	return nil
}

// relaySSE writes each event's data (a JSON-RPC message) as a line.
func (p *proxy) relaySSE(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), maxBody)
	var data []byte
	for sc.Scan() {
		line := sc.Bytes()
		switch {
		case len(line) == 0:
			if len(bytes.TrimSpace(data)) > 0 {
				p.writeRaw(bytes.TrimSpace(data))
			}
			data = data[:0]
		case bytes.HasPrefix(line, []byte("data:")):
			data = append(data, bytes.TrimPrefix(bytes.TrimPrefix(line, []byte("data:")), []byte(" "))...)
		}
	}
	if len(bytes.TrimSpace(data)) > 0 {
		p.writeRaw(bytes.TrimSpace(data))
	}
}

func (p *proxy) write(v any) {
	b, _ := json.Marshal(v)
	p.writeRaw(b)
}

func (p *proxy) writeRaw(b []byte) {
	p.outMu.Lock()
	defer p.outMu.Unlock()
	p.out.Write(append(b, '\n'))
}

// close ends the server session.
func (p *proxy) close() {
	p.mu.Lock()
	id := p.session
	p.mu.Unlock()
	if id == "" {
		return
	}
	req, err := http.NewRequest(http.MethodDelete, p.url, nil)
	if err != nil {
		return
	}
	req.Header.Set(SessionHeader, id)
	if res, err := p.client.Do(req); err == nil {
		res.Body.Close()
	}
}
