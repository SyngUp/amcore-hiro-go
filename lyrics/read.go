package lyrics

import (
	"cmp"
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// ReadPlayback resolves timed TTML or LRC next to the supplied audio files,
// in order, before calling catalog. Only the catalog may supply plain text:
// a metadata-only or malformed sidecar must not shadow the online lyrics.
// Pass nil paths for online-only playback or a nil catalog for offline use.
func ReadPlayback(ctx context.Context, id string, paths []string, language string, catalog func(context.Context, string) (string, error)) ([]ResolvedLine, error) {
	for _, path := range paths {
		for _, ext := range []string{".ttml", ".lrc"} {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			name := strings.TrimSuffix(path, filepath.Ext(path)) + ext
			if raw := readSidecar(name); raw != "" {
				if lines, _ := parsePlayback(raw, language, false); len(lines) > 0 {
					return lines, nil
				}
			}
		}
	}
	if err := ctx.Err(); err != nil || catalog == nil {
		return nil, err
	}
	raw, err := catalog(ctx, id)
	if err != nil {
		return nil, err
	}
	return parsePlayback(raw, language, true)
}

func parsePlayback(raw, language string, allowPlain bool) ([]ResolvedLine, error) {
	if IsTTML(raw) {
		doc, err := ParseTTML(raw)
		if err != nil {
			return nil, err
		}
		return ResolveLines(doc, language), nil
	}
	if timed := parseLRC(raw); len(timed) > 0 || !allowPlain {
		return timed, nil
	}
	var plain []ResolvedLine
	for row := range strings.SplitSeq(strings.TrimPrefix(raw, "\ufeff"), "\n") {
		if text := strings.TrimSpace(row); text != "" {
			plain = append(plain, ResolvedLine{Text: text})
		}
	}
	return plain, nil
}

func readSidecar(name string) string {
	const limit = 4 << 20
	fi, err := os.Stat(name)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > limit {
		return ""
	}
	f, err := os.Open(name)
	if err != nil {
		return ""
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(raw) > limit {
		return ""
	}
	return string(raw)
}

var wordStamp = regexp.MustCompile(`<\d+:\d+(?:\.\d+)?>`)

func parseLRC(raw string) []ResolvedLine {
	var out []ResolvedLine
	for row := range strings.SplitSeq(strings.TrimPrefix(raw, "\ufeff"), "\n") {
		var times []time.Duration
		for strings.HasPrefix(row, "[") {
			before, after, ok := strings.Cut(row[1:], "]")
			if !ok {
				break
			}
			at, err := ParseTimestamp(before)
			if err != nil || !strings.Contains(before, ":") {
				break
			}
			times, row = append(times, at), after
		}
		if text := strings.TrimSpace(wordStamp.ReplaceAllString(row, "")); text != "" {
			for _, at := range times {
				line := ResolvedLine{At: at, Text: text}
				if len(times) == 1 {
					line.Words = lrcWords(row)
					if len(line.Words) > 0 {
						line.Sung = true
						line.End = line.Words[len(line.Words)-1].End
					}
				}
				out = append(out, line)
			}
		}
	}
	slices.SortStableFunc(out, func(a, b ResolvedLine) int { return cmp.Compare(a.At, b.At) })
	return out
}

// Enhanced LRC from a completed download has a final end marker. Without
// one, keep line sync rather than inventing a duration for the last word.
func lrcWords(row string) []Word {
	marks := wordStamp.FindAllStringIndex(row, -1)
	if len(marks) < 2 || strings.TrimSpace(row[:marks[0][0]]) != "" || strings.TrimSpace(row[marks[len(marks)-1][1]:]) != "" {
		return nil
	}
	var words []Word
	var prev time.Duration
	for i, mark := range marks {
		at, err := ParseTimestamp(row[mark[0]+1 : mark[1]-1])
		if err != nil || at < prev {
			return nil
		}
		if i > 0 {
			text := row[marks[i-1][1]:mark[0]]
			if strings.TrimSpace(text) != "" {
				words = append(words, Word{Text: text, Start: prev, End: at})
			}
		}
		prev = at
	}
	return words
}
