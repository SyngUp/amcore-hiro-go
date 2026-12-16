package eac3

import "fmt"

// E-AC-3 7.1 through a dependent substream (clause E.1.2).
//
// A 7.1 programme is not one syncframe. It is an independent substream carrying
// a 5.1 core, immediately followed by a dependent substream carrying the extra
// channels, both at the same timestamp. The dependent substream states a
// channel map saying where its channels go; the reference decoder merges the
// two into 7.1, dropping the core's surround channels in favour of the
// dependent's. This file does the same, for the one extension real streams use.
//
// What is deliberately narrow: only the standard 7.1 extension is merged - a
// 3/2+LFE core plus a dependent whose channel map is exactly the two side and
// two back speakers. That is what every 7.1 DDP stream measured carries, and
// it is what a reference decoder can be checked against. Anything else leaves
// the output at the 5.1 core rather than guessing a layout nothing could
// validate. The core itself may be AC-3 or E-AC-3: some 7.1 streams use an
// alternate-syntax AC-3 core with an enhanced dependent, and it merges the
// same way - only the core's own syntax differs, which the decoder has already
// handled by the time the merge runs.

// eac3Chanmap71 is the dependent channel map of the standard 7.1 extension:
// side left (bit 12) and side right (bit 11), plus the back pair (bit 9). See
// the custom channel map, table E.5.
const eac3Chanmap71 = 0x1A00

var errDependentLayout = fmt.Errorf("ac3: expected a discrete I0 programme with at most one synchronous D0: %w", ErrUnsupportedEAC3)

// SetDecodeDependent requests the first dependent substream in coded order
// even when its custom channel map cannot be represented by OutputLayout.
// This is for discrete I0 or I0+D0 programmes (TS 103 420 annex E.3). Extra
// dependents, downmixing a dependent programme or misaligned frames fail
// explicitly in this mode. The normal 5.1 and 7.1 output policies are unchanged.
func (d *Decoder) SetDecodeDependent(on bool) { d.decodeD0 = on }

// Dependent returns a read-only view of the D0 substream decoded for this
// access unit, or nil. Its Samples are in coded order. Interpret a custom
// Header().Chanmap before using them (TS 102 366 table E.1.4). The view is
// valid until the next DecodeFrame or Reset on the parent.
func (d *Decoder) Dependent() *Decoder {
	if d.haveD0 {
		return d.dep
	}
	return nil
}

// decodeDependent71 is called after the independent substream of an E-AC-3
// frame is decoded, with full the buffer that began with it. If a dependent
// substream extending the core to 7.1 follows, it decodes it and marks the
// output 7.1; otherwise it leaves the 5.1 core in place. Either way it sets
// auSize so the caller advances past whatever was consumed.
func (d *Decoder) decodeDependent71(full []byte, hadD0 bool) error {
	if d.h.Sync.Strmtyp != StrmtypIndependent {
		return nil // a dependent substream decoded on its own: no merge
	}
	rest := full[d.h.Sync.FrameSize:]
	// The common case is a buffer holding just this frame, or the next one an
	// independent substream too: no room for a dependent, and nothing to parse.
	// Returning before ParseHeader keeps that case from building an error value,
	// which is what a decode with nothing after it would otherwise allocate.
	if len(rest) < EAC3SyncInfoSize {
		return nil
	}

	dh := &d.depHdr // a decoder field, so the common no-dependent case allocates nothing
	if err := ParseHeader(rest, dh); err != nil {
		return nil // nothing decodable follows: an ordinary 5.1 or stereo frame
	}
	if !isEAC3(dh.Sync.Bsid) || dh.Sync.Strmtyp != StrmtypDependent || dh.Sync.Substreamid != 0 {
		return nil
	}
	// A dependent header fits in seven bytes and states a frame far longer
	// than that, so a buffer that ends inside the dependent parses fine here
	// and holds no dependent at all. It belongs to no access unit, the way a
	// truncated substream further on belongs to none in spanSubstreams: the
	// core stands alone and the caller advances past the core only. Deciding
	// that before auSize moves is what keeps auSize inside the buffer that
	// spanSubstreams slices at.
	if len(rest) < dh.Sync.FrameSize {
		return nil
	}

	// Only the standard 7.1 extension is merged; anything else advances past
	// the dependent substream but keeps the 5.1 core, the way a decoder that
	// does not reach for those channels would.
	d.auSize = d.h.Sync.FrameSize + dh.Sync.FrameSize
	d.coded71 = is71Extension(&d.h, dh)
	if !d.coded71 && !d.decodeD0 {
		d.depSkipped = true
		return nil
	}
	if d.decodeD0 && (dh.Sync.SampleRate != d.h.Sync.SampleRate || dh.Sync.Samples() != d.nsamp) {
		return errDependentLayout
	}
	// A downmix folds the core, which is already a complete 5.1 mix of the
	// programme - it is what a 5.1 decoder plays. The side and back channels
	// have nowhere to go in it, so the dependent is stepped over undecoded, and
	// Samples keeps handing back the mix rather than the 7.1 planes.
	if d.downmixing() {
		d.depSkipped = true
		return nil
	}

	if d.dep == nil {
		d.dep = NewDecoder()
	} else if prev := &d.dep.h; !hadD0 || prev.Acmod != dh.Acmod || prev.Lfeon != dh.Lfeon ||
		prev.Chanmape != dh.Chanmape || prev.Chanmape && prev.Chanmap != dh.Chanmap {
		// Only consecutive frames of the same speaker assignment share
		// IMDCT overlap and coupling state. Keep I0 running independently.
		d.dep.Reset()
	}
	d.dep.SetDither(d.mant.dither)
	d.dep.SetDRCScale(d.drcScale)
	d.dep.SetTargetLevel(d.targetLevel)
	if err := d.dep.DecodeFrame(rest[:dh.Sync.FrameSize]); err != nil {
		return err
	}
	d.haveD0 = true
	if !d.coded71 {
		return nil
	}
	if d.dep.OutputChannels() != 4 {
		d.haveD0 = false
		d.coded71, d.depSkipped = false, true
		return nil // not the four side/back channels we mapped; keep 5.1
	}
	d.output71 = true
	return nil
}

// is71Extension reports whether an independent header and a dependent one form
// the standard 7.1 extension: a 3/2+LFE core and a dependent stating the two
// side and two back channels.
func is71Extension(indep, dep *Header) bool {
	return indep.Acmod == Acmod3F2R && indep.Lfeon &&
		dep.Chanmape && dep.Chanmap == eac3Chanmap71
}

// samples71 returns channel ch of the 7.1 output, in Layout7point1 order. The
// front and LFE come from the independent substream's 5.1 core; the two back
// and two side speakers come from the dependent substream, placed by the
// channel map the extension always uses. The core's own surround channels are
// dropped: the dependent replaces them, which is what the channel map means and
// what a reference decoder does.
func (d *Decoder) samples71(ch int) []float32 {
	switch Layout7point1[ch] {
	case ChannelLeft:
		return d.pcm[0][:] // core L
	case ChannelRight:
		return d.pcm[2][:] // core R
	case ChannelCenter:
		return d.pcm[1][:] // core C
	case ChannelLFE:
		return d.pcm[d.lfeCh][:]
	case ChannelSideLeft:
		return d.dep.pcm[0][:]
	case ChannelSideRight:
		return d.dep.pcm[1][:]
	case ChannelBackLeft:
		return d.dep.pcm[2][:]
	case ChannelBackRight:
		return d.dep.pcm[3][:]
	}
	return d.pcm[0][:]
}

// spanSubstreams extends auSize over every substream after the frame that does
// not move the time line: dependent substreams past the one the merge took,
// and other programmes with theirs. None of them is decoded. They cover the
// span the frame just decoded covers, and a caller advancing by auSize has to
// land past them: the next thing it hands over would otherwise be a substream
// this decoder refuses, and a stream of them would end at its first frame.
func (d *Decoder) spanSubstreams(full []byte) {
	if d.h.Sync.Substreamid != 0 || d.h.Sync.Strmtyp == StrmtypDependent {
		return // not a programme frame: nothing is attached to it
	}
	var si SyncInfo
	// The length check comes first for the reason it does in decodeDependent71:
	// the common buffer ends with the frame, and parsing nothing builds an error.
	for rest := full[d.auSize:]; len(rest) >= EAC3SyncInfoSize; rest = full[d.auSize:] {
		if ParseSyncInfo(rest, &si) != nil || si.AdvancesTime() || len(rest) < si.FrameSize {
			return
		}
		if si.Strmtyp == StrmtypDependent {
			d.depSkipped = true
		}
		d.auSize += si.FrameSize
	}
}
