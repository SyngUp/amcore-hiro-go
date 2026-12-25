package cloudlibrary

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func seedDMAPContainer(tag string, fn func(*dmap)) []byte {
	var body, root dmap
	fn(&body)
	root.tag(tag, body)
	return root
}

func seedCloudMP4(moovFirst, withUdta, useCo64 bool, mdatPayload []byte) []byte {
	ftyp := atom("ftyp", []byte("M4A \x00\x00\x00\x00M4A mp42isom"))
	mdat := atom("mdat", mdatPayload)

	buildMoov := func(mdatDataOff uint64) []byte {
		var chunkBox []byte
		if useCo64 {
			p := make([]byte, 16)
			binary.BigEndian.PutUint32(p[4:8], 1)
			binary.BigEndian.PutUint64(p[8:16], mdatDataOff)
			chunkBox = atom("co64", p)
		} else {
			p := make([]byte, 12)
			binary.BigEndian.PutUint32(p[4:8], 1)
			binary.BigEndian.PutUint32(p[8:12], uint32(mdatDataOff))
			chunkBox = atom("stco", p)
		}
		stbl := atom("stbl", chunkBox)
		minf := atom("minf", stbl)
		mdia := atom("mdia", minf)
		trak := atom("trak", mdia)
		if withUdta {
			return atom("moov", trak, atom("udta", []byte("old-meta")))
		}
		return atom("moov", trak)
	}

	if moovFirst {
		probe := buildMoov(0)
		moov := buildMoov(uint64(len(ftyp) + len(probe) + 8))
		out := make([]byte, 0, len(ftyp)+len(moov)+len(mdat))
		out = append(out, ftyp...)
		out = append(out, moov...)
		out = append(out, mdat...)
		return out
	}
	moov := buildMoov(uint64(len(ftyp) + 8))
	out := make([]byte, 0, len(ftyp)+len(mdat)+len(moov))
	out = append(out, ftyp...)
	out = append(out, mdat...)
	out = append(out, moov...)
	return out
}

func FuzzDMAPResponse(f *testing.F) {
	f.Add([]byte(nil))
	f.Add([]byte{0, 0, 0, 0})
	f.Add([]byte("adbs\xff\xff\xff\xff"))
	f.Add(seedDMAPContainer("mlog", func(b *dmap) {
		b.u32("mstt", 200)
		b.u32("mlid", 42)
	}))
	f.Add(seedDMAPContainer("mupd", func(b *dmap) {
		b.u32("mstt", 200)
		b.u32("musr", 99)
	}))
	f.Add(seedDMAPContainer("merr", func(b *dmap) {
		b.u32("mstt", 403)
		b.tag("msts", []byte("forbidden"))
	}))
	f.Add(seedDMAPContainer("adbs", func(b *dmap) {
		b.u32("mstt", 200)
		b.u8("muty", 1)
		var list dmap
		var item dmap
		title, artist, album := "Song", "Artist", "Album"
		year, trk := uint16(2025), uint16(3)
		comp := true
		rating := uint8(80)
		item.metadata(TrackEdit{
			CloudID:     101,
			Title:       &title,
			Artist:      &artist,
			Album:       &album,
			Year:        &year,
			TrackNumber: &trk,
			Compilation: &comp,
			Rating:      &rating,
		})
		item.u32("astm", 210000)
		item.u32("assz", 1234567)
		item.tag("asfm", []byte("m4a"))
		list.tag("mlit", item)
		b.tag("mlcl", list)
		var del dmap
		del.u32("miid", 7)
		del.u32("miid", 8)
		b.tag("mudl", del)
	}))
	f.Add(seedDMAPContainer("mebp", func(b *dmap) {
		b.u32("mstt", 200)
		b.u32("musr", 100)
		var list, item dmap
		item.u32("miid", 101)
		item.u32("mstt", 200)
		list.tag("mlit", item)
		b.tag("mlcl", list)
	}))

	f.Fuzz(func(t *testing.T, data []byte) {
		// Low-level tag walker invariant: consumed bytes + tail == len(data).
		if tag, payload, tail, err := nextTag(data); err == nil {
			if len(tag) != 4 {
				t.Fatalf("nextTag returned %d-byte tag %q", len(tag), tag)
			}
			if 8+len(payload)+len(tail) != len(data) {
				t.Fatalf("nextTag accounting mismatch: 8+%d+%d != %d", len(payload), len(tail), len(data))
			}
		}

		if parsed, err := parseFields(data); err == nil {
			_ = parsed.track()
			_, _ = parsed.tracks()
			_, _ = parsed.deletedIDs()
			_ = parsed.items("fuzz", func(item fields) error {
				_ = item.track()
				return nil
			})
		}

		for _, root := range []string{"mlog", "mupd", "adbs", "mebp"} {
			parsed, err := parseResponse(root, root, data)
			if err != nil {
				continue
			}
			// A successful response must have mstt == 200.
			if got := parsed.u32("mstt"); got != 200 {
				t.Fatalf("parseResponse(%q) succeeded with mstt=%d", root, got)
			}
			if tracks, err := parsed.tracks(); err == nil {
				for i, tr := range tracks {
					if tr.CloudID == 0 {
						t.Fatalf("tracks()[%d] returned CloudID=0", i)
					}
					// Roundtrip metadata encode -> parseFields -> track.
					title, artist, album := tr.Title, tr.Artist, tr.Album
					year, tn, tc := tr.Year, tr.TrackNumber, tr.TrackCount
					dn, dc := tr.DiscNumber, tr.DiscCount
					comp, rating := tr.Compilation, tr.Rating
					var enc dmap
					enc.metadata(TrackEdit{
						CloudID:     tr.CloudID,
						Title:       &title,
						Artist:      &artist,
						Album:       &album,
						Year:        &year,
						TrackNumber: &tn,
						TrackCount:  &tc,
						DiscNumber:  &dn,
						DiscCount:   &dc,
						Compilation: &comp,
						Rating:      &rating,
					})
					rtFields, err := parseFields(enc)
					if err != nil {
						t.Fatalf("roundtrip parseFields failed: %v", err)
					}
					rt := rtFields.track()
					if rt.CloudID != tr.CloudID || rt.Title != tr.Title || rt.Artist != tr.Artist ||
						rt.Album != tr.Album || rt.Year != tr.Year || rt.TrackNumber != tr.TrackNumber ||
						rt.Compilation != tr.Compilation || rt.Rating != tr.Rating {
						t.Fatalf("metadata roundtrip mismatch: got %+v, want %+v", rt, tr)
					}
				}
			}
			_, _ = parsed.deletedIDs()
		}
	})
}

func FuzzCloudMP4Transform(f *testing.F) {
	f.Add(seedCloudMP4(true, false, false, []byte("audio-payload-1234")), uint32(2112), uint32(512), uint64(44100))
	f.Add(seedCloudMP4(true, true, false, []byte("audio-payload-udta")), uint32(0), uint32(0), uint64(0))
	f.Add(seedCloudMP4(false, true, false, []byte("tail-moov-payload")), uint32(2112), uint32(1024), uint64(88200))
	f.Add(seedCloudMP4(true, false, true, []byte("co64-audio-payload")), uint32(1024), uint32(256), uint64(192000))
	f.Add([]byte(nil), uint32(0), uint32(0), uint64(0))
	f.Add([]byte{0, 0, 0, 1, 'm', 'o', 'o', 'v', 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, uint32(0), uint32(0), uint64(0))

	f.Fuzz(func(t *testing.T, data []byte, delay, drain uint32, totalPCM uint64) {
		// Guard against massive inputs in fuzzing since PadAppleStrictMP4 adds a 512 KiB udta slot.
		if len(data) > 256<<10 {
			return
		}
		origMdat, origErr := ExtractMP4MdatPayload(data)
		if origErr == nil && len(origMdat) > len(data) {
			t.Fatalf("ExtractMP4MdatPayload len %d > input %d", len(origMdat), len(data))
		}

		padded, err := PadAppleStrictMP4(data, delay, drain, totalPCM)
		if err != nil {
			return
		}
		// Every top-level box in padded must walk cleanly to EOF.
		for off := 0; off < len(padded); {
			x, berr := nextBox(padded, off)
			if berr != nil {
				t.Fatalf("PadAppleStrictMP4 produced malformed top-level box at %d: %v", off, berr)
			}
			if x.end <= off {
				t.Fatalf("nextBox did not advance: off=%d end=%d", off, x.end)
			}
			off = x.end
		}
		// mdat payload must be preserved byte-for-byte.
		gotMdat, err := ExtractMP4MdatPayload(padded)
		if err != nil {
			t.Fatalf("ExtractMP4MdatPayload on padded failed: %v", err)
		}
		if origErr != nil || !bytes.Equal(gotMdat, origMdat) {
			t.Fatalf("PadAppleStrictMP4 altered mdat payload (origErr=%v, len %d -> %d)", origErr, len(origMdat), len(gotMdat))
		}
		// Re-applying PadAppleStrictMP4 must be idempotent in size and mdat payload.
		padded2, err := PadAppleStrictMP4(padded, delay, drain, totalPCM)
		if err != nil {
			t.Fatalf("second PadAppleStrictMP4 failed: %v", err)
		}
		if len(padded2) != len(padded) {
			t.Fatalf("PadAppleStrictMP4 not idempotent in size: %d -> %d", len(padded), len(padded2))
		}
		gotMdat2, err := ExtractMP4MdatPayload(padded2)
		if err != nil || !bytes.Equal(gotMdat2, origMdat) {
			t.Fatalf("second PadAppleStrictMP4 altered mdat payload: err=%v", err)
		}
	})
}
