// Package subtitles provides pure-Go Apple Music MV subtitle and closed-caption
// parsing, CEA-608/WebVTT decoding, MP4 extraction, and SRT/WebVTT formatting.
package subtitles

import (
	"fmt"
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
			c.End = c.Start + 2*time.Second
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
			if last.Text == c.Text && c.Start <= last.End+50*time.Millisecond {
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

// ParseWebVTT parses a WebVTT document (including HLS segmented WebVTT files
// with X-TIMESTAMP-MAP headers) into normalized Cues.
func ParseWebVTT(body string) []Cue {
	body = strings.TrimPrefix(body, "\uFEFF")
	body = strings.ReplaceAll(body, "\r\n", "\n")
	body = strings.ReplaceAll(body, "\r", "\n")
	lines := strings.Split(body, "\n")

	var cues []Cue
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" || strings.HasPrefix(line, "WEBVTT") || strings.HasPrefix(line, "X-TIMESTAMP-MAP") {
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
		if len(textLines) > 0 {
			cues = append(cues, Cue{
				Start: start,
				End:   end,
				Text:  strings.Join(textLines, "\n"),
			})
		}
	}
	return NormalizeCues(cues)
}

// MergeWebVTTSegments parses and deduplicates cues across ordered HLS WebVTT segments.
func MergeWebVTTSegments(segments []string) []Cue {
	var all []Cue
	for _, seg := range segments {
		all = append(all, ParseWebVTT(seg)...)
	}
	return NormalizeCues(all)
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
	var h, m int
	var err error
	secPart := parts[len(parts)-1]
	if len(parts) == 3 {
		h, err = strconv.Atoi(parts[0])
		if err != nil {
			return 0, false
		}
		m, err = strconv.Atoi(parts[1])
		if err != nil {
			return 0, false
		}
	} else {
		m, err = strconv.Atoi(parts[0])
		if err != nil {
			return 0, false
		}
	}
	secStr, fracStr, hasFrac := strings.Cut(secPart, ".")
	sec, err := strconv.Atoi(secStr)
	if err != nil {
		return 0, false
	}
	var ms int
	if hasFrac {
		for len(fracStr) < 3 {
			fracStr += "0"
		}
		if len(fracStr) > 3 {
			fracStr = fracStr[:3]
		}
		ms, err = strconv.Atoi(fracStr)
		if err != nil {
			return 0, false
		}
	}
	d := time.Duration(h)*time.Hour + time.Duration(m)*time.Minute + time.Duration(sec)*time.Second + time.Duration(ms)*time.Millisecond
	return d, true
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
