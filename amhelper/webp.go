package amhelper

import "encoding/binary"

// StillCover returns cover image bytes safe for still-image decoders. Some
// Apple Music covers are served as animated WebP (RIFF/WEBP containing ANMF
// animation frame chunks), which standard still-WebP decoders reject. For an
// animated WebP, StillCover extracts the first frame and re-wraps it as a valid
// still WebP (supporting VP8L, plain VP8, and VP8 with ALPH + VP8X). Non-WebP
// and non-animated inputs are returned unchanged.
func StillCover(data []byte) []byte {
	if still := firstWebPFrame(data); still != nil {
		return still
	}
	return data
}

// firstWebPFrame returns the first frame of an animated WebP re-wrapped as a
// standalone still WebP, or nil if data is not an animated WebP.
func firstWebPFrame(data []byte) []byte {
	if len(data) < 12 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return nil
	}
	nextChunk := func(b []byte) (name string, body, rest []byte, ok bool) {
		if len(b) < 8 {
			return "", nil, nil, false
		}
		n := uint64(binary.LittleEndian.Uint32(b[4:8]))
		if n > uint64(len(b)-8) {
			return "", nil, nil, false
		}
		end := min(uint64(len(b)), 8+n+(n&1))
		return string(b[:4]), b[8 : 8+n], b[end:], true
	}
	buildRIFF := func(chunks ...[]byte) []byte {
		size := 4 // "WEBP"
		for _, c := range chunks {
			size += len(c)
			if len(c)&1 == 1 {
				size++
			}
		}
		out := make([]byte, 0, 8+size)
		out = append(out, "RIFF"...)
		out = binary.LittleEndian.AppendUint32(out, uint32(size))
		out = append(out, "WEBP"...)
		for _, c := range chunks {
			out = append(out, c...)
			if len(c)&1 == 1 {
				out = append(out, 0)
			}
		}
		return out
	}

	for rest := data[12:]; ; {
		name, body, next, ok := nextChunk(rest)
		if !ok {
			return nil
		}
		rest = next
		if name != "ANMF" || len(body) < 16 {
			continue
		}
		// ANMF payload: 3B X, 3B Y, 3B Width-1, 3B Height-1, 3B Duration, 1B flags,
		// followed by frame bitstream sub-chunks (optional ALPH + VP8/VP8L).
		w, h := body[6:9], body[9:12]
		frame := body[16:]
		var alpha []byte
		for len(frame) > 0 {
			cname, _, after, ok := nextChunk(frame)
			if !ok {
				return nil
			}
			whole := frame[:len(frame)-len(after)]
			switch cname {
			case "ALPH":
				alpha = whole
			case "VP8L":
				return buildRIFF(whole)
			case "VP8 ":
				if alpha == nil {
					return buildRIFF(whole)
				}
				// Lossy VP8 with separate ALPH chunk requires a VP8X extended
				// header setting the alpha flag (0x10) and canvas dimensions.
				vp8x := make([]byte, 0, 18)
				vp8x = append(vp8x, 'V', 'P', '8', 'X', 10, 0, 0, 0, 0x10, 0, 0, 0)
				vp8x = append(vp8x, w...)
				vp8x = append(vp8x, h...)
				return buildRIFF(vp8x, alpha, whole)
			}
			frame = after
		}
		return nil
	}
}
