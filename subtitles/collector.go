package subtitles

import (
	"slices"
	"sync"
	"time"
)

// CC1Collector incrementally accumulates CEA-608 CC1 packets across out-of-order
// HLS segments (such as seeks or concurrent prefetches), rebases raw fMP4 tfdt
// timestamps to the stream's 0-based presentation timeline, and decodes each
// contiguous segment run independently so skipped seek gaps never bleed stale
// captions across the jump. The zero value is ready for use.
type CC1Collector struct {
	mu          sync.Mutex
	seenSeg     map[int]bool
	bySeg       map[int][]CEA608Packet
	hasOrigin   bool
	originExact bool
	origin      time.Duration
}

// ObserveOrigin records the observed media-track tfdt origin for video segment
// segIdx (whose nominal playlist start offset is segStart). Segment 0 supplies
// an exact origin; later segments supply an immediate estimate
// (fragOrigin - segStart) for mid-stream quality switches or seeks where
// segment 0 is never fetched. Returns freshly re-decoded cues when the origin
// or segment continuity changes after packets were already collected.
func (c *CC1Collector) ObserveOrigin(segIdx int, segStart, fragOrigin time.Duration) []Cue {
	candidate := max(time.Duration(0), fragOrigin-segStart)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seenSeg == nil {
		c.seenSeg = make(map[int]bool)
	}
	prevSeen := c.seenSeg[segIdx]
	c.seenSeg[segIdx] = true

	changed := !prevSeen
	if segIdx == 0 && !c.originExact {
		if !c.hasOrigin || c.origin != candidate {
			c.origin = candidate
			changed = true
		}
		c.hasOrigin = true
		c.originExact = true
	} else if !c.hasOrigin {
		c.origin = candidate
		c.hasOrigin = true
		changed = true
	}
	if !changed || len(c.bySeg) == 0 {
		return nil
	}
	return c.decodeLocked()
}

// Origin returns the resolved media presentation origin if one has been
// observed from any video fragment.
func (c *CC1Collector) Origin() (time.Duration, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.origin, c.hasOrigin
}

// Add stores packets extracted from segIdx and returns the freshly decoded cue
// timeline, or nil when no cues are available yet.
func (c *CC1Collector) Add(segIdx int, pkts []CEA608Packet) []Cue {
	if len(pkts) == 0 {
		return nil
	}
	cp := slices.Clone(pkts)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seenSeg == nil {
		c.seenSeg = make(map[int]bool)
	}
	c.seenSeg[segIdx] = true
	if c.bySeg == nil {
		c.bySeg = make(map[int][]CEA608Packet)
	}
	c.bySeg[segIdx] = cp
	return c.decodeLocked()
}

func (c *CC1Collector) decodeLocked() []Cue {
	if len(c.bySeg) == 0 {
		return nil
	}
	seen := make([]int, 0, len(c.seenSeg))
	for k := range c.seenSeg {
		seen = append(seen, k)
	}
	slices.Sort(seen)

	origin := c.origin
	var merged []Cue
	decodeRun := func(run []CEA608Packet) {
		if len(run) == 0 {
			return
		}
		merged = append(merged, DecodeCEA608(run)...)
	}

	var run []CEA608Packet
	for i, segIdx := range seen {
		if i > 0 && segIdx != seen[i-1]+1 {
			decodeRun(run)
			run = run[:0]
		}
		for _, pkt := range c.bySeg[segIdx] {
			if origin > 0 {
				if pkt.PTS > origin {
					pkt.PTS -= origin
				} else {
					pkt.PTS = 0
				}
			}
			run = append(run, pkt)
		}
	}
	decodeRun(run)
	return NormalizeCues(merged)
}
