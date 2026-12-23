package cloudlibrary

import (
	"bytes"
	"cmp"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/SyngUp/amcore-hiro-go/mp4"
)

func (c *Client) normalize(req *UploadRequest) error {
	m := &req.Metadata
	if len(req.Audio) == 0 || strings.TrimSpace(m.Title) == "" || m.DurationMS < 0 || m.SampleRate < 0 || m.BitRateKbps < 0 {
		return ErrInvalidRequest
	}
	if m.Format == "" {
		ext := strings.ToLower(filepath.Ext(m.Filename))
		switch {
		case len(req.Audio) >= 8 && string(req.Audio[4:8]) == "ftyp":
			m.Format = FormatM4A
		case bytes.HasPrefix(req.Audio, []byte("fLaC")):
			m.Format = FormatFLAC
		case ext == ".m4a" || ext == ".mp4":
			m.Format = FormatM4A
		case ext == ".flac":
			m.Format = FormatFLAC
		default:
			m.Format = FormatMP3
		}
	}
	if req.StrictAppleMP4Padding && m.Format != FormatM4A {
		return ErrInvalidRequest
	}
	switch m.Format {
	case FormatM4A:
		if _, err := ExtractMP4MdatPayload(req.Audio); err != nil {
			return err
		}
		if m.AudioCodec == 0 || m.SampleRate == 0 {
			info, err := mp4.ProbeAudioInfo(bytes.NewReader(req.Audio), int64(len(req.Audio)))
			if err != nil && m.AudioCodec == 0 {
				return fmt.Errorf("%w: %w", ErrInvalidRequest, err)
			}
			if m.SampleRate == 0 {
				m.SampleRate = info.SampleRate
			}
			if m.AudioCodec == 0 {
				switch info.Codec {
				case "alac":
					m.AudioCodec = CodecALAC
				case "mp4a":
					m.AudioCodec = CodecAAC
				default:
					return fmt.Errorf("%w: unsupported audio codec %q", ErrInvalidRequest, info.Codec)
				}
			}
		}
		if m.AudioCodec == CodecAAC && m.AudioCodecSub == 0 {
			m.AudioCodecSub = 2
		}
	case FormatMP3:
		if m.AudioCodec == 0 {
			m.AudioCodec = CodecMP3
		}
	case FormatFLAC:
		if m.AudioCodec == 0 {
			m.AudioCodec = CodecFLAC
		}
	default:
		return ErrInvalidRequest
	}
	if m.PersistentID == "" {
		m.PersistentID = persistentID()
	}
	if m.Filename == "" {
		m.Filename = m.Title + "." + string(m.Format)
	}
	if m.AddedAt.IsZero() {
		m.AddedAt = c.cfg.clock()
	}
	if m.ModifiedAt.IsZero() {
		m.ModifiedAt = m.AddedAt
	}
	if req.StrictAppleMP4Padding {
		if m.GaplessDelay == 0 {
			m.GaplessDelay = 1024
		}
		if m.GaplessDuration == 0 {
			m.GaplessDuration = uint64(m.DurationMS) * uint64(m.SampleRate) / 1000
		}
	}
	return nil
}

func (u *upload) track() dict {
	m := u.req.Metadata
	track := dict{
		"persistent-id": m.PersistentID, "item-name": m.Title, "artist-name": m.Artist,
		"playlist-name": m.Album, "playlist-artist-name": m.AlbumArtist, "genre-name": m.Genre, "composer": m.Composer,
		"comment": m.Comment, "year": m.Year, "track-number": m.TrackNumber, "track-count": m.TrackCount,
		"disc-number": m.DiscNumber, "disc-count": m.DiscCount, "compilation": m.Compilation,
		"duration": m.DurationMS, "sample-rate": float64(m.SampleRate), "bit-rate": m.BitRateKbps,
		"size": len(u.req.Audio), "filename": m.Filename, "format": string(m.Format),
		"audio-codec": m.AudioCodec, "audio-codec-sub-type": m.AudioCodecSub,
		"added-date": m.AddedAt, "modified-date": m.ModifiedAt, "cddb-fingerprint-not-avail": true,
		"normalized-volume": m.NormalizedVol, "gapless-heuristic": m.GaplessHeuristic,
		"gapless-encoding-delay": m.GaplessDelay, "gapless-duration": m.GaplessDuration,
		// Music sends both spellings, including the extra p.
		"gapless-encoding-drain": m.GaplessDrain, "gappless-encoding-drain": m.GaplessDrain,
		"artwork-size": len(u.req.Artwork), "kind": "song", "item-checked": true,
		"valid-fields": 255, "album-rating-status": 32, "is-ams-video": false, "is-playlist-only": false,
		"bookmarkable": false, "use-work-name-as-display-name": false, "show-composer-as-artist": false,
		"part-of-gapless-album": false, "cddb-track-number": max(1, m.TrackNumber),
		"parent-dir": m.Album, "grandparent-dir": cmp.Or(m.AlbumArtist, m.Artist),
	}
	if m.AlbumID != 0 {
		track["album-id"] = m.AlbumID
	}
	return track
}

func (u *upload) metadataItems() dmap {
	m := u.req.Metadata
	var b, items dmap
	b.metadata(TrackEdit{
		CloudID: u.result.CloudID, Title: &m.Title, Artist: &m.Artist, Album: &m.Album, AlbumArtist: &m.AlbumArtist,
		Genre: &m.Genre, Composer: &m.Composer, Comment: &m.Comment, Compilation: &m.Compilation,
		Year: new(uint16(m.Year)), TrackNumber: new(uint16(m.TrackNumber)), TrackCount: new(uint16(m.TrackCount)),
		DiscNumber: new(uint16(m.DiscNumber)), DiscCount: new(uint16(m.DiscCount)),
	})
	b.u32("astm", uint32(m.DurationMS))
	b.u32("assz", uint32(len(u.req.Audio)))
	b.u64("asls", uint64(len(u.req.Audio)))
	b.tag("asfm", []byte(m.Format))
	b.u32("ascd", m.AudioCodec)
	b.u32("ascs", m.AudioCodecSub)
	b.u32("aeGH", m.GaplessHeuristic)
	b.u32("aeGD", m.GaplessDrain)
	b.u64("aeGU", m.GaplessDuration)
	b.u64("aeGR", 0)
	b.u32("aeGE", m.GaplessDelay)
	b.u32("aeNV", m.NormalizedVol)
	b.u32("aeMk", 1)
	b.u32("aeCS", uint32(len(u.req.Artwork)))
	b.u32("asda", uint32(m.AddedAt.Unix()))
	b.u32("meia", uint32(m.AddedAt.Unix()))
	b.u32("asdm", uint32(m.ModifiedAt.Unix()))
	items.tag("mlit", b)
	return items
}
