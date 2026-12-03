// Package kbwire converts knowledge-base types to and from their protobuf wire form.
package kbwire

import (
	"fmt"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
)

// EntriesToProto converts a slice of entries.
func EntriesToProto(entries []*kb.Entry) []*teletypev1.Entry {
	out := make([]*teletypev1.Entry, len(entries))
	for i, e := range entries {
		out[i] = EntryToProto(e)
	}
	return out
}

// VersionVectorToProto renders node IDs as strings.
func VersionVectorToProto(vv map[identity.NodeID]uint64) map[string]uint64 {
	out := make(map[string]uint64, len(vv))
	for id, seq := range vv {
		out[id.String()] = seq
	}
	return out
}

// VersionVectorFromProto parses node IDs.
func VersionVectorFromProto(vv map[string]uint64) (map[identity.NodeID]uint64, error) {
	out := make(map[identity.NodeID]uint64, len(vv))
	for s, seq := range vv {
		id, err := identity.ParseNodeID(s)
		if err != nil {
			return nil, err
		}
		out[id] = seq
	}
	return out, nil
}

// EntryToProto converts a KB entry to its wire form.
func EntryToProto(e *kb.Entry) *teletypev1.Entry {
	pb := &teletypev1.Entry{
		Author:    e.Author.String(),
		Seq:       e.Seq,
		Hlc:       e.HLC,
		Kind:      e.Kind,
		Payload:   e.Payload,
		Signature: e.Signature,
	}
	if e.Seq > 1 {
		pb.Prev = e.Prev[:]
	}
	h := e.Hash()
	pb.Hash = h[:]
	return pb
}

// EntryFromProto converts a wire entry back. The caller must still Verify it; the
// derived hash field is ignored and recomputed.
func EntryFromProto(pb *teletypev1.Entry) (*kb.Entry, error) {
	author, err := identity.ParseNodeID(pb.GetAuthor())
	if err != nil {
		return nil, err
	}
	e := &kb.Entry{
		Author:    author,
		Seq:       pb.GetSeq(),
		HLC:       pb.GetHlc(),
		Kind:      pb.GetKind(),
		Payload:   pb.GetPayload(),
		Signature: pb.GetSignature(),
	}
	switch len(pb.GetPrev()) {
	case 0:
	case len(e.Prev):
		copy(e.Prev[:], pb.GetPrev())
	default:
		return nil, fmt.Errorf("%w: prev is %d bytes", kb.ErrInvalidEntry, len(pb.GetPrev()))
	}
	if e.Payload == nil {
		e.Payload = []byte{}
	}
	return e, nil
}
