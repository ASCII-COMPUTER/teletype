package surface

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// WebSocketPath is where a node serves surface links on its peer port.
const WebSocketPath = "/v1/surface"

// StreamMagic starts a surface link on a relayed stream, telling it apart from a peer's
// TLS connection.
const StreamMagic = "TTS1"

// wsConn carries one message per binary WebSocket message.
type wsConn struct{ c *websocket.Conn }

// WebSocketConn wraps a WebSocket.
func WebSocketConn(c *websocket.Conn) MsgConn {
	c.SetReadLimit(MaxMessage)
	return wsConn{c}
}

func (w wsConn) ReadMessage(ctx context.Context) ([]byte, error) {
	typ, b, err := w.c.Read(ctx)
	if err != nil {
		return nil, err
	}
	if typ != websocket.MessageBinary {
		return nil, errors.New("surface link: unexpected text message")
	}
	return b, nil
}

func (w wsConn) WriteMessage(ctx context.Context, b []byte) error {
	return w.c.Write(ctx, websocket.MessageBinary, b)
}

func (w wsConn) Close() error { return w.c.CloseNow() }

// DialWebSocket connects to a node's surface endpoint, e.g. ws://192.168.1.5:7341/v1/surface.
func DialWebSocket(ctx context.Context, url string) (MsgConn, error) {
	c, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		return nil, err
	}
	return WebSocketConn(c), nil
}

// streamConn carries messages on a byte stream, each prefixed with its length (two
// bytes, big-endian).
type streamConn struct {
	c   net.Conn
	r   *bufio.Reader
	wmu sync.Mutex
}

// StreamConn wraps a byte stream (a relayed stream, after StreamMagic).
func StreamConn(c net.Conn, r io.Reader) MsgConn {
	br, ok := r.(*bufio.Reader)
	if !ok {
		br = bufio.NewReader(r)
	}
	return &streamConn{c: c, r: br}
}

func (s *streamConn) ReadMessage(ctx context.Context) ([]byte, error) {
	stop := context.AfterFunc(ctx, func() { s.c.SetReadDeadline(time.Now()) })
	defer stop()
	var n [2]byte
	if _, err := io.ReadFull(s.r, n[:]); err != nil {
		return nil, ctxErr(ctx, err)
	}
	b := make([]byte, binary.BigEndian.Uint16(n[:]))
	if _, err := io.ReadFull(s.r, b); err != nil {
		return nil, ctxErr(ctx, err)
	}
	return b, nil
}

func (s *streamConn) WriteMessage(ctx context.Context, b []byte) error {
	if len(b) > MaxMessage {
		return fmt.Errorf("surface link: message of %d bytes is too long", len(b))
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	stop := context.AfterFunc(ctx, func() { s.c.SetWriteDeadline(time.Now()) })
	defer stop()
	buf := make([]byte, 2+len(b))
	binary.BigEndian.PutUint16(buf, uint16(len(b)))
	copy(buf[2:], b)
	_, err := s.c.Write(buf)
	return ctxErr(ctx, err)
}

func (s *streamConn) Close() error { return s.c.Close() }

func ctxErr(ctx context.Context, err error) error {
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}
