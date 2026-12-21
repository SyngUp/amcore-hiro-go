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
	segStarts   map[int]time.Duration
	segDurs     map[int]time.Duration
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
	return c.ObserveOriginWithDuration(segIdx, segStart, 0, fragOrigin)
}

// ObserveOriginWithDuration records both the observed media-track tfdt origin
// and the nominal HLS EXTINF duration (when segDur > 0) for video segment
// segIdx so unclosed captions before a skipped seek gap truncate at the exact
// segment end (segStart + segDur).
func (c *CC1Collector) ObserveOriginWithDuration(segIdx int, segStart, segDur, fragOrigin time.Duration) []Cue {
	candidate := max(time.Duration(0), fragOrigin-segStart)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seenSeg == nil {
		c.seenSeg = make(map[int]bool)
	}
	prevSeen := c.seenSeg[segIdx]
	c.seenSeg[segIdx] = true
	if c.segStarts == nil {
		c.segStarts = make(map[int]time.Duration)
	}
	prevStart, hadStart := c.segStarts[segIdx]
	c.segStarts[segIdx] = segStart

	changed := !prevSeen || !hadStart || prevStart != segStart
	if segDur > 0 {
		if c.segDurs == nil {
			c.segDurs = make(map[int]time.Duration)
		}
		if prevDur, ok := c.segDurs[segIdx]; !ok || prevDur != segDur {
			c.segDurs[segIdx] = segDur
			changed = true
		}
	}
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

// ObserveSegmentDuration records the nominal HLS segment duration for segIdx
// so unclosed captions at the end of a non-contiguous run truncate accurately
// at segStart + dur even across variable-duration segments.
func (c *CC1Collector) ObserveSegmentDuration(segIdx int, dur time.Duration) []Cue {
	if dur <= 0 {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.segDurs == nil {
		c.segDurs = make(map[int]time.Duration)
	}
	if prev, ok := c.segDurs[segIdx]; ok && prev == dur {
		return nil
	}
	c.segDurs[segIdx] = dur
	if len(c.bySeg) == 0 {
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

	type segRun struct {
		startSeg int
		endSeg   int
		pkts     []CEA608Packet
		minPTS   time.Duration
		hasPTS   bool
	}
	origin := c.origin
	var runs []segRun
	for i, segIdx := range seen {
		if i == 0 || segIdx != seen[i-1]+1 {
			runs = append(runs, segRun{startSeg: segIdx, endSeg: segIdx})
		} else {
			runs[len(runs)-1].endSeg = segIdx
		}
		cur := &runs[len(runs)-1]
		for _, pkt := range c.bySeg[segIdx] {
			if origin > 0 {
				if pkt.PTS > origin {
					pkt.PTS -= origin
				} else {
					pkt.PTS = 0
				}
			}
			if !cur.hasPTS || pkt.PTS < cur.minPTS {
				cur.minPTS = pkt.PTS
				cur.hasPTS = true
			}
			cur.pkts = append(cur.pkts, pkt)
		}
	}

	var merged []Cue
	for i, run := range runs {
		if len(run.pkts) == 0 {
			continue
		}
		if i < len(runs)-1 {
			next := runs[i+1]
			var (
				maxEnd    time.Duration
				hasMaxEnd bool
			)
			clampUpper := func(bound time.Duration) {
				if !hasMaxEnd || bound < maxEnd {
					maxEnd = bound
					hasMaxEnd = true
				}
			}
			// When exact segment duration is known, truncate precisely at
			// segStart + segDur; otherwise clamp only against the known next
			// contiguous run start (never guessing an average across variable
			// segment durations, which could truncate or drop valid captions).
			if endStart, okS := c.segStarts[run.endSeg]; okS {
				if endDur, okD := c.segDurs[run.endSeg]; okD && endDur > 0 {
					clampUpper(endStart + endDur)
				}
			}
			if nextStart, okN := c.segStarts[next.startSeg]; okN {
				clampUpper(nextStart)
			}
			if next.hasPTS {
				clampUpper(next.minPTS)
			}
			merged = append(merged, decodeCEA608Bounded(run.pkts, maxEnd, hasMaxEnd)...)
		} else {
			merged = append(merged, DecodeCEA608(run.pkts)...)
		}
	}
	return NormalizeCues(merged)
}
