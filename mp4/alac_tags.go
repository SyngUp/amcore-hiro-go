package mp4

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	// ALACBrokenTagKey is the iTunes freeform atom name
	// (----:com.apple.iTunes:AlacBroken) shared across am-hook, Hiro, and AMDL
	// when recording upstream Apple Music ALAC escape-frame damage diagnostics.
	ALACBrokenTagKey = "AlacBroken"

	// ALACRepairedTagKey is the iTunes freeform atom name
	// (----:com.apple.iTunes:AlacRepaired) written when upstream ALAC escape
	// frames were verified and restored losslessly via v2 challenge-response.
	ALACRepairedTagKey = "AlacRepaired"

	// maxALACTagFrames matches the cross-tool 50-frame cap (am-hook / Hiro / AMDL)
	// before appending ",…" to bad= and frames= tag fields.
	maxALACTagFrames = 50

	alacTagTimeLayout = "2006-01-02T15:04:05Z"
)

// ALACBrokenFrame describes one 0-based damaged frame entry in an AlacBroken
// tag's bad= field (for example "#124@11.517:noEnd").
type ALACBrokenFrame struct {
	// Pkt0 is the 0-based MP4 packet index.
	Pkt0 int
	// Seconds is the optional frame-start timestamp in seconds after "@".
	Seconds float64
	// HasSeconds reports whether a timestamp was present or should be emitted.
	HasSeconds bool
	// Verdict classifies the tail defect ("noEnd", "hidden", or "oversize").
	Verdict ALACFrameVerdict
}

// ALACBrokenTag represents a structured AlacBroken / ALACBROKEN diagnostic tag
// value (semicolon-delimited key=value pairs compatible with am-hook, Hiro, and
// AMDL).
type ALACBrokenTag struct {
	Result       string
	NoEnd        int
	Hidden       int
	Oversize     int
	TotalFrames  int
	EscapeFrames int
	BitDepth     int
	SampleRate   int
	// BadFrames holds the 0-based damaged frame entries from bad=.
	BadFrames []ALACBrokenFrame
	// BadPkt0s mirrors the 0-based packet indices parsed from bad=.
	BadPkt0s []int
	// Truncated reports whether bad= ended with an ellipsis ("…" or "...").
	Truncated bool
	// PackagedAt is the UTC RFC 3339 creation timestamp string from packaged=.
	PackagedAt string
	// Packager is the packager software string from packager=.
	Packager string
	// EndTagRepair is the raw endTagRepair= value (e.g. "on", "off", "conceal").
	EndTagRepair string
	// Concealed reports whether concealment is active via any recognized encoding:
	// conceal=on|true|1, concealed=on|true|1, or endTagRepair=conceal.
	Concealed bool
	// CheckedAt is the UTC timestamp parsed from checked= when valid.
	CheckedAt time.Time
	// CheckedRaw preserves the raw checked= string.
	CheckedRaw string
	// By is the tool identifier from by= (e.g. "amdl", "hiro", "am-hook").
	By string
}

// String formats t as a canonical semicolon-delimited AlacBroken tag value,
// returning "" for an empty/clean tag.
func (t ALACBrokenTag) String() string {
	if t.Result == "" && t.NoEnd <= 0 && t.Hidden <= 0 && t.Oversize <= 0 &&
		len(t.BadFrames) == 0 && len(t.BadPkt0s) == 0 && !t.Concealed && t.EndTagRepair == "" {
		return ""
	}
	fields := make([]string, 0, 14)
	add := func(k, v string) {
		if v != "" {
			fields = append(fields, k+"="+v)
		}
	}
	res := sanitizeALACTagValue(t.Result)
	if res == "" {
		res = "damaged"
	}
	add("result", res)
	add("noEnd", strconv.Itoa(max(0, t.NoEnd)))
	add("hidden", strconv.Itoa(max(0, t.Hidden)))
	add("oversize", strconv.Itoa(max(0, t.Oversize)))
	if t.TotalFrames > 0 {
		add("frames", strconv.Itoa(t.TotalFrames))
	}
	if t.EscapeFrames > 0 {
		add("escapes", strconv.Itoa(t.EscapeFrames))
	}
	if t.BitDepth > 0 && t.SampleRate > 0 {
		add("format", fmt.Sprintf("%d/%d", t.BitDepth, t.SampleRate))
	}
	add("bad", formatALACBrokenBad(t.BadFrames, t.BadPkt0s, t.Truncated))
	add("packaged", sanitizeALACTagValue(t.PackagedAt))
	add("packager", sanitizeALACTagValue(t.Packager))
	endTagRepair := sanitizeALACTagValue(t.EndTagRepair)
	add("endTagRepair", endTagRepair)
	if t.Concealed && !strings.EqualFold(endTagRepair, "conceal") {
		add("conceal", "on")
	}
	if !t.CheckedAt.IsZero() {
		add("checked", t.CheckedAt.UTC().Format(alacTagTimeLayout))
	} else if raw := sanitizeALACTagValue(t.CheckedRaw); raw != "" {
		add("checked", raw)
	}
	add("by", sanitizeALACTagValue(t.By))
	return strings.Join(fields, "; ")
}

func formatALACBrokenBad(frames []ALACBrokenFrame, pkt0s []int, truncated bool) string {
	var parts []string
	var totalListed int
	if len(frames) > 0 {
		totalListed = len(frames)
		limit := min(len(frames), maxALACTagFrames)
		parts = make([]string, 0, limit)
		for _, f := range frames[:limit] {
			if f.Pkt0 < 0 {
				continue
			}
			verdict := sanitizeALACTagValue(string(f.Verdict))
			switch {
			case f.HasSeconds && verdict != "":
				parts = append(parts, fmt.Sprintf("#%d@%.3f:%s", f.Pkt0, f.Seconds, verdict))
			case f.HasSeconds:
				parts = append(parts, fmt.Sprintf("#%d@%.3f", f.Pkt0, f.Seconds))
			case verdict != "":
				parts = append(parts, fmt.Sprintf("#%d:%s", f.Pkt0, verdict))
			default:
				parts = append(parts, fmt.Sprintf("#%d", f.Pkt0))
			}
		}
	} else if len(pkt0s) > 0 {
		totalListed = len(pkt0s)
		limit := min(len(pkt0s), maxALACTagFrames)
		parts = make([]string, 0, limit)
		for _, p := range pkt0s[:limit] {
			if p < 0 {
				continue
			}
			parts = append(parts, fmt.Sprintf("#%d", p))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	out := strings.Join(parts, ",")
	if truncated || totalListed > len(parts) {
		out += ",…"
	}
	return out
}

// FormatALACBrokenTag formats an am-hook/Hiro/AMDL-compatible semicolon-delimited
// AlacBroken diagnostic string for report, returning "" for clean reports.
//
// Frame numbers in the bad= field are 0-based (converting 1-based report
// indices), with frame-start timestamps in seconds to 3 decimal places when
// report.SampleRate > 0.
func FormatALACBrokenTag(report ALACRepairReport, tool string, checkedAt time.Time) string {
	if report.PatchedPackets <= 0 && report.DamagedEscapeFrames <= 0 {
		return ""
	}
	hidden := max(0, report.InvisibleDamagedFrames)
	oversize := max(0, report.OversizeFrames)
	totalAffected := max(report.PatchedPackets, report.DamagedEscapeFrames)
	if len(report.DamagedFrames) > totalAffected {
		totalAffected = len(report.DamagedFrames)
	}
	noEnd := max(0, totalAffected-hidden-oversize)

	spf := int64(report.SamplesPerFrame)
	if spf <= 0 {
		spf = 4096
	}

	frames := report.DamagedFrames
	if len(frames) == 0 && len(report.DamagedFrameIndices) > 0 {
		fallbackVerdict := ALACVerdictNoEnd
		if report.DamagedEscapeFrames > 0 && report.InvisibleDamagedFrames == report.DamagedEscapeFrames {
			fallbackVerdict = ALACVerdictHidden
		}
		frames = make([]ALACDamagedFrame, 0, len(report.DamagedFrameIndices))
		for _, idx := range report.DamagedFrameIndices {
			frames = append(frames, ALACDamagedFrame{Index: idx, Verdict: fallbackVerdict})
		}
	}
	limit := min(len(frames), maxALACTagFrames)
	badFrames := make([]ALACBrokenFrame, 0, limit)
	for _, f := range frames[:limit] {
		if f.Index <= 0 {
			continue
		}
		frame0 := f.Index - 1
		verdict := f.Verdict
		if verdict == "" {
			verdict = ALACVerdictNoEnd
		}
		bf := ALACBrokenFrame{
			Pkt0:    frame0,
			Verdict: verdict,
		}
		if report.SampleRate > 0 {
			bf.Seconds = float64(int64(frame0)*spf) / float64(report.SampleRate)
			bf.HasSeconds = true
		}
		badFrames = append(badFrames, bf)
	}

	var packaged string
	if !report.PackagedAt.IsZero() {
		packaged = report.PackagedAt.UTC().Format(alacTagTimeLayout)
	}
	endTagRepair := "off"
	if report.PatchedPackets > 0 {
		endTagRepair = "on"
	}

	tag := ALACBrokenTag{
		Result:       "damaged",
		NoEnd:        noEnd,
		Hidden:       hidden,
		Oversize:     oversize,
		TotalFrames:  report.TotalPackets,
		EscapeFrames: report.EscapeFrames,
		BitDepth:     report.BitDepth,
		SampleRate:   report.SampleRate,
		BadFrames:    badFrames,
		Truncated:    len(badFrames) > 0 && totalAffected > len(badFrames),
		PackagedAt:   packaged,
		Packager:     report.Packager,
		EndTagRepair: endTagRepair,
		Concealed:    report.ConcealedEscapeFrames > 0,
		CheckedAt:    checkedAt,
		By:           tool,
	}
	return tag.String()
}

// ParseALACBrokenTag parses a semicolon-delimited AlacBroken / ALACBROKEN tag
// value. It recognizes all concealment encodings across tools:
// conceal=on|true|1, concealed=on|true|1, and endTagRepair=conceal.
func ParseALACBrokenTag(raw string) (ALACBrokenTag, bool) {
	if strings.TrimSpace(raw) == "" {
		return ALACBrokenTag{}, false
	}
	var (
		tag        ALACBrokenTag
		recognized bool
	)
	for _, part := range strings.Split(raw, ";") {
		kv := strings.TrimSpace(part)
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch strings.ToLower(k) {
		case "result":
			tag.Result = v
			if strings.EqualFold(v, "damaged") {
				recognized = true
			}
		case "noend":
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				tag.NoEnd = n
				recognized = true
			}
		case "hidden":
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				tag.Hidden = n
				recognized = true
			}
		case "oversize":
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				tag.Oversize = n
				recognized = true
			}
		case "frames":
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				tag.TotalFrames = n
			}
		case "escapes":
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				tag.EscapeFrames = n
				recognized = true
			}
		case "format":
			if bdStr, srStr, ok := strings.Cut(v, "/"); ok {
				bd, err1 := strconv.Atoi(strings.TrimSpace(bdStr))
				sr, err2 := strconv.Atoi(strings.TrimSpace(srStr))
				if err1 == nil && err2 == nil && bd > 0 && sr > 0 {
					tag.BitDepth = bd
					tag.SampleRate = sr
					recognized = true
				}
			}
		case "bad":
			recognized = true
			for _, tok := range strings.Split(v, ",") {
				tok = strings.TrimSpace(tok)
				if tok == "" {
					continue
				}
				if tok == "…" || tok == "..." || strings.HasSuffix(tok, "…") || strings.HasSuffix(tok, "...") {
					tag.Truncated = true
					continue
				}
				if bf, ok := parseALACBrokenFrameToken(tok); ok {
					tag.BadFrames = append(tag.BadFrames, bf)
					tag.BadPkt0s = append(tag.BadPkt0s, bf.Pkt0)
				}
			}
		case "packaged":
			tag.PackagedAt = v
			if v != "" {
				recognized = true
			}
		case "packager":
			tag.Packager = v
			if v != "" {
				recognized = true
			}
		case "endtagrepair":
			tag.EndTagRepair = v
			recognized = true
			if strings.EqualFold(v, "conceal") {
				tag.Concealed = true
			}
		case "conceal", "concealed":
			recognized = true
			if isALACTagTruthy(v) {
				tag.Concealed = true
			}
		case "checked":
			tag.CheckedRaw = v
			if v != "" {
				recognized = true
				if ts, err := parseALACTagTime(v); err == nil {
					tag.CheckedAt = ts
				}
			}
		case "by":
			tag.By = v
		}
	}
	if !recognized || strings.EqualFold(tag.Result, "repaired") {
		return ALACBrokenTag{}, false
	}
	return tag, true
}

func parseALACBrokenFrameToken(tok string) (ALACBrokenFrame, bool) {
	if !strings.HasPrefix(tok, "#") {
		return ALACBrokenFrame{}, false
	}
	rest := tok[1:]
	var verdict ALACFrameVerdict
	if before, after, hasColon := strings.Cut(rest, ":"); hasColon {
		rest = before
		verdict = ALACFrameVerdict(strings.TrimSpace(after))
	}
	var (
		secs    float64
		hasSecs bool
	)
	if before, after, hasAt := strings.Cut(rest, "@"); hasAt {
		rest = before
		secStr := strings.TrimSuffix(strings.TrimSpace(after), "s")
		if f, err := strconv.ParseFloat(secStr, 64); err == nil && f >= 0 {
			secs = f
			hasSecs = true
		}
	}
	idx, err := strconv.Atoi(strings.TrimSpace(rest))
	if err != nil || idx < 0 {
		return ALACBrokenFrame{}, false
	}
	return ALACBrokenFrame{
		Pkt0:       idx,
		Seconds:    secs,
		HasSeconds: hasSecs,
		Verdict:    verdict,
	}, true
}

// ALACRepairedFrame describes one 0-based repaired frame entry in an AlacRepaired
// tag's frames= field (for example "#246@22.848").
type ALACRepairedFrame struct {
	// Pkt0 is the 0-based MP4 packet index.
	Pkt0 int
	// Seconds is the optional frame-start timestamp in seconds after "@".
	Seconds float64
	// HasSeconds reports whether a timestamp was present or should be emitted.
	HasSeconds bool
}

// ALACRepairedTag represents a structured AlacRepaired / ALACREPAIRED
// diagnostic tag value written after verified lossless v2 repair.
type ALACRepairedTag struct {
	Result   string
	Repaired int
	// Frames holds the 0-based repaired frame entries from frames=.
	Frames []ALACRepairedFrame
	// Frames0 mirrors the 0-based packet indices parsed from frames=.
	Frames0 []int
	// Truncated reports whether frames= ended with an ellipsis ("…" or "...").
	Truncated bool
	// Verified is the verification method (typically "proof_sha256").
	Verified string
	// Via is the normalized host of the remote v2 repair service, when known.
	Via string
	// At is the UTC repair timestamp parsed from at= when valid.
	At time.Time
	// AtRaw preserves the raw at= string.
	AtRaw string
	// By is the tool identifier from by= (e.g. "amdl").
	By string
}

// String formats t as a canonical semicolon-delimited AlacRepaired tag value,
// returning "" for an empty tag.
func (t ALACRepairedTag) String() string {
	if t.Result == "" && t.Repaired <= 0 && len(t.Frames) == 0 && len(t.Frames0) == 0 &&
		t.Verified == "" && t.Via == "" {
		return ""
	}
	fields := make([]string, 0, 7)
	add := func(k, v string) {
		if v != "" {
			fields = append(fields, k+"="+v)
		}
	}
	res := sanitizeALACTagValue(t.Result)
	if res == "" {
		res = "repaired"
	}
	add("result", res)
	n := t.Repaired
	if n <= 0 {
		n = max(len(t.Frames), len(t.Frames0))
	}
	if n > 0 {
		add("repaired", strconv.Itoa(n))
	}
	add("frames", formatALACRepairedFrames(t.Frames, t.Frames0, n, t.Truncated))
	verified := sanitizeALACTagValue(t.Verified)
	if verified == "" {
		verified = "proof_sha256"
	}
	add("verified", verified)
	add("via", sanitizeALACTagValue(t.Via))
	if !t.At.IsZero() {
		add("at", t.At.UTC().Format(alacTagTimeLayout))
	} else if raw := sanitizeALACTagValue(t.AtRaw); raw != "" {
		add("at", raw)
	}
	add("by", sanitizeALACTagValue(t.By))
	return strings.Join(fields, "; ")
}

func formatALACRepairedFrames(frames []ALACRepairedFrame, frames0 []int, totalRepaired int, truncated bool) string {
	var parts []string
	var listed int
	if len(frames) > 0 {
		listed = len(frames)
		limit := min(len(frames), maxALACTagFrames)
		parts = make([]string, 0, limit)
		for _, f := range frames[:limit] {
			if f.Pkt0 < 0 {
				continue
			}
			if f.HasSeconds {
				parts = append(parts, fmt.Sprintf("#%d@%.3f", f.Pkt0, f.Seconds))
			} else {
				parts = append(parts, fmt.Sprintf("#%d", f.Pkt0))
			}
		}
	} else if len(frames0) > 0 {
		listed = len(frames0)
		limit := min(len(frames0), maxALACTagFrames)
		parts = make([]string, 0, limit)
		for _, p := range frames0[:limit] {
			if p < 0 {
				continue
			}
			parts = append(parts, fmt.Sprintf("#%d", p))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	out := strings.Join(parts, ",")
	if truncated || listed > len(parts) || totalRepaired > len(parts) {
		out += ",…"
	}
	return out
}

// FormatALACRepairedTag formats a canonical vendor-neutral AlacRepaired tag
// value for 0-based repaired packet indices frames0. Returns "" when frames0
// has no non-negative packet indices.
func FormatALACRepairedTag(frames0 []int, samplesPerFrame uint32, sampleRate int, via, tool string, repairedAt time.Time) string {
	valid := make([]int, 0, len(frames0))
	for _, p := range frames0 {
		if p >= 0 {
			valid = append(valid, p)
		}
	}
	if len(valid) == 0 {
		return ""
	}
	spf := int64(samplesPerFrame)
	if spf <= 0 {
		spf = 4096
	}
	limit := min(len(valid), maxALACTagFrames)
	frames := make([]ALACRepairedFrame, 0, limit)
	for _, frame0 := range valid[:limit] {
		rf := ALACRepairedFrame{Pkt0: frame0}
		if sampleRate > 0 {
			rf.Seconds = float64(int64(frame0)*spf) / float64(sampleRate)
			rf.HasSeconds = true
		}
		frames = append(frames, rf)
	}
	tag := ALACRepairedTag{
		Result:    "repaired",
		Repaired:  len(valid),
		Frames:    frames,
		Truncated: len(valid) > len(frames),
		Verified:  "proof_sha256",
		Via:       via,
		At:        repairedAt,
		By:        tool,
	}
	return tag.String()
}

// ParseALACRepairedTag parses a semicolon-delimited AlacRepaired / ALACREPAIRED
// tag value.
func ParseALACRepairedTag(raw string) (ALACRepairedTag, bool) {
	if strings.TrimSpace(raw) == "" {
		return ALACRepairedTag{}, false
	}
	var (
		tag        ALACRepairedTag
		recognized bool
	)
	for _, part := range strings.Split(raw, ";") {
		kv := strings.TrimSpace(part)
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch strings.ToLower(k) {
		case "result":
			tag.Result = v
			if strings.EqualFold(v, "repaired") {
				recognized = true
			}
		case "repaired":
			numPart := v
			if before, _, hasSlash := strings.Cut(numPart, "/"); hasSlash {
				numPart = before
			}
			if n, err := strconv.Atoi(strings.TrimSpace(numPart)); err == nil && n >= 0 {
				tag.Repaired = n
				recognized = true
			}
		case "frames":
			for _, tok := range strings.Split(v, ",") {
				tok = strings.TrimSpace(tok)
				if tok == "" {
					continue
				}
				if tok == "…" || tok == "..." || strings.HasSuffix(tok, "…") || strings.HasSuffix(tok, "...") {
					tag.Truncated = true
					recognized = true
					continue
				}
				if rf, ok := parseALACRepairedFrameToken(tok); ok {
					tag.Frames = append(tag.Frames, rf)
					tag.Frames0 = append(tag.Frames0, rf.Pkt0)
					recognized = true
				}
			}
		case "verified":
			tag.Verified = v
			if v != "" {
				recognized = true
			}
		case "via":
			tag.Via = v
			if v != "" {
				recognized = true
			}
		case "at":
			tag.AtRaw = v
			if v != "" {
				recognized = true
				if ts, err := parseALACTagTime(v); err == nil {
					tag.At = ts
				}
			}
		case "by":
			tag.By = v
		}
	}
	if !recognized || strings.EqualFold(tag.Result, "damaged") {
		return ALACRepairedTag{}, false
	}
	return tag, true
}

func parseALACRepairedFrameToken(tok string) (ALACRepairedFrame, bool) {
	if !strings.HasPrefix(tok, "#") {
		return ALACRepairedFrame{}, false
	}
	rest := tok[1:]
	var (
		secs    float64
		hasSecs bool
	)
	if before, after, hasAt := strings.Cut(rest, "@"); hasAt {
		rest = before
		secStr := strings.TrimSuffix(strings.TrimSpace(after), "s")
		if f, err := strconv.ParseFloat(secStr, 64); err == nil && f >= 0 {
			secs = f
			hasSecs = true
		}
	}
	idx, err := strconv.Atoi(strings.TrimSpace(rest))
	if err != nil || idx < 0 {
		return ALACRepairedFrame{}, false
	}
	return ALACRepairedFrame{
		Pkt0:       idx,
		Seconds:    secs,
		HasSeconds: hasSecs,
	}, true
}

func isALACTagTruthy(v string) bool {
	return v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "on")
}

func parseALACTagTime(v string) (time.Time, error) {
	if ts, err := time.Parse(alacTagTimeLayout, v); err == nil {
		return ts.UTC(), nil
	}
	ts, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return time.Time{}, err
	}
	return ts.UTC(), nil
}

func sanitizeALACTagValue(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	r := strings.NewReplacer(";", " ", "=", " ", "\r", " ", "\n", " ")
	return strings.TrimSpace(r.Replace(s))
}
