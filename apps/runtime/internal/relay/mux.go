// Package relay is the node side of the TELETYPE relay route.
//
// A node keeps one outbound WebSocket to the relay for its network (see
// proto/teletype/relay/v1/relay.proto). The relay forwards Frames between nodes but
// can't read them. Inside Frame.payload, this package multiplexes any number of
// reliable, ordered byte streams between two nodes, exposed as net.Conn. Callers run
// TLS over those streams, so relayed traffic is end-to-end encrypted.
package relay

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// Mux message layout inside Frame.payload:
//
//	byte 0      type (low 7 bits) | 0x80 if the sender opened the stream
//	bytes 1..4  stream ID, big endian (chosen by the opener)
//	bytes 5..   data (DATA messages only)
//
// A stream is identified by (peer, stream ID, who opened it), so both nodes can open
// streams to each other without coordinating IDs.
const (
	msgOpen  byte = 1
	msgData  byte = 2
	msgClose byte = 3

	flagFromOpener byte = 0x80
	muxHeaderLen        = 5
)

// maxChunk is the largest DATA payload per frame. The relay accepts frames up to 1 MiB;
// smaller chunks keep latency fair between streams.
const maxChunk = 32 * 1024

type muxMsg struct {
	typ        byte
	fromOpener bool
	stream     uint32
	data       []byte
}

func encodeMux(m muxMsg) []byte {
	b := make([]byte, muxHeaderLen, muxHeaderLen+len(m.data))
	b[0] = m.typ
	if m.fromOpener {
		b[0] |= flagFromOpener
	}
	binary.BigEndian.PutUint32(b[1:], m.stream)
	return append(b, m.data...)
}

var errBadMux = errors.New("relay: malformed mux message")

func decodeMux(b []byte) (muxMsg, error) {
	if len(b) < muxHeaderLen {
		return muxMsg{}, errBadMux
	}
	m := muxMsg{
		typ:        b[0] &^ flagFromOpener,
		fromOpener: b[0]&flagFromOpener != 0,
		stream:     binary.BigEndian.Uint32(b[1:]),
		data:       b[muxHeaderLen:],
	}
	switch m.typ {
	case msgOpen, msgClose:
		if len(m.data) != 0 {
			return muxMsg{}, fmt.Errorf("%w: type %d carries data", errBadMux, m.typ)
		}
	case msgData:
	default:
		return muxMsg{}, fmt.Errorf("%w: unknown type %d", errBadMux, m.typ)
	}
	return m, nil
}
