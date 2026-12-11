package player

import (
	"errors"

	mygomp4 "github.com/egoist/mygo/audio/mp4"

	"github.com/SyngUp/amcore-hiro-go/mp4"
)

func init() {
	// Replace MyGo's generic ALAC decoder with amcore-hiro-go's optimized
	// zero-allocation decoder (unrolled LPC + inlined Golomb-Rice + fast extra-bit path).
	mygomp4.RegisterCodec("alac", openALACCodec)
}

type alacCodec struct {
	dec     *mp4.ALACDecoder
	rate    int
	leftCh  int
	rightCh int
	scale   float32
}

func openALACCodec(cookie []byte) (mygomp4.Codec, error) {
	params, err := mp4.ParseALACMagicCookie(cookie)
	if err != nil {
		return nil, err
	}
	if params.SampleSize != 16 && params.SampleSize != 20 && params.SampleSize != 24 && params.SampleSize != 32 {
		return nil, errors.New("alac: unsupported bit depth")
	}
	dec, err := mp4.NewALACDecoder(params)
	if err != nil {
		return nil, err
	}
	// Match MyGo/ALAC channel layouts: C L R for 3-7ch, C Lc Rc L R for 8ch.
	var leftCh, rightCh int
	switch params.Channels {
	case 1:
		leftCh, rightCh = 0, 0
	case 2:
		leftCh, rightCh = 0, 1
	case 8:
		leftCh, rightCh = 3, 4
	default:
		leftCh, rightCh = 1, 2
	}
	return &alacCodec{
		dec:     dec,
		rate:    int(params.SampleRate),
		leftCh:  leftCh,
		rightCh: rightCh,
		scale:   float32(1.0 / float64(int64(1)<<(params.SampleSize-1))),
	}, nil
}

func (c *alacCodec) SampleRate() int   { return c.rate }
func (c *alacCodec) Reset()            {}
func (c *alacCodec) Preroll() int      { return 0 }
func (c *alacCodec) PacketFrames() int { return 0 }

func (c *alacCodec) Decode(dst []float32, packet []byte) ([]float32, error) {
	chans, n, err := c.dec.DecodePacket(packet)
	if err != nil {
		return dst, err
	}
	if n == 0 {
		return dst, nil
	}
	need := len(dst) + n*2
	if cap(dst) < need {
		grown := make([]float32, len(dst), need)
		copy(grown, dst)
		dst = grown
	}
	out := dst[len(dst):need]
	left := chans[c.leftCh][:n]
	right := chans[c.rightCh][:n]
	scale := c.scale
	_ = out[n*2-1]
	_ = left[n-1]
	if c.leftCh == c.rightCh {
		for i := 0; i < n; i++ {
			v := float32(left[i]) * scale
			out[2*i] = v
			out[2*i+1] = v
		}
	} else {
		_ = right[n-1]
		for i := 0; i < n; i++ {
			out[2*i] = float32(left[i]) * scale
			out[2*i+1] = float32(right[i]) * scale
		}
	}
	return dst[:need], nil
}
