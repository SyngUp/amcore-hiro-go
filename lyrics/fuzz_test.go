package lyrics

import (
	"math"
	"strings"
	"testing"
	"time"
)

func FuzzParseTimestamp(f *testing.F) {
	for _, s := range []string{
		"", "0", "1.5", "1.5s", "1500ms", "2m", "1h",
		"01:02.25", "01:02:03.456", "00:00:00.000000001",
		"-1s", "999999999999999999s", "999999999999h", "00:999999999999:00",
		"9999999999999999999999999999ms", "1:2:3:4", ".", ".5", "1.",
	} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		d, err := ParseTimestamp(raw)
		if err != nil {
			return
		}
		if d < 0 {
			t.Fatalf("ParseTimestamp(%q) returned negative duration %v", raw, d)
		}
		lrc := FormatLRCTime(d)
		if !strings.Contains(lrc, ":") || !strings.Contains(lrc, ".") {
			t.Fatalf("FormatLRCTime(%v) = %q malformed", d, lrc)
		}
		// Parsing the formatted LRC timestamp back must always succeed and stay <= d (truncated to centiseconds).
		rt, err := ParseTimestamp(lrc)
		if err != nil {
			t.Fatalf("ParseTimestamp(FormatLRCTime(%v)=%q) failed: %v", d, lrc, err)
		}
		if rt < 0 || rt > d || d-rt >= 10*time.Millisecond {
			t.Fatalf("LRC timestamp roundtrip out of 10ms truncation bound: orig=%v lrc=%q rt=%v", d, lrc, rt)
		}
	})
}

func FuzzParseTTMLAndLRC(f *testing.F) {
	f.Add("")
	f.Add("Plain text line 1\nPlain text line 2")
	f.Add("[00:01.00]<00:01.00>Hello <00:01.50>world<00:02.00>\n[00:03.00][00:10.00]Chorus line\n")
	f.Add(`<?xml version="1.0" encoding="UTF-8"?>
<tt xmlns="http://www.w3.org/ns/ttml" xmlns:ttm="http://www.w3.org/ns/ttml#metadata" xmlns:itunes="http://music.apple.com/lyric-ttml-internal" itunes:timing="Word" xml:lang="ja">
  <head>
    <metadata>
      <ttm:agent type="person" xml:id="v1"/>
      <ttm:agent type="person" xml:id="v2"/>
      <ttm:agent type="group" xml:id="v1000"/>
      <iTunesMetadata xmlns="http://music.apple.com/lyric-ttml-internal">
        <songwriters><songwriter>Composer A</songwriter></songwriters>
        <translations>
          <translation type="subtitle" xml:lang="zh-Hans"><text for="L1">你好世界</text></translation>
          <translation type="replacement" xml:lang="zh-Hans"><text for="L1">世界你好</text></translation>
        </translations>
        <transliterations>
          <transliteration xml:lang="ja-Latn"><text for="L1"><span begin="1.0s" end="2.0s">konnichiwa</span></text></transliteration>
        </transliterations>
      </iTunesMetadata>
    </metadata>
  </head>
  <body>
    <div begin="1.0s" end="5.0s">
      <p begin="1.0s" end="3.0s" ttm:agent="v1" itunes:key="L1">
        <span begin="1.0s" end="1.8s">こんにちは</span> <span begin="1.8s" end="2.5s">世界</span>
        <span ttm:role="x-bg">(<span begin="2.0s" end="2.8s">yeah</span>)</span>
        <span ttm:role="x-translation">hello world</span>
      </p>
      <p begin="3.0s" end="4.5s" ttm:agent="v2" itunes:key="L2">
        <span ttm:role="x-bg">(oh oh)</span>
      </p>
    </div>
  </body>
</tt>`)
	f.Add(`<tt itunes:timing="None"><body><div><p>Untimed line</p></div></body></tt>`)
	f.Add(`<tt><body><div><p begin="0s" end="6000000000s">ab</p></div></body></tt>`)
	f.Add(strings.Repeat("<span>", 200) + "deep" + strings.Repeat("</span>", 200))

	f.Fuzz(func(t *testing.T, raw string) {
		sidecar := TTMLSidecar(raw)
		if sidecar != "" && sidecar != raw {
			t.Fatalf("TTMLSidecar mutated input")
		}

		doc, err := ParseTTML(raw)
		if err != nil {
			if sidecar != "" {
				t.Fatalf("TTMLSidecar returned non-empty but ParseTTML failed: %v", err)
			}
			// Also exercise LRC / playback parsing on non-TTML or malformed XML strings.
			if lines := parseLRC(raw); len(lines) > 0 {
				checkResolvedLines(t, lines)
			}
			_, _ = parsePlayback(raw, "zh", true)
			return
		}

		if sidecar != "" {
			if doc.Timing == TimingNone || !hasAnyTimedLine(doc.Lines) {
				t.Fatalf("TTMLSidecar accepted untimed document: timing=%q", doc.Timing)
			}
		}

		for _, opts := range []LRCOptions{
			{},
			{WordTiming: true, Translation: true, Pronunciation: true, ApplyReplacements: true, Language: "zh", ScriptLanguage: "ja"},
		} {
			lrc, lerr := FormatLRC(doc, opts)
			if lerr == nil && lrc != "" && !doc.PlainText && doc.Timing != TimingNone {
				parsed := parseLRC(lrc)
				checkResolvedLines(t, parsed)
			}
		}

		for _, lang := range []string{"", "zh", "en"} {
			resolved := ResolveLines(doc, lang)
			checkResolvedLines(t, resolved)
			_ = DetectLanguage(resolved)
			_ = IsStill(resolved)
			for _, probe := range []time.Duration{-1, 0, time.Second, time.Hour} {
				idx := IndexAt(resolved, probe)
				if idx < -1 || idx >= len(resolved) {
					t.Fatalf("IndexAt(%v) = %d out of [-1, %d)", probe, idx, len(resolved))
				}
				if idx >= 0 && resolved[idx].At > probe {
					t.Fatalf("IndexAt(%v) = %d has At=%v > probe", probe, idx, resolved[idx].At)
				}
				if idx+1 < len(resolved) && resolved[idx+1].At <= probe {
					t.Fatalf("IndexAt(%v) = %d missed later line at %v", probe, idx, resolved[idx+1].At)
				}
			}
		}

		_, _ = parsePlayback(raw, "zh", true)
		_, _ = parsePlayback(raw, "en", false)
	})
}

func checkResolvedLines(t *testing.T, lines []ResolvedLine) {
	t.Helper()
	for i, l := range lines {
		if l.At < 0 {
			t.Fatalf("line[%d] negative At=%v", i, l.At)
		}
		if l.End != 0 && l.End < l.At {
			t.Fatalf("line[%d] End=%v < At=%v", i, l.End, l.At)
		}
		if i > 0 && l.At < lines[i-1].At {
			t.Fatalf("lines not sorted: [%d].At=%v < [%d].At=%v", i, l.At, i-1, lines[i-1].At)
		}
		for j, w := range l.Words {
			if w.Start < 0 || (w.End != 0 && w.End < w.Start) {
				t.Fatalf("line[%d].Words[%d] invalid interval [%v, %v]", i, j, w.Start, w.End)
			}
			if !l.Sung {
				if w.Start < l.At || w.End < w.Start || (l.End > 0 && w.End > l.End) {
					t.Fatalf("line[%d].Words[%d] spread interval [%v, %v] outside [%v, %v]", i, j, w.Start, w.End, l.At, l.End)
				}
				if j > 0 && w.Start < l.Words[j-1].End {
					t.Fatalf("line[%d].Words[%d] overlaps previous word: %v < %v", i, j, w.Start, l.Words[j-1].End)
				}
			}
		}
		for j, w := range l.Pronounced {
			if w.Start < 0 || (w.End != 0 && w.End < w.Start) {
				t.Fatalf("line[%d].Pronounced[%d] invalid interval [%v, %v]", i, j, w.Start, w.End)
			}
		}
		for j, w := range l.Behind {
			if w.Start < 0 || (w.End != 0 && w.End < w.Start) {
				t.Fatalf("line[%d].Behind[%d] invalid interval [%v, %v]", i, j, w.Start, w.End)
			}
		}
	}
}

func TestRegressionTimestampOverflow(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"999999999999999999s",
		"00:999999999999:00",
		"999999999999h",
		".",
	} {
		if d, err := ParseTimestamp(raw); err == nil {
			t.Errorf("ParseTimestamp(%q) = %v, want overflow/syntax error", raw, d)
		}
	}
}

func TestRegressionReversedSpanInterval(t *testing.T) {
	t.Parallel()
	raw := `<tt><body><div><p>0<span begin="7" end="1">hi</span></p></div></body></tt>`
	doc, err := ParseTTML(raw)
	if err != nil {
		t.Fatalf("ParseTTML: %v", err)
	}
	lines := ResolveLines(doc, "")
	checkResolvedLines(t, lines)
}

func TestRegressionSpreadWordsOverflow(t *testing.T) {
	t.Parallel()
	const end6G = 6_000_000_000 * time.Second

	words := SpreadWords("ab", 0, end6G)
	if len(words) != 1 {
		t.Fatalf("SpreadWords(\"ab\") len = %d, want 1", len(words))
	}
	wantEnd := 5_100_000_000 * time.Second
	if words[0].Start != 0 || words[0].End != wantEnd {
		t.Fatalf("SpreadWords(\"ab\", 0, 6e9s) = [%v, %v], want [0, %v]", words[0].Start, words[0].End, wantEnd)
	}

	multi := SpreadWords("ab cd 你好", 0, time.Duration(math.MaxInt64))
	if len(multi) != 4 {
		t.Fatalf("SpreadWords multi len = %d, want 4", len(multi))
	}
	for i, w := range multi {
		if w.Start < 0 || w.End <= w.Start || w.End > time.Duration(math.MaxInt64) {
			t.Fatalf("multi[%d] invalid interval [%v, %v]", i, w.Start, w.End)
		}
		if i > 0 && w.Start != multi[i-1].End {
			t.Fatalf("multi[%d] non-contiguous: %v != %v", i, w.Start, multi[i-1].End)
		}
	}

	raw := `<tt><body><div><p begin="0s" end="6000000000s">ab</p></div></body></tt>`
	doc, err := ParseTTML(raw)
	if err != nil {
		t.Fatalf("ParseTTML: %v", err)
	}
	lines := ResolveLines(doc, "")
	if len(lines) != 1 || len(lines[0].Words) != 1 {
		t.Fatalf("ResolveLines = %+v", lines)
	}
	checkResolvedLines(t, lines)
	if lines[0].Words[0].End != wantEnd {
		t.Fatalf("resolved word End = %v, want %v", lines[0].Words[0].End, wantEnd)
	}
}
