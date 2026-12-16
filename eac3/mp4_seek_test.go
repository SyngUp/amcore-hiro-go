package eac3

import (
	"bytes"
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
