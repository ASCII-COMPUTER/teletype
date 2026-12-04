package surface

import (
	"encoding/binary"
	"errors"
)

// Frames carry HTTP requests over a link. Each decrypted message is one frame:
//
//	[type: 1 byte][stream: 4 bytes, big-endian][payload]
//
// The surface opens a stream per request: open (method, path and headers as JSON), the
// body in data frames, then end. The node answers on the same stream: head (status and
// headers as JSON), the body in data frames (flushed as the handler flushes, so server
// streams work), then end. Either side can reset a stream. Ping and pong (stream 0)
// keep relayed links alive.
const (
	frameOpen  byte = 0x01 // surface: {"method","path","header"}
	frameData  byte = 0x02 // surface: request body
	frameEnd   byte = 0x03 // surface: request complete
	frameReset byte = 0x04 // surface: cancel the request

	frameHead      byte = 0x11 // node: {"status","header"}
	frameBody      byte = 0x12 // node: response body
	frameDone      byte = 0x13 // node: response complete
	frameAbort     byte = 0x14 // node: the response failed; payload is why
	framePing      byte = 0x20
	framePong      byte = 0x21
	frameHeaderLen      = 5
)

// maxChunk is the most body a frame carries: a message, less the AEAD tag and header.
const maxChunk = MaxMessage - 16 - frameHeaderLen

// maxRequestBody bounds a request body; surfaces send small requests.
const maxRequestBody = 16 << 20

var errBadFrame = errors.New("surface link: malformed frame")

func frame(typ byte, stream uint32, payload []byte) []byte {
	b := make([]byte, frameHeaderLen+len(payload))
	b[0] = typ
	binary.BigEndian.PutUint32(b[1:], stream)
	copy(b[frameHeaderLen:], payload)
	return b
}

func parseFrame(b []byte) (typ byte, stream uint32, payload []byte, err error) {
	if len(b) < frameHeaderLen {
		return 0, 0, nil, errBadFrame
	}
	return b[0], binary.BigEndian.Uint32(b[1:]), b[frameHeaderLen:], nil
}

// requestHead opens a stream.
type requestHead struct {
	Method string              `json:"method"`
	Path   string              `json:"path"`
	Header map[string][]string `json:"header,omitempty"`
}

// responseHead starts a response.
type responseHead struct {
	Status int                 `json:"status"`
	Header map[string][]string `json:"header,omitempty"`
}
