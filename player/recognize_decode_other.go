//go:build !js

package player

import "context"

// DecodeClipTo16k decodes an audio clip locally to 16 kHz mono signed 16-bit
// PCM suitable for recognize.Generate and recognize.SelectWindows.
//
// On native platforms this uses the pure-Go WAV, FLAC, MP3, M4A/MP4 (ALAC/AAC),
// and ADTS AAC decoders. On js/wasm it tries the browser's Web Audio decoder
// first and transparently falls back to DecodeClipPureGo (for codecs such as
// ALAC in Chromium).
func DecodeClipTo16k(ctx context.Context, filename string, data []byte) ([]int16, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	return DecodeClipPureGo(filename, data)
}
