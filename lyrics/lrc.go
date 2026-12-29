package lyrics

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// FormatLRCTime formats a duration as LRC "MM:SS.cc" with centiseconds truncated
// (matching Apple Music / amdl convention, e.g. 01:02:03.456 -> "62:03.45").
func FormatLRCTime(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	ms := d / time.Millisecond
	seconds := ms / 1000
	mins := seconds / 60
	secs := seconds % 60
	cs := (ms % 1000) / 10
	return left2(mins) + ":" + left2(secs) + "." + left2(cs)
}

func left2(i time.Duration) string {
	if i < 10 {
		return "0" + strconv.FormatInt(int64(i), 10)
	}
	return strconv.FormatInt(int64(i), 10)
}

// ToLRC parses a raw TTML or plain-text lyrics document and formats it as LRC
// (or word-level enhanced LRC when opts.WordTiming is true).
func ToLRC(raw string, opts LRCOptions) (string, error) {
	doc, err := ParseTTML(raw)
	if err != nil {
		return "", err
	}
	return FormatLRC(doc, opts)
}

// FormatLRC renders a parsed Document as LRC or enhanced LRC (ELRC).
//
// Plain-text and untimed TTML (itunes:timing="None") documents render as plain
// newline-separated lines without timestamps. For timed documents, any non-empty
// line lacking a begin timestamp returns ErrNoSyncLyrics.
func FormatLRC(doc *Document, opts LRCOptions) (string, error) {
	if doc == nil {
		return "", ErrEmptyDocument
	}
	if doc.PlainText {
		return doc.RawPlainText, nil
	}
	if doc.Timing == TimingNone {
		var plain []string
		for _, l := range doc.Lines {
			text := l.FullText
			if text == "" {
				text = l.Text
			}
			if text != "" {
				plain = append(plain, text)
			}
		}
		return strings.Join(plain, "\n"), nil
	}

	var replacementTrack *LocalizedTrack
	if opts.ApplyReplacements {
		replacementTrack = selectLocalizedTrack(doc.Replacements, opts.Language)
	}
	var translationTrack *LocalizedTrack
	if opts.Translation {
		translationTrack = selectLocalizedTrack(doc.Translations, opts.Language)
	}
	var pronunciationTrack *LocalizedTrack
	if opts.Pronunciation {
		pronunciationTrack = selectLocalizedTrack(doc.Transliterations, opts.ScriptLanguage)
	}

	lines := slices.Clone(doc.Lines)
	slices.SortStableFunc(lines, func(a, b Line) int {
		return cmp.Compare(a.Start, b.Start)
	})

	var out []string
	for _, l := range lines {
		fullText := l.FullText
		segments := l.Segments
		if replacementTrack != nil && l.Key != "" {
			if rep, ok := replacementTrack.Lines[l.Key]; ok && rep.Text != "" {
				fullText = rep.Text
				segments = rep.Segments
			}
		}
		if fullText == "" {
			continue
		}
		if !l.HasBegin {
			return "", ErrNoSyncLyrics
		}
		prefix := "[" + FormatLRCTime(l.Start) + "]"
		out = append(out, prefix+formatSegments(fullText, segments, opts.WordTiming))

		if opts.Translation {
			tr := ""
			if translationTrack != nil && l.Key != "" {
				if entry, ok := translationTrack.Lines[l.Key]; ok {
					tr = entry.Text
				}
			}
			if tr == "" {
				tr = l.InlineTranslation
			}
			if tr != "" && !strings.EqualFold(tr, fullText) {
				out = append(out, prefix+tr)
			}
		}

		if opts.Pronunciation && pronunciationTrack != nil && l.Key != "" {
			if rom, ok := pronunciationTrack.Lines[l.Key]; ok && rom.Text != "" && !strings.EqualFold(rom.Text, fullText) {
				out = append(out, prefix+formatSegments(rom.Text, rom.Segments, opts.WordTiming))
			}
		}
	}

	return strings.Join(out, "\n"), nil
}

func formatSegments(fallbackText string, segments []TextSegment, wordTiming bool) string {
	if !wordTiming || !hasAnyTimedSegment(segments) {
		return fallbackText
	}
	lastTimedIdx := -1
	for i, seg := range segments {
		if seg.HasBegin {
			lastTimedIdx = i
		}
	}
	var head, tail strings.Builder
	var lastStart time.Duration
	var maxEnd time.Duration
	hasStart := false
	hasEnd := false
	for i, seg := range segments {
		if i > lastTimedIdx {
			tail.WriteString(seg.Text)
			continue
		}
		if !seg.HasBegin {
			head.WriteString(seg.Text)
			continue
		}
		// Keep inline ELRC timestamps monotonically non-decreasing even when
		// overlapping background vocals (x-bg) begin earlier than the preceding
		// main-vocal word.
		emittedStart := seg.Start
		if hasStart && emittedStart < lastStart {
			emittedStart = lastStart
		}
		lastStart = emittedStart
		hasStart = true

		head.WriteByte('<')
		head.WriteString(FormatLRCTime(emittedStart))
		head.WriteByte('>')
		head.WriteString(seg.Text)
		if seg.HasEnd {
			end := max(seg.End, emittedStart)
			if !hasEnd || end > maxEnd {
				maxEnd = end
				hasEnd = true
			}
		}
	}
	headRaw := head.String()
	tailRaw := tail.String()
	line := collapseSpace(headRaw)
	if hasEnd {
		if hasStart && maxEnd < lastStart {
			maxEnd = lastStart
		}
		line += "<" + FormatLRCTime(maxEnd) + ">"
	}
	if tailClean := collapseSpace(tailRaw); tailClean != "" {
		headEnd, _ := utf8.DecodeLastRuneInString(headRaw)
		tailStart, _ := utf8.DecodeRuneInString(tailRaw)
		if unicode.IsSpace(headEnd) || unicode.IsSpace(tailStart) {
			line += " " + tailClean
		} else {
			line += tailClean
		}
	}
	return line
}

func hasAnyTimedSegment(segments []TextSegment) bool {
	for _, seg := range segments {
		if seg.HasBegin {
			return true
		}
	}
	return false
}

func normalizeBCP47Tag(tag string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(tag)), "_", "-")
}

func isASCIIAlpha4(s string) bool {
	if len(s) != 4 {
		return false
	}
	for i := 0; i < 4; i++ {
		if s[i] < 'a' || s[i] > 'z' {
			return false
		}
	}
	return true
}

// selectLocalizedTrack picks the first track matching langPrefix (case-insensitive
// BCP-47 tag with "_" normalized to "-"), or the first track when langPrefix is
// empty. Matching proceeds in three tiers:
//  1. full tag exact or prefix match (e.g. "zh-hans-cn")
//  2. lang-script match when the second subtag is a 4-letter script (e.g. "zh-hans")
//  3. primary language subtag fallback (e.g. "zh")
//
// When langPrefix is non-empty and no track matches, returns nil.
func selectLocalizedTrack(tracks []LocalizedTrack, langPrefix string) *LocalizedTrack {
	if len(tracks) == 0 {
		return nil
	}
	prefix := normalizeBCP47Tag(langPrefix)
	if prefix == "" {
		return &tracks[0]
	}
	matchPrefix := func(target string) *LocalizedTrack {
		for i := range tracks {
			lang := normalizeBCP47Tag(tracks[i].Lang)
			if lang == target || strings.HasPrefix(lang, target+"-") {
				return &tracks[i]
			}
		}
		return nil
	}
	// 1. Full tag exact/prefix match (e.g. "zh-hans-cn").
	if t := matchPrefix(prefix); t != nil {
		return t
	}
	// 2. lang-script match when the 2nd subtag is 4 ASCII letters (ISO 15924 script).
	parts := strings.Split(prefix, "-")
	if len(parts) >= 3 && parts[0] != "" && isASCIIAlpha4(parts[1]) {
		if t := matchPrefix(parts[0] + "-" + parts[1]); t != nil {
			return t
		}
	}
	// 3. Base primary language fallback (e.g. "zh-Hans-CN" -> "zh").
	if len(parts) >= 2 && parts[0] != "" {
		if t := matchPrefix(parts[0]); t != nil {
			return t
		}
	}
	return nil
}

// FormatLRCTimeRaw parses a raw TTML timestamp string and returns its "MM:SS.cc" LRC form.
func FormatLRCTimeRaw(raw string) (string, error) {
	d, err := ParseTimestamp(raw)
	if err != nil {
		return "", err
	}
	return FormatLRCTime(d), nil
}

// FormatLineStamp returns "[MM:SS.cc]" for d.
func FormatLineStamp(d time.Duration) string {
	return fmt.Sprintf("[%s]", FormatLRCTime(d))
}
