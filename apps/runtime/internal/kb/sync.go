package kb

import (
	"context"
	"errors"
	"fmt"

	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
)

// Source is anything entries can be pulled from: a local Store, or a peer reached over
// any route.
type Source interface {
	VersionVector(ctx context.Context) (map[identity.NodeID]uint64, error)
	EntriesAfter(ctx context.Context, author identity.NodeID, after uint64, limit int) ([]*Entry, error)
}

// SyncBatch is how many entries Sync pulls per request.
const SyncBatch = 256

// SyncResult summarizes one Sync run.
type SyncResult struct {
	Ingested int
	// Forks lists authors that signed conflicting entries. Sync stops pulling those logs.
	Forks []identity.NodeID
	// Remote is the remote's version vector as of the start of the sync.
	Remote map[identity.NodeID]uint64
}

// Behind reports whether remote is missing entries that local has, i.e. whether the
// remote should be told to pull from us.
func Behind(remote, local map[identity.NodeID]uint64) bool {
	for author, seq := range local {
		if remote[author] < seq {
			return true
		}
	}
	return false
}

// Sync pulls every entry remote has that local is missing (one-way anti-entropy). Run it
// in both directions for a full exchange. Errors for individual logs don't stop the
// others; they're joined into the returned error.
func Sync(ctx context.Context, local *Store, remote Source) (SyncResult, error) {
	var res SyncResult
	theirs, err := remote.VersionVector(ctx)
	if err != nil {
		return res, fmt.Errorf("kb sync: remote version vector: %w", err)
	}
	res.Remote = theirs
	ours, err := local.VersionVector(ctx)
	if err != nil {
		return res, err
	}
	var errs []error
	for author, theirSeq := range theirs {
		if author == local.Self() || theirSeq <= ours[author] {
			continue
		}
		n, err := pullLog(ctx, local, remote, author, ours[author], theirSeq)
		res.Ingested += n
		if errors.Is(err, ErrFork) {
			res.Forks = append(res.Forks, author)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("log %s: %w", author.Short(), err))
		}
	}
	return res, errors.Join(errs...)
}

func pullLog(ctx context.Context, local *Store, remote Source, author identity.NodeID, have, want uint64) (int, error) {
	ingested := 0
	for have < want {
		batch, err := remote.EntriesAfter(ctx, author, have, SyncBatch)
		if err != nil {
			return ingested, err
		}
		if len(batch) == 0 {
			return ingested, nil // remote advertised more than it served; try again later
		}
		for _, e := range batch {
			if e.Author != author {
				return ingested, fmt.Errorf("%w: asked for %s, got entry by %s", ErrInvalidEntry, author.Short(), e.Author.Short())
			}
			added, err := local.Ingest(ctx, e)
			if err != nil {
				return ingested, err
			}
			if added {
				ingested++
			}
			have = e.Seq
		}
	}
	return ingested, nil
}
