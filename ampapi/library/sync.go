package library

import (
	"context"
	"errors"
	"slices"
)

// ErrUnstablePage indicates that an offset scan cannot safely infer removals.
// Retry the complete pass later with the original snapshot.
var ErrUnstablePage = errors.New("library: listing changed during sync")

// Snapshot is the last successfully scanned listing, in server order. Persist
// it only after applying its changes. Scope is an opaque account/storefront
// identifier supplied by the caller, never a token.
type Snapshot struct {
	Scope string
	Kind  Kind
	Items []Item
}

// Changes preserves server order for additions and updates, and previous
// snapshot order for removals. Full is false when an unchanged tail was reused.
type Changes struct {
	Added   []Item
	Updated []Item
	Removed []Item
	Full    bool
	Next    Snapshot
}

// SyncOptions selects a whole category. RecentOnly can reuse a matching tail
// for newest-first songs/albums. Periodically run a full reconciliation for
// older edits, replacements and deletions. Artists and playlists always use
// a full scan because edits do not reliably move them to the front.
type SyncOptions struct {
	Scope      string
	Kind       Kind
	RecentOnly bool
	PageSize   int
}

// Sync reads a consistent listing as far as offset pagination permits. There
// is no server change token. Never returns partial changes on error or mutates
// previous, so the consumer can atomically commit the diff and next snapshot.
func (c *Client) Sync(ctx context.Context, token string, opts SyncOptions, previous Snapshot) (Changes, error) {
	if opts.Scope == "" || !slices.Contains(AllKinds, opts.Kind) {
		return Changes{}, errors.New("library: sync requires scope and kind")
	}
	if previous.Scope != "" || previous.Kind != "" || len(previous.Items) > 0 {
		if previous.Scope != opts.Scope || previous.Kind != opts.Kind {
			return Changes{}, errors.New("library: snapshot belongs to another scope or category")
		}
	}
	byDate := opts.Kind == KindSongs || opts.Kind == KindAlbums
	page := func(offset, limit int) (Page, error) {
		return c.Items(ctx, token, opts.Kind, ItemsOptions{Limit: limit, Offset: offset, NewestFirst: byDate})
	}
	pageSize := clampLibraryLimit(opts.PageSize)
	next := Snapshot{Scope: opts.Scope, Kind: opts.Kind}
	old := make(map[string]int, len(previous.Items))
	for i, item := range previous.Items {
		if _, dup := old[item.ID]; dup || item.ID == "" {
			return Changes{}, errors.New("library: invalid snapshot")
		}
		old[item.ID] = i
	}
	seen := make(map[string]bool, len(old))
	var first Page
	var full bool
	pages := 0
	for {
		if err := ctx.Err(); err != nil {
			return Changes{}, err
		}
		// Repeat one item to catch deletions that shift the next offset
		// past an unseen item, even if Apple omits the total.
		offset, limit := len(next.Items), pageSize
		if offset > 0 {
			offset--
			limit = min(pageSize+1, maxLibraryPageLimit)
		}
		p, err := page(offset, limit)
		if err != nil {
			return Changes{}, err
		}
		pages++
		if pages == 1 {
			first = p
		} else {
			if len(p.Items) < 2 || p.Items[0] != next.Items[offset] {
				return Changes{}, ErrUnstablePage
			}
			p.Items = p.Items[1:]
		}
		if p.Total != first.Total || (len(p.Items) == 0 && p.HasMore) {
			return Changes{}, ErrUnstablePage
		}
		for _, item := range p.Items {
			if item.ID == "" || seen[item.ID] {
				return Changes{}, ErrUnstablePage
			}
			seen[item.ID] = true
			next.Items = append(next.Items, item)
		}
		if !p.HasMore {
			if first.Total > 0 && first.Total != len(next.Items) {
				return Changes{}, ErrUnstablePage
			}
			full = true
			break
		}
		if first.Total > 0 && len(next.Items) >= first.Total {
			return Changes{}, ErrUnstablePage
		}
		if opts.RecentOnly && byDate && first.Total > 0 {
			// New items displace the previous head by exactly the increase in
			// total. Only reuse the tail if every overlapping ID still aligns.
			delta := first.Total - len(previous.Items)
			if delta >= 0 && delta < len(next.Items) && matchesPrefix(next.Items[delta:], previous.Items) && onlyNew(next.Items[:delta], old) {
				next.Items = append(next.Items, previous.Items[len(next.Items)-delta:]...)
				break
			}
		}
	}
	if pages > 1 {
		check, err := page(0, pageSize)
		if err != nil {
			return Changes{}, err
		}
		if check.Total != first.Total || check.HasMore != first.HasMore || !slices.Equal(first.Items, check.Items) {
			return Changes{}, ErrUnstablePage
		}
	}
	if err := ctx.Err(); err != nil {
		return Changes{}, err
	}
	ch := Changes{Full: full, Next: next}
	for _, item := range next.Items {
		if i, ok := old[item.ID]; !ok {
			ch.Added = append(ch.Added, item)
		} else if previous.Items[i] != item {
			ch.Updated = append(ch.Updated, item)
		}
	}
	if full {
		for _, item := range previous.Items {
			if !seen[item.ID] {
				ch.Removed = append(ch.Removed, item)
			}
		}
	}
	return ch, nil
}

func onlyNew(head []Item, old map[string]int) bool {
	for _, item := range head {
		if _, exists := old[item.ID]; exists {
			return false
		}
	}
	return true
}

func matchesPrefix(current, old []Item) bool {
	if len(current) > len(old) {
		return false
	}
	for i, item := range current {
		if item.ID != old[i].ID {
			return false
		}
	}
	return true
}

// SongScan is a bounded, newest-first scan for consumers that react only to
// additions. If the remembered boundary is gone, Added is empty. The caller
// decides when to advance its checkpoint after handling the additions.
type SongScan struct {
	Scanned     []Song
	Added       []Song
	FoundAnchor bool
}

// ScanNewSongs collects at most limit songs using a caller-supplied page source.
// anchor lists the remembered head, newest first. margin controls the extra
// songs fetched with the first request to avoid another page for small deltas.
// Later pages overlap by one item. A shifted boundary aborts the whole scan.
func ScanNewSongs(ctx context.Context, anchor []string, margin, limit int, fetch func(context.Context, int, int) ([]Song, bool, error)) (SongScan, error) {
	if len(anchor) == 0 || limit <= 0 || margin < 0 || fetch == nil {
		return SongScan{}, errors.New("library: invalid song scan")
	}
	known := make(map[string]bool, len(anchor))
	for _, id := range anchor {
		if id == "" || known[id] {
			return SongScan{}, errors.New("library: invalid anchor")
		}
		known[id] = true
	}
	boundary := anchor[len(anchor)-1]
	var scan SongScan
	var added []Song
	seen := make(map[string]bool)
	for len(scan.Scanned) < limit {
		if err := ctx.Err(); err != nil {
			return SongScan{}, err
		}
		offset := len(scan.Scanned)
		n := maxLibraryPageLimit
		if offset == 0 {
			n = clampLibraryLimit(len(anchor) + margin)
		} else {
			offset--
		}
		n = min(n, limit-offset)
		songs, more, err := fetch(ctx, offset, n)
		if err != nil {
			return SongScan{}, err
		}
		if err := ctx.Err(); err != nil {
			return SongScan{}, err
		}
		if len(songs) > n || len(songs) == 0 && more {
			return SongScan{}, ErrUnstablePage
		}
		if len(scan.Scanned) > 0 {
			if len(songs) < 2 || songs[0].ID != scan.Scanned[offset].ID {
				return SongScan{}, ErrUnstablePage
			}
			songs = songs[1:]
		}
		for _, song := range songs {
			if song.ID == "" || seen[song.ID] {
				return SongScan{}, ErrUnstablePage
			}
			seen[song.ID] = true
			if song.ID == boundary {
				scan.FoundAnchor = true
			}
			if !scan.FoundAnchor && !known[song.ID] {
				added = append(added, song)
			}
		}
		scan.Scanned = append(scan.Scanned, songs...)
		if scan.FoundAnchor {
			scan.Added = added
			break
		}
		if !more {
			break
		}
	}
	return scan, nil
}
