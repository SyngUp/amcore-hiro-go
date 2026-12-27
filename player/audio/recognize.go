package audio

import (
	"context"
	"io"

	"github.com/SyngUp/amcore-hiro-go/recognize"
)

// ReadMono16k downmixes at most maxSeconds of d to 16 kHz mono PCM for
// recognition. It keeps only a block of input and the resampler's history
// in addition to the result. The caller retains ownership of d.
func ReadMono16k(ctx context.Context, d Decoder, maxSeconds int) ([]int16, error) {
	rate, ch := d.SampleRate(), d.Channels()
	if rate < lowestRate || rate > highestRate || ch < 1 || ch > MaxChannels || maxSeconds <= 0 {
		return nil, ErrFormat
	}
	const block = 4096
	buf := make([]float32, block*ch)
	r := newTapResampler(rate)
	var out []int16
	var frames int64
	limit := int64(rate) * int64(maxSeconds)
	for frames < limit {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dst := buf[:int(min(block, limit-frames))*ch]
		n, err := d.Read(dst)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil && err != io.EOF {
			return nil, err
		}
		if n < 0 || n > len(dst) || n%ch != 0 {
			return nil, ErrFormat
		}
		if ch > 1 {
			for i := range n / ch {
				var sum float32
				for _, sample := range buf[i*ch : (i+1)*ch] {
					sum += sample
				}
				buf[i] = sum / float32(ch)
			}
		}
		frames += int64(n / ch)
		out = append(out, r.Push(buf[:n/ch])...)
		if err == io.EOF {
			break
		}
		if n == 0 {
			return nil, io.ErrNoProgress
		}
	}
	// Include the final filter tail so a clip exactly at the minimum
	// duration remains eligible, and discard any fractional output frame.
	out = append(out, r.emit(len(r.buf))...)
	want := frames * recognize.TargetSampleRate / int64(rate)
	return out[:min(int64(len(out)), want)], nil
}
