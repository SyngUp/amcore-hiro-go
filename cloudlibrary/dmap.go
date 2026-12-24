package cloudlibrary

import (
	"encoding/binary"
	"fmt"
)

// DMAP uses a four-byte tag and a big-endian payload length, excluding the header.
type dmap []byte

func (b *dmap) tag(name string, p []byte) {
	*b = append(*b, name...)
	*b = binary.BigEndian.AppendUint32(*b, uint32(len(p)))
	*b = append(*b, p...)
}
func (b *dmap) u8(k string, v uint8)   { b.tag(k, []byte{v}) }
func (b *dmap) u16(k string, v uint16) { b.tag(k, binary.BigEndian.AppendUint16(nil, v)) }
func (b *dmap) u32(k string, v uint32) { b.tag(k, binary.BigEndian.AppendUint32(nil, v)) }
func (b *dmap) u64(k string, v uint64) { b.tag(k, binary.BigEndian.AppendUint64(nil, v)) }

func (b *dmap) metadata(e TrackEdit) {
	b.u32("miid", e.CloudID)
	for _, v := range []struct {
		tag   string
		value *string
	}{
		{"minm", e.Title}, {"asar", e.Artist}, {"asal", e.Album}, {"asaa", e.AlbumArtist},
		{"asgn", e.Genre}, {"ascp", e.Composer}, {"ascm", e.Comment},
	} {
		if v.value != nil {
			b.tag(v.tag, []byte(*v.value))
		}
	}
	for _, v := range []struct {
		tag   string
		value *uint16
	}{
		{"asyr", e.Year}, {"astn", e.TrackNumber}, {"astc", e.TrackCount}, {"asdn", e.DiscNumber}, {"asdc", e.DiscCount},
	} {
		if v.value != nil {
			b.u16(v.tag, *v.value)
		}
	}
	if e.Compilation != nil {
		var flag uint8
		if *e.Compilation {
			flag = 1
		}
		b.u8("asco", flag)
	}
	if e.Rating != nil {
		b.u8("asur", *e.Rating)
	}
}

type fields map[string][]byte

func nextTag(b []byte) (string, []byte, []byte, error) {
	if len(b) < 8 {
		return "", nil, nil, fmt.Errorf("truncated DMAP header")
	}
	n := binary.BigEndian.Uint32(b[4:])
	if uint64(n) > uint64(len(b)-8) {
		return "", nil, nil, fmt.Errorf("truncated %.4s payload", b)
	}
	end := 8 + int(n)
	return string(b[:4]), b[8:end], b[end:], nil
}

func parseFields(b []byte) (fields, error) {
	f := make(fields)
	for len(b) > 0 {
		tag, p, tail, err := nextTag(b)
		if err != nil {
			return nil, err
		}
		f[tag] = p
		b = tail
	}
	return f, nil
}

func (f fields) u32(k string) uint32 {
	if len(f[k]) != 4 {
		return 0
	}
	return binary.BigEndian.Uint32(f[k])
}
func (f fields) u16(k string) uint16 {
	if len(f[k]) != 2 {
		return 0
	}
	return binary.BigEndian.Uint16(f[k])
}
func (f fields) u8(k string) uint8 {
	if len(f[k]) != 1 {
		return 0
	}
	return f[k][0]
}

func (f fields) track() TrackItem {
	return TrackItem{
		CloudID: f.u32("miid"), UniversalID: string(f["ulid"]), Title: string(f["minm"]),
		Artist: string(f["asar"]), Album: string(f["asal"]), AlbumArtist: string(f["asaa"]),
		Genre: string(f["asgn"]), Composer: string(f["ascp"]), Comment: string(f["ascm"]),
		Year: f.u16("asyr"), TrackNumber: f.u16("astn"), TrackCount: f.u16("astc"),
		DiscNumber: f.u16("asdn"), DiscCount: f.u16("asdc"),
		Compilation: f.u8("asco") != 0, Rating: f.u8("asur"),
		DurationMS: f.u32("astm"), FileSize: f.u32("assz"), Format: string(f["asfm"]),
		AudioCodec: f.u32("ascd"), AudioCodecSub: f.u32("ascs"), SampleRate: f.u32("assr"),
		BitRateKbps: f.u16("asbr"), MatchStatus: f.u8("aeCM"), Available: f.u8("mavl"),
		ArtworkToken: string(f["aeCT"]), AlbumCloudID: string(f["ajAi"]),
	}
}

func daapError(op, msg string, code uint32) error {
	return &ProtocolError{Op: op, Message: msg, Code: int64(code), Err: ErrDAAPError}
}

func parseResponse(op, want string, body []byte) (fields, error) {
	tag, p, tail, err := nextTag(body)
	if err != nil || len(tail) != 0 || (tag != want && tag != "merr") {
		return nil, daapError(op, "invalid "+want+" response", 0)
	}
	f, err := parseFields(p)
	if err != nil {
		return nil, daapError(op, err.Error(), 0)
	}
	if code := f.u32("mstt"); tag == "merr" || code != 200 {
		return nil, daapError(op, tag+": "+string(f["msts"]), code)
	}
	return f, nil
}

func (f fields) items(op string, visit func(fields) error) error {
	for b := f["mlcl"]; len(b) > 0; {
		tag, p, tail, err := nextTag(b)
		if err != nil || tag != "mlit" {
			return daapError(op, "invalid mlcl item", 0)
		}
		item, err := parseFields(p)
		if err != nil {
			return daapError(op, err.Error(), 0)
		}
		if err := visit(item); err != nil {
			return err
		}
		b = tail
	}
	return nil
}

func (f fields) tracks() ([]TrackItem, error) {
	var tracks []TrackItem
	err := f.items("items", func(item fields) error {
		if item.u32("miid") == 0 {
			return daapError("items", "missing track id", 0)
		}
		tracks = append(tracks, item.track())
		return nil
	})
	if err != nil {
		return nil, err
	}
	return tracks, nil
}

func (f fields) deletedIDs() ([]uint32, error) {
	// mudl contains repeated miid tags, so parseFields would keep only the last.
	var ids []uint32
	for b := f["mudl"]; len(b) > 0; {
		tag, p, tail, err := nextTag(b)
		if err != nil || tag != "miid" || len(p) != 4 {
			return nil, daapError("items", "invalid mudl item", 0)
		}
		ids = append(ids, binary.BigEndian.Uint32(p))
		b = tail
	}
	return ids, nil
}
