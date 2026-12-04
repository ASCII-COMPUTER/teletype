package backup

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sort"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kbwire"
)

// MaxPlain caps a snapshot's uncompressed size when reading one back (a damaged or
// hostile snapshot can't exhaust memory).
const MaxPlain = 1 << 30

// Snapshot is a node's knowledge base, ready to seal.
type Snapshot struct {
	// Plain is the gzipped BackupSnapshot.
	Plain   []byte
	Entries int64
	// Digest identifies what's in it (the version vector): equal digests, same entries.
	Digest string
}

// VersionDigest identifies a version vector. Logs only grow, so it identifies the set
// of entries held.
func VersionDigest(vv map[identity.NodeID]uint64) string {
	keys := make([]string, 0, len(vv))
	for id, seq := range vv {
		keys = append(keys, fmt.Sprintf("%s:%d", id, seq))
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		h.Write([]byte(k))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// Take snapshots every entry in the store.
func Take(ctx context.Context, store *kb.Store, networkID string, now time.Time) (*Snapshot, error) {
	vv, err := store.VersionVector(ctx)
	if err != nil {
		return nil, err
	}
	authors := make([]identity.NodeID, 0, len(vv))
	for id := range vv {
		authors = append(authors, id)
	}
	sort.Slice(authors, func(i, j int) bool { return bytes.Compare(authors[i][:], authors[j][:]) < 0 })
	snap := &teletypev1.BackupSnapshot{NetworkId: networkID, NodeId: store.Self().String(), CreatedAt: timestamppb.New(now)}
	for _, author := range authors {
		for after := uint64(0); after < vv[author]; {
			batch, err := store.EntriesAfter(ctx, author, after, 1000)
			if err != nil {
				return nil, err
			}
			if len(batch) == 0 {
				break
			}
			snap.Entries = append(snap.Entries, kbwire.EntriesToProto(batch)...)
			after = batch[len(batch)-1].Seq
		}
	}
	raw, err := proto.Marshal(snap)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if _, err := zw.Write(raw); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return &Snapshot{Plain: buf.Bytes(), Entries: int64(len(snap.Entries)), Digest: VersionDigest(vv)}, nil
}

// Read decodes a snapshot's plaintext.
func Read(plain []byte) (*teletypev1.BackupSnapshot, error) {
	zr, err := gzip.NewReader(bytes.NewReader(plain))
	if err != nil {
		return nil, fmt.Errorf("backup: snapshot isn't gzip: %w", err)
	}
	raw, err := io.ReadAll(io.LimitReader(zr, MaxPlain+1))
	if err != nil {
		return nil, fmt.Errorf("backup: reading snapshot: %w", err)
	}
	if len(raw) > MaxPlain {
		return nil, errors.New("backup: snapshot too large")
	}
	var snap teletypev1.BackupSnapshot
	if err := proto.Unmarshal(raw, &snap); err != nil {
		return nil, fmt.Errorf("backup: bad snapshot: %w", err)
	}
	return &snap, nil
}

// Ingested counts what a restore did.
type Ingested struct {
	Entries int64 // entries in the snapshot
	New     int64 // ones this store didn't have
	Skipped int64 // ones that didn't verify or didn't fit (logged, not fatal)
}

// Ingest adds a snapshot's entries to the store. Entries are signed, so a snapshot can
// only add what their authors wrote; each log is ingested in order. Entries of this
// node's own log are skipped (only this node writes it).
func Ingest(ctx context.Context, store *kb.Store, snap *teletypev1.BackupSnapshot) (Ingested, error) {
	var res Ingested
	entries := make([]*kb.Entry, 0, len(snap.GetEntries()))
	for _, pb := range snap.GetEntries() {
		res.Entries++
		e, err := kbwire.EntryFromProto(pb)
		if err != nil {
			res.Skipped++
			continue
		}
		entries = append(entries, e)
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if c := bytes.Compare(entries[i].Author[:], entries[j].Author[:]); c != 0 {
			return c < 0
		}
		return entries[i].Seq < entries[j].Seq
	})
	broken := map[identity.NodeID]bool{}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if broken[e.Author] {
			res.Skipped++
			continue
		}
		added, err := store.Ingest(ctx, e)
		switch {
		case err == nil:
			if added {
				res.New++
			}
		case errors.Is(err, kb.ErrOwnLog):
			// This node's own log: it has it.
		case errors.Is(err, kb.ErrGap), errors.Is(err, kb.ErrBrokenChain), errors.Is(err, kb.ErrFork),
			errors.Is(err, kb.ErrBadSignature), errors.Is(err, kb.ErrInvalidEntry):
			// The rest of this author's log can't follow.
			broken[e.Author] = true
			res.Skipped++
		default:
			return res, err
		}
	}
	return res, nil
}
