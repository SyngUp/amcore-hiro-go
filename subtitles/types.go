// Package subtitles provides pure-Go Apple Music MV subtitle and closed-caption
// parsing, CEA-608/WebVTT decoding, MP4 extraction, and SRT/WebVTT formatting.
package subtitles

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Kind identifies the source container/encoding of a subtitle track.
const (
	KindCC     = "cc"     // In-stream H.264/HEVC SEI CEA-608/708 (CLOSED-CAPTIONS)
	KindCLCP   = "clcp"   // Classic MP4/M4V closed-caption track (clcp / c608)
	KindWebVTT = "webvtt" // External HLS SUBTITLES WebVTT
	KindTx3g   = "tx3g"   // Standard MP4/3GPP timed text track (sbtl / tx3g)
)

// Cue is one timed subtitle caption interval.
type Cue struct {
	Start time.Duration `json:"start_ns"`
	End   time.Duration `json:"end_ns"`
	Text  string        `json:"text"`
}

// Track is a normalized, decoded subtitle or closed-caption track.
type Track struct {
	Language string `json:"language,omitempty"`
	Name     string `json:"name,omitempty"`
	Kind     string `json:"kind,omitempty"`
	Forced   bool   `json:"forced,omitempty"`
	Cues     []Cue  `json:"cues,omitempty"`
}

// FormatSRT encodes cues as SubRip (.srt) text.
func FormatSRT(cues []Cue) string {
	clean := NormalizeCues(cues)
	if len(clean) == 0 {
		return ""
	}
	var b strings.Builder
	for i, c := range clean {
		fmt.Fprintf(&b, "%d\n%s --> %s\n%s\n\n",
			i+1, formatSRTTime(c.Start), formatSRTTime(c.End), c.Text)
	}
	return b.String()
}

// FormatWebVTT encodes cues as W3C WebVTT (.vtt) text.
func FormatWebVTT(cues []Cue) string {
	clean := NormalizeCues(cues)
	if len(clean) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("WEBVTT\n\n")
	for _, c := range clean {
		fmt.Fprintf(&b, "%s --> %s\n%s\n\n",
			formatVTTTime(c.Start), formatVTTTime(c.End), c.Text)
	}
	return b.String()
}

// NormalizeCues sorts, trims, drops empty cues, ensures End > Start, and merges
// identical adjacent cues with identical timestamps.
func NormalizeCues(in []Cue) []Cue {
	if len(in) == 0 {
		return nil
	}
	cues := make([]Cue, 0, len(in))
	for _, c := range in {
		txt := normalizeCueText(c.Text)
		if txt == "" {
			continue
		}
		if c.Start < 0 {
			c.Start = 0
		}
		if c.End <= c.Start {
			if c.Start <= math.MaxInt64-2*time.Second {
				c.End = c.Start + 2*time.Second
			} else if c.Start < math.MaxInt64 {
				c.End = math.MaxInt64
			} else {
				continue
			}
		}
		cues = append(cues, Cue{Start: c.Start, End: c.End, Text: txt})
	}
	sort.SliceStable(cues, func(i, j int) bool {
		if cues[i].Start != cues[j].Start {
			return cues[i].Start < cues[j].Start
		}
		return cues[i].End < cues[j].End
	})
	out := make([]Cue, 0, len(cues))
	for _, c := range cues {
		if len(out) > 0 {
			last := &out[len(out)-1]
			if last.Text == c.Text && (last.End > math.MaxInt64-50*time.Millisecond || c.Start <= last.End+50*time.Millisecond) {
				if c.End > last.End {
					last.End = c.End
				}
				continue
			}
			// Avoid overlapping identical start/end windows for clean tx3g muxing.
			if last.End > c.Start && c.Start > last.Start {
				last.End = c.Start
			}
		}
		out = append(out, c)
	}
	return out
}

func normalizeCueText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line != "" {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

func formatSRTTime(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	ms := d.Milliseconds()
	h := ms / 3_600_000
	ms %= 3_600_000
	m := ms / 60_000
	ms %= 60_000
	s := ms / 1_000
	ms %= 1_000
	return fmt.Sprintf("%02d:%02d:%02d,%03d", h, m, s, ms)
}

func formatVTTTime(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	ms := d.Milliseconds()
	h := ms / 3_600_000
	ms %= 3_600_000
	m := ms / 60_000
	ms %= 60_000
	s := ms / 1_000
	ms %= 1_000
	return fmt.Sprintf("%02d:%02d:%02d.%03d", h, m, s, ms)
}

var vttTagRe = regexp.MustCompile(`<[^>]+>`)

const (
	mpegtsClock = int64(90000)
	mpegtsMod   = int64(1) << 33
	mpegtsHalf  = mpegtsMod / 2
)

// WebVTTOptions configures HLS WebVTT parsing and segment merging.
type WebVTTOptions struct {
	// MediaOrigin, when non-nil, supplies the paired media stream's initial
	// presentation timestamp (e.g. fMP4 tfdt=10s from FragmentMediaOrigin or
	// MP4PresentationOrigin). Segments carrying an RFC 8216 X-TIMESTAMP-MAP
	// header are rebased via 90 kHz MPEG-TS ticks onto the 0-based output
	// timeline.
	MediaOrigin *time.Duration
	// MaxDuration optionally clamps cues to [0, MaxDuration] when > 0.
	MaxDuration time.Duration
}

type vttTimestampMap struct {
	localMS int64
	mpegts  int64
}

// ParseWebVTT parses a WebVTT document (including HLS segmented WebVTT files
// with X-TIMESTAMP-MAP headers) into normalized Cues.
func ParseWebVTT(body string) []Cue {
	return ParseWebVTTWithOptions(body, WebVTTOptions{})
}

// ParseWebVTTWithOptions parses a WebVTT document using opts for optional
// X-TIMESTAMP-MAP rebasing and duration clamping.
func ParseWebVTTWithOptions(body string, opts WebVTTOptions) []Cue {
	body = strings.TrimPrefix(body, "\uFEFF")
	body = strings.ReplaceAll(body, "\r\n", "\n")
	body = strings.ReplaceAll(body, "\r", "\n")
	lines := strings.Split(body, "\n")

	var (
		hasBase90k bool
		base90k    int64
		maxMS      int64
	)
	if opts.MediaOrigin != nil {
		hasBase90k = true
		base90k = durationToMPEGTS90k(*opts.MediaOrigin)
	}
	if opts.MaxDuration > 0 {
		maxMS = opts.MaxDuration.Milliseconds()
	}

	var (
		tsMap *vttTimestampMap
		cues  []Cue
	)
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" || line == "WEBVTT" ||
			strings.HasPrefix(line, "WEBVTT ") || strings.HasPrefix(line, "WEBVTT\t") ||
			strings.HasPrefix(line, "Kind:") || strings.HasPrefix(line, "Language:") {
			continue
		}
		if strings.HasPrefix(line, "X-TIMESTAMP-MAP") {
			if parsed, ok := parseXTimestampMap(line); ok {
				tsMap = &parsed
			}
			continue
		}
		if strings.HasPrefix(line, "NOTE") || strings.HasPrefix(line, "STYLE") || strings.HasPrefix(line, "REGION") {
			for i+1 < len(lines) && strings.TrimSpace(lines[i+1]) != "" {
				i++
			}
			continue
		}
		start, end, ok := parseVTTTimingLine(line)
		if !ok {
			// Cue identifier line followed by timing line.
			if i+1 < len(lines) {
				if s2, e2, ok2 := parseVTTTimingLine(strings.TrimSpace(lines[i+1])); ok2 {
					start, end, ok = s2, e2, true
					i++
				}
			}
		}
		if !ok {
			continue
		}
		// Apple's CEA-608 WebVTT packager occasionally inserts one blank line
		// between a cue timing line and its payload text; recover that payload
		// when the following non-empty line is not a new cue/header block.
		if i+2 < len(lines) &&
			strings.TrimSpace(lines[i+1]) == "" &&
			strings.TrimSpace(lines[i+2]) != "" &&
			!isVTTBlockStart(lines, i+2) {
			i++
		}
		var textLines []string
		for i+1 < len(lines) {
			next := lines[i+1]
			if strings.TrimSpace(next) == "" {
				i++
				break
			}
			cleaned := cleanVTTLine(next)
			if cleaned != "" {
				textLines = append(textLines, cleaned)
			}
			i++
		}
		if len(textLines) == 0 {
			continue
		}
		startMS := start.Milliseconds()
		endMS := end.Milliseconds()
		if tsMap != nil && hasBase90k {
			startMS = rebaseVTTMS(startMS, *tsMap, base90k)
			endMS = rebaseVTTMS(endMS, *tsMap, base90k)
		}
		if endMS <= 0 {
			continue
		}
		if startMS < 0 {
			startMS = 0
		}
		if maxMS > 0 {
			if startMS >= maxMS {
				continue
			}
			if endMS > maxMS {
				endMS = maxMS
			}
		}
		if endMS <= startMS {
			continue
		}
		cues = append(cues, Cue{
			Start: time.Duration(startMS) * time.Millisecond,
			End:   time.Duration(endMS) * time.Millisecond,
			Text:  strings.Join(textLines, "\n"),
		})
	}
	return NormalizeCues(cues)
}

// MergeWebVTTSegments parses and deduplicates cues across ordered HLS WebVTT segments.
func MergeWebVTTSegments(segments []string) []Cue {
	return MergeWebVTTSegmentsWithOptions(segments, WebVTTOptions{})
}

// MergeWebVTTSegmentsWithOptions parses, optionally rebases via X-TIMESTAMP-MAP,
// and deduplicates cues across ordered HLS WebVTT segments.
func MergeWebVTTSegmentsWithOptions(segments []string, opts WebVTTOptions) []Cue {
	var all []Cue
	for _, seg := range segments {
		all = append(all, ParseWebVTTWithOptions(seg, opts)...)
	}
	return NormalizeCues(all)
}

func durationToMPEGTS90k(d time.Duration) int64 {
	ticks := int64(math.Round(d.Seconds() * float64(mpegtsClock)))
	return ((ticks % mpegtsMod) + mpegtsMod) % mpegtsMod
}

func parseXTimestampMap(line string) (vttTimestampMap, bool) {
	_, raw, ok := strings.Cut(line, "=")
	if !ok {
		return vttTimestampMap{}, false
	}
	var (
		hasLocal, hasMPEGTS bool
		localMS, mpegts     int64
	)
	for _, part := range strings.Split(strings.TrimSpace(raw), ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), ":")
		if !ok {
			continue
		}
		val := strings.TrimSpace(v)
		switch strings.ToUpper(strings.TrimSpace(k)) {
		case "LOCAL":
			if d, parsed := parseVTTTimestamp(val); parsed {
				localMS = d.Milliseconds()
				hasLocal = true
			}
		case "MPEGTS":
			if n, err := strconv.ParseInt(val, 10, 64); err == nil {
				mpegts = n
				hasMPEGTS = true
			}
		}
	}
	if !hasLocal || !hasMPEGTS {
		return vttTimestampMap{}, false
	}
	return vttTimestampMap{localMS: localMS, mpegts: mpegts}, true
}

func rebaseVTTMS(cueMS int64, tsMap vttTimestampMap, mediaBase90k int64) int64 {
	cuePTS := ((tsMap.mpegts+(cueMS-tsMap.localMS)*90)%mpegtsMod + mpegtsMod) % mpegtsMod
	delta := ((cuePTS-mediaBase90k)%mpegtsMod + mpegtsMod) % mpegtsMod
	if delta >= mpegtsHalf {
		delta -= mpegtsMod
	}
	return int64(math.Round(float64(delta) / 90.0))
}

func isVTTBlockStart(lines []string, idx int) bool {
	if idx < 0 || idx >= len(lines) {
		return false
	}
	trimmed := strings.TrimSpace(lines[idx])
	if trimmed == "" {
		return false
	}
	if _, _, ok := parseVTTTimingLine(trimmed); ok {
		return true
	}
	if strings.HasPrefix(trimmed, "STYLE") || strings.HasPrefix(trimmed, "REGION") || strings.HasPrefix(trimmed, "NOTE") {
		return true
	}
	if idx+1 < len(lines) {
		if _, _, ok := parseVTTTimingLine(strings.TrimSpace(lines[idx+1])); ok {
			return true
		}
	}
	return false
}

func parseVTTTimingLine(line string) (time.Duration, time.Duration, bool) {
	left, right, ok := strings.Cut(line, "-->")
	if !ok {
		return 0, 0, false
	}
	start, ok1 := parseVTTTimestamp(strings.TrimSpace(left))
	if !ok1 {
		return 0, 0, false
	}
	// Strip optional cue settings after the end timestamp.
	rightFields := strings.Fields(strings.TrimSpace(right))
	if len(rightFields) == 0 {
		return 0, 0, false
	}
	end, ok2 := parseVTTTimestamp(rightFields[0])
	if !ok2 {
		return 0, 0, false
	}
	return start, end, true
}

func parseVTTTimestamp(raw string) (time.Duration, bool) {
	raw = strings.ReplaceAll(strings.TrimSpace(raw), ",", ".")
	parts := strings.Split(raw, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, false
	}
	parseNonNegDigits := func(s string) (int64, bool) {
		if s == "" {
			return 0, false
		}
		for i := range len(s) {
			if s[i] < '0' || s[i] > '9' {
				return 0, false
			}
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil || n < 0 {
			return 0, false
		}
		return n, true
	}
	var h, m int64
	var ok bool
	secPart := parts[len(parts)-1]
	if len(parts) == 3 {
		if h, ok = parseNonNegDigits(parts[0]); !ok {
			return 0, false
		}
		if m, ok = parseNonNegDigits(parts[1]); !ok {
			return 0, false
		}
	} else {
		if m, ok = parseNonNegDigits(parts[0]); !ok {
			return 0, false
		}
	}
	secStr, fracStr, hasFrac := strings.Cut(secPart, ".")
	sec, ok := parseNonNegDigits(secStr)
	if !ok {
		return 0, false
	}
	var ms int64
	if hasFrac {
		if fracStr == "" {
			return 0, false
		}
		for i := range len(fracStr) {
			if fracStr[i] < '0' || fracStr[i] > '9' {
				return 0, false
			}
		}
		for len(fracStr) < 3 {
			fracStr += "0"
		}
		if len(fracStr) > 3 {
			fracStr = fracStr[:3]
		}
		ms, ok = parseNonNegDigits(fracStr)
		if !ok {
			return 0, false
		}
	}
	if h > math.MaxInt64/int64(time.Hour) || m > math.MaxInt64/int64(time.Minute) || sec > math.MaxInt64/int64(time.Second) {
		return 0, false
	}
	total := h * int64(time.Hour)
	minNS := m * int64(time.Minute)
	if total > math.MaxInt64-minNS {
		return 0, false
	}
	total += minNS
	secNS := sec * int64(time.Second)
	if total > math.MaxInt64-secNS {
		return 0, false
	}
	total += secNS
	msNS := ms * int64(time.Millisecond)
	if total > math.MaxInt64-msNS {
		return 0, false
	}
	return time.Duration(total + msNS), true
}

func cleanVTTLine(line string) string {
	s := vttTagRe.ReplaceAllString(line, "")
	s = strings.ReplaceAll(s, "&amp;", "&")
	s = strings.ReplaceAll(s, "&lt;", "<")
	s = strings.ReplaceAll(s, "&gt;", ">")
	s = strings.ReplaceAll(s, "&nbsp;", " ")
	s = strings.ReplaceAll(s, "&lrm;", "")
	s = strings.ReplaceAll(s, "&rlm;", "")
	return strings.TrimSpace(s)
}
