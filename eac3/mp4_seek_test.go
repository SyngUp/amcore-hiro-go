package eac3

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"testing"
)

func TestSeekAccessUnit(t *testing.T) {
	src := readFixture(t, "tones_48k_5p1_384k.eac3.mp4")
	d, err := OpenMP4(bytes.NewReader(src), MP4Options{})
	if err != nil {
		t.Fatal(err)
	}
	var packets [][]byte
	for {
		unit, _, err := d.NextAccessUnit()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		packets = append(packets, bytes.Clone(unit))
	}
	for _, test := range []struct {
		target     int64
		pre, first int
		skip       int64
	}{
		{-2, 2, 0, 0},
		{3*SamplesPerFrame + 47, 6, 0, 3*SamplesPerFrame + 47},
		{13*SamplesPerFrame + 1, 5, 8, 5*SamplesPerFrame + 1},
		{7 * SamplesPerFrame, 0, 7, 0},
		{math.MaxInt64, 5, len(packets), 0},
	} {
		skip, err := d.SeekAccessUnit(test.target, test.pre)
		if err != nil || skip != test.skip {
			t.Fatalf("%+v: skip %d, err %v", test, skip, err)
		}
		packet, _, err := d.NextAccessUnit()
		if test.first == len(packets) {
			if !errors.Is(err, io.EOF) {
				t.Fatalf("seek to end: %v", err)
			}
		} else if err != nil || !bytes.Equal(packet, packets[test.first]) {
			t.Fatalf("%+v: wrong first packet or error %v", test, err)
		}
	}
	if _, err := d.SeekAccessUnit(0, -1); err == nil {
		t.Fatal("negative preroll accepted")
	}
	const prime = 2*SamplesPerFrame + 37
	d, err = OpenMP4(bytes.NewReader(buildMinimalProgressiveEC3MP4(packets, prime)), MP4Options{})
	if err != nil {
		t.Fatal(err)
	}
	if skip, err := d.SeekAccessUnit(60, 1); err != nil || skip != SamplesPerFrame+97 {
		t.Fatalf("priming: skip %d, err %v", skip, err)
	}
}

func TestOutOfBoundsFragmentBox(t *testing.T) {
	for _, tag := range []string{"trun", "traf"} {
		t.Run(tag, func(t *testing.T) {
			data := bytes.Clone(readFixture(t, "tones_48k_5p1_384k.eac3.mp4"))
			pos := bytes.LastIndex(data, []byte(tag)) - 4
			binary.BigEndian.PutUint32(data[pos:], binary.BigEndian.Uint32(data[pos:])+1)
			d, err := OpenMP4(bytes.NewReader(data), MP4Options{})
			if err != nil {
				t.Fatal(err)
			}
			for range 32 {
				_, _, err = d.NextAccessUnit()
				if err != nil {
					break
				}
			}
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("oversized %s reported %v, length %d", tag, err, d.Len())
			}
			if _, _, err = d.NextAccessUnit(); !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("retry after invalid %s: %v", tag, err)
			}
		})
	}
}

func TestFragmentTableFailureIsAtomic(t *testing.T) {
	// Use one complete run followed by a malformed one in the same box.
	// Retrying the read must never expose a prefix as a full fragment.
	tfhd := makeBox("tfhd", []byte{0, 0, 0, 0, 0, 0, 0, 1})
	run := makeBox("trun", []byte{0, 0, 0, 0, 0, 0, 0, 1})
	for _, bad := range [][]byte{
		{0, 0, 0, 0, 0, 0, 0},
		{0, 0, 0, 1, 0, 0, 0, 1},
		{0, 0, 0, 4, 0, 0, 0, 1},
		{0, 0, 1, 0, 0, 0, 0, 2, 0, 0, 6, 0},
		{0, 0, 2, 0, 0, 0, 0, 2, 0, 0, 0, 32},
		{0, 0, 12, 0, 0, 0, 0, 1, 0, 0, 0, 0},
		{0, 0, 0, 0, 255, 255, 255, 255},
	} {
		src := makeBox("moof", makeBox("traf", tfhd, run, makeBox("trun", bad)))
		d := &MP4Decoder{r: bytes.NewReader(src), size: math.MaxInt64, defaultDur: 1536, defaultSize: 32}
		for range 2 {
			if err := d.scanNextFragment(); err == nil || len(d.offs)+len(d.sizes)+len(d.ends) != 0 || d.nextBoxOff != 0 || d.allFound {
				t.Fatalf("partial trun %x: offset=%d entries=%d error=%v", bad, d.nextBoxOff, len(d.offs), err)
			}
		}
	}
}

func TestTruncatedProgressiveSizes(t *testing.T) {
	for _, sz := range []byte{0, 64} {
		b := makeBox("stsz", []byte{0, 0, 0, 0, 0, 0, 0, sz, 0xff, 0xff, 0xff, 0xff})
		if err := parseProgressiveTables(b, new(mp4DolbyTrack)); err == nil {
			t.Fatalf("accepted incomplete sample table of size %d", sz)
		}
	}
}
