package player

import (
	"io"
	"strings"

	mygomp4 "github.com/egoist/mygo/audio/mp4"

	"github.com/SyngUp/amcore-hiro-go/eac3"
	"github.com/SyngUp/amcore-hiro-go/player/audio"
	"github.com/SyngUp/amcore-hiro-go/player/spatial"
)

// eac3StreamDecoder adapts eac3.MP4Decoder to player/audio.Decoder so EC-3 and
// AC-3 tracks decode directly to discrete multichannel float32 PCM (e.g. 5.1 or
// 7.1 in SMPTE order) without being forced through MyGo's 2-channel Codec API.
type eac3StreamDecoder struct {
	dec *eac3.MP4Decoder
}

func (d *eac3StreamDecoder) SampleRate() int                 { return d.dec.SampleRate() }
func (d *eac3StreamDecoder) Channels() int                   { return d.dec.Channels() }
func (d *eac3StreamDecoder) Read(dst []float32) (int, error) { return d.dec.ReadInterleaved(dst) }
func (d *eac3StreamDecoder) SetPosition(frame int64) error   { return d.dec.SeekFrame(frame) }
func (d *eac3StreamDecoder) Len() int64                      { return d.dec.Len() }

func openMP4Decoder(r io.ReadSeeker, layout spatial.Layout, binaural spatial.BinauralOptions) (audio.Decoder, error) {
	d, err := mygomp4.NewDecoder(r)
	if err == nil {
		return d, nil
	}
	msg := err.Error()
	if !strings.Contains(msg, "no codec registered for ec-3") &&
		!strings.Contains(msg, "no codec registered for ac-3") {
		return nil, err
	}
	if _, seekErr := r.Seek(0, io.SeekStart); seekErr != nil {
		return nil, seekErr
	}
	md, err := eac3.OpenMP4(r, eac3.MP4Options{})
	if err != nil {
		return nil, err
	}
	if layout != "" && md.Codec() == "ec-3" {
		return spatial.NewStreamWithOptions(md, layout, binaural)
	}
	return &eac3StreamDecoder{dec: md}, nil
}
