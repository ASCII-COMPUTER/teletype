package surface

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"
)

// Client sends HTTP requests over a link, as a surface does. It's an
// http.RoundTripper, so Connect clients can use it.
type Client struct {
	l *Link

	mu      sync.Mutex
	next    uint32
	streams map[uint32]*clientStream
	err     error // why the link ended
	done    chan struct{}
}

type clientStream struct {
	head chan responseHead // gets the head, then is left alone
	body *queue
}

// NewClient serves the link's responses until it closes.
func NewClient(l *Link) *Client {
	c := &Client{l: l, streams: map[uint32]*clientStream{}, done: make(chan struct{})}
	go c.read()
	return c
}

// Close closes the link.
func (c *Client) Close() error { return c.l.Close() }

func (c *Client) read() {
	var err error
	defer func() {
		c.mu.Lock()
		c.err = err
		streams := c.streams
		c.streams = map[uint32]*clientStream{}
		c.mu.Unlock()
		for _, s := range streams {
			s.body.fail(ErrClosed)
		}
		close(c.done)
	}()
	ctx := context.Background()
	for {
		var msg []byte
		if msg, err = c.l.Recv(ctx); err != nil {
			return
		}
		typ, id, payload, perr := parseFrame(msg)
		if perr != nil {
			err = perr
			return
		}
		if typ == framePing {
			go c.l.Send(ctx, frame(framePong, 0, nil))
			continue
		}
		c.mu.Lock()
		s := c.streams[id]
		if typ == frameDone || typ == frameAbort {
			delete(c.streams, id)
		}
		c.mu.Unlock()
		if s == nil {
			continue
		}
		switch typ {
		case frameHead:
			var h responseHead
			if json.Unmarshal(payload, &h) != nil {
				s.body.fail(errBadFrame)
				continue
			}
			s.head <- h
		case frameBody:
			s.body.push(payload)
		case frameDone:
			s.body.fail(io.EOF)
		case frameAbort:
			s.body.fail(errors.New("surface request failed: " + string(payload)))
		}
	}
}

// RoundTrip sends a request and returns once the response's head arrives.
func (c *Client) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		var err error
		body, err = io.ReadAll(req.Body)
		req.Body.Close()
		if err != nil {
			return nil, err
		}
	}
	s := &clientStream{head: make(chan responseHead, 1), body: newQueue()}
	c.mu.Lock()
	if c.err != nil || c.isDone() {
		c.mu.Unlock()
		return nil, ErrClosed
	}
	c.next++
	id := c.next
	c.streams[id] = s
	c.mu.Unlock()

	// Frames are sent on the link, not with the request's context: a write cut short
	// would end the whole link. The request's context is checked between frames.
	ctx := req.Context()
	send := func(typ byte, payload []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return c.l.Send(context.Background(), frame(typ, id, payload))
	}
	h, _ := json.Marshal(requestHead{Method: req.Method, Path: req.URL.RequestURI(), Header: req.Header})
	err := send(frameOpen, h)
	opened := err == nil
	for len(body) > 0 && err == nil {
		n := min(len(body), maxChunk)
		err = send(frameData, body[:n])
		body = body[n:]
	}
	if err == nil {
		err = send(frameEnd, nil)
	}
	if err != nil {
		c.mu.Lock()
		delete(c.streams, id)
		c.mu.Unlock()
		if opened {
			_ = c.l.Send(context.Background(), frame(frameReset, id, nil))
		}
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() {
		s.body.fail(ctx.Err())
		_ = c.l.Send(context.Background(), frame(frameReset, id, nil))
	})
	respond := func(head responseHead) *http.Response {
		return &http.Response{
			Status:     http.StatusText(head.Status),
			StatusCode: head.Status,
			Proto:      "HTTP/1.1",
			ProtoMajor: 1,
			ProtoMinor: 1,
			Header:     http.Header(head.Header),
			Body:       &responseBody{q: s.body, stop: stop, reset: func() { _ = c.l.Send(context.Background(), frame(frameReset, id, nil)) }},
			Request:    req,
		}
	}
	select {
	case head := <-s.head:
		return respond(head), nil
	case <-s.body.failed:
		// A short response can arrive whole (head, body, done) before this runs, and
		// select picks among ready cases at random: a head that came counts.
		select {
		case head := <-s.head:
			return respond(head), nil
		default:
		}
		stop()
		return nil, s.body.err
	}
}

func (c *Client) isDone() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// queue is a response body: chunks as they arrive, then an error (io.EOF when done).
type queue struct {
	mu     sync.Mutex
	chunks [][]byte
	err    error
	more   chan struct{} // signalled when something arrives
	failed chan struct{} // closed when err is set
}

func newQueue() *queue {
	return &queue{more: make(chan struct{}, 1), failed: make(chan struct{})}
}

func (q *queue) push(b []byte) {
	q.mu.Lock()
	if q.err == nil {
		q.chunks = append(q.chunks, b)
	}
	q.mu.Unlock()
	q.signal()
}

func (q *queue) fail(err error) {
	q.mu.Lock()
	if q.err == nil {
		q.err = err
		close(q.failed)
	}
	q.mu.Unlock()
	q.signal()
}

func (q *queue) signal() {
	select {
	case q.more <- struct{}{}:
	default:
	}
}

func (q *queue) read(p []byte) (int, error) {
	for {
		q.mu.Lock()
		if len(q.chunks) > 0 {
			n := copy(p, q.chunks[0])
			if n == len(q.chunks[0]) {
				q.chunks = q.chunks[1:]
			} else {
				q.chunks[0] = q.chunks[0][n:]
			}
			q.mu.Unlock()
			return n, nil
		}
		err := q.err
		q.mu.Unlock()
		if err != nil {
			return 0, err
		}
		<-q.more
	}
}

type responseBody struct {
	q     *queue
	stop  func() bool
	reset func()
}

func (b *responseBody) Read(p []byte) (int, error) { return b.q.read(p) }

// Close stops the response; one still streaming is cancelled on the node.
func (b *responseBody) Close() error {
	b.stop()
	b.q.mu.Lock()
	finished := b.q.err != nil
	b.q.mu.Unlock()
	if !finished {
		b.reset()
	}
	b.q.fail(io.EOF)
	return nil
}
