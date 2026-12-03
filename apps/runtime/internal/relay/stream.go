package relay

import (
	"context"
	"net"
	"sync"
	"time"
)

// stream is one multiplexed byte stream to a peer. The caller gets one end of a
// net.Pipe (which provides deadlines and net.Conn semantics); two pumps connect the
// other end to the relay.
type stream struct {
	c     *Client
	key   streamKey
	user  net.Conn // handed to the caller
	inner net.Conn // our end of the pipe

	mu     sync.Mutex
	in     chan []byte // incoming DATA chunks, drained into inner
	closed bool        // in has been closed

	termOnce sync.Once
}

// newStream registers a stream and starts its pumps. It returns nil if the client is
// shut down.
func (c *Client) newStream(key streamKey) *stream {
	user, inner := net.Pipe()
	s := &stream{c: c, key: key, user: user, inner: inner, in: make(chan []byte, streamQueue)}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		user.Close()
		inner.Close()
		return nil
	}
	if old := c.streams[key]; old != nil {
		c.mu.Unlock()
		old.terminate(nil, false)
		c.mu.Lock()
	}
	c.streams[key] = s
	c.mu.Unlock()
	go s.readPump()
	go s.writePump()
	return s
}

func (s *stream) userConn() net.Conn {
	return addrConn{Conn: s.user, local: Addr{Relay: s.c.cfg.URL}, remote: Addr{Relay: s.c.cfg.URL, Peer: s.key.peer}}
}

// deliver queues data received from the peer.
func (s *stream) deliver(data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	select {
	case s.in <- append([]byte(nil), data...):
	default:
		// The local reader is too slow; reset rather than block every stream.
		s.closed = true
		close(s.in)
		go s.terminate(nil, true)
	}
}

// remoteClosed handles CLOSE from the peer: buffered data is still delivered, then the
// caller reads EOF.
func (s *stream) remoteClosed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		close(s.in)
	}
}

// readPump moves queued incoming data into the pipe.
func (s *stream) readPump() {
	for data := range s.in {
		if _, err := s.inner.Write(data); err != nil {
			break // caller closed its end
		}
	}
	// Peer closed (or queue overflowed): the caller sees EOF after buffered data.
	s.inner.Close()
}

// writePump sends what the caller writes to the peer.
func (s *stream) writePump() {
	buf := make([]byte, maxChunk)
	for {
		n, err := s.inner.Read(buf)
		if n > 0 {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			serr := s.c.send(ctx, s.key.peer, muxMsg{typ: msgData, fromOpener: s.key.openedByMe, stream: s.key.id, data: buf[:n]})
			cancel()
			if serr != nil {
				s.terminate(serr, false)
				return
			}
		}
		if err != nil {
			// The caller closed its end (or the pipe was torn down): tell the peer.
			s.terminate(nil, true)
			return
		}
	}
}

// terminate unregisters the stream and closes both pipe ends. If notify is set, the
// peer is sent CLOSE.
func (s *stream) terminate(_ error, notify bool) {
	s.termOnce.Do(func() {
		s.c.mu.Lock()
		if s.c.streams[s.key] == s {
			delete(s.c.streams, s.key)
		}
		s.c.mu.Unlock()
		if notify {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = s.c.send(ctx, s.key.peer, muxMsg{typ: msgClose, fromOpener: s.key.openedByMe, stream: s.key.id})
			cancel()
		}
		s.mu.Lock()
		if !s.closed {
			s.closed = true
			close(s.in)
		}
		s.mu.Unlock()
		s.user.Close()
		s.inner.Close()
	})
}

// addrConn reports relay addresses instead of net.Pipe's placeholder ones.
type addrConn struct {
	net.Conn
	local, remote net.Addr
}

func (c addrConn) LocalAddr() net.Addr  { return c.local }
func (c addrConn) RemoteAddr() net.Addr { return c.remote }
