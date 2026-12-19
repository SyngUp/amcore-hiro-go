package player

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync/atomic"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
	"github.com/egoist/mygo/audio/aac"
	"github.com/egoist/mygo/audio/mp4"

	coremp4 "github.com/SyngUp/amcore-hiro-go/mp4"
	"github.com/SyngUp/amcore-hiro-go/player/audio"
)

// ErrLiveStream marks operations that require a finite track.
var ErrLiveStream = errors.New("player: live radio cannot seek or schedule a transition")

// An unindexed live playlist never reaches EOF. The file decoder would wait
// for its length and keep every packet offset. Consume each fragment once,
// using the same AAC codec across fragments and backpressure on pause.
type liveStream struct {
	ready     chan mp4.Codec
	packets   chan []byte
	header    coremp4.PlaybackHeader
	headerErr error
}

func startLiveDownload(parent context.Context, url string, opts DownloadOptions) *Download {
	ctx, cancel := context.WithCancel(parent)
	l := &liveStream{ready: make(chan mp4.Codec, 1), packets: make(chan []byte, 32)}
	d := &Download{live: l, cancel: cancel, users: 2}
	d.cond.L = &d.mu
	opts.Header = opts.Header.Clone()
	// A new playlist cannot resume an old decoder by byte offset.
	opts.Recovery = Recovery{Retries: -1}
	go func() {
		defer close(l.packets)
		defer close(l.ready)
		d.run(ctx, url, opts)
	}()
	return d
}

func (l *liveStream) receive(ctx context.Context, r io.Reader) error {
	// DecryptFragments asks for a handler even for clear CBCS-style fragments.
	clearAudio := func(int, bool) (coremp4.SampleDecrypter, error) {
		return coremp4.SampleDecrypterFunc(func([]byte, coremp4.SampleEncryption) error { return nil }), nil
	}
	return coremp4.DecryptFragments(ctx, r, clearAudio, coremp4.FragmentOptions{
		MaxMdatBytes: 16 << 20,
		OnInit: func(init *mp4ff.InitSegment, enc coremp4.InitEncryption) (coremp4.InitDecision, error) {
			if enc.Scheme != "" {
				return coremp4.InitDecision{}, errors.New("player: expected clear radio packets")
			}
			var b bytes.Buffer
			if err := init.Encode(&b); err != nil {
				return coremp4.InitDecision{}, err
			}
			rd := bytes.NewReader(b.Bytes())
			track, err := mp4.ReadTrack(rd, rd.Size())
			if err != nil {
				return coremp4.InitDecision{}, err
			}
			if track.Codec != "mp4a" || !track.Fragmented {
				return coremp4.InitDecision{}, errors.New("player: live radio needs fragmented AAC")
			}
			codec, err := aac.NewCodec(track.Config)
			if err != nil {
				return coremp4.InitDecision{}, err
			}
			l.header, l.headerErr = coremp4.ProbePlaybackHeader(rd, rd.Size())
			l.ready <- codec
			return coremp4.InitDecision{}, nil
		},
		OnFragment: func(ctx context.Context, f *coremp4.FragmentInput) error {
			for _, packet := range f.Samples {
				if len(packet) == 0 || len(packet) > 64<<10 {
					return errors.New("player: invalid radio packet size")
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case l.packets <- bytes.Clone(packet): // fragment storage is pooled
				}
			}
			return nil
		},
	})
}

func openLiveStream(dl *Download, measure bool, active *atomic.Bool) (*DecodedStream, error) {
	s, err := openDecoded(dl, func(io.ReadSeeker) (audio.Decoder, error) {
		codec, ok := <-dl.live.ready
		if !ok {
			if err := dl.Err(); err != nil {
				return nil, err
			}
			return nil, io.ErrUnexpectedEOF
		}
		return &radioDecoder{dl: dl, Codec: codec}, nil
	}, measure, active)
	if err != nil {
		return nil, err
	}
	s.header, s.headerErr = dl.live.header, dl.live.headerErr
	return s, nil
}

type radioDecoder struct {
	mp4.Codec
	dl           *Download
	buf, pending []float32
}

func (*radioDecoder) Len() int64              { return -1 }
func (*radioDecoder) Channels() int           { return 2 }
func (*radioDecoder) SetPosition(int64) error { return ErrLiveStream }
func (r *radioDecoder) Read(dst []float32) (int, error) {
	for len(r.pending) == 0 {
		packet, ok := <-r.dl.live.packets
		if !ok {
			if err := r.dl.Err(); err != nil {
				return 0, err
			}
			return 0, io.EOF
		}
		var err error
		r.buf, err = r.Decode(r.buf[:0], packet)
		if err != nil {
			return 0, err
		}
		r.pending = r.buf
	}
	n := copy(dst[:len(dst)/2*2], r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

func (h *TrackHandle) liveStream() bool {
	return h != nil && h.Download != nil && h.Download.live != nil
}
