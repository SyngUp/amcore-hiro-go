package mp4

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"unicode/utf16"
)

// ItunesAdvisory represents the iTunes content rating atom (rtng).
type ItunesAdvisory uint8

const (
	AdvisoryNone     ItunesAdvisory = 0
	AdvisoryExplicit ItunesAdvisory = 1
	AdvisoryClean    ItunesAdvisory = 2
)

// ItunesMediaType represents the iTunes Media Type atom (stik).
type ItunesMediaType uint8

const (
	MediaTypeNone       ItunesMediaType = 0
	MediaTypeMusic      ItunesMediaType = 1
	MediaTypeAudiobook  ItunesMediaType = 2
	MediaTypeMusicVideo ItunesMediaType = 6
	MediaTypeMovie      ItunesMediaType = 9
	MediaTypeTVShow     ItunesMediaType = 10
	MediaTypePodcast    ItunesMediaType = 21
)

// ImageFormat identifies the iTunes covr data atom type indicator.
type ImageFormat uint32

const (
	// ImageAuto infers JPEG (0x0D), PNG (0x0E), GIF (0x0C), or BMP (0x1B) from
	// picture magic bytes; unrecognized payloads are omitted rather than mislabeled.
	ImageAuto ImageFormat = 0
	ImageGIF  ImageFormat = 0x0C
	ImageJPEG ImageFormat = 0x0D
	ImagePNG  ImageFormat = 0x0E
	ImageBMP  ImageFormat = 0x1B
)

// TrackPicture represents a single cover image embedded in an iTunes covr atom.
type TrackPicture struct {
	Format ImageFormat
	Data   []byte
}

// TrackTags holds standard iTunes MP4 metadata fields (moov.udta.meta.ilst)
// including multi-value freeform atoms ("----") and Apple Music catalog IDs.
type TrackTags struct {
	Title           string
	Artist          string
	Album           string
	AlbumArtist     string
	Composer        string
	Genre           string
	Lyrics          string
	TrackNumber     int
	TrackTotal      int
	DiscNumber      int
	DiscTotal       int
	Date            string
	Copyright       string
	Publisher       string
	TitleSort       string
	ArtistSort      string
	AlbumSort       string
	AlbumArtistSort string
	ComposerSort    string
	Advisory        ItunesAdvisory
	MediaType       ItunesMediaType // stik (encoded as 1-byte signed BE when non-zero)
	Compilation     bool            // cpil (encoded as 1-byte signed BE 0x01 when true)

	// Apple Music / iTunes numeric identifiers (32-bit or 64-bit).
	AlbumID      int64 // plID (encoded as 64-bit big-endian integer)
	ArtistID     int64 // atID (32-bit when <= MaxInt32, 64-bit otherwise)
	CatalogID    int64 // cnID (32-bit when <= MaxInt32, 64-bit otherwise)
	ComposerID   int64 // cmID (32-bit when <= MaxInt32, 64-bit otherwise)
	GenreID      int64 // geID (32-bit when <= MaxInt32, 64-bit otherwise)
	StorefrontID int64 // sfID (32-bit when <= MaxInt32, 64-bit otherwise)

	Pictures []TrackPicture

	// Custom maps single-value com.apple.iTunes freeform ("----") atom names
	// (e.g. "ISRC", "LABEL", "UPC", "PERFORMER", "RELEASETIME") to UTF-8 strings.
	Custom map[string]string
	// MultiCustom maps com.apple.iTunes freeform ("----") atom names (e.g.
	// "ARTISTS", "ALBUMARTISTS") to multiple UTF-8 values encoded as repeated
	// data sub-atoms inside a single "----" box. When a key has non-empty values
	// in MultiCustom, it takes precedence over Custom[key].
	MultiCustom map[string][]string
}

// TagWriteOptions controls how [ReplaceMoovMeta] and [WriteTags] merge or
// replace existing metadata atoms.
type TagWriteOptions struct {
	// ReplaceAll discards all pre-existing ilst atoms and writes only the
	// fields set in TrackTags. When false (default), unspecified standard and
	// unknown atoms (such as existing cnID, tmpo, ©cmt, or unrelated custom
	// atoms) are preserved verbatim.
	ReplaceAll bool
	// DeleteAtoms lists 4-byte iTunes atom types (for example "\xa9lyr",
	// "covr", "cnID") to strip before applying TrackTags.
	DeleteAtoms []string
	// ReplaceCustomKeys lists com.apple.iTunes freeform ("----") atom names
	// (matched case-insensitively, e.g. "ARTISTS", "ALBUMARTISTS") whose
	// pre-existing values are stripped before applying TrackTags.
	ReplaceCustomKeys []string
	// DeleteAllCustom removes all existing com.apple.iTunes freeform ("----")
	// atoms before applying TrackTags.
	DeleteAllCustom bool
	// PreserveModTime restores the file's original modification time after
	// [WriteTags] finishes.
	PreserveModTime bool
	// MaxFreePaddingBytes bounds the spare padding kept inside moov/udta/meta
	// on an in-place head-slot write. When positive and the remaining head-slot
	// space exceeds this ceiling (for example Apple's 512 KiB leading free box
	// on Classic .m4p assets with small covers), WriteTags falls through to a
	// single-pass faststart rewrite using the standard 16 KiB editing cushion.
	MaxFreePaddingBytes int
}

const (
	itunesDataTypeImplicit  uint32 = 0x00
	itunesDataTypeUTF8      uint32 = 0x01
	itunesDataTypeUTF16     uint32 = 0x02
	itunesDataTypeUTF8Sort  uint32 = 0x04
	itunesDataTypeUTF16Sort uint32 = 0x05
	itunesDataTypeHTML      uint32 = 0x06
	itunesDataTypeXML       uint32 = 0x07
	itunesDataTypeISRC      uint32 = 0x09
	itunesDataTypeMI3P      uint32 = 0x0A
	itunesDataTypeGIF       uint32 = 0x0C
	itunesDataTypeJPEG      uint32 = 0x0D
	itunesDataTypePNG       uint32 = 0x0E
	itunesDataTypeURL       uint32 = 0x0F
	itunesDataTypeSignedBE  uint32 = 0x15
	itunesDataTypeUPC       uint32 = 0x19
	itunesDataTypeBMP       uint32 = 0x1B
	itunesFreeformMean             = "com.apple.iTunes"
)

// BuildIlstBox encodes tags into a complete iTunes ilst box (including its
// 8-byte box header).
func BuildIlstBox(tags TrackTags) []byte {
	atoms := encodeTrackTagAtoms(tags)
	total := 8
	for _, a := range atoms {
		total += len(a)
	}
	out := make([]byte, 8, total)
	binary.BigEndian.PutUint32(out[0:4], uint32(total))
	copy(out[4:8], "ilst")
	for _, a := range atoms {
		out = append(out, a...)
	}
	return out
}

// BuildUdtaMetaBox encodes a complete udta box containing a canonical iTunes
// meta box (version/flags=0, mdir/appl hdlr, and ilst) for tags.
func BuildUdtaMetaBox(tags TrackTags) []byte {
	ilst := BuildIlstBox(tags)
	meta := buildMetaBox(buildItunesHdlrBox(), ilst)
	return makeRawMP4Box("udta", meta)
}

// ReplaceMoovMeta rewrites the iTunes metadata (udta.meta.ilst) inside a raw
// moov box entirely in memory with zero external tools or temporary files.
// Non-meta children of udta (such as ludt loudness boxes) and non-ilst children
// of meta (such as hdlr) are preserved. Existing metadata padding is resized
// to keep moov the same size when possible. This does not remap chunk offsets.
func ReplaceMoovMeta(moovRaw []byte, tags TrackTags, opts TagWriteOptions) ([]byte, error) {
	moov, err := replaceMoovMetaCompact(moovRaw, tags, opts)
	if err != nil || len(moovRaw)-len(moov) < minMP4FreeBoxBytes {
		return moov, err
	}
	return paddedMoov(moov, len(moovRaw)-len(moov))
}

// File writers need the compact size before deciding between slot reuse and remux.
func replaceMoovMetaCompact(moovRaw []byte, tags TrackTags, opts TagWriteOptions) ([]byte, error) {
	if len(moovRaw) < 8 || string(moovRaw[4:8]) != "moov" {
		return nil, errInvalidTopLevelMP4
	}
	_, moovEnd, moovHdr, err := nextMP4Box(moovRaw, 0, len(moovRaw))
	if err != nil || moovHdr != 8 || moovEnd != len(moovRaw) {
		return nil, errInvalidTopLevelMP4
	}

	slot, err := findMetadataSlot(moovRaw)
	if err != nil {
		return nil, err
	}
	newIlst, err := mergeIlstBox(moovRaw, slot, tags, opts)
	if err != nil {
		return nil, err
	}

	// Splice the updated subtree directly into moov, without copying artwork
	// through a separate udta payload and box.
	start, end := slot.meta, slot.metaEnd
	var replacement []byte
	if slot.meta != 0 {
		replacement, err = replaceMetaIlst(moovRaw[start:end], slot.children-start, newIlst)
		if err != nil {
			return nil, err
		}
	} else {
		start, end = slot.udtaEnd, slot.udtaEnd
		if slot.udta != 0 && slot.udtaTrailingNull && slot.udtaEnd-slot.udta >= 12 {
			// Insert meta before QuickTime's 4-byte null udta terminator.
			start, end = slot.udtaEnd-4, slot.udtaEnd-4
		}
		replacement = buildMetaBox(buildItunesHdlrBox(), newIlst)
		if slot.udta == 0 {
			start, end = len(moovRaw), len(moovRaw)
			replacement = makeRawMP4Box("udta", replacement)
		}
	}
	delta := len(replacement) - (end - start)
	if int64(len(moovRaw))+int64(delta) > min(int64(math.MaxUint32), int64(math.MaxInt)) {
		return nil, errors.New("mp4: moov box exceeds 4 GiB after metadata rewrite")
	}
	out := make([]byte, 0, len(moovRaw)+delta)
	out = append(out, moovRaw[:start]...)
	out = append(out, replacement...)
	out = append(out, moovRaw[end:]...)
	if slot.udta != 0 {
		binary.BigEndian.PutUint32(out[slot.udta:], uint32(slot.udtaEnd-slot.udta+delta))
	}
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	return out, nil
}

func replaceMetaIlst(origMeta []byte, children int, newIlst []byte) ([]byte, error) {
	// The old meta may be mostly padding. Don't allocate that space again
	// while computing the compact size for the new slot.
	out := make([]byte, children, children+33+len(newIlst))
	copy(out, origMeta[:children]) // preserve version/flags, if present

	hasHdlr := false
	replacedIlst := false
	for off := children; off < len(origMeta); {
		typ, childEnd, _, err := nextMP4Box(origMeta, off, len(origMeta))
		if err != nil {
			return nil, err
		}
		switch typ {
		case "hdlr":
			hasHdlr = true
			out = append(out, origMeta[off:childEnd]...)
		case "ilst":
			if !replacedIlst {
				out = append(out, newIlst...)
				replacedIlst = true
			}
		case "free", "skip":
			// Reclaim the entire slot; the writer puts the remainder after ilst.
		default:
			out = append(out, origMeta[off:childEnd]...)
		}
		off = childEnd
	}
	if !hasHdlr {
		// Insert canonical mdir/appl hdlr right after the meta header.
		hdlr := buildItunesHdlrBox()
		withHdlr := make([]byte, 0, len(out)+len(hdlr))
		withHdlr = append(withHdlr, out[:children]...)
		withHdlr = append(withHdlr, hdlr...)
		withHdlr = append(withHdlr, out[children:]...)
		out = withHdlr
	}
	if !replacedIlst {
		out = append(out, newIlst...)
	}
	if int64(len(out)) > math.MaxUint32 {
		return nil, errors.New("mp4: meta box exceeds 4 GiB")
	}
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	return out, nil
}

// FFmpeg's use_metadata_tags stores ilst items by 1-based index in keys.
// Suppress an indexed value only if this edit replaces its iTunes counterpart.
// Keep the table itself intact so unrelated vendor indices remain valid.
func markReplacedMDTA(moov []byte, slot metadataSlot, replaced map[string]bool) error {
	h, end, hdr, ok, err := findMP4ChildBox(moov, slot.children, slot.metaEnd, "hdlr")
	if err != nil || !ok || end < h+hdr+12 || string(moov[h+hdr+8:h+hdr+12]) != "mdta" {
		return err
	}
	k, end, hdr, ok, err := findMP4ChildBox(moov, slot.children, slot.metaEnd, "keys")
	if err != nil || !ok {
		return err
	}
	off := k + hdr + 8 // FullBox flags, entry_count
	if off > end {
		return errInvalidTopLevelMP4
	}
	names := map[string]string{
		"title": "\xa9nam", "artist": "\xa9ART", "album": "\xa9alb", "album_artist": "aART",
		"genre": "\xa9gen", "composer": "\xa9wrt", "date": "\xa9day", "lyrics": "\xa9lyr",
		"track": "trkn", "disc": "disk", "copyright": "cprt", "publisher": "\xa9pub",
		"compilation": "cpil",
	}
	count := binary.BigEndian.Uint32(moov[off-4:])
	for i := uint32(1); i <= count; i++ {
		if end-off < 8 {
			return errInvalidTopLevelMP4
		}
		size := int(binary.BigEndian.Uint32(moov[off:]))
		if size < 8 || size > end-off {
			return errInvalidTopLevelMP4
		}
		if string(moov[off+4:off+8]) == "mdta" {
			field := names[strings.ToLower(string(moov[off+8:off+size]))]
			if field != "" && replaced[field] {
				replaced[string(binary.BigEndian.AppendUint32(nil, i))] = true
			}
		}
		off += size
	}
	return nil
}

func mergeIlstBox(moov []byte, slot metadataSlot, tags TrackTags, opts TagWriteOptions) ([]byte, error) {
	existingIlst := moov[slot.ilst:slot.ilstEnd]
	newAtoms := encodeTrackTagAtoms(tags)
	if opts.ReplaceAll || len(existingIlst) == 0 {
		total := int64(8)
		for _, a := range newAtoms {
			total += int64(len(a))
		}
		if total > math.MaxUint32 {
			return nil, errors.New("mp4: ilst box exceeds 4 GiB")
		}
		out := make([]byte, 8, int(total))
		binary.BigEndian.PutUint32(out[0:4], uint32(total))
		copy(out[4:8], "ilst")
		for _, a := range newAtoms {
			out = append(out, a...)
		}
		return out, nil
	}

	replacedTypes := make(map[string]bool, len(opts.DeleteAtoms)+24)
	for _, typ := range opts.DeleteAtoms {
		replacedTypes[typ] = true
	}
	for _, typ := range populatedStandardAtomTypes(tags) {
		replacedTypes[typ] = true
	}
	if err := markReplacedMDTA(moov, slot, replacedTypes); err != nil {
		return nil, err
	}

	replacedCustom := make(map[string]bool, len(opts.ReplaceCustomKeys)+len(tags.Custom)+len(tags.MultiCustom))
	for _, k := range opts.ReplaceCustomKeys {
		replacedCustom[strings.ToUpper(strings.TrimSpace(k))] = true
	}
	for k, v := range tags.Custom {
		if v != "" {
			replacedCustom[strings.ToUpper(strings.TrimSpace(k))] = true
		}
	}
	for k, vals := range tags.MultiCustom {
		if hasNonEmptyString(vals) {
			replacedCustom[strings.ToUpper(strings.TrimSpace(k))] = true
		}
	}

	var kept [][]byte
	for off := 8; off < len(existingIlst); {
		typ, childEnd, _, err := nextMP4Box(existingIlst, off, len(existingIlst))
		if err != nil {
			return nil, err
		}
		atom := existingIlst[off:childEnd]
		off = childEnd

		if typ == "----" {
			mean, name, ok := parseFreeformHeader(atom)
			if ok && strings.EqualFold(mean, itunesFreeformMean) {
				if opts.DeleteAllCustom || replacedCustom[strings.ToUpper(strings.TrimSpace(name))] {
					continue
				}
			}
			kept = append(kept, atom)
			continue
		}
		if replacedTypes[typ] {
			continue
		}
		kept = append(kept, atom)
	}

	total := int64(8)
	for _, a := range kept {
		total += int64(len(a))
	}
	for _, a := range newAtoms {
		total += int64(len(a))
	}
	if total > math.MaxUint32 {
		return nil, errors.New("mp4: ilst box exceeds 4 GiB")
	}
	out := make([]byte, 8, int(total))
	binary.BigEndian.PutUint32(out[0:4], uint32(total))
	copy(out[4:8], "ilst")
	for _, a := range kept {
		out = append(out, a...)
	}
	for _, a := range newAtoms {
		out = append(out, a...)
	}
	return out, nil
}

func populatedStandardAtomTypes(tags TrackTags) []string {
	var out []string
	if tags.Title != "" {
		out = append(out, "\xa9nam")
	}
	if tags.Artist != "" {
		out = append(out, "\xa9ART")
	}
	if tags.Album != "" {
		out = append(out, "\xa9alb")
	}
	if tags.AlbumArtist != "" {
		out = append(out, "aART")
	}
	if tags.Composer != "" {
		out = append(out, "\xa9wrt")
	}
	if tags.Genre != "" {
		out = append(out, "\xa9gen")
	}
	if tags.Lyrics != "" {
		out = append(out, "\xa9lyr")
	}
	if tags.TrackNumber > 0 || tags.TrackTotal > 0 {
		out = append(out, "trkn")
	}
	if tags.DiscNumber > 0 || tags.DiscTotal > 0 {
		out = append(out, "disk")
	}
	if tags.Date != "" {
		out = append(out, "\xa9day")
	}
	if tags.Copyright != "" {
		out = append(out, "cprt")
	}
	if tags.Publisher != "" {
		out = append(out, "\xa9pub")
	}
	if tags.TitleSort != "" {
		out = append(out, "sonm")
	}
	if tags.ArtistSort != "" {
		out = append(out, "soar")
	}
	if tags.AlbumSort != "" {
		out = append(out, "soal")
	}
	if tags.AlbumArtistSort != "" {
		out = append(out, "soaa")
	}
	if tags.ComposerSort != "" {
		out = append(out, "soco")
	}
	if tags.Advisory != AdvisoryNone {
		out = append(out, "rtng")
	}
	if tags.MediaType != MediaTypeNone {
		out = append(out, "stik")
	}
	if tags.Compilation {
		out = append(out, "cpil")
	}
	if tags.AlbumID > 0 {
		out = append(out, "plID")
	}
	if tags.ArtistID > 0 {
		out = append(out, "atID")
	}
	if tags.CatalogID > 0 {
		out = append(out, "cnID")
	}
	if tags.ComposerID > 0 {
		out = append(out, "cmID")
	}
	if tags.GenreID > 0 {
		out = append(out, "geID")
	}
	if tags.StorefrontID > 0 {
		out = append(out, "sfID")
	}
	if hasNonEmptyPicture(tags.Pictures) {
		out = append(out, "covr")
	}
	return out
}

func encodeTrackTagAtoms(tags TrackTags) [][]byte {
	var atoms [][]byte
	addText := func(typ, val string) {
		if val == "" {
			return
		}
		atoms = append(atoms, encodeIlstDataAtom(typ, itunesDataTypeUTF8, []byte(val)))
	}

	addText("\xa9nam", tags.Title)
	addText("\xa9ART", tags.Artist)
	addText("\xa9alb", tags.Album)
	addText("aART", tags.AlbumArtist)
	addText("\xa9wrt", tags.Composer)
	addText("\xa9gen", tags.Genre)
	addText("\xa9lyr", tags.Lyrics)
	if tags.TrackNumber > 0 || tags.TrackTotal > 0 {
		atoms = append(atoms, encodeTrknDiskAtom("trkn", tags.TrackNumber, tags.TrackTotal))
	}
	if tags.DiscNumber > 0 || tags.DiscTotal > 0 {
		atoms = append(atoms, encodeTrknDiskAtom("disk", tags.DiscNumber, tags.DiscTotal))
	}
	addText("\xa9day", tags.Date)
	addText("cprt", tags.Copyright)
	addText("\xa9pub", tags.Publisher)
	addText("sonm", tags.TitleSort)
	addText("soar", tags.ArtistSort)
	addText("soal", tags.AlbumSort)
	addText("soaa", tags.AlbumArtistSort)
	addText("soco", tags.ComposerSort)
	if tags.Advisory != AdvisoryNone {
		atoms = append(atoms, encodeIlstDataAtom("rtng", itunesDataTypeSignedBE, []byte{byte(tags.Advisory)}))
	}
	if tags.MediaType != MediaTypeNone {
		atoms = append(atoms, encodeIlstDataAtom("stik", itunesDataTypeSignedBE, []byte{byte(tags.MediaType)}))
	}
	if tags.Compilation {
		atoms = append(atoms, encodeIlstDataAtom("cpil", itunesDataTypeSignedBE, []byte{1}))
	}
	if tags.AlbumID > 0 {
		// plID is 64-bit big-endian in the Apple iTunes specification.
		var buf [8]byte
		binary.BigEndian.PutUint64(buf[:], uint64(tags.AlbumID))
		atoms = append(atoms, encodeIlstDataAtom("plID", itunesDataTypeSignedBE, buf[:]))
	}
	if tags.ArtistID > 0 {
		atoms = append(atoms, encodeItunesIntIDAtom("atID", tags.ArtistID))
	}
	if tags.CatalogID > 0 {
		atoms = append(atoms, encodeItunesIntIDAtom("cnID", tags.CatalogID))
	}
	if tags.ComposerID > 0 {
		atoms = append(atoms, encodeItunesIntIDAtom("cmID", tags.ComposerID))
	}
	if tags.GenreID > 0 {
		atoms = append(atoms, encodeItunesIntIDAtom("geID", tags.GenreID))
	}
	if tags.StorefrontID > 0 {
		atoms = append(atoms, encodeItunesIntIDAtom("sfID", tags.StorefrontID))
	}
	if covr := encodeCovrAtom(tags.Pictures); len(covr) > 0 {
		atoms = append(atoms, covr)
	}

	// Merge Custom and MultiCustom deterministically and case-insensitively.
	// MultiCustom takes precedence over Custom even when key casing differs.
	type customEntry struct {
		name   string
		values []string
	}
	customByFold := make(map[string]customEntry, len(tags.Custom)+len(tags.MultiCustom))
	customKeys := make([]string, 0, len(tags.Custom))
	for k := range tags.Custom {
		customKeys = append(customKeys, k)
	}
	slices.Sort(customKeys)
	for _, k := range customKeys {
		v := tags.Custom[k]
		if k == "" || v == "" {
			continue
		}
		fold := strings.ToUpper(strings.TrimSpace(k))
		if fold == "" {
			continue
		}
		customByFold[fold] = customEntry{name: k, values: []string{v}}
	}
	multiKeys := make([]string, 0, len(tags.MultiCustom))
	for k := range tags.MultiCustom {
		multiKeys = append(multiKeys, k)
	}
	slices.Sort(multiKeys)
	for _, k := range multiKeys {
		if k == "" {
			continue
		}
		fold := strings.ToUpper(strings.TrimSpace(k))
		if fold == "" {
			continue
		}
		var clean []string
		for _, v := range tags.MultiCustom[k] {
			if v != "" {
				clean = append(clean, v)
			}
		}
		if len(clean) > 0 {
			customByFold[fold] = customEntry{name: k, values: clean}
		}
	}
	if len(customByFold) > 0 {
		entries := make([]customEntry, 0, len(customByFold))
		for _, e := range customByFold {
			entries = append(entries, e)
		}
		slices.SortFunc(entries, func(a, b customEntry) int {
			return strings.Compare(a.name, b.name)
		})
		for _, e := range entries {
			atoms = append(atoms, encodeFreeformAtom(itunesFreeformMean, e.name, e.values))
		}
	}

	return atoms
}

func encodeIlstDataAtom(typ string, dataType uint32, payload []byte) []byte {
	dataSize := 16 + len(payload)
	totalSize := 8 + dataSize
	out := make([]byte, totalSize)
	binary.BigEndian.PutUint32(out[0:4], uint32(totalSize))
	copy(out[4:8], typ)
	binary.BigEndian.PutUint32(out[8:12], uint32(dataSize))
	copy(out[12:16], "data")
	binary.BigEndian.PutUint32(out[16:20], dataType)
	// bytes 20..24 are the 4-byte locale (all zeros).
	copy(out[24:], payload)
	return out
}

func encodeTrknDiskAtom(typ string, num, total int) []byte {
	n := uint16(max(0, min(num, math.MaxUint16)))
	tot := uint16(max(0, min(total, math.MaxUint16)))
	if typ == "trkn" {
		var payload [8]byte
		binary.BigEndian.PutUint16(payload[2:4], n)
		binary.BigEndian.PutUint16(payload[4:6], tot)
		return encodeIlstDataAtom("trkn", itunesDataTypeImplicit, payload[:])
	}
	var payload [6]byte
	binary.BigEndian.PutUint16(payload[2:4], n)
	binary.BigEndian.PutUint16(payload[4:6], tot)
	return encodeIlstDataAtom("disk", itunesDataTypeImplicit, payload[:])
}

func encodeItunesIntIDAtom(typ string, id int64) []byte {
	if id <= math.MaxInt32 {
		var buf [4]byte
		binary.BigEndian.PutUint32(buf[:], uint32(id))
		return encodeIlstDataAtom(typ, itunesDataTypeSignedBE, buf[:])
	}
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(id))
	return encodeIlstDataAtom(typ, itunesDataTypeSignedBE, buf[:])
}

func detectImageFormat(format ImageFormat, data []byte) (uint32, bool) {
	if len(data) == 0 {
		return 0, false
	}
	if format != ImageAuto {
		return uint32(format), true
	}
	if len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}) {
		return itunesDataTypePNG, true
	}
	if len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF {
		return itunesDataTypeJPEG, true
	}
	if len(data) >= 6 && (bytes.Equal(data[:6], []byte("GIF87a")) || bytes.Equal(data[:6], []byte("GIF89a"))) {
		return itunesDataTypeGIF, true
	}
	if len(data) >= 2 && data[0] == 'B' && data[1] == 'M' {
		return itunesDataTypeBMP, true
	}
	return 0, false
}

func encodeCovrAtom(pics []TrackPicture) []byte {
	type validPic struct {
		dt   uint32
		data []byte
	}
	valid := make([]validPic, 0, len(pics))
	total := 8
	for _, p := range pics {
		dt, ok := detectImageFormat(p.Format, p.Data)
		if !ok {
			continue
		}
		valid = append(valid, validPic{dt: dt, data: p.Data})
		total += 16 + len(p.Data)
	}
	if len(valid) == 0 {
		return nil
	}
	out := make([]byte, 8, total)
	binary.BigEndian.PutUint32(out[0:4], uint32(total))
	copy(out[4:8], "covr")
	for _, p := range valid {
		var hdr [16]byte
		binary.BigEndian.PutUint32(hdr[0:4], uint32(16+len(p.data)))
		copy(hdr[4:8], "data")
		binary.BigEndian.PutUint32(hdr[8:12], p.dt)
		out = append(out, hdr[:]...)
		out = append(out, p.data...)
	}
	return out
}

func encodeFreeformAtom(mean, name string, values []string) []byte {
	meanSize := 12 + len(mean)
	nameSize := 12 + len(name)
	total := 8 + meanSize + nameSize
	for _, v := range values {
		total += 16 + len(v)
	}
	out := make([]byte, 8, total)
	binary.BigEndian.PutUint32(out[0:4], uint32(total))
	copy(out[4:8], "----")

	var hdr [16]byte
	// mean FullBox
	binary.BigEndian.PutUint32(hdr[0:4], uint32(meanSize))
	copy(hdr[4:8], "mean")
	clear(hdr[8:12])
	out = append(out, hdr[:12]...)
	out = append(out, mean...)

	// name FullBox
	binary.BigEndian.PutUint32(hdr[0:4], uint32(nameSize))
	copy(hdr[4:8], "name")
	clear(hdr[8:12])
	out = append(out, hdr[:12]...)
	out = append(out, name...)

	// data sub-atoms (one per value)
	for _, v := range values {
		binary.BigEndian.PutUint32(hdr[0:4], uint32(16+len(v)))
		copy(hdr[4:8], "data")
		binary.BigEndian.PutUint32(hdr[8:12], itunesDataTypeUTF8)
		clear(hdr[12:16])
		out = append(out, hdr[:16]...)
		out = append(out, v...)
	}
	return out
}

func buildItunesHdlrBox() []byte {
	// 33-byte canonical iTunes metadata hdlr FullBox:
	// size(4) + "hdlr"(4) + ver/flags(4) + pre_defined(4) + "mdir"(4) + "appl"(4) + reserved(8) + "\x00"(1).
	var h [33]byte
	binary.BigEndian.PutUint32(h[0:4], 33)
	copy(h[4:8], "hdlr")
	copy(h[16:20], "mdir")
	copy(h[20:24], "appl")
	return h[:]
}

func buildMetaBox(children ...[]byte) []byte {
	total := 12
	for _, c := range children {
		total += len(c)
	}
	out := make([]byte, 12, total)
	binary.BigEndian.PutUint32(out[0:4], uint32(total))
	copy(out[4:8], "meta")
	// bytes 8..12: version/flags = 0
	for _, c := range children {
		out = append(out, c...)
	}
	return out
}

func makeRawMP4Box(typ string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], typ)
	copy(out[8:], payload)
	return out
}

func hasNonEmptyPicture(pics []TrackPicture) bool {
	for _, p := range pics {
		if _, ok := detectImageFormat(p.Format, p.Data); ok {
			return true
		}
	}
	return false
}

func hasNonEmptyString(vals []string) bool {
	for _, v := range vals {
		if v != "" {
			return true
		}
	}
	return false
}

func parseFreeformHeader(atom []byte) (mean, name string, ok bool) {
	if len(atom) < 8 || string(atom[4:8]) != "----" {
		return "", "", false
	}
	for off := 8; off < len(atom); {
		typ, childEnd, hdr, err := nextMP4Box(atom, off, len(atom))
		if err != nil {
			return "", "", false
		}
		bodyStart := off + hdr + 4 // mean/name are FullBoxes (4-byte version/flags)
		if bodyStart <= childEnd {
			switch typ {
			case "mean":
				mean = string(atom[bodyStart:childEnd])
			case "name":
				name = string(atom[bodyStart:childEnd])
			}
		}
		off = childEnd
	}
	return mean, name, mean != "" && name != ""
}

// ParseIlstBox decodes a raw iTunes ilst box (including its 8-byte header) into
// [TrackTags].
func ParseIlstBox(ilstBox []byte) (TrackTags, error) {
	if len(ilstBox) < 8 || string(ilstBox[4:8]) != "ilst" {
		return TrackTags{}, errInvalidTopLevelMP4
	}
	_, end, hdr, err := nextMP4Box(ilstBox, 0, len(ilstBox))
	if err != nil || end != len(ilstBox) {
		return TrackTags{}, errInvalidTopLevelMP4
	}

	var tags TrackTags
	var customCanon map[string]string
	for off := hdr; off < end; {
		typ, childEnd, childHdr, err := nextMP4Box(ilstBox, off, end)
		if err != nil {
			return TrackTags{}, err
		}
		atom := ilstBox[off:childEnd]
		off = childEnd

		if typ == "----" {
			mean, name, vals := parseFreeformAtom(atom)
			fold := strings.ToUpper(strings.TrimSpace(name))
			if strings.EqualFold(mean, itunesFreeformMean) && fold != "" && len(vals) > 0 {
				if tags.Custom == nil {
					tags.Custom = make(map[string]string)
					customCanon = make(map[string]string)
				}
				if canon, exists := customCanon[fold]; exists {
					if tags.MultiCustom == nil {
						tags.MultiCustom = make(map[string][]string)
					}
					if len(tags.MultiCustom[canon]) == 0 {
						tags.MultiCustom[canon] = []string{tags.Custom[canon]}
					}
					tags.MultiCustom[canon] = append(tags.MultiCustom[canon], vals...)
				} else {
					customCanon[fold] = name
					tags.Custom[name] = vals[0]
					if len(vals) > 1 {
						if tags.MultiCustom == nil {
							tags.MultiCustom = make(map[string][]string)
						}
						tags.MultiCustom[name] = vals
					}
				}
			}
			continue
		}

		if typ == "covr" {
			for dOff := childHdr; dOff < len(atom); {
				dTyp, dEnd, dHdr, err := nextMP4Box(atom, dOff, len(atom))
				if err != nil {
					return TrackTags{}, err
				}
				if dTyp == "data" && dOff+dHdr+8 <= dEnd {
					dt := binary.BigEndian.Uint32(atom[dOff+dHdr : dOff+dHdr+4])
					var format ImageFormat
					switch dt {
					case itunesDataTypePNG:
						format = ImagePNG
					case itunesDataTypeJPEG:
						format = ImageJPEG
					default:
						format = ImageFormat(dt)
					}
					tags.Pictures = append(tags.Pictures, TrackPicture{
						Format: format,
						Data:   bytes.Clone(atom[dOff+dHdr+8 : dEnd]),
					})
				}
				dOff = dEnd
			}
			continue
		}

		// Standard single-data atoms.
		dataStart, dataEnd, dataHdr, ok, err := findMP4ChildBox(atom, childHdr, len(atom), "data")
		if err != nil || !ok || dataStart+dataHdr+8 > dataEnd {
			continue
		}
		dt := binary.BigEndian.Uint32(atom[dataStart+dataHdr : dataStart+dataHdr+4])
		payload := atom[dataStart+dataHdr+8 : dataEnd]

		switch typ {
		case "\xa9nam":
			if s, ok := decodeItunesText(dt, payload); ok {
				tags.Title = s
			}
		case "\xa9ART":
			if s, ok := decodeItunesText(dt, payload); ok {
				tags.Artist = s
			}
		case "\xa9alb":
			if s, ok := decodeItunesText(dt, payload); ok {
				tags.Album = s
			}
		case "aART":
			if s, ok := decodeItunesText(dt, payload); ok {
				tags.AlbumArtist = s
			}
		case "\xa9wrt":
			if s, ok := decodeItunesText(dt, payload); ok {
				tags.Composer = s
			}
		case "\xa9gen":
			if s, ok := decodeItunesText(dt, payload); ok {
				tags.Genre = s
			}
		case "\xa9lyr":
			if s, ok := decodeItunesText(dt, payload); ok {
				tags.Lyrics = s
			}
		case "\xa9day":
			if s, ok := decodeItunesText(dt, payload); ok {
				tags.Date = s
			}
		case "cprt":
			if s, ok := decodeItunesText(dt, payload); ok {
				tags.Copyright = s
			}
		case "\xa9pub":
			if s, ok := decodeItunesText(dt, payload); ok {
				tags.Publisher = s
			}
		case "sonm":
			if s, ok := decodeItunesText(dt, payload); ok {
				tags.TitleSort = s
			}
		case "soar":
			if s, ok := decodeItunesText(dt, payload); ok {
				tags.ArtistSort = s
			}
		case "soal":
			if s, ok := decodeItunesText(dt, payload); ok {
				tags.AlbumSort = s
			}
		case "soaa":
			if s, ok := decodeItunesText(dt, payload); ok {
				tags.AlbumArtistSort = s
			}
		case "soco":
			if s, ok := decodeItunesText(dt, payload); ok {
				tags.ComposerSort = s
			}
		case "trkn":
			if len(payload) >= 4 {
				tags.TrackNumber = int(binary.BigEndian.Uint16(payload[2:4]))
			}
			if len(payload) >= 6 {
				tags.TrackTotal = int(binary.BigEndian.Uint16(payload[4:6]))
			}
		case "disk":
			if len(payload) >= 4 {
				tags.DiscNumber = int(binary.BigEndian.Uint16(payload[2:4]))
			}
			if len(payload) >= 6 {
				tags.DiscTotal = int(binary.BigEndian.Uint16(payload[4:6]))
			}
		case "rtng":
			if len(payload) >= 1 {
				switch payload[0] {
				case 1, 4:
					tags.Advisory = AdvisoryExplicit
				case 2:
					tags.Advisory = AdvisoryClean
				}
			}
		case "stik":
			if len(payload) >= 1 {
				tags.MediaType = ItunesMediaType(payload[0])
			}
		case "cpil":
			if len(payload) >= 1 {
				tags.Compilation = payload[0] != 0
			}
		case "plID":
			tags.AlbumID = decodeBigEndianInt64(payload)
		case "atID":
			tags.ArtistID = decodeBigEndianInt64(payload)
		case "cnID":
			tags.CatalogID = decodeBigEndianInt64(payload)
		case "cmID":
			tags.ComposerID = decodeBigEndianInt64(payload)
		case "geID":
			tags.GenreID = decodeBigEndianInt64(payload)
		case "sfID":
			tags.StorefrontID = decodeBigEndianInt64(payload)
		}
	}
	return tags, nil
}

func parseFreeformAtom(atom []byte) (mean, name string, values []string) {
	for off := 8; off < len(atom); {
		typ, childEnd, hdr, err := nextMP4Box(atom, off, len(atom))
		if err != nil {
			return "", "", nil
		}
		switch typ {
		case "mean":
			if off+hdr+4 <= childEnd {
				mean = string(atom[off+hdr+4 : childEnd])
			}
		case "name":
			if off+hdr+4 <= childEnd {
				name = string(atom[off+hdr+4 : childEnd])
			}
		case "data":
			if off+hdr+8 <= childEnd {
				dt := binary.BigEndian.Uint32(atom[off+hdr : off+hdr+4])
				if s, ok := decodeItunesText(dt, atom[off+hdr+8:childEnd]); ok {
					values = append(values, s)
				}
			}
		}
		off = childEnd
	}
	return mean, name, values
}

func decodeItunesText(dt uint32, payload []byte) (string, bool) {
	switch dt {
	case itunesDataTypeImplicit,
		itunesDataTypeUTF8,
		itunesDataTypeUTF8Sort,
		itunesDataTypeHTML,
		itunesDataTypeXML,
		itunesDataTypeISRC,
		itunesDataTypeMI3P,
		itunesDataTypeURL,
		itunesDataTypeUPC:
		return string(payload), true
	case itunesDataTypeUTF16, itunesDataTypeUTF16Sort:
		if len(payload)%2 != 0 {
			return "", false
		}
		n := len(payload) / 2
		units := make([]uint16, n)
		for i := range n {
			units[i] = binary.BigEndian.Uint16(payload[i*2 : i*2+2])
		}
		if len(units) > 0 && units[0] == 0xFEFF {
			units = units[1:]
		}
		return string(utf16.Decode(units)), true
	default:
		return "", false
	}
}

func decodeBigEndianInt64(payload []byte) int64 {
	switch len(payload) {
	case 4:
		return int64(int32(binary.BigEndian.Uint32(payload)))
	case 8:
		return int64(binary.BigEndian.Uint64(payload))
	default:
		return 0
	}
}

// ReadTags reads and parses moov.udta.meta.ilst from r (total length size) via
// ReadAt without reading media payload (mdat) or track sample tables. When the
// MP4 has no metadata box, it returns a zero [TrackTags] and nil error.
func ReadTags(r io.ReaderAt, size int64) (TrackTags, error) {
	ilstStart, ilstEnd, _, found, err := locateIlstBoxAt(r, size)
	if err != nil || !found {
		return TrackTags{}, err
	}
	const maxIlstBytes = 64 << 20
	ilstSize := ilstEnd - ilstStart
	if ilstSize < 8 || ilstSize > maxIlstBytes {
		return TrackTags{}, fmt.Errorf("mp4: ilst box size %d out of range", ilstSize)
	}
	buf := make([]byte, ilstSize)
	if _, err := io.ReadFull(io.NewSectionReader(r, ilstStart, ilstSize), buf); err != nil {
		return TrackTags{}, err
	}
	return ParseIlstBox(buf)
}
