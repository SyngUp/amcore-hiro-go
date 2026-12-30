package mp4

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestALACTagConstants(t *testing.T) {
	t.Parallel()
	if ALACBrokenTagKey != "AlacBroken" {
		t.Fatalf("ALACBrokenTagKey = %q, want AlacBroken", ALACBrokenTagKey)
	}
	if ALACRepairedTagKey != "AlacRepaired" {
		t.Fatalf("ALACRepairedTagKey = %q, want AlacRepaired", ALACRepairedTagKey)
	}
}

func TestFormatAndParseALACBrokenTagParityAndRoundTrip(t *testing.T) {
	t.Parallel()
	checked := time.Date(2026, 12, 15, 20, 55, 0, 0, time.UTC)

	if got := FormatALACBrokenTag(ALACRepairReport{}, "amdl", checked); got != "" {
		t.Fatalf("clean report = %q, want empty", got)
	}
	if got := (ALACBrokenTag{}).String(); got != "" {
		t.Fatalf("zero ALACBrokenTag.String() = %q, want empty", got)
	}

	report := ALACRepairReport{
		PatchedPackets:         2,
		DamagedEscapeFrames:    2,
		InvisibleDamagedFrames: 1,
		DamagedFrameIndices:    []int{125, 659}, // 1-based -> 0-based #124, #658
		DamagedFrames: []ALACDamagedFrame{
			{Index: 125, Verdict: ALACVerdictNoEnd},
			{Index: 659, Verdict: ALACVerdictHidden},
		},
		TotalPackets:    2108,
		EscapeFrames:    25,
		SamplesPerFrame: 4096,
		BitDepth:        16,
		SampleRate:      44100,
		PackagedAt:      time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC),
		Packager:        "Apple;Pack=1.25",
	}

	got := FormatALACBrokenTag(report, "amdl", checked)
	want := "result=damaged; noEnd=1; hidden=1; oversize=0; frames=2108; escapes=25; format=16/44100; bad=#124@11.517:noEnd,#658@61.115:hidden; packaged=2024-01-01T00:00:00Z; packager=Apple Pack 1.25; endTagRepair=on; checked=2026-12-15T20:55:00Z; by=amdl"
	if got != want {
		t.Fatalf("FormatALACBrokenTag =\n  %q\nwant:\n  %q", got, want)
	}

	parsed, ok := ParseALACBrokenTag(got)
	if !ok {
		t.Fatalf("ParseALACBrokenTag failed on %q", got)
	}
	if parsed.Result != "damaged" || parsed.NoEnd != 1 || parsed.Hidden != 1 || parsed.Oversize != 0 ||
		parsed.TotalFrames != 2108 || parsed.EscapeFrames != 25 || parsed.BitDepth != 16 || parsed.SampleRate != 44100 ||
		parsed.PackagedAt != "2024-01-01T00:00:00Z" || parsed.Packager != "Apple Pack 1.25" ||
		parsed.EndTagRepair != "on" || parsed.Concealed || !parsed.CheckedAt.Equal(checked) || parsed.By != "amdl" ||
		parsed.Truncated || !slices.Equal(parsed.BadPkt0s, []int{124, 658}) || len(parsed.BadFrames) != 2 ||
		parsed.BadFrames[0].Verdict != ALACVerdictNoEnd || parsed.BadFrames[1].Verdict != ALACVerdictHidden {
		t.Fatalf("unexpected parsed ALACBrokenTag: %+v", parsed)
	}
	if rt := parsed.String(); rt != want {
		t.Fatalf("parsed.String() roundtrip =\n  %q\nwant:\n  %q", rt, want)
	}

	// Untouched escape damage (PatchedPackets == 0): endTagRepair=off, no conceal=on.
	untouched := report
	untouched.PatchedPackets = 0
	gotUntouched := FormatALACBrokenTag(untouched, "amdl", checked)
	if !strings.Contains(gotUntouched, "endTagRepair=off") || strings.Contains(gotUntouched, "conceal=on") {
		t.Fatalf("untouched tag = %q, want endTagRepair=off without conceal=on", gotUntouched)
	}

	// Truncation ellipsis when totalAffected exceeds 50 frames.
	many := ALACRepairReport{
		PatchedPackets:      60,
		DamagedEscapeFrames: 60,
		SamplesPerFrame:     4096,
		BitDepth:            24,
		SampleRate:          48000,
	}
	for i := 1; i <= maxALACTagFrames; i++ {
		many.DamagedFrameIndices = append(many.DamagedFrameIndices, i)
		many.DamagedFrames = append(many.DamagedFrames, ALACDamagedFrame{Index: i, Verdict: ALACVerdictNoEnd})
	}
	gotMany := FormatALACBrokenTag(many, "amdl", checked)
	if !strings.Contains(gotMany, ",…; endTagRepair=on") {
		t.Fatalf("truncated tag = %q, want ,… ellipsis", gotMany)
	}
	parsedMany, ok := ParseALACBrokenTag(gotMany)
	if !ok || !parsedMany.Truncated || len(parsedMany.BadPkt0s) != maxALACTagFrames {
		t.Fatalf("parsedMany = (%+v, %v), want Truncated=true len=50", parsedMany, ok)
	}

	// Mixed compressed noEnd + escape hidden frames.
	mixed := ALACRepairReport{
		PatchedPackets:         2,
		DamagedEscapeFrames:    1,
		InvisibleDamagedFrames: 1,
		DamagedFrameIndices:    []int{1, 2},
		DamagedFrames: []ALACDamagedFrame{
			{Index: 1, Verdict: ALACVerdictNoEnd},
			{Index: 2, Verdict: ALACVerdictHidden},
		},
		TotalPackets:    2,
		EscapeFrames:    1,
		SamplesPerFrame: 4096,
		BitDepth:        16,
		SampleRate:      48000,
	}
	gotMixed := FormatALACBrokenTag(mixed, "amdl", checked)
	if !strings.Contains(gotMixed, "noEnd=1; hidden=1; oversize=0") || !strings.Contains(gotMixed, "bad=#0@0.000:noEnd,#1@0.085:hidden;") {
		t.Fatalf("mixed tag = %q, want noEnd=1; hidden=1 with both frames", gotMixed)
	}

	// Fallback to DamagedFrameIndices when DamagedFrames is empty and SampleRate == 0.
	fallback := ALACRepairReport{
		PatchedPackets:         1,
		DamagedEscapeFrames:    1,
		InvisibleDamagedFrames: 1,
		DamagedFrameIndices:    []int{5},
	}
	gotFallback := FormatALACBrokenTag(fallback, "hiro", time.Time{})
	wantFallback := "result=damaged; noEnd=0; hidden=1; oversize=0; bad=#4:hidden; endTagRepair=on; by=hiro"
	if gotFallback != wantFallback {
		t.Fatalf("fallback tag = %q, want %q", gotFallback, wantFallback)
	}
}

func TestParseALACBrokenTagRecognizesAllConcealEncodingsAndChallenge(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		raw           string
		wantConcealed bool
	}{
		{"conceal_on", "result=damaged; noEnd=1; bad=#1@0.093:noEnd; endTagRepair=on; conceal=on; by=amdl", true},
		{"conceal_true", "result=damaged; bad=#1; conceal=true", true},
		{"conceal_1", "result=damaged; bad=#1; conceal=1", true},
		{"conceal_upper", "result=damaged; bad=#1; CONCEAL=ON", true},
		{"concealed_on", "result=damaged; bad=#1; concealed=on", true},
		{"concealed_true", "result=damaged; bad=#1; concealed=true", true},
		{"concealed_1", "result=damaged; bad=#1; concealed=1", true},
		{"endTagRepair_conceal", "v=1;bad=#1@0.09s;endTagRepair=conceal", true},
		{"endTagRepair_conceal_upper", "result=damaged; bad=#1; endTagRepair=CONCEAL", true},
		{"conceal_off", "result=damaged; bad=#1; endTagRepair=on; conceal=off", false},
		{"concealed_false", "result=damaged; bad=#1; endTagRepair=on; concealed=false", false},
		{"concealed_0", "result=damaged; bad=#1; endTagRepair=on; concealed=0", false},
		{"endTagRepair_on_only", "result=damaged; bad=#1; endTagRepair=on", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parsed, ok := ParseALACBrokenTag(tc.raw)
			if !ok {
				t.Fatalf("ParseALACBrokenTag(%q) = false, want true", tc.raw)
			}
			if parsed.Concealed != tc.wantConcealed {
				t.Fatalf("ParseALACBrokenTag(%q).Concealed = %v, want %v", tc.raw, parsed.Concealed, tc.wantConcealed)
			}
			_, _, legacyConcealed := parseAlacBrokenTag(tc.raw)
			if legacyConcealed != tc.wantConcealed {
				t.Fatalf("parseAlacBrokenTag(%q) concealed = %v, want %v", tc.raw, legacyConcealed, tc.wantConcealed)
			}
		})
	}

	// Regression: FormatALACBrokenTag with ConcealedEscapeFrames > 0 ->
	// ParseALACBrokenTag -> Concealed == true AND ExtractALACTrackChallenge ->
	// Concealed == true!
	checked := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	concealedReport := ALACRepairReport{
		PatchedPackets:        1,
		DamagedEscapeFrames:   1,
		ConcealedEscapeFrames: 1,
		DamagedFrameIndices:   []int{2}, // 1-based frame 2 -> pkt0=1
		DamagedFrames:         []ALACDamagedFrame{{Index: 2, Verdict: ALACVerdictNoEnd}},
		TotalPackets:          3,
		EscapeFrames:          3,
		SamplesPerFrame:       4096,
		BitDepth:              16,
		SampleRate:            44100,
	}
	tagStr := FormatALACBrokenTag(concealedReport, "amdl", checked)
	if !strings.Contains(tagStr, "endTagRepair=on; conceal=on") {
		t.Fatalf("concealed FormatALACBrokenTag = %q, want endTagRepair=on; conceal=on", tagStr)
	}
	parsed, ok := ParseALACBrokenTag(tagStr)
	if !ok || !parsed.Concealed {
		t.Fatalf("ParseALACBrokenTag(%q) = (%+v, %v), want Concealed=true", tagStr, parsed, ok)
	}

	raw, _, _ := buildTestTaggedALACMP4(t, 16, 2, 44100, 4096, 3, map[int][]byte{
		1: {0x10, 0x40, 0x01, 0x00},
	}, &TrackTags{
		Title: "Concealed Regression",
		Custom: map[string]string{
			ALACBrokenTagKey: tagStr,
		},
	})
	ch, err := ExtractALACTrackChallenge(context.Background(), bytes.NewReader(raw), int64(len(raw)), ALACDamageProbeOptions{})
	if err != nil {
		t.Fatalf("ExtractALACTrackChallenge: %v", err)
	}
	if !ch.Concealed {
		t.Fatalf("ExtractALACTrackChallenge.Concealed = false for tag %q, want true", tagStr)
	}
	if !ch.HasDamage() || len(ch.Frames) != 1 || ch.Frames[0].Pkt0 != 1 {
		t.Fatalf("unexpected challenge frames: %+v", ch.Frames)
	}
}

func TestFormatAndParseALACRepairedTagParityAndRoundTrip(t *testing.T) {
	t.Parallel()
	repairedAt := time.Date(2026, 12, 25, 21, 20, 36, 0, time.UTC)

	if got := FormatALACRepairedTag(nil, 4096, 44100, "repair.amdl.dev", "amdl", repairedAt); got != "" {
		t.Fatalf("empty frames0 = %q, want empty", got)
	}
	if got := (ALACRepairedTag{}).String(); got != "" {
		t.Fatalf("zero ALACRepairedTag.String() = %q, want empty", got)
	}

	gotWithVia := FormatALACRepairedTag([]int{246}, 4096, 44100, "repair.amdl.dev", "amdl", repairedAt)
	wantWithVia := "result=repaired; repaired=1; frames=#246@22.848; verified=proof_sha256; via=repair.amdl.dev; at=2026-12-25T21:20:36Z; by=amdl"
	if gotWithVia != wantWithVia {
		t.Fatalf("FormatALACRepairedTag(with via) =\n  %q\nwant:\n  %q", gotWithVia, wantWithVia)
	}

	parsed, ok := ParseALACRepairedTag(gotWithVia)
	if !ok {
		t.Fatalf("ParseALACRepairedTag failed on %q", gotWithVia)
	}
	if parsed.Result != "repaired" || parsed.Repaired != 1 || !slices.Equal(parsed.Frames0, []int{246}) ||
		parsed.Truncated || parsed.Verified != "proof_sha256" || parsed.Via != "repair.amdl.dev" ||
		!parsed.At.Equal(repairedAt) || parsed.By != "amdl" {
		t.Fatalf("unexpected parsed ALACRepairedTag: %+v", parsed)
	}
	if rt := parsed.String(); rt != wantWithVia {
		t.Fatalf("parsed.String() roundtrip =\n  %q\nwant:\n  %q", rt, wantWithVia)
	}

	gotNoVia := FormatALACRepairedTag([]int{246}, 4096, 44100, "", "amdl", repairedAt)
	wantNoVia := "result=repaired; repaired=1; frames=#246@22.848; verified=proof_sha256; at=2026-12-25T21:20:36Z; by=amdl"
	if gotNoVia != wantNoVia {
		t.Fatalf("FormatALACRepairedTag(no via) =\n  %q\nwant:\n  %q", gotNoVia, wantNoVia)
	}

	// Truncation when > 50 repaired frames.
	many := make([]int, 60)
	for i := range many {
		many[i] = i
	}
	gotMany := FormatALACRepairedTag(many, 4096, 48000, "repair.amdl.dev", "amdl", repairedAt)
	if !strings.Contains(gotMany, "repaired=60;") || !strings.Contains(gotMany, ",…; verified=proof_sha256") {
		t.Fatalf("truncated repaired tag = %q", gotMany)
	}
	parsedMany, ok := ParseALACRepairedTag(gotMany)
	if !ok || !parsedMany.Truncated || parsedMany.Repaired != 60 || len(parsedMany.Frames0) != maxALACTagFrames {
		t.Fatalf("parsedMany = (%+v, %v), want Truncated=true Repaired=60 len=50", parsedMany, ok)
	}

	// Legacy v=2 form and cross-type rejection.
	legacy, ok := ParseALACRepairedTag("v=2;repaired=1/3;frames=#1@0.09s;verified=proof_sha256")
	if !ok || legacy.Repaired != 1 || !slices.Equal(legacy.Frames0, []int{1}) || legacy.Verified != "proof_sha256" {
		t.Fatalf("legacy repaired parse = (%+v, %v)", legacy, ok)
	}
	if _, ok := ParseALACBrokenTag(wantWithVia); ok {
		t.Fatalf("ParseALACBrokenTag unexpectedly accepted AlacRepaired tag")
	}
	if _, ok := ParseALACRepairedTag("result=damaged; noEnd=1; frames=2108; bad=#1@0.093:noEnd; endTagRepair=on; by=amdl"); ok {
		t.Fatalf("ParseALACRepairedTag unexpectedly accepted AlacBroken tag")
	}
	if _, ok := ParseALACBrokenTag("not a tag"); ok {
		t.Fatalf("ParseALACBrokenTag unexpectedly accepted garbage")
	}
	if _, ok := ParseALACRepairedTag("not a tag"); ok {
		t.Fatalf("ParseALACRepairedTag unexpectedly accepted garbage")
	}
}
