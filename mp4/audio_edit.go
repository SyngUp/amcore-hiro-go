package mp4

import (
	"bytes"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

// AudioEditSeconds returns the leading encoder-priming trim (in
// seconds) declared by the audio track's MP4 edit list (elst), e.g. 2112/48000
// (~44 ms) for Apple AAC-LC/Atmos or 2112/24000 (~88 ms) for HE-AAC.
func AudioEditSeconds(init *mp4ff.InitSegment) float64 {
	if init == nil || init.Moov == nil {
		return 0
	}
	for _, trak := range init.Moov.Traks {
		if trak == nil || trak.Mdia == nil || trak.Mdia.Mdhd == nil || trak.Mdia.Mdhd.Timescale == 0 || trak.Edts == nil {
			continue
		}
		if h := trak.Mdia.Hdlr; h != nil && h.HandlerType != "soun" {
			continue
		}
		ts := float64(trak.Mdia.Mdhd.Timescale)
		for _, elst := range trak.Edts.Elst {
			if elst == nil {
				continue
			}
			for _, entry := range elst.Entries {
				if entry.MediaTime > 0 {
					return float64(entry.MediaTime) / ts
				}
			}
		}
	}
	return 0
}

// InitAudioEditSeconds parses an fMP4 init segment's elst priming trim
// before selecting which HLS segment to fetch.
func InitAudioEditSeconds(initBytes []byte) float64 {
	if len(initBytes) == 0 {
		return 0
	}
	f, err := mp4ff.DecodeFile(bytes.NewReader(initBytes))
	if err != nil || f == nil || f.Init == nil {
		return 0
	}
	return AudioEditSeconds(f.Init)
}
