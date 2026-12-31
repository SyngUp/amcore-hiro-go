package mp4

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func buildALACMP4WithMetadata(tb testing.TB, params ALACParams, sampleRate uint32, packets [][]byte, creationSecs uint64, packager string) []byte {
	tb.Helper()
	box := func(typ string, body []byte) []byte {
		out := make([]byte, 8+len(body))
		binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
		copy(out[4:8], typ)
		copy(out[8:], body)
		return out
	}

	cookie := make([]byte, 28)
	binary.BigEndian.PutUint32(cookie[4:8], params.MaxSamplesPerFrame)
	cookie[9] = params.SampleSize
	cookie[10] = params.RiceHistoryMult
	cookie[11] = params.RiceInitialHistory
	cookie[12] = params.RiceLimit
	cookie[13] = params.Channels
	binary.BigEndian.PutUint32(cookie[24:28], sampleRate)
	alacAtom := box("alac", cookie)

	entryBody := make([]byte, 28+len(alacAtom))
	binary.BigEndian.PutUint16(entryBody[16:18], uint16(params.Channels))
	binary.BigEndian.PutUint16(entryBody[18:20], uint16(params.SampleSize))
	binary.BigEndian.PutUint32(entryBody[24:28], sampleRate<<16)
	copy(entryBody[28:], alacAtom)
	alacEntry := box("alac", entryBody)

	stsdBody := make([]byte, 8+len(alacEntry))
	binary.BigEndian.PutUint32(stsdBody[4:8], 1)
	copy(stsdBody[8:], alacEntry)
	stsd := box("stsd", stsdBody)

	stszBody := make([]byte, 12+4*len(packets))
	binary.BigEndian.PutUint32(stszBody[8:12], uint32(len(packets)))
	for i, p := range packets {
		binary.BigEndian.PutUint32(stszBody[12+4*i:], uint32(len(p)))
	}
	stsz := box("stsz", stszBody)

	stscBody := make([]byte, 20)
	binary.BigEndian.PutUint32(stscBody[4:8], 1)
	binary.BigEndian.PutUint32(stscBody[8:12], 1)
	binary.BigEndian.PutUint32(stscBody[12:16], uint32(len(packets)))
	binary.BigEndian.PutUint32(stscBody[16:20], 1)
	stsc := box("stsc", stscBody)

	ftyp := box("ftyp", []byte("M4A \x00\x00\x00\x00M4A isom"))
	var totalPayload int
	for _, p := range packets {
		totalPayload += len(p)
	}
	mdatPayload := make([]byte, 0, totalPayload)
	for _, p := range packets {
		mdatPayload = append(mdatPayload, p...)
	}
	mdat := box("mdat", mdatPayload)

	chunkOff := uint32(len(ftyp) + 8)
	stcoBody := make([]byte, 12)
	binary.BigEndian.PutUint32(stcoBody[4:8], 1)
	binary.BigEndian.PutUint32(stcoBody[8:12], chunkOff)
	stco := box("stco", stcoBody)

	hdlrBody := make([]byte, 24)
	copy(hdlrBody[8:12], "soun")
	hdlr := box("hdlr", hdlrBody)

	stbl := box("stbl", append(append(append(stsd, stsz...), stsc...), stco...))
	minf := box("minf", stbl)
	mdia := box("mdia", append(hdlr, minf...))
	trak := box("trak", mdia)

	var moovChildren []byte
	if creationSecs > 0 {
		mvhdBody := make([]byte, 100)
		binary.BigEndian.PutUint32(mvhdBody[4:8], uint32(creationSecs))
		moovChildren = append(moovChildren, box("mvhd", mvhdBody)...)
	}
	moovChildren = append(moovChildren, trak...)
	if packager != "" {
		swreBody := append([]byte{0, 0, 0, 0, 0x55, 0xc4}, []byte(packager)...)
		swreBody = append(swreBody, 0)
		udta := box("udta", box("swre", swreBody))
		moovChildren = append(moovChildren, udta...)
	}
	moov := box("moov", moovChildren)

	out := make([]byte, 0, len(ftyp)+len(mdat)+len(moov))
	out = append(out, ftyp...)
	out = append(out, mdat...)
	out = append(out, moov...)
	return out
}

func makeEscapePacketTB(tb testing.TB, sampleBits, channels int, left, right []int32, tail4 []byte) []byte {
	tb.Helper()
	n := len(left)
	totalBits := 23 + n*channels*sampleBits + 3
	totalBytes := (totalBits + 7) / 8
	pkt := make([]byte, totalBytes)

	var elem uint32
	if channels == 2 {
		elem = 1
	}
	writeALACBits(pkt, 0, elem, 3)
	writeALACBits(pkt, 22, 1, 1) // notCompressed = 1

	mask := uint32((1 << uint(sampleBits)) - 1)
	bitPos := 23
	for i := 0; i < n; i++ {
		writeALACBits(pkt, bitPos, uint32(left[i])&mask, sampleBits)
		bitPos += sampleBits
		if channels == 2 {
			writeALACBits(pkt, bitPos, uint32(right[i])&mask, sampleBits)
			bitPos += sampleBits
		}
	}
	patchALACTerminator(pkt, 0, len(pkt), bitPos)
	if len(tail4) == 4 {
		copy(pkt[len(pkt)-4:], tail4)
	}
	return pkt
}

func TestRepairALACFileInPlaceCleanNonALACAndEmpty(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const fl = 4096
	params := ALACParams{
		MaxSamplesPerFrame: fl,
		SampleSize:         16,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
		SampleRate:         44100,
	}
	past := time.Date(2024, 5, 1, 10, 20, 30, 0, time.UTC)

	t.Run("clean-alac-zero-writes-preserves-mtime-and-matches-in-memory", func(t *testing.T) {
		t.Parallel()
		l0, r0 := makeSmoothWave(fl, 16, 10)
		l1, r1 := makeSmoothWave(fl, 16, 10+fl)
		p0 := buildTestEscapePacket(t, 16, 2, l0, r0, nil)
		p1 := buildTestEscapePacket(t, 16, 2, l1, r1, nil)
		raw := buildALACMP4WithMetadata(t, params, 44100, [][]byte{p0, p1}, macEpochUnixOffset+1700000000, "Apple Core Media 1.25")

		_, wantReport, err := RepairALACWithOptions(raw, ALACRepairOptions{ConcealEscapeSamples: true})
		if err != nil {
			t.Fatalf("RepairALACWithOptions: %v", err)
		}

		path := filepath.Join(t.TempDir(), "clean.m4a")
		if err := os.WriteFile(path, raw, 0o444); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, past, past); err != nil {
			t.Fatal(err)
		}
		beforeStat, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}

		// File is mode 0o444 (read-only), proving RepairALACFileInPlace never opens it for writing.
		gotReport, err := RepairALACFileInPlace(ctx, path, ALACRepairOptions{ConcealEscapeSamples: true})
		if err != nil {
			t.Fatalf("RepairALACFileInPlace(clean): %v", err)
		}
		if !reflect.DeepEqual(gotReport, wantReport) {
			t.Fatalf("report mismatch:\n got: %+v\nwant: %+v", gotReport, wantReport)
		}
		afterStat, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !afterStat.ModTime().Equal(beforeStat.ModTime()) {
			t.Fatalf("mtime changed on clean file: %v -> %v", beforeStat.ModTime(), afterStat.ModTime())
		}
		afterBytes, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(afterBytes, raw) {
			t.Fatal("clean file bytes changed")
		}
	})

	t.Run("non-alac-file-untouched", func(t *testing.T) {
		t.Parallel()
		raw := minimalAudioMP4("mp4a", minimalUncompressedALACPacket(false))
		path := filepath.Join(t.TempDir(), "aac.m4a")
		if err := os.WriteFile(path, raw, 0o444); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, past, past); err != nil {
			t.Fatal(err)
		}
		beforeStat, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}

		report, err := RepairALACFileInPlace(ctx, path, ALACRepairOptions{ConcealEscapeSamples: true})
		if err != nil {
			t.Fatalf("RepairALACFileInPlace(mp4a): %v", err)
		}
		if !reflect.DeepEqual(report, ALACRepairReport{}) {
			t.Fatalf("report = %+v, want zero ALACRepairReport", report)
		}
		afterStat, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !afterStat.ModTime().Equal(beforeStat.ModTime()) {
			t.Fatalf("mtime changed on non-ALAC file: %v -> %v", beforeStat.ModTime(), afterStat.ModTime())
		}
	})

	t.Run("empty-file-safe-error-and-untouched", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "empty.m4a")
		if err := os.WriteFile(path, nil, 0o444); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, past, past); err != nil {
			t.Fatal(err)
		}
		beforeStat, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}

		report, err := RepairALACFileInPlace(ctx, path, ALACRepairOptions{})
		if err == nil {
			t.Fatal("expected error for empty file, got nil")
		}
		if !reflect.DeepEqual(report, ALACRepairReport{}) {
			t.Fatalf("report = %+v, want zero", report)
		}
		afterStat, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !afterStat.ModTime().Equal(beforeStat.ModTime()) {
			t.Fatalf("mtime changed on empty file: %v -> %v", beforeStat.ModTime(), afterStat.ModTime())
		}
	})

	t.Run("directory-rejected", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		if _, err := RepairALACFileInPlace(ctx, dir, ALACRepairOptions{}); err == nil {
			t.Fatal("expected error for directory path, got nil")
		}
	})
}

func TestRepairALACFileInPlaceMatchesInMemoryAcrossWindowBoundaries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const fl = 4096
	params := ALACParams{
		MaxSamplesPerFrame: fl,
		SampleSize:         24,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
		SampleRate:         96000,
	}

	// Each 24-bit stereo 4096-sample escape packet is 24,580 bytes.
	// 43 packets = 1,056,940 bytes > 1 MiB (1,048,576 bytes), so indices 41..44
	// directly straddle the 1 MiB sliding window boundary!
	const numPkts = 50
	pkts := make([][]byte, numPkts)
	for i := 0; i < numPkts; i++ {
		l, r := makeSmoothWave(fl, 24, 100+i*fl)
		var tail []byte
		switch i {
		case 0:
			// Early visible damaged escape frame.
			tail = []byte{0x10, 0x60, 0x00, 0x00}
		case 41, 42, 43:
			// Consecutive damaged escape frames crossing the 1 MiB sliding window boundary:
			// 41 visible noEnd, 42 invisible hidden (END=111 with dirty pad bits), 43 visible noEnd.
			if i == 42 {
				tail = []byte{0xab, 0xcd, 0x01, 0xFD}
			} else {
				tail = []byte{0x10, 0x60, 0x00, 0x00}
			}
		case numPkts - 1:
			// Damaged escape frame at EOF (causal AR fallback when concealing).
			tail = []byte{0x20, 0x40, 0x01, 0xFF}
		}
		pkts[i] = buildTestEscapePacket(t, 24, 2, l, r, tail)
	}
	raw := buildALACMP4WithMetadata(t, params, 96000, pkts, macEpochUnixOffset+1735689600, "Apple Core Media 1.25")

	for _, tc := range []struct {
		name string
		opts ALACRepairOptions
	}{
		{name: "terminator-only", opts: ALACRepairOptions{ConcealEscapeSamples: false}},
		{name: "conceal-escape-samples", opts: ALACRepairOptions{ConcealEscapeSamples: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			wantBytes, wantReport, err := RepairALACWithOptions(raw, tc.opts)
			if err != nil {
				t.Fatalf("RepairALACWithOptions: %v", err)
			}

			path := filepath.Join(t.TempDir(), tc.name+".m4a")
			if err := os.WriteFile(path, raw, 0o600); err != nil {
				t.Fatal(err)
			}

			gotReport, err := RepairALACFileInPlace(ctx, path, tc.opts)
			if err != nil {
				t.Fatalf("RepairALACFileInPlace: %v", err)
			}
			if !reflect.DeepEqual(gotReport, wantReport) {
				t.Fatalf("report mismatch:\n got: %+v\nwant: %+v", gotReport, wantReport)
			}
			if gotReport.PatchedPackets != 5 || gotReport.DamagedEscapeFrames != 5 || gotReport.InvisibleDamagedFrames != 2 {
				t.Fatalf("unexpected damage counts: %+v", gotReport)
			}
			if tc.opts.ConcealEscapeSamples && gotReport.ConcealedEscapeFrames != 5 {
				t.Fatalf("ConcealedEscapeFrames = %d, want 5", gotReport.ConcealedEscapeFrames)
			}
			if !tc.opts.ConcealEscapeSamples && gotReport.ConcealedEscapeFrames != 0 {
				t.Fatalf("ConcealedEscapeFrames = %d, want 0", gotReport.ConcealedEscapeFrames)
			}

			gotBytes, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(gotBytes, wantBytes) {
				t.Fatal("in-place repaired bytes differ from RepairALACWithOptions")
			}
			if err := VerifyMP4FileLayout(ctx, path); err != nil {
				t.Fatalf("VerifyMP4FileLayout: %v", err)
			}

			// Second pass must be an idempotent no-op with preserved mtime.
			past := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
			if err := os.Chtimes(path, past, past); err != nil {
				t.Fatal(err)
			}
			beforeStat, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			againReport, err := RepairALACFileInPlace(ctx, path, tc.opts)
			if err != nil {
				t.Fatalf("second RepairALACFileInPlace: %v", err)
			}
			if againReport.PatchedPackets != 0 || againReport.DamagedEscapeFrames != 0 {
				t.Fatalf("second pass report = %+v, want 0 damaged/patched", againReport)
			}
			afterStat, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if !afterStat.ModTime().Equal(beforeStat.ModTime()) {
				t.Fatalf("mtime changed on second pass: %v -> %v", beforeStat.ModTime(), afterStat.ModTime())
			}
		})
	}
}

func TestRepairALACFileInPlaceRejectsSymlinks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const fl = 4096
	params := ALACParams{
		MaxSamplesPerFrame: fl,
		SampleSize:         16,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
		SampleRate:         44100,
	}
	l0, r0 := makeSmoothWave(fl, 16, 1)
	l1, r1 := makeSmoothWave(fl, 16, 1+fl)
	damaged := buildTestEscapePacket(t, 16, 2, l0, r0, []byte{0x10, 0x40, 0x00, 0x00})
	clean := buildTestEscapePacket(t, 16, 2, l1, r1, nil)
	raw := buildMinimalALACMP4(t, params, 44100, [][]byte{damaged, clean})

	dir := t.TempDir()
	target := filepath.Join(dir, "target.m4a")
	if err := os.WriteFile(target, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.m4a")
	if err := os.Symlink(target, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation unavailable on Windows: %v", err)
		}
		t.Fatal(err)
	}

	_, err := RepairALACFileInPlace(ctx, link, ALACRepairOptions{ConcealEscapeSamples: true})
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("RepairALACFileInPlace(symlink) err = %v, want symlink rejection", err)
	}
	after, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, raw) {
		t.Fatal("symlink target was modified")
	}
}

func TestRepairALACFileInPlaceIdentityCheckBeforeWrite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const fl = 4096
	params := ALACParams{
		MaxSamplesPerFrame: fl,
		SampleSize:         16,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
		SampleRate:         44100,
	}
	l0, r0 := makeSmoothWave(fl, 16, 1)
	l1, r1 := makeSmoothWave(fl, 16, 1+fl)
	damaged := buildTestEscapePacket(t, 16, 2, l0, r0, []byte{0x10, 0x40, 0x00, 0x00})
	clean := buildTestEscapePacket(t, 16, 2, l1, r1, nil)
	raw := buildMinimalALACMP4(t, params, 44100, [][]byte{damaged, clean})

	t.Run("path-swapped-to-other-file-before-write-open", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "track.m4a")
		other := filepath.Join(dir, "other.m4a")
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		otherContent := bytes.Repeat([]byte{0x55}, len(raw))
		if err := os.WriteFile(other, otherContent, 0o600); err != nil {
			t.Fatal(err)
		}

		_, err := repairALACFileInPlace(ctx, path, ALACRepairOptions{}, alacFileRepairHooks{
			beforeOpenRW: func() {
				_ = os.Rename(other, path)
			},
		})
		if err == nil {
			t.Fatal("expected error when path swapped before write open")
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, otherContent) {
			t.Fatal("swapped file was unexpectedly modified")
		}
	})

	t.Run("path-swapped-to-symlink-before-write-open", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "track.m4a")
		decoy := filepath.Join(dir, "decoy.m4a")
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(decoy, raw, 0o600); err != nil {
			t.Fatal(err)
		}

		var symlinkErr error
		_, err := repairALACFileInPlace(ctx, path, ALACRepairOptions{}, alacFileRepairHooks{
			beforeOpenRW: func() {
				_ = os.Remove(path)
				symlinkErr = os.Symlink(decoy, path)
			},
		})
		if symlinkErr != nil && runtime.GOOS == "windows" {
			t.Skipf("symlink creation unavailable on Windows: %v", symlinkErr)
		}
		if err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("err = %v, want symlink rejection", err)
		}
		got, err := os.ReadFile(decoy)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, raw) {
			t.Fatal("decoy file was unexpectedly modified")
		}
	})

	t.Run("samefile-mismatch-after-openRW", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "track.m4a")
		decoy := filepath.Join(dir, "decoy.m4a")
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		decoyBytes := bytes.Repeat([]byte{0x77}, len(raw))
		if err := os.WriteFile(decoy, decoyBytes, 0o600); err != nil {
			t.Fatal(err)
		}

		_, err := repairALACFileInPlace(ctx, path, ALACRepairOptions{}, alacFileRepairHooks{
			openRW: func(string) (alacReadWriteAtCloser, os.FileInfo, error) {
				f, openErr := os.OpenFile(decoy, os.O_RDWR, 0)
				if openErr != nil {
					return nil, nil, openErr
				}
				st, stErr := f.Stat()
				if stErr != nil {
					_ = f.Close()
					return nil, nil, stErr
				}
				return f, st, nil
			},
		})
		if err == nil || !strings.Contains(err.Error(), "identity") {
			t.Fatalf("err = %v, want identity mismatch error", err)
		}
		gotPath, _ := os.ReadFile(path)
		gotDecoy, _ := os.ReadFile(decoy)
		if !bytes.Equal(gotPath, raw) || !bytes.Equal(gotDecoy, decoyBytes) {
			t.Fatal("files were modified despite SameFile mismatch")
		}
	})
}

type faultRWFile struct {
	f            *os.File
	writeCalls   int
	writeOffsets []int64
	onWriteAt    func(call int, p []byte, off int64) (int, error, bool) // bool=handled
	onClose      func() error
}

func (w *faultRWFile) ReadAt(p []byte, off int64) (int, error) {
	return w.f.ReadAt(p, off)
}

func (w *faultRWFile) WriteAt(p []byte, off int64) (int, error) {
	w.writeCalls++
	w.writeOffsets = append(w.writeOffsets, off)
	if w.onWriteAt != nil {
		if n, err, handled := w.onWriteAt(w.writeCalls, p, off); handled {
			return n, err
		}
	}
	return w.f.WriteAt(p, off)
}

func (w *faultRWFile) Close() error {
	realErr := w.f.Close()
	if w.onClose != nil {
		return errors.Join(realErr, w.onClose())
	}
	return realErr
}

func TestRepairALACFileInPlaceRollbackAndErrorJoining(t *testing.T) {
	t.Parallel()
	const fl = 4096
	params := ALACParams{
		MaxSamplesPerFrame: fl,
		SampleSize:         16,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
		SampleRate:         44100,
	}

	makeThreeDamagedMP4 := func(t *testing.T) []byte {
		t.Helper()
		l0, r0 := makeSmoothWave(fl, 16, 10)
		l1, r1 := makeSmoothWave(fl, 16, 10+fl)
		l2, r2 := makeSmoothWave(fl, 16, 10+2*fl)
		l3, r3 := makeSmoothWave(fl, 16, 10+3*fl)
		p0 := buildTestEscapePacket(t, 16, 2, l0, r0, []byte{0x10, 0x40, 0x00, 0x00})
		p1 := buildTestEscapePacket(t, 16, 2, l1, r1, []byte{0x20, 0x50, 0x00, 0x00})
		p2 := buildTestEscapePacket(t, 16, 2, l2, r2, []byte{0x30, 0x60, 0x00, 0x00})
		p3 := buildTestEscapePacket(t, 16, 2, l3, r3, nil)
		return buildMinimalALACMP4(t, params, 44100, [][]byte{p0, p1, p2, p3})
	}

	t.Run("rollback-on-natural-post-verify-failure", func(t *testing.T) {
		t.Parallel()
		l0, r0 := makeSmoothWave(fl, 16, 10)
		l1, r1 := makeSmoothWave(fl, 16, 10+fl)
		l2, r2 := makeSmoothWave(fl, 16, 10+2*fl)
		p0 := buildTestEscapePacket(t, 16, 2, l0, r0, []byte{0x10, 0x40, 0x00, 0x00})
		p1 := buildTestEscapePacket(t, 16, 2, l1, r1, []byte{0x20, 0x50, 0x00, 0x00})
		p2 := buildTestEscapePacket(t, 16, 2, l2, r2, nil)
		// Corrupt p2 completely so it is unparseable and fails VerifyMP4Layout.
		for i := range p2 {
			p2[i] = 0xAA
		}
		raw := buildMinimalALACMP4(t, params, 44100, [][]byte{p0, p1, p2})

		path := filepath.Join(t.TempDir(), "verify-fail.m4a")
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := RepairALACFileInPlace(context.Background(), path, ALACRepairOptions{ConcealEscapeSamples: true})
		if err == nil {
			t.Fatal("expected post-repair verify error, got nil")
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(after, raw) {
			t.Fatal("file bytes were not restored to original after post-verify failure")
		}
	})

	t.Run("rollback-on-partial-write-failure-in-reverse-order", func(t *testing.T) {
		t.Parallel()
		raw := makeThreeDamagedMP4(t)
		path := filepath.Join(t.TempDir(), "write-fail.m4a")
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}

		errDiskFull := errors.New("injected ENOSPC on patch 2")
		var rw *faultRWFile
		_, err := repairALACFileInPlace(context.Background(), path, ALACRepairOptions{ConcealEscapeSamples: true}, alacFileRepairHooks{
			openRW: func(p string) (alacReadWriteAtCloser, os.FileInfo, error) {
				f, openErr := os.OpenFile(p, os.O_RDWR, 0)
				if openErr != nil {
					return nil, nil, openErr
				}
				st, _ := f.Stat()
				rw = &faultRWFile{
					f: f,
					onWriteAt: func(call int, data []byte, off int64) (int, error, bool) {
						if call == 2 {
							// Simulate a partial write of 1 byte before failing.
							n, _ := f.WriteAt(data[:1], off)
							return n, errDiskFull, true
						}
						return 0, nil, false
					},
				}
				return rw, st, nil
			},
		})
		if !errors.Is(err, errDiskFull) {
			t.Fatalf("err = %v, want errors.Is(errDiskFull)", err)
		}
		// Expect writes: [patch0, patch1(fail), rollback1, rollback0] => offsets [off0, off1, off1, off0].
		if len(rw.writeOffsets) != 4 || rw.writeOffsets[2] != rw.writeOffsets[1] || rw.writeOffsets[3] != rw.writeOffsets[0] {
			t.Fatalf("unexpected write/rollback offset order: %v", rw.writeOffsets)
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(after, raw) {
			t.Fatal("file bytes were not restored after partial write failure")
		}
	})

	t.Run("rollback-on-pre-and-mid-context-cancellation", func(t *testing.T) {
		t.Parallel()
		raw := makeThreeDamagedMP4(t)

		// 1. Pre-canceled context: never opens for writing, mtime preserved.
		prePath := filepath.Join(t.TempDir(), "pre-cancel.m4a")
		if err := os.WriteFile(prePath, raw, 0o444); err != nil {
			t.Fatal(err)
		}
		cctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := RepairALACFileInPlace(cctx, prePath, ALACRepairOptions{}); !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-cancel err = %v, want context.Canceled", err)
		}

		// 2. Canceled after patch 1 is written (before patch 2): patch 1 rolled back.
		midPath := filepath.Join(t.TempDir(), "mid-cancel.m4a")
		if err := os.WriteFile(midPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		midCtx, midCancel := context.WithCancel(context.Background())
		var rw *faultRWFile
		_, err := repairALACFileInPlace(midCtx, midPath, ALACRepairOptions{ConcealEscapeSamples: true}, alacFileRepairHooks{
			openRW: func(p string) (alacReadWriteAtCloser, os.FileInfo, error) {
				f, openErr := os.OpenFile(p, os.O_RDWR, 0)
				if openErr != nil {
					return nil, nil, openErr
				}
				st, _ := f.Stat()
				rw = &faultRWFile{
					f: f,
					onWriteAt: func(call int, data []byte, off int64) (int, error, bool) {
						if call == 1 {
							n, wErr := f.WriteAt(data, off)
							midCancel()
							return n, wErr, true
						}
						return 0, nil, false
					},
				}
				return rw, st, nil
			},
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("mid-cancel err = %v, want context.Canceled", err)
		}
		if len(rw.writeOffsets) != 2 || rw.writeOffsets[1] != rw.writeOffsets[0] {
			t.Fatalf("expected 1 write + 1 rollback at same offset, got %v", rw.writeOffsets)
		}
		afterMid, _ := os.ReadFile(midPath)
		if !bytes.Equal(afterMid, raw) {
			t.Fatal("file bytes were not restored after mid-patch cancellation")
		}

		// 3. Canceled during post-repair verification: all 3 patches rolled back in reverse order.
		verPath := filepath.Join(t.TempDir(), "verify-cancel.m4a")
		if err := os.WriteFile(verPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		verCtx, verCancel := context.WithCancel(context.Background())
		_, err = repairALACFileInPlace(verCtx, verPath, ALACRepairOptions{ConcealEscapeSamples: true}, alacFileRepairHooks{
			verifyLayout: func(context.Context, io.ReaderAt, int64) error {
				verCancel()
				return nil
			},
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("verify-cancel err = %v, want context.Canceled", err)
		}
		afterVer, _ := os.ReadFile(verPath)
		if !bytes.Equal(afterVer, raw) {
			t.Fatal("file bytes were not restored after verify-stage cancellation")
		}
	})

	t.Run("rollback-write-errors-and-close-error-joined-never-swallowed", func(t *testing.T) {
		t.Parallel()
		raw := makeThreeDamagedMP4(t)
		path := filepath.Join(t.TempDir(), "rollback-fail.m4a")
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}

		errPrimary := errors.New("injected primary write error on patch 3")
		errRollback3 := errors.New("injected rollback error on patch 3")
		errRollback1 := errors.New("injected rollback error on patch 1")
		errClose := errors.New("injected close EIO")

		var rw *faultRWFile
		_, err := repairALACFileInPlace(context.Background(), path, ALACRepairOptions{}, alacFileRepairHooks{
			openRW: func(p string) (alacReadWriteAtCloser, os.FileInfo, error) {
				f, openErr := os.OpenFile(p, os.O_RDWR, 0)
				if openErr != nil {
					return nil, nil, openErr
				}
				st, _ := f.Stat()
				rw = &faultRWFile{
					f: f,
					onWriteAt: func(call int, data []byte, off int64) (int, error, bool) {
						switch call {
						case 3: // patch 3 write fails
							return 0, errPrimary, true
						case 4: // rollback patch 3 fails (must NOT abort rollback of patches 2 and 1!)
							return 0, errRollback3, true
						case 5: // rollback patch 2 succeeds
							return 0, nil, false
						case 6: // rollback patch 1 fails
							return 0, errRollback1, true
						default:
							return 0, nil, false
						}
					},
					onClose: func() error {
						return errClose
					},
				}
				return rw, st, nil
			},
		})
		if err == nil {
			t.Fatal("expected joined error, got nil")
		}
		for _, want := range []error{errPrimary, errRollback3, errRollback1, errClose} {
			if !errors.Is(err, want) {
				t.Errorf("returned error missing %q: %v", want, err)
			}
		}
		// Verify best-effort reverse order: 3 forward writes + 3 reverse rollback attempts = 6 calls.
		if len(rw.writeOffsets) != 6 {
			t.Fatalf("expected 6 WriteAt calls (3 forward + 3 reverse rollback), got %d: %v", len(rw.writeOffsets), rw.writeOffsets)
		}
		if rw.writeOffsets[3] != rw.writeOffsets[2] || rw.writeOffsets[4] != rw.writeOffsets[1] || rw.writeOffsets[5] != rw.writeOffsets[0] {
			t.Fatalf("rollback was not in strict reverse order: %v", rw.writeOffsets)
		}

		// Verify patch 2 (the middle packet) was genuinely restored on disk even though patch 3's rollback failed.
		layout, lErr := InspectMP4Layout(bytes.NewReader(raw), int64(len(raw)))
		if lErr != nil {
			t.Fatal(lErr)
		}
		loc1 := layout.Tracks[0].Samples[1]
		after, rErr := os.ReadFile(path)
		if rErr != nil {
			t.Fatal(rErr)
		}
		if !bytes.Equal(after[loc1.Offset:loc1.Offset+int64(loc1.Size)], raw[loc1.Offset:loc1.Offset+int64(loc1.Size)]) {
			t.Fatal("middle patch was not restored during best-effort reverse rollback")
		}
	})
}

func BenchmarkRepairALACFileInPlace(b *testing.B) {
	const fl = 4096
	ctx := context.Background()
	params := ALACParams{
		MaxSamplesPerFrame: fl,
		SampleSize:         16,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
		SampleRate:         44100,
	}
	l0, r0 := makeSmoothWave(fl, 16, 42)
	cleanPkt := makeEscapePacketTB(b, 16, 2, l0, r0, nil)
	badTail := []byte{0x10, 0x40, 0x01, 0x00}
	damagedPkt := append([]byte(nil), cleanPkt...)
	copy(damagedPkt[len(damagedPkt)-4:], badTail)

	for _, tc := range []struct {
		name    string
		numPkts int
	}{
		{name: "16MiB", numPkts: 1024},
		{name: "32MiB", numPkts: 2048},
	} {
		pkts := make([][]byte, tc.numPkts)
		for i := range pkts {
			pkts[i] = cleanPkt
		}
		cleanRaw := buildALACMP4WithMetadata(b, params, 44100, pkts, macEpochUnixOffset+1735689600, "Apple Core Media 1.25")
		cleanPath := filepath.Join(b.TempDir(), "clean-"+tc.name+".m4a")
		if err := os.WriteFile(cleanPath, cleanRaw, 0o600); err != nil {
			b.Fatal(err)
		}

		b.Run("clean-"+tc.name, func(b *testing.B) {
			b.SetBytes(int64(len(cleanRaw)))
			b.ReportAllocs()
			for b.Loop() {
				rep, err := RepairALACFileInPlace(ctx, cleanPath, ALACRepairOptions{})
				if err != nil || rep.PatchedPackets != 0 {
					b.Fatalf("RepairALACFileInPlace(clean): rep=%+v err=%v", rep, err)
				}
			}
		})

		pktsDmg := append([][]byte(nil), pkts...)
		dmgIdx := tc.numPkts / 2
		pktsDmg[dmgIdx] = damagedPkt
		dmgRaw := buildALACMP4WithMetadata(b, params, 44100, pktsDmg, macEpochUnixOffset+1735689600, "Apple Core Media 1.25")
		dmgPath := filepath.Join(b.TempDir(), "damaged-"+tc.name+".m4a")
		if err := os.WriteFile(dmgPath, dmgRaw, 0o600); err != nil {
			b.Fatal(err)
		}
		layout, err := InspectMP4Layout(bytes.NewReader(dmgRaw), int64(len(dmgRaw)))
		if err != nil {
			b.Fatal(err)
		}
		loc := layout.Tracks[0].Samples[dmgIdx]
		tailOff := loc.Offset + int64(loc.Size) - 4
		f, err := os.OpenFile(dmgPath, os.O_RDWR, 0)
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() { _ = f.Close() })

		b.Run("damaged-conceal-"+tc.name, func(b *testing.B) {
			b.SetBytes(int64(len(dmgRaw)))
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				b.StopTimer()
				if _, err := f.WriteAt(badTail, tailOff); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				rep, err := RepairALACFileInPlace(ctx, dmgPath, ALACRepairOptions{ConcealEscapeSamples: true})
				if err != nil || rep.ConcealedEscapeFrames != 1 {
					b.Fatalf("RepairALACFileInPlace(damaged): rep=%+v err=%v", rep, err)
				}
			}
		})
	}
}
